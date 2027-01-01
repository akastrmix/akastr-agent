package xray

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/akastrmix/akastr-agent/internal/layout"
	xrayuser "github.com/akastrmix/akastr-agent/internal/xray"
)

// The configuration is written whole from the targets and the fixed settings.
// What the hot update changes has tags that stand for the contents: the same
// tag in the running Xray means the same inbound (its accounts aside),
// forward, outbound or rule table, so comparing tags is enough. The last
// configuration written is read back into the same parts, which is how the
// Agent knows after a restart what routing and forwards worked last.

const (
	forwardPrefix = "ak-f-"
	rulePrefix    = "ak-r-"
	ownedPrefix   = "ak-o-"
	tunnelPrefix  = "ak-t-"
	// defaultRule ends the tag of the last rule, which sends what no other
	// one matched to the default outbound. Xray would use its first outbound
	// for that, which it can only change by restarting.
	defaultRule = "default"
)

// settings are the parts of a configuration that targets decide.
type settings struct {
	// inbounds are those Xray listens on, by Cloud's ID.
	inbounds map[string]inbound
	routing  routingTarget
	forwards []forward
}

// document is an Xray configuration as the Agent writes it.
type document struct {
	Log         logSettings   `json:"log"`
	API         apiSettings   `json:"api"`
	Stats       struct{}      `json:"stats"`
	Policy      policy        `json:"policy"`
	Observatory observatory   `json:"observatory"`
	Inbounds    []inbound     `json:"inbounds"`
	Outbounds   []xrayObject  `json:"outbounds"`
	Routing     routingObject `json:"routing"`
}

type xrayObject = json.RawMessage

type logSettings struct {
	Level string `json:"loglevel"`
	// Access is the access log's path; everything else goes to the journal.
	Access string `json:"access,omitempty"`
}

type apiSettings struct {
	Tag      string   `json:"tag"`
	Listen   string   `json:"listen"`
	Services []string `json:"services"`
}

type policy struct {
	Levels map[string]policyLevel `json:"levels"`
}

type policyLevel struct {
	UserUplink   bool `json:"statsUserUplink"`
	UserDownlink bool `json:"statsUserDownlink"`
}

type observatory struct {
	Subjects []string `json:"subjectSelector"`
	URL      string   `json:"probeURL"`
	Interval string   `json:"probeInterval"`
	// Concurrent probes every outbound each interval; without it Xray probes
	// one outbound an interval.
	Concurrent bool `json:"enableConcurrency"`
}

type routingObject struct {
	DomainStrategy string     `json:"domainStrategy"`
	Rules          []xrayRule `json:"rules"`
}

// inbound is one Xray inbound: Cloud's, or the tunnel of a forward.
type inbound struct {
	Tag      string          `json:"tag"`
	Port     int             `json:"port"`
	Protocol string          `json:"protocol"`
	Settings inboundSettings `json:"settings"`
	Stream   *stream         `json:"streamSettings,omitempty"`
	Sniffing *sniffing       `json:"sniffing,omitempty"`
}

type inboundSettings struct {
	Decryption string   `json:"decryption,omitempty"`
	Method     string   `json:"method,omitempty"`
	Password   string   `json:"password,omitempty"`
	Network    string   `json:"network,omitempty"`
	Clients    []client `json:"clients,omitempty"`
	Auth       string   `json:"auth,omitempty"`
	Accounts   []login  `json:"accounts,omitempty"`
	Address    string   `json:"address,omitempty"`
	ToPort     int      `json:"port,omitempty"`
}

type client struct {
	Email    string   `json:"email"`
	ID       string   `json:"id,omitempty"`
	Password string   `json:"password,omitempty"`
	Flow     string   `json:"flow,omitempty"`
	Reverse  *reverse `json:"reverse,omitempty"`
}

type reverse struct {
	Tag string `json:"tag"`
}

type login struct {
	Username string `json:"user"`
	Password string `json:"pass"`
}

type stream struct {
	Network  string   `json:"network"`
	Security string   `json:"security,omitempty"`
	Reality  *reality `json:"realitySettings,omitempty"`
	Socket   socket   `json:"sockopt"`
}

// socket has the kernel ask a silent client whether it is still there: after
// a minute, then every half minute. Xray switches that off for what it accepts
// unless told otherwise, and connections whose client vanished pile up.
type socket struct {
	KeepAliveIdle     int `json:"tcpKeepAliveIdle"`
	KeepAliveInterval int `json:"tcpKeepAliveInterval"`
}

var keepAlive = socket{KeepAliveIdle: 60, KeepAliveInterval: 30}

type reality struct {
	Target      string   `json:"target"`
	ServerNames []string `json:"serverNames"`
	PrivateKey  string   `json:"privateKey"`
	ShortIDs    []string `json:"shortIds"`
}

type sniffing struct {
	Enabled   bool     `json:"enabled"`
	Override  []string `json:"destOverride"`
	RouteOnly bool     `json:"routeOnly"`
}

type xrayRule struct {
	RuleTag     string   `json:"ruleTag"`
	InboundTag  []string `json:"inboundTag,omitempty"`
	User        []string `json:"user,omitempty"`
	SourceIP    []string `json:"sourceIP,omitempty"`
	Domain      []string `json:"domain,omitempty"`
	IP          []string `json:"ip,omitempty"`
	Port        string   `json:"port,omitempty"`
	Network     string   `json:"network,omitempty"`
	Protocol    []string `json:"protocol,omitempty"`
	OutboundTag string   `json:"outboundTag"`
}

// same compares two accounts by everything Xray keeps of them.
func (c client) same(o client) bool {
	return c.Email == o.Email && strings.EqualFold(c.ID, o.ID) && c.Password == o.Password && c.Flow == o.Flow && c.reverseTag() == o.reverseTag()
}

func (c client) reverseTag() string {
	if c.Reverse == nil {
		return ""
	}
	return c.Reverse.Tag
}

// hasAccounts reports whether accounts come and go one by one in the running
// Xray. In mixed, changing the login is changing the inbound.
func (i inbound) hasAccounts() bool { return i.Protocol == "vless" || i.Protocol == "shadowsocks" }

// with is the inbound with only these accounts.
func (i inbound) with(clients []client) inbound {
	i.Settings.Clients = clients
	return i
}

// newInbound writes a target as Xray takes it. listens is false for one that
// must not listen: paused, not wanted, or Shadowsocks 2022 with no enabled
// account, which Xray would serve to anyone who knows the inbound's own
// password, and every customer's link holds that.
func newInbound(t inboundTarget) (i inbound, listens bool) {
	if t.Kind == "" || !t.Enabled {
		return inbound{}, false
	}
	i = inbound{Port: t.Port}
	tcp, udp := true, false
	sniff := &sniffing{Enabled: true, Override: []string{"http", "tls", "quic"}, RouteOnly: true}
	var clients []client
	for _, u := range t.Users {
		if !u.Enabled {
			continue
		}
		c := client{Email: u.Email, Flow: u.Flow}
		if t.Kind == kindReality {
			c.ID = strings.ToLower(u.Credential)
		} else {
			c.Password = u.Credential
		}
		if u.ReverseTag != "" {
			c.Reverse = &reverse{u.ReverseTag}
		}
		clients = append(clients, c)
	}
	slices.SortFunc(clients, func(a, b client) int { return cmp.Compare(a.Email, b.Email) })
	switch t.Kind {
	case kindReality:
		i.Protocol, i.Sniffing = "vless", sniff
		i.Settings = inboundSettings{Decryption: "none"}
		i.Stream = &stream{Network: "raw", Security: "reality", Reality: &reality{
			Target: t.Settings.Target, ServerNames: t.Settings.ServerNames, PrivateKey: t.Settings.PrivateKey, ShortIDs: t.Settings.ShortIDs}, Socket: keepAlive}
	case kindSS2022:
		if len(clients) == 0 {
			return inbound{}, false
		}
		i.Protocol, i.Sniffing = "shadowsocks", sniff
		i.Settings = inboundSettings{Method: t.Settings.Method, Password: t.Settings.Password, Network: t.Settings.Network}
		i.Stream = &stream{Network: "raw", Socket: keepAlive}
		tcp, udp = strings.Contains(t.Settings.Network, "tcp"), strings.Contains(t.Settings.Network, "udp")
	case kindMixed:
		i.Protocol = "mixed"
		i.Settings = inboundSettings{Auth: "password", Accounts: []login{{t.Settings.Username, t.Settings.Password}}}
	}
	i.Tag = xrayuser.InboundTag{ID: t.ID, Port: uint16(t.Port), TCP: tcp, UDP: udp, Digest: digest(i)}.String()
	return i.with(clients), true
}

func newForward(f forward) inbound {
	return inbound{
		Tag: forwardPrefix + f.Protocol + "-" + strconv.Itoa(f.Port) + "-" + digest(f), Port: f.Port, Protocol: "tunnel",
		Settings: inboundSettings{Address: f.To, ToPort: f.ToPort, Network: f.Protocol},
	}
}

func digest(value any) string {
	raw, _ := json.Marshal(value)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:4])
}

// rules is the whole rule table: forwards go straight out ahead of Cloud's
// rules, and what none of those matched goes to the default outbound.
func (s settings) rules() []xrayRule {
	table := []xrayRule{}
	if len(s.forwards) > 0 {
		r := xrayRule{OutboundTag: direct}
		for _, f := range s.forwards {
			r.InboundTag = append(r.InboundTag, newForward(f).Tag)
		}
		r.RuleTag = forwardPrefix + digest(r)
		table = append(table, r)
	}
	var cloud []xrayRule
	for _, r := range s.routing.Rules {
		var inbounds []string
		for _, id := range r.Inbounds {
			// One that does not listen is named by its ID: nothing carries
			// that tag, and without the condition the rule would match all.
			tag := id
			if i, found := s.inbounds[id]; found {
				tag = i.Tag
			}
			inbounds = append(inbounds, tag)
		}
		cloud = append(cloud, xrayRule{InboundTag: inbounds, User: r.Users, SourceIP: r.Sources, Domain: r.Domains, IP: r.IPs,
			Port: r.Ports, Network: r.Networks, Protocol: r.Protocols, OutboundTag: r.Outbound})
	}
	cloud = append(cloud, xrayRule{Network: "tcp,udp", OutboundTag: s.routing.Default})
	prefix := rulePrefix + digest(cloud) + "-"
	for i := range cloud {
		cloud[i].RuleTag = prefix + strconv.Itoa(i+1)
	}
	cloud[len(cloud)-1].RuleTag = prefix + defaultRule
	return append(table, cloud...)
}

var fixedOutbounds = []xrayObject{
	// Newer releases try a name's IPv6 addresses first when nothing is set.
	xrayObject(`{"tag":"direct","protocol":"freedom","streamSettings":{"sockopt":{"domainStrategy":"UseIPv4v6"}}}`),
	xrayObject(`{"tag":"blocked","protocol":"blackhole"}`),
}

// document writes the configuration.
func (s settings) document(paths layout.Xray) document {
	d := document{
		Log: logSettings{Level: "warning", Access: paths.AccessLog()},
		API: apiSettings{Tag: "api", Listen: paths.APISocket() + ",0600",
			Services: []string{"HandlerService", "RoutingService", "StatsService", "LoggerService", "ObservatoryService"}},
		Policy: policy{Levels: map[string]policyLevel{"0": {UserUplink: true, UserDownlink: true}}},
		Observatory: observatory{Subjects: []string{ownedPrefix, tunnelPrefix},
			URL: "https://www.google.com/generate_204", Interval: "5m", Concurrent: true},
		Inbounds:  []inbound{},
		Outbounds: slices.Clone(fixedOutbounds),
		Routing:   routingObject{DomainStrategy: "AsIs", Rules: s.rules()},
	}
	for _, i := range s.inbounds {
		d.Inbounds = append(d.Inbounds, i)
	}
	slices.SortFunc(d.Inbounds, func(a, b inbound) int { return cmp.Compare(a.Tag, b.Tag) })
	for _, f := range s.forwards {
		d.Inbounds = append(d.Inbounds, newForward(f))
	}
	for _, o := range s.routing.Outbounds {
		d.Outbounds = append(d.Outbounds, taggedOutbound(o))
	}
	return d
}

func taggedOutbound(o outbound) xrayObject {
	var config map[string]json.RawMessage
	_ = json.Unmarshal(o.Config, &config)
	config["tag"], _ = json.Marshal(o.Tag)
	raw, _ := json.Marshal(config)
	return raw
}

func (d document) encode() []byte {
	raw, _ := json.MarshalIndent(d, "", " ")
	return append(raw, '\n')
}

// fixed is what no hot update can change: a running Xray that started with
// other fixed settings must be restarted.
func (d document) fixed() string {
	d.Inbounds, d.Outbounds, d.Routing.Rules = nil, d.Outbounds[:min(len(d.Outbounds), len(fixedOutbounds))], nil
	raw, _ := json.Marshal(d)
	return string(raw)
}

func (d document) blackholes() map[string]bool {
	tags := map[string]bool{}
	for _, raw := range d.Outbounds {
		var o struct {
			Tag      string `json:"tag"`
			Protocol string `json:"protocol"`
		}
		if json.Unmarshal(raw, &o) == nil && o.Protocol == "blackhole" {
			tags[o.Tag] = true
		}
	}
	return tags
}

// forTest is the configuration without its log: testing opens the log files,
// and as root would create them where Xray's own user cannot write.
func (d document) forTest() document {
	d.Log.Access = ""
	return d
}

func decodeDocument(raw []byte) (document, error) {
	var d document
	err := json.Unmarshal(raw, &d)
	return d, err
}

// settings reads back the parts a configuration was written from. Paused
// inbounds and disabled accounts are not in it.
func (d document) settings() (settings, error) {
	s := settings{inbounds: map[string]inbound{}, routing: routingTarget{Outbounds: []outbound{}, Rules: []rule{}}, forwards: []forward{}}
	for _, i := range d.Inbounds {
		if tag, ok := xrayuser.ParseInboundTag(i.Tag); ok {
			s.inbounds[tag.ID] = i
			continue
		}
		if !strings.HasPrefix(i.Tag, forwardPrefix) {
			return settings{}, errors.New("unknown inbound in the stored Xray configuration")
		}
		s.forwards = append(s.forwards, forward{Protocol: i.Settings.Network, Port: i.Port, To: i.Settings.Address, ToPort: i.Settings.ToPort})
	}
	for _, raw := range d.Outbounds {
		var config map[string]json.RawMessage
		var tag string
		if json.Unmarshal(raw, &config) != nil || json.Unmarshal(config["tag"], &tag) != nil {
			return settings{}, errors.New("unknown outbound in the stored Xray configuration")
		}
		if strings.HasPrefix(tag, ownedPrefix) {
			delete(config, "tag")
			rest, _ := json.Marshal(config)
			s.routing.Outbounds = append(s.routing.Outbounds, outbound{Tag: tag, Config: canonical(rest)})
		}
	}
	for _, r := range d.Routing.Rules {
		switch {
		case strings.HasPrefix(r.RuleTag, forwardPrefix):
		case strings.HasSuffix(r.RuleTag, "-"+defaultRule):
			s.routing.Default = r.OutboundTag
		default:
			ids := slices.Clone(r.InboundTag)
			for n, name := range ids {
				if tag, ok := xrayuser.ParseInboundTag(name); ok {
					ids[n] = tag.ID
				}
			}
			s.routing.Rules = append(s.routing.Rules, rule{Inbounds: ids, Users: r.User, Sources: r.SourceIP, Domains: r.Domain, IPs: r.IP,
				Ports: r.Port, Networks: r.Network, Protocols: r.Protocol, Outbound: r.OutboundTag})
		}
	}
	if s.routing.Default == "" {
		return settings{}, errors.New("no default outbound in the stored Xray configuration")
	}
	return s, nil
}

// equal compares two parts by their contents.
func equal(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// listenPort is one port to listen on.
type listenPort struct {
	Protocol string
	Port     int
}

func (p listenPort) String() string {
	return strings.ToUpper(p.Protocol) + " " + strconv.Itoa(p.Port)
}

// ports are the ports each key listens on.
func (s settings) ports() map[string][]listenPort {
	out := map[string][]listenPort{}
	for id, i := range s.inbounds {
		tag, _ := xrayuser.ParseInboundTag(i.Tag)
		if tag.TCP {
			out[inboundPrefix+id] = append(out[inboundPrefix+id], listenPort{"tcp", i.Port})
		}
		if tag.UDP {
			out[inboundPrefix+id] = append(out[inboundPrefix+id], listenPort{"udp", i.Port})
		}
	}
	for _, f := range s.forwards {
		out[keyForwards] = append(out[keyForwards], listenPort{f.Protocol, f.Port})
	}
	return out
}
