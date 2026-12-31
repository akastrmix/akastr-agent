package ledger

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/akastrmix/akastr-agent/internal/sockdiag"
	"github.com/akastrmix/akastr-agent/internal/xray/accesslog"
)

var (
	nodeA = netip.MustParseAddr("198.51.100.1")
	nodeB = netip.MustParseAddr("198.51.100.2")
)

// harness is a kernel, an access log and a clock the test drives by hand.
type harness struct {
	t       *testing.T
	l       *Ledger
	kernel  map[uint64]sockdiag.Conn
	dumpErr error
	logErr  error
	now     time.Time
	ended   []Ended
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, kernel: map[uint64]sockdiag.Conn{}, now: time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)}
	h.l = newLedger(h, h.dump, func(context.Context, func(sockdiag.Conn)) error { return nil })
	h.l.now = func() time.Time { return h.now }
	h.l.ended = func(e Ended) { h.ended = append(h.ended, e) }
	return h
}

func (h *harness) Run(ctx context.Context, _ func([]accesslog.Line)) error {
	<-ctx.Done()
	return ctx.Err()
}

func (h *harness) Err() error { return h.logErr }

func (h *harness) dump() ([]sockdiag.Conn, error) {
	return slices.Collect(maps.Values(h.kernel)), h.dumpErr
}

// open adds a connection from remote to port on local that already carried
// down bytes to the client.
func (h *harness) open(cookie uint64, local netip.Addr, port uint16, remote string, down uint64) {
	h.kernel[cookie] = sockdiag.Conn{Cookie: cookie, Local: netip.AddrPortFrom(local, port), Remote: netip.MustParseAddrPort(remote), BytesAcked: down}
}

func (h *harness) send(cookie uint64, down, up uint64) {
	c := h.kernel[cookie]
	c.BytesAcked += down
	c.BytesReceived += up
	h.kernel[cookie] = c
}

// shut closes a connection after it carried down more bytes, with or
// without the kernel's notice.
func (h *harness) shut(cookie uint64, down uint64, notice bool) {
	h.send(cookie, down, 0)
	c := h.kernel[cookie]
	delete(h.kernel, cookie)
	if notice {
		h.l.close(c)
	}
}

// tick lets d pass and dumps.
func (h *harness) tick(d time.Duration) {
	h.now = h.now.Add(d)
	h.l.poll()
}

// line passes a line written at at about remote on port.
func (h *harness) line(at time.Time, port uint16, remote, email string, udp bool) {
	h.l.claim([]accesslog.Line{lineAt(at, port, remote, email, udp)})
}

func lineAt(at time.Time, port uint16, remote, email string, udp bool) accesslog.Line {
	return accesslog.Line{Conn: accesslog.Conn{Port: port, Remote: netip.MustParseAddrPort(remote)}, Email: email, At: at, Written: at, TCP: true, UDP: udp}
}

// totals are each user's down bytes over its bound connections, open or
// ended, and its open connections.
func (h *harness) totals() map[string][2]uint64 {
	h.t.Helper()
	out := map[string][2]uint64{}
	add := func(email string, down uint64) {
		t := out[email]
		t[0] += down
		out[email] = t
	}
	for _, e := range h.ended {
		add(e.Line.Email, e.Down)
	}
	for _, s := range h.l.sockets {
		if s.email != "" {
			add(s.email, s.acked)
		}
	}
	for email, n := range h.l.Connections().Users {
		t := out[email]
		t[1] = uint64(n)
		out[email] = t
	}
	return out
}

func (h *harness) flows(email string) []string {
	var out []string
	for _, f := range h.l.Flows(map[string]bool{email: true})[email] {
		local := f.Local.String()
		if !f.Local.Addr().IsValid() {
			local = fmt.Sprintf(":%d", f.Local.Port())
		}
		out = append(out, f.Proto+" "+local+" "+f.Remote.String())
	}
	slices.Sort(out)
	return out
}

func (h *harness) expect(want map[string][2]uint64) {
	h.t.Helper()
	if got := h.totals(); !reflect.DeepEqual(got, want) {
		h.t.Fatalf("totals %v, want %v", got, want)
	}
}

// A connection is found whether the kernel or the log shows it first, and a
// short one whose line is read after it closed still counts in full.
func TestBindsWhicheverComesFirst(t *testing.T) {
	h := newHarness(t)
	h.tick(0)
	// The kernel first.
	h.open(1, nodeA, 443, "203.0.113.9:1001", 0)
	h.tick(2 * time.Second)
	h.send(1, 1000, 10)
	h.line(h.now, 443, "203.0.113.9:1001", "ak-a", false)
	// The log first; the connection carried bytes before the next dump.
	h.line(h.now, 443, "203.0.113.9:1002", "ak-b", false)
	h.open(2, nodeA, 443, "203.0.113.9:1002", 2000)
	h.tick(2 * time.Second)
	// Opened and closed between two dumps, its line read after the close.
	written := h.now
	h.open(3, nodeA, 443, "203.0.113.9:1003", 0)
	h.now = h.now.Add(time.Second)
	h.shut(3, 3000, true)
	h.line(written, 443, "203.0.113.9:1003", "ak-c", false)
	h.tick(time.Second)
	h.expect(map[string][2]uint64{"ak-a": {1000, 1}, "ak-b": {2000, 1}, "ak-c": {3000, 0}})
	if got := h.flows("ak-a"); !reflect.DeepEqual(got, []string{"tcp 198.51.100.1:443 203.0.113.9:1001"}) {
		t.Fatalf("flows %v", got)
	}
	// A closed connection leaves the limiter at once; its last bytes count.
	h.shut(1, 500, true)
	if got := h.flows("ak-a"); len(got) != 0 {
		t.Fatalf("closed connection still limited: %v", got)
	}
	// Without a notice, it is gone after two dumps, unless a dump shows it
	// again.
	missed := h.kernel[2]
	h.shut(2, 0, false)
	h.tick(2 * time.Second)
	if len(h.flows("ak-b")) != 1 {
		t.Fatal("one missed dump closed a connection")
	}
	h.tick(2 * time.Second)
	if len(h.flows("ak-b")) != 0 {
		t.Fatal("a connection missing from two dumps is still limited")
	}
	h.kernel[2] = missed
	h.tick(2 * time.Second)
	if len(h.flows("ak-b")) != 1 {
		t.Fatal("a connection shown again stays closed")
	}
	h.shut(2, 0, false)
	h.tick(2 * time.Second)
	h.tick(2 * time.Second)
	h.expect(map[string][2]uint64{"ak-a": {1500, 0}, "ak-b": {2000, 0}, "ak-c": {3000, 0}})
	if len(h.flows("ak-b")) != 0 {
		t.Fatal("a connection missing from two dumps is still limited")
	}
}

// An ended connection tells all it carried: bytes from before its line came
// are its own as much as the rest.
func TestConnectionsCountAllTheyCarried(t *testing.T) {
	h := newHarness(t)
	h.tick(0)
	// A connection whose line comes long after it opened.
	h.open(1, nodeA, 443, "203.0.113.9:1001", 0)
	for range 20 {
		h.send(1, 1<<20, 0)
		h.tick(2 * time.Second)
	}
	h.line(h.now, 443, "203.0.113.9:1001", "ak-a", false)
	h.send(1, 1<<20, 0)
	h.tick(2 * time.Second)
	h.expect(map[string][2]uint64{"ak-a": {21 << 20, 1}})
	// A notice for a connection closed before the first dump is history.
	h2 := newHarness(t)
	h2.l.close(sockdiag.Conn{Cookie: 9, Local: netip.AddrPortFrom(nodeA, 443), Remote: netip.MustParseAddrPort("203.0.113.9:1009"), BytesAcked: 50 << 20})
	h2.tick(0)
	h2.line(h2.now, 443, "203.0.113.9:1009", "ak-c", false)
	h2.expect(map[string][2]uint64{})
}

// A connection open when the Agent started takes the newest line of its
// address written before then: the log's tail also holds the lines of
// connections that closed earlier, another user's on a port a relay reused or
// the same user's. Lines come oldest first, and some a little late.
func TestOpenAtStartTakesItsNewestLine(t *testing.T) {
	h := newHarness(t)
	h.open(1, nodeA, 443, "203.0.113.9:1001", 100)
	h.open(2, nodeA, 443, "203.0.113.9:1002", 200)
	h.open(3, nodeA, 443, "203.0.113.9:1003", 300)
	h.tick(0)
	start := h.now
	h.l.claim([]accesslog.Line{
		lineAt(start.Add(-10*time.Minute), 443, "203.0.113.9:1001", "ak-a", false),
		lineAt(start.Add(-9*time.Minute), 443, "203.0.113.9:1002", "ak-c", false),
		lineAt(start.Add(-5*time.Minute), 443, "203.0.113.9:1003", "ak-d", false),
		lineAt(start.Add(-time.Minute), 443, "203.0.113.9:1001", "ak-b", false),
		lineAt(start.Add(-30*time.Second), 443, "203.0.113.9:1002", "ak-c", false),
	})
	h.tick(2 * time.Second)
	// Written just before the start, read after the tail.
	h.line(start.Add(-time.Second), 443, "203.0.113.9:1003", "ak-e", false)
	// A line written since is a request on the open connection, as before.
	h.line(h.now, 443, "203.0.113.9:1002", "ak-c", false)
	h.expect(map[string][2]uint64{"ak-b": {100, 1}, "ak-c": {200, 1}, "ak-e": {300, 1}})
	// Once the tail is in, an old line takes nothing over.
	h.tick(claimWait)
	h.line(start.Add(-time.Millisecond), 443, "203.0.113.9:1003", "ak-f", false)
	h.expect(map[string][2]uint64{"ak-b": {100, 1}, "ak-c": {200, 1}, "ak-e": {300, 1}})
	// They end with no record: the requests on them before the start, and so
	// the sites their bytes went to, are unknown.
	for cookie := range uint64(3) {
		h.shut(cookie+1, 0, true)
	}
	h.tick(keepClosed + 2*time.Second)
	if len(h.ended) != 0 {
		t.Fatalf("connections open at the start ended %+v", h.ended)
	}
}

// A log that begins late, as when Xray starts after the Agent, still gives a connection
// open at the start its newest line.
func TestLateTailTakesItsNewestLine(t *testing.T) {
	h := newHarness(t)
	h.open(1, nodeA, 443, "203.0.113.9:1001", 100)
	h.tick(0)
	start := h.now
	h.tick(claimWait + 2*time.Second)
	h.l.claim([]accesslog.Line{
		lineAt(start.Add(-10*time.Minute), 443, "203.0.113.9:1001", "ak-a", false),
		lineAt(start.Add(-time.Minute), 443, "203.0.113.9:1001", "ak-b", false),
	})
	h.expect(map[string][2]uint64{"ak-b": {100, 1}})
}

// Another user's line written just after the start, at the address of a
// connection the log's tail bound, may be the connection's own come late or
// a new connection's whose old one closed unnoticed: the old connection
// counts for nobody until it closes, no line takes it again, and
// the contesting line takes no other connection, a new one at the address
// included, which its own later line binds.
func TestContestedOpenConnectionCountsForNobody(t *testing.T) {
	h := newHarness(t)
	h.open(1, nodeA, 443, "203.0.113.9:1001", 100)
	h.open(2, nodeA, 443, "203.0.113.9:1002", 200)
	h.tick(0)
	start := h.now
	h.l.claim([]accesslog.Line{
		lineAt(start.Add(-10*time.Minute), 443, "203.0.113.9:1001", "ak-a", false),
		lineAt(start.Add(-10*time.Minute), 443, "203.0.113.9:1002", "ak-a", false),
	})
	h.tick(time.Second)
	h.shut(2, 0, false)
	h.open(4, nodeA, 443, "203.0.113.9:1002", 50)
	h.line(start.Add(1500*time.Millisecond), 443, "203.0.113.9:1001", "ak-b", false)
	h.line(start.Add(1500*time.Millisecond), 443, "203.0.113.9:1002", "ak-c", false)
	h.tick(time.Second)
	h.line(start.Add(2500*time.Millisecond), 443, "203.0.113.9:1001", "ak-b", false)
	h.tick(time.Second)
	h.expect(map[string][2]uint64{})
	h.shut(1, 0, true)
	h.open(5, nodeA, 443, "203.0.113.9:1001", 70)
	h.tick(time.Second)
	h.line(h.now, 443, "203.0.113.9:1001", "ak-e", false)
	h.expect(map[string][2]uint64{"ak-e": {70, 1}})
	// Closed, the contested ones end with no record.
	h.tick(keepClosed + 2*time.Second)
	for _, e := range h.ended {
		if e.Line.Email != "ak-e" {
			t.Fatalf("a contested connection ended for %s", e.Line.Email)
		}
	}
}

// A connection open at the start on an inbound that takes both TCP and UDP
// counts for nobody until it closes: its own line and the tail's other lines
// are not passed on, and another user's line at its address may be a UDP
// flow from the same relay port, which stays that user's flow.
func TestOpenAtStartOnTCPAndUDPInboundCountsForNobody(t *testing.T) {
	h := newHarness(t)
	h.open(1, nodeA, 8388, "203.0.113.9:1001", 100)
	h.tick(0)
	// The log's tail, which may be either, binds nothing and is no flow.
	old := lineAt(h.now.Add(-time.Minute), 8388, "203.0.113.9:1001", "ak-a", true)
	old.Backlog = true
	h.l.claim([]accesslog.Line{old})
	h.tick(time.Minute)
	if got := h.flows("ak-a"); got != nil {
		t.Fatalf("an old line is a flow: %v", got)
	}
	h.line(h.now, 8388, "203.0.113.9:1001", "ak-b", true)
	h.tick(2 * time.Second)
	h.expect(map[string][2]uint64{})
	if got := h.flows("ak-b"); !reflect.DeepEqual(got, []string{"udp :8388 203.0.113.9:1001"}) {
		t.Fatalf("flows %v", got)
	}
}

// On an inbound that takes both TCP and UDP, a connection opened since the
// start that lines of two users written while it is open name counts for
// nobody, in whatever order the lines and the kernel come: either line may
// be its own and the other a UDP flow from the same relay port. Neither line
// is ever a UDP flow, nor are the later lines of either user at its address
// while it is open, which may be requests on it, and the connection ends
// with no record.
func TestTwoUsersAtANewConnectionOnTCPAndUDPInboundCountForNobody(t *testing.T) {
	const addr = "203.0.113.9:1001"
	for _, order := range []string{"kernel a b", "kernel b a", "a kernel b", "b kernel a", "a b kernel", "b a kernel"} {
		t.Run(order, func(t *testing.T) {
			h := newHarness(t)
			noUDP := func() {
				t.Helper()
				for _, f := range append(h.flows("ak-a"), h.flows("ak-b")...) {
					if strings.HasPrefix(f, "udp") {
						t.Fatalf("flow %s", f)
					}
				}
			}
			h.tick(0)
			h.tick(time.Minute)
			h.open(1, nodeA, 8388, addr, 100)
			written := h.now.Add(500 * time.Millisecond)
			for _, step := range strings.Fields(order) {
				if step == "kernel" {
					h.tick(2 * time.Second)
				} else {
					h.line(written, 8388, addr, "ak-"+step, true)
				}
				noUDP()
			}
			h.tick(2 * time.Second)
			h.expect(map[string][2]uint64{})
			h.line(h.now, 8388, addr, "ak-a", true)
			h.line(h.now, 8388, addr, "ak-b", true)
			h.tick(2 * time.Second)
			h.expect(map[string][2]uint64{})
			noUDP()
			h.shut(1, 0, true)
			h.tick(keepClosed + 2*time.Second)
			if len(h.ended) != 0 {
				t.Fatalf("a contested connection ended for %s", h.ended[0].Line.Email)
			}
		})
	}
}

// Such a connection keeps its one user through that user's later lines,
// another user's flow written before it opened and another user's line
// written after it closed.
func TestNewConnectionOnTCPAndUDPInboundKeepsItsOnlyUser(t *testing.T) {
	const addr = "203.0.113.9:1001"
	h := newHarness(t)
	h.tick(0)
	h.line(h.now.Add(time.Second), 8388, addr, "ak-b", true)
	h.tick(time.Minute)
	h.open(1, nodeA, 8388, addr, 100)
	h.line(h.now.Add(500*time.Millisecond), 8388, addr, "ak-a", true)
	h.tick(2 * time.Second)
	h.line(h.now, 8388, addr, "ak-a", true)
	h.expect(map[string][2]uint64{"ak-a": {100, 1}})
	h.shut(1, 0, true)
	h.line(h.now.Add(time.Second), 8388, addr, "ak-c", true)
	h.tick(keepClosed + 2*time.Second)
	if len(h.ended) != 1 || h.ended[0].Line.Email != "ak-a" || h.ended[0].Requests != 2 {
		t.Fatalf("ended %+v", h.ended)
	}
}

// A relay port reused by another user just after a connection on it closed
// is never counted for the wrong user, however late the close notice is
// taken in. When the closed connection's line cannot be told from the new
// one's rival, the new connection counts for nobody.
func TestReusedPortOnTCPAndUDPInboundIsNeverAnotherUsers(t *testing.T) {
	const addr = "203.0.113.9:1001"
	t.Run("short connection between dumps", func(t *testing.T) {
		h := newHarness(t)
		h.tick(0)
		h.tick(time.Minute)
		base := h.now
		h.open(1, nodeA, 8388, addr, 10)
		h.now = base.Add(1300 * time.Millisecond)
		h.shut(1, 0, true)
		h.open(2, nodeA, 8388, addr, 100)
		h.tick(700 * time.Millisecond)
		h.l.claim([]accesslog.Line{
			lineAt(base.Add(1100*time.Millisecond), 8388, addr, "ak-a", true),
			lineAt(base.Add(1500*time.Millisecond), 8388, addr, "ak-b", true),
		})
		h.expect(map[string][2]uint64{})
	})
	t.Run("close notice taken in after the next connection's line", func(t *testing.T) {
		h := newHarness(t)
		h.tick(0)
		h.tick(time.Minute)
		h.open(1, nodeA, 8388, addr, 10)
		h.tick(2 * time.Second)
		h.line(h.now, 8388, addr, "ak-a", true)
		base := h.now
		// Closed at 1.3 s, ak-b's connection opened at 1.35 s and wrote its
		// line at 1.36 s; the notice is taken in at 1.4 s.
		h.now = base.Add(1400 * time.Millisecond)
		h.shut(1, 0, true)
		h.open(2, nodeA, 8388, addr, 100)
		h.tick(600 * time.Millisecond)
		h.l.claim([]accesslog.Line{
			lineAt(base.Add(1360*time.Millisecond), 8388, addr, "ak-b", true),
			lineAt(base.Add(1500*time.Millisecond), 8388, addr, "ak-a", true),
		})
		h.expect(map[string][2]uint64{"ak-a": {10, 0}})
	})
}

// A line of an inbound that takes no TCP, such as Hysteria beside a TCP
// inbound on the same port number, is only ever a UDP flow: logged from the
// relay port of another user's new connection before that connection's own
// line, it binds nothing, and the connection's line still binds it.
func TestUDPOnlyLinesBindNoConnection(t *testing.T) {
	h := newHarness(t)
	h.tick(0)
	h.open(1, nodeA, 443, "203.0.113.9:1001", 100)
	h.tick(2 * time.Second)
	flow := lineAt(h.now, 443, "203.0.113.9:1001", "ak-b", true)
	flow.TCP = false
	h.l.claim([]accesslog.Line{flow})
	h.line(h.now, 443, "203.0.113.9:1001", "ak-a", false)
	h.tick(2 * time.Second)
	h.expect(map[string][2]uint64{"ak-a": {100, 1}})
	if got := h.flows("ak-b"); !reflect.DeepEqual(got, []string{"udp :443 203.0.113.9:1001"}) {
		t.Fatalf("flows %v", got)
	}
}

// Two open connections that a line cannot tell apart count for nobody, and
// neither is limited.
func TestAmbiguousConnectionsCountForNobody(t *testing.T) {
	h := newHarness(t)
	h.tick(0)
	h.open(1, nodeA, 443, "203.0.113.9:1001", 0)
	h.open(2, nodeB, 443, "203.0.113.9:1001", 0)
	h.open(3, nodeB, 443, "203.0.113.9:1002", 0)
	h.tick(2 * time.Second)
	h.line(h.now, 443, "203.0.113.9:1001", "ak-a", false)
	h.line(h.now, 443, "203.0.113.9:1002", "ak-b", false)
	h.send(1, 100, 0)
	h.send(2, 100, 0)
	h.send(3, 100, 0)
	h.tick(2 * time.Second)
	h.expect(map[string][2]uint64{"ak-b": {100, 1}})
	if len(h.flows("ak-a")) != 0 {
		t.Fatal("an ambiguous connection is limited")
	}
	// The same when the line comes first and both appear in one dump, in
	// either order.
	for _, order := range [][2]uint64{{4, 5}, {5, 4}} {
		h.line(h.now, 443, "203.0.113.9:1004", "ak-c", false)
		h.open(4, nodeA, 443, "203.0.113.9:1004", 0)
		h.open(5, nodeB, 443, "203.0.113.9:1004", 0)
		h.l.dump = func() ([]sockdiag.Conn, error) { return []sockdiag.Conn{h.kernel[order[0]], h.kernel[order[1]]}, nil }
		h.tick(time.Second)
		h.l.dump = h.dump
		if len(h.flows("ak-c")) != 0 {
			t.Fatalf("dump order %v bound an ambiguous connection", order)
		}
		h.shut(4, 0, true)
		h.shut(5, 0, true)
	}
}

// A bound connection keeps its user to the end, last bytes included, even
// when the log later names its address for someone else.
func TestBoundConnectionsKeepTheirUser(t *testing.T) {
	h := newHarness(t)
	h.tick(0)
	h.open(1, nodeA, 443, "203.0.113.9:1001", 0)
	h.tick(2 * time.Second)
	h.line(h.now, 443, "203.0.113.9:1001", "ak-a", false)
	h.line(h.now, 443, "203.0.113.9:1001", "ak-b", false)
	h.send(1, 700, 0)
	h.tick(2 * time.Second)
	h.shut(1, 300, true)
	h.expect(map[string][2]uint64{"ak-a": {1000, 0}})
}

// A client port the relay reuses for another user goes to the new user: a
// line never binds a connection that closed before it was written, or one
// that opened after it.
func TestReusedClientPortsFindTheirOwnConnection(t *testing.T) {
	h := newHarness(t)
	h.tick(0)
	h.open(1, nodeA, 443, "203.0.113.9:1001", 0)
	h.tick(2 * time.Second)
	h.line(h.now, 443, "203.0.113.9:1001", "ak-a", false)
	h.now = h.now.Add(time.Second)
	h.shut(1, 100, true)
	// The same address again, for another user, before the next dump.
	h.now = h.now.Add(500 * time.Millisecond)
	h.open(2, nodeA, 443, "203.0.113.9:1001", 0)
	h.line(h.now, 443, "203.0.113.9:1001", "ak-b", false)
	h.tick(time.Second)
	h.send(2, 200, 0)
	// An unbound connection that closed before its address's line was written.
	h.open(3, nodeA, 443, "203.0.113.9:1003", 0)
	h.tick(2 * time.Second)
	h.shut(3, 300, true)
	h.now = h.now.Add(time.Second)
	h.line(h.now, 443, "203.0.113.9:1003", "ak-c", false)
	// An old line of an address a new connection uses now.
	stale := h.now.Add(-time.Minute)
	h.open(4, nodeA, 443, "203.0.113.9:1004", 0)
	h.tick(2 * time.Second)
	h.line(stale, 443, "203.0.113.9:1004", "ak-d", false)
	h.send(4, 400, 0)
	h.tick(2 * time.Second)
	h.expect(map[string][2]uint64{"ak-a": {100, 0}, "ak-b": {200, 1}})
}

// A line waits a while for its TCP connection. On an inbound that also takes
// UDP, a line no TCP connection takes is a UDP flow for two hours.
func TestLinesWaitThenExpire(t *testing.T) {
	h := newHarness(t)
	h.tick(0)
	h.line(h.now, 443, "203.0.113.9:1001", "ak-a", false)
	h.line(h.now, 8443, "203.0.113.9:2001", "ak-u", true)
	h.tick(claimWait + time.Second)
	if len(h.l.claims) != 1 {
		t.Fatalf("claims %v", h.l.claims)
	}
	if got := h.flows("ak-u"); !reflect.DeepEqual(got, []string{"udp :8443 203.0.113.9:2001"}) {
		t.Fatalf("udp flows %v", got)
	}
	// A TCP connection on that inbound takes its line, and the user's further
	// lines for it are not UDP flows.
	h.open(5, nodeA, 8443, "203.0.113.9:2002", 0)
	h.tick(2 * time.Second)
	h.line(h.now, 8443, "203.0.113.9:2002", "ak-u", true)
	h.line(h.now, 8443, "203.0.113.9:2002", "ak-u", true)
	if got := h.flows("ak-u"); !reflect.DeepEqual(got, []string{"tcp 198.51.100.1:8443 203.0.113.9:2002", "udp :8443 203.0.113.9:2001"}) {
		t.Fatalf("flows %v", got)
	}
	h.tick(udpKeep)
	if got := h.flows("ak-u"); !reflect.DeepEqual(got, []string{"tcp 198.51.100.1:8443 203.0.113.9:2002"}) {
		t.Fatalf("flows after two hours %v", got)
	}
	// A line written while the connection was open but read after it closed
	// is still its own; one written after the close may be a UDP flow, once a
	// dump has shown no other connection.
	written := h.now.Add(200 * time.Millisecond)
	h.now = h.now.Add(400 * time.Millisecond)
	h.shut(5, 1000, true)
	h.now = h.now.Add(600 * time.Millisecond)
	h.line(written, 8443, "203.0.113.9:2002", "ak-u", true)
	if got := h.flows("ak-u"); len(got) != 0 {
		t.Fatalf("a late line of a closed connection left %v", got)
	}
	h.line(h.now, 8443, "203.0.113.9:2002", "ak-u", true)
	if got := h.flows("ak-u"); len(got) != 0 {
		t.Fatalf("a line after the close before a dump %v", got)
	}
	h.tick(2 * time.Second)
	if got := h.flows("ak-u"); !reflect.DeepEqual(got, []string{"udp :8443 203.0.113.9:2002"}) {
		t.Fatalf("a line after the close %v", got)
	}
}

// A dump taken before a close notice and read after it neither reopens the
// connection nor counts its bytes again; nor does a repeated notice.
func TestCloseNoticesCountTheLastBytesOnce(t *testing.T) {
	h := newHarness(t)
	h.tick(0)
	h.open(1, nodeA, 443, "203.0.113.9:1001", 1000)
	h.line(h.now, 443, "203.0.113.9:1001", "ak-a", false)
	h.tick(2 * time.Second)
	stale, _ := h.dump()
	h.send(1, 2000, 0)
	final := h.kernel[1]
	delete(h.kernel, 1)
	h.l.close(final)
	h.l.close(final)
	h.l.dump = func() ([]sockdiag.Conn, error) { return stale, nil }
	h.tick(2 * time.Second)
	h.l.dump = h.dump
	h.expect(map[string][2]uint64{"ak-a": {3000, 0}})
	if len(h.flows("ak-a")) != 0 {
		t.Fatal("a stale dump reopened a closed connection")
	}
}

// The connections say why there may be more than they count.
func TestConnectionsSayWhenTheyMayBeShort(t *testing.T) {
	h := newHarness(t)
	h.tick(0)
	if c := h.l.Connections(); c.Kernel != nil || c.Log != nil || len(c.Users) != 0 {
		t.Fatalf("healthy connections %+v", c)
	}
	h.logErr = errors.New("the Xray access log is off")
	if c := h.l.Connections(); c.Log == nil || c.Kernel != nil {
		t.Fatalf("log off: %+v", c)
	}
	h.dumpErr = errors.New("sock_diag: permission denied")
	h.tick(2 * time.Second)
	if c := h.l.Connections(); c.Kernel == nil || h.l.Err() == nil {
		t.Fatalf("kernel unavailable: %+v", c)
	}
	h.dumpErr, h.logErr = nil, nil
	h.tick(2 * time.Second)
	if c := h.l.Connections(); c.Kernel != nil || c.Log != nil || h.l.Err() != nil {
		t.Fatalf("after recovery %+v", c)
	}
}

// A bound connection is told once it is gone for good: the line that bound
// it, when it closed, what it carried for its user, and the requests on it,
// including those logged before the kernel showed it. A connection nobody
// owns is not told.
func TestEndedConnectionsTellTheirLineAndRequests(t *testing.T) {
	h := newHarness(t)
	h.tick(0)
	// A multiplexed connection logs three requests before the next dump.
	first := lineAt(h.now, 443, "203.0.113.9:1001", "ak-a", false)
	first.Dest = accesslog.Dest{Network: "tcp", Host: "example.com", Port: 443}
	h.l.claim([]accesslog.Line{first, lineAt(h.now, 443, "203.0.113.9:1001", "ak-a", false),
		lineAt(h.now.Add(time.Millisecond), 443, "203.0.113.9:1001", "ak-a", false)})
	h.open(1, nodeA, 443, "203.0.113.9:1001", 300)
	h.open(2, nodeA, 443, "203.0.113.9:1002", 0)
	h.tick(2 * time.Second)
	h.send(1, 700, 40)
	h.line(h.now, 443, "203.0.113.9:1001", "ak-a", true)
	h.tick(2 * time.Second)
	h.shut(1, 1000, true)
	closed := h.now
	h.shut(2, 50, true)
	h.tick(keepClosed)
	if len(h.ended) != 0 {
		t.Fatalf("told before the connection was gone for good: %+v", h.ended)
	}
	h.tick(2 * time.Second)
	if len(h.ended) != 1 {
		t.Fatalf("ended %+v", h.ended)
	}
	e := h.ended[0]
	if e.Line.Email != "ak-a" || !e.At.Equal(closed) || e.Down != 2000 || e.Up != 40 || e.Requests != 4 {
		t.Fatalf("ended %+v", e)
	}
	// The newest of the waiting lines bound it, and it says where it went.
	if !e.Line.At.Equal(first.At.Add(time.Millisecond)) || e.Line.Dest != (accesslog.Dest{}) {
		t.Fatalf("bound by %+v", e.Line)
	}
	h.tick(time.Minute)
	if len(h.ended) != 1 {
		t.Fatalf("told twice: %+v", h.ended)
	}
}
