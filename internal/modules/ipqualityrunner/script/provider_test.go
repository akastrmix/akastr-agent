package script

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewRejectsMissingRuntimeDependency(t *testing.T) {
	directory := t.TempDir()
	scriptPath := filepath.Join(directory, "ip.sh")
	script := []byte("#!/bin/bash\nexit 0\n")
	if err := os.WriteFile(scriptPath, script, 0o700); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(script)
	t.Setenv("PATH", directory)

	_, err := New(Config{
		ScriptPath:    scriptPath,
		Timeout:       time.Minute,
		ScriptVersion: "test", ExpectedSHA256Hex: hex.EncodeToString(digest[:]),
	})
	if err == nil || !strings.Contains(err.Error(), "required command") {
		t.Fatalf("New() error = %v, want missing runtime dependency", err)
	}
}

func TestReportURLIsRecognizedInNonZeroScriptOutput(t *testing.T) {
	output := &limitedBuffer{limit: 1024}
	_, _ = output.Write([]byte("completed\nhttps://Report.Check.Place/abc-123\n"))
	got, code := interpretScriptOutput(output, errors.New("exit status 1"))
	if got != "https://Report.Check.Place/abc-123" || code != "" {
		t.Fatalf("interpretScriptOutput() = %q, %q", got, code)
	}
}

func TestInterpretScriptOutputFailures(t *testing.T) {
	for _, test := range []struct {
		name         string
		output       string
		overflow     bool
		processError error
		wantCode     string
	}{
		{name: "non-zero without report", processError: errors.New("exit status 1"), wantCode: "script_failed"},
		{name: "zero without report", wantCode: "report_url_missing"},
		{name: "overflow takes precedence", output: "https://Report.Check.Place/complete", overflow: true, wantCode: "script_output_too_large"},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := &limitedBuffer{limit: 1024}
			_, _ = output.Write([]byte(test.output))
			output.overflow = test.overflow
			_, code := interpretScriptOutput(output, test.processError)
			if code != test.wantCode {
				t.Fatalf("interpretScriptOutput() code = %q, want %q", code, test.wantCode)
			}
		})
	}
}

// Whoever controls one of the script's data sources can run commands in it;
// as root those could read the Agent's identity and take the node.
func TestScriptRunsAsNobody(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("switching to nobody needs root")
	}
	// A directory everyone may enter, so only the file's own mode keeps it.
	directory, err := os.MkdirTemp("", "ipquality-nobody-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(directory, "secret")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scriptPath, err := writeTemporary([]byte("id -u\ncat \"$1\" 2>/dev/null || echo denied\n"))
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(scriptPath)
	output, err := scriptCommand(scriptPath, secret).Output()
	if err != nil || string(output) != "65534\ndenied\n" {
		t.Fatalf("output = %q, error = %v", output, err)
	}
}

// Through the target's proxy the script must not reach the target's own
// services, such as an Xray API that needs no password.
func TestRelayRefusesNonPublicDestinations(t *testing.T) {
	// Refused requests never reach the upstream, so it is never dialled.
	relay, err := startSOCKSRelay(context.Background(), netip.MustParseAddrPort("1.1.1.1:1080"), Profile{Username: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	for name, request := range map[string][]byte{
		"loopback": {5, 1, 0, 1, 127, 0, 0, 1, 0, 80},
		"target":   {5, 1, 0, 1, 1, 1, 1, 1, 0, 80},
		"private":  {5, 1, 0, 1, 10, 0, 0, 1, 0, 80},
		"ipv6":     append(append([]byte{5, 1, 0, 4}, net.IPv6loopback...), 0, 80),
		"name":     append(append([]byte{5, 1, 0, 3, 9}, "localhost"...), 0, 80),
	} {
		t.Run(name, func(t *testing.T) {
			connection, err := net.Dial("tcp", relay.listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Close()
			_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
			greeting := make([]byte, 2)
			if _, err := connection.Write([]byte{5, 1, 0}); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(connection, greeting); err != nil {
				t.Fatal(err)
			}
			reply := make([]byte, 10)
			if _, err := connection.Write(request); err != nil {
				t.Fatal(err)
			}
			// 2 is "not allowed by ruleset"; a dialled upstream would answer otherwise.
			if _, err := io.ReadFull(connection, reply); err != nil || reply[1] != 2 {
				t.Fatalf("reply = %v, error = %v", reply, err)
			}
		})
	}
}
