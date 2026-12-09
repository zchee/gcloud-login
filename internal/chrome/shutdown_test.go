package chrome

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	gocmp "github.com/google/go-cmp/cmp"

	"github.com/zchee/gcloud-login/internal/chrometest"
)

// observerScript is a member of a stand-in's process group that reports, by
// appending to the file $2, what it sees of the group leader $1 while it
// runs: "pid <own pid>" once, "beat" on every round, and "reaped" on every
// round in which the leader is no longer listed at all, which happens only
// after it was reaped. With $3 = "exit-after-leader" it exits by itself 300ms
// after the leader has exited, like a renderer that outlives Chrome's main
// process for a moment; otherwise it runs until it is killed, for at most
// about 12s.
const observerScript = `leader=$1 out=$2 mode=$3
echo "pid $$" >> "$out"
i=0
while [ "$i" -lt 250 ]; do
	st=$(/bin/ps -o stat= -p "$leader")
	case $st in
	"") echo reaped >> "$out" ;;
	esac
	if [ "$mode" = exit-after-leader ]; then
		case $st in ""|*Z*|*E*) /bin/sleep 0.3; exit 0 ;; esac
	fi
	echo beat >> "$out"
	/bin/sleep 0.02
	i=$((i + 1))
done
`

// observer is what an observer script reported.
type observer struct {
	out string
}

// writeObserver writes the observer script into a temporary directory and
// returns its path and a fresh report file.
func writeObserver(t *testing.T) (script string, o observer) {
	t.Helper()
	dir := t.TempDir()
	script = filepath.Join(dir, "observer.sh")
	if err := os.WriteFile(script, []byte(observerScript), 0o600); err != nil {
		t.Fatalf("writing the observer: %v", err)
	}
	return script, observer{out: filepath.Join(dir, "observer.out")}
}

// counts returns whether the observer wrote its pid line, which it writes
// first, and how many beats and reaped lines it wrote. A report that cannot
// be read counts as nothing written.
func (o observer) counts() (started bool, beats, reaped int) {
	raw, err := os.ReadFile(o.out)
	if err != nil {
		return false, 0, 0
	}
	for line := range strings.Lines(string(raw)) {
		switch l := strings.TrimSpace(line); {
		case strings.HasPrefix(l, "pid "):
			started = true
		case l == "beat":
			beats++
		case l == "reaped":
			reaped++
		}
	}
	return started, beats, reaped
}

// await waits up to 5s until the observer has run one round.
func (o observer) await(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, beats, _ := o.counts(); beats > 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("the observer did not run a round within 5s")
		}
	}
}

// reapsSeen returns in how many rounds the observer saw the leader reaped. It
// fails the test unless the observer reported that it started and ran at
// least one round: a missing or empty report would read as a leader that was
// never seen reaped.
func (o observer) reapsSeen(t *testing.T) int {
	t.Helper()
	started, beats, reaped := o.counts()
	if !started || beats == 0 {
		t.Fatalf("the observer reported no run (pid line: %t, beats: %d), so its report proves nothing", started, beats)
	}
	return reaped
}

// runsOn reports whether the observer still writes beats during the next 300ms.
func (o observer) runsOn() bool {
	_, before, _ := o.counts()
	time.Sleep(300 * time.Millisecond)
	_, after, _ := o.counts()
	return after > before
}

// member is a second process of a stand-in's group, an observer script that
// is a child of the test. It is reaped only by end or by the cleanup, in the
// goroutine that may also kill it, so that it is never signalled after the
// reap.
type member struct {
	cmd    *exec.Cmd
	obs    observer
	reaped bool
}

// startMember starts an observer script of mode in the process group pgid.
func startMember(t *testing.T, pgid int, mode string) *member {
	t.Helper()
	script, obs := writeObserver(t)
	cmd := exec.Command("/bin/sh", script, strconv.Itoa(pgid), obs.out, mode)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the member: %v", err)
	}
	m := &member{cmd: cmd, obs: obs}
	t.Cleanup(func() {
		if m.reaped {
			return
		}
		// Unreaped, alive or a zombie, the member's id is still its own.
		if m.state() == "running" {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	return m
}

// state returns "running" when the member still runs, "ended" when it is a
// zombie, in exit or reaped. It reads the kernel's view without reaping.
func (m *member) state() string {
	if m.reaped {
		return "ended"
	}
	out, _ := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(m.cmd.Process.Pid)).Output()
	switch st := strings.TrimSpace(string(out)); {
	case st == "", strings.ContainsAny(st, "ZE"):
		return "ended"
	}
	return "running"
}

// end waits up to 5s for the member to end, reaps it and returns how it
// ended.
func (m *member) end() string {
	for deadline := time.Now().Add(5 * time.Second); m.state() == "running"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			return "still running 5s later"
		}
	}
	_ = m.cmd.Wait()
	m.reaped = true
	return m.cmd.ProcessState.String()
}

// holdListeners creates the FIFO that the listeners the test binary starts
// during the test hold (see holdEnv) and keeps its write end open until the
// cleanup. The cleanup closes it, which ends every such listener, and waits
// until the port is free. No listener is signalled: it is not a child of the
// test, and its id may have been handed to another process once it was
// reaped.
func holdListeners(t *testing.T, port int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hold")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("creating the hold FIFO: %v", err)
	}
	// O_RDWR opens a FIFO without waiting for a reader, and the descriptor
	// counts as its writer until it is closed.
	w, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("opening the hold FIFO: %v", err)
	}
	t.Setenv(holdEnv, path)
	t.Cleanup(func() {
		_ = w.Close()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if v4, _ := listening(context.WithoutCancel(t.Context()), port); !v4 {
				return
			}
			if time.Now().After(end) {
				t.Errorf("port %d still listens after the test", port)
				return
			}
		}
	})
}

// TestCloseWaitsForTheGroup closes started stand-ins that Browser.close cannot
// reach and whose leader, /bin/sleep, exits on the SIGTERM Close sends then,
// as Chrome does. Close reports a graceful exit only when no member of the
// leader's process group had to be killed, and when it returns no member runs
// any more: a member that outlives the leader for a moment is waited for, one
// that keeps running is killed at the deadline.
func TestCloseWaitsForTheGroup(t *testing.T) {
	type outcome struct {
		Graceful bool
		// MemberAtReturn is "none", "running" or "ended" when Close returned.
		MemberAtReturn string
		// MemberEnd is how the member ended.
		MemberEnd string
	}
	tests := map[string]struct {
		// member is the observer mode of a second member, "" for none.
		member string
		// deadline, when not zero, replaces Close's 10s grace deadline.
		deadline time.Duration
		want     outcome
	}{
		"success: no other member in the group": {
			want: outcome{Graceful: true, MemberAtReturn: "none", MemberEnd: "none"},
		},
		"success: a member that outlives the leader for a moment is waited for": {
			member: "exit-after-leader",
			want:   outcome{Graceful: true, MemberAtReturn: "ended", MemberEnd: "exit status 0"},
		},
		"error: a member that keeps running is killed at the deadline": {
			member:   "run",
			deadline: time.Second,
			want:     outcome{Graceful: false, MemberAtReturn: "ended", MemberEnd: "signal: killed"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t, exec.Command("/bin/sleep", "30"), false)
			var m *member
			if tt.member != "" {
				m = startMember(t, s.pid(), tt.member)
			}
			start := time.Now()
			var graceful bool
			if tt.deadline == 0 {
				var err error
				if graceful, _, err = s.b.Close(t.Context()); err != nil {
					t.Fatalf("Close() error = %v", err)
				}
			} else {
				graceful = s.closeWithin(t.Context(), tt.deadline)
			}
			got := outcome{Graceful: graceful, MemberAtReturn: "none", MemberEnd: "none"}
			if m != nil {
				got.MemberAtReturn = m.state()
				got.MemberEnd = m.end()
			}
			t.Logf("closed after %s", time.Since(start))
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("closing the stand-in (-want +got):\n%s", diff)
			}
		})
	}
}

// TestNoSignalAfterTheReap closes a stand-in whose leader, /bin/cat, has
// exited by itself while a member of its group keeps running, and whose exit
// reaches the shutdown code only after the shutdown code killed the group at
// the deadline, as when the goroutine that observes the exit is not scheduled
// in time. The member watches the leader until the kill ends it: it must
// never see the leader reaped, because a signal sent by id after the reap
// could reach a process that got the id in the meantime.
func TestNoSignalAfterTheReap(t *testing.T) {
	type outcome struct {
		Graceful bool
		// MemberEnd is how the member ended.
		MemberEnd string
		// SawReap is true when the member saw the leader reaped before the
		// kill reached it.
		SawReap bool
	}
	tests := map[string]struct {
		want outcome
	}{
		"error: the exit is seen only after the kill at the deadline": {
			want: outcome{Graceful: false, MemberEnd: "signal: killed", SawReap: false},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			leader := exec.Command("/bin/cat")
			stdin, err := leader.StdinPipe()
			if err != nil {
				t.Fatalf("StdinPipe: %v", err)
			}
			s := newStandIn(t, leader, true)
			m := startMember(t, s.pid(), "run")
			// The leader exits only once the member runs, so that the member
			// watches the leader from its exit until the kill.
			m.obs.await(t)
			if err := stdin.Close(); err != nil {
				t.Fatalf("closing the leader's input: %v", err)
			}
			// The leader has exited before the shutdown code starts; the
			// stand-in holds that exit back until the shutdown code's kill.
			select {
			case <-s.b.leader.Exited():
			case <-time.After(5 * time.Second):
				t.Fatalf("the leader did not exit within 5s after its input closed")
			}
			graceful := s.closeWithin(t.Context(), 300*time.Millisecond)
			got := outcome{Graceful: graceful, MemberEnd: m.end()}
			got.SawReap = m.obs.reapsSeen(t) > 0
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("closing the stand-in (-want +got):\n%s", diff)
			}
		})
	}
}

// TestStartCleansUpAfterAnExitedProcess starts stand-ins through Ensure that
// exit while start still waits for the debug port: one at once, one after it
// started a listener on the port. Both leave the observer, and the second
// also the listener, in their process group. Whatever start returns, nothing the stand-in
// started may run on afterwards, and the observer must never have seen the
// stand-in reaped before the cleanup's signal reached it.
func TestStartCleansUpAfterAnExitedProcess(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	type outcome struct {
		KnownError        bool
		ObserverRunsAfter bool
		ObserverSawReap   bool
		PortListens       bool
	}
	tests := map[string]struct {
		// listener makes the stand-in start the test binary as a listener on
		// the debug port, in the stand-in's process group, before it exits.
		listener bool
		want     outcome
	}{
		"error: the spawned process exits at once": {
			want: outcome{KnownError: true},
		},
		"error: the spawned process starts a listener on the port in its group and exits": {
			listener: true,
			want:     outcome{KnownError: true},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			script, obs := writeObserver(t)
			pidFile := filepath.Join(dir, "listener-pid")
			standIn := filepath.Join(dir, "chrome")
			// The stand-in goes on only once the observer has run a round,
			// so that the observer watches the stand-in's exit.
			body := "#!/bin/sh\n/bin/sh \"$TEST_OBSERVER\" \"$$\" \"$TEST_OBSERVER_OUT\" run &\n" +
				"until /usr/bin/grep -qx beat \"$TEST_OBSERVER_OUT\" 2>/dev/null; do /bin/sleep 0.01; done\n"
			if tt.listener {
				body += "GCLOUD_LOGIN_TEST_FAKE_CHROME=listener GCLOUD_LOGIN_TEST_PIDFILE=\"$TEST_PIDFILE\" \"$TEST_BINARY\" \"$@\" &\n" +
					"while [ ! -s \"$TEST_PIDFILE\" ]; do /bin/sleep 0.01; done\n"
			}
			body += "exit 0\n"
			if err := os.WriteFile(standIn, []byte(body), 0o700); err != nil {
				t.Fatalf("writing the stand-in: %v", err)
			}
			t.Setenv("TEST_OBSERVER", script)
			t.Setenv("TEST_OBSERVER_OUT", obs.out)
			t.Setenv("TEST_PIDFILE", pidFile)
			t.Setenv("TEST_BINARY", self)
			t.Setenv(fakeMarkerEnv, filepath.Join(dir, "requests"))
			port := chrometest.FreePort(t)
			// A listener that the cleanup under test left running ends when
			// the test does.
			holdListeners(t, port)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			b, err := Ensure(ctx, Config{Binary: standIn, UserDataDir: filepath.Join(dir, "profile"), Port: port})
			if b != nil {
				b.Release()
				t.Fatalf("Ensure() returned a browser for a stand-in that is not Chrome")
			}
			t.Logf("Ensure() error: %v", err)
			got := outcome{
				KnownError:        errors.Is(err, ErrExitedAtOnce) || errors.Is(err, ErrNotOwned),
				ObserverRunsAfter: obs.runsOn(),
			}
			got.ObserverSawReap = obs.reapsSeen(t) > 0
			got.PortListens, _ = listening(t.Context(), port)
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("after Ensure (-want +got):\n%s", diff)
			}
		})
	}
}
