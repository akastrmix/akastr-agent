package xui

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/akastrmix/akastr-agent/internal/module"
	"github.com/akastrmix/akastr-agent/internal/panel"
)

const backupInterval = 10 * time.Minute

// volatileFields are what the panel counts or numbers by itself. Everything
// else is kept, so a field 3x-ui adds is backed up too.
var volatileFields = []string{"id", "up", "down", "allTime", "lastTrafficResetTime", "clientStats"}

// errNoInbounds is a panel with nothing worth keeping, such as one just
// reinstalled; sending it would only bury the backup from before.
var errNoInbounds = errors.New("the panel has no inbounds")

// Reduce is a template without the parts Cloud holds.
type Reduce func(template map[string]json.RawMessage) (map[string]json.RawMessage, error)

// NewBackup reports what a lost disk would take with it: the panel's inbounds,
// private keys and the operator's own clients included, spelled so the panel's
// import takes each one back, and its Xray template. What Cloud holds anyway
// stays out: the owned clients and what reduce takes from the template; a nil
// reduce keeps all of it. It changes when someone changes the panel, or when
// the panel disables or renews an inbound or client at its limit, and not with
// traffic, so Cloud can tell a new version by comparing. It is sent even when
// unchanged: a Cloud restored from an older database gets the current one back.
func NewBackup(client *panel.Client, reduce Reduce) *module.Latest {
	b := &backups{client: client, reduce: reduce}
	return module.NewLatest(KindBackup, backupInterval, b.sample)
}

type backups struct {
	client *panel.Client
	reduce Reduce
}

type backup struct {
	Inbounds []map[string]json.RawMessage `json:"inbounds"`
	Template map[string]json.RawMessage   `json:"template"`
}

// sample logs a code, never contents: a backup is full of private keys.
func (b *backups) sample(ctx context.Context) ([]byte, error) {
	readContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, err := b.read(readContext)
	if err != nil && !errors.Is(err, errNoInbounds) {
		slog.Warn("3x-ui backup unavailable", "code", err.Error())
	}
	return data, err
}

func (b *backups) read(ctx context.Context) ([]byte, error) {
	inbounds, err := b.client.InboundFields(ctx)
	if err != nil {
		return nil, err
	}
	if len(inbounds) == 0 {
		return nil, errNoInbounds
	}
	for _, inbound := range inbounds {
		keepForImport(inbound)
	}
	template, err := b.client.Template(ctx)
	if err != nil {
		return nil, err
	}
	if b.reduce != nil {
		if template.Config, err = b.reduce(template.Config); err != nil {
			return nil, errorCode("xui_response_invalid")
		}
	}
	data, err := json.Marshal(backup{Inbounds: inbounds, Template: template.Config})
	data = panel.Canonical(data)
	if err != nil || len(data) > maxReportBytes {
		return nil, errorCode("xui_backup_too_large")
	}
	return data, nil
}

// keepForImport reduces an inbound to what the operator set. Three fields hold
// JSON as text, which the panel spells anew whenever it writes them, so they
// are brought to one spelling.
func keepForImport(inbound map[string]json.RawMessage) {
	for _, field := range volatileFields {
		delete(inbound, field)
	}
	for _, field := range []string{"settings", "streamSettings", "sniffing"} {
		var text string
		if json.Unmarshal(inbound[field], &text) != nil {
			continue
		}
		if field == "settings" {
			text = operatorSettings(text)
		}
		inbound[field], _ = json.Marshal(string(panel.Canonical([]byte(text))))
	}
}

// operatorSettings is an inbound's settings without the owned clients and
// without the times the panel notes on every client. A client list stays a
// list when it is empty: the panel turns an empty one into null at times.
// Settings or a client list that cannot be parsed are kept as they are, owned
// clients included: Cloud holds those anyway, while failing here would leave
// the node without any backup of its private keys.
func operatorSettings(text string) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &fields) != nil {
		return text
	}
	raw, found := fields["clients"]
	if !found {
		return text
	}
	var clients []map[string]json.RawMessage
	if json.Unmarshal(raw, &clients) != nil {
		return text
	}
	clients = slices.DeleteFunc(clients, func(client map[string]json.RawMessage) bool {
		var email string
		_ = json.Unmarshal(client["email"], &email)
		return strings.HasPrefix(email, ownedPrefix)
	})
	for _, client := range clients {
		delete(client, "created_at")
		delete(client, "updated_at")
	}
	fields["clients"], _ = json.Marshal(append([]map[string]json.RawMessage{}, clients...))
	out, _ := json.Marshal(fields)
	return string(out)
}
