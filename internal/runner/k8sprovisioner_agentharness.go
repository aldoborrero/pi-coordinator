package runner

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"time"

	openshellv1 "github.com/kagent-dev/kagent/go/api/openshell/gen/openshellv1"
	"github.com/kagent-dev/kagent/go/api/v1alpha2"
	pipico "github.com/xiaot/pi-coordinator/extensions/pi-pico"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

// provisionerConfig holds the shared configuration for sandbox provisioners.
type provisionerConfig struct {
	clientset           kubernetes.Interface
	restConfig          *rest.Config
	namespace           string
	image               string
	logger              *slog.Logger
	openShellGatewayURL string
	openShellToken      string
	openShellInsecure   bool
	modelConfigRef      string
	binary              string
	extensions          []string // pi extension package sources installed via the AgentHarness CR

	// Git provisioning credentials.
	gitToken     string
	gitUserName  string
	gitUserEmail string
	gitCloneDir  string
	gitShallow   bool
	// allowedDomains are extra sandbox egress hosts beyond the built-in model
	// provider domains (e.g. Azure/Ollama/OpenRouter/Groq endpoints).
	allowedDomains []string
}

// agentharnessProvisioner creates kagent AgentHarness CRDs and communicates
// with the sandbox via the OpenShell gRPC ExecSandboxInteractive RPC.
type agentharnessProvisioner struct {
	cfg      provisionerConfig
	osClient openshellv1.OpenShellClient
	osConn   *grpc.ClientConn
}

// providerAPIDomains maps model provider prefixes to their API egress
// domains. Used by the agentharness provisioner to configure network
// allowlists. Unknown providers produce an error at build time so the user
// knows the sandbox would have no network egress.
var providerAPIDomains = map[string]string{
	"anthropic": "api.anthropic.com",
	"openai":    "api.openai.com",
	"google":    "generativelanguage.googleapis.com",
}

// providerAPIDomainList returns a sorted, comma-separated list of known
// provider names for use in error messages.
func providerAPIDomainList() string {
	keys := make([]string, 0, len(providerAPIDomains))
	for k := range providerAPIDomains {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

var _ sandboxProvisioner = (*agentharnessProvisioner)(nil)

func newAgentHarnessProvisioner(cfg provisionerConfig) *agentharnessProvisioner {
	return &agentharnessProvisioner{cfg: cfg}
}

func (a *agentharnessProvisioner) Provision(ctx context.Context, req StartRequest, piCmd []string) (handle *sessionHandle, err error) {
	if a.cfg.openShellGatewayURL == "" {
		return nil, fmt.Errorf("kubernetes: openshell_gateway_url is required in agentharness mode")
	}

	// For cloud sessions, validate repo access on the host up front so a bad token,
	// missing repo, or missing branch fails fast before any sandbox is created.
	if req.RepoURL != "" && a.cfg.gitToken != "" {
		if err := preflightRemote(ctx, req.RepoURL, req.BaseBranch, a.cfg.gitToken); err != nil {
			return nil, fmt.Errorf("kubernetes: %w", err)
		}
	}

	ahName := a.agentHarnessName(req.SessionID)
	sbID := a.sandboxID(ahName) // OpenShell gateway name (namespace + CR name)
	needsBootstrap := a.cfg.modelConfigRef != ""

	// Try to find an existing AgentHarness for this session.
	existing, err := a.getAgentHarness(ctx, ahName)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("kubernetes: get AgentHarness: %w", err)
	}

	created := false
	if existing == nil {
		// Not found — create a new one.
		ah, buildErr := a.buildAgentHarnessSpec(req, ahName)
		if buildErr != nil {
			return nil, buildErr
		}
		if a.cfg.logger != nil {
			a.cfg.logger.Info("kubernetes: creating AgentHarness", "session", req.SessionID, "name", ahName)
		}

		ahJSON, marshalErr := json.Marshal(ah)
		if marshalErr != nil {
			return nil, fmt.Errorf("kubernetes: marshal AgentHarness: %w", marshalErr)
		}

		result := a.cfg.clientset.CoreV1().RESTClient().Post().
			AbsPath(kagentAPIPath).
			Namespace(a.cfg.namespace).
			Resource(kagentResource).
			Body(ahJSON).
			Do(ctx)
		if err := result.Error(); err != nil {
			return nil, fmt.Errorf("kubernetes: create AgentHarness: %w", err)
		}

		if err := result.Into(ah); err != nil {
			return nil, fmt.Errorf("kubernetes: decode created AgentHarness: %w", err)
		}
		created = true
	} else {
		ahName = existing.Name
		if a.cfg.logger != nil {
			a.cfg.logger.Info("kubernetes: found existing AgentHarness", "session", req.SessionID, "name", ahName)
		}
	}

	// If we created the harness, clean it up if any subsequent step fails.
	if created {
		defer func() {
			if err != nil && handle == nil {
				if depErr := a.Deprovision(context.Background(), ahName); depErr != nil && a.cfg.logger != nil {
					a.cfg.logger.Warn("kubernetes: cleanup deprovision after failed provision", "handle", ahName, "error", depErr)
				}
			}
		}()
	}

	// 2. Wait for the sandbox to be provisioned and the gateway bootstrapped.
	if err := a.waitForAgentHarnessReady(ctx, ahName, needsBootstrap); err != nil {
		return nil, fmt.Errorf("kubernetes: wait AgentHarness ready: %w", err)
	}

	// 3. Read the connection endpoint from status. Pi-specific bootstrap
	//    (including ~/.pi/agent/models.json from modelConfigRef) is handled by
	//    kagent's native backend=pi AgentHarness controller.
	var current v1alpha2.AgentHarness
	getResult := a.cfg.clientset.CoreV1().RESTClient().Get().
		AbsPath(kagentAPIPath).
		Namespace(a.cfg.namespace).
		Resource(kagentResource).
		Name(ahName).
		Do(ctx)
	if err := getResult.Error(); err != nil {
		return nil, fmt.Errorf("kubernetes: get AgentHarness: %w", err)
	}
	if err := getResult.Into(&current); err != nil {
		return nil, fmt.Errorf("kubernetes: decode AgentHarness: %w", err)
	}
	if current.Status.Connection == nil || current.Status.Connection.Endpoint == "" {
		return nil, fmt.Errorf("kubernetes: AgentHarness %s has no connection endpoint", ahName)
	}

	// 4. Clone and configure the session workspace inside the sandbox (no-op for
	//    non-cloud sessions and resumes where the workspace already exists).
	if err := a.provisionWorkspace(ctx, sbID, req); err != nil {
		return nil, fmt.Errorf("kubernetes: provision workspace: %w", err)
	}

	// 5. Set up stdin/stdout pipes for the gRPC stream.
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()

	// 6. Dial OpenShell and exec pi via interactive streaming RPC.
	osClient, err := a.dialOpenShell(ctx)
	if err != nil {
		stdinR.Close()
		stdoutW.Close()
		return nil, fmt.Errorf("kubernetes: dial openshell: %w", err)
	}

	cmdStr := strings.Join(piCmd, " ")

	streamCtx, streamCancel := context.WithCancel(ctx)
	stream, err := osClient.ExecSandboxInteractive(streamCtx)
	if err != nil {
		stdinR.Close()
		stdoutW.Close()
		streamCancel()
		return nil, fmt.Errorf("kubernetes: ExecSandboxInteractive: %w", err)
	}

	startReq := &openshellv1.ExecSandboxRequest{
		SandboxId: sbID,
		Command:   []string{containerShell, "-c", cmdStr},
		Workdir:   req.Workspace,
	}
	if req.RepoURL != "" {
		startReq.Workdir = a.cfg.gitCloneDir
	} else if req.Workspace == "" {
		startReq.Workdir = fallbackWorkdir
	}
	if err := stream.Send(&openshellv1.ExecSandboxInput{
		Payload: &openshellv1.ExecSandboxInput_Start{Start: startReq},
	}); err != nil {
		stdinR.Close()
		stdoutW.Close()
		streamCancel()
		return nil, fmt.Errorf("kubernetes: send start message: %w", err)
	}

	go func() {
		defer stdinR.Close()
		buf := make([]byte, 32*1024)
		for {
			n, err := stdinR.Read(buf)
			if err != nil {
				return
			}
			if err := stream.Send(&openshellv1.ExecSandboxInput{
				Payload: &openshellv1.ExecSandboxInput_Stdin{Stdin: buf[:n]},
			}); err != nil {
				return
			}
		}
	}()

	go func() {
		defer stdoutW.Close()
		for {
			event, err := stream.Recv()
			if err != nil {
				return
			}
			switch p := event.GetPayload().(type) {
			case *openshellv1.ExecSandboxEvent_Stdout:
				if p.Stdout != nil {
					_, _ = stdoutW.Write(p.Stdout.GetData())
				}
			case *openshellv1.ExecSandboxEvent_Stderr:
				if p.Stderr != nil {
					_, _ = stdoutW.Write(p.Stderr.GetData())
				}
			case *openshellv1.ExecSandboxEvent_Exit:
				if p.Exit != nil {
					return
				}
			}
		}
	}()

	return &sessionHandle{
		ID:     ahName,
		Stdin:  stdinW,
		Stdout: stdoutR,
		cancel: streamCancel,
	}, nil
}

// provisionWorkspace clones the session's repo into the sandbox and installs the
// transparent-git assets (credential helper + pre-push hook + git config). It is a
// no-op for non-cloud sessions and skips cloning on resume (existing .git).
func (a *agentharnessProvisioner) provisionWorkspace(ctx context.Context, sbID string, req StartRequest) error {
	if a.cfg.gitToken == "" || req.RepoURL == "" {
		return nil // not a cloud session
	}
	cloneDir := a.cfg.gitCloneDir
	// resume probe: skip clone if the workspace already has a .git
	probe, _ := a.execOnce(ctx, sbID, "", []string{"sh", "-c", `[ -d "` + cloneDir + `/.git" ] && echo present || true`}, nil)
	if !needsClone(probe.stdout) {
		// Already provisioned: refresh the token file in case it rotated since the
		// original clone, so the agent's pushes keep authenticating. Skip re-clone.
		refresh := tokenRefreshStep(a.cfg.gitToken)
		if _, err := a.execOnce(ctx, sbID, "", refresh.Argv, refresh.Stdin); err != nil {
			return fmt.Errorf("refresh pi token on resume: %w", err)
		}
		if a.cfg.logger != nil {
			a.cfg.logger.Info("kubernetes: workspace already provisioned, refreshed token and skipping clone", "session", req.SessionID)
		}
		return nil
	}
	steps := BuildProvisionSteps(ProvisionInput{
		RepoURL:          req.RepoURL,
		BaseBranch:       req.BaseBranch,
		SessionBranch:    req.SessionBranch,
		CloneDir:         cloneDir,
		UserName:         a.cfg.gitUserName,
		UserEmail:        a.cfg.gitUserEmail,
		Token:            a.cfg.gitToken,
		CredentialHelper: pipico.CredentialHelperScript(),
		PrePushHook:      pipico.PrePushHookScript(),
		Shallow:          a.cfg.gitShallow,
	})
	for _, step := range steps {
		if _, err := a.execOnce(ctx, sbID, "", step.Argv, step.Stdin); err != nil {
			return fmt.Errorf("provision %s: %w", step.Name, err)
		}
	}
	if a.cfg.logger != nil {
		a.cfg.logger.Info("kubernetes: workspace provisioned", "session", req.SessionID, "branch", req.SessionBranch)
	}
	return nil
}

func (a *agentharnessProvisioner) Deprovision(ctx context.Context, handleID string) error {
	result := a.cfg.clientset.CoreV1().RESTClient().Delete().
		AbsPath(kagentAPIPath).
		Namespace(a.cfg.namespace).
		Resource(kagentResource).
		Name(handleID).
		Do(ctx)
	if err := result.Error(); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// Close releases the cached gRPC connection to the OpenShell gateway.
func (a *agentharnessProvisioner) Close() error {
	if a.osConn != nil {
		return a.osConn.Close()
	}
	return nil
}

// QueryModels discovers available models by creating a short-lived pod,
// execing pi in RPC mode, and parsing the response.  This uses a plain pod
// (not an AgentHarness) because model discovery doesn't need credentials,
// network egress, or the full sandbox lifecycle — it just needs to run pi.
func (a *agentharnessProvisioner) QueryModels(ctx context.Context, image string) ([]ModelInfo, error) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: modelQueryPodPrefix,
			Labels:       map[string]string{labelKeyApp: modelQueryPodPrefix, labelKeyManagedBy: labelManagedBy},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:    labelApp,
				Image:   image,
				Command: []string{daemonCommand, daemonArg},
				Env: []corev1.EnvVar{
					{Name: "HOME", Value: containerHome},
					{Name: "NPM_CONFIG_CACHE", Value: containerNPMCache},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsNonRoot:             ptr(true),
					AllowPrivilegeEscalation: ptr(false),
				},
			}},
			RestartPolicy: corev1.RestartPolicyNever,
		},
	}

	created, err := a.cfg.clientset.CoreV1().Pods(a.cfg.namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("kubernetes: create model query pod: %w", err)
	}
	defer func() {
		_ = a.cfg.clientset.CoreV1().Pods(a.cfg.namespace).Delete(context.Background(), created.Name, metav1.DeleteOptions{})
	}()

	if err := waitForPodRunning(ctx, a.cfg.clientset, a.cfg.namespace, created.Name); err != nil {
		return nil, fmt.Errorf("kubernetes: wait model query pod: %w", err)
	}

	binary := a.cfg.binary
	if binary == "" {
		binary = "pi"
	}

	execReq := a.cfg.clientset.CoreV1().RESTClient().Post().
		Resource("pods").Name(created.Name).Namespace(a.cfg.namespace).
		SubResource("exec").
		Param("container", labelApp).
		Param("stdin", "true").Param("stdout", "true").Param("stderr", "true").Param("tty", "false").
		Param("command", binary).
		Param("command", "--mode").Param("command", "rpc").Param("command", "--no-session")

	executor, err := remotecommand.NewSPDYExecutor(a.cfg.restConfig, "POST", execReq.URL())
	if err != nil {
		return nil, fmt.Errorf("kubernetes: model query SPDY executor: %w", err)
	}

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()

	go func() {
		payload, _ := json.Marshal(map[string]any{"id": rpcModelsQueryID, "type": rpcGetAvailableModels})
		_, _ = stdinW.Write(append(payload, '\n'))
		_ = stdinW.Close()
	}()

	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin: stdinR, Stdout: stdoutW, Stderr: stdoutW, Tty: false,
	})
	_ = stdoutW.Close()
	if err != nil {
		return nil, fmt.Errorf("kubernetes: model query stream: %w", err)
	}

	return parseModelsResponse(stdoutR)
}

// waitForPodRunning polls a pod until it reaches Running or a terminal phase.
func waitForPodRunning(ctx context.Context, clientset kubernetes.Interface, namespace, podName string) error {
	return wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 60*time.Second, true, func(ctx context.Context) (bool, error) {
		pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		switch pod.Status.Phase {
		case corev1.PodRunning:
			return true, nil
		case corev1.PodFailed, corev1.PodSucceeded:
			return false, fmt.Errorf("pod entered terminal phase %s", pod.Status.Phase)
		}
		return false, nil
	})
}

func (a *agentharnessProvisioner) buildAgentHarnessSpec(req StartRequest, name string) (*v1alpha2.AgentHarness, error) {
	var env []corev1.EnvVar

	if req.TraceTelegramToken != "" && len(req.TraceTelegramChatIDs) > 0 {
		env = append(env, corev1.EnvVar{Name: "PI_TRACE_TELEGRAM_BOT_TOKEN", Value: req.TraceTelegramToken})
		env = append(env, corev1.EnvVar{Name: "PI_TRACE_TELEGRAM_CHAT_IDS", Value: int64ListString(req.TraceTelegramChatIDs)})
	}

	keys := make([]string, 0, len(req.Env))
	for key := range req.Env {
		keys = append(keys, key)
	}
	sort.Strings(keys) // deterministic env ordering across creates
	for _, key := range keys {
		env = append(env, corev1.EnvVar{Name: key, Value: req.Env[key]})
	}

	env = append(env, corev1.EnvVar{Name: "HOME", Value: containerHome})
	env = append(env, corev1.EnvVar{Name: "NPM_CONFIG_CACHE", Value: containerNPMCache})

	// For cloud sessions, expose the base/session branch to the pre-push hook so it
	// can restrict pushes to the session branch (non-secret, safe in the CR spec).
	if req.RepoURL != "" {
		if req.BaseBranch != "" {
			env = append(env, corev1.EnvVar{Name: "PICO_BASE_BRANCH", Value: req.BaseBranch})
		}
		if req.SessionBranch != "" {
			env = append(env, corev1.EnvVar{Name: "PICO_SESSION_BRANCH", Value: req.SessionBranch})
		}
	}

	var allowedDomains []string
	if req.Model != "" {
		provider, _, _ := strings.Cut(req.Model, "/")
		provider = strings.TrimSpace(provider)
		if domain, ok := providerAPIDomains[provider]; ok {
			allowedDomains = append(allowedDomains, domain)
		} else if len(a.cfg.allowedDomains) == 0 {
			// No built-in domain and no operator-configured egress: fail clearly.
			return nil, fmt.Errorf("kubernetes: unknown model provider %q — no API egress domain configured; either use a built-in provider (%v) or set runner.kubernetes.allowed_domains", provider, providerAPIDomainList())
		}
	}
	// Merge operator-configured extra egress hosts (Azure/Ollama/OpenRouter/Groq,
	// or any host not derivable from the model prefix). Deduplicated.
	allowedDomains = dedupeStrings(append(allowedDomains, a.cfg.allowedDomains...))

	return &v1alpha2.AgentHarness{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				labelKeyApp:       labelApp,
				labelKeySessionID: sanitisePodName(req.SessionID),
				labelKeyManagedBy: labelManagedBy,
			},
		},
		Spec: v1alpha2.AgentHarnessSpec{
			Backend:        v1alpha2.AgentHarnessBackendType("pi"),
			Image:          a.cfg.image,
			Env:            env,
			Network:        &v1alpha2.AgentHarnessNetwork{AllowedDomains: allowedDomains},
			ModelConfigRef: a.cfg.modelConfigRef,
			Extensions:     a.cfg.extensions,
		},
	}, nil
}

// agentHarnessName returns a deterministic K8s resource name for a session.
func (a *agentharnessProvisioner) agentHarnessName(sessionID string) string {
	return "pi-" + sanitisePodName(sessionID)
}

// sandboxID returns the OpenShell sandbox identifier for a given CR name.
// The kagent controller creates sandboxes with the format "{namespace}-{name}".
func (a *agentharnessProvisioner) sandboxID(crName string) string {
	return a.cfg.namespace + "-" + crName
}

// getAgentHarness tries to fetch an existing AgentHarness by name.
// Returns (nil, nil) if not found.
func (a *agentharnessProvisioner) getAgentHarness(ctx context.Context, name string) (*v1alpha2.AgentHarness, error) {
	var ah v1alpha2.AgentHarness
	getResult := a.cfg.clientset.CoreV1().RESTClient().Get().
		AbsPath(kagentAPIPath).
		Namespace(a.cfg.namespace).
		Resource(kagentResource).
		Name(name).
		Do(ctx)
	if err := getResult.Error(); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if err := getResult.Into(&ah); err != nil {
		return nil, err
	}
	return &ah, nil
}

func (a *agentharnessProvisioner) waitForAgentHarnessReady(ctx context.Context, name string, needsBootstrap bool) error {
	return wait.PollUntilContextTimeout(ctx, agentHarnessPollInterval, agentHarnessReadyTimeout, true, func(ctx context.Context) (bool, error) {
		var ah v1alpha2.AgentHarness
		getResult := a.cfg.clientset.CoreV1().RESTClient().Get().
			AbsPath(kagentAPIPath).
			Namespace(a.cfg.namespace).
			Resource(kagentResource).
			Name(name).
			Do(ctx)
		if err := getResult.Error(); err != nil {
			return false, err
		}
		if err := getResult.Into(&ah); err != nil {
			return false, err
		}

		ready := false
		bootstrapReady := !needsBootstrap // if no bootstrap needed, consider it done

		for _, cond := range ah.Status.Conditions {
			if cond.Type == v1alpha2.AgentHarnessConditionTypeReady && cond.Status == metav1.ConditionTrue {
				ready = true
			}
			if needsBootstrap &&
				cond.Type == v1alpha2.AgentHarnessConditionTypeBootstrapReady &&
				cond.Status == metav1.ConditionTrue {
				bootstrapReady = true
			}
		}

		return ready && bootstrapReady, nil
	})
}

func (a *agentharnessProvisioner) dialOpenShell(ctx context.Context) (openshellv1.OpenShellClient, error) {
	if a.osClient != nil {
		return a.osClient, nil
	}

	var creds credentials.TransportCredentials
	if a.cfg.openShellInsecure {
		creds = insecure.NewCredentials()
	} else {
		creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}

	opts := []grpc.DialOption{grpc.WithTransportCredentials(creds)}
	if a.cfg.openShellToken != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(provisionerBearerToken{
			token:    a.cfg.openShellToken,
			insecure: a.cfg.openShellInsecure,
		}))
	}

	conn, err := grpc.NewClient(a.cfg.openShellGatewayURL, opts...)
	if err != nil {
		return nil, fmt.Errorf("openshell dial: %w", err)
	}
	a.osConn = conn
	a.osClient = openshellv1.NewOpenShellClient(conn)
	return a.osClient, nil
}

type provisionerBearerToken struct {
	token    string
	insecure bool // when true, token may be sent over plaintext
}

func (b provisionerBearerToken) GetRequestMetadata(_ context.Context, _ ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + b.token}, nil
}

func (b provisionerBearerToken) RequireTransportSecurity() bool { return !b.insecure }
