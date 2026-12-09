package flow

import (
	"cmp"
	"context"
	"fmt"
	"io"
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

	"github.com/chromedp/cdproto/input"
	gocmp "github.com/google/go-cmp/cmp"

	"github.com/zchee/gcloud-login/internal/chrometest"
	"github.com/zchee/gcloud-login/internal/diag"
)

// pwCanary stands in for the account password. It is never printed: the tests
// compare it and report counts and booleans only.
const pwCanary = "PWCANARY-q7Lx2Vt9Rk4M"

// Kinds of password page a pwFixture serves.
const (
	// pwField has one visible, enabled, empty password field.
	pwField = "field"
	// pwNone has a text field and no password field.
	pwNone = "none"
	// pwHidden has one password field that is not displayed.
	pwHidden = "hidden"
	// pwTwo has two visible password fields.
	pwTwo = "two"
	// pwDisabled has one visible, disabled password field.
	pwDisabled = "disabled"
	// pwFieldset has one password field inside a disabled fieldset, which
	// disables the field without its own attribute.
	pwFieldset = "fieldset"
	// pwReadOnly has one read-only password field.
	pwReadOnly = "read-only"
	// pwReadOnlyOnFocus has one password field that turns read-only when it
	// gets the focus.
	pwReadOnlyOnFocus = "read-only-on-focus"
	// pwDisabledOnFocus has one password field that turns disabled when it
	// gets the focus.
	pwDisabledOnFocus = "disabled-on-focus"
	// pwReadOnlyOnInput has one password field that turns read-only when the
	// text arrives.
	pwReadOnlyOnInput = "read-only-on-input"
	// pwDisabledOnInput has one password field that turns disabled when the
	// text arrives and keeps the focus.
	pwDisabledOnInput = "disabled-on-input"
	// pwCovered has one password field under a transparent overlay.
	pwCovered = "covered"
	// pwFilled has one password field that already holds a value.
	pwFilled = "filled"
	// pwRefuse has one password field whose page cancels every insertion.
	pwRefuse = "refuse"
	// pwShort has one password field that keeps the first 5 characters only.
	pwShort = "short"
	// pwReplace has one password field whose page changes its own address to
	// another challenge path when the text arrives, without a new document.
	pwReplace = "replace"
	// pwNavigate has one password field whose page loads the password page
	// again when the text arrives, a new document at the same address.
	pwNavigate = "navigate"
	// pwHoldClick has one password field whose page holds the press of the
	// mouse button until the fixture's hold ends.
	pwHoldClick = "hold-click"
	// pwHoldAfter has one password field whose page, once the text arrived
	// and its input event was reported, holds the handler of that event until
	// the fixture's hold ends. The browser answers Input.insertText only after
	// the page's handlers ran, so the hold begins before the insertion is
	// answered, whatever the driver does next.
	pwHoldAfter = "hold-after"
)

// What the stand-in answers to the submit of the password form.
const (
	// toConsent redirects to the consent page.
	toConsent = "consent"
	// toChallenge redirects to a second challenge page, as the phone
	// approval follows the password.
	toChallenge = "challenge"
	// toNowhere answers 204, so the tab stays on the password page.
	toNowhere = "nowhere"
	// toGcloud redirects to the redirect target, gcloud's listener.
	toGcloud = "gcloud"
)

const (
	// secondChallengePath is the challenge page that follows the password
	// page; it waits for the human.
	secondChallengePath = "/v3/signin/challenge/dp"
	// bounceChallengePath is a challenge page that moves on to the password
	// page once the test has seen the driver report it.
	bounceChallengePath = "/v3/signin/challenge/totp"
	// foreignBouncePath, on the foreign host, moves on to the password page
	// once the test has seen the driver report it.
	foreignBouncePath = "/bounce"
	// bouncePath is a page of the sign-in host that the driver classifies as
	// other; it moves on to the password page once the test has seen the
	// driver report it.
	bouncePath = "/v3/signin/identifier"
	// replacedPath is the address a pwReplace page gives itself.
	replacedPath = "/v3/signin/challenge/pwd-replaced"
)

// pwOptions describes the pages of one password scenario.
type pwOptions struct {
	// afterAuth is where the authorization path redirects, chooser the kind
	// of account chooser and afterChooser where its account row leads: a
	// path on the sign-in host, or on the foreign host when it starts with
	// "foreign:".
	afterAuth, chooser, afterChooser string
	// kind is the kind of the first password page, and again the kind of
	// every later one; when again is set, the human's step on the first
	// password page leads to bouncePath, and so to the password page again.
	kind, again string
	// submit is what the submit of the password form answers.
	submit string
	// deadline is when the driver's context ends; it is zero when the
	// context has no deadline.
	deadline time.Time
	// fieldLeft, when not zero, makes every password page show its field only
	// once less than this is left before deadline.
	fieldLeft time.Duration
	// holdLeft, when not zero, ends the hold of a pwHoldClick or pwHoldAfter
	// page once less than this is left before deadline; otherwise the hold
	// ends when the test calls release.
	holdLeft time.Duration
}

// pwFixture serves the pages of one password scenario. pages is the sign-in
// host; foreign is another host of the same handler, whose requests are
// logged with the prefix "foreign:". The redirect target stands for gcloud's
// listener and answers at once.
type pwFixture struct {
	pages, foreign, redirect *httptest.Server
	// opt is set before the servers start and only read afterwards.
	opt pwOptions
	// pagesURL is the base URL of the sign-in host; afterChooser is
	// opt.afterChooser as a URL.
	pagesURL, afterChooser string

	mu           sync.Mutex
	requests     []string // paths of the page requests in order
	events       []string // key and input events the pages reported
	clicks       []string // mouse button presses the pages reported
	submits      []bool   // per submit: whether the field held exactly pwCanary
	canaries     int      // occurrences of pwCanary in every request received
	redirectHits int
	pwLoads      int // password pages served
	bounces      int // bouncePath pages served
	steps        int // how often the test acted as the human

	proceed     chan struct{}
	proceedOnce sync.Once
	// seen lets a page of bouncePath, bounceChallengePath or foreignBouncePath
	// move on.
	seen     chan struct{}
	seenOnce sync.Once
	// holding is closed when a page starts its hold; released ends a hold
	// that does not end by the deadline.
	holding, released         chan struct{}
	holdingOnce, releasedOnce sync.Once
	// closeTab closes the tab of the scenario, as the human would.
	closeTab func()
}

// newPwFixture starts the servers.
func newPwFixture(t *testing.T, opt pwOptions) *pwFixture {
	t.Helper()
	f := &pwFixture{opt: opt, proceed: make(chan struct{}), seen: make(chan struct{}), holding: make(chan struct{}), released: make(chan struct{})}
	f.redirect = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		f.redirectHits++
		f.mu.Unlock()
		_, _ = w.Write([]byte("<!doctype html><title>received</title>"))
	}))
	f.pages = httptest.NewUnstartedServer(f.handler(""))
	f.foreign = httptest.NewUnstartedServer(f.handler("foreign:"))
	// The listeners exist already, so every address is known before a
	// handler can run.
	f.pagesURL = "http://" + f.pages.Listener.Addr().String()
	f.afterChooser = opt.afterChooser
	if p, ok := strings.CutPrefix(opt.afterChooser, "foreign:"); ok {
		f.afterChooser = "http://" + f.foreign.Listener.Addr().String() + p
	}
	f.redirect.Start()
	f.pages.Start()
	f.foreign.Start()
	t.Cleanup(func() {
		f.proceedNow()
		f.seenNow()
		f.release()
		f.pages.Close()
		f.foreign.Close()
		f.redirect.Close()
	})
	return f
}

// proceedNow lets an inert chooser move on.
func (f *pwFixture) proceedNow() { f.proceedOnce.Do(func() { close(f.proceed) }) }

// seenNow lets a page of bouncePath, bounceChallengePath or foreignBouncePath
// move on to the password page. The test calls it once the driver has
// reported that page, so that the driver has seen it whatever the timing of
// its reads.
func (f *pwFixture) seenNow() { f.seenOnce.Do(func() { close(f.seen) }) }

// humanNow acts as the human who finished the page that waits for the next
// step: each call lets one more such page move on.
func (f *pwFixture) humanNow() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps++
}

// release ends a hold that does not end by the deadline.
func (f *pwFixture) release() { f.releasedOnce.Do(func() { close(f.released) }) }

// left reports whether less than d is left before the deadline.
func (f *pwFixture) left(d time.Duration) bool {
	return time.Until(f.opt.deadline) < d
}

func (f *pwFixture) handler(prefix string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "body", http.StatusBadRequest)
			return
		}
		seen := strings.Count(r.RequestURI, pwCanary) + strings.Count(string(body), pwCanary)
		for _, vs := range r.Header {
			for _, v := range vs {
				seen += strings.Count(v, pwCanary)
			}
		}
		f.mu.Lock()
		f.canaries += seen
		f.mu.Unlock()

		path := r.URL.EscapedPath()
		switch path {
		case "/poll":
			select {
			case <-f.proceed:
				_, _ = w.Write([]byte("go"))
			default:
				_, _ = w.Write([]byte("wait"))
			}
			return
		case "/poll-seen":
			select {
			case <-f.seen:
				_, _ = w.Write([]byte("go"))
			default:
				_, _ = w.Write([]byte("wait"))
			}
			return
		case "/poll-human":
			step, _ := strconv.Atoi(r.URL.Query().Get("step"))
			f.mu.Lock()
			due := f.steps >= step
			f.mu.Unlock()
			_, _ = w.Write([]byte(map[bool]string{true: "go", false: "wait"}[due]))
			return
		case "/field":
			_, _ = w.Write([]byte(map[bool]string{true: "go", false: "wait"}[f.opt.fieldLeft == 0 || f.left(f.opt.fieldLeft)]))
			return
		case "/hold":
			f.holdingOnce.Do(func() { close(f.holding) })
			for f.opt.holdLeft == 0 || !f.left(f.opt.holdLeft) {
				select {
				case <-f.released:
					_, _ = w.Write([]byte("released"))
					return
				case <-r.Context().Done():
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
			_, _ = w.Write([]byte("released"))
			return
		case "/event":
			ev := string(body)
			if strings.Contains(ev, pwCanary) {
				ev = "<event that carried the password>"
			}
			f.mu.Lock()
			if strings.HasPrefix(ev, "mousedown ") {
				f.clicks = append(f.clicks, ev)
			} else {
				f.events = append(f.events, ev)
			}
			f.mu.Unlock()
			return
		case "/favicon.ico":
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, prefix+path)
		f.mu.Unlock()
		consent := ConsentPath + "?state=" + itCanary
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch path {
		case "/o/oauth2/auth":
			http.Redirect(w, r, f.opt.afterAuth+"?state="+itCanary, http.StatusFound)
		case ChooserPath:
			_, _ = fmt.Fprint(w, chooserPage(f.opt.chooser, f.afterChooser+"?state="+itCanary, PasswordPath+"?state="+itCanary))
		case PasswordPath, PasswordPath + "x":
			f.mu.Lock()
			f.pwLoads++
			load, step := f.pwLoads, f.bounces+1
			f.mu.Unlock()
			kind, next := f.opt.kind, consent
			if f.opt.again != "" {
				if load > 1 {
					kind = f.opt.again
				} else {
					next = bouncePath + "?state=" + itCanary
				}
			}
			_, _ = fmt.Fprint(w, passwordPage(kind, f.opt.fieldLeft != 0, step, next))
		case "/submit":
			form, err := url.ParseQuery(string(body))
			f.mu.Lock()
			f.submits = append(f.submits, err == nil && form.Get("Passwd") == pwCanary)
			f.mu.Unlock()
			switch f.opt.submit {
			case toConsent:
				http.Redirect(w, r, consent, http.StatusSeeOther)
			case toChallenge:
				http.Redirect(w, r, secondChallengePath+"?state="+itCanary, http.StatusSeeOther)
			case toGcloud:
				http.Redirect(w, r, f.redirect.URL+"/?state="+itCanary+"&code="+itCanary, http.StatusSeeOther)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		case secondChallengePath:
			_, _ = fmt.Fprint(w, "<!doctype html><title>Check your phone</title>"+eventScript+humanPoll(1, consent))
		case bouncePath, bounceChallengePath, foreignBouncePath:
			if path == bouncePath {
				f.mu.Lock()
				f.bounces++
				f.mu.Unlock()
			}
			_, _ = fmt.Fprint(w, `<!doctype html><title>elsewhere</title><script>
setInterval(async () => {
  const r = await fetch('/poll-seen');
  if ((await r.text()) === 'go') location.href = `+strconv.Quote(f.pagesURL+PasswordPath+"?state="+itCanary)+`;
}, 100);
</script>`)
		case ConsentPath:
			_, _ = fmt.Fprint(w, consentPage(f.redirect.URL+"/?state="+itCanary+"&code="+itCanary))
		default:
			_, _ = fmt.Fprint(w, "<!doctype html><title>unexpected</title>")
		}
	})
}

// eventScript reports the key of every key event, the inputType of every input
// event and the element of every press of a mouse button on the page to
// /event, never a value. Each report is a synchronous request inside the
// event's handler, and the browser answers Input.insertText,
// Input.dispatchMouseEvent and Input.dispatchKeyEvent only after the page's
// handlers ran (measured with this Chrome), so an event that a call of the
// driver caused is recorded before that call returns.
const eventScript = `<script>
const rep = s => { const x = new XMLHttpRequest(); x.open('POST', '/event', false); x.send(s); };
for (const ev of ['keydown', 'keyup']) addEventListener(ev, e => rep(ev + ' ' + e.key), true);
addEventListener('input', e => rep('input ' + e.inputType), true);
addEventListener('mousedown', e => rep('mousedown ' + e.target.tagName + ' ' + (e.target.type || '')), true);
</script>`

// holdScript defines hold, which blocks the page's main thread until the
// fixture's hold ends.
const holdScript = `<script>
const hold = () => { const x = new XMLHttpRequest(); x.open('POST', '/hold', false); x.send(); };
</script>`

// humanPoll moves the page to next once the test has acted as the human step
// times.
func humanPoll(step int, next string) string {
	return `<script>
setInterval(async () => {
  const r = await fetch('/poll-human?step=` + strconv.Itoa(step) + `');
  if ((await r.text()) === 'go') location.href = ` + strconv.Quote(next) + `;
}, 200);
</script>`
}

// passwordPage returns a stand-in password page of the given kind. Its form
// posts the field to /submit in the request body, so that the text never
// enters a URL, and has no button: Enter in its single field submits it. With
// late set, the field is added only once /field answers. The page moves on to
// next once the test has acted as the human step times.
func passwordPage(kind string, late bool, step int, next string) string {
	field := `<input type="password" name="Passwd" style="display:block;width:300px;height:40px">`
	extra := ""
	switch kind {
	case pwNone:
		field = `<input type="text" name="identifier" style="display:block;width:300px;height:40px">`
	case pwHidden:
		field = strings.Replace(field, "display:block", "display:none", 1)
	case pwTwo:
		field += strings.Replace(field, `name="Passwd"`, `name="Again"`, 1)
	case pwDisabled:
		field = strings.Replace(field, "<input ", "<input disabled ", 1)
	case pwFieldset:
		field = `<fieldset disabled style="border:0;margin:0;padding:0">` + field + `</fieldset>`
	case pwReadOnly:
		field = strings.Replace(field, "<input ", "<input readonly ", 1)
	case pwReadOnlyOnFocus:
		extra = `<script>addEventListener('focus', e => { if (e.target.type === 'password') e.target.readOnly = true; }, true);</script>`
	case pwDisabledOnFocus:
		extra = `<script>addEventListener('focus', e => { if (e.target.type === 'password') e.target.disabled = true; }, true);</script>`
	case pwReadOnlyOnInput:
		extra = `<script>addEventListener('input', e => { e.target.readOnly = true; });</script>`
	case pwDisabledOnInput:
		// Chrome takes the focus from a field that turned disabled in a task
		// of its own, which may come before or after the driver's check of the
		// field. The field takes the focus back inside the blur event of that
		// task, so that between two tasks, whenever the driver checks, it is
		// disabled and has the focus, and only the check for a disabled field
		// can refuse the text.
		extra = `<script>addEventListener('input', e => {
  const f = e.target;
  f.disabled = true;
  f.addEventListener('blur', () => { f.disabled = false; f.focus(); f.disabled = true; });
});</script>`
	case pwFilled:
		field = strings.Replace(field, "<input ", `<input value="prefilled" `, 1)
	case pwShort:
		field = strings.Replace(field, "<input ", `<input maxlength="5" `, 1)
	case pwCovered:
		extra = `<div style="position:fixed;inset:0;z-index:10;background:rgba(255,255,255,0.01)"></div>`
	case pwRefuse:
		extra = `<script>addEventListener('beforeinput', e => e.preventDefault(), true);</script>`
	case pwReplace:
		extra = `<script>addEventListener('input', () => history.replaceState(null, '', ` + strconv.Quote(replacedPath) + `));</script>`
	case pwNavigate:
		extra = `<script>addEventListener('input', () => { location.href = ` + strconv.Quote(PasswordPath+"?state="+itCanary) + `; });</script>`
	case pwHoldClick:
		extra = holdScript + `<script>addEventListener('mousedown', hold, true);</script>`
	case pwHoldAfter:
		// A listener of the bubbling phase, so that the input event is
		// reported in the capturing phase before the hold begins.
		extra = holdScript + `<script>addEventListener('input', hold);</script>`
	}
	form := `<form method="post" action="/submit">` + field + `</form>`
	if late {
		form = `<form method="post" action="/submit"></form><template id="later">` + field + `</template>
<script>
const later = setInterval(async () => {
  const r = await fetch('/field');
  if ((await r.text()) !== 'go') return;
  clearInterval(later);
  document.forms[0].append(document.getElementById('later').content);
}, 50);
</script>`
	}
	return `<!doctype html><html><head><title>Enter your password</title></head><body>
` + form + `
` + extra + eventScript + humanPoll(step, next) + `</body></html>`
}

func (f *pwFixture) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// received returns what the pages received: the reported events, the submits
// and the number of times the canary arrived.
func (f *pwFixture) received() (events []string, submits []bool, canaries, redirectHits int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events), slices.Clone(f.submits), f.canaries, f.redirectHits
}

// pressed returns the presses of a mouse button that the pages reported.
func (f *pwFixture) pressed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.clicks)
}

// pwScenario is what the test does while the driver runs; stop cancels the
// driver's context and waits for its result.
type pwScenario func(t *testing.T, f *pwFixture, out *lockedBuffer, stop func())

// humanFinishes waits for the lines, acts as the human on the challenge page
// and lets the driver run until it reaches gcloud's listener by itself.
func humanFinishes(lines ...string) pwScenario {
	return func(t *testing.T, f *pwFixture, out *lockedBuffer, _ func()) {
		waitLine(t, out, 30*time.Second, lines...)
		// Several polls of the driver pass on the challenge page.
		time.Sleep(time.Second)
		f.humanNow()
	}
}

// handedOverThenConsent waits for the lines, acts as the human, and stops the
// driver after it has seen the consent page for a while: it must not click
// "Allow" there.
func handedOverThenConsent(lines ...string) pwScenario {
	return func(t *testing.T, f *pwFixture, out *lockedBuffer, stop func()) {
		waitLine(t, out, 30*time.Second, lines...)
		f.humanNow()
		consentThenStop(t, f, out, stop)
	}
}

// consentThenStop waits until the driver has seen the consent page for a
// while, and stops it.
func consentThenStop(t *testing.T, f *pwFixture, out *lockedBuffer, stop func()) {
	t.Helper()
	waitFor(t, 30*time.Second, "the consent page to load", func() bool { return slices.Contains(f.log(), ConsentPath) })
	waitLine(t, out, 10*time.Second, "page: consent")
	time.Sleep(2 * time.Second)
	stop()
}

// againAfterTheHuman waits for the lines on the first password page, acts as
// the human there, which leads to bouncePath, lets that page move on to the
// password page again once the driver has reported it, waits until the driver
// says that it waits for the human on that second password page, and acts as
// the human once more, which leads to the consent page.
func againAfterTheHuman(lines ...string) func(t *testing.T, f *pwFixture, out *lockedBuffer) {
	return func(t *testing.T, f *pwFixture, out *lockedBuffer) {
		waitLine(t, out, 30*time.Second, lines...)
		// A loopback page is reported by its host alone, so the first load
		// of the scenario can print the same text: only the output written
		// after the lines of the first password page counts.
		mark := len(out.String())
		f.humanNow()
		waitFor(t, 30*time.Second, "the driver to report the page between the two password pages", func() bool {
			return strings.Contains(out.String()[mark:], "page: other (")
		})
		f.seenNow()
		waitFor(t, 30*time.Second, "the second password page", func() bool {
			n := 0
			for _, p := range f.log() {
				if p == PasswordPath {
					n++
				}
			}
			return n == 2
		})
		// The page between the two password pages is no challenge page, so
		// the driver says again that it waits for the human, on the tick that
		// also decides not to type on the second password page: that page
		// moves on only after this line, whatever the timing of the reads.
		waitFor(t, 30*time.Second, "the driver to wait for the human on the second password page", func() bool {
			return strings.Contains(out.String()[mark:], "waiting for you in Chrome: sign-in challenge")
		})
		f.humanNow()
	}
}

// lineHook runs inside the driver's Say, on the driver's goroutine, after the
// line was printed; end ends the driver's context.
type lineHook func(t *testing.T, f *pwFixture, tab *Tab, line string, end func())

// endAfterSubmit ends the run from inside the line that says the password was
// submitted, once done holds. The driver reads the tab only on its own
// goroutine, so no read of it can come between the submit and the end of the
// run: the run ends before any tick saw what the submit led to.
func endAfterSubmit(what string, done func(t *testing.T, f *pwFixture, tab *Tab) bool) lineHook {
	return func(t *testing.T, f *pwFixture, tab *Tab, line string, end func()) {
		if line != "password: typed and submitted" {
			return
		}
		// t.Fatal must not run on this goroutine: a timeout is reported and
		// the run is ended all the same.
		for limit := time.Now().Add(10 * time.Second); !done(t, f, tab); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(limit) {
				t.Errorf("timed out after 10s waiting for %s", what)
				break
			}
		}
		end()
	}
}

// Kinds of key and input events a scenario expects the pages to report.
const (
	// evNone: no key and no input event at all.
	evNone = iota
	// evInserted: exactly one insertion and no key event.
	evInserted
	// evSubmitted: exactly one insertion and exactly one Enter press, with at
	// most its own release.
	evSubmitted
)

func TestDriverPassword(t *testing.T) {
	c := chrometest.Start(t, 0)
	bctx := connect(t, c)
	const (
		waiting   = "waiting for you in Chrome: sign-in challenge"
		precede   = "password: not typed: this run's click on the account row did not directly precede the page"
		notTaken  = "password: the field did not take the typed text; no Enter sent; finish in the browser"
		frameGone = "password: typed, but the main frame is no longer the password page of the sign-in origin; no Enter sent; finish in the browser"
		// One of these follows the click on a field that turned disabled.
		disabledAfterClick = "password: not typed: the field is disabled after the click"
		noFocusAfterClick  = "password: not typed: the field does not have the focus after the click"
	)
	typed := []string{"password field: clicked", "password: typed and submitted"}

	tests := map[string]struct {
		// opt holds the pages; afterAuth defaults to the chooser, afterChooser
		// to the password page, kind to pwField and submit to toConsent.
		opt pwOptions
		// deadline, when not zero, ends the driver's context this long after
		// the scenario starts.
		deadline time.Duration
		// noPassword runs the driver without a password, as without the flag.
		noPassword bool
		// otp gives the driver a source of one-time codes, as --otp-command
		// does, and wantOTPRuns is how often the driver may call it.
		otp         bool
		wantOTPRuns int32
		// https leaves the driver's scheme unset, so that it expects https.
		https bool
		// settle is the driver's SettleTimeout; one second when zero.
		settle time.Duration
		// onLine, when set, runs inside the driver's Say after each line.
		onLine lineHook
		run    pwScenario
		// untouched says that the pages must report no press of a mouse
		// button and the output no line about the password.
		untouched    bool
		want         Result
		wantRequests []string
		wantLines    []string
		wantEvents   int
		// wantSubmits is, per submit of the form, whether it carried exactly
		// the password; wantCanaries how often the password arrived at all.
		wantSubmits  []bool
		wantCanaries int
		wantHits     int
	}{
		"success: typed, and the page moved on to the consent page, where Allow is clicked": {
			run:          func(*testing.T, *pwFixture, *lockedBuffer, func()) {},
			want:         Result{AccountClicked: true, PasswordTyped: true, AllowClicked: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, "/submit", ConsentPath},
			wantLines:    append(slices.Clone(typed), "password: typed; the page moved on", "allow button: clicked"),
			wantEvents:   evSubmitted,
			wantSubmits:  []bool{true},
			wantCanaries: 1,
			wantHits:     1,
		},
		"success: typed, and the page moved on to a second challenge, which waits for the human": {
			opt: pwOptions{submit: toChallenge},
			run: func(t *testing.T, f *pwFixture, out *lockedBuffer, stop func()) {
				humanFinishes(append(slices.Clone(typed), "password: typed; the page moved on", waiting)...)(t, f, out, stop)
				// The driver waits for the human on the second challenge only,
				// not on the password page while its own submit was pending.
				s := out.String()
				if strings.Count(s, waiting) != 1 || strings.Index(s, waiting) < strings.Index(s, "password: typed; the page moved on") {
					t.Errorf("the waiting line is not printed exactly once, after the password page was left")
				}
			},
			want:         Result{AccountClicked: true, PasswordTyped: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, "/submit", secondChallengePath, ConsentPath},
			wantLines:    []string{"allow button: clicked"},
			wantEvents:   evSubmitted,
			wantSubmits:  []bool{true},
			wantCanaries: 1,
			wantHits:     1,
		},
		"error: typed, but the page did not move on: handed over, and Allow is not clicked afterwards": {
			opt:          pwOptions{submit: toNowhere},
			run:          handedOverThenConsent(append(slices.Clone(typed), "password: typed, but the page did not move on; finish in the browser")...),
			want:         Result{AccountClicked: true, PasswordTyped: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, "/submit", ConsentPath},
			wantEvents:   evSubmitted,
			wantSubmits:  []bool{true},
			wantCanaries: 1,
		},
		"error: the run ended after the submit, before the page changed: its own line": {
			opt: pwOptions{submit: toNowhere},
			// The form's request leaves the page after the key press; the
			// page stays where it is.
			onLine: endAfterSubmit("the submit of the form", func(_ *testing.T, f *pwFixture, _ *Tab) bool { return slices.Contains(f.log(), "/submit") }),
			run: func(t *testing.T, _ *pwFixture, out *lockedBuffer, stop func()) {
				waitLine(t, out, 30*time.Second, "password: typed and submitted; the run ended before the page changed")
				stop()
			},
			want:         Result{AccountClicked: true, PasswordTyped: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, "/submit"},
			wantLines:    append(slices.Clone(typed), "password: typed and submitted; the run ended before the page changed"),
			wantEvents:   evSubmitted,
			wantSubmits:  []bool{true},
			wantCanaries: 1,
		},
		"success: the login reached gcloud right after the submit and the run ended before a tick saw it: the page moved on": {
			opt: pwOptions{submit: toGcloud},
			// The tab can show the listener's address while its request is
			// still under way, so the run ends only once the listener has
			// counted the request as well.
			onLine: endAfterSubmit("the tab to show gcloud's listener, and the listener to count the request", func(t *testing.T, f *pwFixture, tab *Tab) bool {
				u, err := tab.URL(t.Context())
				_, _, _, hits := f.received()
				return err == nil && strings.TrimPrefix(f.redirect.URL, "http://") == u.Host && hits > 0
			}),
			run: func(t *testing.T, _ *pwFixture, out *lockedBuffer, stop func()) {
				waitLine(t, out, 30*time.Second, "password: typed; the page moved on")
				stop()
				s := out.String()
				for _, line := range []string{"the login reached gcloud; the driver stops", "password: typed and submitted; the run ended before the page changed"} {
					if strings.Contains(s, line) {
						t.Errorf("output holds %q; want the line chosen by the final read of the tab only", line)
					}
				}
			},
			want:         Result{AccountClicked: true, PasswordTyped: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, "/submit"},
			wantLines:    append(slices.Clone(typed), "password: typed; the page moved on"),
			wantEvents:   evSubmitted,
			wantSubmits:  []bool{true},
			wantCanaries: 1,
			wantHits:     1,
		},
		"success: the page moved on to a second challenge right after the submit and the run ended before a tick saw it: the page moved on": {
			opt: pwOptions{submit: toChallenge},
			onLine: endAfterSubmit("the tab to show the second challenge page, and its request to arrive", func(t *testing.T, f *pwFixture, tab *Tab) bool {
				u, err := tab.URL(t.Context())
				return err == nil && u.EscapedPath() == secondChallengePath && slices.Contains(f.log(), secondChallengePath)
			}),
			run: func(t *testing.T, _ *pwFixture, out *lockedBuffer, stop func()) {
				waitLine(t, out, 30*time.Second, "password: typed; the page moved on")
				stop()
				// Only the final read of the tab saw the second challenge: no
				// tick reported it or waited there.
				s := out.String()
				if n := strings.Count(s, "page: human-wait"); n != 1 {
					t.Errorf("%d page lines for a challenge page, want 1: the password page only", n)
				}
				for _, line := range []string{waiting, "password: typed and submitted; the run ended before the page changed"} {
					if strings.Contains(s, line) {
						t.Errorf("output holds %q; want the line chosen by the final read of the tab only", line)
					}
				}
			},
			want:         Result{AccountClicked: true, PasswordTyped: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, "/submit", secondChallengePath},
			wantLines:    append(slices.Clone(typed), "password: typed; the page moved on"),
			wantEvents:   evSubmitted,
			wantSubmits:  []bool{true},
			wantCanaries: 1,
		},
		"error: the field does not keep the text: no key is sent, handed over, and Allow is not clicked afterwards": {
			opt:          pwOptions{kind: pwRefuse},
			run:          handedOverThenConsent("password field: clicked", notTaken),
			want:         Result{AccountClicked: true, PasswordTyped: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
		},
		"error: the field keeps part of the text: no key is sent, handed over, and Allow is not clicked afterwards": {
			opt:          pwOptions{kind: pwShort},
			run:          handedOverThenConsent("password field: clicked", notTaken),
			want:         Result{AccountClicked: true, PasswordTyped: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantEvents:   evInserted,
		},
		"error: the page changes its address when the text arrives: no key is sent, handed over": {
			opt:          pwOptions{kind: pwReplace},
			run:          handedOverThenConsent("password field: clicked", frameGone),
			want:         Result{AccountClicked: true, PasswordTyped: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantEvents:   evInserted,
		},
		"error: the page loads a new document at the same address when the text arrives: no key is sent, handed over": {
			// The navigation starts inside the handler of the input event,
			// before Chrome answers the insertion. Chrome then holds the
			// driver's next command to the tab, the read of the main frame,
			// until the new document has committed, and that document
			// answers it: with the stand-in's answer to the new document held
			// back for three seconds the line still came, after the answer,
			// and with it held for seven the read ran out of its own time
			// limit. So the order holds whatever the timing; the one window
			// is that limit of five seconds for a document that the stand-in
			// serves at once.
			opt:          pwOptions{kind: pwNavigate, again: pwField},
			run:          handedOverThenConsent("password field: clicked", frameGone),
			want:         Result{AccountClicked: true, PasswordTyped: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, PasswordPath, ConsentPath},
			wantEvents:   evInserted,
		},
		"error: the page is not served over the expected scheme: clicked, nothing typed": {
			https:        true,
			run:          humanFinishes("password field: clicked", "password: not typed: the main frame is not the password page of the sign-in origin", waiting),
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: no password field: nothing typed, the driver waits as without a password": {
			opt:          pwOptions{kind: pwNone},
			run:          humanFinishes("password: not typed: 0 element(s) matched, 0 visible; need exactly one visible", waiting),
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: no visible password field: nothing typed": {
			opt:          pwOptions{kind: pwHidden},
			run:          humanFinishes("password: not typed: 1 element(s) matched, 0 visible; need exactly one visible", waiting),
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: two password fields: nothing typed": {
			opt:          pwOptions{kind: pwTwo},
			run:          humanFinishes("password: not typed: 2 element(s) matched, 2 visible; need exactly one visible", waiting),
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: a disabled password field: nothing typed": {
			opt:          pwOptions{kind: pwDisabled},
			run:          humanFinishes("password: not typed: the field is disabled", waiting),
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			// The whole line: the field is refused before the click.
			wantLines: []string{"password: not typed: the field is disabled"},
			wantHits:  1,
		},
		"error: a password field in a disabled fieldset: nothing typed": {
			opt:          pwOptions{kind: pwFieldset},
			run:          humanFinishes("password: not typed: the field is disabled", waiting),
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			// The whole line: the field is refused before the click.
			wantLines: []string{"password: not typed: the field is disabled"},
			wantHits:  1,
		},
		"error: a read-only password field: nothing typed": {
			opt:          pwOptions{kind: pwReadOnly},
			run:          humanFinishes("password: not typed: the field is read-only", waiting),
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			// The whole line: the field is refused before the click.
			wantLines: []string{"password: not typed: the field is read-only"},
			wantHits:  1,
		},
		"error: a field that turns read-only when it gets the focus: clicked, nothing typed": {
			opt:          pwOptions{kind: pwReadOnlyOnFocus},
			run:          humanFinishes("password field: clicked", "password: not typed: the field is read-only after the click", waiting),
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: a field that turns disabled when it gets the focus: clicked, nothing typed": {
			opt: pwOptions{kind: pwDisabledOnFocus},
			run: func(t *testing.T, f *pwFixture, out *lockedBuffer, stop func()) {
				// Chrome takes the focus from a field that turned disabled a
				// little later, at a time no page can fix: the check after the
				// click sees either the lost focus or the disabled field.
				waitFor(t, 30*time.Second, "the line about the field after the click", func() bool {
					s := out.String()
					return strings.Contains(s, disabledAfterClick) || strings.Contains(s, noFocusAfterClick)
				})
				humanFinishes("password field: clicked", waiting)(t, f, out, stop)
			},
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: a field that turns read-only when the text arrives: no key is sent, handed over": {
			opt:          pwOptions{kind: pwReadOnlyOnInput},
			run:          handedOverThenConsent("password field: clicked", notTaken),
			want:         Result{AccountClicked: true, PasswordTyped: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantEvents:   evInserted,
		},
		"error: a field that turns disabled when the text arrives: no key is sent, handed over": {
			opt:          pwOptions{kind: pwDisabledOnInput},
			run:          handedOverThenConsent("password field: clicked", notTaken),
			want:         Result{AccountClicked: true, PasswordTyped: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantEvents:   evInserted,
		},
		"error: a covered password field: the click is refused, nothing typed, no hand-over": {
			opt:          pwOptions{kind: pwCovered},
			run:          humanFinishes("password: not typed: another element is at the click point", waiting),
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: a field that already holds a value: clicked, nothing typed": {
			opt:          pwOptions{kind: pwFilled},
			run:          humanFinishes("password field: clicked", "password: not typed: the field is not empty", waiting),
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: the password page again after a refused click: nothing is typed on either": {
			opt: pwOptions{kind: pwCovered, again: pwField},
			run: func(t *testing.T, f *pwFixture, out *lockedBuffer, _ func()) {
				againAfterTheHuman("password: not typed: another element is at the click point", waiting)(t, f, out)
			},
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, bouncePath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: the password page again after the field did not take the text: no second insertion": {
			opt: pwOptions{kind: pwShort, again: pwField},
			run: func(t *testing.T, f *pwFixture, out *lockedBuffer, stop func()) {
				againAfterTheHuman("password field: clicked", notTaken)(t, f, out)
				consentThenStop(t, f, out, stop)
			},
			// A challenge page after a hand-over still gets the waiting line.
			want:         Result{AccountClicked: true, PasswordTyped: true, WaitedForHuman: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, bouncePath, PasswordPath, ConsentPath},
			wantEvents:   evInserted,
		},
		"error: the password page without this run's account click: nothing typed": {
			opt:          pwOptions{afterAuth: PasswordPath},
			run:          humanFinishes(precede, waiting),
			want:         Result{AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: a foreign host between the account click and the password page: nothing typed": {
			opt: pwOptions{afterChooser: "foreign:" + foreignBouncePath},
			run: func(t *testing.T, f *pwFixture, out *lockedBuffer, stop func()) {
				waitLine(t, out, 30*time.Second, "page: other ("+hostOf(t, f.foreign.URL)+")")
				f.seenNow()
				humanFinishes(precede, waiting)(t, f, out, stop)
			},
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, "foreign:" + foreignBouncePath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: another challenge page between the account click and the password page: nothing typed": {
			opt: pwOptions{afterChooser: bounceChallengePath},
			run: func(t *testing.T, f *pwFixture, out *lockedBuffer, stop func()) {
				// The first challenge page the driver reports is that one: the
				// password page comes only after seenNow.
				waitLine(t, out, 30*time.Second, "page: human-wait")
				f.seenNow()
				humanFinishes(waiting, precede)(t, f, out, stop)
			},
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, bounceChallengePath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
		"error: the code page before the password was typed: the OTP command does not run": {
			opt: pwOptions{afterChooser: bounceChallengePath},
			otp: true,
			run: func(t *testing.T, f *pwFixture, out *lockedBuffer, stop func()) {
				waitLine(t, out, 30*time.Second, "page: human-wait")
				f.seenNow()
				humanFinishes(waiting, precede)(t, f, out, stop)
			},
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, bounceChallengePath, PasswordPath, ConsentPath},
			wantLines:    []string{"code: not typed: this run did not type the password before the page"},
			wantHits:     1,
		},
		"error: the tab was handed over before the password page: nothing typed": {
			opt: pwOptions{chooser: chooserInert},
			run: func(t *testing.T, f *pwFixture, out *lockedBuffer, stop func()) {
				waitLine(t, out, 30*time.Second, "page: chooser")
				// The driver clicks the account row of the inert chooser, and the
				// page changes nothing.
				waitLine(t, out, 30*time.Second, "no change after the click; finish in the browser")
				f.proceedNow()
				handedOverThenConsent("password: not typed: the tab was handed to you earlier in this run", waiting)(t, f, out, stop)
			},
			want:         Result{AccountClicked: true, WaitedForHuman: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
		},
		"error: the tab closed while the driver waits for a disabled field to be enabled: nothing typed, the tab is lost": {
			opt:    pwOptions{kind: pwDisabled},
			settle: 5 * time.Second,
			run: func(t *testing.T, f *pwFixture, out *lockedBuffer, _ func()) {
				waitLine(t, out, 30*time.Second, "page: human-wait")
				// Several queries see the disabled field before the tab goes, so
				// that a later query fails while the driver still polls.
				time.Sleep(500 * time.Millisecond)
				f.closeTab()
			},
			want:         Result{AccountClicked: true, WaitedForHuman: true, TabLost: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath},
		},
		"error: less than the margin is left when the field appears: the click is refused, nothing typed": {
			// The field appears once less than pressMargin is left, so the
			// check before the press refuses whenever it comes. The window
			// runs from then to the deadline, just under pressMargin, for one
			// query, the scroll, two reads of the box, the mouse move with
			// its 100 ms wait, the hit test and a read of the tab: they took
			// 0.25 s at most, also with every core of the machine kept busy,
			// an eighth of the window. The driver is on the password page
			// about 0.4 s into the run, long before the field appears.
			opt:          pwOptions{fieldLeft: pressMargin},
			deadline:     8 * time.Second,
			settle:       30 * time.Second,
			run:          func(*testing.T, *pwFixture, *lockedBuffer, func()) {},
			want:         Result{AccountClicked: true, WaitedForHuman: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath},
			wantLines:    []string{"password: not typed: too close to the overall deadline", waiting},
		},
		"error: less than the margin is left after the click on the field: nothing typed": {
			// The field appears with four seconds more than pressMargin left:
			// that is the window to reach the check before the press with
			// enough time left, and the click took 0.25 s at most. The page
			// then holds the press until less than pressMargin is left, at
			// most four seconds, inside the press call's own limit of five.
			// After the hold the driver has just under pressMargin to send
			// the release, read the tab, check the field and read the main
			// frame before it refuses: that took 0.15 s at most, also with
			// every core of the machine kept busy.
			opt:          pwOptions{kind: pwHoldClick, fieldLeft: pressMargin + 4*time.Second, holdLeft: pressMargin},
			deadline:     12 * time.Second,
			settle:       30 * time.Second,
			run:          func(*testing.T, *pwFixture, *lockedBuffer, func()) {},
			want:         Result{AccountClicked: true, WaitedForHuman: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath},
			wantLines:    []string{"password field: clicked", "password: not typed: too close to the overall deadline after the click", waiting},
		},
		"error: less than the margin is left after the text: no key is sent, handed over": {
			// The field appears with four seconds more than pressMargin left:
			// that is the window for the click and the checks after it, which
			// need more than the margin left and took 0.25 s at most. The page
			// then holds the insertion until less than pressMargin is left,
			// at most four seconds, inside the insertion call's own limit of
			// five. After the hold the driver has just under pressMargin to
			// read the main frame and check the field before it refuses the
			// Enter: that took 50 ms at most, also with every core of the
			// machine kept busy.
			opt:          pwOptions{kind: pwHoldAfter, fieldLeft: pressMargin + 4*time.Second, holdLeft: pressMargin},
			deadline:     12 * time.Second,
			settle:       30 * time.Second,
			run:          func(*testing.T, *pwFixture, *lockedBuffer, func()) {},
			want:         Result{AccountClicked: true, PasswordTyped: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath},
			wantLines:    []string{"password field: clicked", "password: typed, but too close to the overall deadline to send Enter; finish in the browser"},
			wantEvents:   evInserted,
		},
		"error: the run ended while the text was being inserted: no key is sent, the outcome is unknown": {
			opt: pwOptions{kind: pwHoldAfter},
			run: func(t *testing.T, f *pwFixture, _ *lockedBuffer, stop func()) {
				// The page holds inside the handler of the input event, so the
				// insertion is not answered until the hold ends, after the run.
				select {
				case <-f.holding:
				case <-time.After(30 * time.Second):
					t.Fatal("the page did not start its hold within 30s")
				}
				stop()
				f.release()
			},
			want:         Result{AccountClicked: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath},
			wantLines:    []string{"password field: clicked", "password: typing outcome unknown, interrupted during dispatch"},
			wantEvents:   evInserted,
		},
		"error: the path differs from the password page: nothing typed, no password line": {
			opt:          pwOptions{afterChooser: PasswordPath + "x"},
			run:          humanFinishes("page: human-wait", waiting),
			untouched:    true,
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath + "x", ConsentPath},
			wantHits:     1,
		},
		"error: the host differs from the sign-in host: nothing typed": {
			opt: pwOptions{afterChooser: "foreign:" + PasswordPath},
			run: func(t *testing.T, _ *pwFixture, out *lockedBuffer, stop func()) {
				waitLine(t, out, 30*time.Second, "stopped at ", "; finish in the browser")
				stop()
			},
			untouched:    true,
			want:         Result{AccountClicked: true, HandedOver: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, "foreign:" + PasswordPath},
		},
		"success: without a password nothing is typed, as before the flag existed": {
			noPassword:   true,
			run:          humanFinishes(waiting),
			untouched:    true,
			want:         Result{AccountClicked: true, AllowClicked: true, WaitedForHuman: true, Done: true},
			wantRequests: []string{"/o/oauth2/auth", ChooserPath, PasswordPath, ConsentPath},
			wantHits:     1,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			out := &lockedBuffer{}
			printer := diag.NewPrinter(out)
			opt := tt.opt
			opt.afterAuth = cmp.Or(opt.afterAuth, ChooserPath)
			opt.afterChooser = cmp.Or(opt.afterChooser, PasswordPath)
			opt.kind = cmp.Or(opt.kind, pwField)
			opt.submit = cmp.Or(opt.submit, toConsent)
			if tt.deadline != 0 {
				opt.deadline = start.Add(tt.deadline)
			}
			f := newPwFixture(t, opt)
			loginURL := f.pages.URL + "/o/oauth2/auth?client_id=" + itCanary + "&state=" + itCanary

			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			id, answered, err := CreateTab(ctx, bctx, loginURL)
			if err != nil || !answered {
				t.Fatalf("CreateTab: answered %t, error %v", answered, err)
			}
			defer func() { _ = closeTab(bctx, id) }()
			f.closeTab = func() {
				if err := closeTab(bctx, id); err != nil {
					t.Fatalf("closing the tab: %v", err)
				}
			}
			tab, err := AttachTab(ctx, bctx, id)
			if err != nil {
				t.Fatalf("AttachTab: %v", err)
			}
			defer tab.Detach()
			dctx, dcancel := context.WithCancel(ctx)
			if tt.deadline != 0 {
				dctx, dcancel = context.WithDeadline(ctx, opt.deadline)
			}
			defer dcancel()
			say := printer.Say
			if tt.onLine != nil {
				say = func(format string, args ...any) {
					printer.Say(format, args...)
					tt.onLine(t, f, tab, fmt.Sprintf(format, args...), dcancel)
				}
			}
			cfg := Config{
				ExpectHost:    hostOf(t, f.pages.URL),
				ExpectScheme:  "http",
				RedirectHost:  hostOf(t, f.redirect.URL),
				Account:       itAccount,
				Say:           say,
				Password:      pwCanary,
				PollInterval:  100 * time.Millisecond,
				StuckAfter:    3 * time.Second,
				NoChangeAfter: 3 * time.Second,
				SettleTimeout: cmp.Or(tt.settle, time.Second),
			}
			if tt.noPassword {
				cfg.Password = ""
			}
			var otpRuns atomic.Int32
			if tt.otp {
				cfg.OTP = func(context.Context) (string, error) {
					otpRuns.Add(1)
					return "123456", nil
				}
			}
			if tt.https {
				cfg.ExpectScheme = ""
			}
			d, err := NewDriver(cfg, tab)
			if err != nil {
				t.Fatalf("NewDriver: %v", err)
			}
			done := make(chan Result, 1)
			go func() { done <- d.Run(dctx) }()
			var (
				res     Result
				stopped bool
			)
			stop := func() {
				dcancel()
				select {
				case res = <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("the driver did not return within 10s after its context was cancelled")
				}
				stopped = true
			}
			tt.run(t, f, out, stop)
			if !stopped {
				select {
				case res = <-done:
				case <-time.After(30 * time.Second):
					t.Fatalf("the driver did not return within 30s; output:\n%s", redactLine(out.String()))
				}
			}
			// No wait for late reports: eventScript states why every event the
			// driver caused is recorded by now.

			output := out.String()
			t.Logf("driver output:\n%s", strings.ReplaceAll(output, pwCanary, "<password>"))
			if diff := gocmp.Diff(tt.want, res); diff != "" {
				t.Errorf("Result mismatch (-want +got):\n%s", diff)
			}
			if got := otpRuns.Load(); got != tt.wantOTPRuns {
				t.Errorf("the OTP command ran %d time(s), want %d", got, tt.wantOTPRuns)
			}
			// An attempt is made on the first sight of the password page on the
			// sign-in host, whatever its outcome, and uses the password up.
			wantHeld := !tt.noPassword && !slices.Contains(f.log(), PasswordPath)
			if held := d.cfg.Password != ""; held != wantHeld {
				t.Errorf("the driver holds a password after the run: %t, want %t", held, wantHeld)
			}
			if diff := gocmp.Diff(tt.wantRequests, f.log()); diff != "" {
				t.Errorf("page requests, in order, mismatch (-want +got):\n%s", diff)
			}
			events, submits, canaries, hits := f.received()
			t.Logf("events the pages reported: %q", events)
			checkPasswordEvents(t, events, tt.wantEvents)
			if diff := gocmp.Diff(tt.wantSubmits, submits); diff != "" {
				t.Errorf("submits of the password form, each true when it carried exactly the password (-want +got):\n%s", diff)
			}
			if canaries != tt.wantCanaries {
				t.Errorf("the password arrived at the pages %d time(s), want %d", canaries, tt.wantCanaries)
			}
			if hits != tt.wantHits {
				t.Errorf("the redirect target got %d request(s), want %d", hits, tt.wantHits)
			}
			for _, want := range tt.wantLines {
				if !strings.Contains(output, diag.Prefix+want+"\n") {
					t.Errorf("output lacks the line %q", diag.Prefix+want)
				}
			}
			// One attempt per run: every line about the password is printed
			// at most once.
			seen := map[string]int{}
			for line := range strings.Lines(output) {
				if strings.HasPrefix(line, diag.Prefix+"password") {
					seen[line]++
				}
			}
			for line, n := range seen {
				if n > 1 {
					t.Errorf("the line %q was printed %d times, want at most once", redactLine(strings.TrimSuffix(line, "\n")), n)
				}
			}
			if tt.untouched {
				if strings.Contains(output, "password") {
					t.Errorf("output mentions the password; want no line about it")
				}
				if clicks := f.pressed(); len(clicks) != 0 {
					t.Errorf("the pages reported the presses %q; want none", clicks)
				}
			}
			checkPasswordOutput(t, output)
			t.Logf("scenario took %s", time.Since(start).Round(time.Millisecond))
		})
	}
}

// checkPasswordEvents checks the key and input events the pages reported
// against the kind want: evNone, evInserted or evSubmitted.
func checkPasswordEvents(t *testing.T, events []string, want int) {
	t.Helper()
	count := map[string]int{}
	for _, ev := range events {
		count[ev]++
	}
	var wantCount map[string]int
	switch want {
	case evNone:
		wantCount = map[string]int{}
	case evInserted:
		wantCount = map[string]int{"input insertText": 1}
	case evSubmitted:
		wantCount = map[string]int{"input insertText": 1, "keydown Enter": 1, "keyup Enter": count["keyup Enter"]}
		if count["keyup Enter"] > 1 {
			t.Errorf("the page saw %d releases of Enter, want at most 1", count["keyup Enter"])
		}
	}
	if diff := gocmp.Diff(wantCount, count); diff != "" {
		t.Errorf("events the pages reported, by count (-want +got):\n%s", diff)
	}
}

// checkPasswordOutput fails the test for a line of the driver's output
// without the prefix, or one that leaks a query, a fragment, the account, the
// canary of the URLs, the password or the temporary directory. An offending
// line is printed through redactLine, so that the failure does not put what
// leaked into the test log.
func checkPasswordOutput(t *testing.T, output string) {
	t.Helper()
	for line := range strings.Lines(output) {
		line = strings.TrimSuffix(line, "\n")
		switch {
		case !strings.HasPrefix(line, diag.Prefix):
			t.Errorf("output line without the prefix: %q", redactLine(line))
		case strings.ContainsAny(line, "?#@"), strings.Contains(line, itCanary), strings.Contains(line, itAccount), strings.Contains(line, pwCanary):
			t.Errorf("output line leaks a query, fragment, address, canary or the password: %q", redactLine(line))
		case strings.Contains(line, filepath.Base(os.TempDir())):
			t.Errorf("output line names the temporary directory: %q", redactLine(line))
		}
	}
}

// redactLine returns s with the password, the canary of the URLs and the
// account replaced, and with everything after the first "?" or "#" removed.
func redactLine(s string) string {
	s = strings.NewReplacer(pwCanary, "<password>", itCanary, "<canary>", itAccount, "<account>").Replace(s)
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i+1] + "<removed>"
	}
	return s
}

func TestRedactLine(t *testing.T) {
	tests := map[string]struct {
		line, want string
	}{
		"success: the password, the canary and the account are replaced": {
			line: "x " + pwCanary + " " + itCanary + " " + itAccount,
			want: "x <password> <canary> <account>",
		},
		"success: everything after a question mark is removed": {
			line: "page: other (example.com/a?state=" + pwCanary + "#f)",
			want: "page: other (example.com/a?<removed>",
		},
		"success: everything after a fragment mark is removed": {
			line: "page: other (example.com/a#" + pwCanary + ")",
			want: "page: other (example.com/a#<removed>",
		},
		"success: a clean line is unchanged": {
			line: "password: typed and submitted",
			want: "password: typed and submitted",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := redactLine(tt.line)
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("redactLine mismatch (-want +got):\n%s", diff)
			}
			if strings.Contains(got, pwCanary) {
				t.Errorf("redactLine kept the password")
			}
		})
	}
}

// TestAfterTick covers the rule for "this run's click on the account row
// directly preceded the password page", one tick at a time.
func TestAfterTick(t *testing.T) {
	const host = GoogleHost
	addr := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", raw, err)
		}
		return u
	}
	tests := map[string]struct {
		prev bool
		tick tick
		want bool
	}{
		"success: the chooser document that was clicked keeps the chain": {
			prev: true,
			tick: tick{state: StateChooser, u: addr("https://" + host + ChooserPath), onClickedDoc: true},
			want: true,
		},
		"success: other with a scheme that is not http or https keeps the chain": {
			prev: true,
			tick: tick{state: StateOther, u: addr("about:blank")},
			want: true,
		},
		"success: other without a host keeps the chain": {
			prev: true,
			tick: tick{state: StateOther, u: addr("https:///v3/signin")},
			want: true,
		},
		"success: other on the sign-in host keeps the chain": {
			prev: true,
			tick: tick{state: StateOther, u: addr("https://" + host + "/v3/signin/identifier")},
			want: true,
		},
		"error: other on a foreign host clears the chain": {
			prev: true,
			tick: tick{state: StateOther, u: addr("https://elsewhere.example/v3/signin/identifier")},
		},
		"error: another challenge path clears the chain": {
			prev: true,
			tick: tick{state: StateHumanWait, u: addr("https://" + host + "/v3/signin/challenge/dp")},
		},
		"error: the password page clears the chain, which counts for its first tick only": {
			prev: true,
			tick: tick{state: StateHumanWait, u: addr("https://" + host + PasswordPath)},
		},
		"error: the consent page clears the chain": {
			prev: true,
			tick: tick{state: StateConsent, u: addr("https://" + host + ConsentPath)},
		},
		"error: the chooser after the tab left it clears the chain": {
			prev: true,
			tick: tick{state: StateChooser, u: addr("https://" + host + ChooserPath)},
		},
		"error: gcloud's page clears the chain": {
			prev: true,
			tick: tick{state: StateDone, u: addr("http://localhost:8085/")},
		},
		"error: a read of the tab that failed clears the chain": {
			prev: true,
			tick: tick{readFailed: true},
		},
		"error: a hand-over clears the chain, also on a page that keeps it otherwise": {
			prev: true,
			tick: tick{state: StateOther, u: addr("https://" + host + "/v3/signin/identifier"), handedOver: true},
		},
		"error: a hand-over clears the chain on the clicked chooser document": {
			prev: true,
			tick: tick{state: StateChooser, u: addr("https://" + host + ChooserPath), onClickedDoc: true, handedOver: true},
		},
		"error: no tick restores a chain that was cleared": {
			tick: tick{state: StateChooser, u: addr("https://" + host + ChooserPath), onClickedDoc: true},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := afterTick(tt.prev, tt.tick, host); got != tt.want {
				t.Errorf("afterTick(%t, %+v) = %t, want %t", tt.prev, tt.tick, got, tt.want)
			}
		})
	}
}

// TestEnterKey pins the two key events of the submit: Enter down with the
// carriage return that makes the page see a key press, then Enter up.
func TestEnterKey(t *testing.T) {
	tests := map[string]struct {
		got, want input.DispatchKeyEventParams
	}{
		"success: the key down carries the carriage return": {
			got:  enterKey[0],
			want: input.DispatchKeyEventParams{Type: input.DispatchKeyEventTypeKeyDown, Key: "Enter", Code: "Enter", Text: "\r", UnmodifiedText: "\r", WindowsVirtualKeyCode: 13, NativeVirtualKeyCode: 13},
		},
		"success: the key up releases the same key and carries no text": {
			got:  enterKey[1],
			want: input.DispatchKeyEventParams{Type: input.DispatchKeyEventTypeKeyUp, Key: "Enter", Code: "Enter", WindowsVirtualKeyCode: 13, NativeVirtualKeyCode: 13},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if diff := gocmp.Diff(tt.want, tt.got); diff != "" {
				t.Errorf("key event mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
