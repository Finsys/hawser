package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Finsys/hawser/internal/log"
)

// validEnvKeyRegex matches safe environment variable names: letters, digits, underscores.
// Rejects dangerous keys like LD_PRELOAD, PATH, DOCKER_HOST etc. via denylist below.
var validEnvKeyRegex = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// deniedEnvKeys are environment variable names that could be used for code execution
// or to redirect Docker operations to an attacker-controlled endpoint.
var deniedEnvKeys = map[string]bool{
	"LD_PRELOAD":        true,
	"LD_LIBRARY_PATH":   true,
	"PATH":              true,
	"DOCKER_HOST":       true,
	"DOCKER_CONFIG":     true,
	"DOCKER_CERT_PATH":  true,
	"DOCKER_TLS_VERIFY": true,
	"DOCKER_CONTEXT":    true,
	"HOME":              true,
	"SHELL":             true,
	"BASH_ENV":          true,
	"ENV":               true,
	"CDPATH":            true,
	"IFS":               true,
}

// inheritedEnvKeys are the agent's own variables a compose command keeps. DOCKER_CONFIG
// keeps compose on the config docker login just wrote to; TMPDIR gives it a writable
// temp dir where /tmp is read-only (the systemd unit points both at /run/hawser).
var inheritedEnvKeys = []string{"PATH", "HOME", "USER", "DOCKER_CONFIG", "TMPDIR"}

// inheritedEnv returns KEY=value for each inheritedEnvKeys entry that lookup finds.
func inheritedEnv(lookup func(string) (string, bool)) []string {
	var env []string
	for _, key := range inheritedEnvKeys {
		if val, ok := lookup(key); ok {
			env = append(env, key+"="+val)
		}
	}
	return env
}

// ComposeClient handles Docker Compose operations
type ComposeClient struct {
	dockerSocket   string
	composeCmd     string   // "docker" for v2, "docker-compose" for v1
	composeArgs    []string // ["compose"] for v2, [] for v1
	composeChecked bool
	apiVersion     string // Docker API version to use (for version negotiation)
	stacksDir      string // Base directory for stack files
}

// NewComposeClient creates a new Compose client
func NewComposeClient(dockerSocket, stacksDir string) *ComposeClient {
	return &ComposeClient{
		dockerSocket: dockerSocket,
		stacksDir:    stacksDir,
	}
}

// SetAPIVersion sets the Docker API version to use for compose commands.
// This enables compatibility when the docker CLI version differs from the daemon.
func (c *ComposeClient) SetAPIVersion(version string) {
	c.apiVersion = version
}

// detectComposeCommand checks which compose command is available
// Tries docker compose (v2) first, then docker-compose (v1)
func (c *ComposeClient) detectComposeCommand() error {
	if c.composeChecked {
		return nil
	}

	// Try docker compose (v2) first
	cmd := exec.Command("docker", "compose", "version")
	if err := cmd.Run(); err == nil {
		c.composeCmd = "docker"
		c.composeArgs = []string{"compose"}
		c.composeChecked = true
		log.Debugf("Using docker compose (v2)")
		return nil
	}

	// Try docker-compose (v1)
	cmd = exec.Command("docker-compose", "version")
	if err := cmd.Run(); err == nil {
		c.composeCmd = "docker-compose"
		c.composeArgs = []string{}
		c.composeChecked = true
		log.Debugf("Using docker-compose (v1)")
		return nil
	}

	return fmt.Errorf("Docker Compose is not installed. Please install either 'docker compose' (v2) or 'docker-compose' (v1)")
}

// RegistryCredentials holds credentials for a Docker registry
type RegistryCredentials struct {
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// ComposeOperation represents a compose operation request
type ComposeOperation struct {
	Operation       string                `json:"operation"` // up, down, pull, build, ps, logs
	ProjectName     string                `json:"projectName"`
	WorkDir         string                `json:"workDir"`
	ComposeFile     string                `json:"composeFile,omitempty"`     // Content of compose file
	ComposeFileName string                `json:"composeFileName,omitempty"` // Explicit compose filename to use (e.g., "docker-compose.prod.yml")
	Files           map[string]string     `json:"files,omitempty"`           // All files to write (relative path -> content)
	FileModes       map[string]uint32     `json:"fileModes,omitempty"`       // Sparse exec-bit modes (relative path -> mode); absent entry means 0644
	Services        []string              `json:"services,omitempty"`        // Specific services to operate on
	Options         map[string]string     `json:"options,omitempty"`         // Additional options
	EnvVars         map[string]string     `json:"envVars,omitempty"`         // Environment variables for variable substitution
	Registries      []RegistryCredentials `json:"registries,omitempty"`      // Registry credentials for docker login
	ForceRecreate   bool                  `json:"forceRecreate,omitempty"`   // Force recreation of containers (--force-recreate)
	RemoveVolumes   bool                  `json:"removeVolumes,omitempty"`   // Remove volumes on down (--volumes)
	ServiceName     string                `json:"serviceName,omitempty"`     // Target specific service only (with --no-deps)
	Build           bool                  `json:"build,omitempty"`           // Build images before starting (--build)
	NoBuildCache    bool                  `json:"noBuildCache,omitempty"`    // Build without cache (--no-cache)
	PullBase        bool                  `json:"pullBase,omitempty"`        // build: pull newer base images first (--pull)
	PullPolicy      string                `json:"pullPolicy,omitempty"`      // Pull policy: 'always' | 'missing' | 'never'
	FilesToDelete   []FileToDelete        `json:"filesToDelete,omitempty"`   // Git deletion sync (#966): hash-verified file removals
	RemoveFiles     bool                  `json:"removeFiles,omitempty"`     // On down: remove the stack directory entirely (#1162, stack deletion only)
	// ClearEnvFiles names Dockhand-managed env files (.env) no longer being sent that
	// must be removed from the host, so a variable that became a secret stops being read
	// from a stale plaintext file. Not hash-verified (the host copy is from an earlier
	// deploy); only the fixed managed-env allow-list is honoured, and a name also in
	// Files is kept (it is being rewritten this deploy). An older agent ignores the field.
	ClearEnvFiles []string `json:"clearEnvFiles,omitempty"`
	// StreamOutput requests that Execute's onLine callback be wired up, so the
	// caller receives one message per output line as the compose command runs
	// instead of only the buffered result at the end. Defaults to false: a
	// caller that doesn't know this field (an older Dockhand) gets exactly the
	// old behavior, never unsolicited per-line messages.
	StreamOutput bool `json:"streamOutput,omitempty"`
}

// ComposeResult is the result of a compose operation
type ComposeResult struct {
	Success  bool   `json:"success"`
	Output   string `json:"output"`
	Error    string `json:"error,omitempty"`
	ExitCode int    `json:"exitCode"`
	// Git deletion sync report. Every requested FilesToDelete entry appears in
	// exactly one of these — Dockhand uses their presence to detect support.
	DeletedFiles []string      `json:"deletedFiles,omitempty"`
	SkippedFiles []SkippedFile `json:"skippedFiles,omitempty"`
}

// loginToRegistries logs into all provided registries before compose operations
func (c *ComposeClient) loginToRegistries(ctx context.Context, registries []RegistryCredentials) {
	if len(registries) == 0 {
		return
	}

	for _, reg := range registries {
		if reg.Username == "" || reg.Password == "" {
			continue
		}

		// Extract host from URL
		var registryHost string
		if strings.HasPrefix(reg.URL, "http://") || strings.HasPrefix(reg.URL, "https://") {
			// Parse as URL to extract host
			parts := strings.SplitN(reg.URL, "://", 2)
			if len(parts) == 2 {
				registryHost = strings.Split(parts[1], "/")[0]
			}
		} else {
			registryHost = reg.URL
		}

		if registryHost == "" {
			log.Debugf("Compose: Skipping registry with empty host: %s", reg.URL)
			continue
		}

		log.Debugf("Compose: Logging into registry %s", registryHost)

		cmd := exec.CommandContext(ctx, "docker", "login", "-u", reg.Username, "--password-stdin", registryHost)
		cmd.Env = append(os.Environ(), fmt.Sprintf("DOCKER_HOST=unix://%s", c.dockerSocket))
		cmd.Stdin = strings.NewReader(reg.Password)

		var stderr bytes.Buffer
		cmd.Stderr = &stderr

		if err := cmd.Run(); err != nil {
			log.Warnf("Compose: Failed to login to %s: %s", registryHost, strings.TrimSpace(stderr.String()))
		} else {
			log.Debugf("Compose: Successfully logged into %s", registryHost)
		}
	}
}

// teeLines wires dst (the buffer Execute already accumulates for the final
// result) to also emit complete lines to onLine as they arrive. If onLine is
// nil, it returns dst unchanged and a no-op closer -- today's behavior.
//
// The caller MUST call the returned close() after cmd.Run() returns: io.Pipe
// is synchronous, the scanner only flushes its final unterminated line on
// EOF, and without the close the scanner goroutine blocks forever -- a leak
// on every call.
func teeLines(dst *bytes.Buffer, onLine func(string)) (io.Writer, func()) {
	if onLine == nil {
		return dst, func() {}
	}
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Close the read end on the way out no matter how we exit. ReadString
		// removes the one known early-return (Scanner's ErrTooLong on a >1MB
		// line), but a future one -- e.g. a panic in onLine -- would again
		// leave the writer with no reader and block it forever. Closing pr
		// hands any further write ErrClosedPipe instead of a permanent block.
		defer pr.Close()
		// bufio.Reader, not bufio.Scanner: Scanner caps a line at its buffer
		// size and, once a line exceeds it, stops reading -- which leaves the
		// pipe with no reader and blocks the compose subprocess's writes
		// forever (cmd.Run never returns). ReadString has no such cap and
		// returns the trailing partial line on EOF.
		br := bufio.NewReader(pr)
		for {
			line, err := br.ReadString('\n')
			if len(line) > 0 {
				onLine(strings.TrimRight(line, "\n"))
			}
			if err != nil {
				return // io.EOF on pw.Close(), or a pipe error
			}
		}
	}()
	return io.MultiWriter(dst, pw), func() {
		pw.Close() // EOF to the reader: flushes any final unterminated line
		<-done     // no line may arrive after Execute returned
	}
}

// Execute runs a Docker Compose operation. onLine, if non-nil, is invoked
// with each complete line of stdout/stderr as the compose command produces
// it (interleaved across both streams, same as a terminal would show them).
// Pass nil for today's behavior: buffered output only, returned in the
// result once the command has finished.
//
// onLine is called from two separate goroutines -- one teeLines scanner for
// stdout, one for stderr, running concurrently for the lifetime of the
// command -- so it MUST be safe to call from multiple goroutines at once.
// A callback that only forwards to something already safe for concurrent
// use (e.g. Client.sendJSON, which takes its own lock) needs no extra
// synchronization; a callback with its own mutable state does.

// writeStackFiles materializes a stack's files under stackDir. files maps a
// relative path to its content (base64:-prefixed for binary); modes is a sparse
// relative-path -> mode map carrying the executable bit for the few files that
// have one. A path with no mode entry, or a nil modes map, is written 0644,
// except a managed env file (.env, .env.dockhand): 0600 when new, else its mode.
// Every path is validated to stay within stackDir before anything is written.
func writeStackFiles(stackDir string, files map[string]string, modes map[string]uint32) error {
	for relPath, content := range files {
		absFilePath, err := filepath.Abs(filepath.Join(stackDir, relPath))
		if err != nil {
			return fmt.Errorf("Failed to resolve path for %s: %v", relPath, err)
		}
		if !strings.HasPrefix(absFilePath, stackDir+string(os.PathSeparator)) && absFilePath != stackDir {
			return fmt.Errorf("Path traversal rejected: %s escapes stack directory", relPath)
		}

		if dir := filepath.Dir(absFilePath); dir != stackDir {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return fmt.Errorf("Failed to create directory for %s: %v", relPath, err)
			}
		}

		// Decode content: base64-prefixed values contain binary data.
		var fileBytes []byte
		if strings.HasPrefix(content, "base64:") {
			decoded, err := base64.StdEncoding.DecodeString(content[7:])
			if err != nil {
				return fmt.Errorf("Failed to decode base64 content for %s: %v", relPath, err)
			}
			fileBytes = decoded
		} else {
			fileBytes = []byte(content)
		}

		// An executable file in the git checkout carries its exec bit via modes
		// (sparse: only executables have an entry). Without an entry, fall back to 0644.
		// A Dockhand-managed env file holds credentials: it is created 0600, and an
		// existing one keeps the mode it has, so a user's chmod survives a redeploy.
		mode := os.FileMode(0644)
		if m, ok := modes[relPath]; ok {
			mode = os.FileMode(m).Perm()
		} else if managedEnvFiles[relPath] {
			mode = 0600
			if fi, err := os.Stat(absFilePath); err == nil && fi.Mode().IsRegular() {
				mode = fi.Mode().Perm()
			}
		}

		if err := os.WriteFile(absFilePath, fileBytes, mode); err != nil {
			return fmt.Errorf("Failed to write file %s: %v", relPath, err)
		}
		// os.WriteFile applies the mode only when it creates the file (and even then
		// subject to umask), so on a re-deploy of an existing file the bit would be
		// lost. Set it explicitly.
		if err := os.Chmod(absFilePath, mode); err != nil {
			return fmt.Errorf("Failed to set mode on %s: %v", relPath, err)
		}
		log.Debugf("Compose: Wrote file %s to %s (mode %o)", relPath, absFilePath, mode)
	}
	return nil
}

func (c *ComposeClient) Execute(ctx context.Context, op *ComposeOperation, onLine func(string)) (*ComposeResult, error) {
	// `docker compose up` has no --no-cache, so a no-cache rebuild runs `build --no-cache`
	// first and then `up --build`, which is a cache hit. `up` must keep --build: without it
	// a pull policy pulls a registry tag over the fresh image. File deletions go with the
	// build step, so a file removed from the stack is not in the build context.
	if op.Operation == "up" && op.Build && op.NoBuildCache {
		buildOp := *op
		buildOp.Operation = "build"
		buildOp.PullBase = false
		built, err := c.execute(ctx, &buildOp, onLine)
		if err != nil || !built.Success {
			return built, err
		}
		upOp := *op
		upOp.NoBuildCache = false
		upOp.FilesToDelete = nil
		result, err := c.execute(ctx, &upOp, onLine)
		if result != nil {
			result.Output = strings.TrimSpace(built.Output + "\n" + result.Output)
			result.DeletedFiles = built.DeletedFiles
			result.SkippedFiles = built.SkippedFiles
		}
		return result, err
	}
	return c.execute(ctx, op, onLine)
}

func (c *ComposeClient) execute(ctx context.Context, op *ComposeOperation, onLine func(string)) (*ComposeResult, error) {
	// Detect compose command on first use
	if err := c.detectComposeCommand(); err != nil {
		return &ComposeResult{
			Success:  false,
			Error:    err.Error(),
			ExitCode: 1,
		}, nil
	}

	// Login to registries before operations that pull (a build pulls its base images)
	if op.Operation == "up" || op.Operation == "pull" || op.Operation == "build" {
		c.loginToRegistries(ctx, op.Registries)
	}

	// Build command arguments
	args := []string{}

	// Add project name if specified
	if op.ProjectName != "" {
		args = append(args, "-p", op.ProjectName)
	}

	// Determine if we should use file-based approach or stdin
	var stdinContent string
	var stackDir string

	if len(op.Files) > 0 && c.stacksDir != "" {
		// NEW: File-based approach - write all files to stack directory
		stackDir = filepath.Join(c.stacksDir, op.ProjectName)

		// Resolve stackDir to absolute path for path traversal validation
		absStackDir, err := filepath.Abs(stackDir)
		if err != nil {
			return &ComposeResult{
				Success:  false,
				Error:    fmt.Sprintf("Failed to resolve stack directory: %v", err),
				ExitCode: 1,
			}, nil
		}
		stackDir = absStackDir

		// Create stack directory
		if err := os.MkdirAll(stackDir, 0755); err != nil {
			return &ComposeResult{
				Success:  false,
				Error:    fmt.Sprintf("Failed to create stack directory %s: %v. Ensure STACKS_DIR points to a writable path.", stackDir, err),
				ExitCode: 1,
			}, nil
		}

		// Write all files
		if err := writeStackFiles(stackDir, op.Files, op.FileModes); err != nil {
			return &ComposeResult{
				Success:  false,
				Error:    err.Error(),
				ExitCode: 1,
			}, nil
		}

		log.Debugf("Compose: Wrote %d files to %s", len(op.Files), stackDir)

		// Determine compose file name:
		// 1. If ComposeFileName is explicitly provided, use it
		// 2. Otherwise, auto-detect from standard filenames
		composeFileName := ""
		if op.ComposeFileName != "" {
			// Explicit compose filename provided - use it directly
			composeFileName = op.ComposeFileName
			log.Debugf("Compose: Using explicit compose filename: %s", composeFileName)
		} else {
			// Auto-detect compose file from written files
			for _, name := range []string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"} {
				if _, exists := op.Files[name]; exists {
					composeFileName = name
					break
				}
			}
		}

		if composeFileName != "" {
			args = append(args, "-f", filepath.Join(stackDir, composeFileName))
		} else if op.ComposeFile != "" {
			// Fallback: write compose content to docker-compose.yml
			composePath := filepath.Join(stackDir, "docker-compose.yml")
			if err := os.WriteFile(composePath, []byte(op.ComposeFile), 0644); err != nil {
				return &ComposeResult{
					Success:  false,
					Error:    fmt.Sprintf("Failed to write compose file: %v", err),
					ExitCode: 1,
				}, nil
			}
			args = append(args, "-f", composePath)
		}
	} else if op.ComposeFile != "" {
		// LEGACY: stdin-based approach (no files provided)
		stdinContent = op.ComposeFile
		args = append(args, "-f", "-")
	}

	// Git deletion sync (#966): remove files that were deleted from the git
	// repository. Runs before compose up so removed config files are not
	// mounted. Every entry is hash-verified and containment-checked by the
	// applier — user data and locally modified files are never touched.
	var deletedFiles []string
	var skippedFiles []SkippedFile
	if (op.Operation == "up" || op.Operation == "build") && len(op.FilesToDelete) > 0 {
		delDir := stackDir
		if delDir == "" && c.stacksDir != "" && op.ProjectName != "" {
			if abs, err := filepath.Abs(filepath.Join(c.stacksDir, op.ProjectName)); err == nil {
				delDir = abs
			}
		}
		if delDir != "" {
			deletedFiles, skippedFiles = applyFileDeletions(delDir, op.FilesToDelete, false)
		} else {
			for _, f := range op.FilesToDelete {
				skippedFiles = append(skippedFiles, SkippedFile{Path: f.Path, Reason: "apply-failed"})
			}
			log.Warnf("Deletion sync: no stack directory available, %d deletion(s) deferred", len(op.FilesToDelete))
		}
	}

	// Clear Dockhand-managed env files no longer sent (a variable that became a secret, so
	// its .env is not generated), so compose stops reading a stale value from the host.
	// Only the fixed managed-env allow-list is touched, never a file being written this
	// deploy. Runs before the env-file args below so a cleared file is not attached.
	if (op.Operation == "up" || op.Operation == "build") && len(op.ClearEnvFiles) > 0 && stackDir != "" {
		if cleared := clearManagedEnvFiles(stackDir, op.ClearEnvFiles, op.Files); len(cleared) > 0 {
			log.Debugf("Compose: cleared %d stale managed env file(s) in %s", len(cleared), stackDir)
		}
	}

	// Add env files from the stack directory.
	// Order matters: .env first (base repo values), .env.dockhand second (user overrides).
	// Later --env-file entries override earlier ones in Docker Compose.
	if stackDir != "" {
		envPath := filepath.Join(stackDir, ".env")
		if _, err := os.Stat(envPath); err == nil {
			args = append(args, "--env-file", envPath)
			log.Debugf("Compose: Adding --env-file %s", envPath)
		}
		envDockhandPath := filepath.Join(stackDir, ".env.dockhand")
		if _, err := os.Stat(envDockhandPath); err == nil {
			args = append(args, "--env-file", envDockhandPath)
			log.Debugf("Compose: Adding --env-file %s", envDockhandPath)
		}
	}

	// Add operation-specific arguments
	switch op.Operation {
	case "up":
		args = append(args, "up", "-d", "--remove-orphans")
		if op.Build {
			args = append(args, "--build")
		}
		if op.PullPolicy != "" {
			args = append(args, "--pull", op.PullPolicy)
		}
		if op.ForceRecreate {
			args = append(args, "--force-recreate")
		}
		// If targeting a specific service, add --no-deps to avoid affecting other services
		if op.ServiceName != "" {
			if strings.HasPrefix(op.ServiceName, "-") {
				return &ComposeResult{
					Success:  false,
					Error:    fmt.Sprintf("Invalid service name: %q", op.ServiceName),
					ExitCode: 1,
				}, nil
			}
			args = append(args, "--no-deps", op.ServiceName)
		}
	case "down":
		args = append(args, "down", "--remove-orphans")
		if op.RemoveVolumes {
			args = append(args, "--volumes")
		}
	case "pull":
		args = append(args, "pull")
	case "build":
		args = append(args, "build")
		if op.PullBase {
			args = append(args, "--pull")
		}
		if op.NoBuildCache {
			args = append(args, "--no-cache")
		}
	case "ps":
		args = append(args, "ps", "--format", "json")
	case "logs":
		args = append(args, "logs", "--tail", "100")
		if tail, ok := op.Options["tail"]; ok {
			args[len(args)-1] = tail
		}
	case "restart":
		args = append(args, "restart")
	case "stop":
		args = append(args, "stop")
	case "start":
		args = append(args, "start")
	default:
		return nil, fmt.Errorf("unsupported compose operation: %s", op.Operation)
	}

	// Add specific services if specified (legacy field for backward compatibility)
	// Reject values starting with "-" to prevent flag injection
	for _, svc := range op.Services {
		if strings.HasPrefix(svc, "-") {
			return &ComposeResult{
				Success:  false,
				Error:    fmt.Sprintf("Invalid service name: %q", svc),
				ExitCode: 1,
			}, nil
		}
		args = append(args, svc)
	}

	// Build full command args: composeArgs + args
	fullArgs := append(c.composeArgs, args...)

	// Execute compose command
	cmd := exec.CommandContext(ctx, c.composeCmd, fullArgs...)

	// Structural guard for the whole "Wait() hangs on an output-copy goroutine"
	// class: when the context fires, exec kills the process but Wait() still
	// blocks on the stdout/stderr copier. WaitDelay caps that wait -- after the
	// process is gone, Wait() returns within WaitDelay even if a copier is
	// wedged, so a timeout always bites regardless of which writer stalls.
	cmd.WaitDelay = 10 * time.Second

	// Set working directory (use stackDir if files were written, otherwise use WorkDir)
	if stackDir != "" {
		cmd.Dir = stackDir
	} else if op.WorkDir != "" {
		cmd.Dir = op.WorkDir
	}

	// Set clean environment to prevent host env vars from overriding compose stack variables
	cmd.Env = []string{
		fmt.Sprintf("DOCKER_HOST=unix://%s", c.dockerSocket),
	}
	cmd.Env = append(cmd.Env, inheritedEnv(os.LookupEnv)...)

	// Set API version for compatibility with newer Docker daemons
	// This allows older docker CLI to work with newer daemons
	if c.apiVersion != "" {
		cmd.Env = append(cmd.Env, fmt.Sprintf("DOCKER_API_VERSION=%s", c.apiVersion))
		log.Debugf("Compose: Using API version %s", c.apiVersion)
	}

	// Add environment variables for compose variable substitution
	for key, value := range op.EnvVars {
		// Validate env var key format (alphanumeric + underscore only)
		if !validEnvKeyRegex.MatchString(key) {
			return &ComposeResult{
				Success:  false,
				Error:    fmt.Sprintf("Invalid environment variable name: %q", key),
				ExitCode: 1,
			}, nil
		}
		// Block dangerous env vars that could enable code execution or redirect Docker
		if deniedEnvKeys[strings.ToUpper(key)] {
			log.Warnf("Compose: Blocked dangerous environment variable: %s", key)
			continue
		}
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", key, value))
	}

	// Log the command being executed
	log.Debugf("Compose: %s %s (project=%s)", c.composeCmd, strings.Join(fullArgs, " "), op.ProjectName)

	// Capture output. Compose writes progress to stderr, not stdout in most
	// cases -- but WITH a build the bulk of the output lands on stdout
	// (measured in task 0), so both streams are wired to onLine, not stderr
	// alone.
	var stdout, stderr bytes.Buffer
	stdoutWriter, closeStdout := teeLines(&stdout, onLine)
	stderrWriter, closeStderr := teeLines(&stderr, onLine)
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter

	// Pipe compose content via stdin if provided
	if stdinContent != "" {
		cmd.Stdin = strings.NewReader(stdinContent)
	}

	err := cmd.Run()
	closeStdout() // after Run(), before the streamed buffers are read below
	closeStderr()

	result := &ComposeResult{
		Success:      err == nil,
		Output:       stdout.String(),
		ExitCode:     0,
		DeletedFiles: deletedFiles,
		SkippedFiles: skippedFiles,
	}

	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			result.ExitCode = exitErr.ExitCode()
		}
		result.Error = stderr.String()
		if result.Error == "" {
			result.Error = err.Error()
		}
		log.Debugf("Compose failed: exit=%d error=%s", result.ExitCode, result.Error)
	} else {
		log.Debugf("Compose completed: %s (project=%s)", op.Operation, op.ProjectName)
	}

	// Stack deletion (#1162): after a successful down with removeFiles, delete
	// EXACTLY the files Dockhand listed — hash-verified, containment-checked —
	// then remove emptied directories (non-recursive). The agent never decides
	// what to delete on its own: an empty list deletes nothing, files modified
	// on this host are kept, and the stack directory itself disappears only
	// when nothing else (e.g. volume data) lives in it.
	// A plain "down" (removeFiles=false) never touches files.
	if op.Operation == "down" && result.Success && op.RemoveFiles && c.stacksDir != "" && op.ProjectName != "" {
		base, baseErr := filepath.Abs(c.stacksDir)
		dir, dirErr := filepath.Abs(filepath.Join(c.stacksDir, op.ProjectName))
		if baseErr == nil && dirErr == nil && dir != base && strings.HasPrefix(dir, base+string(os.PathSeparator)) {
			if len(op.FilesToDelete) > 0 {
				removed, kept := applyFileDeletions(dir, op.FilesToDelete, true)
				result.DeletedFiles = removed
				result.SkippedFiles = kept
			}
			if rmErr := os.Remove(dir); rmErr == nil {
				log.Infof("Removed stack directory %s (stack deleted)", dir)
			} else if _, statErr := os.Stat(dir); statErr == nil {
				log.Infof("Stack directory kept (contains files not written by Dockhand): %s", dir)
			}
		}
	}

	// For ps command, include stderr in output if it contains JSON
	if op.Operation == "ps" && stderr.Len() > 0 {
		// Check if stderr contains valid JSON (compose sometimes outputs to stderr)
		if strings.HasPrefix(strings.TrimSpace(stderr.String()), "[") {
			result.Output = stderr.String()
		}
	}

	// Fall back to stderr: compose writes its progress there, so stdout is
	// usually empty. This runs after the ps/JSON special case above so it
	// only kicks in when neither of them already produced an output.
	if strings.TrimSpace(result.Output) == "" {
		result.Output = stderr.String()
	}

	return result, nil
}

// ParseComposePS parses the JSON output of docker compose ps
func ParseComposePS(output string) ([]ComposeService, error) {
	var services []ComposeService
	if err := json.Unmarshal([]byte(output), &services); err != nil {
		return nil, err
	}
	return services, nil
}

// ComposeService represents a service from docker compose ps
type ComposeService struct {
	ID         string   `json:"ID"`
	Name       string   `json:"Name"`
	Service    string   `json:"Service"`
	State      string   `json:"State"`
	Status     string   `json:"Status"`
	Health     string   `json:"Health,omitempty"`
	Image      string   `json:"Image"`
	Publishers []string `json:"Publishers,omitempty"`
}

// IsAvailable checks if docker compose is available
func (c *ComposeClient) IsAvailable() bool {
	return c.detectComposeCommand() == nil
}

// GetVersion returns docker compose version
func (c *ComposeClient) GetVersion() (string, error) {
	if err := c.detectComposeCommand(); err != nil {
		return "", err
	}

	var cmd *exec.Cmd
	if c.composeCmd == "docker" {
		cmd = exec.Command("docker", "compose", "version", "--short")
	} else {
		cmd = exec.Command("docker-compose", "version", "--short")
	}
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}
