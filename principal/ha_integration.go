// Copyright 2026 The argocd-agent Authors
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
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/argoproj-labs/argocd-agent/internal/backend"
	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/event/targets"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/internal/tlsutil"
	"github.com/argoproj-labs/argocd-agent/pkg/api/grpc/haadminapi"
	"github.com/argoproj-labs/argocd-agent/pkg/api/grpc/replicationapi"
	"github.com/argoproj-labs/argocd-agent/pkg/ha"
	"github.com/argoproj-labs/argocd-agent/pkg/replication"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj-labs/argocd-agent/principal/apis/haadmin"
	replicationserver "github.com/argoproj-labs/argocd-agent/principal/apis/replication"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// HAComponents holds all HA-related components for the principal server
type HAComponents struct {
	// Controller manages HA state machine
	Controller *ha.Controller

	// ReplicationForwarder forwards events to replica principals
	ReplicationForwarder *replication.Forwarder

	// ReplicationServer is the gRPC server for replication
	ReplicationServer *replicationserver.Server

	// HAAdminServer handles operator promote/demote/status RPCs
	HAAdminServer *haadmin.Server

	// adminGRPCServer is the localhost-only gRPC server for HAAdmin
	adminGRPCServer *grpc.Server

	// tlsConfigProvider returns the main server's TLS config for the admin endpoint
	tlsConfigProvider func() (*tls.Config, error)

	// ReplicationClient connects to the primary when in replica mode
	ReplicationClient *replication.Client

	// stateProvider provides agent state to the replication server
	stateProvider *serverStateProvider

	// clientMu protects replication client lifecycle
	clientMu sync.Mutex
	// clientCtx is the context for the running replication client
	clientCtx context.Context
	// clientCancelFn cancels the replication client context
	clientCancelFn context.CancelFunc

	// forwarderMu protects forwarder lifecycle
	forwarderMu sync.Mutex
	// forwarderCtx is the context for the running forwarder
	forwarderCtx context.Context
	// forwarderCancelFn cancels the forwarder context
	forwarderCancelFn context.CancelFunc
}

// serverStateProvider implements replicationserver.AgentStateProvider
// using the principal server's internal state
type serverStateProvider struct {
	server *Server
}

// GetAllAgentNames returns the names of all known agents.
// Merges agents from namespaceMap (connected agents) and resources
// (agents with tracked resources from informer callbacks on startup).
func (p *serverStateProvider) GetAllAgentNames() []string {
	seen := make(map[string]bool)

	p.server.clientLock.RLock()
	for name := range p.server.namespaceMap {
		seen[name] = true
	}
	p.server.clientLock.RUnlock()

	for _, name := range p.server.resources.Names() {
		seen[name] = true
	}

	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	return names
}

// GetAgentMode returns the mode of an agent ("autonomous" or "managed")
func (p *serverStateProvider) GetAgentMode(agentName string) string {
	mode := p.server.agentMode(agentName)
	return mode.String()
}

// IsAgentConnected returns whether an agent is currently connected
func (p *serverStateProvider) IsAgentConnected(agentName string) bool {
	return p.server.isAgentConnected(agentName)
}

// GetAgentResources returns the resources managed by an agent
func (p *serverStateProvider) GetAgentResources(agentName string) []replicationserver.ResourceInfo {
	res := p.server.resources.Get(agentName)
	if res == nil {
		return nil
	}

	resourceKeys := res.GetAll()
	resources := make([]replicationserver.ResourceInfo, 0, len(resourceKeys))
	for _, key := range resourceKeys {
		info := replicationserver.ResourceInfo{
			Name:      key.Name,
			Namespace: key.Namespace,
			Kind:      key.Kind,
			UID:       key.UID,
		}
		data, err := p.serializeResource(key)
		if err != nil {
			log().WithField("resource", key.String()).WithError(err).Warn("HA: skipping resource serialization")
		} else {
			info.Data = data
		}
		resources = append(resources, info)
	}

	return resources
}

// GetPrincipalResources returns principal-scoped resources (ApplicationSets, cluster secrets) for snapshot.
func (p *serverStateProvider) GetPrincipalResources() []replicationserver.ResourceInfo {
	ctx := p.server.ctx
	result := make([]replicationserver.ResourceInfo, 0)
	if p.server.appSetManager != nil {
		appSets, err := p.server.appSetManager.List(ctx, backend.ApplicationSetSelector{
			Namespaces: []string{p.server.namespace},
		})
		if err != nil {
			log().WithError(err).Warn("HA: failed to list ApplicationSets for snapshot")
		} else {
			for i := range appSets {
				as := &appSets[i]
				data, err := json.Marshal(as)
				if err != nil {
					log().WithField("applicationset", as.Name).WithError(err).Warn("HA: skipping ApplicationSet serialization")
					continue
				}
				result = append(result, replicationserver.ResourceInfo{
					Name:      as.Name,
					Namespace: as.Namespace,
					Kind:      "ApplicationSet",
					UID:       string(as.UID),
					Data:      data,
				})
			}
		}
	}
	if p.server.clusterMgr != nil {
		clusterSecrets, err := p.server.clusterMgr.GetClusterSecrets(ctx)
		if err != nil {
			log().WithError(err).Warn("HA: failed to list cluster secrets for snapshot")
		} else {
			for _, secret := range clusterSecrets {
				data, err := json.Marshal(secret)
				if err != nil {
					log().WithField("secret", secret.Name).WithError(err).Warn("HA: skipping cluster secret serialization")
					continue
				}
				result = append(result, replicationserver.ResourceInfo{
					Name:      secret.Name,
					Namespace: secret.Namespace,
					Kind:      "ClusterSecret",
					UID:       string(secret.UID),
					Data:      data,
				})
			}
		}
	}
	return result
}

func (p *serverStateProvider) ConfirmMissingResources(agentName string, candidates []replicationserver.ResourceInfo) []replicationserver.MissingResourceConfirmation {
	confirmations := make([]replicationserver.MissingResourceConfirmation, 0, len(candidates))
	for _, candidate := range candidates {
		key := resources.ResourceKey{
			Name:      candidate.Name,
			Namespace: candidate.Namespace,
			Kind:      candidate.Kind,
			UID:       candidate.UID,
		}
		resource, err := p.currentResourceInfo(key)
		switch {
		case err == nil && len(resource.Data) > 0:
			confirmations = append(confirmations, replicationserver.MissingResourceConfirmation{
				Resource: resource,
				Status:   replicationserver.MissingResourceStatusExists,
			})
		case err == nil:
			confirmations = append(confirmations, replicationserver.MissingResourceConfirmation{
				Resource: resource,
				Status:   replicationserver.MissingResourceStatusUnknown,
				Reason:   "resource could not be serialized",
			})
		case k8serrors.IsNotFound(err):
			confirmations = append(confirmations, replicationserver.MissingResourceConfirmation{
				Resource: resource,
				Status:   replicationserver.MissingResourceStatusDeleted,
			})
		default:
			confirmations = append(confirmations, replicationserver.MissingResourceConfirmation{
				Resource: resource,
				Status:   replicationserver.MissingResourceStatusUnknown,
				Reason:   err.Error(),
			})
		}
	}
	log().WithField("agent", agentName).WithField("resources", len(confirmations)).Debug("HA: confirmed missing resources")
	return confirmations
}

func (p *serverStateProvider) serializeResource(key resources.ResourceKey) ([]byte, error) {
	info, err := p.currentResourceInfo(key)
	return info.Data, err
}

func (p *serverStateProvider) currentResourceInfo(key resources.ResourceKey) (replicationserver.ResourceInfo, error) {
	ctx := p.server.ctx
	resource := replicationserver.ResourceInfo{
		Name:      key.Name,
		Namespace: key.Namespace,
		Kind:      key.Kind,
		UID:       key.UID,
	}
	switch key.Kind {
	case "Application":
		if p.server.appManager == nil {
			return resource, nil
		}
		app, err := p.server.appManager.Get(ctx, key.Name, key.Namespace)
		if err != nil {
			return resource, err
		}
		data, err := json.Marshal(app)
		return replicationserver.ResourceInfo{Name: app.Name, Namespace: app.Namespace, Kind: key.Kind, UID: string(app.UID), Data: data}, err
	case "AppProject":
		if p.server.projectManager == nil {
			return resource, nil
		}
		proj, err := p.server.projectManager.Get(ctx, key.Name, key.Namespace)
		if err != nil {
			return resource, err
		}
		data, err := json.Marshal(proj)
		return replicationserver.ResourceInfo{Name: proj.Name, Namespace: proj.Namespace, Kind: key.Kind, UID: string(proj.UID), Data: data}, err
	case "ApplicationSet":
		if p.server.appSetManager == nil {
			return resource, nil
		}
		appSet, err := p.server.appSetManager.Get(ctx, key.Name, key.Namespace)
		if err != nil {
			return resource, err
		}
		data, err := json.Marshal(appSet)
		return replicationserver.ResourceInfo{Name: appSet.Name, Namespace: appSet.Namespace, Kind: key.Kind, UID: string(appSet.UID), Data: data}, err
	case "Repository":
		if p.server.repoManager == nil {
			return resource, nil
		}
		repo, err := p.server.repoManager.Get(ctx, key.Name, key.Namespace)
		if err != nil {
			return resource, err
		}
		data, err := json.Marshal(repo)
		return replicationserver.ResourceInfo{Name: repo.Name, Namespace: repo.Namespace, Kind: key.Kind, UID: string(repo.UID), Data: data}, err
	default:
		return resource, nil
	}
}

// NewHAComponents creates and initializes HA components for the server.
// The replication service is registered on the main gRPC server (no separate
// port/listener). Auth for replication RPCs is handled by the main server's
// interceptors which delegate to authenticateReplication.
func NewHAComponents(ctx context.Context, server *Server, haOpts ...ha.Option) (*HAComponents, error) {
	components := &HAComponents{
		stateProvider: &serverStateProvider{server: server},
	}

	components.ReplicationForwarder = replication.NewForwarder()

	controller, err := ha.NewController(ctx, haOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create HA controller: %w", err)
	}
	components.Controller = controller

	haOptions := controller.Options()

	// When TLS is enabled, replication to a peer requires a dedicated client certificate.
	plaintext := server.options != nil && server.options.insecurePlaintext
	if haOptions.Enabled && haOptions.PeerAddress != "" && !plaintext {
		if haOptions.PeerClientCertPath == "" || haOptions.PeerClientKeyPath == "" {
			return nil, fmt.Errorf("HA replication requires --ha-peer-tls-cert and --ha-peer-tls-key when TLS is enabled")
		}
		if _, err := tlsutil.TLSCertFromFile(haOptions.PeerClientCertPath, haOptions.PeerClientKeyPath, false); err != nil {
			return nil, fmt.Errorf("could not load HA peer client certificate: %w", err)
		}
	}

	// Replication server — no TLS/auth options; the main gRPC server handles that
	components.ReplicationServer = replicationserver.NewServer(
		components.ReplicationForwarder,
		components.stateProvider,
		replicationserver.WithInitialAckTimeout(haOptions.ReplicationInitialAckTimeout),
	)

	components.HAAdminServer = haadmin.NewServer(controller, &haStatusProvider{components: components, server: server})

	if server.options != nil && !server.options.insecurePlaintext {
		components.tlsConfigProvider = server.ensureTLSConfig
	}

	// Create the replication client — connects to the peer's main gRPC port
	if haOptions.Enabled && haOptions.PeerAddress != "" {
		clientOpts := []replication.ClientOption{
			replication.WithPrimaryAddress(haOptions.PeerAddress),
			replication.WithReconnectBackoff(
				haOptions.ReconnectBackoffInitial,
				haOptions.ReconnectBackoffMax,
				haOptions.ReconnectBackoffFactor,
			),
			replication.WithOnConnected(func() {
				log().Info("HA: Replication stream connected to primary")
				controller.OnReplicationConnected()
			}),
			replication.WithOnDisconnected(func() {
				log().Warn("HA: Replication stream disconnected from primary")
				controller.OnReplicationDisconnected()
			}),
			replication.WithOnSyncComplete(func() {
				log().Info("HA: Initial sync from primary complete")
				controller.OnSyncComplete()
			}),
			replication.WithSnapshotHandler(components.handleSnapshot),
			replication.WithEventHandler(components.handleReplicatedEvent),
		}

		if server.options != nil {
			clientOpts = append(clientOpts,
				replication.WithMaxGRPCMessageByteSize(server.options.maxGRPCMessageSize))
		}

		if server.options != nil && server.options.insecurePlaintext {
			clientOpts = append(clientOpts, replication.WithInsecure())
		} else {
			// HA components are built before listener startup, so initialize TLS lazily.
			clientOpts = append(clientOpts, replication.WithTLSConfigFunc(func() *tls.Config {
				serverTLSConfig, err := server.ensureTLSConfig()
				if err != nil {
					log().WithError(err).Warn("HA: failed to load TLS config for replication client")
					return nil
				}
				return replicationClientTLSConfig(serverTLSConfig, haOptions)
			}))
		}

		components.ReplicationClient = replication.NewClient(ctx, clientOpts...)
	}

	controller.SetOnStateChange(func(from, to ha.State) {
		log().WithField("from", from).WithField("to", to).Info("HA state changed")
	})

	controller.SetOnBecomeActive(func(ctx context.Context) {
		log().Info("HA: This principal has become ACTIVE")
		components.stopReplicationClient()
		components.startForwarder(ctx)
		if err := server.populateSourceCache(ctx); err != nil {
			log().WithError(err).Error("HA: Failed to populate source cache on promotion")
		}
	})

	controller.SetOnBecomeReplica(func(ctx context.Context) {
		log().Info("HA: This principal has become REPLICA")
		if server.eventStreamSrv != nil {
			server.eventStreamSrv.DisconnectAll()
		}
		components.stopForwarder()
		components.startReplicationClient(ctx)
	})

	return components, nil
}

// replicationClientTLSConfig builds the TLS config a replica principal uses to
// connect to its peer for replication.
func replicationClientTLSConfig(serverTLSConfig *tls.Config, haOptions *ha.Options) *tls.Config {
	if serverTLSConfig == nil {
		return nil
	}
	if haOptions == nil || haOptions.PeerClientCertPath == "" || haOptions.PeerClientKeyPath == "" {
		log().Error("HA: replication requires a dedicated client certificate; " +
			"configure --ha-peer-tls-cert and --ha-peer-tls-key")
		return nil
	}
	cert, err := tlsutil.TLSCertFromFile(haOptions.PeerClientCertPath, haOptions.PeerClientKeyPath, false)
	if err != nil {
		log().WithError(err).Error("HA: failed to load replication client certificate")
		return nil
	}
	return &tls.Config{
		Certificates:     []tls.Certificate{cert},
		RootCAs:          serverTLSConfig.ClientCAs,
		MinVersion:       serverTLSConfig.MinVersion,
		MaxVersion:       serverTLSConfig.MaxVersion,
		CipherSuites:     serverTLSConfig.CipherSuites,
		CurvePreferences: serverTLSConfig.CurvePreferences,
	}
}

// buildAdminGRPCServer creates the admin gRPC server.
// The returned bool indicates whether TLS is active on the admin endpoint.
func (h *HAComponents) buildAdminGRPCServer() (*grpc.Server, bool, error) {
	haOptions := h.Controller.Options()
	var serverOpts []grpc.ServerOption

	adminTLS, err := h.loadAdminTLSConfig(haOptions)
	if err != nil {
		return nil, false, err
	}
	if adminTLS != nil {
		serverOpts = append(serverOpts, grpc.Creds(credentials.NewTLS(adminTLS)))
		interceptor := haAdminAuthInterceptor(haOptions.AdminAuthRegex, haOptions.AdminAuthSource)
		serverOpts = append(serverOpts, grpc.ChainUnaryInterceptor(interceptor))
	} else {
		log().Warn("HA admin server running without authentication - access restricted to localhost")
	}

	return grpc.NewServer(serverOpts...), adminTLS != nil, nil
}

// loadAdminTLSConfig builds the TLS config for the admin endpoint.
// If --ha-admin-tls-cert/key/ca are set, it uses those (independent config).
// Otherwise it inherits from the main gRPC server's TLS config.
func (h *HAComponents) loadAdminTLSConfig(haOptions *ha.Options) (*tls.Config, error) {
	if haOptions.AdminTLSCertPath != "" {
		return h.loadHAAdminTLS(haOptions)
	}
	if h.tlsConfigProvider == nil {
		return nil, nil
	}
	serverTLSConfig, err := h.tlsConfigProvider()
	if err != nil {
		return nil, fmt.Errorf("failed to load TLS config: %w", err)
	}
	if serverTLSConfig == nil {
		return nil, nil
	}
	if len(serverTLSConfig.Certificates) == 0 && serverTLSConfig.GetCertificate != nil {
		return nil, fmt.Errorf("main server uses dynamic certificates (e.g. SPIRE); configure --ha-admin-tls-cert, --ha-admin-tls-key, and --ha-admin-ca for the HA admin endpoint")
	}
	return &tls.Config{
		Certificates:     serverTLSConfig.Certificates,
		MinVersion:       serverTLSConfig.MinVersion,
		MaxVersion:       serverTLSConfig.MaxVersion,
		CipherSuites:     serverTLSConfig.CipherSuites,
		CurvePreferences: serverTLSConfig.CurvePreferences,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		ClientCAs:        serverTLSConfig.ClientCAs,
	}, nil
}

func (h *HAComponents) loadHAAdminTLS(haOptions *ha.Options) (*tls.Config, error) {
	cert, err := tlsutil.TLSCertFromFile(haOptions.AdminTLSCertPath, haOptions.AdminTLSKeyPath, false)
	if err != nil {
		return nil, fmt.Errorf("failed to load HA admin TLS cert: %w", err)
	}
	caPool, err := tlsutil.X509CertPoolFromFile(haOptions.AdminCAPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load HA admin CA: %w", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    caPool,
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// haAdminAuthInterceptor returns a gRPC unary interceptor that authorizes
// HA admin callers by matching their client certificate identity against
// the configured regex. When regex is nil, all calls are rejected to keep it secure by default.
func haAdminAuthInterceptor(regex *regexp.Regexp, source string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if regex == nil {
			return nil, status.Error(codes.PermissionDenied, "ha-admin-auth not configured; all admin calls are denied")
		}
		identity, err := matchAdminClientIdentity(ctx, regex, source)
		if err != nil {
			return nil, err
		}
		log().WithField("identity", identity).Debug("HA admin: authorized client")
		return handler(ctx, req)
	}
}

// matchAdminClientIdentity extracts the client certificate from the gRPC
// context and matches it against the regex based on the configured source.
func matchAdminClientIdentity(ctx context.Context, regex *regexp.Regexp, source string) (string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "", status.Error(codes.Unauthenticated, "no peer info in context")
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return "", status.Error(codes.Unauthenticated, "connection has no TLS credentials")
	}
	if len(tlsInfo.State.VerifiedChains) == 0 {
		return "", status.Error(codes.Unauthenticated, "no verified client certificate")
	}

	cert := tlsInfo.State.VerifiedChains[0][0]

	if source == "uri" {
		if len(cert.URIs) == 0 {
			return "", status.Error(codes.Unauthenticated, "no URI SANs in client certificate")
		}
		for _, uri := range cert.URIs {
			if regex.MatchString(uri.String()) {
				return uri.String(), nil
			}
		}
		return "", status.Errorf(codes.PermissionDenied, "no URI SAN matched ha-admin-auth pattern")
	}

	subject := cert.Subject.String()
	if !regex.MatchString(subject) {
		return "", status.Errorf(codes.PermissionDenied, "client identity %q does not match ha-admin-auth pattern", subject)
	}
	return subject, nil
}

// StartHA starts the HA components.
// The replication gRPC service is already registered on the main server
// (see registerGrpcServices), so we only start the admin server and
// state-dependent components here.
func (h *HAComponents) StartHA(ctx context.Context) error {
	if h == nil {
		return nil
	}

	if err := h.Controller.Start(); err != nil {
		return fmt.Errorf("failed to start HA controller: %w", err)
	}

	initialState := h.Controller.State()
	log().WithField("initial_state", initialState).Info("HA: Starting components based on initial state")

	haOptions := h.Controller.Options()

	// Build and start the admin gRPC server for HAAdmin (status/promote/demote).
	adminServer, adminTLSActive, err := h.buildAdminGRPCServer()
	if err != nil {
		return fmt.Errorf("failed to build admin gRPC server: %w", err)
	}
	h.adminGRPCServer = adminServer
	haadminapi.RegisterHAAdminServer(h.adminGRPCServer, h.HAAdminServer)

	adminHost := "127.0.0.1"
	if adminTLSActive {
		adminHost = "0.0.0.0"
	}
	adminAddr := fmt.Sprintf("%s:%d", adminHost, haOptions.AdminPort)
	adminListener, err := net.Listen("tcp", adminAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on admin port %s: %w", adminAddr, err)
	}
	log().WithField("addr", adminAddr).Info("Starting HA admin gRPC server")
	go func() {
		if err := h.adminGRPCServer.Serve(adminListener); err != nil {
			log().WithError(err).Error("HA admin gRPC server error")
		}
	}()

	switch initialState {
	case ha.StateActive:
		h.startForwarder(ctx)
	case ha.StateReplicating, ha.StateSyncing:
		h.startReplicationClient(ctx)
	case ha.StateDisconnected:
		h.startReplicationClient(ctx)
	case ha.StateRecovering:
		log().Info("HA: Still recovering, components will start on state transition")
	}

	log().Info("HA components started")
	return nil
}

// ShutdownHA gracefully shuts down HA components.
// The main gRPC server handles the replication service shutdown;
// we only need to disconnect replicas and stop auxiliary components.
func (h *HAComponents) ShutdownHA(ctx context.Context) error {
	if h == nil {
		return nil
	}

	var errs []error

	if err := h.Controller.Shutdown(); err != nil {
		errs = append(errs, fmt.Errorf("HA controller shutdown error: %w", err))
	}

	// Disconnect all replica streams (main gRPC server will stop the transport)
	if h.ReplicationServer != nil {
		h.ReplicationServer.DisconnectAllReplicas()
	}

	if h.adminGRPCServer != nil {
		h.adminGRPCServer.GracefulStop()
	}

	h.stopForwarder()

	h.stopReplicationClient()
	if h.ReplicationClient != nil {
		if err := h.ReplicationClient.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("replication client stop error: %w", err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("HA shutdown errors: %v", errs)
	}

	log().Info("HA components shut down")
	return nil
}

// startReplicationClient starts the replication client to receive events from the primary
func (h *HAComponents) startReplicationClient(ctx context.Context) {
	if h == nil || h.ReplicationClient == nil {
		log().Warn("HA: Replication client not configured, cannot start")
		return
	}

	h.clientMu.Lock()
	defer h.clientMu.Unlock()

	// If already running, don't start again
	if h.clientCtx != nil {
		log().Debug("HA: Replication client already running")
		return
	}

	// Create a cancellable context for this client session
	h.clientCtx, h.clientCancelFn = context.WithCancel(ctx)

	// Capture context for goroutine to avoid race condition
	clientCtx := h.clientCtx

	go func() {
		log().Info("HA: Starting replication client")
		if err := h.ReplicationClient.Run(clientCtx); err != nil {
			if clientCtx.Err() == nil {
				// Only log if not cancelled
				log().WithError(err).Error("HA: Replication client stopped with error")
			}
		}
		log().Info("HA: Replication client stopped")
	}()
}

// stopReplicationClient stops the replication client
func (h *HAComponents) stopReplicationClient() {
	if h == nil {
		return
	}

	h.clientMu.Lock()
	defer h.clientMu.Unlock()

	if h.clientCancelFn != nil {
		log().Info("HA: Stopping replication client")
		h.clientCancelFn()
		h.clientCancelFn = nil
		h.clientCtx = nil
	}

	// Also disconnect the underlying connection
	if h.ReplicationClient != nil {
		if err := h.ReplicationClient.Disconnect(); err != nil {
			log().WithError(err).Warn("HA: Error disconnecting replication client")
		}
	}
}

// startForwarder starts the replication forwarder to send events to replicas
func (h *HAComponents) startForwarder(ctx context.Context) {
	if h == nil || h.ReplicationForwarder == nil {
		return
	}

	h.forwarderMu.Lock()
	defer h.forwarderMu.Unlock()

	// If already running, don't start again
	if h.forwarderCtx != nil {
		log().Debug("HA: Replication forwarder already running")
		return
	}

	// Create a cancellable context for the forwarder
	h.forwarderCtx, h.forwarderCancelFn = context.WithCancel(ctx)

	// Capture context for goroutine to avoid race condition
	forwarderCtx := h.forwarderCtx

	go func() {
		log().Info("HA: Starting replication forwarder")
		h.ReplicationForwarder.Run(forwarderCtx)
		log().Info("HA: Replication forwarder stopped")
	}()
}

// stopForwarder stops the replication forwarder
func (h *HAComponents) stopForwarder() {
	if h == nil {
		return
	}

	h.forwarderMu.Lock()
	defer h.forwarderMu.Unlock()

	if h.forwarderCancelFn != nil {
		log().Info("HA: Stopping replication forwarder")
		h.forwarderCancelFn()
		h.forwarderCancelFn = nil
		h.forwarderCtx = nil
	}
}

// handleReplicatedEvent processes events received from the primary.
// Updates local resource tracking so the replica is ready upon promotion.
func (h *HAComponents) handleReplicatedEvent(ev *replication.ReplicatedEvent) error {
	if h == nil || ev == nil || ev.Event == nil {
		return nil
	}

	ce := ev.Event.CloudEvent()
	if ce == nil {
		return nil
	}

	target := event.Target(ce)
	evType := event.EventType(ce.Type())
	server := h.stateProvider.server

	log().WithFields(map[string]any{
		"agent":    ev.AgentName,
		"target":   target,
		"type":     evType,
		"sequence": ev.SequenceNum,
	}).Debug("HA: Replaying event")

	ctx := server.ctx

	switch target {
	case targets.Application:
		app, err := ev.Event.Application()
		if err != nil {
			return fmt.Errorf("failed to decode application from replicated event: %w", err)
		}
		key := resources.NewResourceKeyFromApp(app)
		switch evType {
		case event.Create, event.SpecUpdate, event.TerminateOperation:
			h.remapAppSetOwnerRefs(ctx, app)
			merge := h.mergeInboundAnnotations(ev.Direction, app)
			if _, err := server.appManager.Upsert(ctx, app, merge); err != nil {
				h.recordResourceError("Application", "upsert")
				log().WithField("app", app.QualifiedName()).WithError(err).Warn("HA: failed to upsert application from replicated event")
			}
			server.resources.Add(ev.AgentName, key)
		case event.StatusUpdate:
			// Use UpdateStatus (status-only patch) rather than Upsert (full replace).
			// Upsert overwrites .spec, which causes ArgoCD to see spurious spec changes
			// and oscillate between Synced and OutOfSync on the replica cluster.
			h.remapAppSetOwnerRefs(ctx, app)
			if _, err := server.appManager.UpdateStatus(ctx, ev.AgentName, app); err != nil {
				h.recordResourceError("Application", "status_update")
				log().WithField("app", app.QualifiedName()).WithError(err).Warn("HA: failed to update application status from replicated event")
			}
			server.resources.Add(ev.AgentName, key)
		case event.Delete:
			if err := server.appManager.Delete(ctx, app.Namespace, app, nil); err != nil && !k8serrors.IsNotFound(err) {
				h.recordResourceError("Application", "delete")
				log().WithField("app", app.QualifiedName()).WithError(err).Warn("HA: failed to delete application from replicated event")
			}
			server.resources.Remove(ev.AgentName, key)
		}

	case targets.AppProject:
		proj, err := ev.Event.AppProject()
		if err != nil {
			return fmt.Errorf("failed to decode appproject from replicated event: %w", err)
		}
		key := resources.NewResourceKeyFromAppProject(proj)
		switch evType {
		case event.Create, event.SpecUpdate, event.StatusUpdate:
			if _, err := server.projectManager.Upsert(ctx, proj); err != nil {
				h.recordResourceError("AppProject", "upsert")
				log().WithField("project", proj.Name).WithError(err).Warn("HA: failed to upsert appproject from replicated event")
			}
			server.resources.Add(ev.AgentName, key)
		case event.Delete:
			if err := server.projectManager.Delete(ctx, proj, nil); err != nil && !k8serrors.IsNotFound(err) {
				h.recordResourceError("AppProject", "delete")
				log().WithField("project", proj.Name).WithError(err).Warn("HA: failed to delete appproject from replicated event")
			}
			server.resources.Remove(ev.AgentName, key)
		}

	case targets.ApplicationSet:
		appSet, err := ev.Event.ApplicationSet()
		if err != nil {
			return fmt.Errorf("failed to decode applicationset from replicated event: %w", err)
		}
		switch evType {
		case event.Create, event.SpecUpdate:
			if _, err := server.appSetManager.Upsert(ctx, appSet); err != nil {
				h.recordResourceError("ApplicationSet", "upsert")
				log().WithField("applicationset", appSet.Name).WithError(err).Warn("HA: failed to upsert applicationset from replicated event")
			}
		case event.Delete:
			if err := server.appSetManager.Delete(ctx, appSet.Namespace, appSet, nil); err != nil && !k8serrors.IsNotFound(err) {
				h.recordResourceError("ApplicationSet", "delete")
				log().WithField("applicationset", appSet.Name).WithError(err).Warn("HA: failed to delete applicationset from replicated event")
			}
		}

	case targets.Repository:
		repo, err := ev.Event.Repository()
		if err != nil {
			return fmt.Errorf("failed to decode repository from replicated event: %w", err)
		}
		key := resources.NewResourceKeyFromRepository(repo)
		switch evType {
		case event.Create, event.SpecUpdate:
			if _, err := server.repoManager.Create(ctx, repo, true); err != nil {
				if k8serrors.IsAlreadyExists(err) {
					if _, err := server.repoManager.UpdateManagedRepository(ctx, repo); err != nil {
						h.recordResourceError("Repository", "update")
						log().WithField("repository", repo.Name).WithError(err).Warn("HA: failed to update repository from replicated event")
					}
				} else {
					h.recordResourceError("Repository", "create")
					log().WithField("repository", repo.Name).WithError(err).Warn("HA: failed to create repository from replicated event")
				}
			}
			server.resources.Add(ev.AgentName, key)
		case event.Delete:
			if err := server.repoManager.Delete(ctx, repo.Name, repo.Namespace, nil); err != nil && !k8serrors.IsNotFound(err) {
				h.recordResourceError("Repository", "delete")
				log().WithField("repository", repo.Name).WithError(err).Warn("HA: failed to delete repository from replicated event")
			}
			server.resources.Remove(ev.AgentName, key)
		}
	}

	return nil
}

// handleSnapshot applies a snapshot received from the primary.
// This is called during initial sync to establish baseline state.
func (h *HAComponents) handleSnapshot(snapshot *replicationapi.ReplicationSnapshot) error {
	if h == nil || snapshot == nil {
		return nil
	}

	server := h.stateProvider.server

	log().WithFields(map[string]any{
		"agents":              len(snapshot.Agents),
		"principal_resources": len(snapshot.PrincipalResources),
		"last_sequence":       snapshot.LastSequenceNum,
	}).Info("HA: Applying snapshot from primary")

	// Process principal resources first (ApplicationSets) so apps can reference them
	for _, res := range snapshot.PrincipalResources {
		if err := h.upsertResourceFromSnapshot(server.ctx, server, res); err != nil {
			log().WithField("resource", res.Kind+"/"+res.Name).WithError(err).Warn("HA: failed to upsert principal resource from snapshot")
		}
	}
	h.confirmMissingSnapshotAppSets(server.ctx, server, snapshot)

	for _, agentState := range snapshot.Agents {
		log().WithFields(map[string]any{
			"agent":     agentState.Name,
			"mode":      agentState.Mode,
			"resources": len(agentState.Resources),
		}).Debug("HA: Syncing agent state from snapshot")

		mode := types.AgentModeFromString(agentState.Mode)
		server.setAgentMode(agentState.Name, mode)

		snapshotResources := make(map[string]struct{}, len(agentState.Resources))
		for _, res := range agentState.Resources {
			key := resources.ResourceKey{
				Name:      res.Name,
				Namespace: res.Namespace,
				Kind:      res.Kind,
				UID:       res.Uid,
			}
			snapshotResources[resourceIdentity(key)] = struct{}{}
			if len(res.Data) > 0 {
				if err := h.upsertResourceFromSnapshot(server.ctx, server, res); err != nil {
					log().WithField("resource", key.String()).WithError(err).Warn("HA: failed to upsert resource from snapshot")
				} else {
					log().WithField("resource", key.String()).Debug("HA: upserted resource from snapshot")
					h.replaceTrackedResource(agentState.Name, server, key)
				}
			} else {
				log().WithField("resource", key.String()).Warn("HA: snapshot resource has no data")
			}
		}
		h.confirmMissingSnapshotResources(server.ctx, server, agentState.Name, snapshot.LastSequenceNum, snapshotResources)

		if !server.queues.HasQueuePair(agentState.Name) {
			if err := server.queues.Create(agentState.Name); err != nil {
				log().WithField("agent", agentState.Name).WithError(err).Warn("HA: Failed to create queue pair from snapshot")
			}
		}
	}

	log().WithField("sequence", snapshot.LastSequenceNum).Info("HA: Snapshot applied successfully")
	return nil
}

func resourceIdentity(key resources.ResourceKey) string {
	return key.Kind + "/" + key.Namespace + "/" + key.Name
}

func (h *HAComponents) replaceTrackedResource(agentName string, server *Server, key resources.ResourceKey) {
	for _, existing := range server.resources.GetAllResources(agentName) {
		if existing.Kind == key.Kind && existing.Namespace == key.Namespace && existing.Name == key.Name && existing.UID != key.UID {
			server.resources.Remove(agentName, existing)
		}
	}
	server.resources.Add(agentName, key)
}

func (h *HAComponents) confirmMissingSnapshotResources(ctx context.Context, server *Server, agentName string, snapshotSequenceNum uint64, snapshotResources map[string]struct{}) {
	if h.ReplicationClient == nil {
		return
	}

	candidates := make([]resources.ResourceKey, 0)
	for _, existing := range server.resources.GetAllResources(agentName) {
		if _, ok := snapshotResources[resourceIdentity(existing)]; !ok {
			candidates = append(candidates, existing)
		}
	}
	h.confirmMissingResources(ctx, server, agentName, snapshotSequenceNum, candidates)
}

// confirmMissingSnapshotAppSets confirms with the primary the replicated
// ApplicationSets that the snapshot omits. They are not tracked per agent.
func (h *HAComponents) confirmMissingSnapshotAppSets(ctx context.Context, server *Server, snapshot *replicationapi.ReplicationSnapshot) {
	if h.ReplicationClient == nil || server.appSetManager == nil {
		return
	}

	appSets, err := server.appSetManager.List(ctx, backend.ApplicationSetSelector{Namespaces: []string{server.namespace}})
	if err != nil {
		log().WithError(err).Warn("HA: failed to list ApplicationSets to confirm against the snapshot")
		return
	}
	inSnapshot := make(map[string]struct{}, len(snapshot.PrincipalResources))
	for _, res := range snapshot.PrincipalResources {
		inSnapshot[resourceIdentity(resources.ResourceKey{Kind: res.Kind, Namespace: res.Namespace, Name: res.Name})] = struct{}{}
	}

	candidates := make([]resources.ResourceKey, 0)
	for _, appSet := range appSets {
		if _, replicated := appSet.Annotations[manager.SourceUIDAnnotation]; !replicated {
			continue
		}
		key := resources.ResourceKey{Kind: "ApplicationSet", Namespace: appSet.Namespace, Name: appSet.Name, UID: string(appSet.UID)}
		if _, ok := inSnapshot[resourceIdentity(key)]; !ok {
			candidates = append(candidates, key)
		}
	}
	h.confirmMissingResources(ctx, server, "", snapshot.LastSequenceNum, candidates)
}

func (h *HAComponents) confirmMissingResources(ctx context.Context, server *Server, agentName string, snapshotSequenceNum uint64, candidates []resources.ResourceKey) {
	if len(candidates) == 0 {
		return
	}
	requestResources := make([]*replicationapi.Resource, 0, len(candidates))
	for _, candidate := range candidates {
		requestResources = append(requestResources, &replicationapi.Resource{
			Name:      candidate.Name,
			Namespace: candidate.Namespace,
			Kind:      candidate.Kind,
			Uid:       candidate.UID,
		})
	}

	resp, err := h.ReplicationClient.ConfirmMissingResources(ctx, agentName, requestResources, snapshotSequenceNum)
	if err != nil {
		log().WithField("agent", agentName).WithError(err).Warn("HA: failed to confirm missing snapshot resources")
		return
	}

	candidateByIdentity := make(map[string]resources.ResourceKey, len(candidates))
	for _, candidate := range candidates {
		candidateByIdentity[resourceIdentity(candidate)] = candidate
	}
	for _, result := range resp.Results {
		if result.Resource == nil {
			continue
		}
		key := resources.ResourceKey{
			Name:      result.Resource.Name,
			Namespace: result.Resource.Namespace,
			Kind:      result.Resource.Kind,
			UID:       result.Resource.Uid,
		}
		switch result.Status {
		case string(replicationserver.MissingResourceStatusExists):
			if len(result.Resource.Data) == 0 {
				log().WithField("resource", key.String()).Warn("HA: primary confirmed missing resource exists without data")
				continue
			}
			if err := h.upsertResourceFromSnapshot(ctx, server, result.Resource); err != nil {
				log().WithField("resource", key.String()).WithError(err).Warn("HA: failed to repair missing resource confirmed by primary")
				continue
			}
			if agentName != "" {
				h.replaceTrackedResource(agentName, server, key)
			}
		case string(replicationserver.MissingResourceStatusDeleted):
			candidate, ok := candidateByIdentity[resourceIdentity(key)]
			if !ok {
				candidate = key
			}
			if h.deleteConfirmedMissingResource(ctx, server, candidate) && agentName != "" {
				server.resources.Remove(agentName, candidate)
			}
		default:
			log().WithField("resource", key.String()).WithField("reason", result.Reason).Warn("HA: primary could not confirm missing resource")
		}
	}
}

func (h *HAComponents) upsertResourceFromSnapshot(ctx context.Context, server *Server, res *replicationapi.Resource) error {
	switch res.Kind {
	case "Application":
		var app v1alpha1.Application
		if err := json.Unmarshal(res.Data, &app); err != nil {
			return fmt.Errorf("unmarshal application: %w", err)
		}
		h.remapAppSetOwnerRefs(ctx, &app)
		if _, err := server.appManager.Upsert(ctx, &app); err != nil {
			h.recordResourceError("Application", "upsert")
			return fmt.Errorf("upsert application: %w", err)
		}
	case "AppProject":
		var proj v1alpha1.AppProject
		if err := json.Unmarshal(res.Data, &proj); err != nil {
			return fmt.Errorf("unmarshal appproject: %w", err)
		}
		if _, err := server.projectManager.Upsert(ctx, &proj); err != nil {
			h.recordResourceError("AppProject", "upsert")
			return fmt.Errorf("upsert appproject: %w", err)
		}
	case "ApplicationSet":
		var appSet v1alpha1.ApplicationSet
		if err := json.Unmarshal(res.Data, &appSet); err != nil {
			return fmt.Errorf("unmarshal applicationset: %w", err)
		}
		if _, err := server.appSetManager.Upsert(ctx, &appSet); err != nil {
			h.recordResourceError("ApplicationSet", "upsert")
			return fmt.Errorf("upsert applicationset: %w", err)
		}
	case "Repository":
		var repo corev1.Secret
		if err := json.Unmarshal(res.Data, &repo); err != nil {
			return fmt.Errorf("unmarshal repository: %w", err)
		}
		if _, err := server.repoManager.Create(ctx, &repo, true); err != nil {
			if !k8serrors.IsAlreadyExists(err) {
				h.recordResourceError("Repository", "create")
				return fmt.Errorf("upsert repository: %w", err)
			}
			if _, err := server.repoManager.UpdateManagedRepository(ctx, &repo); err != nil {
				h.recordResourceError("Repository", "update")
				return fmt.Errorf("update repository: %w", err)
			}
		}
	case "ClusterSecret":
		if server.clusterMgr == nil {
			return nil
		}
		var secret corev1.Secret
		if err := json.Unmarshal(res.Data, &secret); err != nil {
			return fmt.Errorf("unmarshal cluster secret: %w", err)
		}
		if err := server.clusterMgr.CreateOrUpdateClusterSecret(ctx, &secret); err != nil {
			h.recordResourceError("ClusterSecret", "upsert")
			return fmt.Errorf("upsert cluster secret: %w", err)
		}
	}
	return nil
}

func (h *HAComponents) deleteConfirmedMissingResource(ctx context.Context, server *Server, key resources.ResourceKey) bool {
	switch key.Kind {
	case "Application":
		if server.appManager != nil {
			if err := server.appManager.Delete(ctx, key.Namespace, &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			}, nil); err != nil && !k8serrors.IsNotFound(err) {
				h.recordResourceError("Application", "delete")
				log().WithField("resource", key.String()).WithError(err).Warn("HA: failed to delete primary-confirmed missing application")
				return false
			}
		}
	case "AppProject":
		if server.projectManager != nil {
			if err := server.projectManager.Delete(ctx, &v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			}, nil); err != nil && !k8serrors.IsNotFound(err) {
				h.recordResourceError("AppProject", "delete")
				log().WithField("resource", key.String()).WithError(err).Warn("HA: failed to delete primary-confirmed missing appproject")
				return false
			}
		}
	case "ApplicationSet":
		if server.appSetManager != nil {
			if err := server.appSetManager.Delete(ctx, key.Namespace, &v1alpha1.ApplicationSet{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			}, nil); err != nil && !k8serrors.IsNotFound(err) {
				h.recordResourceError("ApplicationSet", "delete")
				log().WithField("resource", key.String()).WithError(err).Warn("HA: failed to delete primary-confirmed missing applicationset")
				return false
			}
		}
	case "Repository":
		if server.repoManager != nil {
			if err := server.repoManager.Delete(ctx, key.Name, key.Namespace, nil); err != nil && !k8serrors.IsNotFound(err) {
				h.recordResourceError("Repository", "delete")
				log().WithField("resource", key.String()).WithError(err).Warn("HA: failed to delete primary-confirmed missing repository")
				return false
			}
		}
	}
	return true
}

// recordResourceError records a resource operation error metric if HA metrics are available.
func (h *HAComponents) recordResourceError(kind, operation string) {
	if h == nil || h.Controller == nil {
		return
	}
	h.Controller.Metrics().RecordResourceOperationError(kind, operation)
}

// mergeInboundAnnotations keeps the annotations only the principal holds.
//
// An inbound event comes from an autonomous agent, so its annotation map has
// been through that agent's outbound filter and is partial. Outbound events
// carry the principal's own Application unfiltered and are authoritative, so
// those are written as they arrive and a deletion still lands.
//
// It returns the merge for Upsert to run against the replica's current copy,
// or nil when the event is authoritative and needs none. The merge is handed
// over rather than performed here so that it reads the object inside the
// update retry: computing it from an earlier read would restore a value
// another writer has since deleted, and every retry would reuse that result.
func (h *HAComponents) mergeInboundAnnotations(direction replication.Direction, app *v1alpha1.Application) func(existing, incoming *v1alpha1.Application) {
	if direction != replication.DirectionInbound {
		return nil
	}
	// Both steps are bound to the one allow list pinned here, so a reload
	// cannot leave them disagreeing over a key. See the method.
	filter, merge := h.stateProvider.server.appManager.PinnedAutonomousAnnotations()

	// The forwarded event carries the agent's payload as it was sent. An agent
	// running an older version does not filter its outbound annotations, so
	// keys that must never be established here can still be on it. The
	// principal drops those from its own copy at the event boundary, and the
	// replica has to end up with the same set or a failover would expose them.
	// This applies to the create path too, where there is nothing to merge.
	filter(app)

	return merge
}

// remapAppSetOwnerRefs updates ownerReference UIDs for ApplicationSet owners
// so the replica's AppSet controller can adopt apps correctly on promotion.
// If the local ApplicationSet is not yet synced, the ownerRef is stripped to
// avoid Kubernetes GC deleting the app before the AppSet arrives.
func (h *HAComponents) remapAppSetOwnerRefs(ctx context.Context, app *v1alpha1.Application) {
	if h == nil || h.stateProvider == nil || h.stateProvider.server.appSetManager == nil {
		return
	}
	for i := len(app.OwnerReferences) - 1; i >= 0; i-- {
		ref := app.OwnerReferences[i]
		if ref.Kind != "ApplicationSet" || !strings.HasPrefix(ref.APIVersion, "argoproj.io/") {
			continue
		}
		localAS, err := h.stateProvider.server.appSetManager.Get(ctx, ref.Name, app.Namespace)
		if err == nil {
			app.OwnerReferences[i].UID = localAS.UID
		} else if k8serrors.IsNotFound(err) {
			app.OwnerReferences = append(app.OwnerReferences[:i], app.OwnerReferences[i+1:]...)
		} else {
			log().WithError(err).WithField("appset", ref.Name).Warn("HA: Failed to look up local ApplicationSet")
		}
	}
}

// ForwardEventForReplication forwards an event to replicas
// This should be called after processing events from agents
func (h *HAComponents) ForwardEventForReplication(ev *event.Event, agentName string, direction replication.Direction) {
	if h == nil || h.ReplicationForwarder == nil {
		return
	}

	// Only forward events when we're in active state
	if h.Controller != nil && h.Controller.State() != ha.StateActive {
		return
	}

	ce := ev.CloudEvent()
	if ce == nil {
		return
	}

	log().WithFields(map[string]any{
		"agent":     agentName,
		"direction": direction,
		"target":    event.Target(ce),
		"type":      ce.Type(),
	}).Debug("HA: Forwarding event for replication")

	h.ReplicationServer.ForwardEvent(ev, agentName, direction)
}

// OnAgentConnect should be called when an agent connects to the principal
func (h *HAComponents) OnAgentConnect(agent types.Agent) error {
	if h == nil || h.Controller == nil {
		return nil
	}

	return h.Controller.OnAgentConnect(agent.Name())
}

// OnAgentDisconnect should be called when an agent disconnects from the principal
// Note: The controller doesn't have OnAgentDisconnect - agents disconnecting
// doesn't affect HA state directly
func (h *HAComponents) OnAgentDisconnect(agentName string) {
	if h == nil || h.Controller == nil {
		return
	}
	// No action needed - agent disconnect doesn't trigger HA state changes
	log().WithField("agent", agentName).Debug("Agent disconnected (HA notified)")
}

// HAHealthzHandler returns an HTTP handler that reports HA-aware health status
// The health check returns:
// - 200 OK if this principal should receive traffic (active, standby, or standalone)
// - 503 Service Unavailable if this principal is a replica and should not receive traffic
func (h *HAComponents) HAHealthzHandler(baseHandler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h == nil || h.Controller == nil {
			// No HA configured, use base handler
			baseHandler(w, r)
			return
		}

		state := h.Controller.State()

		// Add HA status headers for debugging
		w.Header().Set("X-HA-State", string(state))

		// Only healthy states should receive agent traffic
		if state.IsHealthy() {
			baseHandler(w, r)
			return
		}

		// Replicating/disconnected/syncing principals should return unhealthy
		// so GSLB routes traffic to the active principal
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, "HA state: %s - not accepting traffic\n", state)
	}
}

// GetHAStatus returns the current HA status for metrics/debugging
func (h *HAComponents) GetHAStatus() *HAStatus {
	if h == nil || h.Controller == nil {
		return &HAStatus{
			Enabled: false,
		}
	}

	controllerStatus := h.Controller.GetStatus()

	status := &HAStatus{
		Enabled:           true,
		State:             controllerStatus.State,
		PreferredRole:     controllerStatus.PreferredRole,
		PeerAddress:       controllerStatus.PeerAddress,
		PeerReachable:     controllerStatus.PeerReachable,
		PeerState:         controllerStatus.PeerState,
		ConnectedReplicas: h.ReplicationServer.ConnectedReplicaCount(),
	}

	// Get replication status if available
	if h.ReplicationClient != nil {
		clientStatus := h.ReplicationClient.GetStatus()
		status.LastEventTimestamp = clientStatus.LastEventTimestamp
		status.LastSequenceNum = clientStatus.LastSequenceNum
	}

	return status
}

// HAStatus represents the current HA status
type HAStatus struct {
	Enabled            bool
	State              ha.State
	PreferredRole      ha.Role
	PeerAddress        string
	PeerReachable      bool
	PeerState          ha.State
	ConnectedReplicas  int
	LastEventTimestamp int64
	LastSequenceNum    uint64
}

// haStatusProvider implements haadmin.StatusProvider using HAComponents
type haStatusProvider struct {
	components *HAComponents
	server     *Server
}

func (p *haStatusProvider) ConnectedReplicaCount() int {
	if p.components.ReplicationServer == nil {
		return 0
	}
	return p.components.ReplicationServer.ConnectedReplicaCount()
}

func (p *haStatusProvider) LastEventTimestamp() int64 {
	if p.components.ReplicationClient == nil {
		return 0
	}
	return p.components.ReplicationClient.GetStatus().LastEventTimestamp
}

func (p *haStatusProvider) LastSequenceNum() uint64 {
	if p.components.ReplicationClient == nil {
		return 0
	}
	return p.components.ReplicationClient.GetStatus().LastSequenceNum
}

func (p *haStatusProvider) ConnectedAgentCount() int {
	if p.server == nil || p.server.eventStreamSrv == nil {
		return 0
	}
	return p.server.eventStreamSrv.ConnectedAgentCount()
}

// IsActive returns true if this principal is currently active
func (h *HAComponents) IsActive() bool {
	if h == nil || h.Controller == nil {
		return true // No HA = standalone = active
	}
	return h.Controller.State() == ha.StateActive
}

// ShouldAcceptAgents returns true if this principal should accept agent connections
func (h *HAComponents) ShouldAcceptAgents() bool {
	if h == nil || h.Controller == nil {
		return true // No HA = standalone = accept all
	}
	return h.Controller.ShouldAcceptAgents()
}
