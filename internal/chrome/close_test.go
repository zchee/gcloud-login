package chrome

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	gocmp "github.com/google/go-cmp/cmp"
	"golang.org/x/sys/unix"

	"github.com/zchee/gcloud-login/internal/proc"
)

// standIn is a stand-in for a Chrome that start launched: a leader started as
// start starts Chrome, and a Browser for it with no DevTools connection and
// port 0, so that Browser.close cannot be sent.
type standIn struct {
	t *testing.T
	b *Browser
	// cmd is the leader as the test started it; its ProcessState tells
	// whether the shutdown code reaped it.
	cmd *exec.Cmd
	// exited is the leader's exit as the shutdown code sees it.
	exited <-chan struct{}
	// killed closes once the shutdown code has killed the group; it is nil
	// unless the stand-in holds the leader's exit back until then.
	killed chan struct{}
}

// newStandIn starts leader the way start starts Chrome. With holdExit the
// shutdown code learns of the leader's exit only after it has killed the
// group, as when the goroutine that observes the exit is not scheduled before
// the deadline.
func newStandIn(t *testing.T, leader *exec.Cmd, holdExit bool) *standIn {
	t.Helper()
	l, err := proc.Start(leader)
	if err != nil {
		t.Fatalf("starting the stand-in: %v", err)
	}
	// The group is killed through the unreaped leader. Once the leader is
	// reaped, by a Close or by the test, its id may name another process, so
	// the cleanup then does nothing rather than depend on the leader's
	// refusal after the reap.
	t.Cleanup(func() {
		if leader.ProcessState == nil {
			l.Stop(killGrace)
		}
	})
	s := &standIn{
		t:      t,
		b:      &Browser{ctx: t.Context(), cancel: func() {}, started: true, leader: l},
		cmd:    leader,
		exited: l.Exited(),
	}
	if holdExit {
		s.killed = make(chan struct{})
		s.exited = afterBoth(l.Exited(), s.killed)
	}
	return s
}

// afterBoth returns a channel that closes once a and b have closed.
func afterBoth(a, b <-chan struct{}) <-chan struct{} {
	out := make(chan struct{})
	go func() {
		<-a
		<-b
		close(out)
	}()
	return out
}

// kill kills the leader's group as Close does and then lets a held exit
// through. The shutdown code calls it at most once.
func (s *standIn) kill() {
	s.b.leader.KillGroup()
	if s.killed != nil {
		close(s.killed)
	}
}

// pid returns the leader's process id, which is also its group's id.
func (s *standIn) pid() int {
	return s.cmd.Process.Pid
}

// closeWithin closes the stand-in as Close does, with the grace deadline d.
func (s *standIn) closeWithin(ctx context.Context, d time.Duration) bool {
	graceful, err := s.b.closeWithin(ctx, d, s.exited, s.b.leader.Err, s.kill)
	if err != nil {
		s.t.Errorf("closing the stand-in: %v", err)
	}
	return graceful
}

// TestCloseSendsNothingNeedless checks two cases in which Close must not
// signal: a Chrome that has already quit by itself gets neither Browser.close
// nor SIGTERM, only the wait for its group and the reap, and a second Close
// returns the first result without sending anything or waiting.
func TestCloseSendsNothingNeedless(t *testing.T) {
	type outcome struct {
		Graceful, SecondGraceful     bool
		TermReason, SecondTermReason string
		Sent, Refused                int
		Reaped                       bool
	}
	tests := map[string]struct {
		// exitFirst lets the stand-in exit before Close, as when the owner
		// quits Chrome during the run.
		exitFirst bool
		want      outcome
		// within bounds the first Close; Close asks Chrome only after an lsof
		// that takes a moment, so a Close that asks nothing is faster.
		within time.Duration
	}{
		"success: Chrome quit by itself before Close": {
			exitFirst: true,
			want:      outcome{Graceful: true, SecondGraceful: true, Sent: 0, Refused: 0, Reaped: true},
			within:    time.Second,
		},
		"success: Chrome quits on the SIGTERM of the first Close": {
			want: outcome{
				Graceful:         true,
				SecondGraceful:   true,
				TermReason:       "cannot confirm that the started Chrome holds the debug port (*errors.errorString)",
				SecondTermReason: "cannot confirm that the started Chrome holds the debug port (*errors.errorString)",
				Sent:             1,
				Refused:          0,
				Reaped:           true,
			},
			within: 5 * time.Second,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			leader := exec.Command("/bin/sleep", "30")
			if tt.exitFirst {
				leader = exec.Command("/usr/bin/true")
			}
			s := newStandIn(t, leader, false)
			if tt.exitFirst {
				<-s.exited
			}
			start := time.Now()
			graceful, termReason, err := s.b.Close(t.Context())
			took := time.Since(start)
			if err != nil {
				t.Fatalf("Close() error = %v", err)
			}
			if took > tt.within {
				t.Errorf("Close() took %s, want at most %s", took, tt.within)
			}
			start = time.Now()
			second, secondReason, err := s.b.Close(t.Context())
			if err != nil {
				t.Fatalf("second Close() error = %v", err)
			}
			if took := time.Since(start); took > 100*time.Millisecond {
				t.Errorf("the second Close() took %s; it must return at once", took)
			}
			sent, refused := s.b.leader.Signals()
			got := outcome{Graceful: graceful, SecondGraceful: second, TermReason: termReason, SecondTermReason: secondReason, Sent: sent, Refused: refused, Reaped: s.cmd.ProcessState != nil}
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("Close (-want +got):\n%s", diff)
			}
		})
	}
}

// TestCloseReportsALostWatch closes a stand-in whose exit watch fails while
// Close waits: the failure kills the group, as proc does, and closes the
// exit. Close must report not graceful with an error whose text names no
// library detail, and the leader must be reaped only after the kill.
func TestCloseReportsALostWatch(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	type outcome struct {
		// TermSeen is true when the leader got the SIGTERM that Close sends
		// when Browser.close cannot be sent, before the watch failed.
		TermSeen   bool
		Graceful   bool
		ErrText    string
		Cause      bool
		MemberEnd  string
		LeaderEnd  string
		LateSignal bool
	}
	tests := map[string]struct {
		want outcome
	}{
		"error: the wait for the exit fails while Close waits": {
			want: outcome{
				TermSeen:  true,
				Graceful:  false,
				ErrText:   "lost the watch on the started Chrome's exit, so it was killed (syscall.Errno)",
				Cause:     true,
				MemberEnd: "signal: killed",
				LeaderEnd: "signal: killed",
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// The leader ignores SIGTERM and reports it, so the SIGTERM
			// fallback ends nothing and the kill that comes with the lost
			// watch is what ends the leader.
			leader := exec.Command(self)
			leader.Env = append(os.Environ(), fakeChromeEnv+"=term")
			out, err := leader.StdoutPipe()
			if err != nil {
				t.Fatalf("StdoutPipe: %v", err)
			}
			s := newStandIn(t, leader, false)
			lines := make(chan string, 4)
			go func() {
				for sc := bufio.NewScanner(out); sc.Scan(); {
					select {
					case lines <- sc.Text():
					default:
					}
				}
			}()
			select {
			case line := <-lines:
				if line != "ready" {
					t.Fatalf("the leader reported %q, want %q", line, "ready")
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("the leader did not report within 10s that it ignores SIGTERM")
			}
			m := startMember(t, s.pid(), "run")
			m.obs.await(t)
			l := s.b.leader
			watchErr := os.NewSyscallError("kevent", unix.EBADF)
			lost := make(chan struct{})
			termSeen := make(chan bool, 1)
			go func() {
				// The wait fails once Close has asked the leader to quit
				// and waits for its exit.
				seen := false
				select {
				case line := <-lines:
					seen = line == "term"
				case <-time.After(10 * time.Second):
				}
				termSeen <- seen
				// What proc does when the wait fails: kill the group while
				// the leader is unreaped, then report the exit.
				l.KillGroup()
				close(lost)
			}()
			failed := func() error {
				select {
				case <-lost:
					return watchErr
				default:
					return nil
				}
			}
			graceful, err := s.b.closeWithin(t.Context(), 5*time.Second, lost, failed, s.kill)
			got := outcome{TermSeen: <-termSeen, Graceful: graceful, Cause: errors.Is(err, unix.EBADF), MemberEnd: m.end()}
			if err != nil {
				got.ErrText = err.Error()
			}
			if s.cmd.ProcessState != nil {
				got.LeaderEnd = s.cmd.ProcessState.String()
			}
			got.LateSignal = l.Signal(0)
			if diff := gocmp.Diff(tt.want, got); diff != "" {
				t.Errorf("Close after a lost watch (-want +got):\n%s", diff)
			}
		})
	}
}
