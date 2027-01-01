package xray

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/proxy"

	"github.com/akastrmix/akastr-agent/internal/layout"
	"github.com/akastrmix/akastr-agent/internal/xray/accesslog"
	"github.com/akastrmix/akastr-agent/internal/xray/ledger"
)

// These tests run the official Xray, which needs what an ordinary test run
// does not have: AKASTR_XRAY names a directory with xray, geoip.dat and
// geosite.dat, and the test binary runs as root in a network namespace of its
// own (unshare -n), so that nothing of the machine is touched. CI does so.

// machine is that namespace with an Xray service run as a child process.
type machine struct {
	t     *testing.T
	paths layout.Xray
	m     *Module

	// hosts and trusted replace the names and certificates Xray knows.
	hosts, trusted string

	mu     sync.Mutex
	cmd    *exec.Cmd
	exited chan struct{}
	out    *bytes.Buffer
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	source := os.Getenv("AKASTR_XRAY")
	if source == "" {
		t.Skip("AKASTR_XRAY names no Xray to run")
	}
	links, err := net.Interfaces()
	if err != nil || len(links) != 1 || links[0].Name != "lo" {
		t.Fatalf("run this in a network namespace of its own: %v %v", links, err)
	}
	for _, args := range [][]string{{"link", "set", "lo", "up"}, {"address", "replace", "1.1.1.1/32", "dev", "lo"},
		{"-6", "address", "replace", "2606:4700:4700::1111/128", "dev", "lo", "nodad"}} {
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %v %s", args, err, out)
		}
	}
	root := t.TempDir()
	h := &machine{t: t, out: &bytes.Buffer{},
		paths: layout.Xray{Dir: filepath.Join(root, "xray"), RunDir: filepath.Join(root, "run"), UnitFile: filepath.Join(root, "unit")}}
	for _, dir := range []string{h.paths.ConfigDir(), filepath.Join(h.paths.ProgramDir(), "a"), h.paths.LogDir(), h.paths.RunDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"xray", "geoip.dat", "geosite.dat"} {
		if err := os.Link(filepath.Join(source, name), filepath.Join(h.paths.ProgramDir(), "a", name)); err != nil {
			if out, err := exec.Command("cp", filepath.Join(source, name), filepath.Join(h.paths.ProgramDir(), "a", name)).CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(h.paths.ProgramDir(), "a", releaseFile), []byte(firstRelease), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(h.paths.ProgramDir(), currentDir)); err != nil {
		t.Fatal(err)
	}
	h.agent()
	t.Cleanup(func() { _ = h.stop(context.Background()) })
	return h
}

// agent replaces the Agent's process.
func (h *machine) agent() {
	h.m = New(h.paths, filepath.Join(filepath.Dir(h.paths.Dir), "state"))
	h.m.host = h
	h.m.share = func(string) error { return nil }
}

func (h *machine) installed() bool { return true }

func (h *machine) process(context.Context) (*process, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cmd == nil {
		return nil, nil
	}
	select {
	case <-h.exited:
		return nil, nil
	default:
	}
	return readProcess("/proc", h.cmd.Process.Pid)
}

func (h *machine) start(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	// systemd makes the runtime directory anew for every start. A killed Xray
	// leaves its socket there, over which the next would not start.
	if err := errors.Join(os.RemoveAll(h.paths.RunDir), os.Mkdir(h.paths.RunDir, 0o700)); err != nil {
		return err
	}
	program := filepath.Join(h.paths.ProgramDir(), currentDir, "xray")
	cmd := exec.Command(program, "run", "-c", h.paths.ConfigFile())
	if h.hosts != "" {
		cmd = exec.Command("unshare", "-m", "sh", "-c", `mount --bind "$1" /etc/hosts && exec "$2" run -c "$3"`, "sh", h.hosts, program, h.paths.ConfigFile())
	}
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "SSL_CERT_FILE=" + h.trusted, "XRAY_LOCATION_ASSET=" + filepath.Join(h.paths.ProgramDir(), currentDir), "XRAY_BUF_SPLICE=disable"}
	cmd.Stdout, cmd.Stderr = h.out, h.out
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	h.cmd, h.exited = cmd, exited
	return nil
}

func (h *machine) stop(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cmd != nil {
		_ = h.cmd.Process.Signal(syscall.SIGTERM)
		<-h.exited
		h.cmd = nil
	}
	return nil
}

func (h *machine) ports(pid int, wanted []listenPort) (map[listenPort]bool, map[listenPort]string, error) {
	return readPorts("/proc", pid, wanted)
}

func (h *machine) output(context.Context, int) (string, error) { return h.out.String(), nil }

func (h *machine) apply(given map[string]string) string {
	h.t.Helper()
	raw := raws(given)
	for key, target := range raw {
		if err := h.m.Validate(key, target); err != nil {
			h.t.Fatalf("%s: %v", key, err)
		}
	}
	codes, err := h.m.Apply(context.Background(), raw)
	if err != nil {
		h.t.Fatal(err)
	}
	if len(codes) == 0 {
		return ""
	}
	return fmt.Sprint(codes, " ", h.m.reason)
}

func (h *machine) expect(given map[string]string) {
	h.t.Helper()
	if codes := h.apply(given); codes != "" {
		h.t.Fatalf("%s\n%s", codes, h.out.String())
	}
}

const (
	aliceID = "00000000-0000-4000-8000-0000000000a1"
	bobID   = "00000000-0000-4000-8000-0000000000b2"
	// testPublic belongs to testKey.
	testPublic = "MrVqAfaeYx77CLFF66h5ZplzWAOvl8N1lsu8vGM85Bs"
)

// website serves size bytes at /size, endless ones at /stream, and stands in
// for the site Reality borrows its handshake from. It is at public addresses:
// newer releases let no customer reach private ones.
func website(t *testing.T) (plain string) {
	t.Helper()
	handler := handle()
	borrow(t, "127.0.0.1:9443", "www.example.com", handler)
	web := listen(t, "1.1.1.1:9080")
	go func() { _ = http.Serve(web, handler) }()
	far := listen(t, "[2606:4700:4700::1111]:9080")
	go func() { _ = http.Serve(far, handler) }()
	return "http://1.1.1.1:9080"
}

func handle() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			for {
				if _, err := w.Write(make([]byte, 1000)); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				time.Sleep(20 * time.Millisecond)
			}
		}
		_, _ = io.Copy(io.Discard, r.Body)
		size := 0
		_, _ = fmt.Sscanf(r.URL.Path, "/%d", &size)
		_, _ = w.Write(make([]byte, size))
	})
}

func listen(t *testing.T, address string) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// borrow serves a site over TLS 1.3 and HTTP/2 and returns its certificate.
func borrow(t *testing.T, address, name string, handler http.Handler) (certificate []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, IsCA: true, BasicConstraintsValid: true,
		DNSNames: []string{name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	secure := listen(t, address)
	// Reality breaks off some handshakes by design.
	server := &http.Server{Handler: handler, ErrorLog: log.New(io.Discard, "", 0)}
	go func() {
		_ = server.Serve(tls.NewListener(secure, &tls.Config{NextProtos: []string{"h2", "http/1.1"},
			Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}))
	}()
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// customers runs one client Xray with a SOCKS port for each outbound given.
func customers(t *testing.T, source string, outbounds map[string]string) {
	t.Helper()
	var inbounds, outs, rules []string
	for port, out := range outbounds {
		inbounds = append(inbounds, `{"tag":"in-`+port+`","listen":"127.0.0.1","port":`+port+`,"protocol":"mixed","settings":{"udp":true}}`)
		outs = append(outs, `{"tag":"out-`+port+`",`+out+`}`)
		rules = append(rules, `{"inboundTag":["in-`+port+`"],"outboundTag":"out-`+port+`"}`)
	}
	peer(t, source, `{"log":{"loglevel":"warning"},"inbounds":[`+strings.Join(inbounds, ",")+`],"outbounds":[`+strings.Join(outs, ",")+
		`],"routing":{"rules":[`+strings.Join(rules, ",")+`]}}`)
	for port := range outbounds {
		waitFor(t, "client port "+port, func() bool {
			c, err := net.Dial("tcp", "127.0.0.1:"+port)
			if err == nil {
				c.Close()
			}
			return err == nil
		})
	}
}

// peer runs an Xray of its own until the test ends.
func peer(t *testing.T, source, config string) {
	t.Helper()
	cmd := exec.Command(filepath.Join(source, "xray"), "run", "-c", "stdin:")
	cmd.Stdin = strings.NewReader(config)
	out := &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("client: %s", out)
		}
	})
}

func waitFor(t *testing.T, what string, ready func() bool) {
	t.Helper()
	for range 200 {
		if ready() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not happen", what)
}

func realityOut(id string) string {
	return `"protocol":"vless","settings":{"address":"127.0.0.1","port":443,"id":"` + id + `","flow":"xtls-rprx-vision","encryption":"none"},` +
		`"streamSettings":{"network":"raw","security":"reality","realitySettings":{"fingerprint":"chrome","serverName":"www.example.com",` +
		`"password":"` + testPublic + `","shortId":"6ba85179e30d4fc2"}}`
}

func ssOut(userKey string) string {
	return `"protocol":"shadowsocks","settings":{"address":"127.0.0.1","port":8443,"method":"2022-blake3-aes-256-gcm","password":"` + userKey + `"}`
}

// through is an HTTP client behind a SOCKS port, a new connection each time.
func through(t *testing.T, address string, auth *proxy.Auth) *http.Client {
	t.Helper()
	dialer, err := proxy.SOCKS5("tcp", address, auth, proxy.Direct)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, DialContext: dialer.(proxy.ContextDialer).DialContext}}
}

func fetch(client *http.Client, url string, body int) (int, error) {
	response, err := client.Post(url, "application/octet-stream", bytes.NewReader(make([]byte, body)))
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	n, err := io.Copy(io.Discard, response.Body)
	return int(n), err
}

// longDownload keeps a connection open and reports when it is cut.
func longDownload(t *testing.T, client *http.Client, url string) <-chan struct{} {
	t.Helper()
	client.Timeout = 0
	response, err := client.Get(url + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	cut := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		close(cut)
	}()
	return cut
}

func isCut(cut <-chan struct{}, within time.Duration) bool {
	select {
	case <-cut:
		return true
	case <-time.After(within):
		return false
	}
}

func realTarget(target string) string {
	return strings.Replace(target, "www.example.com:443", "127.0.0.1:9443", 1)
}

// The three kinds of inbound and a forward serve real clients; a disabled
// account is cut off at once and nobody else's connection is.
func TestRealXrayServesAndCutsOff(t *testing.T) {
	h := newMachine(t)
	source := os.Getenv("AKASTR_XRAY")
	web := website(t)
	customers(t, source, map[string]string{"2001": realityOut(aliceID), "2002": realityOut(bobID), "2003": ssOut(psk + ":" + psk1), "2004": ssOut(psk)})
	reality := func(users string) string { return realTarget(realityTarget("443", users)) }
	forwards := `{"forwards":[{"protocol":"tcp","port":7001,"to":"2606:4700:4700::1111","to_port":9080}]}`
	given := map[string]string{inA: reality(alice + "," + bob), inB: ssTarget("8443", "tcp,udp", carolS),
		inboundPrefix + idC: mixedTarget("1080", "checker", "p@ss word"), keyForwards: forwards,
		keyRouting: routingWith("ak-o-a", `{"domains":["geosite:china-list"],"outbound":"blocked"},{"users":["ak-c3"],"ports":"9080","outbound":"ak-o-a"}`)}
	h.expect(given)
	h.expect(given)

	for name, c := range map[string]struct {
		address string
		auth    *proxy.Auth
		ok      bool
	}{
		"reality":                 {"127.0.0.1:2001", nil, true},
		"ss2022":                  {"127.0.0.1:2003", nil, true},
		"ss2022, inbound's own":   {"127.0.0.1:2004", nil, false},
		"mixed":                   {"127.0.0.1:1080", &proxy.Auth{User: "checker", Password: "p@ss word"}, true},
		"mixed, over IPv6":        {"[::1]:1080", &proxy.Auth{User: "checker", Password: "p@ss word"}, true},
		"mixed with a wrong pass": {"127.0.0.1:1080", &proxy.Auth{User: "checker", Password: "guess"}, false},
	} {
		n, err := fetch(through(t, c.address, c.auth), web+"/1000", 10)
		if ok := err == nil && n == 1000; ok != c.ok {
			t.Errorf("%s: %d bytes, %v", name, n, err)
		}
	}
	if n, err := fetch(&http.Client{Timeout: 3 * time.Second}, "http://127.0.0.1:7001/1000", 0); err != nil || n != 1000 {
		t.Errorf("forward: %d bytes, %v", n, err)
	}

	hers, his, carols := longDownload(t, through(t, "127.0.0.1:2001", nil), web), longDownload(t, through(t, "127.0.0.1:2002", nil), web), longDownload(t, through(t, "127.0.0.1:2003", nil), web)
	// Otherwise connections whose customer vanished stay for good. ss shows the
	// timer only while nothing waits to be acknowledged.
	waitFor(t, "keepalive on the customers' connections", func() bool {
		out, err := exec.Command("ss", "-Htno", "state", "established", "( sport = :443 or sport = :8443 )").Output()
		return err == nil && strings.Count(string(out), "timer:(keepalive,") == 3 && strings.Count(string(out), "\n") == 3
	})
	before, _ := h.process(t.Context())
	// Alice expires while the owner's new rule is wrong.
	expired := with(given, inA, reality(strings.Replace(alice, `"enabled":true`, `"enabled":false`, 1)+","+bob),
		keyRouting, routingWith("ak-o-a", `{"domains":["geosite:no-such-list"],"outbound":"blocked"}`))
	if codes := h.apply(expired); !strings.Contains(codes, "map[routing:xray_config_rejected]") || !strings.Contains(codes, "NO-SUCH-LIST") {
		t.Fatalf("codes %s", codes)
	}
	if !isCut(hers, 2*time.Second) {
		t.Error("a disabled account's download goes on")
	}
	if _, err := fetch(through(t, "127.0.0.1:2001", nil), web+"/1000", 0); err == nil {
		t.Error("a disabled account still connects")
	}
	// The last account of an ss2022 inbound goes: it stops listening, so its
	// own password opens nothing.
	h.expect(with(given, inA, reality(bob), inB, ssTarget("8443", "tcp,udp", strings.Replace(carolS, `"enabled":true`, `"enabled":false`, 1))))
	if !isCut(carols, 2*time.Second) {
		t.Error("a disabled ss2022 account's download goes on")
	}
	if c, err := net.Dial("tcp", "127.0.0.1:8443"); err == nil {
		c.Close()
		t.Error("an ss2022 inbound without accounts listens")
	}
	// Everyone new, other routing, another forward: Bob never notices.
	h.expect(with(given, inA, reality(bob+","+alice), keyRouting, noRouting, keyForwards, noForwards))
	if isCut(his, 300*time.Millisecond) {
		t.Error("another customer's change cut a connection")
	}
	if after, _ := h.process(t.Context()); after == nil || after.id != before.id {
		t.Error("Xray was restarted")
	}
}

// What the module relies on in the api that Xray does not promise.
func TestRealXrayAPI(t *testing.T) {
	h := newMachine(t)
	given := map[string]string{inA: realTarget(realityTarget("443", alice+","+tunnel("ak-t1", "ak-t-peer")))}
	h.expect(given)
	x := cli{h.paths}
	have, err := x.state(t.Context(), h.m.stored().document.accountsOf())
	if err != nil {
		t.Fatal(err)
	}
	if c := h.m.stored().document.changeFrom(have); !c.empty() {
		t.Fatalf("a fresh start differs: %+v", c)
	}
	// Words of a refusal reach the owner without the key in them.
	bad := h.m.stored().document
	bad.Inbounds[0].Stream.Reality.PrivateKey = "short-key"
	var refused invalid
	if err := x.test(t.Context(), h.m.programs.current(), bad.forTest()); err == nil || !strings.Contains(err.Error(), "privateKey") {
		t.Fatalf("test: %v", err)
	} else if refused, _ = err.(invalid); strings.Contains(mask(refused.words, bad), "short-key") || strings.HasPrefix(refused.words, "main:") {
		t.Fatalf("words %q", mask(refused.words, bad))
	}
}

// Xray's own counts, through everything that makes them start again: what the
// customers downloaded arrives in Cloud once, a Vision download while it is
// still running.
func TestRealXrayCounts(t *testing.T) {
	h := newMachine(t)
	web := website(t)
	customers(t, os.Getenv("AKASTR_XRAY"), map[string]string{"2001": realityOut(aliceID), "2003": ssOut(psk + ":" + psk1)})
	reality := realTarget(realityTarget("443", alice))
	both := map[string]string{inA: reality, inB: ssTarget("8443", "tcp,udp", carolS)}
	h.expect(both)
	seen, want := newCloud(), map[string]usage{}
	carry := func(port, email string, up, down int) {
		t.Helper()
		if n, err := fetch(through(t, "127.0.0.1:"+port, nil), fmt.Sprint(web, "/", down), up); err != nil || n != down {
			t.Fatalf("%s: %d of %d bytes, %v", email, n, down, err)
		}
		want[email] = usage{want[email].up + int64(up), want[email].down + int64(down)}
	}
	check := func(when string) {
		t.Helper()
		seen.take(report(t, h.m).Traffic)
		for email, w := range want {
			// Each request adds a few hundred bytes of headers.
			got := seen.total[email]
			if got.up < w.up || got.up > w.up+w.up/50+10_000 || got.down < w.down || got.down > w.down+w.down/50+10_000 {
				t.Fatalf("%s: Cloud has %+v of %s, which carried %+v", when, got, email, w)
			}
		}
	}
	check("before any traffic")
	carry("2001", "ak-a1", 300_000, 2_000_000)
	carry("2003", "ak-c3", 200_000, 1_000_000)
	check("first requests")

	h.agent()
	carry("2001", "ak-a1", 100_000, 500_000)
	check("the Agent restarted")

	h.expect(with(both, inA, realTarget(realityTarget("443", bob))))
	h.expect(both)
	carry("2001", "ak-a1", 100_000, 500_000)
	check("removed and added again")

	carry("2003", "ak-c3", 100_000, 500_000)
	h.m.due = true
	h.expect(both)
	carry("2003", "ak-c3", 100_000, 500_000)
	check("restarted by the module")

	h.mu.Lock()
	_ = h.cmd.Process.Kill()
	<-h.exited
	h.cmd = nil
	h.mu.Unlock()
	if err := h.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Xray's return", func() bool { _, err := h.m.control.traffic(t.Context()); return err == nil })
	carry("2001", "ak-a1", 100_000, 500_000)
	carry("2003", "ak-c3", 100_000, 500_000)
	check("Xray crashed")

	if err := os.Remove(filepath.Join(filepath.Dir(h.paths.Dir), "state", "traffic.json")); err != nil {
		t.Fatal(err)
	}
	h.agent()
	h.expect(both)
	carry("2001", "ak-a1", 100_000, 500_000)
	check("the file was lost")

	before := seen.total["ak-a1"].down
	_ = longDownload(t, through(t, "127.0.0.1:2001", nil), web)
	waitFor(t, "a count that grows during the download", func() bool {
		seen.take(report(t, h.m).Traffic)
		return seen.total["ak-a1"].down > before+20_000
	})
}

// The official releases themselves: from one to another and back, and home
// again from a program that does not start.
func TestRealXrayReleases(t *testing.T) {
	h := newMachine(t)
	source, other := os.Getenv("AKASTR_XRAY"), os.Getenv("AKASTR_XRAY_OTHER")
	web := website(t)
	customers(t, source, map[string]string{"2001": realityOut(aliceID)})
	given := map[string]string{inA: realTarget(realityTarget("443", alice)), keyRouting: routingWith("ak-o-a", `{"domains":["geosite:china-list"],"outbound":"ak-o-a"}`)}
	h.expect(given)

	read := func(dir, name string) []byte {
		content, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return content
	}
	files := map[string][]byte{"/x/v26.12.22/Xray-linux-64.zip": read(other, "xray.zip"), "/x/v27.0.0/Xray-linux-64.zip": brokenXray(t),
		"/r/202612302203/geoip.dat": read(source, "geoip.dat"), "/r/202612302203/geosite.dat": read(source, "geosite.dat")}
	server := httptest.NewServer(&mirror{files: files})
	defer server.Close()
	h.m.programs.xray, h.m.programs.rules = server.URL+"/x", server.URL+"/r"
	target := func(version string) string {
		return fmt.Sprintf(`{"xray_version":%q,"xray_sha256":%q,"geodata_version":"202612302203","geoip_sha256":%q,"geosite_sha256":%q,"restart_seq":0}`,
			version, sum(files["/x/v"+version+"/Xray-linux-64.zip"]), sum(files["/r/202612302203/geoip.dat"]), sum(files["/r/202612302203/geosite.dat"]))
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.m.Run(ctx) }()
	defer func() { cancel(); <-done }()
	move := func(version string) string {
		t.Helper()
		if codes := h.apply(with(given, keyRelease, target(version))); !strings.Contains(codes, "release:pending") {
			t.Fatalf("codes %s", codes)
		}
		select {
		case <-h.m.Wake():
		case <-time.After(30 * time.Second):
			t.Fatal("the download did not end")
		}
		return h.apply(with(given, keyRelease, target(version)))
	}
	seen, carried := newCloud(), 0
	fetchAll := func() {
		t.Helper()
		if n, err := fetch(through(t, "127.0.0.1:2001", nil), web+"/500000", 0); err != nil || n != 500_000 {
			t.Fatalf("%d bytes, %v", n, err)
		}
		carried += 500_000
		s := report(t, h.m)
		seen.take(s.Traffic)
		if got := int(seen.total["ak-a1"].down); got < carried || got > carried+carried/50 {
			t.Fatalf("Cloud has %d of %d bytes", got, carried)
		}
	}
	fetchAll()
	if codes := move("26.12.22"); codes != "" {
		t.Fatal(codes)
	}
	fetchAll()
	h.m.verifyWait = 5 * time.Second
	if codes := move("27.0.0"); !strings.Contains(codes, "xray_rolled_back") || !strings.Contains(codes, "已换回 26.12.22") {
		t.Fatal(codes)
	}
	fetchAll()
	if s := report(t, h.m); s.State != stateRunning || s.Version == nil || *s.Version != "26.12.22" {
		t.Fatalf("status %+v", s)
	}
}

// brokenXray accepts every configuration and then does not run.
func brokenXray(t *testing.T) []byte {
	t.Helper()
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	f, err := z.Create("xray")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("#!/bin/sh\ncase \"$*\" in *-test*) exit 0;; esac\necho 'Failed to start: main: broken on purpose'\nexit 1\n"))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

// Under load, with the log rotated meanwhile: every request has its line,
// once, and the ledger knows whose the open connections are. A line
// lost leaves a customer uncounted, one read twice is an audit record made up.
func TestRealXrayLogRotation(t *testing.T) {
	h := newMachine(t)
	web := website(t)
	customers(t, os.Getenv("AKASTR_XRAY"), map[string]string{"2001": realityOut(aliceID), "2003": ssOut(psk + ":" + psk1)})
	h.expect(map[string]string{inA: realTarget(realityTarget("443", alice)), inB: ssTarget("8443", "tcp,udp", carolS)})

	var mu sync.Mutex
	lines, reopened := map[string]int{}, 0
	access := accesslog.New(h.paths.AccessLog(), func(ctx context.Context) error {
		err := h.m.ReopenLog(ctx)
		mu.Lock()
		defer mu.Unlock()
		if err == nil {
			reopened++
		}
		return err
	}, h.m.Blackholes)
	access.RotateAt(4 << 10)
	connections := ledger.New(alsoCount{access, func(batch []accesslog.Line) {
		mu.Lock()
		defer mu.Unlock()
		for _, line := range batch {
			lines[line.Email]++
		}
	}}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- connections.Run(ctx) }()
	defer func() { cancel(); <-done }()

	open := longDownload(t, through(t, "127.0.0.1:2001", nil), web)
	const each, workers = 150, 4
	var wg sync.WaitGroup
	for n := range workers {
		port := []string{"2001", "2003"}[n%2]
		wg.Go(func() {
			client := through(t, "127.0.0.1:"+port, nil)
			for range each {
				if _, err := fetch(client, web+"/10", 0); err != nil {
					t.Error(err)
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
		})
	}
	wg.Wait()
	count := func() (a, c int) { mu.Lock(); defer mu.Unlock(); return lines["ak-a1"], lines["ak-c3"] }
	time.Sleep(time.Second)
	// Xray itself may drop the one line it is about to write when told to
	// open the log again (3 in 192 times under more load than this).
	a, c := count()
	if want := each * workers / 2; a > want+1 || c > want || a+c < 2*want {
		t.Errorf("%d and %d lines for %d and %d requests", a, c, want+1, want)
	}
	if reopened < 2 {
		t.Errorf("rotated only %d times", reopened)
	}
	if isCut(open, 0) {
		t.Error("a rotation cut a connection")
	}
	if users := connections.Connections().Users; users["ak-a1"] < 1 {
		t.Errorf("open connections %v", users)
	}
}

// alsoCount shows each batch of lines on its way to the ledger.
type alsoCount struct {
	*accesslog.Log
	see func([]accesslog.Line)
}

func (a alsoCount) Run(ctx context.Context, emit func([]accesslog.Line)) error {
	return a.Log.Run(ctx, func(lines []accesslog.Line) { a.see(lines); emit(lines) })
}

// Xray's own probes, and a reverse tunnel to a peer: a customer sent into it
// comes out at the peer, never from this node, whether it is connected or not.
func TestRealXrayTunnelAndProbes(t *testing.T) {
	h := newMachine(t)
	source := os.Getenv("AKASTR_XRAY")
	web := website(t)
	h.hosts, h.trusted = filepath.Join(t.TempDir(), "hosts"), filepath.Join(t.TempDir(), "ca.pem")
	certificate := borrow(t, "1.1.1.1:443", "www.google.com", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	if err := errors.Join(os.WriteFile(h.hosts, []byte("1.1.1.1 www.google.com\n"), 0o644), os.WriteFile(h.trusted, certificate, 0o644)); err != nil {
		t.Fatal(err)
	}
	// The site the probes ask for has port 443.
	at444 := func(out string) string { return strings.Replace(out, `"port":443`, `"port":444`, 1) }
	customers(t, source, map[string]string{"2001": at444(realityOut(aliceID)), "2002": at444(realityOut(bobID))})
	h.expect(map[string]string{inA: realTarget(realityTarget("444", alice+","+bob+","+tunnel("ak-t1", "ak-t-peer"))),
		keyRouting: `{"default_outbound":"direct","outbounds":[{"tag":"ak-o-up","config":{"protocol":"freedom"}},` +
			`{"tag":"ak-o-down","config":{"protocol":"socks","settings":{"address":"127.0.0.1","port":9}}}],"rules":[{"users":["ak-b2"],"outbound":"ak-t-peer"}]}`})
	health := func() string {
		results, err := h.m.outboundHealth(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range results {
			up := "?"
			if r.Up != nil {
				up = fmt.Sprint(*r.Up, r.DelayMS != nil)
			}
			out = append(out, r.Tag+" "+up)
		}
		return strings.Join(out, ", ")
	}
	waitFor(t, "the first probes", func() bool { return health() == "ak-o-down false false, ak-o-up true true, ak-t-peer false false" })

	bobs := through(t, "127.0.0.1:2002", nil)
	if n, err := fetch(bobs, web+"/1000", 0); err == nil {
		t.Fatalf("%d bytes came through a tunnel nobody is connected to", n)
	}
	peer(t, source, `{"log":{"loglevel":"warning"},"outbounds":[{"tag":"direct","protocol":"freedom","settings":{"firewall":[{"action":"allow"}],"redirect":"1.1.1.1:9081"}},{"tag":"tunnel",`+
		strings.Replace(strings.Replace(at444(realityOut(testUUID)), `"flow":"xtls-rprx-vision",`, "", 1), `"encryption":"none"`, `"encryption":"none","reverse":{"tag":"from-node"}`, 1)+
		`}],"routing":{"rules":[{"inboundTag":["from-node"],"outboundTag":"direct"}]}}`)
	exit := listen(t, "1.1.1.1:9081")
	go func() {
		_ = http.Serve(exit, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("peer")) }))
	}()
	waitFor(t, "the tunnel", func() bool { n, err := fetch(bobs, web+"/1000", 0); return err == nil && n == len("peer") })
	if got := health(); !strings.HasSuffix(got, "ak-t-peer ?") {
		t.Fatalf("health %s", got)
	}
	if n, err := fetch(through(t, "127.0.0.1:2001", nil), web+"/1000", 0); err != nil || n != 1000 {
		t.Fatalf("another customer: %d bytes, %v", n, err)
	}
	// A pass leaves the outbound the tunnel brought alone.
	before, _ := h.process(t.Context())
	d := h.m.stored().document
	have, err := h.m.control.state(t.Context(), d.accountsOf())
	if err != nil || !d.changeFrom(have).empty() {
		t.Fatalf("with a tunnel connected: %+v, %v", d.changeFrom(have), err)
	}
	if after, _ := h.process(t.Context()); after.id != before.id {
		t.Fatal("Xray was restarted")
	}
}

// A site with both kinds of address is reached over IPv4, for TCP and UDP
// alike; one with only IPv6 over that. Newer releases start with IPv6 if
// nothing is set, and many nodes' IPv6 is not where customers expect to come
// out.
func TestRealXrayPrefersIPv4(t *testing.T) {
	h := newMachine(t)
	website(t)
	h.hosts, h.trusted = filepath.Join(t.TempDir(), "hosts"), "/dev/null"
	if err := os.WriteFile(h.hosts, []byte("2606:4700:4700::1111 both.test six.test\n1.1.1.1 both.test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	customers(t, os.Getenv("AKASTR_XRAY"), map[string]string{"2001": realityOut(aliceID)})
	h.expect(map[string]string{inA: realTarget(realityTarget("443", alice))})
	for _, c := range []struct{ name, address string }{{"both.test", "1.1.1.1"}, {"six.test", "2606:4700:4700::1111"}} {
		tcp := listen(t, net.JoinHostPort(c.address, "9090"))
		reached := make(chan struct{}, 1)
		go func() {
			_ = http.Serve(tcp, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached <- struct{}{} }))
		}()
		if _, err := fetch(through(t, "127.0.0.1:2001", nil), "http://"+c.name+":9090/", 0); err != nil || len(reached) != 1 {
			t.Errorf("TCP to %s did not arrive at %s: %v", c.name, c.address, err)
		}
		udp, err := net.ListenPacket("udp", net.JoinHostPort(c.address, "9091"))
		if err != nil {
			t.Fatal(err)
		}
		defer udp.Close()
		sendUDP(t, "127.0.0.1:2001", c.name, 9091)
		_ = udp.SetReadDeadline(time.Now().Add(3 * time.Second))
		if n, _, err := udp.ReadFrom(make([]byte, 100)); err != nil || n != len("hello") {
			t.Errorf("UDP to %s did not arrive at %s: %v", c.name, c.address, err)
		}
	}
}

// sendUDP sends one packet to a name through a SOCKS port.
func sendUDP(t *testing.T, address, name string, port int) {
	t.Helper()
	control, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { control.Close() })
	answer := make([]byte, 100)
	ask := func(request []byte) int {
		_, _ = control.Write(request)
		n, err := control.Read(answer)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	ask([]byte{5, 1, 0})
	n := ask([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0})
	relay, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", int(answer[n-2])<<8|int(answer[n-1])))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { relay.Close() })
	packet := append([]byte{0, 0, 0, 3, byte(len(name))}, name...)
	_, _ = relay.Write(append(append(packet, byte(port>>8), byte(port)), "hello"...))
}
