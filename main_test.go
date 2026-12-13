package main

import (
	"bytes"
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/chromedp/cdproto"
	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
	gocmp "github.com/google/go-cmp/cmp"
	"golang.org/x/sys/unix"

	"github.com/zchee/gcloud-login/internal/authurl"
	"github.com/zchee/gcloud-login/internal/chrome"
	"github.com/zchee/gcloud-login/internal/chrometest"
	"github.com/zchee/gcloud-login/internal/diag"
	"github.com/zchee/gcloud-login/internal/flow"
	"github.com/zchee/gcloud-login/internal/handoff"
	"github.com/zchee/gcloud-login/internal/proc"
)

// The test binary also acts as a stand-in for the gcloud executable: with
// fakeEnv set it records what it was started with and exits with the code in
// fakeExit. It never contacts Google.
const (
	fakeEnv     = "GCLOUD_LOGIN_TEST_FAKE_GCLOUD"
	fakeReport  = "GCLOUD_LOGIN_TEST_REPORT"
	fakeExit    = "GCLOUD_LOGIN_TEST_EXIT"
	fakeAccount = "GCLOUD_LOGIN_TEST_ACCOUNT"
	fakeMode    = "GCLOUD_LOGIN_TEST_MODE"
	fakeURL     = "GCLOUD_LOGIN_TEST_URL"
	// fakeGo names a file whose creation lets a waiting stand-in exit.
	fakeGo = "GCLOUD_LOGIN_TEST_GO"
	// fakeStopPID is the process id that the stand-in stops with SIGSTOP.
	fakeStopPID = "GCLOUD_LOGIN_TEST_STOP_PID"
	// fakeArgsLog names a file to which each stand-in gcloud appends its
	// arguments as one line.
	fakeArgsLog = "GCLOUD_LOGIN_TEST_ARGS_LOG"
	// adcSuffix, appended to the name of a variable above, names the value
	// that the stand-in reads in place of it when it runs as
	// `gcloud auth application-default login`.
	adcSuffix = "_ADC"
	canary    = "CANARYm41n"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == chromeStandIn {
		os.Exit(fakeChrome(os.Args[2:]))
	}
	if os.Getenv(fakeEnv) != "" {
		os.Exit(fakeGcloud(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeGcloud(args []string) int {
	if len(args) > 0 && args[0] == "open" {
		// Run by the stand-in gcloud as its BROWSER: this is the program's
		// own open side, which hands the URL over to the run.
		recordChild("open", args)
		return realMain(args, os.Stderr)
	}
	if len(args) == 3 && args[0] == "config" && args[1] == "get-value" && args[2] == "account" {
		recordChild("account", args)
		if os.Getenv(fakeMode) == "slow-account" {
			// Stands for a gcloud that hangs while it reads its config.
			time.Sleep(time.Minute)
		}
		fmt.Println(os.Getenv(fakeAccount))
		return 0
	}
	recordChild("gcloud", args)
	// The command of an application-default login reads the variables with
	// adcSuffix first, so that the two gcloud commands of a run with --adc
	// can hand over different URLs and exit at different times.
	adc := slices.Contains(args, "application-default")
	getenv := func(name string) string {
		if v, ok := os.LookupEnv(name + adcSuffix); adc && ok {
			return v
		}
		return os.Getenv(name)
	}
	if argsLog := os.Getenv(fakeArgsLog); argsLog != "" {
		f, err := os.OpenFile(argsLog, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return 99
		}
		_, err = fmt.Fprintln(f, strings.Join(args, " "))
		if cerr := f.Close(); err != nil || cerr != nil {
			return 99
		}
	}
	browser, hasBrowser := os.LookupEnv("BROWSER")
	sock, hasSock := os.LookupEnv(handoff.EnvSocket)
	var report string
	switch getenv(fakeMode) {
	case "sleep":
		// Stands for a gcloud that waits on its loopback listener.
		time.Sleep(time.Minute)
	case "sigterm-parent":
		_ = syscall.Kill(os.Getppid(), syscall.SIGTERM)
		time.Sleep(time.Minute)
	case "sigint-parent":
		// Stands for Ctrl-C delivered to the run alone, twice; this gcloud
		// notes when the run's own SIGINT reaches it and then exits.
		got := make(chan os.Signal, 1)
		signal.Notify(got, syscall.SIGINT)
		_ = syscall.Kill(os.Getppid(), syscall.SIGINT)
		sent := time.Now()
		time.Sleep(300 * time.Millisecond)
		_ = syscall.Kill(os.Getppid(), syscall.SIGINT)
		select {
		case <-got:
			report = fmt.Sprintf("sigint-after-ms=%d\n", time.Since(sent).Milliseconds())
		case <-time.After(time.Minute):
		}
	case "send-url":
		// Stands for gcloud that handed its URL over and waits on its
		// loopback listener.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := handoff.Send(ctx, sock, getenv(fakeURL))
		cancel()
		if err := os.WriteFile(getenv(fakeReport), fmt.Appendf(nil, "sent=%t\n", err == nil), 0o600); err != nil {
			return 99
		}
		time.Sleep(time.Minute)
		return 0
	case "send-url-term":
		// Stands for gcloud that handed its URL over and waits until the run
		// passes a SIGTERM on, and notes when that arrived.
		term := make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := handoff.Send(ctx, sock, getenv(fakeURL))
		cancel()
		select {
		case <-term:
			report = fmt.Sprintf("sent=%t\nterm-at=%d\n", err == nil, time.Now().UnixNano())
		case <-time.After(time.Minute):
		}
	case "send-url-wait":
		// Stands for gcloud that handed its URL over and exits by itself once
		// the test lets it, as after it received the authorization code.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := handoff.Send(ctx, sock, getenv(fakeURL))
		cancel()
		if err := os.WriteFile(getenv(fakeReport), fmt.Appendf(nil, "sent=%t\n", err == nil), 0o600); err != nil {
			return 99
		}
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if _, err := os.Stat(getenv(fakeGo)); err == nil {
				break
			}
		}
		code, _ := strconv.Atoi(getenv(fakeExit))
		return code
	case "stop-browser-send-url":
		// Stands for gcloud that hands its URL over to a run whose Chrome
		// stopped answering, and exits while the tab creation is in flight.
		if pid, err := strconv.Atoi(os.Getenv(fakeStopPID)); err == nil && pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGSTOP)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := handoff.Send(ctx, sock, getenv(fakeURL))
		cancel()
		time.Sleep(time.Second)
		report = fmt.Sprintf("sent=%t\n", err == nil)
	case "browser-open":
		// Stands for gcloud's Python, which runs the BROWSER command with the
		// URL, and then waits on its loopback listener until the test lets it
		// exit, as after it received the authorization code. A SIGTERM from
		// the run is held until the report is written, so that a run that
		// stops gcloud while the open side is still exiting finds the report
		// all the same; the stand-in then exits at once.
		term := make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
		report = fmt.Sprintf("opened=%t\n", runBrowser(browser, getenv(fakeURL)) == nil)
		if err := os.WriteFile(getenv(fakeReport), []byte(report), 0o600); err != nil {
			return 99
		}
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			select {
			case <-term:
				return 128 + int(syscall.SIGTERM)
			default:
			}
			if _, err := os.Stat(getenv(fakeGo)); err == nil {
				break
			}
		}
		code, _ := strconv.Atoi(getenv(fakeExit))
		return code
	case "sigint-ignore":
		// Stands for a gcloud that does not end on SIGINT.
		signal.Ignore(syscall.SIGINT)
		_ = syscall.Kill(os.Getppid(), syscall.SIGINT)
		time.Sleep(time.Minute)
	case "bad-url":
		// Stands for a local process that reaches the socket with a URL
		// the run process must refuse on its own.
		self, err := os.Executable()
		if err == nil {
			self, err = filepath.EvalSymlinks(self)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sendErr := handoff.Send(ctx, sock, "https://evil.example/o/oauth2/auth?state="+canary)
		report = fmt.Sprintf("browser-is-self=%t\nsend-refused=%t\n",
			err == nil && browser == `"`+self+`" open %s`, errors.Is(sendErr, handoff.ErrNoAck))
	default:
		report = fmt.Sprintf("args=%s\nbrowser=%t:%s\nsock=%t\n", strings.Join(args, " "), hasBrowser, browser, hasSock)
	}
	if err := os.WriteFile(getenv(fakeReport), []byte(report), 0o600); err != nil {
		return 99
	}
	code, _ := strconv.Atoi(getenv(fakeExit))
	return code
}

// notChrome starts a local HTTP listener that answers 404 everywhere, and
// returns its port.
func notChrome(t *testing.T) int {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("Atoi(%q): %v", port, err)
	}
	return n
}

// checkOutput fails the test for an output line that leaks a URL part, the
// canary or the password. The offending line is printed through redactLine,
// so that the failure does not put what leaked into the test log.
func checkOutput(t *testing.T, out string) {
	t.Helper()
	for line := range strings.Lines(out) {
		line = strings.TrimSuffix(line, "\n")
		if strings.Contains(line, canary) || strings.Contains(line, secretCanary) || strings.ContainsAny(line, "?#") {
			t.Errorf("output line leaks a URL part, the canary or the password: %q", redactLine(line))
		}
	}
}

func TestRunFallsBackToPlainGcloud(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tests := map[string]struct {
		args       func(t *testing.T) []string
		account    string
		exit       string
		wantCode   int
		wantReport string
		wantLines  []string
	}{
		"error: a listener that is not Chrome is refused and gcloud runs plain": {
			args: func(t *testing.T) []string {
				return []string{"--account", "someone@example.com", "--port", strconv.Itoa(notChrome(t)), "--chrome", "/nonexistent/chrome", "--", "auth", "login", "--update-adc"}
			},
			exit:       "7",
			wantCode:   7,
			wantReport: "args=auth login --update-adc\nbrowser=true:sentinel-browser\nsock=false\n",
			wantLines: []string{
				"Chrome not used: something listens on the port that does not answer like a Chrome debug endpoint; gcloud will use its configured browser",
				"account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: not used",
			},
		},
		"error: a Chrome that cannot start falls back and keeps gcloud's code": {
			args: func(t *testing.T) []string {
				return []string{"--account", "someone@example.com", "--port", strconv.Itoa(chrometest.FreePort(t)), "--chrome", "/nonexistent/chrome"}
			},
			exit:       "0",
			wantCode:   0,
			wantReport: "args=auth login --update-adc\nbrowser=true:sentinel-browser\nsock=false\n",
			wantLines: []string{
				"Chrome not used: cannot start Chrome: fork/exec /nonexistent/chrome: no such file or directory; gcloud will use its configured browser",
				"account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: not used",
			},
		},
		"success: the account comes from gcloud config when the flag is empty": {
			args: func(t *testing.T) []string {
				return []string{"--port", strconv.Itoa(notChrome(t)), "--chrome", "/nonexistent/chrome", "--", "auth", "list"}
			},
			account:    "configured@example.com",
			exit:       "3",
			wantCode:   3,
			wantReport: "args=auth list\nbrowser=true:sentinel-browser\nsock=false\n",
			wantLines: []string{
				"account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: not used",
			},
		},
		"error: no usable account stops before gcloud runs": {
			args: func(t *testing.T) []string {
				return []string{"--port", strconv.Itoa(notChrome(t)), "--chrome", "/nonexistent/chrome"}
			},
			account:  "(unset)",
			exit:     "0",
			wantCode: exitUsage,
			wantLines: []string{
				"the account is empty or not a plain email address; pass --account",
			},
		},
		"error: port 9222 is refused before anything runs": {
			args: func(*testing.T) []string {
				return []string{"--account", "someone@example.com", "--port", "9222", "--chrome", "/nonexistent/chrome"}
			},
			exit:     "0",
			wantCode: exitUsage,
			wantLines: []string{
				"port 9222 belongs to the everyday Chrome and is never used",
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			report := filepath.Join(t.TempDir(), "report")
			t.Setenv(fakeEnv, "1")
			t.Setenv(fakeReport, report)
			t.Setenv(fakeExit, tt.exit)
			t.Setenv(fakeAccount, tt.account)
			t.Setenv("BROWSER", "sentinel-browser")
			t.Setenv(handoff.EnvSocket, "")
			args := append([]string{"run", "--gcloud", self, "--timeout", "60s", "--user-data-dir", t.TempDir()}, tt.args(t)...)

			var stderr bytes.Buffer
			code := realMain(args, &stderr)
			out := stderr.String()
			t.Logf("output:\n%s", out)
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			got, err := os.ReadFile(report)
			switch {
			case tt.wantReport == "" && err == nil:
				t.Errorf("gcloud ran, want it not run; report:\n%s", got)
			case tt.wantReport != "" && err != nil:
				t.Fatalf("gcloud did not run: %v", err)
			case tt.wantReport != "":
				if diff := gocmp.Diff(tt.wantReport, string(got)); diff != "" {
					t.Errorf("what gcloud was started with (-want +got):\n%s", diff)
				}
			}
			for _, want := range tt.wantLines {
				if !strings.Contains(out, diag.Prefix+want+"\n") {
					t.Errorf("output lacks the line %q", diag.Prefix+want)
				}
			}
			checkOutput(t, out)
		})
	}
}

func TestUsageErrors(t *testing.T) {
	tests := map[string]struct {
		args []string
	}{
		"error: no subcommand":                          {args: nil},
		"error: unknown subcommand":                     {args: []string{"login"}},
		"error: unknown flag of run":                    {args: []string{"run", "--bogus=" + canary}},
		"error: bad duration":                           {args: []string{"run", "--timeout", canary}},
		"error: non-positive duration":                  {args: []string{"run", "--timeout", "0s"}},
		"error: --password-env without a name":          {args: []string{"run", "--password-env"}},
		"error: --keep-chrome without --headless=false": {args: []string{"run", "--keep-chrome"}},
		"error: --adc with gcloud arguments":            {args: []string{"run", "--adc", "--", "auth", "login", canary}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var stderr bytes.Buffer
			if code := realMain(tt.args, &stderr); code != exitUsage {
				t.Errorf("exit code = %d, want %d", code, exitUsage)
			}
			out := stderr.String()
			if !strings.Contains(out, "usage:") && !strings.HasPrefix(out, diag.Prefix) {
				t.Errorf("output is neither the usage text nor a prefixed line: %q", out)
			}
			checkOutput(t, out)
		})
	}
}

func TestOpen(t *testing.T) {
	const loginURL = "https://accounts.google.com/o/oauth2/auth?response_type=code" +
		"&client_id=32555940559.apps.googleusercontent.com" +
		"&redirect_uri=http%3A%2F%2Flocalhost%3A8085%2F" +
		"&scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform&state=" + canary
	tests := map[string]struct {
		args     []string
		server   string // "accept", "refuse" or "" for no server
		sock     string // used when server is ""
		wantCode int
		wantLine string
		wantSeen []string
	}{
		"success: the URL is handed over": {
			args:     []string{loginURL},
			server:   "accept",
			wantCode: 0,
			wantSeen: []string{loginURL},
		},
		"error: the receiver does not take the URL": {
			args:     []string{loginURL},
			server:   "refuse",
			wantCode: exitFail,
			wantLine: "open: the hand-off to gcloud-login run failed",
			wantSeen: []string{loginURL},
		},
		"error: no socket variable": {
			args:     []string{loginURL},
			wantCode: exitFail,
			wantLine: "open: GCLOUD_LOGIN_SOCK is not set; the default browser takes over",
		},
		"error: the socket does not exist": {
			args:     []string{loginURL},
			sock:     "/nonexistent/sock",
			wantCode: exitFail,
			wantLine: "open: the hand-off to gcloud-login run failed",
		},
		"error: a URL the guard refuses is not handed over": {
			args:     []string{strings.Replace(loginURL, "accounts.google.com", "evil.example", 1)},
			server:   "accept",
			wantCode: exitFail,
			wantLine: "open: refused the URL: the host is not accounts.google.com; the default browser takes over",
		},
		"error: a URL with a parameter gcloud does not send is not handed over": {
			args:     []string{loginURL + "&prompt=none"},
			server:   "accept",
			wantCode: exitFail,
			wantLine: "open: refused the URL: the URL carries a parameter gcloud does not send, or one parameter twice; the default browser takes over",
		},
		"error: two arguments": {
			args:     []string{loginURL, loginURL},
			wantCode: exitFail,
			wantLine: "open: expected exactly one URL; the default browser takes over",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var (
				mu   sync.Mutex
				seen []string
			)
			t.Setenv(handoff.EnvSocket, tt.sock)
			if tt.server != "" {
				base, err := os.MkdirTemp("", "open")
				if err != nil {
					t.Fatalf("MkdirTemp: %v", err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(base) })
				srv, err := handoff.Listen(base)
				if err != nil {
					t.Fatalf("Listen: %v", err)
				}
				go func() {
					_ = srv.Serve(func(p string) func() {
						mu.Lock()
						seen = append(seen, p)
						mu.Unlock()
						if tt.server != "accept" {
							return nil
						}
						return func() {}
					})
				}()
				t.Cleanup(func() { _ = srv.Close() })
				t.Setenv(handoff.EnvSocket, srv.Path())
			}
			var stderr bytes.Buffer
			code := realMain(append([]string{"open"}, tt.args...), &stderr)
			out := stderr.String()
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d; output %q", code, tt.wantCode, out)
			}
			if tt.wantLine == "" && out != "" {
				t.Errorf("output = %q, want none", out)
			}
			if tt.wantLine != "" && !strings.Contains(out, diag.Prefix+tt.wantLine) {
				t.Errorf("output %q lacks %q", out, diag.Prefix+tt.wantLine)
			}
			mu.Lock()
			defer mu.Unlock()
			if diff := gocmp.Diff(tt.wantSeen, seen); diff != "" {
				t.Errorf("payloads the receiver saw (-want +got):\n%s", diff)
			}
			checkOutput(t, out)
		})
	}
}

func TestWithoutKeys(t *testing.T) {
	env := []string{"BROWSER=x", "PATH=/bin", "GCLOUD_LOGIN_SOCK=/s", "BROWSERX=y", "HOME=/h"}
	got := withoutKeys(env, "BROWSER", handoff.EnvSocket)
	if diff := gocmp.Diff([]string{"PATH=/bin", "BROWSERX=y", "HOME=/h"}, got); diff != "" {
		t.Errorf("withoutKeys mismatch (-want +got):\n%s", diff)
	}
}

// setFake configures the stand-in gcloud for one test and returns the path of
// its report.
func setFake(t *testing.T, mode, exit string) string {
	t.Helper()
	report := filepath.Join(t.TempDir(), "report")
	t.Setenv(fakeEnv, "1")
	t.Setenv(fakeMode, mode)
	t.Setenv(fakeReport, report)
	t.Setenv(fakeExit, exit)
	t.Setenv(handoff.EnvSocket, "")
	return report
}

func TestRunStopsGcloud(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tests := map[string]struct {
		mode       string
		timeout    string
		account    bool // pass --account; otherwise gcloud config is asked
		wantCode   int
		wantLine   string
		wantReport string // a prefix of the stand-in's report, or "" for none
		noSummary  bool   // the run ends before Chrome or gcloud's login
		minTime    time.Duration
		maxTime    time.Duration
	}{
		"error: the overall timeout terminates gcloud and exits 1": {
			mode:     "sleep",
			timeout:  "2s",
			account:  true,
			wantCode: exitFail,
			wantLine: "timeout after 2s",
			maxTime:  10 * time.Second,
		},
		"error: SIGTERM is passed on to gcloud and the run exits 130": {
			mode:     "sigterm-parent",
			timeout:  "60s",
			account:  true,
			wantCode: exitInterrupt,
			wantLine: "interrupted",
			maxTime:  10 * time.Second,
		},
		"error: SIGINT gives gcloud 2s before the run sends its own, and a second SIGINT does not cut the cleanup short": {
			mode:       "sigint-parent",
			timeout:    "60s",
			account:    true,
			wantCode:   exitInterrupt,
			wantLine:   "interrupted",
			wantReport: "sigint-after-ms=",
			minTime:    interruptWait,
			maxTime:    interruptWait + interruptGrace,
		},
		"error: a gcloud that ignores SIGINT is killed 5s after the signal": {
			mode:     "sigint-ignore",
			timeout:  "60s",
			account:  true,
			wantCode: exitInterrupt,
			wantLine: "interrupted",
			minTime:  interruptWait + interruptGrace,
			maxTime:  interruptWait + interruptGrace + 3*time.Second,
		},
		"error: the overall timeout during the account lookup exits 1, not with the usage code": {
			mode:      "slow-account",
			timeout:   "1s",
			wantCode:  exitFail,
			wantLine:  "timeout after 1s",
			noSummary: true,
			maxTime:   10 * time.Second,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			report := setFake(t, tt.mode, "0")
			args := []string{
				"run", "--gcloud", self, "--timeout", tt.timeout, "--user-data-dir", t.TempDir(),
				"--port", strconv.Itoa(notChrome(t)), "--chrome", "/nonexistent/chrome",
			}
			if tt.account {
				args = append(args, "--account", "someone@example.com")
			}
			var stderr bytes.Buffer
			start := time.Now()
			code := realMain(args, &stderr)
			took := time.Since(start)
			out := stderr.String()
			t.Logf("took %s, output:\n%s", took.Round(time.Millisecond), out)
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			if took < tt.minTime || took > tt.maxTime {
				t.Errorf("run took %s, want between %s and %s", took, tt.minTime, tt.maxTime)
			}
			if !strings.Contains(out, diag.Prefix+tt.wantLine+"\n") {
				t.Errorf("output lacks %q", diag.Prefix+tt.wantLine)
			}
			if got := strings.Contains(out, "chrome: not used"); got == tt.noSummary {
				t.Errorf("output has the summary line: %t, want %t", got, !tt.noSummary)
			}
			got, err := os.ReadFile(report)
			switch {
			case tt.wantReport == "" && err == nil && tt.mode != "sleep":
				t.Errorf("the stand-in gcloud wrote a report, want none: %q", got)
			case tt.wantReport != "" && err != nil:
				t.Errorf("the stand-in gcloud wrote no report: %v", err)
			case tt.wantReport != "":
				ms, ok := strings.CutPrefix(strings.TrimSpace(string(got)), tt.wantReport)
				n, aerr := strconv.Atoi(ms)
				if !ok || aerr != nil {
					t.Fatalf("report = %q, want %q followed by a number", got, tt.wantReport)
				}
				// The second SIGINT came 300ms after the first; the run's own
				// SIGINT must still wait for the 2s from the first one.
				if d := time.Duration(n) * time.Millisecond; d < interruptWait-200*time.Millisecond {
					t.Errorf("the run's SIGINT reached gcloud %s after the first signal, want about %s", d, interruptWait)
				}
			}
			checkOutput(t, out)
		})
	}
}

// TestStopChildSignalsOnlyBeforeTheReap stops a stand-in gcloud started as a
// run starts gcloud. A gcloud that still runs gets the signal; a gcloud that
// has already been reaped, while the exit has not reached stopChild yet, gets
// nothing: its id may name another process by then.
func TestStopChildSignalsOnlyBeforeTheReap(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	type outcome struct {
		End           string
		Sent, Refused int
		// LateSignal is true when a signal request after the reap was sent.
		LateSignal bool
	}
	tests := map[string]struct {
		mode string
		// sig is the signal stopChild is asked to send.
		sig syscall.Signal
		// reapFirst reaps gcloud after its exit and before stopChild runs,
		// and lets the exit reach stopChild only after stopChild asked for
		// its signal.
		reapFirst bool
		want      outcome
	}{
		"success: SIGTERM ends a running gcloud, and no signal follows the reap": {
			mode: "sleep",
			sig:  syscall.SIGTERM,
			want: outcome{End: "signal: terminated", Sent: 1, Refused: 0},
		},
		"error: a gcloud reaped before the stop is not signalled": {
			mode: "",
			// Signal 0 takes the path of SIGTERM through stopChild and does
			// nothing to a process that has the id by now, should the
			// refusal fail.
			sig:       0,
			reapFirst: true,
			want:      outcome{End: "exit status 0", Sent: 0, Refused: 1},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			setFake(t, tt.mode, "0")
			cmd := exec.Command(self)
			child, err := proc.StartChild(cmd)
			if err != nil {
				t.Fatalf("starting the stand-in gcloud: %v", err)
			}
			// Only a stand-in the test has not reaped is killed: after the
			// reap its id may name another process, and the cleanup must not
			// depend on the refusal that the test checks.
			t.Cleanup(func() {
				if cmd.ProcessState == nil {
					child.Signal(syscall.SIGKILL)
					child.Reap()
				}
			})
			done := make(chan struct{})
			if tt.reapFirst {
				child.Reap()
				go func() {
					// The exit reaches stopChild late, as when the goroutine
					// that observes it is not scheduled in time: once
					// stopChild asked for its signal, sent or refused, and at
					// the latest well before the grace after which stopChild
					// would ask for SIGKILL.
					for end := time.Now().Add(gcloudGrace / 2); time.Now().Before(end); time.Sleep(time.Millisecond) {
						if sent, refused := child.Signals(); sent+refused > 0 {
							break
						}
					}
					close(done)
				}()
			} else {
				go func() {
					<-child.Exited()
					close(done)
				}()
			}
			start := time.Now()
			stopChild(child, done, tt.sig)
			took := time.Since(start)
			got := outcome{}
			got.Sent, got.Refused = child.Signals()
			if ps := child.Reap(); ps != nil {
				got.End = ps.String()
			}
			got.LateSignal = child.Signal(0)
			t.Logf("stopChild returned after %s", took)
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("stopChild (-want +got):\n%s", diff)
			}
			if took > gcloudGrace {
				t.Errorf("stopChild took %s; the stand-in had ended, so it must return before the %s grace", took, gcloudGrace)
			}
		})
	}
}

func TestRunOneAtATime(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tests := map[string]struct {
		held     bool
		wantCode int
		wantLine string
		wantRun  bool
	}{
		"error: a profile in use by another run stops before gcloud runs": {
			held:     true,
			wantCode: exitBusy,
			wantLine: "another gcloud-login run is using this profile",
		},
		"success: a free profile is locked and gcloud runs": {
			wantCode: 4,
			wantLine: "account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: not used",
			wantRun:  true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			report := setFake(t, "", "4")
			profile := filepath.Join(t.TempDir(), "profile")
			if tt.held {
				// Another run holds the lock, through its own open file.
				f, held, err := lockProfile(profile)
				if err != nil || held {
					t.Fatalf("lockProfile: held %t, error %v", held, err)
				}
				t.Cleanup(func() { _ = f.Close() })
			}
			args := []string{
				"run", "--gcloud", self, "--timeout", "60s", "--user-data-dir", profile,
				"--account", "someone@example.com", "--port", strconv.Itoa(notChrome(t)), "--chrome", "/nonexistent/chrome",
			}
			var stderr bytes.Buffer
			code := realMain(args, &stderr)
			out := stderr.String()
			t.Logf("output:\n%s", out)
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			if !strings.Contains(out, diag.Prefix+tt.wantLine+"\n") {
				t.Errorf("output lacks %q", diag.Prefix+tt.wantLine)
			}
			if _, err := os.Stat(report); (err == nil) != tt.wantRun {
				t.Errorf("gcloud ran: %t, want %t", err == nil, tt.wantRun)
			}
			if _, err := os.Stat(profile + ".lock"); err != nil {
				t.Errorf("the lock file is not next to the profile directory: %v", err)
			}
			if !tt.held {
				// The run released the lock when it ended.
				f, held, err := lockProfile(profile)
				if err != nil || held {
					t.Fatalf("lockProfile after the run: held %t, error %v", held, err)
				}
				_ = f.Close()
			}
			checkOutput(t, out)
		})
	}
}

func TestLockProfileSpellings(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "profile"), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Mkdir(filepath.Join(realDir, "sub"), 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := os.Symlink(filepath.Join(realDir, "profile"), filepath.Join(base, "profile-link")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	tests := map[string]struct {
		first, second string
	}{
		"error: a symbolic link in the parent names the same directory": {
			first:  filepath.Join(realDir, "profile"),
			second: filepath.Join(link, "profile"),
		},
		"error: a trailing slash names the same directory": {
			first:  filepath.Join(realDir, "profile"),
			second: filepath.Join(realDir, "profile") + "/",
		},
		"error: a dot-dot segment names the same directory": {
			first:  filepath.Join(realDir, "profile"),
			second: realDir + "/sub/../profile",
		},
		"error: a symbolic link to the directory names the same directory": {
			first:  filepath.Join(realDir, "profile"),
			second: filepath.Join(base, "profile-link"),
		},
		"error: a directory not created yet, through a symbolic link in the parent": {
			first:  filepath.Join(realDir, "new"),
			second: filepath.Join(link, "new"),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f, held, err := lockProfile(tt.first)
			if err != nil || held {
				t.Fatalf("lockProfile(%q): held %t, error %v", tt.first, held, err)
			}
			g, held, err := lockProfile(tt.second)
			if err != nil || !held {
				if g != nil {
					_ = g.Close()
				}
				t.Errorf("lockProfile(%q) while %q is locked: held %t, error %v; want held", tt.second, tt.first, held, err)
			}
			_ = f.Close()
			g, held, err = lockProfile(tt.second)
			if err != nil || held {
				t.Fatalf("lockProfile(%q) after the release: held %t, error %v", tt.second, held, err)
			}
			_ = g.Close()
		})
	}
}

func TestRunRefusesALinkAtTheLockPath(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tests := map[string]struct {
		plant func(t *testing.T, lockPath, elsewhere string)
	}{
		"error: a symbolic link to a file that does not exist yet": {
			plant: func(t *testing.T, lockPath, elsewhere string) {
				if err := os.Symlink(elsewhere, lockPath); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
			},
		},
		"error: a directory": {
			plant: func(t *testing.T, lockPath, _ string) {
				if err := os.Mkdir(lockPath, 0o700); err != nil {
					t.Fatalf("Mkdir: %v", err)
				}
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			report := setFake(t, "", "0")
			base := t.TempDir()
			profile := filepath.Join(base, "profile")
			elsewhere := filepath.Join(base, "elsewhere")
			tt.plant(t, profile+".lock", elsewhere)
			args := []string{
				"run", "--gcloud", self, "--timeout", "60s", "--user-data-dir", profile,
				"--account", "someone@example.com", "--port", strconv.Itoa(notChrome(t)), "--chrome", "/nonexistent/chrome",
			}
			var stderr bytes.Buffer
			code := realMain(args, &stderr)
			out := stderr.String()
			t.Logf("output:\n%s", out)
			if code != exitUsage {
				t.Errorf("exit code = %d, want %d", code, exitUsage)
			}
			if want := diag.Prefix + "the profile lock is a symbolic link or not a regular file; remove it\n"; out != want {
				t.Errorf("output = %q, want %q", out, want)
			}
			if _, err := os.Lstat(elsewhere); err == nil {
				t.Errorf("the lock was created through the link at %s", elsewhere)
			}
			if _, err := os.Stat(report); err == nil {
				t.Errorf("gcloud ran, want it not run")
			}
		})
	}
}

func TestRunWithRunningDedicatedChrome(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	// The identity check needs the port on Chrome's command line, so this
	// Chrome gets a port the operating system handed out instead of picking
	// one itself.
	c := chrometest.Start(t, chrometest.FreePort(t))
	port, dir, pid := c.Port, c.Dir, c.PID
	tests := map[string]struct {
		dir       string
		mode      string
		wantCode  int
		wantLines []string
		report    string
	}{
		"success: identity verified, BROWSER points at this program, a foreign URL is refused, Chrome stays": {
			dir:      dir,
			mode:     "bad-url",
			wantCode: 5,
			wantLines: []string{
				fmt.Sprintf("using the dedicated Chrome that runs on port %d (headless)", port),
				"refused the URL from gcloud: the host is not accounts.google.com; gcloud falls back to the default browser",
				"account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: already running; no tab opened",
			},
			report: "browser-is-self=true\nsend-refused=true\n",
		},
		"error: a Chrome with another profile directory is refused": {
			dir:      filepath.Join(dir, "other"),
			mode:     "",
			wantCode: 5,
			wantLines: []string{
				"Chrome not used: the Chrome on the port was not started with the configured profile directory and port; gcloud will use its configured browser",
				"account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: not used",
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			report := setFake(t, tt.mode, "5")
			args := []string{
				"run", "--gcloud", self, "--timeout", "60s", "--user-data-dir", tt.dir,
				"--account", "someone@example.com", "--port", strconv.Itoa(port), "--chrome", "/nonexistent/chrome",
			}
			var stderr bytes.Buffer
			code := realMain(args, &stderr)
			out := stderr.String()
			t.Logf("output:\n%s", out)
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			for _, want := range tt.wantLines {
				if !strings.Contains(out, diag.Prefix+want+"\n") {
					t.Errorf("output lacks the line %q", diag.Prefix+want)
				}
			}
			if tt.report != "" {
				got, err := os.ReadFile(report)
				if err != nil {
					t.Fatalf("reading the report: %v", err)
				}
				if diff := gocmp.Diff(tt.report, string(got)); diff != "" {
					t.Errorf("stand-in gcloud report (-want +got):\n%s", diff)
				}
			}
			if err := syscall.Kill(pid, 0); err != nil {
				t.Errorf("the already running Chrome pid %d is gone after the run: %v", pid, err)
			}
			checkOutput(t, out)
		})
	}
}

// TestOpenTab covers what happens to the login URL when the tab cannot be
// known to exist: no other browser may be opened. The test Chrome is killed
// before the tab request, so the request cannot reach any page.
func TestOpenTab(t *testing.T) {
	const loginURL = "https://accounts.google.com/o/oauth2/auth?response_type=code" +
		"&client_id=32555940559.apps.googleusercontent.com" +
		"&redirect_uri=http%3A%2F%2Flocalhost%3A8085%2F" +
		"&scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform&state=" + canary
	u, err := authurl.Parse(loginURL)
	if err != nil {
		t.Fatalf("authurl.Parse: %v", err)
	}
	tests := map[string]struct {
		cancelled bool
		wantLines []string
		wantNote  string
	}{
		"error: after a signal, the deadline or gcloud's exit nothing is started": {
			cancelled: true,
			wantNote:  "already running; no tab opened",
		},
		"error: a tab request without an answer opens no other browser": {
			wantLines: []string{"received the login URL (accounts.google.com/o/oauth2/auth)", tabUnknownLine},
			wantNote:  "already running; a tab may be open",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := chrometest.Start(t, chrometest.FreePort(t))
			b, err := chrome.Attach(t.Context(), chrome.Config{Binary: chrometest.Binary, UserDataDir: c.Dir, Port: c.Port})
			if err != nil {
				t.Fatalf("chrome.Attach: %v", err)
			}
			c.Kill()
			var (
				stderr bytes.Buffer
				opened int
			)
			r := newRun(runConfig{account: "someone@example.com"}, diag.NewPrinter(&stderr))
			r.browser = b
			r.openURL = func(context.Context, string) error { opened++; return nil }
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			if tt.cancelled {
				cancel()
			}
			r.openTab(ctx, u)
			r.work.Wait()
			if r.tabID != "" {
				t.Errorf("openTab created the tab %q", r.tabID)
			}
			if opened != 0 {
				t.Errorf("the default browser was opened %d time(s), want never", opened)
			}
			var want string
			for _, line := range tt.wantLines {
				want += diag.Prefix + line + "\n"
			}
			if diff := gocmp.Diff(want, stderr.String()); diff != "" {
				t.Errorf("output mismatch (-want +got):\n%s", diff)
			}
			if got := r.chromeStep(-1); got != tt.wantNote {
				t.Errorf("chromeStep() = %q, want %q", got, tt.wantNote)
			}
			checkOutput(t, stderr.String())
		})
	}
}

// startChrome starts a headless Chrome through chrome.Ensure, as a run does
// when nothing listens on the port, with a temporary profile and a port the
// operating system handed out. Ensure runs the executable it is given, so a
// script stands in for it that runs Chrome headless; exec keeps the process
// id, so the process Ensure spawned is the Chrome that listens on the port.
// It returns the browser, the port and Chrome's process id as lsof reads it
// from the port.
func startChrome(t *testing.T) (b *chrome.Browser, port, pid int) {
	t.Helper()
	if _, err := os.Stat(chrometest.Binary); err != nil {
		t.Fatalf("this test needs Google Chrome at %q: %v", chrometest.Binary, err)
	}
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "chrome")
	// Without component updates Chrome leaves no
	// com.google.Chrome.chrome_chrome_url_fetcher_.* directory under $TMPDIR.
	script := "#!/bin/sh\nexec '" + chrometest.Binary + "' --headless=new --disable-component-update \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatalf("writing the wrapper: %v", err)
	}
	cfg := chrome.Config{Binary: wrapper, UserDataDir: filepath.Join(dir, "profile"), Port: chrometest.FreePort(t)}
	// Registered after t.TempDir, so it runs before the profile is removed,
	// and before Ensure, so it runs also when Ensure fails. A Chrome the test
	// left open is closed here; after an earlier Close this returns that
	// result and signals nothing. A Chrome that did not shut down through
	// Browser.close, including one that a failing Ensure stopped, left its
	// socket directory under $TMPDIR, named in the profile, so the name is
	// read only now.
	t.Cleanup(func() {
		if b != nil {
			_, _, _ = b.Close(context.WithoutCancel(t.Context()))
		}
		chrometest.RemoveSocketDir(t, chrometest.SocketDir(cfg.UserDataDir))
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	b, err := chrome.Ensure(ctx, cfg)
	if err != nil {
		t.Fatalf("chrome.Ensure: %v", err)
	}
	if !b.Started() {
		t.Fatalf("chrome.Ensure did not start Chrome on the free port %d", cfg.Port)
	}
	if pid = chrometest.ListenerPID(cfg.Port); pid <= 1 {
		t.Fatalf("lsof named no single listener on port %d", cfg.Port)
	}
	return b, cfg.Port, pid
}

// quitChrome sends Browser.close to the Chrome on port, which then quits as
// from its menu. chromedp refuses to send that command on the run's own
// connection, so it goes over a websocket connection of its own, to the
// address Chrome names on the port. pid is the Chrome that startChrome found
// on the port; the connection is dialled only while that process still
// listens there.
func quitChrome(t *testing.T, port, pid int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(port))+"/json/version", nil)
	if err != nil {
		t.Fatalf("building the /json/version request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("reading /json/version: %v", err)
	}
	var v struct {
		WS string `json:"webSocketDebuggerUrl"`
	}
	err = json.UnmarshalRead(resp.Body, &v)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("decoding /json/version: %v", err)
	}
	if got := chrometest.ListenerPID(port); got != pid {
		t.Fatalf("port %d is held by pid %d, not by the Chrome pid %d the test started; Browser.close is not sent", port, got, pid)
	}
	conn, err := remote.DialContext(ctx, v.WS)
	if err != nil {
		t.Fatalf("connecting to send Browser.close: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Write(ctx, &cdproto.Message{ID: 1, Method: browser.CommandClose}); err != nil {
		t.Fatalf("sending Browser.close: %v", err)
	}
}

// childState returns "running" or "zombie" while pid is a child of the test,
// and "gone" once it is reaped: the kernel then lists no process with that id
// whose parent is the test.
func childState(pid int) string {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	switch {
	case err != nil || kp.Proc.P_pid != int32(pid) || int(kp.Eproc.Ppid) != os.Getpid():
		return "gone"
	case kp.Proc.P_stat == 5: // SZOMB in <sys/proc.h>
		return "zombie"
	}
	return "running"
}

// TestChromeStepKeepChrome covers --keep-chrome for a Chrome this run
// started: one that still runs is left open, and one that has already ended
// goes through Close, so that it is reaped and the summary says how it ended.
func TestChromeStepKeepChrome(t *testing.T) {
	type outcome struct {
		Note string
		// Listens is true when Chrome still answers on its port after the
		// Chrome step.
		Listens bool
		// Chrome is how childState lists Chrome after the Chrome step.
		Chrome string
	}
	tests := map[string]struct {
		// quitFirst makes Chrome quit, as from its menu, and waits until the
		// run has seen its exit, before the Chrome step.
		quitFirst bool
		// headless says that the started Chrome runs headless, whatever the
		// flags asked for.
		headless bool
		want     outcome
	}{
		"success: a Chrome that still runs is kept open": {
			want: outcome{Note: "started and kept open", Listens: true, Chrome: "running"},
		},
		"success: a Chrome that runs headless is closed despite --keep-chrome": {
			headless: true,
			want:     outcome{Note: "started and closed", Listens: false, Chrome: "gone"},
		},
		"success: a Chrome that has already quit is closed and reaped": {
			quitFirst: true,
			want:      outcome{Note: "started and closed", Listens: false, Chrome: "gone"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			b, port, pid := startChrome(t)
			if tt.quitFirst {
				quitChrome(t, port, pid)
				for end := time.Now().Add(10 * time.Second); !b.Ended(); time.Sleep(20 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatalf("the exit of Chrome pid %d was not seen within 10s after Browser.close", pid)
					}
				}
			}
			r := newRun(runConfig{keepChrome: true}, diag.NewPrinter(io.Discard))
			r.browser, r.headless = b, tt.headless
			got := outcome{Note: r.chromeStep(0), Chrome: childState(pid)}
			if c, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second); err == nil {
				got.Listens = true
				_ = c.Close()
			}
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("the Chrome step with --keep-chrome (-want +got):\n%s", diff)
			}
		})
	}
}

// TestChromeStepSaysHowChromeEnded closes a Chrome the run started and checks
// that the summary tells Browser.close from SIGTERM. A listener of the test on
// [::1] at Chrome's debug port makes two processes listen there, so the check
// that the started Chrome holds the port fails and Close sends SIGTERM instead
// of Browser.close.
func TestChromeStepSaysHowChromeEnded(t *testing.T) {
	type outcome struct {
		Note string
		// Chrome is how childState lists Chrome after the Chrome step.
		Chrome string
	}
	tests := map[string]struct {
		// shareThePort listens on [::1] at Chrome's debug port before the
		// Chrome step.
		shareThePort bool
		want         outcome
	}{
		"success: Chrome quits on Browser.close": {
			want: outcome{Note: "started and closed", Chrome: "gone"},
		},
		"error: Chrome gets SIGTERM when Browser.close cannot be sent": {
			shareThePort: true,
			want: outcome{
				Note:   "started; sent SIGTERM because Browser.close failed: cannot confirm that the started Chrome holds the debug port (*errors.errorString)",
				Chrome: "gone",
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			b, port, pid := startChrome(t)
			if tt.shareThePort {
				ln, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
				if err != nil {
					t.Fatalf("listening on [::1]:%d next to Chrome: %v", port, err)
				}
				t.Cleanup(func() { _ = ln.Close() })
			}
			r := newRun(runConfig{}, diag.NewPrinter(io.Discard))
			r.browser = b
			got := outcome{Note: r.chromeStep(0), Chrome: childState(pid)}
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("the Chrome step (-want +got):\n%s", diff)
			}
		})
	}
}

// TestReleaseBrowser closes, through releaseBrowser, the Chrome a run started
// when a later step of prepare failed. A close that fails is printed with its
// cause described by type only, and the run goes on without the browser.
func TestReleaseBrowser(t *testing.T) {
	type outcome struct {
		Out     string
		Closes  int
		Browser bool
		// Chrome is how childState lists Chrome after releaseBrowser.
		Chrome string
	}
	tests := map[string]struct {
		// closeErr is what the close returns after it closed Chrome.
		closeErr error
		want     outcome
	}{
		"error: a failed close of the started Chrome is printed": {
			closeErr: diag.Wrap("cannot read the started Chrome's process group, so it was killed", fmt.Errorf("reading process group: %w", unix.EIO)),
			want: outcome{
				Out:    diag.Prefix + "closing the started Chrome failed (syscall.Errno)\n",
				Closes: 1,
				Chrome: "gone",
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			b, _, pid := startChrome(t)
			var stderr bytes.Buffer
			r := newRun(runConfig{}, diag.NewPrinter(&stderr))
			r.browser = b
			closes := 0
			r.closeStarted = func(ctx context.Context, b *chrome.Browser) (bool, error) {
				closes++
				if _, _, err := b.Close(ctx); err != nil {
					t.Errorf("closing the started Chrome: %v", err)
				}
				return false, tt.closeErr
			}
			r.releaseBrowser()
			got := outcome{Out: stderr.String(), Closes: closes, Browser: r.browser != nil, Chrome: childState(pid)}
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("releaseBrowser (-want +got):\n%s", diff)
			}
		})
	}
}

// syncBuffer collects output that is written and read concurrently.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// loginURL returns an authorization URL that passes the guard, with gcloud's
// loopback listener on port.
func loginURL(port int) string {
	return "https://accounts.google.com/o/oauth2/auth?response_type=code" +
		"&client_id=32555940559.apps.googleusercontent.com" +
		"&redirect_uri=http%3A%2F%2Flocalhost%3A" + strconv.Itoa(port) + "%2F" +
		"&scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform&state=" + canary
}

// loginSite is a test Chrome whose resolver sends accounts.google.com to a
// local TLS server and every other host except localhost nowhere, so that no
// request leaves the machine.
type loginSite struct {
	c     *chrometest.Chrome
	mu    sync.Mutex
	paths []string
}

// startLoginSite starts the server and the Chrome. The server answers the
// authorization path with a redirect to next and serves a password challenge
// page, which moves on to then after a second when then is not empty, as
// after the human finished it; it records the paths of these two pages only,
// because Chrome asks the host for other paths on its own, such as its
// signed-in accounts.
func startLoginSite(t *testing.T, next, then string) *loginSite {
	t.Helper()
	s := &loginSite{}
	fx := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/o/oauth2/auth":
			s.note(r)
			http.Redirect(w, r, next, http.StatusFound)
		case "/v3/signin/challenge/pwd":
			s.note(r)
			page := "<!doctype html><title>Enter your password</title>"
			if then != "" {
				page += "<script>setTimeout(() => { location.href = " + strconv.Quote(then) + "; }, 1000);</script>"
			}
			_, _ = w.Write([]byte(page))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fx.Close)
	_, fport, err := net.SplitHostPort(fx.Listener.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	s.c = chrometest.Start(t, chrometest.FreePort(t),
		"--host-resolver-rules=MAP accounts.google.com 127.0.0.1:"+fport+",MAP * ~NOTFOUND,EXCLUDE localhost", "--ignore-certificate-errors")
	return s
}

func (s *loginSite) note(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paths = append(s.paths, r.URL.EscapedPath())
}

func (s *loginSite) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.paths)
}

// args returns the arguments of a run against the site's Chrome.
func (s *loginSite) args(self string) []string {
	return []string{
		"run", "--gcloud", self, "--timeout", "60s", "--user-data-dir", s.c.Dir,
		"--account", "someone@example.com", "--port", strconv.Itoa(s.c.Port), "--chrome", "/nonexistent/chrome",
	}
}

// closeTab closes, as a human would, the one page of the site's Chrome whose
// URL starts with prefix.
func (s *loginSite) closeTab(t *testing.T, prefix string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	b, err := chrome.Attach(ctx, chrome.Config{Binary: chrometest.Binary, UserDataDir: s.c.Dir, Port: s.c.Port})
	if err != nil {
		t.Fatalf("chrome.Attach: %v", err)
	}
	defer b.Release()
	targets, err := chromedp.Targets(b.Context())
	if err != nil {
		t.Fatalf("chromedp.Targets: %v", err)
	}
	var login []target.ID
	for _, info := range targets {
		if info.Type == "page" && strings.HasPrefix(info.URL, prefix) {
			login = append(login, info.TargetID)
		}
	}
	if len(login) != 1 {
		t.Fatalf("found %d tab(s) under the prefix %q, want 1", len(login), prefix)
	}
	if err := b.CloseTab(ctx, login[0]); err != nil {
		t.Fatalf("CloseTab: %v", err)
	}
}

// waitOutput waits until out holds text.
func waitOutput(t *testing.T, out *syncBuffer, d time.Duration, text string) {
	t.Helper()
	for end := time.Now().Add(d); !strings.Contains(out.String(), text); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the output did not contain %q within %s; output:\n%s", text, d, redacted(out.String()))
		}
	}
}

// directRun returns a run against the site's Chrome as runCmd would build it,
// for tests that replace a part of it. Its opener fails the test.
func directRun(t *testing.T, s *loginSite, out *syncBuffer) *run {
	r := newRun(runConfig{
		account:     "someone@example.com",
		userDataDir: s.c.Dir,
		port:        s.c.Port,
		chromeBin:   "/nonexistent/chrome",
		timeout:     60 * time.Second,
		gcloudArgs:  defaultGcloudArgs,
	}, diag.NewPrinter(out))
	r.openURL = func(context.Context, string) error {
		t.Error("the system default browser was asked to open the login")
		return nil
	}
	return r
}

// executeDirect runs r as runCmd would, without a signal.
func executeDirect(t *testing.T, r *run, self string) int {
	return r.execute(t.Context(), self, func() bool { return false }, func() os.Signal { return nil })
}

// TestRunAbortsWhenTheTabIsClosed runs the whole wrapper against a test
// Chrome and a local copy of the sign-in pages. The stand-in gcloud hands its
// URL over and waits; the test closes the login tab as a human would, and the
// run must abort the login, whether or not the driver could attach to the tab.
// withWindow makes the run treat the Chrome in use as one with a window, as
// with --headless=false and a headed Chrome, for the rest of the test. The
// test Chrome itself always runs headless.
func withWindow(t *testing.T) {
	t.Helper()
	prev := browserHeadless
	browserHeadless = func(*chrome.Browser) bool { return false }
	t.Cleanup(func() { browserHeadless = prev })
}

func TestRunAbortsWhenTheTabIsClosed(t *testing.T) {
	withWindow(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tests := map[string]struct {
		// attachFails makes the attach to the tab fail, so that no driver
		// runs and the tab is only watched.
		attachFails bool
		wait        string
		wantSummary string
	}{
		"error: the tab the driver drives is closed": {
			wait:        "waiting for you in Chrome: sign-in challenge",
			wantSummary: "account click: no; password typed: no; allow click: no; waited for you: yes; handed to you: no; chrome: already running; the login tab was closed",
		},
		"error: the tab the program could not attach to is closed": {
			attachFails: true,
			wait:        "cannot attach to the tab (*errors.errorString); finish in the Chrome tab",
			wantSummary: "account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: already running; the login tab was closed",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			site := startLoginSite(t, "/v3/signin/challenge/pwd?state="+canary, "")
			report := setFake(t, "send-url", "0")
			t.Setenv(fakeURL, loginURL(8085))
			out := &syncBuffer{}
			done := make(chan int, 1)
			if tt.attachFails {
				r := directRun(t, site, out)
				r.attachTab = func(context.Context, context.Context, target.ID) (*flow.Tab, error) {
					return nil, diag.Wrap("cannot attach to the tab", errors.New("refused by the test"))
				}
				go func() { done <- executeDirect(t, r, self) }()
			} else {
				go func() { done <- realMain(site.args(self), out) }()
			}

			waitOutput(t, out, 30*time.Second, tt.wait)
			// The tab shows the page the human would finish.
			for end := time.Now().Add(30 * time.Second); len(site.seen()) < 2; time.Sleep(50 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("the tab did not reach the challenge page within 30s; output:\n%s", out.String())
				}
			}
			closed := time.Now()
			site.closeTab(t, "https://accounts.google.com/")

			var code int
			select {
			case code = <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("the run did not end within 30s after the tab was closed; output:\n%s", out.String())
			}
			took := time.Since(closed)
			output := out.String()
			t.Logf("the run ended %s after the tab was closed; output:\n%s", took.Round(time.Millisecond), output)
			if code != exitFail {
				t.Errorf("exit code = %d, want %d", code, exitFail)
			}
			if took > gcloudGrace+5*time.Second {
				t.Errorf("the run took %s after the tab was closed", took)
			}
			for _, want := range []string{"the login tab was closed; login aborted", tt.wantSummary} {
				if !strings.Contains(output, diag.Prefix+want+"\n") {
					t.Errorf("output lacks the line %q", diag.Prefix+want)
				}
			}
			if got, err := os.ReadFile(report); err != nil || string(got) != "sent=true\n" {
				t.Errorf("stand-in gcloud report = %q, %v; want the URL handed over", got, err)
			}
			if diff := gocmp.Diff([]string{"/o/oauth2/auth", "/v3/signin/challenge/pwd"}, site.seen()); diff != "" {
				t.Errorf("fixture requests mismatch (-want +got):\n%s", diff)
			}
			if err := syscall.Kill(site.c.PID, 0); err != nil {
				t.Errorf("the already running Chrome pid %d is gone after the run: %v", site.c.PID, err)
			}
			checkOutput(t, output)
		})
	}
}

// redirectPort listens on a free port in gcloud's range on both loopback
// addresses, as gcloud's own listener for the authorization code, and returns
// it. Its page says that the code was received.
func redirectPort(t *testing.T) int {
	t.Helper()
	page := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<!doctype html><title>received</title>"))
	})
	for port := authurl.MinRedirectPort; port <= authurl.MaxRedirectPort; port++ {
		v4, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			continue
		}
		v6, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
		if err != nil {
			_ = v4.Close()
			continue
		}
		for _, ln := range []net.Listener{v4, v6} {
			srv := &http.Server{Handler: page, ReadHeaderTimeout: 5 * time.Second}
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() { _ = srv.Close() })
		}
		return port
	}
	t.Fatalf("no free port in %d-%d", authurl.MinRedirectPort, authurl.MaxRedirectPort)
	return 0
}

// TestRunKeepsWaitingWhenTheDoneTabIsClosed closes the tab after it reached
// gcloud's listener: that is not an abort, and the run waits for gcloud and
// takes its exit code.
func TestRunKeepsWaitingWhenTheDoneTabIsClosed(t *testing.T) {
	withWindow(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	port := redirectPort(t)
	// The tab shows a sign-in page before it reaches gcloud's listener, as in
	// a real login.
	site := startLoginSite(t, "/v3/signin/challenge/pwd?state="+canary, "http://localhost:"+strconv.Itoa(port)+"/?code="+canary+"&state="+canary)
	report := setFake(t, "send-url-wait", "0")
	goFile := filepath.Join(t.TempDir(), "go")
	t.Setenv(fakeGo, goFile)
	t.Setenv(fakeURL, loginURL(port))
	out := &syncBuffer{}
	r := directRun(t, site, out)
	done := make(chan int, 1)
	go func() { done <- executeDirect(t, r, self) }()

	waitOutput(t, out, 30*time.Second, "the login reached gcloud; the driver stops")
	site.closeTab(t, "http://localhost:"+strconv.Itoa(port)+"/")
	// Long enough for more than the failed reads that make a tab count as
	// lost.
	select {
	case code := <-done:
		t.Fatalf("the run ended with %d while gcloud still ran; output:\n%s", code, out.String())
	case <-time.After(3 * time.Second):
	}
	if err := os.WriteFile(goFile, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	var code int
	select {
	case code = <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("the run did not end within 30s after gcloud exited; output:\n%s", out.String())
	}
	output := out.String()
	t.Logf("output:\n%s", output)
	if code != 0 {
		t.Errorf("exit code = %d, want gcloud's 0", code)
	}
	if strings.Contains(output, "login aborted") {
		t.Errorf("the run aborted the login after the tab reached gcloud's listener")
	}
	if !strings.Contains(output, diag.Prefix+"account click: no; password typed: no; allow click: no; waited for you: yes; handed to you: no; chrome: already running; ") {
		t.Errorf("output lacks the summary line")
	}
	if got, err := os.ReadFile(report); err != nil || string(got) != "sent=true\n" {
		t.Errorf("stand-in gcloud report = %q, %v; want the URL handed over", got, err)
	}
	checkOutput(t, output)
}

// TestRunPassesSIGTERMOnWhileChromeHangs sends SIGTERM to the run while it
// drives a tab of a Chrome that stopped answering: the signal must reach
// gcloud at once, not after the DevTools calls in flight gave up.
func TestRunPassesSIGTERMOnWhileChromeHangs(t *testing.T) {
	withWindow(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	site := startLoginSite(t, "/v3/signin/challenge/pwd?state="+canary, "")
	// Registered after the Chrome, so it runs before the Chrome's teardown.
	t.Cleanup(func() { _ = syscall.Kill(site.c.PID, syscall.SIGCONT) })
	report := setFake(t, "send-url-term", "0")
	t.Setenv(fakeURL, loginURL(8085))
	out := &syncBuffer{}
	done := make(chan int, 1)
	go func() { done <- realMain(site.args(self), out) }()

	waitOutput(t, out, 30*time.Second, "waiting for you in Chrome: sign-in challenge")
	if err := syscall.Kill(site.c.PID, syscall.SIGSTOP); err != nil {
		t.Fatalf("stopping Chrome: %v", err)
	}
	sent := time.Now()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("sending SIGTERM: %v", err)
	}
	var code int
	select {
	case code = <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("the run did not end within 30s after SIGTERM; output:\n%s", out.String())
	}
	output := out.String()
	t.Logf("the run ended %s after SIGTERM; output:\n%s", time.Since(sent).Round(time.Millisecond), output)
	if code != exitInterrupt {
		t.Errorf("exit code = %d, want %d", code, exitInterrupt)
	}
	got, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("the stand-in gcloud wrote no report: %v", err)
	}
	var at int64
	if _, err := fmt.Sscanf(string(got), "sent=true\nterm-at=%d\n", &at); err != nil {
		t.Fatalf("report = %q, want the URL handed over and the time of SIGTERM: %v", got, err)
	}
	d := time.Unix(0, at).Sub(sent)
	t.Logf("SIGTERM reached gcloud %s after the run got it", d)
	if d > time.Second {
		t.Errorf("SIGTERM reached gcloud %s after the run got it, want within 1s", d)
	}
	checkOutput(t, output)
}

// TestRunOpensNothingAfterGcloudExited stops the Chrome before the tab is
// requested and lets gcloud exit while the request is in flight: no other
// browser may be opened for the login.
func TestRunOpensNothingAfterGcloudExited(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	site := startLoginSite(t, "/v3/signin/challenge/pwd?state="+canary, "")
	// Registered after the Chrome, so it runs before the Chrome's teardown.
	t.Cleanup(func() { _ = syscall.Kill(site.c.PID, syscall.SIGCONT) })
	report := setFake(t, "stop-browser-send-url", "0")
	t.Setenv(fakeURL, loginURL(8085))
	t.Setenv(fakeStopPID, strconv.Itoa(site.c.PID))
	out := &syncBuffer{}
	r := directRun(t, site, out)
	var opened atomic.Int32
	r.openURL = func(context.Context, string) error {
		opened.Add(1)
		return nil
	}
	code := executeDirect(t, r, self)
	output := out.String()
	t.Logf("output:\n%s", output)
	if code != 0 {
		t.Errorf("exit code = %d, want gcloud's 0", code)
	}
	if n := opened.Load(); n != 0 {
		t.Errorf("the system default browser was asked %d time(s), want never", n)
	}
	for _, want := range []string{
		"received the login URL (accounts.google.com/o/oauth2/auth)",
		// The test Chrome runs headless, so the line sends the user to the
		// URL that gcloud printed, not to the tab.
		tabUnknownHeadlessLine,
		"account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: already running; a tab may be open",
	} {
		if !strings.Contains(output, diag.Prefix+want+"\n") {
			t.Errorf("output lacks the line %q", diag.Prefix+want)
		}
	}
	if got, err := os.ReadFile(report); err != nil || string(got) != "sent=true\n" {
		t.Errorf("stand-in gcloud report = %q, %v; want the URL handed over", got, err)
	}
	checkOutput(t, output)
}

// TestStartIfLive checks the step that starts the system opener: it starts
// nothing once the run has ended.
func TestStartIfLive(t *testing.T) {
	tests := map[string]struct {
		ended     bool
		wantStart bool
	}{
		"success: the process starts while the run lasts": {wantStart: true},
		"error: nothing starts after the run ended":       {ended: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRun(runConfig{}, diag.NewPrinter(io.Discard))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.ended {
				r.end(cancel)
			}
			marker := filepath.Join(t.TempDir(), "started")
			cmd := exec.Command("/usr/bin/touch", marker)
			err := r.startIfLive(ctx, cmd)
			if err == nil {
				_ = cmd.Wait()
			}
			if (err == nil) != tt.wantStart {
				t.Errorf("startIfLive() error = %v, want a start: %t", err, tt.wantStart)
			}
			if _, serr := os.Stat(marker); (serr == nil) != tt.wantStart {
				t.Errorf("the process ran: %t, want %t", serr == nil, tt.wantStart)
			}
			if !tt.wantStart && !errors.Is(err, context.Canceled) {
				t.Errorf("startIfLive() error = %v, want context.Canceled", err)
			}
		})
	}
}

// TestNoteLateLoss checks the reading of a tab loss that was reported while
// the wait loop took gcloud's exit instead: the summary then says the tab was
// closed, not that it was left open.
func TestNoteLateLoss(t *testing.T) {
	tests := map[string]struct {
		reported    bool
		wantTabLost bool
	}{
		"success: a loss reported together with gcloud's exit is noted": {reported: true, wantTabLost: true},
		"success: no loss reported":                                     {},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRun(runConfig{}, diag.NewPrinter(io.Discard))
			if tt.reported {
				r.lost <- struct{}{}
			}
			r.noteLateLoss()
			if r.tabLost != tt.wantTabLost {
				t.Errorf("tabLost = %t, want %t", r.tabLost, tt.wantTabLost)
			}
			select {
			case <-r.lost:
				t.Errorf("the loss report is still pending after noteLateLoss")
			default:
			}
		})
	}
}
