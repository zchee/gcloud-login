package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	gocmp "github.com/google/go-cmp/cmp"

	"github.com/zchee/gcloud-login/internal/authurl"
	"github.com/zchee/gcloud-login/internal/chrometest"
	"github.com/zchee/gcloud-login/internal/diag"
)

// adcLoginURL returns an authorization URL of the client of
// `gcloud auth application-default login` that passes the guard, with
// gcloud's loopback listener on port.
func adcLoginURL(port int) string {
	return "https://accounts.google.com/o/oauth2/auth?response_type=code" +
		"&client_id=" + authurl.ADCClientID +
		"&redirect_uri=http%3A%2F%2Flocalhost%3A" + strconv.Itoa(port) + "%2F" +
		"&scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fsqlservice.login&state=" + canary
}

func TestParseRunLogins(t *testing.T) {
	dir := t.TempDir()
	tests := map[string]struct {
		args    []string
		want    []login
		wantErr string
	}{
		"success: the default command, whose URL must be of the CLI's client": {
			want: []login{{args: defaultGcloudArgs, clientID: authurl.ClientID}},
		},
		"success: the default command passed after --": {
			args: []string{"--", "auth", "login", "--update-adc"},
			want: []login{{args: defaultGcloudArgs, clientID: authurl.ClientID}},
		},
		"success: other gcloud arguments, whose URL may be of either client": {
			args: []string{"--", "auth", "application-default", "login"},
			want: []login{{args: []string{"auth", "application-default", "login"}}},
		},
		"success: --adc runs the CLI's login without --update-adc, then the application-default login": {
			args: []string{"--adc"},
			want: []login{
				{args: []string{"auth", "login"}, clientID: authurl.ClientID, name: "gcloud auth login"},
				{args: []string{"auth", "application-default", "login"}, clientID: authurl.ADCClientID, name: "gcloud auth application-default login"},
			},
		},
		"error: --adc with gcloud arguments": {
			args:    []string{"--adc", "--", "auth", "list"},
			wantErr: "--adc runs gcloud auth login and gcloud auth application-default login itself and takes no gcloud arguments",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg, err := parseRun(append([]string{"--user-data-dir", dir}, tt.args...))
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("parseRun(%q) error = %v, want %q", tt.args, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRun(%q) error = %v", tt.args, err)
			}
			if diff := gocmp.Diff(tt.want, cfg.logins(), gocmp.AllowUnexported(login{})); diff != "" {
				t.Errorf("logins of %q (-want +got):\n%s", tt.args, diff)
			}
		})
	}
}

// TestRunADCWithoutChrome runs both commands of --adc when no Chrome can be
// used, so that each gcloud logs in through its configured browser: the
// second command runs only after the first exited 0, and the run takes the
// code of the last command it ran.
func TestRunADCWithoutChrome(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	const summary = "account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: not used"
	tests := map[string]struct {
		exit, adcExit string
		wantCode      int
		wantArgs      string
		wantLines     []string
		// wantSecond is whether the second login was announced.
		wantSecond bool
	}{
		"success: the second command runs after the first exited 0": {
			exit:       "0",
			adcExit:    "0",
			wantCode:   0,
			wantArgs:   "auth login\nauth application-default login\n",
			wantLines:  []string{"login 1 of 2: gcloud auth login", "login 2 of 2: gcloud auth application-default login", summary},
			wantSecond: true,
		},
		"error: the run takes the code of the second command": {
			exit:       "0",
			adcExit:    "5",
			wantCode:   5,
			wantArgs:   "auth login\nauth application-default login\n",
			wantLines:  []string{"login 2 of 2: gcloud auth application-default login", summary},
			wantSecond: true,
		},
		"error: the second command does not run when the first fails": {
			exit:      "7",
			adcExit:   "0",
			wantCode:  7,
			wantArgs:  "auth login\n",
			wantLines: []string{"login 1 of 2: gcloud auth login", summary},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			setFake(t, "", tt.exit)
			t.Setenv(fakeExit+adcSuffix, tt.adcExit)
			argsLog := filepath.Join(t.TempDir(), "args")
			t.Setenv(fakeArgsLog, argsLog)
			t.Setenv("BROWSER", "sentinel-browser")
			args := []string{
				"run", "--gcloud", self, "--timeout", "60s", "--user-data-dir", t.TempDir(),
				"--account", "someone@example.com", "--port", strconv.Itoa(notChrome(t)), "--chrome", "/nonexistent/chrome", "--adc",
			}
			var stderr bytes.Buffer
			code := realMain(args, &stderr)
			out := stderr.String()
			t.Logf("output:\n%s", out)
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			got, err := os.ReadFile(argsLog)
			if err != nil {
				t.Fatalf("reading the arguments gcloud was started with: %v", err)
			}
			if diff := gocmp.Diff(tt.wantArgs, string(got)); diff != "" {
				t.Errorf("the gcloud commands, in order (-want +got):\n%s", diff)
			}
			for _, want := range tt.wantLines {
				if !strings.Contains(out, diag.Prefix+want+"\n") {
					t.Errorf("output lacks the line %q", diag.Prefix+want)
				}
			}
			if got := strings.Contains(out, "login 2 of 2"); got != tt.wantSecond {
				t.Errorf("the second login was announced: %t, want %t", got, tt.wantSecond)
			}
			wantSummaries := 1
			if tt.wantSecond {
				wantSummaries = 2
			}
			if n := strings.Count(out, diag.Prefix+summary+"\n"); n != wantSummaries {
				t.Errorf("%d summary lines, want one per login run: %d", n, wantSummaries)
			}
			checkOutput(t, out)
		})
	}
}

// TestRunADC runs both logins of --adc in a headless Chrome that the run
// starts, against the stand-in site, with --password-env. The first login
// goes through the password page and types the password; the second one finds
// the browser signed in, goes from the chooser to the consent page, and gets
// no password. Each gcloud command hands over a URL of its own client through
// a socket of its own, and the second command's URL must be of the client of
// `gcloud auth application-default login`: one of the CLI's client is refused.
func TestRunADC(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	const reached = "the login reached gcloud; the driver stops"
	tests := map[string]struct {
		adcURL func(port int) string
		// passwordAlways makes the site ask for the password in the second
		// login too.
		passwordAlways bool
		// wait is the line that ends the wait for the second login.
		wait          string
		wantCode      int
		wantLines     []string
		wantADCReport string
		wantReached   int
		wantSubmits   []bool
	}{
		"success: the run clicks through both logins and types the password only in the first": {
			adcURL: adcLoginURL,
			wait:   reached,
			wantLines: []string{
				"login 1 of 2: gcloud auth login",
				"password: typed and submitted",
				"account click: yes; password typed: yes; allow click: yes; waited for you: no; handed to you: no; chrome: kept for the next login; tab closed",
				"login 2 of 2: gcloud auth application-default login",
				"account click: yes; password typed: no; allow click: yes; waited for you: no; handed to you: no; chrome: started and closed",
			},
			wantADCReport: "opened=true\n",
			wantReached:   2,
			wantSubmits:   []bool{true},
		},
		"error: a headless second login that needs the password, which the first login used, stops at once": {
			adcURL:         adcLoginURL,
			passwordAlways: true,
			wait:           headlessAbortLine,
			wantCode:       exitFail,
			wantLines: []string{
				"account click: yes; password typed: yes; allow click: yes; waited for you: no; handed to you: no; chrome: kept for the next login; tab closed",
				"password page; Chrome runs headless, so this cannot be finished in the browser: rerun with --headless=false",
				headlessAbortLine,
				"account click: yes; password typed: no; allow click: no; waited for you: no; handed to you: yes; chrome: started and closed",
			},
			wantADCReport: "opened=true\n",
			wantReached:   1,
			wantSubmits:   []bool{true},
		},
		"error: the application-default login refuses a URL of the CLI's client": {
			adcURL: loginURL,
			wait:   "refused the URL from gcloud",
			wantLines: []string{
				"account click: yes; password typed: yes; allow click: yes; waited for you: no; handed to you: no; chrome: kept for the next login; tab closed",
				"refused the URL from gcloud: its client_id is not the one this gcloud command asks for; gcloud falls back to the default browser",
				"account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: started and closed",
			},
			wantADCReport: "opened=false\n",
			wantReached:   1,
			wantSubmits:   []bool{true},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			port := redirectPort(t)
			site := newPasswordSite(t, port)
			site.passwordAlways = tt.passwordAlways
			binary, profile := site.chromeForRun(t)
			chromePort := chrometest.FreePort(t)
			report := setFake(t, "browser-open", "0")
			adcReport := filepath.Join(t.TempDir(), "report-adc")
			t.Setenv(fakeReport+adcSuffix, adcReport)
			t.Setenv(fakeURL, loginURL(port))
			t.Setenv(fakeURL+adcSuffix, tt.adcURL(port))
			argsLog := filepath.Join(t.TempDir(), "args")
			t.Setenv(fakeArgsLog, argsLog)
			// Each gcloud command waits on its own file before it exits, as
			// gcloud waits for the authorization code.
			firstGo, lastGo := filepath.Join(t.TempDir(), "go-first"), filepath.Join(t.TempDir(), "go-last")
			t.Setenv(fakeGo, firstGo)
			t.Setenv(fakeGo+adcSuffix, lastGo)
			t.Setenv(secretEnv, secretCanary)
			args := []string{
				"run", "--gcloud", self, "--timeout", "90s", "--user-data-dir", profile,
				"--account", "someone@example.com", "--port", strconv.Itoa(chromePort), "--chrome", binary,
				"--password-env", secretEnv, "--adc",
			}

			out := &syncBuffer{}
			done := make(chan int, 1)
			go func() { done <- realMain(args, out) }()
			letExit := func(path string) {
				if err := os.WriteFile(path, nil, 0o600); err != nil && !errors.Is(err, os.ErrExist) {
					t.Errorf("letting the stand-in gcloud exit: %v", err)
				}
			}
			finished := false
			t.Cleanup(func() {
				if finished {
					return
				}
				letExit(firstGo)
				letExit(lastGo)
				select {
				case <-done:
				case <-time.After(60 * time.Second):
					t.Errorf("the run did not end within 60s after gcloud was let exit; output:\n%s", redacted(out.String()))
				}
			})

			waitCount(t, out, 60*time.Second, reached, 1)
			letExit(firstGo)
			waitOutput(t, out, 60*time.Second, "login 2 of 2: gcloud auth application-default login")
			if tt.wait == reached {
				waitCount(t, out, 60*time.Second, reached, 2)
			} else {
				waitOutput(t, out, 60*time.Second, tt.wait)
			}
			letExit(lastGo)
			var code int
			select {
			case code = <-done:
				finished = true
			case <-time.After(60 * time.Second):
				t.Fatalf("the run did not end within 60s after gcloud exited; output:\n%s", redacted(out.String()))
			}

			output := out.String()
			t.Logf("output:\n%s", redacted(output))
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			for _, want := range append([]string{fmt.Sprintf("started the dedicated Chrome on port %d (headless)", chromePort)}, tt.wantLines...) {
				if !strings.Contains(output, diag.Prefix+want+"\n") {
					t.Errorf("output lacks the line %q", diag.Prefix+want)
				}
			}
			if n := strings.Count(output, diag.Prefix+reached+"\n"); n != tt.wantReached {
				t.Errorf("the tab reached gcloud %d time(s), want %d", n, tt.wantReached)
			}
			if got, err := os.ReadFile(argsLog); err != nil || string(got) != "auth login\nauth application-default login\n" {
				t.Errorf("the gcloud commands, in order: %q, %v; want auth login, then auth application-default login", got, err)
			}
			if got, err := os.ReadFile(report); err != nil || string(got) != "opened=true\n" {
				t.Errorf("first stand-in gcloud report = %q, %v; want the open side run", got, err)
			}
			if got, err := os.ReadFile(adcReport); err != nil || string(got) != tt.wantADCReport {
				t.Errorf("second stand-in gcloud report = %q, %v; want %q", got, err, tt.wantADCReport)
			}
			submits, canaries, _ := site.received()
			if diff := gocmp.Diff(tt.wantSubmits, submits); diff != "" {
				t.Errorf("submits of the password form, each true when it carried exactly the password (-want +got):\n%s", diff)
			}
			if canaries != 1 {
				t.Errorf("the password arrived at the site %d time(s), want 1", canaries)
			}
			if strings.Contains(output, secretCanary) {
				t.Errorf("the output holds the password")
			}
			if pid := chrometest.ListenerPID(chromePort); pid > 0 {
				t.Errorf("pid %d still listens on the port of the Chrome the run started and closed", pid)
			}
			checkOutput(t, output)
		})
	}
}

// waitCount waits until out holds text at least n times.
func waitCount(t *testing.T, out *syncBuffer, d time.Duration, text string, n int) {
	t.Helper()
	for end := time.Now().Add(d); strings.Count(out.String(), text) < n; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the output did not contain %q %d time(s) within %s; output:\n%s", text, n, d, redacted(out.String()))
		}
	}
}

// TestRunEndsBeforeGcloud runs with a timeout that expires before gcloud
// starts: no gcloud runs, with or without --adc, and the line that says why
// follows the summary.
func TestRunEndsBeforeGcloud(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	const summary = "account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: not used"
	tests := map[string]struct {
		flags []string
	}{
		"error: the default command does not start":        {},
		"error: the first command of --adc does not start": {flags: []string{"--adc"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			setFake(t, "", "0")
			argsLog := filepath.Join(t.TempDir(), "args")
			t.Setenv(fakeArgsLog, argsLog)
			args := append([]string{
				"run", "--gcloud", self, "--timeout", "1ns", "--user-data-dir", t.TempDir(),
				"--account", "someone@example.com", "--port", strconv.Itoa(notChrome(t)), "--chrome", "/nonexistent/chrome",
			}, tt.flags...)
			var stderr bytes.Buffer
			code := realMain(args, &stderr)
			out := stderr.String()
			t.Logf("output:\n%s", out)
			if code != exitFail {
				t.Errorf("exit code = %d, want %d", code, exitFail)
			}
			if b, err := os.ReadFile(argsLog); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("gcloud ran with %q, want it not started", b)
			}
			end := diag.Prefix + summary + "\n" + diag.Prefix + "timeout before gcloud started\n"
			if !strings.HasSuffix(out, end) {
				t.Errorf("output does not end with the summary and then the timeout line %q", end)
			}
			if strings.Contains(out, "login 2 of 2") {
				t.Errorf("the second login was announced")
			}
			checkOutput(t, out)
		})
	}
}
