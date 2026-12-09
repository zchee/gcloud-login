// Package flow drives the tab of a gcloud login: it reads the tab URL,
// classifies the page from its host and escaped path only, clicks the account
// row on the account chooser and "Allow" on the consent page, and leaves every
// other page, above all a 2-Step Verification page, to the human. The password
// page is left to the human too, unless the driver was given the password;
// then it types it there once, under the conditions that Driver.Run states.
// A driver that typed the password and was given a source of one-time codes
// also moves from the phone prompt to the authenticator app and types a code
// on its page once, under the same conditions.
package flow

import (
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// State is what the tab shows, as far as the driver is concerned.
type State string

// The states of the tab.
const (
	// StateChooser is Google's account chooser; the driver clicks the row of
	// the account.
	StateChooser State = "chooser"
	// StateHumanWait is a sign-in challenge such as a password or 2-Step
	// Verification page; the driver waits for the human. The exceptions are
	// the password page, where a driver given the password types it once,
	// and, after that, the pages on the way to an authenticator code and the
	// code page itself, where a driver given a source of codes acts once.
	StateHumanWait State = "human-wait"
	// StateConsent is the OAuth consent page; the driver clicks "Allow".
	StateConsent State = "consent"
	// StateDone means the tab has reached gcloud's loopback listener or
	// gcloud's success page; the driver stops acting.
	StateDone State = "done"
	// StateOther is every other page, including the authorization endpoint
	// before it redirects, pages between two documents and foreign hosts.
	StateOther State = "other"
)

// Paths and selectors of Google's sign-in pages, as observed in the live
// runs. They are compared with the escaped path, so that a percent-encoded
// letter or slash never makes a path look like one of them.
const (
	// GoogleHost is the host of the sign-in pages.
	GoogleHost      = "accounts.google.com"
	ChooserPath     = "/v3/signin/accountchooser"
	ChallengePrefix = "/v3/signin/challenge/"
	ConsentPath     = "/signin/oauth/v3/consent"
	// LegacyConsentPath is the consent page that Google serves after its
	// lite sign-in pages, to a headless Chrome: a form posted to
	// /signin/oauth/legacy/approval, whose "Allow" button carries the id
	// submit_approve_access itself.
	LegacyConsentPath = "/signin/oauth/legacy/consent"
	// PasswordPath is the challenge page that asks for the account password.
	PasswordPath = "/v3/signin/challenge/pwd"
	// SuccessHost and SuccessPath name the page gcloud's loopback handler
	// redirects the browser to after it received the authorization code.
	SuccessHost = "docs.cloud.google.com"
	SuccessPath = "/sdk/auth_success"
	// AllowSelector matches the "Allow" button and not "Cancel" by Google's
	// id submit_approve_access, in any UI language: on the regular consent
	// page the id is on a wrapper of the button, and "Cancel" has the wrapper
	// id submit_deny_access; a page without the wrapper can carry the id on
	// the button itself.
	AllowSelector = "#submit_approve_access button, button#submit_approve_access"
	// PasswordSelector matches the password field of the password page.
	PasswordSelector = `input[type="password"]`
	// CodePath is the challenge page that asks for a code of the
	// authenticator app, and CodeSelector matches its field.
	CodePath     = "/v3/signin/challenge/totp"
	CodeSelector = `input[name="totpPin"]`
	// PromptPath is the challenge page that waits for the phone prompt;
	// its button "Try another way" (AnotherWaySelector with the text
	// AnotherWayText, in an English UI) leads to SelectionPath, the list of
	// challenges, where AuthenticatorSelector matches the authenticator app
	// (challenge type 6).
	PromptPath            = "/v3/signin/challenge/dp"
	AnotherWaySelector    = "button"
	AnotherWayText        = "Try another way"
	SelectionPath         = "/v3/signin/challenge/selection"
	AuthenticatorSelector = `div[role="link"][data-action="selectchallenge"][data-challengetype="6"]`
)

// Classify returns the state of a tab at u. expectHost is the host:port of the
// sign-in pages (GoogleHost in production) and redirectHost the host:port of
// gcloud's loopback listener taken from the guarded authorization URL. A URL
// that is not http or https, or has no host, is StateOther: the tab is between
// two documents.
func Classify(expectHost, redirectHost string, u *url.URL) State {
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return StateOther
	}
	path := u.EscapedPath()
	switch {
	case u.Host == expectHost:
		switch {
		case path == ChooserPath:
			return StateChooser
		case strings.HasPrefix(path, ChallengePrefix):
			return StateHumanWait
		case path == ConsentPath, path == LegacyConsentPath:
			return StateConsent
		}
		return StateOther
	case redirectHost != "" && u.Host == redirectHost:
		return StateDone
	case u.Host == SuccessHost && path == SuccessPath:
		return StateDone
	}
	return StateOther
}

// sameDoc reports whether a and b have the same host:port and the same
// escaped path, which is how the driver decides that the tab still shows the
// page it classified.
func sameDoc(a, b *url.URL) bool {
	return a != nil && b != nil && a.Host == b.Host && a.EscapedPath() == b.EscapedPath()
}

// ErrAccount is returned for an account that is not a plain email address.
var ErrAccount = errors.New("the account is not a plain email address")

// ValidAccount accepts a plain email address, local@domain with a dot in the
// domain, and refuses '"', '\', whitespace, control characters and anything
// net/mail would read as a display name or a route.
func ValidAccount(account string) error {
	if account == "" || len(account) > 254 || !utf8.ValidString(account) {
		return ErrAccount
	}
	if strings.ContainsFunc(account, func(r rune) bool {
		return r == '"' || r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return ErrAccount
	}
	a, err := mail.ParseAddress(account)
	if err != nil || a.Name != "" || a.Address != account {
		return ErrAccount
	}
	local, domain, _ := strings.Cut(account, "@")
	if local == "" || strings.Contains(domain, "@") || !strings.Contains(domain, ".") ||
		strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return ErrAccount
	}
	return nil
}

// AccountSelector returns the selector of the account row on the chooser. It
// matches the row of either form of the page that Google serves: the link
// element whose data-identifier is the account, on the regular page, and the
// chooser[select] button of a form that is posted and holds an element whose
// data-email is the account, on the lite page that Google serves to a browser
// it gives a reduced sign-in, such as a headless Chrome; that button submits
// the chooser's form. A button of another name, such as one that removes the
// account from the list, does not match.
func AccountSelector(account string) (string, error) {
	if err := ValidAccount(account); err != nil {
		return "", err
	}
	a := cssString(account)
	return `div[role="link"][data-identifier="` + a + `"], form[method="post" i] button[name="chooser[select]"]:has([data-email="` + a + `"])`, nil
}

// cssString returns s escaped for use between double quotes in CSS, by the
// rule of CSSOM's "serialize a string": NUL becomes U+FFFD, other control
// characters a hexadecimal escape followed by a space, and '"' and '\' are
// preceded by a backslash.
func cssString(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == 0:
			b.WriteRune(utf8.RuneError)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\%x `, r)
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
