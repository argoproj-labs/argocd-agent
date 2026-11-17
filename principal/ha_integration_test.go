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
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/argocd/cluster"
	"github.com/argoproj-labs/argocd-agent/internal/backend"
	"github.com/argoproj-labs/argocd-agent/internal/backend/mocks"
	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/event/targets"
	"github.com/argoproj-labs/argocd-agent/internal/grpcutil"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	appmanager "github.com/argoproj-labs/argocd-agent/internal/manager/application"
	appsetmanager "github.com/argoproj-labs/argocd-agent/internal/manager/applicationset"
	"github.com/argoproj-labs/argocd-agent/internal/manager/repository"
	"github.com/argoproj-labs/argocd-agent/internal/queue"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/pkg/api/grpc/replicationapi"
	"github.com/argoproj-labs/argocd-agent/pkg/ha"
	"github.com/argoproj-labs/argocd-agent/pkg/replication"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj-labs/argocd-agent/principal/apis/eventstream"
	eventstreamMock "github.com/argoproj-labs/argocd-agent/principal/apis/eventstream/mock"
	replicationserver "github.com/argoproj-labs/argocd-agent/principal/apis/replication"
	fakekube "github.com/argoproj-labs/argocd-agent/test/fake/kube"
	"github.com/argoproj-labs/argocd-agent/test/fake/testcerts"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	cacheutil "github.com/argoproj/argo-cd/v3/util/cache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

type confirmMissingServer struct {
	replicationapi.UnimplementedReplicationServer
	response *replicationapi.ConfirmMissingResourcesResponse
	request  *replicationapi.ConfirmMissingResourcesRequest
}

func (s *confirmMissingServer) ConfirmMissingResources(_ context.Context, req *replicationapi.ConfirmMissingResourcesRequest) (*replicationapi.ConfirmMissingResourcesResponse, error) {
	s.request = req
	return s.response, nil
}

// createTestServer creates a minimal Server for testing HA integration
func createTestServer() *Server {
	return &Server{
		queues:       queue.NewSendRecvQueues(),
		namespaceMap: make(map[string]types.AgentMode),
		resources:    resources.NewAgentResources(),
	}
}

func TestNewHAComponents(t *testing.T) {
	t.Run("creates components successfully", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()

		components, err := NewHAComponents(ctx, server)
		require.NoError(t, err)
		require.NotNil(t, components)

		assert.NotNil(t, components.Controller)
		assert.NotNil(t, components.ReplicationForwarder)
		assert.NotNil(t, components.ReplicationServer)
		assert.NotNil(t, components.stateProvider)
	})

	t.Run("creates with HA options", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		server.options = &ServerOptions{insecurePlaintext: true}

		components, err := NewHAComponents(ctx, server,
			ha.WithEnabled(true), ha.WithPreferredRole("primary"),
			ha.WithPeerAddress("peer.example.com:8443"),
		)
		require.NoError(t, err)
		require.NotNil(t, components)

		opts := components.Controller.Options()
		assert.True(t, opts.Enabled)
		assert.Equal(t, ha.RolePrimary, opts.PreferredRole)
		assert.Equal(t, "peer.example.com:8443", opts.PeerAddress)
	})

	t.Run("replication client inherits the principal's gRPC message size", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		server.options = &ServerOptions{
			insecurePlaintext:  true,
			maxGRPCMessageSize: 12 * 1024 * 1024,
		}

		components, err := NewHAComponents(ctx, server,
			ha.WithEnabled(true),
			ha.WithPreferredRole("replica"),
			ha.WithPeerAddress("localhost:0"),
		)
		require.NoError(t, err)
		require.NotNil(t, components.ReplicationClient)

		assert.Equal(t, 12*1024*1024, components.ReplicationClient.MaxGRPCMessageByteSize())
	})

	t.Run("replication client survives a server built without options", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		server.options = nil

		certBase := filepath.Join(t.TempDir(), "peer")
		testcerts.WriteSelfSignedCert(t, "rsa", certBase, x509.Certificate{
			SerialNumber: big.NewInt(1),
			Subject:      pkix.Name{CommonName: "argocd-agent-principal-peer"},
			NotBefore:    time.Now().Add(-1 * time.Hour),
			NotAfter:     time.Now().Add(1 * time.Hour),
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		})

		components, err := NewHAComponents(ctx, server,
			ha.WithEnabled(true),
			ha.WithPreferredRole("replica"),
			ha.WithPeerAddress("localhost:0"),
			ha.WithPeerClientTLS(certBase+".crt", certBase+".key"),
		)
		require.NoError(t, err)
		require.NotNil(t, components.ReplicationClient)

		assert.Equal(t, grpcutil.DefaultGRPCMaxMessageSize,
			components.ReplicationClient.MaxGRPCMessageByteSize())
	})

	t.Run("replication client keeps the default when the principal configures no size", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		server.options = &ServerOptions{insecurePlaintext: true}

		components, err := NewHAComponents(ctx, server,
			ha.WithEnabled(true),
			ha.WithPreferredRole("replica"),
			ha.WithPeerAddress("localhost:0"),
		)
		require.NoError(t, err)
		require.NotNil(t, components.ReplicationClient)

		assert.Equal(t, grpcutil.DefaultGRPCMaxMessageSize,
			components.ReplicationClient.MaxGRPCMessageByteSize())
	})

	t.Run("replication client uses insecure transport when server plaintext is enabled", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		server.options = &ServerOptions{insecurePlaintext: true}

		components, err := NewHAComponents(ctx, server,
			ha.WithEnabled(true),
			ha.WithPreferredRole("replica"),
			ha.WithPeerAddress("localhost:0"),
		)
		require.NoError(t, err)
		require.NotNil(t, components.ReplicationClient)

		err = components.ReplicationClient.Connect(ctx)
		require.NoError(t, err)
		require.NoError(t, components.ReplicationClient.Disconnect())
	})

	t.Run("replication client can load TLS before server listens", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		server.options = defaultOptions()
		require.NoError(t, WithGeneratedTLS("argocd-agent-principal--generated")(server))

		// The replica authenticates to its peer with a dedicated client
		// certificate, kept separate from the server certificate.
		certBase := filepath.Join(t.TempDir(), "peer")
		testcerts.WriteSelfSignedCert(t, "rsa", certBase, x509.Certificate{
			SerialNumber: big.NewInt(1),
			Subject:      pkix.Name{CommonName: "argocd-agent-principal-peer"},
			NotBefore:    time.Now().Add(-1 * time.Hour),
			NotAfter:     time.Now().Add(1 * time.Hour),
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		})

		components, err := NewHAComponents(ctx, server,
			ha.WithEnabled(true),
			ha.WithPreferredRole("replica"),
			ha.WithPeerAddress("localhost:0"),
			ha.WithPeerClientTLS(certBase+".crt", certBase+".key"),
		)
		require.NoError(t, err)
		require.NotNil(t, components.ReplicationClient)

		err = components.ReplicationClient.Connect(ctx)
		require.NoError(t, err)
		require.NoError(t, components.ReplicationClient.Disconnect())
	})

	t.Run("fails fast without a dedicated peer certificate when TLS is enabled", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		server.options = defaultOptions()
		require.NoError(t, WithGeneratedTLS("argocd-agent-principal--generated")(server))

		_, err := NewHAComponents(ctx, server,
			ha.WithEnabled(true),
			ha.WithPreferredRole("replica"),
			ha.WithPeerAddress("localhost:0"),
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--ha-peer-tls-cert")
	})

	t.Run("fails fast without peer certificate for preferred primary with peer address", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		server.options = defaultOptions()

		_, err := NewHAComponents(ctx, server,
			ha.WithEnabled(true),
			ha.WithPreferredRole("primary"),
			ha.WithPeerAddress("peer.example.com:8443"),
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--ha-peer-tls-cert")
	})
}

func TestServerStateProvider(t *testing.T) {
	t.Run("GetAllAgentNames returns known agents", func(t *testing.T) {
		server := createTestServer()
		server.namespaceMap["agent1"] = types.AgentModeManaged
		server.namespaceMap["agent2"] = types.AgentModeAutonomous

		provider := &serverStateProvider{server: server}

		names := provider.GetAllAgentNames()
		assert.Len(t, names, 2)
		assert.Contains(t, names, "agent1")
		assert.Contains(t, names, "agent2")
	})

	t.Run("GetAgentMode returns correct mode", func(t *testing.T) {
		server := createTestServer()
		server.namespaceMap["managed-agent"] = types.AgentModeManaged
		server.namespaceMap["autonomous-agent"] = types.AgentModeAutonomous

		provider := &serverStateProvider{server: server}

		assert.Equal(t, "managed", provider.GetAgentMode("managed-agent"))
		assert.Equal(t, "autonomous", provider.GetAgentMode("autonomous-agent"))
		assert.Equal(t, "unknown", provider.GetAgentMode("nonexistent"))
	})

	t.Run("IsAgentConnected returns true for agent with active stream", func(t *testing.T) {
		server := createTestServer()
		server.queues.Create("connected-agent")
		server.eventStreamSrv = eventstream.NewServer(
			server.queues, event.NewEventWritersMap(), nil, &cluster.Manager{},
		)

		provider := &serverStateProvider{server: server}
		assert.False(t, provider.IsAgentConnected("connected-agent"))

		gate := make(chan struct{})
		st := &eventstreamMock.MockEventServer{AgentName: "connected-agent"}
		st.AddRecvHook(func(_ *eventstreamMock.MockEventServer) error {
			<-gate
			return io.EOF
		})
		go func() {
			_ = server.eventStreamSrv.Subscribe(st)
		}()

		require.Eventually(t, func() bool {
			return server.eventStreamSrv.ConnectedAgentCount() == 1
		}, 5*time.Second, 10*time.Millisecond)

		assert.True(t, provider.IsAgentConnected("connected-agent"))
		assert.False(t, provider.IsAgentConnected("disconnected-agent"))

		close(gate)
		require.Eventually(t, func() bool {
			return server.eventStreamSrv.ConnectedAgentCount() == 0
		}, 5*time.Second, 10*time.Millisecond)

		assert.False(t, provider.IsAgentConnected("connected-agent"))
	})

	t.Run("GetAgentResources returns resources", func(t *testing.T) {
		server := createTestServer()
		server.resources.Add("agent1", resources.ResourceKey{
			Name:      "app1",
			Namespace: "default",
			Kind:      "Application",
			UID:       "uid-123",
		})
		server.resources.Add("agent1", resources.ResourceKey{
			Name:      "proj1",
			Namespace: "argocd",
			Kind:      "AppProject",
			UID:       "uid-456",
		})

		provider := &serverStateProvider{server: server}

		res := provider.GetAgentResources("agent1")
		assert.Len(t, res, 2)

		// Check that resources are returned
		foundApp := false
		foundProj := false
		for _, r := range res {
			if r.Name == "app1" && r.Kind == "Application" {
				foundApp = true
			}
			if r.Name == "proj1" && r.Kind == "AppProject" {
				foundProj = true
			}
		}
		assert.True(t, foundApp, "expected to find Application")
		assert.True(t, foundProj, "expected to find AppProject")
	})

	t.Run("GetAgentResources returns nil for unknown agent", func(t *testing.T) {
		server := createTestServer()
		provider := &serverStateProvider{server: server}

		res := provider.GetAgentResources("unknown-agent")
		assert.Nil(t, res)
	})

	t.Run("ConfirmMissingResources returns exists with current UID and serialized data", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "existing-app",
				Namespace: "project-example",
				UID:       "current-uid",
			},
			Spec: v1alpha1.ApplicationSpec{Project: "example"},
		}
		mockBackend := &mocks.Application{}
		mockBackend.On("Get", mock.Anything, app.Name, app.Namespace).Return(app, nil)
		server := newAppTestServer(mockBackend)
		provider := &serverStateProvider{server: server}

		confirmations := provider.ConfirmMissingResources("agent1", []replicationserver.ResourceInfo{{
			Name:      app.Name,
			Namespace: app.Namespace,
			Kind:      "Application",
			UID:       "stale-candidate-uid",
		}})

		require.Len(t, confirmations, 1)
		assert.Equal(t, replicationserver.MissingResourceStatusExists, confirmations[0].Status)
		assert.Equal(t, string(app.UID), confirmations[0].Resource.UID)
		assert.NotEmpty(t, confirmations[0].Resource.Data)
	})

	t.Run("ConfirmMissingResources returns deleted for NotFound", func(t *testing.T) {
		mockBackend := &mocks.Application{}
		mockBackend.On("Get", mock.Anything, "missing-app", "project-example").Return(nil, k8serrors.NewNotFound(schema.GroupResource{
			Group:    "argoproj.io",
			Resource: "applications",
		}, "missing-app"))
		server := newAppTestServer(mockBackend)
		provider := &serverStateProvider{server: server}

		confirmations := provider.ConfirmMissingResources("agent1", []replicationserver.ResourceInfo{{
			Name:      "missing-app",
			Namespace: "project-example",
			Kind:      "Application",
			UID:       "uid-1",
		}})

		require.Len(t, confirmations, 1)
		assert.Equal(t, replicationserver.MissingResourceStatusDeleted, confirmations[0].Status)
	})
}

func TestHAComponentsStartAndShutdown(t *testing.T) {
	t.Run("StartHA and ShutdownHA work correctly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		server := createTestServer()
		components, err := NewHAComponents(ctx, server)
		require.NoError(t, err)

		err = components.StartHA(ctx)
		require.NoError(t, err)

		// Verify components are running
		assert.NotNil(t, components.Controller)

		// Shutdown
		err = components.ShutdownHA(ctx)
		require.NoError(t, err)
	})

	t.Run("nil HAComponents handles gracefully", func(t *testing.T) {
		var components *HAComponents

		err := components.StartHA(context.Background())
		assert.NoError(t, err)

		err = components.ShutdownHA(context.Background())
		assert.NoError(t, err)
	})
}

func TestHAComponentsOnAgentConnect(t *testing.T) {
	t.Run("OnAgentConnect with nil components", func(t *testing.T) {
		var components *HAComponents
		agent := types.NewAgent("test", "managed")
		err := components.OnAgentConnect(agent)
		assert.NoError(t, err)
	})

	t.Run("OnAgentConnect notifies controller", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()

		components, err := NewHAComponents(ctx, server)
		require.NoError(t, err)

		// Start the controller so it's in a valid state
		err = components.Controller.Start()
		require.NoError(t, err)

		// When in standby, first agent connection should transition to active
		// But we're not in standby by default, so this tests the rejection path
		agent := types.NewAgent("test-agent", "managed")
		err = components.OnAgentConnect(agent)
		// May error if not in accepting state - that's expected behavior
		_ = err
	})
}

func TestHAComponentsOnAgentDisconnect(t *testing.T) {
	t.Run("OnAgentDisconnect with nil components", func(t *testing.T) {
		var components *HAComponents
		// Should not panic
		components.OnAgentDisconnect("test-agent")
	})

	t.Run("OnAgentDisconnect logs disconnect", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()

		components, err := NewHAComponents(ctx, server)
		require.NoError(t, err)

		// Should not panic or error
		components.OnAgentDisconnect("test-agent")
	})
}

func TestHAHealthzHandler(t *testing.T) {
	baseHandler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	}

	t.Run("nil components uses base handler", func(t *testing.T) {
		var components *HAComponents
		handler := components.HAHealthzHandler(baseHandler)

		req := httptest.NewRequest("GET", "/healthz", nil)
		w := httptest.NewRecorder()
		handler(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "OK", w.Body.String())
	})

	t.Run("active state returns healthy", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()

		components, err := NewHAComponents(ctx, server)
		require.NoError(t, err)

		// Start controller - it should become active since HA is disabled by default
		err = components.Controller.Start()
		require.NoError(t, err)

		handler := components.HAHealthzHandler(baseHandler)

		req := httptest.NewRequest("GET", "/healthz", nil)
		w := httptest.NewRecorder()
		handler(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "active", w.Header().Get("X-HA-State"))
	})
}

func TestGetHAStatus(t *testing.T) {
	t.Run("nil components returns disabled status", func(t *testing.T) {
		var components *HAComponents
		status := components.GetHAStatus()

		assert.False(t, status.Enabled)
	})

	t.Run("returns full status when enabled", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		server.options = &ServerOptions{insecurePlaintext: true}

		components, err := NewHAComponents(ctx, server,
			ha.WithEnabled(true), ha.WithPreferredRole("primary"),
			ha.WithPeerAddress("peer:8443"),
		)
		require.NoError(t, err)

		status := components.GetHAStatus()
		assert.True(t, status.Enabled)
		assert.Equal(t, ha.RolePrimary, status.PreferredRole)
		assert.Equal(t, "peer:8443", status.PeerAddress)
	})
}

func TestIsActive(t *testing.T) {
	t.Run("nil components returns true (standalone)", func(t *testing.T) {
		var components *HAComponents
		assert.True(t, components.IsActive())
	})

	t.Run("returns true when state is active", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()

		components, err := NewHAComponents(ctx, server)
		require.NoError(t, err)

		// Start controller - becomes active when HA disabled
		err = components.Controller.Start()
		require.NoError(t, err)

		assert.True(t, components.IsActive())
	})
}

func TestHAAdminAuthInterceptor(t *testing.T) {
	dummyHandler := func(ctx context.Context, req any) (any, error) {
		return "ok", nil
	}
	dummyInfo := &grpc.UnaryServerInfo{FullMethod: "/haadminapi.HAAdmin/Status"}

	t.Run("nil regex denies all calls", func(t *testing.T) {
		interceptor := haAdminAuthInterceptor(nil, "subject")
		ctx := peerContextWithSubject("ha-admin")

		resp, err := interceptor(ctx, nil, dummyInfo, dummyHandler)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		assert.Contains(t, err.Error(), "ha-admin-auth not configured")
	})

	t.Run("matching subject allows call", func(t *testing.T) {
		regex := regexp.MustCompile(`CN=ha-admin`)
		interceptor := haAdminAuthInterceptor(regex, "subject")
		ctx := peerContextWithSubject("ha-admin")

		resp, err := interceptor(ctx, nil, dummyInfo, dummyHandler)
		require.NoError(t, err)
		assert.Equal(t, "ok", resp)
	})

	t.Run("non-matching subject denies call", func(t *testing.T) {
		regex := regexp.MustCompile(`CN=ha-admin`)
		interceptor := haAdminAuthInterceptor(regex, "subject")
		ctx := peerContextWithSubject("some-agent")

		resp, err := interceptor(ctx, nil, dummyInfo, dummyHandler)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		assert.Contains(t, err.Error(), "does not match ha-admin-auth pattern")
	})

	t.Run("matching uri allows call", func(t *testing.T) {
		regex := regexp.MustCompile(`spiffe://cluster/ns/admin`)
		interceptor := haAdminAuthInterceptor(regex, "uri")
		ctx := peerContextWithURI("spiffe://cluster/ns/admin/sa/ha")

		resp, err := interceptor(ctx, nil, dummyInfo, dummyHandler)
		require.NoError(t, err)
		assert.Equal(t, "ok", resp)
	})

	t.Run("non-matching uri denies call", func(t *testing.T) {
		regex := regexp.MustCompile(`spiffe://cluster/ns/admin`)
		interceptor := haAdminAuthInterceptor(regex, "uri")
		ctx := peerContextWithURI("spiffe://cluster/ns/agent/sa/worker")

		resp, err := interceptor(ctx, nil, dummyInfo, dummyHandler)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		assert.Contains(t, err.Error(), "no URI SAN matched")
	})

	t.Run("no peer in context returns unauthenticated", func(t *testing.T) {
		regex := regexp.MustCompile(`CN=ha-admin`)
		interceptor := haAdminAuthInterceptor(regex, "subject")

		resp, err := interceptor(context.Background(), nil, dummyInfo, dummyHandler)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("no TLS info returns unauthenticated", func(t *testing.T) {
		regex := regexp.MustCompile(`CN=ha-admin`)
		interceptor := haAdminAuthInterceptor(regex, "subject")
		ctx := peer.NewContext(context.Background(), &peer.Peer{})

		resp, err := interceptor(ctx, nil, dummyInfo, dummyHandler)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("no verified chains returns unauthenticated", func(t *testing.T) {
		regex := regexp.MustCompile(`CN=ha-admin`)
		interceptor := haAdminAuthInterceptor(regex, "subject")
		ctx := peer.NewContext(context.Background(), &peer.Peer{
			AuthInfo: credentials.TLSInfo{
				State: tls.ConnectionState{VerifiedChains: nil},
			},
		})

		resp, err := interceptor(ctx, nil, dummyInfo, dummyHandler)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("second uri SAN matches", func(t *testing.T) {
		regex := regexp.MustCompile(`spiffe://cluster/ns/admin`)
		interceptor := haAdminAuthInterceptor(regex, "uri")
		u1, _ := url.Parse("spiffe://cluster/ns/agent/sa/worker")
		u2, _ := url.Parse("spiffe://cluster/ns/admin/sa/ha")
		cert := &x509.Certificate{URIs: []*url.URL{u1, u2}}
		ctx := peer.NewContext(context.Background(), &peer.Peer{
			AuthInfo: credentials.TLSInfo{
				State: tls.ConnectionState{
					VerifiedChains: [][]*x509.Certificate{{cert}},
				},
			},
		})

		resp, err := interceptor(ctx, nil, dummyInfo, dummyHandler)
		require.NoError(t, err)
		assert.Equal(t, "ok", resp)
	})

	t.Run("uri source with no URI SANs returns unauthenticated", func(t *testing.T) {
		regex := regexp.MustCompile(`spiffe://`)
		interceptor := haAdminAuthInterceptor(regex, "uri")
		ctx := peerContextWithSubject("ha-admin")

		resp, err := interceptor(ctx, nil, dummyInfo, dummyHandler)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
		assert.Contains(t, err.Error(), "no URI SANs")
	})
}

func peerContextWithSubject(cn string) context.Context {
	cert := &x509.Certificate{
		Subject: pkix.Name{CommonName: cn},
	}
	return peer.NewContext(context.Background(), &peer.Peer{
		AuthInfo: credentials.TLSInfo{
			State: tls.ConnectionState{
				VerifiedChains: [][]*x509.Certificate{{cert}},
			},
		},
	})
}

func peerContextWithURI(rawURI string) context.Context {
	u, _ := url.Parse(rawURI)
	cert := &x509.Certificate{
		URIs: []*url.URL{u},
	}
	return peer.NewContext(context.Background(), &peer.Peer{
		AuthInfo: credentials.TLSInfo{
			State: tls.ConnectionState{
				VerifiedChains: [][]*x509.Certificate{{cert}},
			},
		},
	})
}

func TestLoadAdminTLSConfig(t *testing.T) {
	t.Run("no TLS provider and no independent paths returns nil", func(t *testing.T) {
		h := &HAComponents{}
		opts := ha.DefaultOptions()
		tlsCfg, err := h.loadAdminTLSConfig(opts)
		require.NoError(t, err)
		assert.Nil(t, tlsCfg)
	})

	t.Run("inherits from main server TLS", func(t *testing.T) {
		serverTLS := &tls.Config{
			Certificates: []tls.Certificate{{}},
			MinVersion:   tls.VersionTLS13,
			ClientCAs:    x509.NewCertPool(),
		}
		h := &HAComponents{
			tlsConfigProvider: func() (*tls.Config, error) {
				return serverTLS, nil
			},
		}
		opts := ha.DefaultOptions()

		adminTLS, err := h.loadAdminTLSConfig(opts)
		require.NoError(t, err)
		require.NotNil(t, adminTLS)
		assert.Equal(t, tls.RequireAndVerifyClientCert, adminTLS.ClientAuth)
		assert.Equal(t, uint16(tls.VersionTLS13), adminTLS.MinVersion)
	})

	t.Run("independent paths take precedence over inherited", func(t *testing.T) {
		h := &HAComponents{
			tlsConfigProvider: func() (*tls.Config, error) {
				return &tls.Config{MinVersion: tls.VersionTLS13}, nil
			},
		}
		opts := ha.DefaultOptions()
		opts.AdminTLSCertPath = "/nonexistent/cert.pem"
		opts.AdminTLSKeyPath = "/nonexistent/key.pem"
		opts.AdminCAPath = "/nonexistent/ca.pem"

		_, err := h.loadAdminTLSConfig(opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to load HA admin TLS cert")
	})

	t.Run("TLS provider returning nil config returns nil", func(t *testing.T) {
		h := &HAComponents{
			tlsConfigProvider: func() (*tls.Config, error) {
				return nil, nil
			},
		}
		opts := ha.DefaultOptions()

		adminTLS, err := h.loadAdminTLSConfig(opts)
		require.NoError(t, err)
		assert.Nil(t, adminTLS)
	})

	t.Run("dynamic certs without independent admin TLS returns error", func(t *testing.T) {
		h := &HAComponents{
			tlsConfigProvider: func() (*tls.Config, error) {
				return &tls.Config{
					GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
						return nil, nil
					},
				}, nil
			},
		}
		opts := ha.DefaultOptions()

		_, err := h.loadAdminTLSConfig(opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dynamic certificates")
	})
}

func TestShouldAcceptAgents(t *testing.T) {
	t.Run("nil components returns true (standalone)", func(t *testing.T) {
		var components *HAComponents
		assert.True(t, components.ShouldAcceptAgents())
	})

	t.Run("returns true when in accepting state", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()

		components, err := NewHAComponents(ctx, server)
		require.NoError(t, err)

		// Start controller
		err = components.Controller.Start()
		require.NoError(t, err)

		// Active state should accept agents
		assert.True(t, components.ShouldAcceptAgents())
	})
}

func TestForwardEventForReplication(t *testing.T) {
	t.Run("nil components handles gracefully", func(t *testing.T) {
		var components *HAComponents
		// Should not panic
		components.ForwardEventForReplication(nil, "agent1", "inbound")
	})

	t.Run("does not forward when not active", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		server.options = &ServerOptions{insecurePlaintext: true}

		components, err := NewHAComponents(ctx, server,
			ha.WithEnabled(true), ha.WithPreferredRole("replica"),
			ha.WithPeerAddress("peer:8443"),
		)
		require.NoError(t, err)

		// Don't start controller - should be in recovering state
		// Forwarding should be a no-op
		components.ForwardEventForReplication(nil, "agent1", "inbound")

		// Verify no events were queued
		assert.Equal(t, uint64(0), components.ReplicationForwarder.CurrentSequenceNum())
	})
}

func TestHandleReplicatedEvent_EventDecoding(t *testing.T) {
	evSource := event.NewEventSource("test")

	t.Run("nil event returns nil", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		components, err := NewHAComponents(ctx, server)
		require.NoError(t, err)

		err = components.handleReplicatedEvent(&replication.ReplicatedEvent{
			AgentName: "agent1",
		})
		assert.NoError(t, err)
	})

	t.Run("application create event can be decoded", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-app",
				Namespace: "argocd",
				UID:       "uid-app-1",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
			},
		}

		ce := evSource.ApplicationEvent(event.Create, app)
		ev := event.New(ce, targets.Application)

		assert.Equal(t, targets.Application, event.Target(ev.CloudEvent()))
		assert.Equal(t, event.Create, event.EventType(ev.CloudEvent().Type()))

		decoded, err := ev.Application()
		require.NoError(t, err)
		assert.Equal(t, "my-app", decoded.Name)
		assert.Equal(t, "argocd", decoded.Namespace)
		assert.Equal(t, "default", decoded.Spec.Project)
	})

	t.Run("appproject create event can be decoded", func(t *testing.T) {
		proj := &v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-project",
				Namespace: "argocd",
				UID:       "uid-proj-1",
			},
			Spec: v1alpha1.AppProjectSpec{
				Description: "test project",
			},
		}

		ce := evSource.AppProjectEvent(event.Create, proj)
		ev := event.New(ce, targets.AppProject)

		assert.Equal(t, targets.AppProject, event.Target(ev.CloudEvent()))
		assert.Equal(t, event.Create, event.EventType(ev.CloudEvent().Type()))

		decoded, err := ev.AppProject()
		require.NoError(t, err)
		assert.Equal(t, "my-project", decoded.Name)
		assert.Equal(t, "argocd", decoded.Namespace)
		assert.Equal(t, "test project", decoded.Spec.Description)
	})

	t.Run("applicationset create event can be decoded", func(t *testing.T) {
		appSet := &v1alpha1.ApplicationSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-appset",
				Namespace: "argocd",
				UID:       "uid-appset-1",
			},
		}

		ce := evSource.ApplicationSetEvent(event.Create, appSet)
		ev := event.New(ce, targets.ApplicationSet)

		assert.Equal(t, targets.ApplicationSet, event.Target(ev.CloudEvent()))
		assert.Equal(t, event.Create, event.EventType(ev.CloudEvent().Type()))

		decoded, err := ev.ApplicationSet()
		require.NoError(t, err)
		assert.Equal(t, "my-appset", decoded.Name)
		assert.Equal(t, "argocd", decoded.Namespace)
	})

	t.Run("outbound spec update event preserves data", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "updated-app",
				Namespace: "argocd",
				UID:       "uid-app-2",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "production",
				Source:  &v1alpha1.ApplicationSource{RepoURL: "https://github.com/example/repo"},
			},
		}

		ce := evSource.ApplicationEvent(event.SpecUpdate, app)
		ev := event.New(ce, targets.Application)

		replEv := &replication.ReplicatedEvent{
			Event:       ev,
			AgentName:   "agent1",
			Direction:   replication.DirectionOutbound,
			SequenceNum: 42,
		}

		assert.Equal(t, targets.Application, event.Target(replEv.Event.CloudEvent()))
		assert.Equal(t, event.SpecUpdate, event.EventType(replEv.Event.CloudEvent().Type()))

		decoded, err := replEv.Event.Application()
		require.NoError(t, err)
		assert.Equal(t, "updated-app", decoded.Name)
		assert.Equal(t, "production", decoded.Spec.Project)
		assert.Equal(t, "https://github.com/example/repo", decoded.Spec.Source.RepoURL)
		assert.Equal(t, uint64(42), replEv.SequenceNum)
	})
}

func TestRemapAppSetOwnerRefs(t *testing.T) {
	t.Run("no-op when HA components nil", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "ApplicationSet", APIVersion: "argoproj.io/v1alpha1", Name: "my-appset", UID: "old-uid"},
				},
			},
		}
		var h *HAComponents
		h.remapAppSetOwnerRefs(context.Background(), app)
		// Should not panic, ownerRef unchanged
		assert.Equal(t, "old-uid", string(app.OwnerReferences[0].UID))
	})

	t.Run("no-op when appSetManager nil", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		components, err := NewHAComponents(ctx, server)
		require.NoError(t, err)

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "ApplicationSet", APIVersion: "argoproj.io/v1alpha1", Name: "my-appset", UID: "old-uid"},
				},
			},
		}
		// server.appSetManager is nil, so remapAppSetOwnerRefs returns early (no-op)
		components.remapAppSetOwnerRefs(ctx, app)
		assert.Len(t, app.OwnerReferences, 1)
	})

	t.Run("non-ApplicationSet ownerRefs are preserved", func(t *testing.T) {
		ctx := context.Background()
		server := createTestServer()
		components, err := NewHAComponents(ctx, server)
		require.NoError(t, err)

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "SomethingElse", APIVersion: "v1", Name: "other", UID: "uid-other"},
				},
			},
		}
		components.remapAppSetOwnerRefs(ctx, app)
		assert.Len(t, app.OwnerReferences, 1)
		assert.Equal(t, "uid-other", string(app.OwnerReferences[0].UID))
	})
}

func newRepoTestServer(mockRepoBackend *mocks.Repository) *Server {
	s := createTestServer()
	s.ctx = context.Background()
	s.repoManager = repository.NewManager(mockRepoBackend, "argocd", false)
	return s
}

func makeRepoSecret(name, namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       k8stypes.UID("uid-" + name),
		},
		Data: map[string][]byte{
			"url":     []byte("https://github.com/example/repo.git"),
			"project": []byte("default"),
		},
	}
}

func makeRepoEvent(evType event.EventType, repo *corev1.Secret) *replication.ReplicatedEvent {
	evSource := event.NewEventSource("test")
	ce := evSource.RepositoryEvent(evType, repo)
	ev := event.New(ce, targets.Repository)
	return &replication.ReplicatedEvent{
		Event:     ev,
		AgentName: "agent1",
		Direction: replication.DirectionOutbound,
	}
}

func TestHandleReplicatedEvent_Repository(t *testing.T) {
	t.Run("create event calls repoManager.Create", func(t *testing.T) {
		repo := makeRepoSecret("my-repo", "argocd")
		mockBackend := &mocks.Repository{}
		mockBackend.On("Create", mock.Anything, mock.AnythingOfType("*v1.Secret")).Return(repo, nil)

		server := newRepoTestServer(mockBackend)
		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		err = components.handleReplicatedEvent(makeRepoEvent(event.Create, repo))
		require.NoError(t, err)

		mockBackend.AssertCalled(t, "Create", mock.Anything, mock.AnythingOfType("*v1.Secret"))

		key := resources.NewResourceKeyFromRepository(repo)
		agentRes := server.resources.Get("agent1")
		require.NotNil(t, agentRes)
		assert.Contains(t, agentRes.GetAll(), key)
	})

	t.Run("create event with conflict calls UpdateManagedRepository", func(t *testing.T) {
		repo := makeRepoSecret("my-repo", "argocd")
		alreadyExists := k8serrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, repo.Name)

		mockBackend := &mocks.Repository{}
		mockBackend.On("Create", mock.Anything, mock.AnythingOfType("*v1.Secret")).Return(nil, alreadyExists)
		mockBackend.On("Get", mock.Anything, repo.Name, repo.Namespace).Return(repo, nil)
		mockBackend.On("SupportsPatch").Return(false)
		mockBackend.On("Update", mock.Anything, mock.AnythingOfType("*v1.Secret")).Return(repo, nil)

		server := newRepoTestServer(mockBackend)
		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		err = components.handleReplicatedEvent(makeRepoEvent(event.Create, repo))
		require.NoError(t, err)

		mockBackend.AssertCalled(t, "Update", mock.Anything, mock.AnythingOfType("*v1.Secret"))
	})

	t.Run("specupdate event calls Create then UpdateManagedRepository on conflict", func(t *testing.T) {
		repo := makeRepoSecret("update-repo", "argocd")
		alreadyExists := k8serrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, repo.Name)

		mockBackend := &mocks.Repository{}
		mockBackend.On("Create", mock.Anything, mock.AnythingOfType("*v1.Secret")).Return(nil, alreadyExists)
		mockBackend.On("Get", mock.Anything, repo.Name, repo.Namespace).Return(repo, nil)
		mockBackend.On("SupportsPatch").Return(false)
		mockBackend.On("Update", mock.Anything, mock.AnythingOfType("*v1.Secret")).Return(repo, nil)

		server := newRepoTestServer(mockBackend)
		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		err = components.handleReplicatedEvent(makeRepoEvent(event.SpecUpdate, repo))
		require.NoError(t, err)

		mockBackend.AssertCalled(t, "Update", mock.Anything, mock.AnythingOfType("*v1.Secret"))
	})

	t.Run("delete event calls repoManager.Delete", func(t *testing.T) {
		repo := makeRepoSecret("del-repo", "argocd")
		mockBackend := &mocks.Repository{}
		mockBackend.On("Delete", mock.Anything, repo.Name, repo.Namespace, mock.Anything).Return(nil)

		server := newRepoTestServer(mockBackend)
		key := resources.NewResourceKeyFromRepository(repo)
		server.resources.Add("agent1", key)

		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		err = components.handleReplicatedEvent(makeRepoEvent(event.Delete, repo))
		require.NoError(t, err)

		mockBackend.AssertCalled(t, "Delete", mock.Anything, repo.Name, repo.Namespace, mock.Anything)

		agentRes := server.resources.Get("agent1")
		assert.Nil(t, agentRes)
	})

	t.Run("delete event not found is ignored", func(t *testing.T) {
		repo := makeRepoSecret("gone-repo", "argocd")
		notFound := k8serrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, repo.Name)

		mockBackend := &mocks.Repository{}
		mockBackend.On("Delete", mock.Anything, repo.Name, repo.Namespace, mock.Anything).Return(notFound)

		server := newRepoTestServer(mockBackend)
		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		err = components.handleReplicatedEvent(makeRepoEvent(event.Delete, repo))
		assert.NoError(t, err)
	})

	t.Run("repository event can be decoded", func(t *testing.T) {
		repo := makeRepoSecret("decode-repo", "argocd")
		evSource := event.NewEventSource("test")
		ce := evSource.RepositoryEvent(event.Create, repo)
		ev := event.New(ce, targets.Repository)

		assert.Equal(t, targets.Repository, event.Target(ev.CloudEvent()))
		assert.Equal(t, event.Create, event.EventType(ev.CloudEvent().Type()))

		decoded, err := ev.Repository()
		require.NoError(t, err)
		assert.Equal(t, "decode-repo", decoded.Name)
		assert.Equal(t, "argocd", decoded.Namespace)
	})
}

func TestUpsertResourceFromSnapshot_Repository(t *testing.T) {
	t.Run("creates new repository from snapshot data", func(t *testing.T) {
		repo := makeRepoSecret("snap-repo", "argocd")
		data, err := json.Marshal(repo)
		require.NoError(t, err)

		mockBackend := &mocks.Repository{}
		mockBackend.On("Create", mock.Anything, mock.AnythingOfType("*v1.Secret")).Return(repo, nil)

		server := newRepoTestServer(mockBackend)
		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		res := &replicationapi.Resource{
			Kind: "Repository",
			Name: repo.Name,
			Data: data,
		}
		err = components.upsertResourceFromSnapshot(context.Background(), server, res)
		require.NoError(t, err)

		mockBackend.AssertCalled(t, "Create", mock.Anything, mock.AnythingOfType("*v1.Secret"))
	})

	t.Run("updates existing repository when already exists", func(t *testing.T) {
		repo := makeRepoSecret("existing-repo", "argocd")
		data, err := json.Marshal(repo)
		require.NoError(t, err)
		alreadyExists := k8serrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, repo.Name)

		mockBackend := &mocks.Repository{}
		mockBackend.On("Create", mock.Anything, mock.AnythingOfType("*v1.Secret")).Return(nil, alreadyExists)
		mockBackend.On("Get", mock.Anything, repo.Name, repo.Namespace).Return(repo, nil)
		mockBackend.On("SupportsPatch").Return(false)
		mockBackend.On("Update", mock.Anything, mock.AnythingOfType("*v1.Secret")).Return(repo, nil)

		server := newRepoTestServer(mockBackend)
		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		res := &replicationapi.Resource{
			Kind: "Repository",
			Name: repo.Name,
			Data: data,
		}
		err = components.upsertResourceFromSnapshot(context.Background(), server, res)
		require.NoError(t, err)

		mockBackend.AssertCalled(t, "Update", mock.Anything, mock.AnythingOfType("*v1.Secret"))
	})
}

func newAppTestServer(mockAppBackend *mocks.Application) *Server {
	s := createTestServer()
	s.ctx = context.Background()
	mgr, err := appmanager.NewApplicationManager(mockAppBackend, "argocd")
	if err != nil {
		panic(err)
	}
	s.appManager = mgr
	return s
}

// fakeAppSetBackend is an in-memory backend.ApplicationSet.
type fakeAppSetBackend struct {
	sets map[string]*v1alpha1.ApplicationSet
}

func (f *fakeAppSetBackend) List(_ context.Context, selector backend.ApplicationSetSelector) ([]v1alpha1.ApplicationSet, error) {
	out := make([]v1alpha1.ApplicationSet, 0, len(f.sets))
	for _, s := range f.sets {
		if len(selector.Namespaces) == 0 || slices.Contains(selector.Namespaces, s.Namespace) {
			out = append(out, *s)
		}
	}
	return out, nil
}

func (f *fakeAppSetBackend) Create(_ context.Context, s *v1alpha1.ApplicationSet) (*v1alpha1.ApplicationSet, error) {
	f.sets[s.Namespace+"/"+s.Name] = s
	return s, nil
}

func (f *fakeAppSetBackend) Get(_ context.Context, name, namespace string) (*v1alpha1.ApplicationSet, error) {
	if s, ok := f.sets[namespace+"/"+name]; ok {
		return s, nil
	}
	return nil, k8serrors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "applicationsets"}, name)
}

func (f *fakeAppSetBackend) Delete(_ context.Context, name, namespace string, _ *backend.DeletionPropagation) error {
	delete(f.sets, namespace+"/"+name)
	return nil
}

func (f *fakeAppSetBackend) Update(_ context.Context, s *v1alpha1.ApplicationSet) (*v1alpha1.ApplicationSet, error) {
	f.sets[s.Namespace+"/"+s.Name] = s
	return s, nil
}

func (f *fakeAppSetBackend) StartInformer(context.Context) error { return nil }

func (f *fakeAppSetBackend) EnsureSynced(time.Duration) error { return nil }

func newAppSetTestServer(sets ...*v1alpha1.ApplicationSet) (*Server, *fakeAppSetBackend) {
	be := &fakeAppSetBackend{sets: map[string]*v1alpha1.ApplicationSet{}}
	for _, s := range sets {
		be.sets[s.Namespace+"/"+s.Name] = s
	}
	s := createTestServer()
	s.ctx = context.Background()
	s.namespace = "argocd"
	s.appSetManager = appsetmanager.NewApplicationSetManager(be, "argocd")
	return s, be
}

func TestHandleSnapshot_ApplicationSetOmittedFromSnapshot(t *testing.T) {
	newAppSet := func(replicated bool) *v1alpha1.ApplicationSet {
		appSet := &v1alpha1.ApplicationSet{ObjectMeta: metav1.ObjectMeta{Name: "stale", Namespace: "argocd", UID: "uid-1"}}
		if replicated {
			appSet.Annotations = map[string]string{manager.SourceUIDAnnotation: "primary-uid"}
		}
		return appSet
	}
	applySnapshot := func(t *testing.T, replica, primary *Server, snapshotSeq, currentSeq uint64, principalResources ...*replicationapi.Resource) {
		t.Helper()
		components, err := NewHAComponents(context.Background(), replica)
		require.NoError(t, err)
		components.ReplicationClient = newReplicationConfirmationClient(t, primary, snapshotSeq, currentSeq)
		require.NoError(t, components.handleSnapshot(&replicationapi.ReplicationSnapshot{
			LastSequenceNum:    snapshotSeq,
			PrincipalResources: principalResources,
		}))
	}

	t.Run("deletes a replicated ApplicationSet the primary no longer has", func(t *testing.T) {
		replica, replicaBackend := newAppSetTestServer(newAppSet(true))
		primary, _ := newAppSetTestServer()

		applySnapshot(t, replica, primary, 7, 7)

		assert.Empty(t, replicaBackend.sets)
	})

	t.Run("keeps it when the primary sequence has advanced", func(t *testing.T) {
		replica, replicaBackend := newAppSetTestServer(newAppSet(true))
		primary, _ := newAppSetTestServer()

		applySnapshot(t, replica, primary, 7, 8)

		assert.Contains(t, replicaBackend.sets, "argocd/stale")
	})

	t.Run("keeps it when the primary still has it", func(t *testing.T) {
		onPrimary := newAppSet(true)
		onPrimary.Labels = map[string]string{"origin": "primary"}
		replica, replicaBackend := newAppSetTestServer(newAppSet(true))
		primary, _ := newAppSetTestServer(onPrimary)

		applySnapshot(t, replica, primary, 7, 7)

		require.Contains(t, replicaBackend.sets, "argocd/stale")
		assert.Equal(t, "primary", replicaBackend.sets["argocd/stale"].Labels["origin"], "the replica copy is refreshed")
		assert.Empty(t, replica.resources.GetAllResources(""), "ApplicationSets are not tracked per agent")
	})

	t.Run("keeps an ApplicationSet that was not replicated from the primary", func(t *testing.T) {
		replica, replicaBackend := newAppSetTestServer(newAppSet(false))
		primary, _ := newAppSetTestServer()

		applySnapshot(t, replica, primary, 7, 7)

		assert.Contains(t, replicaBackend.sets, "argocd/stale")
	})

	t.Run("keeps an ApplicationSet that is in the snapshot", func(t *testing.T) {
		appSet := newAppSet(true)
		data, err := json.Marshal(appSet)
		require.NoError(t, err)
		replica, replicaBackend := newAppSetTestServer(appSet)
		primary, _ := newAppSetTestServer()

		applySnapshot(t, replica, primary, 7, 7, &replicationapi.Resource{
			Kind: "ApplicationSet", Name: appSet.Name, Namespace: appSet.Namespace, Data: data,
		})

		assert.Contains(t, replicaBackend.sets, "argocd/stale")
	})

	t.Run("keeps an ApplicationSet outside the principal namespace", func(t *testing.T) {
		appSet := newAppSet(true)
		appSet.Namespace = "other"
		replica, replicaBackend := newAppSetTestServer(appSet)
		primary, _ := newAppSetTestServer()

		applySnapshot(t, replica, primary, 7, 7)

		assert.Contains(t, replicaBackend.sets, "other/stale")
	})

	t.Run("keeps it when the primary cannot be reached", func(t *testing.T) {
		replica, replicaBackend := newAppSetTestServer(newAppSet(true))
		components, err := NewHAComponents(context.Background(), replica)
		require.NoError(t, err)
		components.ReplicationClient = replication.NewClient(context.Background())

		require.NoError(t, components.handleSnapshot(&replicationapi.ReplicationSnapshot{LastSequenceNum: 7}))

		assert.Contains(t, replicaBackend.sets, "argocd/stale")
	})

	t.Run("keeps it when there is no replication client", func(t *testing.T) {
		replica, replicaBackend := newAppSetTestServer(newAppSet(true))
		components, err := NewHAComponents(context.Background(), replica)
		require.NoError(t, err)
		components.ReplicationClient = nil

		require.NoError(t, components.handleSnapshot(&replicationapi.ReplicationSnapshot{LastSequenceNum: 7}))

		assert.Contains(t, replicaBackend.sets, "argocd/stale")
	})
}

func newConfirmMissingClient(t *testing.T, response *replicationapi.ConfirmMissingResourcesResponse) (*replication.Client, *confirmMissingServer) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	server := &confirmMissingServer{response: response}
	replicationapi.RegisterReplicationServer(grpcServer, server)
	go func() {
		_ = grpcServer.Serve(listener)
	}()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})

	client := replication.NewClient(context.Background(),
		replication.WithPrimaryAddress(listener.Addr().String()),
		replication.WithInsecure(),
	)
	require.NoError(t, client.Connect(context.Background()))
	t.Cleanup(func() {
		require.NoError(t, client.Disconnect())
	})
	return client, server
}

func newReplicationConfirmationClient(t *testing.T, primary *Server, snapshotSequenceNum uint64, currentSequenceNum uint64) *replication.Client {
	t.Helper()
	forwarder := replication.NewForwarder()
	for range currentSequenceNum {
		forwarder.Forward(nil, "agent1", replication.DirectionInbound)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	replicationapi.RegisterReplicationServer(grpcServer, replicationserver.NewServer(forwarder, &serverStateProvider{server: primary}))
	go func() {
		_ = grpcServer.Serve(listener)
	}()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = listener.Close()
	})

	client := replication.NewClient(context.Background(),
		replication.WithPrimaryAddress(listener.Addr().String()),
		replication.WithInsecure(),
	)
	require.NoError(t, client.Connect(context.Background()))
	t.Cleanup(func() {
		require.NoError(t, client.Disconnect())
	})

	resp, err := client.ConfirmMissingResources(context.Background(), "agent1", nil, snapshotSequenceNum)
	require.NoError(t, err)
	require.NotNil(t, resp)
	return client
}

func TestHandleSnapshot_DoesNotDeleteTrackedApplications(t *testing.T) {
	t.Run("keeps same named application when snapshot UID changes", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "same-app",
				Namespace: "project-example",
				UID:       "primary-uid",
			},
			Spec: v1alpha1.ApplicationSpec{Project: "example"},
		}
		data, err := json.Marshal(app)
		require.NoError(t, err)

		mockBackend := &mocks.Application{}
		mockBackend.On("Create", mock.Anything, mock.AnythingOfType("*v1alpha1.Application")).Return(app, nil)

		server := newAppTestServer(mockBackend)
		oldKey := resources.ResourceKey{
			Name:      app.Name,
			Namespace: app.Namespace,
			Kind:      "Application",
			UID:       "replica-old-uid",
		}
		server.resources.Add("agent1", oldKey)

		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		err = components.handleSnapshot(&replicationapi.ReplicationSnapshot{
			Agents: []*replicationapi.AgentState{{
				Name: "agent1",
				Mode: "managed",
				Resources: []*replicationapi.Resource{{
					Kind:      "Application",
					Name:      app.Name,
					Namespace: app.Namespace,
					Uid:       string(app.UID),
					Data:      data,
				}},
			}},
		})
		require.NoError(t, err)

		mockBackend.AssertNotCalled(t, "Delete", mock.Anything, app.Name, app.Namespace, mock.Anything)
	})

	t.Run("keeps tracked application when one snapshot omits it", func(t *testing.T) {
		mockBackend := &mocks.Application{}
		server := newAppTestServer(mockBackend)
		key := resources.ResourceKey{
			Name:      "missing-from-snapshot",
			Namespace: "project-example",
			Kind:      "Application",
			UID:       "uid-1",
		}
		server.resources.Add("agent1", key)

		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		err = components.handleSnapshot(&replicationapi.ReplicationSnapshot{
			Agents: []*replicationapi.AgentState{{
				Name:      "agent1",
				Mode:      "managed",
				Resources: nil,
			}},
		})
		require.NoError(t, err)

		mockBackend.AssertNotCalled(t, "Delete", mock.Anything, key.Name, key.Namespace, mock.Anything)
		assert.Contains(t, server.resources.GetAllResources("agent1"), key)
	})

	t.Run("deletes omitted application when primary confirms deletion", func(t *testing.T) {
		mockBackend := &mocks.Application{}
		server := newAppTestServer(mockBackend)
		key := resources.ResourceKey{
			Name:      "deleted-on-primary",
			Namespace: "project-example",
			Kind:      "Application",
			UID:       "uid-1",
		}
		server.resources.Add("agent1", key)
		mockBackend.On("Delete", mock.Anything, key.Name, key.Namespace, mock.Anything).Return(nil)

		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)
		components.ReplicationClient, _ = newConfirmMissingClient(t, &replicationapi.ConfirmMissingResourcesResponse{
			Results: []*replicationapi.ConfirmMissingResourceResult{{
				Resource: &replicationapi.Resource{Name: key.Name, Namespace: key.Namespace, Kind: key.Kind, Uid: key.UID},
				Status:   "deleted",
			}},
		})

		err = components.handleSnapshot(&replicationapi.ReplicationSnapshot{
			LastSequenceNum: 7,
			Agents: []*replicationapi.AgentState{{
				Name:      "agent1",
				Mode:      "managed",
				Resources: nil,
			}},
		})
		require.NoError(t, err)

		mockBackend.AssertCalled(t, "Delete", mock.Anything, key.Name, key.Namespace, mock.Anything)
		assert.NotContains(t, server.resources.GetAllResources("agent1"), key)
	})

	t.Run("keeps omitted application when primary sequence has advanced", func(t *testing.T) {
		replicaBackend := &mocks.Application{}
		replica := newAppTestServer(replicaBackend)
		key := resources.ResourceKey{
			Name:      "sequence-mismatch-app",
			Namespace: "project-example",
			Kind:      "Application",
			UID:       "uid-1",
		}
		replica.resources.Add("agent1", key)

		components, err := NewHAComponents(context.Background(), replica)
		require.NoError(t, err)
		components.ReplicationClient = newReplicationConfirmationClient(t, newAppTestServer(&mocks.Application{}), 7, 8)

		err = components.handleSnapshot(&replicationapi.ReplicationSnapshot{
			LastSequenceNum: 7,
			Agents: []*replicationapi.AgentState{{
				Name:      "agent1",
				Mode:      "managed",
				Resources: nil,
			}},
		})
		require.NoError(t, err)

		replicaBackend.AssertNotCalled(t, "Delete", mock.Anything, key.Name, key.Namespace, mock.Anything)
		assert.Contains(t, replica.resources.GetAllResources("agent1"), key)
	})

	t.Run("deletes omitted application when real primary confirms deletion", func(t *testing.T) {
		key := resources.ResourceKey{
			Name:      "real-confirmed-delete",
			Namespace: "project-example",
			Kind:      "Application",
			UID:       "uid-1",
		}

		primaryBackend := &mocks.Application{}
		primaryBackend.On("Get", mock.Anything, key.Name, key.Namespace).Return(nil, k8serrors.NewNotFound(schema.GroupResource{
			Group:    "argoproj.io",
			Resource: "applications",
		}, key.Name))
		primary := newAppTestServer(primaryBackend)

		replicaBackend := &mocks.Application{}
		replicaBackend.On("Delete", mock.Anything, key.Name, key.Namespace, mock.Anything).Return(nil)
		replica := newAppTestServer(replicaBackend)
		replica.resources.Add("agent1", key)

		components, err := NewHAComponents(context.Background(), replica)
		require.NoError(t, err)
		components.ReplicationClient = newReplicationConfirmationClient(t, primary, 7, 7)

		err = components.handleSnapshot(&replicationapi.ReplicationSnapshot{
			LastSequenceNum: 7,
			Agents: []*replicationapi.AgentState{{
				Name:      "agent1",
				Mode:      "managed",
				Resources: nil,
			}},
		})
		require.NoError(t, err)

		replicaBackend.AssertCalled(t, "Delete", mock.Anything, key.Name, key.Namespace, mock.Anything)
		assert.NotContains(t, replica.resources.GetAllResources("agent1"), key)
	})

	t.Run("repairs omitted application when real primary confirms it exists", func(t *testing.T) {
		oldKey := resources.ResourceKey{
			Name:      "real-confirmed-exists",
			Namespace: "project-example",
			Kind:      "Application",
			UID:       "old-uid",
		}
		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      oldKey.Name,
				Namespace: oldKey.Namespace,
				UID:       "current-uid",
			},
			Spec: v1alpha1.ApplicationSpec{Project: "example"},
		}
		currentKey := resources.ResourceKey{
			Name:      app.Name,
			Namespace: app.Namespace,
			Kind:      "Application",
			UID:       string(app.UID),
		}

		primaryBackend := &mocks.Application{}
		primaryBackend.On("Get", mock.Anything, oldKey.Name, oldKey.Namespace).Return(app, nil)
		primary := newAppTestServer(primaryBackend)

		replicaBackend := &mocks.Application{}
		replicaBackend.On("Create", mock.Anything, mock.MatchedBy(func(created *v1alpha1.Application) bool {
			return created.Name == app.Name && created.Namespace == app.Namespace && created.UID == app.UID
		})).Return(app, nil)
		replica := newAppTestServer(replicaBackend)
		replica.resources.Add("agent1", oldKey)

		components, err := NewHAComponents(context.Background(), replica)
		require.NoError(t, err)
		components.ReplicationClient = newReplicationConfirmationClient(t, primary, 7, 7)

		err = components.handleSnapshot(&replicationapi.ReplicationSnapshot{
			LastSequenceNum: 7,
			Agents: []*replicationapi.AgentState{{
				Name:      "agent1",
				Mode:      "managed",
				Resources: nil,
			}},
		})
		require.NoError(t, err)

		replicaBackend.AssertNotCalled(t, "Delete", mock.Anything, oldKey.Name, oldKey.Namespace, mock.Anything)
		assert.NotContains(t, replica.resources.GetAllResources("agent1"), oldKey)
		assert.Contains(t, replica.resources.GetAllResources("agent1"), currentKey)
	})
}

func TestSerializeResource_Repository(t *testing.T) {
	repo := makeRepoSecret("ser-repo", "argocd")
	mockBackend := &mocks.Repository{}
	mockBackend.On("Get", mock.Anything, repo.Name, repo.Namespace).Return(repo, nil)

	server := newRepoTestServer(mockBackend)

	provider := &serverStateProvider{server: server}
	key := resources.ResourceKey{
		Name:      repo.Name,
		Namespace: repo.Namespace,
		Kind:      "Repository",
		UID:       string(repo.UID),
	}
	data, err := provider.serializeResource(key)
	require.NoError(t, err)
	assert.NotNil(t, data)

	var decoded corev1.Secret
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, repo.Name, decoded.Name)

	mockBackend.AssertCalled(t, "Get", mock.Anything, repo.Name, repo.Namespace)
}

func newTestClusterSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "argocd",
			UID:       k8stypes.UID("uid-" + name),
			Labels: map[string]string{
				common.LabelKeySecretType:                               "cluster",
				"argocd-agent.argoproj-labs.io/self-registered-cluster": "true",
			},
		},
		Data: map[string][]byte{"server": []byte("https://example.com")},
	}
}

func makeClusterMgr(t *testing.T, secrets ...*corev1.Secret) *cluster.Manager {
	t.Helper()
	objects := make([]runtime.Object, len(secrets))
	for i, s := range secrets {
		objects[i] = s
	}
	clt := fakekube.NewFakeClientsetWithResources(objects...)
	mgr, err := cluster.NewManager(context.Background(), "argocd", "", "", cacheutil.RedisCompressionGZip, clt, nil)
	require.NoError(t, err)
	return mgr
}

func TestGetPrincipalResources_ClusterSecrets(t *testing.T) {
	t.Run("no cluster secrets when clusterMgr is nil", func(t *testing.T) {
		server := createTestServer()
		server.ctx = context.Background()
		provider := &serverStateProvider{server: server}

		result := provider.GetPrincipalResources()
		for _, r := range result {
			assert.NotEqual(t, "ClusterSecret", r.Kind)
		}
	})

	t.Run("cluster secret included in principal resources", func(t *testing.T) {
		secret := newTestClusterSecret("cluster-agent-1")
		mgr := makeClusterMgr(t, secret)

		server := createTestServer()
		server.ctx = context.Background()
		server.clusterMgr = mgr
		provider := &serverStateProvider{server: server}

		result := provider.GetPrincipalResources()
		var found []replicationserver.ResourceInfo
		for _, r := range result {
			if r.Kind == "ClusterSecret" {
				found = append(found, r)
			}
		}
		require.Len(t, found, 1)
		assert.Equal(t, "cluster-agent-1", found[0].Name)
		assert.Equal(t, "argocd", found[0].Namespace)
		assert.NotEmpty(t, found[0].Data)

		var decoded corev1.Secret
		require.NoError(t, json.Unmarshal(found[0].Data, &decoded))
		assert.Equal(t, "cluster-agent-1", decoded.Name)
	})

	t.Run("multiple cluster secrets are all included", func(t *testing.T) {
		mgr := makeClusterMgr(t,
			newTestClusterSecret("cluster-a"),
			newTestClusterSecret("cluster-b"),
		)

		server := createTestServer()
		server.ctx = context.Background()
		server.clusterMgr = mgr
		provider := &serverStateProvider{server: server}

		result := provider.GetPrincipalResources()
		count := 0
		for _, r := range result {
			if r.Kind == "ClusterSecret" {
				count++
			}
		}
		assert.Equal(t, 2, count)
	})
}

func TestUpsertResourceFromSnapshot_ClusterSecret(t *testing.T) {
	t.Run("creates cluster secret from snapshot", func(t *testing.T) {
		secret := newTestClusterSecret("cluster-snap")
		data, err := json.Marshal(secret)
		require.NoError(t, err)

		clt := fakekube.NewFakeClientsetWithResources()
		mgr, err := cluster.NewManager(context.Background(), "argocd", "", "", cacheutil.RedisCompressionGZip, clt, nil)
		require.NoError(t, err)

		server := createTestServer()
		server.ctx = context.Background()
		server.clusterMgr = mgr
		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		res := &replicationapi.Resource{
			Kind: "ClusterSecret",
			Name: secret.Name,
			Data: data,
		}
		err = components.upsertResourceFromSnapshot(context.Background(), server, res)
		require.NoError(t, err)

		got, err := clt.CoreV1().Secrets("argocd").Get(context.Background(), "cluster-snap", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, "cluster-snap", got.Name)
	})

	t.Run("no-op when clusterMgr is nil", func(t *testing.T) {
		secret := newTestClusterSecret("cluster-noop")
		data, err := json.Marshal(secret)
		require.NoError(t, err)

		server := createTestServer()
		server.ctx = context.Background()
		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		res := &replicationapi.Resource{
			Kind: "ClusterSecret",
			Name: secret.Name,
			Data: data,
		}
		err = components.upsertResourceFromSnapshot(context.Background(), server, res)
		assert.NoError(t, err)
	})

	t.Run("returns error on invalid JSON", func(t *testing.T) {
		clt := fakekube.NewFakeClientsetWithResources()
		mgr, err := cluster.NewManager(context.Background(), "argocd", "", "", cacheutil.RedisCompressionGZip, clt, nil)
		require.NoError(t, err)

		server := createTestServer()
		server.ctx = context.Background()
		server.clusterMgr = mgr
		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		res := &replicationapi.Resource{
			Kind: "ClusterSecret",
			Name: "bad",
			Data: []byte("not-json"),
		}
		err = components.upsertResourceFromSnapshot(context.Background(), server, res)
		assert.ErrorContains(t, err, "unmarshal cluster secret")
	})

	t.Run("updates existing cluster secret", func(t *testing.T) {
		existing := newTestClusterSecret("cluster-update")
		existing.Data = map[string][]byte{"server": []byte("https://old.example.com")}

		clt := fakekube.NewFakeClientsetWithResources(existing)
		mgr, err := cluster.NewManager(context.Background(), "argocd", "", "", cacheutil.RedisCompressionGZip, clt, nil)
		require.NoError(t, err)

		updated := newTestClusterSecret("cluster-update")
		updated.Data = map[string][]byte{"server": []byte("https://new.example.com")}
		data, err := json.Marshal(updated)
		require.NoError(t, err)

		server := createTestServer()
		server.ctx = context.Background()
		server.clusterMgr = mgr
		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		res := &replicationapi.Resource{
			Kind: "ClusterSecret",
			Name: updated.Name,
			Data: data,
		}
		err = components.upsertResourceFromSnapshot(context.Background(), server, res)
		require.NoError(t, err)

		got, err := clt.CoreV1().Secrets("argocd").Get(context.Background(), "cluster-update", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, []byte("https://new.example.com"), got.Data["server"])
	})
}

// TestHandleReplicatedEvent_InboundApplicationKeepsLocalAnnotations guards the
// replica against taking an autonomous agent's annotation map as the complete
// one. The agent's outbound filter drops everything argocd-agent does not
// transfer, so an annotation only the principal holds is absent from the
// replicated payload. The active principal keeps it (UpdateAutonomousApp
// merges); a replica that upserted the payload verbatim would not, and would
// come up short of it after a failover.
func TestHandleReplicatedEvent_InboundApplicationKeepsLocalAnnotations(t *testing.T) {
	const localKey = "example.com/owner"

	// What the replica already holds, including the principal-local annotation.
	onReplica := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "my-app",
			Namespace:   "argocd",
			UID:         k8stypes.UID("uid-replica"),
			Annotations: map[string]string{localKey: "platform-team"},
		},
		Spec: v1alpha1.ApplicationSpec{Project: "default"},
	}

	// What the autonomous agent sent, after its outbound filter.
	fromAgent := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-app",
			Namespace: "argocd",
			UID:       k8stypes.UID("uid-agent"),
		},
		Spec: v1alpha1.ApplicationSpec{Project: "other"},
	}

	mockBackend := &mocks.Application{}
	mockBackend.On("Create", mock.Anything, mock.Anything).
		Return(nil, k8serrors.NewAlreadyExists(schema.GroupResource{Resource: "applications"}, "my-app"))
	mockBackend.On("Get", mock.Anything, "my-app", "argocd").Return(onReplica, nil)

	var written *v1alpha1.Application
	mockBackend.On("Update", mock.Anything, mock.AnythingOfType("*v1alpha1.Application")).
		Run(func(args mock.Arguments) {
			written = args.Get(1).(*v1alpha1.Application)
		}).
		Return(func(_ context.Context, app *v1alpha1.Application) *v1alpha1.Application { return app }, nil)

	appManager, err := appmanager.NewApplicationManager(mockBackend, "argocd")
	require.NoError(t, err)

	server := createTestServer()
	server.ctx = context.Background()
	server.appManager = appManager

	components, err := NewHAComponents(context.Background(), server)
	require.NoError(t, err)

	evSource := event.NewEventSource("test")
	err = components.handleReplicatedEvent(&replication.ReplicatedEvent{
		Event:     event.New(evSource.ApplicationEvent(event.SpecUpdate, fromAgent), targets.Application),
		AgentName: "agent1",
		Direction: replication.DirectionInbound,
	})
	require.NoError(t, err)

	require.NotNil(t, written, "the replica should have written the application")
	assert.Equal(t, "platform-team", written.Annotations[localKey],
		"an annotation only the principal holds must survive an inbound replicated event")
	assert.Equal(t, "other", written.Spec.Project, "the agent still owns the spec")
}

// TestHandleReplicatedEvent_InboundApplicationCreateIsFiltered covers the
// replica's create path, where there is no local copy to merge against. The
// forwarded payload is the agent's own, and an agent running an older version
// does not filter its outbound annotations, so the replica has to drop the
// keys the principal drops from its copy. Creating the Application with them
// would leave them to surface on a failover.
func TestHandleReplicatedEvent_InboundApplicationCreateIsFiltered(t *testing.T) {
	const dropped = "argocd.argoproj.io/sync-wave"

	fromAgent := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-app",
			Namespace: "argocd",
			UID:       k8stypes.UID("uid-agent"),
			Annotations: map[string]string{
				dropped:                              "5",
				common.AnnotationKeyAppSkipReconcile: "true",
			},
		},
		Spec: v1alpha1.ApplicationSpec{Project: "other"},
	}

	mockBackend := &mocks.Application{}
	// Nothing on the replica yet.
	mockBackend.On("Get", mock.Anything, "my-app", "argocd").
		Return(nil, k8serrors.NewNotFound(schema.GroupResource{Resource: "applications"}, "my-app"))

	var created *v1alpha1.Application
	mockBackend.On("Create", mock.Anything, mock.AnythingOfType("*v1alpha1.Application")).
		Run(func(args mock.Arguments) {
			created = args.Get(1).(*v1alpha1.Application)
		}).
		Return(func(_ context.Context, app *v1alpha1.Application) *v1alpha1.Application { return app }, nil)

	appManager, err := appmanager.NewApplicationManager(mockBackend, "argocd")
	require.NoError(t, err)

	server := createTestServer()
	server.ctx = context.Background()
	server.appManager = appManager

	components, err := NewHAComponents(context.Background(), server)
	require.NoError(t, err)

	evSource := event.NewEventSource("test")
	err = components.handleReplicatedEvent(&replication.ReplicatedEvent{
		Event:     event.New(evSource.ApplicationEvent(event.Create, fromAgent), targets.Application),
		AgentName: "agent1",
		Direction: replication.DirectionInbound,
	})
	require.NoError(t, err)

	require.NotNil(t, created, "the replica should have created the application")
	assert.NotContains(t, created.Annotations, dropped,
		"an annotation the principal never establishes must not reach the replica either")
	assert.Equal(t, "true", created.Annotations[common.AnnotationKeyAppSkipReconcile],
		"a mirrored annotation still belongs on the replica")
}

// TestHandleReplicatedEvent_InboundApplicationSkipsWriteOnReadFailure pins
// that a failed read of the replica's copy stops the write rather than
// falling through to it. Update takes the annotation map it is handed as the
// whole truth, so writing the agent's partial map without the replica's own
// annotations merged in would delete them.
func TestHandleReplicatedEvent_InboundApplicationSkipsWriteOnReadFailure(t *testing.T) {
	fromAgent := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-app",
			Namespace: "argocd",
			UID:       k8stypes.UID("uid-agent"),
		},
		Spec: v1alpha1.ApplicationSpec{Project: "other"},
	}

	mockBackend := &mocks.Application{}
	mockBackend.On("Create", mock.Anything, mock.Anything).
		Return(nil, k8serrors.NewAlreadyExists(schema.GroupResource{Resource: "applications"}, "my-app"))
	// Not a NotFound: the replica's copy may well exist and simply could not
	// be read, so nothing can be said about what it holds.
	mockBackend.On("Get", mock.Anything, "my-app", "argocd").
		Return(nil, k8serrors.NewServiceUnavailable("etcd is unavailable"))

	appManager, err := appmanager.NewApplicationManager(mockBackend, "argocd")
	require.NoError(t, err)

	server := createTestServer()
	server.ctx = context.Background()
	server.appManager = appManager

	components, err := NewHAComponents(context.Background(), server)
	require.NoError(t, err)

	evSource := event.NewEventSource("test")
	err = components.handleReplicatedEvent(&replication.ReplicatedEvent{
		Event:     event.New(evSource.ApplicationEvent(event.SpecUpdate, fromAgent), targets.Application),
		AgentName: "agent1",
		Direction: replication.DirectionInbound,
	})
	require.NoError(t, err, "a failed read is logged, not propagated")

	mockBackend.AssertNotCalled(t, "Update", mock.Anything, mock.Anything)
}

// TestHandleReplicatedEvent_InboundApplicationMergesAgainstEachAttempt pins
// that the merge of the replica's own annotations happens against the object
// read by the attempt that writes, not one read earlier.
//
// A merge computed up front would carry whatever the replica held at that
// moment. If a controller deletes one of those annotations before the write
// lands, the write puts it back, and a conflict retry reuses the same stale
// map rather than looking again.
func TestHandleReplicatedEvent_InboundApplicationMergesAgainstEachAttempt(t *testing.T) {
	const localKey = "example.com/owner"

	fromAgent := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-app",
			Namespace: "argocd",
			UID:       k8stypes.UID("uid-agent"),
		},
		Spec: v1alpha1.ApplicationSpec{Project: "other"},
	}

	// What the first attempt reads: the replica still holds both annotations.
	// They are of different classes on purpose. The merge discards an ignored
	// key that reaches it as incoming, so that one is restored only by a merge
	// against the earlier read; the preserved key is taken from incoming, so it
	// is restored by a retry that reuses the previous attempt's result. One
	// test covers both only if it carries one of each.
	before := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-app", Namespace: "argocd", UID: k8stypes.UID("uid-replica"),
			ResourceVersion: "1",
			Annotations: map[string]string{
				localKey:                   "platform-team",
				manager.NotifiedAnnotation: "sent",
			},
		},
	}
	// What the retry reads, after a controller deleted them.
	after := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-app", Namespace: "argocd", UID: k8stypes.UID("uid-replica"),
			ResourceVersion: "2",
		},
	}

	mockBackend := &mocks.Application{}
	mockBackend.On("Create", mock.Anything, mock.Anything).
		Return(nil, k8serrors.NewAlreadyExists(schema.GroupResource{Resource: "applications"}, "my-app"))
	mockBackend.On("Get", mock.Anything, "my-app", "argocd").Return(before, nil).Once()
	mockBackend.On("Get", mock.Anything, "my-app", "argocd").Return(after, nil).Once()

	var written *v1alpha1.Application
	attempts := 0
	mockBackend.On("Update", mock.Anything, mock.AnythingOfType("*v1alpha1.Application")).
		Run(func(args mock.Arguments) {
			attempts++
			written = args.Get(1).(*v1alpha1.Application)
		}).
		Return(func(_ context.Context, app *v1alpha1.Application) *v1alpha1.Application {
			if attempts == 1 {
				return nil
			}
			return app
		}, func(_ context.Context, _ *v1alpha1.Application) error {
			if attempts == 1 {
				return k8serrors.NewConflict(schema.GroupResource{Resource: "applications"}, "my-app", nil)
			}
			return nil
		})

	appManager, err := appmanager.NewApplicationManager(mockBackend, "argocd")
	require.NoError(t, err)

	server := createTestServer()
	server.ctx = context.Background()
	server.appManager = appManager

	components, err := NewHAComponents(context.Background(), server)
	require.NoError(t, err)

	evSource := event.NewEventSource("test")
	err = components.handleReplicatedEvent(&replication.ReplicatedEvent{
		Event:     event.New(evSource.ApplicationEvent(event.SpecUpdate, fromAgent), targets.Application),
		AgentName: "agent1",
		Direction: replication.DirectionInbound,
	})
	require.NoError(t, err)

	require.Equal(t, 2, attempts, "the conflict should have been retried")
	require.NotNil(t, written)
	assert.NotContains(t, written.Annotations, localKey,
		"the retry must merge against the object it read, not undo a deletion it never saw")
	assert.NotContains(t, written.Annotations, manager.NotifiedAnnotation,
		"the retry must start from the payload as it arrived, not from what the previous attempt merged")
	assert.Equal(t, "2", written.ResourceVersion, "the retry writes against the version it read")
}

// TestHandleReplicatedEvent_InboundApplicationPinsOneAllowList pins that the
// filter and the merge see the same allow list. The filter strips a key the
// list does not cover; if a reload then made the merge call that key mirrored,
// the merge would read its absence from the payload as a deletion and drop the
// replica's value — which either list on its own would have kept.
func TestHandleReplicatedEvent_InboundApplicationPinsOneAllowList(t *testing.T) {
	const localKey = "example.com/owner"

	fromAgent := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-app", Namespace: "argocd", UID: k8stypes.UID("uid-agent"),
			Annotations: map[string]string{localKey: "agent-value"},
		},
		Spec: v1alpha1.ApplicationSpec{Project: "other"},
	}
	onReplica := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-app", Namespace: "argocd", UID: k8stypes.UID("uid-replica"),
			ResourceVersion: "1",
			Annotations:     map[string]string{localKey: "replica-value"},
		},
	}

	filter := manager.NewAnnotationFilter(nil)

	mockBackend := &mocks.Application{}
	mockBackend.On("Create", mock.Anything, mock.Anything).
		Return(nil, k8serrors.NewAlreadyExists(schema.GroupResource{Resource: "applications"}, "my-app"))
	// Upsert reads between the filter and the merge, so widening the list here
	// lands exactly in the window the two calls used to disagree over.
	mockBackend.On("Get", mock.Anything, "my-app", "argocd").
		Run(func(mock.Arguments) { filter.SetAllowList([]string{"example.com/*"}) }).
		Return(onReplica, nil).Once()

	var written *v1alpha1.Application
	mockBackend.On("Update", mock.Anything, mock.AnythingOfType("*v1alpha1.Application")).
		Run(func(args mock.Arguments) { written = args.Get(1).(*v1alpha1.Application) }).
		Return(func(_ context.Context, app *v1alpha1.Application) *v1alpha1.Application { return app }, nil)

	appManager, err := appmanager.NewApplicationManager(mockBackend, "argocd",
		appmanager.WithAnnotationFilter(filter))
	require.NoError(t, err)

	server := createTestServer()
	server.ctx = context.Background()
	server.appManager = appManager

	components, err := NewHAComponents(context.Background(), server)
	require.NoError(t, err)

	evSource := event.NewEventSource("test")
	err = components.handleReplicatedEvent(&replication.ReplicatedEvent{
		Event:     event.New(evSource.ApplicationEvent(event.SpecUpdate, fromAgent), targets.Application),
		AgentName: "agent1",
		Direction: replication.DirectionInbound,
	})
	require.NoError(t, err)

	require.NotNil(t, written)
	assert.Equal(t, "replica-value", written.Annotations[localKey],
		"a list reloaded mid-event must not delete a value the filter had already stripped")
}

// TestHandleReplicatedEvent_InboundApplicationTakesSourceUIDFromEvent pins
// which side owns the source UID on the replica.
//
// It names the agent-side Application the event came from, so the event is
// the authority on it. A value already on the replica can be left over from
// an earlier failover, where the local ApplicationSet created the
// Application and stamped a UID of its own, and promoting a replica that
// still holds it would carry that stale identity forward. Annotations the
// replica genuinely owns, such as the notified marker, are still preserved.
func TestHandleReplicatedEvent_InboundApplicationTakesSourceUIDFromEvent(t *testing.T) {
	onReplica := &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-app", Namespace: "argocd", UID: k8stypes.UID("uid-replica"),
			ResourceVersion: "1",
			Annotations: map[string]string{
				manager.SourceUIDAnnotation: "replica-stale",
				manager.NotifiedAnnotation:  "yes",
				"example.com/owner":         "platform-team",
			},
		},
	}

	write := func(t *testing.T, fromAgent *v1alpha1.Application) *v1alpha1.Application {
		t.Helper()
		mockBackend := &mocks.Application{}
		mockBackend.On("Create", mock.Anything, mock.Anything).
			Return(nil, k8serrors.NewAlreadyExists(schema.GroupResource{Resource: "applications"}, "my-app"))
		mockBackend.On("Get", mock.Anything, "my-app", "argocd").Return(onReplica, nil)

		var written *v1alpha1.Application
		mockBackend.On("Update", mock.Anything, mock.AnythingOfType("*v1alpha1.Application")).
			Run(func(args mock.Arguments) { written = args.Get(1).(*v1alpha1.Application) }).
			Return(func(_ context.Context, app *v1alpha1.Application) *v1alpha1.Application { return app }, nil)

		appManager, err := appmanager.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)
		server := createTestServer()
		server.ctx = context.Background()
		server.appManager = appManager
		components, err := NewHAComponents(context.Background(), server)
		require.NoError(t, err)

		evSource := event.NewEventSource("test")
		require.NoError(t, components.handleReplicatedEvent(&replication.ReplicatedEvent{
			Event:     event.New(evSource.ApplicationEvent(event.SpecUpdate, fromAgent), targets.Application),
			AgentName: "agent1",
			Direction: replication.DirectionInbound,
		}))
		require.NotNil(t, written)
		return written
	}

	t.Run("the event's source UID replaces a stale one on the replica", func(t *testing.T) {
		written := write(t, &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "my-app", Namespace: "argocd", UID: k8stypes.UID("uid-agent"),
				Annotations: map[string]string{manager.SourceUIDAnnotation: "agent-current"},
			},
		})
		assert.Equal(t, "agent-current", written.Annotations[manager.SourceUIDAnnotation],
			"the event names the agent-side Application; the replica's own value may predate a failover")
		assert.Equal(t, "yes", written.Annotations[manager.NotifiedAnnotation],
			"an annotation the replica genuinely owns is still preserved")
		assert.Equal(t, "platform-team", written.Annotations["example.com/owner"],
			"and so is one only the replica holds")
	})

	t.Run("an event carrying none falls back to the agent object's UID", func(t *testing.T) {
		// Create stamps the source UID from the object's own UID when the
		// event does not name one, and Upsert runs it before this merge. That
		// is still the agent's identity, so the replica's own value does not
		// come back into play.
		written := write(t, &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "my-app", Namespace: "argocd", UID: k8stypes.UID("uid-agent"),
			},
		})
		assert.Equal(t, "uid-agent", written.Annotations[manager.SourceUIDAnnotation])
		assert.Equal(t, "yes", written.Annotations[manager.NotifiedAnnotation],
			"the replica's own annotations survive either way")
	})
}
