package oauthdiscovery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	oauthhelpers "github.com/docker/mcp-gateway-oauth-helpers"

	"github.com/docker/mcp-gateway/pkg/desktop"
	"github.com/docker/mcp-gateway/pkg/remoteurl"
)

// Discovery contains the standard OAuth discovery result plus metadata used
// for secure token lifecycle operations that is not represented by the
// oauth-helpers v0.0.3 Discovery type.
type Discovery struct {
	oauthhelpers.Discovery
	RevocationEndpoint                     string
	RevocationEndpointAuthMethodsSupported []string
}

type authorizationServerMetadata struct {
	oauthhelpers.AuthorizationServerMetadata
	RevocationEndpoint                     string   `json:"revocation_endpoint,omitempty"`
	RevocationEndpointAuthMethodsSupported []string `json:"revocation_endpoint_auth_methods_supported,omitempty"`
}

func DiscoverOAuthRequirements(ctx context.Context, serverURL string) (*Discovery, error) {
	if err := remoteurl.Validate(ctx, serverURL); err != nil {
		return nil, err
	}

	client := newGuardedHTTPClient(ctx, 30*time.Second)

	parsedURL, err := url.Parse(serverURL)
	if err != nil {
		return nil, fmt.Errorf("invalid server URL: %w", err)
	}

	mcpPayload := `{"jsonrpc":"2.0","method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"mcp-gateway","version":"1.0.0"}},"id":1}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL, strings.NewReader(mcpPayload))
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "docker-mcp-gateway/1.0.0")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("connecting to server %s: %w", serverURL, err)
	}
	defer resp.Body.Close()

	wwwAuth := resp.Header.Get("WWW-Authenticate")
	var challenges []oauthhelpers.WWWAuthenticateChallenge
	if wwwAuth != "" {
		challenges, err = oauthhelpers.ParseWWWAuthenticate(wwwAuth)
		if err != nil {
			challenges = nil
		}
	}

	defaultAuthServerURL := fmt.Sprintf("%s://%s", parsedURL.Scheme, parsedURL.Host)

	var resourceMetadata *oauthhelpers.ProtectedResourceMetadata
	authServerURL := defaultAuthServerURL
	resourceMetadataClient := sameOriginHTTPClient(client, serverURL)

	resourceMetadataURL := ""
	if challenges != nil {
		resourceMetadataURL = oauthhelpers.FindResourceMetadataURL(challenges)
	}

	if resourceMetadataURL != "" {
		if err := validateSameOrigin(serverURL, resourceMetadataURL); err != nil {
			return nil, fmt.Errorf("invalid protected resource metadata URL: %w", err)
		}
		resourceMetadata, err = fetchOAuthProtectedResourceMetadata(ctx, resourceMetadataClient, resourceMetadataURL)
		if err != nil {
			return nil, fmt.Errorf("fetching protected resource metadata from %s: %w", resourceMetadataURL, err)
		}
		if err := validateProtectedResource(serverURL, resourceMetadata.Resource); err != nil {
			return nil, err
		}
		if resourceMetadata.AuthorizationServer != "" {
			authServerURL = resourceMetadata.AuthorizationServer
		}
	} else {
		wellKnownURL, buildErr := buildRFC9728WellKnownURL(ctx, serverURL)
		if buildErr != nil {
			return nil, fmt.Errorf("building protected resource metadata URL: %w", buildErr)
		}
		resourceMetadata, err = fetchOAuthProtectedResourceMetadata(ctx, resourceMetadataClient, wellKnownURL)
		if err == nil && resourceMetadata != nil {
			if err := validateProtectedResource(serverURL, resourceMetadata.Resource); err != nil {
				return nil, err
			}
			if resourceMetadata.AuthorizationServer != "" {
				authServerURL = resourceMetadata.AuthorizationServer
			}
		}
	}

	authServerMetadata, err := fetchAuthorizationServerMetadata(ctx, client, authServerURL)
	if err != nil {
		return nil, fmt.Errorf("fetching authorization server metadata from %s: %w", authServerURL, err)
	}

	discovery := &Discovery{
		Discovery: oauthhelpers.Discovery{
			RequiresOAuth: true,

			ResourceURL:         serverURL,
			ResourceServer:      serverURL,
			AuthorizationServer: authServerURL,

			Issuer:                            authServerMetadata.Issuer,
			AuthorizationEndpoint:             authServerMetadata.AuthorizationEndpoint,
			TokenEndpoint:                     authServerMetadata.TokenEndpoint,
			RegistrationEndpoint:              authServerMetadata.RegistrationEndpoint,
			JWKSUri:                           authServerMetadata.JWKSUri,
			ScopesSupported:                   authServerMetadata.ScopesSupported,
			ResponseTypesSupported:            authServerMetadata.ResponseTypesSupported,
			ResponseModesSupported:            authServerMetadata.ResponseModesSupported,
			GrantTypesSupported:               authServerMetadata.GrantTypesSupported,
			TokenEndpointAuthMethodsSupported: authServerMetadata.TokenEndpointAuthMethodsSupported,
			SupportsPKCE:                      slices.Contains(authServerMetadata.CodeChallengeMethodsSupported, "S256"),
			CodeChallengeMethod:               authServerMetadata.CodeChallengeMethodsSupported,
		},
		RevocationEndpoint:                     authServerMetadata.RevocationEndpoint,
		RevocationEndpointAuthMethodsSupported: authServerMetadata.RevocationEndpointAuthMethodsSupported,
	}

	if resourceMetadata != nil {
		if resourceMetadata.Resource != "" {
			discovery.ResourceURL = resourceMetadata.Resource
			discovery.ResourceServer = resourceMetadata.Resource
		}
		if len(resourceMetadata.Scopes) > 0 {
			discovery.Scopes = resourceMetadata.Scopes
		}
	}
	if len(discovery.Scopes) == 0 {
		discovery.Scopes = oauthhelpers.FindRequiredScopes(challenges)
	}
	if err := ValidateDiscovery(ctx, discovery); err != nil {
		return nil, err
	}

	return discovery, nil
}

func ValidateDiscovery(ctx context.Context, discovery *Discovery) error {
	if discovery == nil {
		return fmt.Errorf("OAuth discovery result is empty")
	}

	for _, endpoint := range []struct {
		name   string
		rawURL string
	}{
		{name: "resource", rawURL: discovery.ResourceURL},
		{name: "resource server", rawURL: discovery.ResourceServer},
		{name: "authorization server", rawURL: discovery.AuthorizationServer},
		{name: "authorization endpoint", rawURL: discovery.AuthorizationEndpoint},
		{name: "token endpoint", rawURL: discovery.TokenEndpoint},
		{name: "registration endpoint", rawURL: discovery.RegistrationEndpoint},
		{name: "revocation endpoint", rawURL: discovery.RevocationEndpoint},
	} {
		if endpoint.rawURL == "" {
			continue
		}
		if err := remoteurl.Validate(ctx, endpoint.rawURL); err != nil {
			return fmt.Errorf("invalid OAuth %s: %w", endpoint.name, err)
		}
	}

	return nil
}

func PerformDCR(ctx context.Context, discovery *Discovery, serverName string, redirectURI string) (*oauthhelpers.ClientCredentials, error) {
	if discovery == nil || discovery.RegistrationEndpoint == "" {
		return nil, fmt.Errorf("no registration endpoint found for %s", serverName)
	}
	if err := ValidateDiscovery(ctx, discovery); err != nil {
		return nil, err
	}
	if err := validateRedirectURI(redirectURI); err != nil {
		return nil, fmt.Errorf("invalid redirect URI: %w", err)
	}
	if redirectURI == "" {
		redirectURI = oauthhelpers.DefaultRedirectURI
	}

	registration := oauthhelpers.DCRRequest{
		ClientName:              fmt.Sprintf("MCP Gateway - %s", serverName),
		RedirectURIs:            []string{redirectURI},
		TokenEndpointAuthMethod: "none",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		ClientURI:               "https://github.com/docker/mcp-gateway",
		SoftwareID:              "mcp-gateway",
		SoftwareVersion:         "1.0.0",
		Contacts:                []string{"support@docker.com"},
	}
	if len(discovery.Scopes) > 0 {
		registration.Scope = strings.Join(discovery.Scopes, " ")
	}

	body, err := json.Marshal(registration)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal DCR request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, discovery.RegistrationEndpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create DCR request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "MCP-Gateway/1.0.0")

	client := newGuardedHTTPClient(ctx, 30*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send DCR request to %s: %w", discovery.RegistrationEndpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		errorBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("DCR failed with status %d for %s", resp.StatusCode, serverName)
		}

		errorMsg := string(errorBody)
		var errorResp map[string]any
		if err := json.Unmarshal(errorBody, &errorResp); err == nil {
			if errDesc, ok := errorResp["error_description"].(string); ok {
				errorMsg = errDesc
			} else if errField, ok := errorResp["error"].(string); ok {
				errorMsg = errField
			} else if message, ok := errorResp["message"].(string); ok {
				errorMsg = message
			}
		}

		return nil, fmt.Errorf("DCR failed with status %d for %s: %s", resp.StatusCode, serverName, errorMsg)
	}

	var dcrResponse oauthhelpers.DCRResponse
	if err := json.NewDecoder(resp.Body).Decode(&dcrResponse); err != nil {
		return nil, fmt.Errorf("failed to decode DCR response: %w", err)
	}
	if dcrResponse.ClientID == "" {
		return nil, fmt.Errorf("DCR response missing client_id for %s", serverName)
	}

	return &oauthhelpers.ClientCredentials{
		ClientID:              dcrResponse.ClientID,
		ServerURL:             discovery.ResourceURL,
		IsPublic:              true,
		AuthorizationEndpoint: discovery.AuthorizationEndpoint,
		TokenEndpoint:         discovery.TokenEndpoint,
	}, nil
}

func fetchOAuthProtectedResourceMetadata(ctx context.Context, client *http.Client, metadataURL string) (*oauthhelpers.ProtectedResourceMetadata, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching metadata from %s: %w", metadataURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metadata endpoint returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}

	var metadata oauthhelpers.ProtectedResourceMetadata
	if err := json.Unmarshal(body, &metadata); err != nil {
		return nil, fmt.Errorf("parsing JSON response: %w", err)
	}
	if metadata.Resource == "" {
		return nil, fmt.Errorf("resource field missing in protected resource metadata")
	}
	if metadata.AuthorizationServer == "" {
		if len(metadata.AuthorizationServers) == 0 {
			return nil, fmt.Errorf("authorization_server or authorization_servers field missing in protected resource metadata")
		}
		metadata.AuthorizationServer = metadata.AuthorizationServers[0]
	}

	return &metadata, nil
}

func fetchAuthorizationServerMetadata(ctx context.Context, client *http.Client, authServerURL string) (*authorizationServerMetadata, error) {
	metadataURL, err := buildRFC8414WellKnownURL(ctx, authServerURL)
	if err != nil {
		return nil, fmt.Errorf("building well-known URL: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching metadata from %s: %w", metadataURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("authorization server metadata endpoint returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}

	var metadata authorizationServerMetadata
	if err := json.Unmarshal(body, &metadata); err != nil {
		return nil, fmt.Errorf("parsing JSON response: %w", err)
	}
	if metadata.Issuer == "" {
		return nil, fmt.Errorf("issuer field missing in authorization server metadata")
	}
	if err := validateAuthorizationServerIssuer(authServerURL, metadata.Issuer); err != nil {
		return nil, err
	}
	if metadata.AuthorizationEndpoint == "" {
		return nil, fmt.Errorf("authorization_endpoint field missing in authorization server metadata")
	}
	if metadata.TokenEndpoint == "" {
		return nil, fmt.Errorf("token_endpoint field missing in authorization server metadata")
	}
	if _, err := url.Parse(metadata.Issuer); err != nil {
		return nil, fmt.Errorf("invalid issuer URL: %w", err)
	}

	return &metadata, nil
}

func validateAuthorizationServerIssuer(expected, actual string) error {
	if actual != expected && !sameOriginOnlyIssuer(expected, actual) {
		return fmt.Errorf("authorization server metadata issuer %q does not match requested issuer %q", actual, expected)
	}
	return nil
}

// sameOriginOnlyIssuer reports whether two issuers are the same origin with no
// path, written with and without the trailing slash ("https://as.example" and
// "https://as.example/"). For http and https an empty path and "/" are the same
// URL (RFC 3986 section 6.2.3), so this is the same identifier, not a looser
// match. It matters when the gateway derives the issuer from the server's origin
// (no protected resource metadata) and the authorization server advertises the
// origin with a trailing slash (issue #647). Any non-empty path still has to
// match exactly, so "https://as.example/tenant" never equals
// "https://as.example/tenant/".
func sameOriginOnlyIssuer(expected, actual string) bool {
	e, err := url.Parse(expected)
	if err != nil {
		return false
	}
	a, err := url.Parse(actual)
	if err != nil {
		return false
	}
	originOnly := func(u *url.URL) bool {
		return (u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.Fragment == "" && u.User == nil && !u.ForceQuery
	}
	return originOnly(e) && originOnly(a) &&
		e.Scheme == a.Scheme &&
		strings.EqualFold(e.Host, a.Host)
}

func validateProtectedResource(expected, actual string) error {
	if actual != expected {
		return fmt.Errorf("protected resource metadata resource %q does not match requested resource %q", actual, expected)
	}
	return nil
}

func validateSameOrigin(serverURL, metadataURL string) error {
	server, err := url.Parse(serverURL)
	if err != nil {
		return fmt.Errorf("invalid server URL: %w", err)
	}
	metadata, err := url.Parse(metadataURL)
	if err != nil {
		return fmt.Errorf("invalid metadata URL: %w", err)
	}
	if server.Scheme == "" || server.Hostname() == "" || server.User != nil {
		return fmt.Errorf("server URL must be an absolute URL without user information")
	}
	if metadata.Scheme == "" || metadata.Hostname() == "" || metadata.User != nil {
		return fmt.Errorf("metadata URL must be an absolute URL without user information")
	}

	serverPort := server.Port()
	if serverPort == "" {
		serverPort = defaultPort(server.Scheme)
	}
	metadataPort := metadata.Port()
	if metadataPort == "" {
		metadataPort = defaultPort(metadata.Scheme)
	}
	if !strings.EqualFold(server.Scheme, metadata.Scheme) ||
		!strings.EqualFold(server.Hostname(), metadata.Hostname()) ||
		serverPort != metadataPort {
		return fmt.Errorf("metadata URL %q must use the same origin as MCP server %q", metadataURL, serverURL)
	}
	return nil
}

func sameOriginHTTPClient(client *http.Client, originURL string) *http.Client {
	cloned := *client
	cloned.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		return validateSameOrigin(originURL, req.URL.String())
	}
	return &cloned
}

func defaultPort(scheme string) string {
	switch strings.ToLower(scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func buildRFC9728WellKnownURL(ctx context.Context, resourceURL string) (string, error) {
	parsed, err := url.Parse(resourceURL)
	if err != nil {
		return "", fmt.Errorf("invalid resource URL: %w", err)
	}
	if err := remoteurl.Validate(ctx, resourceURL); err != nil {
		return "", err
	}
	if parsed.Fragment != "" {
		return "", fmt.Errorf("resource URL must not contain fragment")
	}

	resourcePath := parsed.EscapedPath()
	if resourcePath == "/" {
		resourcePath = ""
	}
	metadataURL := fmt.Sprintf("%s://%s/.well-known/oauth-protected-resource%s", parsed.Scheme, strings.ToLower(parsed.Host), resourcePath)
	if parsed.RawQuery != "" {
		metadataURL += "?" + parsed.RawQuery
	}
	return metadataURL, nil
}

func buildRFC8414WellKnownURL(ctx context.Context, issuerURL string) (string, error) {
	parsed, err := url.Parse(issuerURL)
	if err != nil {
		return "", fmt.Errorf("invalid issuer URL: %w", err)
	}
	if err := remoteurl.Validate(ctx, issuerURL); err != nil {
		return "", err
	}
	if parsed.RawQuery != "" {
		return "", fmt.Errorf("issuer URL must not contain query parameters")
	}
	if parsed.Fragment != "" {
		return "", fmt.Errorf("issuer URL must not contain fragment")
	}

	host := strings.ToLower(parsed.Host)
	path := parsed.Path
	if path == "/" {
		path = ""
	}

	return fmt.Sprintf("%s://%s/.well-known/oauth-authorization-server%s", parsed.Scheme, host, path), nil
}

func validateRedirectURI(redirectURI string) error {
	if redirectURI == "" {
		return nil
	}

	parsed, err := url.Parse(redirectURI)
	if err != nil {
		return fmt.Errorf("invalid redirect URI format: %w", err)
	}

	switch parsed.Hostname() {
	case "localhost", "127.0.0.1", "::1", "mcp.docker.com":
		return nil
	default:
		return fmt.Errorf("redirect URI host %q not allowed - must be localhost or mcp.docker.com", parsed.Hostname())
	}
}

func newGuardedHTTPClient(ctx context.Context, timeout time.Duration) *http.Client {
	if proxyDialer := desktop.DockerDesktopProxySocketDialer(ctx); proxyDialer != nil {
		return remoteurl.NewTrustedProxyHTTPClient(timeout, proxyDialer)
	}
	return remoteurl.NewDirectHTTPClient(timeout)
}
