package flow

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"

	"github.com/zchee/gcloud-login/internal/authurl"
	"github.com/zchee/gcloud-login/internal/diag"
)

// Default timings of the driver.
const (
	DefaultPollInterval  = 250 * time.Millisecond
	DefaultStuckAfter    = 30 * time.Second
	DefaultNoChangeAfter = 15 * time.Second
	DefaultSettleTimeout = 5 * time.Second
	// DefaultEnableTimeout bounds the wait for a matched element that is
	// disabled to become enabled. Google's consent page can keep "Allow"
	// disabled for a moment after it loaded, and a press on a disabled
	// button does nothing.
	DefaultEnableTimeout = 15 * time.Second
	// DefaultPendingTimeout bounds, in a headless Chrome, the wait after an
	// acknowledged click for the page to move on by itself, counted from
	// the click. Nobody can act in the tab, so a press the page ignored
	// ends the login then instead of at the overall timeout.
	DefaultPendingTimeout = 60 * time.Second
)

const (
	// maxDrift is how far, in CSS pixels, the click point may move between
	// the mouse move and the recomputation before the element counts as
	// moved.
	maxDrift = 2
	// hoverWait is the pause between the mouse move and the recomputation.
	hoverWait = 100 * time.Millisecond
	// pressMargin is the least time that must be left before the overall
	// deadline for the press to be sent, so that the deadline cannot cut off
	// the press call and leave its outcome unknown.
	pressMargin = 2 * time.Second
	// worldName names the isolated world in which the driver inspects nodes;
	// the page's own scripts cannot see it.
	worldName = "gcloud-login"
	// maxFailedReads is how many reads of the tab in a row may fail before the
	// tab counts as lost, when the browser cannot even list its tabs. A single
	// failed read is retried on the next tick.
	maxFailedReads = 3
)

// Config configures a Driver.
type Config struct {
	// ExpectHost is the host:port of the sign-in pages: GoogleHost in
	// production.
	ExpectHost string
	// ExpectScheme is the scheme of the sign-in pages, which the password is
	// typed into only over it: https when empty, as in production. Only tests
	// set it, to http, for stand-in pages on the loopback interface.
	ExpectScheme string
	// RedirectHost is the host:port of gcloud's loopback listener.
	RedirectHost string
	// Account is the email address whose row is clicked on the chooser.
	Account string
	// Say prints one line. It receives fixed texts, numbers and URLs
	// reduced by authurl.Redact only.
	Say func(format string, args ...any)
	// Reached, when not nil, is set as soon as a read of the tab sees it at
	// StateDone, by the driver and by Watch alike. Watch reports no loss once
	// it is set, so that closing the tab after such a read never aborts the
	// login, whichever of the two read it. A tab closed after it reached
	// gcloud's page but before any read saw it there still counts as lost.
	Reached *atomic.Bool
	// Headless says that the browser has no window, so that nobody can act
	// in the tab. Every hand-over then ends Run at once, and so does the
	// password page when the driver did not submit the password there. Other
	// sign-in challenges are still waited for, since one answered outside the
	// browser, such as a prompt on a phone, moves the page on by itself.
	Headless bool
	// Outline, when not nil, receives an outline of every document of the
	// sign-in origin that the tab shows, once per document, after it has
	// finished loading and before the driver acts on it: the state and the
	// text that outlineJS makes, which names the page's path and its forms
	// and controls in a fixed vocabulary and holds no text of the page and no
	// value of a field. It is a diagnostic for a page whose form the driver
	// does not know, and a best-effort one: a page that has not finished
	// loading within SettleTimeout is acted on without an outline. Waiting
	// for the load, by up to SettleTimeout, is the one change it makes to
	// the driver's timing.
	Outline func(state State, outline string)
	// OTP, when not nil, returns a one-time code of the account's
	// authenticator app. The driver uses it up on the first tick that sees
	// the code page (CodePath), but calls it only when it typed the password
	// in this run and has not handed the tab over; it then types the code
	// there as it types the password.
	OTP func(context.Context) (string, error)
	// Password, when not empty, is the account password that the driver types
	// once on the password page, under the conditions that Run states. The
	// driver drops its own reference at that attempt, whatever its outcome.
	// Watch never needs it.
	Password string

	// PollInterval, StuckAfter, NoChangeAfter, SettleTimeout, EnableTimeout
	// and PendingTimeout default to the Default values when zero.
	PollInterval   time.Duration
	StuckAfter     time.Duration
	NoChangeAfter  time.Duration
	SettleTimeout  time.Duration
	EnableTimeout  time.Duration
	PendingTimeout time.Duration
}

// Result says what the driver did.
type Result struct {
	// AccountClicked is true when the press on the account row was
	// acknowledged by the browser.
	AccountClicked bool
	// PasswordTyped is true when Input.insertText with the password was
	// acknowledged by the browser, whatever happened afterwards.
	PasswordTyped bool
	// CodeTyped is the same for the one-time code.
	CodeTyped bool
	// AllowClicked is true when the press on "Allow" was acknowledged.
	AllowClicked bool
	// WaitedForHuman is true when the driver said that it waits for the human
	// on a sign-in challenge page. It does not say so on the password page
	// while it waits for the outcome of its own submit there, nor after it
	// handed the tab over on that page, which HandedOver reports.
	WaitedForHuman bool
	// HandedOver is true when the driver handed the tab to the human: it
	// stopped on a page it does not know, refused or could not finish a
	// click, saw no change after a click, could not finish typing the
	// password, or saw no change after it submitted the password. After that
	// it clicks and types nothing.
	HandedOver bool
	// TabLost is true when the tab this run created is gone, or the browser
	// connection is: the tab is no longer in the browser's list of tabs, or
	// maxFailedReads reads of it failed in a row.
	TabLost bool
	// Done is true when the tab reached gcloud's listener or success page.
	Done bool
}

// Driver drives one tab.
type Driver struct {
	cfg        Config
	accountSel string
	tab        *Tab
	world      isolatedWorld
	res        Result
}

// NewDriver returns a driver for tab. The account must be a plain email.
func NewDriver(cfg Config, tab *Tab) (*Driver, error) {
	sel, err := AccountSelector(cfg.Account)
	if err != nil {
		return nil, err
	}
	if cfg.Say == nil {
		cfg.Say = func(string, ...any) {}
	}
	if cfg.ExpectScheme == "" {
		cfg.ExpectScheme = "https"
	}
	cfg.PollInterval = orDefault(cfg.PollInterval, DefaultPollInterval)
	cfg.StuckAfter = orDefault(cfg.StuckAfter, DefaultStuckAfter)
	cfg.NoChangeAfter = orDefault(cfg.NoChangeAfter, DefaultNoChangeAfter)
	cfg.SettleTimeout = orDefault(cfg.SettleTimeout, DefaultSettleTimeout)
	cfg.EnableTimeout = orDefault(cfg.EnableTimeout, DefaultEnableTimeout)
	cfg.PendingTimeout = orDefault(cfg.PendingTimeout, DefaultPendingTimeout)
	return &Driver{cfg: cfg, accountSel: sel, tab: tab}, nil
}

// orDefault returns d, or def when d is not positive.
func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// Run drives the tab until it reaches StateDone, the tab is lost, or ctx
// ends; the caller ends ctx when gcloud exits, on a signal or at the overall
// deadline. After ctx ends, Run reads the tab URL once more, so that a
// redirect that committed at the last moment counts as done.
//
// It clicks the account row once per run on the chooser, "Allow" once per run
// on the consent page, and nothing anywhere else, except on the password page
// when cfg.Password holds a password: there it makes one attempt per run, on
// the first tick that sees that page, to click the password field, insert the
// password and press Enter. When it typed the password and cfg.OTP is set, it
// also clicks "Try another way" on the phone prompt and the authenticator app
// on the list of challenges, once per run on each of those pages, and makes
// one attempt to type a code from cfg.OTP on the code page; it types nothing
// anywhere else. Once it has handed the tab to the human it clicks and types nothing more for the rest of
// the run, whatever page follows; a sign-in challenge is not a hand-over.
// Without a password it never types and never sends a key. It never navigates
// the tab and never touches another tab.
func (d *Driver) Run(ctx context.Context) Result {
	var (
		last       string // host and escaped path of the previous tick
		lastState  State
		since      time.Time // when last was first seen
		stuckSaid  bool
		clicked    = map[State]bool{}
		clickedDoc *url.URL // the page of the last click while it stays
		clickedAt  time.Time
		failures   int // failed reads of the tab in a row
		// waitSaid is true once the human was told to act on the current run
		// of sign-in challenge ticks.
		waitSaid bool
		// outlined is the loader and escaped path of the document last given
		// to cfg.Outline.
		outlined string
		// pressPending is true in a headless Chrome once the tab stayed on the
		// page of an acknowledged click for NoChangeAfter, until the tab
		// shows another page. The page may still move on by itself, and
		// nobody else acts in the tab, so it is not a hand-over: the driver
		// says so once and goes on reading the tab, until PendingTimeout
		// after the click, when it hands over.
		pressPending bool
		// afterAccount is true while every tick since this run's
		// acknowledged press on the account row is one that afterTick keeps.
		afterAccount bool
		// submitted is the password page on which the password was submitted,
		// until the tab leaves it or the wait for that ends.
		submitted   *url.URL
		submittedAt time.Time
		// submittedKind names what was submitted there, "password" or
		// "code".
		submittedKind = passwordKind.name
		// switched records the challenge pages on which the driver tried
		// to switch to the authenticator app.
		switched = map[string]bool{}
	)
	// ended returns the result once ctx has ended. A submit whose outcome the
	// driver did not see yet gets its line even then, chosen after the final
	// read of the tab by the comparison a tick makes: a tab that no longer
	// shows the document the password was submitted on has moved on.
	ended := func() Result {
		u := d.final()
		switch {
		case submitted == nil:
		case u != nil && !sameDoc(submitted, u):
			d.cfg.Say("%s: typed; the page moved on", submittedKind)
		default:
			d.cfg.Say("%s: typed and submitted; the run ended before the page changed", submittedKind)
		}
		return d.res
	}
	for {
		if ctx.Err() != nil {
			return ended()
		}
		u, err := d.tab.URL(ctx)
		if err != nil {
			afterAccount = afterTick(afterAccount, tick{readFailed: true}, d.cfg.ExpectHost)
			listed, lerr := d.tab.Listed(ctx)
			// Whether the run ended is decided by ctx alone: a dropped
			// connection makes the calls fail with context errors as well.
			if ctx.Err() != nil {
				return ended()
			}
			failures++
			if tabLost(failures, listed, lerr) {
				d.res.TabLost = true
				return d.res
			}
			_ = sleep(ctx, d.cfg.PollInterval)
			continue
		}
		failures = 0
		st := Classify(d.cfg.ExpectHost, d.cfg.RedirectHost, u)
		if st == StateDone {
			// Recorded before anything is printed, so that a close of the tab
			// that Watch sees in the meantime is not reported as a loss.
			d.reached()
		}
		// A change is detected on host and escaped path; only the redacted
		// form, which is the host alone for a loopback page, is printed.
		hp := authurl.Redact(u)
		now := time.Now()
		if key := u.Host + u.EscapedPath(); key != last || st != lastState {
			d.cfg.Say("page: %s (%s)", st, hp)
			last, since, stuckSaid, pressPending = key, now, false, false
		}
		if d.cfg.Outline != nil && u.Host == d.cfg.ExpectHost {
			// The outline is taken before the driver acts on the page,
			// which can leave it before the next tick.
			for end := time.Now().Add(d.cfg.SettleTimeout); !d.loaded(ctx, u) && time.Now().Before(end); {
				if sleep(ctx, d.cfg.PollInterval) != nil {
					break
				}
			}
			// loaded read the document's loader into d.world; a document
			// already outlined is not read again.
			if key := string(d.world.loader) + " " + u.EscapedPath(); key != outlined {
				if text, loader, ok := d.outline(ctx, u); ok && string(loader)+" "+u.EscapedPath() == key {
					d.cfg.Outline(st, text)
					outlined = key
				}
			}
		}
		if clickedDoc != nil && !sameDoc(clickedDoc, u) {
			clickedDoc = nil
		}
		if st != StateHumanWait {
			waitSaid = false
		}

		// The password page counts as directly preceded by this run's click
		// on the account row when the chain from that click holds on the
		// first tick that sees it; afterTick states the rule.
		preceded := afterAccount
		afterAccount = afterTick(afterAccount, tick{state: st, u: u, onClickedDoc: clickedDoc != nil, handedOver: d.res.HandedOver}, d.cfg.ExpectHost)

		// After its submit the driver waits for the tab to leave the password
		// page, for as long as it waits for a change after a click.
		if submitted != nil {
			switch {
			case !sameDoc(submitted, u):
				d.cfg.Say("%s: typed; the page moved on", submittedKind)
				submitted = nil
			case now.Sub(submittedAt) >= d.cfg.NoChangeAfter:
				d.front(ctx)
				d.cfg.Say("%s: typed, but the page did not move on%s", submittedKind, d.finish())
				d.res.HandedOver = true
				submitted, waitSaid = nil, true
			}
		}

		switch st {
		case StateDone:
			d.cfg.Say("the login reached gcloud; the driver stops")
			return d.res
		case StateHumanWait:
			if d.cfg.Password != "" && u.Host == d.cfg.ExpectHost && u.EscapedPath() == PasswordPath {
				pw := d.cfg.Password
				d.cfg.Password = ""
				switch d.enterSecret(ctx, u, preceded, passwordKind, func(context.Context) (string, error) { return pw, nil }) {
				case secretSubmitted:
					submitted, submittedAt, submittedKind = u, time.Now(), passwordKind.name
				case secretHandedOver:
					waitSaid = true
				}
			}
			// With a code at hand, the phone prompt is left for the
			// authenticator app: "Try another way" on the prompt page, then
			// the app on the list of challenges. A failed switch is no
			// hand-over: the prompt still waits for the phone.
			if d.cfg.OTP != nil && d.res.PasswordTyped && !d.res.HandedOver && u.Host == d.cfg.ExpectHost {
				switch {
				case u.EscapedPath() == PromptPath && !switched[PromptPath]:
					switched[PromptPath] = true
					waitSaid = d.switchClick(ctx, "another way", AnotherWaySelector, AnotherWayText, u) || waitSaid
				case u.EscapedPath() == SelectionPath && !switched[SelectionPath]:
					switched[SelectionPath] = true
					waitSaid = d.switchClick(ctx, "authenticator app", AuthenticatorSelector, "", u) || waitSaid
				}
			}
			if d.cfg.OTP != nil && u.Host == d.cfg.ExpectHost && u.EscapedPath() == CodePath {
				otp := d.cfg.OTP
				d.cfg.OTP = nil
				switch d.enterSecret(ctx, u, d.res.PasswordTyped && !d.res.HandedOver, codeKind, otp) {
				case secretSubmitted:
					submitted, submittedAt, submittedKind = u, time.Now(), codeKind.name
				case secretHandedOver:
					waitSaid = true
				}
			}
			switch {
			case submitted != nil:
			case d.cfg.Headless && d.res.HandedOver:
				// The hand-over already said that the login stops; Run
				// returns at the end of this tick.
			case d.cfg.Headless && (u.EscapedPath() == PasswordPath || u.EscapedPath() == CodePath):
				kind := passwordKind.name
				if u.EscapedPath() == CodePath {
					kind = codeKind.name
				}
				d.cfg.Say("%s page%s", kind, d.finish())
				d.res.HandedOver = true
			case !waitSaid:
				d.front(ctx)
				if d.cfg.Headless {
					d.cfg.Say("waiting for you: sign-in challenge; Chrome runs headless, so only a challenge answered outside the browser, such as a prompt on your phone, can finish; otherwise press Ctrl-C and rerun with --headless=false")
				} else {
					d.cfg.Say("waiting for you in Chrome: sign-in challenge")
				}
				d.res.WaitedForHuman = true
				waitSaid = true
			}
		case StateChooser, StateConsent:
			switch {
			case d.res.HandedOver:
			case !clicked[st]:
				clicked[st] = true
				if d.click(ctx, st, u) {
					clickedDoc, clickedAt = u, time.Now()
					if st == StateChooser {
						afterAccount = true
					}
				}
			case clickedDoc != nil && time.Since(clickedAt) >= d.cfg.NoChangeAfter && d.cfg.Headless:
				switch {
				case time.Since(clickedAt) >= d.cfg.PendingTimeout:
					d.cfg.Say("no change within %s after the click%s", d.cfg.PendingTimeout, d.finish())
					d.res.HandedOver = true
				case !pressPending:
					d.cfg.Say("no change after the click; Chrome runs headless, so the tool waits up to %s after the click for the page to move on by itself", d.cfg.PendingTimeout)
					pressPending = true
				}
			case clickedDoc != nil && time.Since(clickedAt) >= d.cfg.NoChangeAfter:
				d.front(ctx)
				d.cfg.Say("no change after the click%s", d.finish())
				d.res.HandedOver = true
			case d.cfg.Headless && clickedDoc == nil && !stuckSaid && now.Sub(since) >= d.cfg.StuckAfter:
				// The tab came back to a page that was clicked once in this
				// run. It is not clicked again; with a window the human may
				// act there, and without one nobody can.
				d.cfg.Say("%s again after its click%s", st, d.finish())
				stuckSaid = true
				d.res.HandedOver = true
			}
		case StateOther:
			if !d.res.HandedOver && !stuckSaid && now.Sub(since) >= d.cfg.StuckAfter {
				d.front(ctx)
				d.cfg.Say("stopped at %s%s", hp, d.finish())
				stuckSaid = true
				d.res.HandedOver = true
			}
		}
		lastState = st
		if d.cfg.Headless && d.res.HandedOver {
			return d.res
		}
		_ = sleep(ctx, d.cfg.PollInterval)
	}
}

// tick is what one tick of Run saw, as far as afterTick needs it.
type tick struct {
	// state and u are the class and the address of the page; they are unset
	// when readFailed says that the tab could not be read.
	state      State
	u          *url.URL
	readFailed bool
	// onClickedDoc is true while the tab shows the document of the last
	// acknowledged click, which the tab has not left; the driver tells
	// documents apart by host and escaped path.
	onClickedDoc bool
	// handedOver is true once the tab was handed to the human.
	handedOver bool
}

// afterTick returns whether this run's acknowledged press on the account row
// still directly precedes the tab after the tick t, given prev, the value
// before it; the press itself sets the value. The chain holds only while
// every tick since the press shows one of these: the chooser document that
// was clicked, which the tab has not left; or a page classified as other
// whose address is not http or https, or has no host (the tab is between two
// documents), or has the sign-in host expectHost. Every other tick clears it
// for the rest of the run: a foreign host, any challenge page (the password
// page included, so that the chain counts for the first tick that sees it
// only), the consent page, the chooser again after the tab left it, gcloud's
// page, a tick that could not read the tab, and any tick after a hand-over.
func afterTick(prev bool, t tick, expectHost string) bool {
	switch {
	case !prev, t.readFailed, t.handedOver:
		return false
	case t.state == StateChooser:
		return t.onClickedDoc
	case t.state == StateOther:
		return t.u == nil || t.u.Scheme != "http" && t.u.Scheme != "https" || t.u.Host == "" || t.u.Host == expectHost
	}
	return false
}

// reached records that the tab is at StateDone.
func (d *Driver) reached() {
	d.res.Done = true
	if d.cfg.Reached != nil {
		d.cfg.Reached.Store(true)
	}
}

// Watch reads the tab id through the browser connection bctx every
// cfg.PollInterval until ctx ends, and reports whether the tab was lost by
// the driver's rule: the tab is not in a list of the browser's tabs that could
// be read, or maxFailedReads reads of it failed in a row. It needs no session
// with the tab, so it also watches a tab the program could not attach to. Once
// the tab is at StateDone, or cfg.Reached is set, it reports no loss: the human
// may close gcloud's page while gcloud finishes.
func Watch(ctx, bctx context.Context, id target.ID, cfg Config) bool {
	t := &Tab{bctx: bctx, id: id}
	interval := orDefault(cfg.PollInterval, DefaultPollInterval)
	done := func() bool { return cfg.Reached != nil && cfg.Reached.Load() }
	failures := 0
	for ctx.Err() == nil && !done() {
		u, err := t.URL(ctx)
		if err != nil {
			listed, lerr := t.Listed(ctx)
			if ctx.Err() != nil {
				return false
			}
			failures++
			if tabLost(failures, listed, lerr) {
				return !done()
			}
			_ = sleep(ctx, interval)
			continue
		}
		failures = 0
		if Classify(cfg.ExpectHost, cfg.RedirectHost, u) == StateDone {
			if cfg.Reached != nil {
				cfg.Reached.Store(true)
			}
			return false
		}
		_ = sleep(ctx, interval)
	}
	return false
}

// tabLost reports whether the tab counts as lost after failures failed reads
// in a row, given the outcome of listing the browser's tabs: listed says
// whether the tab was in the list, and listErr whether the list could be read
// at all.
func tabLost(failures int, listed bool, listErr error) bool {
	return (listErr == nil && !listed) || failures >= maxFailedReads
}

// final reads the tab URL once more after the run context ended, records the
// tab as reached when that read sees it at StateDone, and returns the address
// it read, or nil when the read failed.
func (d *Driver) final() *url.URL {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	u, err := d.tab.URL(ctx)
	if err != nil {
		return nil
	}
	if Classify(d.cfg.ExpectHost, d.cfg.RedirectHost, u) == StateDone {
		d.reached()
	}
	return u
}

// outlineJS describes the document in a fixed vocabulary, one line each: the
// path of the page; for a form its method, the path of its action and the
// flowName of its query; for an input, button, link, link-like or
// button-like element, or one with data-email, data-identifier or an id
// starting with "submit" or one that names a sign-in challenge
// (data-challengetype, data-challengeid, data-action), its tag, its id, name,
// type, role, jsname and those three data- values, the names of
// its data- attributes, whether it is rendered and whether it is disabled. A tag, path, flowName,
// attribute value or attribute name is given only when it is made of letters, digits and
// "/_-[]." and has no run of six or more digits; anything else stands as
// "<other>". For an element that announces messages (aria-live or
// role=alert) it adds a "message" line that says whether the element holds
// any text, such as an error Google shows on the password page, without the
// text itself. It reads no text of the page and no value of a field or of a
// data- attribute. It returns the document's address and ready state with
// the lines, so that the caller can check that the outline belongs to the
// page it expects.
const outlineJS = `(() => {
  const word = (s, max) => { s = String(s || ""); return s.length <= max && /^[A-Za-z0-9\/_\-\[\].]*$/.test(s) && !/\d{6,}/.test(s) ? s : "<other>"; };
  const path = a => { try { return word(new URL(a, location.href).pathname, 80); } catch (e) { return "<other>"; } };
  const flow = a => { try { return word(new URL(a, location.href).searchParams.get("flowName") || "", 40); } catch (e) { return "<other>"; } };
  const out = ["page " + path(location.href) + (flow(location.href) ? " flowName=" + flow(location.href) : "")];
  for (const f of document.querySelectorAll("form")) {
    const a = f.getAttribute("action") || location.href;
    out.push("form method=" + word(f.method, 10) + " action=" + path(a) + (flow(a) ? " flowName=" + flow(a) : ""));
  }
  const sel = "input,button,a,[role=button],[role=link],[data-email],[data-identifier],[id^=submit],[data-challengetype],[data-challengeid],[data-action]";
  for (const e of document.querySelectorAll(sel)) {
    const st = getComputedStyle(e);
    const shown = e.getClientRects().length > 0 && st.visibility !== "hidden" && st.display !== "none";
    const at = ["id", "name", "type", "role", "jsname", "data-challengetype", "data-challengeid", "data-action"].filter(k => e.hasAttribute(k)).map(k => k + "=" + word(e.getAttribute(k), 40)).join(" ");
    const data = [...e.attributes].map(x => x.name).filter(n => n.startsWith("data-")).map(n => word(n, 40)).join(",");
    const off = e.matches(":disabled") || e.getAttribute("aria-disabled") === "true";
    out.push("  " + word(e.tagName.toLowerCase(), 20) + (at ? " " + at : "") + (data ? " data:" + data : "") + (shown ? " shown" : " hidden") + (off ? " disabled" : ""));
  }
  for (const e of document.querySelectorAll("[aria-live],[role=alert]")) {
    const st = getComputedStyle(e);
    const shown = e.getClientRects().length > 0 && st.visibility !== "hidden" && st.display !== "none";
    const live = e.hasAttribute("aria-live") ? " aria-live=" + word(e.getAttribute("aria-live"), 20) : "";
    const role = e.hasAttribute("role") ? " role=" + word(e.getAttribute("role"), 20) : "";
    out.push("  message " + word(e.tagName.toLowerCase(), 20) + live + role + (shown ? " shown" : " hidden") + " text=" + ((e.innerText || "").trim() ? "yes" : "no"));
  }
  return {url: location.href, state: document.readyState, lines: out.join("\n")};
})()`

// outlineResult is what outlineJS returns.
type outlineResult struct {
	URL   string `json:"url"`
	State string `json:"state"`
	Lines string `json:"lines"`
}

// outline returns the outline of the tab's document and the document's
// loader, read in the driver's isolated world in one evaluation. ok is false
// unless that document is u's page (scheme, host and escaped path) and has
// finished loading, so that a navigation between the driver's checks cannot
// put another page's outline under u's name.
func (d *Driver) outline(ctx context.Context, u *url.URL) (text string, loader cdp.LoaderID, ok bool) {
	octx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	defer cancel()
	res, err := chromedp.Run(octx, func(ctx context.Context, t *chromedp.Target) (outlineResult, error) {
		id, err := d.ensureWorld(ctx, t)
		if err != nil {
			return outlineResult{}, err
		}
		loader = d.world.loader
		return chromedp.Evaluate[outlineResult](outlineJS, func(p *runtime.EvaluateParams) {
			p.ContextID = id
		})(ctx, t)
	})
	if err != nil {
		d.world = isolatedWorld{}
		return "", "", false
	}
	got, err := url.Parse(res.URL)
	if err != nil || res.State != "complete" || got.Scheme != d.cfg.ExpectScheme || !sameDoc(u, got) {
		return "", "", false
	}
	return res.Lines, loader, true
}

// switchClick clicks the element on the way to the authenticator code page
// and prints one line. A refusal or a failed press is reported and is no
// hand-over: the page still waits for the human, or for the phone. It
// reports whether the press was acknowledged, so that the page is not
// announced as one that waits for the human.
func (d *Driver) switchClick(ctx context.Context, kind, sel, text string, before *url.URL) bool {
	c := d.guardedClick(ctx, kind, sel, text, false, before)
	if c.refused != "" {
		d.cfg.Say("%s: not clicking: %s; waiting for the prompt on your phone", kind, c.refused)
	}
	return c.sent && c.perr == nil
}

// finish ends the line that hands the tab to the human: it says where to go
// on, which is the browser window, or, in a headless Chrome, that the login
// stops and how to run it with a window.
func (d *Driver) finish() string {
	if d.cfg.Headless {
		return "; Chrome runs headless, so this cannot be finished in the browser: rerun with --headless=false"
	}
	return "; finish in the browser"
}

// front brings the tab to the front; a failure is reported and otherwise
// ignored, because the human can still find the tab.
func (d *Driver) front(ctx context.Context) {
	if err := d.tab.BringToFront(ctx); err != nil && ctx.Err() == nil {
		d.cfg.Say("%s", err.Error())
	}
}

// click clicks the single visible element that the selector of st matches on
// the page before, which was classified as st, through guardedClick. A click
// refused at any step prints one line and hands the tab to the human, unless
// ctx ended. It records the outcome in the result and reports whether the
// press was acknowledged.
func (d *Driver) click(ctx context.Context, st State, before *url.URL) bool {
	kind, sel := "account row", d.accountSel
	if st == StateConsent {
		kind, sel = "allow button", AllowSelector
	}
	c := d.guardedClick(ctx, kind, sel, "", false, before)
	if !c.sent {
		if c.refused != "" {
			d.cfg.Say("%s: not clicking: %s%s", kind, c.refused, d.finish())
			d.res.HandedOver = true
		}
		return false
	}
	return d.pressed(st, c.perr, c.rerr)
}

// clickOutcome is what guardedClick did.
type clickOutcome struct {
	// refused says why the click was refused before the press was sent: no
	// mouse button event went out, although a refusal after the mouse move
	// comes after that mouse-moved event. It is empty when the press was
	// sent, and when ctx ended first.
	refused string
	// sent is true when the press was sent; perr and rerr are then the
	// outcomes of the press and of the release.
	sent       bool
	perr, rerr error
	// node is the element the press was aimed at.
	node *chromedp.Node
}

// guardedClick clicks the single visible element that sel matches on the page
// before. The steps run in a fixed order: bring the tab to the front, wait for
// the document to finish loading, resolve the selector and inspect every
// match, scroll into view, compute the click point, move the mouse there,
// wait, recompute the point and require that it did not move, hit-test the
// point (repeating these steps while the element is still moving, covered or
// not rendered, up to the settle timeout), and then re-check the tab and its
// URL, check the deadline, press, release.
// When text is not empty, only the matches whose trimmed text is exactly text
// count; the text is compared in the driver and never printed. With field
// set, the one visible match must also be a form field that is neither
// disabled nor read-only. A failed step refuses the click and sends nothing
// more; the click is not retried. Once the press was sent, it prints one line
// about the press and the release under the name kind.
func (d *Driver) guardedClick(ctx context.Context, kind, sel, text string, field bool, before *url.URL) clickOutcome {
	refuse := func(reason string) clickOutcome {
		if ctx.Err() != nil {
			return clickOutcome{}
		}
		return clickOutcome{refused: reason}
	}
	d.front(ctx)

	// Node ids taken before the document finished loading are unbound by the
	// browser when it does, also the id of an element that did not change, so
	// the element is looked up only afterwards. The wait has a limit of its
	// own, the settle timeout from its start, and sends nothing to the page
	// but the reads of its state.
	loading := time.Now().Add(d.cfg.SettleTimeout)
	for !d.loaded(ctx, before) {
		if time.Now().After(loading) || sleep(ctx, d.cfg.PollInterval) != nil {
			return refuse("the page did not finish loading")
		}
	}

	// Wait a bounded time for the page to render the element. This waits
	// for presence before the single click; it is not a retry of a click.
	var (
		nodes    []*chromedp.Node
		checks   []nodeCheck
		complete bool
		err      error
		idx      int
		visible  int
	)
	start := time.Now()
	settle, enable := start.Add(d.cfg.SettleTimeout), start.Add(d.cfg.EnableTimeout)
	for {
		// Every pass starts afresh, so that idx always indexes the checks
		// of this pass, also after a query that failed or came back
		// incomplete.
		idx, visible = -1, 0
		nodes, checks, complete, err = d.query(ctx, sel)
		if err == nil && complete && text != "" {
			nodes, checks = withText(nodes, checks, text)
		}
		if err == nil && complete {
			idx, visible = onlyVisible(checks)
		}
		ready := idx >= 0 && !checks[idx].Disabled && (!field || !checks[idx].ReadOnly)
		// A single visible element that is only disabled gets the longer
		// wait: it is the element, and it is about to become usable.
		limit := settle
		if idx >= 0 && checks[idx].Disabled && (!field || !checks[idx].ReadOnly) {
			limit = enable
		}
		if err != nil || ready || time.Now().After(limit) || sleep(ctx, d.cfg.PollInterval) != nil {
			break
		}
	}
	switch {
	case ctx.Err() != nil:
		return clickOutcome{}
	case err != nil:
		return refuse("the selector query failed" + diag.Describe(err))
	case !complete:
		return refuse("could not inspect every matched element")
	case idx < 0:
		return refuse(fmt.Sprintf("%d element(s) matched, %d visible; need exactly one visible", len(nodes), visible))
	case field && checks[idx].Disabled:
		return refuse("the field is disabled")
	case checks[idx].Disabled:
		return refuse("the element is disabled")
	case field && checks[idx].ReadOnly:
		return refuse("the field is read-only")
	}
	node := nodes[idx]

	if err := d.scrollIntoView(ctx, node); err != nil {
		return refuse("scrolling into view failed" + diag.Describe(err))
	}
	// Hovering can make a page move or replace the element, so the pointer
	// goes to the point first and the point is computed again afterwards.
	// An element that is still moving, as a field does while the page
	// animates it in, is measured again until it holds still, for up to
	// the settle timeout; until then only the pointer moves, and no button
	// is pressed.
	var x, y float64
	steady := time.Now().Add(d.cfg.SettleTimeout)
	// unsteady is why the last pass did not accept the point; it is the
	// refusal once the settle timeout is over.
	unsteady := "the element moved"
	for tries := 0; ; tries++ {
		if tries > 0 && time.Now().After(steady) {
			return refuse(unsteady)
		}
		x1, y1, inside, err := d.clickPoint(ctx, node)
		switch {
		case err != nil:
			return refuse("computing the click point failed" + diag.Describe(err))
		case !inside:
			return refuse("the click point is outside the element box")
		}
		mctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
		err = chromedp.Do(mctx, chromedp.MouseEvent(chromedp.MouseMoved, x1, y1))
		cancel()
		if err != nil {
			return refuse("moving the mouse failed" + diag.Describe(err))
		}
		if sleep(ctx, hoverWait) != nil {
			return clickOutcome{}
		}
		x, y, inside, err = d.clickPoint(ctx, node)
		switch {
		case err != nil:
			return refuse("recomputing the click point failed" + diag.Describe(err))
		case !drifted(x1, y1, x, y) && !inside:
			return refuse("the click point is outside the element box")
		case !drifted(x1, y1, x, y):
		default:
			// The top of the loop refuses once the settle timeout is over.
			unsteady = "the element moved"
			continue
		}
		// A click that lands on an overlay or an extension's element looks
		// the same as a click the page ignored, unless the target is checked
		// first. A page that slides a new view in over the old one covers
		// the element for a moment, so a covered or unrendered element is
		// measured again, like a moving one, until the settle timeout.
		hit, err := d.hitTest(ctx, node, x, y)
		switch {
		case err != nil:
			return refuse("the hit test failed" + diag.Describe(err))
		case hit.Disabled:
			return refuse("the element became disabled")
		case rendered(hit.Visibility, hit.Display) && (hit.Hit == "self" || hit.Hit == "descendant"):
		// Unlike the drift check above, these refusals are not left to the top
		// of the loop: the default branch sleeps before it goes round again.
		case time.Now().After(steady) && !rendered(hit.Visibility, hit.Display):
			return refuse("the element is not rendered")
		case time.Now().After(steady):
			return refuse("another element is at the click point")
		default:
			unsteady = "another element is at the click point"
			if !rendered(hit.Visibility, hit.Display) {
				unsteady = "the element is not rendered"
			}
			if sleep(ctx, d.cfg.PollInterval) != nil {
				return clickOutcome{}
			}
			continue
		}
		break
	}

	// The page may have moved on while the element was looked up. Only the
	// local deadline check runs between this check and the press.
	now, err := d.tab.URL(ctx)
	switch {
	case err != nil:
		return refuse("the tab cannot be re-checked" + diag.Describe(err))
	case !sameDoc(before, now):
		return refuse("the page changed before the click")
	}
	if ctx.Err() != nil {
		return clickOutcome{}
	}
	if tooLate(ctx) {
		return refuse("too close to the overall deadline")
	}

	pctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	perr := chromedp.Do(pctx, chromedp.MouseEvent(chromedp.MousePressed, x, y, chromedp.ButtonLeft, chromedp.ClickCount(1)))
	cancel()
	// The press may have reached the page even when its answer did not, so
	// the release is always sent once the press was, on a time limit of its
	// own that does not end with ctx: no button is left held.
	rctx, cancel := context.WithTimeout(d.tab.ctx, callTimeout)
	rerr := chromedp.Do(rctx, chromedp.MouseEvent(chromedp.MouseReleased, x, y, chromedp.ButtonLeft, chromedp.ClickCount(1)))
	cancel()
	switch {
	case interrupted(perr):
		d.cfg.Say("%s: press outcome unknown, interrupted during dispatch", kind)
	case perr != nil:
		d.cfg.Say("%s: dispatching the press failed%s%s", kind, diag.Describe(perr), d.finish())
	case rerr != nil:
		d.cfg.Say("%s: press sent, dispatching the release failed%s%s", kind, diag.Describe(rerr), d.finish())
	default:
		d.cfg.Say("%s: clicked", kind)
	}
	return clickOutcome{sent: true, perr: perr, rerr: rerr, node: node}
}

// secretOutcome is what one attempt of enterSecret did.
type secretOutcome int

const (
	// secretNotTyped: nothing was typed and the tab was not handed over, so
	// the driver waits for the human on the page as it does without a secret.
	secretNotTyped secretOutcome = iota
	// secretSubmitted: the secret was typed and Enter was sent.
	secretSubmitted
	// secretHandedOver: the tab was handed to the human during the attempt.
	secretHandedOver
)

// enterKey is the Enter key, down and up, as a US keyboard sends it; the text
// "\r" on the key down is what makes the page see a key press that submits.
var enterKey = [2]input.DispatchKeyEventParams{
	{Type: input.DispatchKeyEventTypeKeyDown, Key: "Enter", Code: "Enter", Text: "\r", UnmodifiedText: "\r", WindowsVirtualKeyCode: 13, NativeVirtualKeyCode: 13},
	{Type: input.DispatchKeyEventTypeKeyUp, Key: "Enter", Code: "Enter", WindowsVirtualKeyCode: 13, NativeVirtualKeyCode: 13},
}

// secretKind is what enterSecret types and where: the account password on
// the password page, or a one-time code on the authenticator code page.
type secretKind struct {
	// name starts every line, "password" or "code".
	name string
	// selector matches the field, inputType is its type.
	selector, inputType string
	// path is the escaped path of the page.
	path string
	// unpreceded is the reason not to type when the page does not follow
	// this run's own steps.
	unpreceded string
	// typed records in the result that the text was inserted.
	typed func(*Result)
}

var (
	passwordKind = secretKind{
		name: "password", selector: PasswordSelector, inputType: "password", path: PasswordPath,
		unpreceded: "this run's click on the account row did not directly precede the page",
		typed:      func(r *Result) { r.PasswordTyped = true },
	}
	codeKind = secretKind{
		name: "code", selector: CodeSelector, inputType: "tel", path: CodePath,
		unpreceded: "this run did not type the password before the page",
		typed:      func(r *Result) { r.CodeTyped = true },
	}
)

// enterSecret makes the run's one attempt to type a secret, the password or
// the one-time code as k says, on the page u of k, which this tick read from
// the browser: u has the sign-in host and exactly k.path. preceded says
// whether the page follows this run's own steps: for the password, that this
// run's click on the account row directly preceded the page, by the rule of
// afterTick; for the code, that this run typed the password. The caller uses
// up the secret whatever the outcome.
//
// The function secret gives the text to type. It is called only when the tab
// was not handed over before and preceded holds, so that a command that
// prints the one-time code runs only then. An error from it prints "<name>:
// not typed" with its text; a run that ended during the call prints nothing.
//
// Nothing is typed unless secret gave a text and the guarded click on the
// field succeeds, which requires a document that
// finished loading within the settle timeout, exactly one visible field of k
// that is neither disabled nor read-only and that passes the hit test, the tab
// still at u, and the press margin before the deadline. After the click the
// tab must still be at u; the field must have the focus, be neither disabled
// nor read-only, and be empty; the main frame that the browser reports must be
// the page of k on the sign-in origin (scheme, host and exact path) with the
// document in which the field was checked; and the margin must still be left.
// Then Input.insertText inserts the secret. Before the Enter key, the main
// frame is checked again in the same way; the field must still be the
// focused, enabled, writable field of k and hold as many UTF-16 code units as
// the secret, so that a partial or empty secret is never submitted; and the
// margin must still be left. Then one Enter key press goes to the tab.
//
// A condition that fails before the text was inserted prints "<name>: not
// typed" with the reason and leaves the human to it as on any challenge page.
// A failed press or release of the click, and any failure from the insertion
// on, hands the tab to the human. Once the text was inserted, every outcome
// prints its line, also after ctx has ended.
//
// No error message of the DevTools calls is ever printed: they come from the
// browser and could quote what was sent. Only the Go type of an error is.
func (d *Driver) enterSecret(ctx context.Context, u *url.URL, preceded bool, k secretKind, secret func(context.Context) (string, error)) secretOutcome {
	notTyped := func(reason string) secretOutcome {
		if ctx.Err() == nil {
			d.cfg.Say("%s: not typed: %s", k.name, reason)
		}
		return secretNotTyped
	}
	switch {
	case d.res.HandedOver:
		return notTyped("the tab was handed to you earlier in this run")
	case !preceded:
		return notTyped(k.unpreceded)
	}
	text, err := secret(ctx)
	switch {
	case ctx.Err() != nil:
		return secretNotTyped
	case err != nil:
		return notTyped(err.Error())
	}

	c := d.guardedClick(ctx, k.name+" field", k.selector, "", true, u)
	switch {
	case !c.sent && c.refused == "":
		return secretNotTyped
	case !c.sent:
		return notTyped(c.refused)
	case c.perr != nil || c.rerr != nil:
		// The click's own line said what failed. The page may have taken the
		// click, or the button may still be held, as after any other click.
		d.res.HandedOver = true
		return secretHandedOver
	}

	now, err := d.tab.URL(ctx)
	switch {
	case err != nil:
		return notTyped("the tab cannot be re-checked after the click" + diag.Describe(err))
	case !sameDoc(u, now):
		return notTyped("the page changed after the click")
	}
	f, err := inWorld[*fieldCheck](ctx, d, c.node, focusJS, k.inputType)
	switch {
	case err != nil:
		return notTyped("the field cannot be checked after the click" + diag.Describe(err))
	case f == nil || !f.Focused:
		return notTyped("the field does not have the focus after the click")
	case f.Disabled:
		return notTyped("the field is disabled after the click")
	case f.ReadOnly:
		return notTyped("the field is read-only after the click")
	case !f.Empty:
		return notTyped("the field is not empty")
	}
	// The document in which the field was checked, as ensureWorld read it.
	loader := d.world.loader
	same, err := d.signinFrame(ctx, loader, k.path)
	switch {
	case ctx.Err() != nil:
		return secretNotTyped
	case err != nil:
		return notTyped("the main frame cannot be read" + diag.Describe(err))
	case !same:
		return notTyped("the main frame is not the " + k.name + " page of the sign-in origin")
	}
	if tooLate(ctx) {
		return notTyped("too close to the overall deadline after the click")
	}

	n := 0
	for _, r := range text {
		n += utf16.RuneLen(r)
	}
	ictx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	err = dispatch(ictx, input.InsertText, input.InsertTextParams{Text: text})
	cancel()
	// From here on the text may be in the field, so every outcome hands the
	// tab over and prints its line, also once ctx has ended.
	stop := func(format string, args ...any) secretOutcome {
		d.res.HandedOver = true
		if ctx.Err() == nil {
			d.front(ctx)
		}
		d.cfg.Say(format, args...)
		return secretHandedOver
	}
	switch {
	case interrupted(err):
		return stop("%s: typing outcome unknown, interrupted during dispatch", k.name)
	case err != nil:
		return stop("%s: typing failed%s%s", k.name, diag.Describe(err), d.finish())
	}
	k.typed(&d.res)
	const (
		ended     = "%s: typed; the run ended before Enter was sent"
		frameGone = "%s: typed, but the main frame is no longer the %s page of the sign-in origin; no Enter sent%s"
	)

	same, err = d.signinFrame(ctx, loader, k.path)
	switch {
	case ctx.Err() != nil:
		return stop(ended, k.name)
	case err != nil:
		return stop("%s: typed, but the main frame cannot be read%s; no Enter sent%s", k.name, diag.Describe(err), d.finish())
	case !same:
		return stop(frameGone, k.name, k.name, d.finish())
	}
	// Only the length goes into the page, and only a boolean comes back. The
	// world the check ran in must still belong to the document read above: a
	// document that committed after the main-frame check is caught here even
	// when the field could still be resolved.
	took, err := inWorld[bool](ctx, d, c.node, tookJS, n, k.inputType)
	switch {
	case ctx.Err() != nil:
		return stop(ended, k.name)
	case err != nil:
		return stop("%s: typed, but the field cannot be checked%s; no Enter sent%s", k.name, diag.Describe(err), d.finish())
	case d.world.loader != loader:
		return stop(frameGone, k.name, k.name, d.finish())
	case !took:
		return stop("%s: the field did not take the typed text; no Enter sent%s", k.name, d.finish())
	}
	// The press is attempted only while the run lasts. This is the last check
	// of the run's end before it, and it comes before the deadline check, so
	// that a run that ended at its deadline says that it ended rather than
	// that too little time was left. When the run has ended by this check,
	// neither the press nor its release is sent. A run that ends after it can
	// still have the press written to the tab, and the release then follows.
	if ctx.Err() != nil {
		return stop(ended, k.name)
	}
	if tooLate(ctx) {
		return stop("%s: typed, but too close to the overall deadline to send Enter%s", k.name, d.finish())
	}

	kctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	kerr := dispatch(kctx, input.DispatchKeyEvent, enterKey[0])
	cancel()
	// The press was attempted, so it may have reached the page even when its
	// call failed or was cut short: as with the mouse button, the key is
	// released after every attempted press, whatever its outcome, on a time
	// limit of its own that does not end with ctx.
	uctx, cancel := context.WithTimeout(d.tab.ctx, callTimeout)
	uerr := dispatch(uctx, input.DispatchKeyEvent, enterKey[1])
	cancel()
	switch {
	case interrupted(kerr):
		return stop("%s: typed, Enter outcome unknown, interrupted during dispatch", k.name)
	case kerr != nil:
		return stop("%s: typed, sending Enter failed%s%s", k.name, diag.Describe(kerr), d.finish())
	case uerr != nil:
		return stop("%s: typed, Enter sent, releasing the key failed%s%s", k.name, diag.Describe(uerr), d.finish())
	}
	d.cfg.Say("%s: typed and submitted", k.name)
	return secretSubmitted
}

// errNoMainFrame reports an answer to Page.getFrameTree that holds no main
// frame.
var errNoMainFrame = errors.New("no main frame in the frame tree")

// signinFrame reads the tab's main frame with Page.getFrameTree and reports
// whether it is the page at path of the sign-in origin in the document that
// loader names: security origin ExpectScheme://ExpectHost, an address with
// that scheme and host and exactly path, and that loader. The browser
// can report the address and the loader of a navigation that has started but
// not committed yet, which then does not match: this check is meant to fail
// whenever the tab may not show the field that was checked. An answer without
// a main frame is an error, as a failed read is.
func (d *Driver) signinFrame(ctx context.Context, loader cdp.LoaderID, path string) (bool, error) {
	fctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	defer cancel()
	f, err := chromedp.Run(fctx, func(ctx context.Context, t *chromedp.Target) (*cdp.Frame, error) {
		tree, err := cdp.Call(ctx, t, page.GetFrameTree, cdp.Empty{})
		switch {
		case err != nil:
			return nil, err
		case tree.FrameTree == nil || tree.FrameTree.Frame == nil:
			return nil, errNoMainFrame
		}
		return tree.FrameTree.Frame, nil
	})
	if err != nil {
		return false, err
	}
	fu, err := url.Parse(f.URL)
	return err == nil && f.LoaderID == loader && f.SecurityOrigin == d.cfg.ExpectScheme+"://"+d.cfg.ExpectHost &&
		fu.Scheme == d.cfg.ExpectScheme && fu.Host == d.cfg.ExpectHost && fu.EscapedPath() == path, nil
}

// dispatch sends one command of the Input domain to the tab of ctx.
func dispatch[P any](ctx context.Context, cmd cdp.Command[P, cdp.Empty], params P) error {
	return chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, cmd, params)
		return err
	}))
}

// fieldCheck is what focusJS reports about the password field.
type fieldCheck struct {
	Focused  bool `json:"focused"`
	Disabled bool `json:"disabled"`
	ReadOnly bool `json:"readOnly"`
	Empty    bool `json:"empty"`
}

// focusJS runs in the isolated world with this bound to the password field.
// It reports whether the field is the focused element of its document or
// shadow root, still connected and still of type password; whether it is
// disabled, which :disabled also says of a field inside a disabled fieldset,
// or read-only; and whether its value is empty. The value itself never leaves
// the page.
const focusJS = `function(t) {
  const focused = this.isConnected && this.getRootNode().activeElement === this && this.type === t;
  return {focused, disabled: this.matches(':disabled') || this.getAttribute('aria-disabled') === 'true', readOnly: this.readOnly === true, empty: this.value.length === 0};
}`

// tookJS runs in the isolated world with this bound to the password field and
// n the length of the password in UTF-16 code units. It reports whether the
// field is still the focused password field, neither disabled nor read-only,
// and its value has exactly n code units. The value itself never leaves the
// page.
const tookJS = `function(n, t) {
  return this.isConnected && this.getRootNode().activeElement === this && this.type === t && !this.matches(':disabled') && this.getAttribute('aria-disabled') !== 'true' && !this.readOnly && this.value.length === n;
}`

// pressed records in the result a press on the page st whose dispatch ended
// with perr and whose release ended with rerr, and reports whether the press
// was acknowledged. A press that failed or has an unknown outcome, and an
// acknowledged press whose release failed, hand the tab to the human: the
// page may have taken the click, or the button may still be held, so no
// further click is safe in this run.
func (d *Driver) pressed(st State, perr, rerr error) bool {
	if perr == nil {
		if st == StateChooser {
			d.res.AccountClicked = true
		} else {
			d.res.AllowClicked = true
		}
	}
	if perr != nil || rerr != nil {
		d.res.HandedOver = true
	}
	return perr == nil
}

// nodeCheck is what the isolated world reports about one matched element:
// its bounding box size, its own computed visibility and display, and whether
// it is a disabled or a read-only form control.
type nodeCheck struct {
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	Visibility string  `json:"visibility"`
	Display    string  `json:"display"`
	Disabled   bool    `json:"disabled"`
	ReadOnly   bool    `json:"readOnly"`
	// Text is the element's trimmed text, which only withText reads.
	Text string `json:"text"`
}

// withText returns the elements of nodes, with their checks, whose text is
// exactly text.
func withText(nodes []*chromedp.Node, checks []nodeCheck, text string) ([]*chromedp.Node, []nodeCheck) {
	var n []*chromedp.Node
	var c []nodeCheck
	for i, check := range checks {
		if check.Text == text {
			n, c = append(n, nodes[i]), append(c, check)
		}
	}
	return n, c
}

// visible reports whether the element has a non-empty box and is rendered.
func (c nodeCheck) visible() bool {
	return c.W > 0 && c.H > 0 && rendered(c.Visibility, c.Display)
}

// rendered reports whether computed visibility and display values let an
// element be seen.
func rendered(visibility, display string) bool {
	return visibility != "hidden" && visibility != "collapse" && display != "none"
}

// onlyVisible returns the number of visible elements in checks and, when
// exactly one is visible, its index; otherwise the index is -1.
func onlyVisible(checks []nodeCheck) (idx, visible int) {
	idx = -1
	for i, c := range checks {
		if c.visible() {
			visible++
			idx = i
		}
	}
	if visible != 1 {
		idx = -1
	}
	return idx, visible
}

// drifted reports whether (x2, y2) lies more than maxDrift from (x1, y1).
func drifted(x1, y1, x2, y2 float64) bool {
	return math.Hypot(x2-x1, y2-y1) > maxDrift
}

// tooLate reports whether ctx has a deadline with less than pressMargin left
// before it.
func tooLate(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && !enoughTime(time.Now(), deadline)
}

// enoughTime reports whether at least pressMargin is left between now and
// deadline.
func enoughTime(now, deadline time.Time) bool {
	return deadline.Sub(now) >= pressMargin
}

// quadCenter returns the centre of a quad given as x, y pairs.
func quadCenter(q dom.Quad) (x, y float64, ok bool) {
	if len(q) < 8 || len(q)%2 != 0 {
		return 0, 0, false
	}
	for i := 0; i < len(q); i += 2 {
		x += q[i]
		y += q[i+1]
	}
	n := float64(len(q) / 2)
	return x / n, y / n, true
}

// inQuad reports whether (x, y) lies within the bounding rectangle of q.
func inQuad(q dom.Quad, x, y float64) bool {
	if len(q) < 8 {
		return false
	}
	minX, maxX, minY, maxY := q[0], q[0], q[1], q[1]
	for i := 0; i < len(q); i += 2 {
		minX, maxX = min(minX, q[i]), max(maxX, q[i])
		minY, maxY = min(minY, q[i+1]), max(maxY, q[i+1])
	}
	return x >= minX && x <= maxX && y >= minY && y <= maxY
}

// inspectJS runs in the isolated world with this bound to a matched element
// and reads its bounding box, its own computed visibility and display, and
// whether it is disabled, as a form control (which :disabled also says of a
// control inside a disabled fieldset) or by aria-disabled="true", or a
// read-only form control.
const inspectJS = `function() {
  const r = this.getBoundingClientRect();
  const cs = getComputedStyle(this);
  return {w: r.width, h: r.height, visibility: cs.visibility, display: cs.display, disabled: this.matches(':disabled') || this.getAttribute('aria-disabled') === 'true', readOnly: this.readOnly === true, text: (this.innerText || '').trim()};
}`

// query returns the elements that match sel and, for each, what inspectJS
// read in the isolated world. complete is false when an element could not be
// resolved into that world or inspected; checks then holds only the elements
// that were read.
func (d *Driver) query(ctx context.Context, sel string) (nodes []*chromedp.Node, checks []nodeCheck, complete bool, err error) {
	qctx, cancel := linked(ctx, d.tab.ctx, 3*time.Second)
	defer cancel()
	nodes, err = chromedp.Run(qctx, chromedp.QueryAfter(chromedp.CSSAll(sel), func(ctx context.Context, t *chromedp.Target, nodes []*chromedp.Node) ([]*chromedp.Node, error) {
		complete = true
		if len(nodes) == 0 {
			return nodes, nil
		}
		id, err := d.ensureWorld(ctx, t)
		if err != nil {
			d.world = isolatedWorld{}
			complete = false
			return nodes, nil
		}
		// Best effort: the handles live in the driver's own world only.
		defer func() {
			_, _ = cdp.Call(ctx, t, runtime.ReleaseObjectGroup, runtime.ReleaseObjectGroupParams{ObjectGroup: worldName})
		}()
		for _, node := range nodes {
			c, err := callOnNode[*nodeCheck](ctx, t, id, node, inspectJS)
			if err != nil || c == nil {
				// The world may belong to a document that is gone.
				d.world = isolatedWorld{}
				complete = false
				continue
			}
			checks = append(checks, *c)
		}
		return nodes, nil
	}, chromedp.AtLeast(0)))
	if err != nil {
		return nil, nil, false, err
	}
	return nodes, checks, complete, nil
}

// callOnNode resolves node into the isolated world id and calls fn on it.
func callOnNode[T any](ctx context.Context, t *chromedp.Target, id runtime.ExecutionContextID, node *chromedp.Node, fn string, args ...any) (T, error) {
	var zero T
	obj, err := cdp.Call(ctx, t, dom.ResolveNode, dom.ResolveNodeParams{NodeID: node.NodeID, ExecutionContextID: id, ObjectGroup: worldName})
	if err != nil {
		return zero, err
	}
	if obj.Object == nil || obj.Object.ObjectID == "" {
		return zero, errors.New("the element did not resolve")
	}
	return chromedp.CallFunctionOn[T](fn, func(p *runtime.CallFunctionOnParams) {
		p.ObjectID = obj.Object.ObjectID
	}, args...)(ctx, t)
}

// scrollIntoView scrolls the element into view if it is not.
func (d *Driver) scrollIntoView(ctx context.Context, node *chromedp.Node) error {
	sctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	defer cancel()
	return chromedp.Do(sctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, dom.ScrollIntoViewIfNeeded, dom.ScrollIntoViewIfNeededParams{NodeID: node.NodeID})
		return err
	}))
}

// clickPoint returns the centre of the element's first content quad and
// whether that point lies inside its border box. It does not scroll.
func (d *Driver) clickPoint(ctx context.Context, node *chromedp.Node) (x, y float64, inside bool, err error) {
	cctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	defer cancel()
	err = chromedp.Do(cctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		quads, err := cdp.Call(ctx, t, dom.GetContentQuads, dom.GetContentQuadsParams{NodeID: node.NodeID})
		if err != nil {
			return err
		}
		if len(quads.Quads) == 0 {
			return errors.New("no content quad")
		}
		var ok bool
		if x, y, ok = quadCenter(quads.Quads[0]); !ok {
			return errors.New("no content quad")
		}
		box, err := cdp.Call(ctx, t, dom.GetBoxModel, dom.GetBoxModelParams{NodeID: node.NodeID})
		if err != nil {
			return err
		}
		if box.Model == nil {
			return errors.New("no box model")
		}
		inside = inQuad(box.Model.Border, x, y)
		return nil
	}))
	return x, y, inside, err
}

// hitTestJS runs in the isolated world with this bound to the candidate
// element. It reports the element's own computed visibility and display, and
// whether the topmost element at (x, y) is the element, one of its
// descendants, or something else, such as an overlay. An element inside a
// shadow tree is tested against its own root, where the hit is not
// retargeted to the shadow host. It also reports whether the element is
// disabled, which the mouse move can have changed.
const hitTestJS = `function(x, y) {
  const cs = getComputedStyle(this);
  const root = this.getRootNode();
  const at = (root && typeof root.elementFromPoint === 'function' ? root : document).elementFromPoint(x, y);
  let hit = 'other';
  if (at === this) hit = 'self';
  else if (at && this.contains(at)) hit = 'descendant';
  return {visibility: cs.visibility, display: cs.display, hit, disabled: this.matches(':disabled') || this.getAttribute('aria-disabled') === 'true'};
}`

// hitResult is what hitTestJS reports.
type hitResult struct {
	Visibility string `json:"visibility"`
	Display    string `json:"display"`
	Hit        string `json:"hit"`
	Disabled   bool   `json:"disabled"`
}

// hitTest runs hitTestJS on the element at (x, y) in the isolated world. No
// script runs in the page's main world.
func (d *Driver) hitTest(ctx context.Context, node *chromedp.Node, x, y float64) (*hitResult, error) {
	res, err := inWorld[*hitResult](ctx, d, node, hitTestJS, x, y)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, errors.New("no hit test result")
	}
	return res, nil
}

// inWorld calls fn with args on node in the driver's isolated world of the
// tab's current document. No script runs in the page's main world.
func inWorld[T any](ctx context.Context, d *Driver, node *chromedp.Node, fn string, args ...any) (T, error) {
	wctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	defer cancel()
	res, err := chromedp.Run(wctx, func(ctx context.Context, t *chromedp.Target) (T, error) {
		id, err := d.ensureWorld(ctx, t)
		if err != nil {
			var zero T
			return zero, err
		}
		// Best effort: the handle lives in the driver's own world only.
		defer func() {
			_, _ = cdp.Call(ctx, t, runtime.ReleaseObjectGroup, runtime.ReleaseObjectGroupParams{ObjectGroup: worldName})
		}()
		return callOnNode[T](ctx, t, id, node, fn, args...)
	})
	if err != nil {
		d.world = isolatedWorld{}
	}
	return res, err
}

// isolatedWorld caches one isolated world per document of the top frame.
type isolatedWorld struct {
	frame  cdp.FrameID
	loader cdp.LoaderID
	id     runtime.ExecutionContextID
}

// ensureWorld returns the isolated world of the top frame's current
// document, creating it with Page.createIsolatedWorld when the document
// changed. The world shares the DOM with the page but not its JavaScript
// globals, and it does not depend on the Runtime domain.
func (d *Driver) ensureWorld(ctx context.Context, t *chromedp.Target) (runtime.ExecutionContextID, error) {
	tree, err := cdp.Call(ctx, t, page.GetFrameTree, cdp.Empty{})
	switch {
	case err != nil:
		return 0, err
	case tree.FrameTree == nil || tree.FrameTree.Frame == nil:
		return 0, errNoMainFrame
	}
	f := tree.FrameTree.Frame
	if d.world.id == 0 || d.world.frame != f.ID || d.world.loader != f.LoaderID {
		w, err := cdp.Call(ctx, t, page.CreateIsolatedWorld, page.CreateIsolatedWorldParams{FrameID: f.ID, WorldName: worldName})
		if err != nil {
			return 0, err
		}
		d.world = isolatedWorld{frame: f.ID, loader: f.LoaderID, id: w.ExecutionContextID}
	}
	return d.world.id, nil
}

// loaded reports whether the document of the page before has finished
// loading: document.readyState is "complete" and document.URL has the host
// and path of before, both read in one evaluation in the driver's isolated
// world of the tab's current document. The address is read together with the
// state because a tab that is still navigating to before answers for its
// previous document, which is already complete. No script runs in the page's
// main world. A read that fails, or that comes from another document, counts
// as not complete, and the next read looks the world up afresh.
func (d *Driver) loaded(ctx context.Context, before *url.URL) bool {
	lctx, cancel := linked(ctx, d.tab.ctx, callTimeout)
	defer cancel()
	doc, err := chromedp.Run(lctx, func(ctx context.Context, t *chromedp.Target) (docState, error) {
		id, err := d.ensureWorld(ctx, t)
		if err != nil {
			return docState{}, err
		}
		return chromedp.Evaluate[docState](docStateJS, func(p *runtime.EvaluateParams) {
			p.ContextID = id
		})(ctx, t)
	})
	var u *url.URL
	if err == nil {
		u, err = url.Parse(doc.URL)
	}
	if err != nil || !sameDoc(before, u) {
		d.world = isolatedWorld{}
		return false
	}
	return doc.State == "complete"
}

// docState is what docStateJS reads about the document.
type docState struct {
	State string `json:"state"`
	URL   string `json:"url"`
}

// docStateJS reads the document's readyState and its address.
const docStateJS = `({state: document.readyState, url: document.URL})`

// sleep waits for d or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
