package firewall

import (
	"context"
	"os"
	"time"

	"github.com/akastrmix/akastr-agent/internal/module"
	"github.com/akastrmix/akastr-agent/internal/state"
)

const leftoverRetry = 30 * time.Second

// Leftovers takes a node whose module is off back to no table, as Cloud's off
// does, and removes the state directory: the module never removes its table
// when the process stops.
func Leftovers(stateDir string) *module.Cleanup {
	return module.NewCleanup("firewall table", leftoverRetry, func(ctx context.Context) error {
		return cleanup(ctx, newSystem(""), toolMissing, stateDir)
	})
}

// cleanup runs on every node without the module, at each start and on
// uninstall, most of them without nft: without it there is no table to
// remove, and forwarding this Agent turned on still goes back off.
func cleanup(ctx context.Context, h host, missing func() bool, stateDir string) error {
	recorded := emptyState()
	found, err := state.NewJSONFile(stateFile(stateDir)).Load(&recorded)
	known := err == nil && found && recorded.validate() == nil
	if !missing() {
		if err := removeTable(ctx, h); err != nil {
			return err
		}
	}
	if known {
		// Best effort: the record goes next.
		forgetConnections(ctx, h, append(recorded.Forwards, recorded.Stale...))
		// Forwarding this Agent turned on goes back off before its record goes.
		if err := closeOpenedForwarding(ctx, h, recorded.ForwardingOpened); err != nil {
			return err
		}
	}
	return os.RemoveAll(StateDirectory(stateDir))
}
