package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"dh-fwd/internal/exitcode"
)

type options struct {
	listen       string
	viewerBin    string
	bridgeBin    string
	viewerConfig string
	bridgeConfig string
}

type timing struct {
	startup    time.Duration // how long the viewer has to answer its readiness probe
	poll       time.Duration // pause between readiness probes
	grace      time.Duration // SIGTERM to SIGKILL delay when stopping a child
	minDelay   time.Duration // first restart delay
	maxDelay   time.Duration // restart delay ceiling
	stable     time.Duration // a child that ran this long starts the back-off over
	maxCrashes int           // consecutive unexpected exits tolerated before halting
}

func defaultTiming() timing {
	return timing{
		startup:    20 * time.Second,
		poll:       200 * time.Millisecond,
		grace:      8 * time.Second,
		minDelay:   5 * time.Second,
		maxDelay:   5 * time.Minute,
		stable:     time.Minute,
		maxCrashes: 5,
	}
}

// backoff doubles the restart delay after each short run and starts over
// after a run that lasted at least stable.
type backoff struct {
	min, max, stable time.Duration
	delay            time.Duration
}

func (b *backoff) next(ran time.Duration) time.Duration {
	if ran >= b.stable || b.delay == 0 {
		b.delay = b.min
	} else {
		b.delay = min(b.delay*2, b.max)
	}
	return b.delay
}

// outcome says how the supervisor reacts when a child exits.
type outcome int

const (
	halt  outcome = iota // restarting cannot help, or would do harm
	retry                // an expected, temporary condition such as an offline recorder
	crash                // anything else
)

func classifyBridge(status int) outcome {
	switch status {
	case exitcode.Auth, exitcode.Config:
		return halt
	case exitcode.NotFound, exitcode.Retry:
		return retry
	}
	return crash
}

func describe(status int) string {
	switch status {
	case -1:
		return "a signal"
	case exitcode.Auth:
		return fmt.Sprintf("status %d (credentials rejected)", status)
	case exitcode.Config:
		return fmt.Sprintf("status %d (invalid private configuration)", status)
	case exitcode.NotFound:
		return fmt.Sprintf("status %d (recorder not found or offline)", status)
	case exitcode.Retry:
		return fmt.Sprintf("status %d (could not connect)", status)
	}
	return fmt.Sprintf("status %d", status)
}

// child is one running program.
type child struct {
	cmd     *exec.Cmd
	started time.Time
	done    chan struct{} // closed once the process has been reaped
	status  int           // exit status, -1 for a signal; valid after done is closed
}

// openConfig opens a private configuration file. The file itself becomes the
// child's standard input, so its contents never pass through this process.
func openConfig(name, path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		hint := ""
		switch {
		case errors.Is(err, fs.ErrPermission):
			hint = "; the container user must be able to read it (see README, \"File permissions\")"
		case errors.Is(err, fs.ErrNotExist):
			hint = "; provide it as a Compose secret (see README, \"Run with Docker\")"
		}
		return nil, fmt.Errorf("cannot read the %s configuration: %w%s", name, err, hint)
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		f.Close()
		return nil, fmt.Errorf("the %s configuration %s must be a non-empty file", name, path)
	}
	return f, nil
}

func startChild(name, binary string, args []string, config string) (*child, error) {
	input, err := openConfig(name, config)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	cmd := exec.Command(binary, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = input, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("cannot start the %s: %w", name, err)
	}
	c := &child{cmd: cmd, started: time.Now(), done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		c.status = -1
		if cmd.ProcessState != nil {
			c.status = cmd.ProcessState.ExitCode()
		}
		close(c.done)
	}()
	return c, nil
}

// stop asks the child to exit and kills it if it has not done so after grace.
func (c *child) stop(grace time.Duration) {
	select {
	case <-c.done:
		return
	default:
	}
	_ = c.cmd.Process.Signal(syscall.SIGTERM)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-c.done:
	case <-timer.C:
		_ = c.cmd.Process.Kill()
		<-c.done
	}
}

// service is a supervised program together with its restart state.
type service struct {
	name    string
	binary  string
	args    []string
	config  string
	proc    *child // nil while not running
	restart <-chan time.Time
	backoff backoff
	crashes int // consecutive unexpected exits
}

func (s *service) exited() <-chan struct{} {
	if s.proc == nil {
		return nil // blocks forever in a select
	}
	return s.proc.done
}

func stopAll(grace time.Duration, services ...*service) {
	var wg sync.WaitGroup
	for _, s := range services {
		if s.proc == nil {
			continue
		}
		wg.Add(1)
		go func(c *child) {
			defer wg.Done()
			c.stop(grace)
		}(s.proc)
	}
	wg.Wait()
}

type supervisor struct {
	opts   options
	timing timing
	logf   func(format string, args ...any)
	ready  func(context.Context) error // one readiness probe of the viewer
}

func (s *supervisor) newService(name, binary string, args []string, config string) *service {
	t := s.timing
	return &service{name: name, binary: binary, args: args, config: config,
		backoff: backoff{min: t.minDelay, max: t.maxDelay, stable: t.stable}}
}

// run supervises both programs until ctx is cancelled. When a problem cannot
// be fixed by restarting, it stops both programs and then keeps waiting for
// cancellation: exiting would let a container restart policy retry the same
// rejected login in a loop, which can lock the recorder account.
func (s *supervisor) run(ctx context.Context) {
	viewer := s.newService("viewer", s.opts.viewerBin, []string{"-listen", s.opts.listen}, s.opts.viewerConfig)
	bridge := s.newService("bridge", s.opts.bridgeBin, nil, s.opts.bridgeConfig)
	reason := s.supervise(ctx, viewer, bridge)
	stopAll(s.timing.grace, viewer, bridge)
	if reason != "" {
		s.logf("HALTED: %s", reason)
		s.logf("Not restarting automatically: retrying cannot fix this, and a restart loop could repeat rejected logins and lock the recorder account. Fix the private configuration, then restart the container.")
		<-ctx.Done()
	}
	s.logf("stopped")
}

// supervise returns the reason for halting, or "" when ctx was cancelled.
func (s *supervisor) supervise(ctx context.Context, viewer, bridge *service) string {
	for _, svc := range []*service{viewer, bridge} {
		f, err := openConfig(svc.name, svc.config)
		if err != nil {
			return err.Error()
		}
		f.Close()
	}
	if err := s.launch(viewer); err != nil {
		return err.Error()
	}
	if reason, ok := s.awaitReady(ctx, viewer); !ok {
		return reason
	}
	if err := s.launch(bridge); err != nil {
		return err.Error()
	}
	for {
		select {
		case <-ctx.Done():
			return ""
		case <-viewer.exited():
			if reason := s.exited(ctx, viewer, crash); reason != "" {
				return reason
			}
		case <-bridge.exited():
			if reason := s.exited(ctx, bridge, classifyBridge(bridge.proc.status)); reason != "" {
				return reason
			}
		case <-viewer.restart:
			viewer.restart = nil
			if err := s.launch(viewer); err != nil {
				return err.Error()
			}
		case <-bridge.restart:
			bridge.restart = nil
			if err := s.launch(bridge); err != nil {
				return err.Error()
			}
		}
	}
}

func (s *supervisor) launch(svc *service) error {
	proc, err := startChild(svc.name, svc.binary, svc.args, svc.config)
	if err != nil {
		return err
	}
	svc.proc = proc
	s.logf("%s started (pid %d)", svc.name, proc.cmd.Process.Pid)
	return nil
}

// awaitReady waits until the viewer answers its probe. It returns the reason
// to halt, which is empty when ctx was cancelled instead.
func (s *supervisor) awaitReady(ctx context.Context, viewer *service) (string, bool) {
	deadline := time.NewTimer(s.timing.startup)
	defer deadline.Stop()
	for {
		select {
		case <-viewer.proc.done:
			return fmt.Sprintf("the viewer exited with %s before it was ready; check the viewer configuration and the message above", describe(viewer.proc.status)), false
		default:
		}
		err := s.ready(ctx)
		if err == nil {
			return "", true
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-viewer.proc.done:
			return fmt.Sprintf("the viewer exited with %s before it was ready; check the viewer configuration and the message above", describe(viewer.proc.status)), false
		case <-deadline.C:
			return fmt.Sprintf("the viewer was not ready after %s: %v", s.timing.startup, err), false
		case <-time.After(s.timing.poll):
		}
	}
}

// exited records the end of a child and schedules its restart. A non-empty
// result is the reason to halt instead.
func (s *supervisor) exited(ctx context.Context, svc *service, out outcome) string {
	proc := svc.proc
	svc.proc = nil
	if ctx.Err() != nil {
		return "" // shutting down: the exit was our own doing
	}
	ran := time.Since(proc.started)
	why := describe(proc.status)
	switch out {
	case halt:
		return fmt.Sprintf("the %s exited with %s", svc.name, why)
	case retry:
		svc.crashes = 0
	case crash:
		if ran >= s.timing.stable {
			svc.crashes = 0
		}
		svc.crashes++
		if svc.crashes >= s.timing.maxCrashes {
			return fmt.Sprintf("the %s exited unexpectedly %d times in a row, last with %s", svc.name, svc.crashes, why)
		}
	}
	delay := svc.backoff.next(ran)
	s.logf("the %s exited with %s after %s; restarting in %s", svc.name, why, ran.Round(time.Second), delay)
	svc.restart = time.After(delay)
	return ""
}
