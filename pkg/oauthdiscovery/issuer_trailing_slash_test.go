package oauthdiscovery

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/docker/mcp-gateway/pkg/remoteurl"
)

// Reproduces https://github.com/docker/mcp-gateway/issues/647: the server's 401
// carries no resource_metadata, its protected resource metadata is served only at
// the root well-known path, and its authorization server issuer is the origin with
// a trailing slash.
func TestDiscoverOriginIssuerWithTrailingSlash(t *testing.T) {
	t.Setenv(remoteurl.AllowInsecureRemoteURLEnv, "1")

	var origin string
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource":              origin + "/",
			"authorization_servers": []string{origin + "/"},
		})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 origin + "/",
			"authorization_endpoint": origin + "/authorize",
			"token_endpoint":         origin + "/token",
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	origin = srv.URL

	d, err := DiscoverOAuthRequirements(t.Context(), origin+"/mcp")
	require.NoError(t, err)
	require.Equal(t, origin+"/", d.Issuer)
}
