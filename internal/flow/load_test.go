package flow

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	gocmp "github.com/google/go-cmp/cmp"

	"github.com/zchee/gcloud-auth-automation/internal/chrometest"
	"github.com/zchee/gcloud-auth-automation/internal/diag"
)

// How the guarded page of a loadSite loads.
const (
	// loadAtOnce: nothing holds the load of the page.
	loadAtOnce = "at-once"
	// loadDelayed: a parser-blocking script follows the element. The server
	// holds it until the page reports its first pointer event on the element
	// or heldFor has passed, whichever comes first. The element is in the
	// document while the script is pending; DOMContentLoaded and load come
	// only after the script.
	loadDelayed = "delayed"
	// loadNever: an image follows the element, which the server answers only
	// once the test is over. DOMContentLoaded fires and load does not, so
	// document.readyState stays "interactive".
	loadNever = "never"
)

// heldFor is how long the server holds the script of a loadDelayed page when
// no pointer event on the element releases it. A driver that does not wait
// for the load reaches its mouse move a few hundred milliseconds after it
// first sees the page, well before that; the tests that use it give the
// driver a settle timeout far longer, so that its wait ends with the load.
const heldFor = 2 * time.Second

// loadOptions describes the pages of one scenario.
type loadOptions struct {
	// guarded is the path of the page whose click the scenario is about:
	// ChooserPath, ConsentPath or PasswordPath. The tab opens on it, or for
	// PasswordPath on the account chooser, whose account row leads to it.
	guarded string
	// load is how the guarded page loads.
	load string
	// replaceOnHover makes the guarded chooser replace its account row with a
	// copy on the row's first mouseover.
	replaceOnHover bool
	// holdDocument makes the server hold the response with the guarded page
	// until the test calls releaseDocument.
	holdDocument bool
}

// loadSite serves the pages of one scenario on the sign-in host. Only the
// guarded page reports its events; the chooser before a guarded password page
// is the plain one.
type loadSite struct {
	srv *httptest.Server
	opt loadOptions

	mu       sync.Mutex
	requests []string     // paths of the page requests, in order
	record   []string     // what the guarded page reported, in the order it saw it
	numbers  map[int]bool // the numbers of the reporter's reports that arrived
	submits  []bool       // per submit: whether the field held exactly pwCanary
	canaries int          // occurrences of pwCanary in every request received

	// pointed is closed on the first report of a pointer event on the
	// element.
	pointed     chan struct{}
	pointedOnce sync.Once
	// document is closed by releaseDocument; it lets a held guarded page go.
	document     chan struct{}
	documentOnce sync.Once
	// over is closed in the test's cleanup; it ends every held response.
	over     chan struct{}
	overOnce sync.Once
}

// newLoadSite starts the server.
func newLoadSite(t *testing.T, opt loadOptions) *loadSite {
	t.Helper()
	s := &loadSite{opt: opt, numbers: map[int]bool{}, pointed: make(chan struct{}), document: make(chan struct{}), over: make(chan struct{})}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(func() {
		// httptest waits for the handlers that still run, so the held
		// responses end first.
		s.overOnce.Do(func() { close(s.over) })
		s.srv.Close()
	})
	return s
}

func (s *loadSite) serve(w http.ResponseWriter, r *http.Request) {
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
	s.mu.Lock()
	s.canaries += seen
	s.mu.Unlock()

	path := r.URL.EscapedPath()
	switch path {
	case "/event":
		// The reports of reporter and of eventScript alike.
		ev := string(body)
		if strings.Contains(ev, pwCanary) {
			ev = "<report that carried the password>"
		}
		s.mu.Lock()
		if n, err := strconv.Atoi(r.URL.Query().Get("n")); err == nil {
			if s.numbers[n] {
				// A copy of a report that arrived already.
				s.mu.Unlock()
				return
			}
			s.numbers[n] = true
		}
		s.record = append(s.record, ev)
		s.mu.Unlock()
		if f := strings.Fields(ev); len(f) > 2 && f[0] == "pointer" && f[2] == "on" {
			s.pointedOnce.Do(func() { close(s.pointed) })
		}
		return
	case "/held.js":
		select {
		case <-s.pointed:
		case <-time.After(heldFor):
		case <-s.over:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = io.WriteString(w, "// released\n")
		return
	case "/never.png":
		select {
		case <-s.over:
		case <-r.Context().Done():
		}
		http.NotFound(w, r)
		return
	case "/poll-human":
		_, _ = io.WriteString(w, "wait")
		return
	case "/favicon.ico":
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	s.requests = append(s.requests, path)
	s.mu.Unlock()
	if s.opt.holdDocument && path == s.opt.guarded {
		select {
		case <-s.document:
		case <-s.over:
			return
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	switch path {
	case ChooserPath:
		if s.opt.guarded == PasswordPath {
			_, _ = io.WriteString(w, chooserPage(chooserNormal, PasswordPath+"?state="+itCanary, ""))
			return
		}
		sel, err := AccountSelector(itAccount)
		if err != nil {
			http.Error(w, "account", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, s.guard(chooserPage(chooserNormal, "/after-row?state="+itCanary, ""), sel))
	case ConsentPath:
		_, _ = io.WriteString(w, s.guard(consentPage("/after-allow?state="+itCanary), AllowSelector))
	case PasswordPath:
		_, _ = io.WriteString(w, s.guard(passwordPage(pwField, false, 1, "/after-human?state="+itCanary), PasswordSelector))
	case "/submit":
		form, err := url.ParseQuery(string(body))
		s.mu.Lock()
		s.submits = append(s.submits, err == nil && form.Get("Passwd") == pwCanary)
		s.mu.Unlock()
		http.Redirect(w, r, "/after-submit?state="+itCanary, http.StatusSeeOther)
	default:
		_, _ = io.WriteString(w, "<!doctype html><title>elsewhere</title>")
	}
}

// guard returns page with reporter in its head and, after the content of its
// body, what the scenario's load and replaceOnHover need. sel matches the
// element the driver clicks on the page.
func (s *loadSite) guard(page, sel string) string {
	page = strings.Replace(page, "</head>", reporter(sel)+"</head>", 1)
	tail := ""
	switch s.opt.load {
	case loadDelayed:
		tail = `<script src="/held.js"></script>`
	case loadNever:
		tail = `<img src="/never.png" width="1" height="1" alt="">`
	}
	if s.opt.replaceOnHover {
		tail += replaceOnHover(sel)
	}
	return strings.Replace(page, "</body>", tail+"</body>", 1)
}

// reporter reports to /event every pointer event of the page, as "pointer
// <type> on" when its target is the element that sel matches or inside it and
// "pointer <type> off" otherwise; every insertion as "input <inputType>" and
// every key press as "keydown <key>", never a value; each of these followed by
// "after load" when the page's load event had been dispatched before it and
// "before load" otherwise; DOMContentLoaded as "domcontentloaded"; and load as
// "load". The page's own listener of load is the first one and records the
// load before anything else runs in that event, and no other event can come in
// the middle of it, so the words at the end of a report state the order of the
// two events as the page saw it, whether or not the report of load arrived.
//
// Each report is a synchronous request inside the event's handler, so the page
// sends one report at a time and waits for its answer: the server receives
// them in the order in which the page saw the events. The browser answers
// Input.dispatchMouseEvent, Input.insertText and Input.dispatchKeyEvent only
// after the page's handlers ran, so an event that a call of the driver caused
// is recorded before that call returns. A request that fails is sent again, up
// to three times in all, under the report's number, and the server keeps the
// first copy of each number, so that a lost request neither drops a report
// nor doubles one; checkReports fails the test for a number that never
// arrived.
func reporter(sel string) string {
	return `<script>(() => {
  const sel = ` + strconv.Quote(sel) + `;
  let loaded = false, number = 0;
  const report = s => {
    const n = ++number;
    for (let i = 0; i < 3; i++) {
      try {
        const x = new XMLHttpRequest();
        x.open('POST', '/event?n=' + n, false);
        x.send(s);
        if (x.status === 200) return;
      } catch (e) {}
    }
  };
  const when = () => loaded ? ' after load' : ' before load';
  addEventListener('load', () => { loaded = true; report('load'); });
  for (const type of ['pointerover', 'pointermove', 'pointerdown', 'mouseover', 'mousemove', 'mousedown', 'click']) {
    addEventListener(type, e => report('pointer ' + type + (e.target instanceof Element && e.target.closest(sel) ? ' on' : ' off') + when()), true);
  }
  addEventListener('input', e => report('input ' + e.inputType + when()), true);
  addEventListener('keydown', e => report('keydown ' + e.key + when()), true);
  document.addEventListener('DOMContentLoaded', () => report('domcontentloaded'));
})();</script>`
}

// replaceOnHover replaces the element that sel matches with a copy of it
// inside the handler of the element's first mouseover. The browser answers the
// mouse move that caused it only after the handler ran, so the element the
// driver looked up is gone before the driver's next command. The copy leads to
// /after-copy.
func replaceOnHover(sel string) string {
	return `<script>(() => {
  const el = document.querySelector(` + strconv.Quote(sel) + `);
  el.addEventListener('mouseover', () => {
    const copy = el.cloneNode(true);
    copy.setAttribute('onclick', ` + strconv.Quote("location.href="+strconv.Quote("/after-copy?state="+itCanary)) + `);
    el.replaceWith(copy);
  }, {once: true});
})();</script>`
}

// releaseDocument lets the held guarded page go.
func (s *loadSite) releaseDocument() { s.documentOnce.Do(func() { close(s.document) }) }

func (s *loadSite) log() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// reports returns what the guarded page reported, in order.
func (s *loadSite) reports() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.record)
}

// checkReports fails the test for a report of the reporter whose number never
// arrived, below the highest number that did.
func (s *loadSite) checkReports(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	top := 0
	for n := range s.numbers {
		top = max(top, n)
	}
	for n := 1; n < top; n++ {
		if !s.numbers[n] {
			t.Errorf("report %d of the page never arrived, though report %d did: the record is incomplete", n, top)
		}
	}
}

// received returns the submits of the password form and how often the
// password arrived at all.
func (s *loadSite) received() (submits []bool, canaries int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.submits), s.canaries
}

// runLoad opens a tab on the first page of the scenario opt in the test
// Chrome of bctx and runs the driver on it, with the settle timeout settle,
// while scenario runs. scenario must end the run with stop, which cancels the
// driver's context and returns how long the driver took to return. runLoad
// returns the site, what the driver printed and its result.
func runLoad(t *testing.T, bctx context.Context, opt loadOptions, settle time.Duration, scenario func(s *loadSite, out *lockedBuffer, stop func() time.Duration)) (*loadSite, string, Result) {
	t.Helper()
	s := newLoadSite(t, opt)
	first := ChooserPath
	if opt.guarded == ConsentPath {
		first = ConsentPath
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	id, answered, err := CreateTab(ctx, bctx, s.srv.URL+first+"?state="+itCanary)
	if err != nil || !answered {
		t.Fatalf("CreateTab: answered %t, error %v", answered, err)
	}
	defer func() { _ = closeTab(bctx, id) }()
	tab, err := AttachTab(ctx, bctx, id)
	if err != nil {
		t.Fatalf("AttachTab: %v", err)
	}
	defer tab.Detach()

	out := &lockedBuffer{}
	cfg := Config{
		ExpectHost:    hostOf(t, s.srv.URL),
		ExpectScheme:  "http",
		Account:       itAccount,
		Say:           diag.NewPrinter(out).Say,
		PollInterval:  100 * time.Millisecond,
		StuckAfter:    time.Minute,
		NoChangeAfter: time.Minute,
		SettleTimeout: settle,
	}
	if opt.guarded == PasswordPath {
		cfg.Password = pwCanary
	}
	d, err := NewDriver(cfg, tab)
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
	stop := func() time.Duration {
		at := time.Now()
		dcancel()
		select {
		case res = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the driver did not return within 10s after its context was cancelled")
		}
		stopped = true
		return time.Since(at)
	}
	// Logged also when the scenario fails the test.
	defer func() {
		t.Logf("driver output:\n%s", strings.ReplaceAll(out.String(), pwCanary, "<password>"))
		t.Logf("what the guarded page reported: %q", s.reports())
	}()
	scenario(s, out, stop)
	if !stopped {
		t.Fatal("the scenario did not end the run")
	}
	output := out.String()
	checkPasswordOutput(t, output)
	s.checkReports(t)
	return s, output, res
}

// waitEnd waits until out holds every one of the lines want, or a line that
// starts with kind and is not one of them, which ends the scenario early so
// that the checks after it say what went wrong. It reports whether every
// line of want came and no other line of kind did.
func waitEnd(t *testing.T, out *lockedBuffer, kind string, want ...string) bool {
	t.Helper()
	var other bool
	waitFor(t, 30*time.Second, fmt.Sprintf("the lines %q, or another line that starts with %q", want, kind), func() bool {
		lines := linesWith(out.String(), "")
		for _, line := range lines {
			if strings.HasPrefix(line, kind) && !slices.Contains(want, line) {
				other = true
				return true
			}
		}
		for _, line := range want {
			if !slices.Contains(lines, line) {
				return false
			}
		}
		return true
	})
	return !other
}

// checkLoadedFirst fails the test unless the page saw load before every
// pointer, input and key event it reported, as it recorded with each of them,
// and the report of load came before every pointer report.
func checkLoadedFirst(t *testing.T, record []string) {
	t.Helper()
	for i, r := range record {
		if strings.HasSuffix(r, " before load") {
			t.Errorf("the page reported %q at %d: the event reached it before it finished loading; record: %q", r, i, record)
			return
		}
	}
	if load, first := slices.Index(record, "load"), slices.IndexFunc(record, isPointer); load > first && first >= 0 {
		t.Errorf("the page reported load at %d, after the pointer event %q at %d; record: %q", load, record[first], first, record)
	}
}

// checkNothingSent fails the test unless the page reported nothing other than
// DOMContentLoaded: no pointer event, no key, no input and no load.
func checkNothingSent(t *testing.T, record []string) {
	t.Helper()
	for _, r := range record {
		if r != "domcontentloaded" {
			t.Errorf("the page reported %q; want no report other than domcontentloaded; record: %q", r, record)
		}
	}
}

func isPointer(r string) bool { return strings.HasPrefix(r, "pointer ") }

// countOf returns how often the record holds r.
func countOf(record []string, r string) int {
	n := 0
	for _, x := range record {
		if x == r {
			n++
		}
	}
	return n
}

// linesWith returns the lines of output that start with the prefix and text.
func linesWith(output, text string) []string {
	var lines []string
	for line := range strings.Lines(output) {
		if strings.HasPrefix(line, diag.Prefix+text) {
			lines = append(lines, strings.TrimSuffix(strings.TrimPrefix(line, diag.Prefix), "\n"))
		}
	}
	return lines
}

// TestDriverWaitsForLoad runs the driver on pages whose element is in the
// document while a script after it, and with it DOMContentLoaded and load, is
// still pending. The order in the page's record is fixed by construction, not
// by timing: the page cannot fire load before the server answers the script,
// and the server answers it on the first pointer event on the element or
// after heldFor. A driver that sends a pointer event before the load
// therefore has it recorded before load, whenever it comes. A driver that
// waits for the load sends none before it, so the script is answered after
// heldFor, the page loads, and only then does the driver look up and click
// the element.
func TestDriverWaitsForLoad(t *testing.T) {
	c := chrometest.Start(t, 0)
	bctx := connect(t, c)
	tests := map[string]struct {
		guarded string
		// kind starts every line about the click on the guarded page, lines
		// are those lines, and next is the request that the click leads to.
		kind, next   string
		lines        []string
		want         Result
		wantRequests []string
		wantSubmits  []bool
		wantCanaries int
	}{
		"success: the account row is clicked once, after the chooser finished loading": {
			guarded:      ChooserPath,
			kind:         "account row",
			lines:        []string{"account row: clicked"},
			next:         "/after-row",
			want:         Result{AccountClicked: true},
			wantRequests: []string{ChooserPath, "/after-row"},
		},
		"success: Allow is clicked once, after the consent page finished loading": {
			guarded:      ConsentPath,
			kind:         "allow button",
			lines:        []string{"allow button: clicked"},
			next:         "/after-allow",
			want:         Result{AllowClicked: true},
			wantRequests: []string{ConsentPath, "/after-allow"},
		},
		"success: the password is typed and submitted once, after the password page finished loading": {
			guarded:      PasswordPath,
			kind:         "password",
			lines:        []string{"password field: clicked", "password: typed and submitted", "password: typed; the page moved on"},
			next:         "/after-submit",
			want:         Result{AccountClicked: true, PasswordTyped: true},
			wantRequests: []string{ChooserPath, PasswordPath, "/submit", "/after-submit"},
			wantSubmits:  []bool{true},
			wantCanaries: 1,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, output, res := runLoad(t, bctx, loadOptions{guarded: tt.guarded, load: loadDelayed}, 30*time.Second, func(s *loadSite, out *lockedBuffer, stop func() time.Duration) {
				if waitEnd(t, out, tt.kind, tt.lines...) {
					waitFor(t, 30*time.Second, "the request the click leads to", func() bool { return slices.Contains(s.log(), tt.next) })
				}
				stop()
			})
			if diff := gocmp.Diff(tt.want, res); diff != "" {
				t.Errorf("Result mismatch (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff(tt.wantRequests, s.log()); diff != "" {
				t.Errorf("page requests, in order, mismatch (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff(tt.lines, linesWith(output, tt.kind)); diff != "" {
				t.Errorf("lines about the click mismatch (-want +got):\n%s", diff)
			}
			record := s.reports()
			checkLoadedFirst(t, record)
			for _, r := range []string{"pointer mousedown on after load", "pointer click on after load"} {
				if n := countOf(record, r); n != 1 {
					t.Errorf("the page reported %q %d time(s), want once: the element is clicked once", r, n)
				}
			}
			if tt.guarded == PasswordPath {
				if n := countOf(record, "input insertText after load"); n != 1 {
					t.Errorf("the page reported %d insertion(s) after load, want 1", n)
				}
				if n := countOf(record, "keydown Enter after load"); n != 1 {
					t.Errorf("the page reported %d press(es) of Enter after load, want 1", n)
				}
			}
			submits, canaries := s.received()
			if diff := gocmp.Diff(tt.wantSubmits, submits); diff != "" {
				t.Errorf("submits of the password form, each true when it carried exactly the password (-want +got):\n%s", diff)
			}
			if canaries != tt.wantCanaries {
				t.Errorf("the password arrived at the pages %d time(s), want %d", canaries, tt.wantCanaries)
			}
		})
	}
}

// TestDriverWaitsForHeldDocument opens the tab on a page whose response the
// server holds back, so that the tab shows the page's address while its
// document is still the one before it, the new tab's empty page, which has
// finished loading. The order is fixed by construction, not by timing: the
// driver begins its wait on the tick that prints the page line, and the server
// answers only after the test has seen that line, so the first reads of the
// wait are answered by the previous document. A wait that took that
// document's state for the page's would look up and click the element while
// the released page's script is still held, which puts a pointer event before
// load in the page's record, as in TestDriverWaitsForLoad.
func TestDriverWaitsForHeldDocument(t *testing.T) {
	c := chrometest.Start(t, 0)
	bctx := connect(t, c)
	tests := map[string]struct {
		guarded string
		// release lets the page go one second into the wait; without it the
		// page never arrives while the test runs.
		release bool
		settle  time.Duration
		// page is the line after which the driver waits for the load, kind
		// starts every line about the click, lines are those lines, and next
		// is the request that the click leads to.
		page, kind, next string
		lines            []string
		want             Result
		wantRequests     []string
	}{
		"success: the account row is clicked once, after the chooser that arrived late finished loading": {
			guarded:      ChooserPath,
			release:      true,
			settle:       30 * time.Second,
			page:         "page: chooser (",
			kind:         "account row",
			next:         "/after-row",
			lines:        []string{"account row: clicked"},
			want:         Result{AccountClicked: true},
			wantRequests: []string{ChooserPath, "/after-row"},
		},
		"success: Allow is clicked once, after the consent page that arrived late finished loading": {
			guarded:      ConsentPath,
			release:      true,
			settle:       30 * time.Second,
			page:         "page: consent (",
			kind:         "allow button",
			next:         "/after-allow",
			lines:        []string{"allow button: clicked"},
			want:         Result{AllowClicked: true},
			wantRequests: []string{ConsentPath, "/after-allow"},
		},
		"error: the consent page never arrives: Allow is not clicked, and the tab is handed over": {
			guarded: ConsentPath,
			// Ten reads of the previous document pass before the limit.
			settle:       time.Second,
			page:         "page: consent (",
			kind:         "allow button",
			lines:        []string{"allow button: not clicking: the page did not finish loading; finish in the browser"},
			want:         Result{HandedOver: true},
			wantRequests: []string{ConsentPath},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			opt := loadOptions{guarded: tt.guarded, load: loadDelayed, holdDocument: true}
			s, output, res := runLoad(t, bctx, opt, tt.settle, func(s *loadSite, out *lockedBuffer, stop func() time.Duration) {
				waitLine(t, out, 30*time.Second, tt.page)
				if tt.release {
					// Ten reads of the previous document pass inside the
					// wait before the page arrives.
					time.Sleep(time.Second)
					s.releaseDocument()
				}
				if waitEnd(t, out, tt.kind, tt.lines...) && tt.next != "" {
					waitFor(t, 30*time.Second, "the request the click leads to", func() bool { return slices.Contains(s.log(), tt.next) })
				}
				stop()
			})
			if diff := gocmp.Diff(tt.want, res); diff != "" {
				t.Errorf("Result mismatch (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff(tt.wantRequests, s.log()); diff != "" {
				t.Errorf("page requests, in order, mismatch (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff(tt.lines, linesWith(output, tt.kind)); diff != "" {
				t.Errorf("lines about the click mismatch (-want +got):\n%s", diff)
			}
			record := s.reports()
			if !tt.release {
				checkNothingSent(t, record)
				return
			}
			checkLoadedFirst(t, record)
			for _, r := range []string{"pointer mousedown on after load", "pointer click on after load"} {
				if n := countOf(record, r); n != 1 {
					t.Errorf("the page reported %q %d time(s), want once: the element is clicked once", r, n)
				}
			}
		})
	}
}

// TestDriverRefusesUnloadedPage runs the driver on pages that never finish
// loading: an image after the element is not answered while the test runs.
// The click is refused at the end of the wait, before any pointer event.
func TestDriverRefusesUnloadedPage(t *testing.T) {
	c := chrometest.Start(t, 0)
	bctx := connect(t, c)
	tests := map[string]struct {
		guarded string
		// kind starts every line about the click on the guarded page.
		kind         string
		wantLines    []string
		want         Result
		wantRequests []string
	}{
		"error: the chooser does not finish loading: the account row is not clicked, and the tab is handed over": {
			guarded:      ChooserPath,
			kind:         "account row",
			wantLines:    []string{"account row: not clicking: the page did not finish loading; finish in the browser"},
			want:         Result{HandedOver: true},
			wantRequests: []string{ChooserPath},
		},
		"error: the consent page does not finish loading: Allow is not clicked, and the tab is handed over": {
			guarded:      ConsentPath,
			kind:         "allow button",
			wantLines:    []string{"allow button: not clicking: the page did not finish loading; finish in the browser"},
			want:         Result{HandedOver: true},
			wantRequests: []string{ConsentPath},
		},
		"error: the password page does not finish loading: nothing is typed, and the driver waits for the human without a hand-over": {
			guarded:      PasswordPath,
			kind:         "password",
			wantLines:    []string{"account row: clicked", "password: not typed: the page did not finish loading", "waiting for you in Chrome: sign-in challenge"},
			want:         Result{AccountClicked: true, WaitedForHuman: true},
			wantRequests: []string{ChooserPath, PasswordPath},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// Ten reads of the document pass before the limit.
			s, output, res := runLoad(t, bctx, loadOptions{guarded: tt.guarded, load: loadNever}, time.Second, func(_ *loadSite, out *lockedBuffer, stop func() time.Duration) {
				waitEnd(t, out, tt.kind, tt.wantLines...)
				stop()
			})
			if diff := gocmp.Diff(tt.want, res); diff != "" {
				t.Errorf("Result mismatch (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff(tt.wantRequests, s.log()); diff != "" {
				t.Errorf("page requests, in order, mismatch (-want +got):\n%s", diff)
			}
			for _, want := range tt.wantLines {
				if n := strings.Count(output, diag.Prefix+want+"\n"); n != 1 {
					t.Errorf("output holds the line %q %d time(s), want once", diag.Prefix+want, n)
				}
			}
			checkNothingSent(t, s.reports())
			if submits, canaries := s.received(); len(submits) != 0 || canaries != 0 {
				t.Errorf("the pages got %d submit(s) and the password %d time(s), want none", len(submits), canaries)
			}
		})
	}
}

// TestDriverLoadWaitEndsWithRun ends the run while the driver waits for a
// page that never finishes loading, with a limit far beyond the scenario:
// nothing is printed about the click.
func TestDriverLoadWaitEndsWithRun(t *testing.T) {
	c := chrometest.Start(t, 0)
	bctx := connect(t, c)
	tests := map[string]struct {
		guarded string
		// page is the line after which the driver waits for the load, and
		// kind starts every line about the click on the guarded page.
		page, kind   string
		want         Result
		wantRequests []string
	}{
		"success: the run ends while the chooser loads: no line about the account row": {
			guarded:      ChooserPath,
			page:         "page: chooser (",
			kind:         "account row",
			wantRequests: []string{ChooserPath},
		},
		"success: the run ends while the consent page loads: no line about Allow": {
			guarded:      ConsentPath,
			page:         "page: consent (",
			kind:         "allow button",
			wantRequests: []string{ConsentPath},
		},
		"success: the run ends while the password page loads: no line about the password": {
			guarded: PasswordPath,
			page:    "page: human-wait (",
			kind:    "password",
			// The challenge page's own waiting line follows an attempt that
			// typed nothing, also in a run that ended during it; it is not
			// about the click.
			want:         Result{AccountClicked: true, WaitedForHuman: true},
			wantRequests: []string{ChooserPath, PasswordPath},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, output, res := runLoad(t, bctx, loadOptions{guarded: tt.guarded, load: loadNever}, 30*time.Second, func(_ *loadSite, out *lockedBuffer, stop func() time.Duration) {
				waitLine(t, out, 30*time.Second, tt.page)
				// Ten reads of the document pass inside the wait, whose limit
				// is 30s away.
				time.Sleep(time.Second)
				if took := stop(); took > 3*time.Second {
					t.Errorf("the driver took %s to return after its context was cancelled, want under 3s", took)
				}
			})
			if diff := gocmp.Diff(tt.want, res); diff != "" {
				t.Errorf("Result mismatch (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff(tt.wantRequests, s.log()); diff != "" {
				t.Errorf("page requests, in order, mismatch (-want +got):\n%s", diff)
			}
			if lines := linesWith(output, tt.kind); len(lines) != 0 {
				t.Errorf("output holds lines about the click %q; want none", lines)
			}
			checkNothingSent(t, s.reports())
		})
	}
}

// TestDriverRefusesRowReplacedAfterLoad runs the driver on a chooser that
// replaces its account row on the row's first mouseover, after the page has
// loaded. The wait does not apply to it: the click is refused as before, once,
// and nothing is clicked.
func TestDriverRefusesRowReplacedAfterLoad(t *testing.T) {
	c := chrometest.Start(t, 0)
	bctx := connect(t, c)
	tests := map[string]struct {
		opt loadOptions
	}{
		"error: a row replaced on hover is refused once and never clicked": {
			opt: loadOptions{guarded: ChooserPath, load: loadAtOnce, replaceOnHover: true},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, output, res := runLoad(t, bctx, tt.opt, 5*time.Second, func(_ *loadSite, out *lockedBuffer, stop func() time.Duration) {
				waitLine(t, out, 30*time.Second, "account row: not clicking: ")
				// Ten more ticks pass on the chooser, where a second attempt
				// would show.
				time.Sleep(time.Second)
				stop()
			})
			if diff := gocmp.Diff(Result{HandedOver: true}, res); diff != "" {
				t.Errorf("Result mismatch (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff([]string{ChooserPath}, s.log()); diff != "" {
				t.Errorf("page requests, in order, mismatch (-want +got):\n%s", diff)
			}
			lines := linesWith(output, "account row")
			switch {
			case len(lines) != 1:
				t.Errorf("output holds %d lines about the account row %q, want exactly one refusal", len(lines), lines)
			case !strings.HasPrefix(lines[0], "account row: not clicking: ") || !strings.HasSuffix(lines[0], "; finish in the browser"):
				t.Errorf("the line about the account row is %q, want a refusal that hands the tab over", lines[0])
			case strings.Contains(lines[0], "the page did not finish loading"):
				t.Errorf("the line about the account row is %q, want a refusal other than the wait for the load", lines[0])
			}
			record := s.reports()
			checkLoadedFirst(t, record)
			for _, r := range record {
				if strings.HasPrefix(r, "pointer pointerdown ") || strings.HasPrefix(r, "pointer mousedown ") || strings.HasPrefix(r, "pointer click ") {
					t.Errorf("the page reported %q; want no press and no click", r)
				}
			}
		})
	}
}
