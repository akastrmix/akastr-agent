package xray

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/akastrmix/akastr-agent/internal/protocol"
	"github.com/akastrmix/akastr-agent/internal/xray/ledger"
)

// A new outbound says nothing yet, which must not read as down: Cloud alerts
// on that. A tunnel whose peer never connected has no outbound at all, which
// is down.
func TestOutboundHealth(t *testing.T) {
	n := newNode(t)
	h := NewHealth(n.m)
	var sent []string
	publish := func(r protocol.ReportBody) error {
		sent = append(sent, string(r.Data.(json.RawMessage)))
		return nil
	}
	h.round(t.Context(), publish)
	if len(sent) != 0 {
		t.Fatalf("sent %v while no Xray runs", sent)
	}
	n.expect(map[string]string{inA: realityTarget("443", alice+","+tunnel("ak-t1", "ak-t-peer")),
		keyRouting: `{"default_outbound":"direct","outbounds":[{"tag":"ak-o-up","config":{"protocol":"freedom"}},{"tag":"ak-o-new","config":{"protocol":"freedom"}},{"tag":"ak-o-down","config":{"protocol":"freedom"}}],"rules":[]}`})
	n.probes = map[string]observation{"ak-o-up": {true, 87}, "ak-o-down": {false, 99999999}, "ak-o-gone": {true, 5}}
	h.round(t.Context(), publish)
	n.have.outbounds = append(n.have.outbounds, "ak-t-peer")
	h.round(t.Context(), publish)
	n.probes["ak-t-peer"] = observation{true, 12}
	h.round(t.Context(), publish)
	want := `{"outbounds":[{"tag":"ak-o-down","up":false,"delay_ms":null},{"tag":"ak-o-new","up":null,"delay_ms":null},{"tag":"ak-o-up","up":true,"delay_ms":87},{"tag":"ak-t-peer",`
	if len(sent) != 3 || sent[0] != want+`"up":false,"delay_ms":null}]}` || sent[1] != want+`"up":null,"delay_ms":null}]}` || sent[2] != want+`"up":true,"delay_ms":12}]}` {
		t.Fatalf("sent %s", strings.Join(sent, "\n"))
	}
	n.expect(twoInbounds)
	h.round(t.Context(), publish)
	if sent[3] != `{"outbounds":[]}` {
		t.Fatalf("sent %s", sent[3])
	}
	// A length that runs past the end, as in a cut answer.
	if _, err := decodeObservations([]byte{0x0a, 0x7f, 0x0a}); err == nil {
		t.Fatal("a broken answer was read")
	}
}

// loud is a node whose Xray wrote this.
type loud struct {
	*node
	text string
	err  error
}

func (l loud) output(context.Context, int) (string, error) { return l.text, l.err }

// The owner may paste what this shows anywhere, so no credential may be in it.
func TestLogHidesSecretsAndFitsOneMessage(t *testing.T) {
	n := newNode(t)
	n.expect(map[string]string{inA: realityTarget("443", alice), inB: mixedTarget("1080", "checker", "p@ss word")})
	ask := func(text string, err error) logResult {
		n.m.host = loud{n, text, err}
		result, ok := NewLogQuery(n.m).Answer(t.Context(), json.RawMessage(`{"request_id":"`+testUUID+`"}`)).(logResult)
		if !ok || result.RequestID != testUUID {
			t.Fatalf("answer %+v", result)
		}
		return result
	}
	if got := ask("user "+aliceID+" with "+testKey+"\nsocks checker p@ss word \xff\n", nil); got.Text != "user *** with ***\nsocks *** *** �\n" || got.ErrorCode != "" {
		t.Fatalf("text %q", got.Text)
	}
	if got := ask("", errors.New("no journal")); got.ErrorCode != codeLogUnavailable || got.Text != "" {
		t.Fatalf("answer %+v", got)
	}
	long := ask(strings.Repeat("first\n", 100)+strings.Repeat(strings.Repeat("a > b ", 500)+"\n", 199)+"last\n", nil)
	encoded, err := protocol.Encode(LogResultType, long)
	if err != nil || len(encoded) > protocol.MaxMessage || len(long.Text) > maxLogText || !strings.HasSuffix(long.Text, "last\n") || strings.Contains(long.Text, "first") {
		t.Fatalf("%d bytes, %d of text, %v", len(encoded), len(long.Text), err)
	}
	if NewLogQuery(n.m).Validate(json.RawMessage(`{"request_id":"`+testUUID+`","lines":5}`)) == nil {
		t.Fatal("an unknown field was accepted")
	}
}

// Cloud drops a report it cannot read and alerts the owner. Its tests parse
// the same fixture.
func TestReportsMatchThePairedFixture(t *testing.T) {
	raw, err := os.ReadFile("../../protocol/testdata/agent-protocol-v12.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures struct {
		Golden []struct {
			Name    string `json:"name"`
			Message struct {
				Body json.RawMessage `json:"body"`
			} `json:"message"`
		} `json:"golden"`
	}
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	report := func(kind string, data any) any { return map[string]any{"kind": kind, "data": data} }
	started := time.Date(2026, 12, 31, 0, 0, 0, 120e6, time.UTC)
	want := map[string]any{
		"agent-xray-status": report(KindStatus, status{State: stateRunning, StartedAt: &started, Version: new("26.12.31"),
			Traffic:     []accountTraffic{{"ak-3f9a2c7b1d04", "123e4567-e89b-42d3-a456-426614174232", 1024, 4096}},
			Connections: ownedConnections(ledger.Connections{Users: map[string]int{"ak-3f9a2c7b1d04": 2, "check": 1}})}),
		"agent-xray-status-waiting": report(KindStatus, status{State: stateWaiting, Reason: new("端口被别的程序占用：TCP 443（nginx）"),
			Traffic: []accountTraffic{}, Connections: ownedConnections(ledger.Connections{Log: errors.New("no log")})}),
		"agent-xray-outbound-health": report(KindHealth, map[string]any{"outbounds": []outboundHealth{
			{"ak-o-1a2b3c4d-5e6f7a8b", new(true), new(int64(87))}, {"ak-o-2b3c4d5e-6f7a8b9c", nil, nil}, {"ak-t-cmcc", new(false), nil}}}),
		"agent-xray-log-result": logResult{RequestID: "123e4567-e89b-42d3-a456-426614174235",
			Text: "2026/12/31 08:00:00.000000 [Warning] core: Xray 26.12.31 started\n"},
	}
	for _, fixture := range fixtures.Golden {
		value, found := want[fixture.Name]
		if !found {
			continue
		}
		delete(want, fixture.Name)
		var body map[string]any
		if err := json.Unmarshal(fixture.Message.Body, &body); err != nil {
			t.Fatal(err)
		}
		delete(body, "report_id")
		if got := mustJSON(t, value); got != "" && string(canonical(json.RawMessage(got))) != string(canonical(json.RawMessage(mustJSON(t, body)))) {
			t.Errorf("%s: the Agent sends %s, the fixture has %s", fixture.Name, got, mustJSON(t, body))
		}
	}
	if len(want) != 0 {
		t.Fatalf("fixtures are missing: %v", want)
	}
}
