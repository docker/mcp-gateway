package gateway

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/mcp-gateway/pkg/catalog"
)

func TestMergeInstructions(t *testing.T) {
	t.Run("no servers", func(t *testing.T) {
		assert.Empty(t, mergeInstructions(nil))
	})

	t.Run("only empty instructions", func(t *testing.T) {
		assert.Empty(t, mergeInstructions(map[string]string{"a": "", "b": "  \n"}))
	})

	t.Run("sorted by server name, empty ones skipped", func(t *testing.T) {
		got := mergeInstructions(map[string]string{
			"search": "Call search_company_docs after reading the domain map.\n",
			"empty":  " ",
			"docs":   "Read knowledge://domain-map first.",
		})

		assert.Equal(t, instructionsHeader+
			"\n\n## docs\n\nRead knowledge://domain-map first."+
			"\n\n## search\n\nCall search_company_docs after reading the domain map.", got)
	})
}

func connectClient(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientSession.Close() })

	return clientSession
}

func TestInstructionsMiddleware(t *testing.T) {
	g := &Gateway{serverInstructions: map[string]string{
		"docs": "Read knowledge://domain-map first.",
	}}

	server := mcp.NewServer(&mcp.Implementation{Name: "gateway", Version: "1.0.0"}, nil)
	server.AddReceivingMiddleware(g.instructionsMiddleware())

	first := connectClient(t, server)
	assert.Equal(t, instructionsHeader+"\n\n## docs\n\nRead knowledge://domain-map first.", first.InitializeResult().Instructions)

	// A server added later shows up for the next client, without restarting
	// the gateway.
	g.capabilitiesMu.Lock()
	g.serverInstructions["search"] = "Search within one scope."
	g.capabilitiesMu.Unlock()

	second := connectClient(t, server)
	assert.Equal(t, instructionsHeader+
		"\n\n## docs\n\nRead knowledge://domain-map first."+
		"\n\n## search\n\nSearch within one scope.", second.InitializeResult().Instructions)
}

func TestInstructionsMiddlewareWithoutInstructions(t *testing.T) {
	g := &Gateway{}

	server := mcp.NewServer(&mcp.Implementation{Name: "gateway", Version: "1.0.0"}, nil)
	server.AddReceivingMiddleware(g.instructionsMiddleware())

	session := connectClient(t, server)
	assert.Empty(t, session.InitializeResult().Instructions)
}

func TestInstructionsMiddlewareKeepsServerOption(t *testing.T) {
	g := &Gateway{serverInstructions: map[string]string{"docs": "from docs"}}

	server := mcp.NewServer(&mcp.Implementation{Name: "gateway", Version: "1.0.0"}, &mcp.ServerOptions{
		Instructions: "set by the embedding program",
	})
	server.AddReceivingMiddleware(g.instructionsMiddleware())

	session := connectClient(t, server)
	assert.Equal(t, "set by the embedding program", session.InitializeResult().Instructions)
}

func TestRemoveServerConfigurationDropsInstructions(t *testing.T) {
	g := &Gateway{
		mcpServer:                   mcp.NewServer(&mcp.Implementation{Name: "gateway", Version: "1.0.0"}, nil),
		configuration:               Configuration{servers: map[string]catalog.Server{"docs": {Image: "mcp/docs"}}},
		serverCapabilities:          map[string]*ServerCapabilities{},
		serverAvailableCapabilities: map[string]*Capabilities{},
		toolRegistrations:           map[string]ToolRegistration{},
		serverInstructions:          map[string]string{"docs": "from docs", "search": "from search"},
	}

	require.NoError(t, g.removeServerConfiguration(context.Background(), "docs"))
	assert.Equal(t, map[string]string{"search": "from search"}, g.serverInstructions)
}
