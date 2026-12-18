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

package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/argoproj-labs/argocd-agent/cmd/cmdutil"
	"github.com/argoproj-labs/argocd-agent/internal/auth"
	"github.com/argoproj-labs/argocd-agent/internal/auth/header"
	"github.com/argoproj-labs/argocd-agent/internal/auth/mtls"
	"github.com/argoproj-labs/argocd-agent/internal/auth/spiffejwt"
	"github.com/argoproj-labs/argocd-agent/internal/auth/userpass"
	"github.com/argoproj-labs/argocd-agent/internal/blocklist"
	"github.com/argoproj-labs/argocd-agent/internal/config"
	"github.com/argoproj-labs/argocd-agent/internal/env"
	"github.com/argoproj-labs/argocd-agent/internal/grpcutil"
	"github.com/argoproj-labs/argocd-agent/internal/kube"
	"github.com/argoproj-labs/argocd-agent/internal/labels"
	"github.com/argoproj-labs/argocd-agent/internal/profile"
	"github.com/argoproj-labs/argocd-agent/internal/settings"
	"github.com/argoproj-labs/argocd-agent/internal/spire"
	"github.com/argoproj-labs/argocd-agent/internal/tlsutil"
	"github.com/argoproj-labs/argocd-agent/internal/tracing"
	"github.com/argoproj-labs/argocd-agent/pkg/ha"
	"github.com/argoproj-labs/argocd-agent/principal"
	cacheutil "github.com/argoproj/argo-cd/v3/util/cache"

	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spiffe/go-spiffe/v2/bundle/jwtbundle"
)

// NewPrincipalRunCommand returns a new principal run command.
func NewPrincipalRunCommand() *cobra.Command {
	var (
		listenHost                string
		listenPort                int
		logLevels                 []string
		logFormat                 string
		fullDetailCategories      []string
		metricsPort               int
		namespace                 string
		allowedNamespaces         []string
		kubeConfig                string
		kubeContext               string
		tlsSecretName             string
		tlsCert                   string
		tlsKey                    string
		jwtSecretName             string
		jwtKey                    string
		allowTLSGenerate          bool
		allowJwtGenerate          bool
		insecurePlaintext         bool
		authMethod                string
		rootCaSecretName          string
		rootCaPath                string
		requireClientCerts        bool
		clientCertSubjectMatch    bool
		autoNamespaceAllow        bool
		autoNamespacePattern      string
		autoNamespaceLabels       []string
		enableWebSocket           bool
		enableResourceProxy       bool
		resourceProxyAddress      string
		pprofPort                 int
		pprofEnabled              bool
		paramsConfigMap           string
		resourceProxySecretName   string
		resourceProxyCertPath     string
		resourceProxyKeyPath      string
		resourceProxyCaSecretName string
		resourceProxyCAPath       string

		tlsMinVersion       string
		tlsMaxVersion       string
		tlsCipherSuites     []string
		tlsCurvePreferences []string

		// Minimum time duration for agent to wait before sending next keepalive ping to principal
		// if agent sends ping more often than specified interval then connection will be dropped
		// Ex: "30m", "1h" or "1h20m10s". Valid time units are "s", "m", "h".
		keepAliveMinimumInterval time.Duration

		redisAddress         string
		redisPassword        string
		redisCredsDirPath    string
		redisCompressionType string
		disableRedisProxy    bool
		healthzPort          int

		maxGRPCMessageSize int

		numEventProcessors int

		// OpenTelemetry configuration
		otlpAddress  string
		otlpInsecure bool

		destinationBasedMapping bool
		labelSelector           string

		enableSelfClusterRegistration bool
		selfRegClientCertSecretName   string
		selfRegSecretLabels           map[string]string
		// Redis TLS configuration
		redisTLSEnabled               bool
		redisProxyServerTLSCertPath   string
		redisProxyServerTLSKeyPath    string
		redisProxyServerTLSSecretName string
		redisTLSCAPath                string
		redisTLSCASecretName          string
		redisTLSInsecure              bool

		// HA configuration
		haEnabled                      bool
		haPreferredRole                string
		haPeerAddress                  string
		haFailoverTimeout              time.Duration
		haAdminPort                    int
		haAllowedReplClients           []string
		haReplicationInitialAckTimeout time.Duration
		haAdminAuth                    string
		haAdminTLSCert                 string
		haAdminTLSKey                  string
		haAdminCA                      string
		haPeerTLSCert                  string
		haPeerTLSKey                   string

		// SPIRE integration
		spireAgentSocket string
		spireAuthMethod  string
	)
	command := &cobra.Command{
		Use:   "principal",
		Short: "Run the argocd-agent principal component",
		Run: func(c *cobra.Command, args []string) {
			if len(tlsCurvePreferences) == 1 && tlsCurvePreferences[0] == "list" {
				cmdutil.PrintAvailableCurvePreferences()
				return
			}
			ctx, cancelFn := context.WithCancel(context.Background())
			defer cancelFn()

			// Initialize OpenTelemetry tracing if enabled
			if otlpAddress != "" {
				shutdownTracer, err := tracing.InitTracer(ctx, "principal", otlpAddress, otlpInsecure)
				if err != nil {
					cmdutil.Fatal("Failed to initialize OpenTelemetry tracing: %v", err)
				}
				defer func() {
					if err := shutdownTracer(ctx); err != nil {
						logrus.Errorf("Error shutting down tracer: %v", err)
					}
				}()
				logrus.Infof("OpenTelemetry tracing initialized (address=%s)", otlpAddress)
			}

			opts := []principal.ServerOption{}
			if formatter, err := cmdutil.LogFormatter(logFormat); err != nil {
				cmdutil.Fatal("%s", err.Error())
			} else {
				logrus.SetFormatter(formatter)
			}

			subLoggers := cmdutil.SubSystemLoggers{
				ResourceProxyLogger:       cmdutil.CreateLogger(logFormat),
				RedisProxyLogger:          cmdutil.CreateLogger(logFormat),
				GrpcEventLogger:           cmdutil.CreateLogger(logFormat),
				InformerEventBufferLogger: cmdutil.CreateLogger(logFormat),
			}

			if len(logLevels) == 0 {
				logLevels = append(logLevels, "info")
			}
			if len(logLevels) > 0 {
				err := cmdutil.ParseAndApplyLogLevels(logLevels, &subLoggers)
				if err != nil {
					logrus.Errorf("Failed to parse and apply log levels: %v", err)

					logLevels = []string{"info"}
					logrus.Info("Switching to the default log level: info")
					if err := cmdutil.ParseAndApplyLogLevels(logLevels, &subLoggers); err != nil {
						logrus.Errorf("Failed to parse and apply log levels: %v", err)
					}
				}
			}

			if requireClientCerts {
				logrus.Warn("--require-client-certs (ARGOCD_PRINCIPAL_TLS_CLIENT_CERT_REQUIRE) is deprecated and will be removed in a future release. " +
					"The setting is still honored for now. It is redundant with mtls: authentication, which always requires client certificates. " +
					"Leave it unset or false for spiffe-jwt:. If you rely on it with another authentication method, migrate before it is removed.")
			}

			opts = append(opts, principal.WithSubsystemLoggers(subLoggers.ResourceProxyLogger, subLoggers.RedisProxyLogger, subLoggers.GrpcEventLogger))

			cmdutil.ParseFullDetail(fullDetailCategories)

			settingsManager := settings.NewManager(settings.PrincipalKeyPrefix, settings.DefaultConfig{
				LogLevels:    logLevels,
				FullDetail:   fullDetailCategories,
				PprofEnabled: pprofEnabled,
			}, &subLoggers)

			if pprofPort > 0 {
				pprofServer := profile.NewPprofServer(fmt.Sprintf("127.0.0.1:%d", pprofPort), func() bool {
					return settingsManager.PprofEnabled()
				})
				if err := pprofServer.Start(ctx); err != nil {
					cmdutil.Fatal("Failed to start pprof server: %v", err)
				}
			}

			kubeConfig, err := cmdutil.GetKubeConfig(ctx, namespace, kubeConfig, kubeContext)
			if err != nil {
				cmdutil.Fatal("Could not load Kubernetes config: %v", err)
			}

			opts = append(opts, principal.WithListenerAddress(listenHost))
			opts = append(opts, principal.WithListenerPort(listenPort))
			opts = append(opts, principal.WithGRPC(true))
			nsLabels := make(map[string]string)
			if len(autoNamespaceLabels) > 0 &&
				(len(autoNamespaceLabels) != 1 || autoNamespaceLabels[0] != "") {
				nsLabels, err = labels.StringsToMap(autoNamespaceLabels)
				if err != nil {
					cmdutil.Fatal("Could not parse auto namespace labels: %v", err)
				}
			}
			opts = append(opts, principal.WithAutoNamespaceCreate(autoNamespaceAllow, autoNamespacePattern, nsLabels))

			if metricsPort > 0 {
				opts = append(opts, principal.WithMetricsPort(metricsPort))
			}

			opts = append(opts, principal.WithNamespaces(allowedNamespaces...))

			// Validate SPIRE flags
			if spireAgentSocket != "" && spireAuthMethod == "" {
				cmdutil.Fatal("--spire-auth-method is required when --spire-agent-socket is set (use 'jwt' or 'mtls')")
			}
			if spireAuthMethod != "" && spireAgentSocket == "" {
				cmdutil.Fatal("--spire-auth-method requires --spire-agent-socket to be set")
			}
			if spireAuthMethod != "" && spireAuthMethod != "jwt" && spireAuthMethod != "mtls" {
				cmdutil.Fatal("--spire-auth-method must be 'jwt' or 'mtls', got %q", spireAuthMethod)
			}
			if spireAgentSocket != "" && insecurePlaintext {
				cmdutil.Fatal("--spire-agent-socket cannot be used with --insecure-plaintext; SPIRE provides TLS credentials")
			}

			// Configure TLS: SPIRE, plaintext, or static certs
			var spireSource *spire.Source
			if spireAgentSocket != "" {
				logrus.Infof("Using SPIRE for TLS credentials (socket: %s)", spireAgentSocket)
				spireSource, err = spire.New(ctx, spireAgentSocket)
				if err != nil {
					cmdutil.Fatal("Failed to connect to SPIRE Agent: %v", err)
				}
				defer spireSource.Close()
				opts = append(opts, principal.WithSPIRESource(spireSource))
				if authMethod == "" {
					switch spireAuthMethod {
					case "mtls":
						authMethod = `mtls:uri:spiffe://[^/]+/(.+)`
					case "jwt":
						authMethod = `spiffe-jwt:spiffe://[^/]+/(.+)`
					}
				}
			} else if insecurePlaintext {
				logrus.Warn("INSECURE: Running in plaintext mode - ensure Istio or similar service mesh provides mTLS")
				opts = append(opts, principal.WithInsecurePlaintext())
			} else if allowTLSGenerate {
				logrus.Info("Using one-time generated TLS certificate for gRPC")
				opts = append(opts, principal.WithGeneratedTLS("argocd-agent-principal--generated"))
			} else if tlsCert != "" && tlsKey != "" {
				logrus.Infof("Loading gRPC TLS configuration from files cert=%s and key=%s", tlsCert, tlsKey)
				opts = append(opts, principal.WithTLSKeyPairFromPath(tlsCert, tlsKey))
			} else if (tlsCert != "" && tlsKey == "") || (tlsCert == "" && tlsKey != "") {
				cmdutil.Fatal("Both --tls-cert and --tls-key have to be given")
			} else {
				logrus.Infof("Loading gRPC TLS certificate from secret %s/%s", namespace, tlsSecretName)
				opts = append(opts, principal.WithTLSKeyPairFromSecret(kubeConfig.Clientset, namespace, tlsSecretName))
			}

			// Only load root CA if not in plaintext or SPIRE mode
			if !insecurePlaintext && spireAgentSocket == "" {
				if rootCaPath != "" {
					logrus.Infof("Loading root CA certificate from file %s", rootCaPath)
					opts = append(opts, principal.WithTLSRootCaFromFile(rootCaPath))
				} else {
					logrus.Infof("Loading root CA certificate from secret %s/%s", namespace, rootCaSecretName)
					opts = append(opts, principal.WithTLSRootCaFromSecret(kubeConfig.Clientset, namespace, rootCaSecretName, "tls.crt", "ca.crt"))
				}
			}

			if !insecurePlaintext && spireAgentSocket == "" {
				opts = append(opts, principal.WithTLSHotReload(true))
			} else {
				logrus.Info("TLS Hot Reloading disabled due to SPIRE or insecurePlaintext being enabled")
			}

			opts = append(opts, principal.WithClientCertSubjectMatch(clientCertSubjectMatch))

			if tlsMinVersion != "" {
				opts = append(opts, principal.WithMinimumTLSVersion(tlsMinVersion))
			}
			if tlsMaxVersion != "" {
				opts = append(opts, principal.WithMaximumTLSVersion(tlsMaxVersion))
			}
			if len(tlsCipherSuites) == 1 && tlsCipherSuites[0] == "list" {
				cmdutil.PrintAvailableCipherSuites()
				return
			}
			if len(tlsCipherSuites) > 0 && (len(tlsCipherSuites) != 1 || tlsCipherSuites[0] != "") {
				opts = append(opts, principal.WithTLSCipherSuites(tlsCipherSuites))
			}
			if len(tlsCurvePreferences) > 0 && (len(tlsCurvePreferences) != 1 || tlsCurvePreferences[0] != "") {
				opts = append(opts, principal.WithTLSCurvePreferences(tlsCurvePreferences))
			}

			opts = append(opts, principal.WithResourceProxyEnabled(enableResourceProxy))

			if enableResourceProxy {
				var proxyTLS *tls.Config
				if resourceProxyCertPath != "" && resourceProxyKeyPath != "" && resourceProxyCAPath != "" {
					logrus.Infof("Loading resource proxy TLS configuration from files cert=%s, key=%s and ca=%s", resourceProxyCertPath, resourceProxyKeyPath, resourceProxyCAPath)
					proxyTLS, err = getResourceProxyTLSConfigFromFiles(resourceProxyCertPath, resourceProxyKeyPath, resourceProxyCAPath)
				} else {
					logrus.Infof("Loading resource proxy TLS certificate from secrets %s/%s and %s/%s", namespace, resourceProxySecretName, namespace, resourceProxyCaSecretName)
					proxyTLS, err = getResourceProxyTLSConfigFromKube(kubeConfig, namespace, resourceProxySecretName, resourceProxyCaSecretName)
				}
				if err != nil {
					cmdutil.Fatal("Could not load resource proxy TLS configuration: %v", err)
				}
				if proxyTLS == nil {
					cmdutil.Fatal("Could not load resource proxy TLS configuration: result is nil")
				}
				if err := tlsutil.SetTLSConfigFromFlags(proxyTLS, tlsMinVersion, tlsMaxVersion, tlsCipherSuites, tlsCurvePreferences); err != nil {
					cmdutil.Fatal("Could not set TLS configuration for resource proxy: %v", err)
				}
				opts = append(opts, principal.WithResourceProxyTLS(proxyTLS))
				opts = append(opts, principal.WithResourceProxyAddress(resourceProxyAddress))
			}

			if jwtKey != "" {
				logrus.Infof("Loading JWT signing key from file %s", jwtKey)
				opts = append(opts, principal.WithTokenSigningKeyFromFile(jwtKey))
			} else if allowJwtGenerate {
				logrus.Info("Using one-time generated JWT signing key")
				opts = append(opts, principal.WithGeneratedTokenSigningKey())
			} else {
				logrus.Infof("Loading JWT signing key from secret %s/%s", namespace, jwtSecretName)
				opts = append(opts, principal.WithTokenSigningKeyFromSecret(kubeConfig.Clientset, namespace, jwtSecretName))
			}

			authMethods := auth.NewMethods()
			authMethod, authConfig, err := parseAuth(authMethod)
			if err != nil {
				cmdutil.Fatal("Could not parse auth: %v", err)
			}

			// Validate authentication method and TLS mode pairing
			if err := validateAuthTLSPairing(authMethod, insecurePlaintext); err != nil {
				cmdutil.Fatal("%v", err)
			}
			if err := validateHeaderAuthListenHost(authMethod, listenHost); err != nil {
				cmdutil.Fatal("%v", err)
			}
			if authMethod == auth.MethodHeader && !isLoopbackHost(listenHost) {
				logrus.Warnf("Header-based authentication on %q: make sure only the service mesh can reach the principal, otherwise the identity header can be forged", listenHost)
			}

			//nolint:staticcheck // SA1019 - WithRequireClientCerts is deprecated but still honored during deprecation
			opts = append(opts, principal.WithRequireClientCerts(authMethod == auth.MethodMTLS || requireClientCerts))

			switch authMethod {
			case auth.MethodMTLS:
				source, regexStr := parseMTLSConfig(authConfig)
				var regex *regexp.Regexp
				if regexStr != "" {
					regex, err = regexp.Compile(regexStr)
					if err != nil {
						cmdutil.Fatal("Error compiling mtls agent id regex: %v", err)
					}
				}
				mtlsauth := mtls.NewMTLSAuthentication(regex, source)

				blockList := blocklist.New()
				fingerprints, err := blocklist.LoadFromConfigMap(ctx, kubeConfig.Clientset, namespace)
				if err != nil {
					cmdutil.Fatal("Could not load TLS blocklist: %v", err)
				}
				blockList.Replace(fingerprints)
				logrus.Infof("Loaded TLS blocklist with %d entries", blockList.Len())
				mtlsauth.Blocklist = blockList
				opts = append(opts, principal.WithBlocklist(blockList))

				logrus.Infof("Using mTLS authentication (source: %s, pattern: %s)", source, regexStr)
				err = authMethods.RegisterMethod(auth.MethodMTLS, mtlsauth)
				if err != nil {
					cmdutil.Fatal("Could not register mtls auth method: %v", err)
				}
			case auth.MethodUserPass:
				userauth := userpass.NewUserPassAuthentication(authConfig)
				err = userauth.LoadAuthDataFromFile(authConfig)
				if err != nil {
					cmdutil.Fatal("Could not load user database: %v", err)
				}
				err = authMethods.RegisterMethod(auth.MethodUserPass, userauth)
				if err != nil {
					cmdutil.Fatal("Could not register userpass auth method: %v", err)
				}
			case auth.MethodSPIFFEJWT:
				var regex *regexp.Regexp
				if authConfig != "" {
					regex, err = regexp.Compile(authConfig)
					if err != nil {
						cmdutil.Fatal("Error compiling spiffe-jwt agent id regex: %v", err)
					}
				}
				var jwtBundleSource jwtbundle.Source
				if spireSource != nil {
					jwtBundleSource = spireSource.JWTSource()
				}
				jwtAuth := spiffejwt.NewSPIFFEJWTAuthentication(regex, config.SPIREJWTAudience, jwtBundleSource)
				logrus.Infof("Using SPIFFE JWT authentication (pattern: %s, audience: %s)", authConfig, config.SPIREJWTAudience)
				err = authMethods.RegisterMethod(auth.MethodSPIFFEJWT, jwtAuth)
				if err != nil {
					cmdutil.Fatal("Could not register spiffe-jwt auth method: %v", err)
				}
			case auth.MethodHeader:
				// Generic header-based authentication extracts agent ID from any HTTP header
				// Format: header:<header-name>:<extraction-regex>
				headerName, extractionRegex, err := parseHeaderAuth(authConfig)
				if err != nil {
					cmdutil.Fatal("Error parsing header auth config: %v", err)
				}
				headerAuth := header.NewHeaderAuthentication(headerName, extractionRegex)
				if err := headerAuth.Init(); err != nil {
					cmdutil.Fatal("Error initializing header auth: %v", err)
				}
				err = authMethods.RegisterMethod(auth.MethodHeader, headerAuth)
				if err != nil {
					cmdutil.Fatal("Could not register header auth method: %v", err)
				}
				logrus.Infof("Using header-based authentication (header: %s, pattern: %s)", headerName, extractionRegex.String())
			default:
				cmdutil.Fatal("Unknown auth method: %s", authMethod)
			}
			opts = append(opts, principal.WithAuthMethods(authMethods))

			// In debug or higher log level, we start a little observer routine
			// to get some insights.
			if logrus.GetLevel() >= logrus.DebugLevel {
				logrus.Info("Starting observer goroutine")
				observer(10 * time.Second)
			}

			opts = append(opts, principal.WithWebSocket(enableWebSocket))
			opts = append(opts, principal.WithKeepAliveMinimumInterval(keepAliveMinimumInterval))
			_, redisPassword, err := redisCreds(redisCredsDirPath, "", redisPassword)
			if err != nil {
				cmdutil.Fatal("Failed loading Redis credentials: %s", err.Error())
			}
			opts = append(opts, principal.WithRedis(redisAddress, redisPassword, redisCompressionType))
			if disableRedisProxy {
				opts = append(opts, principal.WithRedisProxyDisabled())
			}
			opts = append(opts, principal.WithHealthzPort(healthzPort))
			opts = append(opts, principal.WithDestinationBasedMapping(destinationBasedMapping))
			opts = append(opts, principal.WithLabelSelector(labelSelector))
			opts = append(opts, principal.WithMaxGRPCMessageSize(maxGRPCMessageSize))
			opts = append(opts, principal.WithEventProcessors(int64(numEventProcessors)))

			// Self agent registration validation and options
			if enableSelfClusterRegistration {
				if selfRegClientCertSecretName == "" {
					cmdutil.Fatal("Self agent registration requires --self-registration-client-cert-secret to be set")
				}
				if !enableResourceProxy {
					cmdutil.Fatal("Self agent registration requires --enable-resource-proxy to be enabled")
				}
			}
			opts = append(opts, principal.WithAgentRegistration(enableSelfClusterRegistration))
			if selfRegClientCertSecretName != "" {
				opts = append(opts, principal.WithClientCertSecretName(selfRegClientCertSecretName))
			}

			// If selfRegSecretLabels is set, add it to the options
			if len(selfRegSecretLabels) > 0 {
				opts = append(opts, principal.WithSelfRegSecretLabels(selfRegSecretLabels))
			}

			// Configure Redis TLS
			opts = append(opts, principal.WithRedisTLSEnabled(redisTLSEnabled))
			if redisTLSEnabled {
				// Redis proxy server TLS (for incoming connections from Argo CD)
				if redisProxyServerTLSCertPath != "" && redisProxyServerTLSKeyPath != "" {
					logrus.Infof("Loading Redis proxy server TLS configuration from files cert=%s and key=%s", redisProxyServerTLSCertPath, redisProxyServerTLSKeyPath)
					opts = append(opts, principal.WithRedisProxyServerTLSFromPath(redisProxyServerTLSCertPath, redisProxyServerTLSKeyPath))
				} else if (redisProxyServerTLSCertPath != "" && redisProxyServerTLSKeyPath == "") || (redisProxyServerTLSCertPath == "" && redisProxyServerTLSKeyPath != "") {
					cmdutil.Fatal("Both --redis-proxy-server-tls-cert and --redis-proxy-server-tls-key have to be given")
				} else {
					logrus.Infof("Loading Redis proxy server TLS certificate from secret %s/%s", namespace, redisProxyServerTLSSecretName)
					opts = append(opts, principal.WithRedisProxyServerTLSFromSecret(kubeConfig.Clientset, namespace, redisProxyServerTLSSecretName))
				}

				// Validate Redis TLS configuration - only one mode can be specified
				// This validation works for both CLI flags and environment variables
				modesSet := 0
				if redisTLSInsecure {
					modesSet++
				}
				if redisTLSCAPath != "" {
					modesSet++
				}
				// For secret name: count it if explicitly set (CLI) or if set to non-default value (env var)
				// This allows the default secret name to be used as a fallback when no mode is explicitly specified
				if c.Flags().Changed("redis-ca-secret-name") || (redisTLSCASecretName != "" && redisTLSCASecretName != "argocd-redis-tls") {
					modesSet++
				}
				if modesSet > 1 {
					cmdutil.Fatal("Only one Redis TLS mode can be specified: --redis-tls-insecure, --redis-ca-path, or --redis-ca-secret-name")
				}

				// Redis TLS (for connections to principal's argocd-redis)
				if redisTLSInsecure {
					logrus.Warn("INSECURE: Not verifying Redis TLS certificate")
					opts = append(opts, principal.WithRedisTLSInsecure(true))
				} else if redisTLSCAPath != "" {
					logrus.Infof("Loading Redis CA certificate from file %s", redisTLSCAPath)
					opts = append(opts, principal.WithRedisTLSCAFromFile(redisTLSCAPath))
				} else {
					logrus.Infof("Loading Redis CA certificate from secret %s/%s", namespace, redisTLSCASecretName)
					opts = append(opts, principal.WithRedisTLSCAFromSecret(kubeConfig.Clientset, namespace, redisTLSCASecretName, "ca.crt"))
				}
			}

			if haEnabled {
				haOpts := []ha.Option{ha.WithEnabled(true)}
				if haPreferredRole != "" {
					haOpts = append(haOpts, ha.WithPreferredRole(haPreferredRole))
				}
				if haPeerAddress != "" {
					haOpts = append(haOpts, ha.WithPeerAddress(haPeerAddress))
				}
				if haFailoverTimeout > 0 {
					haOpts = append(haOpts, ha.WithFailoverTimeout(haFailoverTimeout))
				}
				if haAdminPort > 0 {
					haOpts = append(haOpts, ha.WithAdminPort(haAdminPort))
				}
				if len(haAllowedReplClients) > 0 {
					haOpts = append(haOpts, ha.WithAllowedReplicationClients(haAllowedReplClients))
				}
				if haReplicationInitialAckTimeout > 0 {
					haOpts = append(haOpts, ha.WithReplicationInitialAckTimeout(haReplicationInitialAckTimeout))
				}
				if haAdminAuth != "" {
					haOpts = append(haOpts, ha.WithAdminAuth(haAdminAuth))
				}
				if haAdminTLSCert != "" || haAdminTLSKey != "" || haAdminCA != "" {
					haOpts = append(haOpts, ha.WithAdminTLS(haAdminTLSCert, haAdminTLSKey, haAdminCA))
				}
				if haPeerTLSCert != "" || haPeerTLSKey != "" {
					haOpts = append(haOpts, ha.WithPeerClientTLS(haPeerTLSCert, haPeerTLSKey))
				}
				opts = append(opts, principal.WithHA(haOpts...))
				logrus.Infof("HA enabled (preferred-role=%s, peer=%s)", haPreferredRole, haPeerAddress)
			}

			s, err := principal.NewServer(ctx, kubeConfig, namespace, opts...)
			if err != nil {
				cmdutil.Fatal("Could not create new server instance: %v", err)
			}

			// Watch the principal's settings ConfigMap for runtime overrides.
			settingsManager.StartWatcher(ctx, kubeConfig, kubeConfig.Namespace, paramsConfigMap)

			errch := make(chan error)
			err = s.Start(ctx, errch)
			if err != nil {
				cmdutil.Fatal("Could not start server: %v", err)
			}
			<-ctx.Done()
		},
	}
	command.Flags().StringVar(&listenHost, "listen-host",
		env.StringWithDefault("ARGOCD_PRINCIPAL_LISTEN_HOST", nil, ""),
		"Name of the host to listen on")
	command.Flags().IntVar(&listenPort, "listen-port",
		env.NumWithDefault("ARGOCD_PRINCIPAL_LISTEN_PORT", cmdutil.ValidPort, 8443),
		"Port the gRPC server will listen on")

	command.Flags().StringSliceVar(&logLevels, "log-level",
		env.StringSliceWithDefault("ARGOCD_PRINCIPAL_LOG_LEVEL", nil, []string{"info"}),
		"The log level to use. Comma-separated list of components in the format [<component>=]level")
	command.Flags().StringVar(&logFormat, "log-format",
		env.StringWithDefault("ARGOCD_PRINCIPAL_LOG_FORMAT", nil, "text"),
		"The log format to use (one of: text, json)")
	command.Flags().StringSliceVar(&fullDetailCategories, "full-detail",
		env.StringSliceWithDefault("ARGOCD_PRINCIPAL_FULL_DETAIL", nil, nil),
		"Enable full detail logging for specified categories. Comma-separated list of: "+cmdutil.AvailableFullDetailCategories)
	command.Flags().StringVar(&paramsConfigMap, "params-configmap",
		env.StringWithDefault("ARGOCD_PRINCIPAL_PARAMS_CONFIGMAP", nil, settings.DefaultConfigMapName),
		"Name of the ConfigMap used for principal configurations")

	command.Flags().IntVar(&metricsPort, "metrics-port",
		env.NumWithDefault("ARGOCD_PRINCIPAL_METRICS_PORT", cmdutil.ValidPort, 8000),
		"Port the metrics server will listen on")

	command.Flags().StringVarP(&namespace, "namespace", "n",
		env.StringWithDefault("ARGOCD_PRINCIPAL_NAMESPACE", nil, ""),
		"The namespace the server will use for configuration. Set only when running out of cluster.")
	command.Flags().StringSliceVar(&allowedNamespaces, "allowed-namespaces",
		env.StringSliceWithDefault("ARGOCD_PRINCIPAL_ALLOWED_NAMESPACES", nil, []string{}),
		"List of namespaces the server is allowed to operate in")
	command.Flags().BoolVar(&autoNamespaceAllow, "namespace-create-enable",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_NAMESPACE_CREATE_ENABLE", false),
		"Whether to allow automatic namespace creation for autonomous agents")
	command.Flags().StringVar(&autoNamespacePattern, "namespace-create-pattern",
		env.StringWithDefault("ARGOCD_PRINCIPAL_NAMESPACE_CREATE_PATTERN", nil, ""),
		"Only automatically create namespaces matching pattern")
	command.Flags().StringSliceVar(&autoNamespaceLabels, "namespace-create-labels",
		env.StringSliceWithDefault("ARGOCD_PRINCIPAL_NAMESPACE_CREATE_LABELS", nil, []string{}),
		"Labels to apply to auto-created namespaces")

	command.Flags().StringVar(&tlsSecretName, "tls-secret-name",
		env.StringWithDefault("ARGOCD_PRINCIPAL_TLS_SECRET_NAME", nil, config.SecretNamePrincipalTLS),
		"Secret name of TLS certificate and key")
	command.Flags().StringVar(&tlsCert, "tls-cert",
		env.StringWithDefault("ARGOCD_PRINCIPAL_TLS_SERVER_CERT_PATH", nil, ""),
		"Use TLS certificate from path")
	command.Flags().StringVar(&tlsKey, "tls-key",
		env.StringWithDefault("ARGOCD_PRINCIPAL_TLS_SERVER_KEY_PATH", nil, ""),
		"Use TLS private key from path")
	command.Flags().BoolVar(&allowTLSGenerate, "insecure-tls-generate",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_TLS_SERVER_ALLOW_GENERATE", false),
		"INSECURE: Generate and use temporary TLS cert and key")
	command.Flags().BoolVar(&insecurePlaintext, "insecure-plaintext",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_INSECURE_PLAINTEXT", false),
		"INSECURE: Run gRPC server without TLS (use with Istio or similar service mesh)")
	command.Flags().StringVar(&rootCaSecretName, "tls-ca-secret-name",
		env.StringWithDefault("ARGOCD_PRINCIPAL_TLS_SERVER_ROOT_CA_SECRET_NAME", nil, config.SecretNamePrincipalCA),
		"Secret name of TLS CA certificate")
	command.Flags().StringVar(&rootCaPath, "root-ca-path",
		env.StringWithDefault("ARGOCD_PRINCIPAL_TLS_SERVER_ROOT_CA_PATH", nil, ""),
		"Path to a file containing the root CA certificate for verifying client certs of agents")
	command.Flags().BoolVar(&requireClientCerts, "require-client-certs",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_TLS_CLIENT_CERT_REQUIRE", false),
		"Deprecated. Still honored for now; automatic with mTLS. Leave unset for SPIRE JWT; migrate other uses before removal")
	command.Flags().BoolVar(&clientCertSubjectMatch, "client-cert-subject-match",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_TLS_CLIENT_CERT_MATCH_SUBJECT", false),
		"Whether a client cert's subject must match the agent name")

	command.Flags().StringVar(&tlsMinVersion, "tls-min-version",
		env.StringWithDefault("ARGOCD_PRINCIPAL_TLS_MIN_VERSION", nil, "tls1.3"),
		"Minimum TLS version to accept (tls1.1, tls1.2, tls1.3). Default: tls1.3")
	command.Flags().StringVar(&tlsMaxVersion, "tls-max-version",
		env.StringWithDefault("ARGOCD_PRINCIPAL_TLS_MAX_VERSION", nil, ""),
		"Maximum TLS version to accept (tls1.1, tls1.2, tls1.3)")
	command.Flags().StringSliceVar(&tlsCipherSuites, "tls-ciphersuites",
		env.StringSliceWithDefault("ARGOCD_PRINCIPAL_TLS_CIPHERSUITES", nil, []string{}),
		"Comma-separated list of TLS cipher suites to use. Use 'list' to show available cipher suites and exit")
	command.Flags().StringSliceVar(&tlsCurvePreferences, "tls-curve-preferences",
		env.StringSliceWithDefault("ARGOCD_PRINCIPAL_TLS_CURVE_PREFERENCES", nil, []string{}),
		"Comma-separated list of TLS curve preferences to use. Use 'list' to show available curve preferences and exit")

	command.Flags().StringVar(&resourceProxySecretName, "resource-proxy-secret-name",
		env.StringWithDefault("ARGOCD_PRINCIPAL_RESOURCE_PROXY_SECRET_NAME", nil, config.SecretNameProxyTLS),
		"Secret name of the resource proxy")
	command.Flags().StringVar(&resourceProxyCertPath, "resource-proxy-cert-path",
		env.StringWithDefault("ARGOCD_PRINCIPAL_RESOURCE_PROXY_TLS_CERT_PATH", nil, ""),
		"Path to a file containing the resource proxy's TLS certificate")
	command.Flags().StringVar(&resourceProxyKeyPath, "resource-proxy-key-path",
		env.StringWithDefault("ARGOCD_PRINCIPAL_RESOURCE_PROXY_TLS_KEY_PATH", nil, ""),
		"Path to a file containing the resource proxy's TLS private key")
	command.Flags().StringVar(&resourceProxyCaSecretName, "resource-proxy-ca-secret-name",
		env.StringWithDefault("ARGOCD_PRINCIPAL_RESOURCE_PROXY_CA_SECRET_NAME", nil, config.SecretNamePrincipalCA),
		"Secret name of the resource proxy's CA certificate")
	command.Flags().StringVar(&resourceProxyCAPath, "resource-proxy-ca-path",
		env.StringWithDefault("ARGOCD_PRINCIPAL_RESOURCE_PROXY_TLS_CA_PATH", nil, ""),
		"Path to a file containing the resource proxy's TLS CA data")

	command.Flags().StringVar(&jwtSecretName, "jwt-secret-name",
		env.StringWithDefault("ARGOCD_PRINCIPAL_JWT_SECRET_NAME", nil, config.SecretNameJWT),
		"Secret name of the JWT signing key")
	command.Flags().StringVar(&jwtKey, "jwt-key",
		env.StringWithDefault("ARGOCD_PRINCIPAL_JWT_KEY_PATH", nil, ""),
		"Use JWT signing key from path")
	command.Flags().BoolVar(&allowJwtGenerate, "insecure-jwt-generate",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_JWT_ALLOW_GENERATE", false),
		"INSECURE: Generate and use temporary JWT signing key")

	command.Flags().StringVar(&authMethod, "auth",
		env.StringWithDefault("ARGOCD_PRINCIPAL_AUTH", nil, ""),
		"Authentication method and the corresponding configuration")

	command.Flags().BoolVar(&enableWebSocket, "enable-websocket",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_ENABLE_WEBSOCKET", false),
		"Principal will rely on gRPC over WebSocket to stream events to the Agent")

	command.Flags().BoolVar(&enableResourceProxy, "enable-resource-proxy",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_ENABLE_RESOURCE_PROXY", true),
		"Whether to enable the resource proxy")
	command.Flags().StringVar(&resourceProxyAddress, "resource-proxy-address",
		env.StringWithDefault("ARGOCD_PRINCIPAL_RESOURCE_PROXY_ADDRESS", nil, "argocd-agent-resource-proxy:9090"),
		"Resource proxy address on principal side")

	command.Flags().DurationVar(&keepAliveMinimumInterval, "keepalive-min-interval",
		env.DurationWithDefault("ARGOCD_PRINCIPAL_KEEP_ALIVE_MIN_INTERVAL", nil, 0),
		"Drop agent connections that send keepalive pings more often than the specified interval") // It should be less than "keep-alive-ping-interval" of agent

	command.Flags().StringVar(&redisAddress, "redis-server-address",
		env.StringWithDefault("ARGOCD_PRINCIPAL_REDIS_SERVER_ADDRESS", nil, "argocd-redis:6379"),
		"Redis server hostname and port (e.g. argocd-redis:6379).")
	command.Flags().StringVar(&redisPassword, "redis-password",
		env.StringWithDefault("REDIS_PASSWORD", nil, ""),
		"The password to connect to redis with")
	command.Flags().StringVar(&redisCredsDirPath, "redis-creds-dir-path",
		env.StringWithDefault("REDIS_CREDS_DIR_PATH", nil, ""),
		"The redis directory with 'auth' file for Redis password")

	command.Flags().BoolVar(&disableRedisProxy, "disable-redis-proxy",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_DISABLE_REDIS_PROXY", false),
		"Disable the local Redis proxy")

	command.Flags().StringVar(&redisCompressionType, "redis-compression-type",
		env.StringWithDefault("ARGOCD_PRINCIPAL_REDIS_COMPRESSION_TYPE", nil, string(cacheutil.RedisCompressionGZip)),
		"Compression algorithm required by Redis. (possible values: gzip, none. Default value: gzip)")
	command.Flags().IntVar(&pprofPort, "pprof-port",
		env.NumWithDefault("ARGOCD_PRINCIPAL_PPROF_PORT", cmdutil.ValidPort, 6060),
		"Port the pprof server will listen on, bound to localhost. Set to 0 to not listen at all.")
	command.Flags().BoolVar(&pprofEnabled, "pprof-enabled",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_PPROF_ENABLED", false),
		"Enable or disable profiling for the principal")
	command.Flags().IntVar(&healthzPort, "healthz-port",
		env.NumWithDefault("ARGOCD_PRINCIPAL_HEALTH_CHECK_PORT", cmdutil.ValidPort, 8003),
		"Port the health check server will listen on")

	command.Flags().IntVar(&maxGRPCMessageSize, "grpc-max-message-size",
		env.NumWithDefault("ARGOCD_PRINCIPAL_GRPC_MAX_MESSAGE_SIZE", nil, grpcutil.DefaultGRPCMaxMessageSize),
		"Maximum gRPC message size in bytes for send and receive (default: 200MB)")
	command.Flags().IntVar(&numEventProcessors, "event-processors",
		env.NumWithDefault("ARGOCD_PRINCIPAL_EVENT_PROCESSORS", nil, 10),
		"Number of concurrent event processors")

	command.Flags().StringVar(&otlpAddress, "otlp-address",
		env.StringWithDefault("ARGOCD_PRINCIPAL_OTLP_ADDRESS", nil, ""),
		"Experimental: OpenTelemetry collector address for sending traces (e.g., localhost:4317)")
	command.Flags().BoolVar(&otlpInsecure, "otlp-insecure",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_OTLP_INSECURE", false),
		"Experimental: Use insecure connection to OpenTelemetry collector endpoint")
	// Redis TLS flags
	command.Flags().BoolVar(&redisTLSEnabled, "redis-tls-enabled",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_REDIS_TLS_ENABLED", false),
		"Enable TLS for Redis connections")
	command.Flags().StringVar(&redisProxyServerTLSCertPath, "redis-proxy-server-tls-cert",
		env.StringWithDefault("ARGOCD_PRINCIPAL_REDIS_PROXY_SERVER_TLS_CERT_PATH", nil, ""),
		"Path to TLS certificate for Redis proxy server")
	command.Flags().StringVar(&redisProxyServerTLSKeyPath, "redis-proxy-server-tls-key",
		env.StringWithDefault("ARGOCD_PRINCIPAL_REDIS_PROXY_SERVER_TLS_KEY_PATH", nil, ""),
		"Path to TLS private key for Redis proxy server")
	command.Flags().StringVar(&redisProxyServerTLSSecretName, "redis-proxy-server-tls-secret-name",
		env.StringWithDefault("ARGOCD_PRINCIPAL_REDIS_PROXY_SERVER_TLS_SECRET_NAME", nil, "argocd-redis-proxy-tls"),
		"Secret name containing TLS certificate and key for Redis proxy server")
	command.Flags().StringVar(&redisTLSCAPath, "redis-ca-path",
		env.StringWithDefault("ARGOCD_PRINCIPAL_REDIS_CA_PATH", nil, ""),
		"Path to CA certificate for verifying Redis TLS certificate")
	command.Flags().StringVar(&redisTLSCASecretName, "redis-ca-secret-name",
		env.StringWithDefault("ARGOCD_PRINCIPAL_REDIS_CA_SECRET_NAME", nil, "argocd-redis-tls"),
		"Secret name containing CA certificate for verifying Redis TLS certificate")
	command.Flags().BoolVar(&redisTLSInsecure, "redis-tls-insecure",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_REDIS_TLS_INSECURE", false),
		"INSECURE: Do not verify Redis TLS certificate")

	command.Flags().BoolVar(&destinationBasedMapping, "destination-based-mapping",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_DESTINATION_BASED_MAPPING", false),
		"Map applications to agents based on spec.destination.name instead of namespace")

	command.Flags().StringVar(&labelSelector, "label-selector",
		env.StringWithDefault("ARGOCD_PRINCIPAL_LABEL_SELECTOR", nil, ""),
		"Kubernetes label selector to restrict which resources the principal watches")

	command.Flags().StringVar(&spireAgentSocket, "spire-agent-socket",
		env.StringWithDefault("ARGOCD_PRINCIPAL_SPIRE_AGENT_SOCKET", nil, ""),
		"SPIRE Agent socket URI (e.g., unix:///run/spire/sockets/agent.sock). When set, TLS credentials are obtained from SPIRE instead of static certs")

	command.Flags().StringVar(&spireAuthMethod, "spire-auth-method",
		env.StringWithDefault("ARGOCD_PRINCIPAL_SPIRE_AUTH_METHOD", nil, ""),
		"SPIFFE authentication method (required when --spire-agent-socket is set): 'jwt' uses JWT-SVIDs (for federated SPIRE), 'mtls' uses X.509-SVIDs (for centralized SPIRE)")

	command.Flags().StringVar(&kubeConfig, "kubeconfig", "", "Path to a kubeconfig file to use")
	command.Flags().StringVar(&kubeContext, "kubecontext", "", "Override the default kube context")

	command.Flags().BoolVar(&enableSelfClusterRegistration, "enable-self-cluster-registration",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_ENABLE_SELF_CLUSTER_REGISTRATION", false),
		"Allow agents with valid credentials to self-register on connection (requires --self-registration-client-cert-secret)")
	command.Flags().StringVar(&selfRegClientCertSecretName, "self-registration-client-cert-secret",
		env.StringWithDefault("ARGOCD_PRINCIPAL_SELF_REGISTRATION_CLIENT_CERT_SECRET", nil, ""),
		"TLS secret containing shared client cert for self-registered cluster secrets (must have tls.crt, tls.key, ca.crt)")
	command.Flags().StringToStringVar(&selfRegSecretLabels, "self-registration-secret-labels",
		env.StringToMapWithDefault("ARGOCD_PRINCIPAL_SELF_REGISTRATION_SECRET_LABELS", nil, map[string]string{}),
		"Comma-separated list of key=value labels to apply to self-registered cluster secrets")

	command.Flags().BoolVar(&haEnabled, "ha-enabled",
		env.BoolWithDefault("ARGOCD_PRINCIPAL_HA_ENABLED", false),
		"Enable High Availability mode")
	command.Flags().StringVar(&haPreferredRole, "ha-preferred-role",
		env.StringWithDefault("ARGOCD_PRINCIPAL_HA_PREFERRED_ROLE", nil, "primary"),
		"Preferred HA role: 'primary' or 'replica'")
	command.Flags().StringVar(&haPeerAddress, "ha-peer-address",
		env.StringWithDefault("ARGOCD_PRINCIPAL_HA_PEER_ADDRESS", nil, ""),
		"Address of the HA peer principal (required for replicas, optional for primary)")
	command.Flags().DurationVar(&haFailoverTimeout, "ha-failover-timeout",
		env.DurationWithDefault("ARGOCD_PRINCIPAL_HA_FAILOVER_TIMEOUT", nil, 30*time.Second),
		"Time to wait before promoting to primary after peer is unreachable")
	command.Flags().IntVar(&haAdminPort, "ha-admin-port",
		env.NumWithDefault("ARGOCD_PRINCIPAL_HA_ADMIN_PORT", cmdutil.ValidPort, 0),
		"Port for the localhost-only HAAdmin gRPC server (0 uses ha.Options default 8405)")
	command.Flags().StringSliceVar(&haAllowedReplClients, "ha-allowed-replication-clients",
		env.StringSliceWithDefault("ARGOCD_PRINCIPAL_HA_ALLOWED_REPLICATION_CLIENTS", nil, []string{}),
		"Comma-separated list of peer identities allowed to connect for replication")
	command.Flags().DurationVar(&haReplicationInitialAckTimeout, "ha-replication-initial-ack-timeout",
		env.DurationWithDefault("ARGOCD_PRINCIPAL_HA_REPLICATION_INITIAL_ACK_TIMEOUT", nil, 0),
		"How long the primary waits for the replica's initial ACK after snapshot fetch (default: 5m)")
	command.Flags().StringVar(&haAdminAuth, "ha-admin-auth",
		env.StringWithDefault("ARGOCD_PRINCIPAL_HA_ADMIN_AUTH", nil, ""),
		"Authorization for HA admin endpoint, format: mtls:subject:<regex> or mtls:uri:<regex>")
	command.Flags().StringVar(&haAdminTLSCert, "ha-admin-tls-cert",
		env.StringWithDefault("ARGOCD_PRINCIPAL_HA_ADMIN_TLS_CERT", nil, ""),
		"Path to TLS certificate for the HA admin endpoint (enables independent TLS, separate from main gRPC)")
	command.Flags().StringVar(&haAdminTLSKey, "ha-admin-tls-key",
		env.StringWithDefault("ARGOCD_PRINCIPAL_HA_ADMIN_TLS_KEY", nil, ""),
		"Path to TLS private key for the HA admin endpoint")
	command.Flags().StringVar(&haAdminCA, "ha-admin-ca",
		env.StringWithDefault("ARGOCD_PRINCIPAL_HA_ADMIN_CA", nil, ""),
		"Path to CA certificate for verifying HA admin client certs")
	command.Flags().StringVar(&haPeerTLSCert, "ha-peer-tls-cert",
		env.StringWithDefault("ARGOCD_PRINCIPAL_HA_PEER_TLS_CERT", nil, ""),
		"Path to the dedicated client certificate a replica presents to its peer principal for replication")
	command.Flags().StringVar(&haPeerTLSKey, "ha-peer-tls-key",
		env.StringWithDefault("ARGOCD_PRINCIPAL_HA_PEER_TLS_KEY", nil, ""),
		"Path to the private key for the HA peer replication client certificate")

	return command
}

// observer puts some valuable debug information in the logs every interval.
// It will launch a its own go routine and run in it indefinitely.
func observer(interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		for {
			select {
			case <-ticker.C:
				logrus.Debugf("Number of go routines running: %d", runtime.NumGoroutine())
			default:
				time.Sleep(10 * time.Millisecond)
			}
		}
	}()
}

// getResourceProxyTLSConfigFromKube reads the kubeproxy TLS configuration from the
// cluster and returns it.
//
// The secret names where the certificates are stored in are hard-coded at the
// moment.
func getResourceProxyTLSConfigFromKube(kubeClient *kube.KubernetesClient, namespace, certName, caName string) (*tls.Config, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	proxyCert, err := tlsutil.TLSCertFromSecret(ctx, kubeClient.Clientset, namespace, certName)
	if err != nil {
		return nil, fmt.Errorf("error getting proxy certificate: %w", err)
	}

	clientCA, err := tlsutil.X509CertPoolFromSecret(ctx, kubeClient.Clientset, namespace, caName, "tls.crt", "ca.crt")
	if err != nil {
		return nil, fmt.Errorf("error getting client CA certificate: %w", err)
	}

	proxyTLS := &tls.Config{
		Certificates: []tls.Certificate{
			proxyCert,
		},
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  clientCA,
	}

	return proxyTLS, nil
}

// getResourceProxyTLSConfigFromFiles reads the kubeproxy TLS configuration from
// given files and returns it.
func getResourceProxyTLSConfigFromFiles(certPath, keyPath, caPath string) (*tls.Config, error) {
	proxyCert, err := tlsutil.TLSCertFromFile(certPath, keyPath, false)
	if err != nil {
		return nil, err
	}

	clientCA, err := tlsutil.X509CertPoolFromFile(caPath)
	if err != nil {
		return nil, err
	}

	proxyTLS := &tls.Config{
		Certificates: []tls.Certificate{
			proxyCert,
		},
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  clientCA,
	}

	return proxyTLS, nil
}

// parseAuth parses an authentication string and extracts the authentication method
// and its associated configuration.
func parseAuth(authStr string) (string, string, error) {
	p := strings.SplitN(authStr, ":", 2)
	if len(p) < 2 {
		return "", "", fmt.Errorf("invalid auth string")
	}
	switch p[0] {
	case auth.MethodUserPass:
		return auth.MethodUserPass, p[1], nil
	case auth.MethodMTLS:
		return auth.MethodMTLS, p[1], nil
	case auth.MethodHeader:
		return auth.MethodHeader, p[1], nil
	case auth.MethodSPIFFEJWT:
		return auth.MethodSPIFFEJWT, p[1], nil
	default:
		return "", "", fmt.Errorf("unknown auth method: %s", p[0])
	}
}

// parseHeaderAuth parses header authentication config in the format:
// <header-name>:<extraction-regex>
//
// Example: "x-forwarded-client-cert:^.*URI=spiffe://[^/]+/ns/[^/]+/sa/([^,;]+)"
func parseHeaderAuth(config string) (string, *regexp.Regexp, error) {
	parts := strings.SplitN(config, ":", 2)
	if len(parts) != 2 {
		return "", nil, fmt.Errorf("header auth config must be in format <header-name>:<extraction-regex>, got: %s", config)
	}

	headerName := strings.TrimSpace(parts[0])
	if headerName == "" {
		return "", nil, fmt.Errorf("header name cannot be empty")
	}

	regexPattern := strings.TrimSpace(parts[1])
	if regexPattern == "" {
		return "", nil, fmt.Errorf("extraction regex cannot be empty")
	}

	extractionRegex, err := regexp.Compile(regexPattern)
	if err != nil {
		return "", nil, fmt.Errorf("invalid extraction regex: %w", err)
	}

	return headerName, extractionRegex, nil
}

// parseMTLSConfig parses mTLS configuration in the format:
//
//	<regex>              -> source=subject (deprecated, logs warning)
//	subject:<regex>      -> source=subject
//	uri:<regex>          -> source=uri
//
// Example: "uri:spiffe://ea1t\\.us\\.a/ns/argocd-agent/sa/(.+)"
func parseMTLSConfig(config string) (mtls.IdentitySource, string) {
	if after, ok := strings.CutPrefix(config, "subject:"); ok {
		return mtls.IdentitySourceSubject, after
	}
	if after, ok := strings.CutPrefix(config, "uri:"); ok {
		return mtls.IdentitySourceURI, after
	}
	logrus.Warn("DEPRECATED: mTLS auth config without explicit source (subject: or uri:). Please update to use 'mtls:subject:<regex>' or 'mtls:uri:<regex>'")
	return mtls.IdentitySourceSubject, config
}

// validateAuthTLSPairing validates that the authentication method is compatible
// with the TLS configuration. Certain combinations are invalid:
//   - header auth requires insecure-plaintext mode (service mesh handles mTLS)
//   - mtls auth requires TLS mode (needs client certificates)
func validateAuthTLSPairing(authMethod string, insecurePlaintext bool) error {
	switch authMethod {
	case auth.MethodHeader:
		if !insecurePlaintext {
			return fmt.Errorf("invalid configuration: header-based authentication requires --insecure-plaintext=true\n" +
				"  Header authentication is designed for service mesh environments (e.g., Istio) where\n" +
				"  the sidecar terminates mTLS and injects identity headers.\n" +
				"  Either:\n" +
				"  - Add --insecure-plaintext flag when using header auth behind a service mesh\n" +
				"  - Use --auth=mtls:<regex> for direct TLS connections without a service mesh")
		}
	case auth.MethodMTLS:
		if insecurePlaintext {
			return fmt.Errorf("invalid configuration: mtls authentication cannot be used with --insecure-plaintext\n" +
				"  mTLS authentication requires TLS to be enabled to receive client certificates.\n" +
				"  Either:\n" +
				"  - Remove --insecure-plaintext flag to enable TLS for mTLS authentication\n" +
				"  - Use --auth=header:<header>:<regex> for service mesh environments with plaintext mode")
		}
	case auth.MethodSPIFFEJWT:
		if insecurePlaintext {
			return fmt.Errorf("invalid configuration: spiffe-jwt authentication cannot be used with --insecure-plaintext\n" +
				"  JWT-SVIDs sent over an unencrypted channel can be intercepted and replayed.\n" +
				"  Remove --insecure-plaintext flag to enable TLS for SPIFFE JWT authentication")
		}
	}
	return nil
}

// validateHeaderAuthListenHost requires an explicit listen address for
// header-based authentication, so the principal is not exposed on all
// interfaces by default.
func validateHeaderAuthListenHost(authMethod, listenHost string) error {
	if authMethod != auth.MethodHeader || listenHost != "" {
		return nil
	}
	return fmt.Errorf("invalid configuration: header-based authentication requires an explicit --listen-host\n" +
		"  (or principal.listen.host / ARGOCD_PRINCIPAL_LISTEN_HOST).\n" +
		"  Anyone who can reach the principal can set the identity header.\n" +
		"  Either:\n" +
		"  - Set --listen-host=0.0.0.0 when a mesh sidecar (e.g., Istio, Linkerd) forwards traffic to the pod IP\n" +
		"  - Set --listen-host=127.0.0.1 when the proxy that sets the header connects over localhost")
}

// isLoopbackHost reports whether a listen host only accepts local connections.
// IPv6 hosts come bracketed, since the listen address is built as host:port.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
