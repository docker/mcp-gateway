package policy

import (
	"context"

	"github.com/docker/mcp-gateway/pkg/desktop"
	"github.com/docker/mcp-gateway/pkg/log"
)

// Action identifies the type of operation being evaluated.
// It is optional; when empty callers should treat it as "invoke".
type Action string

const (
	ActionLoad   Action = "load"   // loading/listing configuration/catalog
	ActionInvoke Action = "invoke" // tool invocation (default)
	ActionPrompt Action = "prompt" // prompt retrieval
)

// TargetType identifies the policy target type.
type TargetType string

const (
	// TargetCatalog identifies a catalog target.
	TargetCatalog TargetType = "catalog"
	// TargetWorkingSet identifies a working set target.
	TargetWorkingSet TargetType = "workingSet"
	// TargetServer identifies a server target.
	TargetServer TargetType = "server"
	// TargetTool identifies a tool target.
	TargetTool TargetType = "tool"
)

// Target identifies the policy target for a request.
type Target struct {
	// Type identifies the target type.
	Type TargetType `json:"type,omitempty"`
	// Name identifies the target name.
	Name string `json:"name,omitempty"`
}

// Request is a policy evaluation request.
type Request struct {
	Catalog string `json:"catalog,omitempty"`
	// WorkingSet identifies the working set (profile) for the request.
	WorkingSet string `json:"workingSet,omitempty"`
	Server     string `json:"server,omitempty"`
	// ServerType identifies the server source type for the request.
	ServerType string `json:"serverType,omitempty"`
	// ServerSource identifies the server source for the request.
	ServerSource string `json:"serverSource,omitempty"`
	// Transport identifies the server transport type for the request.
	Transport string `json:"transport,omitempty"`
	// Tool identifies the tool name for the request.
	Tool string `json:"tool,omitempty"`
	// Action identifies the action for the request.
	Action Action `json:"action,omitempty"`
	// Target identifies the policy target for the request.
	Target *Target `json:"target,omitempty"`
}

// Decision is a policy evaluation result.
type Decision struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason,omitempty"`
	// Error is the error string for evaluation failures.
	Error string `json:"error,omitempty"`
}

// Client performs policy checks.
type Client interface {
	// Evaluate performs a single policy evaluation.
	Evaluate(ctx context.Context, req Request) (Decision, error)
	// EvaluateBatch performs multiple policy evaluations in a single call.
	// Returns decisions in the same order as requests.
	EvaluateBatch(ctx context.Context, reqs []Request) ([]Decision, error)
	// SubmitAudit submits a policy audit event.
	SubmitAudit(ctx context.Context, event AuditEvent) error
}

// NoopClient always allows.
type NoopClient struct{}

// Evaluate always returns an allowed decision.
func (NoopClient) Evaluate(_ context.Context, _ Request) (Decision, error) {
	return Decision{Allowed: true}, nil
}

// EvaluateBatch returns allowed decisions for all requests.
func (NoopClient) EvaluateBatch(_ context.Context, reqs []Request) ([]Decision, error) {
	decisions := make([]Decision, len(reqs))
	for i := range decisions {
		decisions[i] = Decision{Allowed: true}
	}
	return decisions, nil
}

// SubmitAudit ignores audit events for the noop client.
func (NoopClient) SubmitAudit(_ context.Context, _ AuditEvent) error {
	return nil
}

// DenyAllClient always denies. It is installed when the governance
// state is unknown (the feature probe failed): the gateway cannot
// tell whether a policy should apply, so nothing is allowed rather
// than everything.
type DenyAllClient struct {
	// AuditClient receives audit events for denied calls. It may be nil
	// when no audit sink is available; in that case the event is logged.
	AuditClient Client
	// Reason overrides the default denial reason.
	Reason string
}

// DenyAllReason explains a denial produced without asking the policy backend.
const DenyAllReason = "policy unavailable: governance feature probe failed"

// denialReason returns the configured reason or the default.
func (c DenyAllClient) denialReason() string {
	if c.Reason != "" {
		return c.Reason
	}
	return DenyAllReason
}

// EvaluationReason exposes the reason used for denied evaluations.
func (c DenyAllClient) EvaluationReason() string {
	return c.denialReason()
}

// Evaluate always returns a denied decision.
func (c DenyAllClient) Evaluate(_ context.Context, _ Request) (Decision, error) {
	return Decision{Allowed: false, Reason: c.denialReason()}, nil
}

// EvaluateBatch returns denied decisions for all requests.
func (c DenyAllClient) EvaluateBatch(_ context.Context, reqs []Request) ([]Decision, error) {
	decisions := make([]Decision, len(reqs))
	for i := range decisions {
		decisions[i] = Decision{Allowed: false, Reason: c.denialReason()}
	}
	return decisions, nil
}

// SubmitAudit records a denial with the deny-all reason. When an audit
// client is configured, the event is forwarded to it; otherwise it is
// written to the gateway log so the deny window is still visible.
func (c DenyAllClient) SubmitAudit(ctx context.Context, event AuditEvent) error {
	event.Result = AuditResultDenied
	event.OutcomeReason = AuditOutcomePolicyError
	event.Reason = c.denialReason()
	if c.AuditClient != nil {
		if err := c.AuditClient.SubmitAudit(ctx, event); err != nil {
			log.Logf("policy audit (deny-all) failed: %v; trigger=%s server=%s tool=%s reason=%s",
				err, event.Trigger, event.ServerName, event.ToolName, event.Reason)
			return err
		}
		return nil
	}
	log.Logf("policy audit (deny-all): trigger=%s server=%s tool=%s reason=%s",
		event.Trigger, event.ServerName, event.ToolName, event.Reason)
	return nil
}

// NewDefaultClient returns a policy client appropriate for the current context.
func NewDefaultClient(ctx context.Context) Client {
	if !desktop.IsRunningInDockerDesktop(ctx) {
		return NoopClient{}
	}
	// Check if governance feature is enabled
	enabled, err := desktop.CheckFeatureFlagIsEnabled(ctx, "MCPGovernance")
	if err != nil {
		// Governance is configured but its state could not be read.
		// That is not the same as governance being disabled: fail
		// closed instead of installing the allow-all client.
		log.Logf("MCP governance feature probe failed: %v; denying all policy checks", err)
		return DenyAllClient{AuditClient: NewDesktopClient()}
	}
	if !enabled {
		// Governance is explicitly disabled: no policy applies.
		return NoopClient{}
	}
	// Log that governance is enabled (only when ON, silent when OFF)
	log.Log("MCP governance enabled, policy evaluation active")
	return NewDesktopClient()
}
