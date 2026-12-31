package xray

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/akastrmix/akastr-agent/internal/module"
)

// The codes Cloud knows; docs/PROTOCOL.md says what each means.
const (
	codeNotInstalled   = "xray_not_installed"
	codePortTaken      = "xray_port_taken"
	codeConfigRejected = "xray_config_rejected"
	codeApplyFailed    = "xray_apply_failed"
	codeRestartFailed  = "xray_restart_failed"
	codeTargetInvalid  = "target_invalid"

	maxReason = 500
)

// pass collects what one Apply says of each key, and why.
type pass struct {
	keys    map[string]bool
	codes   map[string]string
	reasons []string
	// retired is a failure to remove what no key names any more.
	retired string
	// waiting are the ports Xray would start on if other programs left them;
	// none while it runs or cannot start for another reason.
	waiting []listenPort
}

func newPass(raw map[string]json.RawMessage) *pass {
	p := &pass{keys: map[string]bool{}, codes: map[string]string{}}
	for key := range raw {
		p.keys[key] = true
	}
	return p
}

func (p *pass) named(key string) bool { return p.keys[key] }

// fail gives each of the keys Cloud names a code, unless it has one already:
// the first is the cause, later ones what came of it.
func (p *pass) fail(keys map[string]bool, code, reason string) {
	for key := range keys {
		if p.keys[key] && p.codes[key] == "" {
			p.codes[key] = code
		}
	}
	p.because(reason)
}

// pend leaves the keys unreported until work outside Apply is done.
func (p *pass) pend(keys map[string]bool) { p.fail(keys, module.Pending, "") }

func (p *pass) because(reason string) {
	if reason != "" && !slices.Contains(p.reasons, reason) {
		p.reasons = append(p.reasons, reason)
	}
}

// configured are the keys a configuration is made of: all but the release.
func (p *pass) configured() map[string]bool {
	keys := maps.Clone(p.keys)
	delete(keys, keyRelease)
	return keys
}

func (p *pass) result() (map[string]string, error) {
	if p.retired != "" {
		return p.codes, errors.New(p.retired)
	}
	return p.codes, nil
}

// reason is what the owner reads next to the node, with no secret of the
// configurations given in it.
func (p *pass) reason(documents ...document) string {
	return shorten(mask(strings.Join(p.reasons, "；"), documents...), maxReason)
}

// shorten keeps the end of a text, where Xray says what is actually wrong.
func shorten(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return "…" + string(runes[len(runes)-limit+1:])
}
