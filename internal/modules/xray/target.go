package xray

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/akastrmix/akastr-agent/internal/netpolicy"
	"github.com/akastrmix/akastr-agent/internal/protocol"
	xrayuser "github.com/akastrmix/akastr-agent/internal/xray"
)

// The keys Cloud names. The first three always exist; each inbound has its own.
const (
	keyRelease    = "release"
	keyRouting    = "routing"
	keyForwards   = "forwards"
	inboundPrefix = "inbound."
)

const (
	kindReality = "vless_reality"
	kindSS2022  = "ss2022"
	kindMixed   = "mixed"

	visionFlow = "xtls-rprx-vision"
	direct     = "direct"
	blocked    = "blocked"

	maxInbounds = 64
	maxUsers    = 2000
	maxForwards = 64
	maxNames    = 16
	maxLogin    = 255
	maxSafeInt  = 1<<53 - 1
)

var (
	ownedOutbound = regexp.MustCompile(`^ak-o-[a-z0-9-]{1,100}$`)
	reverseTag    = regexp.MustCompile(`^ak-t-[a-z0-9-]{1,100}$`)
	// anyUUID takes every version: a tunnel's account may keep an ID its peer
	// was set up with by hand.
	anyUUID    = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	domainName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,63}(\.[A-Za-z0-9_-]{1,63})*$`)
	shortID    = regexp.MustCompile(`^([0-9a-f]{2}){0,8}$`)
	xrayNumber = regexp.MustCompile(`^(0|[1-9][0-9]{0,3})(\.(0|[1-9][0-9]{0,3})){2}$`)
	releaseTag = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]{0,63}$`)
	sha256Hex  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

var errTarget = errors.New("xray target is invalid")

// inboundTarget is one inbound and all its accounts. The empty target, {},
// has no kind: neither the inbound nor its accounts are wanted any more.
type inboundTarget struct {
	ID       string
	Kind     string
	Port     int
	Enabled  bool
	Settings inboundSettingsTarget
	Users    []user
}

// inboundSettingsTarget holds the settings of every kind; validation leaves
// the other kinds' empty.
type inboundSettingsTarget struct {
	// vless_reality
	Target      string   `json:"target"`
	ServerNames []string `json:"server_names"`
	ShortIDs    []string `json:"short_ids"`
	PrivateKey  string   `json:"private_key"`
	// ss2022
	Method  string `json:"method"`
	Network string `json:"network"`
	// mixed
	Username string `json:"username"`
	// ss2022 and mixed
	Password string `json:"password"`
}

type user struct {
	Email      string `json:"email"`
	Credential string `json:"credential"`
	Flow       string `json:"flow"`
	Enabled    bool   `json:"enabled"`
	// ReverseTag is the outbound a reverse tunnel's account brings when its
	// peer connects; empty for every other account.
	ReverseTag string `json:"reverse_tag"`
}

func decodeInbound(key string, raw json.RawMessage) (inboundTarget, error) {
	id, found := strings.CutPrefix(key, inboundPrefix)
	if !found || !protocol.ValidUUID(id) {
		return inboundTarget{}, errTarget
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) == nil && object != nil && len(object) == 0 {
		return inboundTarget{ID: id}, nil
	}
	doc, err := protocol.DecodeStrict[struct {
		Kind     string            `json:"kind"`
		Port     int               `json:"port"`
		Enabled  bool              `json:"enabled"`
		Settings json.RawMessage   `json:"settings"`
		Users    []json.RawMessage `json:"users"`
	}](raw, "xray inbound", "kind", "port", "enabled", "settings", "users")
	if err != nil || !validPort(doc.Port) || len(doc.Users) > maxUsers {
		return inboundTarget{}, errTarget
	}
	t := inboundTarget{ID: id, Kind: doc.Kind, Port: doc.Port, Enabled: doc.Enabled}
	if t.Settings, err = decodeSettings(doc.Kind, doc.Settings); err != nil {
		return inboundTarget{}, err
	}
	if doc.Kind == kindMixed && len(doc.Users) > 0 {
		return inboundTarget{}, errTarget
	}
	emails, credentials, tags := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, item := range doc.Users {
		u, err := decodeUser(item)
		if err != nil || !validUser(t, u) || emails[u.Email] || credentials[u.Credential] || (u.ReverseTag != "" && tags[u.ReverseTag]) {
			return inboundTarget{}, errTarget
		}
		emails[u.Email], credentials[u.Credential], tags[u.ReverseTag] = true, true, true
		t.Users = append(t.Users, u)
	}
	return t, nil
}

func decodeSettings(kind string, raw json.RawMessage) (inboundSettingsTarget, error) {
	fields, known := map[string][]string{
		kindReality: {"target", "server_names", "short_ids", "private_key"},
		kindSS2022:  {"method", "password", "network"},
		kindMixed:   {"username", "password"},
	}[kind]
	if !known {
		return inboundSettingsTarget{}, errTarget
	}
	s, err := protocol.DecodeStrict[inboundSettingsTarget](raw, "xray inbound settings", fields...)
	if err != nil {
		return s, errTarget
	}
	valid := false
	switch kind {
	case kindReality:
		key, err := base64.RawURLEncoding.Strict().DecodeString(s.PrivateKey)
		valid = err == nil && len(key) == 32 && validHostPort(s.Target) &&
			len(s.ServerNames) >= 1 && len(s.ServerNames) <= maxNames && !slices.ContainsFunc(s.ServerNames, func(name string) bool { return !validDomain(name) }) &&
			len(s.ShortIDs) >= 1 && len(s.ShortIDs) <= maxNames && !slices.ContainsFunc(s.ShortIDs, func(id string) bool { return !shortID.MatchString(id) })
	case kindSS2022:
		valid = validKey(s.Method, s.Password) && slices.Contains([]string{"tcp", "udp", "tcp,udp"}, s.Network)
	case kindMixed:
		valid = validLogin(s.Username) && validLogin(s.Password)
	}
	if !valid {
		return s, errTarget
	}
	return s, nil
}

// decodeUser wants every field: a missing one must not read as its zero value.
// Only reverse_tag may be null.
func decodeUser(raw json.RawMessage) (user, error) {
	fields := []string{"email", "credential", "flow", "enabled"}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return user{}, errTarget
	}
	tag, found := object["reverse_tag"]
	if !found {
		return user{}, errTarget
	}
	if bytes.Equal(tag, []byte("null")) {
		delete(object, "reverse_tag")
		raw, _ = json.Marshal(object)
	} else {
		fields = append(fields, "reverse_tag")
	}
	u, err := protocol.DecodeStrict[user](raw, "xray account", fields...)
	if err != nil || (len(fields) == 5 && u.ReverseTag == "") {
		return user{}, errTarget
	}
	return u, nil
}

// validUser holds an account to the inbound's kind. An account named ak-t
// has a tag and no other does: one without could be used as a proxy.
func validUser(t inboundTarget, u user) bool {
	tunnel := strings.HasPrefix(u.Email, "ak-t")
	if !xrayuser.Owned(u.Email) || tunnel != (u.ReverseTag != "") {
		return false
	}
	switch t.Kind {
	case kindReality:
		return anyUUID.MatchString(u.Credential) && (u.Flow == "" || u.Flow == visionFlow) &&
			(!tunnel || reverseTag.MatchString(u.ReverseTag))
	case kindSS2022:
		return validKey(t.Settings.Method, u.Credential) && u.Flow == "" && !tunnel
	}
	return false
}

// validKey checks a Shadowsocks 2022 key: standard Base64 of the method's size.
func validKey(method, key string) bool {
	size, known := map[string]int{"2022-blake3-aes-128-gcm": 16, "2022-blake3-aes-256-gcm": 32}[method]
	raw, err := base64.StdEncoding.Strict().DecodeString(key)
	return known && err == nil && len(raw) == size && !strings.ContainsAny(key, "\r\n")
}

func validLogin(text string) bool {
	n := utf8.RuneCountInString(text)
	return n >= 1 && n <= maxLogin && utf8.ValidString(text) && strings.IndexFunc(text, unicode.IsControl) < 0
}

func validPort(port int) bool { return port >= 1 && port <= 65535 }

func validDomain(name string) bool { return len(name) <= 253 && domainName.MatchString(name) }

func validHostPort(text string) bool {
	host, port, err := net.SplitHostPort(text)
	if err != nil {
		return false
	}
	n, err := strconv.Atoi(port)
	if err != nil || !validPort(n) || strconv.Itoa(n) != port {
		return false
	}
	_, err = netip.ParseAddr(host)
	return err == nil || validDomain(host)
}

// routingTarget is the node's whole routing: the default outbound, the
// outbounds Cloud owns and the rules in the order Xray tries them.
type routingTarget struct {
	Default   string     `json:"default_outbound"`
	Outbounds []outbound `json:"outbounds"`
	Rules     []rule     `json:"rules"`
}

// outbound is one Xray outbound object without its tag; a new tag stands for
// new contents.
type outbound struct {
	Tag    string          `json:"tag"`
	Config json.RawMessage `json:"config"`
}

// rule sends what matches every condition it has to Outbound. Inbounds are
// Cloud's inbound IDs; Sources are where the client connects from, IPs where
// it connects to.
type rule struct {
	Inbounds  []string `json:"inbounds,omitempty"`
	Users     []string `json:"users,omitempty"`
	Sources   []string `json:"sources,omitempty"`
	Domains   []string `json:"domains,omitempty"`
	IPs       []string `json:"ips,omitempty"`
	Ports     string   `json:"ports,omitempty"`
	Networks  string   `json:"networks,omitempty"`
	Protocols []string `json:"protocols,omitempty"`
	Outbound  string   `json:"outbound"`
}

func decodeRouting(raw json.RawMessage) (routingTarget, error) {
	doc, err := protocol.DecodeStrict[struct {
		Default   string            `json:"default_outbound"`
		Outbounds []json.RawMessage `json:"outbounds"`
		Rules     []json.RawMessage `json:"rules"`
	}](raw, "xray routing", "default_outbound", "outbounds", "rules")
	if err != nil {
		return routingTarget{}, errTarget
	}
	t := routingTarget{Default: doc.Default, Outbounds: []outbound{}, Rules: []rule{}}
	tags := map[string]bool{direct: true, blocked: true}
	for _, item := range doc.Outbounds {
		o, err := protocol.DecodeStrict[outbound](item, "xray outbound", "tag", "config")
		var config map[string]json.RawMessage
		if err != nil || !ownedOutbound.MatchString(o.Tag) || tags[o.Tag] || json.Unmarshal(o.Config, &config) != nil {
			return routingTarget{}, errTarget
		}
		var proto string
		_, tagged := config["tag"]
		if tagged || json.Unmarshal(config["protocol"], &proto) != nil || proto == "" {
			return routingTarget{}, errTarget
		}
		o.Config = canonical(o.Config)
		tags[o.Tag] = true
		t.Outbounds = append(t.Outbounds, o)
	}
	if t.Default == blocked || !tags[t.Default] {
		return routingTarget{}, errTarget
	}
	for _, item := range doc.Rules {
		r, err := protocol.DecodeKnown[rule](item, "xray rule")
		// Whether an account has a tunnel's tag now is not checked: without
		// one Xray closes what the rule sends there, as for a peer that is
		// not connected.
		if err != nil || !(tags[r.Outbound] || reverseTag.MatchString(r.Outbound)) || !validRule(r) {
			return routingTarget{}, errTarget
		}
		t.Rules = append(t.Rules, r)
	}
	return t, nil
}

// validRule wants at least one condition. What a condition says is Xray's to
// judge, before anything is written.
func validRule(r rule) bool {
	conditions := 0
	for _, list := range [][]string{r.Inbounds, r.Users, r.Sources, r.Domains, r.IPs, r.Protocols} {
		conditions += len(list)
		if slices.Contains(list, "") {
			return false
		}
	}
	return (conditions > 0 || r.Ports != "" || r.Networks != "") &&
		!slices.ContainsFunc(r.Inbounds, func(id string) bool { return !protocol.ValidUUID(id) }) &&
		!slices.ContainsFunc(r.Users, func(email string) bool { return !xrayuser.Owned(email) })
}

// forward sends what reaches Port on this node to one public IPv6 address.
type forward struct {
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
	To       string `json:"to"`
	ToPort   int    `json:"to_port"`
}

func decodeForwards(raw json.RawMessage) ([]forward, error) {
	doc, err := protocol.DecodeStrict[struct {
		Forwards []json.RawMessage `json:"forwards"`
	}](raw, "xray forwards", "forwards")
	if err != nil || len(doc.Forwards) > maxForwards {
		return nil, errTarget
	}
	forwards := []forward{}
	seen := map[listenPort]bool{}
	for _, item := range doc.Forwards {
		f, err := protocol.DecodeStrict[forward](item, "xray forward", "protocol", "port", "to", "to_port")
		to, addrErr := netip.ParseAddr(f.To)
		at := listenPort{f.Protocol, f.Port}
		if err != nil || (f.Protocol != "tcp" && f.Protocol != "udp") || !validPort(f.Port) || !validPort(f.ToPort) ||
			addrErr != nil || to.String() != f.To || to.Zone() != "" || !netpolicy.IsPublicIPv6(to) || seen[at] {
			return nil, errTarget
		}
		seen[at] = true
		forwards = append(forwards, f)
	}
	return forwards, nil
}

// release is the Xray and the rule data the node should run.
type release struct {
	XrayVersion    string `json:"xray_version"`
	XraySHA256     string `json:"xray_sha256"`
	GeodataVersion string `json:"geodata_version"`
	GeoIPSHA256    string `json:"geoip_sha256"`
	GeoSiteSHA256  string `json:"geosite_sha256"`
	// RestartSeq rises each time the owner asks for one restart.
	RestartSeq int64 `json:"restart_seq"`
}

func decodeRelease(raw json.RawMessage) (release, error) {
	r, err := protocol.DecodeStrict[release](raw, "xray release",
		"xray_version", "xray_sha256", "geodata_version", "geoip_sha256", "geosite_sha256", "restart_seq")
	if err != nil || !xrayNumber.MatchString(r.XrayVersion) || !releaseTag.MatchString(r.GeodataVersion) ||
		!sha256Hex.MatchString(r.XraySHA256) || !sha256Hex.MatchString(r.GeoIPSHA256) || !sha256Hex.MatchString(r.GeoSiteSHA256) ||
		r.RestartSeq < 0 || r.RestartSeq > maxSafeInt {
		return release{}, errTarget
	}
	return r, nil
}

// canonical spells a JSON value one way, so that equal contents compare equal.
func canonical(raw json.RawMessage) json.RawMessage {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return raw
	}
	out, _ := json.Marshal(value)
	return out
}
