package chrome

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/systeminfo"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
	gocmp "github.com/google/go-cmp/cmp"

	"github.com/zchee/gcloud-auth-automation/internal/chrometest"
	"github.com/zchee/gcloud-auth-automation/internal/proc"
)

// The test binary also stands in for the Chrome executable that start
// launches; it never is a browser. fakeChromeEnv selects what it does:
// "self" listens on the debug port in its own process and answers
// /json/version; "foreign" starts another process that does so and then
// waits, like a launch whose port belongs to someone else; "handover" listens
// itself, and on the first request gives the port to another process before
// it answers 404, then stays alive; "group" ignores SIGTERM, starts a child in
// its own process group, writes the child's process id to fakePIDEnv and
// waits; "term" ignores SIGTERM, prints "ready" once it does and "term" for
// every SIGTERM it gets, and waits; "idle" waits.
// Every HTTP request a listener gets is noted in the file named by
// fakeMarkerEnv, and the foreign listener writes its process id to fakePIDEnv
// once it listens.
//
// A listener ("listener" mode, which the other modes and the tests' stand-in
// scripts start) is not a child of the test, so the test never signals it.
// It holds the FIFO named by holdEnv open for reading and exits once that
// FIFO has no writer left, that is once the test closed its end or ended.
const (
	fakeChromeEnv = "GCLOUD_LOGIN_TEST_FAKE_CHROME"
	fakeMarkerEnv = "GCLOUD_LOGIN_TEST_MARKER"
	fakePIDEnv    = "GCLOUD_LOGIN_TEST_PIDFILE"
	holdEnv       = "GCLOUD_LOGIN_TEST_HOLD"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeChromeEnv); mode != "" {
		os.Exit(fakeChrome(mode))
	}
	if profile := os.Getenv(closerEnv); profile != "" {
		os.Exit(closer(profile))
	}
	if mode := os.Getenv(helperStandInEnv); mode != "" {
		os.Exit(helperStandIn(mode))
	}
	os.Exit(m.Run())
}

func fakeChrome(mode string) int {
	port := ""
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, "--remote-debugging-port="); ok {
			port = v
		}
	}
	switch mode {
	case "self", "listener":
		if mode == "listener" && !held() {
			return 7
		}
		ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", port))
		if err != nil {
			return 3
		}
		if mode == "listener" {
			if err := os.WriteFile(os.Getenv(fakePIDEnv), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
				return 4
			}
		}
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			noteRequest(r)
			_, _ = fmt.Fprintf(w, `{"Browser":"Fake/1","webSocketDebuggerUrl":"ws://127.0.0.1:%s/devtools/browser/fake"}`, port)
		}))
		return 0
	case "handover":
		ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", port))
		if err != nil {
			return 3
		}
		self, err := os.Executable()
		if err != nil {
			return 5
		}
		var once sync.Once
		_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			noteRequest(r)
			once.Do(func() {
				_ = ln.Close()
				cmd := exec.Command(self, os.Args[1:]...)
				cmd.Env = append(os.Environ(), fakeChromeEnv+"=listener", fakeMarkerEnv+"="+os.Getenv(fakeMarkerEnv)+".foreign")
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				if cmd.Start() != nil {
					return
				}
				// The other process writes its id once it listens.
				for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && foreignPID(os.Getenv(fakePIDEnv)) == 0; {
					time.Sleep(20 * time.Millisecond)
				}
			})
			http.NotFound(w, r)
		}))
		// Serve returned because the port was given away; this process stays.
		time.Sleep(time.Minute)
		return 0
	case "group":
		// Like a Chrome that does not quit, it outlives the SIGTERM that
		// Close sends when Browser.close cannot be delivered.
		signal.Ignore(syscall.SIGTERM)
		self, err := os.Executable()
		if err != nil {
			return 5
		}
		cmd := exec.Command(self)
		cmd.Env = append(os.Environ(), fakeChromeEnv+"=idle")
		if err := cmd.Start(); err != nil {
			return 6
		}
		if err := os.WriteFile(os.Getenv(fakePIDEnv), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
			return 4
		}
		time.Sleep(time.Minute)
		return 0
	case "term":
		got := make(chan os.Signal, 1)
		signal.Notify(got, syscall.SIGTERM)
		fmt.Println("ready")
		end := time.After(time.Minute)
		for {
			select {
			case <-got:
				fmt.Println("term")
			case <-end:
				return 0
			}
		}
	case "idle":
		time.Sleep(time.Minute)
		return 0
	case "foreign":
		self, err := os.Executable()
		if err != nil {
			return 5
		}
		cmd := exec.Command(self, os.Args[1:]...)
		cmd.Env = append(os.Environ(), fakeChromeEnv+"=listener")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			return 6
		}
		time.Sleep(time.Minute)
		return 0
	}
	return 2
}

// held opens the FIFO named by holdEnv for reading and ends the process once
// the FIFO reports end of file. It reports whether the FIFO could be opened.
func held() bool {
	path := os.Getenv(holdEnv)
	if path == "" {
		return false
	}
	// O_NONBLOCK keeps the open from waiting for a writer. The reads are
	// made blocking again, so that they return end of file only once no
	// writer is left, at once when there was none.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	if err := syscall.SetNonblock(int(f.Fd()), false); err != nil {
		return false
	}
	go func() {
		_, _ = io.Copy(io.Discard, f)
		os.Exit(0)
	}()
	return true
}

// noteRequest appends the path of r to the file named by fakeMarkerEnv.
func noteRequest(r *http.Request) {
	f, err := os.OpenFile(os.Getenv(fakeMarkerEnv), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f.WriteString(r.URL.Path + "\n")
		_ = f.Close()
	}
}

const (
	chromeBin = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	dedicated = "/Users/someone/.local/state/gcloud-login-chrome"
)

func TestMatches(t *testing.T) {
	tests := map[string]struct {
		cmdline string
		dir     string
		port    int
		want    bool
	}{
		"success: SystemInfo form with the switches Chrome appends": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated + " --profile-directory=Profile 1 --remote-debugging-port=9333 --no-first-run --flag-switches-begin --flag-switches-end",
			dir:     dedicated,
			port:    9333,
			want:    true,
		},
		"success: ps form that ends with the port": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated + " --remote-debugging-port=9333",
			dir:     dedicated,
			port:    9333,
			want:    true,
		},
		"success: directory with spaces": {
			cmdline: chromeBin + " --user-data-dir=/Users/someone/My Profiles/gcloud login --remote-debugging-port=9333 --no-first-run",
			dir:     "/Users/someone/My Profiles/gcloud login",
			port:    9333,
			want:    true,
		},
		"success: trailing slash on the command line is cleaned": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated + "/ --remote-debugging-port=9333",
			dir:     dedicated,
			port:    9333,
			want:    true,
		},
		"success: the last of two directories counts": {
			cmdline: chromeBin + " --user-data-dir=/other --user-data-dir=" + dedicated + " --remote-debugging-port=9333",
			dir:     dedicated,
			port:    9333,
			want:    true,
		},
		"error: wrong directory": {
			cmdline: chromeBin + " --user-data-dir=/Users/someone/Library/Application Support/Google/Chrome --remote-debugging-port=9333",
			dir:     dedicated,
			port:    9333,
		},
		"error: wrong port": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated + " --remote-debugging-port=9334",
			dir:     dedicated,
			port:    9333,
		},
		"error: port that starts with the configured port": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated + " --remote-debugging-port=93330",
			dir:     dedicated,
			port:    9333,
		},
		"error: no port switch": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated,
			dir:     dedicated,
			port:    9333,
		},
		"error: no directory switch": {
			cmdline: chromeBin + " --remote-debugging-port=9333",
			dir:     dedicated,
			port:    9333,
		},
		"error: configured directory is a prefix of the real one": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated + "-other --remote-debugging-port=9333",
			dir:     dedicated,
			port:    9333,
		},
		"error: configured directory is a prefix up to a space": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated + " copy --remote-debugging-port=9333",
			dir:     dedicated,
			port:    9333,
		},
		"error: the last of two directories differs": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated + " --user-data-dir=/other --remote-debugging-port=9333",
			dir:     dedicated,
			port:    9333,
		},
		"error: quotes are part of the value": {
			cmdline: chromeBin + ` --user-data-dir="` + dedicated + `" --remote-debugging-port=9333`,
			dir:     dedicated,
			port:    9333,
		},
		"error: switch name inside another argument": {
			cmdline: chromeBin + " --x--user-data-dir=" + dedicated + " --remote-debugging-port=9333",
			dir:     dedicated,
			port:    9333,
		},
		"error: positional argument after the directory": {
			cmdline: chromeBin + " --remote-debugging-port=9333 --user-data-dir=" + dedicated + " about:blank",
			dir:     dedicated,
			port:    9333,
		},
		"error: empty command line": {
			cmdline: "",
			dir:     dedicated,
			port:    9333,
		},
		"error: empty configured directory": {
			cmdline: chromeBin + " --user-data-dir= --remote-debugging-port=9333",
			dir:     "",
			port:    9333,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := Matches(tt.cmdline, tt.dir, tt.port); got != tt.want {
				t.Errorf("Matches(%q, %q, %d) = %t, want %t", tt.cmdline, tt.dir, tt.port, got, tt.want)
			}
		})
	}
}

// pyShlexSplit models Python's shlex.split(s) (posix mode, whitespace split,
// no comments): whitespace separates words; inside double quotes a backslash
// escapes only '"' and '\'; single quotes take everything literally; outside
// quotes a backslash escapes the next character.
func pyShlexSplit(s string) ([]string, error) {
	var (
		words []string
		cur   strings.Builder
		in    bool // inside a word
	)
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch r {
		case ' ', '\t', '\n', '\r':
			if in {
				words = append(words, cur.String())
				cur.Reset()
				in = false
			}
		case '\\':
			in = true
			if i+1 >= len(rs) {
				return nil, errors.New("no escaped character")
			}
			i++
			cur.WriteRune(rs[i])
		case '\'':
			in = true
			j := i + 1
			for ; j < len(rs) && rs[j] != '\''; j++ {
				cur.WriteRune(rs[j])
			}
			if j >= len(rs) {
				return nil, errors.New("no closing quotation")
			}
			i = j
		case '"':
			in = true
			j := i + 1
			for ; j < len(rs) && rs[j] != '"'; j++ {
				if rs[j] == '\\' && j+1 < len(rs) && (rs[j+1] == '"' || rs[j+1] == '\\') {
					j++
				}
				cur.WriteRune(rs[j])
			}
			if j >= len(rs) {
				return nil, errors.New("no closing quotation")
			}
			i = j
		default:
			in = true
			cur.WriteRune(r)
		}
	}
	if in {
		words = append(words, cur.String())
	}
	return words, nil
}

// pyWebbrowserArgv models what Python's webbrowser runs for BROWSER and url:
// the value is split at ':' (os.pathsep on macOS) into alternatives, the
// alternative that contains "%s" is split with shlex, and "%s" in each
// argument after the first is replaced by the URL.
func pyWebbrowserArgv(browser, url string) ([]string, error) {
	alts := strings.Split(browser, ":")
	if len(alts) != 1 {
		return nil, fmt.Errorf("BROWSER splits into %d alternatives", len(alts))
	}
	if !strings.Contains(alts[0], "%s") {
		return nil, errors.New("no %s in BROWSER")
	}
	words, err := pyShlexSplit(alts[0])
	if err != nil {
		return nil, err
	}
	argv := []string{words[0]}
	for _, w := range words[1:] {
		argv = append(argv, strings.ReplaceAll(w, "%s", url))
	}
	return argv, nil
}

func TestPyShlexSplitModel(t *testing.T) {
	tests := map[string]struct {
		in   string
		want []string
	}{
		"success: double quotes keep spaces": {
			in:   `"/a b/c" open %s`,
			want: []string{"/a b/c", "open", "%s"},
		},
		"success: backslash escapes a quote inside double quotes": {
			in:   `"a\"b" c`,
			want: []string{`a"b`, "c"},
		},
		"success: backslash before another character stays inside double quotes": {
			in:   `"a\nb"`,
			want: []string{`a\nb`},
		},
		"success: single quotes are literal": {
			in:   `'a\b' c`,
			want: []string{`a\b`, "c"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := pyShlexSplit(tt.in)
			if err != nil {
				t.Fatalf("pyShlexSplit(%q): %v", tt.in, err)
			}
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("pyShlexSplit(%q) mismatch (-want +got):\n%s", tt.in, diff)
			}
		})
	}
}

func TestBrowserValue(t *testing.T) {
	const loginURL = "https://accounts.google.com/o/oauth2/auth?response_type=code&state=x%20y"
	tests := map[string]struct {
		self    string
		wantErr error
	}{
		"success: plain path": {
			self: "/Users/someone/go/bin/gcloud-login",
		},
		"success: path with spaces": {
			self: "/Users/someone/My Tools/gcloud login",
		},
		"success: path with a single quote, a dollar and a backtick": {
			self: "/Users/some'one/$HOME/`x`/gcloud-login",
		},
		"success: path with non-ASCII letters": {
			self: "/Users/someone/ツール/gcloud-login",
		},
		"error: double quote": {
			self:    `/Users/some"one/gcloud-login`,
			wantErr: ErrUnsafeSelfPath,
		},
		"error: backslash": {
			self:    `/Users/some\one/gcloud-login`,
			wantErr: ErrUnsafeSelfPath,
		},
		"error: colon, which Python treats as a separator of alternatives": {
			self:    "/Volumes/a:b/gcloud-login",
			wantErr: ErrUnsafeSelfPath,
		},
		"error: percent, which could form the URL placeholder": {
			self:    "/Users/someone/%s/gcloud-login",
			wantErr: ErrUnsafeSelfPath,
		},
		"error: newline": {
			self:    "/Users/someone/a\nb/gcloud-login",
			wantErr: ErrUnsafeSelfPath,
		},
		"error: relative path": {
			self:    "bin/gcloud-login",
			wantErr: ErrUnsafeSelfPath,
		},
		"error: empty path": {
			self:    "",
			wantErr: ErrUnsafeSelfPath,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := BrowserValue(tt.self)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("BrowserValue(%q) error = %v, want %v", tt.self, err, tt.wantErr)
			}
			if err != nil {
				return
			}
			argv, err := pyWebbrowserArgv(got, loginURL)
			if err != nil {
				t.Fatalf("Python would not run BROWSER=%q: %v", got, err)
			}
			if diff := gocmp.Diff([]string{tt.self, "open", loginURL}, argv); diff != "" {
				t.Errorf("Python argv for BROWSER=%q mismatch (-want +got):\n%s", got, diff)
			}
		})
	}
}

func TestCheckPort(t *testing.T) {
	tests := map[string]struct {
		port    int
		wantErr error
	}{
		"success: default port":         {port: 9333},
		"error: everyday Chrome's port": {port: 9222, wantErr: ErrForbiddenPort},
		"error: zero":                   {port: 0, wantErr: ErrPortRange},
		"error: above 65535":            {port: 65536, wantErr: ErrPortRange},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if err := CheckPort(tt.port); !errors.Is(err, tt.wantErr) {
				t.Errorf("CheckPort(%d) = %v, want %v", tt.port, err, tt.wantErr)
			}
		})
	}
}

func TestOwnWebSocket(t *testing.T) {
	tests := map[string]struct {
		raw  string
		want bool
	}{
		"success: Chrome's address":             {raw: "ws://127.0.0.1:9333/devtools/browser/0b1c", want: true},
		"error: another port":                   {raw: "ws://127.0.0.1:9222/devtools/browser/0b1c"},
		"error: localhost instead of the IP":    {raw: "ws://localhost:9333/devtools/browser/0b1c"},
		"error: another host":                   {raw: "ws://10.0.0.1:9333/devtools/browser/0b1c"},
		"error: secure websocket":               {raw: "wss://127.0.0.1:9333/devtools/browser/0b1c"},
		"error: page instead of browser":        {raw: "ws://127.0.0.1:9333/devtools/page/0b1c"},
		"error: userinfo":                       {raw: "ws://u@127.0.0.1:9333/devtools/browser/0b1c"},
		"error: query":                          {raw: "ws://127.0.0.1:9333/devtools/browser/0b1c?x=1"},
		"error: empty":                          {raw: ""},
		"error: encoded path that would decode": {raw: "ws://127.0.0.1:9333/devtools/%62rowser/0b1c"},
		"error: IPv6 loopback":                  {raw: "ws://[::1]:9333/devtools/browser/0b1c"},
		"error: bare port address":              {raw: "ws://127.0.0.1:9333"},
		"error: bare port address, slash":       {raw: "ws://127.0.0.1:9333/"},
		"error: bare port at /json/version":     {raw: "ws://127.0.0.1:9333/json/version"},
		"error: fragment":                       {raw: "ws://127.0.0.1:9333/devtools/browser/0b1c#x"},
		"error: upper-case scheme":              {raw: "WS://127.0.0.1:9333/devtools/browser/0b1c"},
		"error: empty fragment":                 {raw: "ws://127.0.0.1:9333/devtools/browser/0b1c#"},
		"error: space in the path":              {raw: "ws://127.0.0.1:9333/devtools/browser/0b 1c"},
		"error: vertical bar in the path":       {raw: "ws://127.0.0.1:9333/devtools/browser/0b|1c"},
		"error: non-ASCII byte in the path":     {raw: "ws://127.0.0.1:9333/devtools/browser/0b1é"},
		"success: escaped id kept as written":   {raw: "ws://127.0.0.1:9333/devtools/browser/0b%201c", want: true},
		"success: Chrome's GUID id":             {raw: "ws://127.0.0.1:9333/devtools/browser/6f1e9c2a-3b4d-4e5f-8a7b-9c0d1e2f3a4b", want: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := ownWebSocket(tt.raw, 9333); got != tt.want {
				t.Errorf("ownWebSocket(%q, 9333) = %t, want %t", tt.raw, got, tt.want)
			}
		})
	}
}

// listenerPort starts an HTTP server on 127.0.0.1 with handler and returns
// its port. It is a plain local listener, not a Chrome.
func listenerPort(t *testing.T, handler http.HandlerFunc) int {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("Atoi(%q): %v", port, err)
	}
	return n
}

func TestReadVersion(t *testing.T) {
	tests := map[string]struct {
		handler func(port int) http.HandlerFunc
		wantErr error
	}{
		"success: Chrome-like answer": {
			handler: func(port int) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprintf(w, `{"Browser":"Chrome/158.0.8127.89","webSocketDebuggerUrl":"ws://127.0.0.1:%d/devtools/browser/abc"}`, port)
				}
			},
		},
		"error: not found": {
			handler: func(int) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) }
			},
			wantErr: ErrNotDevTools,
		},
		"error: not JSON": {
			handler: func(int) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) }
			},
			wantErr: ErrNotDevTools,
		},
		"error: no Browser field": {
			handler: func(int) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }
			},
			wantErr: ErrNotDevTools,
		},
		"error: websocket address on the everyday Chrome's port": {
			handler: func(int) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"Browser":"Chrome/1","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/abc"}`))
				}
			},
			wantErr: ErrWebSocketURL,
		},
		"error: redirect is not followed": {
			handler: func(int) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, "http://127.0.0.1:9222/json/version", http.StatusFound)
				}
			},
			wantErr: ErrNotDevTools,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var port int
			port = listenerPort(t, func(w http.ResponseWriter, r *http.Request) { tt.handler(port)(w, r) })
			ws, err := readVersion(t.Context(), port)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("readVersion() error = %v, want %v", err, tt.wantErr)
			}
			if err == nil && !ownWebSocket(ws, port) {
				t.Errorf("readVersion() returned %q, not an own websocket address", ws)
			}
		})
	}
}

// TestNewBrowserDialsTheVerifiedAddress checks, with a plain local listener
// and no Chrome, that the connection newBrowser makes sends exactly one
// request, the websocket handshake for the address ownWebSocket accepted, and
// never asks /json/version again. The listener answers /json/version, as
// Chrome does, with an address of its own choosing and refuses every
// handshake, so the first call fails right after the requests that matter.
// The bare-address rows give the same listener to the allocator directly and
// show that it does then ask /json/version and dial what the listener named,
// so the verified rows cannot pass merely because nothing was dialled.
func TestNewBrowserDialsTheVerifiedAddress(t *testing.T) {
	type request struct {
		Method  string
		URI     string
		Upgrade string
	}
	const named = "/devtools/browser/named-by-the-listener"
	handshake := func(uri string) request { return request{Method: http.MethodGet, URI: uri, Upgrade: "websocket"} }
	lookup := request{Method: http.MethodGet, URI: "/json/version"}

	tests := map[string]struct {
		// addr is the address given for the listener on 127.0.0.1:port.
		addr func(port int) string
		// viaNewBrowser builds the connection as production does; otherwise
		// the address goes to remote.NewAllocator directly.
		viaNewBrowser bool
		want          []request
	}{
		"success: Chrome's address is dialled as it is": {
			addr: func(port int) string {
				return fmt.Sprintf("ws://127.0.0.1:%d/devtools/browser/6f1e9c2a-3b4d-4e5f-8a7b-9c0d1e2f3a4b", port)
			},
			viaNewBrowser: true,
			want:          []request{handshake("/devtools/browser/6f1e9c2a-3b4d-4e5f-8a7b-9c0d1e2f3a4b")},
		},
		"success: an escaped id is dialled as written": {
			addr:          func(port int) string { return fmt.Sprintf("ws://127.0.0.1:%d/devtools/browser/0b%%201c", port) },
			viaNewBrowser: true,
			want:          []request{handshake("/devtools/browser/0b%201c")},
		},
		"error: a bare address is looked up again and the named address dialled": {
			addr: func(port int) string { return fmt.Sprintf("ws://127.0.0.1:%d", port) },
			want: []request{lookup, handshake(named)},
		},
		"error: a bare address at /json/version is looked up again": {
			addr: func(port int) string { return fmt.Sprintf("http://127.0.0.1:%d/json/version", port) },
			want: []request{lookup, handshake(named)},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var (
				mu  sync.Mutex
				got []request
			)
			port := listenerPort(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				got = append(got, request{Method: r.Method, URI: r.RequestURI, Upgrade: r.Header.Get("Upgrade")})
				mu.Unlock()
				if r.URL.Path == "/json/version" {
					// Chrome builds the address from the request's Host header.
					_, _ = fmt.Fprintf(w, `{"Browser":"Fake/1","webSocketDebuggerUrl":"ws://%s%s"}`, r.Host, named)
					return
				}
				http.NotFound(w, r)
			})
			addr := tt.addr(port)

			var bctx context.Context
			if tt.viaNewBrowser {
				if !ownWebSocket(addr, port) {
					t.Fatalf("ownWebSocket(%q, %d) = false; the row must use an address that production accepts", addr, port)
				}
				b := newBrowser(t.Context(), Config{Port: port}, addr)
				t.Cleanup(b.Release)
				bctx = b.Context()
			} else {
				quiet := func(string, ...any) {}
				actx, acancel := remote.NewAllocator(t.Context(), addr)
				ctx, cancel := chromedp.NewContext(actx, chromedp.WithLogf(quiet), chromedp.WithErrorf(quiet))
				t.Cleanup(func() {
					cancel()
					acancel()
				})
				bctx = ctx
			}

			// The same first call that verify makes.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := Within(ctx, func() (systeminfo.GetInfoResult, error) {
				return chromedp.CallBrowser(bctx, systeminfo.GetInfo, cdp.Empty{})
			})
			switch {
			case err == nil:
				t.Fatal("the first call succeeded against a listener that refuses every handshake")
			case ctx.Err() != nil:
				t.Fatalf("the first call did not end within 5s: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("requests the listener received for %q (-want +got):\n%s", addr, diff)
			}
		})
	}
}

func TestEnsureRefusesForeignListener(t *testing.T) {
	tests := map[string]struct {
		port    func(t *testing.T) int
		wantErr error
	}{
		"error: a listener that is not a Chrome debug endpoint": {
			port: func(t *testing.T) int {
				return listenerPort(t, func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) })
			},
			wantErr: ErrNotDevTools,
		},
		"error: port 9222 is refused before any connection": {
			port:    func(*testing.T) int { return ForbiddenPort },
			wantErr: ErrForbiddenPort,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// The binary does not exist: Ensure must refuse without starting
			// anything, because the port is taken or forbidden.
			b, err := Ensure(t.Context(), Config{Binary: "/nonexistent/chrome", UserDataDir: t.TempDir(), Port: tt.port(t)})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Ensure() error = %v, want %v", err, tt.wantErr)
			}
			if b != nil {
				t.Errorf("Ensure() returned a browser together with error %v", err)
			}
		})
	}
}

func TestEnsureStartFailure(t *testing.T) {
	_, err := Ensure(t.Context(), Config{Binary: "/nonexistent/chrome", UserDataDir: t.TempDir(), Port: chrometest.FreePort(t)})
	if err == nil || !strings.Contains(err.Error(), "cannot start Chrome") {
		t.Fatalf("Ensure() error = %v, want a start failure", err)
	}
}

// TestEnsureOwnership starts the test binary as the Chrome executable. A
// listener in another process must get no request and must not be stopped,
// also when it takes the port over from the started process between two
// attempts; a listener in the started process is the one that may be asked.
func TestEnsureOwnership(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tests := map[string]struct {
		mode         string
		wantErr      error
		wantRequests bool
		wantForeign  bool
	}{
		"error: the port is held by a process this run did not spawn": {
			mode:        "foreign",
			wantErr:     ErrNotOwned,
			wantForeign: true,
		},
		"error: the port passes from the spawned process to another one between two attempts": {
			mode:         "handover",
			wantErr:      ErrNotOwned,
			wantRequests: true,
			wantForeign:  true,
		},
		"success: the spawned process is asked once it is known to hold the port": {
			mode:         "self",
			wantRequests: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			marker, pidFile := dir+"/requests", dir+"/foreign-pid"
			t.Setenv(fakeChromeEnv, tt.mode)
			t.Setenv(fakeMarkerEnv, marker)
			t.Setenv(fakePIDEnv, pidFile)
			port := chrometest.FreePort(t)
			holdListeners(t, port)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			b, err := Ensure(ctx, Config{Binary: self, UserDataDir: dir + "/profile", Port: port})
			if b != nil {
				b.Release()
				t.Fatalf("Ensure() returned a browser for a stand-in that is not Chrome")
			}
			t.Logf("Ensure() error: %v", err)
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("Ensure() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil && (err == nil || errors.Is(err, ErrNotOwned)) {
				t.Errorf("Ensure() error = %v, want a failure after the ownership check", err)
			}
			requests, _ := os.ReadFile(marker)
			if got := len(requests) > 0; got != tt.wantRequests {
				t.Errorf("the listener got HTTP requests: %t, want %t (%q)", got, tt.wantRequests, requests)
			}
			if foreign, _ := os.ReadFile(marker + ".foreign"); len(foreign) > 0 {
				t.Errorf("the listener that took the port over got HTTP requests: %q", foreign)
			}
			// The foreign listener is not a child of the test; lsof tells
			// whether it still holds the port.
			pid := foreignPID(pidFile)
			listener, err := listenerPID(t.Context(), port)
			if got := pid > 0 && err == nil && listener == pid; got != tt.wantForeign {
				t.Errorf("a foreign listener still listens after Ensure: %t, want %t", got, tt.wantForeign)
			}
			if !tt.wantForeign {
				if v4, _ := listening(t.Context(), port); v4 {
					t.Errorf("port %d still listens: the started process was not stopped", port)
				}
			}
		})
	}
}

// foreignPID returns the process id the foreign listener wrote, or 0.
func foreignPID(pidFile string) int {
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(string(b))
	if err != nil {
		return 0
	}
	return pid
}

// TestHeadlessChromeOwnsItsPort checks the premise of the ownership check on
// a real Chrome: the process that start spawns is the one that listens on
// the debug port. It also checks that a Chrome whose command line names
// another port than the one it answers on is refused.
func TestHeadlessChromeOwnsItsPort(t *testing.T) {
	c := chrometest.Start(t, 0)
	pid, err := listenerPID(t.Context(), c.Port)
	if err != nil {
		t.Fatalf("listenerPID(%d): %v", c.Port, err)
	}
	if pid != c.PID {
		t.Errorf("listener pid = %d, want the spawned Chrome pid %d", pid, c.PID)
	}
	// The Chrome was started with --remote-debugging-port=0, so its command
	// line does not name the port it answers on.
	b, err := Attach(t.Context(), Config{Binary: chrometest.Binary, UserDataDir: c.Dir, Port: c.Port})
	if b != nil {
		b.Release()
	}
	if !errors.Is(err, ErrNotDedicated) {
		t.Errorf("Attach() error = %v, want ErrNotDedicated", err)
	}
}

// TestRunsExecutable checks the executable identity on a real Chrome and on
// a stand-in that names the Chrome executable as its argv[0], which ps(1)
// shows as the start of its command line.
func TestRunsExecutable(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	c := chrometest.Start(t, 0)
	link := filepath.Join(t.TempDir(), "chrome-link")
	if err := os.Symlink(chrometest.Binary, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	forged := func(t *testing.T) int {
		cmd := &exec.Cmd{Path: self, Args: []string{chrometest.Binary, "--no-first-run"}, Env: append(os.Environ(), fakeChromeEnv+"=idle")}
		if err := cmd.Start(); err != nil {
			t.Fatalf("starting the stand-in: %v", err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		cmdline, err := commandLine(t.Context(), cmd.Process.Pid)
		if err != nil {
			t.Fatalf("commandLine: %v", err)
		}
		if !strings.HasPrefix(cmdline, chrometest.Binary+" ") {
			t.Fatalf("the stand-in's command line does not start with the Chrome path, so it forges nothing")
		}
		return cmd.Process.Pid
	}
	tests := map[string]struct {
		pid    func(t *testing.T) int
		binary string
		want   bool
	}{
		"success: a real Chrome runs the configured executable": {
			pid:    func(*testing.T) int { return c.PID },
			binary: chrometest.Binary,
			want:   true,
		},
		"success: the configured executable through a symbolic link": {
			pid:    func(*testing.T) int { return c.PID },
			binary: link,
			want:   true,
		},
		"error: a stand-in whose argv[0] is the Chrome path": {
			pid:    forged,
			binary: chrometest.Binary,
		},
		"error: no configured executable": {
			pid:    func(*testing.T) int { return c.PID },
			binary: "",
		},
		"error: a configured executable that does not exist": {
			pid:    func(*testing.T) int { return c.PID },
			binary: "/nonexistent/chrome",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			pid := tt.pid(t)
			if got := runsExecutable(t.Context(), pid, tt.binary); got != tt.want {
				exe, err := executablePath(t.Context(), pid)
				t.Errorf("runsExecutable(%d, %q) = %t, want %t; the operating system reports %q (%v)", pid, tt.binary, got, tt.want, exe, err)
			}
		})
	}
}

// TestCloseKillsTheProcessGroup closes a started stand-in that Browser.close
// cannot reach, that ignores SIGTERM and that started a child in its own
// process group: after the 10s deadline the whole group is killed.
func TestCloseKillsTheProcessGroup(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	pidFile := filepath.Join(t.TempDir(), "child-pid")
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), fakeChromeEnv+"=group", fakePIDEnv+"="+pidFile)
	leader, err := proc.Start(cmd)
	if err != nil {
		t.Fatalf("starting the stand-in: %v", err)
	}
	// The group is killed through the unreaped leader, so that its id still
	// names the stand-in's group. Once Close has reaped the leader the cleanup
	// does nothing rather than depend on the leader's refusal after the reap.
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			leader.Stop(killGrace)
		}
	})
	var child int
	for end := time.Now().Add(10 * time.Second); child == 0; child = foreignPID(pidFile) {
		if time.Now().After(end) {
			t.Fatal("the stand-in did not start its child within 10s")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// No process listens on port 0 for the stand-in, so Browser.close is not
	// sent, the stand-in ignores the SIGTERM that follows, and only the
	// deadline and the kill end the process.
	b := &Browser{ctx: t.Context(), cancel: func() {}, started: true, leader: leader}
	start := time.Now()
	graceful, _, err := b.Close(t.Context())
	took := time.Since(start)
	if err != nil || graceful {
		t.Errorf("Close() = %t, %v; want false, nil", graceful, err)
	}
	if took < closeTimeout || took > closeTimeout+3*time.Second {
		t.Errorf("Close() took %s, want about %s", took, closeTimeout)
	}
	// Close waits for the group after the kill, so the child runs no more
	// when Close returns. The child is not a child of the test; the kernel's
	// list of the group tells.
	members, err := proc.Members(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("reading the group: %v", err)
	}
	for _, m := range members {
		if m.PID == child && !m.Zombie && !m.Exiting {
			t.Errorf("the child pid %d of the started process still runs after Close", child)
		}
	}
}

// TestCloseEndsTheChromeItStarted starts a real Chrome through Ensure, the
// way a run does, opens a tab in it and closes it with Close. Chrome must
// quit by itself well inside the deadline, exit with status 0, mark its
// profile as shut down rather than crashed, and leave no process of its group
// and no listener on the port. The tests start Chrome headless; a headed
// Chrome quits on Browser.close and on SIGTERM just as fast.
func TestCloseEndsTheChromeItStarted(t *testing.T) {
	// Chrome exits about a second after Browser.close; the rest is margin for
	// a busy machine and the race detector.
	const within = 5 * time.Second
	tests := map[string]struct {
		// breakAddress makes the websocket address unusable, so that
		// Browser.close cannot be sent.
		breakAddress bool
		// wantExitType is what Chrome writes as profile.exit_type in the
		// profile's Preferences when it shuts down.
		wantExitType string
		// wantTermReason is why Close says it sent SIGTERM, "" for none.
		wantTermReason string
	}{
		"success: Browser.close ends the started Chrome": {
			wantExitType: "Normal",
		},
		"success: SIGTERM ends the started Chrome when Browser.close cannot be sent": {
			breakAddress:   true,
			wantExitType:   "SessionEnded",
			wantTermReason: "cannot connect to send Browser.close (*errors.errorString)",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := os.Stat(chrometest.Binary); err != nil {
				t.Fatalf("this test needs Google Chrome at %q: %v", chrometest.Binary, err)
			}
			var (
				mu    sync.Mutex
				lines []string
			)
			cfg := Config{
				Binary:      chrometest.Binary,
				UserDataDir: filepath.Join(t.TempDir(), "profile"),
				Port:        chrometest.FreePort(t),
				Logf: func(format string) {
					mu.Lock()
					defer mu.Unlock()
					lines = append(lines, format)
				},
				// Without component updates Chrome leaves no
				// com.google.Chrome.chrome_chrome_url_fetcher_.* directory
				// under $TMPDIR.
				extraArgs: []string{"--headless=new", "--disable-component-update"},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			b, err := Ensure(ctx, cfg)
			if err != nil {
				t.Fatalf("Ensure() error = %v", err)
			}
			pid := b.leader.Pid()
			// Registered after t.TempDir, so it runs before the profile is
			// removed: a Chrome that the test did not get to close is closed
			// here. After the test's own Close it returns that result and
			// signals nothing, so no signal goes to the reaped Chrome's ids.
			// A Chrome that did not shut down through Browser.close left its
			// socket directory under $TMPDIR, named in the profile.
			t.Cleanup(func() {
				_, _, _ = b.Close(context.WithoutCancel(t.Context()))
				chrometest.RemoveSocketDir(t, chrometest.SocketDir(cfg.UserDataDir))
			})
			if !b.Started() {
				t.Fatalf("Ensure() did not start Chrome on the free port %d", cfg.Port)
			}
			t.Logf("started Chrome pid %d on port %d", pid, cfg.Port)
			if _, err := chromedp.CallBrowser(b.Context(), target.CreateTarget, target.CreateTargetParams{URL: "about:blank"}); err != nil {
				t.Fatalf("creating a tab: %v", err)
			}
			if tt.breakAddress {
				b.ws = strings.Replace(b.ws, "/devtools/browser/", "/devtools/browser/not-this-browser-", 1)
			}

			start := time.Now()
			graceful, termReason, err := b.Close(t.Context())
			took := time.Since(start)
			// A signal request after the reap is refused, so a refused
			// signal 0 tells that Close reaped Chrome; Reap then only returns
			// the state.
			if b.leader.Signal(0) {
				t.Errorf("Close() returned without reaping Chrome")
			}
			state := b.leader.Reap()
			t.Logf("Close() = %t, %q, %v after %s; the process ended with %v", graceful, termReason, err, took, state)
			if err != nil || !graceful {
				t.Errorf("Close() = %t, %v; want true, nil", graceful, err)
			}
			if termReason != tt.wantTermReason {
				t.Errorf("Close() says it sent SIGTERM because %q, want %q", termReason, tt.wantTermReason)
			}
			if took > within {
				t.Errorf("Close() took %s, want at most %s", took, within)
			}
			if !state.Success() {
				t.Errorf("Chrome ended with %v, want exit status 0", state)
			}
			// Helper processes of the group are not children of the test,
			// so their end is seen only by polling. The group is read from
			// the kernel, which sends nothing to it: no signal goes to the
			// ids of the reaped Chrome.
			for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				members, err := proc.Members(pid)
				if err != nil {
					t.Fatalf("reading Chrome's group %d: %v", pid, err)
				}
				if len(members) == 0 {
					break
				}
				if time.Now().After(end) {
					t.Fatalf("processes of Chrome's group %d still exist 5s after Close: %+v", pid, members)
				}
			}
			if v4, v6 := listening(t.Context(), cfg.Port); v4 || v6 {
				t.Errorf("port %d still listens after Close (127.0.0.1: %t, [::1]: %t)", cfg.Port, v4, v6)
			}
			if got := exitType(t, cfg.UserDataDir); got != tt.wantExitType {
				t.Errorf("profile.exit_type = %q, want %q", got, tt.wantExitType)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, l := range lines {
				if strings.HasPrefix(l, "error: ") {
					t.Errorf("chromedp reported an error line: %q", l)
				}
			}
		})
	}
}

// exitType reads profile.exit_type from the Preferences file of the default
// profile in userDataDir: how Chrome says its last session ended.
func exitType(t *testing.T, userDataDir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(userDataDir, "Default", "Preferences"))
	if err != nil {
		t.Fatalf("reading Preferences: %v", err)
	}
	var prefs struct {
		Profile struct {
			ExitType string `json:"exit_type"`
		} `json:"profile"`
	}
	if err := json.Unmarshal(raw, &prefs); err != nil {
		t.Fatalf("decoding Preferences: %v", err)
	}
	return prefs.Profile.ExitType
}

func TestStopWithin(t *testing.T) {
	const d = 300 * time.Millisecond
	tests := map[string]struct {
		// requestHangs makes the request return only when its context ends.
		requestHangs bool
		// exitsAfterRequest makes the process exit as soon as the request
		// returned; otherwise only the kill ends it.
		exitsAfterRequest bool
		// memberRuns is how long another process of the group runs after
		// the exit; a negative value keeps it running until the kill.
		memberRuns       time.Duration
		wantGraceful     bool
		wantKills        int32
		wantMin, wantMax time.Duration
	}{
		"success: the process exits after the request": {
			exitsAfterRequest: true,
			wantGraceful:      true,
			wantMax:           d / 2,
		},
		"success: a member of the group outlives the process within the deadline": {
			exitsAfterRequest: true,
			memberRuns:        100 * time.Millisecond,
			wantGraceful:      true,
			wantMin:           100 * time.Millisecond,
			wantMax:           d,
		},
		"error: a member of the group runs past the deadline": {
			exitsAfterRequest: true,
			memberRuns:        -1,
			wantKills:         1,
			wantMin:           d,
			wantMax:           d + d/2,
		},
		"error: a request without an answer and the wait share one deadline": {
			requestHangs: true,
			wantKills:    1,
			wantMin:      d,
			wantMax:      d + d/2,
		},
		"error: the process does not exit after the request": {
			wantKills: 1,
			wantMin:   d,
			wantMax:   d + d/2,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			exited := make(chan struct{})
			var (
				kills    atomic.Int32
				exitedAt atomic.Int64
			)
			request := func(ctx context.Context) {
				if tt.requestHangs {
					<-ctx.Done()
				}
				if tt.exitsAfterRequest {
					exitedAt.Store(time.Now().UnixNano())
					close(exited)
				}
			}
			settled := func() bool {
				switch {
				case kills.Load() > 0:
					return true
				case tt.memberRuns < 0:
					return false
				}
				at := exitedAt.Load()
				return at != 0 && time.Since(time.Unix(0, at)) >= tt.memberRuns
			}
			kill := func() {
				if kills.Add(1) == 1 && !tt.exitsAfterRequest {
					close(exited)
				}
			}
			start := time.Now()
			got := stopWithin(t.Context(), d, request, exited, settled, kill)
			took := time.Since(start)
			if got != tt.wantGraceful {
				t.Errorf("stopWithin() = %t, want %t", got, tt.wantGraceful)
			}
			if n := kills.Load(); n != tt.wantKills {
				t.Errorf("kill called %d time(s), want %d", n, tt.wantKills)
			}
			if took < tt.wantMin || took > tt.wantMax {
				t.Errorf("stopWithin() took %s, want between %s and %s", took, tt.wantMin, tt.wantMax)
			}
		})
	}
}
