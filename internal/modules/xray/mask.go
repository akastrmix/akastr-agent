package xray

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

// secretShape is every credential of a fixed form: UUIDs, Shadowsocks 2022
// keys and Reality keys. Xray prints them in some errors, those of accounts
// that are long gone too.
var secretShape = regexp.MustCompile(`[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}|[0-9A-Za-z+/]{22}==|[0-9A-Za-z+/]{43}=|[0-9A-Za-z_-]{43,}`)

// secretFields hold free text: the logins of mixed inbounds and of outbounds.
var secretFields = map[string]bool{
	"user": true, "username": true, "pass": true, "password": true, "id": true, "auth": true, "key": true,
	"privateKey": true, "secretKey": true, "preSharedKey": true, "seed": true, "mldsa65Seed": true,
}

const hidden = "***"

// mask hides in text every password, key and account credential: those of the
// configurations given, and whatever looks like one.
func mask(text string, documents ...document) string {
	if text == "" {
		return ""
	}
	secrets := map[string]bool{}
	for _, d := range documents {
		var value any
		if raw, err := json.Marshal(d); err == nil && json.Unmarshal(raw, &value) == nil {
			collectSecrets(value, secrets)
		}
	}
	list := make([]string, 0, len(secrets))
	for secret := range secrets {
		list = append(list, secret)
	}
	// The longest first: a short one may be part of it.
	slices.SortFunc(list, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b)) })
	for _, secret := range list {
		text = strings.ReplaceAll(text, secret, hidden)
	}
	return secretShape.ReplaceAllString(text, hidden)
}

func collectSecrets(value any, into map[string]bool) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			collectSecrets(item, into)
		}
	case map[string]any:
		for name, item := range v {
			// "auth":"password" is how a login is asked for, not a secret.
			if text, ok := item.(string); ok && secretFields[name] && len(text) >= 4 && !(name == "auth" && text == "password") {
				into[text] = true
			}
			collectSecrets(item, into)
		}
	}
}
