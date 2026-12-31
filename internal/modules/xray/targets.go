package xray

import (
	"encoding/json"
	"maps"
	"strings"
)

// targets are the current target of every key, decoded. A release, routing or
// forwards that is nil, and a held inbound, has no usable target: what it
// covers stays as the last configuration has it.
type targets struct {
	release  *release
	routing  *routingTarget
	forwards *[]forward
	inbounds map[string]inboundTarget
	held     map[string]bool
}

// decodeTargets reads what the engine holds; nil stands for a key whose
// target is unusable. Every other target passed validate before.
func decodeTargets(raw map[string]json.RawMessage) targets {
	t := targets{inbounds: map[string]inboundTarget{}, held: map[string]bool{}}
	for key, state := range raw {
		switch key {
		case keyRelease:
			if r, err := decodeRelease(state); err == nil {
				t.release = &r
			}
		case keyRouting:
			if r, err := decodeRouting(state); err == nil {
				t.routing = &r
			}
		case keyForwards:
			if f, err := decodeForwards(state); err == nil {
				t.forwards = &f
			}
		default:
			id := strings.TrimPrefix(key, inboundPrefix)
			if i, err := decodeInbound(key, state); err == nil {
				t.inbounds[id] = i
			} else {
				t.held[id] = true
			}
		}
	}
	return t
}

// settings are what the targets ask for, given the settings applied last, nil
// when there are none. ok is false while a part has neither a target nor a
// last value: Xray never starts without knowing its routing.
func (t targets) settings(last *settings) (want settings, ok bool) {
	if last == nil {
		if t.routing == nil || t.forwards == nil || len(t.held) > 0 {
			return settings{}, false
		}
		last = &settings{}
	}
	want = settings{inbounds: map[string]inbound{}, routing: last.routing, forwards: last.forwards}
	if t.routing != nil {
		want.routing = *t.routing
	}
	if t.forwards != nil {
		want.forwards = *t.forwards
	}
	for id, target := range t.inbounds {
		if i, listens := newInbound(target); listens {
			want.inbounds[id] = i
		}
	}
	for id := range t.held {
		if i, found := last.inbounds[id]; found {
			want.inbounds[id] = i
		}
	}
	return want, true
}

// emails are the accounts whose traffic is counted: those of every inbound,
// disabled or not.
func (t targets) emails(last *settings) map[string]bool {
	out := map[string]bool{}
	for _, i := range t.inbounds {
		for _, u := range i.Users {
			out[u.Email] = true
		}
	}
	if last != nil {
		for id := range maps.Keys(t.held) {
			for _, c := range last.inbounds[id].Settings.Clients {
				out[c.Email] = true
			}
		}
	}
	return out
}

// conflicts finds the keys that break a rule across keys: an account, or a
// tunnel's tag, in two inbounds, and more inbounds than a node may have. Xray
// would take the first and count or carry both as one.
func (t targets) conflicts() map[string]bool {
	out := map[string]bool{}
	owner := map[string]string{}
	claim := func(name, id string) {
		if other, found := owner[name]; found && other != id {
			out[inboundPrefix+id], out[inboundPrefix+other] = true, true
			return
		}
		owner[name] = id
	}
	for id, i := range t.inbounds {
		for _, u := range i.Users {
			claim(u.Email, id)
			if u.ReverseTag != "" {
				claim(u.ReverseTag, id)
			}
		}
		if len(t.inbounds)+len(t.held) > maxInbounds {
			out[inboundPrefix+id] = true
		}
	}
	return out
}
