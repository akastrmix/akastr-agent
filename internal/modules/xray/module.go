// Package xray runs the node's own Xray, an official release in a systemd
// service of its own, as Cloud's targets say: the inbounds with their
// accounts, the outbounds and rules, forwards to IPv6 addresses, and which
// release. Xray keeps serving from the configuration stored last when neither
// the Agent nor Cloud is there.
package xray

import (
	"encoding/json"

	"github.com/akastrmix/akastr-agent/internal/protocol"
)

const Name = "xray"

// Config has no fields: the module is on or off.
type Config struct{}

func ParseConfig(raw json.RawMessage) (Config, error) {
	return protocol.DecodeStrict[Config](raw, Name)
}

// validate rejects a malformed target of any key.
func validate(key string, raw json.RawMessage) error {
	var err error
	switch key {
	case keyRelease:
		_, err = decodeRelease(raw)
	case keyRouting:
		_, err = decodeRouting(raw)
	case keyForwards:
		_, err = decodeForwards(raw)
	default:
		_, err = decodeInbound(key, raw)
	}
	return err
}
