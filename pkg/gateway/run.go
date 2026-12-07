package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	seclient "github.com/docker/secrets-engine/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"

	"github.com/docker/mcp-gateway/pkg/desktop"
	"github.com/docker/mcp-gateway/pkg/docker"
	"github.com/docker/mcp-gateway/pkg/gateway/embeddings"
	"github.com/docker/mcp-gateway/pkg/gateway/project"
	"github.com/docker/mcp-gateway/pkg/health"
	"github.com/docker/mcp-gateway/pkg/interceptors"
	"github.com/docker/mcp-gateway/pkg/log"
	"github.com/docker/mcp-gateway/pkg/oauth"
	"github.com/docker/mcp-gateway/pkg/oci"
	"github.com/docker/mcp-gateway/pkg/policy"
	"github.com/docker/mcp-gateway/pkg/telemetry"
	"github.com/docker/mcp-gateway/pkg/user"
)

type ServerSessionCache struct {
	Roots []*mcp.Root
}

// type SubsAction int

// const (
// subscribe   SubsAction = 0
// unsubscribe SubsAction = 1
// )

// type SubsMessage struct {
// uri    string
// action SubsAction
// ss     *mcp.ServerSession
// }

// ServerCapabilities tracks the capabilities registered for a specific server
type ServerCapabilities struct {
	ToolNames            []string
	PromptNames          []string
	ResourceURIs         []string
	ResourceTemplateURIs []string
}

type Gateway struct {
	Options
	docker         docker.Client
	configurator   Configurator
	configuration  Configuration
	clientPool     *clientPool
	mcpServer      *mcp.Server
	policyClient   policy.Client
	policyClientMu sync.RWMutex
	health         health.State
	oauthProviders map[string]*oauth.Provider
	providersMu    sync.RWMutex
	// subsChannel  chan SubsMessage

	sessionCacheMu sync.RWMutex
	sessionCache   map[*mcp.ServerSession]*ServerSessionCache

	// Track registered capabilities per server for proper reload handling
	capabilitiesMu              sync.RWMutex
	serverCapabilities          map[string]*ServerCapabilities
	serverAvailableCapabilities map[string]*Capabilities

	// Track all tool registrations for mcp-exec
	toolRegistrations map[string]ToolRegistration

	// Track ongoing refresh operations per server to prevent concurrent/recursive refreshes
	refreshMu         sync.Mutex
	refreshingServers map[string]bool

	// Protect configuration modifications during profile activation
	configurationMu sync.Mutex

	// embeddings client for vector search
	embeddingsClient *embeddings.VectorDBClient

	// authToken stores the authentication token for SSE/streaming modes
	authToken string
	// authTokenWasGenerated indicates whether the token was auto-generated or from environment
	authTokenWasGenerated bool
}

func NewGateway(config Config, docker docker.Client) *Gateway {
	var configurator Configurator
	if config.WorkingSet != "" {
		configurator = NewWorkingSetConfiguration(config, oci.NewService(), docker)
	} else {
		configurator = &FileBasedConfiguration{
			ServerNames:        config.ServerNames,
			CatalogPath:        config.CatalogPath,
			RegistryPath:       config.RegistryPath,
			ConfigPath:         config.ConfigPath,
			SecretsPath:        config.SecretsPath,
			ToolsPath:          config.ToolsPath,
			OciRef:             config.OciRef,
			MCPRegistryServers: config.MCPRegistryServers,
			Watch:              config.Watch,
			McpOAuthDcrEnabled: config.McpOAuthDcrEnabled,
			docker:             docker,
		}
	}

	g := &Gateway{
		Options:                     config.Options,
		docker:                      docker,
		oauthProviders:              make(map[string]*oauth.Provider),
		configurator:                configurator,
		sessionCache:                make(map[*mcp.ServerSession]*ServerSessionCache),
		serverCapabilities:          make(map[string]*ServerCapabilities),
		serverAvailableCapabilities: make(map[string]*Capabilities),
		toolRegistrations:           make(map[string]ToolRegistration),
		refreshingServers:           make(map[string]bool),
	}
	g.clientPool = newClientPool(config.Options, docker, g)

	return g
}

func (g *Gateway) getPolicyClient() policy.Client {
	g.policyClientMu.RLock()
	defer g.policyClientMu.RUnlock()
	return g.policyClient
}

func (g *Gateway) setPolicyClient(client policy.Client) {
	g.policyClientMu.Lock()
	g.policyClient = client
	g.policyClientMu.Unlock()
}

func (g *Gateway) filterByPolicy(ctx context.Context, cfg *Configuration) {
	if err := cfg.FilterByPolicy(ctx, g.getPolicyClient()); err != nil {
		log.Log("policy filtering failed:", err)
	}
}

func (g *Gateway) Run(ctx context.Context) error {
	// Initialize telemetry
	telemetry.Init()

	if g.getPolicyClient() == nil {
		client := newPolicyClient(ctx)
		g.setPolicyClient(client)
		if denyAll, ok := client.(policy.DenyAllClient); ok {
			submitAuditEvent(client, policy.AuditEvent{
				Result:        policy.AuditResultDenied,
				OutcomeReason: policy.AuditOutcomePolicyError,
				Reason:        denyAll.EvaluationReason(),
				Timestamp:     time.Now().UTC().Format(time.RFC3339),
			})
		}
	}

	// Set up log file redirection if specified
	if g.LogFilePath != "" {
		logFile, err := os.OpenFile(g.LogFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fmt.Errorf("failed to open log file %s: %w", g.LogFilePath, err)
		}
		defer logFile.Close()

		// Create a multi-writer that writes to both stderr and the log file
		multiWriter := io.MultiWriter(os.Stderr, logFile)
		log.SetLogWriter(multiWriter)
	}

	// Initialize embeddings client if feature is enabled and OPENAI_API_KEY is set
	if g.UseEmbeddings {
		if os.Getenv("OPENAI_API_KEY") == "" {
			log.Log("Warning: use-embeddings feature is enabled but OPENAI_API_KEY is not set")
			log.Log("find-tools will not support vector similarity search")
		} else {
			homeDir, err := user.HomeDir()
			if err == nil {
				// Use ~/.docker/mcp as the embeddings directory (vectors.db will be there)
				embeddingsDir := filepath.Join(homeDir, ".docker", "mcp")

				log.Logf("Initializing embeddings client with data directory: %s", embeddingsDir)
				embClient, err := embeddings.NewVectorDBClient(ctx, embeddingsDir, 1536, func(msg string) {
					if g.Verbose {
						log.Log(msg)
					}
				})
				if err != nil {
					log.Logf("Warning: Failed to initialize embeddings client: %v", err)
					log.Log("find-tools will not support vector similarity search")
				} else {
					g.embeddingsClient = embClient
					defer embClient.Close()
					log.Log("Embeddings client initialized successfully")
				}
			}
		}
	}

	// Record gateway start
	transportMode := "stdio"
	if g.Port != 0 {
		transportMode = "sse"
	}

	// Extract working set ID if using WorkingSetConfiguration
	workingSetID := ""
	if wsConfig, ok := g.configurator.(*WorkingSetConfiguration); ok {
		workingSetID = wsConfig.config.WorkingSet
	}

	telemetry.RecordGatewayStart(ctx, transportMode, workingSetID)

	// Start periodic metric export for long-running gateway
	// This is critical because Docker CLI's ManualReader only exports on shutdown
	// which is inappropriate for gateways that can run for hours, days, or weeks
	// ALL gateway run commands are long-lived regardless of transport (stdio, sse, streaming)
	// Even stdio mode runs as long as the client (e.g., Claude Code) is connected
	if !g.DryRun {
		go g.periodicMetricExport(ctx)
	}

	defer g.clientPool.Close()
	defer func() {
		// Clean up all session cache entries
		g.sessionCacheMu.Lock()
		g.sessionCache = make(map[*mcp.ServerSession]*ServerSessionCache)
		g.sessionCacheMu.Unlock()
	}()

	start := time.Now()

	// Listen as early as possible to not lose client connections.
	var ln net.Listener
	if port := g.Port; port != 0 {
		var (
			lc  net.ListenConfig
			err error
		)
		ln, err = lc.Listen(ctx, "tcp", gatewayListenAddress(g.Host, port))
		if err != nil {
			return err
		}
	}

	// Read the configuration.
	configuration, configurationUpdates, stopConfigWatcher, err := g.configurator.Read(ctx)
	if err != nil {
		return err
	}
	g.filterByPolicy(ctx, &configuration)
	g.configuration = configuration
	defer func() { _ = stopConfigWatcher() }()

	// Parse interceptors
	var parsedInterceptors []interceptors.Interceptor
	if len(g.Interceptors) > 0 {
		var err error
		parsedInterceptors, err = interceptors.Parse(g.Interceptors)
		if err != nil {
			return fmt.Errorf("parsing interceptors: %w", err)
		}
		log.Log("- Interceptors enabled:", strings.Join(g.Interceptors, ", "))
	}

	g.mcpServer = mcp.NewServer(&mcp.Implementation{
		Name:    "Docker AI MCP Gateway",
		Version: "2.0.1",
	}, &mcp.ServerOptions{
		SubscribeHandler: func(_ context.Context, req *mcp.SubscribeRequest) error {
			log.Log("- Client subscribed to URI:", req.Params.URI)
			// The MCP SDK doesn't provide ServerSession in SubscribeHandler because it already
			// keeps track of the mapping between ServerSession and subscribed resources in the Server
			// g.subsChannel <- SubsMessage{uri: req.Params.URI, action: subscribe , ss: ss}
			return nil
		},
		UnsubscribeHandler: func(_ context.Context, req *mcp.UnsubscribeRequest) error {
			log.Log("- Client unsubscribed from URI:", req.Params.URI)
			// The MCP SDK doesn't provide ServerSession in UnsubscribeHandler because it already
			// keeps track of the mapping ServerSession and subscribed resources in the Server
			// g.subsChannel <- SubsMessage{uri: req.Params.URI, action: unsubscribe , ss: ss}
			return nil
		},
		RootsListChangedHandler: func(ctx context.Context, req *mcp.RootsListChangedRequest) {
			log.Log("- Client roots list changed")
			// We can't get the ServerSession from the request anymore, so we'll need to handle this differently
			_, _ = req.Session.ListRoots(ctx, &mcp.ListRootsParams{})
		},
		CompletionHandler: nil,
		InitializedHandler: func(_ context.Context, req *mcp.InitializedRequest) {
			clientInfo := req.Session.InitializeParams().ClientInfo
			log.Log(fmt.Sprintf("- Client initialized %s@%s %s", clientInfo.Name, clientInfo.Version, clientInfo.Title))

			// Log current working directory
			if pwd, err := os.Getwd(); err == nil {
				log.Log(fmt.Sprintf("- Current working directory: %s", pwd))
			}

			// Log entire initialize request
			initParams := req.Session.InitializeParams()
			if initParams != nil {
				if initJSON, err := json.MarshalIndent(initParams, "  ", "  "); err == nil {
					log.Log(fmt.Sprintf("- Initialize request:\n  %s", string(initJSON)))
				}
			}

			// Release cached containers when the session disconnects
			ss := req.Session
			go func() {
				_ = ss.Wait() // blocks until the session closes
				log.Log(fmt.Sprintf("- Client disconnected %s@%s, releasing containers", clientInfo.Name, clientInfo.Version))
				g.clientPool.ReleaseClientsForSession(ss)
				g.RemoveSessionCache(ss)
			}()
		},
		HasPrompts:   true,
		HasResources: true,
		HasTools:     true,
	})

	// Add interceptor middleware to the server (includes telemetry)
	middlewares := interceptors.Callbacks(g.LogCalls, g.BlockSecrets, g.OAuthInterceptorEnabled, parsedInterceptors)

	// Add profile loading middleware for initialize method
	if g.UseProfiles {
		middlewares = append(middlewares, g.profileLoadingMiddleware())
	}

	if len(middlewares) > 0 {
		g.mcpServer.AddReceivingMiddleware(middlewares...)
	}

	// Which docker images are used?
	// Pull them and verify them if possible.
	if !g.Static {
		if err := g.pullAndVerify(ctx, configuration); err != nil {
			return err
		}

		// When running in a container, find on which network we are running.
		if os.Getenv("DOCKER_MCP_IN_CONTAINER") == "1" {
			networks, err := g.guessNetworks(ctx)
			if err != nil {
				return fmt.Errorf("guessing network: %w", err)
			}
			g.clientPool.SetNetworks(networks)
		}
	}

	if err := g.reloadConfiguration(ctx, configuration, nil, nil); err != nil {
		return fmt.Errorf("loading configuration: %w", err)
	}

	// When running in Container mode, disable OAuth notification monitoring.
	inContainer := os.Getenv("DOCKER_MCP_IN_CONTAINER") == "1"

	if g.McpOAuthDcrEnabled && !inContainer {
		// Start OAuth notification monitor to receive OAuth related events from Docker Desktop
		// Skip in CE mode (no Desktop to connect to)
		if !oauth.IsCEMode() {
			// Verify Desktop backend is reachable before starting monitor
			if err := desktop.CheckDesktopIsRunning(ctx); err != nil {
				return fmt.Errorf("docker Desktop is not running: %w", err)
			}

			log.Log("- Starting OAuth notification monitor")
			monitor := oauth.NewNotificationMonitor()
			monitor.OnOAuthEvent = func(event oauth.Event) {
				// Route event to specific provider
				g.routeEventToProvider(event)
			}
			monitor.Start(ctx)
		}

		// Start OAuth provider for each OAuth server.
		// Each provider runs in its own goroutine with dynamic timing based on token expiry.
		log.Log("- Starting OAuth provider loops...")

		// Pre-flight check: verify docker pass availability once for all
		// community servers that may need it. Avoids repeated shell-outs.
		hasDockerPass := desktop.CheckHasDockerPass(ctx) == nil

		for _, serverName := range configuration.ServerNames() {
			serverConfig, _, found := configuration.Find(serverName)
			if !found || serverConfig == nil {
				continue
			}

			isCommunity := serverConfig.Spec.IsCommunity()
			mode := oauth.DetermineMode(ctx, isCommunity)

			// Community mode requires docker pass. If unavailable, fall
			// back to Desktop mode so the server is not left unmanaged.
			if mode == oauth.ModeCommunity && !hasDockerPass {
				log.Logf("! docker pass unavailable -- falling back to Desktop OAuth for community server %s", serverName)
				mode = oauth.ModeDesktop
			}

			credHelper := oauth.NewOAuthCredentialHelperWithMode(mode)

			if serverConfig.Spec.HasExplicitOAuthProviders() {
				g.startProvider(ctx, serverName, mode)
			} else if serverConfig.IsRemote() {
				// Community/remote servers: start provider if they have a stored OAuth token
				// from dynamic discovery (DCR without explicit OAuth metadata)
				serverID, parseErr := seclient.ParseID(serverName)
				if parseErr != nil {
					log.Logf("Warning: Failed to check OAuth token for %s: %v", serverName, parseErr)
				} else if exists, err := credHelper.TokenExists(ctx, serverID); err != nil {
					log.Logf("Warning: Failed to check OAuth token for %s: %v", serverName, err)
				} else if exists {
					log.Logf("- Starting OAuth provider for remote server: %s (mode=%s)", serverName, mode)
					g.startProvider(ctx, serverName, mode)
				}
			}
		}
	}

	// Optionally watch for configuration updates.
	if configurationUpdates != nil {
		log.Log("- Watching for configuration updates...")
		go func() {
			for {
				select {
				case <-ctx.Done():
					log.Log("> Stop watching for updates")
					return
				case configuration := <-configurationUpdates:
					log.Log("> Configuration updated, reloading...")

					if _, denyAll := g.getPolicyClient().(policy.DenyAllClient); denyAll {
						log.Log("> Re-probing governance policy after configuration update...")
						// If Desktop itself is no longer reachable, NewDefaultClient would
						// return the allow-all NoopClient. Keep the deny-all client in that
						// case: a gateway that started under Desktop must not become
						// unrestricted just because /ping also failed during a reload.
						if desktop.IsRunningInDockerDesktop(ctx) {
							g.setPolicyClient(newPolicyClient(ctx))
						} else {
							log.Log("> Desktop is no longer reachable; keeping the deny-all policy")
						}
					}
					g.filterByPolicy(ctx, &configuration)

					if err := g.pullAndVerify(ctx, configuration); err != nil {
						log.Logf("> Unable to pull and verify images: %s", err)
						continue
					}

					if err := g.reloadConfiguration(ctx, configuration, nil, nil); err != nil {
						log.Logf("> Unable to list capabilities: %s", err)
						g.configuration = configuration
						continue
					}
				}
			}
		}()
	}

	log.Log("> Initialized in", time.Since(start))
	if g.DryRun {
		log.Log("Dry run mode enabled, not starting the server.")
		return nil
	}

	// Initialize authentication token for SSE and streaming modes.
	transport := strings.ToLower(g.Transport)
	if err := g.initializeHTTPAuth(); err != nil {
		return err
	}

	// Start the server
	switch transport {
	case "stdio":
		log.Log("> Start stdio server")
		return g.startStdioServer(ctx, os.Stdin, os.Stdout)

	case "sse":
		log.Log("> Start sse server on port", g.Port)
		endpoint := "/sse"
		url := formatGatewayURL(g.Port, endpoint)
		if g.AllowUnauthenticated {
			log.Logf("> Gateway URL: %s", url)
			log.Logf("> Authentication disabled by explicit configuration")
		} else if g.authTokenWasGenerated {
			log.Logf("> Gateway URL: %s", url)
			log.Logf("> Use Bearer token: %s", formatBearerToken(g.authToken))
		} else {
			log.Logf("> Gateway URL: %s", url)
			log.Logf("> Use Bearer token from MCP_GATEWAY_AUTH_TOKEN environment variable")
		}
		return g.startSseServer(ctx, ln)

	case "http", "streamable", "streaming", "streamable-http":
		log.Log("> Start streaming server on port", g.Port)
		endpoint := "/mcp"
		url := formatGatewayURL(g.Port, endpoint)
		if g.AllowUnauthenticated {
			log.Logf("> Gateway URL: %s", url)
			log.Logf("> Authentication disabled by explicit configuration")
		} else if g.authTokenWasGenerated {
			log.Logf("> Gateway URL: %s", url)
			log.Logf("> Use Bearer token: %s", formatBearerToken(g.authToken))
		} else {
			log.Logf("> Gateway URL: %s", url)
			log.Logf("> Use Bearer token from MCP_GATEWAY_AUTH_TOKEN environment variable")
		}
		return g.startStreamingServer(ctx, ln)

	default:
		return fmt.Errorf("unknown transport %q, expected 'stdio', 'sse' or 'streaming", g.Transport)
	}
}

func (g *Gateway) initializeHTTPAuth() error {
	if !isHTTPTransport(g.Transport) {
		return nil
	}
	if g.AllowUnauthenticated {
		if os.Getenv("MCP_GATEWAY_AUTH_TOKEN") != "" {
			log.Log("Warning: ignoring MCP_GATEWAY_AUTH_TOKEN because --allow-unauthenticated is set")
		}
		if isExternallyReachableHost(g.Host) {
			log.Logf("WARNING: --allow-unauthenticated is exposing the MCP gateway without authentication on %s. Any client that can reach this listener can execute configured MCP tools. Remove --allow-unauthenticated or bind with --host 127.0.0.1 unless this is intentional.", gatewayListenerDescription(g.Host))
		}
		return nil
	}

	token, wasGenerated, err := getOrGenerateAuthToken()
	if err != nil {
		return fmt.Errorf("failed to initialize auth token: %w", err)
	}
	if token == "" {
		return fmt.Errorf("authentication token is empty")
	}
	g.authToken = token
	g.authTokenWasGenerated = wasGenerated
	return nil
}

func isHTTPTransport(transport string) bool {
	switch strings.ToLower(transport) {
	case "sse", "http", "streamable", "streaming", "streamable-http":
		return true
	default:
		return false
	}
}

func gatewayListenAddress(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func gatewayListenerDescription(host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return "all interfaces"
	}
	return host
}

func isExternallyReachableHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return true
	}
	if strings.EqualFold(host, "localhost") {
		return false
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return true
	}
	return !ip.IsLoopback()
}

// RefreshCapabilities implements the CapabilityRefresher interface
// This method updates the server's capabilities by reloading the configuration
func (g *Gateway) RefreshCapabilities(ctx context.Context, server *mcp.Server, serverSession *mcp.ServerSession, serverName string) error {
	// Check if a refresh is already in progress for this server to prevent infinite loops
	g.refreshMu.Lock()
	if g.refreshingServers[serverName] {
		log.Log("- RefreshCapabilities already in progress for", serverName, "- skipping")
		g.refreshMu.Unlock()
		return nil
	}
	// Mark this server as refreshing
	g.refreshingServers[serverName] = true
	g.refreshMu.Unlock()

	// Ensure we clear the refreshing flag when done
	defer func() {
		g.refreshMu.Lock()
		delete(g.refreshingServers, serverName)
		g.refreshMu.Unlock()
	}()

	// Create a clientConfig to reuse the existing session for the server that triggered the notification
	clientConfig := &clientConfig{
		serverSession: serverSession,
		server:        server,
	}

	log.Log("- RefreshCapabilities called for session, refreshing servers:", serverName)

	oldCaps, err := g.reloadServerCapabilities(ctx, serverName, clientConfig)
	if err != nil {
		log.Log("! Failed to refresh capabilities:", err)
		return err
	}

	// Now update g.mcpServer with the new capabilities
	g.capabilitiesMu.Lock()
	newCaps := g.allCapabilities(serverName)
	err = g.updateServerCapabilities(serverName, oldCaps, newCaps, nil)
	g.capabilitiesMu.Unlock()

	if err != nil {
		log.Log("! Failed to update server capabilities:", err)
		return err
	}

	log.Log("- RefreshCapabilities completed successfully")
	return nil
}

// GetSessionCache returns the cached information for a server session
func (g *Gateway) GetSessionCache(ss *mcp.ServerSession) *ServerSessionCache {
	g.sessionCacheMu.RLock()
	defer g.sessionCacheMu.RUnlock()
	return g.sessionCache[ss]
}

// RemoveSessionCache removes the cached information for a server session
func (g *Gateway) RemoveSessionCache(ss *mcp.ServerSession) {
	g.sessionCacheMu.Lock()
	defer g.sessionCacheMu.Unlock()
	delete(g.sessionCache, ss)
}

// ListRoots checks if client supports Roots, gets them, and caches the result
func (g *Gateway) ListRoots(ctx context.Context, ss *mcp.ServerSession) {
	// Check if client supports Roots and get them if available
	rootsResult, err := ss.ListRoots(ctx, nil)

	g.sessionCacheMu.Lock()
	defer g.sessionCacheMu.Unlock()

	// Get existing cache or create new one
	cache, exists := g.sessionCache[ss]
	if !exists {
		cache = &ServerSessionCache{}
		g.sessionCache[ss] = cache
	}

	if err != nil {
		log.Log("- Client does not support roots or error listing roots:", err)
		cache.Roots = nil
	} else {
		log.Log("- Client supports roots, found", len(rootsResult.Roots), "roots")
		for _, root := range rootsResult.Roots {
			log.Log("  - Root:", root.URI)
		}
		cache.Roots = rootsResult.Roots
	}
	g.clientPool.UpdateRoots(ss, cache.Roots)
}

// periodicMetricExport periodically exports metrics for long-running gateways
// This addresses the critical issue where Docker CLI's ManualReader only exports on shutdown
func (g *Gateway) periodicMetricExport(ctx context.Context) {
	// Get interval from environment or use default
	intervalStr := os.Getenv("DOCKER_MCP_METRICS_INTERVAL")
	interval := 30 * time.Second
	if intervalStr != "" {
		if parsed, err := time.ParseDuration(intervalStr); err == nil {
			interval = parsed
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Get the meter provider to force flush metrics
	meterProvider := otel.GetMeterProvider()

	if os.Getenv("DOCKER_MCP_TELEMETRY_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "[MCP-TELEMETRY] Starting periodic metric export every %v\n", interval)
	}

	for {
		select {
		case <-ctx.Done():
			if os.Getenv("DOCKER_MCP_TELEMETRY_DEBUG") != "" {
				fmt.Fprintf(os.Stderr, "[MCP-TELEMETRY] Stopping periodic metric export\n")
			}
			return
		case <-ticker.C:
			// Force metric export
			if mp, ok := meterProvider.(interface{ ForceFlush(context.Context) error }); ok {
				flushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				if err := mp.ForceFlush(flushCtx); err != nil {
					if os.Getenv("DOCKER_MCP_TELEMETRY_DEBUG") != "" {
						fmt.Fprintf(os.Stderr, "[MCP-TELEMETRY] Periodic flush error: %v\n", err)
					}
				} else {
					if os.Getenv("DOCKER_MCP_TELEMETRY_DEBUG") != "" {
						fmt.Fprintf(os.Stderr, "[MCP-TELEMETRY] Periodic metric flush successful\n")
					}
				}
				cancel()
			} else if os.Getenv("DOCKER_MCP_TELEMETRY_DEBUG") != "" {
				fmt.Fprintf(os.Stderr, "[MCP-TELEMETRY] WARNING: MeterProvider does not support ForceFlush\n")
			}
		}
	}
}

// OAuth Provider Management Methods

// startProvider creates and starts an OAuth provider goroutine for a server.
// The mode parameter controls which credential storage backend the provider
// uses. Pass ModeAuto when the caller does not know the server type
// (backward compat); the provider will fall back to runtime IsCEMode() detection.
func (g *Gateway) startProvider(ctx context.Context, serverName string, mode oauth.Mode) {
	g.providersMu.Lock()
	defer g.providersMu.Unlock()

	// Check if provider already running
	if _, exists := g.oauthProviders[serverName]; exists {
		return
	}

	// Create reload function for this provider
	reloadFn := func(ctx context.Context, name string) error {
		log.Logf("> Reloading OAuth server: %s", name)

		// Close old client connection with stale token
		g.clientPool.InvalidateOAuthClients(name)

		// Reload server configuration
		oldCaps, err := g.reloadServerCapabilities(ctx, name, nil)
		if err != nil {
			return err
		}

		// Now update g.mcpServer with the new capabilities
		g.capabilitiesMu.Lock()
		newCaps := g.allCapabilities(name)
		err = g.updateServerCapabilities(name, oldCaps, newCaps, nil)
		g.capabilitiesMu.Unlock()

		if err != nil {
			return err
		}

		log.Logf("> OAuth server %s reconnected and tools registered", name)
		return nil
	}

	// Create and start provider
	provider := oauth.NewProvider(serverName, mode, reloadFn)
	g.oauthProviders[serverName] = provider

	// Wrapper goroutine handles cleanup after provider exits
	go func() {
		provider.Run(ctx) // Blocks until provider stops

		// Provider exited - remove from map
		g.providersMu.Lock()
		delete(g.oauthProviders, serverName)
		g.providersMu.Unlock()

		log.Logf("- Removed provider %s from map after exit", serverName)
	}()
}

// stopProvider stops an OAuth provider goroutine for a server
func (g *Gateway) stopProvider(serverName string) {
	g.providersMu.Lock()
	defer g.providersMu.Unlock()

	if provider, exists := g.oauthProviders[serverName]; exists {
		provider.Stop()
		delete(g.oauthProviders, serverName)
	}
}

// routeEventToProvider routes SSE events to the appropriate provider
func (g *Gateway) routeEventToProvider(event oauth.Event) {
	g.providersMu.RLock()
	_, exists := g.oauthProviders[event.Provider]
	g.providersMu.RUnlock()

	switch event.Type {
	case oauth.EventLoginSuccess:
		// User just authorized via Desktop SSE - ensure provider exists.
		// SSE events are only received in Desktop mode (the notification
		// monitor is skipped in CE mode), so ModeDesktop is correct.
		if !exists {
			log.Logf("- Creating provider for %s after login", event.Provider)
			g.startProvider(context.Background(), event.Provider, oauth.ModeDesktop)
		}

		// Always send event to trigger reload (connects server and lists tools)
		// Wait briefly if we just created the provider
		if !exists {
			time.Sleep(100 * time.Millisecond)
		}

		g.providersMu.RLock()
		provider, exists := g.oauthProviders[event.Provider]
		g.providersMu.RUnlock()

		if exists {
			provider.SendEvent(event)
		}

	case oauth.EventTokenRefresh:
		// Token refreshed - invalidate cached connections directly.
		// Don't route to Provider (reloadFn would trigger Secrets Engine Filter → SSE loop).
		// The Provider's timer handles refresh scheduling independently.
		log.Logf("- OAuth token refreshed for %s, invalidating connections", event.Provider)
		g.clientPool.InvalidateOAuthClients(event.Provider)

	case oauth.EventLogoutSuccess:
		// Invalidate cached OAuth client connections (clear stale bearer tokens)
		g.clientPool.InvalidateOAuthClients(event.Provider)
		// Stop provider if exists
		if exists {
			log.Logf("- Stopping provider for %s after logout", event.Provider)
			g.stopProvider(event.Provider)
		}

	default:
		// Other events (login-start, code-received, error) - ignore
	}
}

// GetToolRegistrations returns a copy of all registered tools
// This is useful for introspection and serialization
func (g *Gateway) GetToolRegistrations() map[string]ToolRegistration {
	g.capabilitiesMu.RLock()
	defer g.capabilitiesMu.RUnlock()

	// Create a copy to avoid external modification
	registrations := make(map[string]ToolRegistration, len(g.toolRegistrations))
	for k, v := range g.toolRegistrations {
		registrations[k] = v
	}
	return registrations
}

// Configurator returns the gateway's configurator
// This is useful for programmatic access to configuration
func (g *Gateway) Configurator() Configurator {
	return g.configurator
}

// SetMCPServer sets the gateway's MCP server
// This is useful when initializing the gateway programmatically
func (g *Gateway) SetMCPServer(server *mcp.Server) {
	g.mcpServer = server
}

// ReloadConfiguration reloads the gateway configuration and capabilities
// This is useful for programmatic configuration updates
func (g *Gateway) ReloadConfiguration(ctx context.Context, configuration Configuration, serverNames []string, clientConfig *clientConfig) error {
	g.configuration = configuration
	return g.reloadConfiguration(ctx, configuration, serverNames, clientConfig)
}

// PullAndVerify pulls and verifies Docker images for the configured servers
// This is useful when programmatically initializing the gateway
func (g *Gateway) PullAndVerify(ctx context.Context, configuration Configuration) error {
	return g.pullAndVerify(ctx, configuration)
}

// profileLoadingMiddleware creates middleware that loads profiles when the initialize method is received
func (g *Gateway) profileLoadingMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			// Only handle initialize method
			if method != "initialize" {
				return next(ctx, method, req)
			}

			// Call the next handler first
			result, err := next(ctx, method, req)

			// After the initialize method has been handled, load profiles
			session := req.GetSession()
			if serverSession, ok := session.(*mcp.ServerSession); ok {
				initParams := serverSession.InitializeParams()
				if initParams != nil && initParams.ClientInfo != nil {
					// Load profiles from profiles.json if client is claude-code
					_ = project.LoadProfilesForClient(ctx, initParams.ClientInfo, g)
				}
			}

			return result, err
		}
	}
}
