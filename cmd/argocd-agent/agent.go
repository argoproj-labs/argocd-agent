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
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/argoproj-labs/argocd-agent/agent"
	"github.com/argoproj-labs/argocd-agent/cmd/cmdutil"
	"github.com/argoproj-labs/argocd-agent/internal/auth"
	"github.com/argoproj-labs/argocd-agent/internal/auth/userpass"
	"github.com/argoproj-labs/argocd-agent/internal/config"
	"github.com/argoproj-labs/argocd-agent/internal/env"
	"github.com/argoproj-labs/argocd-agent/internal/grpcutil"
	"github.com/argoproj-labs/argocd-agent/internal/metrics"
	"github.com/argoproj-labs/argocd-agent/internal/profile"
	"github.com/argoproj-labs/argocd-agent/internal/settings"
	"github.com/argoproj-labs/argocd-agent/internal/spire"
	"github.com/argoproj-labs/argocd-agent/internal/tracing"
	"github.com/argoproj-labs/argocd-agent/pkg/client"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
)

// NewAgentRunCommand returns a new agent run command.
func NewAgentRunCommand() *cobra.Command {
	var (
		serverAddress        string
		serverPort           int
		logLevels            []string
		logFormat            string
		fullDetailCategories []string
		insecure             bool
		insecurePlaintext    bool
		rootCASecretName     string
		rootCAPath           string
		kubeConfig           string
		kubeContext          string
		namespace            string
		agentMode            string
		creds                string
		tlsSecretName        string
		tlsClientCrt         string
		tlsClientKey         string
		tlsMinVersion        string
		tlsMaxVersion        string
		tlsCipherSuites      []string
		enableWebSocket      bool
		metricsPort          int
		healthzPort          int
		enableCompression    bool
		pprofPort            int
		pprofEnabled         bool
		paramsConfigMap      string
		redisAddr            string
		redisUsername        string
		redisPassword        string
		redisCredsDirPath    string
		enableResourceProxy  bool

		// Time interval for agent to principal ping
		// Ex: "30m", "1h" or "1h20m10s". Valid time units are "s", "m", "h".
		keepAlivePingInterval time.Duration

		// Time interval for agent to refresh cluster cache info in principal
		cacheRefreshInterval time.Duration

		// Timeout for the initial informer sync at startup
		informerSyncTimeout time.Duration

		// Minimum time between Application informer update callbacks for the same Application (debouncing).
		bufferK8sInformerEvents time.Duration

		// Time interval for application-level heartbeats over the Subscribe stream.
		// This is used to keep the connection alive through service meshes like Istio.
		heartbeatInterval time.Duration

		maxGRPCMessageSize int

		// OpenTelemetry configuration
		otlpAddress  string
		otlpInsecure bool

		// Destination-based mapping options
		createNamespace         bool
		destinationBasedMapping bool
		ignoreUnmanagedApps     bool
		sourceMismatchPolicy    string
		onApplicationRecreate   string

		// Allowed namespaces for filtering applications
		allowedNamespaces []string

		labelSelector string

		// Redis TLS configuration
		redisTLSEnabled      bool
		redisTLSCAPath       string
		redisTLSCASecretName string
		redisTLSInsecure     bool

		// Adoption options
		adoptionPolicy string

		// SPIRE integration
		spireAgentSocket  string
		spireAuthMethod   string
		spirePrincipalIDs []string
	)
	command := &cobra.Command{
		Use:   "agent",
		Short: "Run the argocd-agent agent component",
		Run: func(c *cobra.Command, args []string) {
			ctx, cancelFn := context.WithCancel(context.Background())
			defer cancelFn()

			// Initialize OpenTelemetry tracing if enabled
			if otlpAddress != "" {
				shutdownTracer, err := tracing.InitTracer(ctx, "agent-"+agentMode, otlpAddress, otlpInsecure)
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

			agentOpts := []agent.AgentOption{}
			remoteOpts := []client.RemoteOption{}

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

			agentOpts = append(agentOpts, agent.WithSubsystemLoggers(subLoggers.ResourceProxyLogger, subLoggers.RedisProxyLogger, subLoggers.GrpcEventLogger, subLoggers.InformerEventBufferLogger))

			cmdutil.ParseFullDetail(fullDetailCategories)

			settingsManager := settings.NewManager(settings.AgentKeyPrefix, settings.DefaultConfig{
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

			if namespace == "" {
				cmdutil.Fatal("namespace value is empty and must be specified")
			}

			kubeConfig, err := cmdutil.GetKubeConfig(ctx, namespace, kubeConfig, kubeContext)
			if err != nil {
				cmdutil.Fatal("Could not load Kubernetes config: %v", err)
			}

			if creds != "" {
				authMethod, authCreds, err := parseCreds(creds)
				if err != nil {
					cmdutil.Fatal("Error setting up creds: %v", err)
				}
				remoteOpts = append(remoteOpts, client.WithAuth(authMethod, authCreds))
			}
			var remote *client.Remote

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
			if spireAgentSocket != "" && insecure {
				cmdutil.Fatal("--spire-agent-socket cannot be used with --insecure-tls; SPIRE handles certificate verification")
			}

			// Configure TLS: SPIRE, plaintext, or static certs
			if spireAgentSocket != "" {
				if len(spirePrincipalIDs) == 0 {
					cmdutil.Fatal("--spire-principal-id is required when --spire-agent-socket is set")
				}
				principalIDs := make([]spiffeid.ID, 0, len(spirePrincipalIDs))
				for _, value := range spirePrincipalIDs {
					id, err := spiffeid.FromString(strings.TrimSpace(value))
					if err != nil {
						cmdutil.Fatal("Invalid --spire-principal-id entry %q: %v", value, err)
					}
					if id.Path() == "" {
						cmdutil.Fatal("--spire-principal-id entry %q must include the principal workload path", value)
					}
					principalIDs = append(principalIDs, id)
				}
				logrus.Infof("Using SPIRE for TLS credentials (socket: %s)", spireAgentSocket)
				spireSource, err := spire.New(ctx, spireAgentSocket)
				if err != nil {
					cmdutil.Fatal("Failed to connect to SPIRE Agent: %v", err)
				}
				defer spireSource.Close()
				remoteOpts = append(remoteOpts, client.WithSPIRE(spireSource, spireAuthMethod == "mtls", principalIDs...))
				if creds == "" {
					switch spireAuthMethod {
					case "mtls":
						creds = "mtls:"
					case "jwt":
						creds = "spiffe-jwt:"
					}
					authMethod, authCreds, err := parseCreds(creds)
					if err != nil {
						cmdutil.Fatal("Error setting up creds: %v", err)
					}
					remoteOpts = append(remoteOpts, client.WithAuth(authMethod, authCreds))
				}
			} else if insecurePlaintext {
				// Plaintext mode - skip all TLS configuration (e.g., when behind Istio)
				logrus.Warn("INSECURE: Connecting without TLS - ensure Istio or similar service mesh provides mTLS")
				remoteOpts = append(remoteOpts, client.WithInsecurePlaintext())
			} else {
				// The certificate pool for verifying TLS certificates can be
				// loaded from a file if requested on the command line.
				// Otherwise the pool will be loaded from a secret, unless the
				// insecure option was given - in which case, certificates will
				// not be verified.
				if insecure {
					logrus.Warn("INSECURE: Not verifying remote TLS certificate")
					remoteOpts = append(remoteOpts, client.WithInsecureSkipTLSVerify())
				} else if rootCAPath != "" {
					logrus.Infof("Loading root CA certificate from file %s", rootCAPath)
					remoteOpts = append(remoteOpts, client.WithRootCAReloadFromFile(rootCAPath))
				} else {
					logrus.Infof("Loading root CA certificate from secret %s/%s", namespace, rootCASecretName)
					remoteOpts = append(remoteOpts, client.WithRootCAReloadFromSecret(kubeConfig.Clientset, namespace, rootCASecretName))
				}

				// If both a certificate and a key are specified on the command
				// line, the agent will load the client cert from these files.
				// Otherwise, it will try and load the TLS keypair from a secret.
				if tlsClientCrt != "" && tlsClientKey != "" {
					logrus.Infof("Loading client TLS configuration from files cert=%s and key=%s", tlsClientCrt, tlsClientKey)
					remoteOpts = append(remoteOpts, client.WithTLSReloadFromFile(tlsClientCrt, tlsClientKey))
				} else if (tlsClientCrt != "" && tlsClientKey == "") || (tlsClientCrt == "" && tlsClientKey != "") {
					cmdutil.Fatal("Both --tls-client-cert and --tls-client-key have to be given")
				} else {
					logrus.Infof("Loading client TLS certificate from secret %s/%s", namespace, tlsSecretName)
					remoteOpts = append(remoteOpts, client.WithTLSReloadFromSecret(kubeConfig.Clientset, namespace, tlsSecretName))
				}
			}

			if tlsMinVersion != "" {
				remoteOpts = append(remoteOpts, client.WithMinimumTLSVersion(tlsMinVersion))
			}
			if tlsMaxVersion != "" {
				remoteOpts = append(remoteOpts, client.WithMaximumTLSVersion(tlsMaxVersion))
			}
			if len(tlsCipherSuites) == 1 && tlsCipherSuites[0] == "list" {
				cmdutil.PrintAvailableCipherSuites()
				return
			}
			if len(tlsCipherSuites) > 0 && (len(tlsCipherSuites) != 1 || tlsCipherSuites[0] != "") {
				remoteOpts = append(remoteOpts, client.WithTLSCipherSuites(tlsCipherSuites))
			}

			remoteOpts = append(remoteOpts, client.WithWebSocket(enableWebSocket))
			remoteOpts = append(remoteOpts, client.WithClientMode(types.AgentModeFromString(agentMode)))
			remoteOpts = append(remoteOpts, client.WithKeepAlivePingInterval(keepAlivePingInterval))
			remoteOpts = append(remoteOpts, client.WithCompression(enableCompression))
			remoteOpts = append(remoteOpts, client.WithMaxGRPCMessageSize(maxGRPCMessageSize))
			remoteOpts = append(remoteOpts, client.WithAgentNamespace(namespace))

			if metricsPort > 0 {
				remoteOpts = append(remoteOpts, client.WithGRPCClientMetrics(metrics.NewClientGRPCMetrics()))
			}

			if serverAddress != "" && serverPort > 0 && serverPort < 65536 {
				remote, err = client.NewRemote(serverAddress, serverPort, remoteOpts...)
				if err != nil {
					cmdutil.Fatal("Error creating remote: %v", err)
				}
			}
			if remote == nil {
				cmdutil.Fatal("No remote specified")
			}

			agentOpts = append(agentOpts, agent.WithRemote(remote))
			agentOpts = append(agentOpts, agent.WithMode(agentMode))
			agentOpts = append(agentOpts, agent.WithHealthzPort(healthzPort))

			agentOpts = append(agentOpts, agent.WithRedisHost(redisAddr))

			redisUsername, redisPassword, err = redisCreds(redisCredsDirPath, redisUsername, redisPassword)
			if err != nil {
				cmdutil.Fatal("Failed loading Redis credentials: %s", err.Error())
			}
			agentOpts = append(agentOpts, agent.WithRedisUsername(redisUsername))
			agentOpts = append(agentOpts, agent.WithRedisPassword(redisPassword))

			// Configure Redis TLS
			agentOpts = append(agentOpts, agent.WithRedisTLSEnabled(redisTLSEnabled))
			if redisTLSEnabled {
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
				if c.Flags().Changed("redis-tls-ca-secret-name") || (redisTLSCASecretName != "" && redisTLSCASecretName != "argocd-redis-tls") {
					modesSet++
				}
				if modesSet > 1 {
					cmdutil.Fatal("Only one Redis TLS mode can be specified: --redis-tls-insecure, --redis-tls-ca-path, or --redis-tls-ca-secret-name")
				}

				// Redis TLS (for connections to agent's argocd-redis)
				if redisTLSInsecure {
					logrus.Warn("INSECURE: Not verifying Redis TLS certificate")
					agentOpts = append(agentOpts, agent.WithRedisTLSInsecure(true))
				} else if redisTLSCAPath != "" {
					logrus.Infof("Loading Redis CA certificate from file %s", redisTLSCAPath)
					agentOpts = append(agentOpts, agent.WithRedisTLSCAPath(redisTLSCAPath))
				} else {
					logrus.Infof("Loading Redis CA certificate from secret %s/%s", namespace, redisTLSCASecretName)
					agentOpts = append(agentOpts, agent.WithRedisTLSCAFromSecret(kubeConfig.Clientset, namespace, redisTLSCASecretName, "ca.crt"))
				}
			}

			agentOpts = append(agentOpts, agent.WithEnableResourceProxy(enableResourceProxy))
			agentOpts = append(agentOpts, agent.WithCacheRefreshInterval(cacheRefreshInterval))
			agentOpts = append(agentOpts, agent.WithInformerSyncTimeout(informerSyncTimeout))
			agentOpts = append(agentOpts, agent.WithApplicationInformerEventBufferInterval(bufferK8sInformerEvents))
			agentOpts = append(agentOpts, agent.WithHeartbeatInterval(heartbeatInterval))
			agentOpts = append(agentOpts, agent.WithCreateNamespace(createNamespace))
			destinationBasedMapping = resolveDestinationBasedMapping(c.Flags().Changed("destination-based-mapping"), agentMode, destinationBasedMapping)
			agentOpts = append(agentOpts, agent.WithDestinationBasedMapping(destinationBasedMapping))
			agentOpts = append(agentOpts, agent.WithIgnoreUnmanagedApps(ignoreUnmanagedApps))
			agentOpts = append(agentOpts, agent.WithSourceUIDMismatchPolicy(sourceMismatchPolicy))
			agentOpts = append(agentOpts, agent.WithRecreateAction(onApplicationRecreate))
			agentOpts = append(agentOpts, agent.WithAllowedNamespaces(allowedNamespaces...))
			agentOpts = append(agentOpts, agent.WithLabelSelector(labelSelector))
			agentOpts = append(agentOpts, agent.WithAdoptionPolicy(adoptionPolicy))

			if metricsPort > 0 {
				agentOpts = append(agentOpts, agent.WithMetricsPort(metricsPort))
			}

			ag, err := agent.NewAgent(ctx, kubeConfig, namespace, agentOpts...)
			if err != nil {
				cmdutil.Fatal("Could not create a new agent instance: %v", err)
			}

			// Watch the client certificate and root CA so the next handshake
			// can use renewed material. This must start after NewAgent: it
			// registers the client-go metrics globals that the watchers'
			// Kubernetes API requests read.
			remote.StartTLSReload(ctx)

			// Watch the agent's settings ConfigMap for runtime overrides.
			settingsManager.StartWatcher(ctx, kubeConfig, kubeConfig.Namespace, paramsConfigMap)

			if err := ag.Start(ctx); err != nil {
				cmdutil.Fatal("Could not start agent: %v", err)
			}
			<-ctx.Done()
		},
	}

	command.Flags().StringVar(&serverAddress, "server-address",
		env.StringWithDefault("ARGOCD_AGENT_REMOTE_SERVER", nil, ""),
		"Address of the server to connect to")
	command.Flags().IntVar(&serverPort, "server-port",
		env.NumWithDefault("ARGOCD_AGENT_REMOTE_PORT", nil, 443),
		"Port on the server to connect to")
	command.Flags().StringSliceVar(&logLevels, "log-level",
		env.StringSliceWithDefault("ARGOCD_AGENT_LOG_LEVEL", nil, []string{"info"}),
		"The log level to use. Comma-separated list of components in the format [<component>=]level")
	command.Flags().StringSliceVar(&fullDetailCategories, "full-detail",
		env.StringSliceWithDefault("ARGOCD_AGENT_FULL_DETAIL", nil, nil),
		"Enable full detail logging for specified categories. Comma-separated list of: "+cmdutil.AvailableFullDetailCategories)
	command.Flags().StringVar(&paramsConfigMap, "params-configmap",
		env.StringWithDefault("ARGOCD_AGENT_PARAMS_CONFIGMAP", nil, settings.DefaultConfigMapName),
		"Name of the ConfigMap used for agent configurations")

	command.Flags().StringVar(&redisAddr, "redis-addr",
		env.StringWithDefault("REDIS_ADDR", nil, "argocd-redis:6379"),
		"The redis host to connect to")

	command.Flags().StringVar(&redisCredsDirPath, "redis-creds-dir-path",
		env.StringWithDefault("REDIS_CREDS_DIR_PATH", nil, ""),
		"The redis directory with 'auth_username' file for Redis username (optional) and 'auth' for Redis password")
	command.Flags().StringVar(&redisUsername, "redis-username",
		env.StringWithDefault("REDIS_USERNAME", nil, ""),
		"The username to connect to redis with")
	command.Flags().StringVar(&redisPassword, "redis-password",
		env.StringWithDefault("REDIS_PASSWORD", nil, ""),
		"The password to connect to redis with")

	// Redis TLS flags
	command.Flags().BoolVar(&redisTLSEnabled, "redis-tls-enabled",
		env.BoolWithDefault("ARGOCD_AGENT_REDIS_TLS_ENABLED", false),
		"Enable TLS for Redis connections")
	command.Flags().StringVar(&redisTLSCAPath, "redis-tls-ca-path",
		env.StringWithDefault("ARGOCD_AGENT_REDIS_TLS_CA_PATH", nil, ""),
		"Path to CA certificate for Redis TLS (for local development)")
	command.Flags().StringVar(&redisTLSCASecretName, "redis-tls-ca-secret-name",
		env.StringWithDefault("ARGOCD_AGENT_REDIS_TLS_CA_SECRET_NAME", nil, "argocd-redis-tls"),
		"Secret name containing CA certificate for Redis TLS (for production deployment)")
	command.Flags().BoolVar(&redisTLSInsecure, "redis-tls-insecure",
		env.BoolWithDefault("ARGOCD_AGENT_REDIS_TLS_INSECURE", false),
		"INSECURE: Do not verify Redis TLS certificate")

	command.Flags().StringVar(&logFormat, "log-format",
		env.StringWithDefault("ARGOCD_AGENT_LOG_FORMAT", nil, "text"),
		"The log format to use (one of: text, json)")
	command.Flags().BoolVar(&insecure, "insecure-tls",
		env.BoolWithDefault("ARGOCD_AGENT_TLS_INSECURE", false),
		"INSECURE: Do not verify remote TLS certificate")
	command.Flags().BoolVar(&insecurePlaintext, "insecure-plaintext",
		env.BoolWithDefault("ARGOCD_AGENT_INSECURE_PLAINTEXT", false),
		"INSECURE: Connect without TLS (use with Istio or similar service mesh)")
	command.Flags().StringVarP(&namespace, "namespace", "n",
		env.StringWithDefault("ARGOCD_AGENT_NAMESPACE", nil, "argocd"),
		"Namespace to manage applications in")
	command.Flags().StringVar(&agentMode, "agent-mode",
		env.StringWithDefault("ARGOCD_AGENT_MODE", nil, "autonomous"),
		"Mode of operation")
	command.Flags().StringVar(&creds, "creds",
		env.StringWithDefault("ARGOCD_AGENT_CREDS", nil, ""),
		"Credentials to use when connecting to server")
	command.Flags().StringVar(&rootCASecretName, "root-ca-secret-name",
		env.StringWithDefault("ARGOCD_AGENT_TLS_ROOT_CA_SECRET_NAME", nil, config.SecretNamePrincipalCA),
		"Name of the Secret containing only public CA certificates for verifying the principal")
	command.Flags().StringVar(&rootCAPath, "root-ca-path",
		env.StringWithDefault("ARGOCD_AGENT_TLS_ROOT_CA_PATH", nil, ""),
		"Path to a PEM file containing only public CA certificates for verifying the principal")
	command.Flags().StringVar(&tlsSecretName, "tls-secret-name",
		env.StringWithDefault("ARGOCD_AGENT_TLS_SECRET_NAME", nil, config.SecretNameAgentClientCert),
		"Name of the secret containing the TLS certificate")
	command.Flags().StringVar(&tlsClientCrt, "tls-client-cert",
		env.StringWithDefault("ARGOCD_AGENT_TLS_CLIENT_CERT_PATH", nil, ""),
		"Path to TLS client certificate")
	command.Flags().StringVar(&tlsClientKey, "tls-client-key",
		env.StringWithDefault("ARGOCD_AGENT_TLS_CLIENT_KEY_PATH", nil, ""),
		"Path to TLS client key")

	command.Flags().StringVar(&tlsMinVersion, "tls-min-version",
		env.StringWithDefault("ARGOCD_AGENT_TLS_MIN_VERSION", nil, ""),
		"Minimum TLS version to use (tls1.1, tls1.2, tls1.3)")
	command.Flags().StringVar(&tlsMaxVersion, "tls-max-version",
		env.StringWithDefault("ARGOCD_AGENT_TLS_MAX_VERSION", nil, ""),
		"Maximum TLS version to use (tls1.1, tls1.2, tls1.3)")
	command.Flags().StringSliceVar(&tlsCipherSuites, "tls-ciphersuites",
		env.StringSliceWithDefault("ARGOCD_AGENT_TLS_CIPHERSUITES", nil, []string{}),
		"Comma-separated list of TLS cipher suites to use. Use 'list' to show available cipher suites and exit")

	command.Flags().BoolVar(&enableWebSocket, "enable-websocket",
		env.BoolWithDefault("ARGOCD_AGENT_ENABLE_WEBSOCKET", false),
		"Agent will rely on gRPC over WebSocket to stream events to the Principal")
	command.Flags().IntVar(&metricsPort, "metrics-port",
		env.NumWithDefault("ARGOCD_AGENT_METRICS_PORT", cmdutil.ValidPort, 8181),
		"Port the metrics server will listen on")
	command.Flags().IntVar(&healthzPort, "healthz-port",
		env.NumWithDefault("ARGOCD_AGENT_HEALTH_CHECK_PORT", cmdutil.ValidPort, 8001),
		"Port the health check server will listen on")
	command.Flags().DurationVar(&keepAlivePingInterval, "keep-alive-ping-interval",
		env.DurationWithDefault("ARGOCD_AGENT_KEEP_ALIVE_PING_INTERVAL", nil, 0),
		"Ping interval to keep connection alive with Principal")
	command.Flags().BoolVar(&enableCompression, "enable-compression",
		env.BoolWithDefault("ARGOCD_AGENT_ENABLE_COMPRESSION", false),
		"Use compression while sending data between Principal and Agent using gRPC")
	command.Flags().IntVar(&pprofPort, "pprof-port",
		env.NumWithDefault("ARGOCD_AGENT_PPROF_PORT", cmdutil.ValidPort, 6161),
		"Port the pprof server will listen on, bound to localhost. Set to 0 to not listen at all.")
	command.Flags().BoolVar(&pprofEnabled, "pprof-enabled",
		env.BoolWithDefault("ARGOCD_AGENT_PPROF_ENABLED", false),
		"Enable or disable profiling for the agent")
	command.Flags().BoolVar(&enableResourceProxy, "enable-resource-proxy",
		env.BoolWithDefault("ARGOCD_AGENT_ENABLE_RESOURCE_PROXY", true),
		"Enable resource proxy")
	command.Flags().DurationVar(&cacheRefreshInterval, "cache-refresh-interval",
		env.DurationWithDefault("ARGOCD_AGENT_CACHE_REFRESH_INTERVAL", nil, 10*time.Second),
		"Interval to refresh cluster cache info in principal")
	command.Flags().DurationVar(&informerSyncTimeout, "informer-sync-timeout",
		env.DurationWithDefault("ARGOCD_AGENT_INFORMER_SYNC_TIMEOUT", nil, 10*time.Second),
		"Timeout to wait for Application/AppProject/Repository/GPG/Namespace informers to sync at startup")

	// The advantage to this parameter is that buffering allows redundant events that occur closely together to be removed, thus reducing the cpu/bandwidth cost of processing 'update' events. The disadvantage is that it introduces a latency of up to X seconds for 'update' events, where X is the interval specified in the parameter. For example, with buffer-informer-event-interval=10s, an update event may be communicated from agent -> principal up to 10 seconds after it was first detected on workload cluster. (However, for infrequent events [those that occur >10s apart], there will be no delay.)
	command.Flags().DurationVar(&bufferK8sInformerEvents, "buffer-informer-event-interval",
		env.DurationWithDefault("ARGOCD_AGENT_BUFFER_INFORMER_EVENT_INTERVAL", nil, 0),
		"Minimum interval in seconds that detected workload cluster Application resource 'update' events will wait in a buffer before being communicated by agent back to principal.")

	command.Flags().DurationVar(&heartbeatInterval, "heartbeat-interval",
		env.DurationWithDefault("ARGOCD_AGENT_HEARTBEAT_INTERVAL", nil, 0),
		"Interval for application-level heartbeats over the Subscribe stream (e.g., 30s). "+
			"Set to 0 to disable. Useful to keep connections alive through service meshes like Istio.")

	command.Flags().IntVar(&maxGRPCMessageSize, "grpc-max-message-size",
		env.NumWithDefault("ARGOCD_AGENT_GRPC_MAX_MESSAGE_SIZE", nil, grpcutil.DefaultGRPCMaxMessageSize),
		"Maximum gRPC message size in bytes for send and receive (default: 200MB)")

	command.Flags().StringVar(&otlpAddress, "otlp-address",
		env.StringWithDefault("ARGOCD_AGENT_OTLP_ADDRESS", nil, ""),
		"Experimental: OpenTelemetry collector address for sending traces (e.g., localhost:4317)")
	command.Flags().BoolVar(&otlpInsecure, "otlp-insecure",
		env.BoolWithDefault("ARGOCD_AGENT_OTLP_INSECURE", false),
		"Experimental: Use insecure connection to OpenTelemetry collector endpoint")

	command.Flags().BoolVar(&destinationBasedMapping, "destination-based-mapping",
		env.BoolWithDefault("ARGOCD_AGENT_DESTINATION_BASED_MAPPING", false),
		"Enable destination-based mapping. When enabled, applications are synced to their original namespace and the agent watches all namespaces. Defaults to true for managed agents and false for autonomous agents")
	command.Flags().BoolVar(&createNamespace, "create-namespace",
		env.BoolWithDefault("ARGOCD_AGENT_CREATE_NAMESPACE", false),
		"Create target namespace if it doesn't exist when syncing applications (used with destination-based-mapping)")
	command.Flags().BoolVar(&ignoreUnmanagedApps, "ignore-unmanaged-apps",
		env.BoolWithDefault("ARGOCD_AGENT_IGNORE_UNMANAGED_APPS", false),
		"Ignore applications without the source UID annotation during resync instead of logging errors")
	command.Flags().StringVar(&sourceMismatchPolicy, "source-uid-mismatch-policy",
		env.StringWithDefault("ARGOCD_AGENT_SOURCE_UID_MISMATCH_POLICY", nil, "recreate"),
		"Policy for source-UID mismatches: recreate (delete and recreate, default) or upsert (update in-place)")
	command.Flags().StringVar(&onApplicationRecreate, "on-application-recreate",
		env.StringWithDefault("ARGOCD_AGENT_ON_APPLICATION_RECREATE", nil, "ignore"),
		"Action after recreating an app from unauthorized deletion (managed mode only): ignore (default), clear-status, or resync")
	command.Flags().StringSliceVar(&allowedNamespaces, "allowed-namespaces",
		env.StringSliceWithDefault("ARGOCD_AGENT_ALLOWED_NAMESPACES", nil, []string{}),
		"List of additional namespaces the agent is allowed to manage applications in (used with applications in any namespace feature)")

	command.Flags().StringVar(&labelSelector, "label-selector",
		env.StringWithDefault("ARGOCD_AGENT_LABEL_SELECTOR", nil, ""),
		"Kubernetes label selector to restrict which resources the agent watches")

	command.Flags().StringVar(&adoptionPolicy, "adoption-policy",
		env.StringWithDefault("ARGOCD_AGENT_ADOPTION_POLICY", nil, "always"),
		"Set the adoption policy for applications that already exist on a managed agent (always or never)")

	command.Flags().StringVar(&spireAgentSocket, "spire-agent-socket",
		env.StringWithDefault("ARGOCD_AGENT_SPIRE_AGENT_SOCKET", nil, ""),
		"SPIRE Agent socket URI (e.g., unix:///run/spire/sockets/agent.sock). When set, TLS credentials are obtained from SPIRE instead of static certs")

	command.Flags().StringVar(&spireAuthMethod, "spire-auth-method",
		env.StringWithDefault("ARGOCD_AGENT_SPIRE_AUTH_METHOD", nil, ""),
		"SPIFFE authentication method (required when --spire-agent-socket is set): 'jwt' uses JWT-SVIDs (for federated SPIRE), 'mtls' uses X.509-SVIDs (for centralized SPIRE)")

	command.Flags().StringSliceVar(&spirePrincipalIDs, "spire-principal-id",
		env.StringSliceWithDefault("ARGOCD_AGENT_SPIRE_PRINCIPAL_ID", nil, nil),
		"Comma-separated SPIFFE IDs allowed for the principal (required when --spire-agent-socket is set)")

	command.Flags().StringVar(&kubeConfig, "kubeconfig", "", "Path to a kubeconfig file to use")
	command.Flags().StringVar(&kubeContext, "kubecontext", "", "Override the default kube context")
	return command
}

func parseCreds(credStr string) (string, auth.Credentials, error) {
	p := strings.SplitN(credStr, ":", 2)
	if len(p) != 2 {
		return "", nil, fmt.Errorf("invalid cred string")
	}
	var creds auth.Credentials
	var err error
	switch p[0] {
	case auth.MethodUserPass:
		creds, err = loadCreds(p[1])
		if err != nil {
			return "", nil, err
		}
		return auth.MethodUserPass, creds, nil
	case auth.MethodMTLS:
		return auth.MethodMTLS, auth.Credentials{}, nil
	case auth.MethodSPIFFEJWT:
		return auth.MethodSPIFFEJWT, auth.Credentials{}, nil
	case auth.MethodHeader:
		// Header-based auth doesn't require credentials - the sidecar/proxy injects the header
		return auth.MethodHeader, auth.Credentials{}, nil
	default:
		return "", nil, fmt.Errorf("unknown auth method: %s", p[0])
	}
}

func loadCreds(path string) (auth.Credentials, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("could not load creds: %w", err)
	}
	s := bufio.NewScanner(f)
	if !s.Scan() {
		return nil, fmt.Errorf("could not load file: %s: empty file", path)
	}
	credsln := s.Text()
	c := strings.SplitN(credsln, ":", 2)
	if len(c) != 2 {
		return nil, fmt.Errorf("invalid credentials in %s", path)
	}
	creds := auth.Credentials{
		userpass.ClientIDField:     c[0],
		userpass.ClientSecretField: c[1],
	}
	return creds, nil
}

// redisCreds read the credentials from a REDIS_CREDS_DIR_PATH https://argo-cd.readthedocs.io/en/stable/faq/#using-file-based-redis-credentials-via-redis_creds_dir_path.
// This does not read the sentinel auth.
func redisCreds(credsDirPath string, username string, password string) (outUsername string, outPassword string, err error) {
	if credsDirPath != "" {
		if username != "" || password != "" {
			return "", "", errors.New("dir path cannot be combined with username / password")
		}

		usernameFile := filepath.Join(credsDirPath, "auth_username")
		usernameData, err := os.ReadFile(usernameFile)
		if err != nil {
			// The file is optional, use an empty username if missing
			if !os.IsNotExist(err) {
				return "", "", fmt.Errorf("failed reading username from '%s': %w", usernameFile, err)
			}
			usernameData = []byte{}
		}
		username = strings.TrimSpace(string(usernameData))

		passwordFile := filepath.Join(credsDirPath, "auth")
		passwordData, err := os.ReadFile(passwordFile)
		if err != nil {
			return "", "", fmt.Errorf("failed reading password from '%s': %w", passwordFile, err)
		}
		password = strings.TrimSpace(string(passwordData))
	}

	return username, password, nil
}

// resolveDestinationBasedMapping returns the effective value of
// --destination-based-mapping. The flag and its environment variable win when
// set. Otherwise, including when the variable cannot be parsed, the default
// follows the agent mode: enabled for managed agents, disabled for autonomous
// agents, which do not support it.
func resolveDestinationBasedMapping(flagChanged bool, agentMode string, value bool) bool {
	if flagChanged {
		return value
	}
	if _, err := env.Bool("ARGOCD_AGENT_DESTINATION_BASED_MAPPING"); err == nil {
		return value
	}
	return types.AgentModeFromString(agentMode).IsManaged()
}
