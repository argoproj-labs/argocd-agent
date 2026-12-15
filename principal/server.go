// Copyright 2024 The argocd-agent Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package principal

import (
	context "context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	goruntime "runtime"
	"sync"
	"time"

	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"

	"github.com/argoproj-labs/argocd-agent/internal/argocd/cluster"
	"github.com/argoproj-labs/argocd-agent/internal/auth"
	"github.com/argoproj-labs/argocd-agent/internal/backend"
	kubeapp "github.com/argoproj-labs/argocd-agent/internal/backend/kubernetes/application"
	kubeappset "github.com/argoproj-labs/argocd-agent/internal/backend/kubernetes/applicationset"
	kubeappproject "github.com/argoproj-labs/argocd-agent/internal/backend/kubernetes/appproject"
	kubegpgkey "github.com/argoproj-labs/argocd-agent/internal/backend/kubernetes/gpgkey"
	kubenamespace "github.com/argoproj-labs/argocd-agent/internal/backend/kubernetes/namespace"
	kuberepository "github.com/argoproj-labs/argocd-agent/internal/backend/kubernetes/repository"
	"github.com/argoproj-labs/argocd-agent/internal/blocklist"
	"github.com/argoproj-labs/argocd-agent/internal/cache"
	"github.com/argoproj-labs/argocd-agent/internal/config"
	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/filter"
	"github.com/argoproj-labs/argocd-agent/internal/informer"
	"github.com/argoproj-labs/argocd-agent/internal/issuer"
	"github.com/argoproj-labs/argocd-agent/internal/kube"
	"github.com/argoproj-labs/argocd-agent/internal/logging"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/manager/application"
	"github.com/argoproj-labs/argocd-agent/internal/manager/applicationset"
	"github.com/argoproj-labs/argocd-agent/internal/manager/appproject"
	"github.com/argoproj-labs/argocd-agent/internal/manager/gpgkey"
	"github.com/argoproj-labs/argocd-agent/internal/manager/repository"
	"github.com/argoproj-labs/argocd-agent/internal/metrics"
	"github.com/argoproj-labs/argocd-agent/internal/namedlock"
	"github.com/argoproj-labs/argocd-agent/internal/queue"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/internal/resync"
	"github.com/argoproj-labs/argocd-agent/internal/tlsutil"
	"github.com/argoproj-labs/argocd-agent/internal/tracing"
	"github.com/argoproj-labs/argocd-agent/internal/version"
	principalIdentity "github.com/argoproj-labs/argocd-agent/pkg/principal"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj-labs/argocd-agent/principal/apis/eventstream"
	logstream "github.com/argoproj-labs/argocd-agent/principal/apis/logstreamapi"
	"github.com/argoproj-labs/argocd-agent/principal/apis/terminalstream"
	"github.com/argoproj-labs/argocd-agent/principal/redisproxy"
	"github.com/argoproj-labs/argocd-agent/principal/registration"
	"github.com/argoproj-labs/argocd-agent/principal/resourceproxy"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/glob"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
)

type Server struct {
	options     *ServerOptions
	tlsConfig   *tls.Config
	tlsConfigMu sync.RWMutex
	// tlsSource watches a TLS source (a file or Kubernetes secret) for updates and holds the most recent data from those sources
	tlsSource tlsutil.TLSSource
	// listener contains GRPC server listener
	listener *Listener
	// server is not currently used
	server      *http.Server
	grpcServer  *grpc.Server
	authMethods *auth.Methods
	blocklist   *blocklist.Blocklist
	// queues contains events that are EITHER queued to be sent to the agent ('outbox'), OR that have been received by the agent and are waiting to be processed ('inbox').
	// Server uses clientID/namespace as a key, to refer to each specific agent's queue
	queues *queue.SendRecvQueues
	// namespace is the namespace the server will use for configuration. Set only when running out of cluster.
	namespace      string
	issuer         issuer.Issuer
	noauth         map[string]bool // noauth contains endpoints accessible without authentication
	ctx            context.Context
	ctxCancel      context.CancelFunc
	appManager     *application.ApplicationManager
	projectManager *appproject.AppProjectManager
	appSetManager  *applicationset.ApplicationSetManager

	namespaceManager *kubenamespace.KubernetesBackend

	// key: repo name, value: set of agents using the repo
	repoToAgents *MapToSet

	// key: project name, value: set of repositories using the project
	projectToRepos *MapToSet

	repoManager   *repository.RepositoryManager
	gpgKeyManager *gpgkey.GPGKeyManager
	// At present, 'watchLock' is only acquired on calls to 'updateAppCallback'. This behaviour was added as a short-term attempt to preserve update event ordering. However, this is known to be problematic due to the potential for race conditions, both within itself, and between other event processors like deleteAppCallback.
	watchLock sync.RWMutex
	// clientMap is not currently used
	clientMap map[string]string
	// namespaceMap keeps track of which local namespaces are managed by agents using which mode
	// The key of namespaceMap is the client id which the agent used to authenticate with principal, via AuthSubject.ClientID (which, it is also assumed here, corresponds to a control plane namespace of the same name)
	// NOTE: clientLock should be owned before accessing namespaceMap
	namespaceMap map[string]types.AgentMode
	// agentNamespaces maps agent name to the Kubernetes namespace where the agent is
	// running on the workload cluster.
	agentNamespaces map[string]string
	// clientLock should be owned before accessing namespaceMap or agentNamespaces
	clientLock sync.RWMutex
	// events is used to construct events to pass on the wire to connected agents.
	events     *event.EventSource
	version    *version.Version
	kubeClient *kube.KubernetesClient

	autoNamespaceAllow   bool
	autoNamespacePattern *regexp.Regexp
	autoNamespaceLabels  map[string]string

	// The Principal will rely on gRPC over WebSocket for bi-directional streaming. This option could be enabled
	// when there is an intermediate component that is HTTP/2 incompatible and downgrades the incoming request to HTTP/1.1
	enableWebSocket bool

	// resourceProxyEnabled indicates whether the resource proxy should be enabled
	resourceProxyEnabled bool
	// resourceProxy intercepts requests to the agent Kubernetes APIs
	resourceProxy *resourceproxy.ResourceProxy

	// redisProxy intercepts requests from argo cd to principal redis, and redirects (some of) them to agent redis
	redisProxy *redisproxy.RedisProxy

	// resourceProxyListenAddr is the listener address for the resource proxy
	resourceProxyListenAddr string
	// resourceProxyTLSConfig is the TLS configuration for the resource proxy
	resourceProxyTLSConfig *tls.Config

	// clusterManager manages Argo CD cluster secrets and their mappings to agents
	clusterMgr *cluster.Manager

	// metrics holds principal side metrics
	metrics *metrics.PrincipalMetrics

	// grpcServerMetrics holds gRPC server-side Prometheus metrics
	grpcServerMetrics *grpcprom.ServerMetrics

	// Minimum time duration for agent to wait before sending next keepalive ping to principal
	// if agent sends ping more often than specified interval then connection will be dropped
	keepAliveMinimumInterval time.Duration
	// resources is a map of all resource keys for each agent
	resources *resources.AgentResources
	// resyncStatus indicates whether an agent has been resyned after the principal restarts
	resyncStatus *resyncStatus
	// notifyOnConnect will notify to run the handlers when an agent connects to the principal
	notifyOnConnect chan types.Agent
	// handlers to run when an agent connects to the principal
	handlersOnConnect []handlersOnConnect

	eventWriters   *event.EventWritersMap
	eventStreamSrv *eventstream.Server

	// sourceCache is a cache of resources from the source. We use it to revert any changes made to the local resources.
	sourceCache *cache.SourceCache

	// deletions tracks valid deletions from the source.
	// This is used to differentiate between valid and invalid deletions
	deletions *manager.DeletionTracker

	// resourceLocks serializes the queue processor marking a deletion as
	// expected against the informer callback deciding whether to recreate the
	// resource. Interleaved, those two orphan the resource on the principal.
	// Keys come from appProjectLockKey()/applicationLockKey().
	//
	// Hold at most one at a time, and acquire watchLock before it, never after.
	// The zero value is usable.
	resourceLocks namedlock.NamedLock

	logStream *logstream.Server

	// terminalStreamServer handles bidirectional streaming for web terminal sessions
	terminalStreamServer *terminalstream.Server

	// appToAgent maps application qualified names (namespace/name) to agent names.
	// This is used for destination-based mapping to determine which agent
	// handles a specific application, particularly for redis proxy routing.
	// key: app qualified name (namespace/name)
	// value: agent name
	appToAgent *concurrentMap[string, string]

	// destinationBasedMapping indicates whether applications should be mapped to agents
	// based on spec.destination.name instead of namespace
	destinationBasedMapping bool

	// annotationFilter decides which Application annotations may travel to an
	// agent and which incoming ones may be established locally. Never nil
	// after NewServer.
	annotationFilter *manager.AnnotationFilter

	// agentRegistrationManager handles automatic registration of agents
	agentRegistrationManager *registration.AgentRegistrationManager

	// ha holds HA components for high availability support
	ha *HAComponents

	// principalUID is a persistent identity for this principal instance,
	// stored in a ConfigMap. Sent as a CloudEvent extension so the agent can
	// detect principal transitions without relying on annotations that AppSet
	// may wipe.
	principalUID string
}

type handlersOnConnect func(agent types.Agent) error

// noAuthEndpoints is a list of endpoints that are available without the need
// for the request to be authenticated.
var noAuthEndpoints = map[string]bool{
	"/versionapi.Version/Version":          true,
	"/authapi.Authentication/Authenticate": true,
	"/authapi.Authentication/RefreshToken": true,
}

var metricsRegistered sync.Once

const waitForSyncedDuration = 60 * time.Second

// defaultResourceProxyListenerAddr is the default listener address for the
// resource proxy.
const defaultResourceProxyListenerAddr = "0.0.0.0:9090"

const defaultRedisProxyListenerAddr = "0.0.0.0:6379"

func NewServer(ctx context.Context, kubeClient *kube.KubernetesClient, namespace string, opts ...ServerOption) (*Server, error) {
	s := &Server{
		options:         defaultOptions(),
		queues:          queue.NewSendRecvQueues(),
		namespace:       namespace,
		noauth:          noAuthEndpoints,
		version:         version.New("argocd-agent"),
		kubeClient:      kubeClient,
		resyncStatus:    newResyncStatus(),
		resources:       resources.NewAgentResources(),
		notifyOnConnect: make(chan types.Agent),
		eventWriters:    event.NewEventWritersMap(),
		repoToAgents:    NewMapToSet(),
		projectToRepos:  NewMapToSet(),
		sourceCache:     cache.NewSourceCache(),
		deletions:       manager.NewDeletionTracker(),
		appToAgent:      newConcurrentStringMap(),
		agentNamespaces: make(map[string]string),
	}

	s.ctx, s.ctxCancel = context.WithCancel(ctx)

	for _, o := range opts {
		err := o(s)
		if err != nil {
			return nil, err
		}
	}

	// A principal without an explicitly configured allow list still needs a
	// filter: the built-in classification applies regardless.
	if s.annotationFilter == nil {
		s.annotationFilter = manager.NewAnnotationFilter(nil)
	}

	if s.options.metricsPort > 0 {
		s.metrics = metrics.NewPrincipalMetrics()
		s.grpcServerMetrics = metrics.NewServerGRPCMetrics()
		metricsRegistered.Do(func() {
			metrics.RegisterBuildInfo(s.version)
			metrics.RegisterK8sClientMetrics()
			metrics.RegisterQueueMetrics("argocd_principal")
		})
	}

	if s.options.resourceProxyLogger == nil {
		s.options.resourceProxyLogger = logging.GetDefaultLogger()
	}

	if s.options.redisProxyLogger == nil {
		s.options.redisProxyLogger = logging.GetDefaultLogger()
	}

	if s.options.grpcEventLogger == nil {
		s.options.grpcEventLogger = logging.GetDefaultLogger()
	}

	// Validate TLS options after all options have been applied
	if err := tlsutil.ValidateTLSConfig(s.options.tlsMinVersion, s.options.tlsMaxVersion, s.options.tlsCiphers, s.options.tlsCurvePreferences); err != nil {
		return nil, err
	}

	if s.options.tlsHotReload {
		material := &tlsutil.TLSMaterial{
			CAPool: s.options.rootCa,
		}
		var err error
		if s.options.tlsCertPath != "" && s.options.tlsKeyPath != "" && s.options.rootCaPath != "" {
			material.Cert, err = tlsutil.TLSCertFromFile(s.options.tlsCertPath, s.options.tlsKeyPath, false)
			s.tlsSource = tlsutil.NewTLSFileProvider(s.options.tlsCertPath, s.options.tlsKeyPath, s.options.rootCaPath, material)
			log().Info("Enabling TLS Hot Reload with File Provider Source")
		} else if s.options.tlsCert != nil && s.options.tlsKey != nil && s.options.rootCa != nil {
			material.Cert, err = tlsutil.TLSCertFromX509(s.options.tlsCert, s.options.tlsKey)
			s.tlsSource = tlsutil.NewTLSSecretProvider(s.options.tlsSecretName, s.options.rootCaSecretName, s.namespace, s.kubeClient.Clientset, material)
			log().Info("Enabling TLS Hot Reload with Secret Provider Source")
		} else {
			err = fmt.Errorf("CA, tls cert, or tls key is missing, make sure they all exist")
		}
		if err != nil {
			s.tlsSource = nil
			log().WithError(err).Warn("TLS hot reloading will not be started due to an error")
		}
	}

	s.handlersOnConnect = []handlersOnConnect{
		s.handleResyncOnConnect,
	}

	s.destinationBasedMapping = s.options.destinationBasedMapping

	if s.authMethods == nil {
		s.authMethods = auth.NewMethods()
	}

	var err error

	if s.options.signingKey == nil {
		return nil, fmt.Errorf("unexpected missing JWT signing key")
	}

	s.issuer, err = issuer.NewIssuer("argocd-agent-server", issuer.WithRSAPrivateKey(s.options.signingKey))
	if err != nil {
		return nil, err
	}

	appFilters := s.defaultAppFilterChain()
	appInformerOpts := []informer.InformerOption[*v1alpha1.Application]{
		informer.WithListHandler[*v1alpha1.Application](func(ctx context.Context, opts v1.ListOptions) (runtime.Object, error) {
			opts.LabelSelector = config.LabelSelector(s.options.labelSelector).LabelSelector
			return kubeClient.ApplicationsClientset.ArgoprojV1alpha1().Applications("").List(ctx, opts)
		}),
		informer.WithWatchHandler[*v1alpha1.Application](func(ctx context.Context, opts v1.ListOptions) (watch.Interface, error) {
			opts.LabelSelector = config.LabelSelector(s.options.labelSelector).LabelSelector
			return kubeClient.ApplicationsClientset.ArgoprojV1alpha1().Applications("").Watch(ctx, opts)
		}),
		informer.WithAddHandler[*v1alpha1.Application](s.newAppCallback),
		informer.WithUpdateHandler[*v1alpha1.Application](s.updateAppCallback),
		informer.WithDeleteHandler[*v1alpha1.Application](s.deleteAppCallback),
		informer.WithFilters[*v1alpha1.Application](appFilters),
		informer.WithGroupResource[*v1alpha1.Application]("argoproj.io", "applications"),
	}

	appManagerOpts := []application.ApplicationManagerOption{
		application.WithAllowUpsert(true),
		application.WithRole(manager.ManagerRolePrincipal),
		application.WithDestinationBasedMapping(s.destinationBasedMapping),
		application.WithAnnotationFilter(s.annotationFilter),
	}

	projInformerOpts := []informer.InformerOption[*v1alpha1.AppProject]{
		informer.WithListHandler[*v1alpha1.AppProject](func(ctx context.Context, opts v1.ListOptions) (runtime.Object, error) {
			return kubeClient.ApplicationsClientset.ArgoprojV1alpha1().AppProjects(namespace).List(ctx, config.LabelSelector(s.options.labelSelector))
		}),
		informer.WithWatchHandler[*v1alpha1.AppProject](func(ctx context.Context, opts v1.ListOptions) (watch.Interface, error) {
			return kubeClient.ApplicationsClientset.ArgoprojV1alpha1().AppProjects(namespace).Watch(ctx, config.LabelSelector(s.options.labelSelector))
		}),
		informer.WithAddHandler[*v1alpha1.AppProject](s.newAppProjectCallback),
		informer.WithUpdateHandler[*v1alpha1.AppProject](s.updateAppProjectCallback),
		informer.WithDeleteHandler[*v1alpha1.AppProject](s.deleteAppProjectCallback),
		informer.WithGroupResource[*v1alpha1.AppProject]("argoproj.io", "appprojects"),
		informer.WithFilters[*v1alpha1.AppProject](s.defaultAppProjectFilterChain()),
	}

	projManagerOpts := []appproject.AppProjectManagerOption{
		appproject.WithAllowUpsert(true),
		appproject.WithRole(manager.ManagerRolePrincipal),
	}

	if s.metrics != nil {
		appInformerOpts = append(appInformerOpts, informer.WithMetrics[*v1alpha1.Application](prometheus.NewRegistry(), metrics.NewInformerMetrics("applications")))
		projInformerOpts = append(projInformerOpts, informer.WithMetrics[*v1alpha1.AppProject](prometheus.NewRegistry(), metrics.NewInformerMetrics("appprojects")))
	}

	appInformer, err := informer.NewInformer(ctx, appInformerOpts...)
	if err != nil {
		return nil, err
	}

	projectInformer, err := informer.NewInformer(s.ctx,
		projInformerOpts...,
	)
	if err != nil {
		return nil, err
	}

	appBackendOpts := []kubeapp.KubernetesBackendOption{
		kubeapp.WithLabelSelector(s.options.labelSelector),
	}
	appBackend := kubeapp.NewKubernetesBackend(kubeClient.ApplicationsClientset, s.namespace, appInformer, true, appBackendOpts...)

	s.appManager, err = application.NewApplicationManager(appBackend, s.namespace,
		appManagerOpts...,
	)
	if err != nil {
		return nil, err
	}

	projectBackendOpts := []kubeappproject.KubernetesBackendOption{
		kubeappproject.WithLabelSelector(s.options.labelSelector),
	}
	projectBackend := kubeappproject.NewKubernetesBackend(kubeClient.ApplicationsClientset, s.namespace, projectInformer, true, projectBackendOpts...)

	s.projectManager, err = appproject.NewAppProjectManager(projectBackend, s.namespace, projManagerOpts...)
	if err != nil {
		return nil, err
	}

	appSetInformerOpts := []informer.InformerOption[*v1alpha1.ApplicationSet]{
		informer.WithListHandler[*v1alpha1.ApplicationSet](func(ctx context.Context, opts v1.ListOptions) (runtime.Object, error) {
			return kubeClient.ApplicationsClientset.ArgoprojV1alpha1().ApplicationSets("").List(ctx, config.LabelSelector(s.options.labelSelector))
		}),
		informer.WithWatchHandler[*v1alpha1.ApplicationSet](func(ctx context.Context, opts v1.ListOptions) (watch.Interface, error) {
			return kubeClient.ApplicationsClientset.ArgoprojV1alpha1().ApplicationSets("").Watch(ctx, config.LabelSelector(s.options.labelSelector))
		}),
		informer.WithAddHandler[*v1alpha1.ApplicationSet](s.newAppSetCallback),
		informer.WithUpdateHandler[*v1alpha1.ApplicationSet](s.updateAppSetCallback),
		informer.WithDeleteHandler[*v1alpha1.ApplicationSet](s.deleteAppSetCallback),
		informer.WithGroupResource[*v1alpha1.ApplicationSet]("argoproj.io", "applicationsets"),
	}

	appSetInformer, err := informer.NewInformer(s.ctx, appSetInformerOpts...)
	if err != nil {
		return nil, err
	}

	appSetBackendOpts := []kubeappset.KubernetesBackendOption{
		kubeappset.WithLabelSelector(s.options.labelSelector),
	}
	appSetBackend := kubeappset.NewKubernetesBackend(kubeClient.ApplicationsClientset, s.namespace, appSetInformer, appSetBackendOpts...)
	s.appSetManager = applicationset.NewApplicationSetManager(appSetBackend, s.namespace)

	nsInformerOpts := []informer.InformerOption[*corev1.Namespace]{
		informer.WithListHandler[*corev1.Namespace](func(ctx context.Context, opts v1.ListOptions) (runtime.Object, error) {
			return kubeClient.Clientset.CoreV1().Namespaces().List(ctx, opts)
		}),
		informer.WithWatchHandler[*corev1.Namespace](func(ctx context.Context, opts v1.ListOptions) (watch.Interface, error) {
			return kubeClient.Clientset.CoreV1().Namespaces().Watch(ctx, opts)
		}),
		informer.WithDeleteHandler[*corev1.Namespace](s.deleteNamespaceCallback),
		informer.WithGroupResource[*corev1.Namespace]("", "namespaces"),
	}

	nsInformer, err := informer.NewInformer(ctx, nsInformerOpts...)
	if err != nil {
		return nil, err
	}
	s.namespaceManager = kubenamespace.NewKubernetesBackend(nsInformer)

	repoInformerOpts := []informer.InformerOption[*corev1.Secret]{
		informer.WithListHandler[*corev1.Secret](func(ctx context.Context, opts v1.ListOptions) (runtime.Object, error) {
			return kubeClient.Clientset.CoreV1().Secrets(namespace).List(ctx, config.LabelSelector(s.options.labelSelector))
		}),
		informer.WithWatchHandler[*corev1.Secret](func(ctx context.Context, opts v1.ListOptions) (watch.Interface, error) {
			return kubeClient.Clientset.CoreV1().Secrets(namespace).Watch(ctx, config.LabelSelector(s.options.labelSelector))
		}),
		informer.WithAddHandler[*corev1.Secret](s.newRepositoryCallback),
		informer.WithUpdateHandler[*corev1.Secret](s.updateRepositoryCallback),
		informer.WithDeleteHandler[*corev1.Secret](s.deleteRepositoryCallback),
		informer.WithFilters(kuberepository.DefaultFilterChain(s.namespace)),
		informer.WithGroupResource[*corev1.Secret]("", "secrets"),
	}

	repoInformer, err := informer.NewInformer(ctx, repoInformerOpts...)
	if err != nil {
		return nil, err
	}

	repoBackendOpts := []kuberepository.KubernetesBackendOption{
		kuberepository.WithLabelSelector(s.options.labelSelector),
	}

	repoBackened := kuberepository.NewKubernetesBackend(kubeClient.Clientset, namespace, repoInformer, false, repoBackendOpts...)
	s.repoManager = repository.NewManager(repoBackened, namespace, false)

	gpgKeyInformerOpts := []informer.InformerOption[*corev1.ConfigMap]{
		informer.WithListHandler[*corev1.ConfigMap](func(ctx context.Context, opts v1.ListOptions) (runtime.Object, error) {
			return kubeClient.Clientset.CoreV1().ConfigMaps(namespace).List(ctx, config.LabelSelector(s.options.labelSelector))
		}),
		informer.WithWatchHandler[*corev1.ConfigMap](func(ctx context.Context, opts v1.ListOptions) (watch.Interface, error) {
			return kubeClient.Clientset.CoreV1().ConfigMaps(namespace).Watch(ctx, config.LabelSelector(s.options.labelSelector))
		}),
		informer.WithAddHandler[*corev1.ConfigMap](s.newGPGKeyCallback),
		informer.WithUpdateHandler[*corev1.ConfigMap](s.updateGPGKeyCallback),
		informer.WithDeleteHandler[*corev1.ConfigMap](s.deleteGPGKeyCallback),
		informer.WithFilters(kubegpgkey.DefaultFilterChain(namespace)),
		informer.WithGroupResource[*corev1.ConfigMap]("", "configmaps"),
	}

	gpgKeyInformer, err := informer.NewInformer(ctx, gpgKeyInformerOpts...)
	if err != nil {
		return nil, err
	}

	gpgKeyBackend := kubegpgkey.NewKubernetesBackend(kubeClient.Clientset, namespace, gpgKeyInformer)
	s.gpgKeyManager = gpgkey.NewManager(gpgKeyBackend, namespace)

	if s.blocklist != nil {
		fieldSelector := fmt.Sprintf("metadata.name=%s", config.ConfigMapNameTLSBlocklist)
		blocklistInformerOpts := []informer.InformerOption[*corev1.ConfigMap]{
			informer.WithListHandler[*corev1.ConfigMap](func(ctx context.Context, opts v1.ListOptions) (runtime.Object, error) {
				opts.FieldSelector = fieldSelector
				return kubeClient.Clientset.CoreV1().ConfigMaps(namespace).List(ctx, opts)
			}),
			informer.WithWatchHandler[*corev1.ConfigMap](func(ctx context.Context, opts v1.ListOptions) (watch.Interface, error) {
				opts.FieldSelector = fieldSelector
				return kubeClient.Clientset.CoreV1().ConfigMaps(namespace).Watch(ctx, opts)
			}),
			informer.WithAddHandler[*corev1.ConfigMap](s.addBlocklistCallback),
			informer.WithUpdateHandler[*corev1.ConfigMap](s.updateBlocklistCallback),
			informer.WithDeleteHandler[*corev1.ConfigMap](s.deleteBlocklistCallback),
			informer.WithGroupResource[*corev1.ConfigMap]("", "configmaps"),
		}
		blocklistInformer, err := informer.NewInformer(ctx, blocklistInformerOpts...)
		if err != nil {
			return nil, fmt.Errorf("could not create blocklist informer: %w", err)
		}
		s.blocklist.Informer = blocklistInformer
	}
	s.clientMap = map[string]string{
		`{"clientID":"argocd","mode":"autonomous"}`: "argocd",
	}
	s.namespaceMap = map[string]types.AgentMode{
		"argocd": types.AgentModeAutonomous,
	}

	if s.resourceProxyListenAddr == "" {
		s.resourceProxyListenAddr = defaultResourceProxyListenerAddr
	}

	if !s.options.redisProxyDisabled {
		s.redisProxy = redisproxy.New(defaultRedisProxyListenerAddr, s.options.redisAddress, s.sendSynchronousRedisMessageToAgent, s.options.redisProxyLogger)
		// Set the principal namespace so the redis proxy can handle apps in the principal's namespace
		s.redisProxy.SetPrincipalNamespace(s.namespace)
		if s.metrics != nil {
			s.redisProxy.SetOnRequest(func(agentName, command string) {
				s.metrics.RedisProxyRequests.WithLabelValues(agentName, command).Inc()
			})
			s.redisProxy.SetOnError(func(agentName, command string) {
				s.metrics.RedisProxyErrors.WithLabelValues(agentName, command).Inc()
			})
		}
		// Only set the agent lookup function for destination-based mapping
		if s.destinationBasedMapping {
			s.redisProxy.SetAgentLookupFunc(s.GetAgentForApp)
		}

		// Configure Redis TLS if enabled
		if s.options.redisTLSEnabled {
			s.redisProxy.SetTLSEnabled(true)

			// Proxy server TLS (for incoming connections from Argo CD)
			if s.options.redisProxyServerTLSCertPath != "" && s.options.redisProxyServerTLSKeyPath != "" {
				s.redisProxy.SetServerTLSFromPath(s.options.redisProxyServerTLSCertPath, s.options.redisProxyServerTLSKeyPath)
			} else if s.options.redisProxyServerTLSCert != nil && s.options.redisProxyServerTLSKey != nil {
				s.redisProxy.SetServerTLS(s.options.redisProxyServerTLSCert, s.options.redisProxyServerTLSKey)
			}

			// Apply global TLS configuration to Redis proxy server
			s.redisProxy.SetServerTLSConfig(s.options.tlsMinVersion, s.options.tlsMaxVersion, s.options.tlsCiphers, s.options.tlsCurvePreferences)

			// Redis TLS (for connections to principal's argocd-redis)
			if s.options.redisTLSInsecure {
				s.redisProxy.SetUpstreamTLSInsecure(true)
			} else if s.options.redisTLSCAPath != "" {
				s.redisProxy.SetUpstreamTLSCAPath(s.options.redisTLSCAPath)
			} else if s.options.redisTLSCA != nil {
				s.redisProxy.SetUpstreamTLSCA(s.options.redisTLSCA)
			} else {
				// No CA specified - require explicit configuration
				return nil, fmt.Errorf("redis TLS enabled but no CA certificate configured for Redis proxy upstream: use --redis-ca-path, --redis-ca-secret-name, or --redis-tls-insecure")
			}
		}
	}

	// Instantiate our ResourceProxy to intercept Kubernetes requests from Argo
	// CD's API server.
	if s.resourceProxyEnabled {
		// TODO(jannfis): Enable fetching APIs and resource counts
		s.resourceProxy, err = resourceproxy.New(s.resourceProxyListenAddr,
			// For matching resource requests from the Argo CD API
			resourceproxy.WithRequestMatcher(
				resourceRequestRegexp,
				[]string{"get", "patch", "post", "delete"},
				s.processResourceRequest,
			),
			// Fake version output
			resourceproxy.WithRequestMatcher(
				`^/version$`,
				[]string{"get"},
				s.proxyVersion,
			),

			resourceproxy.WithLogger(s.options.resourceProxyLogger),

			resourceproxy.WithTLSConfig(s.resourceProxyTLSConfig),
		)
		if err != nil {
			return nil, err
		}
	}

	// Instantiate the cluster manager to handle Argo CD cluster secrets for
	// agents.
	// Create TLS config for cluster manager Redis connection
	var clusterMgrRedisTLSConfig *tls.Config
	if s.options.redisTLSEnabled {
		serverName, _, err := net.SplitHostPort(s.options.redisAddress)
		if err != nil {
			serverName = s.options.redisAddress
		}
		clusterMgrRedisTLSConfig = &tls.Config{
			ServerName: serverName,
		}
		if s.options.redisTLSInsecure {
			clusterMgrRedisTLSConfig.InsecureSkipVerify = true
			logrus.Warn("INSECURE: cluster manager not verifying Redis TLS certificate")
		} else if s.options.redisTLSCA != nil {
			clusterMgrRedisTLSConfig.RootCAs = s.options.redisTLSCA
		} else if s.options.redisTLSCAPath != "" {
			caPool, err := tlsutil.X509CertPoolFromFile(s.options.redisTLSCAPath)
			if err != nil {
				return nil, fmt.Errorf("failed to load Redis CA certificate: %w", err)
			}
			clusterMgrRedisTLSConfig.RootCAs = caPool
		} else {
			return nil, fmt.Errorf("redis TLS enabled but no CA certificate configured for cluster manager")
		}
	}

	s.clusterMgr, err = cluster.NewManager(s.ctx, s.namespace, s.options.redisAddress, s.options.redisPassword, s.options.redisCompressionType, s.kubeClient.Clientset, clusterMgrRedisTLSConfig)
	if err != nil {
		return nil, err
	}

	s.clusterMgr.SetOnClusterDeleted(s.cleanupAgentState)
	s.clusterMgr.SetOnClusterAdded(s.resyncAppsForAgent)

	s.resources = resources.NewAgentResources()
	s.logStream = logstream.NewServer()
	s.terminalStreamServer = terminalstream.NewServer()

	// Initialize agent registration manager to handle self registration of agents
	s.agentRegistrationManager = registration.NewAgentRegistrationManager(
		s.options.selfAgentRegistrationEnabled,
		namespace,
		s.options.resourceProxyAddress,
		s.options.clientCertSecretName,
		kubeClient.Clientset,
		s.issuer,
		s.options.selfRegSecretLabels,
	)

	// Initialize HA components if HA options are configured
	if len(s.options.haOptions) > 0 {
		s.ha, err = NewHAComponents(ctx, s, s.options.haOptions...)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize HA components: %w", err)
		}
		// Add HA handler for agent connections
		s.handlersOnConnect = append(s.handlersOnConnect, func(agent types.Agent) error {
			return s.ha.OnAgentConnect(agent)
		})
		log().Info("HA components initialized")
	}

	return s, nil
}

func (s *Server) proxyVersion(w http.ResponseWriter, r *http.Request, params resourceproxy.Params) {
	kubeVersion := struct {
		Major        string
		Minor        string
		GitVersion   string
		GitCommit    string
		GitTreeState string
		BuildDate    string
		GoVersion    string
		Compiler     string
		Platform     string
	}{
		Major:        "1",
		Minor:        "28",
		GitVersion:   "1.28.5+argocd-agent",
		GitCommit:    "841856557ef0f6a399096c42635d114d6f2cf7f4",
		GitTreeState: "clean",
		BuildDate:    "n/a",
		GoVersion:    goruntime.Version(),
		Compiler:     goruntime.Compiler,
		Platform:     fmt.Sprintf("%s/%s", goruntime.GOOS, goruntime.GOARCH),
	}

	version, err := json.MarshalIndent(kubeVersion, "", "  ")
	if err != nil {
		log().Errorf("Could not marshal JSON: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Add("Content-type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(version)
	if err != nil {
		log().Errorf("Could not write K8s version to client: %v", err)
	}
}

// Start starts the Server s and its listeners in their own go routines. Any
// error during startup, before the go routines are running, will be returned
// immediately. Errors during the runtime will be propagated via errch.
func (s *Server) Start(ctx context.Context, errch chan error) error {
	if s.namespace != "" {
		log().Infof("Starting %s (server) v%s (ns=%s, allowed_namespaces=%v)", s.version.Name(), s.version.Version(), s.namespace, s.options.namespaces)
	} else {
		log().Infof("Starting %s (server) v%s (allowed_namespaces=%v)", s.version.Name(), s.version.Version(), s.options.namespaces)
	}

	if s.destinationBasedMapping {
		log().Info("Destination-based mapping is enabled on the principal")
	} else {
		log().Warn("DEPRECATED: Namespace-based mapping for managed agents will be removed in a future release. See the migration guide in the agent mapping docs before enabling destination-based mapping")
	}

	if s.namespace == "" {
		return fmt.Errorf("namespace is required for principal identity")
	}
	uid, err := principalIdentity.EnsurePrincipalUID(ctx, s.kubeClient.Clientset, s.namespace)
	if err != nil {
		log().WithError(err).Error("failed to load/create principal identity")
		return err
	}
	s.principalUID = uid
	log().Infof("Principal identity: %s", uid)

	// We need to maintain a cache to keep resources in sync with last known state of
	// autonomous-agent in case it is disconnected with agent or resources on the control-plane are modified.
	if err := s.populateSourceCache(ctx); err != nil {
		log().WithError(err).Error("failed to populate the source cache")
		return err
	}

	// Start HA components if configured
	if s.ha != nil {
		if err := s.ha.StartHA(ctx); err != nil {
			log().WithError(err).Error("failed to start HA components")
			return err
		}
	}

	if s.options.metricsPort > 0 {
		metrics.StartMetricsServer(metrics.WithListener("", s.options.metricsPort))

		// A goroutine is started which calculates average connection time of all agents
		// to export in metrics after every 3 minutes
		go func() {
			for {
				metrics.GetAvgAgentConnectionTime(s.metrics)
				time.Sleep(metrics.AvgCalculationInterval)
			}
		}()
	}

	syncTimeout := s.options.informerSyncTimeout
	if syncTimeout == 0 {
		syncTimeout = waitForSyncedDuration
	}

	// Not filtered here: under HA the same event is replicated to a standby,
	// which needs the whole Application. The agent's copy is stripped at the
	// transport boundary; see eventstream.WithAnnotationFilter.
	s.events = event.NewEventSource(s.options.serverName)

	if err := s.clusterMgr.Start(); err != nil {
		return fmt.Errorf("unable to start cluster manager with informer sync timeout %v: %w", syncTimeout, err)
	}

	go s.RunHandlersOnConnect(s.ctx)

	if err = s.StartEventProcessor(s.ctx); err != nil {
		return err
	}

	if s.options.labelSelector != "" {
		log().Infof("Principal informers are using the label selector: %s", s.options.labelSelector)
	}

	// The application informer lives in its own go routine
	go func() {
		if err := s.appManager.StartBackend(s.ctx); err != nil {
			log().WithError(err).Error("Application backend has exited non-successfully")
		} else {
			log().Info("Application backend has exited")
		}
	}()

	// The project informer lives in its own go routine
	go func() {
		if err := s.projectManager.StartBackend(s.ctx); err != nil {
			log().WithError(err).Error("AppProject backend has exited non-successfully")
		} else {
			log().Info("AppProject backend has exited")
		}
	}()

	// ApplicationSet watches are only required when replication is enabled
	if s.ha != nil {
		go func() {
			if err := s.appSetManager.StartBackend(s.ctx); err != nil {
				log().WithError(err).Error("ApplicationSet backend has exited non-successfully")
			} else {
				log().Info("ApplicationSet backend has exited")
			}
		}()
	}

	// The namespace informer lives in its own go routine
	go func() {
		if err := s.namespaceManager.StartInformer(s.ctx); err != nil {
			log().WithError(err).Error("Namespace informer has exited non-successfully")
		} else {
			log().Info("Namespace informer has exited")
		}
	}()

	if s.redisProxy != nil {
		err = s.redisProxy.Start()
		if err != nil {
			return fmt.Errorf("unable to start RedisProxy: %w", err)
		}
	}
	// The repository informer lives in its own go routine
	go func() {
		if err := s.repoManager.StartBackend(s.ctx); err != nil {
			log().WithError(err).Error("Repository informer has exited non-successfully")
		} else {
			log().Info("Repository informer has exited")
		}
	}()

	// The GPG key informer lives in its own go routine
	go func() {
		if err := s.gpgKeyManager.StartBackend(s.ctx); err != nil {
			log().WithError(err).Error("GPG key informer has exited non-successfully")
		} else {
			log().Info("GPG key informer has exited")
		}
	}()

	if err := s.appManager.EnsureSynced(syncTimeout); err != nil {
		return fmt.Errorf("unable to sync Application informer: %w", err)
	}
	log().Infof("Application informer synced and ready")

	if err := s.projectManager.EnsureSynced(syncTimeout); err != nil {
		return fmt.Errorf("unable to sync AppProject informer: %w", err)
	}
	log().Infof("AppProject informer synced and ready")

	if s.ha != nil {
		if err := s.appSetManager.EnsureSynced(syncTimeout); err != nil {
			return fmt.Errorf("unable to sync ApplicationSet informer: %w", err)
		}
		log().Infof("ApplicationSet informer synced and ready")
	}

	if err := s.repoManager.EnsureSynced(syncTimeout); err != nil {
		return fmt.Errorf("unable to sync Repository informer: %w", err)
	}
	log().Infof("Repository informer synced and ready")

	if err := s.gpgKeyManager.EnsureSynced(syncTimeout); err != nil {
		return fmt.Errorf("unable to sync GPG key informer: %w", err)
	}
	log().Infof("GPG key informer synced and ready")

	// Start resource proxy if it is enabled
	if s.resourceProxy != nil {
		_, err = s.resourceProxy.Start(s.ctx)
		if err != nil {
			return fmt.Errorf("unable to start ResourceProxy: %w", err)
		}
		log().Infof("Resource proxy started")
	} else {
		log().Infof("Resource proxy is disabled")
	}

	if err := s.namespaceManager.EnsureSynced(syncTimeout); err != nil {
		return fmt.Errorf("unable to sync Namespace informer: %w", err)
	}
	log().Infof("Namespace informer synced and ready")

	if s.options.healthzPort > 0 {
		// Endpoint to check if the principal is up and running
		// Wrap with HA handler if HA is configured
		healthzHandler := s.healthzHandler
		if s.ha != nil {
			healthzHandler = s.ha.HAHealthzHandler(s.healthzHandler)
		}
		healthzMux := http.NewServeMux()
		healthzMux.HandleFunc("/healthz", healthzHandler)
		healthzAddr := fmt.Sprintf(":%d", s.options.healthzPort)

		log().Infof("Starting healthz server on %s", healthzAddr)
		//nolint:errcheck
		go http.ListenAndServe(healthzAddr, healthzMux)
	}

	// Start TLS Hot Reloading if enabled
	if s.options.tlsHotReload && s.tlsSource != nil {
		go func() {
			for {
				select {
				case <-s.ctx.Done():
					log().Info("TLS Hot Reload Watch has exited")
					return
				default:
				}
				if err := s.tlsSource.Watch(s.ctx); err != nil {
					log().WithError(err).Fatal("TLS hot reload watch failed")
				} else {
					log().Info("TLS Hot Reload Watch has exited")
				}
			}
		}()
	}

	// Finally, start accepting connections from agents
	if s.options.serveGRPC {
		if err := s.serveGRPC(ctx, s.metrics, s.grpcServerMetrics, errch); err != nil {
			return err
		}
	}

	// Start the blocklist informer
	if s.blocklist != nil && s.blocklist.Informer != nil {
		go func() {
			if err := s.blocklist.Informer.Start(s.ctx); err != nil {
				logrus.Fatalf("Blocklist informer has exited non-successfully: %v", err)
			} else {
				log().Info("Blocklist informer has exited")
			}
		}()
	}

	return nil
}

// When the principal process restarts, the agent could be out of sync with the principal.
// resyncStatus indicates whether we need to inform the agent that the principal has been restarted.
type resyncStatus struct {
	mu sync.RWMutex
	// key: agent name
	resync map[string]bool
}

func newResyncStatus() *resyncStatus {
	return &resyncStatus{
		resync: map[string]bool{},
	}
}

func (rs *resyncStatus) isResynced(agentName string) bool {
	rs.mu.RLock()
	defer rs.mu.RUnlock()

	_, ok := rs.resync[agentName]
	return ok
}

func (rs *resyncStatus) resynced(agentName string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	rs.resync[agentName] = true
}

func (rs *resyncStatus) remove(agentName string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	delete(rs.resync, agentName)
}

// RunHandlersOnConnect runs the registered handlers when an agent connects to the principal
func (s *Server) RunHandlersOnConnect(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			log().Errorf("stop running handlers: %v", ctx.Err())
			return
		case agent := <-s.notifyOnConnect:
			logCtx := log().WithFields(logrus.Fields{
				"agent": agent.Name(),
				"mode":  agent.Mode(),
			})

			logCtx.Trace("Running handlers on a newly connected agent")
			for _, handler := range s.handlersOnConnect {
				if err := handler(agent); err != nil {
					logCtx.Errorf("failed to run handler: %v", err)
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// handleResyncOnConnect is called whenever an agent connects and it determines if an agent needs to be
// resynced with the principal. We use resyncStatus to differentiate if the principal has restarted (resync required)
// or the agent has just reconnected after a network issue (no resync). When the process restarts, we lose the
// resync status and thereby trigger the resync mechanism whenever the agent connects back.
func (s *Server) handleResyncOnConnect(agent types.Agent) error {
	logCtx := log().WithFields(logrus.Fields{
		"agent": agent.Name(),
		"mode":  agent.Mode(),
	})

	ctx, span := tracing.Tracer().Start(s.ctx, "handleResyncOnConnect", trace.WithAttributes(
		tracing.AttrAgentName.String(agent.Name()),
		tracing.AttrAgentMode.String(agent.Mode()),
		tracing.AttrComponentType.String("principal"),
	))
	defer span.End()

	if s.resyncStatus.isResynced(agent.Name()) {
		if agent.Mode() == types.AgentModeManaged.String() {
			// When the agent is down, the informer could've dropped events since it doesn't know anything about the agent.
			// So, we send the current state of AppProjects/Repositories to the agent after it reconnects.
			logCtx.Trace("Sending current state of AppProjects and Repositories to the agent")
			if err := s.sendCurrentStateToAgent(agent); err != nil {
				return fmt.Errorf("failed to send current state to agent: %w", err)
			}
		}
		logCtx.Trace("Skipping resync messages since the principal has synced with this agent before")
		return nil
	}

	logCtx.Trace("Checking if the principal is out of sync with the agent")

	sendQ := s.queues.SendQ(agent.Name())
	if sendQ == nil {
		return fmt.Errorf("no send queue found for agent: %s", agent.Name())
	}

	// In autonomous mode, principal acts as peer and it should resync with the agent.
	if agent.Mode() == types.AgentModeAutonomous.String() {
		// Principal should request updates from the Agent to revert any changes on the Principal side.
		dynClient, err := dynamic.NewForConfig(s.kubeClient.RestConfig)
		if err != nil {
			return err
		}

		resyncHandler := resync.NewRequestHandler(dynClient, sendQ, s.events, s.resources.Get(agent.Name()), logCtx, manager.ManagerRolePrincipal, s.namespace).
			WithDestinationBasedMapping(s.destinationBasedMapping).
			WithPrincipalUID(s.principalUID).
			WithPeerNamespace(s.agentNamespace(agent.Name())).
			WithAnnotationFilter(s.annotationFilter).
			WithAppOwnerResolver(s.getAgentNameForApp)
		go resyncHandler.SendRequestUpdates(s.ctx)

		// Principal should request SyncedResourceList to revert any deletions on the Principal side.
		checksum := s.resources.Checksum(agent.Name())

		// send the checksum to the principal
		ev, err := s.events.RequestSyncedResourceListEvent(checksum)
		if err != nil {
			return fmt.Errorf("failed to create SyncedResourceList event: %w", err)
		}

		span.SetAttributes(tracing.AttrEventType.String(event.SyncedResourceList.String()))
		tracing.InjectTraceContext(ctx, ev)
		sendQ.Add(ev)
		logCtx.Trace("Sent a request for SyncedResourceList")
	} else {
		// When the principal restarts, the informer might start processing the events before the agent is connected.
		// This may lead to principal dropping those events since it doesn't know anything about the agent yet.
		// So, we send the current state of AppProjects and Repositories to the agent. This ensures that the agent is in sync with the principal.
		logCtx.Trace("Sending current state of AppProjects and Repositories to the agent")
		if err := s.sendCurrentStateToAgent(agent); err != nil {
			return fmt.Errorf("failed to send current state to agent: %w", err)
		}

		// In managed mode, principal is the source of truth and the it should request resource resync
		ev, err := s.events.RequestResourceResyncEvent()
		if err != nil {
			return fmt.Errorf("failed to create ResourceResync event: %w", err)
		}

		span.SetAttributes(tracing.AttrEventType.String(event.EventRequestResourceResync.String()))
		tracing.InjectTraceContext(ctx, ev)
		sendQ.Add(ev)
		logCtx.Trace("Sent a request for ResourceResync")
	}

	s.resyncStatus.resynced(agent.Name())
	return nil
}

func (s *Server) sendCurrentStateToAgent(agentParam types.Agent) error {
	if agentParam.Mode() == types.AgentModeAutonomous.String() {
		return fmt.Errorf("sending current state to autonomous agent is not supported")
	}

	agentName := agentParam.Name()

	ctx, span := tracing.Tracer().Start(s.ctx, "sendCurrentStateToAgent", trace.WithAttributes(
		tracing.AttrAgentName.String(agentName),
		tracing.AttrComponentType.String("principal"),
		tracing.AttrEventType.String(event.SpecUpdate.String()),
	))
	defer span.End()

	sendQ := s.queues.SendQ(agentName)
	// Send all the AppProjects to the agent
	appProjects, err := s.projectManager.List(s.ctx, backend.AppProjectSelector{Namespace: s.namespace})
	if err != nil {
		return fmt.Errorf("failed to list AppProjects: %w", err)
	}

	projectMap := map[string]v1alpha1.AppProject{}
	for _, appProject := range appProjects {
		if appProject.Annotations != nil {
			if _, ok := appProject.Annotations[manager.SourceUIDAnnotation]; ok {
				continue
			}
		}

		if !appproject.DoesAgentMatchWithProject(agentName, appProject, s.destinationBasedMapping) {
			continue
		}

		// Don't send AppProjects that have SkipSyncLabel=true
		if hasSkipSyncLabel(appProject.Labels) {
			continue
		}

		agentAppProject := appproject.AgentSpecificAppProject(appProject, agentName, s.destinationBasedMapping, types.AgentModeManaged)
		ev := s.events.AppProjectEvent(event.SpecUpdate, &agentAppProject)
		tracing.PopulateSpanFromObject(span, &appProject)
		tracing.InjectTraceContext(ctx, ev)
		sendQ.Add(ev)

		projectMap[string(appProject.Name)] = appProject
	}

	// Send all the Repositories and Credentials to the agent
	for _, secretType := range []string{common.LabelValueSecretTypeRepository, common.LabelValueSecretTypeRepoCreds} {
		repositories, err := s.repoManager.List(s.ctx, backend.RepositorySelector{
			Namespace: s.namespace,
			Labels: map[string]string{
				common.LabelKeySecretType: secretType,
			},
		})
		if err != nil {
			return fmt.Errorf("failed to list secrets of type %s: %w", secretType, err)
		}

		for _, repository := range repositories {
			projectNameBytes, ok := repository.Data["project"]
			if !ok {
				continue
			}

			projectName := string(projectNameBytes)
			project, ok := projectMap[projectName]
			if !ok {
				continue
			}

			if hasSkipSyncLabel(repository.Labels) || hasSkipSyncLabel(project.Labels) {
				continue
			}

			if !appproject.DoesAgentMatchWithProject(agentName, project, s.destinationBasedMapping) {
				continue
			}

			s.projectToRepos.Add(projectName, repository.Name)
			s.repoToAgents.Add(repository.Name, agentName)

			ev := s.events.RepositoryEvent(event.SpecUpdate, &repository)
			tracing.PopulateSpanFromObject(span, &repository)
			tracing.InjectTraceContext(ctx, ev)
			sendQ.Add(ev)
		}
	}

	// Send GPG keys ConfigMap to the agent (for managed agents only)
	gpgKeyCM, err := s.gpgKeyManager.Get(s.ctx, common.ArgoCDGPGKeysConfigMapName, s.namespace)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get GPG key ConfigMap: %w", err)
		}
	} else if !hasSkipSyncLabel(gpgKeyCM.Labels) {
		ev := s.events.GPGKeyEvent(event.SpecUpdate, gpgKeyCM)
		tracing.PopulateSpanFromObject(span, gpgKeyCM)
		tracing.InjectTraceContext(ctx, ev)
		sendQ.Add(ev)
	}

	return nil
}

func hasSkipSyncLabel(labels map[string]string) bool {
	if labels == nil {
		return false
	}

	if v, found := labels[config.SkipSyncLabel]; found && v == "true" {
		return true
	}
	return false
}

// Shutdown shuts down the server s. If no server is running, or shutting down
// results in an error, an error is returned.
func (s *Server) Shutdown() error {
	var err error

	// Shutdown HA components first
	if s.ha != nil {
		if err = s.ha.ShutdownHA(s.ctx); err != nil {
			log().WithError(err).Warn("HA shutdown encountered errors")
			// Continue with shutdown even if HA shutdown has errors
		}
	}

	if s.resourceProxy != nil {
		if err = s.resourceProxy.Stop(s.ctx); err != nil {
			return err
		}
	}

	if s.redisProxy != nil {
		if err = s.redisProxy.Stop(); err != nil {
			return err
		}
	}

	if err = s.clusterMgr.Stop(); err != nil {
		return err
	}

	log().Debugf("Shutdown requested")
	// Cancel server-wide context
	s.ctxCancel()

	if s.server != nil {
		if s.options.gracePeriod > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), s.options.gracePeriod)
			defer cancel()
			log().Infof("Server shutdown requested, allowing client connections to shut down for %v", s.options.gracePeriod)
			err = s.server.Shutdown(ctx)
		} else {
			log().Infof("Closing server")
			err = s.server.Close()
		}
		s.server = nil
	} else if s.grpcServer != nil {
		log().Infof("Shutting down server")
		s.grpcServer.Stop()
		s.grpcServer = nil
	} else {
		return fmt.Errorf("no server running")
	}
	return err
}

// loadTLSConfig will configure and return a tls.Config object that can be
// used by the server's listener. It will use options set in the server for
// configuring the returned object. Returns nil if insecurePlaintext mode is
// enabled (e.g., when running behind Istio).
func (s *Server) loadTLSConfig() (*tls.Config, error) {
	// Skip TLS configuration when running in plaintext mode (e.g., behind Istio)
	if s.options.insecurePlaintext {
		log().Warn("TLS disabled - running in plaintext mode for service mesh integration")
		return nil, nil
	}

	// When SPIRE is configured, use SPIRE SVID instead of TLS certificate and key
	if s.options.spireSource != nil {
		log().Infof("Using SPIRE for server TLS credentials")
		trustBundle, err := s.options.spireSource.TrustBundle()
		if err != nil {
			return nil, fmt.Errorf("failed to get SPIRE trust bundle for client verification: %w", err)
		}
		clientAuth := tls.VerifyClientCertIfGiven
		if s.options.requireClientCerts {
			log().Infof("SPIRE mTLS: requiring client certificates verified against SPIRE trust bundle")
			clientAuth = tls.RequireAndVerifyClientCert
		}
		tlsConfig := &tls.Config{
			GetCertificate:   s.options.spireSource.GetCertificate(),
			ClientAuth:       clientAuth,
			ClientCAs:        trustBundle,
			MinVersion:       s.options.tlsMinVersion,
			MaxVersion:       s.options.tlsMaxVersion,
			CipherSuites:     s.options.tlsCiphers,
			CurvePreferences: s.options.tlsCurvePreferences,
		}
		return tlsConfig, nil
	}

	var cert tls.Certificate
	var err error

	if s.options.tlsCertPath != "" && s.options.tlsKeyPath != "" {
		cert, err = tlsutil.TLSCertFromFile(s.options.tlsCertPath, s.options.tlsKeyPath, false)
	} else if s.options.tlsCert != nil && s.options.tlsKey != nil {
		cert, err = tlsutil.TLSCertFromX509(s.options.tlsCert, s.options.tlsKey)
	}
	if err != nil {
		return nil, fmt.Errorf("unable to load TLS config: %w", err)
	}

	tlsConfig := &tls.Config{
		Certificates:     []tls.Certificate{cert},
		MinVersion:       s.options.tlsMinVersion,
		MaxVersion:       s.options.tlsMaxVersion,
		CipherSuites:     s.options.tlsCiphers,
		CurvePreferences: s.options.tlsCurvePreferences,
	}

	// If the server is configured to require client certificates, set up the
	// TLS config accordingly. On verification, we store the common name of
	// the validated certificate in the server's context, so we can access it
	// later on.
	if s.options.requireClientCerts {
		log().Infof("This server will require TLS client certs as part of authentication")
		tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
		tlsConfig.ClientCAs = s.options.rootCa
	}

	// If hot reloading is enabled set the GetConfigForClient callback to load from the TLSSource
	if s.options.tlsHotReload {
		tlsConfig.GetConfigForClient = func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			cert, caPool := s.tlsSource.Load()

			tlsConfig := &tls.Config{
				Certificates: []tls.Certificate{cert},
				MinVersion:   s.options.tlsMinVersion,
				MaxVersion:   s.options.tlsMaxVersion,
				CipherSuites: s.options.tlsCiphers,
				NextProtos:   []string{"h2"},
			}

			if s.options.requireClientCerts {
				tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
				tlsConfig.ClientCAs = caPool
			}

			return tlsConfig, nil
		}
	}

	return tlsConfig, nil
}

func (s *Server) currentTLSConfig() *tls.Config {
	s.tlsConfigMu.RLock()
	defer s.tlsConfigMu.RUnlock()
	return s.tlsConfig
}

func (s *Server) ensureTLSConfig() (*tls.Config, error) {
	s.tlsConfigMu.RLock()
	if s.tlsConfig != nil || s.options.insecurePlaintext {
		tlsConfig := s.tlsConfig
		s.tlsConfigMu.RUnlock()
		return tlsConfig, nil
	}
	s.tlsConfigMu.RUnlock()

	s.tlsConfigMu.Lock()
	defer s.tlsConfigMu.Unlock()
	if s.tlsConfig != nil || s.options.insecurePlaintext {
		return s.tlsConfig, nil
	}

	tlsConfig, err := s.loadTLSConfig()
	if err != nil {
		return nil, err
	}
	s.tlsConfig = tlsConfig
	return tlsConfig, nil
}

// defaultAppFilterChain returns the default filter chain for server s to use
func (s *Server) defaultAppFilterChain() *filter.Chain[*v1alpha1.Application] {
	c := filter.NewFilterChain[*v1alpha1.Application]()
	// Admit based on namespace of the application
	c.AppendAdmitFilter(func(res *v1alpha1.Application) bool {
		namespaces := s.options.namespaces
		if s.destinationBasedMapping {
			namespaces = append([]string{s.namespace}, namespaces...)
		}
		return glob.MatchStringInList(namespaces, res.Namespace, glob.REGEXP)
	})
	// Ignore applications that have the skip sync label
	c.AppendAdmitFilter(func(res *v1alpha1.Application) bool {
		if v, ok := res.Labels[config.SkipSyncLabel]; ok && v == "true" {
			return false
		}
		return true
	})
	// In destination-based mapping mode, apps without a destination name
	// (e.g. in-cluster apps using destination.server) cannot be routed to
	// any agent, so filter them out.
	if s.options.destinationBasedMapping {
		c.AppendAdmitFilter(func(res *v1alpha1.Application) bool {
			name := res.Spec.Destination.Name
			return name != "" && name != "in-cluster"
		})
	}

	// Drop updates whose only change is to an annotation that is never
	// transferred, so that editing one does not fan an event out to the agent.
	//
	// Under HA it would lose data: a standby is brought up to date from these
	// same events, and the control plane holds the only copy of an annotation
	// that never reaches an agent. The agent's copy of the event is stripped
	// at the transport boundary anyway, so letting it through costs nothing.
	if len(s.options.haOptions) == 0 {
		c.AppendChangeFilter(s.annotationFilter.AppChangeFilter)
	}

	return c
}

// defaultAppFilterChain returns the default filter chain for server s to use
func (s *Server) defaultAppProjectFilterChain() *filter.Chain[*v1alpha1.AppProject] {
	c := filter.NewFilterChain[*v1alpha1.AppProject]()
	// Ignore AppProjects that have the skip sync label
	c.AppendAdmitFilter(func(appProj *v1alpha1.AppProject) bool {
		if v, ok := appProj.Labels[config.SkipSyncLabel]; ok && v == "true" {
			return false
		}
		return true
	})
	return c
}

// ListenerForE2EOnly returns the listener of Server s
func (s *Server) ListenerForE2EOnly() *Listener {
	return s.listener
}

// TokenIssuerForE2EOnly returns the token issuer of Server s
func (s *Server) TokenIssuerForE2EOnly() issuer.Issuer {
	return s.issuer
}

func log() *logrus.Entry {
	return logging.GetDefaultLogger().ModuleLogger("server")
}

func (s *Server) logGrpcEvent() *logrus.Entry {
	return logging.SelectLogger(s.options.grpcEventLogger).ModuleLogger("GrpcEvent")
}

func (s *Server) AuthMethodsForE2EOnly() *auth.Methods {
	return s.authMethods
}

func (s *Server) QueuesForE2EOnly() *queue.SendRecvQueues {
	return s.queues
}

func (s *Server) agentMode(namespace string) types.AgentMode {
	s.clientLock.RLock()
	defer s.clientLock.RUnlock()
	if mode, ok := s.namespaceMap[namespace]; ok {
		return mode
	}
	return types.AgentModeUnknown
}

func (s *Server) setAgentMode(namespace string, mode types.AgentMode) {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()
	s.namespaceMap[namespace] = mode
}

func (s *Server) agentNamespace(agentName string) string {
	s.clientLock.RLock()
	defer s.clientLock.RUnlock()
	return s.agentNamespaces[agentName]
}

func (s *Server) setAgentNamespace(agentName, namespace string) {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()
	s.agentNamespaces[agentName] = namespace
}

func (s *Server) healthzHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
}

// appProjectLockKey and applicationLockKey build the keys for
// Server.resourceLocks. Both take the resource in its principal-side identity;
// if the two paths ever derive different keys, the exclusion silently stops
// working, so the format is defined only here.
func appProjectLockKey(p *v1alpha1.AppProject) string {
	return "AppProject/" + p.Namespace + "/" + p.Name
}

func applicationLockKey(a *v1alpha1.Application) string {
	return "Application/" + a.Namespace + "/" + a.Name
}

func (s *Server) populateSourceCache(ctx context.Context) error {
	log().Infof("Recreating application spec cache from existing resources on cluster")
	appList, err := s.appManager.List(ctx, backend.ApplicationSelector{Namespaces: []string{s.namespace}})
	if err != nil {
		return err
	}

	for _, app := range appList {
		sourceUID, exists := app.Annotations[manager.SourceUIDAnnotation]
		if exists {
			s.sourceCache.Application.Set(k8stypes.UID(sourceUID), s.appManager.CacheState(&app))
		}
	}

	log().Infof("Recreating appProject spec cache from existing resources on cluster")
	appProjectList, err := s.projectManager.List(ctx, backend.AppProjectSelector{Namespace: s.namespace})
	if err != nil {
		return err
	}

	for _, appProject := range appProjectList {
		sourceUID, exists := appProject.Annotations[manager.SourceUIDAnnotation]
		if exists {
			s.sourceCache.AppProject.Set(k8stypes.UID(sourceUID), appProject.Spec)
		}
	}

	log().Infof("Recreating repository spec cache from existing resources on cluster")
	for _, secretType := range []string{common.LabelValueSecretTypeRepository, common.LabelValueSecretTypeRepoCreds} {
		repoList, err := s.repoManager.List(ctx, backend.RepositorySelector{
			Namespace: s.namespace,
			Labels: map[string]string{
				common.LabelKeySecretType: secretType,
			},
		})
		if err != nil {
			return err
		}

		for _, repo := range repoList {
			sourceUID, exists := repo.Annotations[manager.SourceUIDAnnotation]
			if exists {
				s.sourceCache.Repository.Set(k8stypes.UID(sourceUID), repo.Data)
			}
		}
	}

	log().Infof("Source cache populated successfully")
	return nil
}

// HAComponents returns the HA components, or nil if HA is not configured
func (s *Server) HAComponents() *HAComponents {
	return s.ha
}

// IsActive returns true if this principal is currently active (or if HA is not configured)
func (s *Server) IsActive() bool {
	if s.ha == nil {
		return true
	}
	return s.ha.IsActive()
}

// ShouldAcceptAgents returns true if this principal should accept agent connections
func (s *Server) ShouldAcceptAgents() bool {
	if s.ha == nil {
		return true
	}
	return s.ha.ShouldAcceptAgents()
}

// GetHAStatus returns the current HA status, or nil if HA is not configured
func (s *Server) GetHAStatus() *HAStatus {
	if s.ha == nil {
		return nil
	}
	return s.ha.GetHAStatus()
}

// cleanupAgentState removes all principal-side state for an agent whose cluster
// secret has been deleted.
func (s *Server) cleanupAgentState(agentName string) {
	logCtx := log().WithField("agent", agentName).WithField("component", "AgentCleanup")
	logCtx.Info("Cleaning up agent state after cluster secret deletion")

	// Disconnect the agent if it is still streaming
	if s.eventStreamSrv != nil {
		if s.eventStreamSrv.DisconnectAgent(agentName) {
			logCtx.Info("Disconnected active agent stream")
		}
	}

	// Delete the queue pair
	if s.queues.HasQueuePair(agentName) {
		if err := s.queues.Delete(agentName, true); err != nil {
			logCtx.WithError(err).Error("Failed to delete queue pair")
		}
	}

	// Remove event writer
	s.eventWriters.Remove(agentName)

	// Remove from namespaceMap and agentNamespaces
	s.clientLock.Lock()
	delete(s.namespaceMap, agentName)
	delete(s.agentNamespaces, agentName)
	s.clientLock.Unlock()

	// Remove tracked resources
	s.resources.RemoveAgent(agentName)

	// Remove resync status
	s.resyncStatus.remove(agentName)

	// Clean up routing maps
	// For destination-based mapping: remove all appToAgent entries pointing to this agent
	if s.destinationBasedMapping && s.appToAgent != nil {
		s.appToAgent.DeleteByValue(agentName, func(a, b string) bool { return a == b })
	}
	// Remove agent from repo-to-agents mapping (agent could be a value in any repo key)
	s.repoToAgents.DeleteFromAll(agentName)

	// Delete per-agent metric series to stop cardinality growth
	if s.metrics != nil {
		agentLabel := prometheus.Labels{"agent_name": agentName}
		s.metrics.AgentConnectionCount.DeletePartialMatch(agentLabel)
		s.metrics.ResourceProxyRequests.DeletePartialMatch(agentLabel)
		s.metrics.ResourceProxyErrors.DeletePartialMatch(agentLabel)
		s.metrics.RedisProxyRequests.DeletePartialMatch(agentLabel)
		s.metrics.RedisProxyErrors.DeletePartialMatch(agentLabel)
		s.metrics.EventProcessingTime.DeletePartialMatch(agentLabel)
		s.metrics.EventWriterSendErrors.DeletePartialMatch(agentLabel)
		s.metrics.EventWriterEventsDiscarded.DeletePartialMatch(agentLabel)
	}

	logCtx.Info("Agent state cleanup complete")
}

// resyncAppsForAgent reconciles all the applications for a given agent
// This is called when a cluster secret is created and all applications for the agent are resynced.
func (s *Server) resyncAppsForAgent(agentName string) {
	logCtx := log().WithField("agent", agentName).WithField("component", "AgentResync")
	logCtx.Info("Resyncing applications after cluster secret creation")

	var selector backend.ApplicationSelector
	if s.destinationBasedMapping {
		// In destination-based mapping, apps can live in any namespace.
		selector = backend.ApplicationSelector{}
	} else {
		// In namespace-based mapping, the agent name is the namespace.
		selector = backend.ApplicationSelector{Namespaces: []string{agentName}}
	}

	appList, err := s.appManager.List(s.ctx, selector)
	if err != nil {
		logCtx.WithError(err).Error("Failed to list applications for resync")
		return
	}

	count := 0
	for _, app := range appList {
		if s.getAgentNameForApp(&app) == agentName {
			s.newAppCallback(&app)
			count++
		}
	}

	logCtx.Infof("Resynced %d applications for agent", count)
}

func (s *Server) isAgentConnected(agentName string) bool {
	if s.eventStreamSrv == nil {
		return false
	}
	return s.eventStreamSrv.IsAgentConnected(agentName)
}
