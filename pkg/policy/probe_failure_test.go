package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/mcp-gateway/pkg/desktop"
)

// fakeDesktopBackend answers the Desktop backend routes the policy
// client selection touches. mode selects the /features answer and can
// be changed between assertions.
type fakeDesktopBackend struct {
	mu   sync.Mutex
	mode string // "error", "disabled", "enabled"
}

func (b *fakeDesktopBackend) setMode(mode string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mode = mode
}

func (b *fakeDesktopBackend) currentMode() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mode
}

func (b *fakeDesktopBackend) handler() http.Handler {
	mux := http.NewServeMux()
	// /ping keeps Desktop detection true on Linux.
	mux.HandleFunc("/ping", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{}`)
	})
	mux.HandleFunc("/features", func(w http.ResponseWriter, _ *http.Request) {
		switch b.currentMode() {
		case "error":
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"message":"backend unavailable"}`)
		case "disabled":
			fmt.Fprint(w, `{"MCPGovernance":{"enabled":false}}`)
		default:
			fmt.Fprint(w, `{"MCPGovernance":{"enabled":true}}`)
		}
	})
	// On a probe failure this fake engine would allow, and on a readable
	// feature flag it denies. That tells apart "deny without asking" from
	// "ask the engine and use its denial".
	mux.HandleFunc("/mcp/policy/evaluate", func(w http.ResponseWriter, _ *http.Request) {
		decision := Decision{Allowed: false, Reason: "denied by test policy"}
		if b.currentMode() == "error" {
			decision = Decision{Allowed: true, Reason: "engine would allow"}
		}
		_ = json.NewEncoder(w).Encode(decision)
	})
	return mux
}

// startFakeDesktop serves the fake backend on the unix socket the
// gateway resolves through desktop.Paths.
func startFakeDesktop(t *testing.T, b *fakeDesktopBackend) {
	t.Helper()
	sockPath := desktop.Paths().BackendSocket
	require.NoError(t, os.MkdirAll(filepath.Dir(sockPath), 0o755))
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	srv := &http.Server{Handler: b.handler()}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = os.Remove(sockPath)
	})
}

// auditRecordingClient records audit events for the deny-all audit test.
type auditRecordingClient struct {
	events []AuditEvent
}

func (*auditRecordingClient) Evaluate(context.Context, Request) (Decision, error) {
	return Decision{Allowed: true}, nil
}

func (*auditRecordingClient) EvaluateBatch(context.Context, []Request) ([]Decision, error) {
	return nil, nil
}

func (c *auditRecordingClient) SubmitAudit(_ context.Context, event AuditEvent) error {
	c.events = append(c.events, event)
	return nil
}

func TestDenyAllClientForwardsAuditWithDenyReason(t *testing.T) {
	recorder := &auditRecordingClient{}
	client := DenyAllClient{AuditClient: recorder}

	err := client.SubmitAudit(context.Background(), AuditEvent{
		Trigger:    ActionInvoke,
		ServerName: "demo",
		ToolName:   "dangerous_tool",
		Result:     AuditResultAllowed,
		Reason:     "caller supplied reason",
	})
	require.NoError(t, err)
	require.Len(t, recorder.events, 1)
	require.Equal(t, AuditResultDenied, recorder.events[0].Result)
	require.Equal(t, AuditOutcomePolicyError, recorder.events[0].OutcomeReason)
	require.Equal(t, DenyAllReason, recorder.events[0].Reason)
}

// TestNewDefaultClientGovernanceProbe covers the three answers the
// MCPGovernance feature probe can produce. An unreadable probe result
// means the governance state is unknown, so it must not install the
// allow-all NoopClient: the gateway has to deny until it can find out
// whether a policy applies.
func TestNewDefaultClientGovernanceProbe(t *testing.T) {
	if runtime.GOOS != "linux" {
		// The Linux backend socket lives under HOME, so the test can
		// redirect it; the project's test job runs on Linux.
		t.Skip("Desktop backend socket on this platform is outside the test home")
	}
	if os.Getenv("DOCKER_MCP_IN_CONTAINER") == "1" {
		t.Skip("Desktop detection is forced off in container mode")
	}
	// Point Desktop path resolution at a controlled home so the fake
	// backend socket never touches a real Docker Desktop install.
	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, err := os.Stat("/run/host-services/backend.sock"); err == nil {
		t.Skip("LinuxKit backend socket takes precedence over HOME")
	}
	sockPath := desktop.Paths().BackendSocket
	if !strings.HasPrefix(sockPath, home+string(os.PathSeparator)) {
		t.Skipf("resolved backend socket %q is outside the test home", sockPath)
	}

	backend := &fakeDesktopBackend{}
	startFakeDesktop(t, backend)
	ctx := context.Background()
	req := Request{Server: "demo", Tool: "dangerous_tool", Action: ActionInvoke}

	t.Run("probe_error_fails_closed", func(t *testing.T) {
		backend.setMode("error")
		client := NewDefaultClient(ctx)

		_, isNoop := client.(NoopClient)
		require.False(t, isNoop, "an unreadable probe must not install the allow-all client")
		require.Equal(t, "policy.DenyAllClient", fmt.Sprintf("%T", client),
			"an unreadable probe must install the deny-all client")

		decision, err := client.Evaluate(ctx, req)
		require.NoError(t, err)
		require.False(t, decision.Allowed, "evaluation must be denied when the probe failed")
		require.Equal(t, "policy unavailable: governance feature probe failed", decision.Reason)

		decisions, err := client.EvaluateBatch(ctx, []Request{req, req})
		require.NoError(t, err)
		require.Len(t, decisions, 2)
		for _, d := range decisions {
			require.False(t, d.Allowed, "batch evaluation must be denied when the probe failed")
		}
	})

	t.Run("governance_disabled_keeps_no_policy_behavior", func(t *testing.T) {
		backend.setMode("disabled")
		client := NewDefaultClient(ctx)

		_, isNoop := client.(NoopClient)
		require.True(t, isNoop, "an explicitly disabled feature keeps the documented no-policy client")

		decision, err := client.Evaluate(ctx, req)
		require.NoError(t, err)
		require.True(t, decision.Allowed)
	})

	t.Run("governance_enabled_asks_the_policy_engine", func(t *testing.T) {
		backend.setMode("enabled")
		client := NewDefaultClient(ctx)

		require.IsType(t, &DesktopClient{}, client,
			"governance enabled must install the Desktop policy client")

		decision, err := client.Evaluate(ctx, req)
		require.NoError(t, err)
		require.False(t, decision.Allowed, "the Desktop client must return the engine's decision")
	})
}
