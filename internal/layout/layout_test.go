package layout

import (
	"strings"
	"testing"
)

// The unit of a node without the xray module, word for word. A node compares
// its file with this one: any difference tells the owner of every such node
// to rerun the install command.
const plainUnit = `[Unit]
Description=Akastr Agent
After=network-online.target
Wants=network-online.target

[Service]
Type=notify
NotifyAccess=main
ExecStart=/usr/local/lib/akastr-agent/current/akastr-agent run --config /usr/local/lib/akastr-agent/current/config.json
Restart=always
RestartSec=5s
TimeoutStartSec=45s
TimeoutStopSec=30s
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
PrivateDevices=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/lib/akastr-agent /usr/local/lib/akastr-agent
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true
MemoryDenyWriteExecute=true

[Install]
WantedBy=multi-user.target
`

func TestUnitOnlyDiffersWhereXrayRuns(t *testing.T) {
	if got := Default().Unit(false); got != plainUnit {
		t.Fatalf("unit without the xray module:\n%s", got)
	}
	want := strings.Replace(plainUnit, "ReadWritePaths=", "ReadWritePaths=/var/lib/akastr-agent /usr/local/lib/akastr-agent -/var/lib/akastr-xray\n#", 1)
	want = strings.Replace(want, "\n#/var/lib/akastr-agent /usr/local/lib/akastr-agent", "", 1)
	if got := Default().Unit(true); got != want {
		t.Fatalf("unit with the xray module:\n%s", got)
	}
}

func TestCandidateIsTheSlotThatIsNotActive(t *testing.T) {
	paths := Layout{Root: t.TempDir()}
	if inactive, _ := paths.InactiveSlot(); inactive != paths.Slot("a") {
		t.Fatalf("fresh install writes %s, want slot a", inactive)
	}
	if err := paths.Activate(paths.Slot("a")); err != nil {
		t.Fatal(err)
	}
	if inactive, _ := paths.InactiveSlot(); inactive != paths.Slot("b") {
		t.Fatalf("inactive slot = %s, want b", inactive)
	}
	// systemd starts the active slot through the current link.
	if _, candidate, _ := paths.Candidate(SlotConfig(paths.Current())); candidate {
		t.Fatal("the active deployment was treated as a candidate")
	}
	slot, candidate, _ := paths.Candidate(SlotConfig(paths.Slot("b")))
	if !candidate || slot != paths.Slot("b") {
		t.Fatalf("candidate=%v slot=%s", candidate, slot)
	}
	if err := paths.Activate(slot); err != nil {
		t.Fatal(err)
	}
	if _, candidate, _ := paths.Candidate(SlotConfig(paths.Slot("b"))); candidate {
		t.Fatal("an activated candidate still considers itself a candidate")
	}
	if inactive, _ := paths.InactiveSlot(); inactive != paths.Slot("a") {
		t.Fatal("the previous deployment is not the next slot to overwrite")
	}
}
