package xray

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/akastrmix/akastr-agent/internal/module"
	xrayuser "github.com/akastrmix/akastr-agent/internal/xray"
	"github.com/akastrmix/akastr-agent/internal/xray/ledger"
)

const (
	// KindStatus reports whether Xray runs and why not, each account's
	// traffic and its open connections.
	KindStatus     = "xray.status"
	statusInterval = time.Minute
	statusTimeout  = 30 * time.Second
	// Leaves room for the envelope within protocol.MaxMessage.
	maxReport = 900 << 10

	stateRunning = "running"
	stateWaiting = "waiting"
	stateFailed  = "failed"
)

type status struct {
	State       string           `json:"state"`
	Reason      *string          `json:"reason"`
	StartedAt   *time.Time       `json:"started_at"`
	Version     *string          `json:"version"`
	Traffic     []accountTraffic `json:"traffic"`
	Connections connections      `json:"connections"`
}

// connections are the accounts' open TCP connections; an account left out has
// none, unless ErrorCode says why they cannot all be found.
type connections struct {
	ErrorCode *string             `json:"error_code"`
	Clients   []clientConnections `json:"clients"`
}

type clientConnections struct {
	Email       string `json:"email"`
	Connections int    `json:"connections"`
}

// Status reports each minute even when nothing changed: Cloud reads speed
// from the difference between two reports, so an idle minute must say so. Its
// tick is also what counts the traffic.
type Status struct {
	*module.Latest
	m           *Module
	connections func() ledger.Connections
}

var _ module.Reporter = (*Status)(nil)

func NewStatus(m *Module, connections func() ledger.Connections) *Status {
	s := &Status{m: m, connections: connections}
	s.Latest = module.NewLatest(KindStatus, statusInterval, s.sample)
	return s
}

// UpdateSafe holds a process replacement back while Xray is being restarted:
// the one that began it must see it through.
func (s *Status) UpdateSafe() error {
	if !s.m.launching.TryLock() {
		return errors.New("Xray is being restarted")
	}
	s.m.launching.Unlock()
	return nil
}

func (s *Status) sample(ctx context.Context) ([]byte, error) {
	data, err := s.read(ctx)
	if err != nil {
		slog.Warn("Xray status unavailable", "error", err.Error())
	}
	return data, err
}

func (s *Status) read(ctx context.Context) ([]byte, error) {
	// In the middle of a restart Xray is neither running nor failed.
	s.m.launching.Lock()
	defer s.m.launching.Unlock()
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()

	collected := s.m.traffic.collect(ctx, s.m.read)
	var unsaved saveError
	if collected != nil && !errors.Is(collected, errNotRunning) {
		slog.Warn("Xray traffic not counted this time", "error", collected.Error())
	}
	report := status{State: stateFailed, Traffic: s.m.traffic.report(), Connections: ownedConnections(s.connections())}
	running, err := s.m.host.process(ctx)
	waiting, reason := s.m.situation()
	switch {
	case err != nil:
		reason = cmp.Or(reason, "读不到 Xray 服务的状态")
	case running == nil && waiting:
		report.State = stateWaiting
	case running == nil:
		reason = cmp.Or(reason, s.m.withWords(ctx, errors.New("Xray 没有在运行")).Error())
	case collected == nil:
		report.State = stateRunning
	case errors.As(collected, &unsaved):
		report.State = stateRunning
		reason = cmp.Or(reason, "写不了流量计数文件，用量暂时不更新")
	default:
		reason = cmp.Or(reason, "Xray 的控制接口没有应答")
	}
	if running != nil {
		report.StartedAt = &running.startedAt
		if version := programVersion(running.program); version != "" {
			report.Version = &version
		}
	}
	if reason = shorten(mask(reason, s.m.stored().document), maxReason); reason != "" {
		report.Reason = &reason
	}
	data, err := json.Marshal(report)
	if err == nil && len(data) > maxReport {
		err = errors.New("the report is too large")
	}
	return data, err
}

func ownedConnections(c ledger.Connections) connections {
	out := connections{Clients: []clientConnections{}}
	switch {
	case c.Kernel != nil:
		out.ErrorCode = new("xray_connections_unavailable")
	case c.Log != nil:
		out.ErrorCode = new("xray_log_unavailable")
	}
	for email, n := range c.Users {
		if xrayuser.Owned(email) {
			out.Clients = append(out.Clients, clientConnections{Email: email, Connections: n})
		}
	}
	slices.SortFunc(out.Clients, func(a, b clientConnections) int { return strings.Compare(a.Email, b.Email) })
	return out
}

// programVersion is the Xray version in a program directory, as the release
// that filled it was named.
func programVersion(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, "release.json"))
	var r release
	if err != nil || json.Unmarshal(raw, &r) != nil {
		return ""
	}
	return r.XrayVersion
}
