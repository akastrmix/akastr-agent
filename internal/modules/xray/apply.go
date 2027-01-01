package xray

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	osuser "os/user"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/akastrmix/akastr-agent/internal/layout"
)

const (
	// verifyWait bounds how long a started Xray may take to serve everything
	// it should.
	verifyWait = 20 * time.Second
	verifyPoll = 250 * time.Millisecond
	// restartLimit bounds stopping, starting and checking Xray.
	restartLimit = 50 * time.Second
)

// Apply converges the node to the targets. Every pass compares the running
// Xray with them again and changes only what differs, so a customer notices
// nothing of another's change.
func (m *Module) Apply(ctx context.Context, raw map[string]json.RawMessage) (map[string]string, error) {
	p := newPass(raw)
	stored := m.stored()
	documents := []document{stored.document}
	defer func() { m.conclude(p.reason(documents...), p.waiting, m.stored().document) }()
	if !m.host.installed() {
		p.fail(p.keys, codeNotInstalled, "节点上没有 Xray 服务或它的目录，请重跑安装命令")
		return p.result()
	}
	running, err := m.host.process(ctx)
	if err != nil {
		slog.Warn("Xray service unreadable", "error", err.Error())
		p.fail(p.keys, codeApplyFailed, "读不到 Xray 服务的状态")
		return p.result()
	}
	t := decodeTargets(raw)
	replacement, available := m.prepareRelease(p, t.release, running)
	if !available {
		return p.result()
	}
	asked := m.restartAsked(p, t.release)
	if asked && replacement == "" {
		m.due = true
	}
	want, wanted := t.settings(stored.settings)
	emails := t.emails(stored.settings)
	inEffect, tried := false, false
	if !wanted {
		p.fail(p.configured(), codeApplyFailed, "分流、转发或入站的设置不可用，无法启动 Xray")
	} else {
		documents = append(documents, want.document(m.paths))
		var chosen settings
		if chosen, tried = m.choose(ctx, p, t, want, stored, running); tried {
			inEffect = m.converge(ctx, p, chosen, emails, stored, running)
		}
	}
	switch {
	case running == nil:
	case replacement != "":
		// Replacing it is the restart asked for as well.
		if !m.replace(ctx, p, *t.release, replacement, emails) && asked {
			m.due = true
			m.signal()
		}
	case !tried && m.due && stored.settings != nil:
		// A restart asked for does not wait for settings that cannot be
		// applied: they may be why it was asked.
		m.relaunch(ctx, p, stored.document, emails, running)
	}
	// An inbound without a usable target has accounts that may be disabled,
	// which only its target would name.
	if inEffect && len(t.held) == 0 {
		if err := m.traffic.keepOnly(emails); err != nil {
			slog.Error("Xray traffic counts keep accounts that are gone", "error", err.Error())
		}
	}
	return p.result()
}

// storedConfig is the configuration Xray starts from next: the last one the
// module applied.
type storedConfig struct {
	document document
	// settings are the parts it was written from, nil when nothing usable is
	// stored.
	settings *settings
	raw      []byte
}

func (m *Module) stored() storedConfig {
	raw, err := os.ReadFile(m.paths.ConfigFile())
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("stored Xray configuration unreadable", "error", err.Error())
		}
		return storedConfig{}
	}
	d, err := decodeDocument(raw)
	if err == nil {
		var s settings
		if s, err = d.settings(); err == nil {
			return storedConfig{document: d, settings: &s, raw: raw}
		}
	}
	slog.Warn("stored Xray configuration unusable", "error", err.Error())
	return storedConfig{}
}

// store writes the configuration where only root and Xray's own user read it.
func (m *Module) store(d document) error {
	// Readable before it is in place: Xray may start at any moment.
	next := m.paths.ConfigFile() + ".new"
	if err := layout.WriteFile(next, d.encode(), 0o600); err != nil {
		return err
	}
	if err := m.share(next); err != nil {
		return err
	}
	if err := os.Rename(next, m.paths.ConfigFile()); err != nil {
		return err
	}
	return layout.SyncDirectory(m.paths.ConfigDir())
}

// shareWithXray lets Xray's group read a file.
func shareWithXray(path string) error {
	group, err := osuser.LookupGroup(layout.XrayUser)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(group.Gid)
	if err != nil {
		return err
	}
	if err := os.Chown(path, 0, gid); err != nil {
		return err
	}
	return os.Chmod(path, 0o640)
}

// changed are the keys whose settings differ between two configurations, all
// of them when there is no earlier one.
func (p *pass) changed(want settings, last *settings) map[string]bool {
	if last == nil {
		return p.configured()
	}
	keys := map[string]bool{
		keyRouting:  !equal(want.routing, last.routing),
		keyForwards: !equal(want.forwards, last.forwards),
	}
	for key := range p.keys {
		if id, found := strings.CutPrefix(key, inboundPrefix); found {
			now, listens := want.inbounds[id]
			before, listened := last.inbounds[id]
			keys[key] = listens != listened || !equal(now, before)
		}
	}
	for key, differs := range keys {
		if !differs {
			delete(keys, key)
		}
	}
	return keys
}

// choose settles which configuration to run: the wanted one, or the wanted
// inbounds with the routing and forwards that worked last when Xray refuses
// it. One wrong rule then holds up no account. ok is false when neither can
// run; what runs then goes on as it is.
func (m *Module) choose(ctx context.Context, p *pass, t targets, want settings, stored storedConfig, running *process) (chosen settings, ok bool) {
	last, inEffect := stored.settings, stored.settings
	if running == nil {
		inEffect = nil
	}
	conflicts := t.conflicts()
	if len(conflicts) > 0 {
		p.fail(conflicts, codeTargetInvalid, "同一个账号或反向隧道标签出现在两个入站里，或入站超过 64 个")
		p.fail(p.changed(want, inEffect), codeApplyFailed, "")
		return settings{}, false
	}
	if shared, reason := want.sharedPorts(); len(shared) > 0 {
		p.fail(shared, codePortTaken, reason)
		p.fail(p.changed(want, inEffect), codeApplyFailed, "")
		return settings{}, false
	}
	chosen = want
	if err := m.test(ctx, want, stored); err != nil {
		var refused invalid
		if !errors.As(err, &refused) {
			slog.Warn("Xray configuration not tested", "error", err.Error())
			p.fail(p.changed(want, inEffect), codeApplyFailed, "没能运行 Xray 测试新设置")
			return settings{}, false
		}
		reason := "Xray 不接受新设置：" + refused.words
		if last != nil {
			chosen.routing, chosen.forwards = last.routing, last.forwards
		}
		shared, _ := chosen.sharedPorts()
		if last == nil || (equal(chosen.routing, want.routing) && equal(chosen.forwards, want.forwards)) || len(shared) > 0 || m.test(ctx, chosen, stored) != nil {
			p.fail(p.changed(want, inEffect), codeConfigRejected, reason)
			return settings{}, false
		}
		p.fail(p.changed(want, &chosen), codeConfigRejected, reason)
	}
	pid := 0
	if running != nil {
		pid = running.pid
	}
	ports := chosen.ports()
	_, taken, err := m.host.ports(pid, allPorts(ports))
	if err != nil {
		slog.Warn("listening ports unreadable", "error", err.Error())
		p.fail(p.changed(want, inEffect), codeApplyFailed, "读不到本机正在监听的端口")
		return settings{}, false
	}
	if len(taken) > 0 {
		var busy []string
		for key, list := range ports {
			for _, port := range list {
				if name, found := taken[port]; found {
					p.fail(map[string]bool{key: true}, codePortTaken, "")
					if name != "" {
						name = "（" + name + "）"
					}
					busy = append(busy, port.String()+name)
				}
			}
		}
		slices.Sort(busy)
		if running == nil {
			p.waiting = allPorts(ports)
		}
		p.because("端口被别的程序占用：" + strings.Join(busy, "、"))
		p.fail(p.changed(want, inEffect), codeApplyFailed, "")
		return settings{}, false
	}
	return chosen, true
}

func allPorts(ports map[string][]listenPort) []listenPort {
	var all []listenPort
	for _, list := range ports {
		all = append(all, list...)
	}
	return all
}

// sharedPorts finds keys that would listen on the same port. Xray would not
// complain: it opens the port twice, and connections land on either.
func (s settings) sharedPorts() (keys map[string]bool, reason string) {
	keys = map[string]bool{}
	users := map[listenPort][]string{}
	for key, list := range s.ports() {
		for _, port := range list {
			users[port] = append(users[port], key)
		}
	}
	var twice []string
	for port, list := range users {
		if len(list) > 1 {
			twice = append(twice, port.String())
			for _, key := range list {
				keys[key] = true
			}
		}
	}
	slices.Sort(twice)
	return keys, "两项设置用了同一个端口：" + strings.Join(twice, "、")
}

// test has the program that would run a configuration build it, unless it is
// the stored one or passed before.
func (m *Module) test(ctx context.Context, s settings, stored storedConfig) error {
	d := s.document(m.paths)
	raw := d.encode()
	dir := m.programs.current()
	passed := dir + "\n" + string(raw)
	if bytes.Equal(raw, stored.raw) || m.tested == passed {
		return nil
	}
	if err := m.control.test(ctx, dir, d.forTest()); err != nil {
		return err
	}
	m.tested = passed
	return nil
}

// repair remembers one try to bring a running Xray to its configuration, so
// that the same try is not made over and over.
type repair struct{ config, process string }

// converge brings Xray to the chosen settings, reads them back and reports
// whether all of them are in effect. emails are all accounts of the targets.
func (m *Module) converge(ctx context.Context, p *pass, chosen settings, emails map[string]bool, stored storedConfig, running *process) bool {
	d := chosen.document(m.paths)
	if running == nil || m.restartDue(d, stored, running) {
		return m.relaunch(ctx, p, d, emails, running)
	}
	// Counters first, then what the next start uses, then the running Xray:
	// one that restarts by itself in between comes back with the change, and
	// counts what the new accounts carry.
	missing, err := change{}, m.traffic.admit(ctx, emails, m.read)
	if errors.As(err, new(saveError)) {
		slog.Error("no new account is let in", "error", err.Error())
		p.fail(p.configured(), codeApplyFailed, "写不了流量计数文件")
		return false
	}
	if err == nil {
		if !bytes.Equal(d.encode(), stored.raw) {
			if err := m.store(d); err != nil {
				slog.Error("Xray configuration not stored", "error", err.Error())
				p.fail(p.changed(chosen, stored.settings), codeApplyFailed, "写不了 Xray 的配置文件")
				return false
			}
		}
		missing, err = m.hotUpdate(ctx, d)
	}
	if err == nil && missing.empty() {
		m.suspect, m.restarted = repair{}, repair{}
		return true
	}
	if err != nil {
		slog.Warn("Xray hot update incomplete", "error", err.Error())
	}
	// A restart cuts off everyone on the node. It comes only once a second
	// pass finds the same Xray still different, and once for one
	// configuration: when that did not help, the next would not either.
	now := repair{config: string(d.encode()), process: running.id}
	switch {
	case m.restarted == now:
		m.incomplete(p, missing, err, codeRestartFailed, "重启后仍与设置不一致")
	case m.suspect != now:
		m.suspect = now
		m.incomplete(p, missing, err, codeApplyFailed, "新设置没有全部生效，稍后重试")
	default:
		slog.Warn("restarting Xray, which stays different from its configuration")
		return m.relaunch(ctx, p, d, emails, running)
	}
	return false
}

// incomplete gives the code to the keys that are not in effect, or to all
// when Xray does not say what it has.
func (m *Module) incomplete(p *pass, missing change, err error, code, reason string) {
	keys, retired := missing.keys(p.named)
	if missing.empty() && err != nil {
		keys, retired = p.configured(), true
		reason += "：Xray 的控制接口没有应答"
	}
	p.fail(keys, code, reason)
	if retired {
		p.retired = code
	}
}

// hotUpdate makes the running Xray match the configuration and returns what
// it still lacks when read back. An error with nothing missing means it could
// not be read.
func (m *Module) hotUpdate(ctx context.Context, d document) (missing change, err error) {
	have, err := m.control.state(ctx, d.accountsOf())
	if err != nil {
		return change{}, err
	}
	c := d.changeFrom(have)
	if c.empty() {
		return c, nil
	}
	tried := c.hotUpdate(ctx, m.control, d.Routing)
	if have, err = m.control.state(ctx, d.accountsOf()); err != nil {
		return change{}, err
	}
	return d.changeFrom(have), tried
}

// restartDue reports whether the running Xray cannot be brought to the
// configuration while it runs: it started with other fixed settings, or runs
// another release than the current one.
func (m *Module) restartDue(d document, stored storedConfig, running *process) bool {
	if stored.settings != nil && d.fixed() != stored.document.fixed() {
		m.due = true
	}
	return m.due || running.program != m.programs.current()
}

// relaunch stops the running Xray, if there is one, starts it from the
// configuration and reports whether it serves all of it.
func (m *Module) relaunch(ctx context.Context, p *pass, d document, emails map[string]bool, running *process) bool {
	m.launching.Lock()
	defer m.launching.Unlock()
	if running != nil && !m.countBeforeStop(ctx, p, p.configured()) {
		return false
	}
	if err := m.store(d); err != nil {
		slog.Error("Xray configuration not stored", "error", err.Error())
		p.fail(p.configured(), codeApplyFailed, "写不了 Xray 的配置文件")
		return false
	}
	started, err := m.restart(ctx, d, emails)
	if running == nil || (started != nil && started.id != running.id) {
		m.due = false
	}
	m.suspect, m.restarted = repair{}, repair{}
	if err != nil {
		slog.Error("Xray did not come back as configured", "error", err.Error())
		p.fail(p.keys, codeRestartFailed, "Xray 启动后没有恢复正常："+err.Error())
		if started != nil {
			m.restarted = repair{config: string(d.encode()), process: started.id}
		}
		return false
	}
	return true
}

// countBeforeStop takes in what Xray carried since the last minute, which goes
// with its process. One that does not answer cannot say; but with the counts
// not on disk it is not stopped, and the keys say so.
func (m *Module) countBeforeStop(ctx context.Context, p *pass, keys map[string]bool) bool {
	err := m.traffic.collect(ctx, m.read)
	if errors.As(err, new(saveError)) {
		slog.Error("Xray is not restarted", "error", err.Error())
		p.fail(keys, codeApplyFailed, "写不了流量计数文件")
		return false
	}
	if err != nil {
		slog.Warn("the last traffic before a restart is not counted", "error", err.Error())
	}
	return true
}

// restart returns the Xray it started, and an error unless that one serves
// the whole configuration in time. When the Agent is asked to stop meanwhile
// it does not wait for that any more, but Xray is left starting, never stopped.
func (m *Module) restart(ctx context.Context, d document, emails map[string]bool) (*process, error) {
	if ctx.Err() != nil {
		return nil, errStopping
	}
	ctx, cancel := context.WithTimeout(ctx, restartLimit)
	defer cancel()
	// An Xray that keeps failing to start is stopped too, or systemd would
	// start it again meanwhile.
	if err := m.host.stop(ctx); err != nil {
		slog.Error("Xray service did not stop", "error", err.Error())
		if err := m.host.start(context.WithoutCancel(ctx)); err != nil {
			slog.Error("Xray service did not start", "error", err.Error())
		}
		return nil, errors.New("systemd 没能停止它")
	}
	// Nothing runs now, so new counters start where the next process does.
	// They are kept in memory should the disk refuse them: with everyone cut
	// off, starting comes first.
	if err := m.traffic.admit(ctx, emails, nil); err != nil {
		slog.Error("counters of new accounts are not saved yet", "error", err.Error())
	}
	m.started = true
	if err := m.host.start(context.WithoutCancel(ctx)); err != nil {
		slog.Error("Xray service did not start", "error", err.Error())
		return nil, m.withWords(ctx, errors.New("systemd 没能启动它"))
	}
	deadline := time.Now().Add(m.verifyWait)
	for {
		started, err := m.verify(ctx, d)
		if err == nil {
			return started, nil
		}
		if ctx.Err() != nil {
			return started, errStopping
		}
		if time.Now().After(deadline) {
			return started, m.withWords(ctx, err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(verifyPoll):
		}
	}
}

var errStopping = errors.New("Agent 正在停止")

// withWords adds why Xray gave up, when it said so.
func (m *Module) withWords(ctx context.Context, err error) error {
	output, readErr := m.host.output(ctx, 20)
	if readErr != nil || !strings.Contains(output, startFailure) {
		return err
	}
	return fmt.Errorf("%w（%s）", err, failure(output))
}

// verify checks that Xray runs, answers, has all of the configuration and
// listens on every port of it.
func (m *Module) verify(ctx context.Context, d document) (*process, error) {
	started, err := m.host.process(ctx)
	if err != nil || started == nil {
		return nil, errors.New("进程没有在运行")
	}
	have, err := m.control.state(ctx, d.accountsOf())
	if err != nil {
		return started, errors.New("控制接口没有应答")
	}
	if !d.changeFrom(have).empty() {
		return started, errors.New("运行中的设置与配置不一致")
	}
	s, err := d.settings()
	if err != nil {
		return started, err
	}
	wanted := allPorts(s.ports())
	held, _, err := m.host.ports(started.pid, wanted)
	if err != nil {
		return started, errors.New("读不到本机正在监听的端口")
	}
	for _, port := range wanted {
		if !held[port] {
			return started, errors.New("没有监听端口 " + port.String())
		}
	}
	return started, nil
}
