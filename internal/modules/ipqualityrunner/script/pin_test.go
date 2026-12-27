package script

import (
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

type answers struct {
	statuses []int
	requests int
}

func (a *answers) RoundTrip(*http.Request) (*http.Response, error) {
	status := a.statuses[min(a.requests, len(a.statuses)-1)]
	a.requests++
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("not the pinned script"))}, nil
}

// One passing 503 from GitHub used to fail a node's update and installation.
func TestScriptDownloadIsTriedAgain(t *testing.T) {
	for name, test := range map[string]struct {
		statuses []int
		requests int
		want     string
	}{
		"passing failure": {[]int{503, 503, 200}, 3, "integrity check failed"},
		"lasting failure": {[]int{503}, downloadAttempts, "HTTP 503"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &answers{statuses: test.statuses}
				path := filepath.Join(t.TempDir(), "ip.sh")
				err := EnsurePinnedScript(t.Context(), &http.Client{Transport: server}, path)
				if err == nil || !strings.Contains(err.Error(), test.want) || server.requests != test.requests {
					t.Fatalf("error = %v after %d requests, want %q after %d", err, server.requests, test.want, test.requests)
				}
			})
		})
	}
}
