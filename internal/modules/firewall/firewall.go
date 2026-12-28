// Package firewall filters what reaches this node from outside and forwards
// ports to other machines, as Cloud computes it (Cloud ADR 0109, 0110, 0120). The
// module owns one nftables table for IPv4 and IPv6; Cloud sends typed facts
// and the module renders the rules, whose skeleton and order are fixed here.
//
// Forwards are members, not rules: they follow every target first, whatever
// the rest of the target does, and IPv4 forwarding is turned on for them at
// run time and off again only when this Agent turned it on. A forward to a
// domain follows its addresses between targets too.
//
// Rules only change after a check that a new connection to Cloud still works
// before and after the change; a target that cuts the node off is undone and
// not installed again until Cloud changes it. The table outlives the process:
// stopping, updating or crashing leaves it, the next process finds it, and
// after a reboot the last confirmed target is installed from the state file
// before Cloud is reached. The table goes away only when Cloud says off, when
// the module is turned off (Leftovers) and on uninstall.
package firewall

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/akastrmix/akastr-agent/internal/module"
	"github.com/akastrmix/akastr-agent/internal/netpolicy"
	"github.com/akastrmix/akastr-agent/internal/protocol"
	"github.com/akastrmix/akastr-agent/internal/state"
)

const (
	Name = "firewall"
	// Key is the one key Cloud names: the whole node.
	Key = "node"

	resolveInterval = 2 * time.Minute
	resolveTimeout  = 5 * time.Second
	// A forward to a domain with no answer for this long stops: an abandoned
	// name's last address may belong to someone else by then.
	forwardAnswerAge = 24 * time.Hour
	// A repeated answer is stored this often, so the age of the last answer
	// holds across restarts without a write at every lookup.
	answerStoreAge = time.Hour
	// After installing, Cloud has this long to become reachable again.
	confirmWindow = 20 * time.Second
	confirmGap    = 4 * time.Second

	codeToolMissing      = "firewall_tool_missing"
	codeConntrackFailed  = "firewall_conntrack_failed"
	codeProbeUnavailable = "firewall_probe_unavailable"
	codeUnconfirmed      = "firewall_unconfirmed"
	codeApplyFailed      = "firewall_apply_failed"
	codeStateFailed      = "firewall_state_failed"
	codeForwardingFailed = "firewall_forwarding_failed"
)

// Config has no fields: the module is on or off.
type Config struct{}

func ParseConfig(raw json.RawMessage) (Config, error) {
	return protocol.DecodeStrict[Config](raw, Name)
}

// stateFile is the module's only file in dir, its state directory; turning
// the module off removes the directory.
func stateFile(dir string) string { return filepath.Join(dir, "state.json") }

type Firewall struct {
	host    *memberHost
	file    *state.JSONFile
	missing func() bool
	resolve func(ctx context.Context, name string) ([]netip.Addr, error)
	now     func() time.Time
	// Timing is fixed in production; tests shorten it.
	confirmWindow, confirmGap time.Duration
	started                   chan struct{}

	mu    sync.Mutex
	state persisted
	// current is Cloud's newest target; its domains are the ones reported.
	current *Target
	// unsaved is set while state differs from the file: a restart would
	// restore the file's.
	unsaved bool
}

// memberHost is the host with the script that last set the members of its
// table. Empty is unknown: in a new process, after a member update that
// failed, and after any other script, since one that replaced or removed the
// table left other members. Not knowing costs one more update that changes
// nothing; a script kept for too long would skip one that is needed.
type memberHost struct {
	host
	members string
}

func (h *memberHost) load(ctx context.Context, script string) error {
	h.members = ""
	return h.host.load(ctx, script)
}

// loadMembers replaces the members of the address sets in place.
func (h *memberHost) loadMembers(ctx context.Context, r rendered) error {
	script := r.syncMembers()
	if err := h.load(ctx, script); err != nil {
		return err
	}
	h.members = script
	return nil
}

var (
	_ module.Desired = (*Firewall)(nil)
	_ module.Worker  = (*Firewall)(nil)
)

// New refuses a configuration that turns the module on where nft is missing,
// so the node keeps its previous configuration and Cloud shows why.
func New(dir, controlEndpoint string) (*Firewall, error) {
	if toolMissing() {
		return nil, errors.New("module firewall needs " + NFTProgram + " (" + codeToolMissing + ")")
	}
	return newFirewall(newSystem(controlEndpoint), dir), nil
}

func newFirewall(h host, dir string) *Firewall {
	return &Firewall{
		host: &memberHost{host: h}, file: state.NewJSONFile(stateFile(dir)),
		missing: toolMissing, resolve: lookup, now: time.Now,
		confirmWindow: confirmWindow, confirmGap: confirmGap,
		started: make(chan struct{}), state: emptyState(),
	}
}

func (f *Firewall) Validate(key string, raw json.RawMessage) error {
	if key != Key {
		return errInvalid
	}
	_, err := decodeTarget(raw)
	return err
}

// Started closes once the start rules ran. The control connection waits for it:
// a connection opened while a restarted machine has no table yet would be
// untracked when the table comes back, and the replies to it dropped until the
// Agent next sends something.
func (f *Firewall) Started() <-chan struct{} { return f.started }

// Apply converges the node to Cloud's target. Without the key the module owns
// nothing; an unusable target leaves the node as it is.
func (f *Firewall) Apply(ctx context.Context, targets map[string]json.RawMessage) (map[string]string, error) {
	select {
	case <-f.started:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	raw, named := targets[Key]
	if named && raw == nil {
		return nil, nil
	}
	target := off()
	if named {
		decoded, err := decodeTarget(raw)
		if err != nil {
			return map[string]string{Key: "target_invalid"}, nil
		}
		target = decoded
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	code := f.apply(ctx, target)
	if f.unsaved {
		// State that could not be written is written by the next target: that
		// one may find nothing left to change, yet a restart would restore
		// what the file still holds.
		code = cmp.Or(code, f.save())
	}
	switch {
	case code == "":
		return nil, nil
	case named:
		return map[string]string{Key: code}, nil
	default:
		return nil, errors.New(code)
	}
}

// wantsTable: observe and enforce filter, and forwards work in any mode; off
// without forwards is no table at all.
func wantsTable(mode string, forwards []Forward) bool { return mode != modeOff || len(forwards) > 0 }

// apply runs the steps of ADR 0109 in order, with the forwarding of ADR 0110
// ahead of them; f.mu is held.
func (f *Firewall) apply(ctx context.Context, t Target) string {
	if f.missing() {
		return codeToolMissing
	}
	f.current = &t
	if !wantsTable(t.Mode, t.Forwards) {
		// The table goes first; placed then cleans its old connections and
		// turns forwarding off.
		if err := removeTable(ctx, f.host); err != nil {
			slog.Warn("firewall table not removed", "code", codeApplyFailed, "error", err.Error())
			return codeApplyFailed
		}
		code := f.placed(ctx, []Forward{})
		if f.state.Confirmed != nil || f.state.Candidate != nil {
			f.state.Confirmed, f.state.Candidate = nil, nil
			code = cmp.Or(code, f.save())
		}
		return code
	}
	installed, err := f.host.installed(ctx)
	if err != nil {
		slog.Warn("firewall table unreadable", "code", codeApplyFailed, "error", err.Error())
		return codeApplyFailed
	}
	f.resolveMissing(ctx, t)
	forwards, forwardCode := f.openForwarding(ctx, f.pointed(t.Forwards))
	r := render(t, f.state.resolved(), f.placement(forwards))
	_, digest, marked := parseMarker(installed)
	if marked {
		// The forwards follow every target before the rules are compared, so
		// a node whose rules keep failing still forwards to where the landing
		// is now.
		if err := f.host.load(ctx, r.syncForwarding()); err != nil {
			slog.Warn("forwards not updated", "code", codeApplyFailed, "error", err.Error())
			return codeApplyFailed
		}
		forwardCode = cmp.Or(f.placed(ctx, forwards), forwardCode)
		if digest == r.digest {
			// Same rules: only the members may differ, and they change in place.
			if err := f.host.loadMembers(ctx, r); err != nil {
				slog.Warn("firewall members not updated", "code", codeApplyFailed, "error", err.Error())
				return codeApplyFailed
			}
			if !reflect.DeepEqual(f.state.Confirmed, &t) || f.state.Candidate != nil {
				f.state.Confirmed, f.state.Candidate = &t, nil
				return cmp.Or(f.save(), forwardCode)
			}
			return forwardCode
		}
	}
	key := r.failureKey(t.Retry)
	if t.Mode != modeOff && key == f.state.Failed {
		// Without a table (someone flushed the rules) the node would stay open
		// and forward nothing until Cloud changes the target.
		if !marked && f.putBack(ctx, forwards) {
			f.placed(ctx, forwards)
		}
		return codeUnconfirmed
	}
	if code := f.raiseConntrack(ctx); code != "" {
		return code
	}
	if t.Mode == modeOff {
		// A table without filtering cannot cut the node off: no probe and no
		// record of failure, like removing the table.
		if err := f.host.load(ctx, r.install()); err != nil {
			slog.Warn("firewall rules refused", "code", codeApplyFailed, "error", err.Error())
			return codeApplyFailed
		}
		f.state.Confirmed, f.state.Candidate = &t, nil
		return cmp.Or(f.placed(ctx, forwards), f.save(), forwardCode)
	}
	if err := f.host.probe(ctx); err != nil {
		slog.Warn("Cloud unreachable before the firewall change; nothing changed", "code", codeProbeUnavailable, "error", err.Error())
		return codeProbeUnavailable
	}
	f.state.Candidate = &t
	if code := f.save(); code != "" {
		f.state.Candidate = nil
		return code
	}
	if err := f.host.load(ctx, r.install()); err != nil {
		slog.Warn("firewall rules refused", "code", codeApplyFailed, "error", err.Error())
		f.state.Candidate = nil
		_ = f.save()
		return codeApplyFailed
	}
	placedCode := f.placed(ctx, forwards)
	if f.confirm(ctx) {
		f.state.Confirmed, f.state.Candidate = &t, nil
		return cmp.Or(f.save(), placedCode, forwardCode)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		// The Agent is stopping, which says nothing about the rules: the
		// candidate stays recorded with the table, for the next start to
		// confirm or undo.
		return codeApplyFailed
	}
	slog.Error("Cloud unreachable after the firewall change; the previous rules are back", "code", codeUnconfirmed)
	f.restore(ctx)
	f.state.Failed, f.state.Candidate = key, nil
	_ = f.save()
	return codeUnconfirmed
}

// pointed gives each forward an address. A domain's is its first public
// IPv4, or the one the table forwards to while the domain still has it: a name
// with several addresses must not move connections at every lookup. Whoever
// controls the name must not reach the node's private networks, so a domain
// without a public IPv4, or without an answer for forwardAnswerAge, forwards
// nothing.
func (f *Firewall) pointed(forwards []Forward) []Forward {
	result := make([]Forward, 0, len(forwards))
	for _, forward := range forwards {
		if !forwardAddress(forward.To) {
			d := f.state.Domains[forward.To]
			if !f.fresh(d) {
				continue
			}
			usable := slices.DeleteFunc(slices.Clone(d.Addresses), func(a string) bool {
				address, err := netip.ParseAddr(a)
				return err != nil || !netpolicy.IsPublicIPv4(address)
			})
			if len(usable) == 0 {
				continue
			}
			to := usable[0]
			for _, placed := range f.state.Forwards {
				if placed.Protocol == forward.Protocol && placed.Port == forward.Port && slices.Contains(usable, placed.To) {
					to = placed.To
				}
			}
			forward.To = to
		}
		result = append(result, forward)
	}
	return result
}

// fresh says whether a domain was answered within forwardAnswerAge.
func (f *Firewall) fresh(d domainResult) bool {
	return d.ResolvedAt != nil && f.now().Sub(*d.ResolvedAt) < forwardAnswerAge
}

func (f *Firewall) placement(forwards []Forward) placement {
	v4, v6 := f.host.transit()
	return placement{forwards: forwards, transit4: v4, transit6: v6}
}

// openForwarding turns IPv4 forwarding on when the target forwards and it is
// off. When it cannot, the table keeps the forwards it already has.
func (f *Firewall) openForwarding(ctx context.Context, wanted []Forward) ([]Forward, string) {
	if len(wanted) == 0 {
		return []Forward{}, ""
	}
	if on, err := f.host.forwarding(); err == nil && on {
		return wanted, ""
	}
	err := f.host.setForwarding(ctx, true)
	if err == nil {
		if on, readErr := f.host.forwarding(); readErr != nil || !on {
			err = errors.New("still off")
		}
	}
	if err != nil {
		slog.Warn("IPv4 forwarding not turned on; the forwards stay as they were", "code", codeForwardingFailed, "error", err.Error())
		return f.state.Forwards, codeForwardingFailed
	}
	f.state.ForwardingOpened = f.host.boot()
	return wanted, f.save()
}

// closeForwarding turns IPv4 forwarding off again once no forward is left.
func (f *Firewall) closeForwarding(ctx context.Context) string {
	if f.state.ForwardingOpened == "" {
		return ""
	}
	if err := closeOpenedForwarding(ctx, f.host, f.state.ForwardingOpened); err != nil {
		slog.Warn("IPv4 forwarding not turned back off; retrying with the next target", "error", err.Error())
		return ""
	}
	f.state.ForwardingOpened = ""
	return f.save()
}

// sortedForwards orders forwards as the state keeps them.
func sortedForwards(forwards []Forward) []Forward {
	forwards = slices.Clone(forwards)
	slices.SortFunc(forwards, func(a, b Forward) int {
		return cmp.Or(cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.Port, b.Port))
	})
	return forwards
}

// placed records the forwards the table now carries. A removed forward, or
// one whose target changed, leaves its old target to clean: its tracked
// connections would keep going there. The list is saved before cleaning, so a
// restart still cleans. With no forward left, forwarding goes back off.
func (f *Firewall) placed(ctx context.Context, forwards []Forward) string {
	forwards = sortedForwards(forwards)
	now := map[[2]any]Forward{}
	for _, forward := range forwards {
		now[[2]any{forward.Protocol, forward.Port}] = forward
	}
	stale := slices.Clone(f.state.Stale)
	for _, old := range f.state.Forwards {
		if current, found := now[[2]any{old.Protocol, old.Port}]; (!found || current != old) && !slices.Contains(stale, old) {
			stale = append(stale, old)
		}
	}
	// A target in use again is live: cleaning it would cut what it carries now.
	stale = slices.DeleteFunc(stale, func(old Forward) bool { return slices.Contains(forwards, old) })
	if len(stale) > maxStale {
		slog.Warn("too many old forward targets to clean; the oldest are left to time out", "dropped", len(stale)-maxStale)
		stale = stale[len(stale)-maxStale:]
	}
	code := ""
	if !slices.Equal(stale, f.state.Stale) || !slices.Equal(forwards, f.state.Forwards) {
		f.state.Forwards, f.state.Stale = forwards, stale
		code = f.save()
	}
	code = cmp.Or(code, f.clean(ctx))
	if len(forwards) == 0 {
		code = cmp.Or(code, f.closeForwarding(ctx))
	}
	return code
}

// clean deletes the tracked connections still going to each old target. One
// that fails stays for the next round; it never decides whether a target
// applied.
func (f *Firewall) clean(ctx context.Context) string {
	if len(f.state.Stale) == 0 {
		return ""
	}
	left := forgetConnections(ctx, f.host, f.state.Stale)
	if len(left) == len(f.state.Stale) {
		return ""
	}
	f.state.Stale = left
	return f.save()
}

// Going back to no table takes three steps, whether Cloud says off or the
// module is turned off or uninstalled (Leftovers): the table goes, then the
// tracked connections it translated, and forwarding this Agent turned on goes
// back off (Leftovers turns it off first). Each caller decides what a failed
// step means for it.

// removeTable deletes the module's table when there is one.
func removeTable(ctx context.Context, h host) error {
	installed, err := h.installed(ctx)
	if err != nil || installed == "" {
		return err
	}
	return h.load(ctx, remove())
}

// forgetConnections deletes the tracked connections still going to each old
// target of forwards, which would keep going there until they end, and
// returns the targets it could not clean.
func forgetConnections(ctx context.Context, h host, forwards []Forward) []Forward {
	left := []Forward{}
	for _, old := range forwards {
		to := netip.AddrPortFrom(netip.MustParseAddr(old.To), uint16(old.ToPort))
		if err := h.forget(ctx, old.Protocol, old.Port, to); err != nil {
			slog.Error("old connections of a forward not cleaned",
				"protocol", old.Protocol, "port", old.Port, "error", err.Error())
			left = append(left, old)
		}
	}
	return left
}

// closeOpenedForwarding turns IPv4 forwarding off only when this Agent turned
// it on in this run of the machine, which opened names: a machine that
// forwarded before (Docker and the like) keeps forwarding, and after a reboot
// whoever has it on is not this Agent.
func closeOpenedForwarding(ctx context.Context, h host, opened string) error {
	if opened == "" || opened != h.boot() {
		return nil
	}
	return h.setForwarding(ctx, false)
}

// confirm gives Cloud several chances to answer a new connection.
func (f *Firewall) confirm(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, f.confirmWindow)
	defer cancel()
	for {
		if f.host.probe(ctx) == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(f.confirmGap):
		}
	}
}

// restore puts the last confirmed rules back with the forwards in place (or
// only the forwards, or no table); it never probes. It runs to the end even
// when the apply ran out of time: an unconfirmed table must not stay.
func (f *Firewall) restore(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	previous := off()
	if f.state.Confirmed != nil {
		previous = *f.state.Confirmed
	}
	if wantsTable(previous.Mode, f.state.Forwards) {
		err := f.host.load(ctx, render(previous, f.state.resolved(), f.placement(f.state.Forwards)).install())
		if err == nil {
			return
		}
		slog.Error("previous firewall rules not restored; removing the table", "error", err.Error())
	}
	if err := f.host.load(ctx, remove()); err != nil {
		slog.Error("firewall table not removed", "error", err.Error())
	}
}

// putBack installs the last confirmed rules with forwards, or only the
// forwards, where the table is gone. It never probes: Cloud confirmed these
// rules, and after a reboot the network may not be up yet. It reports false
// only for a failed install; with nothing to install, no table is right.
func (f *Firewall) putBack(ctx context.Context, forwards []Forward) bool {
	previous := off()
	if f.state.Confirmed != nil {
		previous = *f.state.Confirmed
	}
	if !wantsTable(previous.Mode, forwards) {
		return true
	}
	// The order of every install: the tracking limit, forwarding, the table.
	if f.raiseConntrack(ctx) != "" {
		slog.Error("firewall not restored: connection tracking limit not raised", "code", codeConntrackFailed)
		return false
	}
	f.openForwarding(ctx, forwards)
	if err := f.host.load(ctx, render(previous, f.state.resolved(), f.placement(forwards)).install()); err != nil {
		slog.Error("firewall not restored", "code", codeApplyFailed, "error", err.Error())
		return false
	}
	return true
}

// raiseConntrack lifts the tracked-connection limit to what this machine's
// memory allows, never lowering it; the rules depend on tracking.
func (f *Firewall) raiseConntrack(ctx context.Context) string {
	memory, err := f.host.memory()
	if err != nil {
		return codeConntrackFailed
	}
	want := conntrackLimit(memory)
	if current, ok := f.host.conntrackMax(); ok && current >= want {
		return ""
	}
	if err := f.host.raiseConntrack(ctx, want); err != nil {
		slog.Warn("connection tracking limit not raised", "code", codeConntrackFailed, "error", err.Error())
		return codeConntrackFailed
	}
	if current, ok := f.host.conntrackMax(); !ok || current < want {
		return codeConntrackFailed
	}
	return ""
}

func (f *Firewall) save() string {
	f.state.prune(f.current, f.state.Confirmed, f.state.Candidate)
	err := f.file.Save(f.state)
	f.unsaved = err != nil
	if err != nil {
		slog.Error("firewall state not saved", "code", codeStateFailed, "error", err.Error())
		return codeStateFailed
	}
	return ""
}

// Run restores the table before Cloud is reached, then keeps the domains
// resolved.
func (f *Firewall) Run(ctx context.Context) error {
	f.start(ctx)
	ticker := time.NewTicker(resolveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			f.refresh(ctx)
		}
	}
}

// start applies the process start rules of ADR 0109. A state file that
// cannot be read installs nothing; the next target from Cloud replaces it.
func (f *Firewall) start(ctx context.Context) {
	defer close(f.started)
	f.mu.Lock()
	defer f.mu.Unlock()
	loaded := emptyState()
	if _, err := f.file.Load(&loaded); err != nil || loaded.validate() != nil {
		slog.Error("firewall state file unreadable; nothing restored until Cloud sends the target", "code", codeStateFailed)
		return
	}
	f.state = loaded
	if f.missing() {
		return
	}
	if opened := f.state.ForwardingOpened; opened != "" && opened != f.host.boot() {
		// The machine restarted, which turned forwarding off: whoever has it
		// on now is not this Agent.
		f.state.ForwardingOpened = ""
		_ = f.save()
	}
	installed, err := f.host.installed(ctx)
	if err != nil {
		slog.Error("firewall table unreadable at start", "error", err.Error())
		return
	}
	if installed == "" {
		// The machine restarted.
		if f.state.Candidate != nil {
			f.state.Candidate = nil
			_ = f.save()
		}
		f.putBack(ctx, f.state.Forwards)
		return
	}
	if candidate := f.state.Candidate; candidate != nil {
		r := render(*candidate, f.state.resolved(), placement{})
		previous := off()
		if f.state.Confirmed != nil {
			previous = *f.state.Confirmed
		}
		_, digest, _ := parseMarker(installed)
		switch {
		case digest != r.digest && digest == render(previous, f.state.resolved(), placement{}).digest:
			// The previous process stopped before it installed the candidate:
			// the table is still the confirmed one.
		case f.confirm(ctx):
			// The previous process stopped before it confirmed what it
			// installed. A table this version cannot tell (an update changed
			// the rules' digest) stays unconfirmed: Cloud's next target
			// replaces it.
			if digest == r.digest {
				f.state.Confirmed = candidate
			}
		case ctx.Err() != nil:
			// Stopping again: the next start decides.
			return
		default:
			slog.Error("Cloud unreachable with the unconfirmed firewall rules; the previous rules are back", "code", codeUnconfirmed)
			f.state.Failed = r.failureKey(candidate.Retry)
			f.restore(ctx)
		}
		f.state.Candidate = nil
		_ = f.save()
	}
}

// refresh resolves every domain again, points the forwards to domains at
// their new addresses and updates the members in place. The table holds the
// confirmed target, which is not Cloud's newest while that one failed; the
// newest one's domains are resolved too, for the status and its next install.
func (f *Firewall) refresh(ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var domains []string
	for _, t := range []*Target{f.state.Confirmed, f.current} {
		if t != nil {
			domains = append(domains, t.domains()...)
		}
	}
	slices.Sort(domains)
	stored := false
	for _, domain := range slices.Compact(domains) {
		stored = f.resolveOne(ctx, domain) || stored
	}
	if stored {
		_ = f.save()
	}
	f.followForwards(ctx)
	t := f.state.Confirmed
	if t == nil || t.Mode == modeOff {
		return
	}
	r := render(*t, f.state.resolved(), placement{})
	if r.syncMembers() == f.host.members {
		return
	}
	installed, err := f.host.installed(ctx)
	if err == nil {
		if _, digest, ok := parseMarker(installed); !ok || digest != r.digest {
			// Not the confirmed table: whatever installs it next renders the
			// members as resolved now.
			return
		}
		err = f.host.loadMembers(ctx, r)
	}
	if err != nil {
		slog.Warn("firewall members not updated; trying again at the next lookup", "error", err.Error())
	}
}

// followForwards moves the forwards to domains whose address changed since
// the last target, as a target would: only the forward members change, and
// the old address is cleaned. Forwards follow Cloud's newest target, so
// nothing moves before this process has one: the confirmed target can be
// older than the forwards the table carries. A failed update is tried again
// at the next lookup.
func (f *Firewall) followForwards(ctx context.Context) {
	t := f.current
	if t == nil {
		return
	}
	wanted := f.pointed(t.Forwards)
	if slices.Equal(sortedForwards(wanted), f.state.Forwards) {
		return
	}
	installed, err := f.host.installed(ctx)
	if err != nil {
		slog.Warn("forwards not updated; trying again at the next lookup", "error", err.Error())
		return
	}
	if _, _, marked := parseMarker(installed); !marked {
		// No table of this module: whatever installs it next carries them.
		return
	}
	forwards, _ := f.openForwarding(ctx, wanted)
	if err := f.host.load(ctx, render(*t, nil, f.placement(forwards)).syncForwarding()); err != nil {
		slog.Warn("forwards not updated; trying again at the next lookup", "error", err.Error())
		return
	}
	f.placed(ctx, forwards)
}

// resolveMissing looks up the domains a target names for the first time, so
// a new domain counts from its first install.
func (f *Firewall) resolveMissing(ctx context.Context, t Target) {
	for _, domain := range t.domains() {
		if _, found := f.state.Domains[domain]; !found {
			f.resolveOne(ctx, domain)
		}
	}
}

// resolveOne records a domain's addresses and reports whether there is
// something to store: a repeated answer only moves the time of the last
// answer, once per answerStoreAge.
func (f *Firewall) resolveOne(ctx context.Context, domain string) bool {
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	result, known := f.state.Domains[domain]
	if result.Addresses == nil {
		result.Addresses = []string{}
	}
	addresses, err := f.resolve(ctx, domain)
	if err != nil || len(addresses) == 0 {
		// Keep the last addresses: a failed lookup never widens or empties.
		stored := !known || !result.Failed
		result.Failed = true
		f.state.Domains[domain] = result
		return stored
	}
	texts := make([]string, 0, len(addresses))
	for _, address := range addresses {
		texts = append(texts, address.Unmap().String())
	}
	slices.Sort(texts)
	texts = slices.Compact(texts)
	if len(texts) > maxDomainAddresses {
		texts = texts[:maxDomainAddresses]
	}
	at := f.now().UTC()
	same := known && !result.Failed && slices.Equal(result.Addresses, texts)
	if same && result.ResolvedAt != nil && at.Sub(*result.ResolvedAt) < answerStoreAge {
		return false
	}
	f.state.Domains[domain] = domainResult{Addresses: texts, ResolvedAt: &at}
	return true
}

func lookup(ctx context.Context, name string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", name)
}

// domains reports the last result of each domain the current target names.
func (f *Firewall) domains() []domainStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.current
	if t == nil {
		t = f.state.Confirmed
	}
	result := []domainStatus{}
	if t == nil {
		return result
	}
	for _, name := range t.domains() {
		d := f.state.Domains[name]
		addresses := d.Addresses
		if addresses == nil {
			addresses = []string{}
		}
		result = append(result, domainStatus{Name: name, Addresses: addresses, ResolvedAt: d.ResolvedAt, Failed: d.Failed})
	}
	slices.SortFunc(result, func(a, b domainStatus) int { return strings.Compare(a.Name, b.Name) })
	return result
}
