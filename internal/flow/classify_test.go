package flow

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/chromedp/cdproto"
	"github.com/chromedp/cdproto/dom"
	gocmp "github.com/google/go-cmp/cmp"
)

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func TestClassify(t *testing.T) {
	const redirect = "localhost:8085"
	tests := map[string]struct {
		expect   string
		redirect string
		raw      string
		want     State
	}{
		"success: account chooser": {
			raw:  "https://accounts.google.com/v3/signin/accountchooser?client_id=x&state=CANARY",
			want: StateChooser,
		},
		"success: password challenge waits for the human": {
			raw:  "https://accounts.google.com/v3/signin/challenge/pwd?TL=CANARY",
			want: StateHumanWait,
		},
		"success: device prompt waits for the human": {
			raw:  "https://accounts.google.com/v3/signin/challenge/dp?TL=CANARY",
			want: StateHumanWait,
		},
		"success: consent": {
			raw:  "https://accounts.google.com/signin/oauth/v3/consent?authuser=0#frag",
			want: StateConsent,
		},
		"success: legacy consent of the lite sign-in is consent": {
			raw:  "https://accounts.google.com/signin/oauth/legacy/consent?authuser=0&part=CANARY&flowName=GeneralOAuthFlow",
			want: StateConsent,
		},
		"error: legacy approval endpoint after the Allow post is other": {
			raw:  "https://accounts.google.com/signin/oauth/legacy/approval",
			want: StateOther,
		},
		"success: redirect to the guarded listener is done": {
			raw:  "http://localhost:8085/?state=CANARY&code=CANARY",
			want: StateDone,
		},
		"success: gcloud success page is done": {
			raw:  "https://docs.cloud.google.com/sdk/auth_success",
			want: StateDone,
		},
		"success: fixture host is classified by path": {
			expect: "127.0.0.1:9412",
			raw:    "http://127.0.0.1:9412/signin/oauth/v3/consent?state=CANARY",
			want:   StateConsent,
		},
		"success: fixture redirect on another loopback port is done": {
			expect:   "127.0.0.1:9412",
			redirect: "127.0.0.1:9413",
			raw:      "http://127.0.0.1:9413/?code=CANARY",
			want:     StateDone,
		},
		"error: authorization endpoint before it redirects is other": {
			raw:  "https://accounts.google.com/o/oauth2/auth?client_id=x",
			want: StateOther,
		},
		"error: redirect to another port of localhost is not done": {
			raw:  "http://localhost:8086/?code=CANARY",
			want: StateOther,
		},
		"error: redirect to 127.0.0.1 is not the guarded host": {
			raw:  "http://127.0.0.1:8085/?code=CANARY",
			want: StateOther,
		},
		"error: percent-encoded letter in the consent path": {
			raw:  "https://accounts.google.com/signin/oauth/v3/con%73ent",
			want: StateOther,
		},
		"error: percent-encoded slash in the consent path": {
			raw:  "https://accounts.google.com/signin/oauth%2Fv3/consent",
			want: StateOther,
		},
		"error: percent-encoded letter in the chooser path": {
			raw:  "https://accounts.google.com/v3/signin/accountchoose%72",
			want: StateOther,
		},
		"error: consent path with a suffix": {
			raw:  "https://accounts.google.com/signin/oauth/v3/consentx",
			want: StateOther,
		},
		"error: consent path with a trailing slash": {
			raw:  "https://accounts.google.com/signin/oauth/v3/consent/",
			want: StateOther,
		},
		"error: challenge prefix without the slash": {
			raw:  "https://accounts.google.com/v3/signin/challenge",
			want: StateOther,
		},
		"error: consent path on a foreign host": {
			raw:  "https://accounts.google.com.evil.example/signin/oauth/v3/consent",
			want: StateOther,
		},
		"error: consent path on the success host": {
			raw:  "https://docs.cloud.google.com/signin/oauth/v3/consent",
			want: StateOther,
		},
		"error: consent path behind userinfo naming the host": {
			raw:  "https://accounts.google.com@evil.example/signin/oauth/v3/consent",
			want: StateOther,
		},
		"error: consent path with an explicit port": {
			raw:  "https://accounts.google.com:443/signin/oauth/v3/consent",
			want: StateOther,
		},
		"error: other scheme": {
			raw:  "ftp://accounts.google.com/signin/oauth/v3/consent",
			want: StateOther,
		},
		"error: about blank": {
			raw:  "about:blank",
			want: StateOther,
		},
		"error: empty URL": {
			raw:  "",
			want: StateOther,
		},
		"error: empty redirect host never matches a host": {
			redirect: "-",
			raw:      "http://localhost:8085/",
			want:     StateOther,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			expect, redir := tt.expect, tt.redirect
			if expect == "" {
				expect = GoogleHost
			}
			switch redir {
			case "":
				redir = redirect
			case "-":
				redir = ""
			}
			if got := Classify(expect, redir, mustParse(t, tt.raw)); got != tt.want {
				t.Errorf("Classify(%q, %q, %q) = %q, want %q", expect, redir, tt.raw, got, tt.want)
			}
		})
	}
	if got := Classify(GoogleHost, redirect, nil); got != StateOther {
		t.Errorf("Classify of a nil URL = %q, want %q", got, StateOther)
	}
}

func TestSameDoc(t *testing.T) {
	tests := map[string]struct {
		a, b string
		want bool
	}{
		"success: query and fragment do not count": {
			a:    "https://accounts.google.com/signin/oauth/v3/consent?a=1",
			b:    "https://accounts.google.com/signin/oauth/v3/consent?b=2#x",
			want: true,
		},
		"error: other path": {
			a: "https://accounts.google.com/v3/signin/accountchooser",
			b: "https://accounts.google.com/signin/oauth/v3/consent",
		},
		"error: same path, escaped differently": {
			a: "https://accounts.google.com/signin/oauth/v3/consent",
			b: "https://accounts.google.com/signin/oauth/v3/con%73ent",
		},
		"error: other port": {
			a: "http://127.0.0.1:9412/x",
			b: "http://127.0.0.1:9413/x",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := sameDoc(mustParse(t, tt.a), mustParse(t, tt.b)); got != tt.want {
				t.Errorf("sameDoc(%q, %q) = %t, want %t", tt.a, tt.b, got, tt.want)
			}
		})
	}
	if sameDoc(nil, mustParse(t, "https://x/")) {
		t.Error("sameDoc(nil, u) = true, want false")
	}
}

func TestAccountSelector(t *testing.T) {
	tests := map[string]struct {
		account string
		want    string
		wantErr error
	}{
		"success: plain address": {
			account: "someone@example.com",
			want:    `div[role="link"][data-identifier="someone@example.com"], form[method="post" i] button[name="chooser[select]"]:has([data-email="someone@example.com"])`,
		},
		"success: plus and dots": {
			account: "some.one+gcloud@corp.example.co.jp",
			want:    `div[role="link"][data-identifier="some.one+gcloud@corp.example.co.jp"], form[method="post" i] button[name="chooser[select]"]:has([data-email="some.one+gcloud@corp.example.co.jp"])`,
		},
		"success: apostrophe needs no escape inside double quotes": {
			account: "o'brien@example.com",
			want:    `div[role="link"][data-identifier="o'brien@example.com"], form[method="post" i] button[name="chooser[select]"]:has([data-email="o'brien@example.com"])`,
		},
		"error: empty": {
			account: "",
			wantErr: ErrAccount,
		},
		"error: double quote": {
			account: `a"]div[x="@example.com`,
			wantErr: ErrAccount,
		},
		"error: backslash": {
			account: `a\@example.com`,
			wantErr: ErrAccount,
		},
		"error: space": {
			account: "some one@example.com",
			wantErr: ErrAccount,
		},
		"error: tab": {
			account: "someone@example.com\t",
			wantErr: ErrAccount,
		},
		"error: control character": {
			account: "some\x01one@example.com",
			wantErr: ErrAccount,
		},
		"error: no at sign": {
			account: "someone.example.com",
			wantErr: ErrAccount,
		},
		"error: two at signs": {
			account: "a@b@example.com",
			wantErr: ErrAccount,
		},
		"error: no dot in the domain": {
			account: "someone@localhost",
			wantErr: ErrAccount,
		},
		"error: display name form": {
			account: "<someone@example.com>",
			wantErr: ErrAccount,
		},
		"error: invalid UTF-8": {
			account: "some\xffone@example.com",
			wantErr: ErrAccount,
		},
		"error: too long": {
			account: fmt.Sprintf("%0250d@example.com", 0),
			wantErr: ErrAccount,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := AccountSelector(tt.account)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("AccountSelector(%q) error = %v, want %v", tt.account, err, tt.wantErr)
			}
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("AccountSelector(%q) mismatch (-want +got):\n%s", tt.account, diff)
			}
		})
	}
}

func TestCSSString(t *testing.T) {
	tests := map[string]struct {
		in   string
		want string
	}{
		"success: plain text is unchanged":      {in: "someone@example.com", want: "someone@example.com"},
		"success: double quote is escaped":      {in: `a"b`, want: `a\"b`},
		"success: backslash is escaped":         {in: `a\b`, want: `a\\b`},
		"success: newline becomes a hex escape": {in: "a\nb", want: `a\a b`},
		"success: DEL becomes a hex escape":     {in: "a\x7fb", want: `a\7f b`},
		"success: NUL becomes the replacement character": {
			in:   "a\x00b",
			want: "a�b",
		},
		"success: non-ASCII is unchanged": {in: "ユーザー", want: "ユーザー"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := cssString(tt.in); got != tt.want {
				t.Errorf("cssString(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNodeCheckVisible(t *testing.T) {
	tests := map[string]struct {
		c    nodeCheck
		want bool
	}{
		"success: rendered box":         {c: nodeCheck{W: 492, H: 52, Visibility: "visible", Display: "block"}, want: true},
		"error: zero width":             {c: nodeCheck{W: 0, H: 52, Visibility: "visible", Display: "block"}},
		"error: zero height":            {c: nodeCheck{W: 492, H: 0, Visibility: "visible", Display: "block"}},
		"error: visibility hidden":      {c: nodeCheck{W: 10, H: 10, Visibility: "hidden", Display: "block"}},
		"error: visibility collapse":    {c: nodeCheck{W: 10, H: 10, Visibility: "collapse", Display: "block"}},
		"error: display none":           {c: nodeCheck{W: 10, H: 10, Visibility: "visible", Display: "none"}},
		"error: negative size from CSS": {c: nodeCheck{W: -1, H: 10, Visibility: "visible", Display: "block"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := tt.c.visible(); got != tt.want {
				t.Errorf("%+v.visible() = %t, want %t", tt.c, got, tt.want)
			}
		})
	}
}

func TestOnlyVisible(t *testing.T) {
	vis := nodeCheck{W: 1, H: 1, Visibility: "visible", Display: "block"}
	hid := nodeCheck{W: 1, H: 1, Visibility: "hidden", Display: "block"}
	tests := map[string]struct {
		checks      []nodeCheck
		wantIdx     int
		wantVisible int
	}{
		"success: one visible among hidden": {checks: []nodeCheck{hid, vis, hid}, wantIdx: 1, wantVisible: 1},
		"success: single visible":           {checks: []nodeCheck{vis}, wantIdx: 0, wantVisible: 1},
		"error: two visible":                {checks: []nodeCheck{vis, hid, vis}, wantIdx: -1, wantVisible: 2},
		"error: none visible":               {checks: []nodeCheck{hid, hid}, wantIdx: -1, wantVisible: 0},
		"error: no matches":                 {checks: nil, wantIdx: -1, wantVisible: 0},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			idx, visible := onlyVisible(tt.checks)
			if idx != tt.wantIdx || visible != tt.wantVisible {
				t.Errorf("onlyVisible() = (%d, %d), want (%d, %d)", idx, visible, tt.wantIdx, tt.wantVisible)
			}
		})
	}
}

func TestDrifted(t *testing.T) {
	tests := map[string]struct {
		x1, y1, x2, y2 float64
		want           bool
	}{
		"success: no movement":              {x1: 10, y1: 10, x2: 10, y2: 10},
		"success: exactly the limit":        {x1: 0, y1: 0, x2: 2, y2: 0},
		"success: diagonal under the limit": {x1: 0, y1: 0, x2: 1.4, y2: 1.4},
		"error: diagonal over the limit":    {x1: 0, y1: 0, x2: 1.5, y2: 1.5, want: true},
		"error: large jump":                 {x1: 100, y1: 100, x2: 100, y2: 160, want: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := drifted(tt.x1, tt.y1, tt.x2, tt.y2); got != tt.want {
				t.Errorf("drifted(%v, %v, %v, %v) = %t, want %t", tt.x1, tt.y1, tt.x2, tt.y2, got, tt.want)
			}
		})
	}
}

func TestEnoughTime(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	tests := map[string]struct {
		deadline time.Time
		want     bool
	}{
		"success: plenty of time":     {deadline: now.Add(time.Minute), want: true},
		"success: exactly the margin": {deadline: now.Add(pressMargin), want: true},
		"error: inside the margin":    {deadline: now.Add(pressMargin - time.Millisecond)},
		"error: deadline passed":      {deadline: now.Add(-time.Second)},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := enoughTime(now, tt.deadline); got != tt.want {
				t.Errorf("enoughTime(now, now%+v) with a margin of %s = %t, want %t", tt.deadline.Sub(now), pressMargin, got, tt.want)
			}
		})
	}
}

func TestQuadHelpers(t *testing.T) {
	box := dom.Quad{10, 20, 110, 20, 110, 70, 10, 70}
	tests := map[string]struct {
		q          dom.Quad
		wantX      float64
		wantY      float64
		wantOK     bool
		wantInside bool
	}{
		"success: rectangle centre": {q: box, wantX: 60, wantY: 45, wantOK: true, wantInside: true},
		"success: rotated quad": {
			q:     dom.Quad{50, 0, 100, 50, 50, 100, 0, 50},
			wantX: 50, wantY: 50, wantOK: true, wantInside: true,
		},
		"error: short quad": {q: dom.Quad{1, 2, 3}, wantOK: false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			x, y, ok := quadCenter(tt.q)
			if ok != tt.wantOK || (ok && (x != tt.wantX || y != tt.wantY)) {
				t.Fatalf("quadCenter(%v) = (%v, %v, %t), want (%v, %v, %t)", tt.q, x, y, ok, tt.wantX, tt.wantY, tt.wantOK)
			}
			if ok {
				if got := inQuad(tt.q, x, y); got != tt.wantInside {
					t.Errorf("inQuad(%v, %v, %v) = %t, want %t", tt.q, x, y, got, tt.wantInside)
				}
			}
		})
	}
	outside := map[string]struct {
		x, y float64
	}{
		"error: left of the box":  {x: 9.9, y: 45},
		"error: right of the box": {x: 110.1, y: 45},
		"error: above the box":    {x: 60, y: 19.9},
		"error: below the box":    {x: 60, y: 70.1},
	}
	for name, p := range outside {
		t.Run(name, func(t *testing.T) {
			if inQuad(box, p.x, p.y) {
				t.Errorf("inQuad(%v, %v, %v) = true, want false", box, p.x, p.y)
			}
		})
	}
	if inQuad(dom.Quad{1, 2}, 1, 2) {
		t.Error("inQuad of a short quad = true, want false")
	}
}

func TestInterrupted(t *testing.T) {
	tests := map[string]struct {
		err  error
		want bool
	}{
		"success: cancelled":         {err: context.Canceled, want: true},
		"success: deadline exceeded": {err: fmt.Errorf("press: %w", context.DeadlineExceeded), want: true},
		"error: other error":         {err: errors.New("boom")},
		"error: nil":                 {err: nil},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := interrupted(tt.err); got != tt.want {
				t.Errorf("interrupted(%v) = %t, want %t", tt.err, got, tt.want)
			}
		})
	}
}

func TestTabLost(t *testing.T) {
	listErr := errors.New("no answer")
	tests := map[string]struct {
		failures int
		listed   bool
		listErr  error
		want     bool
	}{
		"success: one failed read of a listed tab is retried": {
			failures: 1,
			listed:   true,
		},
		"success: two failed reads without a target list are retried": {
			failures: maxFailedReads - 1,
			listErr:  listErr,
		},
		"error: a tab missing from the target list is lost at once": {
			failures: 1,
			want:     true,
		},
		"error: the third failed read in a row without a target list loses the tab": {
			failures: maxFailedReads,
			listErr:  listErr,
			want:     true,
		},
		"error: the third failed read in a row loses even a listed tab": {
			failures: maxFailedReads,
			listed:   true,
			want:     true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := tabLost(tt.failures, tt.listed, tt.listErr); got != tt.want {
				t.Errorf("tabLost(%d, %t, %v) = %t, want %t", tt.failures, tt.listed, tt.listErr, got, tt.want)
			}
		})
	}
}

func TestRefused(t *testing.T) {
	tests := map[string]struct {
		err  error
		want bool
	}{
		"success: the browser's error answer": {
			err:  fmt.Errorf("call: %w", &cdproto.Error{Code: -32000, Message: "Failed to open a new tab"}),
			want: true,
		},
		"error: a cancelled wait is no answer": {err: context.Canceled},
		"error: a lost reply is no answer":     {err: fmt.Errorf("call: %w", context.DeadlineExceeded)},
		"error: a connection error is no answer": {
			err: errors.New("websocket: close sent"),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := refused(tt.err); got != tt.want {
				t.Errorf("refused(%v) = %t, want %t", tt.err, got, tt.want)
			}
		})
	}
}

func TestNewDriverRejectsBadAccount(t *testing.T) {
	if _, err := NewDriver(Config{Account: `x"@example.com`}, nil); !errors.Is(err, ErrAccount) {
		t.Errorf("NewDriver() error = %v, want ErrAccount", err)
	}
}

func TestPressed(t *testing.T) {
	failed := errors.New("no answer")
	tests := map[string]struct {
		st        State
		perr      error
		rerr      error
		wantAcked bool
		want      Result
	}{
		"success: an acknowledged press and release on the chooser": {
			st:        StateChooser,
			wantAcked: true,
			want:      Result{AccountClicked: true},
		},
		"success: an acknowledged press and release on the consent page": {
			st:        StateConsent,
			wantAcked: true,
			want:      Result{AllowClicked: true},
		},
		"error: a failed press hands the tab over": {
			st:   StateChooser,
			perr: failed,
			rerr: nil,
			want: Result{HandedOver: true},
		},
		"error: a press with an unknown outcome hands the tab over": {
			st:   StateConsent,
			perr: fmt.Errorf("call: %w", context.Canceled),
			want: Result{HandedOver: true},
		},
		"error: an acknowledged press whose release failed hands the tab over": {
			st:        StateChooser,
			rerr:      failed,
			wantAcked: true,
			want:      Result{AccountClicked: true, HandedOver: true},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			d, err := NewDriver(Config{Account: "someone@example.com"}, nil)
			if err != nil {
				t.Fatalf("NewDriver: %v", err)
			}
			if got := d.pressed(tt.st, tt.perr, tt.rerr); got != tt.wantAcked {
				t.Errorf("pressed() = %t, want %t", got, tt.wantAcked)
			}
			if diff := gocmp.Diff(tt.want, d.res); diff != "" {
				t.Errorf("Result mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
