// Package listeners reads which ports programs on this host listen on, and
// which program holds one, from proc.
package listeners

import (
	"encoding/hex"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Socket is a listening TCP socket or an unconnected UDP one.
type Socket struct {
	// Protocol is "tcp" or "udp".
	Protocol string
	Address  netip.Addr
	Port     int
	Inode    string
}

// Read lists the sockets of the network namespace proc shows.
func Read(proc string) ([]Socket, error) {
	var sockets []Socket
	for _, source := range []struct{ file, protocol, state string }{
		{"net/tcp", "tcp", "0A"}, {"net/tcp6", "tcp", "0A"}, {"net/udp", "udp", "07"}, {"net/udp6", "udp", "07"},
	} {
		data, err := os.ReadFile(filepath.Join(proc, source.file))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return sockets, err
		}
		for _, line := range strings.Split(string(data), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) < 10 || fields[3] != source.state {
				continue
			}
			if address, port, ok := parseLocal(fields[1]); ok {
				sockets = append(sockets, Socket{Protocol: source.protocol, Address: address, Port: port, Inode: fields[9]})
			}
		}
	}
	return sockets, nil
}

// parseLocal reads "ADDRESS:PORT" in /proc/net form: the address is in host
// byte order per 32-bit word.
func parseLocal(text string) (netip.Addr, int, bool) {
	hexAddress, hexPort, found := strings.Cut(text, ":")
	raw, err := hex.DecodeString(hexAddress)
	port, perr := strconv.ParseUint(hexPort, 16, 16)
	if !found || err != nil || perr != nil || (len(raw) != 4 && len(raw) != 16) {
		return netip.Addr{}, 0, false
	}
	for word := 0; word < len(raw); word += 4 {
		slices.Reverse(raw[word : word+4])
	}
	address, _ := netip.AddrFromSlice(raw)
	return address.Unmap(), int(port), true
}

// Inodes are the sockets a process holds.
func Inodes(proc string, pid int) map[string]bool {
	held := map[string]bool{}
	dir := filepath.Join(proc, strconv.Itoa(pid), "fd")
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		link, err := os.Readlink(filepath.Join(dir, entry.Name()))
		if inode, found := strings.CutPrefix(link, "socket:["); err == nil && found {
			held[strings.TrimSuffix(inode, "]")] = true
		}
	}
	return held
}

// Processes are the running processes by ID, with their command names.
func Processes(proc string) map[int]string {
	found := map[int]string{}
	entries, _ := os.ReadDir(proc)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if comm, err := os.ReadFile(filepath.Join(proc, entry.Name(), "comm")); err == nil {
			found[pid] = strings.TrimSpace(string(comm))
		}
	}
	return found
}
