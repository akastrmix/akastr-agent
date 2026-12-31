// Package software reports what a node runs beyond the Agent itself: whether
// the systemd unit is the one this release installs (only a reinstall rewrites
// it), and on a 3x-ui node the panel and Xray versions next to the ones the
// Agent is tested with. Every Agent sends it; no node enables it.
package software

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/akastrmix/akastr-agent/internal/layout"
	"github.com/akastrmix/akastr-agent/internal/module"
	"github.com/akastrmix/akastr-agent/internal/panel"
	"github.com/akastrmix/akastr-agent/internal/xray"
	"github.com/akastrmix/akastr-agent/internal/xray/process"
)

const (
	Kind       = "node.software"
	interval   = 5 * time.Minute
	runTimeout = 10 * time.Second
)

var versionText = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,31}$`)

type report struct {
	UnitCurrent bool      `json:"unit_current"`
	XUI         *versions `json:"xui"`
}

// versions holds null for a version that cannot be read now, such as while
// Xray is not running.
type versions struct {
	Panel       *string `json:"panel"`
	Xray        *string `json:"xray"`
	TestedPanel string  `json:"tested_panel"`
	TestedXray  string  `json:"tested_xray"`
}

// New sends node.software every five minutes and when a session becomes
// ready; xui says whether the node runs the xui module.
func New(paths layout.Layout, xui, xray bool) *module.Latest {
	r := &reader{paths: paths, xui: xui, runsXray: xray}
	return module.NewLatest(Kind, interval, r.read)
}

// reader is used by one reporter goroutine alone. Both versions are read once
// per Xray process: switching Xray or updating the panel restarts it.
type reader struct {
	paths    layout.Layout
	xui      bool
	runsXray bool

	pid         string
	panel, xray *string
	warned      bool
}

func (r *reader) read(ctx context.Context) ([]byte, error) {
	data := report{UnitCurrent: matches(r.paths.UnitFile, r.paths.Unit(r.runsXray)) &&
		(!r.runsXray || matches(r.paths.Xray.UnitFile, r.paths.Xray.Unit()))}
	if r.xui {
		data.XUI = r.versions(ctx)
	}
	return json.Marshal(data)
}

func matches(path, unit string) bool {
	installed, err := os.ReadFile(path)
	return err == nil && string(installed) == unit
}

func (r *reader) versions(ctx context.Context) *versions {
	found := &versions{TestedPanel: panel.TestedVersion, TestedXray: xray.TestedVersion}
	running, err := process.Find("/proc")
	if err != nil {
		return found
	}
	if running.PID() != r.pid {
		r.pid, r.panel, r.xray, r.warned = running.PID(), nil, nil, false
	}
	var failures []error
	if r.xray == nil {
		r.xray, err = r.version(ctx, running.Binary, xrayVersion, "version")
		failures = append(failures, err)
	}
	if r.panel == nil {
		r.panel, err = r.version(ctx, running.PanelBinary, strings.TrimSpace, "-v")
		failures = append(failures, err)
	}
	if err := errors.Join(failures...); err != nil && !r.warned {
		slog.Warn("3x-ui or Xray version unreadable; retrying", "error", err.Error())
		r.warned = true
	}
	found.Panel, found.Xray = r.panel, r.xray
	return found
}

// version runs a program that prints its version and reads it from the output.
func (r *reader) version(ctx context.Context, binary func() (string, error), parse func(string) string, args ...string) (*string, error) {
	path, err := binary()
	if err != nil {
		return nil, err
	}
	output, err := run(ctx, path, args...)
	if err != nil {
		return nil, err
	}
	version := parse(output)
	if !versionText.MatchString(version) {
		return nil, errors.New("the version output cannot be read")
	}
	return &version, nil
}

// xrayVersion reads "Xray 26.7.28 (Xray, Penetrates Everything.) ..." from
// the first line `xray version` prints.
func xrayVersion(output string) string {
	line, _, _ := strings.Cut(output, "\n")
	if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "Xray" {
		return fields[1]
	}
	return ""
}

func run(ctx context.Context, binary string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, binary, args...)
	command.Dir = "/"
	output, err := command.Output()
	return string(output), err
}
