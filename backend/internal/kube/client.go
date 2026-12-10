// Package kube handles kubeconfig loading, context enumeration and building
// per-context Kubernetes clientsets. It relies on client-go's clientcmd so that
// exec-based credential plugins (aws eks get-token, gke-gcloud-auth-plugin,
// OIDC, etc.) are resolved natively — the reason we picked Go for the backend.
package kube

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	apiextensionsclientset "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// inClusterContext is the synthetic context name used when the app falls back
// to its own pod's service account credentials (see NewManager).
const inClusterContext = "in-cluster"

// Manager owns the loaded kubeconfig and caches per-context clients so we don't
// rebuild REST configs (and re-run exec auth plugins) on every request. Besides
// the typed clientset it holds a dynamic client and a discovery-backed RESTMapper,
// which let the API layer work with any resource — core, CRDs, any served version.
type Manager struct {
	mu            sync.RWMutex
	rawConfig     clientcmdapi.Config
	configPath    string
	inCluster     bool
	clients       map[string]*kubernetes.Clientset
	restConfigs   map[string]*rest.Config
	dynamics      map[string]dynamic.Interface
	mappers       map[string]meta.RESTMapper
	watchers      map[string]*PodWatcher
	apiextClients map[string]apiextensionsclientset.Interface
}

// ContextInfo is a UI-friendly view of a single kubeconfig context.
type ContextInfo struct {
	Name      string `json:"name"`
	Cluster   string `json:"cluster"`
	User      string `json:"user"`
	Namespace string `json:"namespace"`
	Server    string `json:"server"`
	Current   bool   `json:"current"`
	// Alias is a short name usable wherever a context name is (MCP tools):
	// derived from the cloud cluster name (see deriveAliases), or set by hand
	// in the kubeconfig manager — that override is applied by the API layer.
	Alias string `json:"alias,omitempty"`
	ContextMeta
}

// NewManager loads the kubeconfig using the standard loading rules (respects
// the KUBECONFIG env var, falling back to ~/.kube/config). If no kubeconfig
// was explicitly requested and none is found — the common case for a pod
// running inside a cluster, where there's no kubeconfig file at all — it
// falls back to the pod's own in-cluster service account credentials and
// talks to the cluster it's running in, exposed as a single synthetic
// "in-cluster" context.
func NewManager() (*Manager, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	raw, err := rules.Load()
	explicit := rules.ExplicitPath != ""
	switch {
	case err != nil && explicit:
		return nil, fmt.Errorf("loading kubeconfig from %s: %w", rules.ExplicitPath, err)
	case err == nil && len(raw.Contexts) > 0:
		return &Manager{
			rawConfig:     *raw,
			configPath:    rules.GetDefaultFilename(),
			clients:       make(map[string]*kubernetes.Clientset),
			restConfigs:   make(map[string]*rest.Config),
			dynamics:      make(map[string]dynamic.Interface),
			mappers:       make(map[string]meta.RESTMapper),
			apiextClients: make(map[string]apiextensionsclientset.Interface),
		}, nil
	}

	inClusterCfg, icErr := rest.InClusterConfig()
	if icErr != nil {
		return nil, fmt.Errorf("no kubeconfig found (set KUBECONFIG to use one) and not running inside a cluster: %w", icErr)
	}
	return newInClusterManager(inClusterCfg)
}

// newInClusterManager wraps the pod's own service-account rest.Config as a
// single-context Manager, so the rest of the app (which is built around
// kubeconfig-style named contexts) needs no special-casing.
func newInClusterManager(cfg *rest.Config) (*Manager, error) {
	cfg.QPS = 50
	cfg.Burst = 100
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building in-cluster clientset: %w", err)
	}

	ns := "default"
	if b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			ns = s
		}
	}

	return &Manager{
		inCluster: true,
		rawConfig: clientcmdapi.Config{
			CurrentContext: inClusterContext,
			Contexts: map[string]*clientcmdapi.Context{
				inClusterContext: {Cluster: inClusterContext, AuthInfo: inClusterContext, Namespace: ns},
			},
			Clusters: map[string]*clientcmdapi.Cluster{
				inClusterContext: {Server: cfg.Host},
			},
		},
		configPath:    "in-cluster (service account)",
		clients:       map[string]*kubernetes.Clientset{inClusterContext: clientset},
		restConfigs:   map[string]*rest.Config{inClusterContext: cfg},
		dynamics:      make(map[string]dynamic.Interface),
		mappers:       make(map[string]meta.RESTMapper),
		apiextClients: make(map[string]apiextensionsclientset.Interface),
	}, nil
}

// Contexts returns all contexts declared in the kubeconfig, sorted by name.
func (m *Manager) Contexts() []ContextInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]ContextInfo, 0, len(m.rawConfig.Contexts))
	for name, ctx := range m.rawConfig.Contexts {
		info := ContextInfo{
			Name:      name,
			Cluster:   ctx.Cluster,
			User:      ctx.AuthInfo,
			Namespace: ctx.Namespace,
			Current:   name == m.rawConfig.CurrentContext,
		}
		cluster := m.rawConfig.Clusters[ctx.Cluster]
		if cluster != nil {
			info.Server = cluster.Server
		}
		if !m.inCluster {
			info.ContextMeta = contextMeta(name, ctx, cluster, m.rawConfig.AuthInfos[ctx.AuthInfo])
		}
		if info.Namespace == "" {
			info.Namespace = "default"
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	deriveAliases(out)
	return out
}

// ClientFor returns a cached clientset for the given context name, building it
// (and running any exec auth plugin) on first use. Returns the kubernetes.Interface
// (rather than the concrete *Clientset) so the API layer can depend on an
// interface and be tested against client-go's fake clientset.
func (m *Manager) ClientFor(contextName string) (kubernetes.Interface, error) {
	m.mu.RLock()
	if c, ok := m.clients[contextName]; ok {
		m.mu.RUnlock()
		return c, nil
	}
	m.mu.RUnlock()

	if _, ok := m.rawConfig.Contexts[contextName]; !ok {
		return nil, fmt.Errorf("context %q not found in kubeconfig", contextName)
	}

	override := &clientcmd.ConfigOverrides{CurrentContext: contextName}
	clientConfig := clientcmd.NewNonInteractiveClientConfig(
		m.rawConfig, contextName, override, clientcmd.NewDefaultClientConfigLoadingRules())

	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("building rest config for %q: %w", contextName, err)
	}
	// Sensible defaults for an interactive UI backend.
	restConfig.QPS = 50
	restConfig.Burst = 100

	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("building clientset for %q: %w", contextName, err)
	}

	m.mu.Lock()
	m.clients[contextName] = clientset
	m.restConfigs[contextName] = restConfig
	m.mu.Unlock()
	return clientset, nil
}

// RESTConfigFor returns the *rest.Config for a context, building it (via
// ClientFor) if needed. Used by the exec bridge, which needs the raw config
// to construct a SPDY executor.
func (m *Manager) RESTConfigFor(contextName string) (*rest.Config, error) {
	m.mu.RLock()
	if c, ok := m.restConfigs[contextName]; ok {
		m.mu.RUnlock()
		return c, nil
	}
	m.mu.RUnlock()

	if _, err := m.ClientFor(contextName); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.restConfigs[contextName], nil
}

// DynamicFor returns a cached dynamic client for the context — the single client
// used to list/get/update any resource (typed kinds and CRDs alike).
func (m *Manager) DynamicFor(contextName string) (dynamic.Interface, error) {
	m.mu.RLock()
	if d, ok := m.dynamics[contextName]; ok {
		m.mu.RUnlock()
		return d, nil
	}
	m.mu.RUnlock()

	cfg, err := m.RESTConfigFor(contextName)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building dynamic client for %q: %w", contextName, err)
	}
	m.mu.Lock()
	m.dynamics[contextName] = dyn
	m.mu.Unlock()
	return dyn, nil
}

// RESTMapperFor returns a cached discovery-backed RESTMapper for the context. It
// resolves a Kind/resource to the GroupVersionResource the cluster actually
// serves, so the API layer stays correct across Kubernetes versions.
func (m *Manager) RESTMapperFor(contextName string) (meta.RESTMapper, error) {
	m.mu.RLock()
	if mp, ok := m.mappers[contextName]; ok {
		m.mu.RUnlock()
		return mp, nil
	}
	m.mu.RUnlock()

	client, err := m.ClientFor(contextName)
	if err != nil {
		return nil, err
	}
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(client.Discovery()))
	m.mu.Lock()
	m.mappers[contextName] = mapper
	m.mu.Unlock()
	return mapper, nil
}

// ConfigPath exposes the resolved kubeconfig path (handy for the UI header).
func (m *Manager) ConfigPath() string { return m.configPath }

// InCluster reports whether this Manager is running off the pod's own
// service-account credentials rather than a real kubeconfig file — there's
// nothing for internal/kubeconfig.Editor to edit in that mode.
func (m *Manager) InCluster() bool { return m.inCluster }

// Reload re-reads the kubeconfig from disk and clears every cached
// client/mapper/watcher so the next lookup rebuilds from the fresh config —
// called after internal/kubeconfig.Editor writes a change, so contexts
// added/renamed/removed through the kubeconfig manager are visible
// immediately without an app restart. A no-op in in-cluster mode (nothing
// on disk to re-read). Already-open clients/watchers held directly by
// in-flight requests are unaffected; only subsequent lookups see the
// reload.
func (m *Manager) Reload() error {
	if m.inCluster {
		return nil
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	raw, err := rules.Load()
	if err != nil {
		return fmt.Errorf("reloading kubeconfig: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rawConfig = *raw
	m.clients = make(map[string]*kubernetes.Clientset)
	m.restConfigs = make(map[string]*rest.Config)
	m.dynamics = make(map[string]dynamic.Interface)
	m.mappers = make(map[string]meta.RESTMapper)
	m.watchers = make(map[string]*PodWatcher)
	m.apiextClients = make(map[string]apiextensionsclientset.Interface)
	return nil
}

// ExecInfoFor returns the exec-credential plugin command and a best-effort
// profile name configured for contextName, if its AuthInfo uses one (aws eks
// get-token, aws-iam-authenticator, etc.). Used to turn a bare "exec plugin
// failed" error into an actionable one (see internal/api/mcp.go) — the
// profile isn't reliably present in the plugin's own error text, but the
// kubeconfig already has it.
func (m *Manager) ExecInfoFor(contextName string) (command, profile string, ok bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	c, exists := m.rawConfig.Contexts[contextName]
	if !exists {
		return "", "", false
	}
	ai, exists := m.rawConfig.AuthInfos[c.AuthInfo]
	if !exists || ai.Exec == nil {
		return "", "", false
	}
	command = filepath.Base(ai.Exec.Command)
	for _, e := range ai.Exec.Env {
		if e.Name == "AWS_PROFILE" || e.Name == "AWS_DEFAULT_PROFILE" {
			return command, e.Value, true
		}
	}
	for i, a := range ai.Exec.Args {
		if a == "--profile" && i+1 < len(ai.Exec.Args) {
			return command, ai.Exec.Args[i+1], true
		}
	}
	return command, "", true
}
