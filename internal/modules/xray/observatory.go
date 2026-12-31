package xray

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
)

// observation is the last probe Xray made through an outbound.
type observation struct {
	alive   bool
	delayMS int64
}

const (
	observeMethod = "/xray.core.app.observatory.command.ObservatoryService/GetOutboundStatus"
	maxAnswer     = 4 << 20
)

var errAnswer = errors.New("xray's outbound status is unreadable")

// observations asks Xray how its outbounds did when it probed them last, by
// tag. It is the one call of Xray's api that `xray api` has no command for:
// a gRPC call without arguments, so just HTTP/2 with five bytes in front of
// each message.
func (c cli) observations(ctx context.Context) (map[string]observation, error) {
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	transport := &http.Transport{Protocols: protocols, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", c.paths.APISocket())
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://xray"+observeMethod, bytes.NewReader(make([]byte, 5)))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/grpc")
	request.Header.Set("TE", "trailers")
	response, err := transport.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err != nil {
		return nil, err
	}
	// A call that fails says so in the header, one that worked in the trailer.
	code := response.Header.Get("Grpc-Status") + response.Trailer.Get("Grpc-Status")
	if response.StatusCode != http.StatusOK || code != "0" {
		return nil, fmt.Errorf("xray's outbound status: HTTP %d, gRPC %s", response.StatusCode, code)
	}
	if len(body) < 5 || body[0] != 0 || int(binary.BigEndian.Uint32(body[1:5])) != len(body)-5 {
		return nil, errAnswer
	}
	return decodeObservations(body[5:])
}

// decodeObservations reads GetOutboundStatusResponse: field 1 holds an
// ObservationResult whose field 1 repeats OutboundStatus, with alive (1),
// delay (2) and outbound_tag (4). The error text is left alone: it can name
// the outbound's server.
func decodeObservations(message []byte) (map[string]observation, error) {
	found := map[string]observation{}
	err := eachField(message, func(field, _ uint64, result []byte) error {
		if field != 1 {
			return nil
		}
		return eachField(result, func(field, _ uint64, status []byte) error {
			if field != 1 {
				return nil
			}
			var o observation
			tag := ""
			err := eachField(status, func(field, number uint64, text []byte) error {
				switch field {
				case 1:
					o.alive = number != 0
				case 2:
					o.delayMS = int64(number)
				case 4:
					tag = string(text)
				}
				return nil
			})
			found[tag] = o
			return err
		})
	})
	return found, err
}

// eachField walks a protobuf message: varints come as number, embedded
// messages and strings as content.
func eachField(message []byte, field func(field, number uint64, content []byte) error) error {
	for len(message) > 0 {
		key, n := binary.Uvarint(message)
		if n <= 0 {
			return errAnswer
		}
		message = message[n:]
		var number uint64
		var content []byte
		switch key & 7 {
		case 0:
			if number, n = binary.Uvarint(message); n <= 0 {
				return errAnswer
			}
			message = message[n:]
		case 2:
			size, n := binary.Uvarint(message)
			if n <= 0 || size > uint64(len(message)-n) {
				return errAnswer
			}
			content, message = message[n:n+int(size)], message[n+int(size):]
		case 1, 5:
			size := 8
			if key&7 == 5 {
				size = 4
			}
			if len(message) < size {
				return errAnswer
			}
			message = message[size:]
		default:
			return errAnswer
		}
		if err := field(key>>3, number, content); err != nil {
			return err
		}
	}
	return nil
}
