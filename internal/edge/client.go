package edge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Finsys/hawser/internal/config"
	"github.com/Finsys/hawser/internal/docker"
	"github.com/Finsys/hawser/internal/log"
	"github.com/Finsys/hawser/internal/metrics"
	"github.com/Finsys/hawser/internal/pool"
	"github.com/Finsys/hawser/internal/protocol"
	"github.com/gorilla/websocket"
)

// composeExecutor is the subset of *docker.ComposeClient that Client needs.
// Declared here (not as the concrete type) so tests can substitute a fake
// that never shells out to a real docker/docker-compose binary -- Execute
// would otherwise depend on Docker being installed, which this package's
// tests are meant to avoid (see docker.ComposeClient.Execute, and the one
// intentionally-gated Docker-dependent test in internal/docker).
type composeExecutor interface {
	Execute(ctx context.Context, op *docker.ComposeOperation, onLine func(string)) (*docker.ComposeResult, error)
	IsAvailable() bool
}

// Client represents the Edge mode WebSocket client
type Client struct {
	cfg          *config.Config
	dockerClient *docker.Client
	compose      composeExecutor
	metrics      *metrics.Collector
	conn         *websocket.Conn
	mu           sync.Mutex
	stop         <-chan os.Signal

	// Active streams for exec/logs
	streams   map[string]*StreamContext
	streamsMu sync.RWMutex

	// Active exec sessions
	execSessions   map[string]*ExecSession
	execSessionsMu sync.RWMutex

	// Ordered delivery of exec input/resize, per session
	execInputs *execInputQueue

	// Connection status for health checks
	connected   bool
	connectedMu sync.RWMutex
}

const (
	maxExecSessions   = 100
	maxStreamSessions = 100
)

// ExecSession tracks an active exec/terminal session. When Attach is set the session
// is bound to the container's PID 1 stdio (no exec instance); resize then targets the
// container, not an exec id.
type ExecSession struct {
	ExecID       string
	DockerExecID string
	ContainerID  string // set for attach sessions; used for resize
	Attach       bool
	Conn         *docker.HijackedConn
	Cancel       context.CancelFunc
}

// StreamContext tracks an active streaming request
type StreamContext struct {
	RequestID string
	Cancel    context.CancelFunc
	Writer    io.Writer
}

// Run starts the Edge mode client with auto-reconnect
func Run(cfg *config.Config, stop <-chan os.Signal) error {
	// Create Docker client
	dockerClient, err := docker.NewClient(cfg.DockerSocket, cfg.RequestTimeout)
	if err != nil {
		return fmt.Errorf("failed to create Docker client: %w", err)
	}
	defer dockerClient.Close()

	// Get Docker version for logging
	version, err := dockerClient.GetVersion(context.Background())
	if err != nil {
		log.Warnf("Could not get Docker version: %v", err)
	} else {
		log.Infof("Connected to Docker %s (API %s)", version.Version, version.APIVersion)
	}

	// Create compose client with API version negotiation
	composeClient := docker.NewComposeClient(cfg.DockerSocket, cfg.StacksDir)
	if version != nil && version.APIVersion != "" {
		composeClient.SetAPIVersion(version.APIVersion)
		log.Debugf("Compose client using API version %s", version.APIVersion)
	}
	log.Debugf("Compose stacks directory: %s", cfg.StacksDir)

	client := &Client{
		cfg:          cfg,
		dockerClient: dockerClient,
		compose:      composeClient,
		metrics:      metrics.NewCollector(dockerClient),
		stop:         stop,
		streams:      make(map[string]*StreamContext),
		execSessions: make(map[string]*ExecSession),
	}
	client.execInputs = newExecInputQueue(client.handleMessage)

	// Start health server for Docker health checks
	go client.startHealthServer()

	return client.runWithReconnect()
}

// runWithReconnect implements auto-reconnect with exponential backoff
func (c *Client) runWithReconnect() error {
	backoff := time.Duration(c.cfg.ReconnectDelay) * time.Second
	maxBackoff := time.Duration(c.cfg.MaxReconnectDelay) * time.Second

	for {
		select {
		case <-c.stop:
			return nil
		default:
		}

		err := c.connect()
		if err == nil {
			backoff = time.Duration(c.cfg.ReconnectDelay) * time.Second
			c.run()
		} else {
			log.Errorf("Connection failed: %v", err)
		}

		// Check if we should stop
		select {
		case <-c.stop:
			return nil
		default:
		}

		// Apply ±25% jitter to spread reconnection attempts (prevents thundering herd)
		jitter := time.Duration(rand.Int63n(int64(backoff)/2)) - backoff/4
		delay := backoff + jitter

		log.Infof("Reconnecting in %v...", delay)
		select {
		case <-time.After(delay):
		case <-c.stop:
			return nil
		}

		// Exponential backoff (raw value doubles, jitter applied on next iteration)
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// newDialer builds the WebSocket dialer for an edge connection: an outbound
// proxy from the environment and, for wss://, the TLS config (custom CA or
// skip-verify).
func newDialer(cfg *config.Config) (websocket.Dialer, error) {
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		// Honour HTTPS_PROXY/HTTP_PROXY/NO_PROXY so an edge agent behind an outbound
		// proxy (e.g. userspace tailscaled's --outbound-http-proxy-listen) can reach
		// Dockhand. gorilla maps the wss handshake to https before this runs, so
		// ProxyFromEnvironment reads HTTPS_PROXY. No proxy env set -> direct dial.
		Proxy: http.ProxyFromEnvironment,
	}

	// Configure TLS if needed (for wss:// connections)
	if strings.HasPrefix(cfg.DockhandServerURL, "wss://") {
		tlsConfig := &tls.Config{}

		// Skip TLS verification if configured (insecure, for testing)
		if cfg.TLSSkipVerify {
			log.Warnf("TLS verification disabled - this is insecure!")
			tlsConfig.InsecureSkipVerify = true
		} else if cfg.CACert != "" {
			// Load custom CA certificate for self-signed Dockhand servers
			caCert, err := os.ReadFile(cfg.CACert)
			if err != nil {
				return dialer, fmt.Errorf("failed to read CA certificate: %w", err)
			}

			caCertPool := x509.NewCertPool()
			if !caCertPool.AppendCertsFromPEM(caCert) {
				return dialer, fmt.Errorf("failed to parse CA certificate")
			}

			tlsConfig.RootCAs = caCertPool
			log.Infof("Using custom CA certificate: %s", cfg.CACert)
		}

		dialer.TLSClientConfig = tlsConfig
	}

	return dialer, nil
}

// connect establishes WebSocket connection to Dockhand
func (c *Client) connect() error {
	log.Infof("Connecting to %s", c.cfg.DockhandServerURL)

	if strings.HasPrefix(c.cfg.DockhandServerURL, "ws://") {
		log.Warnf("WARNING: Using unencrypted WebSocket (ws://). Token and all traffic are sent in cleartext. Use wss:// in production.")
	}

	dialer, err := newDialer(c.cfg)
	if err != nil {
		return err
	}

	conn, _, err := dialer.Dial(c.cfg.DockhandServerURL, nil)
	if err != nil {
		return fmt.Errorf("WebSocket dial failed: %w", err)
	}

	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()

	// Limit max inbound message size to bound memory from a large (or malicious) payload.
	// Configurable via MAX_MESSAGE_SIZE_MB (default 256, matching Dockhand's stack-files
	// total limit) so large git repos can deploy over edge (#1581).
	maxMessageBytes := int64(c.cfg.MaxMessageSizeMB) << 20
	if maxMessageBytes <= 0 {
		maxMessageBytes = 256 << 20
	}
	conn.SetReadLimit(maxMessageBytes)

	// Send hello message
	if err := c.sendHello(); err != nil {
		conn.Close()
		return fmt.Errorf("failed to send hello: %w", err)
	}

	// Wait for welcome message
	if err := c.waitForWelcome(); err != nil {
		conn.Close()
		return fmt.Errorf("failed to receive welcome: %w", err)
	}

	log.Println("Connected to Dockhand server")
	return nil
}

// sendHello sends the hello message to Dockhand
func (c *Client) sendHello() error {
	version, _ := c.dockerClient.GetVersion(context.Background())
	dockerVersion := "unknown"
	if version != nil {
		dockerVersion = version.Version
	}

	hostname, _ := os.Hostname()

	capabilities := []string{protocol.CapabilityExec, protocol.CapabilityMetrics, protocol.CapabilityEvents, protocol.CapabilityGitSyncDelete}
	if c.compose.IsAvailable() {
		capabilities = append(capabilities, protocol.CapabilityCompose)
	}

	// Get hawser version from config (set at build time via ldflags)
	hawserVersion := c.cfg.Version
	if hawserVersion == "" {
		hawserVersion = "dev"
	}

	// Compute SHA-256 hash of token for secure verification
	// Old Dockhand ignores tokenHash; new Dockhand will prefer it over plaintext token
	tokenHash := fmt.Sprintf("%x", sha256.Sum256([]byte(c.cfg.Token)))

	hello := protocol.NewHelloMessage(
		c.cfg.AgentID,
		c.cfg.AgentName,
		c.cfg.Token,
		tokenHash,
		dockerVersion,
		hostname,
		hawserVersion,
		capabilities,
	)

	return c.sendJSON(hello)
}

// waitForWelcome waits for the welcome message from Dockhand
func (c *Client) waitForWelcome() error {
	c.conn.SetReadDeadline(time.Now().Add(time.Duration(c.cfg.WelcomeTimeout) * time.Second))
	defer c.conn.SetReadDeadline(time.Time{})

	_, data, err := c.conn.ReadMessage()
	if err != nil {
		return err
	}

	msgType, err := protocol.ParseMessageType(data)
	if err != nil {
		return err
	}

	if msgType == protocol.TypeError {
		var errMsg protocol.ErrorMessage
		if err := json.Unmarshal(data, &errMsg); err != nil {
			return fmt.Errorf("server error (failed to parse error message: %v)", err)
		}
		return fmt.Errorf("server error: %s", errMsg.Error)
	}

	if msgType != protocol.TypeWelcome {
		return fmt.Errorf("expected welcome message, got %s", msgType)
	}

	var welcome protocol.WelcomeMessage
	if err := json.Unmarshal(data, &welcome); err != nil {
		return err
	}

	log.Infof("Welcome received, environment ID: %d", welcome.EnvironmentID)
	return nil
}

// run handles the main message loop
func (c *Client) run() {
	done := make(chan struct{})

	// Mark as connected for health checks
	c.setConnected(true)
	defer c.setConnected(false)

	// Start heartbeat
	go c.heartbeatLoop(done)

	// Start metrics sender
	go c.metricsLoop(done)

	// Start events sender
	go c.eventsLoop(done)

	// Calculate read deadline based on heartbeat interval (2x to allow for network delays)
	readDeadline := time.Duration(c.cfg.HeartbeatInterval*2) * time.Second
	if readDeadline < 60*time.Second {
		readDeadline = 60 * time.Second
	}

	// Message loop
	for {
		select {
		case <-c.stop:
			close(done)
			c.close()
			return
		default:
		}

		// Get connection reference under lock for thread safety
		c.mu.Lock()
		conn := c.conn
		c.mu.Unlock()

		if conn == nil {
			log.Errorf("Connection is nil")
			close(done)
			return
		}

		// Set read deadline to detect dead connections
		conn.SetReadDeadline(time.Now().Add(readDeadline))

		_, data, err := conn.ReadMessage()
		if err != nil {
			log.Errorf("Read error: %v", err)
			close(done)
			return
		}

		// Keystrokes must reach the exec session in the order they were typed; everything
		// else is handled concurrently so a slow request does not hold up the rest.
		if execID, ok := execInputID(data); ok {
			c.execInputs.enqueue(execID, data)
		} else {
			go c.handleMessage(data)
		}
	}
}

// execInputID returns the session of an exec_input or exec_resize message.
func execInputID(data []byte) (string, bool) {
	var m struct {
		Type   string `json:"type"`
		ExecID string `json:"execId"`
	}
	if json.Unmarshal(data, &m) != nil || m.ExecID == "" {
		return "", false
	}
	if m.Type != protocol.TypeExecInput && m.Type != protocol.TypeExecResize {
		return "", false
	}
	return m.ExecID, true
}

// handleMessage processes incoming messages
func (c *Client) handleMessage(data []byte) {
	msgType, err := protocol.ParseMessageType(data)
	if err != nil {
		log.Errorf("Failed to parse message: %v", err)
		return
	}

	log.Debugf("Received message type: %s", msgType)

	switch msgType {
	case protocol.TypeRequest:
		var req protocol.RequestMessage
		if err := json.Unmarshal(data, &req); err != nil {
			log.Errorf("Failed to parse request: %v", err)
			return
		}
		// Drop the raw frame now it's decoded into req; on a large compose payload this
		// lets the GC reclaim it during handleRequest instead of pinning it (#1581).
		data = nil
		c.handleRequest(&req)

	case protocol.TypePing:
		var ping protocol.PingMessage
		if err := json.Unmarshal(data, &ping); err != nil {
			return
		}
		if err := c.sendJSON(protocol.NewPongMessage(time.Now().Unix())); err != nil {
			log.Warnf("Failed to send pong: %v", err)
		}

	case protocol.TypePong:
		// Server responded to our ping - just acknowledge receipt (keeps read deadline alive)
		log.Debugf("Received pong from server")

	case protocol.TypeStreamEnd:
		var end protocol.StreamEndMessage
		if err := json.Unmarshal(data, &end); err != nil {
			return
		}
		c.cancelStream(end.RequestID)

	case protocol.TypeExecStart:
		var execStart protocol.ExecStartMessage
		if err := json.Unmarshal(data, &execStart); err != nil {
			log.Errorf("Failed to parse exec_start: %v", err)
			return
		}
		go c.handleExecStart(&execStart)

	case protocol.TypeExecInput:
		var execInput protocol.ExecInputMessage
		if err := json.Unmarshal(data, &execInput); err != nil {
			log.Errorf("Failed to parse exec_input: %v", err)
			return
		}
		c.handleExecInput(&execInput)

	case protocol.TypeExecResize:
		var execResize protocol.ExecResizeMessage
		if err := json.Unmarshal(data, &execResize); err != nil {
			log.Errorf("Failed to parse exec_resize: %v", err)
			return
		}
		c.handleExecResize(&execResize)

	case protocol.TypeExecEnd:
		var execEnd protocol.ExecEndMessage
		if err := json.Unmarshal(data, &execEnd); err != nil {
			log.Errorf("Failed to parse exec_end: %v", err)
			return
		}
		c.handleExecEnd(&execEnd)

	default:
		log.Warnf("Unknown message type: %s", msgType)
	}
}

// requestTimeout returns the context timeout to use for a non-streaming
// request. Compose operations (up/down/pull) can legitimately run far longer
// than a normal Docker API call — pulling images, recreating containers and
// waiting on depends_on health checks routinely take minutes — so they get
// their own timeout (ComposeTimeout, default 900s) instead of inheriting the
// short RequestTimeout (default 30s) meant for ordinary Docker API calls.
func (c *Client) requestTimeout(path string) time.Duration {
	if path == "/_hawser/compose" {
		return time.Duration(c.cfg.ComposeTimeout) * time.Second
	}
	return time.Duration(c.cfg.RequestTimeout) * time.Second
}

// handleRequest processes Docker API requests
func (c *Client) handleRequest(req *protocol.RequestMessage) {
	log.Infof("Docker API request: %s %s (streaming=%v)", req.Method, req.Path, req.Streaming)

	// Build headers
	headers := make(map[string]string)
	for k, v := range req.Headers {
		headers[k] = v
	}

	// Streaming requests use a background context (no timeout) since they can run indefinitely
	if req.Streaming {
		c.handleStreamingRequest(req, headers)
		return
	}

	// Non-streaming requests use a timeout context. Compose operations get
	// their own, separately configurable timeout (see requestTimeout) since
	// image pulls, container recreation and depends_on health-check waits can
	// legitimately run far longer than a normal Docker API call.
	ctx, cancel := context.WithTimeout(context.Background(), c.requestTimeout(req.Path))
	defer cancel()

	// Check if this is a compose operation
	if req.Path == "/_hawser/compose" {
		c.handleComposeRequest(ctx, req)
		return
	}

	// Make Docker request
	var body io.Reader
	if len(req.Body) > 0 {
		if req.IsBinary {
			// Body is a JSON string containing base64-encoded binary data (tar uploads)
			var b64str string
			if err := json.Unmarshal(req.Body, &b64str); err != nil {
				c.sendJSON(protocol.NewErrorMessage(req.RequestID, "failed to parse base64 body: "+err.Error(), "DECODE_ERROR"))
				return
			}
			decoded, err := base64.StdEncoding.DecodeString(b64str)
			if err != nil {
				c.sendJSON(protocol.NewErrorMessage(req.RequestID, "failed to decode base64 body: "+err.Error(), "DECODE_ERROR"))
				return
			}
			body = bytes.NewReader(decoded)
		} else {
			body = bytes.NewReader(req.Body)
		}
	}

	// Regular request
	resp, err := c.dockerClient.RequestRaw(ctx, req.Method, req.Path, headers, body)
	if err != nil {
		c.sendJSON(protocol.NewErrorMessage(req.RequestID, err.Error(), "DOCKER_ERROR"))
		return
	}
	defer resp.Body.Close()

	// Read response body (limit to 100 MB to prevent OOM)
	const maxResponseBodySize = 100 << 20 // 100 MB
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
	if err != nil {
		c.sendJSON(protocol.NewErrorMessage(req.RequestID, err.Error(), "READ_ERROR"))
		return
	}

	// Build response headers
	respHeaders := make(map[string]string)
	for k, v := range resp.Header {
		if len(v) > 0 {
			respHeaders[k] = v[0]
		}
	}

	// Send response
	log.Infof("Docker API response: %s %s -> %d", req.Method, req.Path, resp.StatusCode)
	c.sendJSON(protocol.NewResponseMessage(req.RequestID, resp.StatusCode, respHeaders, respBody))
}

// handleStreamingRequest handles streaming Docker responses (logs, events, etc.)
// Uses a background context with cancel since streaming can run indefinitely
func (c *Client) handleStreamingRequest(req *protocol.RequestMessage, headers map[string]string) {
	c.streamsMu.RLock()
	count := len(c.streams)
	c.streamsMu.RUnlock()
	if count >= maxStreamSessions {
		log.Warnf("Stream session limit reached (%d), rejecting request %s", maxStreamSessions, req.RequestID)
		c.sendJSON(protocol.NewErrorMessage(req.RequestID, "too many concurrent streams", "SESSION_LIMIT"))
		return
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Register stream
	c.streamsMu.Lock()
	c.streams[req.RequestID] = &StreamContext{
		RequestID: req.RequestID,
		Cancel:    cancel,
	}
	c.streamsMu.Unlock()

	defer func() {
		c.streamsMu.Lock()
		delete(c.streams, req.RequestID)
		c.streamsMu.Unlock()
		c.sendJSON(protocol.NewStreamEndMessage(req.RequestID, "completed"))
	}()

	resp, err := c.dockerClient.StreamRequest(ctx, req.Method, req.Path, headers, nil)
	if err != nil {
		c.sendJSON(protocol.NewErrorMessage(req.RequestID, err.Error(), "DOCKER_ERROR"))
		return
	}
	defer resp.Body.Close()

	// Stream data back using pooled buffer
	bufPtr := pool.GetBuffer()
	defer pool.PutBuffer(bufPtr)
	buf := *bufPtr

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		n, err := resp.Body.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			c.sendJSON(protocol.NewStreamMessage(req.RequestID, data, ""))
		}
		if err != nil {
			if err != io.EOF && !errors.Is(err, context.Canceled) {
				log.Errorf("Stream read error: %v", err)
			}
			return
		}
	}
}

// annotateComposeTimeout rewrites result.Error to explicitly call out that
// the compose operation was aborted because our own context timeout expired
// — as opposed to a genuine compose failure (missing image, invalid compose
// file, ...). When the context expires, exec.CommandContext kills the
// docker-compose subprocess and cmd.Run() returns a generic error such as
// "signal: killed"; Go's exec package never surfaces "context deadline
// exceeded" through that error, so on its own it looks exactly like an
// ordinary compose failure. ctx.Err() is the only reliable way to tell the
// two apart. The original error/progress output is preserved, just no
// longer left to stand alone as the (misleading) cause.
func (c *Client) annotateComposeTimeout(ctx context.Context, result *docker.ComposeResult) {
	if result.Success || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return
	}
	result.Error = fmt.Sprintf(
		"compose operation aborted: exceeded the %ds COMPOSE_TIMEOUT (raise COMPOSE_TIMEOUT if this operation legitimately needs more time); underlying error: %s",
		c.cfg.ComposeTimeout, result.Error,
	)
}

// handleComposeRequest handles Docker Compose operations
func (c *Client) handleComposeRequest(ctx context.Context, req *protocol.RequestMessage) {
	var op docker.ComposeOperation
	if err := json.Unmarshal(req.Body, &op); err != nil {
		c.sendJSON(protocol.NewErrorMessage(req.RequestID, err.Error(), "PARSE_ERROR"))
		return
	}
	// Free the raw request body now that it's decoded into op; for a large stack-files
	// payload this lets the GC reclaim it before the per-file base64 decode allocates,
	// lowering peak memory (#1581).
	req.Body = nil

	log.Infof("Compose operation: %s on %s", op.Operation, op.ProjectName)

	// Only send per-line stream messages when the caller asked for them
	// (op.StreamOutput). An older Dockhand never sets this field, so it must
	// never receive a "stream" message for a compose request -- it wouldn't
	// know what to do with one. onLine is invoked from two goroutines
	// concurrently (see docker.ComposeClient.Execute's doc comment); it needs
	// no extra locking here because it only forwards to c.sendJSON, which
	// already serializes writes to the connection under c.mu.
	var onLine func(string)
	if op.StreamOutput {
		onLine = func(line string) {
			// Same call shape as handleStreamingRequest (client.go:567).
			c.sendJSON(protocol.NewStreamMessage(req.RequestID, []byte(line), ""))
		}
	}

	result, err := c.compose.Execute(ctx, &op, onLine)
	if err != nil {
		c.sendJSON(protocol.NewErrorMessage(req.RequestID, err.Error(), "COMPOSE_ERROR"))
		return
	}

	c.annotateComposeTimeout(ctx, result)

	respBody, _ := json.Marshal(result)
	statusCode := http.StatusOK
	if !result.Success {
		statusCode = http.StatusInternalServerError
	}

	c.sendJSON(protocol.NewResponseMessage(req.RequestID, statusCode, nil, respBody))
}

// cancelStream cancels an active stream
func (c *Client) cancelStream(requestID string) {
	c.streamsMu.RLock()
	stream, ok := c.streams[requestID]
	c.streamsMu.RUnlock()

	if ok && stream.Cancel != nil {
		stream.Cancel()
	}
}

// heartbeatLoop sends periodic heartbeats
func (c *Client) heartbeatLoop(done <-chan struct{}) {
	ticker := time.NewTicker(time.Duration(c.cfg.HeartbeatInterval) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if err := c.sendJSON(protocol.NewPingMessage(time.Now().Unix())); err != nil {
				log.Warnf("Failed to send ping: %v", err)
			}
		}
	}
}

// metricsLoop sends periodic metrics
func (c *Client) metricsLoop(done <-chan struct{}) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			hostMetrics, err := c.metrics.Collect()
			if err != nil {
				log.Warnf("Failed to collect metrics: %v", err)
				continue
			}
			if err := c.sendJSON(protocol.NewMetricsMessage(time.Now().Unix(), *hostMetrics)); err != nil {
				log.Warnf("Failed to send metrics: %v", err)
			}
		}
	}
}

// DockerEvent represents a Docker event from the events API
type DockerEvent struct {
	Type   string `json:"Type"`
	Action string `json:"Action"`
	Actor  struct {
		ID         string            `json:"ID"`
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
	Time     int64 `json:"time"`
	TimeNano int64 `json:"timeNano"`
}

// Container actions we care about
var containerActions = map[string]bool{
	"create":        true,
	"start":         true,
	"stop":          true,
	"die":           true,
	"kill":          true,
	"restart":       true,
	"pause":         true,
	"unpause":       true,
	"destroy":       true,
	"rename":        true,
	"update":        true,
	"oom":           true,
	"health_status": true,
}

// containerEventAction resolves the action string to forward for a Docker
// container event. keep is false for actions we don't track. Health events
// retain their sub-status ("health_status: healthy|unhealthy") so the server
// can map them and detect healthy<->unhealthy transitions; all other actions
// are forwarded as the bare base action.
func containerEventAction(rawAction string) (action string, keep bool) {
	base := strings.TrimSpace(strings.Split(rawAction, ":")[0])
	if !containerActions[base] {
		return "", false
	}
	if base == "health_status" {
		return strings.TrimSpace(rawAction), true
	}
	return base, true
}

// Scanner image patterns to exclude
var scannerImages = []string{
	"anchore/grype",
	"aquasec/trivy",
	"ghcr.io/anchore/grype",
	"ghcr.io/aquasecurity/trivy",
}

// Container name prefixes to exclude
var excludedPrefixes = []string{
	"dockhand-browse-",
}

// isScannerImage checks if the image is a vulnerability scanner
func isScannerImage(image string) bool {
	lower := strings.ToLower(image)
	for _, pattern := range scannerImages {
		if strings.Contains(lower, strings.ToLower(pattern)) {
			return true
		}
	}
	return false
}

// isExcludedContainer checks if the container should be excluded
func isExcludedContainer(name string) bool {
	for _, prefix := range excludedPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// eventsLoop streams Docker container events to Dockhand
func (c *Client) eventsLoop(done <-chan struct{}) {
	initialDelay := 5 * time.Second
	reconnectDelay := initialDelay
	maxReconnectDelay := 60 * time.Second
	minSuccessDuration := 30 * time.Second // Reset backoff if connected for this long

	for {
		select {
		case <-done:
			return
		default:
		}

		startTime := time.Now()
		err := c.streamEvents(done)
		connectionDuration := time.Since(startTime)

		if err != nil {
			log.Warnf("Docker events stream error: %v", err)
		}

		// Reset backoff if we were connected successfully for a while
		if connectionDuration >= minSuccessDuration {
			reconnectDelay = initialDelay
		}

		// Check if we should stop before reconnecting
		select {
		case <-done:
			return
		case <-time.After(reconnectDelay):
			// Exponential backoff
			reconnectDelay *= 2
			if reconnectDelay > maxReconnectDelay {
				reconnectDelay = maxReconnectDelay
			}
		}
	}
}

// streamEvents connects to Docker events API using a raw Unix socket.
// Uses raw socket instead of http.Client to avoid connection pooling issues
// that cause immediate EOF on Docker 29+ (see Finsys/dockhand#126).
func (c *Client) streamEvents(done <-chan struct{}) error {
	socketPath := c.dockerClient.GetSocketPath()
	apiVersion := c.dockerClient.GetAPIVersion()

	// Open a dedicated Unix socket connection (not pooled)
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		return fmt.Errorf("failed to connect to Docker socket: %w", err)
	}
	defer conn.Close()

	// Close the socket when done signal is received
	go func() {
		<-done
		conn.Close()
	}()

	// Send raw HTTP request and parse response with Go's HTTP parser
	// (handles chunked transfer encoding automatically)
	eventsPath := fmt.Sprintf("/%s/events?type=container", apiVersion)
	httpReq, err := http.NewRequest("GET", "http://localhost"+eventsPath, nil)
	if err != nil {
		return fmt.Errorf("failed to create events request: %w", err)
	}
	if err := httpReq.Write(conn); err != nil {
		return fmt.Errorf("failed to send events request: %w", err)
	}

	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, httpReq)
	if err != nil {
		return fmt.Errorf("failed to read events response: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return fmt.Errorf("events API returned status %d", resp.StatusCode)
	}

	log.Println("Connected to Docker events stream")

	// resp.Body handles chunked transfer encoding transparently
	decoder := json.NewDecoder(resp.Body)
	for {
		select {
		case <-done:
			return nil
		default:
		}

		var event DockerEvent
		if err := decoder.Decode(&event); err != nil {
			if err == io.EOF {
				return fmt.Errorf("events stream closed")
			}
			// Check if we're shutting down (conn.Close triggers read error)
			select {
			case <-done:
				return nil
			default:
			}
			return fmt.Errorf("decode error: %w", err)
		}

		// Only process container events
		if event.Type != "container" {
			continue
		}

		// Resolve the action we forward, skipping ones we don't track.
		action, keep := containerEventAction(event.Action)
		if !keep {
			continue
		}

		// Get container info
		containerID := event.Actor.ID
		containerName := event.Actor.Attributes["name"]
		image := event.Actor.Attributes["image"]

		// Skip scanner containers
		if isScannerImage(image) {
			continue
		}

		// Skip internal Dockhand containers
		if isExcludedContainer(containerName) {
			continue
		}

		// Convert timestamp to ISO 8601
		timestamp := time.Unix(0, event.TimeNano).UTC().Format(time.RFC3339Nano)

		// Create and send container event message
		eventMsg := protocol.NewContainerEventMessage(protocol.ContainerEvent{
			ContainerID:     containerID,
			ContainerName:   containerName,
			Image:           image,
			Action:          action,
			ActorAttributes: event.Actor.Attributes,
			Timestamp:       timestamp,
		})

		log.Debugf("Container event: %s %s (%s)", action, containerName, image)
		if err := c.sendJSON(eventMsg); err != nil {
			log.Warnf("Failed to send container event: %v", err)
		}
	}
}

// sendJSON sends a JSON message to the server
func (c *Client) sendJSON(v interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		return fmt.Errorf("not connected")
	}

	// Debug: log what we're sending
	data, err := json.Marshal(v)
	if err != nil {
		log.Errorf("Failed to marshal message: %v", err)
		return err
	}

	// Extra debug for response messages
	if resp, ok := v.(*protocol.ResponseMessage); ok {
		log.Debugf("Sending response: requestId=%s, statusCode=%d, isBinary=%v, bodyLen=%d",
			resp.RequestID, resp.StatusCode, resp.IsBinary, len(resp.Body))
	}

	preview := string(data[:min(len(data), 200)])
	if strings.Contains(preview, `"token"`) {
		preview = redactTokenField(preview)
	}
	log.Debugf("Sending message: %d bytes, preview: %s", len(data), preview)

	return c.conn.WriteJSON(v)
}

// handleExecStart starts a new exec session
func (c *Client) handleExecStart(msg *protocol.ExecStartMessage) {
	c.execSessionsMu.RLock()
	count := len(c.execSessions)
	c.execSessionsMu.RUnlock()
	if count >= maxExecSessions {
		log.Warnf("Exec session limit reached (%d), rejecting session %s", maxExecSessions, msg.ExecID)
		c.sendJSON(protocol.NewErrorMessage(msg.ExecID, "too many concurrent exec sessions", "SESSION_LIMIT"))
		return
	}

	ctx, cancel := context.WithCancel(context.Background())

	var (
		hijacked   *docker.HijackedConn
		dockerExec string
		err        error
	)

	if msg.Attach {
		log.Infof("Starting attach session: %s to container %s", msg.ExecID, msg.ContainerID)
		hijacked, err = c.dockerClient.StartContainerAttach(ctx, msg.ContainerID)
		if err != nil {
			log.Errorf("Failed to attach to container: %v", err)
			c.sendJSON(protocol.NewErrorMessage(msg.ExecID, err.Error(), "ATTACH_START_ERROR"))
			cancel()
			return
		}
		log.Debugf("Attach successful for session %s", msg.ExecID)
	} else {
		log.Infof("Starting exec session: %s in container %s (cmd: %s, user: %s)", msg.ExecID, msg.ContainerID, msg.Cmd, msg.User)

		// Create exec instance
		log.Debugf("Creating Docker exec for session %s", msg.ExecID)
		execResp, cerr := c.dockerClient.CreateExec(ctx, &docker.ExecConfig{
			ContainerID: msg.ContainerID,
			Cmd:         []string{msg.Cmd},
			User:        msg.User,
			Tty:         true,
		})
		if cerr != nil {
			log.Errorf("Failed to create exec: %v", cerr)
			c.sendJSON(protocol.NewErrorMessage(msg.ExecID, cerr.Error(), "EXEC_CREATE_ERROR"))
			cancel()
			return
		}
		dockerExec = execResp.ID
		log.Debugf("Created Docker exec: %s for session %s", dockerExec, msg.ExecID)

		// Start exec with hijack
		log.Debugf("Starting exec attach for session %s", msg.ExecID)
		hijacked, err = c.dockerClient.StartExecAttach(ctx, dockerExec)
		if err != nil {
			log.Errorf("Failed to start exec: %v", err)
			c.sendJSON(protocol.NewErrorMessage(msg.ExecID, err.Error(), "EXEC_START_ERROR"))
			cancel()
			return
		}
		log.Debugf("Exec attach successful for session %s", msg.ExecID)
	}

	// Store session FIRST so resize/input messages don't fail
	session := &ExecSession{
		ExecID:       msg.ExecID,
		DockerExecID: dockerExec,
		ContainerID:  msg.ContainerID,
		Attach:       msg.Attach,
		Conn:         hijacked,
		Cancel:       cancel,
	}

	c.execSessionsMu.Lock()
	c.execSessions[msg.ExecID] = session
	c.execSessionsMu.Unlock()

	log.Debugf("Stored exec session %s", msg.ExecID)

	// Send ready message
	c.sendJSON(protocol.NewExecReadyMessage(msg.ExecID))

	// Resize terminal to initial size (after session is stored)
	if msg.Cols > 0 && msg.Rows > 0 {
		c.resizeSession(ctx, session, msg.Rows, msg.Cols)
	}

	// Start reading output from Docker
	go c.readExecOutput(session)
}

// readExecOutput reads output from exec session and sends to Dockhand
func (c *Client) readExecOutput(session *ExecSession) {
	defer func() {
		c.execSessionsMu.Lock()
		delete(c.execSessions, session.ExecID)
		c.execSessionsMu.Unlock()
		c.execInputs.remove(session.ExecID)

		if session.Conn != nil && session.Conn.Conn != nil {
			session.Conn.Conn.Close()
		}
		session.Cancel()

		c.sendJSON(protocol.NewExecEndMessage(session.ExecID, "container_exit"))
		log.Infof("Exec session ended: %s", session.ExecID)
	}()

	// First, send any leftover data from the HTTP header parsing
	if len(session.Conn.Leftover) > 0 {
		c.sendJSON(protocol.NewExecOutputMessage(session.ExecID, session.Conn.Leftover))
	}

	// Use pooled buffer for reading exec output
	bufPtr := pool.GetBuffer()
	defer pool.PutBuffer(bufPtr)
	buf := *bufPtr

	for {
		n, err := session.Conn.Conn.Read(buf)
		if n > 0 {
			// Send output to Dockhand
			c.sendJSON(protocol.NewExecOutputMessage(session.ExecID, buf[:n]))
		}
		if err != nil {
			if err != io.EOF {
				log.Debugf("Exec read error: %v", err)
			}
			return
		}
	}
}

// handleExecInput handles terminal input from user
func (c *Client) handleExecInput(msg *protocol.ExecInputMessage) {
	// Retry a few times since input may arrive before exec session is fully stored
	var session *ExecSession
	var ok bool
	for i := 0; i < 10; i++ {
		c.execSessionsMu.RLock()
		session, ok = c.execSessions[msg.ExecID]
		c.execSessionsMu.RUnlock()

		if ok {
			break
		}

		// Wait a bit for session to be created
		time.Sleep(50 * time.Millisecond)
	}

	if !ok {
		log.Warnf("Exec session not found after retries: %s", msg.ExecID)
		return
	}

	// Decode base64 input
	data, err := base64.StdEncoding.DecodeString(msg.Data)
	if err != nil {
		log.Errorf("Failed to decode exec input: %v", err)
		return
	}

	// Write to Docker
	if session.Conn != nil && session.Conn.Conn != nil {
		if _, err := session.Conn.Conn.Write(data); err != nil {
			log.Errorf("Failed to write exec input: %v", err)
		}
	}
}

// handleExecResize handles terminal resize
func (c *Client) handleExecResize(msg *protocol.ExecResizeMessage) {
	// Retry a few times since resize may arrive before exec session is fully stored
	var session *ExecSession
	var ok bool
	for i := 0; i < 10; i++ {
		c.execSessionsMu.RLock()
		session, ok = c.execSessions[msg.ExecID]
		c.execSessionsMu.RUnlock()

		if ok {
			break
		}

		// Wait a bit for session to be created
		time.Sleep(50 * time.Millisecond)
	}

	if !ok {
		log.Warnf("Exec session not found for resize after retries: %s", msg.ExecID)
		return
	}

	c.resizeSession(context.Background(), session, msg.Rows, msg.Cols)
}

// resizeSession resizes a session's terminal, targeting the container for attach
// sessions and the exec instance otherwise.
func (c *Client) resizeSession(ctx context.Context, session *ExecSession, rows, cols int) {
	var err error
	if session.Attach {
		err = c.dockerClient.ResizeContainer(ctx, session.ContainerID, rows, cols)
	} else {
		err = c.dockerClient.ResizeExec(ctx, session.DockerExecID, rows, cols)
	}
	if err != nil {
		log.Warnf("Failed to resize terminal: %v", err)
	}
}

// handleExecEnd handles end of exec session
func (c *Client) handleExecEnd(msg *protocol.ExecEndMessage) {
	c.execSessionsMu.Lock()
	session, ok := c.execSessions[msg.ExecID]
	if ok {
		delete(c.execSessions, msg.ExecID)
		// Close connection and cancel while holding the lock to prevent race
		// with readExecOutput which may still be reading from the connection
		log.Infof("Closing exec session: %s (reason: %s)", msg.ExecID, msg.Reason)
		if session.Conn != nil && session.Conn.Conn != nil {
			session.Conn.Conn.Close()
		}
		session.Cancel()
	}
	c.execSessionsMu.Unlock()
	c.execInputs.remove(msg.ExecID)
}

// close closes the WebSocket connection
func (c *Client) close() {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Close all exec sessions
	c.execSessionsMu.Lock()
	for id, session := range c.execSessions {
		if session.Conn != nil && session.Conn.Conn != nil {
			session.Conn.Conn.Close()
		}
		session.Cancel()
		delete(c.execSessions, id)
	}
	c.execSessionsMu.Unlock()
	c.execInputs.removeAll()

	if c.conn != nil {
		// Send close frame with normal closure status
		c.conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, "shutdown"),
			time.Now().Add(3*time.Second),
		)
		c.conn.Close()
		c.conn = nil
	}
}

// setConnected updates the connection status
func (c *Client) setConnected(status bool) {
	c.connectedMu.Lock()
	c.connected = status
	c.connectedMu.Unlock()
}

// isConnected returns true if connected to Dockhand
func (c *Client) isConnected() bool {
	c.connectedMu.RLock()
	defer c.connectedMu.RUnlock()
	return c.connected
}

// tokenRedactRegex is pre-compiled to avoid regex compilation on every sendJSON call
var tokenRedactRegex = regexp.MustCompile(`"token"\s*:\s*"[^"]*"`)

// redactJSONField replaces token values with [REDACTED] in a string
func redactTokenField(s string) string {
	return tokenRedactRegex.ReplaceAllString(s, `"token":"[REDACTED]"`)
}

// startHealthServer starts a minimal HTTP server for Docker health checks
func (c *Client) startHealthServer() {
	mux := http.NewServeMux()

	// Health endpoint - same as Standard mode
	mux.HandleFunc("/_hawser/health", func(w http.ResponseWriter, r *http.Request) {
		// Check Docker connectivity
		if err := c.dockerClient.Ping(r.Context()); err != nil {
			http.Error(w, "Docker unhealthy: "+err.Error(), http.StatusServiceUnavailable)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if c.isConnected() {
			w.Write([]byte(`{"status":"healthy","mode":"edge","connected":true}`))
		} else {
			w.Write([]byte(`{"status":"healthy","mode":"edge","connected":false}`))
		}
	})

	addr := fmt.Sprintf("%s:%d", c.cfg.BindAddress, c.cfg.Port)
	server := &http.Server{
		Addr:         addr,
		Handler:      mux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}

	log.Infof("Starting health server on %s", addr)

	// Run until stop signal
	go func() {
		<-c.stop
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Shutdown(ctx)
	}()

	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Warnf("Health server error: %v", err)
	}
}
