package app

import (
	"context"
	"fmt"
	"net/http"

	"github.com/akastrmix/akastr-agent/internal/config"
	"github.com/akastrmix/akastr-agent/internal/layout"
)

// Model is a validated configuration: the node envelope and its enabled modules.
type Model struct {
	Config  config.Config
	modules modules
}

func Load(configPath string) (*Model, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	return NewModel(cfg)
}

func NewModel(cfg config.Config) (*Model, error) {
	parsed, err := parseModules(cfg.Modules)
	if err != nil {
		return nil, err
	}
	parsed.controlEndpoint = cfg.ControlEndpoint
	return &Model{Config: cfg, modules: parsed}, nil
}

// HostRequirements lists the commands the enabled modules need and the Debian
// packages that provide them.
func (m *Model) HostRequirements() (commands, packages []string) {
	return m.modules.hostCommands()
}

// RunsXray says whether the installer must provide the Xray service.
func (m *Model) RunsXray() bool { return m.modules.xray != nil }

// Prepare fetches pinned module assets and checks that this binary can run the
// configuration here. Installers and update candidates run it before switching.
func Prepare(ctx context.Context, model *Model, paths layout.Layout, client *http.Client) error {
	if err := model.modules.prepare(ctx, paths, client); err != nil {
		return err
	}
	if _, err := BuildRuntime(model, paths); err != nil {
		return fmt.Errorf("validate runtime dependencies: %w", err)
	}
	return nil
}
