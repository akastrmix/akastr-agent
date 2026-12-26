// Package routing keeps the routing rules and outbounds of the Xray that 3x-ui
// runs as Cloud computes them for this node. Cloud sends one complete target;
// the module writes it into the panel's Xray template, from which 3x-ui builds
// Xray each time it starts it, and then into the running Xray through its own
// api command, so a change takes effect without a restart. Everything else in
// the template stays as the operator set it. Turning the module off leaves
// the last template and running configuration to the panel.
package routing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akastrmix/akastr-agent/internal/module"
	"github.com/akastrmix/akastr-agent/internal/panel"
	"github.com/akastrmix/akastr-agent/internal/protocol"
	xrayuser "github.com/akastrmix/akastr-agent/internal/xray"
)

const (
	Name = "routing"
	// Key is the one key Cloud names: the whole node.
	Key = "node"

	direct  = "direct"
	blocked = "blocked"
	// Outbounds Cloud owns carry this prefix; the module removes no other.
	ownedPrefix = "ak-o-"
	rulePrefix  = "ak-r-"
	// routingService lets Xray's api change rules and outbounds.
	routingService = "RoutingService"
	// restartWait bounds how long a restarted Xray may take to answer.
	restartWait = 30 * time.Second

	codeInboundMissing  = "routing_inbound_missing"
	codeConfigInvalid   = "routing_config_invalid"
	codePanelFailed     = "routing_panel_failed"
	codeXrayUnavailable = "routing_xray_unavailable"
	codeApplyFailed     = "routing_apply_failed"
	codeRestartFailed   = "routing_restart_failed"
	codeTargetInvalid   = "target_invalid"
)

var ownedTag = regexp.MustCompile(`^ak-o-[a-z0-9-]{1,100}$`)

// nodeTag is an outbound the node's Xray has by itself, such as the one the
// client of a VLESS reverse tunnel brings when it connects. Rules may name
// one; the module never writes or removes it, and Xray closes what a rule
// sends to a tag it does not have (yet) instead of sending it elsewhere.
// Names starting with ak- are Cloud's, api is the panel's.
var nodeTag = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

func isNodeTag(tag string) bool {
	return nodeTag.MatchString(tag) && !strings.HasPrefix(tag, "ak-") && tag != "api"
}

// Config has no fields: the module is on or off.
type Config struct{}

func ParseConfig(raw json.RawMessage) (Config, error) {
	return protocol.DecodeStrict[Config](raw, Name)
}

// Target is the node's whole routing: the default outbound, the outbounds
// Cloud owns and the rules in the order Xray tries them.
type Target struct {
	DefaultOutbound string     `json:"default_outbound"`
	Outbounds       []Outbound `json:"outbounds"`
	Rules           []Rule     `json:"rules"`
}

// Outbound is one Xray outbound object without its tag; a new tag stands for
// new contents.
type Outbound struct {
	Tag    string          `json:"tag"`
	Config json.RawMessage `json:"config"`
}

// Rule sends what matches every non-empty condition to Outbound. Inbounds are
// panel inbound IDs; Sources are where the client connects from, IPs where it
// connects to.
type Rule struct {
	Inbounds  []int    `json:"inbounds,omitempty"`
	Users     []string `json:"users,omitempty"`
	Sources   []string `json:"sources,omitempty"`
	Domains   []string `json:"domains,omitempty"`
	IPs       []string `json:"ips,omitempty"`
	Ports     string   `json:"ports,omitempty"`
	Networks  string   `json:"networks,omitempty"`
	Protocols []string `json:"protocols,omitempty"`
	Outbound  string   `json:"outbound"`
}

type targetDocument struct {
	DefaultOutbound string            `json:"default_outbound"`
	Outbounds       []json.RawMessage `json:"outbounds"`
	Rules           []json.RawMessage `json:"rules"`
}

var errTarget = errors.New("routing target is invalid")

func decodeTarget(raw json.RawMessage) (Target, error) {
	doc, err := protocol.DecodeStrict[targetDocument](raw, "routing target", "default_outbound", "outbounds", "rules")
	if err != nil {
		return Target{}, errTarget
	}
	t := Target{DefaultOutbound: doc.DefaultOutbound}
	tags := map[string]bool{direct: true, blocked: true}
	for _, item := range doc.Outbounds {
		o, err := protocol.DecodeStrict[Outbound](item, "routing outbound", "tag", "config")
		var config map[string]json.RawMessage
		if err != nil || !ownedTag.MatchString(o.Tag) || tags[o.Tag] || json.Unmarshal(o.Config, &config) != nil {
			return Target{}, errTarget
		}
		var proto string
		_, tagged := config["tag"]
		if tagged || json.Unmarshal(config["protocol"], &proto) != nil || proto == "" {
			return Target{}, errTarget
		}
		tags[o.Tag] = true
		t.Outbounds = append(t.Outbounds, o)
	}
	if t.DefaultOutbound == blocked || !tags[t.DefaultOutbound] {
		return Target{}, errTarget
	}
	for _, item := range doc.Rules {
		r, err := protocol.DecodeKnown[Rule](item, "routing rule")
		if err != nil || !(tags[r.Outbound] || isNodeTag(r.Outbound)) || !validRule(r) {
			return Target{}, errTarget
		}
		t.Rules = append(t.Rules, r)
	}
	return t, nil
}

// validRule wants at least one condition and only owned users. What a
// condition says is Xray's to judge, before anything is written.
func validRule(r Rule) bool {
	if len(r.Inbounds)+len(r.Users)+len(r.Sources)+len(r.Domains)+len(r.IPs)+len(r.Protocols) == 0 && r.Ports == "" && r.Networks == "" {
		return false
	}
	for _, id := range r.Inbounds {
		if id < 1 {
			return false
		}
	}
	for _, user := range r.Users {
		if !xrayuser.Owned(user) {
			return false
		}
	}
	for _, list := range [][]string{r.Sources, r.Domains, r.IPs, r.Protocols} {
		if slices.Contains(list, "") {
			return false
		}
	}
	return true
}

// Panel is what the module uses of the local 3x-ui panel.
type Panel interface {
	Inbounds(context.Context) ([]panel.Inbound, error)
	Template(context.Context) (panel.Template, error)
	SaveTemplate(context.Context, panel.Template) error
	Restart(context.Context) error
}

type Module struct {
	panel Panel
	xray  xray
	wait  time.Duration
	mu    sync.Mutex
}

var _ module.Desired = (*Module)(nil)

func New(p Panel) *Module {
	return &Module{panel: p, xray: cli{}, wait: restartWait}
}

func (m *Module) Validate(key string, raw json.RawMessage) error {
	if key != Key {
		return errors.New("routing target key must be node")
	}
	_, err := decodeTarget(raw)
	return err
}

// Apply converges the node to the target of its one key. Without a usable
// target the node keeps what it has.
func (m *Module) Apply(ctx context.Context, targets map[string]json.RawMessage) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw := targets[Key]
	if raw == nil {
		return map[string]string{}, nil
	}
	t, err := decodeTarget(raw)
	if err != nil {
		return map[string]string{Key: codeTargetInvalid}, nil
	}
	if code := m.apply(ctx, t); code != "" {
		return map[string]string{Key: code}, nil
	}
	return map[string]string{}, nil
}

// apply writes the template first, so whatever restarts Xray afterwards, the
// panel included, starts it with the target; then it brings the running Xray
// there. Every pass checks all of it again and leaves alone what matches.
func (m *Module) apply(ctx context.Context, t Target) string {
	running, err := m.xray.locate()
	if err != nil {
		return codeXrayUnavailable
	}
	inbounds, err := m.panel.Inbounds(ctx)
	if err != nil {
		return codePanelFailed
	}
	rules, tags, err := xrayRules(t.Rules, inbounds)
	if err != nil {
		return codeInboundMissing
	}
	current, err := m.panel.Template(ctx)
	if err != nil {
		return codePanelFailed
	}
	next, err := managedTemplate(current.Config, t, rules)
	if err != nil {
		return codePanelFailed
	}
	if !sameManaged(current.Config, next) {
		// The same build Xray would run at its next start, checked before
		// anything is written.
		if err := m.xray.test(ctx, running, testConfig(running.config, next)); err != nil {
			if errors.Is(err, errInvalid) {
				return codeConfigInvalid
			}
			return codeXrayUnavailable
		}
		if err := m.panel.SaveTemplate(ctx, panel.Template{Config: next, OutboundTestURL: current.OutboundTestURL}); err != nil {
			return codePanelFailed
		}
		saved, err := m.panel.Template(ctx)
		if err != nil || !sameManaged(saved.Config, next) {
			return codePanelFailed
		}
	}
	// Only a restart adds the api service, Xray's default outbound is the
	// first one it started with, and the built-in outbounds change only with a
	// restart: someone may have edited them in the panel and restarted Xray.
	// The same holds for a rule edited in place under its tag, as 3x-ui's
	// settings page does: the running tags still match the target's.
	if !hasService(running.config, routingService) || firstOutbound(running.config) != t.DefaultOutbound ||
		!bytes.Equal(builtinOutbounds(running.config), builtinOutbounds(next)) || editedRules(running.config, rules, tags) {
		if running, err = m.restart(ctx, running); err != nil || firstOutbound(running.config) != t.DefaultOutbound {
			return codeRestartFailed
		}
	}
	return m.hotUpdate(ctx, running, t, rules, tags)
}

// hotUpdate adds the outbounds the rules need, brings the rule table to the
// target's, then removes owned outbounds no rule uses any more. Open
// connections keep going.
func (m *Module) hotUpdate(ctx context.Context, running xrayRun, t Target, rules []json.RawMessage, tags []string) string {
	present, err := m.xray.outbounds(ctx, running)
	if err != nil {
		return codeXrayUnavailable
	}
	wanted := map[string]bool{}
	var missing []json.RawMessage
	for _, o := range t.Outbounds {
		wanted[o.Tag] = true
		if !slices.Contains(present, o.Tag) {
			missing = append(missing, outboundJSON(o))
		}
	}
	if len(missing) > 0 {
		if err := m.xray.addOutbounds(ctx, running, missing); err != nil {
			return codeApplyFailed
		}
	}
	live, err := m.xray.rules(ctx, running)
	if err != nil {
		return codeXrayUnavailable
	}
	appendAll, old, ok := planRules(live, tags)
	if !ok {
		// Rules the Agent did not write, or its own out of order: someone
		// edited the rules in the panel and restarted Xray. The template holds
		// the tested target, and Xray starts again with exactly it.
		if running, err = m.restart(ctx, running); err != nil {
			return codeRestartFailed
		}
		if live, err = m.xray.rules(ctx, running); err != nil {
			return codeRestartFailed
		}
		if appendAll, old, ok = planRules(live, tags); !ok || appendAll || len(old) > 0 {
			return codeRestartFailed
		}
		return ""
	}
	// A failed append leaves the old table as it was, a failed removal some of
	// the old rules in front of the new ones; the next pass goes on from there.
	if appendAll {
		if err := m.xray.appendRules(ctx, running, rules); err != nil {
			return codeApplyFailed
		}
	}
	if len(old) > 0 {
		if err := m.xray.removeRules(ctx, running, old); err != nil {
			return codeApplyFailed
		}
	}
	var stale []string
	for _, tag := range present {
		if strings.HasPrefix(tag, ownedPrefix) && !wanted[tag] {
			stale = append(stale, tag)
		}
	}
	if len(stale) > 0 {
		if err := m.xray.removeOutbounds(ctx, running, stale); err != nil {
			return codeApplyFailed
		}
	}
	return ""
}

// restart has the panel start Xray again from the template and waits for the
// new process to answer on its api.
func (m *Module) restart(ctx context.Context, old xrayRun) (xrayRun, error) {
	if err := m.panel.Restart(ctx); err != nil {
		return xrayRun{}, err
	}
	deadline := time.Now().Add(m.wait)
	for {
		if running, err := m.xray.locate(); err == nil && running.pid != old.pid {
			if _, err := m.xray.rules(ctx, running); err == nil {
				if !hasService(running.config, routingService) {
					return xrayRun{}, errors.New("the restarted Xray has no routing service")
				}
				return running, nil
			}
		}
		if time.Now().After(deadline) {
			return xrayRun{}, errors.New("the restarted Xray did not answer")
		}
		select {
		case <-ctx.Done():
			return xrayRun{}, ctx.Err()
		case <-time.After(m.wait / 60):
		}
	}
}

// planRules is how the running table becomes the target's tags. The panel's
// api rule stays first. Unless the target's rules are all there already in
// order, they go after the Agent's old ones, which then go from the last up:
// Xray picks routes without a lock, and this way every connection meets the
// old table in full or the new one in full, never an empty one. Only with
// IPIfNonMatch, while the old rules are being removed, Xray's second pass by
// IP may meet an old IP rule ahead of the new ones. ok is false for a table
// of any other shape.
func planRules(live []liveRule, target []string) (appendAll bool, old []string, ok bool) {
	if len(live) == 0 || live[0].outbound != "api" {
		return false, nil, false
	}
	wanted := make(map[string]bool, len(target))
	for _, tag := range target {
		wanted[tag] = true
	}
	var found []string
	for _, r := range live[1:] {
		switch {
		case !strings.HasPrefix(r.tag, rulePrefix):
			return false, nil, false
		case wanted[r.tag]:
			found = append(found, r.tag)
		default:
			old = append(old, r.tag)
		}
	}
	slices.Reverse(old)
	switch {
	case slices.Equal(found, target):
		return false, old, true
	case len(found) == 0:
		return true, old, true
	}
	return false, nil, false
}

// editedRules says whether the running Xray started with one of the target's
// rule tags on other contents. 3x-ui starts Xray with the template's rules as
// they are, and the Agent never writes two contents under one tag.
func editedRules(config map[string]json.RawMessage, rules []json.RawMessage, tags []string) bool {
	want := make(map[string][]byte, len(tags))
	for i, tag := range tags {
		want[tag] = panel.Canonical(rules[i])
	}
	var routing struct {
		Rules []json.RawMessage `json:"rules"`
	}
	_ = json.Unmarshal(config["routing"], &routing)
	for _, raw := range routing.Rules {
		var rule struct {
			RuleTag string `json:"ruleTag"`
		}
		if json.Unmarshal(raw, &rule) != nil {
			continue
		}
		if target, found := want[rule.RuleTag]; found && !bytes.Equal(panel.Canonical(raw), target) {
			return true
		}
	}
	return false
}

// xrayRule is one rule as Xray takes it. "type" is what 3x-ui writes on every
// rule; Xray accepts it as is.
type xrayRule struct {
	Type        string   `json:"type"`
	RuleTag     string   `json:"ruleTag,omitempty"`
	InboundTag  []string `json:"inboundTag,omitempty"`
	User        []string `json:"user,omitempty"`
	SourceIP    []string `json:"sourceIP,omitempty"`
	Domain      []string `json:"domain,omitempty"`
	IP          []string `json:"ip,omitempty"`
	Port        string   `json:"port,omitempty"`
	Network     string   `json:"network,omitempty"`
	Protocol    []string `json:"protocol,omitempty"`
	OutboundTag string   `json:"outboundTag"`
}

// xrayRules writes the rules as Xray takes them, inbounds by their current
// tag, and returns their tags. A tag is ak-r-, a digest of the whole table
// without the tags, and the rule's number: the same tags mean the same rules,
// as with owned outbounds.
func xrayRules(rules []Rule, inbounds []panel.Inbound) ([]json.RawMessage, []string, error) {
	inboundTags := map[int]string{}
	for _, ib := range inbounds {
		inboundTags[ib.ID] = ib.Tag
	}
	table := make([]xrayRule, 0, len(rules))
	for _, r := range rules {
		var inbound []string
		for _, id := range r.Inbounds {
			tag, found := inboundTags[id]
			if !found {
				return nil, nil, errors.New("inbound missing")
			}
			inbound = append(inbound, tag)
		}
		table = append(table, xrayRule{Type: "field", InboundTag: inbound, User: r.Users, SourceIP: r.Sources,
			Domain: r.Domains, IP: r.IPs, Port: r.Ports, Network: r.Networks, Protocol: r.Protocols, OutboundTag: r.Outbound})
	}
	whole, _ := json.Marshal(table)
	sum := sha256.Sum256(whole)
	prefix := rulePrefix + hex.EncodeToString(sum[:4]) + "-"
	out := make([]json.RawMessage, len(table))
	tags := make([]string, len(table))
	for i := range table {
		table[i].RuleTag = prefix + strconv.Itoa(i+1)
		tags[i] = table[i].RuleTag
		out[i], _ = json.Marshal(table[i])
	}
	return out, tags, nil
}
