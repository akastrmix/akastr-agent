// Package software reports whether the systemd units on the node are the ones
// this release installs: only a reinstall rewrites them. Every Agent sends
// it; no node enables it.
package software

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/akastrmix/akastr-agent/internal/layout"
	"github.com/akastrmix/akastr-agent/internal/module"
)

const (
	Kind     = "node.software"
	interval = 5 * time.Minute
)

type report struct {
	UnitCurrent bool `json:"unit_current"`
}

// New sends node.software every five minutes and when a session becomes
// ready; xray says whether the node runs the xray module.
func New(paths layout.Layout, xray bool) *module.Latest {
	return module.NewLatest(Kind, interval, func(context.Context) ([]byte, error) {
		return json.Marshal(read(paths, xray))
	})
}

func read(paths layout.Layout, xray bool) report {
	return report{UnitCurrent: matches(paths.UnitFile, paths.Unit(xray)) &&
		(!xray || matches(paths.Xray.UnitFile, paths.Xray.Unit()))}
}

func matches(path, unit string) bool {
	installed, err := os.ReadFile(path)
	return err == nil && string(installed) == unit
}
