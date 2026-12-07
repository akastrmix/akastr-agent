package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/akastrmix/akastr-agent/internal/app"
	"github.com/akastrmix/akastr-agent/internal/identity"
	"github.com/akastrmix/akastr-agent/internal/layout"
	"github.com/akastrmix/akastr-agent/internal/lifecycle"
	"github.com/akastrmix/akastr-agent/internal/transport"
	"github.com/akastrmix/akastr-agent/internal/update"
)

// CandidateTimeout bounds how long an update candidate may take to be accepted
// by Cloud. When it expires the candidate exits and systemd restarts the active
// slot, which is still the previous deployment.
const CandidateTimeout = 45 * time.Second

type Options struct {
	ConfigPath string
	Version    string
	Layout     layout.Layout
	Exec       func(binary, configPath string) error
	Logger     *slog.Logger
}

// Run owns the business connection, the updater and, for a candidate, its
// activation.
func Run(ctx context.Context, options Options) error {
	paths := options.Layout
	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(os.Stderr, nil))
		// The modules log through the default logger: one format in the journal.
		slog.SetDefault(logger)
	}
	model, err := app.Load(options.ConfigPath)
	if err != nil {
		return err
	}
	cfg := model.Config
	credentials, err := identity.Load(paths.IdentityFile)
	if err != nil {
		return err
	}
	if credentials.AgentID != cfg.AgentID {
		return errors.New("configured node ID does not match the local identity")
	}
	slot, candidate, err := paths.Candidate(options.ConfigPath)
	if err != nil {
		return err
	}
	target := update.TargetName(options.Version, cfg.ConfigurationRevision)
	failCandidate := func(code string) {
		if candidate && update.RecordCandidateFailure(paths, target, code) != nil {
			logger.Error("update candidate failure was not recorded", "code", code)
		}
	}
	gate := lifecycle.New()
	nudges := make(chan struct{}, 1)
	nudge := func() {
		select {
		case nudges <- struct{}{}:
		default:
		}
	}
	updater := &update.Updater{
		ControlEndpoint: cfg.ControlEndpoint, Identity: credentials,
		Version: options.Version, Revision: cfg.ConfigurationRevision,
		ConfigPath: options.ConfigPath, Layout: paths, Lifecycle: gate,
		Exec: options.Exec, Logger: logger,
	}
	runtime, err := app.BuildRuntime(model, paths)
	if err != nil {
		if candidate {
			failCandidate("candidate_runtime_invalid")
			return err
		}
		// Keep updating so a release or configuration change can repair the node;
		// with no module running there is no work to protect.
		logger.Error("local runtime unavailable; updates remain active", "code", "runtime_initialization_failed", "error", err.Error())
		if err := notifyReady("Modules unavailable; waiting for an update"); err != nil {
			return err
		}
		return updater.Loop(ctx, nudges)
	}
	updater.CheckSafe = runtime.UpdateSafe
	removeStaleAssets := func() {
		if err := model.RemoveStaleAssets(paths); err != nil {
			logger.Warn("stale module assets remain", "error", err.Error())
		}
	}
	committed := make(chan struct{})
	if !candidate {
		close(committed)
		removeStaleAssets()
	}
	onReady := func() error {
		select {
		case <-committed:
		default:
			// The candidate is accepted by Cloud; make it the deployment systemd
			// restarts before it handles any business message. The installer's
			// lock keeps a concurrent reinstall from clearing the slot it activates.
			if err := activate(paths, slot); err != nil {
				failCandidate("candidate_activation_failed")
				return err
			}
			close(committed)
			logger.Info("Agent update activated", "target", target)
			if err := update.ForgetAttempts(paths); err != nil {
				logger.Warn("update leftovers remain", "error", err.Error())
			}
			removeStaleAssets()
		}
		nudge()
		return nil
	}
	client, err := transport.New(transport.Options{
		Endpoint: cfg.ControlEndpoint, Identity: credentials,
		Version: options.Version, ConfigurationRevision: cfg.ConfigurationRevision,
		Runtime:   runtime,
		Lifecycle: gate, OnReady: onReady, OnSessionEnd: nudge, Logger: logger,
	})
	if err != nil {
		return err
	}
	if err := notifyReady("Running"); err != nil {
		return err
	}
	deadline := time.Duration(0)
	if candidate {
		deadline = CandidateTimeout
	}
	err = supervise(ctx, client.Run, func(ctx context.Context) error { return updater.Loop(ctx, nudges) }, committed, deadline)
	if errors.Is(err, errCandidateTimeout) {
		failCandidate("candidate_not_ready")
	}
	return err
}

func activate(paths layout.Layout, slot string) error {
	lock, err := paths.Lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	return paths.Activate(slot)
}

var errCandidateTimeout = errors.New("Agent update candidate was not accepted by Cloud in time")

// supervise runs the control connection and the updater until either stops.
// The updater starts only once the deployment is committed, so a candidate
// never updates itself; an uncommitted candidate stops at its deadline.
func supervise(ctx context.Context, control, updates func(context.Context) error, committed <-chan struct{}, deadline time.Duration) error {
	runContext, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 2)
	go func() { done <- control(runContext) }()
	go func() {
		select {
		case <-committed:
			done <- updates(runContext)
		case <-runContext.Done():
			done <- runContext.Err()
		}
	}()
	var expired <-chan time.Time
	if deadline > 0 {
		timer := time.NewTimer(deadline)
		defer timer.Stop()
		expired = timer.C
	}
	running := 2
	stop := func() {
		cancel()
		for ; running > 0; running-- {
			<-done
		}
	}
	activated := committed
	for {
		select {
		case <-activated:
			activated, expired = nil, nil
		case <-expired:
			// Activation may have happened at the same moment as the deadline.
			select {
			case <-committed:
				activated, expired = nil, nil
				continue
			default:
			}
			stop()
			return errCandidateTimeout
		case err := <-done:
			running--
			stop()
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
	}
}
