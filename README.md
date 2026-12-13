# gcloud-login

`gcloud-login run` runs `gcloud auth login --update-adc` and does the two clicks
of that login for you: it picks your account on Google's account chooser and
presses "Allow" on the consent page. It does this in a dedicated Chrome profile
that is already signed in to your Google account, through the Chrome DevTools
Protocol. When you ask for it with `--password-env`, it also types your
account password on Google's password page, and with `--otp-command` as well,
the code of your authenticator app on the 2-Step Verification page that asks
for it, so that a login can run with nobody at the Mac. With `--adc` it runs
`gcloud auth login` and then `gcloud auth application-default login` in the
same Chrome and does the clicks of both logins (see "Application default
credentials"). The Chrome it starts runs
headless, without a window; pass `--headless=false` to see it (see
"Headless Chrome").

## What it automates and what it does not

Automated:

- starting the dedicated Chrome, headless unless you pass `--headless=false`
  (or using it when it already runs, in the mode it was started in),
- opening the login URL that gcloud produces in a new tab of that Chrome,
- clicking the row of your account on the account chooser,
- only with `--password-env NAME`: typing the password held in the
  environment variable `NAME` on Google's password page
  (`https://accounts.google.com/v3/signin/challenge/pwd`) and submitting it
  with Enter, once per run, only right after its own click on your account
  row and only in a Chrome that this run started, as far as `lsof` run as
  you can tell (see "Typing the password"),
- only with `--otp-command` as well, and only after it typed the password in
  this run: on the phone prompt, clicking "Try another way" and then the
  authenticator app on the list of challenges, and on the authenticator code
  page typing the code that the command prints and submitting it with Enter,
  once per run (see `--otp-command` under "Usage"),
- clicking "Allow" on the consent page,
- closing the Chrome it started when gcloud is done.

Not automated, by design:

- typing anything else: no key press other than the one Enter that submits
  the password and, with `--otp-command`, the one that submits the code.
  Without `--password-env` the tool types nothing and sends no key at all,
- 2-Step Verification pages such as the phone approval, and the password page
  when `--password-env` is not given or the tool did not type there (any page
  under `accounts.google.com/v3/signin/challenge/`): the tool brings the tab
  to the front, prints `waiting for you in Chrome: sign-in challenge` and
  waits. After you finish there, it continues with the consent page. The
  phone approval stays manual with `--password-env` alone; with
  `--otp-command` as well the tool moves it to the authenticator app, and
  any other challenge, such as a code sent by text message, stays yours. In
  a headless Chrome there is no window to finish a page in: the tool still
  waits on a challenge that you answer elsewhere, such as the prompt on your
  phone, but it aborts the login on the password page or the authenticator
  code page when it did not submit the password or the code there (see
  "Headless Chrome"),
- any page it does not recognise: it stops acting and hands the tab to you.
  Once it has handed the tab to you (a page it does not know for 30
  seconds, a click it refused or could not finish, including a press whose
  release could not be sent, no change for 15 seconds after a click, or a
  typed password or code that it did not submit or that the page did not
  move on from for 15 seconds), it clicks and types nothing more in that run, not
  even "Allow" on a consent page that follows. A sign-in challenge is not
  such a hand-over: after you finish the challenge, it still clicks "Allow".
  In a headless Chrome, no change after a click is not a hand-over either
  (see "Headless Chrome"),
- any gcloud command other than `auth login --update-adc`, or with `--adc`
  `auth login` followed by `auth application-default login`, unless you pass
  it yourself after `--`.

## Requirements

- macOS.
- Google Chrome at `/Applications/Google Chrome.app` (or pass `--chrome`).
- The Google Cloud CLI (`gcloud`) in `PATH` (or pass `--gcloud`).
- Go 1.27 or later to build.
- A dedicated Chrome profile directory, signed in once by hand. The default
  directory is `$HOME/.local/state/gcloud-login-chrome`.

### One-time setup of the dedicated profile

Start Chrome with the dedicated directory, without a debug port:

```sh
"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" --user-data-dir="$HOME/.local/state/gcloud-login-chrome" --no-first-run
```

Sign in to your Google account in that window, then quit that Chrome
(Command-Q). This start has a window on purpose: the sign-in needs you, and
`gcloud-login run` starts Chrome headless. If you use a profile other than the default one inside the
directory, note its directory name (for example `Profile 1`) and pass it as
`--profile-directory`.

Do not keep that Chrome open when you run `gcloud-login`: a Chrome that has the
directory open without the debug port absorbs the new start, and the tool then
says so and falls back to the browser configured for gcloud (your `BROWSER` setting, otherwise the system default).

## Build and install

From the repository root:

```sh
go build -o gcloud-login .
```

To install into `$(go env GOPATH)/bin` under the name `gcloud-login`:

```sh
go build -o "$(go env GOPATH)/bin/gcloud-login" .
```

`go install github.com/zchee/gcloud-login@latest` installs it under the
same name, `gcloud-login`.

The path of the binary must not contain `"`, `\`, `:` or `%`, because gcloud's
Python reads it back from the `BROWSER` variable; the tool checks this and
falls back to the browser configured for gcloud (your `BROWSER` setting, otherwise the system default) otherwise.

## Usage

```sh
gcloud-login run --account you@example.com
```

Flags of `run`:

| Flag | Default | Meaning |
|---|---|---|
| `--account` | output of `gcloud config get-value account` | email address whose row is clicked on the chooser |
| `--adc` | off | run `gcloud auth login` and then `gcloud auth application-default login`, in the same Chrome and within the one `--timeout` (see "Application default credentials"); it takes no gcloud arguments after `--` and is refused with exit code 2 together with them |
| `--user-data-dir` | `$HOME/.local/state/gcloud-login-chrome` | profile directory of the dedicated Chrome |
| `--profile-directory` | not passed | profile inside the directory, such as `Profile 1` |
| `--port` | `9333` | remote debugging port of the dedicated Chrome; `9222` is refused |
| `--chrome` | `/Applications/Google Chrome.app/Contents/MacOS/Google Chrome` | Chrome executable |
| `--gcloud` | `gcloud` from `PATH` | gcloud executable |
| `--timeout` | `15m` | time limit for the whole run, including the time you spend on password and 2-Step Verification pages; there is no separate time limit. When it expires, the cleanup still runs: gcloud gets 5 seconds after SIGTERM; at the same time the tool stops working on the tab (a last read of the tab, up to 2 seconds, then leaving the tab, up to 5 seconds when Chrome does not answer) or lets a system-browser launch already under way finish (up to 10 seconds); then a Chrome this run started gets a grace deadline of 10 seconds to close, its helper processes included, before it is killed. These waits add up to about 20 seconds after the limit; dropping the DevTools connection, waiting for a killed Chrome to exit and up to 2 seconds for its killed helper processes come on top of them |
| `--login-hint` | off | add `login_hint=<account>` to the login URL |
| `--headless` | on | start Chrome without a window; `--headless=false` starts it with one. A Chrome that already runs on the port keeps the mode it was started in |
| `--keep-chrome` | off | leave a Chrome that this run started open; needs `--headless=false`, and is refused with exit code 2 otherwise, because a headless Chrome left running would keep the debug port of the signed-in profile open with no window that shows it or quits it |
| `--otp-command` | not passed | a shell command (run with `/bin/sh -c`, no input, its errors not shown, ended after 30 seconds) that prints a current code of your authenticator app, for example `op read --no-newline 'op://Vault/Item/one-time password?attribute=otp'`, which prints the code and not the secret. When the tab shows Google's authenticator code page (`/v3/signin/challenge/totp`, field `input[name="totpPin"]`), and only after the tool typed the password in this run, the tool runs it once, checks that it printed 6 to 8 digits and nothing else (an optional trailing newline aside), and types the code there with the same checks and the same one Enter as the password (step 6), printing `code: ...` lines; the code itself is never printed. It needs `--password-env`. When Google shows the phone prompt (`/v3/signin/challenge/dp`) instead, the tool, once per page, clicks the button whose text is exactly "Try another way" (so an English UI is needed) and then, on the list of challenges (`/v3/signin/challenge/selection`), `div[role="link"][data-action="selectchallenge"][data-challengetype="6"]`, the authenticator app, with the same click checks; when either click is refused it says so and waits for the prompt on your phone |
| `--outline-dir` | not passed | write an outline of every page of `accounts.google.com` that the tab shows, once per page, after it finished loading and before the tool acts on it (the tool waits up to 5 seconds for the load). The files go to a new directory `DIR/run-XXXX` that the run creates with mode 0700, as `01-chooser.txt`, `02-human-wait.txt` and so on, each created new with mode 0600 and never through a symbolic link; `DIR` itself is created with mode 0700 if it is missing, and an existing one keeps its mode. Each line names the page's path, a form (method, action path, `flowName`) or a control (tag; `id`, `name`, `type`, `role` and `jsname`, and the values of `data-challengetype`, `data-challengeid` and `data-action`, which name Google's sign-in challenges; the names of its `data-` attributes; whether it is shown; `disabled` when it is disabled), and for each element that announces messages (`aria-live` or `role=alert`), such as the place of Google's error under the password field, a `message` line that says only whether it holds text (`text=yes` or `text=no`). A path or value is written only when it consists of letters, digits and `/_-[].` and holds no run of six or more digits, and stands as `<other>` otherwise. The outline holds no text of the page and no value of a field or of a `data-` attribute, so neither the password nor the account's address gets there, unless a page itself writes it into an `id`, a `name`, a tag or its address, which the outline does record when it looks like an identifier. Capture is best effort: a page that has not finished loading within 5 seconds is acted on without an outline. The tool prints `outline: wrote run-XXXX/<file>` for each. A diagnostic for a page whose form the tool does not know |
| `--password-env` | not passed; no default name | name of the environment variable that holds your account password; the tool types it once on the password page (see "Typing the password"). It takes the variable's name, never the password itself, and must be a flag of `run` on its own, before gcloud's arguments and before `--`. An argument names the flag when, with every full-width character (U+FF01 to U+FF5E) read as its ASCII counterpart, lower-cased and with every character other than the letters a-z and the digits dropped, it contains `passwordenv`: the comparison ignores case and punctuation, so `--Password-Env`, `--password_env` and the two words joined by any other hyphen, such as U+2010, name it too. Each of these stops the run with exit code 2 before anything is started: any argument of `run` that names the flag and is not taken as this flag, with or without `--password-env` on the command line, that is the flag among gcloud's arguments or after `--`, the flag taken as the value of another flag (`--profile-directory --password-env NAME`, which an empty shell variable written without quotes produces), the flag written with a wrong dash, case or separator, a gcloud argument that merely contains the name, such as `--format=--password-env`, and a value of one of `run`'s own flags that contains it, such as a profile directory or an account; a variable whose own name contains the name in any such spelling, such as `PASSWORD_ENV`, which therefore cannot be used with the flag; the flag given more than once; a name other than letters, digits and `_` (not starting with a digit); a name that the run itself uses (`PATH`, `HOME`, `TMPDIR`, `BROWSER`, `GCLOUD_LOGIN_SOCK`); an unset or empty variable; and a value that is not valid UTF-8. When the system refuses to remove the variable from the tool's environment, the run stops with exit code 1, also before anything is started; this is not expected on macOS, where removing a variable does not fail |

### Application default credentials

`gcloud auth login --update-adc`, the default, writes the credentials of the
Google Cloud CLI's own OAuth client to the file of the application default
credentials (ADC). `gcloud auth application-default login` asks for a
client of its own instead, the one Google's client libraries expect. With
`--adc` the tool runs both logins, one after the other, in the same Chrome:

```sh
gcloud-login run --account you@example.com --adc
```

1. `gcloud auth login`, without `--update-adc`, so that the ADC file is
   written once, by the second login;
2. `gcloud auth application-default login`, without the account argument:
   with one, gcloud keeps credentials it still holds for the account instead
   of logging in, and puts `login_hint` into the URL, which the check in step
   3 of "How it works" refuses. The chooser click uses `--account` as in the
   first login.

Each line of a login starts after `login 1 of 2: gcloud auth login` or
`login 2 of 2: gcloud auth application-default login`, and each login ends
with its own summary line. The second login runs only when gcloud ended the
first one with exit code 0; any other end of the first login (a non-zero
code, an interrupt, the timeout, a closed or abandoned tab) ends the run with
that login's code, as without `--adc`. Otherwise the run ends with the second
login's code. One `--timeout` covers both logins. The Chrome stays between the
logins; the summary of the first one says `chrome: kept for the next login`,
followed by what happened to its tab, which is closed under the rule for the
end of a run: when it reached gcloud, or in a headless Chrome.

The first login's browser is signed in when the second one starts, so Google
normally goes from the chooser straight to the consent page. The password is
still typed at most once per run, in the first login whose URL the tool
accepts, even when Chrome then cannot open a tab for it: a second login
that Google sends to the password page waits for you, and in a
headless Chrome it is aborted (see "Headless Chrome").

Each login's URL must be of the OAuth client of its own gcloud command: the
first login takes only the Google Cloud CLI's client, the second only the
client of application default credentials, with its own scopes (step 3 of
"How it works"). To run only the second login, pass it yourself:
`gcloud-login run --account you@example.com -- auth application-default login`.

### Headless Chrome

By default the Chrome that `run` starts gets `--headless`: it has no window,
and nothing appears on screen during a login that the tool can finish by
itself (account chooser, password with `--password-env`, consent page). The
first line of the run says which mode the Chrome in use has:
`started the dedicated Chrome on port 9333 (headless)` or
`... (with a window)`. For a Chrome that was already running on the port the
mode is read from its command line, not from the flag.

Nobody can act in a headless Chrome, so whatever the tool hands to you there
ends the login instead of waiting until the overall timeout:

- a hand-over line that ends with `; finish in the browser` in a Chrome with
  a window ends with `; Chrome runs headless, so this cannot be finished in
  the browser: rerun with --headless=false` instead (the line for no change
  after a click is the exception; see below). The lines that say an outcome
  is unknown because the run was interrupted keep their text,
- the password page, when the tool did not submit the password there and
  did not hand the tab over on it already (a failed press on the field has
  its own line), prints `password page; Chrome runs headless, so this cannot
  be finished in the browser: rerun with --headless=false`,
- after either, the tool prints `the login needs you in the browser, but
  Chrome runs headless; login aborted: rerun with --headless=false`, stops
  gcloud as for a closed tab (SIGTERM, killed after 5 seconds) and exits 1.
  A hand-over that only the end of the run caused (gcloud's exit, Ctrl-C or
  the overall timeout) does not count: the run then ends as that end
  decides, for example with exit code 130 after Ctrl-C.

A click that Chrome acknowledged but after which the page did not change for
15 seconds is not handed over at once in a headless Chrome, since nobody else
acts in the tab and the page can still move on by itself, as a slow redirect
to gcloud does. The tool prints `no change after the click; Chrome runs
headless, so the tool waits up to 1m0s after the click for the page to move
on by itself` once and goes on. When the page has still not moved on 60
seconds after the click, it prints `no change within 1m0s after the click;
Chrome runs headless, so this cannot be finished in the browser: rerun with
--headless=false` and aborts the login as for any other hand-over.

A sign-in challenge other than the password page is still waited for, with
`waiting for you: sign-in challenge; Chrome runs headless, so only a
challenge answered outside the browser, such as a prompt on your phone, can
finish; otherwise press Ctrl-C and rerun with --headless=false`: a prompt
that you approve on your phone moves the page on without the browser. A
challenge that needs typing cannot be finished by you: the authenticator
code page aborts the login at once unless `--otp-command` submitted the code
there, and any other one, such as a code sent by text message, ends with the
overall timeout or your Ctrl-C.

`--headless=false` changes only a Chrome that the run starts. When the
first line says `using the dedicated Chrome that runs on port 9333
(headless)`, a headless Chrome was already running on that profile and
port, and a rerun with `--headless=false` uses it again: quit that Chrome
first. The tool never leaves a headless Chrome running itself.

In an already running headless Chrome the tool closes its login tab at the
end of every run, since nobody can see it. A tab it cannot close, because
the connection to Chrome is gone or Chrome did not answer the request that
creates the tab, may stay open; the summary says so.

A headless Chrome reports itself as `HeadlessChrome/<version>` in its user
agent, and Google answers such a browser with the lite sign-in pages
described below, which skip 2-Step Verification. gcloud gets its credentials
from such a login, but an organisation that requires reauthentication for
Google Cloud then has gcloud ask for the password again (`Reauthentication
required`) before the first call, which fails where gcloud cannot ask, such
as in an ssh `ProxyCommand`. So a Chrome that the run starts headless gets
`--user-agent` with the user agent of Chrome with a window:
`Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML,
like Gecko) Chrome/<major>.0.0.0 Safari/537.36`, with the major version that
`<chrome> --version` prints, read at each start. That is the only difference
from Chrome with a window that the tool removes: the client hints
(`Sec-CH-UA`) name Google Chrome in either mode. Google then serves the
regular pages, 2-Step Verification included; the tool waits on its challenge
(approve the prompt on your phone), as on any challenge page, or, with
`--otp-command`, types the code of the authenticator app there. When the
version cannot be read, the Chrome keeps its own user agent, and the run
says so; so does a run that uses an already running headless Chrome started
without that user agent.

Google answers a headless Chrome that says HeadlessChrome with the lite form of its sign-in pages
(`flowName=GeneralOAuthLite` in the address, `WebLiteSignIn` on the bare
account chooser): plain HTML forms that are posted, instead of the regular
pages. After each post the browser is redirected to the next page's path, so
the tool tells the pages apart by path as before. The chooser and the
password page keep their paths; the consent page is a different one,
`/signin/oauth/legacy/consent` (`flowName=GeneralOAuthFlow`), whose form is
posted to `/signin/oauth/legacy/approval`. The markup differs, and the tool
knows both forms:

| Page | Regular form | Lite form |
|---|---|---|
| account chooser | `div[role="link"][data-identifier="<account>"]` | `form[method="post" i] button[name="chooser[select]"]:has([data-email="<account>"])`, the button of the chooser's form that selects the account |
| password page | `input[type="password"]` | the same; Enter submits through the form's first button, `#passwordNext` ("Next") |
| consent page | `#submit_approve_access button` on `/signin/oauth/v3/consent` | `button#submit_approve_access`, a submit button, on `/signin/oauth/legacy/consent` |

All three lite pages were read from Google's own pages in a headless run.
When a click is
refused on a page in a headless run, run it again with `--outline-dir DIR`:
the tool then writes an outline of every sign-in page it sees (see the
flag), which shows what the page holds in place of the expected element.

Arguments after `--` replace the gcloud arguments, which default to
`auth login --update-adc`:

```sh
gcloud-login run --account you@example.com -- auth login --update-adc --verbosity=info
```

The exit code is gcloud's exit code. An interrupt (Ctrl-C or SIGTERM) gives
130; the overall timeout, also while the tool looks up the account, gives 1;
a closed login tab gives 1, with the exceptions described under "When
something goes wrong"; a profile that another `gcloud-login run` is
using gives 2, and so does a lock path that is a symbolic link or not a
regular file. Before it exits the tool prints one summary line (with `--adc`,
one per login), for example:

```text
gcloud-login: account click: yes; password typed: no; allow click: yes; waited for you: yes; handed to you: no; chrome: started and closed
```

`handed to you: yes` means that the tool handed the tab to you during the
run and clicked nothing after that. `password typed: yes` means that Chrome
acknowledged the text the tool inserted into the password field; whether it
was then submitted, and whether the page moved on, is in the lines above the
summary (see "When something goes wrong"). `waited for you: yes` means that
the tool left a sign-in challenge page to you; a password page on which it
typed and that moved on does not count.

Only one `gcloud-login run` at a time can use a profile directory. The run
holds an exclusive lock on the file `<user-data-dir>.lock` next to the
directory (for the default, `$HOME/.local/state/gcloud-login-chrome.lock`)
until it exits. The lock file is placed next to the real directory, after
symbolic links are resolved, so two spellings of one directory (through a
symbolic link, with a trailing slash or with `..`) share one lock. A second
run prints `another gcloud-login run is using this profile` and exits 2
without starting gcloud. If the lock path holds a symbolic link or anything
other than a regular file, the run does not follow it, prints `the profile
lock is a symbolic link or not a regular file; remove it` and exits 2.

All of the tool's own lines go to stderr, and all of them except the usage
text start with `gcloud-login: `; stdout is gcloud's.

`gcloud-login open URL` is the command gcloud runs as its browser during
`run`. It is not meant to be run by hand.

### Typing the password

`--password-env NAME` names an environment variable that holds the password
of the account. There is no default name: pick one, and fill the variable on
the same command line, so that the password never appears in the command you
type, in your shell history or on the screen. From a secret manager:

```sh
GCLOUD_LOGIN_PASSWORD="$(op read 'op://Vault/Item/password')" gcloud-login run --account you@example.com --password-env GCLOUD_LOGIN_PASSWORD
```

or typed without echo (zsh; in bash use `read -rs -p 'Password: ' GCLOUD_LOGIN_PASSWORD`):

```sh
read -rs 'GCLOUD_LOGIN_PASSWORD?Password: ' && GCLOUD_LOGIN_PASSWORD="$GCLOUD_LOGIN_PASSWORD" gcloud-login run --account you@example.com --password-env GCLOUD_LOGIN_PASSWORD; unset GCLOUD_LOGIN_PASSWORD
```

Pass the variable's name, never the password, after `--password-env`: the
argument shows in the process list. The tool refuses anything that is not a
plain name and does not print what it refused. Put `--password-env` among the
tool's own flags, before gcloud's arguments and before `--`: placed later it
would go to gcloud, and the tool would neither read nor remove the variable,
so the run refuses it. For the same reason it refuses the flag when another
flag takes it as its value, and any other argument that contains the flag's
name in any case and with any separator or none, such as `--Password-Env`,
a directory called `password_env` or a variable named `PASSWORD_ENV`: give
the variable a name in which those two words do not stand side by side.
Fill the variable only on the command line of a run that names it, and
never `export` it, in a shell profile or elsewhere:
without `--password-env` the tool leaves the variable alone, and every
process the run starts, gcloud and Chrome included, inherits it.

The password is typed only into a Chrome that this run started, as far as
`lsof` run as you can tell: it does not see a process of another local
account that listens on the loopback address. When the dedicated Chrome is
already running, the tool says so in a `password: not typed:` line, drops
the password and leaves the password page to you; quit that Chrome first if
you want the tool to type.

The phone approval or any other 2-Step Verification step after the password
is still yours, unless you also pass `--otp-command`: the tool then leaves
the phone prompt for the authenticator app and types its code (see the flag
under "Usage"); any other challenge stays yours. The lines the tool prints
tell the possible outcomes apart (see "When something goes wrong").

### Running on a schedule with launchd

With `--password-env` and `--otp-command` a run needs nobody, so it can run
on a schedule. On macOS use a LaunchAgent rather than cron: a LaunchAgent
runs in your login session, where `security` can read the login keychain,
and a run whose time passed while the Mac slept starts once on wake.
`examples/launchd` holds a script that reads the password from the keychain
and a LaunchAgent that runs it at load, at every login and every five hours,
at 0, 5, 10, 15 and 20 o'clock: calendar times, because `StartInterval`
skips a run whose time passes while the Mac sleeps.
The script passes `--adc`, so that each run renews the application default
credentials too (see "Application default credentials"); drop the flag for
the CLI's login alone.

Before you do this, know what it means: the password (in the keychain) and
the secret of the authenticator app (in the file the OTP command reads, such
as `~/.2fa` for `rsc.io/2fa`) are then on the same Mac, so for anyone who
gets your account on that Mac, 2-Step Verification is one step. Check that
the policy of the account allows that.

1. Store the password in the login keychain. `-w` last makes `security` ask
   for it, so it is not in your shell history; `-T /usr/bin/security` lets
   the script read it without a dialog:

   ```sh
   security add-generic-password -s gcloud-login -a you@example.com -T /usr/bin/security -w
   ```

2. Copy the script, set `ACCOUNT`, `KEYCHAIN_SERVICE`, `OTP_COMMAND` and
   `PATH` at its top (`PATH` must hold the directories of `gcloud-login`,
   `gcloud` and the OTP command, since launchd starts the job with
   `/usr/bin:/bin:/usr/sbin:/sbin` only), and make it executable:

   ```sh
   mkdir -p ~/.local/bin && cp examples/launchd/gcloud-login-scheduled ~/.local/bin/ && chmod 700 ~/.local/bin/gcloud-login-scheduled
   ```

   Run it once by hand; it must end with the summary line and exit code 0:

   ```sh
   ~/.local/bin/gcloud-login-scheduled
   ```

3. Copy the LaunchAgent and replace `/Users/you` in it with your home
   directory; launchd expands neither `~` nor `$HOME`:

   ```sh
   cp examples/launchd/com.github.zchee.gcloud-login.plist ~/Library/LaunchAgents/
   ```

4. Load it. `RunAtLoad` starts the first run at once:

   ```sh
   launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/com.github.zchee.gcloud-login.plist
   ```

   launchd reads the file only when it loads it: after an edit, unload it
   with `launchctl bootout "gui/$(id -u)/com.github.zchee.gcloud-login"`
   and load it again. The same `bootout` stops the schedule.

To run the job now, outside the schedule:

```sh
launchctl kickstart -k "gui/$(id -u)/com.github.zchee.gcloud-login"
```

The job's output is discarded. `launchctl print
"gui/$(id -u)/com.github.zchee.gcloud-login"` shows the `last exit code`: 0
for a login that finished, 1 for a failure of the tool itself (the timeout
included), 2 for a refused command line or a profile in use by another run,
130 for an interrupted run, and otherwise gcloud's own code. To keep the
output, add `StandardOutPath` and `StandardErrorPath` keys with the absolute
path of a log file to the LaunchAgent; launchd appends to it on every run and
never trims it, so add an entry for it under `/etc/newsyslog.d` as well, for
example `/Users/you/Library/Logs/gcloud-login.log  you:staff  600  5  1024  *  NJ`.

Notes:

- The job runs only while you are logged in. `RunAtLoad` also starts a run
  at every login, which can come right before or after a scheduled one; a
  run that starts while another one uses the profile exits with code 2 and
  does nothing.
- Each run is a fresh sign-in with the password and a code. Google can treat
  frequent sign-ins as suspicious and ask for more, which stops an
  unattended run; schedule no more runs than the reauthentication interval
  of the account (the Google Cloud session control of Google Workspace)
  calls for.
- Under launchd gcloud's standard input is `/dev/null`. Check with the
  manual run in step 2 and with `kickstart` that gcloud does not stop at a
  prompt.

## How it works

1. `run` takes the profile lock, then checks the debug port. When something
   listens on `127.0.0.1:<port>`, it is used only if it is the dedicated
   Chrome: its command line, read through the DevTools Protocol (or, if
   Chrome leaves that empty, from the single process that listens on the
   port), must name the configured profile directory and port. In the second
   case the executable of that process, as macOS reports it (`lsof`), not as
   the process names itself in its arguments, must also be the configured
   `--chrome`, compared after symbolic links are resolved. Otherwise `run` starts the
   Chrome binary itself with `--user-data-dir`, the optional
   `--profile-directory`, `--remote-debugging-port`, `--no-first-run` and,
   unless `--headless=false` is given, `--headless` and the `--user-agent`
   of Chrome with a window (see "Headless Chrome"), and no other flag. That Chrome counts as started by this run only if the
   process listening on the port is the process `run` spawned; this is checked
   with `lsof` before every request to the port and once more right before the
   DevTools connection. If it is another process at any of these checks (the
   start was absorbed by a running Chrome, or something else took the port),
   `run` sends it nothing, stops only the process it spawned, and falls back
   as described below. Then it checks the identity the same way. What these
   checks say about the process on the port holds only for the listeners
   that `lsof`, run as you, can list: a process of another local account
   that listens on the loopback address is not visible to them.
2. It starts gcloud with `BROWSER` set to `"<this program>" open %s` and the
   path of a private unix socket in `GCLOUD_LOGIN_SOCK`. With `--adc` each
   of the two gcloud commands gets a socket of its own.
3. gcloud's Python runs `gcloud-login open <url>`, which checks the URL and
   passes it over the socket (mode 0600, in a directory with mode 0700). `run`
   checks it again and acknowledges it before it does anything with it; if
   the acknowledgement cannot be written, `run` drops the URL. Whenever the
   hand-off fails, `gcloud-login open` exits 1 and gcloud's Python tries the
   next browser it knows, which on macOS is the system default browser. Your
   own `BROWSER` setting is not used then: it applies only when gcloud runs
   without the tool's override. Only
   `https://accounts.google.com/o/oauth2/auth` is accepted, with one of
   gcloud's two `client_id`s (the Google Cloud CLI's,
   `32555940559.apps.googleusercontent.com`, or the one of
   `gcloud auth application-default login`,
   `764086051850-6qr4p6gpi6hn506pt8ejuq83di341hur.apps.googleusercontent.com`),
   `response_type=code`, a `redirect_uri` of
   `http://localhost:<8085-8185>/`, and no parameter other than
   `response_type`, `client_id`, `redirect_uri`, `scope`, `state`,
   `access_type` (only `offline`), `code_challenge` and
   `code_challenge_method` (only `S256`), each at most once. `scope` must
   contain `https://www.googleapis.com/auth/cloud-platform` and nothing outside
   the scopes gcloud asks for with that client: for the CLI's client, those of
   `gcloud auth login`, `openid`, `userinfo.email`, `cloud-platform`,
   `appengine.admin`, `sqlservice.login`, `compute` and `accounts.reauth`;
   for the other one, the default scopes of
   `gcloud auth application-default login`, `openid`, `userinfo.email`,
   `cloud-platform` and `sqlservice.login` (all under
   `https://www.googleapis.com/auth/` except `openid`). For the gcloud
   commands that the tool runs on its own, the default one and the two of
   `--adc`, `run` also refuses a URL whose client is not the one that command
   asks for; for arguments you pass after `--`, either client passes. Any
   other parameter, such as `prompt`, `login_hint`,
   `token_usage` or `include_granted_scopes`, makes the tool refuse the URL,
   and gcloud's Python then tries the system default browser. `login_hint` is
   added only by the
   tool itself, after the check, when you pass `--login-hint`. The same URL
   delivered twice is acknowledged once more and ignored; a different second
   URL is refused.

   So `gcloud auth login --enable-gdrive-access`, which adds the Google Drive
   scope, is refused by the check, and so are
   `gcloud auth application-default login --scopes` with a scope outside its
   defaults and `--client-id-file`, which brings a client of your own;
   gcloud's Python then tries the system default browser.
4. `run` opens the URL in a new tab of the dedicated Chrome and reads the tab's
   URL four times a second. It clicks the account row on
   `/v3/signin/accountchooser` and "Allow" on `/signin/oauth/v3/consent` (or,
   after the lite sign-in pages, `/signin/oauth/legacy/consent`), each
   at most once per login, and, only with `--password-env`, types on
   `/v3/signin/challenge/pwd` as step 6 describes; nothing anywhere else.
5. A click goes through a fixed sequence: the page must finish loading
   (`document.readyState` is `complete` in a document at the page's address)
   within 5 seconds, because Chrome drops the ids of a page's elements when
   the page finishes loading, so the tool looks for the element only
   afterwards; exactly one visible element must match, and it must not be
   disabled (by the `disabled` attribute or `aria-disabled="true"`): a
   disabled element is waited for up to 15 seconds from the start of the
   wait, since Google's consent page can keep "Allow" disabled for a moment
   after it loaded and a press on a disabled button does nothing; it is scrolled into
   view; the mouse moves to its centre; after 100 ms the centre must not have
   moved by more than 2 pixels; the element (or a child of it) must be the
   topmost element at that point, and it must not have become disabled.
   While the element still moves, is covered or is not rendered, these steps
   repeat, sending nothing but mouse moves, for up to 5 seconds: Google's
   pages slide a new view in over the old one, so a field is clicked once two
   samples 100 ms apart agree and nothing covers it; the tab must still be the one this run
   created and show the same host and path; and at least 2 seconds must be
   left before the overall time limit. Only then are the press and the
   release sent. A click refused at any step is not retried.
6. With `--password-env`, `run` reads the variable once, right after it has
   parsed its flags, and removes it from its own environment before it starts
   any process. The account lookup, Chrome, `lsof` and `ps`, gcloud with the
   `gcloud-login open` that gcloud starts, and `open(1)` all start later and
   get an environment without it. The run keeps the password only to hand it
   to the driver of the tab, and only when it started that Chrome itself in
   step 1: a Chrome that this run started is known by its process id, while
   one that was already listening is known only by what it reports about
   itself, and a process that took the port first would receive the
   password. The process id is checked with `lsof` run as you, which does not
   see a listener of another local account on the loopback address. The
   driver makes one attempt per run, on the first check that
   sees the tab at exactly `accounts.google.com` and
   `/v3/signin/challenge/pwd`, and types only when all of these hold:
   - the tab is the one this run created, and the tool has not handed it to
     you;
   - this run's click on your account row directly preceded the page: every
     check from the acknowledged click up to the password page saw the
     chooser it clicked, which the tab had not left, or a page that is
     between two documents or on `accounts.google.com` and is neither a
     challenge page nor the consent page. A foreign host, another challenge
     page, the consent page, the chooser again after the tab left it, a
     check that could not read the tab, or a hand-over in between means no
     typing;
   - the page has exactly one visible `input[type="password"]` that is
     neither disabled (by its own attribute or by a disabled `fieldset`) nor
     read-only, and the click on it passes the sequence of step 5, including
     the hit test and the 2-second margin;
   - after that click the tab still shows the same page; the field has the
     focus, is neither disabled nor read-only, and is empty; the main frame
     that Chrome reports (`Page.getFrameTree`) has the security origin
     `https://accounts.google.com` and exactly the path
     `/v3/signin/challenge/pwd`, in the same document in which the field was
     checked; and 2 seconds are still left.

   Then it inserts the password with one `Input.insertText` command. Before
   the Enter it checks the main frame again in the same way; checks in its
   isolated world that the field still has the focus, is neither disabled nor
   read-only and holds as many characters (UTF-16 code units) as the
   password, without reading the value out of the page; and checks that 2
   seconds are still left. Only then does it send one Enter (key down and key
   up) to the tab. It looks for no "Next" button and sends no other key. If
   any condition before the insertion fails, it types nothing, says why and
   waits for you on the page as without the flag (in a headless Chrome it
   aborts the login instead); a refused click on the field is not a
   hand-over. If a check after the insertion fails, it sends
   no Enter and hands the tab to you. The attempt is used up either way.
   After the Enter, if
   the tab leaves the password page within 15 seconds, the run goes on as
   without the flag: another challenge page, such as the phone approval,
   waits for you, unless `--otp-command` moves it to the authenticator app,
   and the consent page gets its "Allow" click. If the tab is
   still on the password page after 15 seconds, the tool hands the tab to you.
7. When gcloud exits, `run` closes the Chrome it started: it sends
   `Browser.close` on a DevTools connection of its own, or SIGTERM when that
   command cannot be sent or Chrome refuses it. Before the command it checks
   with `lsof` that the process it started still listens on the debug port.
   Its `lsof` and `ps` checks run in a process group of their own, so that a
   Ctrl-C at the terminal, which reaches every process of the terminal's
   foreground group, does not end a check and turn `Browser.close` into
   SIGTERM. A check process that a Ctrl-C still ends, because it came in the
   instant before the process left that group, is run again, up to three runs
   in all and only while the time allowed for the step has not run out. A
   Chrome whose exit the tool has already seen gets neither, while one that
   quit just before the tool noticed can still be sent SIGTERM, which is
   harmless because the tool has not collected its exit status yet, so its
   process id is still its own. On
   `Browser.close` Chrome shuts down as when you quit it from its menu: it
   ends its helper processes, saves the profile and exits (about a second
   with a fresh profile). On SIGTERM it exits within
   tens of milliseconds and records the session as ended, but its renderer
   processes can run on for seconds, and it leaves files behind (see Known
   limits); the summary then says `started; sent SIGTERM because
   Browser.close failed:` followed by the step that failed and the Go type of
   its error, instead of `started and closed`. The request, the wait for Chrome to exit and the wait for its
   helper processes to end share one 10-second grace deadline. When Chrome
   or any of its helpers still runs by then, Chrome's whole process group is
   killed and the run counts as `killed after it did not close within 10s`;
   the tool then waits for Chrome to exit and up to 2 more seconds for the
   helpers. The 10 seconds are the time Chrome gets to exit on its own, not a
   limit on the whole step: dropping the tool's DevTools connection, which
   comes before the request, and the waits after a kill are not counted in
   them. The tool collects Chrome's exit status only after its last signal
   to Chrome or its process group, so that no signal can reach another
   process that was given Chrome's process id. If the tool loses its watch
   on Chrome's exit, it kills Chrome's process group at once, and the summary
   says `started; closing failed` followed by the Go type of the error.
   A Chrome that was already running stays; only the
   tab this run created is closed, and only when gcloud succeeded and the tab
   reached gcloud's listener. In a Chrome that runs headless the tool closes
   the tab at the end of every run, since nobody can see it, as far as
   Chrome still answers.

## When something goes wrong

- Before gcloud starts (the port is taken by something else, the identity
  check fails, Chrome cannot start or the tool cannot watch the started
  Chrome for its exit), the tool prints one line saying why, and
  gcloud runs with the browser configured for gcloud (your `BROWSER` setting, otherwise the system default), as it would without the tool.
- When Chrome answers that it cannot create the tab, the tool opens the login
  URL with `open(1)`, that is in the system default browser. Right before it
  starts `open(1)` it checks whether it has registered gcloud's exit, an
  interrupt or the overall timeout, and it starts nothing once it has. An
  exit, interrupt or timeout that it has not registered by that check does
  not prevent the start, and `open(1)` then gets up to 10 seconds to finish.
  When Chrome does not answer the request to create the tab (the connection
  was lost, or the run was interrupted, timed out or gcloud exited
  meanwhile), a tab may exist, so the tool opens no other browser and prints
  a line saying so; finish the login in Chrome or open the URL gcloud
  printed (in a headless Chrome only the latter works, and the line says
  so).
- After the tab exists, the tool never opens a second browser for the same
  login. It stops acting, brings the tab to the front and prints what happened,
  for example `stopped at <host/path>; finish in the browser` after 30 seconds
  on a page it does not know, or `no change after the click; finish in the
  browser` when a click changed nothing for 15 seconds. You finish the login in
  that tab; gcloud is still waiting. In a headless Chrome the login is
  aborted instead, except after no change following a click, where the tool
  keeps waiting (see "Headless Chrome").
- If you close the login tab, or Chrome quits, the login is aborted: the
  tool prints `the login tab was closed; login aborted`, sends gcloud SIGTERM
  (and kills it after 5 seconds), closes Chrome if this run started it, and
  exits 1. The tab is watched from the moment it exists until gcloud exits,
  also when the tool could not attach to it or has stopped clicking. The
  tool learns of a close only from its reads of the tab, about four times a
  second, or less often when Chrome is slow to answer. A single failed read
  of the tab is retried on the next check; the tab counts as closed when
  Chrome's list of tabs no longer has it, or when three reads in a row fail.
  Once the tool has recorded that a read saw the tab's address at gcloud's
  listener or its success page, closing it is not an abort: the tool takes
  that address as the sign that the redirect went to gcloud (it does not see
  gcloud's own HTTP exchange), and it waits for gcloud to exit. When the
  tool has printed `the login reached gcloud; the driver stops`, that record
  exists; the line is not printed in every run that has it. A tab closed after it
  reached gcloud's page but before a read saw it there still counts as
  closed, so the run is aborted although the redirect has reached gcloud,
  and exit 1 does not tell whether gcloud saved the credentials before
  SIGTERM reached it. Closing the tab before gcloud prints that you are
  logged in can therefore abort a login that would have completed: leave
  the tab open until gcloud exits. When the close is seen at about the time
  gcloud exits by itself, either outcome can be reported: the abort line and
  exit 1 although gcloud finished, or gcloud's own exit code without the
  abort line.
- On Ctrl-C the tool stops acting and gives gcloud 2 seconds to exit (the
  terminal sends Ctrl-C to gcloud as well), then sends gcloud SIGINT itself,
  waits 3 more seconds and kills it. On SIGTERM it passes the signal to gcloud
  at once and kills it after 5 seconds. These steps start as soon as the
  signal arrives, while the tool stops working on the tab, so a Chrome that
  does not answer cannot delay them. Another Ctrl-C during this cleanup
  does not cut it short, and does not keep the tool from closing a Chrome it
  started with `Browser.close`. It leaves the tab open (in a headless Chrome
  it closes it), and closes Chrome only if this run started it.

In a headless Chrome every line below that ends with `; finish in the
browser` ends with `; Chrome runs headless, so this cannot be finished in
the browser: rerun with --headless=false` instead, and the login is aborted;
the one exception is no change after a click, which the tool keeps waiting
on:

| Line | What it means | What you do |
|---|---|---|
| `password page; Chrome runs headless, so this cannot be finished in the browser: rerun with --headless=false` | the tab reached the password page and the tool did not submit the password there: `--password-env` was not given, or the tool did not type (the `password: not typed` line before it says why) | run again with `--headless=false` and type the password yourself, or with `--password-env` |
| `the login needs you in the browser, but Chrome runs headless; login aborted: rerun with --headless=false` | the tool handed the tab over, or could not attach to it, in a headless Chrome; gcloud was stopped and the tool exits 1 | run again with `--headless=false` and finish the login in the window |
| `waiting for you: sign-in challenge; Chrome runs headless, ...` | a 2-Step Verification page in a headless Chrome | approve the prompt on your phone; for a challenge that needs typing, press Ctrl-C and run again with `--headless=false`, or, for the authenticator app, with `--otp-command` |
| `--keep-chrome needs --headless=false: ...` | `--keep-chrome` without `--headless=false`; exit 2, nothing was started | add `--headless=false`, or drop `--keep-chrome` |
| `--adc runs gcloud auth login and gcloud auth application-default login itself and takes no gcloud arguments` | `--adc` with gcloud arguments after `--`; exit 2, nothing was started | drop the arguments, or drop `--adc` and pass the one command after `--` |
| `refused the URL from gcloud: its client_id is not the one this gcloud command asks for; gcloud falls back to the default browser` | a gcloud command that the tool runs on its own (the default one or one of `--adc`) handed over a URL of the other one of gcloud's two OAuth clients than that command asks for. gcloud 595 does not do that: each command builds its URL with its own client, and a CLI login with the other client's id still asks for scopes the other client does not get, which the check refuses first. The line is a second line of defence against a gcloud that builds its URLs otherwise, such as another release or a wrapper given as `--gcloud`; the tool did not open the URL, and gcloud tries the system default browser | finish the login there, and check what `--gcloud` runs |

A click the tool refuses on the chooser or the consent page prints why and
hands the tab to you:

| Line | What it means | What you do |
|---|---|---|
| `account row: not clicking: the element became disabled; finish in the browser` or the same for `allow button` | the element was enabled when it was found but disabled at the hit test, after the mouse moved onto it; no mouse button event was sent | finish in the browser, or run again |
| `account row: not clicking: the element is disabled; finish in the browser` or `allow button: not clicking: the element is disabled; finish in the browser` | the one visible element was still disabled (`disabled` or `aria-disabled="true"`) 15 seconds after the tool began to wait for it. No mouse button event was sent; the tab is handed to you (in a headless Chrome, the login is aborted) | finish in the browser, or run again |
| `account row: not clicking: the page did not finish loading; finish in the browser` or `allow button: not clicking: the page did not finish loading; finish in the browser` | the page the click is for had not finished loading 5 seconds after the tool began to wait for it: its `document.readyState` was not `complete`, or the tab still showed the document before it. The tool did not look for the element and sent no mouse event; the tab is handed to you | finish in the browser, or run again |

### The password lines

These are all the lines the tool prints about the password. `(T)` stands for
the Go type of the error, as `(T, cdp code N)` when Chrome answered with a
DevTools protocol error whose code is `N`; no line ever holds the password or
page content.

At the start of the run, before anything is started, the tool checks
`--password-env` and the variable. Where `run` still reads its own flags,
before the first of gcloud's arguments and before `--`, `--password-env`
without a value, written with three dashes, or with its name misspelled
after one or two hyphens (such as `--Password-Env`) prints the usage text
and exits 2, as any unknown flag does. A form that does not start with a
plain hyphen, such as the flag written with an en dash or without dashes,
is not read as a flag there but as the first of gcloud's arguments. After
the first of gcloud's arguments or after `--` all these forms print the
line about the flag's place below instead. The rule recognizes the flag's
name in any case, with any separator or none, and in full-width characters
(U+FF01 to U+FF5E, as in `－－ｐａｓｓｗｏｒｄ－ｅｎｖ`), but not a name
with other letters: a typo such as `--pasword-env` after the first of
gcloud's arguments or after `--` is neither recognized nor refused. Such an
argument goes to gcloud, and the variable stays set, so every process the
run starts inherits it. The safe way is to paste the command as it is
written here. The other refusals are these lines:

| Line | What it means | What you do |
|---|---|---|
| `--password-env takes the name of an environment variable (letters, digits and _, not starting with a digit), not the password` | the value after the flag is not a plain variable name; exit 2, and the variable was not read | pass the variable's name |
| `--password-env must be a flag of run on its own, before gcloud's arguments and before --, and no other argument, not even the variable's name, may contain password-env in any case or with any separator` | an argument of `run` names the flag but is not the flag itself, with or without `--password-env` on the command line. The rule looks at every argument of `run`; an argument names the flag when, with every full-width character (U+FF01 to U+FF5E) read as its ASCII counterpart, lower-cased and with every character other than the letters a-z and the digits dropped, it contains `passwordenv`. So it covers the flag after the first of gcloud's arguments or after `--`, where it would have gone to gcloud; the flag taken by another flag as its value, as `--profile-directory` does when its own value is missing; a wrong dash, case or separator; a gcloud argument that merely contains the name; a value of one of `run`'s own flags that contains it, such as a profile directory or an account; and a variable whose own name contains it, such as `PASSWORD_ENV`, written after the flag or joined to it with `=`. Exit 2, and the variable was not read | put the flag among the tool's own flags, give every flag before it its value, keep the name out of every other argument, and keep the password in a variable whose name does not contain it |
| `--password-env may be given only once` | the flag was given more than once; exit 2, and no variable was read | give it once |
| `--password-env names a variable that the run itself uses (PATH, HOME, TMPDIR, BROWSER, GCLOUD_LOGIN_SOCK); keep the password in a variable of its own` | the name is one the run reads or sets for its own work or for gcloud; exit 2, and the variable was not read | use a name of its own |
| `the variable named by --password-env is unset or empty; nothing was started` | exit 2; an empty variable is removed from the tool's environment all the same | fill the variable on the same command line |
| `the variable named by --password-env does not hold valid UTF-8; nothing was started` | exit 2; the variable was removed from the tool's environment | check what fills the variable |
| `cannot remove the variable named by --password-env from the environment (T); nothing was started` | the system refused to remove the variable, so the run stops before any process could inherit it; exit 1. Not expected on macOS, where removing a variable does not fail | run without the flag and type the password yourself, and do not fill the variable either: a variable that is filled while the flag is absent is inherited by every process the run starts |
| `password: not typed: Chrome was already running; the password is typed only into a Chrome this run started` | printed right after `using the dedicated Chrome that runs on port N`; the password is dropped, and the run goes on as without the flag. Whether this run started the Chrome is known only as far as `lsof` run as you can tell: it does not see a process of another local account that listens on the loopback address | type the password yourself, or quit that Chrome and run again |

On the password page the attempt has one of three outcomes: nothing typed (a
`password: not typed:` line says why), typed and the page moved on, or typed
and the page did not move on, which includes text that was typed but not
submitted. The lines tell apart where it stopped: finding the field (the
`not typed` lines and `password field: clicked`), the browser and the page
taking the text (the lines after the click), and Google taking the password
(the last rows).

With `--password-env` given, no `password:` line is printed at all when
Chrome is not used, when the tab is not created or the tool cannot attach to
it, or when the run ends before the tab reaches the password page; the
summary then says `password typed: no`. The same holds for a run that ends
during the attempt, before the text was inserted: its output about the
password can then end with `password field: clicked` or `password field:
press outcome unknown, interrupted during dispatch`, or hold nothing about
it when the run ended before the click, and the summary says `password
typed: no`.

In a headless Chrome nobody can type the password, so on every row below
whose advice is to type it yourself the login is aborted instead; run again
with `--headless=false` to type it.

| Line | What it means | What you do |
|---|---|---|
| `password: not typed: the tab was handed to you earlier in this run` | an earlier step handed the tab to you, so nothing is automated any more | type the password yourself |
| `password: not typed: this run's click on the account row did not directly precede the page` | the password page did not come right after this run's account click: Google skipped the chooser (which `--login-hint` can cause), or another page came in between | type the password yourself; "Allow" is still clicked. In a headless Chrome nobody can type it, so the login is aborted |
| `password: not typed: N element(s) matched, M visible; need exactly one visible` | the page does not have exactly one visible `input[type="password"]`; Google's page may have changed | type the password yourself |
| `password: not typed: the field is disabled` | the one visible password field is disabled, by its own attribute, by `aria-disabled="true"` or by a disabled `fieldset` | type the password yourself |
| `password: not typed: the field is read-only` | the one visible password field is read-only | type the password yourself |
| `password: not typed:` followed by one of `the page did not finish loading`, `the selector query failed (T)`, `could not inspect every matched element`, `scrolling into view failed (T)`, `computing the click point failed (T)`, `the click point is outside the element box`, `moving the mouse failed (T)`, `recomputing the click point failed (T)`, `the element moved`, `the hit test failed (T)`, `the element is not rendered`, `another element is at the click point`, `the tab cannot be re-checked (T)`, `the page changed before the click`, `too close to the overall deadline` | the click sequence of step 5 refused the field before the press: no mouse button event was sent, although a refusal after the mouse moved to the field comes after that mouse-moved event; this is not a hand-over | type the password yourself |
| `password field: clicked` | the field was found and clicked | nothing |
| `password field: dispatching the press failed (T); finish in the browser`, `password field: press sent, dispatching the release failed (T); finish in the browser` or `password field: press outcome unknown, interrupted during dispatch` | the click on the field failed, or its outcome is unknown; nothing was typed and the tab is handed to you. The outcome is unknown for one of three causes: the run ended (gcloud exited, an interrupt, or the overall timeout); the press got no answer from Chrome within its own time limit of 5 seconds; or the connection to Chrome was lost or Chrome quit, which the DevTools library reports as a cancelled call | look at the tab and finish in the browser |
| `password: not typed:` followed by one of `the page changed after the click`, `the tab cannot be re-checked after the click (T)`, `the field cannot be checked after the click (T)`, `the field does not have the focus after the click`, `the field is disabled after the click`, `the field is read-only after the click`, `the main frame cannot be read (T)`, `the main frame is not the password page of the sign-in origin`, `too close to the overall deadline after the click` | the field was clicked, but a check before the text was sent failed. `the main frame is not the password page of the sign-in origin` means that the document Chrome reports for the tab is not `https://accounts.google.com/v3/signin/challenge/pwd` in the document in which the field was checked, or that a navigation away from it has started | type the password yourself |
| `password: not typed: the field is not empty` | the field already held something after the click, for example from Chrome's password manager or the page; nothing was typed or submitted | check the field and finish yourself |
| `password: typing failed (T); finish in the browser` | Chrome refused or did not answer `Input.insertText`; the tab is handed to you | finish in the browser |
| `password: typing outcome unknown, interrupted during dispatch` | the text was being sent when one of three things happened: the run ended (gcloud exited, an interrupt, or the overall timeout); Chrome did not answer within the call's own time limit of 5 seconds; or the connection to Chrome was lost or Chrome quit, which the DevTools library reports as a cancelled call. The text may be in the field, and the tab is handed to you | look at the tab: finish in the browser if gcloud still waits, otherwise close the tab |
| `password: typed, but the main frame cannot be read (T); no Enter sent; finish in the browser` or `password: typed, but the main frame is no longer the password page of the sign-in origin; no Enter sent; finish in the browser` | the text was sent, but before the Enter the tab's document could not be read, or was no longer the password page the text went into: another address, another document, or a navigation under way. Nothing was submitted; the text may still be in the field | finish in the browser, or close the tab |
| `password: the field did not take the typed text; no Enter sent; finish in the browser` | the text was sent, but the field does not hold as many characters as the password, or it lost the focus, was disabled or turned read-only: the page refused or changed input sent over DevTools. Nothing was submitted | finish in the browser |
| `password: typed, but the field cannot be checked (T); no Enter sent; finish in the browser` | the text was sent, but the check of the field before Enter could not be made; nothing was submitted | finish in the browser |
| `password: typed; the run ended before Enter was sent` | the run ended (gcloud exited, an interrupt, or the overall timeout) after the text was sent and before the Enter; nothing was submitted, and the text may still be in the field | close the tab, or finish in the browser if gcloud still waits |
| `password: typed, but too close to the overall deadline to send Enter; finish in the browser` | less than 2 seconds were left before the overall time limit after the text was sent; nothing was submitted | finish in the browser before gcloud gives up, or run again with a longer `--timeout` |
| `password: typed, sending Enter failed (T); finish in the browser`, `password: typed, Enter outcome unknown, interrupted during dispatch` or `password: typed, Enter sent, releasing the key failed (T); finish in the browser` | the text is in the field, but the Enter could not be sent completely; the tab is handed to you. The outcome is unknown for one of three causes: the run ended (gcloud exited, an interrupt, or the overall timeout); the key press got no answer from Chrome within its own time limit of 5 seconds; or the connection to Chrome was lost or Chrome quit, which the DevTools library reports as a cancelled call. The password may have been submitted or not | look at the tab: check the page and finish in the browser |
| `password: typed and submitted` | the text was inserted and checked, and Enter was sent | wait for the next line |
| `password: typed; the page moved on` | the tab left the password page within 15 seconds and the run goes on; or the run ended right after the Enter and the tool's last read of the tab saw another page than the one the password was submitted on, such as gcloud's page, the consent page or another challenge | approve on your phone if Google asks |
| `password: typed, but the page did not move on; finish in the browser` | the tab stayed on the password page for 15 seconds after Enter: Google rejected the password or ignored the submit. The tab is handed to you | read the page and finish in the browser |
| `password: typed and submitted; the run ended before the page changed` | the run ended (gcloud exited, an interrupt, or the overall timeout) after the Enter, before the tool saw the page move on or stay, and its last read of the tab still saw the page the password was submitted on, or could not read the tab | check the tab |

## Security notes

- The debug port listens on the loopback interface, where every local
  process can connect to it: the processes of other users of the Mac too,
  not only yours. On a signed-in profile that lets any of them act as you in
  that browser. So the dedicated Chrome runs only for the login and is
  closed afterwards (unless you pass `--keep-chrome` or it was already
  running). `--keep-chrome` needs `--headless=false`, so that a Chrome left
  running always has a window that shows it is there; a started Chrome that
  runs headless anyway (an executable given as `--chrome` can add switches)
  is closed, and the run says that it ignored `--keep-chrome`.
- The tool never uses port 9222, which the everyday Chrome uses for its
  approval-mode debugging, and it never connects to a websocket address other
  than `127.0.0.1` on the configured port.
- With `--password-env` the password travels from the variable to Chrome
  over the local DevTools connection, as the text of one `Input.insertText`
  command. Know what an environment variable exposes:
  - Every process inherits its parent's environment unless the variable is
    removed. The tool removes it from its own environment before it starts
    any process, so neither gcloud, Chrome, `lsof`, `ps`, `gcloud-login open`
    nor `open(1)` gets it. It does so only when `--password-env` comes before
    gcloud's arguments and before `--`; placed later, the flag would go to
    gcloud and the variable would stay, so the run refuses it, and so it
    does when another flag takes `--password-env` as its value or any other
    argument, the variable's own name included, contains the flag's name in
    any case and with any separator.
  - A variable that is filled while `--password-env` is not given is
    inherited by every process the run starts, gcloud and Chrome included.
    Fill it only on the command line of a run that names it; never `export`
    it.
  - Removing it does not hide it from the process list. On macOS (measured on
    macOS 27.3 with Go 1.27.4) `ps -E -p <pid>` and `ps eww <pid>`, run by
    the same user or by root, still show the variable and the password for the
    tool's own process for as long as the run lasts: they read the
    environment the process was started with, which removing the variable
    does not change. The tool does not re-start itself without the variable
    to avoid this.
  - Typing the password into the command line puts it into your shell history,
    and `export` in a shell profile keeps it in every shell and every process
    started from it; fill the variable as shown under "Typing the password".
  - A recording of the terminal (screen recording, `script(1)`, a terminal
    session log) records what is on the screen; `read -rs` and a secret
    manager keep the password off the screen, a password typed visibly does
    not.
  - The tool holds the password in its memory during the run and passes it
    to nothing but that one DevTools command. It does not wipe it: Go
    strings, the JSON of the DevTools message and Chrome hold copies that it
    cannot clear.
  - The password is your account's password, not a token for this login.
    The debug port on the signed-in profile is already a strong capability:
    any local process, of any user, can drive that browser, and while the
    password is in the field it can read the field, as it can read anything
    on the page.
  - The DevTools connection is a plain WebSocket on the loopback interface,
    not encrypted: root can read the password from it with a packet capture.
  - After a hand-over the typed text can still be in the field, where
    anything that can use the debug port can read it for as long as that
    Chrome runs. Finish the login or close the tab; `--keep-chrome` keeps
    such a Chrome open after the run.
  - Chrome may offer to save the password in the dedicated profile. Decline:
    otherwise the profile directory holds it from then on.
  - The password is typed only into a Chrome that this run started (step 6
    of "How it works"); a Chrome that was already listening on the port gets
    no password. That a Chrome is the one this run started is checked with
    `lsof` run as you, which does not see a process of another local account
    that listens on the loopback address.
  - Before the Enter the tool compares only the length of the field's value
    with that of the password. A page script that changes the text and keeps
    its length gets one submit of the changed text.
  - `Input.insertText` has no target element: the text goes to whatever has
    the focus. If the focus moves, or a new document arrives, in the
    milliseconds between the tool's focus check and the insertion, that
    receives the text. The checks after the insertion notice it and send no
    Enter, but the text cannot be taken back.
- The tool's lines never contain the password: they are fixed texts, and
  errors of the DevTools commands that carry it are shown by Go type only.
  The chromedp library's debug log stays off.
- It clicks only in the tab it created, only on the two known paths (and,
  with `--password-env`, on the password field of
  `accounts.google.com/v3/signin/challenge/pwd`), and
  only after it opened that tab with a URL that passed the check in step 3:
  one of gcloud's two `client_id`s with no scope beyond the ones gcloud asks
  for with it, and a `redirect_uri` on `localhost` with a port in 8085-8185.
  It recognises the chooser and the consent page by host and
  path alone and does not compare their query or content with gcloud's
  client or request. So when the tab is taken to another OAuth request
  before a click, for example by a URL typed into it or by an extension,
  the tool can click the account row and "Allow" for that request, and the
  authorization code then goes to that request's redirect address. With
  `--password-env` the tool also types the password for such a request when
  its password page comes right after the account click, so the password
  step no longer stands between that request and the "Allow" click. The tool
  also does not check which process wrote the URL to the hand-off socket:
  it takes the first URL that passes the check from any process of your
  user that reaches the socket.
- The tool's own output never contains a URL query, a fragment, page text or an
  attribute value: URLs are shown as host and path only (host only for
  loopback addresses), and errors from the network, the URL parser and the
  DevTools Protocol are shown as a fixed text with the Go error type. Errors
  from the operating system while the tool prepares the run, such as a wrong
  `--chrome` or `--gcloud` path, keep the system's message, which can name a
  path; they arise before the gcloud login command is started, or when it
  cannot be started, so no login URL exists yet. Note that gcloud itself
  prints the full authorization URL to stderr ("Your browser has been opened
  to visit: ..."); that line is gcloud's, not this tool's. It holds the
  request parameters such as `state`, not the authorization code.

## Known limits

- The paths and selectors (`div[role="link"][data-identifier="<account>"]` or
  `form[method="post" i] button[name="chooser[select]"]:has([data-email="<account>"])`
  on the chooser,
  `#submit_approve_access button` or `button#submit_approve_access` on the
  consent page,
  `input[type="password"]` on `/v3/signin/challenge/pwd`, and those that
  `--otp-command` uses, listed with the flag) are
  Google's and can change. When they do, the tool refuses the click and hands
  the tab to you, or for the password or code field types nothing and waits
  for you;
  it does not guess. In a headless Chrome both end the login instead.
- A page that changes the element after it finished loading, on hover or on
  a timer, still makes the tool refuse the click, by design: the wait for the
  load does not cover such a change, and the tool does not retry a click.
- When it attaches to the tab, the chromedp library evaluates one expression
  (`self`) in the page to tell a page from a worker. Everything else the tool
  reads from a page runs in an isolated world that the page's scripts cannot
  see, and the Runtime domain stays disabled.
- It does not read button labels, so the UI language of the Google pages does
  not matter, with one exception: with `--otp-command` it finds "Try another
  way" on the phone prompt by its English text. It is built for one user on
  one Mac.
- A headless run with `--password-env` and `--otp-command` has finished a
  login against Google with nobody at the Mac: the account row, the
  password, the authenticator code and "Allow". The other paths, such as a
  password that is not typed, a refused click or the waits on a challenge
  page, were tested against local stand-in pages only, and Google can change
  its pages at any time.
- A headless login through the lite pages was run against Google, but gives
  credentials that an organisation with Google Cloud reauthentication has
  gcloud confirm again (see "Headless Chrome"); the headful user agent avoids
  those pages. Google may still tell a headless Chrome apart by other means
  and serve it the lite pages or more challenges. When a click is refused, a
  run with `--outline-dir` shows the page; to finish the login, run with
  `--headless=false`.
- When Chrome has to be closed with SIGTERM because `Browser.close` could not
  be sent or Chrome refused it (the summary then says `started; sent SIGTERM
  because Browser.close failed: ...`), it leaves `SingletonLock`,
  `SingletonSocket` and `SingletonCookie` in the profile directory and a
  `com.google.Chrome.*` directory under `$TMPDIR`. The tool does not delete
  Chrome's files. The next start of the
  dedicated Chrome replaces the three entries; the directories under
  `$TMPDIR` stay, one per such close.
- If the tool itself is killed with SIGKILL, or crashes before its cleanup
  runs, the Chrome it started keeps running with its debug port open, and any
  local process, of any user, can drive that Chrome through the port until it
  is quit. `pgrep -f -- '--user-data-dir=.*/gcloud-login-chrome'` lists the
  processes of that Chrome (for the default profile directory); quitting that
  Chrome ends it.
