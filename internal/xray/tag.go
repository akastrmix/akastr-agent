package xray

import (
	"regexp"
	"strconv"
)

// InboundTag names an inbound of the Xray the Agent runs. The tag alone says
// which port an access log line came in on and how clients reach it, and the
// same tag always stands for the same inbound: Digest covers everything in it
// but the accounts.
type InboundTag struct {
	// ID is Cloud's ID of the inbound.
	ID       string
	Port     uint16
	TCP, UDP bool
	Digest   string
}

var inboundTag = regexp.MustCompile(`^([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}):([0-9]{1,5}):(t?)(u?):([0-9a-f]{8})$`)

func (t InboundTag) String() string {
	networks := ""
	if t.TCP {
		networks += "t"
	}
	if t.UDP {
		networks += "u"
	}
	return t.ID + ":" + strconv.Itoa(int(t.Port)) + ":" + networks + ":" + t.Digest
}

// ParseInboundTag reads a tag String wrote.
func ParseInboundTag(tag string) (InboundTag, bool) {
	m := inboundTag.FindStringSubmatch(tag)
	if m == nil {
		return InboundTag{}, false
	}
	port, err := strconv.ParseUint(m[2], 10, 16)
	if err != nil || port == 0 {
		return InboundTag{}, false
	}
	return InboundTag{ID: m[1], Port: uint16(port), TCP: m[3] != "", UDP: m[4] != "", Digest: m[5]}, true
}
