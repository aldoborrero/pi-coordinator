package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// KubernetesOptions configures the Kubernetes runner.
type KubernetesOptions struct {
	Binary               string
	Image                string
	Namespace            string
	SessionDir           string
	IdleTimeout          time.Duration
	Kubeconfig           string // empty = in-cluster config
	Plugins              []string
	PluginAgentDir       string
	PluginUpdateInterval time.Duration
	Logger               *slog.Logger

	// AgentHarness settings (kagent + OpenShell).
	OpenShellGatewayURL string // gRPC target for OpenShell gateway
	OpenShellToken      string // bearer token for OpenShell gateway
	OpenShellInsecure   bool   // skip TLS verification
	ModelConfigRef      string // kagent ModelConfig name for credential management

	// Git provisioning credentials.
	GitToken     string // resolved token value (not a file path)
	GitUserName  string
	GitUserEmail string
	GitCloneDir  string
	GitShallow   bool

	// AllowedDomains are extra sandbox egress hosts beyond the built-in
	// model-provider domains (e.g. Azure/Ollama/OpenRouter/Groq endpoints).
	AllowedDomains []string
}

// Kubernetes drives pi sessions by provisioning kagent AgentHarness sandboxes
// and communicating with them via the OpenShell gRPC API.
type Kubernetes struct {
	opts        KubernetesOptions
	clientset   kubernetes.Interface
	restConfig  *rest.Config
	mu          sync.Mutex
	procs       map[string]*K8sProcess
	models      []ModelInfo
	modelsReady bool
	modelWarm   sync.Once // ensures model cache is warmed exactly once
	provisioner sandboxProvisioner
}

const (
	// Default image when none is configured.
	defaultImage = "pi-agent:latest"

	// Container paths.
	containerHome     = "/home/pi"
	containerShell    = "/bin/sh"
	containerNPMCache = "/tmp/npm-cache"
	fallbackWorkdir   = "/workspace"

	// Pod labels (values).
	labelApp       = "pi-agent"
	labelManagedBy = "pico"

	// Pod label keys.
	labelKeyApp       = "app"
	labelKeySessionID = "session-id"
	labelKeyManagedBy = "managed-by"

	// GenerateName prefixes.
	modelQueryPodPrefix = "pi-model-query-"

	// Exec defaults.
	daemonCommand = "sleep"
	daemonArg     = "infinity"

	// Kagent API.
	kagentAPIPath  = "/apis/kagent.dev/v1alpha2"
	kagentResource = "agentharnesses"

	// Timeouts.
	agentHarnessReadyTimeout = 120 * time.Second
	agentHarnessPollInterval = 1 * time.Second
)

var _ Runner = (*Kubernetes)(nil)

// sessionHandle is the result of provisioning a sandbox — it carries an opaque
// identifier for deprovisioning and the stdin/stdout streams for the pi process.
type sessionHandle struct {
	ID     string
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	cancel context.CancelFunc
}

// sandboxProvisioner is the pluggable backend for the Kubernetes runner.
// The current implementation creates kagent AgentHarness sandboxes; the
// interface allows for future runtime backends.
type sandboxProvisioner interface {
	// Provision creates or reuses a sandbox and returns I/O handles.
	Provision(ctx context.Context, req StartRequest, piCmd []string) (*sessionHandle, error)
	// Deprovision tears down the sandbox when the session ends.
	Deprovision(ctx context.Context, handleID string) error
	// QueryModels discovers available models via a short-lived sandbox.
	QueryModels(ctx context.Context, image string) ([]ModelInfo, error)
	// Close releases any resources held by the provisioner (e.g. gRPC connections).
	Close() error
}

// K8sProcess wraps the stdin/stdout streams of a pi agent running inside a pod.
type K8sProcess struct {
	sessionID     string
	podName       string
	stdin         io.WriteCloser
	stdout        io.ReadCloser
	mu            sync.Mutex
	streaming     bool
	closed        bool // teardown guard — ensures deprovision runs exactly once
	reaperStarted bool // ensures idleKill is spawned at most once
	startedAt     time.Time
	lastUsed      time.Time
	currentModel  string
	cancel        context.CancelFunc
	teardownCtx   context.Context // context for deprovision calls from watch/idleKill
}

// NewKubernetes creates a new Kubernetes runner.
func NewKubernetes(opts KubernetesOptions) *Kubernetes {
	if opts.Binary == "" {
		opts.Binary = "pi"
	}
	if opts.Image == "" {
		opts.Image = defaultImage
	}
	if opts.Namespace == "" {
		opts.Namespace = "default"
	}
	if opts.IdleTimeout == 0 {
		opts.IdleTimeout = 5 * time.Minute
	}

	restConfig, err := kubeConfig(opts.Kubeconfig)
	if err != nil {
		if opts.Logger != nil {
			opts.Logger.Warn("kubernetes: failed to build rest config (will retry on ensure)", "error", err)
		}
	}
	var clientset kubernetes.Interface
	if restConfig != nil {
		clientset, err = kubernetes.NewForConfig(restConfig)
		if err != nil {
			if opts.Logger != nil {
				opts.Logger.Warn("kubernetes: failed to create clientset (will retry on ensure)", "error", err)
			}
		}
	}

	prov := newAgentHarnessProvisioner(provisionerConfig{
		clientset:           clientset,
		restConfig:          restConfig,
		namespace:           opts.Namespace,
		image:               opts.Image,
		openShellGatewayURL: opts.OpenShellGatewayURL,
		openShellToken:      opts.OpenShellToken,
		openShellInsecure:   opts.OpenShellInsecure,
		modelConfigRef:      opts.ModelConfigRef,
		logger:              opts.Logger,
		binary:              opts.Binary,
		extensions:          opts.Plugins,
		gitToken:            opts.GitToken,
		gitUserName:         opts.GitUserName,
		gitUserEmail:        opts.GitUserEmail,
		gitCloneDir:         cmpOrDefault(opts.GitCloneDir, "/sandbox/workspace"),
		gitShallow:          opts.GitShallow,
		allowedDomains:      opts.AllowedDomains,
	})

	return &Kubernetes{
		opts:        opts,
		clientset:   clientset,
		restConfig:  restConfig,
		procs:       make(map[string]*K8sProcess),
		provisioner: prov,
	}
}

// kubeConfig builds a Kubernetes rest.Config from a kubeconfig path or in-cluster config.
func kubeConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}

// ensureClientset lazily (re-)initialises the K8s clientset. This allows
// the runner to be created before the cluster is reachable (e.g. during
// coordinator startup outside a cluster).
func (k *Kubernetes) ensureClientset() error {
	if k.clientset != nil && k.restConfig != nil {
		return nil
	}
	restConfig, err := kubeConfig(k.opts.Kubeconfig)
	if err != nil {
		return fmt.Errorf("kubernetes: build config: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("kubernetes: create clientset: %w", err)
	}
	k.restConfig = restConfig
	k.clientset = clientset
	// Propagate the now-available clients to the provisioner, which was
	// constructed with nil clients if the cluster wasn't reachable at
	// NewKubernetes time.
	if ah, ok := k.provisioner.(*agentharnessProvisioner); ok {
		ah.cfg.clientset = clientset
		ah.cfg.restConfig = restConfig
	}
	return nil
}

// ---------------------------------------------------------------------------
// Runner interface
// ---------------------------------------------------------------------------

func (k *Kubernetes) Prompt(ctx context.Context, req StartRequest, message string, images []ImageAttachment) error {
	proc, _, err := k.ensure(ctx, req)
	if err != nil {
		return err
	}
	return proc.SendWithModel(req.Model, buildRPCPayload(rpcPrompt, message, images))
}

func (k *Kubernetes) Steer(ctx context.Context, req StartRequest, message string, images []ImageAttachment) error {
	proc, fresh, err := k.ensure(ctx, req)
	if err != nil {
		return err
	}
	if fresh {
		return proc.SendWithModel(req.Model, buildRPCPayload(rpcPrompt, message, images))
	}
	if proc.IsStreaming() {
		return proc.SendWithModel(req.Model, buildRPCPayload(rpcSteer, message, images))
	}
	return proc.SendWithModel(req.Model, buildRPCPayload(rpcPrompt, message, images))
}

func (k *Kubernetes) AvailableModels(ctx context.Context, refresh bool) ([]ModelInfo, error) {
	k.mu.Lock()
	if k.modelsReady && !refresh {
		models := cloneModels(k.models)
		k.mu.Unlock()
		return models, nil
	}
	k.mu.Unlock()

	models, err := k.provisioner.QueryModels(ctx, k.opts.Image)
	if err != nil {
		return nil, err
	}

	k.mu.Lock()
	k.models = cloneModels(models)
	k.modelsReady = true
	cached := cloneModels(k.models)
	k.mu.Unlock()
	return cached, nil
}

func (k *Kubernetes) ActiveProcesses() []ProcessInfo {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]ProcessInfo, 0, len(k.procs))
	for sessionID, proc := range k.procs {
		proc.mu.Lock()
		out = append(out, ProcessInfo{
			SessionID: sessionID,
			PID:       0, // K8s pods don't have a meaningful PID from coordinator perspective
			Busy:      proc.streaming,
			StartedAt: proc.startedAt,
			LastUsed:  proc.lastUsed,
		})
		proc.mu.Unlock()
	}
	return out
}

// teardown fully destroys a session: closes stdin, cancels the stream,
// deprovisions the cluster object (pod/AgentHarness), and removes the proc
// from the map.  It is idempotent — the closed guard ensures deprovision
// runs exactly once even when called concurrently from StopSession, watch,
// and idleKill.  The ctx is used for the deprovision call so that a
// cancelled shutdown doesn't block forever on an unreachable cluster.
func (k *Kubernetes) teardown(ctx context.Context, proc *K8sProcess) {
	proc.mu.Lock()
	if proc.closed {
		proc.mu.Unlock()
		return
	}
	proc.closed = true
	if proc.stdin != nil {
		_ = proc.stdin.Close()
		proc.stdin = nil
	}
	cancel := proc.cancel
	proc.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	if proc.podName != "" {
		if err := k.provisioner.Deprovision(ctx, proc.podName); err != nil && k.opts.Logger != nil {
			k.opts.Logger.Warn("kubernetes: deprovision", "handle", proc.podName, "error", err)
		}
	}

	k.mu.Lock()
	delete(k.procs, proc.sessionID)
	k.mu.Unlock()
}

func (k *Kubernetes) StopSession(ctx context.Context, sessionID string) error {
	k.mu.Lock()
	proc := k.procs[sessionID]
	k.mu.Unlock()
	if proc == nil {
		return ErrSessionNotActive
	}
	k.teardown(ctx, proc)
	return nil
}

// ---------------------------------------------------------------------------
// ensure / lifecycle
// ---------------------------------------------------------------------------

func (k *Kubernetes) ensure(ctx context.Context, req StartRequest) (*K8sProcess, bool, error) {
	k.mu.Lock()
	if proc := k.procs[req.SessionID]; proc != nil {
		k.mu.Unlock()
		return proc, false, nil
	}
	k.mu.Unlock()

	if err := k.ensureClientset(); err != nil {
		return nil, false, err
	}

	// Warm the model cache in the background exactly once.
	k.modelWarm.Do(func() {
		go func() {
			if _, err := k.AvailableModels(context.Background(), false); err != nil && k.opts.Logger != nil {
				k.opts.Logger.Warn("kubernetes: cache pi models failed", "error", err)
			}
		}()
	})

	if k.opts.SessionDir != "" {
		if err := os.MkdirAll(k.opts.SessionDir, 0o755); err != nil {
			return nil, false, fmt.Errorf("kubernetes: create session dir: %w", err)
		}
	}

	piCmd := k.buildPiCommand(ctx, req)

	handle, err := k.provisioner.Provision(ctx, req, piCmd)
	if err != nil {
		return nil, false, err
	}

	now := time.Now()
	// Derive a context for teardown calls from watch/idleKill goroutines.
	// This context outlives the original request context (which may be
	// cancelled after Provision returns) but is cancelled when the stream
	// is torn down via proc.cancel.
	teardownCtx, teardownCancel := context.WithCancel(context.Background())
	proc := &K8sProcess{
		sessionID:    req.SessionID,
		podName:      handle.ID,
		stdin:        handle.Stdin,
		stdout:       handle.Stdout,
		streaming:    true,
		startedAt:    now,
		lastUsed:     now,
		currentModel: req.Model,
		cancel: func() {
			teardownCancel()
			if handle.cancel != nil {
				handle.cancel()
			}
		},
		teardownCtx: teardownCtx,
	}

	k.mu.Lock()
	k.procs[req.SessionID] = proc
	k.mu.Unlock()

	go k.watch(proc, handle.Stdout)
	return proc, true, nil
}

func (k *Kubernetes) buildPiCommand(ctx context.Context, req StartRequest) []string {
	// Extensions are NOT passed as --extension flags here: the resolved paths
	// would point at this process's filesystem, not the remote sandbox. Instead
	// they ride on the AgentHarness CR (spec.extensions) and kagent's pi backend
	// installs them in-sandbox via ~/.pi/agent/settings.json. Image-baked
	// extensions are auto-discovered, so --no-extensions must not be set either.
	args := []string{k.opts.Binary}

	args = append(args, "--mode", "rpc", "--session-dir", k.opts.SessionDir)
	if len(k.opts.Plugins) > 0 && req.TopicID != 0 {
		args = append(args, "--topic", intString(req.TopicID))
	}
	if req.SessionID != "" {
		args = append(args, "--session-id", req.SessionID)
	}
	if req.Title != "" {
		args = append(args, "--name", req.Title)
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	return args
}

// Close releases resources held by the runner (e.g. the provisioner's gRPC connection).
func (k *Kubernetes) Close() error {
	return k.provisioner.Close()
}

func parseModelsResponse(r io.Reader) ([]ModelInfo, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var models []ModelInfo
	var responseErr error
	var outputSample []string
	for scanner.Scan() {
		line := string(scanner.Bytes())
		var resp struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Command string `json:"command"`
			Success bool   `json:"success"`
			Error   string `json:"error"`
			Data    struct {
				Models []ModelInfo `json:"models"`
			} `json:"data"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
			outputSample = appendSample(outputSample, line)
			continue
		}
		if resp.ID != rpcModelsQueryID || resp.Type != rpcResponse || resp.Command != rpcGetAvailableModels {
			outputSample = appendSample(outputSample, line)
			continue
		}
		if !resp.Success {
			responseErr = errors.New(resp.Error)
			continue
		}
		models = resp.Data.Models
	}
	if err := scanner.Err(); err != nil && responseErr == nil {
		responseErr = err
	}
	if responseErr != nil {
		return nil, responseErr
	}
	if len(models) == 0 {
		if len(outputSample) > 0 {
			return nil, fmt.Errorf("pi returned no available models; output: %s", strings.Join(outputSample, "\n"))
		}
		return nil, errors.New("pi returned no available models")
	}
	return models, nil
}

func (k *Kubernetes) watch(proc *K8sProcess, r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		var event struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			if k.opts.Logger != nil {
				k.opts.Logger.Debug("kubernetes: pi non-json output", "session", proc.sessionID, "line", string(line))
			}
			continue
		}
		if event.Type == rpcEventAgentEnd || event.Type == rpcEventDone {
			proc.setStreaming(false)
			proc.mu.Lock()
			if !proc.reaperStarted {
				proc.reaperStarted = true
				go k.idleKill(proc)
			}
			proc.mu.Unlock()
			if k.opts.Logger != nil {
				k.opts.Logger.Info("kubernetes: pi completed event", "session", proc.sessionID, "event", event.Type)
			}
		}
		if k.opts.Logger != nil {
			k.opts.Logger.Debug("kubernetes: pi output", "session", proc.sessionID, "line", string(line))
		}
	}
	if err := scanner.Err(); err != nil && k.opts.Logger != nil {
		k.opts.Logger.Warn("kubernetes: pi output scanner failed", "session", proc.sessionID, "error", err)
	}

	// The pi process has exited (stream closed).  Tear down the sandbox so we
	// don't leak pods on natural completion.  Use the proc's teardown context
	// (derived from the session context) so cancellation propagates.
	k.teardown(proc.teardownCtx, proc)
}

func (k *Kubernetes) idleKill(proc *K8sProcess) {
	time.Sleep(k.opts.IdleTimeout)
	proc.mu.Lock()
	if proc.streaming || proc.closed || time.Since(proc.lastUsed) < k.opts.IdleTimeout {
		proc.mu.Unlock()
		return
	}
	proc.mu.Unlock()

	// Session is idle — fully tear down (deprovision + remove from map) so
	// the next prompt re-provisions a fresh sandbox instead of hitting a
	// closed stdin.
	if k.opts.Logger != nil {
		k.opts.Logger.Info("kubernetes: idle timeout, tearing down session", "session", proc.sessionID)
	}
	k.teardown(proc.teardownCtx, proc)
}

func (p *K8sProcess) Send(payload map[string]any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.writePayloadLocked(payload); err != nil {
		return err
	}
	p.streaming = true
	p.lastUsed = time.Now()
	return nil
}

func (p *K8sProcess) SendWithModel(model string, payload map[string]any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if strings.TrimSpace(model) != "" && model != p.currentModel {
		setModelPayload, err := buildSetModelPayload(model)
		if err != nil {
			return err
		}
		if err := p.writePayloadLocked(setModelPayload); err != nil {
			return err
		}
		p.currentModel = model
		p.lastUsed = time.Now()
	}
	if err := p.writePayloadLocked(payload); err != nil {
		return err
	}
	p.streaming = true
	p.lastUsed = time.Now()
	return nil
}

func (p *K8sProcess) writePayloadLocked(payload map[string]any) error {
	if p.stdin == nil {
		return errors.New("kubernetes: process stdin is closed")
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := p.stdin.Write(append(data, '\n')); err != nil {
		return err
	}
	return nil
}

func (p *K8sProcess) IsStreaming() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.streaming
}

func (p *K8sProcess) setStreaming(v bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.streaming = v
	p.lastUsed = time.Now()
}

// ptr returns a pointer to v.  Useful for Kubernetes API fields that require *bool, *int64, etc.
func ptr[T any](v T) *T { return &v }

// cmpOrDefault returns v if non-empty, otherwise def.
func cmpOrDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func sanitisePodName(name string) string {
	name = strings.ToLower(name)
	replaced := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		return '-'
	}, name)
	collapsed := strings.Builder{}
	prevHyphen := false
	for _, r := range replaced {
		if r == '-' {
			if prevHyphen {
				continue
			}
			prevHyphen = true
		} else {
			prevHyphen = false
		}
		collapsed.WriteRune(r)
	}
	name = collapsed.String()
	name = strings.Trim(name, "-")
	if len(name) > 63 {
		name = name[:63]
		name = strings.TrimRight(name, "-")
	}
	if name == "" {
		name = "pi-agent"
	}
	return name
}
