package xray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/akastrmix/akastr-agent/internal/layout"
)

// node is a machine with an Xray service that behaves as the real one was
// seen to, and can be made to fail in each way the module must notice.
type node struct {
	t     *testing.T
	paths layout.Xray
	m     *Module

	notInstalled bool
	running      *process
	runs         int
	// have is what the running Xray serves, and carried what it counted.
	have    live
	carried map[string]usage
	// dir is the module's state directory.
	dir string
	// log is every change made to it and every start, in order.
	log []string
	// taken are ports other programs listen on.
	taken map[listenPort]string

	// refuse makes `run -test` fail with these words.
	refuse func(dir string, d document) string
	tests  int
	// ignored commands say they worked and do nothing.
	ignored map[string]bool
	// deaf stops the control socket from answering.
	deaf bool
	// broken versions exit at once when started.
	broken map[string]bool
	words  string
	// probes are the observatory's results.
	probes map[string]observation
	// source is where releases are downloaded from.
	source string
}

func newNode(t *testing.T) *node {
	t.Helper()
	root := t.TempDir()
	n := &node{t: t, dir: filepath.Join(root, "state"), paths: layout.Xray{Dir: filepath.Join(root, "xray"), RunDir: filepath.Join(root, "run"), UnitFile: filepath.Join(root, "unit")},
		taken: map[listenPort]string{}, ignored: map[string]bool{}, broken: map[string]bool{}}
	for _, dir := range []string{n.paths.ConfigDir(), filepath.Join(n.paths.ProgramDir(), "a"), n.paths.LogDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(n.paths.ProgramDir(), "a", releaseFile), []byte(firstRelease), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(n.paths.ProgramDir(), currentDir)); err != nil {
		t.Fatal(err)
	}
	n.agent()
	return n
}

// agent replaces the Agent's process: nothing it held in memory remains.
func (n *node) agent() {
	n.m = New(n.paths, n.dir)
	n.m.host, n.m.control, n.m.verifyWait = n, n, 10*time.Millisecond
	n.m.share = func(string) error { return nil }
	n.useMirror()
}

// apply runs one pass and returns the codes as "key code" lines.
func (n *node) apply(given map[string]string) string {
	n.t.Helper()
	raw := raws(given)
	for key, target := range raw {
		if string(target) == "invalid" {
			raw[key] = nil
		} else if err := n.m.Validate(key, target); err != nil {
			n.t.Fatalf("%s: %v", key, err)
		}
	}
	codes, err := n.m.Apply(context.Background(), raw)
	var lines []string
	for key, code := range codes {
		lines = append(lines, strings.TrimPrefix(key, inboundPrefix)+" "+code)
	}
	if err != nil {
		lines = append(lines, "retired "+err.Error())
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// expect runs a pass that must end well.
func (n *node) expect(given map[string]string) {
	n.t.Helper()
	if codes := n.apply(given); codes != "" {
		n.t.Fatalf("codes %q, reason %q", codes, n.m.reason)
	}
}

// changes returns and forgets the log.
func (n *node) changes() string {
	out := strings.Join(n.log, "; ")
	n.log = nil
	return out
}

func (n *node) customers() string {
	var out []string
	for tag, clients := range n.have.inbounds {
		for _, c := range clients {
			out = append(out, strings.SplitN(tag, ":", 3)[1]+"/"+c.Email)
		}
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func (n *node) installed() bool { return !n.notInstalled }

func (n *node) process(context.Context) (*process, error) { return n.running, nil }

func (n *node) stop(context.Context) error {
	if n.running != nil {
		n.log = append(n.log, "stop")
	}
	n.running, n.have = nil, live{}
	return nil
}

func (n *node) start(context.Context) error {
	n.log = append(n.log, "start")
	n.runs++
	raw, err := os.ReadFile(n.paths.ConfigFile())
	if err != nil {
		return err
	}
	d, err := decodeDocument(raw)
	if err != nil {
		return err
	}
	dir := n.m.programs.current()
	if r, _ := releaseIn(dir); n.broken[r.XrayVersion] {
		return nil
	}
	n.carried = map[string]usage{}
	n.running = &process{id: fmt.Sprint("run-", n.runs), pid: n.runs, startedAt: time.Unix(int64(n.runs), 0), program: dir}
	n.have = live{inbounds: map[string][]client{}}
	for _, i := range d.Inbounds {
		n.have.inbounds[i.Tag] = slices.Clone(i.Settings.Clients)
	}
	for _, o := range d.Outbounds {
		n.have.outbounds = append(n.have.outbounds, tagOf(o))
	}
	n.setRules(d.Routing)
	return nil
}

func (n *node) setRules(routing routingObject) {
	n.have.rules = nil
	for _, r := range routing.Rules {
		n.have.rules = append(n.have.rules, r.RuleTag)
	}
}

func (n *node) ports(pid int, wanted []listenPort) (map[listenPort]bool, map[listenPort]string, error) {
	held, taken := map[listenPort]bool{}, map[listenPort]string{}
	for _, port := range wanted {
		if name, found := n.taken[port]; found {
			taken[port] = name
		} else if pid != 0 {
			held[port] = true
		}
	}
	return held, taken, nil
}

func (n *node) output(context.Context, int) (string, error) { return n.words, nil }

func (n *node) test(_ context.Context, dir string, d document) error {
	n.tests++
	if d.Log.Access != "" {
		n.t.Error("the test would open the access log")
	}
	if n.refuse != nil {
		if words := n.refuse(dir, d); words != "" {
			return invalid{words}
		}
	}
	return nil
}

func (n *node) state(_ context.Context, accountsOf []string) (live, error) {
	if n.deaf || n.running == nil {
		return live{}, errors.New("no answer")
	}
	have := live{inbounds: map[string][]client{}, outbounds: slices.Clone(n.have.outbounds), rules: slices.Clone(n.have.rules)}
	for tag, clients := range n.have.inbounds {
		have.inbounds[tag] = nil
		if slices.Contains(accountsOf, tag) {
			have.inbounds[tag] = slices.Clone(clients)
		}
	}
	return have, nil
}

func (n *node) traffic(context.Context) (map[string]usage, error) {
	if n.deaf || n.running == nil {
		return nil, errors.New("no answer")
	}
	return maps.Clone(n.carried), nil
}

// use has a customer send and receive, if Xray lets them in.
func (n *node) use(email string, up, down int64) bool {
	for _, clients := range n.have.inbounds {
		if slices.ContainsFunc(clients, func(c client) bool { return c.Email == email }) {
			u := n.carried[email]
			n.carried[email] = usage{u.up + up, u.down + down}
			return true
		}
	}
	return false
}

func (n *node) observations(context.Context) (map[string]observation, error) { return n.probes, nil }

func (n *node) reopenLog(context.Context) error { return nil }

func (n *node) did(command, what string) bool {
	n.log = append(n.log, command+" "+what)
	return !n.ignored[command]
}

func (n *node) addInbounds(_ context.Context, inbounds []inbound) error {
	for _, i := range inbounds {
		if n.did("adi", fmt.Sprint(i.Port)) {
			n.have.inbounds[i.Tag] = slices.Clone(i.Settings.Clients)
		}
	}
	return nil
}

func (n *node) removeInbounds(_ context.Context, tags []string) error {
	for _, tag := range tags {
		if n.did("rmi", strings.SplitN(tag, ":", 3)[1]) {
			delete(n.have.inbounds, tag)
		}
	}
	return nil
}

func (n *node) addClients(_ context.Context, inbounds []inbound) error {
	for _, i := range inbounds {
		for _, c := range i.Settings.Clients {
			if n.did("adu", c.Email) {
				n.have.inbounds[i.Tag] = append(n.have.inbounds[i.Tag], c)
			}
		}
	}
	return nil
}

func (n *node) removeClients(_ context.Context, tag string, emails []string) error {
	for _, email := range emails {
		if n.did("rmu", email) {
			n.have.inbounds[tag] = slices.DeleteFunc(n.have.inbounds[tag], func(c client) bool { return c.Email == email })
		}
	}
	return nil
}

func (n *node) addOutbounds(_ context.Context, outbounds []xrayObject) error {
	for _, o := range outbounds {
		if n.did("ado", tagOf(o)) {
			n.have.outbounds = append(n.have.outbounds, tagOf(o))
		}
	}
	return nil
}

func (n *node) removeOutbounds(_ context.Context, tags []string) error {
	for _, tag := range tags {
		if n.did("rmo", tag) {
			n.have.outbounds = slices.DeleteFunc(n.have.outbounds, func(o string) bool { return o == tag })
		}
	}
	return nil
}

func (n *node) replaceRules(_ context.Context, routing routingObject) error {
	if n.did("adrules", fmt.Sprint(len(routing.Rules))) {
		n.setRules(routing)
	}
	return nil
}

func routingWith(outbound, rules string) string {
	return `{"default_outbound":"direct","outbounds":[{"tag":"` + outbound + `","config":{"protocol":"freedom"}}],"rules":[` + rules + `]}`
}

func with(given map[string]string, changes ...string) map[string]string {
	out := map[string]string{}
	for key, value := range given {
		out[key] = value
	}
	for i := 0; i < len(changes); i += 2 {
		if changes[i+1] == "" {
			delete(out, changes[i])
		} else {
			out[changes[i]] = changes[i+1]
		}
	}
	return out
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// faulty is the node with a start of its own.
type faulty struct {
	*node
	begin func() error
}

func (f faulty) start(context.Context) error { return f.begin() }
