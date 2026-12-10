// Copyright 2025 The argocd-agent Authors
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

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/argoproj-labs/argocd-agent/internal/config"
	"github.com/argoproj-labs/argocd-agent/internal/issuer"
	"github.com/argoproj-labs/argocd-agent/internal/kube"
	"github.com/argoproj-labs/argocd-agent/test/testutil"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func Test_serverURL(t *testing.T) {
	testCases := []struct {
		name        string
		address     string
		agentName   string
		expected    string
		expectError bool
		errorMsg    string
	}{
		// Valid IP:port addresses
		{
			name:      "valid IPv4 address with port",
			address:   "192.168.1.100:8080",
			agentName: "test-agent",
			expected:  "https://192.168.1.100:8080?agentName=test-agent",
		},
		{
			name:      "valid IPv6 address with port",
			address:   "[::1]:8080",
			agentName: "test-agent",
			expected:  "https://[::1]:8080?agentName=test-agent",
		},
		{
			name:      "valid localhost IP with port",
			address:   "127.0.0.1:9090",
			agentName: "my-agent",
			expected:  "https://127.0.0.1:9090?agentName=my-agent",
		},

		// Valid DNS names with ports
		{
			name:      "valid DNS name with port",
			address:   "example.com:8080",
			agentName: "test-agent",
			expected:  "https://example.com:8080?agentName=test-agent",
		},
		{
			name:      "valid subdomain with port",
			address:   "api.example.com:443",
			agentName: "prod-agent",
			expected:  "https://api.example.com:443?agentName=prod-agent",
		},
		{
			name:      "valid localhost DNS with port",
			address:   "localhost:8080",
			agentName: "dev-agent",
			expected:  "https://localhost:8080?agentName=dev-agent",
		},

		// Valid agent names
		{
			name:      "agent name with hyphens",
			address:   "192.168.1.100:8080",
			agentName: "test-agent-123",
			expected:  "https://192.168.1.100:8080?agentName=test-agent-123",
		},
		{
			name:      "agent name with dots",
			address:   "192.168.1.100:8080",
			agentName: "test.agent.name",
			expected:  "https://192.168.1.100:8080?agentName=test.agent.name",
		},
		{
			name:      "numeric agent name",
			address:   "192.168.1.100:8080",
			agentName: "123",
			expected:  "https://192.168.1.100:8080?agentName=123",
		},

		// Invalid addresses - missing port
		{
			name:        "address without port",
			address:     "192.168.1.100",
			agentName:   "test-agent",
			expectError: true,
			errorMsg:    "invalid address: 192.168.1.100",
		},
		{
			name:        "DNS name without port",
			address:     "example.com",
			agentName:   "test-agent",
			expectError: true,
			errorMsg:    "invalid address: example.com",
		},

		// Invalid addresses - invalid port
		{
			name:        "invalid port - too large",
			address:     "192.168.1.100:70000",
			agentName:   "test-agent",
			expectError: true,
			errorMsg:    "invalid port: 70000",
		},
		{
			name:        "invalid port - negative",
			address:     "192.168.1.100:-1",
			agentName:   "test-agent",
			expectError: true,
			errorMsg:    "invalid port: -1",
		},
		{
			name:        "invalid port - non-numeric",
			address:     "192.168.1.100:abc",
			agentName:   "test-agent",
			expectError: true,
			errorMsg:    "invalid port: abc",
		},
		{
			name:      "valid port zero",
			address:   "192.168.1.100:0",
			agentName: "test-agent",
			expected:  "https://192.168.1.100:0?agentName=test-agent",
		},

		// Invalid addresses - malformed DNS
		{
			name:        "invalid DNS with underscore",
			address:     "invalid_host:8080",
			agentName:   "test-agent",
			expectError: true,
			errorMsg:    "invalid address: invalid_host:8080",
		},
		{
			name:        "invalid DNS with spaces",
			address:     "invalid host:8080",
			agentName:   "test-agent",
			expectError: true,
			errorMsg:    "invalid address: invalid host:8080",
		},
		{
			name:        "empty address",
			address:     "",
			agentName:   "test-agent",
			expectError: true,
			errorMsg:    "invalid address: ",
		},

		// Invalid agent names
		{
			name:        "empty agent name",
			address:     "192.168.1.100:8080",
			agentName:   "",
			expectError: true,
			errorMsg:    "invalid agent name",
		},
		{
			name:        "agent name with underscores",
			address:     "192.168.1.100:8080",
			agentName:   "test_agent",
			expectError: true,
			errorMsg:    "invalid agent name",
		},
		{
			name:        "agent name with spaces",
			address:     "192.168.1.100:8080",
			agentName:   "test agent",
			expectError: true,
			errorMsg:    "invalid agent name",
		},
		{
			name:        "agent name with uppercase",
			address:     "192.168.1.100:8080",
			agentName:   "TestAgent",
			expectError: true,
			errorMsg:    "invalid agent name",
		},
		{
			name:        "agent name starting with hyphen",
			address:     "192.168.1.100:8080",
			agentName:   "-test-agent",
			expectError: true,
			errorMsg:    "invalid agent name",
		},
		{
			name:        "agent name ending with hyphen",
			address:     "192.168.1.100:8080",
			agentName:   "test-agent-",
			expectError: true,
			errorMsg:    "invalid agent name",
		},
		{
			name:        "agent name too long",
			address:     "192.168.1.100:8080",
			agentName:   "a" + string(make([]byte, 255)), // 256 characters
			expectError: true,
			errorMsg:    "invalid agent name",
		},

		// Edge cases
		{
			name:        "colon in address without port",
			address:     "192.168.1.100:",
			agentName:   "test-agent",
			expectError: true,
			errorMsg:    "invalid port: ",
		},
		{
			name:        "multiple colons in address",
			address:     "192.168.1.100:8080:extra",
			agentName:   "test-agent",
			expectError: true,
			errorMsg:    "invalid port: 8080:extra",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := serverURL(tc.address, tc.agentName)

			if tc.expectError {
				require.Error(t, err, "Expected error for test case: %s", tc.name)
				assert.Contains(t, err.Error(), tc.errorMsg, "Error message should contain expected text")
				assert.Empty(t, result, "Result should be empty when error occurs")
			} else {
				require.NoError(t, err, "Expected no error for test case: %s", tc.name)
				assert.Equal(t, tc.expected, result, "Result should match expected URL")
			}
		})
	}
}

func Test_clusterTLSAsset(t *testing.T) {
	cluster := &v1alpha1.Cluster{
		Config: v1alpha1.ClusterConfig{
			TLSClientConfig: v1alpha1.TLSClientConfig{
				CertData: []byte("cert-data"),
				KeyData:  []byte("key-data"),
				CAData:   []byte("ca-data"),
			},
		},
	}

	t.Run("returns cert data", func(t *testing.T) {
		data, err := clusterTLSAsset(cluster, "cert")
		require.NoError(t, err)
		assert.Equal(t, []byte("cert-data"), data)
	})

	t.Run("returns key data", func(t *testing.T) {
		data, err := clusterTLSAsset(cluster, "key")
		require.NoError(t, err)
		assert.Equal(t, []byte("key-data"), data)
	})

	t.Run("returns ca data", func(t *testing.T) {
		data, err := clusterTLSAsset(cluster, "ca")
		require.NoError(t, err)
		assert.Equal(t, []byte("ca-data"), data)
	})

	t.Run("accepts uppercase input", func(t *testing.T) {
		data, err := clusterTLSAsset(cluster, "CA")
		require.NoError(t, err)
		assert.Equal(t, []byte("ca-data"), data)
	})

	t.Run("rejects invalid asset type", func(t *testing.T) {
		data, err := clusterTLSAsset(cluster, "foo")
		require.Error(t, err)
		assert.Nil(t, data)
		assert.Contains(t, err.Error(), `unknown TLS asset type "foo"`)
	})
}

func Test_parseSecretRef(t *testing.T) {
	testCases := []struct {
		name              string
		secretRef         string
		defaultNamespace  string
		expectedNamespace string
		expectedName      string
	}{
		{
			name:              "simple name without namespace",
			secretRef:         "my-secret",
			defaultNamespace:  "default-ns",
			expectedNamespace: "default-ns",
			expectedName:      "my-secret",
		},
		{
			name:              "name with namespace",
			secretRef:         "custom-ns/my-secret",
			defaultNamespace:  "default-ns",
			expectedNamespace: "custom-ns",
			expectedName:      "my-secret",
		},
		{
			name:              "name with namespace containing slashes in name",
			secretRef:         "ns/secret/with/slashes",
			defaultNamespace:  "default-ns",
			expectedNamespace: "ns",
			expectedName:      "secret/with/slashes",
		},
		{
			name:              "empty namespace prefix",
			secretRef:         "/my-secret",
			defaultNamespace:  "default-ns",
			expectedNamespace: "default-ns",
			expectedName:      "my-secret",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			namespace, name := parseSecretRef(tc.secretRef, tc.defaultNamespace)
			assert.Equal(t, tc.expectedNamespace, namespace)
			assert.Equal(t, tc.expectedName, name)
		})
	}
}

func Test_issueAgentResourceProxyToken(t *testing.T) {
	originalNamespace := principalCfg.Namespace
	defer func() {
		principalCfg.Namespace = originalNamespace
	}()
	principalCfg.Namespace = "argocd"

	newJWTSecret := func(t *testing.T) *v1.Secret {
		t.Helper()
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
		keyBytes, err := x509.MarshalPKCS8PrivateKey(key)
		require.NoError(t, err)
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})
		return &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.SecretNameJWT,
				Namespace: "argocd",
			},
			Data: map[string][]byte{"jwt.key": keyPEM},
		}
	}

	t.Run("Issues a resource proxy token for the agent", func(t *testing.T) {
		jwtSecret := newJWTSecret(t)
		clientset := kubefake.NewSimpleClientset(jwtSecret)
		clt := &kube.KubernetesClient{Clientset: clientset}

		token, err := issueAgentResourceProxyToken(context.TODO(), clt, "test-agent", "")
		require.NoError(t, err)
		require.NotEmpty(t, token)

		iss, err := issuer.NewIssuer(issuer.PrincipalIssuerName, issuer.WithRSAPrivateKey(mustParsePKCS8(t, jwtSecret.Data["jwt.key"])))
		require.NoError(t, err)
		claims, err := iss.ValidateResourceProxyToken(token)
		require.NoError(t, err)
		subject, err := claims.GetSubject()
		require.NoError(t, err)
		assert.Equal(t, "test-agent", subject)
	})

	t.Run("JWT secret not found", func(t *testing.T) {
		clientset := kubefake.NewSimpleClientset()
		clt := &kube.KubernetesClient{Clientset: clientset}

		_, err := issueAgentResourceProxyToken(context.TODO(), clt, "test-agent", "")
		require.Error(t, err)
	})
}

func mustParsePKCS8(t *testing.T, keyPEM []byte) any {
	t.Helper()
	block, _ := pem.Decode(keyPEM)
	require.NotNil(t, block)
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	require.NoError(t, err)
	return key
}

func Test_mergeClusterConfig_CredentialAliases(t *testing.T) {
	data := []byte(`{
		"bearerToken":"old-token",
		"bearertoken":"stale-token",
		"tlsClientConfig":{"certData":"b2xk","serverName":"proxy.example"},
		"tlsclientconfig":{"certdata":"c3RhbGU=","keydata":"b2xk","cadata":"b2xk","tlsExtension":true},
		"extension":{"enabled":true}
	}`)
	merged, err := mergeClusterConfig(data, map[string]any{"bearerToken": "new-token"}, map[string]any{
		"certData": []byte("new-cert"),
		"keyData":  []byte("new-key"),
		"caData":   []byte("new-ca"),
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"bearerToken":"new-token",
		"tlsClientConfig":{
			"certData":"bmV3LWNlcnQ=","keyData":"bmV3LWtleQ==","caData":"bmV3LWNh",
			"serverName":"proxy.example","tlsExtension":true
		},
		"extension":{"enabled":true}
	}`, string(merged))

	cluster, err := db.SecretToCluster(&v1.Secret{Data: map[string][]byte{"config": merged}})
	require.NoError(t, err)
	assert.Equal(t, "new-token", cluster.Config.BearerToken)
	assert.Equal(t, []byte("new-cert"), cluster.Config.CertData)
	assert.Equal(t, []byte("new-key"), cluster.Config.KeyData)
	assert.Equal(t, []byte("new-ca"), cluster.Config.CAData)
	assert.Equal(t, "proxy.example", cluster.Config.ServerName)
}

func Test_mergeClusterConfig_TokenOnlyPreservesEffectiveTLS(t *testing.T) {
	secret := &v1.Secret{Data: map[string][]byte{"config": []byte(`{
		"bearerToken":"old-token",
		"tlsclientconfig":{"serverName":"earlier.example","caData":"Y2E="},
		"tlsClientConfig":{"serverName":"current.example"}
	}`)}}
	before, err := db.SecretToCluster(secret)
	require.NoError(t, err)
	require.Equal(t, "current.example", before.Config.ServerName)
	require.Equal(t, "old-token", before.Config.BearerToken)

	secret.Data["config"], err = mergeClusterConfig(secret.Data["config"], map[string]any{"bearerToken": "new-token"}, nil)
	require.NoError(t, err)
	after, err := db.SecretToCluster(secret)
	require.NoError(t, err)
	assert.Equal(t, "new-token", after.Config.BearerToken)
	assert.Equal(t, before.Config.TLSClientConfig, after.Config.TLSClientConfig)
}

func Test_mergeClusterConfig_NullTLSAlias(t *testing.T) {
	data := []byte(`{"tlsClientConfig":{"serverName":"proxy.example","tlsExtension":true},"tlsclientconfig":null}`)
	merged, err := mergeClusterConfig(data, nil, map[string]any{"certData": []byte("new-cert")})
	require.NoError(t, err)
	assert.JSONEq(t, `{"tlsClientConfig":{"serverName":"proxy.example","tlsExtension":true,"certData":"bmV3LWNlcnQ="}}`, string(merged))
}

type agentReconfigureTestCase struct {
	name          string
	serverAddress string
	reissueToken  bool
	jwtKeyPath    string
	flags         []string
	wantError     string
}

func Test_AgentReconfigure(t *testing.T) {
	const httpsError = "--resource-proxy-server must be an HTTPS URL"
	const basicAuthError = "--resource-proxy-username and --resource-proxy-password are incompatible with bearer-token authentication"
	for _, tc := range []agentReconfigureTestCase{
		{name: "Reissue token", reissueToken: true},
		{name: "Reissue token with local key", reissueToken: true, jwtKeyPath: "testdata/001_test_key.pem"},
		{name: "Missing local key", reissueToken: true, jwtKeyPath: filepath.Join(t.TempDir(), "missing.pem"), wantError: "could not read RSA private key"},
		{name: "Local key requires token reissue", jwtKeyPath: "testdata/001_test_key.pem", wantError: "--jwt-key requires --reissue-token"},
		{name: "Reissue token with HTTPS address", serverAddress: "https://new-proxy:9090?agentName=test-agent", reissueToken: true},
		{name: "Keep existing token with HTTPS address", serverAddress: "https://new-proxy:9090?agentName=test-agent"},
		{name: "Reject HTTP with existing token", serverAddress: "http://new-proxy:9090", wantError: httpsError},
		{name: "Reject HTTP with token reissue", serverAddress: "http://new-proxy:9090", reissueToken: true, wantError: httpsError},
		{name: "Reject HTTPS without host", serverAddress: "https:///proxy", wantError: httpsError},
		{name: "Reject username with existing token", flags: []string{"--resource-proxy-username", "test-user"}, wantError: basicAuthError},
		{name: "Reject password with token reissue", flags: []string{"--resource-proxy-password", "test-password"}, reissueToken: true, wantError: basicAuthError},
		{name: "Reject explicitly empty username", flags: []string{"--resource-proxy-username="}, wantError: basicAuthError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testAgentReconfigure(t, tc)
		})
	}
}

func testAgentReconfigure(t *testing.T, tc agentReconfigureTestCase) {
	t.Helper()
	useConfigPath(t)
	principalCfg.Namespace = "argocd"
	const agentName = "test-agent"
	const secretPath = "/api/v1/namespaces/argocd/secrets/"
	const originalServer = "https://old-proxy:9090?agentName=test-agent"
	args := append([]string{agentName}, tc.flags...)
	if tc.reissueToken {
		args = append(args, "--reissue-token")
	}
	if tc.jwtKeyPath != "" {
		args = append(args, "--jwt-key", tc.jwtKeyPath)
	}
	expectedServer := originalServer
	if tc.serverAddress != "" {
		args = append(args, "--resource-proxy-server", tc.serverAddress)
		expectedServer = tc.serverAddress
	}
	secretType := metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
	keyPEM := testutil.MustReadFile("testdata/001_test_key.pem")
	jwtSecret := &v1.Secret{
		TypeMeta:   secretType,
		ObjectMeta: metav1.ObjectMeta{Name: config.SecretNameJWT, Namespace: "argocd"},
		Data:       map[string][]byte{"jwt.key": keyPEM},
	}
	clusterSecret := &v1.Secret{
		TypeMeta: secretType,
		ObjectMeta: metav1.ObjectMeta{
			Name: clusterSecretName(agentName), Namespace: "argocd", ResourceVersion: "7",
			Labels: map[string]string{"example.com/team": "test"},
		},
		Data: map[string][]byte{
			"server": []byte(originalServer),
			"config": []byte(`{"bearerToken":"old-token","tlsClientConfig":{"certData":"Y2VydA=="},"extension":{"enabled":true}}`),
			"extra":  []byte("keep me"),
		},
	}
	iss, err := issuer.NewIssuer(issuer.PrincipalIssuerName, issuer.WithRSAPrivateKey(mustParsePKCS8(t, keyPEM)))
	require.NoError(t, err)
	var clusterReads atomic.Int32
	var clusterUpdated atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		encoder := json.NewEncoder(w)
		switch r.Method + " " + r.URL.Path {
		case "GET " + secretPath + "cluster-" + agentName:
			clusterReads.Add(1)
			assert.NoError(t, encoder.Encode(clusterSecret))
		case "GET " + secretPath + config.SecretNameJWT:
			assert.Empty(t, tc.jwtKeyPath, "local signing must skip the principal JWT Secret")
			assert.Empty(t, tc.wantError, "invalid flags should be rejected before issuing a token")
			assert.NoError(t, encoder.Encode(jwtSecret))
		case "PUT " + secretPath + "cluster-" + agentName:
			data, err := io.ReadAll(r.Body)
			if !assert.NoError(t, err) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			updated := &v1.Secret{}
			_, _, err = scheme.Codecs.UniversalDeserializer().Decode(data, nil, updated)
			if !assert.NoError(t, err) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			assert.Equal(t, clusterSecret.ObjectMeta, updated.ObjectMeta)
			assert.Equal(t, clusterSecret.Data["extra"], updated.Data["extra"])
			assert.Equal(t, expectedServer, string(updated.Data["server"]))
			var config map[string]json.RawMessage
			assert.NoError(t, json.Unmarshal(updated.Data["config"], &config))
			var token string
			assert.NoError(t, json.Unmarshal(config["bearerToken"], &token))
			if tc.reissueToken {
				claims, err := iss.ValidateResourceProxyToken(token)
				if assert.NoError(t, err) {
					subject, err := claims.GetSubject()
					assert.NoError(t, err)
					assert.Equal(t, agentName, subject)
				}
			} else {
				assert.Equal(t, "old-token", token)
			}
			delete(config, "bearerToken")
			remaining, err := json.Marshal(config)
			assert.NoError(t, err)
			assert.JSONEq(t, `{"tlsClientConfig":{"certData":"Y2VydA=="},"extension":{"enabled":true}}`, string(remaining))
			clusterUpdated.Store(true)
			assert.NoError(t, encoder.Encode(updated))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["test"] = &clientcmdapi.Cluster{Server: server.URL}
	cfg.Contexts["test"] = &clientcmdapi.Context{Cluster: "test"}
	cfg.CurrentContext = "test"
	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(*cfg, path))
	t.Setenv("KUBECONFIG", path)

	command := NewAgentReconfigureCommand()
	command.SetOut(io.Discard)
	command.SetArgs(args)
	err = command.Execute()
	assert.EqualValues(t, 1, clusterReads.Load())
	if tc.wantError != "" {
		require.ErrorContains(t, err, tc.wantError)
		assert.False(t, clusterUpdated.Load())
		return
	}
	require.NoError(t, err)
	assert.True(t, clusterUpdated.Load())
}

func Test_readTLSFromExistingSecrets(t *testing.T) {
	// Load test certificate data
	certPem := testutil.MustReadFile("testdata/001_test_cert.pem")
	keyPem := testutil.MustReadFile("testdata/001_test_key.pem")

	// Save original principalCfg and restore after test
	originalNamespace := principalCfg.Namespace
	defer func() {
		principalCfg.Namespace = originalNamespace
	}()
	principalCfg.Namespace = "argocd"

	t.Run("Default shared TLS secret uses the principal CA", func(t *testing.T) {
		tlsSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: config.SecretNameSharedClientCert, Namespace: "argocd"},
			Data: map[string][]byte{
				"tls.crt": certPem,
				"tls.key": keyPem,
			},
		}
		caSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: config.SecretNamePrincipalCA, Namespace: "argocd"},
			Data:       map[string][]byte{"tls.crt": certPem},
		}
		clt := &kube.KubernetesClient{Clientset: kubefake.NewSimpleClientset(tlsSecret, caSecret)}

		clientCert, clientKey, caData, err := readTLSFromExistingSecrets(context.Background(), clt, "", "")
		require.NoError(t, err)
		assert.Equal(t, string(certPem), clientCert)
		assert.Equal(t, string(keyPem), clientKey)
		assert.Equal(t, string(certPem), caData)
	})

	t.Run("Valid TLS and CA secrets in default namespace", func(t *testing.T) {
		tlsSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-tls-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"tls.crt": certPem,
				"tls.key": keyPem,
			},
		}
		caSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-ca-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"ca.crt": certPem, // Use cert as CA for testing
			},
		}

		clientset := kubefake.NewSimpleClientset(tlsSecret, caSecret)
		clt := &kube.KubernetesClient{Clientset: clientset}

		clientCert, clientKey, caData, err := readTLSFromExistingSecrets(context.TODO(), clt, "my-tls-secret", "my-ca-secret")
		require.NoError(t, err)
		assert.Equal(t, string(certPem), clientCert)
		assert.Equal(t, string(keyPem), clientKey)
		assert.Equal(t, string(certPem), caData)
	})

	t.Run("Valid TLS and CA secrets with explicit namespace", func(t *testing.T) {
		tlsSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-tls-secret",
				Namespace: "custom-ns",
			},
			Data: map[string][]byte{
				"tls.crt": certPem,
				"tls.key": keyPem,
			},
		}
		caSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-ca-secret",
				Namespace: "other-ns",
			},
			Data: map[string][]byte{
				"ca.crt": certPem,
			},
		}

		clientset := kubefake.NewSimpleClientset(tlsSecret, caSecret)
		clt := &kube.KubernetesClient{Clientset: clientset}

		clientCert, clientKey, caData, err := readTLSFromExistingSecrets(context.TODO(), clt, "custom-ns/my-tls-secret", "other-ns/my-ca-secret")
		require.NoError(t, err)
		assert.Equal(t, string(certPem), clientCert)
		assert.Equal(t, string(keyPem), clientKey)
		assert.Equal(t, string(certPem), caData)
	})

	t.Run("TLS secret not found", func(t *testing.T) {
		caSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-ca-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"ca.crt": certPem,
			},
		}

		clientset := kubefake.NewSimpleClientset(caSecret)
		clt := &kube.KubernetesClient{Clientset: clientset}

		_, _, _, err := readTLSFromExistingSecrets(context.TODO(), clt, "my-tls-secret", "my-ca-secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "could not read TLS secret argocd/my-tls-secret")
	})

	t.Run("CA secret not found", func(t *testing.T) {
		tlsSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-tls-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"tls.crt": certPem,
				"tls.key": keyPem,
			},
		}

		clientset := kubefake.NewSimpleClientset(tlsSecret)
		clt := &kube.KubernetesClient{Clientset: clientset}

		_, _, _, err := readTLSFromExistingSecrets(context.TODO(), clt, "my-tls-secret", "my-ca-secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "could not read CA secret argocd/my-ca-secret")
	})

	t.Run("TLS secret missing tls.crt key", func(t *testing.T) {
		tlsSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-tls-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"tls.key": keyPem,
			},
		}
		caSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-ca-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"ca.crt": certPem,
			},
		}

		clientset := kubefake.NewSimpleClientset(tlsSecret, caSecret)
		clt := &kube.KubernetesClient{Clientset: clientset}

		_, _, _, err := readTLSFromExistingSecrets(context.TODO(), clt, "my-tls-secret", "my-ca-secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not contain key 'tls.crt'")
	})

	t.Run("TLS secret missing tls.key key", func(t *testing.T) {
		tlsSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-tls-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"tls.crt": certPem,
			},
		}
		caSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-ca-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"ca.crt": certPem,
			},
		}

		clientset := kubefake.NewSimpleClientset(tlsSecret, caSecret)
		clt := &kube.KubernetesClient{Clientset: clientset}

		_, _, _, err := readTLSFromExistingSecrets(context.TODO(), clt, "my-tls-secret", "my-ca-secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not contain key 'tls.key'")
	})

	t.Run("CA secret missing ca.crt key", func(t *testing.T) {
		tlsSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-tls-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"tls.crt": certPem,
				"tls.key": keyPem,
			},
		}
		caSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-ca-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"other-key": certPem,
			},
		}

		clientset := kubefake.NewSimpleClientset(tlsSecret, caSecret)
		clt := &kube.KubernetesClient{Clientset: clientset}

		_, _, _, err := readTLSFromExistingSecrets(context.TODO(), clt, "my-tls-secret", "my-ca-secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not contain key 'ca.crt'")
	})

	t.Run("Invalid TLS certificate/key pair", func(t *testing.T) {
		tlsSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-tls-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"tls.crt": []byte("invalid cert"),
				"tls.key": []byte("invalid key"),
			},
		}
		caSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-ca-secret",
				Namespace: "argocd",
			},
			Data: map[string][]byte{
				"ca.crt": certPem,
			},
		}

		clientset := kubefake.NewSimpleClientset(tlsSecret, caSecret)
		clt := &kube.KubernetesClient{Clientset: clientset}

		_, _, _, err := readTLSFromExistingSecrets(context.TODO(), clt, "my-tls-secret", "my-ca-secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid TLS certificate/key pair")
	})

	t.Run("Secrets in different namespaces", func(t *testing.T) {
		tlsSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tls-secret",
				Namespace: "tls-namespace",
			},
			Data: map[string][]byte{
				"tls.crt": certPem,
				"tls.key": keyPem,
			},
		}
		caSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ca-secret",
				Namespace: "ca-namespace",
			},
			Data: map[string][]byte{
				"ca.crt": certPem,
			},
		}

		clientset := kubefake.NewSimpleClientset(tlsSecret, caSecret)
		clt := &kube.KubernetesClient{Clientset: clientset}

		clientCert, clientKey, caData, err := readTLSFromExistingSecrets(context.TODO(), clt, "tls-namespace/tls-secret", "ca-namespace/ca-secret")
		require.NoError(t, err)
		assert.Equal(t, string(certPem), clientCert)
		assert.Equal(t, string(keyPem), clientKey)
		assert.Equal(t, string(certPem), caData)
	})
}

func Test_checkClusterNameConflict(t *testing.T) {
	const ns = "argocd"

	clusterSecret := func(secretName, clusterName, server string) *v1.Secret {
		return &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: ns,
				Labels: map[string]string{
					common.LabelKeySecretType: common.LabelValueSecretTypeCluster,
				},
			},
			Data: map[string][]byte{
				"name":   []byte(clusterName),
				"server": []byte(server),
			},
		}
	}

	tests := []struct {
		name      string
		agentName string
		secrets   []*v1.Secret
		wantErr   []string
	}{
		{
			name:      "no cluster secrets exist",
			agentName: "my-agent",
		},
		{
			name:      "only the agent's own cluster secret exists",
			agentName: "my-agent",
			secrets: []*v1.Secret{
				clusterSecret("cluster-my-agent", "my-agent", "https://argocd-agent-resource-proxy:9090?agentName=my-agent"),
			},
		},
		{
			name:      "other cluster secrets use different names",
			agentName: "my-agent",
			secrets: []*v1.Secret{
				clusterSecret("cluster-a", "cluster-a", "https://a.example.com"),
				clusterSecret("cluster-b", "cluster-b", "https://b.example.com"),
			},
		},
		{
			name:      "another cluster secret uses the agent's name",
			agentName: "my-agent",
			secrets: []*v1.Secret{
				clusterSecret("registered-cluster", "my-agent", "https://my-agent.eks.amazonaws.com"),
			},
			wantErr: []string{`"my-agent"`, `"registered-cluster"`, "https://my-agent.eks.amazonaws.com"},
		},
		{
			name:      "conflict is detected even if the agent's own secret exists",
			agentName: "my-agent",
			secrets: []*v1.Secret{
				clusterSecret("cluster-my-agent", "my-agent", "https://argocd-agent-resource-proxy:9090?agentName=my-agent"),
				clusterSecret("registered-cluster", "my-agent", "https://my-agent.eks.amazonaws.com"),
			},
			wantErr: []string{`"registered-cluster"`},
		},
		{
			name:      "cluster secret without a name field is ignored",
			agentName: "my-agent",
			secrets: []*v1.Secret{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "no-name",
						Namespace: ns,
						Labels: map[string]string{
							common.LabelKeySecretType: common.LabelValueSecretTypeCluster,
						},
					},
					Data: map[string][]byte{"server": []byte("https://example.com")},
				},
			},
		},
		{
			name:      "secrets that are not cluster secrets are ignored",
			agentName: "my-agent",
			secrets: []*v1.Secret{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "some-secret",
						Namespace: ns,
						Labels: map[string]string{
							common.LabelKeySecretType: common.LabelValueSecretTypeRepository,
						},
					},
					Data: map[string][]byte{"name": []byte("my-agent")},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "unlabeled", Namespace: ns},
					Data:       map[string][]byte{"name": []byte("my-agent")},
				},
			},
		},
		{
			name:      "cluster secrets in other namespaces are ignored",
			agentName: "my-agent",
			secrets: []*v1.Secret{
				func() *v1.Secret {
					s := clusterSecret("registered-cluster", "my-agent", "https://my-agent.example.com")
					s.Namespace = "other"
					return s
				}(),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := make([]runtime.Object, 0, len(tt.secrets))
			for _, s := range tt.secrets {
				objs = append(objs, s)
			}
			clientset := kubefake.NewSimpleClientset(objs...)

			err := checkClusterNameConflict(context.TODO(), clientset, ns, tt.agentName)
			if len(tt.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, want := range tt.wantErr {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func Test_labelSliceToMap(t *testing.T) {
	tests := []struct {
		name    string
		in      []string
		want    map[string]string
		wantErr string
	}{
		{name: "no labels", in: nil, want: map[string]string{}},
		{name: "several labels", in: []string{"a=b", "c=d"}, want: map[string]string{"a": "b", "c": "d"}},
		{name: "value may contain equals signs", in: []string{"a=b=c"}, want: map[string]string{"a": "b=c"}},
		{name: "empty value is allowed", in: []string{"a="}, want: map[string]string{"a": ""}},
		{name: "missing equals sign", in: []string{"ab"}, wantErr: "couldn't parse label definition 'ab'"},
		{name: "duplicate key", in: []string{"a=b", "a=c"}, wantErr: "label 'a' already set with value 'b'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := labelSliceToMap(tt.in)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
