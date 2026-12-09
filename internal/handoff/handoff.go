// Package handoff passes one authorization URL from the process that gcloud
// starts as its browser to the process that drives Chrome, over a unix socket
// with mode 0600 in a directory with mode 0700 that only the user can enter.
//
// The sender writes the URL and one newline; the receiver answers "ok" and a
// newline when it takes the URL, and acts on the URL only after that answer
// was written. The receiver takes one URL per run: a sender that repeats the
// same URL gets the answer again and nothing else happens, and a sender with
// any other payload gets no answer, so that gcloud falls back to the browser
// configured for it.
package handoff

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zchee/gcloud-login/internal/diag"
)

// EnvSocket names the environment variable that carries the socket path from
// the receiver to the sender.
const EnvSocket = "GCLOUD_LOGIN_SOCK"

const (
	// MaxSocketPath is the longest socket path in bytes that macOS accepts:
	// sun_path holds 104 bytes including the terminating NUL.
	MaxSocketPath = 103
	// maxPayload bounds one line, so that a stray sender cannot make the
	// receiver buffer without end.
	maxPayload = 64 << 10
	// connTimeout bounds one exchange on the receiving side.
	connTimeout = 5 * time.Second
	socketName  = "sock"
	dirPattern  = "gcloud-login-"
	ack         = "ok"
)

// Errors of this package. Their texts hold no payload.
var (
	ErrPathTooLong = errors.New("the socket path is longer than macOS allows")
	ErrNoAck       = errors.New("the receiver did not take the URL")
	ErrBadPayload  = errors.New("the payload is empty or spans lines")
	ErrUnsafeDir   = errors.New("the socket directory is not a private directory of this user")
	ErrUnsafeSock  = errors.New("the socket is not a private socket of this user")
)

// Server receives one URL.
type Server struct {
	ln   *net.UnixListener
	dir  string
	path string
}

// Listen creates a new directory with mode 0700 under the first of bases
// where the socket path fits in MaxSocketPath, and listens on a socket with
// mode 0600 in it. Without bases it tries os.TempDir() and then /tmp, because
// a long $TMPDIR can leave no room for the socket name.
//
// The socket is bound inside the directory and set to 0600 before Listen
// returns, so before anything is accepted. Between the bind and the chmod
// the socket carries the mode the umask gives, but no other user can reach
// it then: os.MkdirTemp creates the directory with mode 0700 at once under a
// random name that no one else can have created first, and Listen checks the
// directory's type, owner and mode before it binds. That is what makes the
// shared /tmp safe to use. The umask is not changed instead, because it is
// one value for the whole process and other goroutines create files.
func Listen(bases ...string) (*Server, error) {
	if len(bases) == 0 {
		bases = []string{os.TempDir(), "/tmp"}
	}
	for _, base := range bases {
		// MkdirTemp appends at most ten digits to the pattern.
		if len(filepath.Join(base, dirPattern+"0123456789", socketName)) > MaxSocketPath {
			continue
		}
		dir, err := os.MkdirTemp(base, dirPattern)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, socketName)
		if len(path) > MaxSocketPath {
			_ = os.RemoveAll(dir)
			continue
		}
		s, err := listenIn(dir, path)
		if err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
		return s, nil
	}
	return nil, ErrPathTooLong
}

// listenIn makes dir private, binds the socket at path inside it and makes
// the socket private.
func listenIn(dir, path string) (*Server, error) {
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, diag.Wrap("cannot set the mode of the socket directory", err)
	}
	if !private(dir, os.ModeDir, 0o700) {
		return nil, ErrUnsafeDir
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, diag.Wrap("cannot listen on the hand-off socket", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, diag.Wrap("cannot set the mode of the hand-off socket", err)
	}
	if !private(path, os.ModeSocket, 0o600) {
		_ = ln.Close()
		return nil, ErrUnsafeSock
	}
	return &Server{ln: ln, dir: dir, path: path}, nil
}

// private reports whether path, not followed if it is a symbolic link, has
// the file type typ, the permission bits perm and this process's user as its
// owner.
func private(path string, typ, perm os.FileMode) bool {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode().Type() != typ || fi.Mode().Perm() != perm {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// Path returns the socket path.
func (s *Server) Path() string {
	return s.path
}

// Close stops listening and removes the directory with the socket.
func (s *Server) Close() error {
	err := s.ln.Close()
	if rerr := os.RemoveAll(s.dir); err == nil {
		err = rerr
	}
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// Serve answers senders, one at a time, until Close; it returns nil after
// Close.
//
// Until a payload is taken, Serve calls accept with each payload. accept
// returns nil to refuse it, and the sender is disconnected without an
// acknowledgement; otherwise it returns the action that uses the payload.
// Serve writes the acknowledgement and runs the action only when that write
// succeeded: a sender that gave up in the meantime makes gcloud open the
// browser configured for it, and the payload must then not be used here too.
// The payload is taken once the action ran. After that, a sender of the same
// payload gets the acknowledgement and nothing else happens, and a sender of
// any other payload gets none; accept is not called again.
func (s *Server) Serve(accept func(payload string) func()) error {
	var taken *string
	for {
		c, err := s.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return diag.Wrap("the hand-off socket stopped accepting", err)
		}
		if p, ok := serveOne(c, taken, accept); ok {
			taken = &p
		}
	}
}

// serveOne reads one payload from c and answers it as Serve describes. It
// returns the payload and true when it took the payload.
func serveOne(c net.Conn, taken *string, accept func(string) func()) (string, bool) {
	defer func() { _ = c.Close() }()
	if err := c.SetDeadline(time.Now().Add(connTimeout)); err != nil {
		return "", false
	}
	payload, err := readLine(c)
	if err != nil {
		return "", false
	}
	if taken != nil {
		if payload == *taken {
			_, _ = io.WriteString(c, ack+"\n")
		}
		return "", false
	}
	use := accept(payload)
	if use == nil {
		return "", false
	}
	if _, err := io.WriteString(c, ack+"\n"); err != nil {
		return "", false
	}
	use()
	return payload, true
}

// readLine reads one newline-terminated line of at most maxPayload bytes.
func readLine(r io.Reader) (string, error) {
	line, err := bufio.NewReader(io.LimitReader(r, maxPayload+1)).ReadString('\n')
	if err != nil {
		return "", err
	}
	line = strings.TrimSuffix(line, "\n")
	if line == "" || strings.ContainsAny(line, "\r\n") {
		return "", ErrBadPayload
	}
	return line, nil
}

// Send connects to the socket at path, sends payload and waits for the
// acknowledgement until ctx ends. Without an acknowledgement it returns
// ErrNoAck or a connection error.
func Send(ctx context.Context, path, payload string) error {
	if len(path) > MaxSocketPath {
		return ErrPathTooLong
	}
	if payload == "" || len(payload) > maxPayload || strings.ContainsAny(payload, "\r\n") {
		return ErrBadPayload
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return diag.Wrap("cannot connect to the hand-off socket", err)
	}
	defer func() { _ = c.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		if err := c.SetDeadline(deadline); err != nil {
			return diag.Wrap("cannot set the hand-off deadline", err)
		}
	}
	// A context cancelled without a deadline still ends the exchange.
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()
	if _, err := io.WriteString(c, payload+"\n"); err != nil {
		return diag.Wrap("cannot send over the hand-off socket", err)
	}
	reply, err := bufio.NewReader(io.LimitReader(c, 64)).ReadString('\n')
	if err != nil || strings.TrimSuffix(reply, "\n") != ack {
		return ErrNoAck
	}
	return nil
}
