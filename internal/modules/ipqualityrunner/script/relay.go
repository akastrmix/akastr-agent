package script

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/akastrmix/akastr-agent/internal/netpolicy"
	xproxy "golang.org/x/net/proxy"
)

type socksRelay struct {
	listener net.Listener
	cancel   context.CancelFunc
	wait     sync.WaitGroup
}

// startSOCKSRelay listens for the script on a random local port and connects
// its requests through upstream, the target's SOCKS5 proxy.
func startSOCKSRelay(parent context.Context, upstream netip.AddrPort, credentials Profile) (*socksRelay, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen local SOCKS relay: %w", err)
	}
	ctx, cancel := context.WithCancel(parent)
	relay := &socksRelay{listener: listener, cancel: cancel}
	relay.wait.Add(1)
	go func() {
		defer relay.wait.Done()
		for {
			connection, acceptError := listener.Accept()
			if acceptError != nil {
				return
			}
			relay.wait.Add(1)
			go func() {
				defer relay.wait.Done()
				defer connection.Close()
				_ = relayConnection(ctx, connection, upstream, credentials)
			}()
		}
	}()
	return relay, nil
}

func (r *socksRelay) URL() string {
	return "socks5://" + r.listener.Addr().String()
}

func (r *socksRelay) Close() {
	r.cancel()
	_ = r.listener.Close()
	r.wait.Wait()
}

func relayConnection(ctx context.Context, client net.Conn, upstream netip.AddrPort, credentials Profile) error {
	_ = client.SetDeadline(time.Now().Add(30 * time.Second))
	header := make([]byte, 2)
	if _, err := io.ReadFull(client, header); err != nil || header[0] != 5 || header[1] == 0 {
		return errors.New("invalid SOCKS greeting")
	}
	methods := make([]byte, int(header[1]))
	if _, err := io.ReadFull(client, methods); err != nil {
		return err
	}
	noAuth := false
	for _, method := range methods {
		if method == 0 {
			noAuth = true
		}
	}
	if !noAuth {
		_, _ = client.Write([]byte{5, 0xff})
		return errors.New("local SOCKS client did not offer no-auth")
	}
	if _, err := client.Write([]byte{5, 0}); err != nil {
		return err
	}
	request := make([]byte, 4)
	if _, err := io.ReadFull(client, request); err != nil || request[0] != 5 || request[1] != 1 || request[2] != 0 {
		return errors.New("invalid SOCKS connect request")
	}
	destination, err := readSOCKSDestination(client, request[3])
	if err != nil {
		_, _ = client.Write(refused)
		return err
	}
	// The script must not reach the target's own services through its proxy:
	// neither on loopback or private addresses nor on the target's IPv4.
	if address := destination.Addr(); address == upstream.Addr() ||
		!netpolicy.IsPublicIPv4(address) && !netpolicy.IsPublicIPv6(address) {
		_, _ = client.Write(refused)
		return errors.New("SOCKS destination is not a public address other than the target's")
	}
	base := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	dialer, err := xproxy.SOCKS5("tcp", upstream.String(), &xproxy.Auth{
		User: credentials.Username, Password: credentials.Password,
	}, base)
	if err != nil {
		return err
	}
	contextDialer, ok := dialer.(xproxy.ContextDialer)
	if !ok {
		return errors.New("upstream SOCKS dialer has no context support")
	}
	upstreamConnection, err := contextDialer.DialContext(ctx, "tcp", destination.String())
	if err != nil {
		_, _ = client.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0})
		return err
	}
	defer upstreamConnection.Close()
	if _, err := client.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
		return err
	}
	_ = client.SetDeadline(time.Time{})
	copyDone := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(upstreamConnection, client); copyDone <- struct{}{} }()
	go func() { _, _ = io.Copy(client, upstreamConnection); copyDone <- struct{}{} }()
	select {
	case <-ctx.Done():
	case <-copyDone:
	}
	return nil
}

// refused is the SOCKS5 reply "connection not allowed by ruleset".
var refused = []byte{5, 2, 0, 1, 0, 0, 0, 0, 0, 0}

// readSOCKSDestination reads an IPv4 or IPv6 destination and its port. curl
// resolves names itself (socks5://), so a name is refused, never passed on.
func readSOCKSDestination(reader io.Reader, addressType byte) (netip.AddrPort, error) {
	var size int
	switch addressType {
	case 1:
		size = 4
	case 4:
		size = 16
	default:
		return netip.AddrPort{}, errors.New("SOCKS destination is not an IP address")
	}
	value := make([]byte, size+2)
	if _, err := io.ReadFull(reader, value); err != nil {
		return netip.AddrPort{}, err
	}
	address, _ := netip.AddrFromSlice(value[:size])
	return netip.AddrPortFrom(address.Unmap(), binary.BigEndian.Uint16(value[size:])), nil
}
