// Package xray runs the node's own Xray, an official release in a systemd
// service of its own, as Cloud's targets say: the inbounds with their
// accounts, the outbounds and rules, forwards to IPv6 addresses, and which
// release. Xray keeps serving from the configuration stored last when neither
// the Agent nor Cloud is there.
package xray

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/akastrmix/akastr-agent/internal/layout"
	"github.com/akastrmix/akastr-agent/internal/module"
	"github.com/akastrmix/akastr-agent/internal/protocol"
)

const Name = "xray"

// Config has no fields: the module is on or off.
type Config struct{}

func ParseConfig(raw json.RawMessage) (Config, error) {
	return protocol.DecodeStrict[Config](raw, Name)
}

type Module struct {
	paths   layout.Xray
	host    host
	control control
	traffic *traffic
	// memory outlives the Agent; only Apply uses it.
	memory    *memory
	programs  *programs
	downloads *downloads
	// share lets Xray read a file the Agent wrote.
	share      func(path string) error
	verifyWait time.Duration

	// Only Apply uses these; the engine runs one at a time.

	// tested is the last configuration that passed, with its program.
	tested string
	// due is a restart that must still happen: the running Xray started with
	// other fixed settings than those stored since.
	due bool
	// suspect is an Xray found different from its configuration once,
	// restarted one a restart did not bring to it.
	suspect, restarted repair
	// started is whether this pass has started Xray.
	started bool

	wake chan struct{}
	// changed is called after a pass that changed what the status says.
	changed func()
	// launching is held from before Xray is stopped until the next one serves.
	launching sync.Mutex

	mu sync.Mutex
	// What the last pass concluded.
	reason     string
	waiting    []listenPort
	blackholes map[string]bool
}

var _ module.Desired = (*Module)(nil)

// New keeps the module's own state in dir.
func New(paths layout.Xray, dir string) *Module {
	programs := newPrograms(paths)
	m := &Module{
		paths: paths, host: service{paths: paths, proc: "/proc"}, control: cli{paths}, share: shareWithXray,
		traffic: openTraffic(dir), memory: openMemory(dir), programs: programs, downloads: &downloads{programs: programs, kick: make(chan struct{}, 1)},
		verifyWait: verifyWait, wake: make(chan struct{}, 1), changed: func() {},
	}
	m.conclude("", nil, m.stored().document)
	return m
}

// conclude takes in how a pass ended: why targets are not in effect, the
// ports Xray waits for and the configuration that runs now.
func (m *Module) conclude(reason string, waiting []listenPort, d document) {
	m.mu.Lock()
	news := m.started || m.reason != reason || (len(m.waiting) > 0) != (len(waiting) > 0)
	m.reason, m.waiting, m.blackholes = reason, waiting, d.blackholes()
	m.mu.Unlock()
	m.started = false
	if news {
		m.changed()
	}
}

// ReopenLog has Xray open its access log again after the file was renamed.
func (m *Module) ReopenLog(ctx context.Context) error { return m.control.reopenLog(ctx) }

// Blackholes are the tags of the running configuration's outbounds that drop
// what they are sent, whatever they are called.
func (m *Module) Blackholes() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.blackholes
}

// situation is whether Xray only waits for ports, and why targets are not in
// effect.
func (m *Module) situation() (waiting bool, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.waiting) > 0, m.reason
}

func (m *Module) Validate(key string, raw json.RawMessage) error { return validate(key, raw) }

// validate rejects a malformed target of any key.
func validate(key string, raw json.RawMessage) error {
	var err error
	switch key {
	case keyRelease:
		_, err = decodeRelease(raw)
	case keyRouting:
		_, err = decodeRouting(raw)
	case keyForwards:
		_, err = decodeForwards(raw)
	default:
		_, err = decodeInbound(key, raw)
	}
	return err
}
