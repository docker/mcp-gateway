package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/docker/mcp-gateway/pkg/catalog"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const skillsExtension = "io.modelcontextprotocol/skills"

var skillsComplete = json.RawMessage(`"complete"`)

const skillsURIBase = "skill://docker-mcp-gateway/"

type skillResource struct {
	uri    string
	digest string
	size   int64
}
type gatewaySkill struct {
	backend   *catalog.ServerConfig
	uri       string
	publicURI string
	entry     json.RawMessage
	files     map[string]skillResource
}

func (g *Gateway) configureSkills(options *mcp.ServerOptions, names string) mcp.Middleware {
	allow := make(map[string]bool)
	for _, name := range strings.Split(names, ",") {
		if name = strings.TrimSpace(name); name != "" {
			allow[name] = true
		}
	}
	// Only expose providers from the fixed file/legacy mode. Profiles are
	// global in the upstream process and do not imply caller isolation.
	_, fileMode := g.configurator.(*FileBasedConfiguration)
	if len(allow) == 0 || !fileMode {
		return nil
	}
	// An agent activating a new profile later cannot add a new skill source.
	active := make(map[string]bool)
	for _, name := range g.configuration.ServerNames() {
		if allow[name] {
			active[name] = true
		}
	}
	allow = active
	if options.Capabilities == nil {
		options.Capabilities = &mcp.ServerCapabilities{Logging: &mcp.LoggingCapabilities{}}
	}
	options.HasResources = true
	options.Capabilities.AddExtension(skillsExtension, nil)
	options.GatewaySkillsHandler = func(ctx context.Context, method string, ss *mcp.ServerSession, p *mcp.GatewaySkillsParams) (*mcp.GatewaySkillsResult, error) {
		if p != nil && p.Cursor != "" {
			return nil, &jsonrpc.Error{Code: -32602, Message: "invalid skills cursor"}
		}
		entries, err := g.listSkills(ctx, ss, allow)
		if err != nil {
			return nil, err
		}
		if method == "skills/list" {
			rows := make([]json.RawMessage, 0, len(entries))
			for _, entry := range entries {
				rows = append(rows, entry.entry)
			}
			payload, err := json.Marshal(rows)
			return &mcp.GatewaySkillsResult{"skills": payload, "resultType": skillsComplete}, err
		}
		if p == nil || p.URI == "" {
			return nil, &jsonrpc.Error{Code: -32602, Message: "missing skill URI"}
		}
		for _, entry := range entries {
			if entry.publicURI != p.URI {
				continue
			}
			client, err := g.clientPool.AcquireClient(ctx, entry.backend, getClientConfig(ss, g.mcpServer))
			if err != nil {
				return nil, fmt.Errorf("skill provider unavailable")
			}
			defer g.clientPool.ReleaseClient(client)
			result, err := client.Session().GatewaySkillsGet(ctx, &mcp.GatewaySkillsParams{URI: entry.uri})
			if err != nil || result == nil {
				return nil, fmt.Errorf("skill lookup failed")
			}
			latest, ok := rewriteSkill(entry.backend, (*result)["skill"])
			if !ok || latest.publicURI != entry.publicURI {
				return nil, fmt.Errorf("skill provider returned a mismatched manifest")
			}
			return &mcp.GatewaySkillsResult{"skill": latest.entry, "resultType": skillsComplete}, nil
		}
		return nil, &jsonrpc.Error{Code: -32602, Message: "unknown skill URI"}
	}
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			r, ok := req.(*mcp.ReadResourceRequest)
			if method != "resources/read" || !ok || r.Params == nil || !strings.HasPrefix(r.Params.URI, skillsURIBase) {
				return next(ctx, method, req)
			}
			entries, err := g.listSkills(ctx, r.Session, allow)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				resource, ok := entry.files[r.Params.URI]
				if !ok {
					continue
				}
				client, err := g.clientPool.AcquireClient(ctx, entry.backend, getClientConfig(r.Session, g.mcpServer))
				if err != nil {
					return nil, fmt.Errorf("skill provider unavailable")
				}
				defer g.clientPool.ReleaseClient(client)
				result, err := client.Session().ReadResource(ctx, &mcp.ReadResourceParams{URI: resource.uri})
				if err != nil || result == nil || len(result.Contents) != 1 || result.Contents[0] == nil || result.Contents[0].URI != resource.uri {
					return nil, fmt.Errorf("invalid skill resource response")
				}
				content := *result.Contents[0]
				data := []byte(content.Text)
				if content.Blob != nil {
					data = content.Blob
				}
				if int64(len(data)) != resource.size || fmt.Sprintf("sha256:%x", sha256.Sum256(data)) != resource.digest {
					return nil, fmt.Errorf("skill resource digest or size does not match the manifest")
				}
				item := map[string]any{"uri": r.Params.URI}
				if content.MIMEType != "" {
					item["mimeType"] = content.MIMEType
				}
				if content.Blob != nil {
					item["blob"] = content.Blob
				} else {
					item["text"] = content.Text
				}
				body, err := json.Marshal([]map[string]any{item})
				return &mcp.GatewaySkillsResult{"contents": body, "resultType": skillsComplete}, err
			}
			return nil, &jsonrpc.Error{Code: -32002, Message: "skill resource not found"}
		}
	}
}

func (g *Gateway) listSkills(ctx context.Context, ss *mcp.ServerSession, allow map[string]bool) ([]gatewaySkill, error) {
	var out []gatewaySkill
	// Snapshot active configuration, not the catalog or registry.
	g.configurationMu.Lock()
	var backends []*catalog.ServerConfig
	for _, name := range g.configuration.ServerNames() {
		if !allow[name] {
			continue
		}
		config, _, found := g.configuration.Find(name)
		if found && config != nil {
			backends = append(backends, config)
		}
	}
	g.configurationMu.Unlock()
	seen := make(map[string]bool)
	for _, backend := range backends {
		err := func() error {
			client, err := g.clientPool.AcquireClient(ctx, backend, getClientConfig(ss, g.mcpServer))
			if err != nil {
				return fmt.Errorf("provider unavailable")
			}
			defer g.clientPool.ReleaseClient(client)
			session := client.Session()
			init := session.InitializeResult()
			if init == nil || init.Capabilities == nil {
				return fmt.Errorf("missing initialized capabilities")
			}
			if _, ok := init.Capabilities.Extensions[skillsExtension]; !ok {
				return nil
			}
			if init.Capabilities.Resources == nil {
				return fmt.Errorf("Skills advertised without Resources")
			}
			cursor := ""
			cursors := make(map[string]bool)
			for page := 0; page < 64; page++ {
				if cursors[cursor] {
					return fmt.Errorf("repeated pagination cursor")
				}
				cursors[cursor] = true
				result, err := session.GatewaySkillsList(ctx, &mcp.GatewaySkillsParams{Cursor: cursor})
				if err != nil || result == nil {
					return fmt.Errorf("skills/list call failed")
				}
				var entries []json.RawMessage
				if json.Unmarshal((*result)["skills"], &entries) != nil || entries == nil {
					return fmt.Errorf("invalid skills/list response")
				}
				for _, entry := range entries {
					row, ok := rewriteSkill(backend, entry)
					if !ok {
						return fmt.Errorf("invalid, unsupported or oversized skill manifest")
					}
					if seen[row.publicURI] {
						return fmt.Errorf("duplicate skill URI")
					}
					if len(out) == 1024 {
						return fmt.Errorf("aggregate exceeds 1024 skills")
					}
					seen[row.publicURI] = true
					out = append(out, row)
				}
				cursor = ""
				if next := (*result)["nextCursor"]; len(next) > 0 && json.Unmarshal(next, &cursor) != nil {
					return fmt.Errorf("invalid pagination cursor")
				}
				if cursor == "" {
					return nil
				}
			}
			return fmt.Errorf("upstream discovery exceeds 64 pages")
		}()
		if err != nil {
			return nil, &jsonrpc.Error{Code: -32000, Message: fmt.Sprintf("skill discovery incomplete for %q: %s", backend.Name, err)}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func namespaceSkillURI(server, raw string) (string, *url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", nil, false
	}
	// Reject ambiguous path representations; clients resolve supporting files
	// relative to the published SKILL.md URI.
	p := strings.TrimPrefix(u.Path, "/")
	if p == "" || strings.ContainsAny(p, "\\\x00") || strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") {
		return "", nil, false
	}
	for _, segment := range strings.Split(p, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", nil, false
		}
	}
	enc := base64.RawURLEncoding.EncodeToString
	origin := enc([]byte(u.Scheme + "://" + u.Host))
	prefix := skillsURIBase + enc([]byte(server)) + "/" + origin + "/"
	if u.Host != "" {
		prefix += url.PathEscape(u.Host) + "/"
	}
	return prefix + strings.TrimPrefix(u.EscapedPath(), "/"), u, true
}

func rewriteSkill(backend *catalog.ServerConfig, raw json.RawMessage) (gatewaySkill, bool) {
	var row gatewaySkill
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return row, false
	}
	var original string
	var fm struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(fields["uri"], &original) != nil || json.Unmarshal(fields["frontmatter"], &fm) != nil || fm.Name == "" {
		return row, false
	}
	public, u, ok := namespaceSkillURI(backend.Name, original)
	if !ok || !strings.HasSuffix(public, "/SKILL.md") || !strings.HasSuffix(public, "/"+fm.Name+"/SKILL.md") {
		return row, false
	}
	dir := strings.TrimSuffix(u.Path, "SKILL.md")
	var entries []map[string]json.RawMessage
	if json.Unmarshal(fields["resources"], &entries) != nil || len(entries) == 0 || len(entries) > 512 {
		return row, false
	}
	files := make(map[string]skillResource)
	var totalBytes int64
	for _, item := range entries {
		var resource skillResource
		if json.Unmarshal(item["uri"], &resource.uri) != nil || json.Unmarshal(item["digest"], &resource.digest) != nil || json.Unmarshal(item["size"], &resource.size) != nil || resource.size < 0 || !strings.HasPrefix(resource.digest, "sha256:") || len(resource.digest) != 71 {
			return row, false
		}
		uri, parsed, ok := namespaceSkillURI(backend.Name, resource.uri)
		if !ok || parsed.Scheme != u.Scheme || parsed.Host != u.Host || !strings.HasPrefix(parsed.Path, dir) {
			return row, false
		}
		if resource.size > 16*1024*1024-totalBytes {
			return row, false
		}
		totalBytes += resource.size
		if _, err := hex.DecodeString(strings.TrimPrefix(resource.digest, "sha256:")); err != nil {
			return row, false
		}
		if _, found := files[uri]; found {
			return row, false
		}
		files[uri] = resource
		item["uri"], _ = json.Marshal(uri)
	}
	if _, ok := files[public]; !ok {
		return row, false
	}
	fields["uri"], _ = json.Marshal(public)
	fields["resources"], _ = json.Marshal(entries)
	entry, err := json.Marshal(fields)
	if err != nil {
		return row, false
	}
	return gatewaySkill{backend: backend, uri: original, publicURI: public, entry: entry, files: files}, true
}
