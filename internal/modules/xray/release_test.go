package xray

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// mirror serves releases as GitHub does.
type mirror struct {
	mu    sync.Mutex
	files map[string][]byte
	asked []string
	// cut ends the next answer half way.
	cut bool
}

func (s *mirror) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	content, found := s.files[r.URL.Path]
	s.asked = append(s.asked, r.URL.Path+r.Header.Get("Range"))
	cut := s.cut
	s.cut = false
	s.mu.Unlock()
	if !found {
		http.NotFound(w, r)
		return
	}
	if cut {
		w.Header().Set("Content-Length", fmt.Sprint(len(content)))
		_, _ = w.Write(content[:len(content)/2])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(content))
}

func (s *mirror) requests() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	asked := strings.Join(s.asked, " ")
	s.asked = nil
	return asked
}

func sum(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

// publish adds a release and returns its target; restarts is its restart_seq.
func (s *mirror) publish(t *testing.T, version, geodata, geosite string, restarts int) string {
	t.Helper()
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	for name, content := range map[string]string{"xray": "program " + version, "geosite.dat": "not ours"} {
		f, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte(content))
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	path := "/x/v" + version + "/Xray-linux-64.zip"
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files[path] == nil {
		s.files[path] = archive.Bytes()
	}
	s.files["/r/"+geodata+"/geoip.dat"], s.files["/r/"+geodata+"/geosite.dat"] = []byte("addresses"), []byte(geosite)
	return fmt.Sprintf(`{"xray_version":%q,"xray_sha256":%q,"geodata_version":%q,"geoip_sha256":%q,"geosite_sha256":%q,"restart_seq":%d}`,
		version, sum(s.files[path]), geodata, sum([]byte("addresses")), sum([]byte(geosite)), restarts)
}

func (n *node) mirror() *mirror {
	n.t.Helper()
	s := &mirror{files: map[string][]byte{}}
	server := httptest.NewServer(s)
	n.t.Cleanup(server.Close)
	n.source = server.URL
	n.useMirror()
	return s
}

func (n *node) useMirror() {
	if n.source != "" {
		n.m.programs.xray, n.m.programs.rules = n.source+"/x", n.source+"/r"
	}
}

// download does what the worker does with what a pass asked for, and reports
// whether there was anything.
func (n *node) download() bool {
	n.t.Helper()
	select {
	case <-n.m.downloads.kick:
		n.m.downloads.get(context.Background(), n.m.downloads.want)
		return true
	default:
		return false
	}
}

func (n *node) version() string {
	if n.running == nil {
		return "none"
	}
	r, _ := releaseIn(n.running.program)
	return r.XrayVersion
}

// A node without any program reports nothing while it downloads one: neither
// success nor failure would be true. Then everything goes in at once, in
// files Xray's own user can read whatever the Agent's umask.
func TestFirstReleaseIsFetchedBeforeAnythingElse(t *testing.T) {
	n := newNode(t)
	if err := errors.Join(os.RemoveAll(n.paths.ProgramDir()), os.Mkdir(n.paths.ProgramDir(), 0o755)); err != nil {
		t.Fatal(err)
	}
	s := n.mirror()
	given := with(twoInbounds, keyRelease, s.publish(t, "26.12.31", "202612302203", "sites", 4))
	all := idA + " pending\n" + idB + " pending\nforwards pending\n"
	if codes := n.apply(given); codes != all+"release pending\nrouting pending" || !strings.Contains(n.m.reason, "正在下载 Xray 26.12.31") {
		t.Fatalf("codes %q, reason %q", codes, n.m.reason)
	}
	// A connection that breaks costs only what was not received yet.
	s.cut = true
	n.download()
	if codes := n.apply(given); codes != all+"release xray_download_failed\nrouting pending" {
		t.Fatalf("codes %q", codes)
	}
	if n.download() {
		t.Fatal("tried again at once")
	}
	s.requests()
	n.m.downloads.at = time.Time{}
	n.apply(given)
	n.download()
	if asked := s.requests(); !strings.Contains(asked, ".zipbytes=") {
		t.Fatalf("started over: %s", asked)
	}
	n.expect(given)
	if n.runs != 1 || n.version() != "26.12.31" {
		t.Fatalf("%d starts of %s", n.runs, n.version())
	}
	for name, mode := range map[string]os.FileMode{"": 0o755, "xray": 0o755, "geoip.dat": 0o644, "geosite.dat": 0o644, releaseFile: 0o644} {
		if info, err := os.Stat(filepath.Join(n.m.programs.current(), name)); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%q: %v %v", name, info, err)
		}
	}
	if content, _ := os.ReadFile(programFile(n.m.programs.current())); string(content) != "program 26.12.31" {
		t.Errorf("program %q", content)
	}
}

// A file that is not the one Cloud named is never run, and a node that has a
// program goes on with everything else meanwhile.
func TestWrongDigestIsNotUsed(t *testing.T) {
	n := newNode(t)
	n.expect(twoInbounds)
	s := n.mirror()
	target := s.publish(t, "26.12.31", "202612302203", "sites", 0)
	s.files["/x/v26.12.31/Xray-linux-64.zip"] = []byte("something else")
	given := with(twoInbounds, keyRelease, target, inA, realityTarget("443", alice+","+bob))
	if codes := n.apply(given); codes != "release pending" || n.customers() != "443/ak-a1 443/ak-b2 8443/ak-c3" {
		t.Fatalf("codes %q, customers %q", codes, n.customers())
	}
	n.download()
	if codes := n.apply(given); codes != "release xray_download_failed" || !strings.Contains(n.m.reason, "digest") {
		t.Fatalf("codes %q, reason %q", codes, n.m.reason)
	}
	if n.runs != 1 || n.version() != "26.12.22" {
		t.Fatalf("%d starts of %s", n.runs, n.version())
	}
}

// Replacing Xray takes one restart, one the owner asks for by then included,
// keeps every count, and downloads only what is new.
func TestReplacingXrayOnce(t *testing.T) {
	n, seen := newNode(t), newCloud()
	n.expect(twoInbounds)
	s := n.mirror()
	n.use("ak-a1", 1, 10)
	seen.take(n.report().Traffic)
	n.apply(with(twoInbounds, keyRelease, s.publish(t, "26.12.31", "202612302203", "sites", 0)))
	n.download()
	first := with(twoInbounds, keyRelease, s.publish(t, "26.12.31", "202612302203", "sites", 1))
	n.use("ak-a1", 2, 20)
	n.expect(first)
	n.expect(first)
	n.use("ak-a1", 4, 40)
	seen.take(n.report().Traffic)
	if n.runs != 2 || n.version() != "26.12.31" || seen.total["ak-a1"] != (usage{7, 70}) {
		t.Fatalf("%d starts of %s, Cloud has %+v", n.runs, n.version(), seen.total["ak-a1"])
	}
	s.requests()
	second := with(twoInbounds, keyRelease, s.publish(t, "26.12.31", "202612310000", "more sites", 1))
	n.apply(second)
	n.download()
	n.expect(second)
	if asked := s.requests(); asked != "/r/202612310000/geosite.dat" || n.runs != 3 {
		t.Fatalf("asked for %s, %d starts", asked, n.runs)
	}
	// The one before stays, to go back to.
	if r, whole := releaseIn(n.m.programs.other()); !whole || r.GeodataVersion != "202612302203" {
		t.Fatalf("beside it %+v", r)
	}
}

// A release that does not start costs one short interruption: the node goes
// back by itself, says so, and does not try again until Cloud wants something
// else, whatever happens to the Agent.
func TestReleaseThatDoesNotStartIsRolledBack(t *testing.T) {
	n, seen := newNode(t), newCloud()
	n.expect(twoInbounds)
	s := n.mirror()
	n.broken["26.12.31"] = true
	n.words = "Failed to start: main: unknown setting"
	n.use("ak-a1", 1, 10)
	given := with(twoInbounds, keyRelease, s.publish(t, "26.12.31", "202612302203", "sites", 0))
	n.apply(given)
	n.download()
	if codes := n.apply(given); codes != "release xray_rolled_back" || n.version() != "26.12.22" || n.runs != 3 ||
		!strings.Contains(n.m.reason, "已换回 26.12.22") || !strings.Contains(n.m.reason, "unknown setting") {
		t.Fatalf("codes %q, %d starts, now %s, reason %q", codes, n.runs, n.version(), n.m.reason)
	}
	n.use("ak-a1", 2, 20)
	for range 2 {
		if codes := n.apply(given); codes != "release xray_rolled_back" {
			t.Fatalf("codes %q", codes)
		}
		n.agent()
	}
	seen.take(n.report().Traffic)
	if n.runs != 3 || n.customers() != "443/ak-a1 8443/ak-c3" || seen.total["ak-a1"] != (usage{3, 30}) {
		t.Fatalf("%d starts, customers %q, Cloud has %+v", n.runs, n.customers(), seen.total["ak-a1"])
	}
	// The same release with another restart asked for is another target.
	n.broken = map[string]bool{}
	again := strings.Replace(given[keyRelease], `"restart_seq":0`, `"restart_seq":1`, 1)
	n.expect(with(given, keyRelease, again))
	if n.version() != "26.12.31" || n.runs != 4 {
		t.Fatalf("%d starts, now %s", n.runs, n.version())
	}
}

// A new release that refuses the settings in use is not started at all.
func TestReleaseThatRefusesTheSettingsIsNotStarted(t *testing.T) {
	n := newNode(t)
	n.expect(twoInbounds)
	s := n.mirror()
	n.refuse = func(dir string, _ document) string {
		if r, _ := releaseIn(dir); r.XrayVersion == "26.12.31" {
			return "this feature has been removed"
		}
		return ""
	}
	given := with(twoInbounds, keyRelease, s.publish(t, "26.12.31", "202612302203", "sites", 0), inA, realityTarget("443", bob))
	n.apply(given)
	n.download()
	if codes := n.apply(given); codes != "release xray_config_rejected" || n.runs != 1 || n.customers() != "443/ak-b2 8443/ak-c3" {
		t.Fatalf("codes %q, %d starts, customers %q", codes, n.runs, n.customers())
	}
}

// The owner's restart happens once, whether or not the settings can be
// applied; the first number a node ever sees is none of it.
func TestRestartAskedForHappensOnce(t *testing.T) {
	n := newNode(t)
	seq := func(restarts int) string {
		return strings.Replace(firstRelease, `"restart_seq":0`, fmt.Sprintf(`"restart_seq":%d`, restarts), 1)
	}
	n.expect(with(twoInbounds, keyRelease, seq(7)))
	n.expect(with(twoInbounds, keyRelease, seq(7)))
	if n.runs != 1 {
		t.Fatalf("%d starts for a number seen first", n.runs)
	}
	n.expect(with(twoInbounds, keyRelease, seq(8)))
	n.agent()
	n.expect(with(twoInbounds, keyRelease, seq(8)))
	n.expect(with(twoInbounds, keyRelease, seq(3)))
	if n.runs != 2 {
		t.Fatalf("%d starts for one restart", n.runs)
	}
	broken := with(twoInbounds, keyRelease, seq(9), inB, ssTarget("443", "tcp", carolS))
	n.apply(broken)
	n.apply(broken)
	if n.runs != 3 || n.customers() != "443/ak-a1 8443/ak-c3" {
		t.Fatalf("%d starts, customers %q", n.runs, n.customers())
	}
}

// Cloud changing its mind while a download runs: the pass and the download
// must not work on the same directory.
func TestDownloadsFollowTheLastTarget(t *testing.T) {
	n := newNode(t)
	n.expect(twoInbounds)
	s := n.mirror()
	ready := with(twoInbounds, keyRelease, s.publish(t, "26.12.31", "202612302203", "sites", 0))
	n.apply(ready)
	n.download()
	other := with(twoInbounds, keyRelease, s.publish(t, "27.1.1", "202612302203", "sites", 0))
	n.apply(other)
	unwanted := n.m.downloads.want
	n.expect(ready)
	if n.m.downloads.get(context.Background(), unwanted) {
		t.Fatal("a release nobody wants any more was put in place")
	}
	if n.version() != "26.12.31" {
		t.Fatalf("now %s", n.version())
	}
	// The worker itself: what it is asked for last is what a pass then finds.
	// Replacing Xray asked for a pass of its own.
	<-n.m.Wake()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.m.Run(ctx) }()
	defer func() { cancel(); <-done }()
	n.apply(other)
	select {
	case <-n.m.Wake():
	case <-time.After(5 * time.Second):
		t.Fatal("no pass was asked for after the download")
	}
	n.expect(other)
	if n.version() != "27.1.1" {
		t.Fatalf("now %s", n.version())
	}
}

// held is a node where systemd keeps Xray's jobs waiting, as it does while it
// stops the Agent.
type held struct {
	*node
	asked chan struct{}
}

func (h held) stop(ctx context.Context) error {
	close(h.asked)
	<-ctx.Done()
	return ctx.Err()
}

func (h held) start(ctx context.Context) error {
	h.log = append(h.log, "start")
	return ctx.Err()
}

// The Agent may be stopped at the very moment it replaces Xray. Waiting on
// would hold up systemd for half a minute with every customer cut off; and a
// release is not to blame for that.
func TestStoppingAgentLeavesXrayStarting(t *testing.T) {
	n := newNode(t)
	n.expect(twoInbounds)
	s := n.mirror()
	given := with(twoInbounds, keyRelease, s.publish(t, "26.12.31", "202612302203", "sites", 0))
	n.apply(given)
	n.download()
	n.changes()
	h := held{n, make(chan struct{})}
	n.m.host = h
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-h.asked; cancel() }()
	started := time.Now()
	_, _ = n.m.Apply(ctx, raws(given))
	if time.Since(started) > 5*time.Second || n.changes() != "start" {
		t.Fatalf("after %v did %q", time.Since(started), n.log)
	}
	if n.m.memory.Failed != nil {
		t.Fatalf("remembered as failed: %+v", n.m.memory.Failed)
	}
	// One stopped earlier still does not begin.
	n.m.host = held{n, make(chan struct{})}
	n.m.due = true
	if _, _ = n.m.Apply(ctx, raws(twoInbounds)); n.changes() != "" {
		t.Fatalf("began to restart Xray: %q", n.log)
	}
}
