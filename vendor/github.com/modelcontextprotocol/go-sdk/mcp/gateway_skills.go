package mcp

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/internal/jsonrpc2"
)

// GatewaySkillsParams preserves the standard pagination and request metadata.
type GatewaySkillsParams struct {
	Meta
	Cursor string `json:"cursor,omitempty"`
	URI    string `json:"uri,omitempty"`
}

func (*GatewaySkillsParams) isParams() {}

// GatewaySkillsResult preserves extension fields unknown to this SDK revision.
type GatewaySkillsResult map[string]json.RawMessage

func (*GatewaySkillsResult) isResult() {}
func (r *GatewaySkillsResult) GetMeta() map[string]any {
	var m map[string]any
	_ = json.Unmarshal((*r)["_meta"], &m)
	return m
}
func (r *GatewaySkillsResult) SetMeta(m map[string]any) {
	if *r == nil {
		*r = GatewaySkillsResult{}
	}
	b, _ := json.Marshal(m)
	(*r)["_meta"] = b
}

type GatewaySkillsHandler func(context.Context, string, *ServerSession, *GatewaySkillsParams) (*GatewaySkillsResult, error)

func (ss *ServerSession) gatewaySkillsList(ctx context.Context, p *GatewaySkillsParams) (*GatewaySkillsResult, error) {
	return ss.gatewaySkillsCall(ctx, "skills/list", p)
}
func (ss *ServerSession) gatewaySkillsGet(ctx context.Context, p *GatewaySkillsParams) (*GatewaySkillsResult, error) {
	return ss.gatewaySkillsCall(ctx, "skills/get", p)
}
func (ss *ServerSession) gatewaySkillsCall(ctx context.Context, method string, p *GatewaySkillsParams) (*GatewaySkillsResult, error) {
	if ss.server.opts.GatewaySkillsHandler == nil {
		return nil, jsonrpc2.ErrNotHandled
	}
	return ss.server.opts.GatewaySkillsHandler(ctx, method, ss, p)
}
func (cs *ClientSession) GatewaySkillsList(ctx context.Context, p *GatewaySkillsParams) (*GatewaySkillsResult, error) {
	return handleSend[*GatewaySkillsResult](ctx, "skills/list", &ClientRequest[*GatewaySkillsParams]{Session: cs, Params: p})
}
func (cs *ClientSession) GatewaySkillsGet(ctx context.Context, p *GatewaySkillsParams) (*GatewaySkillsResult, error) {
	return handleSend[*GatewaySkillsResult](ctx, "skills/get", &ClientRequest[*GatewaySkillsParams]{Session: cs, Params: p})
}
