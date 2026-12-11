//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"dh-fwd/internal/exitcode"
)

// Synthetic values. They only exist to prove where private data does and does
// not travel.
const (
	viewerSecret = "synthetic-viewer-secret-4f1a"
	bridgeSecret = "synthetic-bridge-secret-9c27"
)

type logBuffer struct {
	mu    sync.Mutex
	lines []string
}

func (b *logBuffer) logf(format string, args ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lines = append(b.lines, fmt.Sprintf(format, args...))
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.lines, "\n")
}

func fastTiming() timing {
	return timing{
		startup:    5 * time.Second,
		poll:       10 * time.Millisecond,
		grace:      time.Second,
		minDelay:   5 * time.Millisecond,
		maxDelay:   20 * time.Millisecond,
		stable:     time.Hour, // nothing counts as a stable run unless a test says so
		maxCrashes: 3,
	}
}

// lab is a supervisor wired to shell-script stand-ins for the two programs.
type lab struct {
	t       *testing.T
	dir     string
	log     *logBuffer
	sup     *supervisor
	cancel  context.CancelFunc
	stopped chan struct{}
}

// newLab writes the stand-ins. Each records its standard input, arguments,
// environment and process id, then runs body. "@DIR@" in body is the lab
// directory.
func newLab(t *testing.T, viewerBody, bridgeBody string) *lab {
	t.Helper()
	l := &lab{t: t, dir: t.TempDir(), log: &logBuffer{}}
	l.stub("viewer", viewerBody)
	l.stub("bridge", bridgeBody)
	l.write("viewer.json", `{"username":"viewer","password":"`+viewerSecret+`"}`+"\n")
	l.write("bridge.json", `{"serial":"SYNTHETIC","password":"`+bridgeSecret+`"}`+"\n")
	l.sup = &supervisor{
		opts: options{
			listen:       "127.0.0.1:18999",
			viewerBin:    l.path("viewer"),
			bridgeBin:    l.path("bridge"),
			viewerConfig: l.path("viewer.json"),
			bridgeConfig: l.path("bridge.json"),
		},
		timing: fastTiming(),
		logf:   l.log.logf,
		ready:  l.viewerStarted,
	}
	return l
}

// viewerStarted is the lab's readiness probe. Like a real viewer, which answers
// only once it is running, it succeeds only after the stand-in has started.
func (l *lab) viewerStarted(context.Context) error {
	deadline := time.Now().Add(5 * time.Second)
	for !l.exists("viewer.starts") {
		if time.Now().After(deadline) {
			return errors.New("the viewer stand-in never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return nil
}

func (l *lab) path(name string) string { return filepath.Join(l.dir, name) }

func (l *lab) write(name, content string) {
	l.t.Helper()
	if err := os.WriteFile(l.path(name), []byte(content), 0o600); err != nil {
		l.t.Fatal(err)
	}
}

func (l *lab) stub(name, body string) {
	l.t.Helper()
	script := "#!/bin/sh\n" +
		"cat > \"@DIR@/@NAME@.stdin\"\n" +
		"echo $$ >> \"@DIR@/@NAME@.pids\"\n" +
		"printf '%s\\n' \"$*\" > \"@DIR@/@NAME@.args\"\n" +
		"env > \"@DIR@/@NAME@.env\"\n" +
		"echo start >> \"@DIR@/@NAME@.starts\"\n" +
		body + "\n"
	script = strings.NewReplacer("@DIR@", l.dir, "@NAME@", name).Replace(script)
	if err := os.WriteFile(l.path(name), []byte(script), 0o755); err != nil {
		l.t.Fatal(err)
	}
}

func (l *lab) read(name string) string {
	data, _ := os.ReadFile(l.path(name))
	return string(data)
}

func (l *lab) exists(name string) bool {
	_, err := os.Stat(l.path(name))
	return err == nil
}

func (l *lab) starts(name string) int {
	return strings.Count(l.read(name+".starts"), "start")
}

func (l *lab) pids(name string) []int {
	var pids []int
	for _, field := range strings.Fields(l.read(name + ".pids")) {
		if pid, err := strconv.Atoi(field); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// assertGone fails if any process the named stand-in ever ran is still alive.
func (l *lab) assertGone(name string) {
	l.t.Helper()
	pids := l.pids(name)
	if len(pids) == 0 {
		l.t.Errorf("the %s never ran", name)
	}
	for _, pid := range pids {
		if syscall.Kill(pid, 0) == nil {
			l.t.Errorf("the %s (pid %d) is still running", name, pid)
		}
	}
}

func (l *lab) start() {
	l.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel = cancel
	l.stopped = make(chan struct{})
	go func() {
		defer close(l.stopped)
		l.sup.run(ctx)
	}()
	l.t.Cleanup(func() { l.stop() })
}

// stop cancels the supervisor and returns how long it took to finish.
func (l *lab) stop() time.Duration {
	l.t.Helper()
	began := time.Now()
	l.cancel()
	select {
	case <-l.stopped:
	case <-time.After(15 * time.Second):
		l.t.Error("the supervisor did not stop")
	}
	return time.Since(began)
}

func (l *lab) waitFor(what string, condition func() bool) {
	l.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			l.t.Fatalf("timed out waiting for %s\nsupervisor log:\n%s", what, l.log)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (l *lab) waitLog(text string) {
	l.t.Helper()
	l.waitFor("a log line containing "+strconv.Quote(text), func() bool { return strings.Contains(l.log.String(), text) })
}

// stillRunning reports whether the supervisor itself is still up.
func (l *lab) stillRunning() bool {
	select {
	case <-l.stopped:
		return false
	default:
		return true
	}
}

const sleepForever = "exec sleep 300"

func TestPrivateConfigReachesChildrenOnlyThroughStandardInput(t *testing.T) {
	l := newLab(t, sleepForever, sleepForever)
	l.start()
	l.waitFor("both programs to start", func() bool { return l.starts("viewer") == 1 && l.starts("bridge") == 1 })

	for _, name := range []string{"viewer", "bridge"} {
		if got, want := l.read(name+".stdin"), l.read(name+".json"); got != want {
			t.Errorf("the %s received %q on standard input, want the contents of its file %q", name, got, want)
		}
		for _, file := range []string{name + ".args", name + ".env"} {
			for _, private := range []string{viewerSecret, bridgeSecret, "viewer.json", "bridge.json"} {
				if strings.Contains(l.read(file), private) {
					t.Errorf("%s contains %q", file, private)
				}
			}
		}
	}
	if got := strings.TrimSpace(l.read("viewer.args")); got != "-listen 127.0.0.1:18999" {
		t.Errorf("viewer arguments %q", got)
	}
	if got := strings.TrimSpace(l.read("bridge.args")); got != "" {
		t.Errorf("the bridge must be started without arguments, got %q", got)
	}

	l.stop()
	for _, private := range []string{viewerSecret, bridgeSecret} {
		if strings.Contains(l.log.String(), private) {
			t.Errorf("the supervisor log contains %q", private)
		}
	}
	l.assertGone("viewer")
	l.assertGone("bridge")
}

func TestRejectedBridgeConfigurationHaltsWithoutRestarting(t *testing.T) {
	for _, status := range []int{exitcode.Auth, exitcode.Config} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			l := newLab(t, sleepForever, fmt.Sprintf("exit %d", status))
			l.start()
			l.waitLog("HALTED: the bridge exited with status " + strconv.Itoa(status))

			l.assertGone("viewer") // both programs are stopped before the halt is reported
			time.Sleep(200 * time.Millisecond)
			if n := l.starts("bridge"); n != 1 {
				t.Errorf("the bridge was started %d times, want 1", n)
			}
			if n := l.starts("viewer"); n != 1 {
				t.Errorf("the viewer was started %d times, want 1", n)
			}
			if !l.stillRunning() {
				t.Error("the supervisor exited; staying up keeps a container restart policy from retrying the rejected login")
			}
			if !strings.Contains(l.log.String(), "Not restarting automatically") {
				t.Errorf("the log does not say what to do:\n%s", l.log)
			}
		})
	}
}

func TestTransientBridgeFailuresAreRetriedIndefinitely(t *testing.T) {
	for _, status := range []int{exitcode.Retry, exitcode.NotFound} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			// More failures than maxCrashes: these must not count as crashes.
			body := fmt.Sprintf(`for n in 1 2 3 4; do
  if [ ! -e "@DIR@/failed$n" ]; then : > "@DIR@/failed$n"; exit %d; fi
done
exec sleep 300`, status)
			l := newLab(t, sleepForever, body)
			l.start()
			l.waitFor("the bridge to run a fifth time", func() bool { return l.starts("bridge") == 5 })

			if log := l.log.String(); strings.Contains(log, "HALTED") || !strings.Contains(log, "restarting in") {
				t.Errorf("unexpected log:\n%s", log)
			}
			if n := l.starts("viewer"); n != 1 {
				t.Errorf("the viewer was restarted along with the bridge: %d starts", n)
			}
		})
	}
}

func TestRepeatedUnexpectedBridgeExitsHalt(t *testing.T) {
	cases := []struct{ name, body, last string }{
		{"exit0", "exit 0", "status 0"},
		{"exit1", "exit 1", "status 1"},
		{"exit2", "exit 2", "status 2"},
		{"killed", "kill -9 $$", "a signal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t, sleepForever, tc.body)
			l.start()
			l.waitLog("HALTED: the bridge exited unexpectedly 3 times in a row, last with " + tc.last)

			if n := l.starts("bridge"); n != 3 {
				t.Errorf("the bridge was started %d times, want 3", n)
			}
			l.assertGone("viewer")
			if !l.stillRunning() {
				t.Error("the supervisor exited after halting")
			}
		})
	}
}

func TestCrashCountStartsOverAfterAStableRun(t *testing.T) {
	l := newLab(t, sleepForever, "sleep 0.3; exit 1")
	l.sup.timing.stable = 100 * time.Millisecond
	l.sup.timing.maxCrashes = 2
	l.start()
	l.waitFor("four bridge runs", func() bool { return l.starts("bridge") >= 4 })
	if strings.Contains(l.log.String(), "HALTED") {
		t.Errorf("runs that lasted past the stable time must not add up to a halt:\n%s", l.log)
	}
}

func TestViewerExitingDuringStartupHalts(t *testing.T) {
	l := newLab(t, "exit 1", sleepForever)
	l.sup.ready = func(context.Context) error { return errors.New("connection refused") }
	l.start()
	l.waitLog("HALTED: the viewer exited with status 1 before it was ready")
	if n := l.starts("bridge"); n != 0 {
		t.Errorf("the bridge was started %d times although the viewer never came up", n)
	}
}

func TestViewerThatNeverAnswersHalts(t *testing.T) {
	l := newLab(t, sleepForever, sleepForever)
	l.sup.timing.startup = 150 * time.Millisecond
	l.sup.ready = func(ctx context.Context) error {
		if err := l.viewerStarted(ctx); err != nil {
			return err
		}
		return errors.New("connection refused")
	}
	l.start()
	l.waitLog("HALTED: the viewer was not ready after 150ms: connection refused")
	l.assertGone("viewer")
	if n := l.starts("bridge"); n != 0 {
		t.Errorf("the bridge was started %d times although the viewer never came up", n)
	}
}

func TestUnusableConfigHaltsBeforeStartingAnything(t *testing.T) {
	const notEmpty = "the bridge configuration @DIR@/bridge.json must be a non-empty file"
	cases := []struct {
		name      string
		damage    func(l *lab)
		halt      string // what follows "HALTED: "; "@DIR@" is the lab directory
		hint      string // must also appear in the log
		notAsRoot bool
	}{
		{name: "missing", damage: func(l *lab) { os.Remove(l.path("viewer.json")) },
			halt: "cannot read the viewer configuration: open @DIR@/viewer.json: no such file or directory",
			hint: "provide it as a Compose secret"},
		{name: "empty", damage: func(l *lab) { l.write("bridge.json", "") },
			halt: notEmpty},
		{name: "directory", damage: func(l *lab) { os.Remove(l.path("bridge.json")); os.Mkdir(l.path("bridge.json"), 0o700) },
			halt: notEmpty},
		{name: "unreadable", damage: func(l *lab) { os.Chmod(l.path("viewer.json"), 0) },
			halt:      "cannot read the viewer configuration: open @DIR@/viewer.json: permission denied",
			hint:      "File permissions",
			notAsRoot: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.notAsRoot && os.Geteuid() == 0 {
				t.Skip("root can read any file")
			}
			l := newLab(t, sleepForever, sleepForever)
			tc.damage(l)
			l.start()
			l.waitLog("HALTED: " + strings.ReplaceAll(tc.halt, "@DIR@", l.dir))
			if !strings.Contains(l.log.String(), tc.hint) {
				t.Errorf("the log does not contain %q:\n%s", tc.hint, l.log)
			}
			if l.starts("viewer")+l.starts("bridge") != 0 {
				t.Error("a program was started although a configuration was unusable")
			}
		})
	}
}

func TestViewerCrashAfterStartupRestartsOnlyTheViewer(t *testing.T) {
	viewer := `if [ ! -e "@DIR@/crashed" ]; then
  while [ ! -e "@DIR@/probed" ]; do sleep 0.01; done
  : > "@DIR@/crashed"
  exit 3
fi
exec sleep 300`
	l := newLab(t, viewer, sleepForever)
	l.sup.ready = func(context.Context) error { return os.WriteFile(l.path("probed"), nil, 0o600) }
	l.start()
	l.waitFor("the viewer to be restarted", func() bool { return l.starts("viewer") == 2 })

	time.Sleep(100 * time.Millisecond)
	if n := l.starts("bridge"); n != 1 {
		t.Errorf("the bridge was started %d times, want 1: a viewer restart must not restart the bridge", n)
	}
	if log := l.log.String(); !strings.Contains(log, "the viewer exited with status 3") || strings.Contains(log, "HALTED") {
		t.Errorf("unexpected log:\n%s", log)
	}
}

func TestShutdownDuringBackoffIsPrompt(t *testing.T) {
	l := newLab(t, sleepForever, "exit 75")
	l.sup.timing.minDelay = time.Hour
	l.sup.timing.maxDelay = time.Hour
	l.start()
	l.waitLog("restarting in 1h0m0s")
	if took := l.stop(); took > 5*time.Second {
		t.Errorf("shutdown took %s", took)
	}
	l.assertGone("viewer")
}

func TestProgramIgnoringTermIsKilledAfterTheGracePeriod(t *testing.T) {
	stubborn := `trap '' TERM
: > "@DIR@/trapped"
while :; do sleep 0.05; done`
	l := newLab(t, stubborn, sleepForever)
	l.sup.timing.grace = 300 * time.Millisecond
	l.start()
	l.waitFor("the viewer to ignore SIGTERM", func() bool { return l.exists("trapped") && l.starts("bridge") == 1 })

	if took := l.stop(); took < 300*time.Millisecond {
		t.Errorf("shutdown took %s, which is less than the grace period", took)
	}
	l.assertGone("viewer")
	l.assertGone("bridge")
}
