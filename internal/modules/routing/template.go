package routing

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/akastrmix/akastr-agent/internal/panel"
)

// managedKeys are the template's sections the module writes in; WithoutManaged
// says which parts of them. The panel's own api rule stays first, the routing
// domain strategy stays as the operator set it, and balancers go: nothing
// Cloud writes uses them.
var managedKeys = []string{"outbounds", "routing", "api"}

var (
	// Spelled as in 3x-ui's default template, so the panel shows them as its own.
	directOutbound  = json.RawMessage(`{"tag":"direct","protocol":"freedom","settings":{"domainStrategy":"AsIs","redirect":"","noises":[]}}`)
	blockedOutbound = json.RawMessage(`{"tag":"blocked","protocol":"blackhole","settings":{}}`)
	// The rule 3x-ui puts first when the template has none.
	defaultAPIRule = json.RawMessage(`{"type":"field","inboundTag":["api"],"outboundTag":"api"}`)
)

// WithoutManaged is an Xray template without what the module writes in it: the
// outbounds, the routing rules and balancers, and RoutingService among the api
// services. The module writes its target onto the result, so this is the one
// definition of what Cloud holds of a template while the module is on.
func WithoutManaged(template map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	rest := maps.Clone(template)
	delete(rest, "outbounds")

	routing, err := section(template, "routing")
	if err != nil {
		return nil, err
	}
	delete(routing, "rules")
	delete(routing, "balancers")
	rest["routing"], _ = json.Marshal(routing)

	api, err := section(template, "api")
	if err != nil {
		return nil, err
	}
	services := []string{}
	if raw, found := api["services"]; found && json.Unmarshal(raw, &services) != nil {
		return nil, errors.New("template api services are not a list")
	}
	services = slices.DeleteFunc(services, func(service string) bool { return service == routingService })
	api["services"], _ = json.Marshal(services)
	rest["api"], _ = json.Marshal(api)
	return rest, nil
}

// section reads an optional object of the template; one left out is empty.
func section(template map[string]json.RawMessage, key string) (map[string]json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if raw := template[key]; len(raw) != 0 && json.Unmarshal(raw, &fields) != nil {
		return nil, errors.New("template section is not an object")
	}
	if fields == nil { // the section is null
		fields = map[string]json.RawMessage{}
	}
	return fields, nil
}

// managedTemplate is the template with the target in its managed parts.
func managedTemplate(template map[string]json.RawMessage, t Target, rules []json.RawMessage) (map[string]json.RawMessage, error) {
	next, err := WithoutManaged(template)
	if err != nil {
		return nil, err
	}

	// The default outbound goes first: Xray sends what no rule matches to its first outbound.
	outbounds := []json.RawMessage{}
	for _, o := range t.Outbounds {
		if o.Tag == t.DefaultOutbound {
			outbounds = append(outbounds, outboundJSON(o))
		}
	}
	outbounds = append(outbounds, directOutbound, blockedOutbound)
	for _, o := range t.Outbounds {
		if o.Tag != t.DefaultOutbound {
			outbounds = append(outbounds, outboundJSON(o))
		}
	}
	next["outbounds"], _ = json.Marshal(outbounds)

	var before struct {
		Rules []json.RawMessage `json:"rules"`
	}
	if raw := template["routing"]; len(raw) != 0 && json.Unmarshal(raw, &before) != nil {
		return nil, errors.New("template rules are not a list")
	}
	api := defaultAPIRule
	for _, rule := range before.Rules {
		if isAPIRule(rule) {
			api = rule
			break
		}
	}
	var routing, apiSection map[string]json.RawMessage
	var services []string
	_ = json.Unmarshal(next["routing"], &routing)
	_ = json.Unmarshal(next["api"], &apiSection)
	_ = json.Unmarshal(apiSection["services"], &services)
	routing["rules"], _ = json.Marshal(append([]json.RawMessage{api}, rules...))
	next["routing"], _ = json.Marshal(routing)
	apiSection["services"], _ = json.Marshal(append(services, routingService))
	next["api"], _ = json.Marshal(apiSection)
	return next, nil
}

// isAPIRule recognizes the panel's rule for its own api inbound as 3x-ui does.
func isAPIRule(raw json.RawMessage) bool {
	var rule struct {
		InboundTag  any    `json:"inboundTag"`
		OutboundTag string `json:"outboundTag"`
	}
	if json.Unmarshal(raw, &rule) != nil || rule.OutboundTag != "api" {
		return false
	}
	switch tags := rule.InboundTag.(type) {
	case string:
		return tags == "api"
	case []any:
		return slices.Contains(tags, any("api"))
	}
	return false
}

func outboundJSON(o Outbound) json.RawMessage {
	var config map[string]json.RawMessage
	_ = json.Unmarshal(o.Config, &config)
	config["tag"], _ = json.Marshal(o.Tag)
	raw, _ := json.Marshal(config)
	return raw
}

// testConfig is the running configuration with the managed parts of template,
// for Xray to check what the module writes. Inbounds and log settings stay
// out: the module never changes them and Xray already runs them, but building
// them reads certificate files that may live under /root and opens the log
// files for writing, which the Agent's sandbox (ProtectHome, ProtectSystem)
// hides or refuses.
func testConfig(config, template map[string]json.RawMessage) []byte {
	next := make(map[string]json.RawMessage, len(config))
	for key, value := range config {
		next[key] = value
	}
	for _, key := range managedKeys {
		next[key] = template[key]
	}
	delete(next, "inbounds")
	delete(next, "log")
	raw, _ := json.Marshal(next)
	return raw
}

// sameManaged compares the managed parts by content, not by spelling.
func sameManaged(a, b map[string]json.RawMessage) bool {
	for _, key := range managedKeys {
		if !bytes.Equal(panel.Canonical(a[key]), panel.Canonical(b[key])) {
			return false
		}
	}
	return true
}

func hasService(config map[string]json.RawMessage, service string) bool {
	var api struct {
		Services []string `json:"services"`
	}
	return json.Unmarshal(config["api"], &api) == nil && slices.Contains(api.Services, service)
}

// startedOtherwise says whether the configuration Xray started with differs
// from the template in what the hot update cannot change: the api service, the
// default outbound, which is the first one Xray started with, the outbounds
// that are not Cloud's, and an owned outbound or rule edited in the panel
// under its tag, which the running tags do not show. The Agent never writes
// two contents under one tag; a tag on one side only is the hot update's.
func startedOtherwise(started, template map[string]json.RawMessage) bool {
	if !hasService(started, routingService) || firstOutbound(started) != firstOutbound(template) {
		return true
	}
	ran, ranOthers := contents(started)
	want, wantOthers := contents(template)
	for tag, raw := range ran {
		if target, found := want[tag]; found && !bytes.Equal(raw, target) {
			return true
		}
	}
	return !slices.EqualFunc(ranOthers, wantOthers, bytes.Equal)
}

// contents are a configuration's owned outbounds and rules by tag, and its
// outbounds that are not Cloud's, in one spelling.
func contents(config map[string]json.RawMessage) (owned map[string][]byte, others [][]byte) {
	var outbounds []json.RawMessage
	var routing struct {
		Rules []json.RawMessage `json:"rules"`
	}
	_ = json.Unmarshal(config["outbounds"], &outbounds)
	_ = json.Unmarshal(config["routing"], &routing)
	owned = map[string][]byte{}
	for _, raw := range outbounds {
		var o struct {
			Tag string `json:"tag"`
		}
		if json.Unmarshal(raw, &o) == nil && strings.HasPrefix(o.Tag, ownedPrefix) {
			owned[o.Tag] = panel.Canonical(raw)
		} else {
			others = append(others, panel.Canonical(raw))
		}
	}
	for _, raw := range routing.Rules {
		var r struct {
			RuleTag string `json:"ruleTag"`
		}
		if json.Unmarshal(raw, &r) == nil && strings.HasPrefix(r.RuleTag, rulePrefix) {
			owned[r.RuleTag] = panel.Canonical(raw)
		}
	}
	return owned, others
}

func firstOutbound(config map[string]json.RawMessage) string {
	var outbounds []struct {
		Tag string `json:"tag"`
	}
	if json.Unmarshal(config["outbounds"], &outbounds) != nil || len(outbounds) == 0 {
		return ""
	}
	return outbounds[0].Tag
}
