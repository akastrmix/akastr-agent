package changeip

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// The provider runs its program without arguments, so the test binary itself
// is the program: started with the helper variable set, it acts out a mode
// instead of running the tests.
func TestMain(m *testing.M) {
	if os.Getenv("AKASTR_AGENT_HELPER_PROCESS") == "1" {
		helperProcess(os.Getenv("AKASTR_AGENT_HELPER_MODE"))
	}
	os.Exit(m.Run())
}

func TestCommandCompletesWithoutShell(t *testing.T) {
	provider := newHelperProvider(t, "success", time.Second)
	result := provider.Run(context.Background())
	if result.Code != CodeCompleted {
		t.Fatalf("Run() = %#v", result)
	}
}

// What the program leaves running lives longer than the timeout; waiting for
// it would report an unknown result and hold the lease as long as it runs.
func TestCommandDoesNotWaitForWhatTheProgramLeftRunning(t *testing.T) {
	provider := newHelperProvider(t, "leave", 2*time.Second)
	result := provider.Run(context.Background())
	if result.State != TriggerConfirmed || result.Code != CodeCompleted {
		t.Fatalf("Run() = %#v", result)
	}
}

func TestCommandReportsNonZeroExit(t *testing.T) {
	provider := newHelperProvider(t, "failure", time.Second)
	result := provider.Run(context.Background())
	if result.Code != CodeExitedNonZero {
		t.Fatalf("Run() = %#v", result)
	}
}

// A program killed by a signal may already have changed the network; calling
// that a failure would let Cloud offer the change again.
func TestCommandReportsSignalledExitAsUnknown(t *testing.T) {
	provider := newHelperProvider(t, "signal", time.Second)
	result := provider.Run(context.Background())
	if result.State != TriggerUnknown || result.Code != CodeTerminated {
		t.Fatalf("Run() = %#v", result)
	}
}

func TestCommandTimesOutAndTerminates(t *testing.T) {
	provider := newHelperProvider(t, "sleep", 50*time.Millisecond)
	result := provider.Run(context.Background())
	if result.Code != CodeTimedOut {
		t.Fatalf("Run() = %#v", result)
	}
}

func TestCommandHonorsParentCancellation(t *testing.T) {
	provider := newHelperProvider(t, "sleep", time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := provider.Run(ctx)
	if result.Code != CodeCancelled {
		t.Fatalf("Run() = %#v", result)
	}
}

func TestCommandRejectsProgramSymlink(t *testing.T) {
	directory := t.TempDir()
	target := directory + string(os.PathSeparator) + "changeip-target"
	link := directory + string(os.PathSeparator) + "changeip"
	if err := os.WriteFile(target, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink creation is unavailable: %v", err)
	}
	_, err := newCommandProvider(link, time.Second)
	if err == nil || err.Error() != "ChangeIP program must not be a symbolic link" {
		t.Fatalf("newCommandProvider() error = %v, want symbolic link rejection", err)
	}
}

func helperProcess(mode string) {
	switch mode {
	case "success":
		os.Exit(0)
	case "failure":
		os.Exit(23)
	case "leave":
		left := exec.Command(os.Args[0])
		left.Env = append(os.Environ(), "AKASTR_AGENT_HELPER_MODE=sleep")
		left.Stdout = os.Stdout
		left.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if left.Start() != nil {
			os.Exit(99)
		}
		os.Exit(0)
	case "sleep":
		time.Sleep(5 * time.Second)
		os.Exit(0)
	case "signal":
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(5 * time.Second)
		os.Exit(0)
	default:
		os.Exit(99)
	}
}

func newHelperProvider(t *testing.T, mode string, timeout time.Duration) *commandProvider {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AKASTR_AGENT_HELPER_PROCESS", "1")
	t.Setenv("AKASTR_AGENT_HELPER_MODE", mode)
	provider, err := newCommandProvider(executable, timeout)
	if err != nil {
		t.Fatalf("newCommandProvider() error = %v", err)
	}
	return provider
}
