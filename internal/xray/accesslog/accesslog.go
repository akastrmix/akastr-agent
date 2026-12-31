// Package accesslog reads the access log of the Agent's own Xray and passes
// on, line by line, who a connection Xray accepted belongs to and what it
// asked for. A connection is known there by the inbound port it arrived on
// and the client address and port Xray accepted it from; behind a relay that
// is the relay's address, one per relayed connection. The Agent wrote the
// inbound's tag, which says the port (internal/xray, InboundTag). The package
// keeps no connections: internal/xray/ledger matches the lines to the
// kernel's.
//
// The log holds what customers visit and grows without end, so the package
// also rotates it: it renames the file, has Xray open the log again, and
// removes the renamed file once it has read all of it.
package accesslog

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/akastrmix/akastr-agent/internal/xray"
)

const (
	// A new connection is limited only once its line is read, so the log is
	// read often; a read with nothing new costs one read call.
	pollInterval = 250 * time.Millisecond
	// A line read while following the log is at most this old. A line that
	// seems older, or later than now, was stamped on another clock or in
	// another time zone, and counts as written when it was read.
	maxDelay = time.Minute
	// rotateAt is a few days of a quiet node and some hours of a busy one.
	// What an Agent finds on starting is how it knows whose the open
	// connections are, so it is several times what is read then.
	rotateAt = 32 << 20
	// Xray opens the log again while a last line may still be on its way into
	// the renamed file, which goes once it has been quiet this long.
	settled     = 2 * time.Second
	reopenEvery = 10 * time.Second
	reopenLimit = 5 * time.Second
	// oldSuffix names the renamed file.
	oldSuffix = ".old"
)

// Conn is a connection as the access log names it: the inbound port it
// arrived on and the client address it came from.
type Conn struct {
	Port   uint16
	Remote netip.AddrPort
}

// Line is one access log line: Xray accepted a request of Email on Conn for
// Dest and sent it out through Outbound.
type Line struct {
	Conn  Conn
	Email string
	// At is when the line counts as written for finding its connection: the
	// time it carries, or when it was read when that time is off. It is zero
	// for an old line without a readable time.
	At time.Time
	// Written is the time the line carries, zero when it has none.
	Written time.Time
	// Backlog is set for a line read on opening the log, which an earlier
	// process may have read already.
	Backlog bool
	// TCP is set when the inbound takes TCP. A line of one that does not
	// names no TCP connection, only a UDP flow, even on the port of another
	// inbound that takes TCP.
	TCP bool
	// UDP is set when the line may belong to a UDP flow rather than a TCP
	// connection: the inbound takes UDP. Which a line of an inbound that takes
	// both is for is not told apart, so the ledger leaves out such an
	// inbound's backlog: as a TCP line an old one could give a connection open
	// on opening the log to another user's UDP flow from the same relay
	// address, and as a UDP flow it would stay limited for hours.
	UDP      bool
	Dest     Dest
	Outbound string
	// Blocked is set when Outbound is a blackhole in the running
	// configuration, whatever it is called.
	Blocked bool
}

// Dest is where a request asked to go. Host is empty when the line did not
// say in a form this package reads; Network is "tcp" or "udp", or empty when
// the line does not say, as Shadowsocks 2022 lines of older releases.
type Dest struct {
	Network, Host string
	Port          uint16
}

// Log follows the access log.
type Log struct {
	path string
	// reopen has Xray close the log and open it again by its path.
	reopen func(context.Context) error
	// blackholes are the tags of the outbounds that drop what they are sent.
	blackholes func() map[string]bool
	now        func() time.Time
	rotateAt   int64

	mu  sync.Mutex
	err error

	// The rest is Run's own. started is set once the files found on starting
	// were opened: whatever appears later holds no old lines.
	started      bool
	current, old *follower
	// reopened is when Xray was told to open the log again since current was
	// renamed to old, zero until then; retry is when to tell it again.
	reopened, retry time.Time
	quiet           time.Time
}

func New(path string, reopen func(context.Context) error, blackholes func() map[string]bool) *Log {
	return &Log{path: path, reopen: reopen, blackholes: blackholes, now: time.Now, rotateAt: rotateAt,
		err: errors.New("xray access log not read yet")}
}

// RotateAt changes the size at which the log is rotated, for tests; call it
// before Run.
func (l *Log) RotateAt(size int64) { l.rotateAt = size }

// Err reports why the log is not being followed, or nil while it is.
func (l *Log) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

func (l *Log) setErr(err error) {
	l.mu.Lock()
	l.err = err
	l.mu.Unlock()
}

// Run follows the log until ctx ends and passes each poll's lines to emit, in
// the order they were written. On starting it first passes the lines already
// there, those of a renamed file not removed yet first. Losing the log is not
// fatal: Err says why until it can be read again.
func (l *Log) Run(ctx context.Context, emit func([]Line)) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	defer func() { l.current.close(); l.old.close() }()
	for {
		lines, err := l.poll(ctx)
		if len(lines) > 0 {
			emit(lines)
		}
		l.setErr(err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (l *Log) poll(ctx context.Context) ([]Line, error) {
	if !l.started {
		if old, err := follow(l.path+oldSuffix, true); err == nil {
			l.old = old
		}
	}
	if l.current != nil && l.current.replaced(l.path) {
		// Someone removed the log: Xray soon writes a new one.
		l.current.close()
		l.current = nil
	}
	var openErr error
	if l.current == nil {
		if l.current, openErr = follow(l.path, !l.started); openErr != nil {
			l.current = nil
		}
	}
	l.started = true

	var entries []entry
	take := func(raw []byte, backlog bool) {
		if e, ok := parse(raw); ok {
			e.backlog = backlog
			entries = append(entries, e)
		}
	}
	var failed []error
	if l.old != nil {
		more, err := l.old.poll(take)
		failed = append(failed, err)
		l.finishOld(ctx, more)
	}
	if l.current != nil {
		_, err := l.current.poll(take)
		failed = append(failed, err)
		if l.old == nil && l.current.off >= l.rotateAt {
			l.rotate()
		}
	} else if l.old == nil {
		failed = append(failed, openErr)
	}
	return l.lines(entries), errors.Join(failed...)
}

// rotate renames the log. Xray goes on writing to the renamed file until
// finishOld has it open the log again.
func (l *Log) rotate() {
	if err := os.Rename(l.path, l.path+oldSuffix); err != nil {
		slog.Warn("Xray access log not rotated", "error", err.Error())
		return
	}
	l.old, l.current = l.current, nil
	l.reopened, l.retry = time.Time{}, time.Time{}
}

// finishOld has Xray open the log again and removes the renamed file once
// nothing more is written to it. An Agent that starts with one does not know
// how far the last one got, so it does all of it again.
func (l *Log) finishOld(ctx context.Context, more bool) {
	now := l.now()
	if l.reopened.IsZero() {
		if now.Before(l.retry) {
			return
		}
		limited, cancel := context.WithTimeout(ctx, reopenLimit)
		defer cancel()
		if err := l.reopen(limited); err != nil {
			l.retry = now.Add(reopenEvery)
			return
		}
		l.reopened, l.quiet = now, now
		return
	}
	if more {
		l.quiet = now
	}
	if now.Sub(l.quiet) < settled {
		return
	}
	if err := os.Remove(l.path + oldSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("rotated Xray access log not removed", "error", err.Error())
	}
	l.old.close()
	l.old = nil
}

// lines passes on the entries of inbounds whose tag the Agent wrote.
func (l *Log) lines(entries []entry) []Line {
	if len(entries) == 0 {
		return nil
	}
	now, blackholes := l.now(), l.blackholes()
	out := make([]Line, 0, len(entries))
	for _, e := range entries {
		tag, ok := xray.ParseInboundTag(e.tag)
		if !ok {
			continue
		}
		at := e.at
		switch {
		case e.backlog && at.After(now):
			at = now
		case !e.backlog && (at.After(now) || now.Sub(at) > maxDelay):
			at = now
		}
		out = append(out, Line{Conn: Conn{tag.Port, e.addr}, Email: e.email, At: at, Written: e.at, Backlog: e.backlog,
			TCP: tag.TCP, UDP: tag.UDP, Dest: e.dest, Outbound: e.outbound, Blocked: blackholes[e.outbound]})
	}
	return out
}
