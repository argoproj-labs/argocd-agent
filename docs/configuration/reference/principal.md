# Principal Configuration Reference

Complete reference for all principal component configuration parameters.

## Server Configuration

### Listen Host

| | |
|---|---|
| **CLI Flag** | `--listen-host` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_LISTEN_HOST` |
| **ConfigMap Entry** | `principal.listen.host` |
| **Type** | String |
| **Default** | `""` (all interfaces) |

Name of the host to listen on. Empty string means all interfaces.

### Listen Port

| | |
|---|---|
| **CLI Flag** | `--listen-port` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_LISTEN_PORT` |
| **ConfigMap Entry** | `principal.listen.port` |
| **Type** | Integer |
| **Default** | `8443` |
| **Range** | 1-65535 |

Port the gRPC server will listen on.

## Namespace Management

### Namespace

| | |
|---|---|
| **CLI Flag** | `--namespace`, `-n` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_NAMESPACE` |
| **ConfigMap Entry** | `principal.namespace` |
| **Type** | String |
| **Default** | `""` (uses pod namespace) |

The namespace the server will use for configuration.

### Allowed Namespaces

| | |
|---|---|
| **CLI Flag** | `--allowed-namespaces` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_ALLOWED_NAMESPACES` |
| **ConfigMap Entry** | `principal.allowed-namespaces` |
| **Type** | String slice (comma-separated) |
| **Default** | `[]` (empty list) |

List of namespaces the server is allowed to operate in. Supports shell-style wildcards.

**Example:** `argocd,argocd-*,production`

### Namespace Create Enable

| | |
|---|---|
| **CLI Flag** | `--namespace-create-enable` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_NAMESPACE_CREATE_ENABLE` |
| **ConfigMap Entry** | `principal.namespace-create.enable` |
| **Type** | Boolean |
| **Default** | `false` |

Whether to allow automatic namespace creation for autonomous agents.

### Namespace Create Pattern

| | |
|---|---|
| **CLI Flag** | `--namespace-create-pattern` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_NAMESPACE_CREATE_PATTERN` |
| **ConfigMap Entry** | `principal.namespace-create.pattern` |
| **Type** | String (regex pattern) |
| **Default** | `""` (no restriction) |

Only automatically create namespaces matching this regex pattern.

**Example:** `^agent-.*$`

### Namespace Create Labels

| | |
|---|---|
| **CLI Flag** | `--namespace-create-labels` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_NAMESPACE_CREATE_LABELS` |
| **ConfigMap Entry** | `principal.namespace-create.labels` |
| **Type** | String slice (comma-separated key=value) |
| **Default** | `[]` |

Labels to apply to auto-created namespaces.

**Example:** `managed-by=argocd-agent,environment=production`

## Agent Mapping

### Destination-Based Mapping

| | |
|---|---|
| **CLI Flag** | `--destination-based-mapping` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_DESTINATION_BASED_MAPPING` |
| **ConfigMap Entry** | `principal.destination-based-mapping` |
| **Type** | Boolean |
| **Default** | `false` |

Enable destination-based mapping mode. When enabled, the principal routes Applications to agents based on `spec.destination.name` instead of the Application's namespace. This allows applications from multiple namespaces to be synced to the same agent.

Both the principal and agent must have this flag enabled for destination-based mapping to work correctly.

See [Agent Mapping Modes](../../user-guide/managed-agent/agent-mapping.md) for a detailed comparison of namespace-based and destination-based mapping.

**Example:**

```bash
argocd-agent principal --destination-based-mapping
```

## Resource Filtering

### Label Selector

| | |
|---|---|
| **CLI Flag** | `--label-selector` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_LABEL_SELECTOR` |
| **ConfigMap Entry** | `principal.label-selector` |
| **Type** | String |
| **Default** | `""` (no additional filtering) |

Kubernetes label selector that restricts which resources the principal
watches. Only resources matching this selector will be listed, watched, and
processed by the principal. This is combined with the default selector that
already excludes resources with the ignore sync label.

## TLS Configuration

### TLS Secret Name

| | |
|---|---|
| **CLI Flag** | `--tls-secret-name` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_SECRET_NAME` |
| **ConfigMap Entry** | `principal.tls.secret-name` |
| **Type** | String |
| **Default** | `argocd-agent-principal-tls` |

Secret name of TLS certificate and key.

### TLS Certificate Path

| | |
|---|---|
| **CLI Flag** | `--tls-cert` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_SERVER_CERT_PATH` |
| **ConfigMap Entry** | `principal.tls.server.cert-path` |
| **Type** | String |
| **Default** | `""` |

Path to TLS certificate file. Overrides secret when set.

### TLS Key Path

| | |
|---|---|
| **CLI Flag** | `--tls-key` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_SERVER_KEY_PATH` |
| **ConfigMap Entry** | `principal.tls.server.key-path` |
| **Type** | String |
| **Default** | `""` |

Path to TLS private key file. Overrides secret when set.

### Insecure TLS Generate

| | |
|---|---|
| **CLI Flag** | `--insecure-tls-generate` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_SERVER_ALLOW_GENERATE` |
| **ConfigMap Entry** | `principal.tls.server.allow-generate` |
| **Type** | Boolean |
| **Default** | `false` |

Generate and use temporary TLS cert and key. **Development only.**

### Insecure Plaintext Mode

| | |
|---|---|
| **CLI Flag** | `--insecure-plaintext` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_INSECURE_PLAINTEXT` |
| **ConfigMap Entry** | `principal.tls.insecure-plaintext` |
| **Type** | Boolean |
| **Default** | `false` |

Run gRPC server without TLS. **Required for service mesh deployments with header authentication.**

### TLS CA Secret Name

| | |
|---|---|
| **CLI Flag** | `--tls-ca-secret-name` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_SERVER_ROOT_CA_SECRET_NAME` |
| **ConfigMap Entry** | `principal.tls.server.root-ca-secret-name` |
| **Type** | String |
| **Default** | `argocd-agent-ca` |

Secret name of TLS CA certificate.

### Root CA Path

| | |
|---|---|
| **CLI Flag** | `--root-ca-path` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_SERVER_ROOT_CA_PATH` |
| **ConfigMap Entry** | `principal.tls.server.root-ca-path` |
| **Type** | String |
| **Default** | `""` |

Path to file containing root CA certificate for verifying client certs.

### Require Client Certificates

| | |
|---|---|
| **CLI Flag** | `--require-client-certs` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_CLIENT_CERT_REQUIRE` |
| **ConfigMap Entry** | `principal.tls.client-cert.require` |
| **Type** | Boolean |
| **Default** | `false` |

Whether to require agents to present a client certificate.

### Client Certificate Subject Match

| | |
|---|---|
| **CLI Flag** | `--client-cert-subject-match` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_CLIENT_CERT_MATCH_SUBJECT` |
| **ConfigMap Entry** | `principal.tls.client-cert.match-subject` |
| **Type** | Boolean |
| **Default** | `false` |

Whether a client cert's subject must match the agent name.

### TLS Minimum Version

| | |
|---|---|
| **CLI Flag** | `--tls-min-version` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_MIN_VERSION` |
| **ConfigMap Entry** | `principal.tls.min-version` |
| **Type** | String |
| **Default** | `tls1.3` |
| **Valid Values** | `tls1.1`, `tls1.2`, `tls1.3` |

Minimum TLS version to accept from connecting agents.

### TLS Maximum Version

| | |
|---|---|
| **CLI Flag** | `--tls-max-version` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_MAX_VERSION` |
| **ConfigMap Entry** | `principal.tls.max-version` |
| **Type** | String |
| **Default** | `""` (highest available) |
| **Valid Values** | `tls1.1`, `tls1.2`, `tls1.3` |

Maximum TLS version to accept from connecting agents.

### TLS Cipher Suites

| | |
|---|---|
| **CLI Flag** | `--tls-ciphersuites` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_CIPHERSUITES` |
| **ConfigMap Entry** | `principal.tls.ciphersuites` |
| **Type** | String (comma-separated) |
| **Default** | `""` (Go defaults) |

Comma-separated list of TLS cipher suites to use. Use `--tls-ciphersuites=list` to display available options.

### TLS Curve Preferences

| | |
|---|---|
| **CLI Flag** | `--tls-curve-preferences` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_TLS_CURVE_PREFERENCES` |
| **ConfigMap Entry** | `principal.tls.curve-preferences` |
| **Type** | String (comma-separated) |
| **Default** | `""` (Go defaults) |

Comma-separated list of TLS curve / key-exchange preferences to use. Use `--tls-curve-preferences=list` to display available options.

## Resource Proxy Configuration

### Enable Resource Proxy

| | |
|---|---|
| **CLI Flag** | `--enable-resource-proxy` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_ENABLE_RESOURCE_PROXY` |
| **ConfigMap Entry** | N/A |
| **Type** | Boolean |
| **Default** | `true` |

Whether to enable the resource proxy.

### Resource Proxy Secret Name

| | |
|---|---|
| **CLI Flag** | `--resource-proxy-secret-name` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_RESOURCE_PROXY_SECRET_NAME` |
| **ConfigMap Entry** | `principal.resource-proxy.secret-name` |
| **Type** | String |
| **Default** | `argocd-agent-resource-proxy-tls` |

Secret name of the resource proxy TLS certificate.

### Resource Proxy Certificate Path

| | |
|---|---|
| **CLI Flag** | `--resource-proxy-cert-path` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_RESOURCE_PROXY_TLS_CERT_PATH` |
| **ConfigMap Entry** | `principal.resource-proxy.tls.cert-path` |
| **Type** | String |
| **Default** | `""` |

Path to file containing the resource proxy's TLS certificate.

### Resource Proxy Key Path

| | |
|---|---|
| **CLI Flag** | `--resource-proxy-key-path` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_RESOURCE_PROXY_TLS_KEY_PATH` |
| **ConfigMap Entry** | `principal.resource-proxy.tls.key-path` |
| **Type** | String |
| **Default** | `""` |

Path to file containing the resource proxy's TLS private key.

### Resource Proxy CA Secret Name

| | |
|---|---|
| **CLI Flag** | `--resource-proxy-ca-secret-name` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_RESOURCE_PROXY_CA_SECRET_NAME` |
| **ConfigMap Entry** | `principal.resource-proxy.ca.secret-name` |
| **Type** | String |
| **Default** | `argocd-agent-ca` |

Secret name of the resource proxy's CA certificate.

### Resource Proxy CA Path

| | |
|---|---|
| **CLI Flag** | `--resource-proxy-ca-path` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_RESOURCE_PROXY_TLS_CA_PATH` |
| **ConfigMap Entry** | `principal.resource-proxy.ca.path` |
| **Type** | String |
| **Default** | `""` |

Path to file containing the resource proxy's TLS CA data.

## Self-Registration Configuration (Beta)

!!! note "Beta feature"
    Agent self-registration is currently in beta state and may have rough edges.

### Enable Self Cluster Registration

| | |
|---|---|
| **CLI Flag** | `--enable-self-cluster-registration` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_ENABLE_SELF_CLUSTER_REGISTRATION` |
| **ConfigMap Entry** | N/A |
| **Type** | Boolean |
| **Default** | `false` |

Beta: Whether to allow agents with valid credentials to automatically create their own cluster secrets on first connection. Requires `--enable-resource-proxy` and `--self-registration-client-cert-secret` to be set. See the [self-registration user guide](../../user-guide/self-registration.md) for details.

### Self-Registration Client Cert Secret

| | |
|---|---|
| **CLI Flag** | `--self-registration-client-cert-secret` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_SELF_REGISTRATION_CLIENT_CERT_SECRET` |
| **ConfigMap Entry** | N/A |
| **Type** | String |
| **Default** | `""` |

Beta: Name of a Kubernetes secret containing the shared TLS client certificate used in self-registered cluster secrets. The secret must contain `tls.crt`, `tls.key`, and `ca.crt` keys. Required when `--enable-self-cluster-registration` is `true`.

## JWT Configuration

### JWT Secret Name

| | |
|---|---|
| **CLI Flag** | `--jwt-secret-name` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_JWT_SECRET_NAME` |
| **ConfigMap Entry** | `principal.jwt.secret-name` |
| **Type** | String |
| **Default** | `argocd-agent-jwt` |

Secret name of the JWT signing key.

### JWT Key Path

| | |
|---|---|
| **CLI Flag** | `--jwt-key` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_JWT_KEY_PATH` |
| **ConfigMap Entry** | `principal.jwt.key-path` |
| **Type** | String |
| **Default** | `""` |

Path to JWT signing key file. Overrides secret when set.

### Insecure JWT Generate

| | |
|---|---|
| **CLI Flag** | `--insecure-jwt-generate` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_JWT_ALLOW_GENERATE` |
| **ConfigMap Entry** | `principal.jwt.allow-generate` |
| **Type** | Boolean |
| **Default** | `false` |

Generate and use temporary JWT signing key. **Development only.**

## Authentication Configuration

### Authentication Method

| | |
|---|---|
| **CLI Flag** | `--auth` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_AUTH` |
| **ConfigMap Entry** | `principal.auth` |
| **Type** | String |
| **Default** | `""` |
| **Format** | `<method>:<configuration>` |

Authentication method and corresponding configuration.

**Valid Methods:**

| Method | Format | Description |
|--------|--------|-------------|
| `mtls` | `mtls:[source:]<regex>` | Mutual TLS authentication. Regex extracts agent ID from certificate. |
| `header` | `header:<header-name>:<regex>` | Header-based authentication. First capture group becomes agent ID. |
| `userpass` | `userpass:<path>` | **[DEPRECATED]** Username/password authentication. |

**mTLS Identity Sources:**

| Format | Source | Use Case |
|--------|--------|----------|
| `mtls:<regex>` | Subject DN | **(deprecated)** Use explicit source |
| `mtls:subject:<regex>` | Subject DN | Explicit subject extraction |
| `mtls:uri:<regex>` | URI SANs (first match) | Extract identity from URI SANs |

**Examples:**

- mTLS (subject): `mtls:subject:CN=([^,]+)`
- mTLS (URI): `mtls:uri:spiffe://[^/]+/ns/[^/]+/sa/(.+)`
- Istio header: `header:x-forwarded-client-cert:^.*URI=spiffe://[^/]+/ns/[^/]+/sa/([^,;]+)`
- Custom header: `header:x-client-id:^(.+)$`

!!! warning "Header Authentication Security"

    Header-based authentication must only be used with a service mesh (Istio, Linkerd) that handles mTLS at the sidecar level. Without proper network isolation, attackers could inject arbitrary identity headers and impersonate any agent. See [Service mesh: security considerations](../service-mesh.md#security-considerations) for required security measures.

## Logging and Debugging

### Log Level

| | |
|---|---|
| **CLI Flag** | `--log-level` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_LOG_LEVEL` |
| **ConfigMap Entry** | `principal.log.level` |
| **Type** | String (comma-separated list) |
| **Default** | `info` |
| **Format** | `[<component>=]<level>` |
| **Valid Values (component)** | `resource-proxy`, `redis-proxy`, `grpc-event` |
| **Valid Values (level)** | `trace`, `debug`, `info`, `warning`, `error` |
| **Applied at runtime** | Yes |

The log level for the general logger and subsystem loggers for the principal. Changing the ConfigMap entry takes effect without a restart.

### Full Detail

| | |
|---|---|
| **CLI Flag** | `--full-detail` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_FULL_DETAIL` |
| **ConfigMap Entry** | `principal.log.full-detail` |
| **Type** | String (comma-separated list) |
| **Default** | empty (disabled) |
| **Valid Values** | `all`, `actions`, `events`, `informers` |
| **Applied at runtime** | Yes |

Categories for which logs carry full resource payloads and diffs. See [Observability: Full-Detail Logging](../observability.md#full-detail-logging).

### Log Format

| | |
|---|---|
| **CLI Flag** | `--log-format` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_LOG_FORMAT` |
| **ConfigMap Entry** | N/A |
| **Type** | String |
| **Default** | `text` |
| **Valid Values** | `text`, `json` |

The log format to use.

### Profiling Port

| | |
|---|---|
| **CLI Flag** | `--pprof-port` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_PPROF_PORT` |
| **ConfigMap Entry** | `principal.pprof.port` |
| **Type** | Integer |
| **Default** | `6060` |
| **Range** | 0, 1024-65535 |

Port the pprof server will listen on, bound to localhost. The listener always starts, but its endpoints stay behind `--pprof-enabled`. Set to 0 to not listen at all.

### Profiling Enabled

| | |
|---|---|
| **CLI Flag** | `--pprof-enabled` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_PPROF_ENABLED` |
| **ConfigMap Entry** | `principal.pprof.enabled` |
| **Type** | Boolean |
| **Default** | `false` |
| **Applied at runtime** | Yes |

Whether the pprof endpoints answer requests; they return `403` while disabled. See [Operations: Profiling](../../operations/profiling.md).

### Application Annotations Allow List

| | |
|---|---|
| **CLI Flag** | `--application-annotations-allow-list` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_APPLICATION_ANNOTATIONS_ALLOW_LIST` |
| **ConfigMap Entry** | `principal.application.annotations.allow-list` |
| **Type** | Comma-separated list of glob patterns |
| **Default** | `""` |
| **Applied at runtime** | Yes |

Application annotations to transfer between the principal and its agents, in addition to the ones argocd-agent handles itself. Annotations that are not matched are left untouched on both sides and are not sent in events. Patterns that would capture an annotation argocd-agent depends on are rejected and logged. The agents must be configured with the same list. See [Application annotation syncing](../../user-guide/annotation-syncing.md).

The ConfigMap entry overrides the flag whenever it is present, empty value included, and the shipped manifests define it as empty. Delete the entry if the flag or environment variable is meant to decide.

### Params ConfigMap

| | |
|---|---|
| **CLI Flag** | `--params-configmap` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_PARAMS_CONFIGMAP` |
| **ConfigMap Entry** | N/A |
| **Type** | String |
| **Default** | `argocd-agent-params` |

Name of the ConfigMap the principal reads its parameters from, and watches for the settings marked *Applied at runtime* above. The Helm chart names it `<release>-params` and sets this accordingly.

## Monitoring and Health

### Metrics Port

| | |
|---|---|
| **CLI Flag** | `--metrics-port` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_METRICS_PORT` |
| **ConfigMap Entry** | `principal.metrics.port` |
| **Type** | Integer |
| **Default** | `8000` |
| **Range** | 1024-65535 |

Port the metrics server will listen on.

### Health Check Port

| | |
|---|---|
| **CLI Flag** | `--healthz-port` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_HEALTH_CHECK_PORT` |
| **ConfigMap Entry** | `principal.healthz.port` |
| **Type** | Integer |
| **Default** | `8003` |
| **Range** | 1024-65535 |

Port the health check server will listen on.

## Network and Performance

### Enable WebSocket

| | |
|---|---|
| **CLI Flag** | `--enable-websocket` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_ENABLE_WEBSOCKET` |
| **ConfigMap Entry** | N/A |
| **Type** | Boolean |
| **Default** | `false` |

Use gRPC over WebSocket to stream events to agents.

### Keep Alive Minimum Interval

| | |
|---|---|
| **CLI Flag** | `--keepalive-min-interval` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_KEEP_ALIVE_MIN_INTERVAL` |
| **ConfigMap Entry** | N/A |
| **Type** | Duration |
| **Default** | `0` (disabled) |

Drop agent connections that send keepalive pings more often than specified interval.

**Example:** `30s`

### Event Processors

| | |
|---|---|
| **CLI Flag** | `--event-processors` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_EVENT_PROCESSORS` |
| **ConfigMap Entry** | `principal.event-processors` |
| **Type** | Integer |
| **Default** | `10` |
| **Range** | > 0 |

Number of concurrent event processors. Increasing this value allows the principal to handle more agent events in parallel at the cost of higher resource usage.

## Redis Configuration

### Redis Server Address

| | |
|---|---|
| **CLI Flag** | `--redis-server-address` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_REDIS_SERVER_ADDRESS` |
| **ConfigMap Entry** | `principal.redis.server.address` |
| **Type** | String |
| **Default** | `argocd-redis:6379` |

Redis server hostname and port.

### Redis Compression Type

| | |
|---|---|
| **CLI Flag** | `--redis-compression-type` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_REDIS_COMPRESSION_TYPE` |
| **ConfigMap Entry** | N/A |
| **Type** | String |
| **Default** | `gzip` |
| **Valid Values** | `gzip`, `none` |

Compression algorithm required by Redis.

### Redis Credentials directory path

| | |
|---|---|
| **CLI Flag** | `--redis-creds-dir-path` |
| **Environment Variable** | `REDIS_CREDS_DIR_PATH` |
| **ConfigMap Entry** | N/A |
| **Type** | String |
| **Default** | `""` |

The directory with `auth` file for Redis password.
In kubernetes, this is intended to read a Secret mounted as a directory.

Cannot be used together with `--redis-password`, or its respective environment variables.

### Redis Password

| | |
|---|---|
| **CLI Flag** | `--redis-password` |
| **Environment Variable** | `REDIS_PASSWORD` |
| **ConfigMap Entry** | N/A |
| **Type** | String |
| **Default** | `""` |

The password to connect to redis with. Prefer `--redis-creds-dir-path` for added security benefits.

## High Availability Configuration

### HA Enabled

| | |
|---|---|
| **CLI Flag** | `--ha-enabled` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_HA_ENABLED` |
| **ConfigMap Entry** | N/A |
| **Type** | Boolean |
| **Default** | `false` |

Enable HA mode.

### HA Preferred Role

| | |
|---|---|
| **CLI Flag** | `--ha-preferred-role` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_HA_PREFERRED_ROLE` |
| **ConfigMap Entry** | N/A |
| **Type** | String |
| **Default** | `primary` |
| **Valid Values** | `primary`, `replica` |

Role this principal prefers on startup.

### HA Peer Address

| | |
|---|---|
| **CLI Flag** | `--ha-peer-address` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_HA_PEER_ADDRESS` |
| **ConfigMap Entry** | N/A |
| **Type** | String |
| **Default** | `""` |

Address of the peer principal's gRPC server (`host:port`). Required on the replica.

### HA Allowed Replication Clients

| | |
|---|---|
| **CLI Flag** | `--ha-allowed-replication-clients` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_HA_ALLOWED_REPLICATION_CLIENTS` |
| **ConfigMap Entry** | N/A |
| **Type** | String slice (comma-separated) |
| **Default** | `[]` |

Explicit allowlist of peer identities permitted for replication.

### HA Admin Port

| | |
|---|---|
| **CLI Flag** | `--ha-admin-port` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_HA_ADMIN_PORT` |
| **ConfigMap Entry** | N/A |
| **Type** | Integer |
| **Default** | `8405` |

Port for the HAAdmin gRPC server.

### HA Admin Auth

| | |
|---|---|
| **CLI Flag** | `--ha-admin-auth` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_HA_ADMIN_AUTH` |
| **ConfigMap Entry** | N/A |
| **Type** | String |
| **Default** | `""` |
| **Format** | `mtls:subject:<regex>` or `mtls:uri:<regex>` |

Authorization policy for the HA admin endpoint. The regex is matched against the client certificate's subject DN or URI SANs. When TLS is active and this flag is not set, all admin calls are denied (secure by default).

**Examples:**

- `mtls:subject:CN=ha-admin`
- `mtls:uri:spiffe://cluster\.local/ns/argocd/sa/ha-admin`

### HA Admin TLS Certificate

| | |
|---|---|
| **CLI Flag** | `--ha-admin-tls-cert` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_HA_ADMIN_TLS_CERT` |
| **Type** | String (file path) |
| **Default** | `""` |

Path to the TLS server certificate for the HA admin endpoint. When set (along with `--ha-admin-tls-key` and `--ha-admin-ca`), the admin endpoint uses its own TLS configuration independent of the main gRPC server.

### HA Admin TLS Key

| | |
|---|---|
| **CLI Flag** | `--ha-admin-tls-key` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_HA_ADMIN_TLS_KEY` |
| **Type** | String (file path) |
| **Default** | `""` |

Path to the TLS private key for the HA admin endpoint.

### HA Admin CA

| | |
|---|---|
| **CLI Flag** | `--ha-admin-ca` |
| **Environment Variable** | `ARGOCD_PRINCIPAL_HA_ADMIN_CA` |
| **Type** | String (file path) |
| **Default** | `""` |

Path to the CA certificate used to verify HA admin client certificates. All three admin TLS flags must be provided together.

## Kubernetes Configuration

### Kubeconfig

| | |
|---|---|
| **CLI Flag** | `--kubeconfig` |
| **Environment Variable** | N/A |
| **ConfigMap Entry** | N/A |
| **Type** | String |
| **Default** | `""` (uses in-cluster config) |

Path to a kubeconfig file to use.

### Kube Context

| | |
|---|---|
| **CLI Flag** | `--kubecontext` |
| **Environment Variable** | N/A |
| **ConfigMap Entry** | N/A |
| **Type** | String |
| **Default** | `""` (uses current context) |

Override the default kube context.
