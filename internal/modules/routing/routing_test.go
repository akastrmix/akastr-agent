package routing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akastrmix/akastr-agent/internal/panel"
)

// fakeNode is a 3x-ui 2.9.4 panel with the Xray 26.7.28 it runs, where the
// module depends on them: the template is read inside a JSON string and saved
// as a form, a missing outbound test URL is reset, and a restart starts Xray
// from the template. Rules are appended one by one and the table is cut back
// when one fails or repeats a tag; removal goes tag by tag, a missing tag is no
// error, and the first error ends the call.
type fakeNode struct {
	mu       sync.Mutex
	template string
	testURL  string
	inbounds []panel.Inbound
	events   []string
	// The running Xray.
	pid    int
	config map[string]json.RawMessage
	live   []string // outbound tags
	table  []json.RawMessage
	// steps holds the rule table, by labels, after each change Xray made to it.
	steps     [][]string
	refuse    bool // xray -test fails
	noRestart bool // the panel refuses to restart Xray
	late      bool // Xray is missing after a restart through the panel
	missing   bool // no Xray to be found
	// distort is what Xray starts with instead of the template.
	distort     func(template string) string
	breakAppend bool // the next append fails at its last rule
	breakRemove int  // the next removal fails after this many tags
}

func newFakeNode(t *testing.T, template string) (*fakeNode, *Module) {
	t.Helper()
	n := &fakeNode{template: template, testURL: "https://probe.test/204",
		inbounds: []panel.Inbound{{ID: 7, Tag: "inbound-7"}, {ID: 9, Tag: "inbound-9"}}}
	n.start()
	server := httptest.NewServer(n)
	t.Cleanup(server.Close)
	m := New(panel.New(server.URL+"/base/", "synthetic", "synthetic"))
	m.xray, m.wait = n, time.Second
	return n, m
}

func (n *fakeNode) event(name string) { n.events = append(n.events, name) }

// start runs Xray from the template, as the panel does.
func (n *fakeNode) start() {
	n.pid++
	template := n.template
	if n.distort != nil {
		template = n.distort(template)
	}
	var config map[string]json.RawMessage
	_ = json.Unmarshal([]byte(template), &config)
	config["inbounds"] = json.RawMessage(`[{"tag":"api","listen":"127.0.0.1","port":62789,"protocol":"tunnel"}]`)
	n.config = config
	var outbounds []struct {
		Tag string `json:"tag"`
	}
	_ = json.Unmarshal(config["outbounds"], &outbounds)
	n.live = nil
	for _, o := range outbounds {
		n.live = append(n.live, o.Tag)
	}
	var routing struct {
		Rules []json.RawMessage `json:"rules"`
	}
	_ = json.Unmarshal(config["routing"], &routing)
	n.table = routing.Rules
}

func (n *fakeNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	reply := func(obj any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": obj}) }
	if strings.HasSuffix(r.URL.Path, "/login") {
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "synthetic", Path: "/"})
		reply(nil)
		return
	}
	if _, err := r.Cookie("session"); err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch strings.TrimPrefix(r.URL.Path, "/base") {
	case "/panel/api/inbounds/list":
		reply(n.inbounds)
	case "/panel/xray/":
		text, _ := json.Marshal(map[string]any{"xraySetting": json.RawMessage(n.template),
			"inboundTags": []string{}, "outboundTestUrl": n.testURL})
		reply(string(text))
	case "/panel/xray/update":
		if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n.template, n.testURL = r.PostForm.Get("xraySetting"), r.PostForm.Get("outboundTestUrl")
		if n.testURL == "" {
			n.testURL = "https://www.google.com/generate_204"
		}
		n.event("save")
		reply(nil)
	case "/panel/api/server/restartXrayService":
		n.event("restart")
		if n.noRestart {
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false})
			return
		}
		n.start()
		n.missing = n.late
		reply(nil)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (n *fakeNode) locate() (xrayRun, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.missing {
		return xrayRun{}, errors.New("no Xray")
	}
	return xrayRun{pid: strconv.Itoa(n.pid), api: "127.0.0.1:62789", config: n.config}, nil
}

func (n *fakeNode) test(_ context.Context, _ xrayRun, config []byte) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.event("test")
	if n.refuse || !json.Valid(config) {
		return errInvalid
	}
	return nil
}

func (n *fakeNode) outbounds(context.Context, xrayRun) ([]string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.live), nil
}

func (n *fakeNode) addOutbounds(_ context.Context, _ xrayRun, outbounds []json.RawMessage) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, raw := range outbounds {
		var o struct {
			Tag string `json:"tag"`
		}
		_ = json.Unmarshal(raw, &o)
		n.event("add " + o.Tag)
		n.live = append(n.live, o.Tag)
	}
	return nil
}

func (n *fakeNode) removeOutbounds(_ context.Context, _ xrayRun, tags []string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, tag := range tags {
		n.event("remove " + tag)
		n.live = slices.DeleteFunc(n.live, func(t string) bool { return t == tag })
	}
	return nil
}

func (n *fakeNode) appendRules(_ context.Context, _ xrayRun, rules []json.RawMessage) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.event("append " + strconv.Itoa(len(rules)))
	before := len(n.table)
	for i, raw := range rules {
		tag, _ := labelOf(raw)
		if n.breakAppend && i == len(rules)-1 || slices.Contains(labels(n.table), tag) {
			n.breakAppend = false
			n.table = n.table[:before]
			n.step()
			return errInvalid
		}
		n.table = append(n.table, raw)
		n.step()
	}
	return nil
}

func (n *fakeNode) removeRules(_ context.Context, _ xrayRun, tags []string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.event("rmrules " + strings.Join(tags, " "))
	for i, tag := range tags {
		if n.breakRemove > 0 && i == n.breakRemove {
			n.breakRemove = 0
			return errInvalid
		}
		n.table = slices.DeleteFunc(slices.Clone(n.table), func(raw json.RawMessage) bool {
			label, _ := labelOf(raw)
			return label == tag
		})
		n.step()
	}
	return nil
}

func (n *fakeNode) rules(context.Context, xrayRun) ([]liveRule, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []liveRule
	for _, raw := range n.table {
		var r struct {
			RuleTag     string `json:"ruleTag"`
			OutboundTag string `json:"outboundTag"`
		}
		_ = json.Unmarshal(raw, &r)
		out = append(out, liveRule{tag: r.RuleTag, outbound: r.OutboundTag})
	}
	return out, nil
}

func (n *fakeNode) step() { n.steps = append(n.steps, labels(n.table)) }

// labelOf names a rule by its tag, or by its outbound when it has none, as
// the panel's api rule.
func labelOf(raw json.RawMessage) (string, string) {
	var r struct {
		RuleTag     string `json:"ruleTag"`
		OutboundTag string `json:"outboundTag"`
	}
	_ = json.Unmarshal(raw, &r)
	if r.RuleTag == "" {
		return r.OutboundTag, r.OutboundTag
	}
	return r.RuleTag, r.OutboundTag
}

func labels(table []json.RawMessage) []string {
	out := []string{}
	for _, raw := range table {
		label, _ := labelOf(raw)
		out = append(out, label)
	}
	return out
}

// ruleLabels lists the running rules, the api's first.
func (n *fakeNode) ruleLabels() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return labels(n.table)
}

// ruleTargets lists the running rules as outbound tags, the api's first.
func (n *fakeNode) ruleTargets() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []string
	for _, raw := range n.table {
		_, outbound := labelOf(raw)
		out = append(out, outbound)
	}
	return out
}

// editRules changes the template's rules the way an operator might in the
// panel, and restarts Xray from it.
func (n *fakeNode) editRules(t *testing.T, edit func([]json.RawMessage) []json.RawMessage) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	var config map[string]json.RawMessage
	_ = json.Unmarshal([]byte(n.template), &config)
	var routing map[string]json.RawMessage
	_ = json.Unmarshal(config["routing"], &routing)
	var rules []json.RawMessage
	_ = json.Unmarshal(routing["rules"], &rules)
	routing["rules"], _ = json.Marshal(edit(rules))
	config["routing"], _ = json.Marshal(routing)
	raw, _ := json.Marshal(config)
	n.template = string(raw)
	n.start()
}

func (n *fakeNode) savedTemplate(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	var config map[string]json.RawMessage
	if err := json.Unmarshal([]byte(n.template), &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func (n *fakeNode) takeEvents() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	events := n.events
	n.events = nil
	return events
}

func (n *fakeNode) takeSteps() [][]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	steps := n.steps
	n.steps = nil
	return steps
}

// noGap checks every table the running Xray went through: the api rule
// first, then all the old rules and the first of the new ones, or the first
// of the old ones and all the new ones. Either way a connection gets what the
// old table or the new one gives it, never the default of an empty table.
func noGap(t *testing.T, steps [][]string, old, next []string) {
	t.Helper()
	for _, step := range steps {
		ok := len(step) > 0 && step[0] == "api"
		if ok {
			rest := step[1:]
			ok = false
			for i := 0; i <= len(next) && !ok; i++ {
				ok = slices.Equal(rest, slices.Concat(old, next[:i]))
			}
			for i := 0; i <= len(old) && !ok; i++ {
				ok = slices.Equal(rest, slices.Concat(old[:i], next))
			}
		}
		if !ok {
			t.Fatalf("the rule table went through %v between %v and %v", step, old, next)
		}
	}
}

// A template as the operator left it before the takeover.
const panelTemplate = `{
 "log": {"access": "./access.log", "loglevel": "warning"},
 "dns": {"servers": ["1.1.1.1"]},
 "api": {"tag": "api", "services": ["HandlerService", "LoggerService", "StatsService"]},
 "inbounds": [{"tag": "api", "listen": "127.0.0.1", "port": 62789, "protocol": "tunnel"}],
 "outbounds": [{"tag": "direct", "protocol": "freedom", "settings": {"domainStrategy": "UseIPv4"}},
  {"tag": "manual-us", "protocol": "shadowsocks"}, {"tag": "blocked", "protocol": "blackhole"}],
 "routing": {"domainStrategy": "IPIfNonMatch", "balancers": [{"tag": "b", "selector": ["manual"]}],
  "rules": [{"type": "field", "inboundTag": ["api"], "outboundTag": "api"},
   {"type": "field", "ip": ["geoip:private"], "outboundTag": "blocked"},
   {"type": "field", "domain": ["geosite:openai"], "outboundTag": "manual-us"}]}
}`

// What an Agent that numbered its rules ak-r-N left in the template and in Xray.
const numberedTemplate = `{
 "api": {"tag": "api", "services": ["HandlerService", "LoggerService", "StatsService", "RoutingService"]},
 "inbounds": [{"tag": "api", "listen": "127.0.0.1", "port": 62789, "protocol": "tunnel"}],
 "outbounds": [{"tag": "direct", "protocol": "freedom", "settings": {"domainStrategy": "AsIs", "redirect": "", "noises": []}},
  {"tag": "blocked", "protocol": "blackhole", "settings": {}}],
 "routing": {"domainStrategy": "AsIs",
  "rules": [{"type": "field", "inboundTag": ["api"], "outboundTag": "api"},
   {"type": "field", "ruleTag": "ak-r-1", "ip": ["geoip:private"], "outboundTag": "blocked"},
   {"type": "field", "ruleTag": "ak-r-2", "protocol": ["bittorrent"], "outboundTag": "blocked"}]}
}`

var (
	private    = Rule{IPs: []string{"geoip:private"}, Outbound: "blocked"}
	bittorrent = Rule{Protocols: []string{"bittorrent"}, Outbound: "blocked"}
	cnDirect   = Rule{Inbounds: []int{9}, Sources: []string{"geoip:cn"}, Outbound: "direct"}
	ads        = Rule{Domains: []string{"geosite:category-ads-all"}, Outbound: "blocked"}
)

func target(t *testing.T, defaultOutbound string, outbounds []string, rules ...Rule) json.RawMessage {
	t.Helper()
	list := []Outbound{}
	for _, tag := range outbounds {
		list = append(list, Outbound{Tag: tag, Config: json.RawMessage(`{"protocol":"shadowsocks","settings":{"servers":[]}}`)})
	}
	if rules == nil {
		rules = []Rule{}
	}
	raw, err := json.Marshal(Target{DefaultOutbound: defaultOutbound, Outbounds: list, Rules: rules})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func apply(t *testing.T, m *Module, raw json.RawMessage) string {
	t.Helper()
	if err := m.Validate(Key, raw); err != nil {
		t.Fatalf("target rejected: %v", err)
	}
	codes, err := m.Apply(context.Background(), map[string]json.RawMessage{Key: raw})
	if err != nil {
		t.Fatal(err)
	}
	return codes[Key]
}

// applied applies rules with no owned outbounds and returns the tags of the
// running rules after the api's.
func applied(t *testing.T, n *fakeNode, m *Module, rules ...Rule) []string {
	t.Helper()
	if code := apply(t, m, target(t, "direct", nil, rules...)); code != "" {
		t.Fatalf("apply: %s", code)
	}
	n.takeEvents()
	n.takeSteps()
	return n.ruleLabels()[1:]
}

func TestTakeoverRewritesOnlyTheManagedParts(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	code := apply(t, m, target(t, "direct", []string{"ak-o-11111111-aaaaaaaa"},
		Rule{IPs: []string{"geoip:private"}, Outbound: "blocked"},
		Rule{Users: []string{"ak-zhang"}, Domains: []string{"geosite:openai"}, Outbound: "ak-o-11111111-aaaaaaaa"},
		Rule{Inbounds: []int{9}, Sources: []string{"geoip:cn"}, Networks: "tcp,udp", Outbound: "direct"}))
	if code != "" {
		t.Fatalf("takeover failed: %s", code)
	}
	// Tested before it is written; written before Xray restarts into it. The
	// first takeover restarts because only a restart adds the api service, and
	// Xray starts with the target's rules already.
	if events := n.takeEvents(); !slices.Equal(events, []string{"test", "save", "restart"}) {
		t.Fatalf("takeover steps: %v", events)
	}
	saved := n.savedTemplate(t)
	before := map[string]json.RawMessage{}
	_ = json.Unmarshal([]byte(panelTemplate), &before)
	for _, key := range []string{"log", "dns", "inbounds"} {
		if string(panel.Canonical(saved[key])) != string(panel.Canonical(before[key])) {
			t.Errorf("template %s changed: %s", key, saved[key])
		}
	}
	// WithoutManaged leaves what is the operator's, and nothing the module
	// writes: a backup of the panel would lose the one, and be a new one with
	// every target for the other.
	const operators = `{"api":{"services":["HandlerService","LoggerService","StatsService"],"tag":"api"},"dns":{"servers":["1.1.1.1"]},` +
		`"inbounds":[{"listen":"127.0.0.1","port":62789,"protocol":"tunnel","tag":"api"}],` +
		`"log":{"access":"./access.log","loglevel":"warning"},"routing":{"domainStrategy":"IPIfNonMatch"}}`
	for name, template := range map[string]map[string]json.RawMessage{"before": before, "after": saved} {
		rest, err := WithoutManaged(template)
		raw, _ := json.Marshal(rest)
		if err != nil || string(panel.Canonical(raw)) != operators {
			t.Errorf("the operator's part %s the takeover (%v): %s", name, err, raw)
		}
	}
	if n.testURL != "https://probe.test/204" {
		t.Errorf("outbound test URL not kept: %s", n.testURL)
	}
	if got := firstOutbound(saved); got != "direct" {
		t.Errorf("default outbound %s", got)
	}
	var outbounds []json.RawMessage
	_ = json.Unmarshal(saved["outbounds"], &outbounds)
	var tags []string
	for _, o := range outbounds {
		var tagged struct {
			Tag string `json:"tag"`
		}
		_ = json.Unmarshal(o, &tagged)
		tags = append(tags, tagged.Tag)
	}
	// The panel's own direct (UseIPv4 here) gives way to the Agent's.
	if !slices.Equal(tags, []string{"direct", "blocked", "ak-o-11111111-aaaaaaaa"}) ||
		string(panel.Canonical(outbounds[0])) != string(panel.Canonical(directOutbound)) {
		t.Errorf("template outbounds: %s", saved["outbounds"])
	}
	var routing map[string]json.RawMessage
	_ = json.Unmarshal(saved["routing"], &routing)
	if string(routing["domainStrategy"]) != `"IPIfNonMatch"` || routing["balancers"] != nil {
		t.Errorf("routing section: %s", saved["routing"])
	}
	if !hasService(saved, routingService) || !hasService(saved, "StatsService") {
		t.Errorf("api section: %s", saved["api"])
	}
	// The panel's api rule stays first, in the template and in Xray.
	if got := n.ruleTargets(); !slices.Equal(got, []string{"api", "blocked", "ak-o-11111111-aaaaaaaa", "direct"}) {
		t.Fatalf("running rules: %v", got)
	}
	var rules []map[string]any
	_ = json.Unmarshal(routing["rules"], &rules)
	if rules[3]["inboundTag"].([]any)[0] != "inbound-9" || rules[3]["sourceIP"].([]any)[0] != "geoip:cn" ||
		rules[3]["network"] != "tcp,udp" || rules[2]["user"].([]any)[0] != "ak-zhang" ||
		!regexp.MustCompile(`^ak-r-[0-9a-f]{8}-1$`).MatchString(rules[1]["ruleTag"].(string)) {
		t.Errorf("template rules: %s", routing["rules"])
	}

	// The same target again touches nothing.
	if code := apply(t, m, target(t, "direct", []string{"ak-o-11111111-aaaaaaaa"},
		Rule{IPs: []string{"geoip:private"}, Outbound: "blocked"},
		Rule{Users: []string{"ak-zhang"}, Domains: []string{"geosite:openai"}, Outbound: "ak-o-11111111-aaaaaaaa"},
		Rule{Inbounds: []int{9}, Sources: []string{"geoip:cn"}, Networks: "tcp,udp", Outbound: "direct"})); code != "" {
		t.Fatal(code)
	}
	if events := n.takeEvents(); len(events) != 0 {
		t.Fatalf("reapplying: %v", events)
	}
}

func TestChangesApplyLiveAndRemoveOnlyOwnedOutbounds(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	old, next := "ak-o-11111111-aaaaaaaa", "ak-o-11111111-bbbbbbbb"
	if code := apply(t, m, target(t, "direct", []string{old}, Rule{Users: []string{"ak-li"}, Outbound: old})); code != "" {
		t.Fatal(code)
	}
	n.takeEvents()
	oldRule := n.ruleLabels()[1]
	// Outbounds someone added to the running Xray by hand are not Cloud's.
	n.mu.Lock()
	n.live = append(n.live, "operator-test")
	n.mu.Unlock()

	if code := apply(t, m, target(t, "direct", []string{next}, Rule{Users: []string{"ak-li"}, Outbound: next})); code != "" {
		t.Fatal(code)
	}
	// Added before the rules point at it, removed after they no longer do; no restart.
	if events := n.takeEvents(); !slices.Equal(events, []string{"test", "save", "add " + next, "append 1", "rmrules " + oldRule, "remove " + old}) {
		t.Fatalf("live change: %v", events)
	}
	n.mu.Lock()
	live := slices.Clone(n.live)
	n.mu.Unlock()
	if !slices.Contains(live, "operator-test") || slices.Contains(live, old) || !slices.Contains(live, next) {
		t.Fatalf("running outbounds: %v", live)
	}
	if got := n.ruleTargets(); !slices.Equal(got, []string{"api", next}) {
		t.Fatalf("running rules: %v", got)
	}
}

// Xray picks routes without a lock: the new rules go in after the old ones
// and the old ones leave from the last up, so the table is never empty.
func TestRuleChangeNeverLeavesAGap(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	old := applied(t, n, m, private, bittorrent, cnDirect)
	if code := apply(t, m, target(t, "direct", nil, private, ads)); code != "" {
		t.Fatal(code)
	}
	next := n.ruleLabels()[1:]
	if events := n.takeEvents(); !slices.Equal(events, []string{"test", "save", "append 2", "rmrules " + old[2] + " " + old[1] + " " + old[0]}) {
		t.Fatalf("rule change: %v", events)
	}
	noGap(t, n.takeSteps(), old, next)
	if got := n.ruleTargets(); !slices.Equal(got, []string{"api", "blocked", "blocked"}) || slices.ContainsFunc(next, func(tag string) bool { return slices.Contains(old, tag) }) {
		t.Fatalf("running rules: %v %v", got, next)
	}
	saved := n.savedTemplate(t)
	var routing struct {
		Rules []json.RawMessage `json:"rules"`
	}
	_ = json.Unmarshal(saved["routing"], &routing)
	if got := labels(routing.Rules); !slices.Equal(got, n.ruleLabels()) {
		t.Fatalf("template rules %v, running %v", got, n.ruleLabels())
	}
}

func TestNumberedRulesAreSwappedWithoutARestart(t *testing.T) {
	n, m := newFakeNode(t, numberedTemplate)
	if code := apply(t, m, target(t, "direct", nil, private, bittorrent)); code != "" {
		t.Fatal(code)
	}
	if events := n.takeEvents(); !slices.Equal(events, []string{"test", "save", "append 2", "rmrules ak-r-2 ak-r-1"}) {
		t.Fatalf("upgrade: %v", events)
	}
	next := n.ruleLabels()[1:]
	noGap(t, n.takeSteps(), []string{"ak-r-1", "ak-r-2"}, next)
	if len(next) != 2 || !regexp.MustCompile(`^ak-r-[0-9a-f]{8}-2$`).MatchString(next[1]) {
		t.Fatalf("running rules: %v", next)
	}
}

// After a restart from a template edited in the panel, the module cannot tell
// which rules to keep: it restarts Xray once from the target it saved.
func TestOddRuleTablesRestartXrayOnce(t *testing.T) {
	foreign := json.RawMessage(`{"type":"field","domain":["geosite:google"],"outboundTag":"direct"}`)
	cases := map[string]func([]json.RawMessage) []json.RawMessage{
		"a rule added in the panel": func(r []json.RawMessage) []json.RawMessage { return slices.Insert(r, 1, foreign) },
		"the api rule moved":        func(r []json.RawMessage) []json.RawMessage { return []json.RawMessage{r[1], r[0], r[2]} },
		"a rule removed":            func(r []json.RawMessage) []json.RawMessage { return []json.RawMessage{r[0], r[2]} },
		"rules reordered":           func(r []json.RawMessage) []json.RawMessage { return []json.RawMessage{r[0], r[2], r[1]} },
		// 3x-ui's settings page edits a rule in place and keeps its tag.
		"a rule edited under its tag": func(r []json.RawMessage) []json.RawMessage {
			var rule map[string]any
			_ = json.Unmarshal(r[1], &rule)
			rule["ip"] = []string{"geoip:private", "geoip:cn"}
			r[1], _ = json.Marshal(rule)
			return r
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			n, m := newFakeNode(t, panelTemplate)
			want := applied(t, n, m, private, bittorrent)
			n.editRules(t, edit)
			if code := apply(t, m, target(t, "direct", nil, private, bittorrent)); code != "" {
				t.Fatal(code)
			}
			if events := n.takeEvents(); !slices.Equal(events, []string{"test", "save", "restart"}) {
				t.Fatalf("recovery: %v", events)
			}
			if got := n.ruleLabels(); !slices.Equal(got, append([]string{"api"}, want...)) {
				t.Fatalf("after recovery: %v", got)
			}
			var routing struct {
				Rules []json.RawMessage `json:"rules"`
			}
			_ = json.Unmarshal(n.savedTemplate(t)["routing"], &routing)
			n.mu.Lock()
			defer n.mu.Unlock()
			for i, raw := range routing.Rules {
				if string(panel.Canonical(n.table[i])) != string(panel.Canonical(raw)) {
					t.Fatalf("running rule %s, saved %s", n.table[i], raw)
				}
			}
		})
	}
}

// Rules edited in the panel without a restart stay out of Xray: only the
// template needs writing again.
func TestRuleEditedWithoutARestartRestartsNothing(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	applied(t, n, m, private, bittorrent)
	n.mu.Lock()
	n.template = strings.Replace(n.template, `"geoip:private"`, `"geoip:private","geoip:cn"`, 1)
	n.mu.Unlock()
	if code := apply(t, m, target(t, "direct", nil, private, bittorrent)); code != "" {
		t.Fatal(code)
	}
	if events := n.takeEvents(); !slices.Equal(events, []string{"test", "save"}) {
		t.Fatalf("template edit: %v", events)
	}
}

// An owned outbound edited in the panel keeps its tag, and Xray lists its
// outbounds by tag only: once restarted, it runs the edited one.
func TestOwnedOutboundEditedUnderItsTag(t *testing.T) {
	exit := "ak-o-11111111-aaaaaaaa"
	for name, c := range map[string]struct {
		restarted bool
		want      []string
	}{
		"and Xray restarted": {true, []string{"test", "save", "restart"}},
		"without a restart":  {false, []string{"test", "save"}},
	} {
		t.Run(name, func(t *testing.T) {
			n, m := newFakeNode(t, panelTemplate)
			raw := target(t, "direct", []string{exit}, Rule{Users: []string{"ak-li"}, Outbound: exit})
			if code := apply(t, m, raw); code != "" {
				t.Fatal(code)
			}
			n.takeEvents()
			n.mu.Lock()
			n.template = editOutbound(n.template)
			if c.restarted {
				n.start()
			}
			n.mu.Unlock()
			if code := apply(t, m, raw); code != "" {
				t.Fatal(code)
			}
			if events := n.takeEvents(); !slices.Equal(events, c.want) {
				t.Fatalf("recovery: %v", events)
			}
			saved := n.savedTemplate(t)
			n.mu.Lock()
			defer n.mu.Unlock()
			if got, want := panel.Canonical(n.config["outbounds"]), panel.Canonical(saved["outbounds"]); string(got) != string(want) ||
				strings.Contains(string(got), "shadowsocks-edited") {
				t.Fatalf("running outbounds %s, saved %s", got, want)
			}
		})
	}
}

// editOutbound changes an owned outbound of target and keeps its tag.
func editOutbound(template string) string {
	return strings.Replace(template, `"protocol":"shadowsocks"`, `"protocol":"shadowsocks-edited"`, 1)
}

// A restart cuts off every customer of the node: one that leaves Xray with
// something else than the template is not repeated for the same target.
func TestARestartThatDidNotHelpIsNotRepeated(t *testing.T) {
	exit := "ak-o-11111111-aaaaaaaa"
	first := target(t, "direct", []string{exit}, Rule{Users: []string{"ak-li"}, Outbound: exit})
	second := target(t, "direct", []string{exit}, Rule{Users: []string{"ak-li"}, Outbound: exit}, ads)
	for name, distort := range map[string]func(string) string{
		"an outbound edited under its tag": editOutbound,
		// Only the running rule table shows this one.
		"a rule of someone else": func(template string) string {
			return strings.Replace(template, `"rules":[`, `"rules":[{"type":"field","domain":["geosite:google"],"outboundTag":"direct"},`, 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			n, m := newFakeNode(t, panelTemplate)
			if code := apply(t, m, first); code != "" {
				t.Fatal(code)
			}
			n.takeEvents()
			someoneRestarts := func() {
				n.mu.Lock()
				defer n.mu.Unlock()
				n.start()
			}
			pass := func(step string, raw json.RawMessage, code string, want ...string) {
				t.Helper()
				if got := apply(t, m, raw); got != code {
					t.Fatalf("%s: code %q", step, got)
				}
				if events := n.takeEvents(); !slices.Equal(events, want) {
					t.Fatalf("%s: %v", step, events)
				}
			}
			n.distort = distort
			someoneRestarts()
			pass("first pass", first, codeRestartFailed, "restart")
			pass("next pass", first, codeRestartFailed)
			someoneRestarts()
			pass("after another restart", first, codeRestartFailed, "restart")
			pass("next pass", first, codeRestartFailed)
			pass("changed target", second, codeRestartFailed, "test", "save", "restart")
			pass("next pass", second, codeRestartFailed)
			n.distort = nil
			someoneRestarts()
			pass("Xray started with the template", second, "")
			n.distort = distort
			someoneRestarts()
			pass("after a pass that ended well", second, codeRestartFailed, "restart")
		})
	}
}

func TestRestartIsTriedAgainOnlyWhenItCutNobodyOff(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	m.wait = 50 * time.Millisecond
	raw := target(t, "direct", nil, private)
	pass := func(step string, code string, want ...string) {
		t.Helper()
		if got := apply(t, m, raw); got != code {
			t.Fatalf("%s: code %q", step, got)
		}
		if events := n.takeEvents(); !slices.Equal(events, want) {
			t.Fatalf("%s: %v", step, events)
		}
	}
	n.noRestart = true
	pass("the panel refuses", codeRestartFailed, "test", "save", "restart")
	pass("and again", codeRestartFailed, "restart")
	// The new Xray comes only after the wait, and without the target's rule.
	n.noRestart, n.late = false, true
	n.distort = func(template string) string { return strings.Replace(template, `"ruleTag":"ak-r-`, `"ruleTag":"r-`, 1) }
	pass("no Xray within the wait", codeRestartFailed, "restart")
	n.missing = false
	pass("Xray comes late", codeRestartFailed)
}

func TestEmptyTargetOnlyRemoves(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	old := applied(t, n, m, private, bittorrent)
	if code := apply(t, m, target(t, "direct", nil)); code != "" {
		t.Fatal(code)
	}
	if events := n.takeEvents(); !slices.Equal(events, []string{"test", "save", "rmrules " + old[1] + " " + old[0]}) {
		t.Fatalf("emptying: %v", events)
	}
	noGap(t, n.takeSteps(), old, nil)
	if got := n.ruleLabels(); !slices.Equal(got, []string{"api"}) {
		t.Fatalf("running rules: %v", got)
	}
}

func TestFailedAppendKeepsTheOldTable(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	old := applied(t, n, m, private)
	n.breakAppend = true
	if code := apply(t, m, target(t, "direct", nil, private, ads)); code != codeApplyFailed {
		t.Fatalf("code %q", code)
	}
	if events := n.takeEvents(); !slices.Equal(events, []string{"test", "save", "append 2"}) {
		t.Fatalf("failed append: %v", events)
	}
	if got := n.ruleLabels(); !slices.Equal(got, append([]string{"api"}, old...)) {
		t.Fatalf("after the failure: %v", got)
	}
	steps := n.takeSteps()
	if code := apply(t, m, target(t, "direct", nil, private, ads)); code != "" {
		t.Fatal(code)
	}
	if events := n.takeEvents(); !slices.Equal(events, []string{"append 2", "rmrules " + old[0]}) {
		t.Fatalf("next pass: %v", events)
	}
	next := n.ruleLabels()[1:]
	noGap(t, append(steps, n.takeSteps()...), old, next)
	if len(next) != 2 {
		t.Fatalf("running rules: %v", next)
	}
}

func TestFailedRemovalFinishesNextPass(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	old := applied(t, n, m, private, bittorrent, cnDirect)
	n.breakRemove = 1
	if code := apply(t, m, target(t, "direct", nil, ads)); code != codeApplyFailed {
		t.Fatalf("code %q", code)
	}
	if events := n.takeEvents(); !slices.Equal(events, []string{"test", "save", "append 1", "rmrules " + old[2] + " " + old[1] + " " + old[0]}) {
		t.Fatalf("failed removal: %v", events)
	}
	next := n.ruleLabels()[3:]
	steps := n.takeSteps()
	if code := apply(t, m, target(t, "direct", nil, ads)); code != "" {
		t.Fatal(code)
	}
	// The new rule is there already: only the rest of the old ones go.
	if events := n.takeEvents(); !slices.Equal(events, []string{"rmrules " + old[1] + " " + old[0]}) {
		t.Fatalf("next pass: %v", events)
	}
	noGap(t, append(steps, n.takeSteps()...), old, next)
	if got := n.ruleLabels(); !slices.Equal(got, append([]string{"api"}, next...)) {
		t.Fatalf("running rules: %v", got)
	}
}

func TestRefusedConfigurationWritesNothing(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	n.refuse = true
	if code := apply(t, m, target(t, "direct", nil, Rule{Domains: []string{"geosite:no-such"}, Outbound: "blocked"})); code != codeConfigInvalid {
		t.Fatalf("code %q", code)
	}
	if events := n.takeEvents(); !slices.Equal(events, []string{"test"}) {
		t.Fatalf("a refused configuration was written: %v", events)
	}
	if n.template != panelTemplate {
		t.Fatal("template changed")
	}
}

func TestDefaultOutboundChangeRestartsXray(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	exit := "ak-o-22222222-cccccccc"
	if code := apply(t, m, target(t, "direct", []string{exit})); code != "" {
		t.Fatal(code)
	}
	n.takeEvents()
	if code := apply(t, m, target(t, exit, []string{exit})); code != "" {
		t.Fatal(code)
	}
	if events := n.takeEvents(); !slices.Equal(events, []string{"test", "save", "restart"}) {
		t.Fatalf("default outbound change: %v", events)
	}
	n.mu.Lock()
	first := n.live[0]
	n.mu.Unlock()
	if first != exit {
		t.Fatalf("default outbound %s", first)
	}
}

func TestMissingInboundWritesNothing(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	if code := apply(t, m, target(t, "direct", nil, Rule{Inbounds: []int{12}, Outbound: "blocked"})); code != codeInboundMissing {
		t.Fatalf("code %q", code)
	}
	if events := n.takeEvents(); len(events) != 0 {
		t.Fatalf("wrote for a missing inbound: %v", events)
	}
}

// A VLESS reverse tunnel's outbound exists only while its client is
// connected; rules reach it, and the module leaves it in place.
func TestRulesReachTheNodesOwnOutbounds(t *testing.T) {
	n, m := newFakeNode(t, panelTemplate)
	if code := apply(t, m, target(t, "direct", nil, Rule{Users: []string{"ak-li"}, Outbound: "r-home"})); code != "" {
		t.Fatal(code)
	}
	n.mu.Lock()
	n.live = append(n.live, "r-home")
	n.mu.Unlock()
	n.takeEvents()
	if code := apply(t, m, target(t, "direct", nil, Rule{Users: []string{"ak-li"}, Outbound: "r-home"})); code != "" {
		t.Fatal(code)
	}
	if events := n.takeEvents(); len(events) != 0 {
		t.Fatalf("second pass: %v", events)
	}
	n.mu.Lock()
	live := slices.Clone(n.live)
	n.mu.Unlock()
	if !slices.Contains(live, "r-home") {
		t.Fatalf("running outbounds: %v", live)
	}
	if got := n.ruleTargets(); !slices.Equal(got, []string{"api", "r-home"}) {
		t.Fatalf("running rules: %v", got)
	}
}

func TestInvalidTargetsAreRefused(t *testing.T) {
	m := New(nil)
	cases := map[string]string{
		"blocked default":      `{"default_outbound":"blocked","outbounds":[],"rules":[]}`,
		"unknown default":      `{"default_outbound":"ak-o-x","outbounds":[],"rules":[]}`,
		"rule to nowhere":      `{"default_outbound":"direct","outbounds":[],"rules":[{"users":["ak-a"],"outbound":"ak-o-x"}]}`,
		"rule without a match": `{"default_outbound":"direct","outbounds":[],"rules":[{"outbound":"direct"}]}`,
		"foreign user":         `{"default_outbound":"direct","outbounds":[],"rules":[{"users":["admin"],"outbound":"direct"}]}`,
		"empty source":         `{"default_outbound":"direct","outbounds":[],"rules":[{"sources":[""],"outbound":"blocked"}]}`,
		"tagged config":        `{"default_outbound":"direct","outbounds":[{"tag":"ak-o-x","config":{"tag":"y","protocol":"freedom"}}],"rules":[]}`,
		"no protocol":          `{"default_outbound":"direct","outbounds":[{"tag":"ak-o-x","config":{}}],"rules":[]}`,
		"foreign tag":          `{"default_outbound":"direct","outbounds":[{"tag":"us","config":{"protocol":"freedom"}}],"rules":[]}`,
		"unknown field":        `{"default_outbound":"direct","outbounds":[],"rules":[{"user":["ak-a"],"outbound":"direct"}]}`,
		"missing rules":        `{"default_outbound":"direct","outbounds":[]}`,
		"node tag default":     `{"default_outbound":"r-home","outbounds":[],"rules":[]}`,
		"rule to the api":      `{"default_outbound":"direct","outbounds":[],"rules":[{"users":["ak-a"],"outbound":"api"}]}`,
		"rule to a bad tag":    `{"default_outbound":"direct","outbounds":[],"rules":[{"users":["ak-a"],"outbound":"r home"}]}`,
	}
	for name, raw := range cases {
		if m.Validate(Key, json.RawMessage(raw)) == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if m.Validate("other", json.RawMessage(`{"default_outbound":"direct","outbounds":[],"rules":[]}`)) == nil {
		t.Error("a key other than node accepted")
	}
	if err := m.Validate(Key, json.RawMessage(`{"default_outbound":"direct","outbounds":[],"rules":[]}`)); err != nil {
		t.Errorf("the empty target refused: %v", err)
	}
}
