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

package client

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"

	"github.com/argoproj-labs/argocd-agent/internal/auth"
	"github.com/argoproj-labs/argocd-agent/internal/config"
	"github.com/argoproj-labs/argocd-agent/internal/grpcutil"
	"github.com/argoproj-labs/argocd-agent/internal/logging"
	"github.com/argoproj-labs/argocd-agent/internal/spire"
	"github.com/argoproj-labs/argocd-agent/internal/tlsutil"
	"github.com/argoproj-labs/argocd-agent/internal/version"
	"github.com/argoproj-labs/argocd-agent/pkg/api/grpc/authapi"
	"github.com/argoproj-labs/argocd-agent/pkg/api/grpc/versionapi"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/golang-jwt/jwt/v5"
	"github.com/sirupsen/logrus"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	grpchttp1client "golang.stackrox.io/grpc-http1/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

// Time interval left for access token refresh
const tokenRefreshThreshold = 30 * time.Second

type timeouts struct {
	dialTimeout         time.Duration
	tlsHandshakeTimeout time.Duration
}

type token struct {
	RawToken string
	Claims   jwt.Claims
}

func NewToken(tok string) (*token, error) {
	r := &token{}
	r.RawToken = tok
	parser := jwt.NewParser()
	t, _, err := parser.ParseUnverified(tok, jwt.MapClaims{})
	if err != nil {
		return nil, err
	}
	r.Claims = t.Claims
	return r, nil
}

// Remote represents a remote argocd-agent server component. Remote is used only by the agent component, and not by principal.
type Remote struct {
	hostname          string
	port              int
	tlsConfig         *tls.Config
	tokenMu           sync.Mutex
	accessToken       *token
	refreshToken      *token
	authMethod        string
	creds             auth.Credentials
	backoff           wait.Backoff
	connMu            sync.Mutex
	conn              *grpc.ClientConn
	clientID          string
	clientMode        types.AgentMode
	timeouts          timeouts
	enableWebSocket   bool
	enableCompression bool
	// insecurePlaintext disables TLS for the connection. Use when Istio sidecar
	// handles mTLS termination.
	insecurePlaintext bool

	// Time interval for agent to principal ping
	keepAlivePingInterval time.Duration

	// The largest GRPC message size supported, configurable via env/param
	MaxGRPCMessageSize int

	// agentVersion is the version of the agent, used for handshake validation
	agentVersion string

	// agentNamespace is the namespace where the agent is running.
	agentNamespace string

	// spireSource provides JWT-SVIDs for SPIFFE authentication
	spireSource *spire.Source

	// grpcClientMetrics holds gRPC client-side Prometheus metrics
	grpcClientMetrics *grpcprom.ClientMetrics

	onAuthenticated onAuthenticatedFunc
	onAuthFailure   func()

	// tlsSource watches the static client certificate so a later handshake
	// can use renewed material without a process restart.
	tlsSource tlsutil.TLSSource
	// caSource watches the root CA pool used to verify the principal.
	caSource tlsutil.TLSSource
	// rootCAs is the latest CA pool. A new connection copies it. An active
	// handshake does not read this field, so a reload does not race with it.
	rootCAs atomic.Pointer[x509.CertPool]
	// certIdentity is the subject and URI SANs of the current client certificate.
	certIdentity string
	// certFingerprint is the SHA-256 fingerprint of the current client certificate.
	certFingerprint string
	// tlsMu guards certIdentity and certFingerprint.
	tlsMu sync.Mutex
}

type RemoteOption func(r *Remote) error

func (r *Remote) WithBackoff(backoff wait.Backoff) RemoteOption {
	return func(r *Remote) error {
		r.backoff = backoff
		return nil
	}
}

func (r *Remote) WithDialTimeout(t time.Duration) RemoteOption {
	return func(r *Remote) error {
		r.timeouts.dialTimeout = t
		return nil
	}
}

func (r *Remote) WithTLSHandShakeTimeout(t time.Duration) RemoteOption {
	return func(r *Remote) error {
		r.timeouts.tlsHandshakeTimeout = t
		return nil
	}
}

func WithTLSClientCert(cert *x509.Certificate, key crypto.PrivateKey) RemoteOption {
	return func(r *Remote) error {
		c, err := tlsutil.TLSCertFromX509(cert, key)
		if err != nil {
			return err
		}
		r.tlsConfig.Certificates = append(r.tlsConfig.Certificates, c)
		return nil
	}
}

// WithTLSClientCertFromBytes configures the Remote to present the client cert
// given as certData and private key given as keyData on every outbound
// connection. Both, certData and keyData must be PEM encoded.
func WithTLSClientCertFromBytes(certData []byte, keyData []byte) RemoteOption {
	return func(r *Remote) error {
		c, err := tls.X509KeyPair(certData, keyData)
		if err != nil {
			return err
		}
		r.tlsConfig.Certificates = append(r.tlsConfig.Certificates, c)
		return nil
	}
}

// WithTLSClientCertFromFile configures the Remote to present the client cert
// loaded from certPath and private key loaded from keyPath on every outbound
// connection.
func WithTLSClientCertFromFile(certPath, keyPath string) RemoteOption {
	return func(r *Remote) error {
		c, err := tlsutil.TLSCertFromFile(certPath, keyPath, true)
		if err != nil {
			return fmt.Errorf("unable to read TLS client cert: %w", err)
		}
		r.tlsConfig.Certificates = append(r.tlsConfig.Certificates, c)
		return nil
	}
}

// WithTLSClientCertFromSecret configures the remote to present the client cert
// loaded from the secret on every outbound connection.
func WithTLSClientCertFromSecret(kube kubernetes.Interface, namespace, name string) RemoteOption {
	return func(r *Remote) error {
		c, err := tlsutil.TLSCertFromSecret(context.Background(), kube, namespace, name)
		if err != nil {
			return fmt.Errorf("unable to read TLS client from secret: %w", err)
		}
		r.tlsConfig.Certificates = append(r.tlsConfig.Certificates, c)
		return nil
	}
}

// WithSPIRE configures the Remote to use SPIRE for TLS and accepts the listed principal SPIFFE IDs.
// When useMTLS is true, the agent presents its X.509-SVID as a client certificate
// for mTLS authentication. When false, only server verification is configured
// and JWT-SVIDs are used for authentication instead.
func WithSPIRE(source *spire.Source, useMTLS bool, principalIDs ...spiffeid.ID) RemoteOption {
	return func(r *Remote) error {
		if len(principalIDs) == 0 {
			return fmt.Errorf("at least one principal SPIFFE ID is required")
		}
		r.spireSource = source
		spiffeTLS := tlsconfig.TLSClientConfig(source.X509Source(), tlsconfig.AuthorizeOneOf(principalIDs...))
		r.tlsConfig.InsecureSkipVerify = spiffeTLS.InsecureSkipVerify
		r.tlsConfig.VerifyPeerCertificate = spiffeTLS.VerifyPeerCertificate
		r.tlsConfig.VerifyConnection = spiffeTLS.VerifyConnection
		if useMTLS {
			r.tlsConfig.GetClientCertificate = tlsconfig.GetClientCertificate(source.X509Source())
		}
		return nil
	}
}

// WithRootAuthorities configures the Remote to use TLS certificate authorities
// from PEM data in caData for verifying server certificates.
func WithRootAuthorities(caData []byte) RemoteOption {
	return func(r *Remote) error {
		pool := x509.NewCertPool()
		ok := pool.AppendCertsFromPEM(caData)
		if !ok {
			return fmt.Errorf("invalid PEM data")
		}
		r.tlsConfig.RootCAs = pool
		return nil
	}
}

// WithRootAuthoritiesFromFile configures the Remote to use TLS certificate
// authorities from file caPath for verifying server certificates.
func WithRootAuthoritiesFromFile(caPath string) RemoteOption {
	return func(r *Remote) error {
		pemData, err := os.ReadFile(caPath)
		if err != nil {
			return err
		}
		pool := x509.NewCertPool()
		ok := pool.AppendCertsFromPEM(pemData)
		if !ok {
			return fmt.Errorf("invalid PEM data in %s", caPath)
		}
		r.tlsConfig.RootCAs = pool
		//nolint:staticcheck
		log().Infof("Loaded %d cert(s) into the root CA pool", len(r.tlsConfig.RootCAs.Subjects()))
		return nil
	}
}

// WithRootAuthoritiesFromSecret configures the remote to use TLS certificate
// authorities from the secret specified by name and namespace. If field is
// non-empty, the root CA's certificate will be loaded only from the given
// field. Otherwise, the ConfigMap is expected to contain one or more
// certificates in each field of the ConfigMap, and all certificates will be
// loaded into the certificate pool.
func WithRootAuthoritiesFromSecret(kube kubernetes.Interface, namespace, name string, fields ...string) RemoteOption {
	return func(r *Remote) error {
		pool, err := tlsutil.X509CertPoolFromSecret(context.Background(), kube, namespace, name, fields...)
		if err != nil {
			return err
		}
		r.tlsConfig.RootCAs = pool
		return nil
	}
}

// WithInsecureSkipTLSVerify configures the Remote to skip verification of the
// TLS server certificate
func WithInsecureSkipTLSVerify() RemoteOption {
	return func(r *Remote) error {
		r.tlsConfig.InsecureSkipVerify = true
		return nil
	}
}

// WithInsecurePlaintext disables TLS for the connection. This should only be
// used when running behind a service mesh (e.g., Istio) that handles mTLS
// termination at the sidecar level.
//
// INSECURE: Do not use this without a service mesh providing transport security.
func WithInsecurePlaintext() RemoteOption {
	return func(r *Remote) error {
		log().Warn("INSECURE: Agent will connect without TLS - ensure Istio or similar service mesh provides mTLS")
		r.insecurePlaintext = true
		return nil
	}
}

// The agent will rely on gRPC over WebSocket for bi-directional streaming. This option could be enabled
// when there is an intermediate component that is HTTP/2 incompatible and downgrades the incoming request to HTTP/1.1
func WithWebSocket(enableWebSocket bool) RemoteOption {
	return func(r *Remote) error {
		r.enableWebSocket = enableWebSocket
		return nil
	}
}

func WithAuth(method string, creds auth.Credentials) RemoteOption {
	return func(r *Remote) error {
		r.authMethod = method
		r.creds = creds
		return nil
	}
}

func WithClientMode(mode types.AgentMode) RemoteOption {
	return func(r *Remote) error {
		r.clientMode = mode
		return nil
	}
}

func WithKeepAlivePingInterval(interval time.Duration) RemoteOption {
	return func(r *Remote) error {
		r.keepAlivePingInterval = interval
		return nil
	}
}

func WithCompression(flag bool) RemoteOption {
	return func(r *Remote) error {
		r.enableCompression = flag
		return nil
	}
}

// WithMaxGRPCMessageSize configures the maximum gRPC message size (in bytes)
// for both sending and receiving on the agent client connection.
func WithMaxGRPCMessageSize(size int) RemoteOption {
	return func(r *Remote) error {
		if size <= 0 {
			return fmt.Errorf("grpc max message size must be greater than 0")
		}
		r.MaxGRPCMessageSize = size
		return nil
	}
}

// WithMinimumTLSVersion configures the minimum TLS version the client will accept.
func WithMinimumTLSVersion(version string) RemoteOption {
	return func(r *Remote) error {
		v, err := tlsutil.TLSVersionFromName(version)
		if err != nil {
			return err
		}
		r.tlsConfig.MinVersion = v
		return nil
	}
}

func WithAgentNamespace(namespace string) RemoteOption {
	return func(r *Remote) error {
		r.agentNamespace = namespace
		return nil
	}
}

// WithGRPCClientMetrics attaches gRPC Prometheus client-side metrics
// interceptors to every outgoing RPC.
func WithGRPCClientMetrics(m *grpcprom.ClientMetrics) RemoteOption {
	return func(r *Remote) error {
		r.grpcClientMetrics = m
		return nil
	}
}

// WithMaximumTLSVersion configures the maximum TLS version the client will use.
func WithMaximumTLSVersion(version string) RemoteOption {
	return func(r *Remote) error {
		v, err := tlsutil.TLSVersionFromName(version)
		if err != nil {
			return err
		}
		r.tlsConfig.MaxVersion = v
		return nil
	}
}

// WithTLSCipherSuites configures the TLS cipher suites the client will use.
// If an unknown cipher suite is specified, an error is returned.
func WithTLSCipherSuites(cipherSuites []string) RemoteOption {
	return func(r *Remote) error {
		cipherIDs, err := tlsutil.ParseCipherSuites(cipherSuites)
		if err != nil {
			return err
		}
		r.tlsConfig.CipherSuites = cipherIDs
		return nil
	}
}

func NewRemote(hostname string, port int, opts ...RemoteOption) (*Remote, error) {
	r := &Remote{
		hostname: hostname,
		port:     port,
		tlsConfig: &tls.Config{
			ServerName: hostname,
		},
		backoff: wait.Backoff{
			Duration: 1 * time.Second,
			Factor:   2,
			Cap:      1 * time.Minute,
		},
		clientMode:         types.AgentModeAutonomous,
		MaxGRPCMessageSize: grpcutil.DefaultGRPCMaxMessageSize,
		agentVersion:       version.New("argocd-agent").Version(),
	}
	for _, o := range opts {
		if err := o(r); err != nil {
			return nil, err
		}
	}

	// Validate TLS configuration after all options have been applied
	if err := tlsutil.ValidateTLSConfig(r.tlsConfig.MinVersion, r.tlsConfig.MaxVersion, r.tlsConfig.CipherSuites, r.tlsConfig.CurvePreferences); err != nil {
		return nil, err
	}

	return r, nil
}

// Hostname returns the name of the host this remote connects to
func (r *Remote) Hostname() string {
	return r.hostname
}

// Port returns the port number this remote connects to on the remote host
func (r *Remote) Port() int {
	return r.port
}

// Addr returns a string representation of the address this remote connects to
func (r *Remote) Addr() string {
	return fmt.Sprintf("%s:%d", r.hostname, r.port)
}

// Creds returns the credentials this Remote uses to connect to the remote host
func (r *Remote) Creds() auth.Credentials {
	return r.creds
}

func (r *Remote) retriable(err error) bool {
	st, ok := status.FromError(err)
	if ok {
		switch st.Code() {
		case codes.Canceled, codes.FailedPrecondition, codes.InvalidArgument:
			return false
		}
	}
	return true
}

func (r *Remote) unaryAuthInterceptor(ctx context.Context, method string, req any, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	log().Infof("Outgoing unary call to %s", method)

	// Auth methods do not need token refresh, so we can call the invoker directly
	if isAuthMethod(method) {
		return invoker(ctx, method, req, reply, cc, opts...)
	}
	nCtx := ctx

	// For other methods, we need to check if the token is valid or refresh it
	if token := r.getValidAccessToken(ctx); token != "" {
		nCtx = metadata.AppendToOutgoingContext(ctx, "authorization", token)
	}
	return invoker(nCtx, method, req, reply, cc, opts...)
}

func (r *Remote) streamAuthInterceptor(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	log().Infof("Outgoing stream call to %s", method)
	nCtx := ctx
	if token := r.getValidAccessToken(ctx); token != "" {
		nCtx = metadata.AppendToOutgoingContext(ctx, "authorization", token)
	}
	return streamer(nCtx, desc, cc, method, opts...)
}

func connectBackoff() wait.Backoff {
	return wait.Backoff{
		Steps:    math.MaxInt,
		Duration: 1 * time.Second,
		Factor:   1.2,
		Cap:      1 * time.Minute,
	}
}

func isAuthMethod(method string) bool {
	return method == "/authapi.Authentication/Authenticate" ||
		method == "/authapi.Authentication/RefreshToken"
}

// getValidAccessToken checks whether the access token is about to expire and,
// if yes, then it uses the stored refresh token to obtain a new one from the principal.
// It returns refreshed or existing token to the caller which is attached to the request.
func (r *Remote) getValidAccessToken(ctx context.Context) string {
	r.tokenMu.Lock()
	defer r.tokenMu.Unlock()

	if r.accessToken == nil || r.refreshToken == nil {
		if r.accessToken != nil {
			return r.accessToken.RawToken
		}
		return ""
	}

	exp, err := r.accessToken.Claims.GetExpirationTime()
	if err != nil || exp == nil {
		return r.accessToken.RawToken
	}

	remainingTime := time.Until(exp.Time)
	if remainingTime > tokenRefreshThreshold {
		return r.accessToken.RawToken
	}

	log().Info("Access token is about to expire, refreshing")

	conn := r.Conn()
	if conn == nil {
		log().Warn("No connection available for token refresh")
		return r.accessToken.RawToken
	}

	authClient := authapi.NewAuthenticationClient(conn)
	resp, err := authClient.RefreshToken(ctx, &authapi.RefreshTokenRequest{
		RefreshToken: r.refreshToken.RawToken,
	})
	if err != nil {
		log().Warnf("Token refresh failed: %v", err)
		return r.accessToken.RawToken
	}

	newAccessToken, err := NewToken(resp.AccessToken)
	if err != nil {
		log().Warnf("Invalid access token from refresh response: %v", err)
		return r.accessToken.RawToken
	}
	r.accessToken = newAccessToken

	if resp.RefreshToken != "" {
		newRefreshToken, err := NewToken(resp.RefreshToken)
		if err != nil {
			log().Warnf("Could not parse new refresh token: %v", err)
		} else {
			r.refreshToken = newRefreshToken
		}
	}

	log().Info("Access token refreshed successfully")
	return r.accessToken.RawToken
}

// Disconnect closes the underlying gRPC connection and nils it out.
func (r *Remote) Disconnect() {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	if r.conn != nil {
		r.conn.Close()
		r.conn = nil
	}
}

func (r *Remote) newClientConn(ctx context.Context, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	var conn *grpc.ClientConn
	var err error
	if r.enableWebSocket {
		grpcHTTP1Opts := []grpchttp1client.ConnectOption{
			grpchttp1client.UseWebSocket(true),
			grpchttp1client.DialOpts(opts...),
		}

		// Use nil TLS config for plaintext mode (WebSocket over HTTP)
		var tlsCfg *tls.Config
		if !r.insecurePlaintext {
			tlsCfg = r.tlsConfigForDial()
		}
		conn, err = grpchttp1client.ConnectViaProxy(ctx, r.Addr(), tlsCfg, grpcHTTP1Opts...)
	} else {
		// Use insecure credentials for plaintext mode (e.g., behind Istio)
		if r.insecurePlaintext {
			opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
		} else {
			opts = append(opts, grpc.WithTransportCredentials(credentials.NewTLS(r.tlsConfigForDial())))
		}

		conn, err = grpc.NewClient(r.Addr(), opts...)
	}
	return conn, err
}

// Connect connects this Remote to the remote host and performs authentication.
// If the remote is configured with a retry, Connect will keep trying to
// establish a connection to the remote host until either the number of maximum
// retries has been reached or the context ctx is canceled or expired.
//
// When Connect returns nil, the connection was successfully established and an
// authentication token has been received.
func (r *Remote) Connect(ctx context.Context, forceReauth bool) error {
	r.connMu.Lock()
	if r.conn != nil {
		log().Warn("Connect called with existing connection; closing stale conn")
		r.conn.Close()
		r.conn = nil
	}
	r.connMu.Unlock()

	cparams := grpc.ConnectParams{
		MinConnectTimeout: 365 * 24 * time.Hour,
	}

	unaryInterceptors := []grpc.UnaryClientInterceptor{
		r.unaryAuthInterceptor,
		grpcutil.UnaryClientMsgSizeInterceptor(r.MaxGRPCMessageSize),
	}
	streamInterceptors := []grpc.StreamClientInterceptor{
		r.streamAuthInterceptor,
		grpcutil.StreamClientMsgSizeInterceptor(r.MaxGRPCMessageSize),
	}

	// Prepend gRPC Prometheus interceptors so they observe all RPCs.
	if r.grpcClientMetrics != nil {
		unaryInterceptors = append(
			[]grpc.UnaryClientInterceptor{r.grpcClientMetrics.UnaryClientInterceptor()},
			unaryInterceptors...,
		)
		streamInterceptors = append(
			[]grpc.StreamClientInterceptor{r.grpcClientMetrics.StreamClientInterceptor()},
			streamInterceptors...,
		)
	}

	opts := []grpc.DialOption{
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(r.MaxGRPCMessageSize), grpc.MaxCallSendMsgSize(r.MaxGRPCMessageSize)),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		grpc.WithConnectParams(cparams),
		grpc.WithUserAgent("argocd-agent/v0.0.1"),
		grpc.WithChainUnaryInterceptor(unaryInterceptors...),
		grpc.WithChainStreamInterceptor(streamInterceptors...),
	}

	if r.enableCompression {
		log().Debug("gRPC compression is enabled.")
		opts = append(opts, grpc.WithDefaultCallOptions(grpc.UseCompressor(gzip.Name)))
	}

	if r.keepAlivePingInterval != 0 {
		log().Debugf("Agent ping to principal is enabled, agent will send a ping event after every %s.", r.keepAlivePingInterval)
		opts = append(opts, grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: r.keepAlivePingInterval}))
	}

	var (
		conn *grpc.ClientConn
		err  error
	)
	authenticated := false
	cBackoff := connectBackoff()

	// We try to authenticate to the remote repeatedly, until either of the
	// following events happen:
	//
	// 1) The retry attempts are used up or
	// 2) The context expires or is canceled
	err = retry.OnError(cBackoff, r.retriable, func() error {
		select {
		case <-ctx.Done():
			return status.Error(codes.Canceled, "context canceled")
		default:
			conn, err = r.newClientConn(ctx, opts...)
			if err != nil {
				return err
			}
			authC := authapi.NewAuthenticationClient(conn)

			creds := r.creds
			// When SPIRE is configured with JWT authentication,
			// fetch the JWT-SVID and include it in the credentials.
			if r.spireSource != nil && r.authMethod == auth.MethodSPIFFEJWT {
				jwtToken, jwtErr := r.spireSource.FetchJWTSVID(ctx, config.SPIREJWTAudience)
				if jwtErr != nil {
					logrus.Errorf("Failed to fetch JWT-SVID: %v (retrying in %v)", jwtErr, cBackoff.Step())
					return jwtErr
				}
				creds = auth.Credentials{"token": jwtToken}
			}

			authReq := &authapi.AuthRequest{
				Method:         r.authMethod,
				Credentials:    creds,
				Mode:           r.clientMode.String(),
				Version:        r.agentVersion,
				AgentNamespace: r.agentNamespace,
			}
			resp, ierr := authC.Authenticate(ctx, authReq)
			defer func() {
				if ierr != nil {
					conn.Close()
				}
			}()
			if ierr != nil {
				if r.onAuthFailure != nil {
					r.onAuthFailure()
				}
				st, ok := status.FromError(ierr)
				if ok {
					if st.Code() == codes.FailedPrecondition {
						log().Errorf("Version mismatch with principal: %v", st.Message())
						return ierr // preserve gRPC status for retriable() check
					}
					if st.Code() == codes.InvalidArgument {
						log().Errorf("Agent version validation failed: %v", st.Message())
						return ierr // preserve gRPC status for retriable() check
					}
				}
				logrus.Warnf("Auth failure: %v (retrying in %v)", ierr, cBackoff.Step())
				return ierr
			}

			r.tokenMu.Lock()
			defer r.tokenMu.Unlock()
			r.accessToken, ierr = NewToken(resp.AccessToken)
			if ierr != nil {
				logrus.Warnf("Auth failure: %v (retrying in %v)", ierr, cBackoff.Step())
				return ierr
			}
			r.refreshToken, ierr = NewToken(resp.RefreshToken)
			if ierr != nil {
				logrus.Warnf("Auth failure: %v (retrying in %v)", ierr, cBackoff.Step())
				return ierr
			}
			r.clientID, ierr = r.accessToken.Claims.GetSubject()
			if ierr != nil {
				return ierr
			}

			if r.onAuthenticated != nil {
				r.onAuthenticated(resp.PrincipalNamespace)
			}

			authenticated = true
			return nil
		}
	})
	if err != nil {
		// Connection is already closed by the defer func in the retry loop
		// if the loop exits with an error
		return err
	}

	// Gotta make sure we went through the retry.OnError loop at least once and
	// successfully authenticated during execution.
	if !authenticated {
		conn.Close()
		return fmt.Errorf("unknown authentication failure")
	}
	log().Infof("Authentication successful")
	versionC := versionapi.NewVersionClient(conn)
	vr, err := versionC.Version(ctx, &versionapi.VersionRequest{})
	if err != nil {
		conn.Close()
		return err
	}
	log().Infof("Connected to %s", vr.Version)
	r.connMu.Lock()
	r.conn = conn
	r.connMu.Unlock()
	return nil
}

// Conn returns this remote's underlying gRPC connection object. It should
// be treated as read-only.
func (r *Remote) Conn() *grpc.ClientConn {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	return r.conn
}

// onAuthenticatedFunc is called after a successful authentication handshake.
// principalNamespace is the namespace the principal reported in its auth response.
type onAuthenticatedFunc func(principalNamespace string)

// ClientID returns the client ID used by this remote
func (r *Remote) ClientID() string {
	return r.clientID
}

// AuthMethod returns the name of the auth method configured for this remote
func (r *Remote) AuthMethod() string {
	return r.authMethod
}

// SetClientMode sets the client mode to be used by this remote
func (r *Remote) SetClientMode(mode types.AgentMode) {
	r.clientMode = mode
}

// SetClientID sets the client ID for this remote
// The only use case for this is to be used in unit testing.
func (r *Remote) SetClientID(id string) {
	r.clientID = id
}

// SetOnAuthenticated registers a callback invoked after a successful auth
// handshake, receiving the principal's namespace from the AuthResponse.
func (r *Remote) SetOnAuthenticated(fn onAuthenticatedFunc) {
	r.onAuthenticated = fn
}

// SetOnAuthFailure registers a callback invoked on each authentication failure.
func (r *Remote) SetOnAuthFailure(fn func()) {
	r.onAuthFailure = fn
}

func log() *logrus.Entry {
	return logging.GetDefaultLogger().ModuleLogger("Connector")
}
