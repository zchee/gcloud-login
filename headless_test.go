package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	gocmp "github.com/google/go-cmp/cmp"

	"github.com/zchee/gcloud-auth-automation/internal/diag"
	"github.com/zchee/gcloud-auth-automation/internal/flow"
)

func TestParseRunHeadless(t *testing.T) {
	dir := t.TempDir()
	tests := map[string]struct {
		args         []string
		wantHeadless bool
		wantKeep     bool
		wantErr      string
	}{
		"success: headless by default": {
			wantHeadless: true,
		},
		"success: --headless=false asks for a window": {
			args: []string{"--headless=false"},
		},
		"success: --keep-chrome with --headless=false": {
			args:     []string{"--headless=false", "--keep-chrome"},
			wantKeep: true,
		},
		"error: --keep-chrome with the default headless Chrome": {
			args:    []string{"--keep-chrome"},
			wantErr: "--keep-chrome needs --headless=false: a headless Chrome left running would keep the debug port of the signed-in profile open with no window",
		},
		"error: --keep-chrome with --headless": {
			args:    []string{"--keep-chrome", "--headless"},
			wantErr: "--keep-chrome needs --headless=false: a headless Chrome left running would keep the debug port of the signed-in profile open with no window",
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
			got := struct{ Headless, Keep bool }{cfg.headless, cfg.keepChrome}
			want := struct{ Headless, Keep bool }{tt.wantHeadless, tt.wantKeep}
			if diff := gocmp.Diff(want, got); diff != "" {
				t.Errorf("parseRun(%q) mismatch (-want +got):\n%s", tt.args, diff)
			}
		})
	}
}

// TestRunAbortsInAHeadlessChrome runs the whole wrapper against a test Chrome,
// which runs headless, and a local copy of the sign-in pages that lead to the
// password page. Without --password-env nobody can finish that page, so the
// run must stop gcloud at once instead of waiting for the overall timeout,
// exit 1, say why, and close the invisible tab, whether the driver ran on the
// tab or the attach to it failed.
func TestRunAbortsInAHeadlessChrome(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tests := map[string]struct {
		// attachFails makes the attach to the tab fail, so that no driver
		// runs.
		attachFails bool
		wantLines   []string
	}{
		"error: the driver stops at the password page": {
			wantLines: []string{
				"password page; Chrome runs headless, so this cannot be finished in the browser: rerun with --headless=false",
				headlessAbortLine,
				"account click: no; password typed: no; allow click: no; waited for you: no; handed to you: yes; chrome: already running; tab closed",
			},
		},
		"error: the tab cannot be attached to": {
			attachFails: true,
			wantLines: []string{
				"cannot attach to the tab (*errors.errorString)",
				headlessAbortLine,
				"account click: no; password typed: no; allow click: no; waited for you: no; handed to you: yes; chrome: already running; tab closed",
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			site := startLoginSite(t, "/v3/signin/challenge/pwd?state="+canary, "")
			report := setFake(t, "send-url", "0")
			t.Setenv(fakeURL, loginURL(8085))
			out := &syncBuffer{}
			done := make(chan int, 1)
			start := time.Now()
			if tt.attachFails {
				r := directRun(t, site, out)
				r.attachTab = func(context.Context, context.Context, target.ID) (*flow.Tab, error) {
					return nil, diag.Wrap("cannot attach to the tab", errors.New("refused by the test"))
				}
				go func() { done <- executeDirect(t, r, self) }()
			} else {
				go func() { done <- realMain(site.args(self), out) }()
			}

			var code int
			select {
			case code = <-done:
			case <-time.After(45 * time.Second):
				t.Fatalf("the run did not end within 45s; output:\n%s", out.String())
			}
			took := time.Since(start)
			output := out.String()
			t.Logf("the run ended after %s; output:\n%s", took.Round(time.Millisecond), output)
			if code != exitFail {
				t.Errorf("exit code = %d, want %d", code, exitFail)
			}
			// The overall timeout is 60s; the abort comes from the hand-over
			// plus at most gcloud's grace after SIGTERM.
			if took > 30*time.Second {
				t.Errorf("the run took %s, which is the wait for a human that a headless Chrome cannot have", took)
			}
			if !strings.Contains(output, " (headless)\n") {
				t.Errorf("output does not say that the Chrome in use runs headless")
			}
			for _, want := range tt.wantLines {
				if !strings.Contains(output, diag.Prefix+want+"\n") {
					t.Errorf("output lacks the line %q", diag.Prefix+want)
				}
			}
			if strings.Contains(output, "finish in the") || strings.Contains(output, "waiting for you in Chrome") {
				t.Errorf("output sends the user to a browser window that a headless Chrome does not have")
			}
			if got, err := os.ReadFile(report); err != nil || string(got) != "sent=true\n" {
				t.Errorf("stand-in gcloud report = %q, %v; want the URL handed over", got, err)
			}
			// Without a driver the run can end before the tab has loaded
			// anything, so only the order of what it loaded is checked.
			want := []string{"/o/oauth2/auth", "/v3/signin/challenge/pwd"}
			if got := site.seen(); tt.attachFails {
				if len(got) > len(want) || !slices.Equal(got, want[:len(got)]) {
					t.Errorf("fixture requests = %q, want a prefix of %q", got, want)
				}
			} else if diff := gocmp.Diff(want, got); diff != "" {
				t.Errorf("fixture requests mismatch (-want +got):\n%s", diff)
			}
			if err := syscall.Kill(site.c.PID, 0); err != nil {
				t.Errorf("the already running Chrome pid %d is gone after the run: %v", site.c.PID, err)
			}
			checkOutput(t, output)
		})
	}
}
