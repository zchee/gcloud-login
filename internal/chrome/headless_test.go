package chrome

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/chromedp"

	"github.com/zchee/gcloud-auth-automation/internal/chrometest"
)

func TestHasSwitch(t *testing.T) {
	tests := map[string]struct {
		cmdline string
		want    bool
	}{
		"success: bare switch in the middle": {
			cmdline: chromeBin + " --headless --user-data-dir=" + dedicated + " --remote-debugging-port=9333",
			want:    true,
		},
		"success: switch with a value": {
			cmdline: chromeBin + " --headless=new --user-data-dir=" + dedicated,
			want:    true,
		},
		"success: bare switch at the end": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated + " --headless",
			want:    true,
		},
		"success: switch that starts the line": {
			cmdline: "--headless",
			want:    true,
		},
		"success: single-dash switch, which Chrome accepts too": {
			cmdline: chromeBin + " -headless --user-data-dir=" + dedicated,
			want:    true,
		},
		"success: single-dash switch with a value": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated + " -headless=new",
			want:    true,
		},
		"error: three dashes are not a switch prefix": {
			cmdline: chromeBin + " ---headless --user-data-dir=" + dedicated,
		},
		"error: no such switch": {
			cmdline: chromeBin + " --user-data-dir=" + dedicated + " --remote-debugging-port=9333 --no-first-run",
		},
		"error: a longer switch with the same start": {
			cmdline: chromeBin + " --headless-mode --user-data-dir=" + dedicated,
		},
		"error: the name inside a value": {
			cmdline: chromeBin + " --user-data-dir=/Users/someone/--headless/profile",
		},
		"error: a longer switch at the end": {
			cmdline: chromeBin + " --user-data-dir=/Users/someone/x --headlessly",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := HasSwitch(tt.cmdline, "headless"); got != tt.want {
				t.Errorf("HasSwitch(%q, %q) = %t, want %t", tt.cmdline, "headless", got, tt.want)
			}
		})
	}
}

// TestEnsureStartsChromeHeadless starts a real Chrome through Ensure with
// Headless set, the way a run does by default, with no headless switch from
// the test. The started browser must report itself as headless, by its
// command line and by its user agent, and a second connection made through
// Attach with Headless unset must still report the mode the running Chrome was
// started in.
func TestEnsureStartsChromeHeadless(t *testing.T) {
	if _, err := os.Stat(chrometest.Binary); err != nil {
		t.Fatalf("this test needs Google Chrome at %q: %v", chrometest.Binary, err)
	}
	cfg := Config{
		Binary:      chrometest.Binary,
		UserDataDir: filepath.Join(t.TempDir(), "profile"),
		Port:        chrometest.FreePort(t),
		Headless:    true,
		// Without component updates Chrome leaves no
		// com.google.Chrome.chrome_chrome_url_fetcher_.* directory under
		// $TMPDIR.
		extraArgs: []string{"--disable-component-update"},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	b, err := Ensure(ctx, cfg)
	if err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	t.Cleanup(func() {
		_, _, _ = b.Close(context.WithoutCancel(t.Context()))
		chrometest.RemoveSocketDir(t, chrometest.SocketDir(cfg.UserDataDir))
	})
	if !b.Started() {
		t.Fatalf("Ensure() did not start Chrome on the free port %d", cfg.Port)
	}
	if !b.Headless() {
		t.Errorf("Headless() = false for a Chrome started with Config.Headless")
	}

	v, err := Within(ctx, func() (browser.GetVersionResult, error) {
		return chromedp.CallBrowser(b.Context(), browser.GetVersion, cdp.Empty{})
	})
	if err != nil {
		t.Fatalf("Browser.getVersion: %v", err)
	}
	t.Logf("product %q, user agent %q", v.Product, v.UserAgent)
	if !strings.Contains(v.UserAgent, "HeadlessChrome/") {
		t.Errorf("user agent %q lacks HeadlessChrome/; the comment on start and the README say that pages see it", v.UserAgent)
	}

	acfg := cfg
	acfg.Headless = false
	a, err := Attach(ctx, acfg)
	if err != nil {
		t.Fatalf("Attach() error = %v", err)
	}
	defer a.Release()
	if a.Started() {
		t.Errorf("Attach() reports the Chrome as started by itself")
	}
	if !a.Headless() {
		t.Errorf("Headless() = false through Attach to a headless Chrome; it must report the running mode, not the configured one")
	}
}

// TestAttachSeesEverySpellingOfHeadless attaches to real Chromes started
// headless with each spelling of the switch that Chrome accepts. Each must
// report itself as HeadlessChrome and be seen as headless: a headless Chrome
// taken for one with a window would make the run wait for a human who cannot
// act, or keep it open with --keep-chrome.
func TestAttachSeesEverySpellingOfHeadless(t *testing.T) {
	tests := map[string]struct {
		headless string
	}{
		"success: --headless":     {headless: "--headless"},
		"success: -headless":      {headless: "-headless"},
		"success: -headless=new":  {headless: "-headless=new"},
		"success: --headless=new": {headless: "--headless=new"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := chrometest.StartHeadlessAs(t, chrometest.FreePort(t), tt.headless)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			b, err := Attach(ctx, Config{Binary: chrometest.Binary, UserDataDir: c.Dir, Port: c.Port})
			if err != nil {
				t.Fatalf("Attach() error = %v", err)
			}
			defer b.Release()
			v, err := Within(ctx, func() (browser.GetVersionResult, error) {
				return chromedp.CallBrowser(b.Context(), browser.GetVersion, cdp.Empty{})
			})
			if err != nil {
				t.Fatalf("Browser.getVersion: %v", err)
			}
			t.Logf("user agent %q", v.UserAgent)
			if !strings.Contains(v.UserAgent, "HeadlessChrome/") {
				t.Fatalf("Chrome started with %s does not run headless: user agent %q", tt.headless, v.UserAgent)
			}
			if !b.Headless() {
				t.Errorf("Headless() = false for a Chrome started with %s", tt.headless)
			}
		})
	}
}
