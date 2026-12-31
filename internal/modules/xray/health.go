package xray

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/akastrmix/akastr-agent/internal/module"
	"github.com/akastrmix/akastr-agent/internal/protocol"
)

const (
	// KindHealth reports whether each outbound Cloud owns, and each reverse
	// tunnel, reaches Xray's probe address.
	KindHealth = "xray.outbound_health"
	// healthInterval is that of Xray's own probes.
	healthInterval = 5 * time.Minute
	healthTimeout  = 30 * time.Second
)

// Health passes on what Xray's own probes found, every five minutes. Only the
// newest round matters, so an unacknowledged report is replaced, never queued.
type Health struct {
	m    *Module
	wake chan struct{}

	mu      sync.Mutex
	pending *protocol.ReportBody
}

var _ module.Reporter = (*Health)(nil)

func NewHealth(m *Module) *Health { return &Health{m: m, wake: make(chan struct{}, 1)} }

type outboundHealth struct {
	Tag string `json:"tag"`
	// Up is null while there is no result yet.
	Up      *bool  `json:"up"`
	DelayMS *int64 `json:"delay_ms"`
}

func (h *Health) Run(ctx context.Context, publish module.Publish) error {
	ticker := time.NewTicker(healthInterval)
	defer ticker.Stop()
	for {
		h.round(ctx, publish)
		if err := h.waitRound(ctx, ticker.C, publish); err != nil {
			return err
		}
	}
}

// waitRound resends the pending report whenever a session becomes ready
// until the next round is due.
func (h *Health) waitRound(ctx context.Context, tick <-chan time.Time, publish module.Publish) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick:
			return nil
		case <-h.wake:
			h.send(publish)
		}
	}
}

func (h *Health) round(ctx context.Context, publish module.Publish) {
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	results, err := h.m.outboundHealth(ctx)
	if errors.Is(err, errNotRunning) {
		return
	}
	if err != nil {
		slog.Warn("outbound check skipped", "error", err.Error())
		return
	}
	data, _ := json.Marshal(struct {
		Outbounds []outboundHealth `json:"outbounds"`
	}{results})
	h.mu.Lock()
	h.pending = &protocol.ReportBody{ReportID: protocol.NewUUID(), Kind: KindHealth, Data: json.RawMessage(data)}
	h.mu.Unlock()
	h.send(publish)
}

// outboundHealth lists the outbounds and tunnels of the running configuration
// with their last probe.
func (m *Module) outboundHealth(ctx context.Context) ([]outboundHealth, error) {
	running, err := m.host.process(ctx)
	if err != nil {
		return nil, err
	}
	if running == nil {
		return nil, errNotRunning
	}
	d := m.stored().document
	var tags []string
	for _, o := range d.Outbounds {
		if tag := tagOf(o); strings.HasPrefix(tag, ownedPrefix) {
			tags = append(tags, tag)
		}
	}
	for _, i := range d.Inbounds {
		for _, c := range i.Settings.Clients {
			if c.Reverse != nil {
				tags = append(tags, c.Reverse.Tag)
			}
		}
	}
	slices.Sort(tags)
	results := []outboundHealth{}
	if len(tags) == 0 {
		return results, nil
	}
	probes, err := m.control.observations(ctx)
	if err != nil {
		return nil, err
	}
	have, err := m.control.state(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, tag := range tags {
		result := outboundHealth{Tag: tag}
		probe, probed := probes[tag]
		switch {
		case strings.HasPrefix(tag, tunnelPrefix) && !slices.Contains(have.outbounds, tag):
			// A tunnel's outbound is there from when its peer first connects.
			result.Up = new(false)
		case !probed:
		case probe.alive:
			result.Up, result.DelayMS = new(true), new(probe.delayMS)
		default:
			result.Up = new(false)
		}
		results = append(results, result)
	}
	return results, nil
}

func (h *Health) send(publish module.Publish) {
	h.mu.Lock()
	report := h.pending
	h.mu.Unlock()
	// Without a session the next ready session or round sends it.
	if report != nil {
		_ = publish(*report)
	}
}

func (h *Health) ControlReady() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *Health) Acknowledge(reportID string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pending == nil || h.pending.ReportID != reportID {
		return false, nil
	}
	h.pending = nil
	return true, nil
}

func (h *Health) UpdateSafe() error { return nil }
