package gateway

import (
	"context"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const instructionsHeader = "This gateway gives access to several MCP servers. " +
	"Each section below holds the instructions of one server, under its name."

// mergeInstructions combines the instructions of several MCP servers into the
// single string a client receives from the gateway. Servers are sorted by
// name, and servers without instructions are skipped. It returns an empty
// string when no server has instructions.
func mergeInstructions(instructions map[string]string) string {
	var names []string
	for name, text := range instructions {
		if strings.TrimSpace(text) != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)

	var b strings.Builder
	b.WriteString(instructionsHeader)
	for _, name := range names {
		b.WriteString("\n\n## ")
		b.WriteString(name)
		b.WriteString("\n\n")
		b.WriteString(strings.TrimSpace(instructions[name]))
	}
	return b.String()
}

// mergedInstructions returns the merged instructions of the MCP servers that
// are enabled right now.
func (g *Gateway) mergedInstructions() string {
	g.capabilitiesMu.RLock()
	defer g.capabilitiesMu.RUnlock()

	return mergeInstructions(g.serverInstructions)
}

// instructionsMiddleware sets the merged instructions of the enabled MCP
// servers on the result of each client's initialize request. The go-sdk only
// reads ServerOptions.Instructions when the server is created, before the
// gateway has started any MCP server, so the instructions are set here
// instead. The text is computed for each initialize, so it stays the same for
// a client session and follows servers added or removed before the next one.
func (g *Gateway) instructionsMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if err != nil || method != "initialize" {
				return result, err
			}

			initResult, ok := result.(*mcp.InitializeResult)
			if !ok || initResult == nil || initResult.Instructions != "" {
				return result, err
			}

			initResult.Instructions = g.mergedInstructions()
			return initResult, nil
		}
	}
}
