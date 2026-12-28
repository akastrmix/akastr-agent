package changeip

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"
)

const (
	CodeStartFailed   = "start_failed"
	CodeExitedNonZero = "exited_nonzero"
	CodeTerminated    = "terminated"
)

// commandProvider triggers a change by running a local program without a
// shell or arguments.
type commandProvider struct {
	program string
	timeout time.Duration
	now     func() time.Time
}

func newCommandProvider(program string, timeout time.Duration) (*commandProvider, error) {
	if program == "" {
		return nil, errors.New("ChangeIP program is required")
	}
	info, err := os.Lstat(program)
	if err != nil {
		return nil, fmt.Errorf("stat ChangeIP program: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("ChangeIP program must not be a symbolic link")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("ChangeIP program must be a regular file")
	}
	if info.Mode().Perm()&0o111 == 0 {
		return nil, errors.New("ChangeIP program must be executable")
	}
	if timeout <= 0 || timeout > 5*time.Minute {
		return nil, errors.New("ChangeIP timeout must be positive and no longer than 5 minutes")
	}
	return &commandProvider{program: program, timeout: timeout, now: time.Now}, nil
}

func (p *commandProvider) Run(ctx context.Context) Result {
	runContext, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	// Its output goes to /dev/null: with a pipe, Wait would last as long as
	// whatever the program leaves running, which may stay.
	process := exec.Command(p.program)
	configureProcess(process)
	if err := process.Start(); err != nil {
		return Result{State: TriggerFailed, Code: CodeStartFailed, FinishedAt: p.now().UTC()}
	}

	done := make(chan error, 1)
	go func() {
		done <- process.Wait()
	}()

	select {
	case waitError := <-done:
		return resultFromWait(waitError, p.now().UTC())
	case <-runContext.Done():
		terminateProcess(process)
		<-done
		code := CodeTimedOut
		if ctx.Err() != nil {
			code = CodeCancelled
		}
		return Result{State: TriggerUnknown, Code: code, FinishedAt: p.now().UTC()}
	}
}

func resultFromWait(waitError error, finishedAt time.Time) Result {
	if waitError == nil {
		return Result{State: TriggerConfirmed, Code: CodeCompleted, FinishedAt: finishedAt}
	}
	// Only a status the program returned itself says it did not trigger. One
	// killed by a signal may have changed the network before it stopped.
	var exit *exec.ExitError
	if errors.As(waitError, &exit) && exit.ExitCode() > 0 {
		return Result{State: TriggerFailed, Code: CodeExitedNonZero, FinishedAt: finishedAt}
	}
	return Result{State: TriggerUnknown, Code: CodeTerminated, FinishedAt: finishedAt}
}
