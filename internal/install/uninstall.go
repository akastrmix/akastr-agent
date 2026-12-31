package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/akastrmix/akastr-agent/internal/app"
	"github.com/akastrmix/akastr-agent/internal/layout"
)

// Uninstall removes the Agent from this machine: its service, what its modules
// left outside the process (the Xray service, the firewall table and the
// forwarding it opened, rate limit rules, diagnostics units) and every Agent
// file, the identity and execution records included. It is safe to rerun
// after a failure.
func Uninstall(ctx context.Context, paths layout.Layout, system System, output io.Writer) error {
	lock, err := paths.Lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	_, err = os.Stat(paths.UnitFile)
	installed := err == nil
	if installed {
		if err := system(ctx, "systemctl", "disable", "--now", serviceName); err != nil {
			return fmt.Errorf("could not stop %s; nothing was removed: %w", serviceName, err)
		}
	}
	// A running Agent must never lose its identity and execution records.
	if system(ctx, "systemctl", "is-active", "--quiet", serviceName) == nil {
		return errors.New(serviceName + " is still running; nothing was removed")
	}
	if err := app.RemoveLeftovers(ctx, paths); err != nil {
		return fmt.Errorf("the Agent is stopped but its leftovers remain; rerun the uninstall: %w", err)
	}
	if installed {
		// A unit that failed once stays listed as failed after its file is gone.
		resetFailed(ctx, system, serviceName)
	}
	xrayInstalled, err := removeXray(ctx, paths.Xray, system)
	if err != nil {
		return err
	}
	if installed || xrayInstalled {
		if err := os.Remove(paths.UnitFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := system(ctx, "systemctl", "daemon-reload"); err != nil {
			return fmt.Errorf("systemctl daemon-reload: %w", err)
		}
	}
	for _, directory := range []string{paths.Root, paths.StateDir, filepath.Dir(paths.IdentityFile)} {
		if err := os.RemoveAll(directory); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintln(output, "Akastr Agent uninstalled successfully.")
	return err
}
