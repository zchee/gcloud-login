// Package authurl accepts only the OAuth authorization URLs that
// `gcloud auth login` and `gcloud auth application-default login` open, and
// reduces any URL to a form that is safe to print.
//
// The program clicks "Allow" on Google's consent page. The guard checks the
// URL that the tab is opened with: that it asks for one of gcloud's two OAuth
// clients, with no scope beyond the ones gcloud itself asks for with that
// client, and names gcloud's loopback listener as the place the authorization
// code goes back to. It does not check the pages that follow in the tab; what the
// driver does on them is decided by its own page classification.
package authurl

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// The parts of a gcloud authorization URL that the guard requires.
const (
	// Host is the only host an authorization URL may have.
	Host = "accounts.google.com"
	// AuthPath is the only path an authorization URL may have.
	AuthPath = "/o/oauth2/auth"
	// ClientID is the OAuth client of the Google Cloud CLI, which
	// `gcloud auth login` asks for.
	ClientID = "32555940559.apps.googleusercontent.com"
	// ADCClientID is the OAuth client that
	// `gcloud auth application-default login` asks for, so that the
	// application default credentials are not the CLI's own.
	ADCClientID = "764086051850-6qr4p6gpi6hn506pt8ejuq83di341hur.apps.googleusercontent.com"
	// MinRedirectPort and MaxRedirectPort bound the port of gcloud's
	// loopback listener, which gcloud picks from this range.
	MinRedirectPort = 8085
	MaxRedirectPort = 8185
	// RedirectHost is the only host the redirect_uri may name.
	RedirectHost = "localhost"
	// CloudPlatformScope is the scope every gcloud login asks for.
	CloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"
)

// allowedParams are the query parameters gcloud puts into the authorization
// URL. Any other parameter, such as prompt, login_hint or
// include_granted_scopes, changes what the consent page asks for or whom it
// asks, so it is refused.
var allowedParams = map[string]bool{
	"response_type":         true,
	"client_id":             true,
	"redirect_uri":          true,
	"scope":                 true,
	"state":                 true,
	"access_type":           true,
	"code_challenge":        true,
	"code_challenge_method": true,
}

// clientScopes maps each client the guard accepts to the scopes gcloud asks
// for with it. A scope outside the set of the URL's client, such as Google
// Drive's, would be granted by the "Allow" click without the user having read
// it.
var clientScopes = map[string]map[string]bool{
	// The scopes of `gcloud auth login`, with and without --update-adc.
	ClientID: {
		"openid": true,
		"https://www.googleapis.com/auth/userinfo.email": true,
		CloudPlatformScope: true,
		"https://www.googleapis.com/auth/appengine.admin":  true,
		"https://www.googleapis.com/auth/sqlservice.login": true,
		"https://www.googleapis.com/auth/compute":          true,
		"https://www.googleapis.com/auth/accounts.reauth":  true,
	},
	// The default scopes of `gcloud auth application-default login`, which
	// --scopes can narrow down to cloud-platform, as gcloud itself does for a
	// login that impersonates a service account.
	ADCClientID: {
		"openid": true,
		"https://www.googleapis.com/auth/userinfo.email": true,
		CloudPlatformScope: true,
		"https://www.googleapis.com/auth/sqlservice.login": true,
	},
}

// Reasons for which Parse refuses a URL. Their texts hold no part of the URL.
var (
	ErrMalformed        = errors.New("the URL does not parse")
	ErrScheme           = errors.New("the scheme is not https")
	ErrUserinfo         = errors.New("the URL carries user information")
	ErrHost             = errors.New("the host is not accounts.google.com")
	ErrPath             = errors.New("the path is not the authorization endpoint")
	ErrFragment         = errors.New("the URL has a fragment")
	ErrClientID         = errors.New("client_id is neither the one of the Google Cloud CLI nor the one of its application default credentials")
	ErrResponseType     = errors.New("response_type is not code")
	ErrRedirectMissing  = errors.New("redirect_uri is missing or repeated")
	ErrRedirectScheme   = errors.New("redirect_uri is not http")
	ErrRedirectUserinfo = errors.New("redirect_uri carries user information")
	ErrRedirectHost     = errors.New("redirect_uri does not name localhost")
	ErrRedirectPort     = errors.New("redirect_uri port is outside 8085-8185")
	ErrRedirectPath     = errors.New("redirect_uri path is not the root")
	ErrRedirectQuery    = errors.New("redirect_uri has a query or a fragment")
	ErrParam            = errors.New("the URL carries a parameter gcloud does not send, or one parameter twice")
	ErrScope            = errors.New("scope is missing, repeated, lacks cloud-platform or asks for a scope gcloud does not use with that client_id")
	ErrAccessType       = errors.New("access_type is not offline")
	ErrChallengeMethod  = errors.New("code_challenge_method is not S256")
)

// URL is an authorization URL that passed Parse.
type URL struct {
	u            *url.URL
	redirectHost string
	clientID     string
}

// Parse returns raw as a URL when it is a gcloud authorization URL:
// scheme https, host exactly accounts.google.com, no user information, path
// /o/oauth2/auth, no fragment, no query parameter other than those gcloud
// sends and none of them twice, exactly one each of client_id equal to
// ClientID or ADCClientID, response_type equal to code, redirect_uri equal to
// http://localhost:<port>/ with the port in 8085-8185, and scope: a
// space-separated subset of the scopes gcloud asks for with that client that
// holds CloudPlatformScope. access_type, when present, must be offline and
// code_challenge_method S256. Otherwise it returns one of the Err values of
// this package, possibly wrapped with the Go type of a parser error, and never
// with the text of raw.
func Parse(raw string) (*URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// The parser's message quotes raw, so only its type is kept.
		return nil, fmt.Errorf("%w (%T)", ErrMalformed, err)
	}
	switch {
	case u.Scheme != "https":
		return nil, ErrScheme
	case u.Opaque != "":
		return nil, ErrMalformed
	case u.User != nil:
		return nil, ErrUserinfo
	case u.Host != Host:
		return nil, ErrHost
	case u.EscapedPath() != AuthPath:
		return nil, ErrPath
	case u.Fragment != "" || u.RawFragment != "":
		return nil, ErrFragment
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("%w (%T)", ErrMalformed, err)
	}
	for key := range q {
		if !allowedParams[key] {
			return nil, ErrParam
		}
	}
	clientIDs := q["client_id"]
	if len(clientIDs) != 1 || clientScopes[clientIDs[0]] == nil {
		return nil, ErrClientID
	}
	clientID := clientIDs[0]
	if !single(q, "response_type", "code") {
		return nil, ErrResponseType
	}
	redirects := q["redirect_uri"]
	if len(redirects) != 1 {
		return nil, ErrRedirectMissing
	}
	host, err := parseRedirect(redirects[0])
	if err != nil {
		return nil, err
	}
	if scopes := q["scope"]; len(scopes) != 1 || !validScope(clientScopes[clientID], scopes[0]) {
		return nil, ErrScope
	}
	if v, ok := q["access_type"]; ok && !single(q, "access_type", "offline") {
		if len(v) > 1 {
			return nil, ErrParam
		}
		return nil, ErrAccessType
	}
	if v, ok := q["code_challenge_method"]; ok && !single(q, "code_challenge_method", "S256") {
		if len(v) > 1 {
			return nil, ErrParam
		}
		return nil, ErrChallengeMethod
	}
	for _, key := range []string{"state", "code_challenge"} {
		if len(q[key]) > 1 {
			return nil, ErrParam
		}
	}
	return &URL{u: u, redirectHost: host, clientID: clientID}, nil
}

// validScope reports whether scope is a list of scopes in allowed separated by
// single spaces that holds CloudPlatformScope.
func validScope(allowed map[string]bool, scope string) bool {
	cloud := false
	for s := range strings.SplitSeq(scope, " ") {
		if !allowed[s] {
			return false
		}
		cloud = cloud || s == CloudPlatformScope
	}
	return cloud
}

// single reports whether q holds key exactly once, with the value want.
func single(q url.Values, key, want string) bool {
	v := q[key]
	return len(v) == 1 && v[0] == want
}

// parseRedirect checks a redirect_uri value and returns its host:port.
func parseRedirect(raw string) (string, error) {
	r, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w (%T)", ErrMalformed, err)
	}
	switch {
	case r.Scheme != "http" || r.Opaque != "":
		return "", ErrRedirectScheme
	case r.User != nil:
		return "", ErrRedirectUserinfo
	case r.Hostname() != RedirectHost:
		return "", ErrRedirectHost
	}
	port, err := strconv.Atoi(r.Port())
	// The port must be written the way a browser writes it back, so that the
	// host:port of the redirected tab compares equal to it.
	if err != nil || port < MinRedirectPort || port > MaxRedirectPort || strconv.Itoa(port) != r.Port() ||
		r.Host != net.JoinHostPort(RedirectHost, r.Port()) {
		return "", ErrRedirectPort
	}
	if r.EscapedPath() != "/" {
		return "", ErrRedirectPath
	}
	if r.RawQuery != "" || r.ForceQuery || r.Fragment != "" || r.RawFragment != "" {
		return "", ErrRedirectQuery
	}
	return r.Host, nil
}

// String returns the full URL. It is for Chrome and for the operating
// system's URL opener only; it must never be printed.
func (a *URL) String() string {
	return a.u.String()
}

// RedirectHost returns the host:port of the redirect_uri, such as
// "localhost:8085". A tab that reaches it has handed the authorization code to
// gcloud.
func (a *URL) RedirectHost() string {
	return a.redirectHost
}

// ClientID returns the client_id of the URL: ClientID or ADCClientID.
func (a *URL) ClientID() string {
	return a.clientID
}

// Redacted returns Redact of the URL.
func (a *URL) Redacted() string {
	return Redact(a.u)
}

// WithLoginHint returns a copy of the URL with login_hint=account appended to
// its query. Parse refuses a URL that carries login_hint already, so the
// result holds exactly one, and it is added only by the program itself, after
// the guard, with an account that was checked as a plain email address. Every
// other parameter keeps its position and its encoding as gcloud wrote it.
func (a *URL) WithLoginHint(account string) *URL {
	u := *a.u
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += "login_hint=" + url.QueryEscape(account)
	return &URL{u: &u, redirectHost: a.redirectHost, clientID: a.clientID}
}

// Redact returns the part of u that may be printed: the host and the escaped
// path, with '@' escaped as well, so that no query, fragment or user
// information appears. For a loopback host, where the path can be chosen by
// whoever runs the listener, it returns the host only. A URL without a host,
// such as about:blank, gives its scheme followed by ':'.
func Redact(u *url.URL) string {
	switch {
	case u == nil:
		return "<no-url>"
	case u.Host == "" && u.Scheme == "":
		return "<empty-url>"
	case u.Host == "":
		return u.Scheme + ":"
	case IsLoopback(u.Hostname()):
		return u.Host
	}
	return u.Host + strings.ReplaceAll(u.EscapedPath(), "@", "%40")
}

// IsLoopback reports whether host, without a port, is localhost or a
// loopback IP address.
func IsLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
