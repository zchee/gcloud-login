package authurl

import (
	"cmp"
	"errors"
	"net/url"
	"strings"
	"testing"

	gocmp "github.com/google/go-cmp/cmp"
)

const canary = "CANARY7f3a"

// realisticQuery is the query of an authorization URL as gcloud builds it,
// with canaries in place of the state and the PKCE challenge.
const realisticQuery = "response_type=code" +
	"&client_id=32555940559.apps.googleusercontent.com" +
	"&redirect_uri=http%3A%2F%2Flocalhost%3A8085%2F" +
	"&scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fappengine.admin+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fsqlservice.login+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcompute+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Faccounts.reauth" +
	"&state=" + canary + "state" +
	"&access_type=offline" +
	"&code_challenge=" + canary + "challenge" +
	"&code_challenge_method=S256"

const realistic = "https://accounts.google.com/o/oauth2/auth?" + realisticQuery

// realisticADC is an authorization URL as `gcloud auth application-default
// login` builds it, with its default scopes and canaries in place of the
// state and the PKCE challenge. Only client_id and scope differ from
// realistic.
const realisticADC = "https://accounts.google.com/o/oauth2/auth?response_type=code" +
	"&client_id=764086051850-6qr4p6gpi6hn506pt8ejuq83di341hur.apps.googleusercontent.com" +
	"&redirect_uri=http%3A%2F%2Flocalhost%3A8086%2F" +
	"&scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fsqlservice.login" +
	"&state=" + canary + "state" +
	"&access_type=offline" +
	"&code_challenge=" + canary + "challenge" +
	"&code_challenge_method=S256"

// adcWithScope returns realisticADC with its scope replaced by scopes.
func adcWithScope(scopes ...string) string {
	before, rest, _ := strings.Cut(realisticADC, "&scope=")
	_, after, _ := strings.Cut(rest, "&")
	return before + "&scope=" + scopeParam(scopes...) + "&" + after
}

// scopeParam returns scopes joined by single spaces and query-encoded.
func scopeParam(scopes ...string) string {
	return url.QueryEscape(strings.Join(scopes, " "))
}

// withParam returns the realistic URL with the value of key replaced by the
// already-encoded value v, or with key removed when v is "-".
func withParam(t *testing.T, key, v string) string {
	t.Helper()
	var parts []string
	found := false
	for part := range strings.SplitSeq(realisticQuery, "&") {
		k, _, _ := strings.Cut(part, "=")
		if k == key {
			found = true
			if v == "-" {
				continue
			}
			part = k + "=" + v
		}
		parts = append(parts, part)
	}
	if !found {
		t.Fatalf("withParam: key %q is not in the realistic query", key)
	}
	return "https://accounts.google.com/o/oauth2/auth?" + strings.Join(parts, "&")
}

func TestParse(t *testing.T) {
	redirect := func(raw string) string { return url.QueryEscape(raw) }
	tests := map[string]struct {
		raw          string
		wantErr      error
		wantRedirect string
		// wantClient is the client_id the URL reports; empty means ClientID.
		wantClient string
	}{
		"success: realistic gcloud URL": {
			raw:          realistic,
			wantRedirect: "localhost:8085",
		},
		"success: realistic application-default URL": {
			raw:          realisticADC,
			wantRedirect: "localhost:8086",
			wantClient:   ADCClientID,
		},
		"success: application-default URL narrowed to cloud-platform by --scopes": {
			raw:          adcWithScope("openid", CloudPlatformScope),
			wantRedirect: "localhost:8086",
			wantClient:   ADCClientID,
		},
		"error: application-default URL with compute, which gcloud asks for only with its own client": {
			raw:     adcWithScope("openid", CloudPlatformScope, "https://www.googleapis.com/auth/compute"),
			wantErr: ErrScope,
		},
		"error: application-default URL with appengine.admin": {
			raw:     adcWithScope(CloudPlatformScope, "https://www.googleapis.com/auth/appengine.admin"),
			wantErr: ErrScope,
		},
		"error: application-default URL with accounts.reauth": {
			raw:     adcWithScope(CloudPlatformScope, "https://www.googleapis.com/auth/accounts.reauth"),
			wantErr: ErrScope,
		},
		"error: application-default URL with the Google Drive scope": {
			raw:     adcWithScope(CloudPlatformScope, "https://www.googleapis.com/auth/drive"),
			wantErr: ErrScope,
		},
		"error: application-default URL without cloud-platform": {
			raw:     adcWithScope("openid", "https://www.googleapis.com/auth/userinfo.email"),
			wantErr: ErrScope,
		},
		"error: both client_ids": {
			raw:     realistic + "&client_id=" + ADCClientID,
			wantErr: ErrClientID,
		},
		"success: lowest redirect port": {
			raw:          withParam(t, "redirect_uri", redirect("http://localhost:8085/")),
			wantRedirect: "localhost:8085",
		},
		"success: highest redirect port": {
			raw:          withParam(t, "redirect_uri", redirect("http://localhost:8185/")),
			wantRedirect: "localhost:8185",
		},
		"success: the scopes of gcloud auth login without --update-adc": {
			raw:          withParam(t, "scope", scopeParam("openid", "https://www.googleapis.com/auth/userinfo.email", CloudPlatformScope, "https://www.googleapis.com/auth/appengine.admin", "https://www.googleapis.com/auth/sqlservice.login", "https://www.googleapis.com/auth/compute", "https://www.googleapis.com/auth/accounts.reauth")),
			wantRedirect: "localhost:8085",
		},
		"success: cloud-platform alone": {
			raw:          withParam(t, "scope", scopeParam(CloudPlatformScope)),
			wantRedirect: "localhost:8085",
		},
		"success: without the optional parameters": {
			raw:          "https://accounts.google.com/o/oauth2/auth?response_type=code&client_id=32555940559.apps.googleusercontent.com&redirect_uri=http%3A%2F%2Flocalhost%3A8085%2F&scope=" + scopeParam(CloudPlatformScope),
			wantRedirect: "localhost:8085",
		},
		"error: login_hint, which only the program itself adds after the guard": {
			raw:     realistic + "&login_hint=someone%40example.com",
			wantErr: ErrParam,
		},
		"error: prompt": {
			raw:     realistic + "&prompt=consent",
			wantErr: ErrParam,
		},
		"error: token_usage": {
			raw:     realistic + "&token_usage=remote",
			wantErr: ErrParam,
		},
		"error: include_granted_scopes": {
			raw:     realistic + "&include_granted_scopes=true",
			wantErr: ErrParam,
		},
		"error: an encoded name of a parameter that is not allowed": {
			raw:     realistic + "&login%5Fhint=someone%40example.com",
			wantErr: ErrParam,
		},
		"error: repeated state": {
			raw:     realistic + "&state=" + canary,
			wantErr: ErrParam,
		},
		"error: repeated code_challenge": {
			raw:     realistic + "&code_challenge=" + canary,
			wantErr: ErrParam,
		},
		"error: repeated access_type": {
			raw:     realistic + "&access_type=offline",
			wantErr: ErrParam,
		},
		"error: repeated code_challenge_method": {
			raw:     realistic + "&code_challenge_method=S256",
			wantErr: ErrParam,
		},
		"error: missing scope": {
			raw:     withParam(t, "scope", "-"),
			wantErr: ErrScope,
		},
		"error: repeated scope": {
			raw:     realistic + "&scope=" + scopeParam(CloudPlatformScope),
			wantErr: ErrScope,
		},
		"error: empty scope": {
			raw:     withParam(t, "scope", ""),
			wantErr: ErrScope,
		},
		"error: scope without cloud-platform": {
			raw:     withParam(t, "scope", scopeParam("openid", "https://www.googleapis.com/auth/userinfo.email")),
			wantErr: ErrScope,
		},
		"error: Drive scope that --enable-gdrive-access adds": {
			raw:     withParam(t, "scope", scopeParam(CloudPlatformScope, "https://www.googleapis.com/auth/drive")),
			wantErr: ErrScope,
		},
		"error: scope separated by two spaces": {
			raw:     withParam(t, "scope", scopeParam("openid", "", CloudPlatformScope)),
			wantErr: ErrScope,
		},
		"error: scope with a trailing space": {
			raw:     withParam(t, "scope", scopeParam(CloudPlatformScope, "")),
			wantErr: ErrScope,
		},
		"error: access_type online": {
			raw:     withParam(t, "access_type", "online"),
			wantErr: ErrAccessType,
		},
		"error: code_challenge_method plain": {
			raw:     withParam(t, "code_challenge_method", "plain"),
			wantErr: ErrChallengeMethod,
		},
		"error: unparsable URL": {
			raw:     "https://accounts.google.com/o/oauth2/auth?x=%zz\x7f",
			wantErr: ErrMalformed,
		},
		"error: http scheme": {
			raw:     strings.Replace(realistic, "https://", "http://", 1),
			wantErr: ErrScheme,
		},
		"error: javascript scheme": {
			raw:     "javascript:alert(1)",
			wantErr: ErrScheme,
		},
		"error: userinfo": {
			raw:     strings.Replace(realistic, "https://", "https://user:pass@", 1),
			wantErr: ErrUserinfo,
		},
		"error: userinfo that names the host": {
			raw:     strings.Replace(realistic, "https://accounts.google.com", "https://accounts.google.com@evil.example", 1),
			wantErr: ErrUserinfo,
		},
		"error: other host": {
			raw:     strings.Replace(realistic, "accounts.google.com", "accounts.google.com.evil.example", 1),
			wantErr: ErrHost,
		},
		"error: host with an explicit port": {
			raw:     strings.Replace(realistic, "accounts.google.com", "accounts.google.com:443", 1),
			wantErr: ErrHost,
		},
		"error: upper-case host": {
			raw:     strings.Replace(realistic, "accounts.google.com", "ACCOUNTS.google.com", 1),
			wantErr: ErrHost,
		},
		"error: other path": {
			raw:     strings.Replace(realistic, "/o/oauth2/auth", "/o/oauth2/v2/auth", 1),
			wantErr: ErrPath,
		},
		"error: percent-encoded path": {
			raw:     strings.Replace(realistic, "/o/oauth2/auth", "/o/oauth2/%61uth", 1),
			wantErr: ErrPath,
		},
		"error: fragment": {
			raw:     realistic + "#frag",
			wantErr: ErrFragment,
		},
		"error: missing client_id": {
			raw:     withParam(t, "client_id", "-"),
			wantErr: ErrClientID,
		},
		"error: other client_id": {
			raw:     withParam(t, "client_id", "1234.apps.googleusercontent.com"),
			wantErr: ErrClientID,
		},
		"error: repeated client_id": {
			raw:     realistic + "&client_id=32555940559.apps.googleusercontent.com",
			wantErr: ErrClientID,
		},
		"error: response_type token": {
			raw:     withParam(t, "response_type", "token"),
			wantErr: ErrResponseType,
		},
		"error: missing response_type": {
			raw:     withParam(t, "response_type", "-"),
			wantErr: ErrResponseType,
		},
		"error: missing redirect_uri": {
			raw:     withParam(t, "redirect_uri", "-"),
			wantErr: ErrRedirectMissing,
		},
		"error: repeated redirect_uri": {
			raw:     realistic + "&redirect_uri=" + redirect("http://localhost:8086/"),
			wantErr: ErrRedirectMissing,
		},
		"error: https redirect": {
			raw:     withParam(t, "redirect_uri", redirect("https://localhost:8085/")),
			wantErr: ErrRedirectScheme,
		},
		"error: redirect with userinfo": {
			raw:     withParam(t, "redirect_uri", redirect("http://u@localhost:8085/")),
			wantErr: ErrRedirectUserinfo,
		},
		"error: redirect to 127.0.0.1": {
			raw:     withParam(t, "redirect_uri", redirect("http://127.0.0.1:8085/")),
			wantErr: ErrRedirectHost,
		},
		"error: redirect to a foreign host": {
			raw:     withParam(t, "redirect_uri", redirect("http://evil.example:8085/")),
			wantErr: ErrRedirectHost,
		},
		"error: redirect to localhost subdomain": {
			raw:     withParam(t, "redirect_uri", redirect("http://localhost.evil.example:8085/")),
			wantErr: ErrRedirectHost,
		},
		"error: redirect port below the range": {
			raw:     withParam(t, "redirect_uri", redirect("http://localhost:8084/")),
			wantErr: ErrRedirectPort,
		},
		"error: redirect port above the range": {
			raw:     withParam(t, "redirect_uri", redirect("http://localhost:8186/")),
			wantErr: ErrRedirectPort,
		},
		"error: redirect without a port": {
			raw:     withParam(t, "redirect_uri", redirect("http://localhost/")),
			wantErr: ErrRedirectPort,
		},
		"error: redirect port with a leading zero": {
			raw:     withParam(t, "redirect_uri", redirect("http://localhost:08085/")),
			wantErr: ErrRedirectPort,
		},
		"error: redirect path": {
			raw:     withParam(t, "redirect_uri", redirect("http://localhost:8085/callback")),
			wantErr: ErrRedirectPath,
		},
		"error: redirect without a path": {
			raw:     withParam(t, "redirect_uri", redirect("http://localhost:8085")),
			wantErr: ErrRedirectPath,
		},
		"error: redirect with a query": {
			raw:     withParam(t, "redirect_uri", redirect("http://localhost:8085/?x=1")),
			wantErr: ErrRedirectQuery,
		},
		"error: redirect with an empty query": {
			raw:     withParam(t, "redirect_uri", redirect("http://localhost:8085/?")),
			wantErr: ErrRedirectQuery,
		},
		"error: redirect with a fragment": {
			raw:     withParam(t, "redirect_uri", redirect("http://localhost:8085/#x")),
			wantErr: ErrRedirectQuery,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := Parse(tt.raw)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Parse(%q) error = %v, want errors.Is %v", tt.raw, err, tt.wantErr)
				}
				if got != nil {
					t.Errorf("Parse(%q) returned a URL together with error %v", tt.raw, err)
				}
				if msg := err.Error(); strings.Contains(msg, canary) || strings.ContainsAny(msg, "?#@") {
					t.Errorf("Parse(%q) error text %q quotes the URL", tt.raw, msg)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q) error = %v, want nil", tt.raw, err)
			}
			if diff := gocmp.Diff(tt.wantRedirect, got.RedirectHost()); diff != "" {
				t.Errorf("RedirectHost() mismatch (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff(cmp.Or(tt.wantClient, ClientID), got.ClientID()); diff != "" {
				t.Errorf("ClientID() mismatch (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff(tt.raw, got.String()); diff != "" {
				t.Errorf("String() does not give back the accepted URL (-want +got):\n%s", diff)
			}
		})
	}
}

func TestWithLoginHint(t *testing.T) {
	tests := map[string]struct {
		raw     string
		account string
	}{
		"success: adds login_hint": {
			raw:     realistic,
			account: "someone@example.com",
		},
		"success: an account with a plus sign is encoded": {
			raw:     realistic,
			account: "someone+tag@example.com",
		},
		"success: adds login_hint to an application-default URL": {
			raw:     realisticADC,
			account: "someone@example.com",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			a, err := Parse(tt.raw)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tt.raw, err)
			}
			before, err := url.ParseQuery(mustURL(t, tt.raw).RawQuery)
			if err != nil {
				t.Fatalf("ParseQuery: %v", err)
			}
			got := a.WithLoginHint(tt.account)
			after, err := url.ParseQuery(mustURL(t, got.String()).RawQuery)
			if err != nil {
				t.Fatalf("ParseQuery of the result: %v", err)
			}
			if diff := gocmp.Diff([]string{tt.account}, after["login_hint"]); diff != "" {
				t.Errorf("login_hint mismatch (-want +got):\n%s", diff)
			}
			delete(before, "login_hint")
			delete(after, "login_hint")
			if diff := gocmp.Diff(before, after); diff != "" {
				t.Errorf("other parameters changed (-before +after):\n%s", diff)
			}
			if !strings.HasPrefix(got.String(), tt.raw+"&") {
				t.Errorf("the parameters gcloud wrote did not keep their position and encoding: %q", got.String())
			}
			// The guard refuses login_hint, so a URL can carry it only when the
			// program added it after the guard.
			if _, err := Parse(got.String()); !errors.Is(err, ErrParam) {
				t.Errorf("Parse of the hinted URL error = %v, want ErrParam", err)
			}
			if diff := gocmp.Diff(a.RedirectHost(), got.RedirectHost()); diff != "" {
				t.Errorf("RedirectHost changed (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff(a.ClientID(), got.ClientID()); diff != "" {
				t.Errorf("ClientID changed (-want +got):\n%s", diff)
			}
			if a.String() != tt.raw {
				t.Errorf("WithLoginHint modified the receiver: %q", a.String())
			}
		})
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func TestRedact(t *testing.T) {
	tests := map[string]struct {
		raw  string
		want string
	}{
		"success: authorization URL keeps host and path only": {
			raw:  realistic,
			want: "accounts.google.com/o/oauth2/auth",
		},
		"success: consent page drops query and fragment": {
			raw:  "https://accounts.google.com/signin/oauth/v3/consent?authuser=0&state=" + canary + "#" + canary,
			want: "accounts.google.com/signin/oauth/v3/consent",
		},
		"success: escaped path stays escaped": {
			raw:  "https://accounts.google.com/signin/oauth/v3/con%73ent?x=" + canary,
			want: "accounts.google.com/signin/oauth/v3/con%73ent",
		},
		"success: encoded query mark stays encoded": {
			raw:  "https://accounts.google.com/a%3Fb%23c",
			want: "accounts.google.com/a%3Fb%23c",
		},
		"success: at sign in the path is escaped": {
			raw:  "https://accounts.google.com/u/someone@example.com/x",
			want: "accounts.google.com/u/someone%40example.com/x",
		},
		"success: userinfo is dropped": {
			raw:  "https://user:" + canary + "@accounts.google.com/p",
			want: "accounts.google.com/p",
		},
		"success: loopback redirect gives the host only": {
			raw:  "http://localhost:8085/?state=" + canary + "&code=" + canary,
			want: "localhost:8085",
		},
		"success: loopback IPv4 gives the host only": {
			raw:  "http://127.0.0.1:9412/path/" + canary,
			want: "127.0.0.1:9412",
		},
		"success: loopback IPv6 gives the host only": {
			raw:  "http://[::1]:8085/?code=" + canary,
			want: "[::1]:8085",
		},
		"success: about blank": {
			raw:  "about:blank",
			want: "about:",
		},
		"success: empty URL": {
			raw:  "",
			want: "<empty-url>",
		},
		"success: data URL gives the scheme only": {
			raw:  "data:text/html,?#@" + canary,
			want: "data:",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := Redact(mustURL(t, tt.raw))
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("Redact(%q) mismatch (-want +got):\n%s", tt.raw, diff)
			}
			if strings.ContainsAny(got, "?#@") || strings.Contains(got, canary) {
				t.Errorf("Redact(%q) = %q leaks a query, fragment, userinfo or canary", tt.raw, got)
			}
		})
	}
}

func TestRedactNil(t *testing.T) {
	if got := Redact(nil); got != "<no-url>" {
		t.Errorf("Redact(nil) = %q, want %q", got, "<no-url>")
	}
}

func TestRedacted(t *testing.T) {
	a, err := Parse(realistic)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got, want := a.WithLoginHint("someone@example.com").Redacted(), "accounts.google.com/o/oauth2/auth"; got != want {
		t.Errorf("Redacted() = %q, want %q", got, want)
	}
}
