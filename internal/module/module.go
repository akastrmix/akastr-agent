// Package module defines how a node capability plugs into the Agent. Each
// capability is a module under internal/modules, holding all of its code, that
// Cloud switches on by including its configuration section; internal/app wires
// the enabled modules. A module takes any of these shapes:
//
//   - Commands: one-off work that must not run twice, such as ChangeIP;
//   - Desired: Cloud-owned targets the module converges to and may reapply;
//   - Reporter: facts the node observes and reports on its own;
//   - Worker: local work that follows the node itself, such as its traffic;
//   - Queries: a question Cloud asks and the module answers at once, keeping
//     nothing, such as a diagnostics script.
package module

import (
	"context"
	"encoding/json"

	"github.com/akastrmix/akastr-agent/internal/protocol"
)

// Commands handles one command type that Cloud may offer. Execution, journal
// and replay are owned by internal/operation; a module only runs or recovers.
type Commands interface {
	CommandType() string
	ExclusiveGroup() string
	// Validate rejects a malformed payload before the offer is accepted.
	Validate(payload json.RawMessage) error
	// Accepting reports whether a new command may be accepted now.
	Accepting() bool
	Run(context.Context, protocol.OperationOffer) protocol.ExecutionResult
	// Recover finishes a command whose process stopped while it was running,
	// without repeating its side effect.
	Recover(protocol.OperationOffer) protocol.ExecutionResult
	// Failed is the command type's failed result for an offer that never ran.
	Failed(offer protocol.OperationOffer, code string) protocol.ExecutionResult
}

// Desired handles a module whose Cloud-owned settings are keyed targets that
// Cloud replaces as a whole. internal/desired keeps the targets and decides
// when to apply them; applying the same targets again must change nothing.
type Desired interface {
	// Validate rejects a malformed target before it replaces the previous one.
	Validate(key string, state json.RawMessage) error
	// Apply converges the node to every current target of the module, removing
	// whatever the module owns that no key names. A nil target names a key
	// whose target is unusable: the module leaves what that key covers as it
	// is. Apply returns a stable error code for each key not in its target (a
	// missing key succeeded) and an error when work outside any key, such as a
	// removal, failed and must be retried.
	Apply(ctx context.Context, targets map[string]json.RawMessage) (map[string]string, error)
}

// Pending is the code Apply returns for a key it cannot judge yet because
// work outside Apply, such as a download, is still under way. Cloud is sent
// nothing for it, and the module asks for another pass once that work is done.
const Pending = "pending"

// Waker is a Desired module that asks for a pass itself: one runs at once
// whenever the channel delivers.
type Waker interface {
	Wake() <-chan struct{}
}

// Publish sends one report on the current control session.
type Publish func(protocol.ReportBody) error

// Reporter runs for the life of the process and sends facts it observes as
// reports, resending each until Cloud acknowledges its report_id.
type Reporter interface {
	Run(ctx context.Context, publish Publish) error
	// ControlReady wakes the reporter when a session becomes ready.
	ControlReady()
	// Acknowledge settles a stored report; false means another module sent it.
	Acknowledge(reportID string) (bool, error)
	// UpdateSafe refuses a process replacement while its work must finish first.
	UpdateSafe() error
}

// Worker runs for the life of the process and stops when ctx ends; returning
// earlier stops the process, like a reporter.
type Worker interface {
	Run(ctx context.Context) error
}

// Starter is a worker whose start must be done before the Agent reaches Cloud:
// the channel closes once it is, whatever the outcome.
type Starter interface {
	Started() <-chan struct{}
}

// Queries answers one request message type on the session it arrived on.
// Nothing is kept: an answer lost with the session is simply asked again, so
// only work that is safe to repeat may be a query.
type Queries interface {
	// Types names the request message and the message that answers it.
	Types() (request, answer string)
	// Validate rejects a malformed request; the session then ends, as for any
	// malformed message.
	Validate(body json.RawMessage) error
	// Answer runs a validated request. ctx ends with the session.
	Answer(ctx context.Context, body json.RawMessage) any
}
