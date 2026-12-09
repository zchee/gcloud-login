package chrome

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	gocmp "github.com/google/go-cmp/cmp"

	"github.com/zchee/gcloud-login/internal/chrometest"
	"github.com/zchee/gcloud-login/internal/proc"
)

// With closerEnv set to a profile directory, the test binary is a closer: a
// process of a terminal's foreground group that starts a headless Chrome on
// that profile and on the port in closerPortEnv through Ensure, and closes it
// with Close once the terminal's first Ctrl-C has reached it, as a run does
// after Ctrl-C. Like the program it takes SIGINT with signal.Notify, so that
// the processes it starts get SIGINT's default action, as the program's do. It
// prints "ready <Chrome's pid>" once Chrome runs and, after Close,
// "closed graceful=<bool> sigterm=<quoted termReason> err=<error>".
//
// When Close has not returned within closeBound, the closer kills the group
// of the Chrome it started and Chrome itself, waits up to killGrace for
// Chrome's exit, prints "close hung" and exits with closeHungExit: Chrome is
// its child, which the test does not signal, so the closer ends it before it
// exits rather than leave it running.
const (
	closerEnv     = "GCLOUD_LOGIN_TEST_CLOSER"
	closerPortEnv = "GCLOUD_LOGIN_TEST_CLOSER_PORT"
	closeHungExit = 4

	// closeBound is longer than a Close can take that works: closeTimeout
	// and the killGrace after a kill, with time to spare.
	closeBound = closeTimeout + killGrace + 8*time.Second
	// closerBound is the test's own bound on the whole run of the closer:
	// Ensure, which gives up after 30s, the wait of up to 10s for the first
	// Ctrl-C, closeBound and the killGrace after it, with time to spare.
	closerBound = 90 * time.Second
)

func closer(profile string) int {
	ints := make(chan os.Signal, 64)
	signal.Notify(ints, syscall.SIGINT)
	port, err := strconv.Atoi(os.Getenv(closerPortEnv))
	if err != nil {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b, err := Ensure(ctx, Config{
		Binary:      chrometest.Binary,
		UserDataDir: profile,
		Port:        port,
		// Without component updates Chrome leaves no
		// com.google.Chrome.chrome_chrome_url_fetcher_.* directory under
		// $TMPDIR.
		extraArgs: []string{"--headless=new", "--disable-component-update"},
	})
	if err != nil {
		fmt.Printf("ensure failed: %v\n", err)
		return 3
	}
	fmt.Printf("ready %d\n", b.leader.Pid())
	select {
	case <-ints:
	case <-time.After(10 * time.Second):
	}
	// The later signals are taken and dropped, as the program does.
	go func() {
		for range ints {
		}
	}()
	closed := make(chan string, 1)
	go func() {
		graceful, termReason, err := b.Close(context.Background())
		closed <- fmt.Sprintf("closed graceful=%t sigterm=%q err=%v", graceful, termReason, err)
	}()
	select {
	case line := <-closed:
		fmt.Println(line)
		return 0
	case <-time.After(closeBound):
		// Chrome is reaped only by Close, after its exit; the leader refuses
		// the kill once Close has reaped it, as for Close's own signals.
		b.leader.KillGroup()
		select {
		case <-b.leader.Exited():
		case <-time.After(killGrace):
		}
		fmt.Println("close hung")
		return closeHungExit
	}
}

// TestCloseSendsBrowserCloseDuringCtrlC closes a started headless Chrome while
// Ctrl-C is pressed again and again at the terminal. The terminal sends SIGINT
// to every process of its foreground group, which the program and the helper
// processes it starts belong to, and Chrome does not. The program ignores the
// later signals; the check before Browser.close must not fail because of them
// either, so Chrome must quit on Browser.close: exit_type "Normal" and no
// Singleton entries left. A Chrome that got SIGTERM instead records
// "SessionEnded" and leaves the entries and its socket directory under
// $TMPDIR.
//
// The closer is a child of the test that leads its own process group, which
// stands for the terminal's foreground group; only that group is signalled,
// and only until the closer is reaped. A closer that has not ended within
// closerBound is killed with its group, and the test fails.
func TestCloseSendsBrowserCloseDuringCtrlC(t *testing.T) {
	if _, err := os.Stat(chrometest.Binary); err != nil {
		t.Fatalf("this test needs Google Chrome at %q: %v", chrometest.Binary, err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	type outcome struct {
		Closed    string
		ExitType  string
		Singleton []string
	}
	tests := map[string]struct {
		// every is the interval between two SIGINTs to the group.
		every time.Duration
		want  outcome
	}{
		"success: Ctrl-C every 5ms while Close runs does not turn Browser.close into SIGTERM": {
			every: 5 * time.Millisecond,
			want:  outcome{Closed: `closed graceful=true sigterm="" err=<nil>`, ExitType: "Normal"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			profile := filepath.Join(t.TempDir(), "profile")
			// Registered after t.TempDir, so it runs before the profile is
			// removed. A Chrome that did not quit through Browser.close left
			// its socket directory under $TMPDIR, named in the profile.
			t.Cleanup(func() { chrometest.RemoveSocketDir(t, chrometest.SocketDir(profile)) })
			cmd := exec.Command(self)
			cmd.Env = append(os.Environ(), closerEnv+"="+profile, closerPortEnv+"="+strconv.Itoa(chrometest.FreePort(t)))
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatalf("StdoutPipe: %v", err)
			}
			// proc.Start makes the closer lead a process group of its own and
			// watches its exit without reaping it, so that the closer's id and
			// its group's stay its own until the test reaps it.
			closerProc, err := proc.Start(cmd)
			if err != nil {
				t.Fatalf("starting the closer: %v", err)
			}
			pgid := cmd.Process.Pid
			// The watchdog bounds the closer's whole run by closerBound, so
			// that a closer that hangs fails the test then and does not hold
			// it until the package timeout. It kills only the closer and the
			// group the closer leads, and it has returned before the test
			// reaps the closer, so none of its signals can follow the reap.
			var killed bool
			watched := make(chan struct{})
			go func() {
				defer close(watched)
				select {
				case <-closerProc.Exited():
				case <-time.After(closerBound):
					killed = true
					closerProc.KillGroup()
				}
			}()
			// reap waits for the closer's exit, which the watchdog bounds, and
			// for the watchdog to return, and then reaps the closer.
			reap := func() *os.ProcessState {
				<-closerProc.Exited()
				<-watched
				return closerProc.Reap()
			}
			lines := make(chan string, 8)
			go func() {
				defer close(lines)
				for sc := bufio.NewScanner(out); sc.Scan(); {
					lines <- sc.Text()
				}
			}()

			var chromePID int
			select {
			case line, ok := <-lines:
				if pid, found := strings.CutPrefix(line, "ready "); ok && found {
					chromePID, _ = strconv.Atoi(pid)
				}
				if chromePID <= 1 {
					reap()
					t.Fatalf("the closer reported %q, want the pid of the Chrome it started", line)
				}
			case <-time.After(40 * time.Second):
				// The closer ends by itself: Ensure gives up after 30s.
				reap()
				t.Fatalf("the closer did not start Chrome within 40s")
			}

			// The SIGINTs go to the group the closer leads, a group this test
			// created through proc.Start, while the closer is not reaped, so
			// that the group id is still its own; Chrome leads a group of its
			// own.
			if pgid <= 1 || pgid != cmd.Process.Pid {
				reap()
				t.Fatalf("refusing to signal process group %d: it is not the closer the test started", pgid)
			}
			var (
				closed string
				sent   int
			)
			tick := time.NewTicker(tt.every)
		burst:
			for end := time.Now().Add(30 * time.Second); time.Now().Before(end); {
				if syscall.Kill(-pgid, syscall.SIGINT) == nil {
					sent++
				}
				select {
				case line, ok := <-lines:
					if !ok {
						break burst
					}
					if strings.HasPrefix(line, "closed ") {
						closed = line
						break burst
					}
				case <-tick.C:
				}
			}
			tick.Stop()
			// The last signal has gone out; the closer is reaped now. Its
			// output ends when it exits, which the watchdog bounds.
			for range lines {
			}
			switch ps := reap(); {
			case killed:
				t.Errorf("the closer did not end within %s, so the watchdog killed it and its group", closerBound)
			case ps != nil && ps.ExitCode() == closeHungExit:
				t.Errorf("Close did not return within %s, so the closer killed its Chrome's group and exited", closeBound)
			case ps == nil || !ps.Success():
				t.Errorf("the closer ended with %v", ps)
			}
			t.Logf("%d SIGINTs to the closer's group; it reported %q", sent, closed)
			if sent < 2 {
				t.Errorf("only %d SIGINT(s) were sent, so none came while Close ran", sent)
			}

			// Chrome is not a child of the test; its group is read from the
			// kernel, which sends nothing to it.
			for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				members, err := proc.Members(chromePID)
				if err != nil {
					t.Fatalf("reading Chrome's group %d: %v", chromePID, err)
				}
				if len(members) == 0 {
					break
				}
				if time.Now().After(end) {
					t.Fatalf("processes of Chrome's group %d still exist 5s after the closer ended: %+v", chromePID, members)
				}
			}
			got := outcome{Closed: closed, ExitType: exitType(t, profile)}
			for _, n := range []string{"SingletonCookie", "SingletonLock", "SingletonSocket"} {
				if _, err := os.Lstat(filepath.Join(profile, n)); err == nil {
					got.Singleton = append(got.Singleton, n)
				}
			}
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("Chrome closed during Ctrl-C (-want +got):\n%s", diff)
			}
		})
	}
}
