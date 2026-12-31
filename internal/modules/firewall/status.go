package firewall

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/akastrmix/akastr-agent/internal/listeners"
	"github.com/akastrmix/akastr-agent/internal/module"
)

const (
	// KindStatus reports the node's firewall facts whenever the module is on,
	// including in mode off, so Cloud previews with the real ports.
	KindStatus       = "firewall.status"
	statusInterval   = time.Minute
	maxListening     = 256
	maxSSHPorts      = 16
	maxForeignTables = 32
)

type statusData struct {
	Mode          string         `json:"mode"`
	SSHPorts      []int          `json:"ssh_ports"`
	PanelPort     *int           `json:"panel_port"`
	Listening     []listening    `json:"listening"`
	Conntrack     *conntrackUse  `json:"conntrack"`
	Hits          hits           `json:"hits"`
	Domains       []domainStatus `json:"domains"`
	ForeignTables []string       `json:"foreign_tables"`
}

type listening struct {
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
}

type conntrackUse struct {
	Count int64 `json:"count"`
	Max   int64 `json:"max"`
}

type hits struct {
	Final     []finalHit   `json:"final"`
	Ceiling   []ceilingHit `json:"ceiling"`
	Truncated bool         `json:"truncated"`
}

// finalHit is what the default caught: a port for TCP and UDP, a message type
// for ICMP, the protocol alone otherwise.
type finalHit struct {
	Protocol string `json:"protocol"`
	Port     *int   `json:"port,omitempty"`
	Type     *int   `json:"type,omitempty"`
	Packets  int64  `json:"packets"`
}

type ceilingHit struct {
	Source   string `json:"source"`
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
	Packets  int64  `json:"packets"`
}

type domainStatus struct {
	Name       string     `json:"name"`
	Addresses  []string   `json:"addresses"`
	ResolvedAt *time.Time `json:"resolved_at"`
	Failed     bool       `json:"failed"`
}

// NewStatus sends firewall.status for f each minute; panelPort is the 3x-ui
// panel's port when the node runs xui.
func NewStatus(f *Firewall, panelPort *int) *module.Latest {
	s := &status{firewall: f, system: newSystem(""), panelPort: panelPort}
	return module.NewLatest(KindStatus, statusInterval, s.sample)
}

// status reads what firewall.status says.
type status struct {
	firewall  *Firewall
	system    *system
	panelPort *int
}

func (s *status) sample(ctx context.Context) ([]byte, error) {
	data, err := s.read(ctx)
	if err != nil {
		slog.Warn("firewall status unavailable", "error", err.Error())
		return nil, err
	}
	return json.Marshal(data)
}

// read fails when nft does not say what is installed: any mode would be a
// guess, and off would tell the owner the node is unprotected.
func (s *status) read(ctx context.Context) (statusData, error) {
	// Ahead of the time limit: it waits for lookups under way, which can be slow.
	domains := s.firewall.domains()
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	data := statusData{
		Mode: modeOff, SSHPorts: []int{}, PanelPort: s.panelPort, Listening: []listening{},
		Hits:    hits{Final: []finalHit{}, Ceiling: []ceilingHit{}},
		Domains: domains, ForeignTables: []string{},
	}
	sockets, err := listeners.Read(s.system.proc)
	if err != nil {
		slog.Warn("listening sockets unreadable", "error", err.Error())
	}
	data.Listening, data.SSHPorts = listeningPorts(sockets), sshPorts(s.system.proc, sockets)
	count, countOK := s.system.conntrackCount()
	limit, limitOK := s.system.conntrackMax()
	if countOK && limitOK {
		data.Conntrack = &conntrackUse{Count: count, Max: limit}
	}
	if toolMissing() || !nftablesLoaded() {
		return data, nil
	}
	tables, err := s.system.tables(ctx)
	if err != nil {
		return statusData{}, err
	}
	present := false
	for _, t := range tables {
		if t == [2]string{"inet", Table} {
			present = true
		} else if len(data.ForeignTables) < maxForeignTables {
			data.ForeignTables = append(data.ForeignTables, t[0]+" "+t[1])
		}
	}
	slices.Sort(data.ForeignTables)
	if !present {
		return data, nil
	}
	installed, err := s.system.installed(ctx)
	if err != nil {
		return statusData{}, err
	}
	if mode, _, ok := parseMarker(installed); ok {
		data.Mode = mode
	}
	// A table in mode off only forwards: there is nothing recorded.
	if data.Mode != modeOff {
		data.Hits = s.readHits(ctx)
	}
	return data, nil
}

func (s *status) readHits(ctx context.Context) hits {
	result := hits{Final: []finalHit{}, Ceiling: []ceilingHit{}}
	for _, name := range slices.Sorted(maps.Keys(hitSizes)) {
		out, err := s.system.run(ctx, "", "-j", "-n", "list", "set", "inet", Table, name)
		if err != nil {
			continue
		}
		elements, size := setElements(out)
		result.Truncated = result.Truncated || (size > 0 && len(elements) >= size)
		for _, e := range elements {
			switch name {
			case hitFinal:
				if len(e.values) == 2 {
					port := intOf(e.values[1])
					result.Final = append(result.Final, finalHit{Protocol: protocolName(e.values[0]), Port: &port, Packets: e.packets})
				}
			case hitICMP4, hitICMP6:
				if len(e.values) == 1 {
					kind, protocol := intOf(e.values[0]), "icmp"
					if name == hitICMP6 {
						protocol = "icmpv6"
					}
					result.Final = append(result.Final, finalHit{Protocol: protocol, Type: &kind, Packets: e.packets})
				}
			case hitProtocol:
				if len(e.values) == 1 {
					result.Final = append(result.Final, finalHit{Protocol: protocolName(e.values[0]), Packets: e.packets})
				}
			case hitCeiling4, hitCeiling6:
				var source string
				if len(e.values) == 3 && json.Unmarshal(e.values[0], &source) == nil {
					result.Ceiling = append(result.Ceiling, ceilingHit{
						Source: source, Protocol: protocolName(e.values[1]), Port: intOf(e.values[2]), Packets: e.packets,
					})
				}
			}
		}
	}
	slices.SortFunc(result.Final, func(a, b finalHit) int {
		return cmp.Or(cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(deref(a.Port), deref(b.Port)), cmp.Compare(deref(a.Type), deref(b.Type)))
	})
	slices.SortFunc(result.Ceiling, func(a, b ceilingHit) int {
		return cmp.Or(cmp.Compare(a.Source, b.Source), cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.Port, b.Port))
	})
	return result
}

func deref(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

type element struct {
	values  []json.RawMessage
	packets int64
}

// setElements reads `nft -j -n list set`: each element is a value or a
// concatenation, with its counter.
func setElements(out []byte) ([]element, int) {
	var listing struct {
		Nftables []struct {
			Set *struct {
				Size int               `json:"size"`
				Elem []json.RawMessage `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}
	if json.Unmarshal(out, &listing) != nil {
		return nil, 0
	}
	var elements []element
	size := 0
	for _, item := range listing.Nftables {
		if item.Set == nil {
			continue
		}
		size = item.Set.Size
		for _, raw := range item.Set.Elem {
			var wrapped struct {
				Elem *struct {
					Val     json.RawMessage `json:"val"`
					Counter *struct {
						Packets int64 `json:"packets"`
					} `json:"counter"`
				} `json:"elem"`
			}
			if json.Unmarshal(raw, &wrapped) != nil || wrapped.Elem == nil || wrapped.Elem.Counter == nil {
				continue
			}
			var concat struct {
				Concat []json.RawMessage `json:"concat"`
			}
			values := []json.RawMessage{wrapped.Elem.Val}
			if json.Unmarshal(wrapped.Elem.Val, &concat) == nil && concat.Concat != nil {
				values = concat.Concat
			}
			elements = append(elements, element{values: values, packets: wrapped.Elem.Counter.Packets})
		}
	}
	return elements, size
}

func intOf(raw json.RawMessage) int {
	value, _ := strconv.Atoi(string(raw))
	return value
}

// protocolName names the protocols the module reports by name; any other is
// its number.
func protocolName(raw json.RawMessage) string {
	switch number := intOf(raw); number {
	case 6:
		return "tcp"
	case 17:
		return "udp"
	case 1:
		return "icmp"
	case 58:
		return "icmpv6"
	default:
		return strconv.Itoa(number)
	}
}

// dhcpClientPorts are where DHCP clients listen for their server's answers;
// the rules let those in already, so they are not services to decide on.
var dhcpClientPorts = map[int]bool{68: true, 546: true}

// onLink is a socket bound to a loopback or link-local address, which nothing
// beyond this host or its own link can reach.
func onLink(s listeners.Socket) bool {
	return s.Address.IsLoopback() || s.Address.IsLinkLocalUnicast()
}

func listeningPorts(sockets []listeners.Socket) []listening {
	seen := map[listening]bool{}
	result := []listening{}
	for _, s := range sockets {
		entry := listening{Protocol: s.Protocol, Port: s.Port}
		if onLink(s) || s.Port == 0 || seen[entry] || (s.Protocol == "udp" && dhcpClientPorts[s.Port]) {
			continue
		}
		seen[entry] = true
		result = append(result, entry)
	}
	slices.SortFunc(result, func(a, b listening) int {
		return cmp.Or(cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.Port, b.Port))
	})
	if len(result) > maxListening {
		result = result[:maxListening]
	}
	return result
}

// sshPorts are the TCP ports sshd itself listens on beyond loopback and link
// addresses; an sshd started by a socket unit is not recognized and gives none.
func sshPorts(proc string, sockets []listeners.Socket) []int {
	owned := map[string]bool{}
	for pid, name := range listeners.Processes(proc) {
		if name == "sshd" {
			maps.Copy(owned, listeners.Inodes(proc, pid))
		}
	}
	ports := []int{}
	for _, s := range sockets {
		if s.Protocol == "tcp" && !onLink(s) && owned[s.Inode] && !slices.Contains(ports, s.Port) && len(ports) < maxSSHPorts {
			ports = append(ports, s.Port)
		}
	}
	slices.Sort(ports)
	return ports
}
