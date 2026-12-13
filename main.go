// Command gcloud-login runs `gcloud auth login --update-adc` and clicks the
// account row and the consent "Allow" button for the user in a dedicated
// Chrome, over the Chrome DevTools Protocol. With --adc it runs
// `gcloud auth login` and then `gcloud auth application-default login` in
// the same Chrome, and clicks through both logins. A Chrome that the program
// starts runs headless unless --headless=false is given. 2-Step Verification pages are
// left to the user, and so is the password page unless --password-env names an
// environment variable that holds the password; with --otp-command as well,
// the program also types the code of the authenticator app.
//
// Usage:
//
//	gcloud-login run [flags] [-- gcloud args...]
//	gcloud-login open <url>
//
// `run` starts or finds the dedicated Chrome, runs gcloud with BROWSER set to
// `gcloud-login open %s`, receives the authorization URL from that process
// over a private unix socket, opens it in a new tab and drives the tab until
// gcloud exits. `open` is what gcloud's Python runs as the browser; it is not
// meant to be run by hand.
//
// All of the program's own output goes to stderr with the prefix
// "gcloud-login: "; stdout belongs to gcloud. No URL is printed except as host
// and path.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/chromedp/cdproto/target"

	"github.com/zchee/gcloud-login/internal/authurl"
	"github.com/zchee/gcloud-login/internal/chrome"
	"github.com/zchee/gcloud-login/internal/diag"
	"github.com/zchee/gcloud-login/internal/flow"
	"github.com/zchee/gcloud-login/internal/handoff"
	"github.com/zchee/gcloud-login/internal/proc"
)

const usageText = `usage:
  gcloud-login run [flags] [-- gcloud args...]   (default gcloud args: auth login --update-adc)
  gcloud-login open URL                          (run by gcloud as its browser)

flags of run:
  --account EMAIL            account to click on the chooser (default: gcloud config get-value account)
  --adc                      run gcloud auth login, then gcloud auth application-default login, in the same Chrome (takes no gcloud args after --; default: off)
  --user-data-dir DIR        profile directory of the dedicated Chrome (default: $HOME/.local/state/gcloud-login-chrome)
  --profile-directory NAME   Chrome profile inside DIR, such as "Profile 1" (default: not passed)
  --port N                   remote debugging port of the dedicated Chrome (default: 9333; 9222 is refused)
  --chrome PATH              Chrome executable (default: /Applications/Google Chrome.app/Contents/MacOS/Google Chrome)
  --gcloud PATH              gcloud executable (default: gcloud from PATH)
  --timeout DURATION         overall time limit (default: 15m)
  --login-hint               add login_hint=<account> to the authorization URL
  --headless                 start Chrome without a window (default: true; --headless=false shows the window)
  --keep-chrome              leave a Chrome this run started open (needs --headless=false)
  --otp-command CMD          on Google's authenticator code page, run CMD with /bin/sh -c and type the 6-8 digit code it prints (needs --password-env; default: off)
  --outline-dir DIR          write an outline of the structure of every sign-in page, without any page text or field value, into a new directory DIR/run-* (default: off)
  --password-env NAME        type the password held in the environment variable NAME on Google's password page (default: off)`

// Exit codes of the program itself; otherwise it exits with gcloud's code.
const (
	exitFail      = 1
	exitUsage     = 2
	exitBusy      = 2
	exitInterrupt = 130
)

const (
	handoffTimeout = 5 * time.Second
	// interruptWait is how long gcloud gets after a SIGINT before the
	// program sends one itself: the terminal sends Ctrl-C to gcloud as well.
	interruptWait = 2 * time.Second
	// interruptGrace is how long gcloud gets after the program's own SIGINT.
	interruptGrace = 3 * time.Second
	// gcloudGrace is how long gcloud gets after a SIGTERM.
	gcloudGrace = 5 * time.Second
	openerPath  = "/usr/bin/open"
	// tabUnknownLine is printed when Chrome did not answer the request to
	// create the tab: the tab may exist, so no other browser is opened.
	tabUnknownLine = "Chrome did not answer the request to open the login tab; a tab may exist there, so no other browser is opened: finish the login in Chrome, or open the URL gcloud printed"
	// tabUnknownHeadlessLine is tabUnknownLine for a headless Chrome, whose
	// tab nobody can see.
	tabUnknownHeadlessLine = "Chrome did not answer the request to open the login tab; a tab may exist there, so no other browser is opened: Chrome runs headless, so open the URL gcloud printed in a browser yourself"
	// headlessAbortLine is printed when the login needs the human in a
	// headless Chrome, which has no window to act in.
	headlessAbortLine = "the login needs you in the browser, but Chrome runs headless; login aborted: rerun with --headless=false"
)

var defaultGcloudArgs = []string{"auth", "login", "--update-adc"}

// login is one gcloud command of a run.
type login struct {
	args []string
	// clientID is the OAuth client whose authorization URL the command opens,
	// as authurl reports it; empty when the URL may be of either client the
	// guard accepts, as for gcloud arguments the user passed.
	clientID string
	// name names the command in the run's lines when the run has more than
	// one login. It never holds an argument the user passed.
	name string
}

// adcLogins are the logins of a run with --adc. The CLI's own login goes
// first and without --update-adc, so that the file of the application default
// credentials is written once, by the second login, with the client that
// `gcloud auth application-default login` asks for. The second command takes
// no account argument: with one, gcloud keeps credentials it still holds for
// the account instead of logging in, and puts login_hint into the URL, which
// the guard refuses.
var adcLogins = []login{
	{args: []string{"auth", "login"}, clientID: authurl.ClientID, name: "gcloud auth login"},
	{args: []string{"auth", "application-default", "login"}, clientID: authurl.ADCClientID, name: "gcloud auth application-default login"},
}

// logins returns the gcloud commands the run executes, in order.
func (c runConfig) logins() []login {
	if c.adc {
		return adcLogins
	}
	l := login{args: c.gcloudArgs}
	if slices.Equal(c.gcloudArgs, defaultGcloudArgs) {
		l.clientID = authurl.ClientID
	}
	return []login{l}
}

func main() {
	// net/http's transport and chromedp's default logger write through the
	// standard logger, with text that can quote a URL.
	log.SetOutput(io.Discard)
	os.Exit(realMain(os.Args[1:], os.Stderr))
}

// realMain runs a subcommand and returns the exit code. The program's own
// lines go to stderr.
func realMain(args []string, stderr io.Writer) int {
	p := diag.NewPrinter(stderr)
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "run":
		return runCmd(args[1:], p, stderr)
	case "open":
		return openCmd(args[1:], p)
	}
	usage(stderr)
	return exitUsage
}

// usage prints the fixed usage text. The flag package's own messages quote
// the offending argument, so they are discarded and this text is printed
// instead.
func usage(w io.Writer) {
	_, _ = io.WriteString(w, usageText+"\n")
}

// openCmd hands the URL to the run process. Every failure exits 1 with a
// fixed line, so that gcloud's Python opens the default browser instead.
func openCmd(args []string, p *diag.Printer) int {
	if len(args) != 1 {
		p.Say("open: expected exactly one URL; the default browser takes over")
		return exitFail
	}
	raw := args[0]
	if _, err := authurl.Parse(raw); err != nil {
		p.Say("open: refused the URL: %s; the default browser takes over", err.Error())
		return exitFail
	}
	path := os.Getenv(handoff.EnvSocket)
	if path == "" {
		p.Say("open: %s is not set; the default browser takes over", handoff.EnvSocket)
		return exitFail
	}
	ctx, cancel := context.WithTimeout(context.Background(), handoffTimeout)
	defer cancel()
	if err := handoff.Send(ctx, path, raw); err != nil {
		p.Say("open: the hand-off to gcloud-login run failed%s; the default browser takes over", diag.Describe(err))
		return exitFail
	}
	return 0
}

// runConfig holds the resolved flags of run.
type runConfig struct {
	account     string
	userDataDir string
	profileDir  string
	port        int
	chromeBin   string
	gcloud      string
	timeout     time.Duration
	loginHint   bool
	keepChrome  bool
	// adc runs adcLogins in place of gcloudArgs.
	adc bool
	// headless starts Chrome without a window; it does not change a Chrome
	// that already runs.
	headless bool
	// outlineDir is the directory that receives the page outlines; empty
	// when --outline-dir is not given.
	outlineDir string
	// otpCommand prints a one-time code of the authenticator app; empty
	// when --otp-command is not given.
	otpCommand string
	gcloudArgs []string
	// passwordEnv names the environment variable that holds the password; it
	// is empty when --password-env is not given.
	passwordEnv string
}

// errUsage reports a command line the flag package refused.
var errUsage = errors.New("usage")

// Refusals of --password-env. No text repeats a value of the command line,
// which may be the password itself passed by mistake.
var (
	// errPasswordEnvName reports a value that is not a plain environment
	// variable name.
	errPasswordEnvName = errors.New("--password-env takes the name of an environment variable (letters, digits and _, not starting with a digit), not the password")
	// errPasswordEnvPlace reports an argument that names the flag, in the
	// spelling namesFlag accepts, but that the flag package did not take as
	// the flag: the flag among the arguments that go to gcloud, where flag
	// parsing has stopped, the flag taken as the value of another flag, a
	// mistyped dash, case or separator, or any other argument that contains
	// the name. The run would neither read nor remove the variable, and every
	// child would inherit it. It also reports a variable name that names the
	// flag, which the count of arguments misses when it is joined to the flag
	// with =.
	errPasswordEnvPlace = errors.New("--password-env must be a flag of run on its own, before gcloud's arguments and before --, and no other argument, not even the variable's name, may contain password-env in any case or with any separator")
	// errPasswordEnvTwice reports the flag given more than once.
	errPasswordEnvTwice = errors.New("--password-env may be given only once")
	// errPasswordEnvRunEnv reports a name in runEnv.
	errPasswordEnvRunEnv = errors.New("--password-env names a variable that the run itself uses (" + strings.Join(runEnv, ", ") + "); keep the password in a variable of its own")
)

// checkPasswordEnv checks --password-env: name is its last value, given the
// number of times the flag package took it as the flag, and args all the
// arguments of run. Every argument that names the flag, as namesFlag decides,
// must be one that the flag package took as the flag, and the name of the
// variable must not name the flag either; errPasswordEnvPlace lists the cases
// this one rule covers. It returns nil when no argument names the flag.
func checkPasswordEnv(name string, given int, args []string) error {
	named := 0
	for _, arg := range args {
		if namesFlag(arg) {
			named++
		}
	}
	switch {
	case named != given:
		return errPasswordEnvPlace
	case given > 1:
		return errPasswordEnvTwice
	case given == 0:
		return nil
	case namesFlag(name):
		// --password-env=NAME is one argument, counted once above, so a name
		// that names the flag would pass the count in that form only.
		return errPasswordEnvPlace
	case !envName(name):
		return errPasswordEnvName
	case slices.Contains(runEnv, name):
		return errPasswordEnvRunEnv
	}
	return nil
}

// namesFlag reports whether arg names --password-env in any spelling: after
// reading every full-width character (U+FF01 to U+FF5E, which a Japanese,
// Chinese or Korean input method types) as its ASCII counterpart,
// lower-casing it and dropping every character other than the letters a-z and
// the digits, it contains "passwordenv". So a wrong case, an underscore,
// another hyphen between the words or full-width characters count as well as
// the flag's own spelling.
func namesFlag(arg string) bool {
	folded := strings.Map(func(r rune) rune {
		if '\uff01' <= r && r <= '\uff5e' {
			r -= 0xfee0
		}
		r = unicode.ToLower(r)
		if 'a' <= r && r <= 'z' || '0' <= r && r <= '9' {
			return r
		}
		return -1
	}, arg)
	return strings.Contains(folded, "passwordenv")
}

// envName reports whether name is a plain environment variable name: ASCII
// letters, digits and underscores, not starting with a digit.
func envName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		switch c := name[i]; {
		case c == '_', 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
		case '0' <= c && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// parseRun parses the flags of run. It prints nothing.
func parseRun(args []string) (runConfig, error) {
	var cfg runConfig
	home, err := os.UserHomeDir()
	if err != nil {
		// A relative --user-data-dir is then refused below.
		home = ""
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&cfg.account, "account", "", "")
	fs.StringVar(&cfg.userDataDir, "user-data-dir", filepath.Join(home, ".local", "state", "gcloud-login-chrome"), "")
	fs.StringVar(&cfg.profileDir, "profile-directory", "", "")
	fs.IntVar(&cfg.port, "port", 9333, "")
	fs.StringVar(&cfg.chromeBin, "chrome", chrome.DefaultBinary, "")
	fs.StringVar(&cfg.gcloud, "gcloud", "gcloud", "")
	fs.DurationVar(&cfg.timeout, "timeout", 15*time.Minute, "")
	fs.BoolVar(&cfg.loginHint, "login-hint", false, "")
	fs.BoolVar(&cfg.keepChrome, "keep-chrome", false, "")
	fs.BoolVar(&cfg.adc, "adc", false, "")
	fs.BoolVar(&cfg.headless, "headless", true, "")
	fs.StringVar(&cfg.outlineDir, "outline-dir", "", "")
	fs.StringVar(&cfg.otpCommand, "otp-command", "", "")
	// Every occurrence is counted, so that a repeated flag and one given with
	// an empty name are refused, whatever the values are, and so that the
	// count can be compared with the arguments that name the flag.
	passwordEnvs := 0
	fs.Func("password-env", "", func(name string) error {
		passwordEnvs++
		cfg.passwordEnv = name
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return cfg, errUsage
	}
	if err := checkPasswordEnv(cfg.passwordEnv, passwordEnvs, args); err != nil {
		return cfg, err
	}
	cfg.gcloudArgs = fs.Args()
	if cfg.adc && len(cfg.gcloudArgs) > 0 {
		// The two commands of --adc are fixed: each one's URL is checked
		// against the client that command asks for.
		return cfg, errors.New("--adc runs gcloud auth login and gcloud auth application-default login itself and takes no gcloud arguments")
	}
	if len(cfg.gcloudArgs) == 0 {
		cfg.gcloudArgs = defaultGcloudArgs
	}
	if cfg.timeout <= 0 {
		return cfg, errors.New("--timeout must be positive")
	}
	if cfg.keepChrome && cfg.headless {
		// A headless Chrome left running keeps a debug port open on the
		// signed-in profile, with no window that shows it or quits it.
		return cfg, errors.New("--keep-chrome needs --headless=false: a headless Chrome left running would keep the debug port of the signed-in profile open with no window")
	}
	if home == "" && !filepath.IsAbs(cfg.userDataDir) {
		return cfg, errors.New("cannot find the home directory; pass --user-data-dir")
	}
	abs, err := filepath.Abs(cfg.userDataDir)
	if err != nil {
		return cfg, fmt.Errorf("--user-data-dir: %w", err)
	}
	cfg.userDataDir = abs
	return cfg, nil
}

// run is the state of one `gcloud-login run`. The fields from tabID to lost,
// except password, describe the current login; nextLogin clears them before
// the next one.
type run struct {
	cfg     runConfig
	p       *diag.Printer
	browser *chrome.Browser
	// browserValue is the BROWSER value that makes gcloud run this program's
	// open side; prepare sets it before it finds Chrome.
	browserValue string
	tabID        target.ID
	// tabUnknown is true when the tab creation got no answer, so a tab may
	// exist although tabID is empty.
	tabUnknown bool
	tab        *flow.Tab
	result     flow.Result
	// password is held from the start of the run until openTab hands it to
	// the driver of the first login tab; a later login gets none.
	password string
	// tabLost is true when the run was aborted because the tab or the
	// browser connection was lost.
	tabLost bool
	// headless is true when the Chrome in use runs without a window, as its
	// command line says; it is unset until prepare found that Chrome.
	headless bool
	// outlines counts the page outlines written, and outlineFailed is set
	// once a write failed and was reported.
	outlines      atomic.Int32
	outlineFailed atomic.Bool
	// outlineOnce creates outlineRun, this run's own directory of outlines,
	// or sets outlineErr.
	outlineOnce sync.Once
	outlineRun  string
	outlineErr  error
	// reached is set once the tab was seen at gcloud's listener or success
	// page.
	reached atomic.Bool
	// openURL opens a URL in the system default browser.
	openURL func(ctx context.Context, rawURL string) error
	// attachTab attaches to the tab this run created.
	attachTab func(ctx, bctx context.Context, id target.ID) (*flow.Tab, error)
	// closeStarted closes a Chrome this run started when prepare fails after
	// it; tests replace it to make the close fail.
	closeStarted func(ctx context.Context, b *chrome.Browser) (bool, error)

	// live is held while the run context is ended and while a process that
	// must not outlive the run is checked and started; see startIfLive.
	live sync.Mutex
	// work counts the goroutines that open, watch and drive the tab.
	work sync.WaitGroup
	// driven receives the driver's result, and lost a value when the tab
	// or the browser connection is lost; each gets at most one.
	driven chan flow.Result
	lost   chan struct{}
}

// newRun returns the state of a run with the production opener, attach and
// close.
func newRun(cfg runConfig, p *diag.Printer) *run {
	closeStarted := func(ctx context.Context, b *chrome.Browser) (bool, error) {
		graceful, _, err := b.Close(ctx)
		return graceful, err
	}
	r := &run{cfg: cfg, p: p, attachTab: flow.AttachTab, closeStarted: closeStarted, driven: make(chan flow.Result, 1), lost: make(chan struct{}, 1)}
	r.openURL = r.openDefault
	return r
}

// end ends the run context with cancel while it holds live, so that it cannot
// fall between the check and the start in startIfLive.
func (r *run) end(cancel context.CancelFunc) {
	r.live.Lock()
	defer r.live.Unlock()
	cancel()
}

// startIfLive starts cmd unless ctx has ended. The check and the start hold
// live, the lock under which end cancels the run context, so that nothing is
// started once that cancellation has happened. The lock orders the start
// against the cancellation only: a signal that has arrived, or a gcloud that
// has exited, but whose cancellation has not run yet, does not stop a start.
func (r *run) startIfLive(ctx context.Context, cmd *exec.Cmd) error {
	r.live.Lock()
	defer r.live.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return cmd.Start()
}

func runCmd(args []string, p *diag.Printer, stderr io.Writer) int {
	cfg, err := parseRun(args)
	if err != nil {
		if errors.Is(err, errUsage) {
			usage(stderr)
		} else {
			p.Say("%s", err.Error())
		}
		return exitUsage
	}
	password, code := takePassword(cfg.passwordEnv, p)
	if code != 0 {
		return code
	}
	if err := chrome.CheckPort(cfg.port); err != nil {
		p.Say("%s", err.Error())
		return exitUsage
	}
	gcloudPath, err := exec.LookPath(cfg.gcloud)
	if err != nil {
		p.Say("cannot find gcloud: %v", err)
		return exitFail
	}
	lock, held, err := lockProfile(cfg.userDataDir)
	switch {
	case held:
		p.Say("another gcloud-login run is using this profile")
		return exitBusy
	case errors.Is(err, errLockNotFile):
		p.Say("%s", err.Error())
		return exitUsage
	case err != nil:
		p.Say("%s", err.Error())
		return exitFail
	}
	defer func() { _ = lock.Close() }()

	// The first signal ends ctx; the run then cleans up instead of dying.
	// Every later signal is taken and ignored until the cleanup is over, so
	// that a second Ctrl-C cannot cut it short.
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	tctx, tcancel := context.WithTimeout(context.Background(), cfg.timeout)
	defer tcancel()
	ctx, cancel := context.WithCancel(tctx)
	defer cancel()
	r := newRun(cfg, p)
	r.password = password
	var got os.Signal
	sigSeen := make(chan struct{})
	sigDone := make(chan struct{})
	defer close(sigDone)
	go func() {
		for first := true; ; first = false {
			select {
			case s := <-sigCh:
				if first {
					got = s
					close(sigSeen)
					r.end(cancel)
				}
			case <-sigDone:
				return
			}
		}
	}()
	signalled := func() bool {
		select {
		case <-sigSeen:
			return true
		default:
			return false
		}
	}

	if r.cfg.account == "" {
		r.cfg.account = configuredAccount(ctx, gcloudPath)
		switch {
		case signalled():
			p.Say("interrupted")
			return exitInterrupt
		case ctx.Err() != nil:
			p.Say("timeout after %s", cfg.timeout)
			return exitFail
		}
	}
	if err := flow.ValidAccount(r.cfg.account); err != nil {
		p.Say("the account is empty or not a plain email address; pass --account")
		return exitUsage
	}
	return r.execute(ctx, gcloudPath, signalled, func() os.Signal { return got })
}

// takePassword reads the variable named name and removes it from this
// process's environment, so that no child process of the run inherits it: the
// account lookup, Chrome, lsof and ps, gcloud with `gcloud-login open`, and the
// system opener all start later and take this process's environment as it is
// then. The variable is removed whatever it holds. It returns the password, or
// a non-zero exit code after one fixed line when the variable cannot be used.
// An empty name means that --password-env was not given; nothing is read then.
func takePassword(name string, p *diag.Printer) (string, int) {
	if name == "" {
		return "", 0
	}
	password := os.Getenv(name)
	if err := os.Unsetenv(name); err != nil {
		// A failed system call, not a command line to correct: exit code 1,
		// as for the other failures of the system the run depends on.
		p.Say("cannot remove the variable named by --password-env from the environment%s; nothing was started", diag.Describe(err))
		return "", exitFail
	}
	switch {
	case password == "":
		p.Say("the variable named by --password-env is unset or empty; nothing was started")
		return "", exitUsage
	case !utf8.ValidString(password):
		// The DevTools message that carries the text must be valid UTF-8.
		p.Say("the variable named by --password-env does not hold valid UTF-8; nothing was started")
		return "", exitUsage
	}
	return password, 0
}

// errLockNotFile reports a profile lock path that holds a symbolic link or
// anything else that is not a regular file.
var errLockNotFile = errors.New("the profile lock is a symbolic link or not a regular file; remove it")

// lockProfile takes an exclusive advisory lock on <userDataDir>.lock without
// waiting, so that one run at a time uses the profile. The lock file lies next
// to the profile directory, never inside it, where only Chrome's own files
// belong. The returned file holds the lock until it is closed or the process
// exits. held is true when another process holds the lock.
//
// The lock path is derived from the real path of the directory, or of its
// parent while the directory does not exist yet, so that every spelling of one
// directory (through a symbolic link, with a trailing slash or a ".."
// segment) contends for the same lock. The lock file itself is never followed
// if it is a symbolic link, and must be a regular file.
func lockProfile(userDataDir string) (f *os.File, held bool, err error) {
	dir := filepath.Clean(userDataDir)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return nil, false, diag.Wrap("cannot create the directory of the profile lock", err)
	}
	canon, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, os.ErrNotExist) {
		var parent string
		if parent, err = filepath.EvalSymlinks(filepath.Dir(dir)); err == nil {
			canon = filepath.Join(parent, filepath.Base(dir))
		}
	}
	if err != nil {
		return nil, false, diag.Wrap("cannot resolve the profile directory", err)
	}
	// O_NONBLOCK keeps a FIFO planted at the path from blocking the open; the
	// type check below refuses it.
	f, err = os.OpenFile(canon+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	switch {
	case errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.EISDIR):
		return nil, false, errLockNotFile
	case err != nil:
		return nil, false, diag.Wrap("cannot open the profile lock", err)
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, false, errLockNotFile
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, true, nil
		}
		return nil, false, diag.Wrap("cannot lock the profile", err)
	}
	return f, false, nil
}

// configuredAccount returns the trimmed output of
// `gcloud config get-value account`, or "" when it fails.
func configuredAccount(ctx context.Context, gcloudPath string) string {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, gcloudPath, "config", "get-value", "account").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// execute prepares Chrome and runs the logins of the run one after the other
// in it. A login follows only one that gcloud ended with exit code 0, and the
// run ends with the code of the last login it ran. Each login gets its own
// summary line; the line of the last one tells what became of Chrome.
func (r *run) execute(ctx context.Context, gcloudPath string, signalled func() bool, sig func() os.Signal) int {
	r.prepare(ctx)
	logins := r.cfg.logins()
	for i, l := range logins {
		if len(logins) > 1 {
			r.p.Say("login %d of %d: %s", i+1, len(logins), l.name)
		}
		code, gcloudCode, after := r.login(ctx, gcloudPath, l, signalled, sig)
		if gcloudCode != 0 || i == len(logins)-1 {
			r.summary(r.chromeStep(gcloudCode))
			if after != "" {
				r.p.Say("%s", after)
			}
			return code
		}
		r.summary(r.betweenLogins())
		r.nextLogin()
	}
	// Every iteration returns at the last login.
	return exitFail
}

// login runs one gcloud command with the hand-off to this run, drives the tab
// of the URL it hands over, and returns the run's exit code together with
// gcloud's own exit code, which is -1 when the login did not end with gcloud's
// exit. It prints why a login ended early, but not the summary; a line that
// belongs after the summary is returned as after.
func (r *run) login(ctx context.Context, gcloudPath string, l login, signalled func() bool, sig func() os.Signal) (code, gcloudCode int, after string) {
	env, urlCh, closeSrv := r.listen(ctx, l)
	defer closeSrv()

	cmd := exec.Command(gcloudPath, l.args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = env
	// gcloud stays in this program's process group, the terminal's foreground
	// group: it reads the terminal, and the terminal sends it Ctrl-C itself.
	// It is watched for its exit without being reaped, so that its id stays
	// its own while stopChild may still signal it.
	gcloud, err := r.startGcloud(ctx, cmd)
	switch {
	case err == nil:
	case ctx.Err() != nil && signalled():
		return exitInterrupt, -1, "interrupted"
	case ctx.Err() != nil:
		return exitFail, -1, "timeout before gcloud started"
	default:
		r.p.Say("cannot start gcloud: %v", err)
		return exitFail, -1, ""
	}
	// wctx ends on a signal, at the overall deadline and when gcloud exits;
	// the tab work runs on it. It ends in the same goroutine that sees gcloud
	// exit, right after the exit, so that nothing the run starts later sees
	// gcloud as still running.
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	gcloudDone := make(chan struct{})
	go func() {
		<-gcloud.Exited()
		r.end(wcancel)
		close(gcloudDone)
	}()
	// A run that is cut short stops gcloud from here, at once and beside the
	// tab work, so that no DevTools call in flight delays the signal to
	// gcloud. This is the only place that signals gcloud.
	abort := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-gcloudDone:
			return
		case <-ctx.Done():
		case <-abort:
		}
		s := os.Signal(syscall.SIGTERM)
		if signalled() {
			s = sig()
		}
		stopChild(gcloud, gcloudDone, s)
	}()

	lost, stuck := false, false
wait:
	for {
		select {
		case <-gcloudDone:
			break wait
		case <-ctx.Done():
			break wait
		case u := <-urlCh:
			r.work.Go(func() { r.openTab(wctx, u) })
		case res := <-r.driven:
			// The driver is done with the tab; gcloud may still be waiting.
			r.result = res
			// In a headless Chrome nobody can finish what the driver handed
			// over, so gcloud is stopped instead of waiting for the timeout.
			// A hand-over that the end of the run caused is not one: the
			// end itself (gcloud's exit, a signal, the timeout) decides.
			if r.headless && res.HandedOver && !res.Done && !r.reached.Load() && wctx.Err() == nil {
				stuck = true
				break wait
			}
		case <-r.lost:
			lost = true
			break wait
		}
	}
	switch {
	case lost:
		r.tabLost = true
		r.p.Say("the login tab was closed; login aborted")
		close(abort)
	case stuck:
		r.p.Say("%s", headlessAbortLine)
		close(abort)
	}
	wcancel()
	r.work.Wait()
	select {
	case res := <-r.driven:
		r.result = res
	default:
	}
	if !lost {
		r.noteLateLoss()
	}
	if r.tab != nil {
		r.tab.Detach()
	}
	<-stopped
	// stopChild has returned, so gcloud gets no more signals: it is reaped
	// here, once, and only here.
	state := gcloud.Reap()
	if err := gcloud.Err(); err != nil {
		// gcloud was killed when its exit could no longer be watched; without
		// this line the run would end with exit code 1 and no reason.
		r.p.Say("lost the watch on gcloud's exit, so gcloud was killed%s", diag.Describe(err))
	}

	// gcloudCode is set only when the run ended with gcloud's exit.
	code, gcloudCode = exitFail, -1
	switch {
	case lost, stuck:
	case signalled():
		r.p.Say("interrupted")
		code = exitInterrupt
	case ctx.Err() != nil:
		r.p.Say("timeout after %s", r.cfg.timeout)
	default:
		if code = state.ExitCode(); code < 0 {
			code = exitFail
		}
		gcloudCode = code
	}
	return code, gcloudCode, ""
}

// startGcloud starts gcloud unless ctx has ended, whether that happened while
// Chrome was prepared or while an earlier login ended. Like startIfLive, the
// check and the start hold live, so that a signal whose cancellation has run
// never meets a gcloud started after it, which the terminal's Ctrl-C did not
// reach.
func (r *run) startGcloud(ctx context.Context, cmd *exec.Cmd) (*proc.Child, error) {
	r.live.Lock()
	defer r.live.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return proc.StartChild(cmd)
}

// noteLateLoss reads a loss of the tab that was reported while the wait loop
// took gcloud's exit or the end of the run instead, so that the summary does
// not call a closed tab open. It does not change the exit code. It must run
// after r.work is done, when nothing sends on r.lost any more.
func (r *run) noteLateLoss() {
	select {
	case <-r.lost:
		r.tabLost = true
	default:
	}
}

// browserHeadless reports whether the Chrome in use has no window, so that
// nobody can act in its tab. Tests replace it: the Chrome of a test always
// runs headless, and the run's behaviour with a window is tested on it too.
var browserHeadless = (*chrome.Browser).Headless

// browserEnv names the variable through which gcloud finds its browser.
const browserEnv = "BROWSER"

// runEnv names the environment variables that the run reads or sets for its
// own work or for its children. --password-env must not name one of them: the
// run removes the named variable from its environment, so the run itself or a
// child would go without it, and for the two it sets for gcloud, gcloud would
// get the run's value. The test of this list fails when the code gains an
// environment access it does not account for.
//   - PATH: exec.LookPath finds gcloud in runCmd.
//   - HOME: os.UserHomeDir gives the default profile directory in parseRun.
//   - TMPDIR: os.TempDir gives the directory of the hand-off socket in
//     handoff.Listen.
//   - BROWSER and handoff.EnvSocket: prepare sets them for gcloud, and the
//     open side that gcloud starts reads the socket path from the latter.
var runEnv = []string{"PATH", "HOME", "TMPDIR", browserEnv, handoff.EnvSocket}

// fallback prints why gcloud logs in without this run's browser, unless the
// run has ended.
func (r *run) fallback(ctx context.Context, reason string) {
	if ctx.Err() == nil {
		r.p.Say("%s; gcloud will use its configured browser", reason)
	}
}

// prepare finds or starts Chrome, once for all the logins of the run. When
// anything fails it prints why and leaves r.browser nil, so that every login
// runs gcloud with its configured browser.
func (r *run) prepare(ctx context.Context) {
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		r.fallback(ctx, fmt.Sprintf("cannot find the program path: %v", err))
		return
	}
	browserValue, err := chrome.BrowserValue(self)
	if err != nil {
		r.fallback(ctx, err.Error())
		return
	}
	r.browserValue = browserValue

	b, err := chrome.Ensure(ctx, chrome.Config{
		Binary:           r.cfg.chromeBin,
		UserDataDir:      r.cfg.userDataDir,
		ProfileDirectory: r.cfg.profileDir,
		Port:             r.cfg.port,
		Logf:             func(format string) { r.p.Say("chromedp: %s", format) },
		Headless:         r.cfg.headless,
	})
	if err != nil {
		r.fallback(ctx, "Chrome not used: "+err.Error())
		return
	}
	r.browser = b
	r.headless = browserHeadless(b)
	mode := "with a window"
	if r.headless {
		mode = "headless"
	}
	if b.Started() {
		r.p.Say("started the dedicated Chrome on port %d (%s)", r.cfg.port, mode)
		if r.cfg.keepChrome && r.headless {
			// The flags asked for a window, but the executable started a
			// headless Chrome: a wrapper given as --chrome can add switches.
			r.p.Say("--keep-chrome ignored: the started Chrome runs headless, so it is closed at the end of the run")
		}
	} else {
		r.p.Say("using the dedicated Chrome that runs on port %d (%s)", r.cfg.port, mode)
		if r.password != "" {
			// The password goes only into a Chrome this run started, which
			// the run knows by its process id. A Chrome that was already
			// listening is known only by what it reports about itself, and a
			// process that took the port first would receive the password.
			// The process id check sees only the listeners that lsof, run as
			// the owner, can list: a listener of another local account on the
			// loopback address is not visible to it.
			r.password = ""
			r.p.Say("password: not typed: Chrome was already running; the password is typed only into a Chrome this run started")
		}
	}

	if r.headless && !b.HeadfulUserAgent() {
		r.p.Say("the headless Chrome reports itself as HeadlessChrome, so Google serves it the lite sign-in pages without 2-Step Verification, and gcloud may ask to confirm that login again; if it was already running, quit it before the next run")
	}
}

// errOtherClient reports a URL of the other OAuth client than the one the
// login's gcloud command asks for.
var errOtherClient = errors.New("its client_id is not the one this gcloud command asks for")

// listen opens the hand-off socket of one login: each gcloud command hands its
// URL over through a socket of its own, which takes one URL. It returns the
// environment for gcloud and the channel of guarded URLs, which accepts only a
// URL of the client the login asks for. Without a browser, or when the socket
// cannot be opened, it returns the plain environment and no channel, so that
// gcloud logs in through its configured browser; a failed socket also undoes
// the browser as prepare would, so that later logins run plain as well.
func (r *run) listen(ctx context.Context, l login) (env []string, urls chan *authurl.URL, closeSrv func()) {
	// Without the override gcloud sees the user's own environment, including
	// any BROWSER the user set.
	plain := withoutKeys(os.Environ(), handoff.EnvSocket)
	closeSrv = func() {}
	switch {
	case r.browser == nil:
		return plain, nil, closeSrv
	case r.browser.Ended() || r.browser.Context().Err() != nil:
		// The Chrome of an earlier login exited, or its DevTools connection
		// ended: no tab could be opened for this login.
		r.fallback(ctx, "Chrome is gone")
		return plain, nil, closeSrv
	}
	srv, err := handoff.Listen()
	if err != nil {
		r.releaseBrowser()
		r.fallback(ctx, "cannot open the hand-off socket: "+err.Error())
		return plain, nil, closeSrv
	}
	urls = make(chan *authurl.URL, 1)
	go func() {
		_ = srv.Serve(func(raw string) func() {
			// This guard is the one that counts: the URL came through a
			// socket, not from the parent's own process.
			u, err := authurl.Parse(raw)
			if err == nil && l.clientID != "" && u.ClientID() != l.clientID {
				err = errOtherClient
			}
			if err != nil {
				r.p.Say("refused the URL from gcloud: %s; gcloud falls back to the default browser", err.Error())
				return nil
			}
			// Serve runs this only after the acknowledgement was written,
			// and at most once, so the send never blocks.
			return func() { urls <- u }
		})
	}()
	closeSrv = func() { _ = srv.Close() }
	env = append(withoutKeys(plain, browserEnv), browserEnv+"="+r.browserValue, handoff.EnvSocket+"="+srv.Path())
	return env, urls, closeSrv
}

// betweenLogins ends the current login when another one follows, after gcloud
// exited with code 0, and returns the Chrome part of the login's summary.
// Chrome stays for the next login. The login tab is closed as chromeStep closes
// the tab of a Chrome that was already running at the end of a run: when it
// reached gcloud's listener or Chrome runs headless, so that nobody can use it;
// otherwise it stays open, for the human to see where the login stopped.
func (r *run) betweenLogins() string {
	const kept = "kept for the next login"
	switch {
	case r.browser == nil:
		return "not used"
	case r.tabID == "" && r.tabUnknown:
		return kept + "; a tab may be open"
	case r.tabID == "":
		return kept + "; no tab opened"
	case r.tabLost && !r.headless:
		return kept + "; the login tab was closed"
	case !r.reached.Load() && !r.headless:
		return kept + "; tab left open"
	}
	if err := r.browser.CloseTab(context.Background(), r.tabID); err != nil {
		return kept + "; " + err.Error()
	}
	return kept + "; tab closed"
}

// nextLogin clears what the run holds about the login that ended, so that the
// next login starts as the first one did: no tab, no driver result, and no
// tab seen at gcloud's listener, which would otherwise keep a headless run
// waiting on a hand-over until the timeout. It must run after the login's
// goroutines are done, when nothing sends on driven or lost any more. The
// password is left as it is: openTab takes it for the first URL the run
// accepts, whether or not a tab is then opened for it, and keeps no copy, so a
// later login gets it only when no earlier login had its URL accepted.
func (r *run) nextLogin() {
	r.tabID, r.tabUnknown, r.tab, r.tabLost = "", false, nil, false
	r.result = flow.Result{}
	r.reached.Store(false)
	r.driven = make(chan flow.Result, 1)
	r.lost = make(chan struct{}, 1)
}

// releaseBrowser undoes the Chrome part of prepare when a later step of prepare
// fails: a Chrome this run started is closed, a running one is left alone. A
// failed close is printed, with the cause described as the summary describes
// it.
func (r *run) releaseBrowser() {
	if r.browser == nil {
		return
	}
	if r.browser.Started() {
		if _, err := r.closeStarted(context.Background(), r.browser); err != nil {
			r.p.Say("closing the started Chrome failed%s", diag.Describe(err))
		}
	} else {
		r.browser.Release()
	}
	r.browser = nil
}

// openTab opens the guarded URL in a new tab, watches the tab and starts the
// driver on it; ctx ends on a signal, at the overall deadline and when gcloud
// exits. Only when Chrome answered that it created no tab, and ctx has not
// ended, is the URL opened in the system default browser instead. Without an
// answer a tab may exist, and after ctx ended nothing new is started.
//
// From the moment the tab id is known until ctx ends, the tab is watched
// whether or not the driver gets to it, and its loss is sent on r.lost. The
// watch and the driver run in r.work.
func (r *run) openTab(ctx context.Context, u *authurl.URL) {
	// Only the driver gets the password: the run lets go of its own reference
	// here, whatever happens to the tab, and Watch runs on a Config without
	// it.
	password := r.password
	r.password = ""
	if ctx.Err() != nil {
		return
	}
	if r.cfg.loginHint {
		u = u.WithLoginHint(r.cfg.account)
	}
	r.p.Say("received the login URL (%s)", u.Redacted())
	bctx := r.browser.Context()
	id, answered, err := flow.CreateTab(ctx, bctx, u.String())
	switch {
	case err == nil:
	case !answered:
		r.tabUnknown = true
		if r.headless {
			r.p.Say("%s", tabUnknownHeadlessLine)
		} else {
			r.p.Say("%s", tabUnknownLine)
		}
		return
	case ctx.Err() != nil:
		r.p.Say("%s", err.Error())
		return
	default:
		r.p.Say("%s; opening the login in the system default browser", err.Error())
		if err := r.openURL(ctx, u.String()); err != nil && ctx.Err() == nil {
			r.p.Say("cannot open the system default browser%s; copy the URL gcloud printed", diag.Describe(err))
		}
		return
	}
	r.tabID = id
	cfg := flow.Config{
		ExpectHost:   flow.GoogleHost,
		RedirectHost: u.RedirectHost(),
		Account:      r.cfg.account,
		Say:          r.p.Say,
		Reached:      &r.reached,
		Headless:     r.headless,
	}
	if r.cfg.outlineDir != "" {
		cfg.Outline = r.writeOutline
	}
	r.work.Go(func() {
		if flow.Watch(ctx, bctx, id, cfg) {
			r.lost <- struct{}{}
		}
	})
	tab, err := r.attachTab(ctx, bctx, id)
	if err != nil {
		// The tab exists and shows the login; opening the URL elsewhere
		// would start a second login for the same request.
		if r.headless {
			r.p.Say("%s", err.Error())
			r.driven <- flow.Result{HandedOver: true}
			return
		}
		r.p.Say("%s; finish in the Chrome tab", err.Error())
		if err := flow.ActivateTab(ctx, bctx, id); err != nil {
			r.p.Say("%s", err.Error())
		}
		return
	}
	r.tab = tab
	dcfg := cfg
	dcfg.Password = password
	if r.cfg.otpCommand != "" && password != "" {
		dcfg.OTP = r.readOTP
	}
	d, err := flow.NewDriver(dcfg, tab)
	if err != nil {
		if r.headless {
			r.p.Say("%s", err.Error())
			r.driven <- flow.Result{HandedOver: true}
			return
		}
		r.p.Say("%s; finish in the Chrome tab", err.Error())
		return
	}
	r.work.Go(func() { r.driven <- d.Run(ctx) })
}

// otpCode is the form of a one-time code of an authenticator app.
var otpCode = regexp.MustCompile(`^[0-9]{6,8}$`)

// readOTP runs the --otp-command with /bin/sh -c and returns the code it
// printed, without a trailing newline. The command gets no input, its
// errors are not shown, and it is ended after 30s. Neither the code nor
// anything else the command printed is ever printed: an output that is not a
// code of 6 to 8 digits is refused by its form alone.
func (r *run) readOTP(ctx context.Context) (string, error) {
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(octx, "/bin/sh", "-c", r.cfg.otpCommand)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", errors.New("the --otp-command failed" + diag.Describe(err))
	}
	code := strings.TrimRight(string(out), "\r\n")
	if !otpCode.MatchString(code) {
		return "", errors.New("the --otp-command did not print a code of 6 to 8 digits")
	}
	return code, nil
}

// writeOutline writes one page outline into this run's own directory under
// the outline directory, as NN-<state>.txt. The run's directory is created
// fresh with mode 0700, and each file is created new with mode 0600 and never
// through a symbolic link, so that an existing directory's mode or an
// existing file cannot widen who reads it. A failed write is reported once
// and does not stop the run.
func (r *run) writeOutline(state flow.State, outline string) {
	name := fmt.Sprintf("%02d-%s.txt", r.outlines.Add(1), state)
	if err := r.createOutline(name, "state: "+string(state)+"\n"+outline+"\n"); err != nil {
		if !r.outlineFailed.Swap(true) {
			r.p.Say("cannot write the page outline%s", diag.Describe(err))
		}
		return
	}
	r.p.Say("outline: wrote %s", filepath.Join(filepath.Base(r.outlineRun), name))
}

// createOutline creates the file name in this run's outline directory and
// writes text into it. It never opens an existing file and never follows a
// symbolic link, so that nothing but this run's own new file is written.
func (r *run) createOutline(name, text string) error {
	if err := r.outlineRunDir(); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(r.outlineRun, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// outlineRunDir creates this run's outline directory once, inside the
// outline directory.
func (r *run) outlineRunDir() error {
	r.outlineOnce.Do(func() {
		if r.outlineErr = os.MkdirAll(r.cfg.outlineDir, 0o700); r.outlineErr == nil {
			r.outlineRun, r.outlineErr = os.MkdirTemp(r.cfg.outlineDir, "run-")
		}
	})
	return r.outlineErr
}

// openDefault opens rawURL with the operating system's URL opener, which uses
// the system default browser. The URL is an argument, never printed. The
// opener is started only while ctx lasts, by startIfLive; once it runs, it is
// let finish, for up to 10s, even when ctx ends.
func (r *run) openDefault(ctx context.Context, rawURL string) error {
	octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(octx, openerPath, rawURL)
	if err := r.startIfLive(ctx, cmd); err != nil {
		return err
	}
	return cmd.Wait()
}

// chromeStep closes what this run opened. gcloudCode is gcloud's exit code,
// or -1 when gcloud did not finish by itself. It returns the Chrome part of
// the summary.
func (r *run) chromeStep(gcloudCode int) string {
	b := r.browser
	switch {
	case b == nil:
		return "not used"
	case b.Started() && r.cfg.keepChrome && !b.Ended() && !r.headless:
		b.Release()
		return "started and kept open"
	case b.Started():
		// Also a Chrome that --keep-chrome would keep but that has already
		// ended, by itself or killed after a lost watch: Close reaps it, and
		// the summary says how it ended.
		graceful, termReason, err := b.Close(context.Background())
		switch {
		case err != nil:
			return "started; closing failed" + diag.Describe(err)
		case !graceful:
			return "started; killed after it did not close within 10s"
		case termReason != "":
			// Chrome quits on SIGTERM as well, but it leaves its Singleton
			// entries and a socket directory behind, so the summary says so.
			return "started; sent SIGTERM because Browser.close failed: " + termReason
		}
		return "started and closed"
	}
	defer b.Release()
	if r.tabID == "" {
		if r.tabUnknown {
			return "already running; a tab may be open"
		}
		return "already running; no tab opened"
	}
	if r.tabLost {
		// A loss can also mean three failed reads of a tab that still
		// exists; in a headless Chrome nobody would ever close it.
		if r.headless {
			if err := b.CloseTab(context.Background(), r.tabID); err != nil {
				return "already running; the login tab was lost and closing it failed, so it may still be open" + diag.Describe(err)
			}
		}
		return "already running; the login tab was closed"
	}
	// A tab of a headless Chrome is closed whatever the outcome: nobody can
	// see it or use it.
	if gcloudCode == 0 && r.reached.Load() || r.headless {
		if err := b.CloseTab(context.Background(), r.tabID); err != nil {
			return "already running; " + err.Error()
		}
		return "already running; tab closed"
	}
	return "already running; tab left open"
}

// summary prints the one-line summary of the run.
func (r *run) summary(chromeNote string) {
	yes := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}
	r.p.Say("account click: %s; password typed: %s; allow click: %s; waited for you: %s; handed to you: %s; chrome: %s",
		yes(r.result.AccountClicked), yes(r.result.PasswordTyped), yes(r.result.AllowClicked), yes(r.result.WaitedForHuman), yes(r.result.HandedOver), chromeNote)
}

// stopChild ends the gcloud child of a run that was cut short and returns
// once it exited; done closes at its exit. After SIGINT it first waits 2s,
// because the terminal normally sent Ctrl-C to gcloud already, then sends
// SIGINT itself and waits 3s more. Any other signal is sent at once, with 5s
// to exit. After that the child is killed. Every signal goes through child,
// which sends nothing once the child has been reaped.
func stopChild(child *proc.Child, done <-chan struct{}, sig os.Signal) {
	exited := func(d time.Duration) bool {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-done:
			return true
		case <-t.C:
			return false
		}
	}
	select {
	case <-done:
		return
	default:
	}
	if sig == syscall.SIGINT {
		if exited(interruptWait) {
			return
		}
		child.Signal(syscall.SIGINT)
		if exited(interruptGrace) {
			return
		}
	} else {
		if s, ok := sig.(syscall.Signal); ok {
			child.Signal(s)
		}
		if exited(gcloudGrace) {
			return
		}
	}
	child.Signal(syscall.SIGKILL)
	<-done
}

// withoutKeys returns env without the variables named in keys.
func withoutKeys(env []string, keys ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !slices.Contains(keys, k) {
			out = append(out, kv)
		}
	}
	return out
}
