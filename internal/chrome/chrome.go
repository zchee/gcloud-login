// Package chrome finds or starts the dedicated Chrome that the login runs in,
// proves that the Chrome behind the debug port is that instance, and closes it.
//
// A debug port on a signed-in profile lets every local process act as the
// user, and a 200 from /json/version does not say which Chrome answers: a
// second launch with the same profile is absorbed by the running instance, and
// a Chrome whose IPv4 port is taken binds [::1] silently. So the identity is
// read from the browser's own command line, the executable from the operating
// system, and the port the user's everyday Chrome uses for approval-mode
// debugging is never dialled.
package chrome

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chromedp/cdproto"
	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/systeminfo"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
	"golang.org/x/sys/unix"

	"github.com/zchee/gcloud-auth-automation/internal/diag"
	"github.com/zchee/gcloud-auth-automation/internal/proc"
)

const (
	// DefaultBinary is the Chrome executable on macOS.
	DefaultBinary = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	// ForbiddenPort is the port of the everyday Chrome's approval-mode
	// debugging. The program never uses it.
	ForbiddenPort = 9222

	startTimeout = 20 * time.Second
	// closeTimeout covers asking Chrome to quit, waiting for its main process
	// to exit and waiting for the rest of its process group to be gone. A
	// Chrome that gets Browser.close exits in about a second, headed or
	// headless, with its helpers already gone; after SIGTERM its renderers
	// can outlive the main process by seconds.
	closeTimeout = 10 * time.Second
	// killGrace bounds the wait for the members of Chrome's group after the
	// group was killed, so that a helper stuck in the kernel cannot hold up
	// the end of the run.
	killGrace = 2 * time.Second
	// groupPoll is how often the members of Chrome's group are read while
	// Close waits for them.
	groupPoll   = 20 * time.Millisecond
	callTimeout = 10 * time.Second
	dialTimeout = 500 * time.Millisecond
	maxVersion  = 64 << 10

	lsofPath = "/usr/sbin/lsof"
	psPath   = "/bin/ps"
	// helperAttempts bounds the runs of one lsof or ps check whose process a
	// SIGINT ended; see helperOutput.
	helperAttempts = 3
)

// Reasons for which the program does not use a Chrome. Their texts hold no
// value read from the listener.
var (
	ErrForbiddenPort  = errors.New("port 9222 belongs to the everyday Chrome and is never used")
	ErrPortRange      = errors.New("the port is outside 1-65535")
	ErrIPv6Only       = errors.New("something listens on [::1] only at the port; that is not the dedicated Chrome")
	ErrNotDevTools    = errors.New("something listens on the port that does not answer like a Chrome debug endpoint")
	ErrWebSocketURL   = errors.New("the debug endpoint names a websocket address other than its own port")
	ErrNotDedicated   = errors.New("the Chrome on the port was not started with the configured profile directory and port")
	ErrListenerPID    = errors.New("cannot tell which single process listens on the port")
	ErrExitedAtOnce   = errors.New("the started Chrome exited at once and the debug port never answered; the profile directory is in use by a Chrome started without the debug port, quit that Chrome first")
	ErrStartTimeout   = errors.New("the started Chrome did not answer on the debug port within 20s")
	ErrNotStarted     = errors.New("this run did not start the Chrome")
	ErrNotOwned       = errors.New("the process that listens on the debug port is not the Chrome this run started; the start was absorbed by a running Chrome or the port is someone else's")
	ErrUnsafeSelfPath = errors.New("the program path contains a character that cannot be passed through BROWSER")
	ErrWatch          = errors.New("cannot watch the started Chrome for its exit, so it was stopped again")
)

// Config says which Chrome is the dedicated one and how to start it.
type Config struct {
	// Binary is the Chrome executable.
	Binary string
	// UserDataDir is the absolute profile directory.
	UserDataDir string
	// ProfileDirectory is passed as --profile-directory when not empty.
	ProfileDirectory string
	// Port is the remote debugging port on 127.0.0.1.
	Port int
	// Logf receives chromedp's own log and error lines. It is called with a
	// constant format string from chromedp and must not format the
	// arguments, which can hold raw protocol messages.
	Logf func(format string)
	// Headless starts Chrome with --headless, without a window. It applies
	// only to a Chrome that Ensure starts; a Chrome that already runs keeps
	// the mode it was started in, which Browser.Headless reports. Such a
	// Chrome also gets --user-agent with the user agent a Chrome of the same
	// major version has with a window, when its version can be read; see
	// HeadfulUserAgent.
	Headless bool

	// extraArgs are further switches for a Chrome that start launches. Only
	// the tests of this package set them; the program itself never passes
	// any.
	extraArgs []string
}

// Browser is a connection to the verified dedicated Chrome.
type Browser struct {
	ctx     context.Context
	cancel  context.CancelFunc
	started bool
	// headless is true when the verified command line of the browser holds a
	// --headless switch, and headful when it also holds a --user-agent
	// switch whose value does not say Headless.
	headless bool
	headful  bool
	// leader is the Chrome this run started; it signals Chrome and its
	// process group and reaps Chrome after the last signal.
	leader *proc.Leader
	// port and ws are the debug port and the verified websocket address of a
	// Chrome this run started; Close sends Browser.close there.
	port int
	ws   string

	// closeMu, closed, graceful, termReason and closeErr make Close run
	// once; a later call returns the first result and sends nothing.
	// requestClose sets termReason while Close holds closeMu.
	closeMu    sync.Mutex
	closed     bool
	graceful   bool
	termReason string
	closeErr   error
}

// CheckPort returns an error for a port the program must not use.
func CheckPort(port int) error {
	switch {
	case port == ForbiddenPort:
		return ErrForbiddenPort
	case port < 1 || port > 65535:
		return ErrPortRange
	}
	return nil
}

// Ensure returns the dedicated Chrome. When something listens on the port it
// must be that Chrome; otherwise Ensure starts it. Any error means that no
// Chrome is used and that a Chrome this call started has been stopped again.
func Ensure(ctx context.Context, cfg Config) (*Browser, error) {
	if err := CheckPort(cfg.Port); err != nil {
		return nil, err
	}
	v4, v6 := listening(ctx, cfg.Port)
	switch {
	case v4:
		return Attach(ctx, cfg)
	case v6:
		return nil, ErrIPv6Only
	}
	return start(ctx, cfg)
}

// Attach connects to the Chrome that answers on 127.0.0.1 at cfg.Port and
// verifies that it is the dedicated instance. It never starts a browser.
func Attach(ctx context.Context, cfg Config) (*Browser, error) {
	if err := CheckPort(cfg.Port); err != nil {
		return nil, err
	}
	b, err := connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := b.verify(ctx, cfg); err != nil {
		b.Release()
		return nil, err
	}
	return b, nil
}

// listening reports whether a TCP connection to the port succeeds on
// 127.0.0.1 and on [::1].
func listening(ctx context.Context, port int) (v4, v6 bool) {
	try := func(network, host string) bool {
		d := net.Dialer{Timeout: dialTimeout}
		c, err := d.DialContext(ctx, network, net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}
	return try("tcp4", "127.0.0.1"), try("tcp6", "::1")
}

// start launches the Chrome binary itself, not through open(1), so that its
// process is known and its flags are not dropped by an instance that runs
// already. It passes only the profile, the port, --no-first-run and, when
// cfg.Headless is set, --headless and the --user-agent of HeadfulUserAgent,
// plus the switches that this package's tests set in cfg.extraArgs. It passes
// no automation switch. Without the user agent a headless Chrome reports itself
// as HeadlessChrome, and Google answers it with its lite sign-in pages, which
// skip 2-Step Verification and give a login that gcloud has to confirm again
// before it can use it.
//
// The Chrome counts as started by this run only when the process that
// listens on the port is the process start spawned. That is checked with
// lsof before every HTTP request to the port and once more right before the
// DevTools connection is dialled: a launch that a running Chrome absorbed, or
// a port that someone else took at any point in the meantime, gets no request,
// and nothing but the spawned process and its process group is stopped.
//
// The spawned process is reaped only after the last signal to it or its group,
// so that its id and the group's cannot have been handed to another process
// when a signal goes out. Every failure path stops the group and then reaps.
func start(ctx context.Context, cfg Config) (*Browser, error) {
	args := slices.Clone(cfg.extraArgs)
	if cfg.Headless {
		args = append(args, "--headless")
		// Without a version the Chrome keeps its own user agent, which
		// Browser.HeadfulUserAgent then reports.
		if ua, err := HeadfulUserAgent(ctx, cfg.Binary); err == nil {
			args = append(args, "--user-agent="+ua)
		}
	}
	args = append(args, "--user-data-dir="+cfg.UserDataDir)
	if cfg.ProfileDirectory != "" {
		args = append(args, "--profile-directory="+cfg.ProfileDirectory)
	}
	args = append(args, "--remote-debugging-port="+strconv.Itoa(cfg.Port), "--no-first-run")
	cmd := exec.Command(cfg.Binary, args...)
	// Chrome's own output is not shown: it prints the websocket address of
	// the debug port. Its own process group, which proc.Start creates, keeps
	// the terminal's Ctrl-C away from it, so that the program decides when it
	// closes.
	leader, err := proc.Start(cmd)
	switch {
	case errors.Is(err, proc.ErrWatch):
		return nil, ErrWatch
	case err != nil:
		return nil, fmt.Errorf("cannot start Chrome: %w", err)
	}
	exited := leader.Exited()
	stop := func() { leader.Stop(killGrace) }

	deadline := time.Now().Add(startTimeout)
	var ws string
	for {
		if v4, _ := listening(ctx, cfg.Port); v4 {
			// Checked before every request, not once: between two attempts the
			// spawned process can give the port up and another one can take it.
			if err := owned(ctx, cfg.Port, leader.Pid()); err != nil {
				stop()
				return nil, err
			}
			var err error
			if ws, err = readVersion(ctx, cfg.Port); err == nil {
				break
			}
		}
		select {
		case <-exited:
			// What the exited process started in its group is ended too.
			stop()
			if leader.Err() != nil {
				// The process did not exit: the wait for its exit failed
				// and its group was killed.
				return nil, ErrWatch
			}
			return nil, ErrExitedAtOnce
		case <-ctx.Done():
			stop()
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			stop()
			return nil, ErrStartTimeout
		}
	}

	// chromedp dials the websocket at the first call, in verify, so the
	// listener is checked once more right before that.
	if err := owned(ctx, cfg.Port, leader.Pid()); err != nil {
		stop()
		return nil, err
	}
	b := newBrowser(ctx, cfg, ws)
	b.started, b.leader, b.port, b.ws = true, leader, cfg.Port, ws
	if err := b.verify(ctx, cfg); err != nil {
		// The Chrome on the port is not proven to be this one, so it gets
		// no command; only the started process is stopped.
		b.Release()
		stop()
		return nil, err
	}
	return b, nil
}

// owned returns nil when the single process that listens on the TCP port is
// pid, ctx.Err() when ctx ended, and ErrNotOwned otherwise.
func owned(ctx context.Context, port, pid int) error {
	got, err := listenerPID(ctx, port)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || got != pid {
		return ErrNotOwned
	}
	return nil
}

// readVersion reads /json/version on 127.0.0.1 and returns the websocket
// address of the browser, which must be on the same host and port.
func readVersion(ctx context.Context, port int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(port))+"/json/version", nil)
	if err != nil {
		return "", diag.Wrap("cannot build the /json/version request", err)
	}
	client := &http.Client{
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", diag.Wrap("cannot read /json/version", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", ErrNotDevTools
	}
	var v struct {
		Browser string `json:"Browser"`
		WS      string `json:"webSocketDebuggerUrl"`
	}
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, maxVersion), &v); err != nil || v.Browser == "" {
		return "", ErrNotDevTools
	}
	if !ownWebSocket(v.WS, port) {
		return "", ErrWebSocketURL
	}
	return v.WS, nil
}

// ownWebSocket reports whether raw is a complete browser websocket address on
// the literal loopback IP 127.0.0.1 at port, written exactly as url.URL.String
// writes it back. chromedp's allocator looks the address up again, with a
// request to /json/version of whoever holds the port at that moment, only for
// a bare debugging-port address such as ws://127.0.0.1:9333/. An address with
// /devtools/browser/ in its path and a literal IP host it parses, writes back
// and dials as it is; the last condition makes that write-back a no-op, which
// an upper-case scheme, an empty fragment or a path character that needs
// escaping would not be. So chromedp dials exactly the address accepted here,
// and the listener cannot point it at another port.
func ownWebSocket(raw string, port int) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "ws" && u.User == nil &&
		u.Host == net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) &&
		strings.HasPrefix(u.EscapedPath(), "/devtools/browser/") &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" &&
		u.String() == raw
}

// connect reads the websocket address from the port and prepares a
// browser-level DevTools connection to it.
func connect(ctx context.Context, cfg Config) (*Browser, error) {
	ws, err := readVersion(ctx, cfg.Port)
	if err != nil {
		return nil, err
	}
	return newBrowser(ctx, cfg, ws), nil
}

// newBrowser prepares a browser-level DevTools connection to the websocket
// address ws; chromedp dials it at the first call. ws must be an address that
// ownWebSocket accepted: the allocator dials such an address as it is, while
// for a bare debugging-port address it would ask /json/version again and dial
// whatever the listener on the port names at that moment. The connection does
// not end with ctx, so that the Chrome step after the login can still use it;
// Release ends it.
func newBrowser(ctx context.Context, cfg Config, ws string) *Browser {
	logf := func(prefix string) func(string, ...any) {
		return func(format string, _ ...any) {
			if cfg.Logf != nil {
				cfg.Logf(prefix + format)
			}
		}
	}
	actx, acancel := remote.NewAllocator(context.WithoutCancel(ctx), ws)
	bctx, bcancel := chromedp.NewContext(actx, chromedp.WithLogf(logf("")), chromedp.WithErrorf(logf("error: ")))
	return &Browser{ctx: bctx, cancel: func() { bcancel(); acancel() }}
}

// verify proves that the browser is the dedicated instance by its command
// line: SystemInfo.getInfo, or, when Chrome leaves that field empty, the
// arguments of the single process that listens on the port, which must also
// run the configured Chrome executable as the operating system reports it.
func (b *Browser) verify(ctx context.Context, cfg Config) error {
	// The first browser-level call binds the connection to b.ctx for the
	// whole run, so it runs on b.ctx itself and only the wait is bounded.
	wctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	info, err := Within(wctx, func() (systeminfo.GetInfoResult, error) {
		return chromedp.CallBrowser(b.ctx, systeminfo.GetInfo, cdp.Empty{})
	})
	if err != nil {
		return diag.Wrap("cannot read the browser's command line over the debug port", err)
	}
	cmdline := info.CommandLine
	if cmdline == "" {
		pid, err := listenerPID(ctx, cfg.Port)
		if err != nil {
			return err
		}
		if !runsExecutable(ctx, pid, cfg.Binary) {
			return ErrNotDedicated
		}
		if cmdline, err = commandLine(ctx, pid); err != nil {
			return err
		}
	}
	if !Matches(cmdline, cfg.UserDataDir, cfg.Port) {
		return ErrNotDedicated
	}
	b.headless = HasSwitch(cmdline, "headless")
	ua, ok := lastSwitch(cmdline, "user-agent")
	b.headful = b.headless && ok && ua != "" && !strings.Contains(ua, "Headless")
	return nil
}

// uaTemplate is the user agent of Chrome with a window on macOS, where the
// reduced user agent fixes everything but the major version.
const uaTemplate = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36"

// chromeVersion matches the version that `chrome --version` prints, such as
// "Google Chrome 159.0.8154.59".
var chromeVersion = regexp.MustCompile(`\b(\d+)\.\d+\.\d+\.\d+\b`)

// HeadfulUserAgent returns the user agent that the Chrome executable binary
// has with a window, built from the major version that `binary --version`
// prints. A headless Chrome differs from it only in saying HeadlessChrome
// instead of Chrome; its client hints name Google Chrome either way.
func HeadfulUserAgent(ctx context.Context, binary string) (string, error) {
	vctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	cmd := exec.CommandContext(vctx, binary, "--version")
	// Its own process group keeps the terminal's Ctrl-C away from it, as
	// for the helpers. An executable that starts a browser instead of
	// printing its version is stopped with everything it started in that
	// group when the time is up, and the wait for its output ends then too.
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return unix.Kill(-cmd.Process.Pid, unix.SIGKILL) }
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", diag.Wrap("cannot read the Chrome version", err)
	}
	return userAgentFor(string(out))
}

// userAgentFor returns uaTemplate for the major version in the output of
// `chrome --version`.
func userAgentFor(version string) (string, error) {
	m := chromeVersion.FindStringSubmatch(version)
	if m == nil {
		return "", errors.New("no version in the output of --version")
	}
	major, err := strconv.Atoi(m[1])
	if err != nil || major <= 0 {
		return "", errors.New("no version in the output of --version")
	}
	return fmt.Sprintf(uaTemplate, major), nil
}

// helper returns the command that runs name, lsof or ps, for a check of the
// process on the port; tests replace it with a stand-in. The helper gets a
// process group of its own. A Ctrl-C at the terminal goes to every process of
// the terminal's foreground group, which the program and the processes it
// starts belong to; the program takes every later Ctrl-C and goes on with its
// cleanup, but a helper in that group would be ended by it and fail its check,
// and a failed check before Browser.close means SIGTERM for Chrome instead.
var helper = func(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	return cmd
}

// helperOutput runs the helper name with args and returns its standard
// output. The helper leaves the terminal's group only after the fork, when the
// child process calls setpgid itself, and a SIGINT that reaches the group
// before that is held while the child blocks signals and ends it once it
// unblocks them. So a run that SIGINT ended is repeated while ctx has not
// ended, up to helperAttempts runs in all. Any other failure, such as lsof's
// exit status 1 when no process matches, a start that failed or an ended ctx,
// is returned at once.
func helperOutput(ctx context.Context, name string, args ...string) (out []byte, err error) {
	for range helperAttempts {
		out, err = helper(ctx, name, args...).Output()
		ee, ok := errors.AsType[*exec.ExitError](err)
		if ctx.Err() != nil || !ok {
			break
		}
		if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGINT {
			break
		}
	}
	return out, err
}

// listenerPID returns the id of the single process that listens on the TCP
// port.
func listenerPID(ctx context.Context, port int) (int, error) {
	out, err := helperOutput(ctx, lsofPath, "-nP", "-iTCP:"+strconv.Itoa(port), "-sTCP:LISTEN", "-t")
	if err != nil {
		return 0, fmt.Errorf("%w: lsof: %w", ErrListenerPID, err)
	}
	pids := map[string]bool{}
	for f := range strings.FieldsSeq(string(out)) {
		pids[f] = true
	}
	if len(pids) != 1 {
		return 0, ErrListenerPID
	}
	for p := range pids {
		if pid, err := strconv.Atoi(p); err == nil && pid > 0 {
			return pid, nil
		}
	}
	return 0, ErrListenerPID
}

// commandLine returns the arguments of the process pid. The result is
// compared, never printed.
func commandLine(ctx context.Context, pid int) (string, error) {
	// -ww: never cut the line at a terminal width.
	cmd, err := helperOutput(ctx, psPath, "-ww", "-o", "command=", "-p", strconv.Itoa(pid))
	if err != nil {
		return "", fmt.Errorf("%w: ps: %w", ErrListenerPID, err)
	}
	return strings.TrimSpace(string(cmd)), nil
}

// executablePath returns the path of the executable that the process pid
// runs, as the kernel reports it: the first txt entry that lsof lists for the
// process. Unlike argv[0], which ps shows, a process cannot choose it.
func executablePath(ctx context.Context, pid int) (string, error) {
	out, err := helperOutput(ctx, lsofPath, "-a", "-p", strconv.Itoa(pid), "-d", "txt", "-Fn")
	if err != nil {
		return "", fmt.Errorf("lsof: %w", err)
	}
	for line := range strings.Lines(string(out)) {
		if path, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "n"); ok && path != "" {
			return path, nil
		}
	}
	return "", errors.New("lsof listed no executable")
}

// runsExecutable reports whether the process pid runs the executable binary.
// Both paths are compared after their symbolic links are resolved; a path that
// cannot be resolved or read counts as another executable.
func runsExecutable(ctx context.Context, pid int, binary string) bool {
	if binary == "" {
		return false
	}
	exe, err := executablePath(ctx, pid)
	if err != nil {
		return false
	}
	got, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return false
	}
	want, err := filepath.EvalSymlinks(binary)
	return err == nil && got == want
}

// Matches reports whether a Chrome command line names userDataDir and port
// as the last --user-data-dir and --remote-debugging-port switches, which are
// the ones Chrome uses.
//
// Chrome joins its arguments with single spaces and quotes none of them, both
// in SystemInfo.getInfo and as ps(1) shows them. So a value may contain
// spaces, and it ends where the next switch (" --") begins or at the end of
// the line. Quotes are part of the value. Both directories are compared after
// lexical cleaning only; no symbolic link is resolved.
func Matches(cmdline, userDataDir string, port int) bool {
	dir, ok := lastSwitch(cmdline, "user-data-dir")
	if !ok || userDataDir == "" || filepath.Clean(dir) != filepath.Clean(userDataDir) {
		return false
	}
	p, ok := lastSwitch(cmdline, "remote-debugging-port")
	return ok && p == strconv.Itoa(port)
}

// HasSwitch reports whether cmdline holds the switch name, with or without a
// value, written with "--" or with the single "-" that Chrome accepts as well.
// A switch starts the line or follows a space. Both sources of the command
// line join the arguments with spaces, so a value that itself holds " --name"
// or " -name", such as a profile directory, also counts as the switch: the
// check errs toward finding the switch, never toward missing it.
func HasSwitch(cmdline, name string) bool {
	key := "-" + name
	for i := 0; i < len(cmdline); {
		j := strings.Index(cmdline[i:], key)
		if j < 0 {
			return false
		}
		at, end := i+j, i+j+len(key)
		start := at
		if start > 0 && cmdline[start-1] == '-' {
			start--
		}
		if (start == 0 || cmdline[start-1] == ' ') && (end == len(cmdline) || cmdline[end] == ' ' || cmdline[end] == '=') {
			return true
		}
		i = end
	}
	return false
}

// lastSwitch returns the value of the last "--name=" switch in cmdline. A
// switch starts the line or follows a space.
func lastSwitch(cmdline, name string) (string, bool) {
	key := "--" + name + "="
	var (
		val   string
		found bool
	)
	for i := 0; i < len(cmdline); {
		j := strings.Index(cmdline[i:], key)
		if j < 0 {
			break
		}
		at := i + j
		if at == 0 || cmdline[at-1] == ' ' {
			rest := cmdline[at+len(key):]
			if end := strings.Index(rest, " --"); end >= 0 {
				rest = rest[:end]
			}
			val, found = rest, true
		}
		i = at + len(key)
	}
	return val, found
}

// BrowserValue returns the BROWSER value with which gcloud's Python runs
// `<self> open <url>`: the double-quoted path, "open" and "%s".
//
// Python's webbrowser splits BROWSER at ':' into alternatives, splits each
// with shlex, and replaces "%s" in every argument with the URL. Inside double
// quotes shlex treats only '"' and '\' specially. So a path with '"', '\', ':',
// '%' or a control character is refused instead of escaped.
func BrowserValue(self string) (string, error) {
	if self == "" || !filepath.IsAbs(self) || strings.ContainsAny(self, "\"\\:%") ||
		strings.ContainsFunc(self, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", ErrUnsafeSelfPath
	}
	return `"` + self + `" open %s`, nil
}

// Context returns the browser-level chromedp context. Use it only with
// chromedp.CallBrowser and chromedp.Targets; any other action on it would open
// a new tab.
func (b *Browser) Context() context.Context {
	return b.ctx
}

// Started reports whether this run started the Chrome.
func (b *Browser) Started() bool {
	return b.started
}

// Headless reports whether the Chrome runs without a window, as its verified
// command line says.
func (b *Browser) Headless() bool {
	return b.headless
}

// HeadfulUserAgent reports whether a headless Chrome was started with a user
// agent that does not say Headless, as its verified command line says, so
// that Google serves it its regular sign-in pages.
func (b *Browser) HeadfulUserAgent() bool {
	return b.headful
}

// Ended reports whether this run started the Chrome and has seen it end: its
// exit was observed, or the watch on its exit was lost and its process group
// was killed then. Close still has to reap it.
func (b *Browser) Ended() bool {
	if !b.started {
		return false
	}
	select {
	case <-b.leader.Exited():
		return true
	default:
		return false
	}
}

// CloseTab closes the tab id.
func (b *Browser) CloseTab(ctx context.Context, id target.ID) error {
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if _, err := Within(cctx, func() (cdp.Empty, error) {
		return chromedp.CallBrowser(b.ctx, target.CloseTarget, target.CloseTargetParams{TargetID: id})
	}); err != nil {
		return diag.Wrap("cannot close the tab", err)
	}
	return nil
}

// Close closes a Chrome that this run started. It first drops the DevTools
// connection. Then, within one deadline 10s from that point, it asks Chrome
// to quit, unless it has already seen Chrome exit, waits for the main process
// to exit and waits until no other process of Chrome's process group runs.
// When the deadline passes first, it kills the group and the main process and
// waits for the main process and, up to 2s, for the rest of the group. Then it
// reaps the main process, after which nothing is signalled. It reports
// whether Chrome exited without the kill: the main process exited by itself
// and no member of its group had to be killed. A kill whose members are not
// gone after the 2s is reported the same way, as not graceful. When the wait
// for Chrome's exit failed, Chrome's group was killed then; Close reports
// that as not graceful, with an error. When the last read of Chrome's process
// group failed, the group was killed at the deadline as for a member that
// still ran; Close reports that as not graceful, with the error of that read.
//
// termReason tells how Chrome was asked to quit. It is empty when Close sent
// no SIGTERM: Chrome got Browser.close, had already quit by itself, or the
// deadline passed while Browser.close was being sent. Otherwise Close sent
// SIGTERM because Browser.close could not be sent or Chrome refused it, and
// termReason says why: the step that failed and the Go type of its error, as
// diag.Wrap writes them, without a message of the error itself.
//
// Close runs once; a later call returns the first result and sends nothing.
// See requestClose for how Chrome is asked.
func (b *Browser) Close(ctx context.Context) (graceful bool, termReason string, err error) {
	if !b.started {
		return false, "", ErrNotStarted
	}
	b.closeMu.Lock()
	defer b.closeMu.Unlock()
	if b.closed {
		return b.graceful, b.termReason, b.closeErr
	}
	b.closed = true
	// The chromedp connection is no longer needed, and it is dropped before
	// Chrome goes away rather than lost under chromedp's feet.
	b.Release()
	b.graceful, b.closeErr = b.closeWithin(ctx, closeTimeout, b.leader.Exited(), b.leader.Err, func() { b.leader.KillGroup() })
	return b.graceful, b.termReason, b.closeErr
}

// closeWithin is Close with the grace deadline d. exited is the leader's exit,
// watchErr reports a failed wait for it and kill kills the leader's group;
// tests pass an exit that closes late, as when the goroutine that observes it
// is not scheduled in time, a failure of the wait, and a kill that tells them
// when it was sent.
func (b *Browser) closeWithin(ctx context.Context, d time.Duration, exited <-chan struct{}, watchErr func() error, kill func()) (bool, error) {
	l := b.leader
	request := func(ctx context.Context) {
		select {
		case <-exited:
			// Chrome has quit by itself: there is nothing to ask.
		default:
			b.requestClose(ctx)
		}
	}
	graceful := stopWithin(ctx, d, request, exited, l.Settled, kill)
	if !graceful {
		gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killGrace)
		l.AwaitGroup(gctx)
		cancel()
	}
	l.Reap()
	if err := watchErr(); err != nil {
		return false, diag.Wrap("lost the watch on the started Chrome's exit, so it was killed", err)
	}
	if err := l.GroupErr(); err != nil {
		return false, diag.Wrap("cannot read the started Chrome's process group, so it was killed", err)
	}
	return graceful, nil
}

// requestClose asks the started Chrome to quit with Browser.close, which
// shuts Chrome down as quitting from its menu does: Chrome ends its helper
// processes, removes its Singleton entries and exits. chromedp sends that
// command only from chromedp.Cancel and only to a browser that its own
// allocator launched; on the connection newBrowser makes it refuses the
// command without sending it. So the command goes over a websocket connection
// of its own to the address start verified, and only while the started
// process still holds the port.
//
// When the command cannot be sent or Chrome refuses it, Chrome gets SIGTERM
// instead, and the error of sendClose becomes the termReason that Close
// returns. On SIGTERM Chrome exits within tens of milliseconds and records the
// session as ended in its Preferences, but it leaves SingletonLock,
// SingletonSocket and SingletonCookie in the profile directory and a
// com.google.Chrome.* directory under $TMPDIR, and its renderers can outlive
// the main process by seconds; Close waits for them. The signal goes to the
// unreaped main process, whose id is still its own.
func (b *Browser) requestClose(ctx context.Context) {
	// Within returns when ctx ends even if closing the connection waits on a
	// peer that stopped reading.
	if _, err := Within(ctx, func() (struct{}, error) { return struct{}{}, b.sendClose(ctx) }); err != nil && ctx.Err() == nil {
		b.leader.Signal(unix.SIGTERM)
		b.termReason = err.Error()
	}
}

// sendClose writes Browser.close on a new connection to b.ws and waits for the
// answer until ctx ends. It returns an error when the command was not written
// or Chrome answered it with an error: a diag.Error that names the step, since
// its text goes into the summary and the cause of a failed dial can quote the
// websocket address. A connection that drops before the answer counts as sent:
// Chrome may close it while it quits.
//
// The ownership check is a snapshot taken before the dial, not tied to the
// connection. That is enough here: the address dialled is the browser
// websocket address read from the started process at start, the command
// carries nothing secret, and the worst case is Browser.close reaching
// another listener on that loopback port.
func (b *Browser) sendClose(ctx context.Context) error {
	if err := owned(ctx, b.port, b.leader.Pid()); err != nil {
		return diag.Wrap("cannot confirm that the started Chrome holds the debug port", err)
	}
	conn, err := remote.DialContext(ctx, b.ws)
	if err != nil {
		return diag.Wrap("cannot connect to send Browser.close", err)
	}
	// Read does not take ctx into account; closing the connection ends it.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		stop()
		_ = conn.Close()
	}()
	const id = 1
	if err := conn.Write(ctx, &cdproto.Message{ID: id, Method: browser.CommandClose}); err != nil {
		return diag.Wrap("cannot send Browser.close", err)
	}
	for {
		var msg cdproto.Message
		if err := conn.Read(ctx, &msg); err != nil {
			return nil
		}
		if msg.ID != id {
			continue
		}
		if msg.Error != nil {
			return diag.Wrap("Chrome refused Browser.close", msg.Error)
		}
		return nil
	}
}

// stopWithin runs request and then waits until exited has closed and settled
// reports that no other process of the group runs, all within one deadline d
// from the call; request must return when its context ends. When the
// deadline passes first it calls kill and waits for exited. It reports
// whether exited closed and the group settled without the kill.
func stopWithin(ctx context.Context, d time.Duration, request func(context.Context), exited <-chan struct{}, settled func() bool, kill func()) bool {
	cctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	request(cctx)
	done := func() bool {
		select {
		case <-exited:
			return settled()
		default:
			return false
		}
	}
	select {
	case <-exited:
	case <-cctx.Done():
	}
	t := time.NewTicker(groupPoll)
	defer t.Stop()
	for !done() {
		select {
		case <-cctx.Done():
			// One last look, so that an exit and an empty group that came
			// with the deadline are not taken for a hang. A member that the
			// kernel reports as in exit counts as gone here too, as at every
			// sample: SIGKILL can do nothing more to a process already in
			// exit.
			if done() {
				return true
			}
			kill()
			<-exited
			return false
		case <-t.C:
		}
	}
	return true
}

// Release drops the DevTools connection and leaves Chrome as it is.
func (b *Browser) Release() {
	b.cancel()
}

// Within runs fn on its own goroutine and returns its result, or ctx.Err() as
// soon as ctx ends. It bounds a chromedp call that has to run on a context
// without a deadline, because the first call on a chromedp context binds that
// context for the whole run. After ctx ends, fn keeps running until the
// chromedp context is cancelled; its result is then dropped.
func Within[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := fn()
		ch <- result{v, err}
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}
