package xray

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/akastrmix/akastr-agent/internal/download"
	"github.com/akastrmix/akastr-agent/internal/layout"
	"github.com/akastrmix/akastr-agent/internal/state"
)

const (
	codeDownloadFailed = "xray_download_failed"
	codeRolledBack     = "xray_rolled_back"

	// Where releases come from is fixed: Cloud names versions, never addresses.
	xrayReleases = "https://github.com/XTLS/Xray-core/releases/download"
	ruleReleases = "https://github.com/Loyalsoldier/v2ray-rules-dat/releases/download"

	// Several times what they are; more is not a release.
	maxArchive = 128 << 20
	maxProgram = 256 << 20
	maxRules   = 256 << 20

	// downloadRetry is the least time between two attempts at one release.
	// The engine asks later each time.
	downloadRetry = 25 * time.Second
	releaseFile   = "release.json"
)

// files is the release without the restart asked for, which changes no file.
func (r release) files() release {
	r.RestartSeq = 0
	return r
}

func (r release) String() string { return r.XrayVersion + " / " + r.GeodataVersion }

// programs are the two directories a release can be in. current points to the
// one in use; the other holds the one before, until the next takes its place.
type programs struct {
	paths  layout.Xray
	client func() *http.Client
	// xray and rules are the addresses of xrayReleases and ruleReleases.
	xray, rules string
}

func newPrograms(paths layout.Xray) *programs {
	return &programs{paths: paths, client: download.Client, xray: xrayReleases, rules: ruleReleases}
}

// current is the directory in use, empty when there is none.
func (p *programs) current() string {
	dir, err := filepath.EvalSymlinks(filepath.Join(p.paths.ProgramDir(), currentDir))
	if err != nil {
		return ""
	}
	return dir
}

func (p *programs) other() string {
	if a := filepath.Join(p.paths.ProgramDir(), "a"); p.current() != a {
		return a
	}
	return filepath.Join(p.paths.ProgramDir(), "b")
}

// releaseIn reads which release fills a directory. The file is written last,
// so a directory without it is not whole.
func releaseIn(dir string) (release, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, releaseFile))
	var r release
	if err != nil || json.Unmarshal(raw, &r) != nil {
		return release{}, false
	}
	return r, true
}

// activate has the next start of Xray use a directory.
func (p *programs) activate(dir string) error {
	link := filepath.Join(p.paths.ProgramDir(), currentDir)
	_ = os.Remove(link + ".new")
	if err := os.Symlink(filepath.Base(dir), link+".new"); err != nil {
		return err
	}
	if err := os.Rename(link+".new", link); err != nil {
		return err
	}
	return layout.SyncDirectory(p.paths.ProgramDir())
}

// part is one file of a release: how to get it, and whether the release in use
// has the same one already.
type part struct {
	name   string
	file   download.File
	shared bool
}

func (p *programs) parts(want release) []part {
	const agent = "Akastr-Agent"
	have, _ := releaseIn(p.current())
	rules := p.rules + "/" + want.GeodataVersion
	return []part{
		{"xray", download.File{URL: p.xray + "/v" + want.XrayVersion + "/Xray-linux-64.zip", UserAgent: agent, SHA256: want.XraySHA256, Limit: maxArchive},
			have.XraySHA256 == want.XraySHA256},
		{"geoip.dat", download.File{URL: rules + "/geoip.dat", UserAgent: agent, SHA256: want.GeoIPSHA256, Limit: maxRules},
			have.GeoIPSHA256 == want.GeoIPSHA256},
		{"geosite.dat", download.File{URL: rules + "/geosite.dat", UserAgent: agent, SHA256: want.GeoSiteSHA256, Limit: maxRules},
			have.GeoSiteSHA256 == want.GeoSiteSHA256},
	}
}

func (p *programs) downloadDir() string { return filepath.Join(p.paths.ProgramDir(), "download") }

// fetch downloads what the release in use does not share with the wanted one.
func (p *programs) fetch(ctx context.Context, want release) error {
	parts := p.parts(want)
	download.KeepOnly(p.downloadDir(), parts[0].file, parts[1].file, parts[2].file)
	client := p.client()
	defer client.CloseIdleConnections()
	for _, part := range parts {
		if part.shared {
			continue
		}
		if err := download.Fetch(ctx, client, part.file, p.downloadDir()); err != nil {
			return fmt.Errorf("%s: %w", part.name, err)
		}
	}
	return nil
}

// install fills the directory not in use from what was fetched. Only now does
// the release before the current one go.
func (p *programs) install(want release) error {
	dir := p.other()
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	// Xray's own user has to reach what the Agent's umask would hide.
	if err := errors.Join(os.Mkdir(dir, 0o755), os.Chmod(dir, 0o755)); err != nil {
		return err
	}
	parts := p.parts(want)
	for _, part := range parts {
		fetched, target := part.file.Path(p.downloadDir()), filepath.Join(dir, part.name)
		var err error
		switch {
		case part.shared:
			err = os.Link(filepath.Join(p.current(), part.name), target)
		case part.name == "xray":
			err = unpack(fetched, target)
		default:
			err = errors.Join(os.Chmod(fetched, 0o644), os.Rename(fetched, target))
		}
		if err != nil {
			return fmt.Errorf("%s: %w", part.name, err)
		}
	}
	raw, _ := json.Marshal(want.files())
	if err := layout.WriteFile(filepath.Join(dir, releaseFile), raw, 0o644); err != nil {
		return err
	}
	_ = os.Remove(parts[0].file.Path(p.downloadDir()))
	return errors.Join(layout.SyncDirectory(dir), layout.SyncDirectory(p.paths.ProgramDir()))
}

// unpack writes the program out of the official archive.
func unpack(archive, target string) error {
	reader, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer reader.Close()
	source, err := reader.Open("xray")
	if err != nil {
		return err
	}
	defer source.Close()
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	defer file.Close()
	size, err := io.Copy(file, io.LimitReader(source, maxProgram+1))
	if err == nil && size > maxProgram {
		err = errors.New("the program is too large")
	}
	return errors.Join(err, file.Chmod(0o755), file.Sync())
}

// downloads gets releases outside Apply, which they would outlast, one at a
// time.
type downloads struct {
	programs *programs
	kick     chan struct{}

	// mu is held while the directory not in use is filled, so a pass never
	// sees it change under a release it means to start.
	mu   sync.Mutex
	want release
	busy bool
	// err is why the last attempt at want failed, at when.
	err error
	at  time.Time
}

// ask starts getting a release unless that is under way, and returns why the
// last attempt at it failed, nil for a first one still running.
func (d *downloads) ask(want release) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.want != want {
		d.want, d.busy, d.err = want, false, nil
	}
	if !d.busy && (d.err == nil || time.Since(d.at) >= downloadRetry) {
		d.busy = true
		select {
		case d.kick <- struct{}{}:
		default:
		}
	}
	return d.err
}

// ready reports whether the directory not in use holds a release, and keeps
// it there: a download still running for another one will not replace it.
func (d *downloads) ready(want release) (dir string, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	dir = d.programs.other()
	if have, whole := releaseIn(dir); !whole || have != want {
		return "", false
	}
	d.want, d.busy, d.err = want, false, nil
	return dir, true
}

// run gets what is asked for until ctx ends, and calls done after each
// attempt.
func (d *downloads) run(ctx context.Context, done func()) {
	cancel, finished := func() {}, make(chan struct{})
	close(finished)
	defer func() { cancel(); <-finished }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.kick:
		}
		// Another release is wanted now, or the same once more.
		cancel()
		<-finished
		d.mu.Lock()
		want := d.want
		d.mu.Unlock()
		attempt, stop := context.WithCancel(ctx)
		cancel, finished = stop, make(chan struct{})
		go func() {
			defer close(finished)
			if d.get(attempt, want) && attempt.Err() == nil {
				done()
			}
		}()
	}
}

// get makes one attempt and reports whether its release was still wanted.
func (d *downloads) get(ctx context.Context, want release) bool {
	slog.Info("downloading Xray", "release", want.String())
	err := d.programs.fetch(ctx, want)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.want != want || !d.busy {
		return false
	}
	if err == nil {
		err = d.programs.install(want)
	}
	if err != nil {
		slog.Warn("Xray not downloaded", "release", want.String(), "error", err.Error())
	}
	d.busy, d.err, d.at = false, err, time.Now()
	return true
}

// history is what the node remembers of releases across Agent restarts.
type history struct {
	Schema int `json:"schema"`
	// RestartSeq is the last restart asked for that was carried out, nil
	// before the first target.
	RestartSeq *int64 `json:"restart_seq"`
	// Failed is a target whose program did not start, not to be tried again.
	Failed *failedRelease `json:"failed"`
}

type failedRelease struct {
	Release release `json:"release"`
	Reason  string  `json:"reason"`
}

type memory struct {
	file *state.JSONFile
	history
}

// openMemory starts empty when the file is lost: a restart already carried
// out is not repeated, and a release that failed is tried once more.
func openMemory(dir string) *memory {
	m := &memory{file: state.NewJSONFile(filepath.Join(dir, "state.json"))}
	found, err := m.file.Load(&m.history)
	if err != nil || (found && m.Schema != 1) {
		slog.Error("Xray release history is lost", "error", err)
		m.history = history{}
	}
	m.Schema = 1
	return m
}

func (m *memory) save(h history) error {
	if err := m.file.Save(h); err != nil {
		return err
	}
	m.history = h
	return nil
}

// prepareRelease sees to it that a program is there, and starts the download
// of the release wanted. replacement is the directory of one that is ready to
// replace the running one. available is false until there is any program.
func (m *Module) prepareRelease(p *pass, want *release, running *process) (replacement string, available bool) {
	have, whole := releaseIn(m.programs.current())
	key := map[string]bool{keyRelease: true}
	if want != nil {
		m.forgetFailure(*want)
	}
	if want != nil && !(whole && have == want.files()) {
		next, ready := m.downloads.ready(want.files())
		switch {
		case m.memory.Failed != nil:
			p.fail(key, codeRolledBack, m.memory.Failed.Reason)
		case !ready:
			if err := m.downloads.ask(want.files()); err != nil {
				p.fail(key, codeDownloadFailed, "下载 Xray "+want.String()+" 失败，会自动重试："+err.Error())
			} else {
				p.pend(key)
				p.because("正在下载 Xray " + want.String())
			}
		case running != nil:
			replacement = next
		default:
			// Nothing runs that could be cut off or gone back to.
			if err := m.programs.activate(next); err != nil {
				slog.Error("Xray release not put in place", "error", err.Error())
				p.fail(key, codeApplyFailed, "写不了 Xray 的程序目录")
			} else {
				whole, m.tested = true, ""
			}
		}
	}
	if !whole {
		p.pend(p.configured())
	}
	return replacement, whole
}

// forgetFailure lets a release that failed be tried again once Cloud wants
// anything else, be it only another restart.
func (m *Module) forgetFailure(want release) {
	if m.memory.Failed == nil || m.memory.Failed.Release == want {
		return
	}
	h := m.memory.history
	h.Failed = nil
	if err := m.memory.save(h); err != nil {
		slog.Error("Xray release history not saved", "error", err.Error())
		m.memory.history = h
	}
}

// restartAsked reports whether the owner asked for a restart that was not
// carried out yet, and remembers it first: one that fails is not repeated.
func (m *Module) restartAsked(p *pass, want *release) bool {
	if want == nil || (m.memory.RestartSeq != nil && want.RestartSeq <= *m.memory.RestartSeq) {
		return false
	}
	asked := m.memory.RestartSeq != nil
	h := m.memory.history
	h.RestartSeq = &want.RestartSeq
	if err := m.memory.save(h); err != nil {
		slog.Error("Xray restart not recorded", "error", err.Error())
		p.fail(map[string]bool{keyRelease: true}, codeApplyFailed, "写不了 Xray 模块的状态文件")
		return false
	}
	return asked
}

// replace moves the running Xray to the release in dir with the settings it
// has, and back if the new program does not serve them in time. It reports
// whether Xray was restarted at all.
func (m *Module) replace(ctx context.Context, p *pass, want release, dir string, emails map[string]bool) bool {
	key := map[string]bool{keyRelease: true}
	stored := m.stored()
	if stored.settings == nil {
		p.fail(key, codeApplyFailed, "没有可用的 Xray 配置")
		return false
	}
	d := stored.document
	if err := m.control.test(ctx, dir, d.forTest()); err != nil {
		var refused invalid
		if errors.As(err, &refused) {
			p.fail(key, codeConfigRejected, "Xray "+want.String()+" 不接受现有设置："+refused.words)
		} else {
			slog.Warn("new Xray release not tested", "error", err.Error())
			p.fail(key, codeApplyFailed, "没能运行新的 Xray 测试现有设置")
		}
		return false
	}

	m.launching.Lock()
	defer m.launching.Unlock()
	if !m.countBeforeStop(ctx, p, key) {
		return false
	}
	previous := m.programs.current()
	if err := m.programs.activate(dir); err != nil {
		slog.Error("Xray release not put in place", "error", err.Error())
		p.fail(key, codeApplyFailed, "写不了 Xray 的程序目录")
		return false
	}
	m.due, m.tested = false, ""
	err := m.restartWithin(ctx, d, emails)
	if err == nil {
		slog.Info("Xray replaced", "release", want.String())
		// Settings only the new release takes need not wait for the next pass.
		m.signal()
		return true
	}
	before, _ := releaseIn(previous)
	reason := "Xray " + want.String() + " 没能启动，已换回 " + before.String() + "：" + err.Error()
	slog.Error("new Xray release did not start; going back", "release", want.String(), "error", mask(err.Error(), d))
	h := m.memory.history
	h.Failed = &failedRelease{Release: want, Reason: shorten(mask(reason, d), maxReason)}
	if err := m.memory.save(h); err != nil {
		// Kept in memory, so at least this process does not try again.
		slog.Error("failed Xray release not recorded", "error", err.Error())
		m.memory.history = h
	}
	p.fail(key, codeRolledBack, reason)
	if err = m.programs.activate(previous); err == nil {
		err = m.restartWithin(ctx, d, emails)
	}
	if err != nil {
		p.fail(p.keys, codeRestartFailed, "换回的 Xray 没有恢复正常："+err.Error())
	}
	return true
}

// restartWithin restarts Xray to the end, even when the Agent is asked to
// stop meanwhile.
func (m *Module) restartWithin(ctx context.Context, d document, emails map[string]bool) error {
	limited, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartLimit)
	defer cancel()
	_, err := m.restart(limited, d, emails)
	return err
}
