package xray

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/akastrmix/akastr-agent/internal/layout"
	"github.com/akastrmix/akastr-agent/internal/module"
)

const (
	// portPoll is how soon Xray takes over ports another program gives up.
	portPoll      = 2 * time.Second
	leftoverRetry = 30 * time.Second
	// lastCountTimeout keeps an Xray that does not answer from holding up a stop.
	lastCountTimeout = 5 * time.Second
)

var (
	_ module.Waker  = (*Module)(nil)
	_ module.Worker = (*Module)(nil)
)

// Wake asks the engine for a pass as soon as what a pass had to wait for is
// there.
func (m *Module) Wake() <-chan struct{} { return m.wake }

func (m *Module) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Run downloads the releases that passes ask for and watches the ports they
// found taken while no Xray runs, such as those of an x-ui the owner is about
// to stop. When the Agent stops it counts once more: a machine shutting down
// stops Xray next.
func (m *Module) Run(ctx context.Context) error {
	var fetching sync.WaitGroup
	defer fetching.Wait()
	fetching.Go(func() { m.downloads.run(ctx, m.signal) })
	ticker := time.NewTicker(portPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			m.countOnceMore(context.WithoutCancel(ctx))
			return ctx.Err()
		case <-ticker.C:
		}
		if m.portsFree() {
			m.signal()
		}
	}
}

// countOnceMore takes in what Xray carried since the last minute, before it is
// stopped.
func (m *Module) countOnceMore(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, lastCountTimeout)
	defer cancel()
	if err := m.traffic.collect(ctx, m.read); err != nil && !errors.Is(err, errNotRunning) {
		slog.Warn("the last traffic is not counted", "error", err.Error())
	}
}

// wait sets the ports Xray is ready to start on once they are free; none
// while it runs or cannot start for another reason.
func (m *Module) wait(ports []listenPort) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.waiting = ports
}

func (m *Module) portsFree() bool {
	m.mu.Lock()
	waiting := m.waiting
	m.mu.Unlock()
	if len(waiting) == 0 {
		return false
	}
	_, taken, err := m.host.ports(0, waiting)
	return err == nil && len(taken) == 0
}

// Leftovers stops Xray for a node with the module off, and keeps it from
// coming back with the machine. Its program, configuration and counts stay,
// for when the module is switched on again.
func Leftovers(paths layout.Xray, dir string) *module.Cleanup {
	return module.NewCleanup("Xray service", leftoverRetry, func(ctx context.Context) error {
		if _, err := os.Stat(paths.UnitFile); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		New(paths, dir).countOnceMore(ctx)
		out, err := exec.CommandContext(ctx, systemctl, "disable", "--now", unitName).CombinedOutput()
		if err != nil {
			return fmt.Errorf("systemctl disable %s: %w: %s", unitName, err, strings.TrimSpace(string(out)))
		}
		slog.Info("Xray is off with its module")
		return nil
	})
}
