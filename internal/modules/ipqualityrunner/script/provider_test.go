package script

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
		ScriptPath: scriptPath, Timeout: time.Minute, ExpectedSHA256Hex: hex.EncodeToString(digest[:]),
	})
	if err == nil || !strings.Contains(err.Error(), "required command") {
		t.Fatalf("New() error = %v, want missing runtime dependency", err)
	}
}

// Runs real scripts, as the pinned one runs: what they print and leave behind
// must neither lose a report nor keep the Runner's only slot.
func TestRunScript(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("switching to nobody needs root")
	}
	const link = "https://report.check.place/"
	run := func(timeout time.Duration, script string) (string, string) {
		return runScript(context.Background(), timeout, []byte(script), "socks5://127.0.0.1:1")
	}
	for _, test := range []struct {
		name, script      string
		timeout           time.Duration
		wantURL, wantCode string
	}{
		{name: "the last link, with the fixed arguments", script: "echo " + link + "source\necho https://Report.Check.Place/$1$2$3$4",
			wantURL: "https://Report.Check.Place/-4-n-xsocks5://127.0.0.1:1"},
		{name: "a link and a non-zero exit", script: "echo " + link + "a\nexit 1", wantURL: link + "a"},
		{name: "no link", script: "echo report", wantCode: "report_url_missing"},
		{name: "no link and a non-zero exit", script: "exit 1", wantCode: "script_failed"},
		{name: "a link that is too long", script: "printf '" + link + "%01024d' 0", wantCode: "report_url_missing"},
		{name: "too much output", script: "echo " + link + "a\nhead -c 2097153 /dev/zero | tr '\\0' x", wantCode: "script_output_too_large"},
		{name: "a timeout", script: "echo " + link + "a\nsleep 20", timeout: 300 * time.Millisecond, wantCode: "script_timed_out"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			reportURL, code := run(cmp.Or(test.timeout, 20*time.Second), test.script)
			if reportURL != test.wantURL || code != test.wantCode {
				t.Fatalf("runScript() = %q, %q", reportURL, code)
			}
		})
	}
	t.Run("a background process ends with the script", func(t *testing.T) {
		t.Parallel()
		reportURL, code := run(20*time.Second, "sleep 20 >/dev/null 2>&1 &\necho "+link+"$!")
		pid, err := strconv.Atoi(strings.TrimPrefix(reportURL, link))
		if err != nil || code != "" {
			t.Fatalf("runScript() = %q, %q", reportURL, code)
		}
		for deadline := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("it is still running")
			}
		}
	})
	t.Run("a process outside the group holding the output", func(t *testing.T) {
		t.Parallel()
		started := time.Now()
		reportURL, code := run(20*time.Second, "setsid sleep 10 &\necho "+link+"a")
		if took := time.Since(started); reportURL != link+"a" || code != "" || took > 8*time.Second {
			t.Fatalf("runScript() = %q, %q after %s", reportURL, code, took)
		}
	})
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
