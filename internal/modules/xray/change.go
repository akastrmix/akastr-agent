package xray

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	xrayuser "github.com/akastrmix/akastr-agent/internal/xray"
)

// change is what the running Xray lacks of a configuration, and what it has
// besides. Everything else keeps running untouched.
type change struct {
	dropInbounds  []string
	dropClients   map[string][]string
	addOutbounds  []xrayObject
	rules         bool
	addInbounds   []inbound
	addClients    []inbound
	dropOutbounds []string
}

// accountsOf names the inbounds whose accounts come and go one by one.
func (d document) accountsOf() []string {
	var tags []string
	for _, i := range d.Inbounds {
		if i.hasAccounts() {
			tags = append(tags, i.Tag)
		}
	}
	return tags
}

func (d document) changeFrom(have live) change {
	c := change{dropClients: map[string][]string{}}
	wanted := map[string]bool{}
	for _, i := range d.Inbounds {
		wanted[i.Tag] = true
		running, found := have.inbounds[i.Tag]
		if !found {
			c.addInbounds = append(c.addInbounds, i)
			continue
		}
		if !i.hasAccounts() {
			continue
		}
		keep := map[string]bool{}
		for _, r := range running {
			if slices.ContainsFunc(i.Settings.Clients, r.same) {
				keep[r.Email] = true
			} else {
				c.dropClients[i.Tag] = append(c.dropClients[i.Tag], r.Email)
			}
		}
		if missing := slices.DeleteFunc(slices.Clone(i.Settings.Clients), func(w client) bool { return keep[w.Email] }); len(missing) > 0 {
			c.addClients = append(c.addClients, i.with(missing))
		}
	}
	for _, tag := range slices.Sorted(maps.Keys(have.inbounds)) {
		if !wanted[tag] {
			c.dropInbounds = append(c.dropInbounds, tag)
		}
	}
	outbounds := map[string]bool{}
	for _, o := range d.Outbounds {
		tag := tagOf(o)
		outbounds[tag] = true
		if !slices.Contains(have.outbounds, tag) {
			c.addOutbounds = append(c.addOutbounds, o)
		}
	}
	for _, tag := range have.outbounds {
		// A tunnel's outbound comes and goes with its account.
		if strings.HasPrefix(tag, ownedPrefix) && !outbounds[tag] {
			c.dropOutbounds = append(c.dropOutbounds, tag)
		}
	}
	var rules []string
	for _, r := range d.Routing.Rules {
		rules = append(rules, r.RuleTag)
	}
	c.rules = !slices.Equal(rules, have.rules)
	return c
}

func (c change) empty() bool {
	return len(c.dropInbounds)+len(c.dropClients)+len(c.addOutbounds)+len(c.addInbounds)+len(c.addClients)+len(c.dropOutbounds) == 0 && !c.rules
}

// keys are the targets the change belongs to; retired says part of it is the
// removal of an inbound no key names any more.
func (c change) keys(named func(key string) bool) (keys map[string]bool, retired bool) {
	keys = map[string]bool{}
	add := func(tag string) {
		if t, ok := xrayuser.ParseInboundTag(tag); ok {
			if key := inboundPrefix + t.ID; named(key) {
				keys[key] = true
			} else {
				retired = true
			}
		} else if strings.HasPrefix(tag, forwardPrefix) {
			keys[keyForwards] = true
		} else {
			retired = true
		}
	}
	for _, tag := range c.dropInbounds {
		add(tag)
	}
	for tag := range c.dropClients {
		add(tag)
	}
	for _, i := range slices.Concat(c.addInbounds, c.addClients) {
		add(i.Tag)
	}
	if c.rules || len(c.addOutbounds)+len(c.dropOutbounds) > 0 {
		keys[keyRouting] = true
	}
	return keys, retired
}

// hotUpdate makes the change in the running Xray: first what takes access
// away, then the outbounds the rules need, the rules, whatever comes in
// through them, and last the outbounds no rule uses any more. What fails holds
// up only what needs it, so an inbound whose port is busy keeps no other
// customer waiting; reading the state back shows what is missing.
func (c change) hotUpdate(ctx context.Context, x control, routing routingObject) error {
	var failed []error
	try := func(err error) bool {
		failed = append(failed, err)
		return err == nil
	}
	if len(c.dropInbounds) > 0 {
		try(x.removeInbounds(ctx, c.dropInbounds))
	}
	for _, tag := range slices.Sorted(maps.Keys(c.dropClients)) {
		try(x.removeClients(ctx, tag, c.dropClients[tag]))
	}
	routed := len(c.addOutbounds) == 0 || try(x.addOutbounds(ctx, c.addOutbounds))
	if routed && c.rules {
		routed = try(x.replaceRules(ctx, routing))
	}
	if len(c.addClients) > 0 {
		try(x.addClients(ctx, c.addClients))
	}
	for _, i := range c.addInbounds {
		try(x.addInbounds(ctx, []inbound{i}))
	}
	if routed && len(c.dropOutbounds) > 0 {
		try(x.removeOutbounds(ctx, c.dropOutbounds))
	}
	return errors.Join(failed...)
}

func tagOf(raw xrayObject) string {
	var o struct {
		Tag string `json:"tag"`
	}
	_ = json.Unmarshal(raw, &o)
	return o.Tag
}
