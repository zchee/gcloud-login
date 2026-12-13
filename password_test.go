package main

import (
	"bytes"
	"cmp"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	gocmp "github.com/google/go-cmp/cmp"

	"github.com/zchee/gcloud-login/internal/chrometest"
	"github.com/zchee/gcloud-login/internal/diag"
	"github.com/zchee/gcloud-login/internal/flow"
	"github.com/zchee/gcloud-login/internal/handoff"
)

// The tests of --password-env use a variable of their own and a canary in
// place of a password. They never read, set or print any other variable that
// could hold a secret.
const (
	secretEnv    = "GCLOUD_LOGIN_TEST_SECRET"
	secretCanary = "PWCANARY-q7Lx2Vt9Rk4M"
	// recordDirEnv names the directory in which every stand-in child of a run
	// records itself.
	recordDirEnv = "GCLOUD_LOGIN_TEST_RECORD_DIR"
	// chromeStandIn, as the first argument, makes the test binary stand in for
	// Chrome: it records itself and exits at once, so that the run falls back
	// to gcloud with its configured browser.
	chromeStandIn = "chrome-stand-in"
)

// childRecord is what a stand-in child of a run records about itself. It holds
// booleans about the test's variable and canary, never the value of any
// variable.
type childRecord struct {
	Role string `json:"role"`
	// NameInEnv is true when the test's variable is set in the child's
	// environment; CanaryInEnv when any variable holds the canary.
	NameInEnv   bool `json:"nameInEnv"`
	CanaryInEnv bool `json:"canaryInEnv"`
	// NameInArgs and CanaryInArgs say the same of the child's arguments.
	NameInArgs   bool `json:"nameInArgs"`
	CanaryInArgs bool `json:"canaryInArgs"`
}

// recordChild writes the record of this process, a child of a run in the role
// role started with args, into the directory named by recordDirEnv, when it is
// set.
func recordChild(role string, args []string) {
	dir := os.Getenv(recordDirEnv)
	if dir == "" {
		return
	}
	rec := childRecord{Role: role}
	for _, a := range args {
		rec.NameInArgs = rec.NameInArgs || strings.Contains(a, secretEnv)
		rec.CanaryInArgs = rec.CanaryInArgs || strings.Contains(a, secretCanary)
	}
	for _, kv := range os.Environ() {
		rec.NameInEnv = rec.NameInEnv || strings.HasPrefix(kv, secretEnv+"=")
		rec.CanaryInEnv = rec.CanaryInEnv || strings.Contains(kv, secretCanary)
	}
	b, err := json.Marshal(rec)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d.json", role, os.Getpid())), b, 0o600)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "recording the %s stand-in failed: %v\n", role, err)
	}
}

// redacted returns s with the password replaced, for test logs, so that a
// leak the test reports never puts the password into the log itself.
func redacted(s string) string {
	return strings.ReplaceAll(s, secretCanary, "<password>")
}

// redactLine returns one offending output line for a failure message: the
// password and the canary of the URLs replaced, and everything after the
// first "?" or "#" removed.
func redactLine(s string) string {
	s = strings.NewReplacer(secretCanary, "<password>", canary, "<canary>").Replace(s)
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i+1] + "<removed>"
	}
	return s
}

// readRecords returns the records in dir, sorted by role, and the names of the
// other files there.
func readRecords(t *testing.T, dir string) (records []childRecord, other []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading the records: %v", err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			other = append(other, e.Name())
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("reading %s: %v", e.Name(), err)
		}
		var rec childRecord
		if err := json.Unmarshal(b, &rec); err != nil {
			t.Fatalf("decoding %s: %v", e.Name(), err)
		}
		records = append(records, rec)
	}
	slices.SortFunc(records, func(a, b childRecord) int { return strings.Compare(a.Role, b.Role) })
	return records, other
}

// fakeChrome stands in for the Chrome a run starts: it records itself and
// exits, as a Chrome that cannot open its profile does.
func fakeChrome(args []string) int {
	recordChild("chrome", args)
	return 0
}

// argDir returns a new empty directory for a path that goes on the command
// line of a run, removed when the test ends. t.TempDir names its directory
// after the test, and a run refuses every argument that names --password-env
// in any spelling, which a test or case name about the flag does.
func argDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "gcloud-login-run-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("removing %s: %v", dir, err)
		}
	})
	return dir
}

// chromeWrapper writes the executable a run starts as its Chrome: a script that
// runs the test binary as fakeChrome with the run's arguments.
func chromeWrapper(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	wrapper := filepath.Join(argDir(t), "chrome")
	script := "#!/bin/sh\nexec '" + self + "' " + chromeStandIn + " \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatalf("writing the Chrome stand-in: %v", err)
	}
	return wrapper
}

// runBrowser runs the BROWSER value the run gives gcloud, `"<path>" open %s`,
// with rawURL, as gcloud's Python does. What the open side prints goes to a
// file in the record directory, so that it is checked for the canary too.
func runBrowser(browser, rawURL string) error {
	path, rest, ok := strings.Cut(strings.TrimPrefix(browser, `"`), `" `)
	if !ok || rest != "open %s" {
		return errors.New("BROWSER is not the program's open command")
	}
	cmd := exec.Command(path, "open", rawURL)
	if dir := os.Getenv(recordDirEnv); dir != "" {
		f, err := os.Create(filepath.Join(dir, "open-stderr.txt"))
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		cmd.Stderr = f
	}
	return cmd.Run()
}

func TestEnvName(t *testing.T) {
	tests := map[string]struct {
		name string
		want bool
	}{
		"success: upper case with underscores": {name: secretEnv, want: true},
		"success: lower case":                  {name: "pw", want: true},
		"success: leading underscore":          {name: "_PASS1", want: true},
		"success: digits after the first":      {name: "PASS2", want: true},
		"error: empty":                         {name: ""},
		"error: leading digit":                 {name: "1PASS"},
		"error: hyphen":                        {name: "PASS-1"},
		"error: equals sign":                   {name: "PASS=x"},
		"error: space":                         {name: "PASS X"},
		"error: non-ASCII letter":              {name: "PASSÄ"},
		"error: dollar sign":                   {name: "$PASS"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := envName(tt.name); got != tt.want {
				t.Errorf("envName(%q) = %t, want %t", tt.name, got, tt.want)
			}
		})
	}
}

// TestRunPasswordEnvRefused checks that a --password-env the run cannot use
// stops the run with the usage code and one fixed line before any child
// process starts: the account is not given, so the account lookup would be
// the first child, and Chrome and gcloud would record themselves too.
func TestRunPasswordEnvRefused(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	const (
		unusable = "the variable named by --password-env is unset or empty; nothing was started"
		notUTF8  = "the variable named by --password-env does not hold valid UTF-8; nothing was started"
	)
	type refusal struct {
		// name is the value of --password-env; args, when set, replace the
		// flag and its value at the end of the command line.
		name string
		args []string
		// set sets the test's variable to value; otherwise it is unset.
		set   bool
		value string
		// read says whether the run reads the variable, and so removes it.
		read     bool
		wantLine string
		// usage says that the flag package itself refuses the command line,
		// so that the usage text is the whole output instead of wantLine.
		usage bool
	}
	tests := map[string]refusal{
		"error: the flag taken as the value of --profile-directory, joined with =": {
			args:     []string{"--profile-directory=--password-env", secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
		"error: the flag written with an en dash": {
			args:     []string{"–password-env", secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
		"error: the flag written with an em dash": {
			args:     []string{"—password-env", secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
		"error: the flag written without its dashes": {
			args:     []string{"password-env", secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
		"error: the flag written with three dashes, which the flag package refuses": {
			args:  []string{"---password-env", secretEnv},
			set:   true,
			value: secretCanary,
			usage: true,
		},
		"error: a gcloud argument that merely contains the flag's name": {
			args:     []string{"--", "auth", "login", "--format=--password-env"},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
		"error: the flag among gcloud's arguments": {
			args:     []string{"auth", "login", "--password-env", secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
		"error: the flag with one dash and its value joined, among gcloud's arguments": {
			args:     []string{"auth", "-password-env=" + secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
		"error: the flag after --": {
			args:     []string{"--", "auth", "login", "--password-env=" + secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
		"error: the flag with one dash after --": {
			args:     []string{"--", "-password-env", secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
		"error: the flag in its place and again among gcloud's arguments": {
			args:     []string{"--password-env", secretEnv, "auth", "--password-env", secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
		"error: the flag twice with the same name": {
			args:     []string{"--password-env", secretEnv, "--password-env", secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvTwice.Error(),
		},
		"error: the flag twice with different names": {
			args:     []string{"--password-env", secretEnv, "-password-env=OTHER_NAME"},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvTwice.Error(),
		},
		"error: the variable is unset": {
			name:     secretEnv,
			read:     true,
			wantLine: unusable,
		},
		"error: the variable is empty": {
			name:     secretEnv,
			set:      true,
			read:     true,
			wantLine: unusable,
		},
		"error: the variable does not hold valid UTF-8": {
			name:     secretEnv,
			set:      true,
			value:    "\xff" + secretCanary,
			read:     true,
			wantLine: notUTF8,
		},
		"error: a name that starts with a digit": {
			name:     "1" + secretEnv,
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvName.Error(),
		},
		"error: a name with a hyphen": {
			name:     secretEnv + "-X",
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvName.Error(),
		},
		"error: an empty name": {
			name:     "",
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvName.Error(),
		},
		"error: the password given in place of the name is refused and not printed": {
			name:     secretCanary,
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvName.Error(),
		},
		// The variable is never read: the name is refused first, so the
		// test does not set it.
		"error: a variable whose name names the flag, after the flag": {
			name:     secretEnv + "_PASSWORD_ENV",
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
		"error: a variable whose name names the flag, joined to the flag with =": {
			args:     []string{"--password-env=" + secretEnv + "_Password_Env"},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		},
	}
	// The flags of run that take a string, listed by hand: each takes the
	// flag's name as its value when it is given without one, as an empty
	// shell variable written without quotes leaves it.
	for _, flag := range []string{"--profile-directory", "--user-data-dir", "--chrome", "--account", "--gcloud"} {
		tests["error: the flag taken as the value of "+flag] = refusal{
			args:     []string{flag, "--password-env", secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		}
	}
	// A misspelled flag names it all the same, since the comparison reads
	// full-width characters as ASCII and ignores case and everything other
	// than letters and digits: another case, an underscore, a Unicode hyphen
	// between the words, and some letters in full-width characters. Among
	// run's own flags the flag package refuses it as an unknown flag.
	for _, spelling := range []string{"--Password-Env", "--password_env", "--password\u2010env", "--pass\uff57\uff4f\uff52\uff44-env"} {
		tests["error: "+spelling+" among gcloud's arguments"] = refusal{
			args:     []string{"auth", "login", spelling, secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		}
		tests["error: "+spelling+" after --"] = refusal{
			args:     []string{"--", "auth", "login", spelling, secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		}
		tests["error: "+spelling+" as the value of another flag"] = refusal{
			args:     []string{"--profile-directory", spelling, secretEnv},
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		}
		tests["error: "+spelling+" among run's own flags, which the flag package refuses"] = refusal{
			args:  []string{spelling, secretEnv},
			set:   true,
			value: secretCanary,
			usage: true,
		}
	}
	// The flag typed with a full-width input method, every character in
	// U+FF01 to U+FF5E, names it too. It does not start with an ASCII hyphen,
	// so in the flag's own place the flag package does not read it as a flag
	// and it is the first of gcloud's arguments.
	const fullWidth = "\uff0d\uff0d\uff50\uff41\uff53\uff53\uff57\uff4f\uff52\uff44\uff0d\uff45\uff4e\uff56"
	for place, args := range map[string][]string{
		"in the flag's place":                 {fullWidth, secretEnv},
		"after a positional argument":         {"auth", "login", fullWidth, secretEnv},
		"after --":                            {"--", "auth", "login", fullWidth, secretEnv},
		"as the value of --profile-directory": {"--profile-directory", fullWidth, secretEnv},
	} {
		tests["error: the flag in full-width characters "+place] = refusal{
			args:     args,
			set:      true,
			value:    secretCanary,
			wantLine: errPasswordEnvPlace.Error(),
		}
	}
	// Each variable the run itself uses is refused before it is read: the
	// test never sets or reads one of them.
	for _, name := range runEnv {
		tests["error: a variable the run itself uses: "+name] = refusal{name: name, set: true, value: secretCanary, wantLine: errPasswordEnvRunEnv.Error()}
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			report := setFake(t, "", "0")
			t.Setenv(fakeAccount, "someone@example.com")
			records := t.TempDir()
			t.Setenv(recordDirEnv, records)
			t.Setenv(secretEnv, tt.value)
			if !tt.set {
				if err := os.Unsetenv(secretEnv); err != nil {
					t.Fatalf("Unsetenv: %v", err)
				}
			}
			args := []string{
				"run", "--gcloud", self, "--timeout", "60s", "--user-data-dir", argDir(t),
				"--port", strconv.Itoa(chrometest.FreePort(t)), "--chrome", chromeWrapper(t),
			}
			if tt.args != nil {
				args = append(args, tt.args...)
			} else {
				args = append(args, "--password-env", tt.name)
			}
			var stderr bytes.Buffer
			code := realMain(args, &stderr)
			out := stderr.String()
			if code != exitUsage {
				t.Errorf("exit code = %d, want %d", code, exitUsage)
			}
			want := diag.Prefix + tt.wantLine + "\n"
			if tt.usage {
				want = usageText + "\n"
			}
			if out != want {
				t.Errorf("output = %q, want %q", redactLine(out), want)
			}
			if strings.Contains(out, secretCanary) {
				t.Errorf("the output holds the canary")
			}
			if recs, other := readRecords(t, records); len(recs)+len(other) != 0 {
				t.Errorf("child processes started before the refusal: %+v %q", recs, other)
			}
			if _, err := os.Stat(report); err == nil {
				t.Errorf("gcloud ran, want it not run")
			}
			_, stillSet := os.LookupEnv(secretEnv)
			if want := tt.set && !tt.read; stillSet != want {
				t.Errorf("the variable is set after the run: %t, want %t", stillSet, want)
			}
		})
	}
}

// TestRunPasswordEnvChildren runs whole runs whose Chrome stands in through
// fakeChrome, so that the run falls back to gcloud without a browser of its
// own. Every child records itself: the account lookup, Chrome and gcloud. With
// the flag none of them may see the variable or the canary, in its environment
// or its arguments; without it, they all see the variable, which shows that the
// records would catch a leak.
func TestRunPasswordEnvChildren(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tests := map[string]struct {
		flag bool
		// args, when set, follow the common flags in place of the plain
		// --password-env and its name.
		args []string
		want []childRecord
		// wantArgs are the arguments gcloud gets.
		wantArgs string
	}{
		"success: with the flag, no child gets the variable or the password": {
			flag: true,
			// Chrome runs twice in a headless run: once with --version for its
			// user agent, once to start.
			want: []childRecord{{Role: "account"}, {Role: "chrome"}, {Role: "chrome"}, {Role: "gcloud"}},
		},
		"success: the flag in its place, with other flags of run before and after it and gcloud's arguments after --": {
			flag:     true,
			args:     []string{"--login-hint", "--password-env", secretEnv, "--headless=false", "--keep-chrome", "--timeout", "60s", "--", "auth", "login", "--update-adc", "--verbosity=info"},
			want:     []childRecord{{Role: "account"}, {Role: "chrome"}, {Role: "gcloud"}},
			wantArgs: "auth login --update-adc --verbosity=info",
		},
		"success: without the flag every child gets the variable, so the records can see it": {
			want: []childRecord{
				{Role: "account", NameInEnv: true, CanaryInEnv: true},
				{Role: "chrome", NameInEnv: true, CanaryInEnv: true},
				{Role: "chrome", NameInEnv: true, CanaryInEnv: true},
				{Role: "gcloud", NameInEnv: true, CanaryInEnv: true},
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			report := setFake(t, "", "0")
			t.Setenv(fakeAccount, "someone@example.com")
			records := t.TempDir()
			t.Setenv(recordDirEnv, records)
			t.Setenv(secretEnv, secretCanary)
			args := []string{
				"run", "--gcloud", self, "--timeout", "60s", "--user-data-dir", argDir(t),
				"--port", strconv.Itoa(chrometest.FreePort(t)), "--chrome", chromeWrapper(t),
			}
			switch {
			case tt.args != nil:
				args = append(args, tt.args...)
			case tt.flag:
				args = append(args, "--password-env", secretEnv)
			}
			var stderr bytes.Buffer
			code := realMain(args, &stderr)
			out := stderr.String()
			t.Logf("output:\n%s", redacted(out))
			if code != 0 {
				t.Errorf("exit code = %d, want gcloud's 0", code)
			}
			wantArgs := cmp.Or(tt.wantArgs, strings.Join(defaultGcloudArgs, " "))
			if got, err := os.ReadFile(report); err != nil || !strings.HasPrefix(string(got), "args="+wantArgs+"\n") {
				t.Errorf("stand-in gcloud report = %q, %v; want the arguments %q", redacted(string(got)), err, wantArgs)
			}
			summary := "account click: no; password typed: no; allow click: no; waited for you: no; handed to you: no; chrome: not used"
			if !strings.Contains(out, diag.Prefix+summary+"\n") {
				t.Errorf("output lacks the summary line %q", summary)
			}
			if strings.Contains(out, secretCanary) {
				t.Errorf("the output holds the canary")
			}
			recs, other := readRecords(t, records)
			if diff := gocmp.Diff(tt.want, recs); diff != "" {
				t.Errorf("what the child processes saw (-want +got):\n%s", diff)
			}
			if len(other) != 0 {
				t.Errorf("unexpected files in the record directory: %q", other)
			}
			// Every child that the tests cannot record, such as lsof, ps and
			// the system opener, takes this process's environment as well.
			if _, set := os.LookupEnv(secretEnv); set == tt.flag {
				t.Errorf("the variable is set in the run's own environment after the run: %t, want %t", set, !tt.flag)
			}
			checkOutput(t, out)
		})
	}
}

// passwordSite is a local TLS server that stands in for accounts.google.com:
// an account chooser, a password page whose form posts its field and reports
// its key and input events, and a consent page whose "Allow" leads to gcloud's
// listener on port. A test Chrome reaches it through resolver rules that send
// accounts.google.com there and every other host except localhost nowhere.
//
// The lite site serves the pages in the form that Google serves to a headless
// Chrome (flowName=GeneralOAuthLite), as they were read from Google's pages:
// the chooser is a form whose account row is a button holding
// div[data-email], posted and answered with a redirect to the password page;
// the password page's form posts to its own path and has the buttons
// #passwordNext and #forgotPassword, in that order, so that Enter submits
// through "Next"; the consent page is the legacy one, a form posted to
// /signin/oauth/legacy/approval whose "Allow" submit button carries the id
// submit_approve_access itself.
type passwordSite struct {
	// rules are the Chrome switches that send the browser to the site.
	rules    []string
	mu       sync.Mutex
	submits  []bool   // per submit: whether the field held exactly the password
	canaries int      // occurrences of the password in every request received
	events   []string // key and input events the password page reported
	// chosen counts the posts of the lite chooser's form that selected the
	// account.
	chosen int
	// withCode puts the authenticator code page between the password page
	// and the consent page of the regular site; codes lists the codes it
	// received.
	withCode bool
	codes    []string
	// signedIn is set once the regular password page was submitted: as on
	// Google's pages, a later login of the same browser goes from the
	// chooser straight to the consent page.
	signedIn bool
	// passwordAlways makes the chooser lead to the password page on every
	// login, as for a browser that Google asks to sign in again.
	passwordAlways bool
}

// afterChooser returns the path the regular chooser leads to.
func (s *passwordSite) afterChooser() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signedIn && !s.passwordAlways {
		return flow.ConsentPath
	}
	return flow.PasswordPath
}

func newPasswordSite(t *testing.T, port int) *passwordSite {
	t.Helper()
	return newPasswordSiteOf(t, port, false)
}

// liteFlow is the query that marks the pages of the lite site.
const liteFlow = "flowName=GeneralOAuthLite&state=" + canary

// newPasswordSiteOf returns the regular site, or the lite one when lite is
// set.
func newPasswordSiteOf(t *testing.T, port int, lite bool) *passwordSite {
	t.Helper()
	s := &passwordSite{}
	allow := "http://localhost:" + strconv.Itoa(port) + "/?code=" + canary + "&state=" + canary
	fx := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "body", http.StatusBadRequest)
			return
		}
		seen := strings.Count(r.RequestURI, secretCanary) + strings.Count(string(body), secretCanary)
		for _, vs := range r.Header {
			for _, v := range vs {
				seen += strings.Count(v, secretCanary)
			}
		}
		s.mu.Lock()
		s.canaries += seen
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if lite {
			s.serveLite(w, r, body, allow)
			return
		}
		switch r.URL.EscapedPath() {
		case "/o/oauth2/auth":
			http.Redirect(w, r, flow.ChooserPath+"?state="+canary, http.StatusFound)
		case flow.ChooserPath:
			_, _ = fmt.Fprint(w, `<!doctype html><title>Choose an account</title><ul style="list-style:none;padding:0"><li>`+
				`<div role="link" tabindex="0" data-identifier="someone@example.com" style="display:block;width:492px;height:52px" `+
				`onclick="location.href='`+s.afterChooser()+`?state=`+canary+`'">someone</div></li></ul>`)
		case flow.PasswordPath:
			// Each report is a synchronous request inside the event's handler,
			// so it is recorded before the driver's call that caused it returns.
			_, _ = fmt.Fprint(w, `<!doctype html><title>Enter your password</title><form method="post" action="/submit">`+
				`<input type="password" name="Passwd" style="display:block;width:300px;height:40px"></form><script>
const rep = s => { const x = new XMLHttpRequest(); x.open('POST', '/event', false); x.send(s); };
for (const ev of ['keydown', 'keyup']) addEventListener(ev, e => rep(ev + ' ' + e.key), true);
addEventListener('input', e => rep('input ' + e.inputType), true);
</script>`)
		case "/event":
			ev := string(body)
			if strings.Contains(ev, secretCanary) {
				ev = "<event that carried the password>"
			}
			s.mu.Lock()
			s.events = append(s.events, ev)
			s.mu.Unlock()
		case "/submit":
			form, err := url.ParseQuery(string(body))
			s.mu.Lock()
			s.submits = append(s.submits, err == nil && form.Get("Passwd") == secretCanary)
			s.signedIn = true
			s.mu.Unlock()
			next := flow.ConsentPath
			if s.withCode {
				next = flow.PromptPath
			}
			http.Redirect(w, r, next+"?state="+canary, http.StatusSeeOther)
		case flow.PromptPath:
			// As on Google's page, the prompt page has more than one button;
			// only "Try another way" leads to the list of challenges.
			_, _ = fmt.Fprint(w, `<!doctype html><title>2-Step Verification</title>`+
				`<button type="button" style="display:block;width:200px;height:40px" onclick="location.href='/resent'">Resend it</button>`+
				`<button type="button" style="display:block;width:200px;height:40px" onclick="location.href='`+flow.SelectionPath+`?state=`+canary+`'">Try another way</button>`)
		case flow.SelectionPath:
			item := func(kind, dest string) string {
				return `<div role="link" data-action="selectchallenge" data-challengetype="` + kind + `" style="display:block;width:400px;height:48px" onclick="location.href='` + dest + `'">challenge ` + kind + `</div>`
			}
			_, _ = fmt.Fprint(w, `<!doctype html><title>2-Step Verification</title>`+
				item("39", "/phone-again")+item("6", flow.CodePath+"?state="+canary)+item("9", "/sms"))
		case flow.CodePath:
			_, _ = fmt.Fprint(w, `<!doctype html><title>2-Step Verification</title><form method="post" action="/code">`+
				`<input type="tel" name="totpPin" id="totpPin" style="display:block;width:300px;height:40px"><button>Next</button></form>`)
		case "/code":
			form, err := url.ParseQuery(string(body))
			s.mu.Lock()
			if err == nil {
				s.codes = append(s.codes, form.Get("totpPin"))
			}
			s.mu.Unlock()
			http.Redirect(w, r, flow.ConsentPath+"?state="+canary, http.StatusSeeOther)
		case flow.ConsentPath:
			_, _ = fmt.Fprint(w, `<!doctype html><title>Sign in</title><div id="submit_approve_access">`+
				`<button type="button" style="width:224px;height:40px" onclick="location.href='`+allow+`'">Allow</button></div>`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fx.Close)
	_, fport, err := net.SplitHostPort(fx.Listener.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	s.rules = []string{"--host-resolver-rules=MAP accounts.google.com 127.0.0.1:" + fport + ",MAP * ~NOTFOUND,EXCLUDE localhost", "--ignore-certificate-errors"}
	return s
}

// passwordReporter is the script of a password page that reports its key and
// input events. Each report is a synchronous request inside the event's
// handler, so it is recorded before the driver's call that caused it returns.
const passwordReporter = `<script>
const rep = s => { const x = new XMLHttpRequest(); x.open('POST', '/event', false); x.send(s); };
for (const ev of ['keydown', 'keyup']) addEventListener(ev, e => rep(ev + ' ' + e.key), true);
addEventListener('input', e => rep('input ' + e.inputType), true);
</script>`

// serveLite answers one request of the lite site.
func (s *passwordSite) serveLite(w http.ResponseWriter, r *http.Request, body []byte, allow string) {
	switch path := r.URL.EscapedPath(); {
	case path == "/o/oauth2/auth":
		http.Redirect(w, r, flow.ChooserPath+"?"+liteFlow, http.StatusFound)
	case path == flow.ChooserPath && r.Method == http.MethodPost:
		form, err := url.ParseQuery(string(body))
		if err != nil || form.Get("chooser[select]") != "109000000000000000001" {
			http.Error(w, "unexpected choice", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.chosen++
		s.mu.Unlock()
		http.Redirect(w, r, flow.PasswordPath+"?"+liteFlow, http.StatusFound)
	case path == flow.ChooserPath:
		_, _ = fmt.Fprint(w, `<!doctype html><title>Sign in - Google Accounts</title>`+
			`<form method="POST" action="`+flow.ChooserPath+`?`+liteFlow+`" novalidate><ul style="list-style:none;padding:0">`+
			`<li><div jsname="MBVUVe" data-button-type="multipleChoiceIdentifier"><button name="chooser[select]" value="109000000000000000001" style="display:block;width:368px;height:48px">`+
			`<div><div data-email="someone@example.com" translate="no">someone@example.com</div></div></button></div></li>`+
			`<li><div><button name="chooser[select]" value="add" style="display:block;width:368px;height:48px"><div>Use another account</div></button></div></li>`+
			`</ul></form>`)
	case path == flow.PasswordPath && r.Method == http.MethodPost:
		form, err := url.ParseQuery(string(body))
		s.mu.Lock()
		s.submits = append(s.submits, err == nil && form.Get("Passwd") == secretCanary && form.Get("action") == "1")
		s.mu.Unlock()
		http.Redirect(w, r, flow.LegacyConsentPath+"?flowName=GeneralOAuthFlow&state="+canary, http.StatusSeeOther)
	case path == flow.PasswordPath:
		_, _ = fmt.Fprint(w, `<!doctype html><title>Sign in - Google Accounts</title>`+
			`<div jsname="bQIQze" data-email="someone@example.com" data-profile-identifier="">someone@example.com</div>`+
			`<form method="POST" action="`+flow.PasswordPath+`?`+liteFlow+`" novalidate>`+
			`<input type="text" name="identifier" id="hiddenEmail" aria-hidden="true" value="someone@example.com" style="position:absolute;left:-9999px">`+
			`<input type="password" name="Passwd" id="password" style="display:block;width:300px;height:40px">`+
			`<p aria-live="assertive" style="display:block;height:20px"></p>`+
			`<button name="action" value="1" id="passwordNext">Next</button>`+
			`<button name="action" value="3" id="forgotPassword">Forgot password?</button>`+
			`</form>`+passwordReporter)
	case path == "/event":
		ev := string(body)
		if strings.Contains(ev, secretCanary) {
			ev = "<event that carried the password>"
		}
		s.mu.Lock()
		s.events = append(s.events, ev)
		s.mu.Unlock()
	case path == flow.LegacyConsentPath:
		// As on Google's page, both buttons submit the same form, and a
		// script of the page puts which one was pressed into a hidden field.
		// "Allow" starts disabled and is enabled a moment after the load.
		_, _ = fmt.Fprint(w, `<!doctype html><title>Sign in - Google Accounts</title>`+
			`<form method="POST" action="/signin/oauth/legacy/approval?flowName=GeneralOAuthFlow">`+
			`<input type="hidden" id="submitAccess" name="approval_event_key" value="">`+
			`<button type="submit" id="submit_approve_access" disabled style="width:120px;height:40px" onclick="submitAccess.value='approve'">Allow</button>`+
			`<button type="submit" id="submit_deny_access" style="width:120px;height:40px" onclick="submitAccess.value='deny'">Cancel</button></form>`+
			`<script>setTimeout(() => { document.getElementById("submit_approve_access").disabled = false; }, 1000);</script>`)
	case path == "/signin/oauth/legacy/approval" && r.Method == http.MethodPost:
		form, err := url.ParseQuery(string(body))
		if err != nil || form.Get("approval_event_key") != "approve" {
			http.Error(w, "not approved", http.StatusForbidden)
			return
		}
		http.Redirect(w, r, allow, http.StatusFound)
	default:
		http.NotFound(w, r)
	}
}

// checkOutlines checks that dir holds exactly the outline files named in
// want, in the one run directory that the run created, each with its wanted
// line, readable by the owner only, and that none holds the account, the
// password, the state, the account's id or any text of the page.
func checkOutlines(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	runs, err := filepath.Glob(filepath.Join(dir, "run-*"))
	if err != nil || len(runs) != 1 {
		t.Fatalf("run directories under the outline directory: %q, %v; want exactly one", runs, err)
	}
	if fi, err := os.Stat(runs[0]); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the run's outline directory: %v, %v; want mode 0700", fi, err)
	}
	dir = runs[0]
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading the outline directory: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if diff := gocmp.Diff(slices.Sorted(maps.Keys(want)), names); diff != "" {
		t.Errorf("outline files (-want +got):\n%s", diff)
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("reading %s: %v", name, err)
			continue
		}
		t.Logf("%s:\n%s", name, b)
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v, %v; want 0600", name, fi.Mode().Perm(), err)
		}
		for _, secret := range []string{"someone@example.com", secretCanary, canary, "109000000000000000001", "Allow", "Use another account", `text="`} {
			if bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s holds a value it must not: %q", name, secret)
			}
		}
		if line, ok := want[name]; ok && !bytes.Contains(b, []byte(line)) {
			t.Errorf("%s lacks %q", name, line)
		}
	}
}

func (s *passwordSite) chosenCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chosen
}

func (s *passwordSite) received() (submits []bool, canaries int, events []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.submits), s.canaries, slices.Clone(s.events)
}

// chromeForRun writes the executable a run starts as its Chrome, and returns
// it with the profile directory to pass as --user-data-dir: a script that runs
// Chrome headless with the site's resolver rules, so that the run itself
// starts the Chrome it drives. exec keeps the process id, which the run checks
// as its own. The profile lies in a temporary directory; a Chrome that did not
// close through Browser.close leaves a socket directory under $TMPDIR, which
// the cleanup removes.
func (s *passwordSite) chromeForRun(t *testing.T) (binary, profile string) {
	t.Helper()
	if _, err := os.Stat(chrometest.Binary); err != nil {
		t.Fatalf("this test needs Google Chrome at %q: %v", chrometest.Binary, err)
	}
	dir := argDir(t)
	binary, profile = filepath.Join(dir, "chrome"), filepath.Join(dir, "profile")
	script := "#!/bin/sh\nexec '" + chrometest.Binary + "' --headless=new --disable-component-update"
	for _, r := range s.rules {
		script += " '" + r + "'"
	}
	script += " \"$@\"\n"
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatalf("writing the Chrome script: %v", err)
	}
	// Registered after argDir, so it runs before the profile is removed;
	// the name is read only then, from what the Chrome left in the profile.
	t.Cleanup(func() { chrometest.RemoveSocketDir(t, chrometest.SocketDir(profile)) })
	return binary, profile
}

// startRun runs realMain with args in the background, as a run with the
// stand-in gcloud of mode browser-open, and returns its output and a function
// that lets gcloud exit and returns the run's exit code. When the test ends
// before that, the cleanup lets gcloud exit and waits for the run, so that a
// Chrome the run started is closed by the run itself.
func startRun(t *testing.T, args []string) (out *syncBuffer, finish func() int) {
	t.Helper()
	goFile := filepath.Join(t.TempDir(), "go")
	t.Setenv(fakeGo, goFile)
	out = &syncBuffer{}
	done := make(chan int, 1)
	go func() { done <- realMain(args, out) }()
	finished := false
	letExit := func() {
		if err := os.WriteFile(goFile, nil, 0o600); err != nil && !errors.Is(err, os.ErrExist) {
			t.Errorf("letting the stand-in gcloud exit: %v", err)
		}
	}
	t.Cleanup(func() {
		if finished {
			return
		}
		letExit()
		select {
		case <-done:
		case <-time.After(60 * time.Second):
			t.Errorf("the run did not end within 60s after gcloud was let exit; output:\n%s", redacted(out.String()))
		}
	})
	return out, func() int {
		letExit()
		select {
		case code := <-done:
			finished = true
			return code
		case <-time.After(60 * time.Second):
			t.Fatalf("the run did not end within 60s after gcloud exited; output:\n%s", redacted(out.String()))
			return 0
		}
	}
}

// waitEither waits until out holds one of texts.
func waitEither(t *testing.T, out *syncBuffer, d time.Duration, texts ...string) {
	t.Helper()
	for end := time.Now().Add(d); !slices.ContainsFunc(texts, func(s string) bool { return strings.Contains(out.String(), s) }); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the output did not contain one of %q within %s; output:\n%s", texts, d, redacted(out.String()))
		}
	}
}

// TestRunPasswordStartedChrome runs whole logins in a Chrome that the run
// starts itself, against the stand-in site. The account lookup, gcloud and the
// open side that gcloud starts record themselves. With --password-env the run
// types the password once and submits it, the page moves on to the consent
// page and "Allow" is clicked; no child may see the variable or the password,
// and the page must receive the password exactly once, in the form's body.
// Without the flag, with the test's variable filled all the same, the page
// must receive nothing: the run waits for the human on the password page.
func TestRunPasswordStartedChrome(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	recordsWithout := []childRecord{
		{Role: "account", NameInEnv: true, CanaryInEnv: true},
		{Role: "gcloud", NameInEnv: true, CanaryInEnv: true},
		{Role: "open", NameInEnv: true, CanaryInEnv: true},
	}
	tests := map[string]struct {
		flag bool
		// lite serves the pages in the form Google serves to a headless
		// Chrome, and makes the run write page outlines, which are checked.
		lite bool
		// window makes the run treat the started Chrome as one with a window.
		window bool
		// otp puts the code page after the password page and passes
		// --otp-command, which prints 123456.
		otp bool
		// wait is the line, besides the one that says the login reached
		// gcloud, that ends the wait for the driver.
		wait     string
		wantCode int
		// wantMentions is how many output lines mention the password
		// without the flag.
		wantMentions int
		wantLines    []string
		wantRecords  []childRecord
		wantSubmits  []bool
		wantCanaries int
		wantEvents   []string
	}{
		"success: with the flag the run logs in through the lite pages that a headless Chrome gets": {
			flag: true,
			lite: true,
			wait: "waiting for you in Chrome: sign-in challenge",
			wantLines: []string{
				"account row: clicked",
				"password field: clicked",
				"password: typed and submitted",
				"password: typed; the page moved on",
				"allow button: clicked",
				"account click: yes; password typed: yes; allow click: yes; waited for you: no; handed to you: no; chrome: started and closed",
			},
			wantRecords:  []childRecord{{Role: "account"}, {Role: "gcloud"}, {Role: "open"}},
			wantSubmits:  []bool{true},
			wantCanaries: 1,
			wantEvents:   []string{"input insertText", "keydown Enter", "keyup Enter"},
		},
		"success: with --otp-command the run leaves the phone prompt for the authenticator app and types the code": {
			flag: true,
			otp:  true,
			wait: "waiting for you in Chrome: sign-in challenge",
			wantLines: []string{
				"password: typed and submitted",
				"another way: clicked",
				"authenticator app: clicked",
				"code field: clicked",
				"code: typed and submitted",
				"code: typed; the page moved on",
				"allow button: clicked",
				"account click: yes; password typed: yes; allow click: yes; waited for you: no; handed to you: no; chrome: started and closed",
			},
			wantRecords:  []childRecord{{Role: "account"}, {Role: "gcloud"}, {Role: "open"}},
			wantSubmits:  []bool{true},
			wantCanaries: 1,
			wantEvents:   []string{"input insertText", "keydown Enter", "keyup Enter"},
		},
		"success: with the flag the run types the password into the headless Chrome it started": {
			flag: true,
			wait: "waiting for you in Chrome: sign-in challenge",
			wantLines: []string{
				"password field: clicked",
				"password: typed and submitted",
				"password: typed; the page moved on",
				"allow button: clicked",
				"account click: yes; password typed: yes; allow click: yes; waited for you: no; handed to you: no; chrome: started and closed",
			},
			wantRecords:  []childRecord{{Role: "account"}, {Role: "gcloud"}, {Role: "open"}},
			wantSubmits:  []bool{true},
			wantCanaries: 1,
			wantEvents:   []string{"input insertText", "keydown Enter", "keyup Enter"},
		},
		"success: without the flag nothing is typed, although the variable holds the password": {
			window:       true,
			wait:         "waiting for you in Chrome: sign-in challenge",
			wantMentions: 1,
			wantLines: []string{
				"waiting for you in Chrome: sign-in challenge",
				"account click: yes; password typed: no; allow click: no; waited for you: yes; handed to you: no; chrome: started and closed",
			},
			wantRecords: recordsWithout,
		},
		"error: without the flag a headless run stops at the password page and stops gcloud": {
			wait:         headlessAbortLine,
			wantCode:     exitFail,
			wantMentions: 2,
			wantLines: []string{
				"password page; Chrome runs headless, so this cannot be finished in the browser: rerun with --headless=false",
				headlessAbortLine,
				"account click: yes; password typed: no; allow click: no; waited for you: no; handed to you: yes; chrome: started and closed",
			},
			wantRecords: recordsWithout,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			mode := "headless"
			if tt.window {
				withWindow(t)
				mode = "with a window"
			}
			port := redirectPort(t)
			site := newPasswordSiteOf(t, port, tt.lite)
			site.withCode = tt.otp
			binary, profile := site.chromeForRun(t)
			chromePort := chrometest.FreePort(t)
			report := setFake(t, "browser-open", "0")
			t.Setenv(fakeURL, loginURL(port))
			t.Setenv(fakeAccount, "someone@example.com")
			records := t.TempDir()
			t.Setenv(recordDirEnv, records)
			t.Setenv(secretEnv, secretCanary)
			args := []string{
				"run", "--gcloud", self, "--timeout", "90s", "--user-data-dir", profile,
				"--port", strconv.Itoa(chromePort), "--chrome", binary,
			}
			if tt.flag {
				args = append(args, "--password-env", secretEnv)
			}
			if tt.otp {
				args = append(args, "--otp-command", "printf '123456\\n'")
			}
			outlineDir := filepath.Join(t.TempDir(), "outlines")
			if tt.lite {
				args = append(args, "--outline-dir", outlineDir)
			}
			out, finish := startRun(t, args)
			// Either line ends the wait, so that a run that should have waited
			// for the human but typed fails on what the page received.
			waitEither(t, out, 60*time.Second, "the login reached gcloud; the driver stops", tt.wait)
			if !tt.flag {
				// Several polls of the driver pass on the password page.
				time.Sleep(time.Second)
			}
			code := finish()
			output := out.String()
			t.Logf("output:\n%s", redacted(output))
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			for _, want := range append([]string{fmt.Sprintf("started the dedicated Chrome on port %d (%s)", chromePort, mode)}, tt.wantLines...) {
				if !strings.Contains(output, diag.Prefix+want+"\n") {
					t.Errorf("output lacks the line %q", diag.Prefix+want)
				}
			}
			if got := strings.Count(output, "password"); !tt.flag && got != tt.wantMentions {
				t.Errorf("output without the flag mentions the password %d time(s), want %d", got, tt.wantMentions)
			}
			if got, err := os.ReadFile(report); err != nil || string(got) != "opened=true\n" {
				t.Errorf("stand-in gcloud report = %q, %v; want the open side run", got, err)
			}
			recs, other := readRecords(t, records)
			if diff := gocmp.Diff(tt.wantRecords, recs); diff != "" {
				t.Errorf("what the child processes saw (-want +got):\n%s", diff)
			}
			if diff := gocmp.Diff([]string{"open-stderr.txt"}, other); diff != "" {
				t.Errorf("other files in the record directory (-want +got):\n%s", diff)
			}
			if b, err := os.ReadFile(filepath.Join(records, "open-stderr.txt")); err != nil || bytes.Contains(b, []byte(secretCanary)) {
				t.Errorf("the open side's output: read error %v, holds the password: %t", err, bytes.Contains(b, []byte(secretCanary)))
			}
			site.mu.Lock()
			codes := slices.Clone(site.codes)
			site.mu.Unlock()
			if tt.otp && !slices.Equal(codes, []string{"123456"}) {
				t.Errorf("the code page received %q, want exactly one submit of the command's code", codes)
			}
			if got := site.chosenCount(); tt.lite && got != 1 {
				t.Errorf("the lite chooser's form selected the account %d time(s), want 1", got)
			}
			if tt.lite {
				checkOutlines(t, outlineDir, map[string]string{
					"01-chooser.txt":    "  div data:data-email shown",
					"02-human-wait.txt": "  message p aria-live=assertive shown text=no",
					"03-consent.txt":    "button id=submit_approve_access type=submit shown",
				})
			}
			submits, canaries, events := site.received()
			if diff := gocmp.Diff(tt.wantSubmits, submits); diff != "" {
				t.Errorf("submits of the password form, each true when it carried exactly the password (-want +got):\n%s", diff)
			}
			if canaries != tt.wantCanaries {
				t.Errorf("the password arrived at the site %d time(s), want %d", canaries, tt.wantCanaries)
			}
			// The release of Enter may reach the page or the next one.
			events = slices.DeleteFunc(events, func(ev string) bool { return ev == "keyup Enter" })
			want := slices.DeleteFunc(slices.Clone(tt.wantEvents), func(ev string) bool { return ev == "keyup Enter" })
			if diff := gocmp.Diff(want, events); diff != "" {
				t.Errorf("key and input events the password page reported, without the release of Enter (-want +got):\n%s", diff)
			}
			if _, set := os.LookupEnv(secretEnv); set == tt.flag {
				t.Errorf("the variable is set in the run's own environment after the run: %t, want %t", set, !tt.flag)
			}
			if strings.Contains(output, secretCanary) {
				t.Errorf("the output holds the password")
			}
			if pid := chrometest.ListenerPID(chromePort); pid > 0 {
				t.Errorf("pid %d still listens on the port of the Chrome the run started and closed", pid)
			}
			checkOutput(t, output)
		})
	}
}

// TestRunPasswordAlreadyRunningChrome runs a login with --password-env in a
// dedicated Chrome that was running before the run: the run drops the
// password at once, says why, and the page receives nothing, while the rest
// of the run goes on as without the flag.
func TestRunPasswordAlreadyRunningChrome(t *testing.T) {
	withWindow(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	port := redirectPort(t)
	site := newPasswordSite(t, port)
	c := chrometest.Start(t, chrometest.FreePort(t), site.rules...)
	report := setFake(t, "browser-open", "0")
	t.Setenv(fakeURL, loginURL(port))
	t.Setenv(fakeAccount, "someone@example.com")
	records := t.TempDir()
	t.Setenv(recordDirEnv, records)
	t.Setenv(secretEnv, secretCanary)
	args := []string{
		"run", "--gcloud", self, "--timeout", "90s", "--user-data-dir", c.Dir,
		"--port", strconv.Itoa(c.Port), "--chrome", "/nonexistent/chrome", "--password-env", secretEnv,
	}
	out, finish := startRun(t, args)
	waitEither(t, out, 60*time.Second, "waiting for you in Chrome: sign-in challenge", "the login reached gcloud; the driver stops")
	// Several polls of the driver pass on the password page.
	time.Sleep(time.Second)
	code := finish()
	output := out.String()
	t.Logf("output:\n%s", redacted(output))
	if code != 0 {
		t.Errorf("exit code = %d, want gcloud's 0", code)
	}
	for _, want := range []string{
		fmt.Sprintf("using the dedicated Chrome that runs on port %d (with a window)", c.Port),
		"password: not typed: Chrome was already running; the password is typed only into a Chrome this run started",
		"account row: clicked",
		"waiting for you in Chrome: sign-in challenge",
		"account click: yes; password typed: no; allow click: no; waited for you: yes; handed to you: no; chrome: already running; tab left open",
	} {
		if !strings.Contains(output, diag.Prefix+want+"\n") {
			t.Errorf("output lacks the line %q", diag.Prefix+want)
		}
	}
	n := 0
	for line := range strings.Lines(output) {
		if strings.Contains(line, "password") {
			n++
		}
	}
	if n != 2 {
		t.Errorf("%d output lines mention the password, want 2: the line that says why, and the summary", n)
	}
	if got, err := os.ReadFile(report); err != nil || string(got) != "opened=true\n" {
		t.Errorf("stand-in gcloud report = %q, %v; want the open side run", got, err)
	}
	recs, _ := readRecords(t, records)
	if diff := gocmp.Diff([]childRecord{{Role: "account"}, {Role: "gcloud"}, {Role: "open"}}, recs); diff != "" {
		t.Errorf("what the child processes saw (-want +got):\n%s", diff)
	}
	submits, canaries, events := site.received()
	if len(submits) != 0 || canaries != 0 || len(events) != 0 {
		t.Errorf("the site received %d submit(s), the password %d time(s) and the events %q; want nothing", len(submits), canaries, events)
	}
	if _, set := os.LookupEnv(secretEnv); set {
		t.Errorf("the variable is still set in the run's own environment")
	}
	if err := syscall.Kill(c.PID, 0); err != nil {
		t.Errorf("the already running Chrome pid %d is gone after the run: %v", c.PID, err)
	}
	checkOutput(t, output)
}

// TestParseRunWithoutHome checks that a run without $HOME parses as before
// --password-env existed: an absolute profile directory needs no home
// directory, and a relative or default one gets the same line as before.
func TestParseRunWithoutHome(t *testing.T) {
	const noHome = "cannot find the home directory; pass --user-data-dir"
	abs := t.TempDir()
	tests := map[string]struct {
		args    []string
		wantErr string
		wantDir string
	}{
		"success: an absolute profile directory": {
			args:    []string{"--user-data-dir", abs},
			wantDir: abs,
		},
		"success: an absolute profile directory with --password-env": {
			args:    []string{"--user-data-dir", abs, "--password-env", secretEnv},
			wantDir: abs,
		},
		"error: a relative profile directory": {
			args:    []string{"--user-data-dir", "profile"},
			wantErr: noHome,
		},
		"error: the default profile directory": {
			args:    nil,
			wantErr: noHome,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", "")
			if err := os.Unsetenv("HOME"); err != nil {
				t.Fatalf("Unsetenv: %v", err)
			}
			cfg, err := parseRun(tt.args)
			gotErr := ""
			if err != nil {
				gotErr = err.Error()
			}
			if gotErr != tt.wantErr {
				t.Errorf("parseRun error = %q, want %q", gotErr, tt.wantErr)
			}
			if tt.wantErr == "" && cfg.userDataDir != tt.wantDir {
				t.Errorf("profile directory = %q, want %q", cfg.userDataDir, tt.wantDir)
			}
			if tt.wantErr == "" {
				return
			}
			// The whole command prints that one line and exits with the usage
			// code before anything starts.
			var stderr bytes.Buffer
			if code := realMain(append([]string{"run"}, tt.args...), &stderr); code != exitUsage {
				t.Errorf("exit code = %d, want %d", code, exitUsage)
			}
			if want := diag.Prefix + tt.wantErr + "\n"; stderr.String() != want {
				t.Errorf("output = %q, want %q", stderr.String(), want)
			}
		})
	}
}

// TestParseRunPasswordEnvNames checks how run's arguments are parsed for the
// names of variables: a name that names --password-env in any spelling is
// refused in either form of the flag, and the command lines that the README
// gives with the flag are accepted. Only parseRun runs, which reads no
// variable that --password-env names.
func TestParseRunPasswordEnvNames(t *testing.T) {
	type parse struct {
		args     []string
		wantName string
		wantErr  error
	}
	tests := map[string]parse{
		"error: PASSWORD_ENV after the flag": {
			args:    []string{"--password-env", "PASSWORD_ENV"},
			wantErr: errPasswordEnvPlace,
		},
		"error: PASSWORD_ENV joined to the flag with =": {
			args:    []string{"--password-env=PASSWORD_ENV"},
			wantErr: errPasswordEnvPlace,
		},
		"error: a name that holds the words in another case, after the flag": {
			args:    []string{"--password-env", "MY_Password_Env_2"},
			wantErr: errPasswordEnvPlace,
		},
		"success: a name that holds the two words with another word between them": {
			args:     []string{"--password-env", "PASSWORD_OF_ENV"},
			wantName: "PASSWORD_OF_ENV",
		},
	}
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("reading the README: %v", err)
	}
	lines := 0
	for line := range strings.Lines(string(readme)) {
		_, rest, ok := strings.Cut(line, "gcloud-login run ")
		if !ok || !strings.Contains(rest, "--password-env") {
			continue
		}
		// The shell line may go on after the run, as `; unset NAME` does.
		rest, _, _ = strings.Cut(rest, ";")
		args := strings.Fields(rest)
		i := slices.Index(args, "--password-env")
		if i < 0 || i+1 >= len(args) {
			t.Fatalf("a command line of the README does not give --password-env NAME: %q", rest)
		}
		lines++
		tests[fmt.Sprintf("success: command line %d of the README", lines)] = parse{args: args, wantName: args[i+1]}
	}
	if lines != 2 {
		t.Errorf("the README holds %d command lines of run with --password-env, want 2", lines)
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg, err := parseRun(tt.args)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("parseRun(%q) error = %v, want %v", tt.args, err, tt.wantErr)
			}
			if err == nil && cfg.passwordEnv != tt.wantName {
				t.Errorf("parseRun(%q) took the name %q, want %q", tt.args, cfg.passwordEnv, tt.wantName)
			}
		})
	}
}

// TestRunEnv keeps runEnv in step with the code. It finds every call in the
// program's own packages that reads or sets the environment, and every field
// named Env that is set, and compares them with the table below, which names
// for each the variables of runEnv it stands for. A new access fails this test
// until it is entered here and, when the run reads or sets the variable for
// its own work or for its children, in runEnv as well.
//
// It sees only calls written as package.Function inside function bodies, and
// Env fields set by name. It cannot see an access that happens inside another
// call, such as the PATH lookup that exec.Command and exec.CommandContext make
// for a name without a slash; an access in a package-level initializer, which
// is not inside a function body; or a method call, such as cmd.Environ. Such
// an access has to be checked by reading the code.
func TestRunEnv(t *testing.T) {
	want := map[string][]string{
		"main.go openCmd os.Getenv":                     {handoff.EnvSocket},
		"main.go parseRun os.UserHomeDir":               {"HOME"},
		"main.go runCmd exec.LookPath":                  {"PATH"},
		"main.go takePassword os.Getenv":                nil, // the variable --password-env names
		"main.go takePassword os.Unsetenv":              nil, // the same
		"main.go login Env":                             {browserEnv, handoff.EnvSocket},
		"main.go listen os.Environ":                     {browserEnv, handoff.EnvSocket},
		"internal/handoff/handoff.go Listen os.TempDir": {"TMPDIR"},
	}
	calls := map[string]bool{
		"os.Getenv": true, "os.LookupEnv": true, "os.Setenv": true, "os.Unsetenv": true, "os.Clearenv": true,
		"os.Environ": true, "os.ExpandEnv": true, "os.UserHomeDir": true, "os.UserCacheDir": true,
		"os.UserConfigDir": true, "os.TempDir": true, "exec.LookPath": true,
		"syscall.Getenv": true, "syscall.Setenv": true, "syscall.Unsetenv": true, "syscall.Clearenv": true, "syscall.Environ": true,
	}
	got := map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, e fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case e.IsDir() && (strings.HasPrefix(e.Name(), ".") && path != "." || path == filepath.Join("internal", "chrometest")):
			// chrometest is imported by tests only.
			return filepath.SkipDir
		case e.IsDir() || filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go"):
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
						if pkg, ok := sel.X.(*ast.Ident); ok && calls[pkg.Name+"."+sel.Sel.Name] {
							got[path+" "+fn.Name.Name+" "+pkg.Name+"."+sel.Sel.Name] = true
						}
					}
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "Env" {
							got[path+" "+fn.Name.Name+" Env"] = true
						}
					}
				case *ast.KeyValueExpr:
					if key, ok := n.Key.(*ast.Ident); ok && key.Name == "Env" {
						got[path+" "+fn.Name.Name+" Env"] = true
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("reading the sources: %v", err)
	}
	for access := range got {
		if _, ok := want[access]; !ok {
			t.Errorf("an environment access that the table does not account for: %s", access)
		}
	}
	named := map[string]bool{}
	for access, names := range want {
		if !got[access] {
			t.Errorf("the table names an environment access that the code no longer has: %s", access)
		}
		for _, name := range names {
			named[name] = true
		}
	}
	listed := map[string]bool{}
	for _, name := range runEnv {
		listed[name] = true
	}
	if diff := gocmp.Diff(named, listed); diff != "" {
		t.Errorf("runEnv and the variables the accesses stand for differ (-accesses +runEnv):\n%s", diff)
	}
}
