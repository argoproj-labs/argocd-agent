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
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math/big"
	"net"
	"os"
	"path"
	"testing"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/argocd/cluster"
	"github.com/argoproj-labs/argocd-agent/internal/backend"
	"github.com/argoproj-labs/argocd-agent/internal/backend/mocks"
	"github.com/argoproj-labs/argocd-agent/internal/config"
	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/event/targets"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/manager/application"
	"github.com/argoproj-labs/argocd-agent/internal/manager/appproject"
	"github.com/argoproj-labs/argocd-agent/internal/manager/gpgkey"
	"github.com/argoproj-labs/argocd-agent/internal/manager/repository"
	"github.com/argoproj-labs/argocd-agent/internal/metrics"
	"github.com/argoproj-labs/argocd-agent/internal/queue"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/internal/tlsutil"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj-labs/argocd-agent/principal/apis/eventstream"
	"github.com/argoproj-labs/argocd-agent/test/fake/kube"
	fakecerts "github.com/argoproj-labs/argocd-agent/test/fake/testcerts"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/credentials"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

var certTempl = x509.Certificate{
	SerialNumber:          big.NewInt(1),
	KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
	ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	BasicConstraintsValid: true,
	NotBefore:             time.Now().Add(-1 * time.Hour),
	NotAfter:              time.Now().Add(1 * time.Hour),
}

var testNamespace = "default"

func Test_ServerWithTLSConfig(t *testing.T) {
	tempDir := t.TempDir()
	t.Run("Valid TLS key pair", func(t *testing.T) {
		templ := certTempl
		fakecerts.WriteSelfSignedCert(t, "rsa", path.Join(tempDir, "test-cert"), templ)
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
			WithTLSKeyPairFromPath(path.Join(tempDir, "test-cert.crt"), path.Join(tempDir, "test-cert.key")),
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)
		tlsConfig, err := s.loadTLSConfig()
		assert.NoError(t, err)
		assert.NotNil(t, tlsConfig)
	})
	t.Run("Non-existing TLS key pair", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
			WithTLSKeyPairFromPath(path.Join(tempDir, "other-cert.crt"), path.Join(tempDir, "other-cert.key")),
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)
		tlsConfig, err := s.loadTLSConfig()
		assert.ErrorIs(t, err, os.ErrNotExist)
		assert.Nil(t, tlsConfig)
	})

	t.Run("Invalid TLS certificate", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
			WithTLSKeyPairFromPath("server_test.go", "server_test.go"),
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)
		require.NotNil(t, s)
		tlsConfig, err := s.loadTLSConfig()
		assert.ErrorContains(t, err, "failed to find any PEM data")
		assert.Nil(t, tlsConfig)
	})

	t.Run("With TLS Hot Reloading File Path", func(t *testing.T) {
		templ := certTempl
		fakecerts.WriteSelfSignedCert(t, "rsa", path.Join(tempDir, "test-cert"), templ)
		fakecerts.WriteSelfSignedCert(t, "rsa", path.Join(tempDir, "test-ca"), templ)
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
			WithTLSKeyPairFromPath(path.Join(tempDir, "test-cert.crt"), path.Join(tempDir, "test-cert.key")),
			WithTLSRootCaFromFile(path.Join(tempDir, "test-ca.crt")),
			WithTLSHotReload(true),
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)
		require.NotNil(t, s)
		require.IsType(t, &tlsutil.TLSFileProvider{}, s.tlsSource)
		tlsConfig, err := s.loadTLSConfig()
		assert.NoError(t, err)
		require.NotNil(t, tlsConfig)
		require.NotNil(t, tlsConfig.GetConfigForClient)
	})
	t.Run("With TLS Hot Reloading Kubernetes Secret", func(t *testing.T) {
		templ := certTempl
		testSecretName := "test-tls-secret"

		certPEM, keyPEM := fakecerts.CreateSelfSignedCert(t, "rsa", templ)
		tlsSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testNamespace,
				Name:      testSecretName,
			},
			Type: corev1.SecretTypeTLS,
			Data: map[string][]byte{
				"tls.crt": certPEM,
				"tls.key": keyPEM,
			},
		}

		kubeClient := kube.NewKubernetesFakeClientWithResources(tlsSecret)

		fakecerts.WriteSelfSignedCert(t, "rsa", path.Join(tempDir, "test-cert"), templ)
		s, err := NewServer(context.TODO(), kubeClient, testNamespace,
			WithTLSKeyPairFromSecret(kubeClient.Clientset, testNamespace, testSecretName),
			WithTLSHotReload(true),
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
		)

		require.NoError(t, err)
		require.NotNil(t, s)
		require.IsType(t, &tlsutil.TLSSecretProvider{}, s.tlsSource)
		tlsConfig, err := s.loadTLSConfig()
		assert.NoError(t, err)
		require.NotNil(t, tlsConfig)
		require.NotNil(t, tlsConfig.GetConfigForClient)
	})
}

// Test_ServerTLSCurvePreferences verifies that the principal enforces the
// configured curve preferences in real handshakes, with and without TLS hot
// reloading.
func Test_ServerTLSCurvePreferences(t *testing.T) {
	templ := certTempl
	templ.DNSNames = []string{"localhost"}

	// newServer returns a principal that allows only SecP384r1MLKEM1024, and
	// the base path of its certificate.
	newServer := func(t *testing.T, hotReload bool) (*Server, string) {
		t.Helper()
		certPath := path.Join(t.TempDir(), "tls")
		fakecerts.WriteSelfSignedCert(t, "rsa", certPath, templ)
		caPath := path.Join(t.TempDir(), "ca")
		caTempl := certTempl
		caTempl.IsCA = true
		fakecerts.WriteSelfSignedCert(t, "rsa", caPath, caTempl)
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
			WithTLSKeyPairFromPath(certPath+".crt", certPath+".key"),
			WithTLSRootCaFromFile(caPath+".crt"),
			WithTLSHotReload(hotReload),
			WithTLSCurvePreferences([]string{"SecP384r1MLKEM1024"}),
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)
		return s, certPath
	}

	// handshake connects to s with a client that offers curves, and returns
	// the client's connection state and the errors from both sides.
	handshake := func(t *testing.T, s *Server, certPath string, curves []tls.CurveID) (state tls.ConnectionState, clientErr, serverErr error) {
		t.Helper()
		serverConfig, err := s.ensureTLSConfig()
		require.NoError(t, err)
		roots, err := tlsutil.X509CertPoolFromFile(certPath + ".crt")
		require.NoError(t, err)

		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer l.Close()

		deadline := time.Now().Add(10 * time.Second)
		done := make(chan error, 1)
		go func() {
			conn, err := l.Accept()
			if err != nil {
				done <- err
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(deadline)
			// The gRPC listener uses the same credentials.
			_, _, err = credentials.NewTLS(serverConfig).ServerHandshake(conn)
			done <- err
		}()

		conn, err := net.Dial("tcp", l.Addr().String())
		require.NoError(t, err)
		defer conn.Close()
		_ = conn.SetDeadline(deadline)
		client := tls.Client(conn, &tls.Config{
			ServerName:       "localhost",
			RootCAs:          roots,
			CurvePreferences: curves,
			NextProtos:       []string{"h2"},
		})
		clientErr = client.Handshake()
		return client.ConnectionState(), clientErr, <-done
	}

	for _, hotReload := range []bool{true, false} {
		t.Run(fmt.Sprintf("hot reload %t", hotReload), func(t *testing.T) {
			s, certPath := newServer(t, hotReload)

			t.Run("negotiates SecP384r1MLKEM1024 with a default client", func(t *testing.T) {
				state, clientErr, serverErr := handshake(t, s, certPath, nil)
				require.NoError(t, clientErr)
				require.NoError(t, serverErr)
				assert.Equal(t, tls.SecP384r1MLKEM1024, state.CurveID)
				assert.Equal(t, uint16(tls.VersionTLS13), state.Version)
			})

			for _, curve := range []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521} {
				t.Run("refuses "+curve.String(), func(t *testing.T) {
					_, clientErr, serverErr := handshake(t, s, certPath, []tls.CurveID{curve})
					require.Error(t, clientErr)
					require.ErrorContains(t, serverErr, "no key exchanges supported by both client and server")
				})
			}
		})
	}

	t.Run("still enforced after the certificate is reloaded", func(t *testing.T) {
		s, certPath := newServer(t, true)

		// Connect before the reload, so that the handshakes after it reuse a
		// TLS config that was created with the previous certificate.
		state, clientErr, serverErr := handshake(t, s, certPath, nil)
		require.NoError(t, clientErr)
		require.NoError(t, serverErr)
		assert.Equal(t, templ.SerialNumber, state.PeerCertificates[0].SerialNumber)

		renewed := templ
		renewed.SerialNumber = big.NewInt(2)
		fakecerts.WriteSelfSignedCert(t, "rsa", certPath, renewed)
		require.NoError(t, s.tlsSource.Reload(context.Background()))

		state, clientErr, serverErr = handshake(t, s, certPath, nil)
		require.NoError(t, clientErr)
		require.NoError(t, serverErr)
		assert.Equal(t, renewed.SerialNumber, state.PeerCertificates[0].SerialNumber)
		assert.Equal(t, tls.SecP384r1MLKEM1024, state.CurveID)

		_, clientErr, serverErr = handshake(t, s, certPath, []tls.CurveID{tls.X25519MLKEM768})
		require.Error(t, clientErr)
		require.ErrorContains(t, serverErr, "no key exchanges supported by both client and server")
	})
}

func Test_NewServer(t *testing.T) {
	t.Run("Instantiate new server object with non-default options", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace, WithListenerAddress("0.0.0.0"), WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.NotEqual(t, defaultOptions(), s.options)
		assert.Equal(t, "0.0.0.0", s.options.address)
	})

	t.Run("Instantiate new server object with invalid option", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace, WithListenerPort(-1), WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		assert.Error(t, err)
		assert.Nil(t, s)
	})

	t.Run("Reject TLS 1.3-only curves when max version is TLS 1.2 and no fallback", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
			WithMinimumTLSVersion("tls1.2"),
			WithMaximumTLSVersion("tls1.2"),
			WithTLSCurvePreferences([]string{"X25519MLKEM768"}),
		)
		assert.Error(t, err)
		assert.Nil(t, s)
		assert.Contains(t, err.Error(), "no configured TLS curve preference is supported")
		assert.Contains(t, err.Error(), "maximum TLS version")
	})

	t.Run("Allow hybrid curve with classical fallback when max version is TLS 1.2", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
			WithMinimumTLSVersion("tls1.2"),
			WithMaximumTLSVersion("tls1.2"),
			WithTLSCurvePreferences([]string{"X25519MLKEM768", "X25519"}),
		)
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.Equal(t, []tls.CurveID{tls.X25519MLKEM768, tls.X25519}, s.options.tlsCurvePreferences)
	})

	t.Run("Redis proxy should be nil when disabled", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace, WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.Nil(t, s.redisProxy)
	})

	t.Run("Redis proxy should be created when not disabled", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace, WithGeneratedTokenSigningKey())
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.NotNil(t, s.redisProxy)
	})

	t.Run("Informer sync timeout should be configurable", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace, WithGeneratedTokenSigningKey(), WithInformerSyncTimeout(10*time.Second))
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.Equal(t, 10*time.Second, s.options.informerSyncTimeout)
	})

	t.Run("Informer sync timeout should default to 60s when not set", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace, WithGeneratedTokenSigningKey())
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.Equal(t, 60*time.Second, s.options.informerSyncTimeout)
	})

	t.Run("Agent registration manager should be initialized", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
		)
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.NotNil(t, s.agentRegistrationManager)
	})

	t.Run("Agent registration should be disabled by default", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
		)
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.False(t, s.agentRegistrationManager.IsSelfAgentRegistrationEnabled())
	})

	t.Run("Agent registration should be enabled when configured", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
			WithAgentRegistration(true),
		)
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.True(t, s.agentRegistrationManager.IsSelfAgentRegistrationEnabled())
	})

	t.Run("Resource proxy address should be configurable", func(t *testing.T) {
		s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
			WithResourceProxyAddress("custom-proxy:8443"),
		)
		assert.NoError(t, err)
		assert.NotNil(t, s)
		assert.Equal(t, "custom-proxy:8443", s.options.resourceProxyAddress)
	})
}

func Test_handleResyncOnConnect(t *testing.T) {
	s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
		WithGeneratedTokenSigningKey(),
		WithRedisProxyDisabled(),
	)
	s.kubeClient.RestConfig = &rest.Config{}
	require.NoError(t, err)
	s.events = event.NewEventSource("test")

	agent := types.NewAgent("test", types.AgentModeAutonomous.String())
	err = s.queues.Create(agent.Name())
	assert.Nil(t, err)

	t.Run("return if the agent is already synced", func(t *testing.T) {
		s.resyncStatus.resynced(agent.Name())

		err = s.handleResyncOnConnect(agent)
		assert.Nil(t, err)

		sendQ := s.queues.SendQ(agent.Name())
		assert.Zero(t, sendQ.Len())
	})

	t.Run("request SyncedResourceList in autonomous mode", func(t *testing.T) {
		s.resyncStatus = newResyncStatus()

		err = s.handleResyncOnConnect(agent)
		assert.Nil(t, err)

		sendQ := s.queues.SendQ(agent.Name())
		assert.Equal(t, 1, sendQ.Len())

		ev, shutdown := sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.SyncedResourceList.String(), ev.Type())
	})

	t.Run("request resource resync in managed mode", func(t *testing.T) {
		agent = types.NewAgent("test", types.AgentModeManaged.String())
		s.resyncStatus = newResyncStatus()

		err = s.handleResyncOnConnect(agent)
		assert.Nil(t, err)

		sendQ := s.queues.SendQ(agent.Name())
		assert.Equal(t, 1, sendQ.Len())

		ev, shutdown := sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.EventRequestResourceResync.String(), ev.Type())
	})
}

func Test_RunHandlersOnConnect(t *testing.T) {
	s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
		WithGeneratedTokenSigningKey(),
		WithRedisProxyDisabled(),
	)
	require.NoError(t, err)
	s.events = event.NewEventSource("test")

	expected := types.NewAgent("test", types.AgentModeAutonomous.String())

	output := make(chan types.Agent)

	s.handlersOnConnect = []handlersOnConnect{func(agent types.Agent) error {
		output <- types.NewAgent(agent.Name(), agent.Mode())
		return nil
	}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go s.RunHandlersOnConnect(ctx)

	s.notifyOnConnect <- expected

	got := <-output
	assert.Equal(t, expected, got)
}

func Test_ServerStartWithDefaultSyncTimeout(t *testing.T) {
	s, err := NewServer(context.TODO(), kube.NewKubernetesFakeClientWithApps(testNamespace), testNamespace,
		WithGeneratedTokenSigningKey(),
		WithRedisProxyDisabled(),
	)
	require.NoError(t, err)
	s.kubeClient.RestConfig = &rest.Config{}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	errch := make(chan error, 1)
	err = s.Start(ctx, errch)
	require.NoError(t, err)

	defer s.Shutdown()
}

func Test_SendCurrentStateToAgent(t *testing.T) {
	const agentName = "test-agent"
	const ns = "argocd"

	// newServer returns a Server obj with appropriate mock harness
	newServer := func(t *testing.T, mockProjBackend *mocks.AppProject, mockRepoBackend *mocks.Repository) *Server {
		t.Helper()
		t.Cleanup(func() {
			mockProjBackend.AssertExpectations(t)
			mockRepoBackend.AssertExpectations(t)
		})
		projMgr, err := appproject.NewAppProjectManager(mockProjBackend, ns)
		require.NoError(t, err)
		repoMgr := repository.NewManager(mockRepoBackend, ns, false)
		mockGPGKeyBackend := mocks.NewGPGKey(t)
		mockGPGKeyBackend.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(nil, k8serrors.NewNotFound(schema.GroupResource{Group: "", Resource: "configmaps"}, "argocd-gpg-keys-cm")).Maybe()
		gpgMgr := gpgkey.NewManager(mockGPGKeyBackend, ns)
		s := &Server{
			ctx:            context.Background(),
			namespace:      ns,
			queues:         queue.NewSendRecvQueues(),
			events:         event.NewEventSource("test"),
			projectManager: projMgr,
			repoManager:    repoMgr,
			gpgKeyManager:  gpgMgr,
			repoToAgents:   NewMapToSet(),
			projectToRepos: NewMapToSet(),
		}
		require.NoError(t, s.queues.Create(agentName))
		return s
	}

	// generateAppProject returns a simple AppProject with the given name, which allows Applications (et al) from agent namespace
	generateAppProject := func(name string) v1alpha1.AppProject {
		return v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: v1alpha1.AppProjectSpec{
				Destinations: []v1alpha1.ApplicationDestination{
					{Name: agentName, Namespace: "*", Server: "*"},
				},
				SourceNamespaces: []string{agentName},
			},
		}
	}

	// generateRepoSecret returns an simple Argo CD repository Secret for a given project
	generateRepoSecret := func(name, projectName string) corev1.Secret {
		return corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
				Labels: map[string]string{
					common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
				},
			},
			Data: map[string][]byte{
				"project": []byte(projectName),
			},
		}
	}

	t.Run("sends matching project to agent", func(t *testing.T) {
		proj := generateAppProject("proj1")

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, mock.Anything).Return([]corev1.Secret{}, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 1, sendQ.Len())

		ev, shutdown := sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
		assert.Equal(t, targets.AppProject.String(), ev.DataSchema())
	})

	t.Run("skips project that does not match the agent", func(t *testing.T) {
		proj := v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: "proj1", Namespace: ns},
			Spec: v1alpha1.AppProjectSpec{
				Destinations: []v1alpha1.ApplicationDestination{
					{Name: "other-agent", Namespace: "*", Server: "*"},
				},
				SourceNamespaces: []string{"other-agent"},
			},
		}

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, mock.Anything).Return([]corev1.Secret{}, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 0, sendQ.Len())
	})

	t.Run("skips project with SourceUIDAnnotation", func(t *testing.T) {
		proj := generateAppProject("proj1")
		proj.Annotations = map[string]string{manager.SourceUIDAnnotation: "some-uid"}

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, mock.Anything).Return([]corev1.Secret{}, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 0, sendQ.Len())
	})

	t.Run("skips project with SkipSyncLabel=true", func(t *testing.T) {
		proj := generateAppProject("proj1")
		proj.Labels = map[string]string{config.SkipSyncLabel: "true"}

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, mock.Anything).Return([]corev1.Secret{}, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 0, sendQ.Len())
	})

	t.Run("does not skip project with SkipSyncLabel=false", func(t *testing.T) {
		proj := generateAppProject("proj1")
		proj.Labels = map[string]string{config.SkipSyncLabel: "false"}

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, mock.Anything).Return([]corev1.Secret{}, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 1, sendQ.Len())
	})

	t.Run("sends repository for matching project and updates mappings", func(t *testing.T) {
		proj := generateAppProject("proj1")
		repo := generateRepoSecret("repo1", "proj1")

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepository},
		}).Return([]corev1.Secret{repo}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds},
		}).Return([]corev1.Secret{}, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		// 1 project event + 1 repository event
		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 2, sendQ.Len())

		assert.True(t, s.projectToRepos.Get("proj1")["repo1"])
		assert.True(t, s.repoToAgents.Get("repo1")[agentName])
	})

	t.Run("sends repo-creds for matching project", func(t *testing.T) {
		proj := generateAppProject("proj1")
		repoCreds := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "creds1",
				Namespace: ns,
				Labels: map[string]string{
					common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds,
				},
			},
			Data: map[string][]byte{
				"project": []byte("proj1"),
			},
		}

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepository},
		}).Return([]corev1.Secret{}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds},
		}).Return([]corev1.Secret{repoCreds}, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		// 1 project event + 1 repo-creds event
		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 2, sendQ.Len())

		assert.True(t, s.projectToRepos.Get("proj1")["creds1"])
		assert.True(t, s.repoToAgents.Get("creds1")[agentName])
	})

	t.Run("skips repository whose project was not sent to agent", func(t *testing.T) {
		proj := generateAppProject("proj1")
		repo := generateRepoSecret("repo1", "unknown-project")

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepository},
		}).Return([]corev1.Secret{repo}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds},
		}).Return([]corev1.Secret{}, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		// Only 1 project event, no repository event
		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 1, sendQ.Len())
	})

	t.Run("sends projects and repos for wildcard destination match", func(t *testing.T) {
		proj := v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: "proj1", Namespace: ns},
			Spec: v1alpha1.AppProjectSpec{
				Destinations: []v1alpha1.ApplicationDestination{
					{Name: "test-*", Namespace: "*", Server: "*"},
				},
				SourceNamespaces: []string{"test-*"},
			},
		}
		repo := generateRepoSecret("repo1", "proj1")

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepository},
		}).Return([]corev1.Secret{repo}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds},
		}).Return([]corev1.Secret{}, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 2, sendQ.Len())
	})

	t.Run("skips repository when it has SkipSyncLabel=true", func(t *testing.T) {
		proj := generateAppProject("proj1")
		repo := generateRepoSecret("repo1", "proj1")
		repo.Labels = map[string]string{config.SkipSyncLabel: "true"}

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepository},
		}).Return([]corev1.Secret{repo}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds},
		}).Return([]corev1.Secret{}, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 1, sendQ.Len())
		assert.Empty(t, s.repoToAgents.Get("repo1"))
	})

	t.Run("skips repository when its project has SkipSyncLabel=true", func(t *testing.T) {
		proj := generateAppProject("proj1")
		proj.Labels = map[string]string{config.SkipSyncLabel: "true"}
		repo := generateRepoSecret("repo1", "proj1")

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepository},
		}).Return([]corev1.Secret{repo}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds},
		}).Return([]corev1.Secret{}, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 0, sendQ.Len())
		assert.Empty(t, s.projectToRepos.Get("proj1"))
		assert.Empty(t, s.repoToAgents.Get("repo1"))
	})

	t.Run("sends GPG key ConfigMap when it exists without skip-sync label", func(t *testing.T) {
		proj := generateAppProject("proj1")
		repo := generateRepoSecret("repo1", "proj1")

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepository},
		}).Return([]corev1.Secret{repo}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds},
		}).Return([]corev1.Secret{}, nil)

		mockGPGBackend := mocks.NewGPGKey(t)
		gpgCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      common.ArgoCDGPGKeysConfigMapName,
				Namespace: ns,
			},
			Data: map[string]string{"key1": "data1"},
		}
		mockGPGBackend.On("Get", mock.Anything, common.ArgoCDGPGKeysConfigMapName, ns).Return(gpgCM, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		s.gpgKeyManager = gpgkey.NewManager(mockGPGBackend, ns)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		// 1 project + 1 repo + 1 GPG key
		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 3, sendQ.Len())
	})

	t.Run("skips GPG key ConfigMap when it has SkipSyncLabel=true", func(t *testing.T) {
		proj := generateAppProject("proj1")
		repo := generateRepoSecret("repo1", "proj1")

		mockProjBackend := &mocks.AppProject{}
		mockRepoBackend := &mocks.Repository{}
		mockProjBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.AppProject{proj}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepository},
		}).Return([]corev1.Secret{repo}, nil)
		mockRepoBackend.On("List", mock.Anything, backend.RepositorySelector{
			Namespace: ns,
			Labels:    map[string]string{common.LabelKeySecretType: common.LabelValueSecretTypeRepoCreds},
		}).Return([]corev1.Secret{}, nil)

		mockGPGBackend := mocks.NewGPGKey(t)
		gpgCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      common.ArgoCDGPGKeysConfigMapName,
				Namespace: ns,
				Labels:    map[string]string{config.SkipSyncLabel: "true"},
			},
			Data: map[string]string{"key1": "data1"},
		}
		mockGPGBackend.On("Get", mock.Anything, common.ArgoCDGPGKeysConfigMapName, ns).Return(gpgCM, nil)

		s := newServer(t, mockProjBackend, mockRepoBackend)
		s.gpgKeyManager = gpgkey.NewManager(mockGPGBackend, ns)
		err := s.sendCurrentStateToAgent(types.NewAgent(agentName, types.AgentModeManaged.String()))
		require.NoError(t, err)

		// 1 project + 1 repo, GPG key skipped
		sendQ := s.queues.SendQ(agentName)
		assert.Equal(t, 2, sendQ.Len())
	})
}

func Test_cleanupAgentState(t *testing.T) {
	t.Run("cleans up all agent state for namespace-based mapping", func(t *testing.T) {
		s := &Server{
			queues:       queue.NewSendRecvQueues(),
			eventWriters: event.NewEventWritersMap(),
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeManaged,
				"agent2": types.AgentModeAutonomous,
				"agent3": types.AgentModeManaged,
			},
			agentNamespaces: map[string]string{"agent1": "ns1", "agent2": "ns2"},
			resources:       resources.NewAgentResources(),
			resyncStatus:    newResyncStatus(),
			appToAgent:      newConcurrentStringMap(),
			repoToAgents:    NewMapToSet(),
			projectToRepos:  NewMapToSet(),
			eventStreamSrv:  eventstream.NewServer(queue.NewSendRecvQueues(), event.NewEventWritersMap(), nil, &cluster.Manager{}),
		}

		// Set up state for agent1
		require.NoError(t, s.queues.Create("agent1"))
		require.NoError(t, s.queues.Create("agent2"))
		s.resources.Add("agent1", resources.ResourceKey{Name: "app1", Namespace: "agent1"})
		s.resyncStatus.resynced("agent1")
		s.repoToAgents.Add("repo-a", "agent1")
		s.repoToAgents.Add("repo-a", "agent2")
		s.repoToAgents.Add("repo-b", "agent1")

		// Clean up agent1
		s.cleanupAgentState("agent1")

		// Verify agent1 state is removed
		assert.False(t, s.queues.HasQueuePair("agent1"))
		_, agent1Exists := s.namespaceMap["agent1"]
		assert.False(t, agent1Exists)
		_, agent1NsExists := s.agentNamespaces["agent1"]
		assert.False(t, agent1NsExists)
		assert.Empty(t, s.resources.GetAllResources("agent1"))
		assert.False(t, s.resyncStatus.isResynced("agent1"))

		// Verify agent1 removed from repo-to-agents mapping
		repoAAgents := s.repoToAgents.Get("repo-a")
		assert.False(t, repoAAgents["agent1"])
		assert.True(t, repoAAgents["agent2"])
		assert.Nil(t, s.repoToAgents.Get("repo-b"))

		// Verify agent2 state is untouched
		assert.True(t, s.queues.HasQueuePair("agent2"))
		assert.Equal(t, types.AgentModeAutonomous, s.namespaceMap["agent2"])
		assert.Equal(t, "ns2", s.agentNamespaces["agent2"])
	})

	t.Run("cleans up all state for destination-based mapping", func(t *testing.T) {
		s := &Server{
			queues:       queue.NewSendRecvQueues(),
			eventWriters: event.NewEventWritersMap(),
			namespaceMap: map[string]types.AgentMode{
				"target-cluster": types.AgentModeManaged,
				"other-cluster":  types.AgentModeAutonomous,
				"agent3":         types.AgentModeManaged,
			},
			agentNamespaces: map[string]string{
				"target-cluster": "target-ns",
				"other-cluster":  "other-ns",
				"agent3":         "agent3-ns",
			},
			resources:               resources.NewAgentResources(),
			resyncStatus:            newResyncStatus(),
			appToAgent:              newConcurrentStringMap(),
			repoToAgents:            NewMapToSet(),
			projectToRepos:          NewMapToSet(),
			destinationBasedMapping: true,
			eventStreamSrv:          eventstream.NewServer(queue.NewSendRecvQueues(), event.NewEventWritersMap(), nil, &cluster.Manager{}),
		}

		require.NoError(t, s.queues.Create("target-cluster"))
		require.NoError(t, s.queues.Create("other-cluster"))
		require.NoError(t, s.queues.Create("agent3"))
		s.resources.Add("target-cluster", resources.ResourceKey{Name: "app1", Namespace: "argocd"})
		s.resyncStatus.resynced("target-cluster")
		s.repoToAgents.Add("repo1", "target-cluster")
		s.repoToAgents.Add("repo1", "other-cluster")
		s.repoToAgents.Add("repo1", "agent3")

		// Simulate destination-based app-to-agent mappings
		s.appToAgent.Set("argocd/app1", "target-cluster")
		s.appToAgent.Set("argocd/app2", "target-cluster")
		s.appToAgent.Set("argocd/app3", "other-cluster")

		s.cleanupAgentState("target-cluster")

		// Verify target-cluster state is fully removed
		assert.False(t, s.queues.HasQueuePair("target-cluster"))
		_, targetExists := s.namespaceMap["target-cluster"]
		assert.False(t, targetExists)
		_, targetNsExists := s.agentNamespaces["target-cluster"]
		assert.False(t, targetNsExists)
		assert.Empty(t, s.resources.GetAllResources("target-cluster"))
		assert.False(t, s.resyncStatus.isResynced("target-cluster"))
		assert.Empty(t, s.appToAgent.Get("argocd/app1"))
		assert.Empty(t, s.appToAgent.Get("argocd/app2"))
		repo1Agents := s.repoToAgents.Get("repo1")
		assert.False(t, repo1Agents["target-cluster"])

		// Verify other-cluster state is untouched
		assert.True(t, s.queues.HasQueuePair("other-cluster"))
		assert.True(t, s.queues.HasQueuePair("agent3"))
		assert.Equal(t, types.AgentModeAutonomous, s.namespaceMap["other-cluster"])
		assert.Equal(t, types.AgentModeManaged, s.namespaceMap["agent3"])
		assert.Equal(t, "other-ns", s.agentNamespaces["other-cluster"])
		assert.Equal(t, "agent3-ns", s.agentNamespaces["agent3"])
		assert.Equal(t, "other-cluster", s.appToAgent.Get("argocd/app3"))
		assert.True(t, repo1Agents["other-cluster"])
		assert.True(t, repo1Agents["agent3"])
	})

	t.Run("handles non-existent agent gracefully", func(t *testing.T) {
		s := &Server{
			queues:          queue.NewSendRecvQueues(),
			eventWriters:    event.NewEventWritersMap(),
			namespaceMap:    map[string]types.AgentMode{},
			agentNamespaces: map[string]string{},
			resources:       resources.NewAgentResources(),
			resyncStatus:    newResyncStatus(),
			appToAgent:      newConcurrentStringMap(),
			repoToAgents:    NewMapToSet(),
			projectToRepos:  NewMapToSet(),
			eventStreamSrv:  eventstream.NewServer(queue.NewSendRecvQueues(), event.NewEventWritersMap(), nil, &cluster.Manager{}),
		}

		assert.NotPanics(t, func() {
			s.cleanupAgentState("nonexistent-agent")
		})
	})

	t.Run("deletes per-agent metric series", func(t *testing.T) {
		m := metrics.NewPrincipalMetrics()
		s := &Server{
			queues:          queue.NewSendRecvQueues(),
			eventWriters:    event.NewEventWritersMap(),
			namespaceMap:    map[string]types.AgentMode{},
			agentNamespaces: map[string]string{},
			resources:       resources.NewAgentResources(),
			resyncStatus:    newResyncStatus(),
			appToAgent:      newConcurrentStringMap(),
			repoToAgents:    NewMapToSet(),
			projectToRepos:  NewMapToSet(),
			eventStreamSrv:  eventstream.NewServer(queue.NewSendRecvQueues(), event.NewEventWritersMap(), nil, &cluster.Manager{}),
			metrics:         m,
		}

		// Simulate metric activity for two agents
		for _, agent := range []string{"ephemeral-agent", "persistent-agent"} {
			m.AgentConnectionCount.WithLabelValues(agent).Inc()
			m.ResourceProxyRequests.WithLabelValues(agent).Inc()
			m.ResourceProxyErrors.WithLabelValues(agent, "timeout").Inc()
			m.ResourceProxyErrors.WithLabelValues(agent, "not_connected").Inc()
			m.RedisProxyRequests.WithLabelValues(agent, "GET").Inc()
			m.RedisProxyRequests.WithLabelValues(agent, "SET").Inc()
			m.RedisProxyErrors.WithLabelValues(agent, "GET").Inc()
		}

		s.cleanupAgentState("ephemeral-agent")

		allMetrics := []*prometheus.CounterVec{
			m.AgentConnectionCount,
			m.ResourceProxyRequests,
			m.ResourceProxyErrors,
			m.RedisProxyRequests,
			m.RedisProxyErrors,
		}
		for _, cv := range allMetrics {
			assert.Equal(t, 0, collectAgentMetrics(cv, "ephemeral-agent"))
			assert.Greater(t, collectAgentMetrics(cv, "persistent-agent"), 0)
		}
	})
}

func Test_resyncAppsForAgent(t *testing.T) {
	t.Run("resyncs applications targeting the agent (namespace-based)", func(t *testing.T) {
		mockAppBackend := &mocks.Application{}
		appMgr, err := application.NewApplicationManager(mockAppBackend, "argocd")
		require.NoError(t, err)

		clusterMgr, err := cluster.NewManager(context.Background(), "argocd", "", "", "", kubefake.NewSimpleClientset(), nil)
		require.NoError(t, err)
		require.NoError(t, clusterMgr.MapCluster("agent1", &v1alpha1.Cluster{Name: "agent1", Server: "https://agent1.example.com"}))

		s := &Server{
			ctx:        context.Background(),
			queues:     queue.NewSendRecvQueues(),
			events:     event.NewEventSource("test"),
			resources:  resources.NewAgentResources(),
			appToAgent: newConcurrentStringMap(),
			appManager: appMgr,
			clusterMgr: clusterMgr,
			options:    &ServerOptions{namespaces: []string{"agent1", "agent2"}},
		}

		apps := []v1alpha1.Application{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "app1", Namespace: "agent1"},
				Spec:       v1alpha1.ApplicationSpec{Project: "default"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "app2", Namespace: "agent2"},
				Spec:       v1alpha1.ApplicationSpec{Project: "default"},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "app3", Namespace: "agent1"},
				Spec:       v1alpha1.ApplicationSpec{Project: "default"},
			},
		}
		mockAppBackend.On("List", mock.Anything, mock.Anything).Return(apps, nil)

		s.resyncAppsForAgent("agent1")

		// Only apps targeting agent1 should be dispatched
		assert.True(t, s.queues.HasQueuePair("agent1"))
		sendQ := s.queues.SendQ("agent1")
		require.NotNil(t, sendQ)
		assert.Equal(t, 2, sendQ.Len())

		// agent2 should have no queue
		assert.False(t, s.queues.HasQueuePair("agent2"))
	})

	t.Run("resyncs applications targeting the agent (destination-based)", func(t *testing.T) {
		mockAppBackend := &mocks.Application{}
		appMgr, err := application.NewApplicationManager(mockAppBackend, "argocd")
		require.NoError(t, err)

		clusterMgr, err := cluster.NewManager(context.Background(), "argocd", "", "", "", kubefake.NewSimpleClientset(), nil)
		require.NoError(t, err)
		require.NoError(t, clusterMgr.MapCluster("target-cluster", &v1alpha1.Cluster{Name: "target-cluster", Server: "https://target.example.com"}))

		s := &Server{
			ctx:                     context.Background(),
			queues:                  queue.NewSendRecvQueues(),
			events:                  event.NewEventSource("test"),
			resources:               resources.NewAgentResources(),
			appToAgent:              newConcurrentStringMap(),
			appManager:              appMgr,
			clusterMgr:              clusterMgr,
			destinationBasedMapping: true,
			namespace:               "argocd",
			options:                 &ServerOptions{namespaces: []string{}},
		}

		apps := []v1alpha1.Application{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "app1", Namespace: "argocd"},
				Spec:       v1alpha1.ApplicationSpec{Project: "default", Destination: v1alpha1.ApplicationDestination{Name: "target-cluster"}},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "app2", Namespace: "argocd"},
				Spec:       v1alpha1.ApplicationSpec{Project: "default", Destination: v1alpha1.ApplicationDestination{Name: "other-cluster"}},
			},
		}
		mockAppBackend.On("List", mock.Anything, mock.Anything).Return(apps, nil)

		s.resyncAppsForAgent("target-cluster")

		// Only app1 targets the agent
		assert.True(t, s.queues.HasQueuePair("target-cluster"))
		sendQ := s.queues.SendQ("target-cluster")
		require.NotNil(t, sendQ)
		assert.Equal(t, 1, sendQ.Len())

		// Verify app-to-agent tracking was populated
		assert.Equal(t, "target-cluster", s.appToAgent.Get("argocd/app1"))
	})

	t.Run("handles empty app list gracefully", func(t *testing.T) {
		mockAppBackend := &mocks.Application{}
		appMgr, err := application.NewApplicationManager(mockAppBackend, "argocd")
		require.NoError(t, err)

		clusterMgr, err := cluster.NewManager(context.Background(), "argocd", "", "", "", kubefake.NewSimpleClientset(), nil)
		require.NoError(t, err)
		require.NoError(t, clusterMgr.MapCluster("agent1", &v1alpha1.Cluster{Name: "agent1", Server: "https://agent1.example.com"}))

		s := &Server{
			ctx:        context.Background(),
			queues:     queue.NewSendRecvQueues(),
			events:     event.NewEventSource("test"),
			resources:  resources.NewAgentResources(),
			appToAgent: newConcurrentStringMap(),
			appManager: appMgr,
			clusterMgr: clusterMgr,
			options:    &ServerOptions{namespaces: []string{"agent1"}},
		}

		mockAppBackend.On("List", mock.Anything, mock.Anything).Return([]v1alpha1.Application{}, nil)

		assert.NotPanics(t, func() {
			s.resyncAppsForAgent("agent1")
		})

		assert.False(t, s.queues.HasQueuePair("agent1"))
	})
}

func init() {
	logrus.SetLevel(logrus.TraceLevel)
}

// collectAgentMetrics returns the number of series in the CounterVec that have
// agent_name matching the given value.
func collectAgentMetrics(cv *prometheus.CounterVec, agentName string) int {
	ch := make(chan prometheus.Metric, 100)
	go func() {
		cv.Collect(ch)
		close(ch)
	}()
	count := 0
	for m := range ch {
		dto := &io_prometheus_client.Metric{}
		_ = m.Write(dto)
		for _, lp := range dto.GetLabel() {
			if lp.GetName() == "agent_name" && lp.GetValue() == agentName {
				count++
				break
			}
		}
	}
	return count
}
