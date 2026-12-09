// Package chrometest starts headless Chromes with temporary profiles for the
// tests of the other packages. It is imported by tests only.
package chrometest

import (
	"bufio"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zchee/gcloud-auth-automation/internal/proc"
)

// Binary is the Chrome executable the tests use.
const Binary = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"

const (
	readyTimeout = 30 * time.Second
	stopTimeout  = 10 * time.Second
	// groupGrace bounds the wait for the helpers of a killed Chrome.
	groupGrace = 5 * time.Second
	lsofPath   = "/usr/sbin/lsof"
)

// Chrome is a headless Chrome that a test started.
type Chrome struct {
	// Port is the remote debugging port on 127.0.0.1.
	Port int
	// Dir is the profile directory, passed as --user-data-dir. It lies inside
	// a temporary parent directory, so that files placed next to it are
	// removed with it.
	Dir string
	// PID is the process id of the browser process.
	PID int
	// WebSocketPath is the path of the browser's websocket address. It is
	// known only for a Chrome started with port 0.
	WebSocketPath string

	// leader signals Chrome and its process group and reaps Chrome after the
	// last signal, so that no signal can reach a process that got its id.
	leader *proc.Leader
	// cmd is Chrome's command; its ProcessState is set once Chrome is reaped.
	cmd *exec.Cmd
	// mu serializes Stop and Kill, which alone reap Chrome, so that each reads
	// cmd.ProcessState after the other's reap.
	mu sync.Mutex
	// socketDir is the directory under $TMPDIR that Chrome's SingletonSocket
	// lives in, read from the profile while Chrome runs.
	socketDir string
}

// Start starts Chrome headless with a new temporary profile. With port 0
// Chrome picks a free port itself; the port is then read from the
// DevToolsActivePort file that Chrome writes into the profile, so that
// packages can run in parallel without searching for a free port. A non-zero
// port is passed as it is, for tests that need the port on Chrome's command
// line; such a port can be taken by another process before Chrome binds it,
// which Start reports as a failure. Start fails the test unless the process
// that listens on the port is the started Chrome. The teardown stops Chrome, checks that the port is
// free and removes the profile. extra holds further Chrome switches.
func Start(t testing.TB, port int, extra ...string) *Chrome {
	t.Helper()
	return StartHeadlessAs(t, port, "--headless", extra...)
}

// StartHeadlessAs is Start with the headless switch spelt as headless, such
// as "-headless", which Chrome accepts as well.
func StartHeadlessAs(t testing.TB, port int, headless string, extra ...string) *Chrome {
	t.Helper()
	if _, err := os.Stat(Binary); err != nil {
		t.Fatalf("this test needs Google Chrome at %q: %v", Binary, err)
	}
	parent, err := os.MkdirTemp("", "gcloud-login-chrome-test-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	dir := filepath.Join(parent, "profile")
	if err := os.Mkdir(dir, 0o700); err != nil {
		_ = os.RemoveAll(parent)
		t.Fatalf("Mkdir: %v", err)
	}
	// Without component updates Chrome downloads nothing into
	// com.google.Chrome.chrome_chrome_url_fetcher_.* directories under
	// $TMPDIR, which it would leave behind.
	args := append([]string{headless, "--no-first-run", "--no-default-browser-check", "--disable-component-update"}, extra...)
	// The profile and the port come last, so that they are the switches
	// Chrome and the identity check use.
	args = append(args, "--user-data-dir="+dir, "--remote-debugging-port="+strconv.Itoa(port), "about:blank")
	cmd := exec.Command(Binary, args...)
	leader, err := proc.Start(cmd)
	if err != nil {
		_ = os.RemoveAll(parent)
		t.Fatalf("starting Chrome: %v", err)
	}
	c := &Chrome{Dir: dir, PID: leader.Pid(), leader: leader, cmd: cmd}
	t.Cleanup(func() {
		if c.socketDir == "" {
			c.socketDir = SocketDir(c.Dir)
		}
		c.Stop()
		// A Chrome that did not shut down through Browser.close leaves this
		// directory behind.
		RemoveSocketDir(t, c.socketDir)
		// A helper process that was killed with the group can still be
		// on its way out, so the removal is tried a few times.
		removeErr := os.RemoveAll(parent)
		for i := 0; removeErr != nil && i < 20; i++ {
			time.Sleep(100 * time.Millisecond)
			removeErr = os.RemoveAll(parent)
		}
		if c.Port != 0 {
			if conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(c.Port)), 500*time.Millisecond); err == nil {
				_ = conn.Close()
				t.Errorf("port %d still listens after Chrome pid %d exited", c.Port, c.PID)
			}
		}
		if removeErr != nil {
			t.Errorf("removing the profile %s: %v", parent, removeErr)
		}
		t.Logf("headless Chrome pid %d exited, port %d free, profile removed", c.PID, c.Port)
	})

	end := time.Now().Add(readyTimeout)
	for {
		// Chrome writes DevToolsActivePort only for a port it picked itself.
		p, path := port, ""
		if port == 0 {
			p, path, _ = activePort(dir)
		}
		if p != 0 && ListenerPID(p) == c.PID {
			c.Port, c.WebSocketPath = p, path
			c.socketDir = SocketDir(dir)
			t.Logf("started headless Chrome pid %d on port %d", c.PID, p)
			return c
		}
		select {
		case <-c.leader.Exited():
			t.Fatalf("Chrome pid %d exited before it listened", c.PID)
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(end) {
			t.Fatalf("Chrome pid %d did not listen on 127.0.0.1 within %s", c.PID, readyTimeout)
		}
	}
}

// Stop ends Chrome: SIGTERM, and when Chrome has not exited 10s later, or once
// it has, a kill of what is left of its process group, so that no helper
// process still writes into the profile when it is removed; then Chrome is
// reaped. It is safe to call more than once: once Chrome is reaped it does
// nothing, since its id may name another process by then.
func (c *Chrome) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd.ProcessState != nil {
		return
	}
	select {
	case <-c.leader.Exited():
	default:
		c.leader.Signal(unix.SIGTERM)
		select {
		case <-c.leader.Exited():
		case <-time.After(stopTimeout):
		}
	}
	c.leader.Stop(groupGrace)
}

// Kill kills Chrome and its process group at once and reaps Chrome, as a crash
// would end it. Once Chrome is reaped it does nothing.
func (c *Chrome) Kill() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd.ProcessState == nil {
		c.leader.Stop(groupGrace)
	}
}

// SocketDir returns the directory that the Chrome running on profileDir keeps
// its SingletonSocket in: the directory of the target of the profile's
// SingletonSocket symbolic link. It returns "" when there is no such link.
func SocketDir(profileDir string) string {
	target, err := os.Readlink(filepath.Join(profileDir, "SingletonSocket"))
	if err != nil || !filepath.IsAbs(target) {
		return ""
	}
	return filepath.Dir(target)
}

// socketDirName is the name Chrome gives the directory of its SingletonSocket.
var socketDirName = regexp.MustCompile(`^com\.google\.Chrome\.[A-Za-z0-9]{6}$`)

// RemoveSocketDir removes dir, a directory that SocketDir read from a profile
// the test created, once its Chrome is gone, when Chrome left it behind, as it
// does after SIGTERM or a kill. It removes only that directory, and only when
// it is itself a directory, not a symbolic link, lies directly under $TMPDIR,
// has Chrome's name for it and holds nothing but SingletonSocket and
// SingletonCookie. An empty dir is no error.
func RemoveSocketDir(t testing.TB, dir string) {
	t.Helper()
	if dir == "" {
		return
	}
	// Lstat does not follow a symbolic link, so a link named like a socket
	// directory is refused here instead of having its target's entries
	// removed.
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return
	case err != nil:
		t.Errorf("not removing %s: %v", dir, err)
		return
	case !fi.IsDir():
		t.Errorf("not removing %s: it is not a directory itself (%s)", dir, fi.Mode().Type())
		return
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	tmp, terr := filepath.EvalSymlinks(filepath.Clean(os.TempDir()))
	if err != nil || terr != nil || parent != tmp || !socketDirName.MatchString(filepath.Base(dir)) {
		t.Errorf("not removing %s: it is not a Chrome socket directory directly under $TMPDIR (%s)", dir, os.TempDir())
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Errorf("reading %s: %v", dir, err)
		return
	}
	for _, e := range entries {
		if n := e.Name(); n != "SingletonSocket" && n != "SingletonCookie" {
			t.Errorf("not removing %s: it holds %q besides Chrome's singleton entries", dir, n)
			return
		}
	}
	for _, e := range entries {
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			t.Errorf("removing %s: %v", filepath.Join(dir, e.Name()), err)
			return
		}
	}
	if err := os.Remove(dir); err != nil {
		t.Errorf("removing %s: %v", dir, err)
	}
}

// FreePort returns a port on 127.0.0.1 that the operating system just handed
// out and that nothing listens on any more. It is for tests that need a port
// on a command line before the process that uses it starts.
func FreePort(t testing.TB) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return port
}

// activePort reads the DevToolsActivePort file in dir: the port on the first
// line and the browser's websocket path on the second.
func activePort(dir string) (port int, path string, ok bool) {
	f, err := os.Open(filepath.Join(dir, "DevToolsActivePort"))
	if err != nil {
		return 0, "", false
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	var lines []string
	for sc.Scan() {
		lines = append(lines, strings.TrimSpace(sc.Text()))
	}
	if sc.Err() != nil || len(lines) < 2 {
		return 0, "", false
	}
	port, err = strconv.Atoi(lines[0])
	if err != nil || port <= 0 || !strings.HasPrefix(lines[1], "/devtools/browser/") {
		return 0, "", false
	}
	return port, lines[1], true
}

// ListenerPID returns the single process id that lsof reports listening on
// the TCP port, or 0.
func ListenerPID(port int) int {
	out, err := exec.Command(lsofPath, "-nP", "-iTCP:"+strconv.Itoa(port), "-sTCP:LISTEN", "-t").Output()
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(out))
	if len(fields) != 1 {
		return 0
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0
	}
	return pid
}
