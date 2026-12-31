package xray

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akastrmix/akastr-agent/internal/layout"
)

var update = flag.Bool("update", false, "write the expected configurations anew")

const (
	idA = "0b6a2c1e-5f1d-4c33-9a8e-2d7c4a1b9e10"
	idB = "1b6a2c1e-5f1d-4c33-9a8e-2d7c4a1b9e10"
	idC = "2b6a2c1e-5f1d-4c33-9a8e-2d7c4a1b9e10"

	testKey  = "sNyrGwnnKqWEA92CqDuV3EN83fCXMfmxsXz_8K3cBUc"
	testUUID = "5f1d2c1e-0b6a-4c33-9a8e-2d7c4a1b9e10"
	psk      = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	psk1     = "HwECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="

	noRouting  = `{"default_outbound":"direct","outbounds":[],"rules":[]}`
	noForwards = `{"forwards":[]}`
	// firstRelease is what a test node starts out with.
	firstRelease = `{"xray_version":"26.12.22","xray_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","geodata_version":"202612290000",` +
		`"geoip_sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","geosite_sha256":"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","restart_seq":0}`
)

func realityTarget(port, users string) string {
	return `{"kind":"vless_reality","port":` + port + `,"enabled":true,"settings":{"target":"www.example.com:443",` +
		`"server_names":["www.example.com"],"short_ids":["6ba85179e30d4fc2",""],"private_key":"` + testKey + `"},"users":[` + users + `]}`
}

func ssTarget(port, network, users string) string {
	return `{"kind":"ss2022","port":` + port + `,"enabled":true,"settings":{"method":"2022-blake3-aes-256-gcm","password":"` + psk +
		`","network":"` + network + `"},"users":[` + users + `]}`
}

func mixedTarget(port, login, password string) string {
	return `{"kind":"mixed","port":` + port + `,"enabled":true,"settings":{"username":"` + login + `","password":"` + password + `"},"users":[]}`
}

func account(email, credential, flow string, enabled bool) string {
	raw, _ := json.Marshal(map[string]any{"email": email, "credential": credential, "flow": flow, "enabled": enabled, "reverse_tag": nil})
	return string(raw)
}

func tunnel(email, tag string) string {
	return `{"email":"` + email + `","credential":"` + testUUID + `","flow":"","enabled":true,"reverse_tag":"` + tag + `"}`
}

func raws(targets map[string]string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{keyRouting: json.RawMessage(noRouting), keyForwards: json.RawMessage(noForwards), keyRelease: json.RawMessage(firstRelease)}
	for key, value := range targets {
		out[key] = json.RawMessage(value)
	}
	return out
}

func compose(t *testing.T, given map[string]string) (settings, document) {
	t.Helper()
	all := raws(given)
	for key, raw := range all {
		if err := validate(key, raw); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
	}
	s, ok := decodeTargets(all).settings(nil)
	if !ok {
		t.Fatal("no settings")
	}
	return s, s.document(layout.Default().Xray)
}

// What Xray is given for each kind of target, word for word: a changed tag or
// setting reaches every customer of a node. The fixed settings are in the
// first case, the others show only what their targets decide.
func TestConfiguration(t *testing.T) {
	visionAccount := account("ak-a1", idC, "xtls-rprx-vision", true)
	for name, given := range map[string]map[string]string{
		"empty": {},
		"reality": {
			inboundPrefix + idA: realityTarget("443", visionAccount+","+account("ak-a0", idB, "", true)+","+account("ak-off", idA, "", false)),
		},
		"ss2022":            {inboundPrefix + idA: ssTarget("8443", "tcp,udp", account("ak-b1", psk1, "", true))},
		"ss2022_no_account": {inboundPrefix + idA: ssTarget("8443", "udp", account("ak-b1", psk1, "", false))},
		"mixed":             {inboundPrefix + idA: mixedTarget("1080", "check", "a <password>")},
		"reverse_tunnel": {
			inboundPrefix + idA: realityTarget("443", tunnel("ak-t1", "ak-t-cmcc")),
			keyRouting:          `{"default_outbound":"direct","outbounds":[],"rules":[{"users":["ak-a1"],"outbound":"ak-t-cmcc"}]}`,
		},
		"forwards": {keyForwards: `{"forwards":[{"protocol":"tcp","port":7001,"to":"2606:4700:4700::1111","to_port":443},{"protocol":"udp","port":7001,"to":"2606:4700:4700::1111","to_port":53}]}`},
		"routing": {
			inboundPrefix + idA: realityTarget("443", visionAccount),
			// Of the other two, one is paused and one is not there at all.
			inboundPrefix + idB: strings.Replace(realityTarget("444", account("ak-b1", idB, "", true)), `"enabled":true`, `"enabled":false`, 1),
			keyRouting: `{"default_outbound":"ak-o-jp","outbounds":[{"tag":"ak-o-jp","config":{"settings":{"port":443,"address":"203.0.113.9"},"protocol":"socks"}}],` +
				`"rules":[{"inbounds":["` + idA + `","` + idB + `","` + idC + `"],"domains":["geosite:cn"],"outbound":"blocked"},` +
				`{"sources":["198.51.100.0/24"],"ips":["geoip:private"],"ports":"80,443","networks":"tcp","protocols":["bittorrent"],"outbound":"ak-o-jp"}]}`,
		},
	} {
		s, d := compose(t, given)
		got := d.encode()
		if name != "empty" {
			got, _ = json.MarshalIndent(map[string]any{"inbounds": d.Inbounds, "outbounds": d.Outbounds[len(fixedOutbounds):], "rules": d.Routing.Rules}, "", " ")
			got = append(got, '\n')
		}
		path := filepath.Join("testdata", name+".json")
		if *update {
			if err := os.WriteFile(path, got, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if want, err := os.ReadFile(path); err != nil || string(want) != string(got) {
			t.Errorf("%s (%v):\n%s", name, err, got)
		}

		// After a restart the Agent has only the stored file to know what it
		// applied last; read back wrong, it would replace working routing.
		stored, err := decodeDocument(d.encode())
		if err != nil {
			t.Fatal(err)
		}
		back, err := stored.settings()
		if err != nil || !equal(back.routing, s.routing) || !equal(back.forwards, s.forwards) || !equal(back.inbounds, s.inbounds) ||
			string(back.document(layout.Default().Xray).encode()) != string(d.encode()) || stored.fixed() != d.fixed() {
			t.Errorf("%s: read back as %+v, %v", name, back, err)
		}
	}
}

// Every limit of the contract refuses the whole target, so half of it is
// never applied.
func TestTargetsOutsideTheContract(t *testing.T) {
	one := account("ak-a1", idC, "", true)
	reality := realityTarget("443", one)
	ss := ssTarget("8443", "tcp", account("ak-b1", psk1, "", true))
	many := func(n int, item string) string { return strings.TrimSuffix(strings.Repeat(item+",", n), ",") }
	release := `{"xray_version":"26.12.31","xray_sha256":"` + strings.Repeat("a", 64) + `","geodata_version":"202612302203","geoip_sha256":"` +
		strings.Repeat("b", 64) + `","geosite_sha256":"` + strings.Repeat("c", 64) + `","restart_seq":0}`
	fwd := `{"forwards":[{"protocol":"tcp","port":7001,"to":"2606:4700:4700::1111","to_port":443}]}`
	routing := `{"default_outbound":"direct","outbounds":[{"tag":"ak-o-a","config":{"protocol":"freedom"}}],"rules":[{"networks":"udp","outbound":"ak-o-a"}]}`
	in := inboundPrefix + idA
	for key, raw := range map[string]string{in: reality, inboundPrefix + idB: ss, keyRelease: release, keyForwards: fwd, keyRouting: routing} {
		if err := validate(key, json.RawMessage(raw)); err != nil {
			t.Fatalf("the starting point for %s is refused", key)
		}
	}
	for name, c := range map[string]struct{ key, from, old, new string }{
		"key":                        {"inbound.7", reality, "", ""},
		"unknown key":                {"node", routing, "", ""},
		"upper-case ID":              {inboundPrefix + strings.ToUpper(idA), reality, "", ""},
		"empty release":              {keyRelease, "{}", "", ""},
		"empty routing":              {keyRouting, "{}", "", ""},
		"empty forwards":             {keyForwards, "{}", "", ""},
		"unknown field":              {in, reality, `"port"`, `"x":1,"port"`},
		"missing field":              {in, reality, `"enabled":true,"settings"`, `"settings"`},
		"null field":                 {in, reality, `"port":443`, `"port":null`},
		"unknown kind":               {in, reality, "vless_reality", "vmess"},
		"port 0":                     {in, reality, `"port":443`, `"port":0`},
		"port 65536":                 {in, reality, `"port":443`, `"port":65536`},
		"another kind's setting":     {in, reality, `"target"`, `"method":"x","target"`},
		"target without port":        {in, reality, "www.example.com:443", "www.example.com"},
		"no server name":             {in, reality, `["www.example.com"]`, `[]`},
		"17 server names":            {in, reality, `["www.example.com"]`, `[` + many(17, `"a.example"`) + `]`},
		"server name":                {in, reality, `["www.example.com"]`, `["www example.com"]`},
		"no short ID":                {in, reality, `["6ba85179e30d4fc2",""]`, `[]`},
		"17 short IDs":               {in, reality, `["6ba85179e30d4fc2",""]`, `[` + many(17, `"ab"`) + `]`},
		"odd short ID":               {in, reality, "6ba85179e30d4fc2", "6ba"},
		"upper-case short ID":        {in, reality, "6ba85179e30d4fc2", "6BA85179"},
		"long short ID":              {in, reality, "6ba85179e30d4fc2", "6ba85179e30d4fc2aa"},
		"short private key":          {in, reality, testKey, testKey[:40]},
		"padded private key":         {in, reality, testKey, testKey + "="},
		"method":                     {in, ss, "2022-blake3-aes-256-gcm", "2022-blake3-chacha20-poly1305"},
		"password of another method": {in, ss, "2022-blake3-aes-256-gcm", "2022-blake3-aes-128-gcm"},
		"network":                    {in, ss, `"network":"tcp"`, `"network":"udp,tcp"`},
		"empty login":                {in, mixedTarget("1080", "", "p"), "", ""},
		"long password":              {in, mixedTarget("1080", "u", strings.Repeat("p", 256)), "", ""},
		"control character":          {in, mixedTarget("1080", `u\n`, "p"), "", ""},
		"account in mixed":           {in, mixedTarget("1080", "u", "p"), `"users":[]`, `"users":[` + one + `]`},
		"2001 accounts":              {in, reality, one, many(2001, one)},
		"missing account field":      {in, reality, `"flow":"",`, ``},
		"missing reverse tag":        {in, reality, `,"reverse_tag":null`, ``},
		"null credential":            {in, reality, `"` + idC + `"`, `null`},
		"foreign email":              {in, reality, `"ak-a1"`, `"alice"`},
		"long email":                 {in, reality, `"ak-a1"`, `"ak-` + strings.Repeat("a", 62) + `"`},
		"email twice":                {in, reality, one, one + "," + account("ak-a1", idB, "", true)},
		"credential twice":           {in, reality, one, one + "," + account("ak-a2", idC, "", true)},
		"credential not a UUID":      {in, reality, idC, "secret"},
		"credential of another size": {in, ss, psk1, "AAECAwQFBgcICQoLDA0ODw=="},
		"flow":                       {in, reality, `"flow":""`, `"flow":"xtls-rprx-direct"`},
		"flow in ss2022":             {in, ss, `"flow":""`, `"flow":"xtls-rprx-vision"`},
		"tag on a plain account":     {in, reality, `"reverse_tag":null`, `"reverse_tag":"ak-t-a"`},
		"tunnel without tag":         {in, reality, `"ak-a1"`, `"ak-t1"`},
		"reverse tag":                {in, reality, one, tunnel("ak-t1", "cmcc")},
		"reverse tag twice":          {in, reality, one, tunnel("ak-t1", "ak-t-a") + "," + strings.Replace(tunnel("ak-t2", "ak-t-a"), testUUID, idB, 1)},
		"tunnel in ss2022":           {in, ss, account("ak-b1", psk1, "", true), strings.Replace(tunnel("ak-t1", "ak-t-a"), testUUID, psk1, 1)},

		"unknown default":       {keyRouting, routing, `"default_outbound":"direct"`, `"default_outbound":"ak-o-b"`},
		"blocked default":       {keyRouting, routing, `"default_outbound":"direct"`, `"default_outbound":"blocked"`},
		"tunnel default":        {keyRouting, routing, `"default_outbound":"direct"`, `"default_outbound":"ak-t-a"`},
		"outbound tag":          {keyRouting, routing, "ak-o-a", "direct"},
		"outbound twice":        {keyRouting, routing, `{"tag":"ak-o-a","config":{"protocol":"freedom"}}`, many(2, `{"tag":"ak-o-a","config":{"protocol":"freedom"}}`)},
		"tag in config":         {keyRouting, routing, `{"protocol"`, `{"tag":"x","protocol"`},
		"config, no protocol":   {keyRouting, routing, `{"protocol":"freedom"}`, `{}`},
		"rule without a match":  {keyRouting, routing, `"networks":"udp",`, ``},
		"rule, unknown field":   {keyRouting, routing, `"networks"`, `"network"`},
		"rule, unknown out":     {keyRouting, routing, `"outbound":"ak-o-a"`, `"outbound":"ak-o-b"`},
		"rule, node outbound":   {keyRouting, routing, `"outbound":"ak-o-a"`, `"outbound":"cmcc"`},
		"rule, panel inbound":   {keyRouting, routing, `"networks":"udp"`, `"inbounds":["3"]`},
		"rule, foreign user":    {keyRouting, routing, `"networks":"udp"`, `"users":["alice"]`},
		"rule, empty condition": {keyRouting, routing, `"networks":"udp"`, `"domains":[""]`},

		"forward protocol":      {keyForwards, fwd, `"tcp"`, `"ping"`},
		"forward port":          {keyForwards, fwd, `"port":7001`, `"port":0`},
		"forward target port":   {keyForwards, fwd, `"to_port":443`, `"to_port":65536`},
		"forward to IPv4":       {keyForwards, fwd, "2606:4700:4700::1111", "1.1.1.1"},
		"forward to a name":     {keyForwards, fwd, "2606:4700:4700::1111", "one.one.one.one"},
		"forward, long form":    {keyForwards, fwd, "2606:4700:4700::1111", "2606:4700:4700:0::1111"},
		"forward to loopback":   {keyForwards, fwd, "2606:4700:4700::1111", "::1"},
		"forward, zone":         {keyForwards, fwd, "2606:4700:4700::1111", "fe80::1%eth0"},
		"forward twice":         {keyForwards, fwd, `{"protocol":"tcp"`, `{"protocol":"tcp","port":7001,"to":"2606:4700:4700::1","to_port":1},{"protocol":"tcp"`},
		"65 forwards":           {keyForwards, `{"forwards":[` + many(65, "{}") + `]}`, "", ""},
		"version with v":        {keyRelease, release, "26.12.31", "v26.12.31"},
		"version of two":        {keyRelease, release, "26.12.31", "26.12"},
		"digest":                {keyRelease, release, strings.Repeat("a", 64), strings.Repeat("A", 64)},
		"release tag":           {keyRelease, release, "202612302203", "../x"},
		"negative restart":      {keyRelease, release, `"restart_seq":0`, `"restart_seq":-1`},
		"release without digit": {keyRelease, release, `,"restart_seq":0`, ``},
	} {
		raw := c.from
		if c.old != "" {
			if raw = strings.Replace(c.from, c.old, c.new, 1); raw == c.from {
				t.Fatalf("%s changes nothing", name)
			}
		}
		if validate(c.key, json.RawMessage(raw)) == nil {
			t.Errorf("%s accepted: %s", name, raw)
		}
	}
}

// Across keys: Xray counts two accounts of one name together, so neither
// inbound is taken; nor more inbounds than a node may have.
func TestConflictsAcrossInbounds(t *testing.T) {
	names := func(given map[string]string) string {
		conflicts := decodeTargets(raws(given)).conflicts()
		out := ""
		for _, id := range []string{idA, idB, idC} {
			if conflicts[inboundPrefix+id] {
				out += id[:1]
			}
		}
		return out
	}
	a, b := inboundPrefix+idA, inboundPrefix+idB
	third := map[string]string{a: realityTarget("443", account("ak-a1", idC, "", true)),
		b: ssTarget("444", "tcp", account("ak-a1", psk1, "", false)), inboundPrefix + idC: mixedTarget("1", "u", "p")}
	if got := names(third); got != "01" {
		t.Errorf("one account in two inbounds: %q", got)
	}
	if got := names(map[string]string{a: realityTarget("443", tunnel("ak-t1", "ak-t-a")), b: realityTarget("444", tunnel("ak-t2", "ak-t-a"))}); got != "01" {
		t.Errorf("one tunnel tag in two inbounds: %q", got)
	}
	delete(third, b)
	if got := names(third); got != "" {
		t.Errorf("no conflict: %q", got)
	}
	for n := range 63 {
		third[inboundPrefix+"0000000"+string(rune('a'+n%6))+"-0000-4000-8000-0000000000"+string(rune('0'+n/6/10))+string(rune('0'+n/6%10))] = "{}"
	}
	if got := names(third); got != "02" {
		t.Errorf("%d inbounds: %q", len(third), got)
	}
}
