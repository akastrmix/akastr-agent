// Package xui keeps the Cloud-owned clients of the local 3x-ui panel in their
// target state, reports the panel's inbounds with those clients' traffic, and
// sends Cloud a backup of what only the panel holds.
// Cloud owns a client exactly when its email starts with ak-; the module never
// creates or edits an inbound and never touches any other client.
package xui

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/akastrmix/akastr-agent/internal/protocol"
	"github.com/akastrmix/akastr-agent/internal/xray"
)

const (
	Name = "xui"
	// KindSnapshot reports the panel's inbounds, the owned clients' traffic
	// and connections, and whether Xray counts Vision downloads as they flow.
	KindSnapshot = "xui.snapshot"
	// KindBackup reports the inbounds with their private keys and the Xray
	// template, without what Cloud manages in them.
	KindBackup  = "xui.backup"
	ownedPrefix = "ak-"
	visionFlow  = "xtls-rprx-vision"
	maxSafeInt  = 1<<53 - 1
	maxComment  = 200
)

// settings is the part of an inbound's settings the module reads.
type settings struct {
	Clients []map[string]any `json:"clients"`
	Method  string           `json:"method"`
}

type Config struct {
	PanelURL string `json:"panel_url"`
	Username string `json:"username"`
	Password string `json:"password"`
}

func ParseConfig(raw json.RawMessage) (Config, error) {
	c, err := protocol.DecodeStrict[Config](raw, Name, "panel_url", "username", "password")
	if err != nil {
		return c, err
	}
	u, err := url.Parse(c.PanelURL)
	if err != nil || len(c.PanelURL) > 2048 || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return c, errors.New("xui panel_url must be an absolute loopback HTTP URL")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err != nil || !ip.IsLoopback() {
		return c, errors.New("xui panel_url requires a literal loopback address")
	}
	if c.Username == "" || len(c.Username) > 128 || c.Password == "" || len(c.Password) > 1024 || strings.ContainsAny(c.Username+c.Password, "\x00\r\n") {
		return c, errors.New("xui login is invalid")
	}
	return c, nil
}

// PanelPort is the port the panel URL connects to.
func (c Config) PanelPort() *int {
	u, err := url.Parse(c.PanelURL)
	if err != nil {
		return nil
	}
	port, err := strconv.Atoi(u.Port())
	if u.Port() == "" {
		port, err = map[string]int{"http": 80, "https": 443}[u.Scheme], nil
	}
	if err != nil || port < 1 || port > 65535 {
		return nil
	}
	return &port
}

// Target is what Cloud wants in one inbound, keyed by the inbound's panel id:
// exactly these owned clients. Expiry stays with Cloud, which disables a
// client instead; the panel enforces only the traffic limit.
type Target struct {
	Clients []Client `json:"clients"`
}

type Client struct {
	Email      string `json:"email"`
	Credential string `json:"credential"`
	Flow       string `json:"flow"`
	Enable     bool   `json:"enable"`
	TotalBytes int64  `json:"total_bytes"`
	// ResetSeq rises each time Cloud wants the client's traffic cleared once.
	ResetSeq int64 `json:"reset_seq"`
	// Comment names the client's owner in the panel; it never reaches Xray.
	Comment string `json:"comment"`
}

type targetDocument struct {
	Clients []json.RawMessage `json:"clients"`
}

func decodeTarget(key string, raw json.RawMessage) (int, Target, error) {
	id, err := strconv.Atoi(key)
	if err != nil || id < 1 || strconv.Itoa(id) != key {
		return 0, Target{}, errors.New("xui target key must be a panel inbound id")
	}
	outer, err := protocol.DecodeStrict[targetDocument](raw, "xui target", "clients")
	if err != nil || outer.Clients == nil {
		return 0, Target{}, errors.New("xui target is invalid")
	}
	target := Target{Clients: make([]Client, 0, len(outer.Clients))}
	emails, credentials := map[string]bool{}, map[string]bool{}
	for _, item := range outer.Clients {
		// Every field is required: a missing limit must not read as unlimited.
		c, err := protocol.DecodeStrict[Client](item, "xui target client",
			"email", "credential", "flow", "enable", "total_bytes", "reset_seq", "comment")
		if err != nil || !xray.Owned(c.Email) || emails[c.Email] || credentials[c.Credential] ||
			len(c.Credential) < 16 || len(c.Credential) > 256 || strings.ContainsAny(c.Credential, "\x00\r\n\"") ||
			(c.Flow != "" && c.Flow != visionFlow) ||
			c.TotalBytes < 0 || c.TotalBytes > maxSafeInt || c.ResetSeq < 0 || c.ResetSeq > maxSafeInt ||
			!validComment(c.Comment) {
			return 0, Target{}, errors.New("xui target client is invalid")
		}
		emails[c.Email], credentials[c.Credential] = true, true
		target.Clients = append(target.Clients, c)
	}
	return id, target, nil
}

// validComment accepts one line of at most maxComment characters.
func validComment(s string) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= maxComment &&
		strings.IndexFunc(s, unicode.IsControl) < 0
}

// credentialField names the client field that holds the secret, which the
// panel also uses to address the client, except Shadowsocks (by email).
func credentialField(proto string) string {
	switch proto {
	case "trojan", "shadowsocks":
		return "password"
	case "hysteria", "hysteria2":
		return "auth"
	default:
		return "id"
	}
}

func ss2022(proto, method string) bool {
	return proto == "shadowsocks" && strings.HasPrefix(method, "2022-")
}

// compatible rejects a target whose credentials the inbound cannot use, which
// means the inbound was changed in the panel after Cloud read it.
func compatible(proto, method string, target Target) error {
	for _, c := range target.Clients {
		if c.Flow != "" && proto != "vless" {
			return errors.New("xui_inbound_changed")
		}
		switch {
		case proto == "vless":
			if !protocol.ValidUUID(c.Credential) {
				return errors.New("xui_inbound_changed")
			}
		case ss2022(proto, method):
			size := 32
			if method == "2022-blake3-aes-128-gcm" {
				size = 16
			}
			key, err := base64.StdEncoding.DecodeString(c.Credential)
			if err != nil || len(key) != size {
				return errors.New("xui_inbound_changed")
			}
		case proto == "hysteria" || proto == "hysteria2":
		default:
			return errors.New("xui_inbound_changed")
		}
	}
	return nil
}
