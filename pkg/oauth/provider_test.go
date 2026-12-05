package oauth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/docker/mcp-gateway/pkg/oauth/dcr"
)

func TestPublicDCRClientSendsClientIDInTokenRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Equal(t, "registered-public-client", r.PostFormValue("client_id"))
		assert.Empty(t, r.PostFormValue("client_secret"))
		assert.Equal(t, "test-verifier", r.PostFormValue("code_verifier"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"test-token","token_type":"bearer"}`))
	}))
	defer server.Close()

	provider := NewDCRProvider(dcr.Client{
		ClientID:      "registered-public-client",
		TokenEndpoint: server.URL,
	}, "http://localhost/callback")
	_, err := provider.Config().Exchange(t.Context(), "test-code", oauth2.VerifierOption("test-verifier"))
	require.NoError(t, err)
}
