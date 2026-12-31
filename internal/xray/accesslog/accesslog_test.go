package accesslog

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/akastrmix/akastr-agent/internal/xray"
)

func TestParseAcceptedUserLines(t *testing.T) {
	cases := []struct {
		line, tag, addr, email string
		dest                   Dest
		outbound               string
	}{
		{"2026/10/12 12:42:51.677607 from 203.0.113.7:33704 accepted tcp:example.com:443 [inbound-1 >> direct] email: ak-a1", "inbound-1", "203.0.113.7:33704", "ak-a1", Dest{"tcp", "example.com", 443}, "direct"},
		{"2026/10/12 12:42:51.677607 from tcp:203.0.113.7:4000 accepted udp:8.8.8.8:53 [inbound-2 -> direct] email: ak-b2", "inbound-2", "203.0.113.7:4000", "ak-b2", Dest{"udp", "8.8.8.8", 53}, "direct"},
		{"2026/10/12 12:42:51.677607 from [::ffff:203.0.113.7]:6000 accepted tcp:[2001:db8::9]:80 [inbound-3 ==> blocked] email: ak-c3", "inbound-3", "203.0.113.7:6000", "ak-c3", Dest{"tcp", "2001:db8::9", 80}, "blocked"},
		// Older releases name no network for Shadowsocks 2022.
		{"2026/10/12 12:42:51.677607 from 203.0.113.7:8000 accepted api.example:443 [inbound-5 >> direct] email: ak-e5", "inbound-5", "203.0.113.7:8000", "ak-e5", Dest{"", "api.example", 443}, "direct"},
		{"2026/10/12 12:42:51.677607 from 203.0.113.7:8001 accepted [2001:db8::9]:53 [inbound-5 >> direct] email: ak-e5", "inbound-5", "203.0.113.7:8001", "ak-e5", Dest{"", "2001:db8::9", 53}, "direct"},
		// A destination it cannot read still says whose the connection is.
		{"2026/10/12 12:42:51.677607 from 203.0.113.7:7000 accepted unknown [inbound-4 >> direct] email: ak-d4", "inbound-4", "203.0.113.7:7000", "ak-d4", Dest{}, "direct"},
		{"2026/10/12 12:42:51.677607 from 203.0.113.7:7001 accepted tcp:ex\"<a>mple.com:443 [inbound-4 >> direct] email: ak-d4", "inbound-4", "203.0.113.7:7001", "ak-d4", Dest{}, "direct"},
		{"2026/10/12 12:42:51.677607 from 203.0.113.7:7002 accepted tcp:.:443 [inbound-4 >> direct] email: ak-d4", "inbound-4", "203.0.113.7:7002", "ak-d4", Dest{}, "direct"},
	}
	stamp := time.Date(2026, 10, 12, 12, 42, 51, 677607000, time.Local)
	for _, c := range cases {
		e, ok := parse([]byte(c.line))
		if !ok || e.tag != c.tag || e.addr != netip.MustParseAddrPort(c.addr) || e.email != c.email || !e.at.Equal(stamp) ||
			e.dest != c.dest || e.outbound != c.outbound {
			t.Fatalf("parse(%q) = %+v %v", c.line, e, ok)
		}
	}
	if e, ok := parse([]byte("garbled from 203.0.113.7:1 accepted tcp:example.com:443 [inbound-1 >> direct] email: ak-a1")); !ok || !e.at.IsZero() {
		t.Fatalf("a line without a time = %+v %v", e, ok)
	}
	for _, line := range []string{
		"2026/10/12 12:42:51.677607 from 203.0.113.7:33704 rejected  proxy/vless/encoding: invalid request user id",
		"2026/10/12 12:42:51.677607 from 127.0.0.1:40000 accepted tcp:127.0.0.1:62789 [api -> api]",
		"2026/10/12 12:42:51.677607 from 203.0.113.7:0 accepted tcp:example.com:443 [inbound-1 >> direct] email: ak-a1",
		// Without the route the inbound, and so the connection, is unknown.
		"2026/10/12 12:42:51.677607 from [2001:db8::7]:5000 accepted tcp:example.com:443 email: old-user",
		"from 203.0.113.7:1 accepted tcp:example.com:443 [inbound-1 >> direct] email: ",
		"half a line",
	} {
		if _, ok := parse([]byte(line)); ok {
			t.Fatalf("parse accepted %q", line)
		}
	}
}

const (
	idA = "0b6a2c1e-5f1d-4c33-9a8e-2d7c4a1b9e10"
	idB = "1b6a2c1e-5f1d-4c33-9a8e-2d7c4a1b9e10"
)

func tag(id string, port uint16, tcp, udp bool) string {
	return xray.InboundTag{ID: id, Port: port, TCP: tcp, UDP: udp, Digest: "0123abcd"}.String()
}

func lineFor(n int) string {
	return lineAt("2026/10/12 12:00:00.000000", tag(idA, 443, true, false), fmt.Sprint("203.0.113.1:", n), fmt.Sprint("ak-", n))
}

func lineAt(stamp, tag, addr, email string) string {
	return stamp + " from " + addr + " accepted tcp:example.com:443 [" + tag + " >> direct] email: " + email + "\n"
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

// xrayLog writes the log as Xray does: it goes on with the file it opened,
// whatever becomes of the name, until told to open it again.
type xrayLog struct {
	t    *testing.T
	path string
	file *os.File
	deaf bool
}

func (x *xrayLog) reopen(context.Context) error {
	if x.deaf {
		return errors.New("no answer")
	}
	if x.file != nil {
		x.file.Close()
	}
	var err error
	x.file, err = os.OpenFile(x.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	return err
}

func (x *xrayLog) write(from, to int) {
	x.t.Helper()
	for n := from; n <= to; n++ {
		if _, err := x.file.WriteString(lineFor(n)); err != nil {
			x.t.Fatal(err)
		}
	}
}

func startLog(t *testing.T) (*Log, *xrayLog, *time.Time) {
	t.Helper()
	x := &xrayLog{t: t, path: filepath.Join(t.TempDir(), "access.log")}
	now := time.Date(2026, 10, 12, 12, 0, 1, 0, time.Local)
	return x.agent(&now), x, &now
}

// agent is an Agent that starts now.
func (x *xrayLog) agent(now *time.Time) *Log {
	l := New(x.path, x.reopen, func() map[string]bool { return map[string]bool{"blocked": true, "drop-ads": true} })
	l.now = func() time.Time { return *now }
	return l
}

// read polls once and names the lines by number, old ones with a star.
func read(t *testing.T, l *Log) string {
	t.Helper()
	lines, _ := l.poll(t.Context())
	var got []string
	for _, line := range lines {
		name := strings.TrimPrefix(line.Email, "ak-")
		if line.Backlog {
			name += "*"
		}
		got = append(got, name)
	}
	return strings.Join(got, " ")
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Every line is read once and in order while the log is renamed under Xray,
// which writes a few more into the old file; that one goes once it is quiet.
func TestRotationLosesAndRepeatsNothing(t *testing.T) {
	l, x, now := startLog(t)
	if read(t, l); l.Err() == nil {
		t.Fatal("a log that is not there yet is no error")
	}
	_ = x.reopen(t.Context())
	l.rotateAt = int64(3 * len(lineFor(1)))
	x.write(1, 2)
	if got := read(t, l); got != "1 2" {
		t.Fatalf("read %q", got)
	}
	x.write(3, 4)
	if got := read(t, l); got != "3 4" || exists(x.path) || !exists(x.path+oldSuffix) {
		t.Fatalf("read %q; the log was not renamed", got)
	}
	// Xray does not answer: it writes on where it was, and is asked again.
	x.deaf = true
	x.write(5, 5)
	if got := read(t, l); got != "5" {
		t.Fatalf("read %q", got)
	}
	x.deaf = false
	*now = now.Add(reopenEvery)
	x.write(6, 6)
	if got := read(t, l); got != "6" || !exists(x.path) {
		t.Fatalf("read %q; the log was not opened again", got)
	}
	x.write(7, 7)
	appendTo(t, x.path+oldSuffix, lineFor(99))
	if got := read(t, l); got != "99 7" {
		t.Fatalf("a last line in the old file: %q", got)
	}
	*now = now.Add(settled)
	x.write(8, 8)
	if got := read(t, l); got != "8" || exists(x.path+oldSuffix) {
		t.Fatalf("read %q; the old file was not removed", got)
	}
	// Half a line waits for its end.
	appendTo(t, x.path, lineFor(9)[:20])
	if got := read(t, l); got != "" {
		t.Fatalf("half a line: %q", got)
	}
	appendTo(t, x.path, lineFor(9)[20:])
	if got := read(t, l); got != "9" {
		t.Fatalf("its end: %q", got)
	}
}

// An Agent that starts finds what the last one left, a rotation it did not
// finish included, and knows those lines for old ones.
func TestStartFinishesARotation(t *testing.T) {
	_, x, now := startLog(t)
	_ = x.reopen(t.Context())
	x.write(1, 2)
	if err := os.Rename(x.path, x.path+oldSuffix); err != nil {
		t.Fatal(err)
	}
	l := x.agent(now)
	if got := read(t, l); got != "1* 2*" {
		t.Fatalf("read %q", got)
	}
	x.write(3, 3)
	if got := read(t, l); got != "3" {
		t.Fatalf("a line of a log opened since is new: %q", got)
	}
	*now = now.Add(settled)
	read(t, l)
	if exists(x.path + oldSuffix) {
		t.Fatal("the old file stays")
	}
	if got := read(t, x.agent(now)); got != "3*" {
		t.Fatalf("the next Agent reads %q", got)
	}
}

// The owner may empty or delete a log that fills the disk.
func TestLogEmptiedOrRemovedByHand(t *testing.T) {
	l, x, _ := startLog(t)
	_ = x.reopen(t.Context())
	x.write(1, 3)
	read(t, l)
	if err := os.Truncate(x.path, 0); err != nil {
		t.Fatal(err)
	}
	x.write(4, 4)
	if got := read(t, l); got != "4" {
		t.Fatalf("after emptying: %q", got)
	}
	if err := os.Remove(x.path); err != nil {
		t.Fatal(err)
	}
	read(t, l)
	_ = x.reopen(t.Context())
	x.write(5, 5)
	if got := read(t, l); got != "5" {
		t.Fatalf("after removing: %q", got)
	}
}

// The tag says the port and the networks. An old line keeps its time; a new
// line stamped on another clock counts as read now but keeps the time it
// carries. A line sent to a blackhole outbound is blocked, whatever the
// outbound is called. A tag the Agent did not write names no connection.
func TestLinesNameTheirConnection(t *testing.T) {
	l, x, now := startLog(t)
	both, udp := tag(idB, 8443, true, true), tag(idB, 9443, false, true)
	appendTo(t, x.path, lineAt("2026/10/12 11:30:00.000000", both, "203.0.113.2:2", "ak-b")+
		lineAt("2026/10/12 11:30:00.000000", "ak-f-tcp-7001-0123abcd", "203.0.113.3:3", "ak-c")+
		lineAt("2026/10/12 11:40:00.000000", udp, "203.0.113.4:4", "ak-h"))
	line := func(port uint16, addr, email string, at, written time.Time, backlog, tcp, udp bool) Line {
		return Line{Conn: Conn{port, netip.MustParseAddrPort(addr)}, Email: email, At: at, Written: written,
			Backlog: backlog, TCP: tcp, UDP: udp, Dest: Dest{"tcp", "example.com", 443}, Outbound: "direct"}
	}
	at := func(h, m, s, ms int) time.Time { return time.Date(2026, 10, 12, h, m, s, ms*1e6, time.Local) }
	got, err := l.poll(t.Context())
	want := []Line{
		line(8443, "203.0.113.2:2", "ak-b", at(11, 30, 0, 0), at(11, 30, 0, 0), true, true, true),
		line(9443, "203.0.113.4:4", "ak-h", at(11, 40, 0, 0), at(11, 40, 0, 0), true, false, true),
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("old lines %+v, %v", got, err)
	}
	*now = at(12, 0, 30, 0)
	tcp := tag(idA, 443, true, false)
	appendTo(t, x.path, lineAt("2026/10/12 07:59:59.500000", tcp, "203.0.113.8:8", "ak-new")+
		"2026/10/12 12:00:29.600000 from 203.0.113.9:10 accepted tcp:10.0.0.1:80 ["+tcp+" -> drop-ads] email: ak-d\n")
	blocked := line(443, "203.0.113.9:10", "ak-d", at(12, 0, 29, 600), at(12, 0, 29, 600), false, true, false)
	blocked.Dest, blocked.Outbound, blocked.Blocked = Dest{"tcp", "10.0.0.1", 80}, "drop-ads", true
	want = []Line{line(443, "203.0.113.8:8", "ak-new", *now, at(7, 59, 59, 500), false, true, false), blocked}
	if got, err = l.poll(t.Context()); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("new lines %+v, %v", got, err)
	}
}
