package xui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/akastrmix/akastr-agent/internal/panel"
)

// backupPanel serves an inbound list and a template spelled as 3x-ui 2.9.4
// stores them.
type backupPanel struct{ inbounds, template string }

func (p *backupPanel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/inbounds/list"):
		reply(w, json.RawMessage(p.inbounds))
	case strings.HasSuffix(r.URL.Path, "/xray/") && p.template != "":
		text, _ := json.Marshal(map[string]any{"xraySetting": json.RawMessage(p.template), "inboundTags": []string{}, "outboundTestUrl": ""})
		reply(w, string(text))
	default:
		_ = jsonEncode(w, map[string]any{"success": false, "msg": "reality-private"})
	}
}

func startBackup(t *testing.T, p *backupPanel, reduce Reduce) func() (string, error) {
	t.Helper()
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	b := &backups{client: panel.New(server.URL, "synthetic", "synthetic"), reduce: reduce}
	return func() (string, error) {
		data, err := b.sample(context.Background())
		return string(data), err
	}
}

func quote(text string) string {
	raw, _ := json.Marshal(text)
	return string(raw)
}

// realityInbound is a REALITY inbound with the given traffic and clients.
func realityInbound(traffic, clients string) string {
	return `{"id":3,` + traffic + `,"total":9007199254740993,"remark":"hk","enable":true,"expiryTime":0,"trafficReset":"never",
"listen":"","port":443,"protocol":"vless","tag":"inbound-443",
"settings":` + quote(`{"decryption":"none","encryption":"none","clients":`+clients+`}`) + `,
"streamSettings":` + quote(`{"security":"reality","network":"tcp","realitySettings":{"privateKey":"reality-private","shortIds":["ab"]}}`) + `,
"sniffing":` + quote(`{"enabled":true}`) + `}`
}

const (
	idleTraffic = `"up":0,"down":0,"allTime":0,"lastTrafficResetTime":0,"clientStats":null`
	busyTraffic = `"up":51,"down":62,"allTime":900,"lastTrafficResetTime":1798000000000,"clientStats":[{"id":8,"inboundId":3,"email":"phone","up":5,"lastOnline":1798000000001}]`
	// A client the operator made, one Cloud made for a customer and one it
	// made for a front node.
	handMade = `{"email":"phone","id":"b831381d-6324-4d53-ad4f-8cda48b30811","totalGB":9007199254740993,"enable":true,"created_at":1790000000000,"updated_at":1790000000000}`
	touched  = `{"updated_at":1798000000000,"created_at":1790000000000,"enable":true,"id":"b831381d-6324-4d53-ad4f-8cda48b30811","email":"phone","totalGB":9007199254740993}`
	customer = `{"email":"ak-3f9a2c7b1d04","id":"0b6e0f1c-3c1c-4a43-9c0a-5d2f3b1a7e11","enable":true}`
	relay    = `{"email":"ak-r7c1","id":"5b0f6c52-9a53-4d6f-8f0b-1f6f2f1f9d22","enable":true}`

	wireguard = `{"id":12,"up":1,"down":2,"allTime":3,"lastTrafficResetTime":0,"clientStats":[],"total":0,"remark":"wg","enable":false,"expiryTime":0,
"trafficReset":"never","listen":"","port":51820,"protocol":"wireguard","tag":"inbound-51820","settings":"{\"secretKey\": \"wg-private\"}","streamSettings":"","sniffing":""}`

	operatorTemplate = `{"log":{"access":"./access.log"},"api":{"tag":"api","services":["StatsService"]},
"outbounds":[{"tag":"direct","protocol":"freedom"},{"tag":"warp","protocol":"wireguard","settings":{"secretKey":"warp-private"}}],
"routing":{"domainStrategy":"IPIfNonMatch","rules":[{"type":"field","outboundTag":"api","inboundTag":["api"]}]}}`
)

// Recovery pastes each inbound into 3x-ui's import as it is, so the text below
// is what brings a node's keys back.
func TestBackupHoldsWhatOnlyThePanelHas(t *testing.T) {
	read := startBackup(t, &backupPanel{inbounds: `[` + wireguard + `,` + realityInbound(busyTraffic, `[`+customer+`,`+handMade+`,`+relay+`]`) + `]`,
		template: operatorTemplate}, nil)
	got, err := read()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"inbounds":[` +
		`{"enable":true,"expiryTime":0,"listen":"","port":443,"protocol":"vless","remark":"hk",` +
		`"settings":` + quote(`{"clients":[{"email":"phone","enable":true,"id":"b831381d-6324-4d53-ad4f-8cda48b30811","totalGB":9007199254740993}],"decryption":"none","encryption":"none"}`) +
		`,"sniffing":` + quote(`{"enabled":true}`) +
		`,"streamSettings":` + quote(`{"network":"tcp","realitySettings":{"privateKey":"reality-private","shortIds":["ab"]},"security":"reality"}`) +
		`,"tag":"inbound-443","total":9007199254740993,"trafficReset":"never"},` +
		`{"enable":false,"expiryTime":0,"listen":"","port":51820,"protocol":"wireguard","remark":"wg",` +
		`"settings":` + quote(`{"secretKey":"wg-private"}`) + `,"sniffing":"","streamSettings":"","tag":"inbound-51820","total":0,"trafficReset":"never"}],` +
		`"template":{"api":{"services":["StatsService"],"tag":"api"},"log":{"access":"./access.log"},` +
		`"outbounds":[{"protocol":"freedom","tag":"direct"},{"protocol":"wireguard","settings":{"secretKey":"warp-private"},"tag":"warp"}],` +
		`"routing":{"domainStrategy":"IPIfNonMatch","rules":[{"inboundTag":["api"],"outboundTag":"api","type":"field"}]}}}`
	if got != want {
		t.Fatalf("backup\n%s\nwant\n%s", got, want)
	}

	// Settings that are not JSON to the end stay whole: what follows may be a key.
	damaged := `{"clients":[` + customer + `]} "secretKey":"wg-damaged"`
	got, err = startBackup(t, &backupPanel{inbounds: strings.Replace(`[`+wireguard+`]`, `"{\"secretKey\": \"wg-private\"}"`, quote(damaged), 1),
		template: operatorTemplate}, nil)()
	if err != nil || !strings.Contains(got, `"settings":`+quote(damaged)+`,`) {
		t.Fatalf("damaged settings were cut (%v): %s", err, got)
	}
}

// Cloud keeps a new version whenever the bytes differ: one per traffic count
// or customer would push out the versions worth having.
func TestBackupChangesOnlyWithThePanelsConfiguration(t *testing.T) {
	p := &backupPanel{inbounds: `[` + realityInbound(idleTraffic, `[`+handMade+`]`) + `]`, template: operatorTemplate}
	read := startBackup(t, p, nil)
	first, err := read()
	if err != nil {
		t.Fatal(err)
	}
	p.inbounds = `[` + realityInbound(busyTraffic, `[`+relay+`,`+touched+`,`+customer+`]`) + `]`
	if got, err := read(); err != nil || got != first {
		t.Fatalf("traffic and customers made a new backup (%v)\n%s\nwas\n%s", err, got, first)
	}
	p.inbounds = strings.Replace(p.inbounds, "reality-private", "reality-renewed", 1)
	if got, err := read(); err != nil || got == first {
		t.Fatalf("a new private key made no new backup (%v)", err)
	}

	// Without a client of the operator's the list is empty, not missing: 3x-ui
	// adds no client to an inbound without one. It may itself turn an empty
	// list into null.
	p.inbounds = `[` + realityInbound(idleTraffic, `[`+customer+`]`) + `]`
	empty, err := read()
	if err != nil || !strings.Contains(empty, `{\"clients\":[],`) {
		t.Fatalf("emptied client list (%v): %s", err, empty)
	}
	p.inbounds = `[` + realityInbound(idleTraffic, `null`) + `]`
	if got, err := read(); err != nil || got != empty {
		t.Fatalf("a null client list made a new backup (%v): %s", err, got)
	}
}

// What Cloud holds of the template changes with its targets, so it stays out;
// a template that cannot be reduced is not sent whole.
func TestBackupReducesTheTemplate(t *testing.T) {
	p := &backupPanel{inbounds: `[` + wireguard + `]`, template: operatorTemplate}
	got, err := startBackup(t, p, func(template map[string]json.RawMessage) (map[string]json.RawMessage, error) {
		return map[string]json.RawMessage{"log": template["log"]}, nil
	})()
	if err != nil || !strings.HasSuffix(got, `"template":{"log":{"access":"./access.log"}}}`) {
		t.Fatalf("reduced backup (%v): %s", err, got)
	}
	got, err = startBackup(t, p, func(map[string]json.RawMessage) (map[string]json.RawMessage, error) {
		return nil, errors.New("template section is not an object")
	})()
	if err == nil || got != "" {
		t.Fatalf("a template that could not be reduced was sent: %s", got)
	}
}

// A reinstalled panel must not replace the backup it is to be restored from,
// and half a panel is no backup.
func TestNoBackupOfAnEmptyOrUnreadablePanel(t *testing.T) {
	inbound := realityInbound(idleTraffic, `[]`)
	for name, p := range map[string]*backupPanel{
		"no inbounds":         {inbounds: `[]`, template: operatorTemplate},
		"unreadable template": {inbounds: `[` + inbound + `]`},
		"too large":           {inbounds: `[` + strings.Replace(inbound, `"hk"`, quote(strings.Repeat("a", maxReportBytes)), 1) + `]`, template: operatorTemplate},
	} {
		if data, err := startBackup(t, p, nil)(); err == nil || data != "" || strings.Contains(err.Error(), "private") {
			t.Errorf("%s: backup of %d bytes, error %v", name, len(data), err)
		}
	}
}
