package desired

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/akastrmix/akastr-agent/internal/module"
	"github.com/akastrmix/akastr-agent/internal/protocol"
)

type recordingModule struct {
	mu      sync.Mutex
	applied []map[string]string
	fail    map[string]string
	err     error
}

func (m *recordingModule) Validate(_ string, state json.RawMessage) error {
	if string(state) == `{"bad":true}` {
		return errors.New("bad")
	}
	return nil
}

func (m *recordingModule) Apply(_ context.Context, targets map[string]json.RawMessage) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]string{}
	for key, state := range targets {
		seen[key] = string(state)
	}
	m.applied = append(m.applied, seen)
	return m.fail, m.err
}

func (m *recordingModule) passes() []map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]map[string]string(nil), m.applied...)
}

type statusLog struct {
	mu   sync.Mutex
	sent []protocol.StateStatus
}

func (s *statusLog) send(status protocol.StateStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, status)
	return nil
}

func (s *statusLog) take() []protocol.StateStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	sent := s.sent
	s.sent = nil
	return sent
}

func startEngine(t *testing.T, m *recordingModule) (*Engine, *statusLog) {
	t.Helper()
	engine := New()
	engine.Add("xray", m)
	u := engine.units["xray"]
	u.settle, u.recheck, u.retry = 10*time.Millisecond, time.Hour, 20*time.Millisecond
	log := &statusLog{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		engine.Run(ctx, log.send)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return engine, log
}

func put(key string, version int64, state string) protocol.StatePut {
	return protocol.StatePut{Module: "xray", Key: key, Version: version, State: json.RawMessage(state)}
}

func eventually(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNothingIsAppliedBeforeTheKeyListAndRetiredKeysDrop(t *testing.T) {
	m := &recordingModule{}
	engine, log := startEngine(t, m)
	_ = engine.Put(put("1", 1, `{"a":1}`))
	_ = engine.Put(put("2", 1, `{"b":1}`))
	time.Sleep(50 * time.Millisecond)
	if len(m.passes()) != 0 {
		t.Fatal("applied a possibly partial target set")
	}
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"1", "2"}})
	eventually(t, func() bool { return len(m.passes()) == 1 })
	if pass := m.passes()[0]; len(pass) != 2 {
		t.Fatalf("pass %v", pass)
	}
	eventually(t, func() bool { return len(log.take()) == 2 })
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"2"}})
	eventually(t, func() bool { return len(m.passes()) == 2 })
	if pass := m.passes()[1]; len(pass) != 1 || pass["2"] == "" {
		t.Fatalf("retired key still applied: %v", pass)
	}
}

func TestStatusIsSentOncePerVersionAndAgainForANewSession(t *testing.T) {
	m := &recordingModule{}
	engine, log := startEngine(t, m)
	_ = engine.Put(put("1", 4, `{"a":1}`))
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"1"}})
	eventually(t, func() bool { return len(m.passes()) == 1 })
	eventually(t, func() bool {
		sent := log.take()
		return len(sent) == 1 && sent[0] == protocol.StateStatus{Module: "xray", Key: "1", Version: 4}
	})
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"1"}})
	eventually(t, func() bool { return len(m.passes()) == 2 })
	if sent := log.take(); len(sent) != 0 {
		t.Fatalf("unchanged status resent: %v", sent)
	}
	engine.ControlReady()
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"1"}})
	eventually(t, func() bool { return len(log.take()) == 1 })
}

func TestInvalidTargetKeepsThePreviousOne(t *testing.T) {
	m := &recordingModule{}
	engine, log := startEngine(t, m)
	_ = engine.Put(put("1", 1, `{"a":1}`))
	_ = engine.Put(put("1", 2, `{"bad":true}`))
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"1"}})
	eventually(t, func() bool { return len(m.passes()) == 1 })
	if m.passes()[0]["1"] != `{"a":1}` {
		t.Fatal("invalid target replaced the previous one")
	}
	eventually(t, func() bool {
		sent := log.take()
		return len(sent) == 1 && sent[0].Version == 2 && sent[0].ErrorCode == invalidCode
	})
}

func TestInvalidFirstTargetLeavesTheKeyUntouched(t *testing.T) {
	m := &recordingModule{}
	engine, _ := startEngine(t, m)
	_ = engine.Put(put("1", 1, `{"bad":true}`))
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"1"}})
	eventually(t, func() bool { return len(m.passes()) == 1 })
	if state, named := m.passes()[0]["1"]; !named || state != "" {
		t.Fatalf("a key named without a usable target must reach the module as nil: %q %v", state, named)
	}
}

func TestFailuresAreRetried(t *testing.T) {
	for name, m := range map[string]*recordingModule{
		"key":     {fail: map[string]string{"1": "xray_apply_failed"}},
		"cleanup": {err: errors.New("xray_apply_failed")},
	} {
		t.Run(name, func(t *testing.T) {
			engine, _ := startEngine(t, m)
			_ = engine.Put(put("1", 1, `{"a":1}`))
			_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"1"}})
			eventually(t, func() bool { return len(m.passes()) >= 3 })
		})
	}
}

func TestStateForAModuleNotEnabledIsRejected(t *testing.T) {
	engine := New()
	if engine.Put(put("1", 1, `{}`)) == nil {
		t.Fatal("accepted state for a module this node does not run")
	}
}

func TestARetiredKeyNamedAgainIsReportedAgain(t *testing.T) {
	m := &recordingModule{}
	engine, log := startEngine(t, m)
	_ = engine.Put(put("1", 1, `{"a":1}`))
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"1"}})
	eventually(t, func() bool { return len(log.take()) == 1 })
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{}})
	eventually(t, func() bool { return len(m.passes()) == 2 })
	_ = engine.Put(put("1", 5, `{"a":2}`))
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"1"}})
	eventually(t, func() bool {
		sent := log.take()
		return len(sent) == 1 && sent[0].Version == 5
	})
}

// blockingModule holds its first Apply until released.
type blockingModule struct {
	recordingModule
	started, release chan struct{}
	once             sync.Once
}

func (m *blockingModule) Apply(ctx context.Context, targets map[string]json.RawMessage) (map[string]string, error) {
	first := false
	m.once.Do(func() { first = true })
	if first {
		close(m.started)
		<-m.release
	}
	return m.recordingModule.Apply(ctx, targets)
}

func TestResultOfAKeyRetiredDuringApplyIsNotReported(t *testing.T) {
	m := &blockingModule{started: make(chan struct{}), release: make(chan struct{})}
	engine := New()
	engine.Add("xray", m)
	u := engine.units["xray"]
	u.settle, u.recheck, u.retry = 10*time.Millisecond, time.Hour, time.Hour
	log := &statusLog{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go engine.Run(ctx, log.send)
	_ = engine.Put(put("1", 1, `{"a":1}`))
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"1"}})
	<-m.started
	_ = engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{}})
	close(m.release)
	eventually(t, func() bool { return len(m.passes()) == 2 })
	time.Sleep(20 * time.Millisecond)
	if sent := log.take(); len(sent) != 0 {
		t.Fatalf("status of a retired key was sent: %v", sent)
	}
}

// wakingModule asks for its next pass itself.
type wakingModule struct {
	recordingModule
	again chan struct{}
}

func (m *wakingModule) Wake() <-chan struct{} { return m.again }

// A key still waiting for a download must not be reported as done, nor as
// failed: Cloud would alert for every first installation. Its pass comes when
// the module asks, long before the next recheck.
func TestPendingKeyIsReportedOnlyOnceSettled(t *testing.T) {
	m := &wakingModule{recordingModule: recordingModule{fail: map[string]string{"3": module.Pending}}, again: make(chan struct{}, 1)}
	engine := New()
	engine.Add("xray", m)
	u := engine.units["xray"]
	u.settle, u.recheck, u.retry = time.Millisecond, time.Hour, time.Hour
	log := &statusLog{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { engine.Run(ctx, log.send); close(done) }()
	defer func() { cancel(); <-done }()
	for _, key := range []string{"3", "5"} {
		if err := engine.Put(put(key, 1, `{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := engine.Keys(protocol.StateKeys{Module: "xray", Keys: []string{"3", "5"}}); err != nil {
		t.Fatal(err)
	}
	var sent []protocol.StateStatus
	eventually(t, func() bool { sent = append(sent, log.take()...); return len(sent) > 0 })
	if len(sent) != 1 || sent[0].Key != "5" || sent[0].ErrorCode != "" {
		t.Fatalf("sent %+v", sent)
	}
	m.mu.Lock()
	m.fail = nil
	m.mu.Unlock()
	m.again <- struct{}{}
	sent = nil
	eventually(t, func() bool { sent = append(sent, log.take()...); return len(sent) > 0 })
	if len(sent) != 1 || sent[0].Key != "3" || sent[0].ErrorCode != "" {
		t.Fatalf("sent %+v", sent)
	}
}
