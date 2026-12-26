package module

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/akastrmix/akastr-agent/internal/protocol"
)

// Latest is a Reporter for facts of which only the newest matters, such as a
// snapshot each minute. It samples when it starts, every interval and
// whenever a session becomes ready; a failed sample sends nothing. An
// unacknowledged report is replaced by a sample that says something else,
// never queued, and sent again as it is while the samples say the same.
type Latest struct {
	kind     string
	interval time.Duration
	sample   func(context.Context) ([]byte, error)
	wake     chan struct{}
	onChange bool

	mu      sync.Mutex
	pending *protocol.ReportBody
	data    []byte
	// acknowledged is the last sample Cloud took, kept only with onChange.
	acknowledged []byte
}

var _ Reporter = (*Latest)(nil)

// NewLatest reports as kind the JSON value sample returns.
func NewLatest(kind string, interval time.Duration, sample func(context.Context) ([]byte, error)) *Latest {
	return &Latest{kind: kind, interval: interval, sample: sample, wake: make(chan struct{}, 1)}
}

// NewLatestOnChange is NewLatest for facts that seldom change: a sample equal
// to the last one Cloud acknowledged is not sent. A new process sends it once.
func NewLatestOnChange(kind string, interval time.Duration, sample func(context.Context) ([]byte, error)) *Latest {
	l := NewLatest(kind, interval, sample)
	l.onChange = true
	return l
}

func (l *Latest) Run(ctx context.Context, publish Publish) error {
	ticker := time.NewTicker(l.interval)
	defer ticker.Stop()
	for {
		l.tick(ctx, publish)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		case <-l.wake:
		}
	}
}

func (l *Latest) tick(ctx context.Context, publish Publish) {
	data, err := l.sample(ctx)
	if err != nil {
		return
	}
	// The report is stored before it is sent: an acknowledgement arriving
	// first would match nothing.
	l.mu.Lock()
	// While a report is pending, Cloud may hold it instead of the last
	// acknowledged one, so going back to that one is sent too.
	if l.onChange && l.pending == nil && bytes.Equal(l.acknowledged, data) {
		l.mu.Unlock()
		return
	}
	if l.pending == nil || !bytes.Equal(l.data, data) {
		// Plain bytes would go out as a base64 string, which Cloud refuses by
		// closing the connection.
		l.pending = &protocol.ReportBody{ReportID: protocol.NewUUID(), Kind: l.kind, Data: json.RawMessage(data)}
		l.data = data
	}
	report := *l.pending
	l.mu.Unlock()
	// Without a session the next tick or ready session sends it.
	_ = publish(report)
}

func (l *Latest) ControlReady() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *Latest) Acknowledge(reportID string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pending == nil || l.pending.ReportID != reportID {
		return false, nil
	}
	if l.onChange {
		l.acknowledged = l.data
	}
	l.pending, l.data = nil, nil
	return true, nil
}

func (l *Latest) UpdateSafe() error { return nil }
