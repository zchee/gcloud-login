package flow

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
	gocmp "github.com/google/go-cmp/cmp"

	"github.com/zchee/gcloud-auth-automation/internal/chrome"
	"github.com/zchee/gcloud-auth-automation/internal/chrometest"
	"github.com/zchee/gcloud-auth-automation/internal/diag"
)

// The fixture pages below reproduce the structure observed on Google's real
// sign-in pages: the account chooser's rows are div[role=link] elements in a
// list, the account's row carries data-identifier, and "Use another account"
// is a row without it; on the consent page "Cancel" and "Allow" are alike
// buttons inside div#submit_deny_access and div#submit_approve_access. They are
// page-structure fixtures for the driver, not a stand-in for Google's service.

const (
	itAccount = "someone@example.com"
	itCanary  = "CANARYz9q"
)

// lockedBuffer collects the printer's output for concurrent reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// fixture serves the sign-in pages of one scenario and a redirect target on
// another loopback port that does not answer until the test releases it.
type fixture struct {
	pages    *httptest.Server
	redirect *httptest.Server

	mu           sync.Mutex
	requests     []string // paths of every page request, except the polls
	redirectHits int

	proceed     chan struct{} // closed when the test acts as the human
	release     chan struct{} // closed when the redirect target may answer
	releaseOnce sync.Once
	proceedOnce sync.Once
}

// Kinds of account chooser a fixture serves.
const (
	// chooserNormal has the account's row, which leads on.
	chooserNormal = ""
	// chooserNoRow has no visible row of the account, so the click is
	// refused; the page moves on to the consent page when the test proceeds.
	chooserNoRow = "no-row"
	// chooserInert has the account's row, but a click on it does nothing;
	// the page moves on to the consent page when the test proceeds.
	chooserInert = "inert"
	// chooserSliding has the account's row slide into place over 700 ms
	// after the page loaded, as Google's pages animate their fields in.
	chooserSliding = "sliding"
	// chooserCovered has a layer over the whole page for 700 ms after the
	// page loaded, as Google's pages keep the old view over the new one
	// while they slide it in.
	chooserCovered = "covered"
)

// holdPath is a page the driver does not know. It moves on to the consent
// page when the test proceeds.
const holdPath = "/hold"

// newFixture starts the servers. afterChooser is the path the account row
// leads to and chooser the kind of account chooser.
func newFixture(t *testing.T, afterChooser, chooser string) *fixture {
	t.Helper()
	f := &fixture{proceed: make(chan struct{}), release: make(chan struct{})}
	f.redirect = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		f.redirectHits++
		f.mu.Unlock()
		select {
		case <-f.release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("<!doctype html><title>received</title>"))
	}))
	redirectURL := f.redirect.URL + "/?state=" + itCanary + "&code=" + itCanary
	consent := ConsentPath + "?state=" + itCanary

	f.pages = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/poll" {
			select {
			case <-f.proceed:
				_, _ = w.Write([]byte("go"))
			default:
				_, _ = w.Write([]byte("wait"))
			}
			return
		}
		if r.URL.Path == "/favicon.ico" {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, r.URL.EscapedPath())
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/o/oauth2/auth":
			http.Redirect(w, r, "/v3/signin/accountchooser?state="+itCanary+"#"+itCanary, http.StatusFound)
		case ChooserPath:
			_, _ = fmt.Fprint(w, chooserPage(chooser, afterChooser+"?state="+itCanary, consent))
		case "/v3/signin/challenge/pwd", phonePath:
			_, _ = fmt.Fprint(w, challengePage(consent))
		case backPath:
			_, _ = fmt.Fprint(w, challengePage(ChooserPath+"?state="+itCanary))
		case holdPath:
			_, _ = fmt.Fprint(w, "<!doctype html><title>somewhere else</title>"+pollScript(consent))
		case ConsentPath:
			_, _ = fmt.Fprint(w, consentPage(redirectURL))
		case ConsentPath + "x":
			_, _ = fmt.Fprint(w, consentPage("/allow-on-wrong-path?state="+itCanary))
		case LegacyConsentPath:
			_, _ = fmt.Fprint(w, legacyConsentPage(redirectURL, r.URL.Query().Get("enable")))
		default:
			_, _ = fmt.Fprint(w, "<!doctype html><title>unexpected</title>")
		}
	}))
	t.Cleanup(func() {
		// httptest waits for handlers that are still running, so the held
		// redirect is let go first.
		f.releaseRedirect()
		f.proceedNow()
		f.pages.Close()
		f.redirect.Close()
	})
	return f
}

func (f *fixture) releaseRedirect() { f.releaseOnce.Do(func() { close(f.release) }) }

// proceedNow acts as the human who finished the page: pages with a poll
// script move on.
func (f *fixture) proceedNow() { f.proceedOnce.Do(func() { close(f.proceed) }) }

func (f *fixture) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *fixture) hits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.redirectHits
}

func hostOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u.Host
}

func goTo(dest string) string {
	return html.EscapeString("location.href=" + strconv.Quote(dest))
}

// pollScript moves the page to next once the test proceeds.
func pollScript(next string) string {
	return `<script>
setInterval(async () => {
  const r = await fetch('/poll');
  if ((await r.text()) === 'go') location.href = ` + strconv.Quote(next) + `;
}, 200);
</script>`
}

// chooserPage returns an account chooser of the given kind. The account's
// row leads to next; for the kinds without a working row, the page moves to
// later once the test proceeds.
func chooserPage(kind, next, later string) string {
	row := `style="display:block;width:492px;height:52px;cursor:pointer"`
	account := `<li><div role="link" tabindex="0" jsname="MBVUVe" data-identifier="` + itAccount + `" data-authuser="0" data-item-index="0" ` + row + ` onclick="` + goTo(next) + `">
<div data-email="` + itAccount + `" jsname="bQIQze">` + itAccount + `</div></div></li>`
	poll := ""
	switch kind {
	case chooserNoRow:
		account, poll = "", pollScript(later)
	case chooserInert:
		account = strings.Replace(account, ` onclick="`+goTo(next)+`"`, "", 1)
		poll = pollScript(later)
	case chooserCovered:
		poll = `<div id="cover" style="position:fixed;inset:0;background:rgba(0,0,0,0.01)"></div>` +
			`<script>addEventListener("load", () => setTimeout(() => document.getElementById("cover").remove(), 700));</script>`
	case chooserSliding:
		account = strings.Replace(account, `cursor:pointer"`, `cursor:pointer;animation:slide 700ms linear"`, 1)
		poll = `<style>@keyframes slide { from { transform: translateY(80px) } to { transform: none } }</style>`
	}
	return `<!doctype html><html><head><title>Choose an account</title></head><body>
<div jsname="mYI4cb"><ul style="list-style:none;padding:0">
` + account + `
<li><div role="link" tabindex="0" jsname="MBVUVe" ` + row + ` onclick="` + goTo("/use-another?state="+itCanary) + `">Use another account</div></li>
</ul></div>
<div role="link" data-identifier="` + itAccount + `" style="display:none" onclick="` + goTo("/hidden-duplicate") + `">hidden</div>
` + poll + `</body></html>`
}

// challengePage carries elements that match both of the driver's selectors;
// a click on either is a failure. It leaves only when the test proceeds.
func challengePage(next string) string {
	return `<!doctype html><html><head><title>Enter your password</title></head><body>
<div role="link" data-identifier="` + itAccount + `" style="display:block;width:300px;height:40px" onclick="` + goTo("/clicked-on-challenge") + `">account</div>
<div id="submit_approve_access"><div data-is-touch-wrapper="true"><button type="button" jsname="LgbsSe" style="width:224px;height:40px" onclick="` + goTo("/clicked-on-challenge") + `">Next</button></div></div>
` + pollScript(next) + `
</body></html>`
}

func consentPage(allowTo string) string {
	btn := `type="button" jsname="LgbsSe" style="width:224px;height:40px"`
	return `<!doctype html><html><head><title>Sign in to the Google Cloud SDK</title></head><body>
<div style="display:flex;gap:16px">
<div id="submit_deny_access" jsname="uRHG6"><div data-is-touch-wrapper="true"><button ` + btn + ` onclick="` + goTo("/cancel?state="+itCanary) + `">Cancel</button></div></div>
<div id="submit_approve_access" jsname="uRHG6"><div data-is-touch-wrapper="true"><button ` + btn + ` onclick="` + goTo(allowTo) + `">Allow</button></div></div>
</div></body></html>`
}

// legacyConsentPage is the legacy consent page that Google serves after its
// lite sign-in pages: "Allow" and "Cancel" are buttons that carry the ids
// themselves. "Allow" starts disabled; enable is the number of milliseconds
// after which a script enables it, or anything else to leave it disabled.
func legacyConsentPage(allowTo, enable string) string {
	page := `<!doctype html><html><head><title>Sign in - Google Accounts</title></head><body>
<form method="POST" action="/signin/oauth/legacy/approval">
<button type="button" id="submit_deny_access" style="width:120px;height:40px" onclick="` + goTo("/cancel?state="+itCanary) + `">Cancel</button>
<button type="button" id="submit_approve_access" disabled style="width:120px;height:40px" onclick="` + goTo(allowTo) + `">Allow</button>
</form>`
	if ms, err := strconv.Atoi(enable); err == nil {
		page += `<script>setTimeout(() => { document.getElementById("submit_approve_access").disabled = false; }, ` + strconv.Itoa(ms) + `);</script>`
	}
	return page + `</body></html>`
}

// connect opens a browser-level DevTools connection to a test Chrome and
// makes its first browser-level call. It does not check the Chrome's
// identity: a test Chrome that picked its own port has 0 as the port on its
// command line, which the production check refuses by design.
func connect(t *testing.T, c *chrometest.Chrome) context.Context {
	t.Helper()
	ws := "ws://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(c.Port)) + c.WebSocketPath
	quiet := func(string, ...any) {}
	actx, acancel := remote.NewAllocator(t.Context(), ws)
	bctx, bcancel := chromedp.NewContext(actx, chromedp.WithLogf(quiet), chromedp.WithErrorf(quiet))
	t.Cleanup(func() {
		bcancel()
		acancel()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := chrome.Within(ctx, func() (target.GetTargetsResult, error) {
		return chromedp.CallBrowser(bctx, target.GetTargets, target.GetTargetsParams{})
	}); err != nil {
		t.Fatalf("connecting to the test Chrome on port %d: %v", c.Port, err)
	}
	return bctx
}

// closeTab closes the tab id; a tab that is gone already is no error.
func closeTab(bctx context.Context, id target.ID) error {
	ctx, cancel := context.WithTimeout(bctx, 10*time.Second)
	defer cancel()
	_, err := chromedp.CallBrowser(ctx, target.CloseTarget, target.CloseTargetParams{TargetID: id})
	return err
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for !cond() {
		if time.Now().After(end) {
			t.Fatalf("timed out after %s waiting for %s", d, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// scenario is what the test does while the driver runs. stop cancels the
// driver's context and returns its result and how long it took to return.
type scenario func(t *testing.T, f *fixture, out *lockedBuffer, bctx context.Context, id target.ID, stop func() (Result, time.Duration))

// waitLine waits until out holds every one of the texts.
func waitLine(t *testing.T, out *lockedBuffer, d time.Duration, texts ...string) {
	t.Helper()
	waitFor(t, d, fmt.Sprintf("the output to contain %q", texts), func() bool {
		s := out.String()
		for _, text := range texts {
			if !strings.Contains(s, text) {
				return false
			}
		}
		return true
	})
}

// handOverThenConsent is the scenario of a hand-over followed by the consent
// page: once the notice that hands the tab over is out, the test acts as the
// human, the page moves on to the consent page, and the driver must not
// click "Allow" there.
func handOverThenConsent(notice ...string) scenario {
	return func(t *testing.T, f *fixture, out *lockedBuffer, _ context.Context, _ target.ID, stop func() (Result, time.Duration)) {
		waitLine(t, out, 30*time.Second, notice...)
		f.proceedNow()
		waitFor(t, 30*time.Second, "the consent page to load", func() bool { return slices.Contains(f.log(), ConsentPath) })
		waitLine(t, out, 10*time.Second, "page: consent")
		// Several polls of the driver pass on the consent page.
		time.Sleep(2 * time.Second)
		stop()
	}
}

// phonePath stands in for a sign-in challenge that is answered outside the
// browser, such as the prompt on a phone.
const phonePath = "/v3/signin/challenge/dp"

// backPath stands in for a sign-in challenge that, once answered, leads back
// to the account chooser.
const backPath = "/v3/signin/challenge/back"

func TestDriverAgainstChrome(t *testing.T) {
	c := chrometest.Start(t, 0)
	bctx := connect(t, c)

	const headlessEnd = "; Chrome runs headless, so this cannot be finished in the browser: rerun with --headless=false"
	tests := map[string]struct {
		afterChooser string
		chooser      string
		// headless runs the driver as for a Chrome without a window.
		headless     bool
		run          scenario
		wantRequests []string
		wantHits     int
		want         Result
		wantLines    []string
	}{
		"success: account row then Allow, done after the held redirect is released": {
			afterChooser: ConsentPath,
			run: func(t *testing.T, f *fixture, out *lockedBuffer, _ context.Context, _ target.ID, _ func() (Result, time.Duration)) {
				waitFor(t, 30*time.Second, "the Allow click to reach the redirect target", func() bool { return f.hits() > 0 })
				// The redirect does not commit while the target holds it, so
				// the tab stays on the consent page and the driver says so.
				waitLine(t, out, 10*time.Second, "no change after the click; finish in the browser")
				f.releaseRedirect()
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, ConsentPath},
			wantHits:     1,
			want:         Result{AccountClicked: true, AllowClicked: true, HandedOver: true, Done: true},
			wantLines:    []string{"account row: clicked", "allow button: clicked"},
		},
		"success: nothing is clicked on a challenge page, Allow after the human finished it": {
			afterChooser: "/v3/signin/challenge/pwd",
			run: func(t *testing.T, f *fixture, out *lockedBuffer, _ context.Context, _ target.ID, _ func() (Result, time.Duration)) {
				waitLine(t, out, 30*time.Second, "waiting for you in Chrome: sign-in challenge")
				// Several polls of the driver pass on the challenge page.
				time.Sleep(2 * time.Second)
				if diff := gocmp.Diff([]string{"/o/oauth2/auth", ChooserPath, "/v3/signin/challenge/pwd"}, f.log()); diff != "" {
					t.Fatalf("the challenge page was left before the test finished it (-want +got):\n%s", diff)
				}
				f.proceedNow()
				waitFor(t, 30*time.Second, "the Allow click to reach the redirect target", func() bool { return f.hits() > 0 })
				f.releaseRedirect()
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, "/v3/signin/challenge/pwd", ConsentPath},
			wantHits:     1,
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantLines:    []string{"account row: clicked", "allow button: clicked"},
		},
		"error: Allow is not clicked on a path that is not the consent path, and the driver stops on cancel": {
			afterChooser: ConsentPath + "x",
			run: func(t *testing.T, _ *fixture, out *lockedBuffer, _ context.Context, _ target.ID, stop func() (Result, time.Duration)) {
				waitLine(t, out, 30*time.Second, "stopped at ", "; finish in the browser")
				time.Sleep(time.Second)
				if _, took := stop(); took > 3*time.Second {
					t.Errorf("the driver took %s to stop after its context was cancelled, want under 3s", took)
				}
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, ConsentPath + "x"},
			want:         Result{AccountClicked: true, HandedOver: true},
		},
		"error: after the stopped notice, Allow is not clicked on the consent page that follows": {
			afterChooser: holdPath,
			run:          handOverThenConsent("stopped at ", "; finish in the browser"),
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, holdPath, ConsentPath},
			want:         Result{AccountClicked: true, HandedOver: true},
			wantLines:    []string{"account row: clicked"},
		},
		"error: after a refused click, Allow is not clicked on the consent page that follows": {
			chooser:      chooserNoRow,
			run:          handOverThenConsent("account row: not clicking: 1 element(s) matched, 0 visible; need exactly one visible; finish in the browser"),
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, ConsentPath},
			want:         Result{HandedOver: true},
		},
		"error: after no change following a click, Allow is not clicked on the consent page that follows": {
			afterChooser: ConsentPath,
			chooser:      chooserInert,
			run:          handOverThenConsent("account row: clicked", "no change after the click; finish in the browser"),
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, ConsentPath},
			want:         Result{AccountClicked: true, HandedOver: true},
		},
		"success: headless, a slow redirect after Allow is waited for and is no hand-over": {
			afterChooser: ConsentPath,
			headless:     true,
			run: func(t *testing.T, f *fixture, out *lockedBuffer, _ context.Context, _ target.ID, _ func() (Result, time.Duration)) {
				waitFor(t, 30*time.Second, "the Allow click to reach the redirect target", func() bool { return f.hits() > 0 })
				waitLine(t, out, 10*time.Second, "no change after the click; Chrome runs headless, so the tool waits up to 6s after the click for the page to move on by itself")
				// Several polls of the driver pass on the consent page.
				time.Sleep(2 * time.Second)
				f.releaseRedirect()
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, ConsentPath},
			wantHits:     1,
			want:         Result{AccountClicked: true, AllowClicked: true, Done: true},
			wantLines:    []string{"account row: clicked", "allow button: clicked"},
		},
		"error: headless, an Allow click after which the page never moves on ends the driver at the pending limit": {
			afterChooser: ConsentPath,
			headless:     true,
			run: func(t *testing.T, f *fixture, out *lockedBuffer, _ context.Context, _ target.ID, _ func() (Result, time.Duration)) {
				// The redirect target holds the request and is never
				// released, so the tab stays on the consent page.
				waitLine(t, out, 10*time.Second, "no change after the click; Chrome runs headless")
				waitLine(t, out, 15*time.Second, "no change within 6s after the click"+headlessEnd)
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, ConsentPath},
			wantHits:     1,
			want:         Result{AccountClicked: true, AllowClicked: true, HandedOver: true},
			wantLines:    []string{"allow button: clicked"},
		},
		"error: headless, the driver returns by itself when it stops on a page it does not know": {
			afterChooser: ConsentPath + "x",
			headless:     true,
			run: func(t *testing.T, _ *fixture, out *lockedBuffer, _ context.Context, _ target.ID, _ func() (Result, time.Duration)) {
				waitLine(t, out, 30*time.Second, "stopped at ", headlessEnd)
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, ConsentPath + "x"},
			want:         Result{AccountClicked: true, HandedOver: true},
		},
		"error: headless, a refused click ends the driver": {
			chooser:  chooserNoRow,
			headless: true,
			run: func(*testing.T, *fixture, *lockedBuffer, context.Context, target.ID, func() (Result, time.Duration)) {
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath},
			want:         Result{HandedOver: true},
			wantLines:    []string{"account row: not clicking: 1 element(s) matched, 0 visible; need exactly one visible" + headlessEnd},
		},
		"error: headless, the password page without a password ends the driver": {
			afterChooser: "/v3/signin/challenge/pwd",
			headless:     true,
			run: func(*testing.T, *fixture, *lockedBuffer, context.Context, target.ID, func() (Result, time.Duration)) {
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, "/v3/signin/challenge/pwd"},
			want:         Result{AccountClicked: true, HandedOver: true},
			wantLines:    []string{"account row: clicked", "password page" + headlessEnd},
		},
		"success: headless, a challenge answered outside the browser is waited for, then Allow is clicked": {
			afterChooser: phonePath,
			headless:     true,
			run: func(t *testing.T, f *fixture, out *lockedBuffer, _ context.Context, _ target.ID, _ func() (Result, time.Duration)) {
				waitLine(t, out, 30*time.Second, "waiting for you: sign-in challenge; Chrome runs headless")
				// Several polls of the driver pass on the challenge page.
				time.Sleep(2 * time.Second)
				f.proceedNow()
				waitFor(t, 30*time.Second, "the Allow click to reach the redirect target", func() bool { return f.hits() > 0 })
				f.releaseRedirect()
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, phonePath, ConsentPath},
			wantHits:     1,
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantLines:    []string{"account row: clicked", "allow button: clicked"},
		},
		"error: headless, a chooser that comes back after its click is not clicked again and ends the driver": {
			afterChooser: backPath,
			headless:     true,
			run: func(t *testing.T, f *fixture, out *lockedBuffer, _ context.Context, _ target.ID, _ func() (Result, time.Duration)) {
				waitLine(t, out, 30*time.Second, "waiting for you: sign-in challenge; Chrome runs headless")
				f.proceedNow()
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, backPath, ChooserPath},
			want:         Result{AccountClicked: true, WaitedForHuman: true, HandedOver: true},
			wantLines:    []string{"chooser again after its click" + headlessEnd},
		},
		"success: an Allow button that is disabled at first is clicked once it is enabled": {
			// The button is enabled after the render wait, so only the
			// longer wait for an enabled element lets the click through.
			afterChooser: LegacyConsentPath + "?enable=1500&",
			run: func(t *testing.T, f *fixture, _ *lockedBuffer, _ context.Context, _ target.ID, _ func() (Result, time.Duration)) {
				waitFor(t, 30*time.Second, "the Allow click to reach the redirect target", func() bool { return f.hits() > 0 })
				f.releaseRedirect()
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, LegacyConsentPath},
			wantHits:     1,
			want:         Result{AccountClicked: true, AllowClicked: true, Done: true},
			wantLines:    []string{"page: consent", "account row: clicked", "allow button: clicked"},
		},
		"error: an Allow button that stays disabled is not pressed": {
			afterChooser: LegacyConsentPath + "?enable=never&",
			run: func(t *testing.T, _ *fixture, out *lockedBuffer, _ context.Context, _ target.ID, stop func() (Result, time.Duration)) {
				waitLine(t, out, 30*time.Second, "allow button: not clicking: the element is disabled; finish in the browser")
				stop()
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, LegacyConsentPath},
			want:         Result{AccountClicked: true, HandedOver: true},
		},
		"success: a row that is still sliding into place is clicked once it holds still": {
			afterChooser: ConsentPath,
			chooser:      chooserSliding,
			run: func(t *testing.T, f *fixture, _ *lockedBuffer, _ context.Context, _ target.ID, _ func() (Result, time.Duration)) {
				waitFor(t, 30*time.Second, "the Allow click to reach the redirect target", func() bool { return f.hits() > 0 })
				f.releaseRedirect()
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, ConsentPath},
			wantHits:     1,
			want:         Result{AccountClicked: true, AllowClicked: true, Done: true},
			wantLines:    []string{"account row: clicked", "allow button: clicked"},
		},
		"success: a row that is covered for a moment is clicked once the cover is gone": {
			afterChooser: ConsentPath,
			chooser:      chooserCovered,
			run: func(t *testing.T, f *fixture, _ *lockedBuffer, _ context.Context, _ target.ID, _ func() (Result, time.Duration)) {
				waitFor(t, 30*time.Second, "the Allow click to reach the redirect target", func() bool { return f.hits() > 0 })
				f.releaseRedirect()
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, ConsentPath},
			wantHits:     1,
			want:         Result{AccountClicked: true, AllowClicked: true, Done: true},
			wantLines:    []string{"account row: clicked", "allow button: clicked"},
		},
		"error: the tab closed by the human ends the driver as a lost tab": {
			afterChooser: "/v3/signin/challenge/pwd",
			run: func(t *testing.T, _ *fixture, out *lockedBuffer, bctx context.Context, id target.ID, _ func() (Result, time.Duration)) {
				waitLine(t, out, 30*time.Second, "waiting for you in Chrome: sign-in challenge")
				if err := closeTab(bctx, id); err != nil {
					t.Fatalf("closing the tab: %v", err)
				}
			},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, "/v3/signin/challenge/pwd"},
			want:         Result{AccountClicked: true, WaitedForHuman: true, TabLost: true},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			out := &lockedBuffer{}
			printer := diag.NewPrinter(out)
			f := newFixture(t, tt.afterChooser, tt.chooser)
			loginURL := f.pages.URL + "/o/oauth2/auth?client_id=" + itCanary + "&state=" + itCanary + "#" + itCanary

			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			id, answered, err := CreateTab(ctx, bctx, loginURL)
			if err != nil || !answered {
				t.Fatalf("CreateTab: answered %t, error %v", answered, err)
			}
			defer func() { _ = closeTab(bctx, id) }()
			tab, err := AttachTab(ctx, bctx, id)
			if err != nil {
				t.Fatalf("AttachTab: %v", err)
			}
			defer tab.Detach()
			// Every "page: done" line must come after the reached flag is
			// set, so that a close of the tab seen in between is no loss.
			var reached, doneSaidFirst atomic.Bool
			say := func(format string, args ...any) {
				if format == "page: %s (%s)" && len(args) > 0 && args[0] == StateDone && !reached.Load() {
					doneSaidFirst.Store(true)
				}
				printer.Say(format, args...)
			}
			d, err := NewDriver(Config{
				ExpectHost:     hostOf(t, f.pages.URL),
				RedirectHost:   hostOf(t, f.redirect.URL),
				Account:        itAccount,
				Say:            say,
				Reached:        &reached,
				Headless:       tt.headless,
				StuckAfter:     time.Second,
				NoChangeAfter:  time.Second,
				SettleTimeout:  time.Second,
				EnableTimeout:  3 * time.Second,
				PendingTimeout: 6 * time.Second,
			}, tab)
			if err != nil {
				t.Fatalf("NewDriver: %v", err)
			}
			dctx, dcancel := context.WithCancel(ctx)
			defer dcancel()
			done := make(chan Result, 1)
			go func() { done <- d.Run(dctx) }()
			var (
				res     Result
				stopped bool
			)
			stop := func() (Result, time.Duration) {
				at := time.Now()
				dcancel()
				select {
				case res = <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("the driver did not return within 10s after its context was cancelled")
				}
				stopped = true
				return res, time.Since(at)
			}

			tt.run(t, f, out, bctx, id, stop)
			if !stopped {
				select {
				case res = <-done:
				case <-time.After(30 * time.Second):
					t.Fatal("the driver did not return within 30s")
				}
			}

			if diff := gocmp.Diff(tt.want, res); diff != "" {
				t.Errorf("Result mismatch (-want +got):\n%s", diff)
			}
			if doneSaidFirst.Load() {
				t.Errorf("\"page: done\" was printed before the reached flag was set")
			}
			if reached.Load() != res.Done {
				t.Errorf("reached flag = %t, want it equal to Result.Done %t", reached.Load(), res.Done)
			}
			if diff := gocmp.Diff(tt.wantRequests, f.log()); diff != "" {
				t.Errorf("page requests, in order, mismatch (-want +got):\n%s", diff)
			}
			if got := f.hits(); got != tt.wantHits {
				t.Errorf("redirect target got %d request(s), want %d", got, tt.wantHits)
			}
			for _, never := range []string{"/cancel", "/use-another", "/hidden-duplicate", "/clicked-on-challenge", "/allow-on-wrong-path"} {
				if slices.Contains(f.log(), never) {
					t.Errorf("%s was requested: the driver clicked an element it must not click", never)
				}
			}
			output := out.String()
			t.Logf("driver output:\n%s", output)
			for _, want := range tt.wantLines {
				if !strings.Contains(output, want) {
					t.Errorf("output lacks %q", want)
				}
			}
			checkDriverOutput(t, output)
			t.Logf("scenario took %s", time.Since(start).Round(time.Millisecond))
		})
	}
}

// TestDriverBrowserLost kills the browser under a running driver: the driver
// must report the tab as lost within the bound of maxFailedReads reads.
func TestDriverBrowserLost(t *testing.T) {
	c := chrometest.Start(t, 0)
	bctx := connect(t, c)
	out := &lockedBuffer{}
	printer := diag.NewPrinter(out)
	f := newFixture(t, "/v3/signin/challenge/pwd", chooserNormal)

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	id, answered, err := CreateTab(ctx, bctx, f.pages.URL+"/o/oauth2/auth")
	if err != nil || !answered {
		t.Fatalf("CreateTab: answered %t, error %v", answered, err)
	}
	tab, err := AttachTab(ctx, bctx, id)
	if err != nil {
		t.Fatalf("AttachTab: %v", err)
	}
	defer tab.Detach()
	d, err := NewDriver(Config{
		ExpectHost:   hostOf(t, f.pages.URL),
		RedirectHost: hostOf(t, f.redirect.URL),
		Account:      itAccount,
		Say:          printer.Say,
	}, tab)
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	done := make(chan Result, 1)
	go func() { done <- d.Run(ctx) }()
	waitLine(t, out, 30*time.Second, "waiting for you in Chrome: sign-in challenge")

	killed := time.Now()
	c.Kill()
	var res Result
	select {
	case res = <-done:
	case <-time.After(45 * time.Second):
		t.Fatal("the driver did not return within 45s after the browser was killed")
	}
	took := time.Since(killed)
	t.Logf("the driver returned %s after the browser was killed; output:\n%s", took.Round(time.Millisecond), out.String())
	if diff := gocmp.Diff(Result{AccountClicked: true, WaitedForHuman: true, TabLost: true}, res); diff != "" {
		t.Errorf("Result mismatch (-want +got):\n%s", diff)
	}
	checkDriverOutput(t, out.String())
}

// TestWatch checks the watch on a tab that has no session: the tab is lost
// when it is closed, and not once it reached gcloud's listener.
func TestWatch(t *testing.T) {
	c := chrometest.Start(t, 0)
	bctx := connect(t, c)
	tests := map[string]struct {
		// path is where the tab is opened: on the sign-in pages, or "" for
		// gcloud's listener.
		path string
		// preset sets Reached before the watch starts, as the driver does.
		preset      bool
		closeTab    bool
		want        bool
		wantReached bool
	}{
		"error: a tab closed on a sign-in page is lost": {
			path:     "/v3/signin/challenge/pwd",
			closeTab: true,
			want:     true,
		},
		"success: a tab at gcloud's listener ends the watch without a loss": {
			wantReached: true,
		},
		"success: a tab the driver saw at gcloud's page is not lost when closed": {
			path:        "/v3/signin/challenge/pwd",
			preset:      true,
			closeTab:    true,
			wantReached: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "", chooserNormal)
			f.releaseRedirect()
			target := f.redirect.URL + "/?state=" + itCanary
			if tt.path != "" {
				target = f.pages.URL + tt.path + "?state=" + itCanary
			}
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			id, answered, err := CreateTab(ctx, bctx, target)
			if err != nil || !answered {
				t.Fatalf("CreateTab: answered %t, error %v", answered, err)
			}
			defer func() { _ = closeTab(bctx, id) }()
			var reached atomic.Bool
			reached.Store(tt.preset)
			done := make(chan bool, 1)
			go func() {
				done <- Watch(ctx, bctx, id, Config{ExpectHost: hostOf(t, f.pages.URL), RedirectHost: hostOf(t, f.redirect.URL), Reached: &reached})
			}()
			if tt.closeTab {
				// Several reads of the open tab pass first.
				time.Sleep(time.Second)
				if err := closeTab(bctx, id); err != nil {
					t.Fatalf("closing the tab: %v", err)
				}
			}
			var got bool
			select {
			case got = <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("Watch did not return within 30s")
			}
			if got != tt.want {
				t.Errorf("Watch() = %t, want %t", got, tt.want)
			}
			if reached.Load() != tt.wantReached {
				t.Errorf("Reached = %t, want %t", reached.Load(), tt.wantReached)
			}
		})
	}
}

// checkDriverOutput fails the test for a line without the prefix, or one
// that leaks a query, a fragment, the account, the canary or the temporary
// directory.
func checkDriverOutput(t *testing.T, output string) {
	t.Helper()
	for line := range strings.Lines(output) {
		line = strings.TrimSuffix(line, "\n")
		if !strings.HasPrefix(line, diag.Prefix) {
			t.Errorf("output line without the prefix: %q", line)
		}
		if strings.ContainsAny(line, "?#@") || strings.Contains(line, itCanary) || strings.Contains(line, itAccount) {
			t.Errorf("output line leaks a query, fragment, address or canary: %q", line)
		}
		if strings.Contains(line, filepath.Base(os.TempDir())) {
			t.Errorf("output line names the temporary directory: %q", line)
		}
	}
}

// TestRefusedOnRealAnswers checks on a real Chrome that the browser's own
// error answers are what refused recognises, so that "Chrome refused to
// create the tab" is told apart from a lost answer.
func TestRefusedOnRealAnswers(t *testing.T) {
	c := chrometest.Start(t, 0)
	bctx := connect(t, c)
	id, answered, err := CreateTab(t.Context(), bctx, "about:blank")
	if err != nil || !answered {
		t.Fatalf("CreateTab: answered %t, error %v", answered, err)
	}
	if err := closeTab(bctx, id); err != nil {
		t.Fatalf("closing the tab: %v", err)
	}
	// Target.closeTarget answers before the tab is gone.
	waitFor(t, 10*time.Second, "the closed tab to leave the target list", func() bool {
		ctx, cancel := context.WithTimeout(bctx, 5*time.Second)
		defer cancel()
		res, err := chromedp.CallBrowser(ctx, target.GetTargets, target.GetTargetsParams{})
		return err == nil && !slices.ContainsFunc(res.TargetInfos, func(i *target.Info) bool { return i.TargetID == id })
	})
	tests := map[string]struct {
		call func(ctx context.Context) error
	}{
		"success: creating a tab in a browser context that does not exist": {
			call: func(ctx context.Context) error {
				_, err := chromedp.CallBrowser(ctx, target.CreateTarget, target.CreateTargetParams{URL: "about:blank", BrowserContextID: "no-such-context"})
				return err
			},
		},
		"success: reading a tab that was closed": {
			call: func(ctx context.Context) error {
				_, err := chromedp.CallBrowser(ctx, target.GetTargetInfo, target.GetTargetInfoParams{TargetID: id})
				return err
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(bctx, 10*time.Second)
			defer cancel()
			err := tt.call(ctx)
			if err == nil {
				t.Fatal("the call succeeded, want an error answer")
			}
			if !refused(err) {
				t.Errorf("refused(%T) = false, want true: the browser's error answer is not recognised", err)
			}
		})
	}
}
