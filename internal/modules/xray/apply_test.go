package xray

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

var (
	inA, inB = inboundPrefix + idA, inboundPrefix + idB

	alice  = account("ak-a1", "00000000-0000-4000-8000-0000000000a1", "xtls-rprx-vision", true)
	bob    = account("ak-b2", "00000000-0000-4000-8000-0000000000b2", "xtls-rprx-vision", true)
	carolS = account("ak-c3", psk1, "", true)

	twoInbounds = map[string]string{inA: realityTarget("443", alice), inB: ssTarget("8443", "tcp,udp", carolS)}
)

// Whatever changes for one customer, the others notice nothing: only what
// differs is touched, and Xray is never restarted for it.
func TestHotUpdateTouchesOnlyWhatChanged(t *testing.T) {
	n := newNode(t)
	n.expect(twoInbounds)
	if n.changes() != "start" || n.customers() != "443/ak-a1 8443/ak-c3" {
		t.Fatalf("started with %q", n.customers())
	}
	outA, outB := routingWith("ak-o-a", `{"users":["ak-a1"],"outbound":"ak-o-a"}`), routingWith("ak-o-b", `{"users":["ak-a1"],"outbound":"ak-o-b"}`)
	reset := strings.Replace(alice, "0000000000a1", "0000000000a9", 1)
	off := strings.Replace(alice, `"enabled":true`, `"enabled":false`, 1)
	for _, step := range []struct {
		name      string
		given     map[string]string
		changes   string
		customers string
	}{
		{"nothing", twoInbounds, "", "443/ak-a1 8443/ak-c3"},
		{"a new account", with(twoInbounds, inA, realityTarget("443", alice+","+bob)), "adu ak-b2", "443/ak-a1 443/ak-b2 8443/ak-c3"},
		{"a reset credential", with(twoInbounds, inA, realityTarget("443", reset+","+bob)), "rmu ak-a1; adu ak-a1", "443/ak-a1 443/ak-b2 8443/ak-c3"},
		{"a disabled account", with(twoInbounds, inA, realityTarget("443", off+","+bob)), "rmu ak-a1", "443/ak-b2 8443/ak-c3"},
		{"routing", with(twoInbounds, keyRouting, outA), "rmu ak-b2; ado ak-o-a; adrules 2; adu ak-a1", "443/ak-a1 8443/ak-c3"},
		{"other routing", with(twoInbounds, keyRouting, outB), "ado ak-o-b; adrules 2; rmo ak-o-a", "443/ak-a1 8443/ak-c3"},
		{"another port", with(twoInbounds, keyRouting, outB, inB, ssTarget("8444", "tcp,udp", carolS)), "rmi 8443; adi 8444", "443/ak-a1 8444/ak-c3"},
		{"no account left in ss2022", with(twoInbounds, keyRouting, outB, inB, ssTarget("8444", "tcp,udp", strings.Replace(carolS, "true", "false", 1))), "rmi 8444", "443/ak-a1"},
		{"an inbound retired", map[string]string{inA: twoInbounds[inA], inB: "{}"}, "adrules 1; rmo ak-o-b", "443/ak-a1"},
		{"all accounts gone from reality", map[string]string{inA: realityTarget("443", "")}, "rmu ak-a1", ""},
		{"a key gone", nil, "rmi 443", ""},
	} {
		n.expect(step.given)
		if got := n.changes(); got != step.changes || n.customers() != step.customers {
			t.Errorf("%s: did %q, left %q", step.name, got, n.customers())
		}
	}
	if n.runs != 1 {
		t.Errorf("Xray was started %d times", n.runs)
	}
}

// One wrong routing rule must not hold up accounts: with the routing that
// worked last, an expired customer is still cut off and a new one gets in.
// Only the routing says it was refused.
func TestBadRoutingHoldsUpNoAccount(t *testing.T) {
	n := newNode(t)
	good := routingWith("ak-o-a", `{"inbounds":["`+idA+`"],"outbound":"ak-o-a"}`)
	n.expect(with(twoInbounds, keyRouting, good))
	n.refuse = func(_ string, d document) string {
		if strings.Contains(mustJSON(t, d), "geosite:nope") {
			return "failed to check code NOPE from geosite.dat with " + testKey
		}
		return ""
	}
	// Even after the Agent restarted: what worked is read from the stored file.
	n.agent()
	n.changes()
	bad := with(twoInbounds, keyRouting, routingWith("ak-o-b", `{"domains":["geosite:nope"],"outbound":"ak-o-b"}`), inA, realityTarget("444", bob))
	if codes := n.apply(bad); codes != "routing xray_config_rejected" {
		t.Fatalf("codes %q", codes)
	}
	if n.customers() != "444/ak-b2 8443/ak-c3" || n.runs != 1 {
		t.Fatalf("left %q after %d starts", n.customers(), n.runs)
	}
	// The rule that worked follows the inbound to its new port.
	if stored := n.m.stored(); stored.settings.routing.Rules[0].Inbounds[0] != idA || stored.document.Routing.Rules[0].InboundTag[0] != stored.settings.inbounds[idA].Tag {
		t.Fatalf("rules %+v", stored.document.Routing.Rules)
	}
	if !strings.Contains(n.m.reason, "NOPE") || strings.Contains(n.m.reason, testKey) {
		t.Fatalf("reason %q", n.m.reason)
	}
	// Nothing new to test while nothing changes, and it stays reported.
	tests := n.tests
	if codes := n.apply(bad); codes != "routing xray_config_rejected" || n.tests != tests+1 {
		t.Fatalf("codes %q after %d more tests", codes, n.tests-tests)
	}
	// A wrong inbound is nobody's to replace: everything stays as it was, and
	// each key that is not in effect says so.
	n.refuse = func(string, document) string { return "no" }
	n.changes()
	codes := n.apply(with(bad, inB, ssTarget("8443", "udp", carolS)))
	if codes != idB+" xray_config_rejected\nrouting xray_config_rejected" || n.changes() != "" {
		t.Fatalf("codes %q", codes)
	}
}

// Some commands of the api say they worked and did not. Reading back finds
// that; the restart that follows is only for an Xray still different on the
// next pass, once, and a changed target or another process allows one again.
func TestReadingBackFindsWhatDidNotHappen(t *testing.T) {
	n := newNode(t)
	n.expect(twoInbounds)
	n.ignored["rmu"] = true
	gone := with(twoInbounds, inA, realityTarget("443", bob))
	if codes := n.apply(gone); codes != idA+" xray_apply_failed" || n.runs != 1 {
		t.Fatalf("codes %q after %d starts", codes, n.runs)
	}
	n.expect(gone)
	if n.runs != 2 || n.customers() != "443/ak-b2 8443/ak-c3" {
		t.Fatalf("%d starts, left %q", n.runs, n.customers())
	}
	// A restart that does not help either is not repeated.
	n.ignored["adi"] = true
	more := with(gone, inB, ssTarget("8443", "udp", carolS))
	n.apply(more)
	real := n.start
	n.m.host = faulty{n, func() error { err := real(nil); delete(n.have.inbounds, n.tagOn("8443")); return err }}
	for range 4 {
		if codes := n.apply(more); codes != idB+" xray_restart_failed" && !strings.Contains(codes, "xray_restart_failed") {
			t.Fatalf("codes %q", codes)
		}
	}
	if n.runs != 3 {
		t.Fatalf("%d starts", n.runs)
	}
	// Somebody restarted it: it gets the same chance again.
	n.running.id = "someone else's"
	n.apply(more)
	n.apply(more)
	if n.runs != 4 {
		t.Fatalf("%d starts", n.runs)
	}
}

func (n *node) tagOn(port string) string {
	for tag := range n.have.inbounds {
		if strings.Contains(tag, ":"+port+":") {
			return tag
		}
	}
	return ""
}

// A port two keys want, or another program holds, would have connections land
// on either; nothing is applied, and the reason names the port.
func TestPortsAreCheckedBeforeXrayIsTouched(t *testing.T) {
	n := newNode(t)
	n.expect(twoInbounds)
	n.changes()
	both := with(twoInbounds, inB, ssTarget("443", "tcp", carolS))
	if codes := n.apply(both); codes != idA+" xray_port_taken\n"+idB+" xray_port_taken" || !strings.Contains(n.m.reason, "TCP 443") {
		t.Fatalf("codes %q, reason %q", codes, n.m.reason)
	}
	// UDP on the same number is another port.
	n.expect(with(twoInbounds, inB, ssTarget("443", "udp", carolS)))
	forwards := `{"forwards":[{"protocol":"udp","port":443,"to":"2606:4700:4700::1111","to_port":443}]}`
	if codes := n.apply(with(twoInbounds, inB, ssTarget("443", "udp", carolS), keyForwards, forwards)); codes != "forwards xray_port_taken\n"+idB+" xray_port_taken" &&
		codes != idB+" xray_port_taken\nforwards xray_port_taken" {
		t.Fatalf("codes %q", codes)
	}
	n.changes()
	n.taken[listenPort{"tcp", 9000}] = "nginx"
	busy := with(twoInbounds, inB, ssTarget("9000", "tcp", carolS), inA, realityTarget("443", alice+","+bob))
	if codes := n.apply(busy); codes != idA+" xray_apply_failed\n"+idB+" xray_port_taken" || n.changes() != "" ||
		!strings.Contains(n.m.reason, "TCP 9000（nginx）") {
		t.Fatalf("codes %q, reason %q", codes, n.m.reason)
	}
}

// Fixed settings only change with the Agent; the running Xray takes them in
// one restart, not one a pass.
func TestChangedFixedSettingsRestartOnce(t *testing.T) {
	n := newNode(t)
	n.expect(twoInbounds)
	raw, err := os.ReadFile(n.paths.ConfigFile())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n.paths.ConfigFile(), []byte(strings.Replace(string(raw), `"5m"`, `"9m"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	n.agent()
	n.expect(twoInbounds)
	n.expect(twoInbounds)
	if n.runs != 2 {
		t.Fatalf("%d starts", n.runs)
	}
}

// Without a usable target a key keeps what it covers, and a node whose
// routing was never known does not start serving customers without it.
func TestUnusableTargetsLeaveThingsAsTheyAre(t *testing.T) {
	n := newNode(t)
	if codes := n.apply(with(twoInbounds, keyRouting, "invalid")); !strings.Contains(codes, idA+" xray_apply_failed") || n.runs != 0 {
		t.Fatalf("codes %q after %d starts", codes, n.runs)
	}
	routing := routingWith("ak-o-a", `{"users":["ak-a1"],"outbound":"ak-o-a"}`)
	n.expect(with(twoInbounds, keyRouting, routing))
	n.changes()
	n.agent()
	n.apply(with(twoInbounds, keyRouting, "invalid", inA, "invalid", inB, ssTarget("8443", "tcp,udp", carolS+","+account("ak-d4", psk, "", true))))
	if got := n.changes(); got != "adu ak-d4" || n.customers() != "443/ak-a1 8443/ak-c3 8443/ak-d4" {
		t.Fatalf("did %q, left %q", got, n.customers())
	}
	n.notInstalled = true
	if codes := n.apply(twoInbounds); !strings.Contains(codes, "routing xray_not_installed") || n.changes() != "" {
		t.Fatalf("codes %q", codes)
	}
}

// Reasons reach the page the owner reads, and logs; no login may.
func TestMaskHidesCredentials(t *testing.T) {
	_, d := compose(t, map[string]string{inA: realityTarget("443", alice), inB: mixedTarget("1080", "checker", "p@ss word"),
		keyRouting: `{"default_outbound":"direct","outbounds":[{"tag":"ak-o-a","config":{"protocol":"socks","settings":{"address":"203.0.113.9","port":1,"user":"exit-user","pass":"exit-pass"}}}],"rules":[]}`})
	text := `invalid "privateKey": ` + testKey + `, user 00000000-0000-4000-8000-0000000000a1 checker/p@ss word exit-user:exit-pass ` + psk + ` old AAECAwQFBgcICQoLDA0ODw== on 203.0.113.9 port 443`
	if got := mask(text, d); got != `invalid "privateKey": ***, user *** ***/*** ***:*** *** old *** on 203.0.113.9 port 443` {
		t.Fatal(got)
	}
	if got := shorten(strings.Repeat("前", 600)+"末", 500); len([]rune(got)) != 500 || !strings.HasSuffix(got, "末") {
		t.Fatal(got)
	}
}

// While another program still holds the ports, Xray is ready beforehand,
// touches nothing of it, and takes over within seconds of the last port coming free.
func TestStartWaitsForTheLastPort(t *testing.T) {
	n := newNode(t)
	n.taken[listenPort{"tcp", 443}], n.taken[listenPort{"udp", 8443}] = "xray-linux-amd64", "xray-linux-amd64"
	if codes := n.apply(twoInbounds); codes != idA+" xray_port_taken\n"+idB+" xray_port_taken\nforwards xray_apply_failed\nrouting xray_apply_failed" {
		t.Fatalf("codes %q", codes)
	}
	if n.runs != 0 || n.tests != 1 || !strings.Contains(n.m.reason, "TCP 443（xray-linux-amd64）、UDP 8443（xray-linux-amd64）") {
		t.Fatalf("%d starts, %d tests, reason %q", n.runs, n.tests, n.m.reason)
	}
	delete(n.taken, listenPort{"tcp", 443})
	if n.m.portsFree() {
		t.Fatal("one port is still taken")
	}
	delete(n.taken, listenPort{"udp", 8443})
	if !n.m.portsFree() {
		t.Fatal("all ports are free")
	}
	n.expect(twoInbounds)
	if n.runs != 1 || n.m.portsFree() {
		t.Fatalf("%d starts", n.runs)
	}
	// Later a taken port is no reason to wait: what runs goes on.
	n.taken[listenPort{"tcp", 9000}] = "nginx"
	n.apply(with(twoInbounds, inB, ssTarget("9000", "tcp", carolS)))
	if n.m.waiting != nil {
		t.Fatal("waiting while Xray runs")
	}
}

// lost is a node that cannot tell whether its Xray runs.
type lost struct{ *node }

func (lost) process(context.Context) (*process, error) { return nil, errors.New("permission denied") }

// Not knowing whether Xray runs is no reason to start it: it may be serving
// everyone.
func TestUnreadableProcessIsLeftAlone(t *testing.T) {
	n := newNode(t)
	n.expect(twoInbounds)
	n.changes()
	n.m.host = lost{n}
	if codes := n.apply(with(twoInbounds, inA, realityTarget("443", bob))); !strings.Contains(codes, "routing xray_apply_failed") || n.changes() != "" {
		t.Fatalf("codes %q", codes)
	}
	if s := n.report(); s.State != stateFailed || *s.Reason != "读不到 Xray 服务的状态" {
		t.Fatalf("status %+v", s)
	}
}
