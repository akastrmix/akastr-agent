package software

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Cloud refuses a report it cannot parse by ending the connection, so every
// node would reconnect and resend it forever. Cloud tests parse the same
// fixture.
func TestReportMatchesThePairedFixture(t *testing.T) {
	raw, err := os.ReadFile("../../protocol/testdata/agent-protocol-v12.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures struct {
		Golden []struct {
			Name    string `json:"name"`
			Message struct {
				Body struct {
					Data json.RawMessage `json:"data"`
				} `json:"body"`
			} `json:"message"`
		} `json:"golden"`
	}
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	panelVersion := "2.9.4"
	sent, err := json.Marshal(report{UnitCurrent: true, XUI: &versions{
		Panel: &panelVersion, TestedPanel: "2.9.4", TestedXray: "26.7.28",
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range fixtures.Golden {
		if fixture.Name != "agent-node-software" {
			continue
		}
		var want, got any
		if json.Unmarshal(fixture.Message.Body.Data, &want) != nil || json.Unmarshal(sent, &got) != nil {
			t.Fatal("unreadable JSON")
		}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("report %s, fixture %s", sent, fixture.Message.Body.Data)
		}
		return
	}
	t.Fatal("fixture agent-node-software is missing")
}
