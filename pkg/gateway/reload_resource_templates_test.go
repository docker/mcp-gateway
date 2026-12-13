package gateway

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddResourceTemplatesKeepsAllFields(t *testing.T) {
	g := &Gateway{
		mcpServer:          mcp.NewServer(&mcp.Implementation{Name: "gateway", Version: "1.0.0"}, nil),
		serverCapabilities: map[string]*ServerCapabilities{},
	}

	listed := mcp.ResourceTemplate{
		Meta:        mcp.Meta{"vendor/key": "value"},
		Annotations: &mcp.Annotations{Audience: []mcp.Role{"assistant"}, Priority: 0.5},
		Description: "One document",
		Icons:       []mcp.Icon{{Source: "https://example.com/icon.png", MIMEType: "image/png"}},
		MIMEType:    "text/markdown",
		Name:        "doc",
		Title:       "Company document",
		URITemplate: "docs://{path}",
	}
	handler := func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{}, nil
	}

	g.addResourceTemplates([]ResourceTemplateRegistration{
		{ServerName: "docs", ResourceTemplate: listed, Handler: handler},
	})

	assert.Equal(t, []string{"docs://{path}"}, g.serverCapabilities["docs"].ResourceTemplateURIs)

	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := g.mcpServer.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	defer serverSession.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	defer clientSession.Close()

	result, err := clientSession.ListResourceTemplates(ctx, nil)
	require.NoError(t, err)
	require.Len(t, result.ResourceTemplates, 1)
	assert.Equal(t, &listed, result.ResourceTemplates[0])
}
