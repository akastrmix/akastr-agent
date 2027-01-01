package xray

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/akastrmix/akastr-agent/internal/state"
	"github.com/akastrmix/akastr-agent/internal/xray/ledger"
)

// cloud counts as docs/PROTOCOL.md has it: a counter it knows adds what it
// grew by, a new one adds all it says.
type cloud struct {
	known map[string]accountTraffic
	total map[string]usage
}

func newCloud() *cloud { return &cloud{known: map[string]accountTraffic{}, total: map[string]usage{}} }

func (c *cloud) take(list []accountTraffic) {
	for _, t := range list {
		before, sum := c.known[t.Email], c.total[t.Email]
		if before.CounterID != t.CounterID {
			before = accountTraffic{CounterID: t.CounterID}
		}
		if t.Up > before.Up {
			sum.up += t.Up - before.Up
			before.Up = t.Up
		}
		if t.Down > before.Down {
			sum.down += t.Down - before.Down
			before.Down = t.Down
		}
		before.Email = t.Email
		c.known[t.Email], c.total[t.Email] = before, sum
	}
}

// report is one minute's status, as Cloud reads it.
func report(t *testing.T, m *Module) status {
	t.Helper()
	s := NewStatus(m, func() ledger.Connections { return ledger.Connections{} })
	raw, err := s.sample(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out status
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (n *node) report() status {
	n.t.Helper()
	return report(n.t, n.m)
}

func (n *node) crash() {
	config, _ := os.ReadFile(n.paths.ConfigFile())
	_ = n.stop(context.Background())
	if len(config) > 0 {
		_ = n.start(context.Background())
	}
}

func (n *node) countsFile() string { return filepath.Join(n.dir, "traffic.json") }

// Every way a node's Agent or Xray can stop and come back, with the total
// Cloud has at the end. A gigabyte counted twice bills a customer for it.
func TestEveryByteCountsOnce(t *testing.T) {
	only := map[string]string{inA: realityTarget("443", alice)}
	without := map[string]string{inA: realityTarget("443", bob)}
	for name, c := range map[string]struct {
		run  func(n *node, c *cloud)
		want usage
	}{
		"nothing happens": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			c.take(n.report().Traffic)
			n.use("ak-a1", 2, 20)
			c.take(n.report().Traffic)
			c.take(n.report().Traffic)
		}, usage{3, 30}},
		"the Agent restarts": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			c.take(n.report().Traffic)
			n.use("ak-a1", 2, 20)
			n.agent()
			n.use("ak-a1", 4, 40)
			c.take(n.report().Traffic)
			n.expect(only)
			c.take(n.report().Traffic)
		}, usage{7, 70}},
		"Xray restarts by itself, losing what was not counted yet": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			c.take(n.report().Traffic)
			n.use("ak-a1", 100, 1000)
			n.crash()
			n.use("ak-a1", 2, 20)
			c.take(n.report().Traffic)
		}, usage{3, 30}},
		"Xray restarts and carries more than before": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			c.take(n.report().Traffic)
			n.crash()
			n.use("ak-a1", 5, 50)
			c.take(n.report().Traffic)
		}, usage{6, 60}},
		"the Agent, then Xray": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			c.take(n.report().Traffic)
			n.agent()
			n.crash()
			n.use("ak-a1", 2, 20)
			c.take(n.report().Traffic)
		}, usage{3, 30}},
		"Xray, then the Agent": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			c.take(n.report().Traffic)
			n.crash()
			n.use("ak-a1", 2, 20)
			n.agent()
			n.expect(only)
			c.take(n.report().Traffic)
		}, usage{3, 30}},
		"the module restarts Xray": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			c.take(n.report().Traffic)
			n.use("ak-a1", 2, 20)
			n.m.due = true
			n.expect(only)
			n.use("ak-a1", 4, 40)
			c.take(n.report().Traffic)
		}, usage{7, 70}},
		"the machine shuts down": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = n.m.Run(ctx)
			n.crash()
			n.agent()
			c.take(n.report().Traffic)
		}, usage{1, 10}},
		"disabled and enabled again": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			n.expect(map[string]string{inA: realityTarget("443", strings.Replace(alice, "true", "false", 1))})
			c.take(n.report().Traffic)
			n.expect(only)
			n.use("ak-a1", 2, 20)
			c.take(n.report().Traffic)
		}, usage{3, 30}},
		"moved to another inbound": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			n.expect(map[string]string{inB: realityTarget("444", alice)})
			n.use("ak-a1", 2, 20)
			c.take(n.report().Traffic)
		}, usage{3, 30}},
		"removed and added again": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			c.take(n.report().Traffic)
			n.expect(without)
			if slices.ContainsFunc(n.report().Traffic, func(t accountTraffic) bool { return t.Email == "ak-a1" }) {
				n.t.Error("a removed account is still reported")
			}
			n.expect(only)
			n.use("ak-a1", 2, 20)
			c.take(n.report().Traffic)
		}, usage{3, 30}},
		"removed and added again across an Agent restart": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			c.take(n.report().Traffic)
			n.expect(without)
			n.agent()
			n.expect(only)
			n.use("ak-a1", 2, 20)
			c.take(n.report().Traffic)
		}, usage{3, 30}},
		"the file is lost while Xray runs on": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			c.take(n.report().Traffic)
			if err := os.Remove(n.countsFile()); err != nil {
				n.t.Fatal(err)
			}
			n.agent()
			c.take(n.report().Traffic)
			n.expect(only)
			n.use("ak-a1", 2, 20)
			c.take(n.report().Traffic)
		}, usage{3, 30}},
		"the file is damaged while Xray runs on": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			c.take(n.report().Traffic)
			if err := os.WriteFile(n.countsFile(), []byte(`{"schema":1,"process":"x","accounts":{"ak-a1":{"counter_id":"","up":5`), 0o600); err != nil {
				n.t.Fatal(err)
			}
			n.agent()
			n.expect(only)
			n.use("ak-a1", 2, 20)
			c.take(n.report().Traffic)
		}, usage{3, 30}},
		"a report arrives twice and late": {func(n *node, c *cloud) {
			n.use("ak-a1", 1, 10)
			first := n.report().Traffic
			n.use("ak-a1", 2, 20)
			second := n.report().Traffic
			c.take(first)
			c.take(second)
			c.take(first)
			c.take(second)
		}, usage{3, 30}},
	} {
		t.Run(name, func(t *testing.T) {
			n, seen := newNode(t), newCloud()
			n.expect(only)
			seen.take(n.report().Traffic)
			c.run(n, seen)
			if got := seen.total["ak-a1"]; got != c.want {
				t.Fatalf("Cloud has %+v, want %+v", got, c.want)
			}
		})
	}
}

// breakDisk makes saving the counts fail until the returned function is called.
func (n *node) breakDisk() (repair func()) {
	n.t.Helper()
	file := filepath.Join(n.t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		n.t.Fatal(err)
	}
	broken := n.m
	working := broken.traffic.file
	broken.traffic.file = state.NewJSONFile(filepath.Join(file, "traffic.json"))
	return func() { broken.traffic.file = working }
}

// What is not on disk is not reported: an Agent that restarted would report
// it a second time under the count it still finds there. Nor is anyone new
// let in uncounted.
func TestNothingUnsavedIsReported(t *testing.T) {
	n, seen := newNode(t), newCloud()
	n.expect(twoInbounds)
	n.use("ak-a1", 1, 10)
	seen.take(n.report().Traffic)

	fixed := n.breakDisk()
	n.use("ak-a1", 2, 20)
	report := n.report()
	seen.take(report.Traffic)
	if got := seen.total["ak-a1"]; got != (usage{1, 10}) || report.State != stateRunning || report.Reason == nil {
		t.Fatalf("Cloud has %+v from an unsaved count, status %+v", got, report)
	}
	n.changes()
	if codes := n.apply(with(twoInbounds, inA, realityTarget("443", alice+","+bob))); !strings.Contains(codes, idA+" xray_apply_failed") || n.changes() != "" {
		t.Fatalf("codes %q, let in %q", codes, n.customers())
	}
	n.m.due = true
	if codes := n.apply(twoInbounds); !strings.Contains(codes, "xray_apply_failed") || n.runs != 1 {
		t.Fatalf("restarted while its last count could not be saved: %q", codes)
	}
	n.m.due = false

	// An Agent restarted meanwhile finds the older count, and adds the same.
	n.agent()
	fixed()
	n.use("ak-a1", 4, 40)
	seen.take(n.report().Traffic)
	if got := seen.total["ak-a1"]; got != (usage{7, 70}) {
		t.Fatalf("Cloud has %+v", got)
	}

	// With the Agent alive, what it could not save goes out with the next save.
	fixed = n.breakDisk()
	n.use("ak-a1", 8, 80)
	seen.take(n.report().Traffic)
	fixed()
	n.crash()
	seen.take(n.report().Traffic)
	if got := seen.total["ak-a1"]; got != (usage{15, 150}) {
		t.Fatalf("Cloud has %+v", got)
	}
}

// A counter that could not be saved is not taken for one that was: until it
// is, its account stays out, or an Agent that restarts would start another and
// miss what the customer used in between.
func TestNobodyIsLetInBeforeTheirCounterIsSaved(t *testing.T) {
	n, seen := newNode(t), newCloud()
	n.expect(twoInbounds)
	both := with(twoInbounds, inA, realityTarget("443", alice+","+bob))
	before := n.customers()
	fixed := n.breakDisk()
	for range 3 {
		if codes := n.apply(both); !strings.Contains(codes, idA+" xray_apply_failed") || n.customers() != before {
			t.Fatalf("codes %q, let in %q", codes, n.customers())
		}
	}
	fixed()
	n.expect(both)
	if !n.use("ak-b2", 3, 30) {
		t.Fatalf("not let in: %q", n.customers())
	}
	n.agent()
	n.expect(both)
	seen.take(n.report().Traffic)
	if got := seen.total["ak-b2"]; got != (usage{3, 30}) {
		t.Fatalf("Cloud has %+v", got)
	}

	// Cut off anyway, Xray starts before the disk works again, and what is
	// used from then on counts as soon as it does.
	all := with(both, inA, realityTarget("443", alice+","+bob+","+account("ak-d4", testUUID, "", true)))
	n.crash()
	_ = n.stop(t.Context())
	fixed = n.breakDisk()
	n.apply(all)
	n.use("ak-d4", 4, 40)
	n.apply(all)
	fixed()
	n.expect(all)
	n.agent()
	n.use("ak-d4", 5, 50)
	seen.take(n.report().Traffic)
	if got := seen.total["ak-d4"]; got != (usage{9, 90}) {
		t.Fatalf("Cloud has %+v", got)
	}
}

// Whatever happens in whatever order, Cloud never has more than the customers
// used, and what it lacks was lost only where the plan says so: with an Xray
// that crashed, a file that was lost or an account that was removed.
func TestCountsUnderRandomFailures(t *testing.T) {
	accounts := map[string]string{"ak-a1": alice, "ak-b2": bob, "ak-d4": account("ak-d4", testUUID, "", true)}
	for seed := range uint64(150) {
		random := rand.New(rand.NewPCG(seed, 1))
		n, seen := newNode(t), newCloud()
		used, allowed := map[string]usage{}, map[string]usage{}
		present, off := map[string]bool{"ak-a1": true, "ak-b2": true}, map[string]bool{}
		port := "443"
		var late [][]accountTraffic
		var steps []string
		repair := func() {}
		healthy := true
		outstanding := func(email string) usage {
			return usage{used[email].up - seen.total[email].up, used[email].down - seen.total[email].down}
		}
		mayLose := func(emails ...string) {
			for _, email := range emails {
				allowed[email] = outstanding(email)
			}
		}
		apply := func() {
			var users []string
			for _, email := range slices.Sorted(maps.Keys(present)) {
				user := accounts[email]
				if off[email] {
					user = strings.Replace(user, `"enabled":true`, `"enabled":false`, 1)
				}
				users = append(users, user)
			}
			n.apply(map[string]string{inA: realityTarget(port, strings.Join(users, ","))})
		}
		apply()
		all := slices.Sorted(maps.Keys(accounts))
		for range 60 {
			email := all[random.IntN(len(all))]
			step := random.IntN(16)
			steps = append(steps, fmt.Sprint(step, email[3:]))
			switch step {
			case 0, 1, 2, 3, 4:
				up, down := random.Int64N(1000), random.Int64N(100000)
				if n.use(email, up, down) {
					used[email] = usage{used[email].up + up, used[email].down + down}
				}
			case 5, 6, 7:
				report := n.report().Traffic
				late = append(late, report)
				seen.take(report)
			case 8:
				// Reports of one node arrive in order, so none comes after
				// one with a newer counter.
				if len(late) > 0 {
					seen.take(slices.DeleteFunc(slices.Clone(late[random.IntN(len(late))]), func(t accountTraffic) bool {
						return t.CounterID != seen.known[t.Email].CounterID
					}))
				}
			case 9:
				// Its counts unsaved, an Agent that stops takes nothing along
				// that the file and the running Xray do not still have.
				n.agent()
				repair, healthy = func() {}, true
				apply()
			case 10:
				mayLose(all...)
				n.crash()
			case 11:
				n.m.due = true
				apply()
			case 12:
				if present[email] {
					apply() // whatever was not in place yet
					delete(present, email)
					mayLose(email)
				} else {
					present[email] = true
				}
				apply()
			case 13:
				off[email] = !off[email]
				apply()
			case 14:
				if healthy {
					repair, healthy = n.breakDisk(), false
				} else {
					repair()
					healthy = true
				}
			case 15:
				mayLose(all...)
				_ = os.Remove(n.countsFile())
				n.agent()
				repair, healthy = func() {}, true
				apply()
			}
			for _, email := range all {
				if o := outstanding(email); o.up < 0 || o.down < 0 {
					t.Fatalf("seed %d after %v: Cloud has %+v of %s, which used %+v", seed, steps, seen.total[email], email, used[email])
				}
			}
		}
		if !healthy {
			repair()
		}
		apply()
		seen.take(n.report().Traffic)
		for _, email := range all {
			if o, a := outstanding(email), allowed[email]; present[email] && (o.up > a.up || o.down > a.down) {
				t.Fatalf("seed %d after %v: %s used %+v, Cloud has %+v, at most %+v may be missing", seed, steps, email, used[email], seen.total[email], a)
			}
		}
	}
}

// What the owner sees of a node: running, waiting for ports, or why
// neither.
func TestStatusSaysHowXrayIs(t *testing.T) {
	n := newNode(t)
	say := func(s status) string {
		reason := "-"
		if s.Reason != nil {
			reason = *s.Reason
		}
		return fmt.Sprint(s.State, " ", reason, " ", s.StartedAt != nil, " ", s.Version != nil && *s.Version == "26.12.22")
	}
	n.words = "Failed to start: main: port in use by " + testKey
	if got := say(n.report()); got != "failed Xray 没有在运行（port in use by ***） false false" {
		t.Error(got)
	}
	n.words = ""
	n.taken[listenPort{"tcp", 443}] = "xray-linux-amd64"
	n.apply(twoInbounds)
	if got := say(n.report()); got != "waiting 端口被别的程序占用：TCP 443（xray-linux-amd64） false false" {
		t.Error(got)
	}
	delete(n.taken, listenPort{"tcp", 443})
	n.expect(twoInbounds)
	if got := say(n.report()); got != "running - true true" {
		t.Error(got)
	}
	n.taken[listenPort{"tcp", 9000}] = "nginx"
	n.apply(with(twoInbounds, inB, ssTarget("9000", "tcp", carolS)))
	if got := say(n.report()); got != "running 端口被别的程序占用：TCP 9000（nginx） true true" {
		t.Error(got)
	}
	n.expect(twoInbounds)
	n.deaf = true
	if got := say(n.report()); got != "failed Xray 的控制接口没有应答 true true" {
		t.Error(got)
	}
}

// A pass that changed what the status says has it reported at once: on the
// night of the switch the owner waits for each step to show. The rechecks that
// find nothing to do stay silent.
func TestChangesAreReportedAtOnce(t *testing.T) {
	n := newNode(t)
	asked := 0
	n.m.changed = func() { asked++ }
	n.taken[listenPort{"tcp", 443}] = "xray-linux-amd64"
	restarted := strings.Replace(firstRelease, `"restart_seq":0`, `"restart_seq":1`, 1)
	for _, step := range []struct {
		name  string
		given map[string]string
		asked int
	}{
		{"waiting for a port", twoInbounds, 1},
		{"still waiting", twoInbounds, 1},
		{"running", with(twoInbounds, keyRelease, firstRelease), 2},
		{"nothing to do", with(twoInbounds, keyRelease, firstRelease), 2},
		{"a new account", with(twoInbounds, keyRelease, firstRelease, inA, realityTarget("443", alice+","+bob)), 2},
		{"restarted", with(twoInbounds, keyRelease, restarted), 3},
	} {
		n.apply(step.given)
		if asked != step.asked {
			t.Errorf("%s: %d reports asked for, not %d", step.name, asked, step.asked)
		}
		if step.name == "still waiting" {
			delete(n.taken, listenPort{"tcp", 443})
		}
	}
}
