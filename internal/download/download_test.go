package download

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A node on a slow link loses its connection part way; the next attempt must
// continue from the bytes it kept instead of starting over forever.
func TestInterruptedDownloadResumesFromKeptBytes(t *testing.T) {
	binary := make([]byte, 256*1024)
	_, _ = rand.Read(binary)
	half := len(binary) / 2
	var ranges []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ranges = append(ranges, r.Header.Get("Range"))
		if len(ranges) == 1 {
			w.Header().Set("Content-Length", strconv.Itoa(len(binary)))
			_, _ = w.Write(binary[:half])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		http.ServeContent(w, r, "agent", time.Time{}, bytes.NewReader(binary))
	}))
	defer server.Close()
	sum := sha256.Sum256(binary)
	file, dir := File{URL: server.URL, UserAgent: "test", SHA256: hex.EncodeToString(sum[:]), Limit: 1 << 20}, t.TempDir()

	if err := Fetch(context.Background(), server.Client(), file, dir); err == nil {
		t.Fatal("an interrupted download succeeded")
	}
	if info, err := os.Stat(file.Path(dir)); err != nil || info.Size() != int64(half) {
		t.Fatalf("kept bytes %v %v", info, err)
	}
	KeepOnly(dir, file)
	if err := Fetch(context.Background(), server.Client(), file, dir); err != nil {
		t.Fatalf("resumed download: %v", err)
	}
	if got, err := os.ReadFile(file.Path(dir)); err != nil || !bytes.Equal(got, binary) {
		t.Fatalf("resumed download: %v", err)
	}
	if ranges[1] != "bytes="+strconv.Itoa(half)+"-" {
		t.Fatalf("second request asked for %q", ranges[1])
	}

	// Anything else under the same name must never be run, nor continued.
	file.SHA256 = strings.Repeat("0", 64)
	if err := Fetch(context.Background(), server.Client(), file, dir); !errors.Is(err, ErrDigest) {
		t.Fatalf("another file: %v", err)
	}
	if _, err := os.Stat(file.Path(dir)); !os.IsNotExist(err) {
		t.Fatal("a file with another digest was kept")
	}
	KeepOnly(dir)
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}
