# TLS & Certificates

This document explains how to set up and manage the Public Key Infrastructure (PKI) for argocd-agent. Proper TLS configuration is essential for secure communication between the principal and agent components.

## Certificate Overview

argocd-agent uses a PKI to secure all communications. The following certificates and keys are required:

| Certificate/Key | Location | Purpose | Secret Name |
|----------------|----------|---------|-------------|
| **CA Certificate and Signing Key** | Principal | Issues TLS certificates and provides the trust anchor for verifying agent client certificates | `argocd-agent-ca` |
| **Principal Server Certificate** | Principal | Secures gRPC communication from agents | `argocd-agent-principal-tls` |
| **Resource Proxy Certificate** | Principal | Secures HTTP communication between Argo CD and principal | `argocd-agent-resource-proxy-tls` |
| **JWT Signing Key** | Principal | Signs authentication tokens | `argocd-agent-jwt` |
| **Public CA Certificate Bundle** | Agent | Validates the principal's server certificate | `argocd-agent-ca` |
| **Client Certificate and Private Key** | Agent | Authenticates the agent to the principal (mTLS) | `argocd-agent-client-tls` |

## Architecture Overview

```mermaid
graph TB
    subgraph Principal_Cluster[Principal Cluster]
        CA[Certificate Authority<br/>argocd-agent-ca]
        CA --> PrincipalCert[Principal gRPC Server<br/>argocd-agent-principal-tls]
        CA --> ProxyCert[Resource Proxy<br/>argocd-agent-resource-proxy-tls]
        JWT[JWT Signing Key<br/>argocd-agent-jwt]
    end

    subgraph Agent_Cluster_1[Agent Cluster 1]
        Agent1CA[Public CA Certificate<br/>argocd-agent-ca]
        Agent1Cert[Client Certificate<br/>argocd-agent-client-tls]
    end

    subgraph Agent_Cluster_2[Agent Cluster 2]
        Agent2CA[Public CA Certificate<br/>argocd-agent-ca]
        Agent2Cert[Client Certificate<br/>argocd-agent-client-tls]
    end

    CA -.->|propagate| Agent1CA
    CA -.->|propagate| Agent2CA
    CA --> Agent1Cert
    CA --> Agent2Cert

    Agent1Cert -->|mTLS| PrincipalCert
    Agent2Cert -->|mTLS| PrincipalCert
    ProxyCert --> ArgoCD[Argo CD Server]
```

## Using argocd-agentctl CLI (Recommended)

The `argocd-agentctl` CLI provides the simplest way to manage the entire PKI lifecycle.

!!! warning "Development and Testing Only"
    The CLI-generated PKI is intended for **development and testing only**. For production environments, use certificates issued by your organization's PKI or a trusted Certificate Authority.

### Prerequisites

- `argocd-agentctl` binary installed and available in your PATH
- kubectl configured with access to both principal and agent clusters
- Appropriate RBAC permissions to create/update secrets

### Step 1: Initialize the PKI

Initialize the Certificate Authority on the principal cluster:

```bash
argocd-agentctl pki init \
  --principal-context <control-plane-context> \
  --principal-namespace argocd
```

This creates the `argocd-agent-ca` secret containing the CA certificate and private key.

**Options:**

- `--force, -f`: Overwrite existing CA if it already exists
- `--days`: Number of days the CA certificate is valid for (default: 3650, ~10 years)

### Step 2: Issue Principal Server Certificate

Generate the server certificate for the principal's gRPC service:

```bash
argocd-agentctl pki issue principal \
  --principal-context <control-plane-context> \
  --principal-namespace argocd \
  --ip "127.0.0.1,<principal-external-ip>" \
  --dns "localhost,<principal-dns-name>" \
  --upsert
```

**Parameters:**

- `--ip`: Comma-separated list of IP addresses for the principal service
- `--dns`: Comma-separated list of DNS names for the principal service
- `--upsert, -u`: Update existing certificate if it already exists
- `--days`: Number of days the certificate is valid for (default: 180, ~6 months). Must not exceed the signing CA's remaining validity.

**Example for Kubernetes:**

```bash
argocd-agentctl pki issue principal \
  --ip "10.96.0.100" \
  --dns "argocd-agent-principal.argocd.svc.cluster.local,argocd-principal.example.com" \
  --upsert
```

### Step 3: Issue Resource Proxy Certificate

```bash
argocd-agentctl pki issue resource-proxy \
  --principal-context <control-plane-context> \
  --principal-namespace argocd \
  --ip "127.0.0.1" \
  --dns "localhost,argocd-agent-resource-proxy.argocd.svc.cluster.local" \
  --upsert
```

Supports the same `--days` flag as `pki issue principal` (default: 180).

### Step 4: Create JWT Signing Key

```bash
argocd-agentctl jwt create-key \
  --principal-context <control-plane-context> \
  --principal-namespace argocd \
  --upsert
```

### Step 5: Issue Agent Client Certificate

For each agent, generate and deploy a client certificate. This command automatically propagates the CA certificate to the agent cluster:

```bash
argocd-agentctl pki issue agent <agent-name> \
  --principal-context <control-plane-context> \
  --agent-context <workload-cluster-context> \
  --agent-namespace argocd \
  --upsert
```

This command creates both:
- `argocd-agent-client-tls` secret (client certificate) in the agent cluster
- `argocd-agent-ca` secret (CA certificate) in the agent cluster

Supports `--days` (default: 180). The requested lifetime must not exceed the signing CA's remaining validity.

**Note**: If you need to propagate the CA certificate separately (e.g., for existing agents), you can still use:

```bash
argocd-agentctl pki propagate \
  --principal-context <control-plane-context> \
  --agent-context <workload-cluster-context> \
  --principal-namespace argocd \
  --agent-namespace argocd
```

Both commands copy the public CA certificate to the agent cluster. The agent uses it to verify the principal's server certificate. The agent's own client certificate and private key are stored separately in `argocd-agent-client-tls`.

### Verification

Verify all required secrets have been created:

**On Principal Cluster:**

```bash
kubectl get secrets -n argocd --context <control-plane-context> | grep argocd-agent
```

Expected output:

```
argocd-agent-ca                           kubernetes.io/tls     2      5m
argocd-agent-principal-tls                kubernetes.io/tls     2      4m
argocd-agent-resource-proxy-tls           kubernetes.io/tls     2      3m
argocd-agent-jwt                          Opaque                1      2m
```

**On Agent Cluster:**

```bash
kubectl get secrets -n argocd --context <workload-cluster-context> | grep argocd-agent
```

Expected output:

```
argocd-agent-ca                           Opaque                1      5m
argocd-agent-client-tls                   kubernetes.io/tls     2      4m
```

## Agent client certificate reload

The agent watches the client certificate Secret (default `argocd-agent-client-tls`), or the client certificate files when those are set. It also watches the root CA, from the CA Secret (default `argocd-agent-ca`) or from the `--root-ca-path` file. The client certificate and the root CA can come from different sources. The next TLS handshake uses the new certificate. The agent process does not restart.

!!! note "root CA bundles"
    When loading a root CA, managed and autonomous agents require a public certificate bundle. If that Secret or file contains a private key, the agent exits with an error at startup or on reload. Replace the affected Secret or file with the public CA certificates. If the CA signing key was copied to a workload cluster, treat it as exposed and rotate the CA and its issued certificates.

    Outside PEM blocks, the bundle allows only whitespace and comment lines that begin with `#` after optional indentation.

    An agent CA file must contain only CA certificates, including at least one that is currently valid. A CA Secret must contain a currently valid CA in `ca.crt` or `tls.crt`. Both sources can include expired CAs alongside current ones. The agent checks certificate dates when it verifies the principal's TLS chain.

An open connection keeps the TLS session that started it. The new certificate is used when the agent connects again.

The renewed certificate must keep the same agent identity. The principal reads the agent name from the certificate subject, or from a URI SAN when it uses `mtls:uri:` authentication. A different name is a different agent. The agent logs `Loaded client certificate` with the subject, fingerprint and expiry of each new certificate, and logs a warning when a reloaded certificate has a different subject or URI SANs.

An invalid certificate or root CA is fatal, as it is for the principal. The agent logs the error and exits, and it does not start again until the Secret or files hold valid material. The agent does not keep using the previous certificate, because a rotation may be replacing a compromised one. A new CA pool is used when the agent opens a new connection.

When the certificate and key are files, replace them together, for example with the atomic `..data` swap that Kubernetes uses for a mounted Secret. If the certificate file is written before the key file, the agent can read a certificate and key that do not match, and exit.

This reload does not issue a new certificate. Write the new Secret, or the new certificate files, before the current certificate expires.

SPIRE mode is not affected. SPIRE rotates its own certificates.

## Using cert-manager

The [cert-manager](https://cert-manager.io/docs/) operator can automate certificate management using a CA issuer.

### Step 1: Create the CA

Create the CA private key and certificate:

```bash
openssl genrsa -out ca.key 4096
openssl req -new -x509 -sha256 -days 3650 -key ca.key -out ca.crt
```

Create the CA secret and cert-manager issuer:

```bash
kubectl create secret tls argocd-agent-ca --cert=ca.crt --key=ca.key -n argocd
```

```yaml
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: argocd-agent-ca
  namespace: argocd
spec:
  ca:
    secretName: argocd-agent-ca
```

### Step 2: Principal Certificates

**Principal gRPC Server Certificate:**

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: argocd-agent-principal-tls
  namespace: argocd
spec:
  secretName: argocd-agent-principal-tls
  issuerRef:
    name: argocd-agent-ca
    kind: Issuer
  commonName: principal
  dnsNames:
  - argocd-agent-principal.argocd.svc.cluster.local
  - <your-external-dns-name>
```

**Resource Proxy Certificate:**

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: argocd-agent-resource-proxy-tls
  namespace: argocd
spec:
  secretName: argocd-agent-resource-proxy-tls
  issuerRef:
    name: argocd-agent-ca
    kind: Issuer
  commonName: resource-proxy
  dnsNames:
  - argocd-agent-resource-proxy.argocd.svc.cluster.local
```

### Step 3: Agent Certificates

For each agent, create certificates on the principal cluster and transfer them:

**Principal-side certificate (for cluster secret):**

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: <cluster-name>-principal
  namespace: argocd
spec:
  secretName: <cluster-name>-principal
  issuerRef:
    name: argocd-agent-ca
    kind: Issuer
  commonName: <cluster-name>
  dnsNames:
  - <cluster-name>.agents.local
```

**Agent-side certificate:**

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: <cluster-name>-agent
  namespace: argocd
spec:
  secretName: <cluster-name>-agent
  issuerRef:
    name: argocd-agent-ca
    kind: Issuer
  commonName: <cluster-name>
  dnsNames:
  - <cluster-name>.agents.local
```

Transfer the client credentials to the agent cluster and create the root CA Secret from the public certificate field of the principal's CA Secret.

```bash
# Export the agent client certificate and private key
kubectl --context <principal-context> get secret <cluster-name>-agent -o yaml -n argocd | \
  kubectl neat > <cluster-name>-agent.yaml

# Export only the public CA certificate
kubectl --context <principal-context> get secret argocd-agent-ca -n argocd \
  -o jsonpath='{.data.tls\.crt}' | base64 -d > ca.crt

# Rename secret for agent cluster
yq -i '.metadata.name = "argocd-agent-client-tls"' <cluster-name>-agent.yaml

# Create the certificate-only CA Secret and install the client credentials
kubectl --context <agent-context> create secret generic argocd-agent-ca \
  --namespace argocd --type=Opaque --from-file=ca.crt=ca.crt
kubectl apply -f <cluster-name>-agent.yaml --context <agent-context>
```

### Verify Certificates

```bash
kubectl get certificate -n argocd
```

Expected output:

```
NAME                              READY   SECRET                            AGE
argocd-agent-principal-tls        True    argocd-agent-principal-tls        4m
argocd-agent-resource-proxy-tls   True    argocd-agent-resource-proxy-tls   3m
```

## Using SPIRE (Automated Certificate Management)

[SPIRE](https://spiffe.io/docs/latest/spire-about/) can replace static certificate management for agent-to-principal communication. When enabled, TLS credentials are obtained automatically from the SPIRE Workload API. There is no per-agent certificate generation, and no secret copying between clusters.

!!! note "What SPIRE replaces and what it does not"
    SPIRE replaces the **agent-to-principal gRPC TLS** certificates (principal server cert, agent client certs, and CA certs) and **agent authentication** (identity comes from SPIFFE IDs instead of certificate CNs). The resource proxy TLS, JWT signing key, and CA secret on the principal are still managed via static secrets.

### Prerequisites

- A SPIFFE-compatible Workload API (e.g., SPIRE) deployed on your clusters
- A SPIRE Agent socket accessible to principal and agent pods (via hostPath or CSI driver)
- argocd-agent is **not responsible** for SPIRE infrastructure setup — it only consumes the Workload API

### Step 1: Choose the authentication method

Two authentication methods are supported. Choose based on what your SPIRE setup provides:

| Method | `--spire-auth-method` | How it works | Use when |
|---|---|---|---|
| **JWT** | `jwt` | Agent fetches a JWT-SVID from its local SPIRE Agent and sends it as a bearer token. Principal validates the JWT using its SPIRE JWT bundle source. | Each cluster has its own SPIRE Server (separate trust domains). Both sides need JWT-SVID support. This is the most common setup with federated SPIRE. |
| **mTLS** | `mtls` | Agent presents its X.509-SVID as a TLS client certificate. Principal verifies the cert chain against the SPIRE trust bundle and extracts identity from the SPIFFE URI in the certificate SAN. | All clusters share a single SPIRE Server (same trust domain). Uses only X.509-SVIDs, which are the core SPIFFE standard — works with any SPIFFE-compatible provider, even those that don't support JWT-SVIDs. |

!!! tip "Which method should I choose?"
    - If your clusters each have their own SPIRE Server and trust domain → use **JWT**
    - If all clusters share a single SPIRE Server → use **mTLS**

### Step 2: Create one-time secrets on the principal

These static secrets are still required because the resource proxy and JWT signing use static TLS, and self-registration needs a shared client certificate.

!!! warning "Non-production PKI"
    The `argocd-agentctl pki` commands below use a built-in CA intended for development and testing only. For production environments, use certificates issued by your organization's PKI or certificate authority.

```bash
# Initialize the CA
argocd-agentctl pki init \
  --principal-context <control-plane-context> \
  --principal-namespace argocd

# Issue the resource proxy server certificate
argocd-agentctl pki issue resource-proxy \
  --principal-context <control-plane-context> \
  --principal-namespace argocd \
  --dns argocd-agent-resource-proxy.argocd.svc.cluster.local \
  --upsert

# Issue a shared client certificate for self-registration
argocd-agentctl pki issue shared-client \
  --principal-context <control-plane-context> \
  --principal-namespace argocd \
  --upsert

# Create the JWT signing key
argocd-agentctl jwt create-key \
  --principal-context <control-plane-context> \
  --principal-namespace argocd \
  --upsert
```

### Step 3: Enable self-registration on the principal

!!! important "Self-registration is required with SPIRE"
    With static certificates, you manually run `argocd-agentctl pki issue agent <name>` for each agent — this creates the agent's cluster secret on the principal. With SPIRE, there are no per-agent certificate steps. Instead, **self-registration** must be enabled so the principal automatically creates the agent's cluster secret when the agent connects for the first time.

Enable self-registration by setting these environment variables (or CLI flags) on the principal:

| Environment Variable | Value | Description |
|---|---|---|
| `ARGOCD_PRINCIPAL_ENABLE_SELF_CLUSTER_REGISTRATION` | `true` | Enables automatic cluster secret creation when a new agent connects |
| `ARGOCD_PRINCIPAL_SELF_REGISTRATION_CLIENT_CERT_SECRET` | `argocd-agent-shared-client-tls` | Name of the shared client cert secret (created in Step 2). The principal copies this into the agent's cluster secret so the ArgoCD application controller can authenticate to the resource proxy. |

### Step 4: Configure the principal

The principal serves a SPIRE X.509-SVID and skips loading the static principal TLS certificate and root CA. In JWT mode it validates agent JWT-SVIDs. In mTLS mode it requires and verifies agent X.509-SVIDs.

#### Kustomize principal overlay

Use `install/kubernetes/spire/principal` on the control plane. The overlay mounts the Workload API socket, listens on all interfaces, and enables self-registration with the shared client certificate from Step 2. Its default `principal.auth` denies all agents. Override it in your overlay before applying the manifests.

For example, create `control-plane/kustomization.yaml` at the repository root. This patch allows the agent registered as `spiffe://example.org/cluster-01` in Step 6. Use your agents' trust domains and workload paths. The first capture group sets the agent name.

```yaml
resources:
- ../install/kubernetes/spire/principal
patches:
- patch: |-
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: argocd-agent-params
    data:
      principal.spire.auth-method: "jwt"
      principal.auth: "spiffe-jwt:^spiffe://example[.]org/(cluster-01)$"
```

For mTLS, use these entries under `data` in the same patch.

```yaml
principal.spire.auth-method: "mtls"
principal.auth: "mtls:uri:^spiffe://example[.]org/(cluster-01)$"
```

#### Helm principal values

When the principal starts with an empty `--auth` setting, it uses `spiffe-jwt:spiffe://[^/]+/(.+)` in JWT mode and `mtls:uri:spiffe://[^/]+/(.+)` in mTLS mode.

```yaml
principal:
  spire:
    enabled: true
    authMethod: "jwt"   # or "mtls"
    mountMethod: hostPath  # or "csi" for the SPIFFE CSI driver
```

### Step 5: Configure the agent

!!! important "Upgrading an existing SPIRE deployment"
    Before rolling out the new agent, set `spire.principalID` in Helm, `agent.spire.principal-id` in the Kustomize agent ConfigMap, or `ARGOCD_AGENT_SPIRE_PRINCIPAL_ID` on the agent Deployment. Use the full SPIFFE ID from the principal's SPIRE registration entry, including its trust domain and workload path. The agent requires this setting at startup in both JWT and mTLS modes.

```yaml
# ConfigMap (argocd-agent-params)
agent.spire.socket-path: "unix:///run/spire/agent-sockets/spire-agent.sock"
agent.spire.auth-method: "jwt"   # or "mtls"
agent.spire.principal-id: "spiffe://example.org/argocd/principal"
```

When SPIRE is enabled, the agent automatically:

- Uses SPIRE X.509-SVIDs for TLS (replaces `argocd-agent-client-tls`)
- Skips loading static CA and client cert secrets — **no secrets needed on the agent cluster**
- With `jwt`: fetches a JWT-SVID and sends it as a bearer token, defaults `--creds` to `spiffe-jwt:`
- With `mtls`: presents X.509-SVID as a client certificate, defaults `--creds` to `mtls:`

**Helm values:**

```yaml
spire:
  enabled: true
  authMethod: "jwt"   # or "mtls"
  principalID: "spiffe://example.org/argocd/principal"
  mountMethod: hostPath  # or "csi" for the SPIFFE CSI driver
```

To allow multiple principal SPIFFE IDs, separate them with commas. Changing `spire.principalID` in a Helm upgrade triggers an agent rollout.

#### Kustomize

On the workload cluster, use `install/kubernetes/spire/agent` as a resource in your overlay. It clears `agent.creds` so the agent uses SPIRE. The agent overlay defaults to `jwt`. If you configured mTLS in the principal overlay, also set `agent.spire.auth-method` to `mtls` in the agent ConfigMap.

Both overlays mount `/run/spire/agent-sockets` read-only from the local node. If you use the SPIFFE CSI driver, replace `hostPath` on the `spire-agent-socket` volume with `csi: {driver: csi.spiffe.io, readOnly: true}` in each Deployment.

For example, create `workload/kustomization.yaml` at the repository root. Replace the server address and SPIFFE ID with your principal's values. The replacement copies the allowlist into a Pod annotation so applying a changed allowlist triggers a rollout.

```yaml
resources:
- ../install/kubernetes/spire/agent
patches:
- patch: |-
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: argocd-agent-params
    data:
      agent.server.address: "principal.example.org"
      agent.spire.principal-id: "spiffe://example.org/argocd/principal"
replacements:
- source:
    kind: ConfigMap
    name: argocd-agent-params
    fieldPath: data.[agent.spire.principal-id]
  targets:
  - select:
      kind: Deployment
      name: argocd-agent-agent
    fieldPaths:
    - spec.template.metadata.annotations.[argocd-agent.argoproj-labs.io/spire-principal-id]
    options:
      create: true
```

If your existing overlay already configures the SPIRE socket and authentication method, keep using `install/kubernetes/agent`. The base Deployment reads `agent.spire.principal-id` from `argocd-agent-params`. If you change only the ConfigMap, restart the agent pods manually. Each agent continues to accept the previous IDs until it restarts.

### Step 6: Create SPIRE registration entries

Reserve the configured principal SPIFFE ID for the principal workload and its replicas. Register each agent with a SPIFFE ID that matches the principal's authentication regex.

!!! warning "One entry per SPIRE Agent (per node)"
    Each node runs its own SPIRE Agent with a unique SPIFFE ID. A registration entry only applies to workloads attested by the specific agent in its `parentID`. Since pods can be scheduled on any node, create one entry **per SPIRE Agent** in the cluster.

```bash
# Register the principal (on the SPIRE Server that serves the principal's cluster)
spire-server entry create \
  -spiffeID spiffe://example.org/argocd/principal \
  -parentID <spire-agent-spiffe-id> \
  -selector k8s:ns:<principal-namespace> \
  -selector k8s:sa:<principal-service-account>

# Register an agent (on the SPIRE Server that serves the agent's cluster)
spire-server entry create \
  -spiffeID spiffe://example.org/cluster-01 \
  -parentID <spire-agent-spiffe-id> \
  -selector k8s:ns:<agent-namespace> \
  -selector k8s:sa:<agent-service-account>
```

The `principal.auth` examples extract the agent name `cluster-01` from `spiffe://example.org/cluster-01`. For namespace-based routing, create a matching namespace on the principal's cluster and include it in `principal.allowed-namespaces`.

!!! note "Federated entries (JWT mode with separate trust domains)"
    If hub and spoke have different trust domains, add `-federatesWith spiffe://<other-trust-domain>` to each entry so the SVID includes the federated trust bundle.

### Verification

Check the principal logs:

```bash
kubectl logs deploy/argocd-agent-principal -n argocd | grep -iE "spire|mtls|jwt|listen"
```

Expected output (JWT mode):

```text
Using SPIRE for TLS credentials (socket: unix:///run/spire/agent-sockets/spire-agent.sock)
Connected to SPIRE Agent, X.509 and JWT sources ready
Using SPIRE for server TLS credentials
Using SPIFFE JWT authentication
Now listening on [::]:8443
```

Expected output (mTLS mode):

```text
Using SPIRE for TLS credentials (socket: unix:///run/spire/agent-sockets/spire-agent.sock)
Connected to SPIRE Agent, X.509 and JWT sources ready
Using SPIRE for server TLS credentials
SPIRE mTLS: requiring client certificates verified against SPIRE trust bundle
Using mTLS authentication (source: uri, pattern: ^spiffe://example[.]org/(cluster-01)$)
Now listening on [::]:8443
```

Check agent logs:

```bash
kubectl logs deploy/argocd-agent-agent -n argocd | grep -iE "spire|auth|jwt|svid"
```

### Configuration Reference

| Parameter | Environment Variable | Description |
|-----------|---------------------|-------------|
| `principal.spire.socket-path` | `ARGOCD_PRINCIPAL_SPIRE_AGENT_SOCKET` | SPIRE Workload API socket URI on the principal |
| `principal.spire.auth-method` | `ARGOCD_PRINCIPAL_SPIRE_AUTH_METHOD` | Authentication method: `jwt` or `mtls` |
| `agent.spire.socket-path` | `ARGOCD_AGENT_SPIRE_AGENT_SOCKET` | SPIRE Workload API socket URI on the agent |
| `agent.spire.auth-method` | `ARGOCD_AGENT_SPIRE_AUTH_METHOD` | Authentication method: `jwt` or `mtls` |
| `agent.spire.principal-id` | `ARGOCD_AGENT_SPIRE_PRINCIPAL_ID` | Comma-separated SPIFFE IDs allowed for the principal's X.509-SVID |
| `principal.self-registration.enabled` | `ARGOCD_PRINCIPAL_ENABLE_SELF_CLUSTER_REGISTRATION` | Enable self-registration (required for SPIRE) |
| `principal.self-registration.client-cert-secret` | `ARGOCD_PRINCIPAL_SELF_REGISTRATION_CLIENT_CERT_SECRET` | Shared client cert secret name for self-registration |

### Comparison with Static Certificates

| | Static Certs | SPIRE |
|---|---|---|
| **Per-agent setup** | `pki issue agent`, copy CA, copy cert | Create SPIRE registration entry only |
| **Certificate rotation** | Manual (re-issue and redistribute) | Automatic (SPIRE rotates SVIDs) |
| **Agent registration** | Manual (`pki issue agent` creates cluster secret) | Automatic (self-registration on first connect) |
| **Secrets on agent cluster** | `argocd-agent-ca`, `argocd-agent-client-tls` | None (SPIRE provides all credentials) |
| **Secrets on principal cluster** | CA, principal TLS, resource proxy, JWT | CA, resource proxy, shared client cert, JWT |
| **Self-registration** | Optional | Required |

## Manual Certificate Management

For production environments or integration with existing PKI infrastructure.

### Certificate Requirements

All certificates must meet these requirements:

- **Key Type**: RSA with minimum 2048 bits (4096 bits recommended)
- **Certificate Format**: X.509 in PEM format
- **Private Key Format**: PKCS#1 or PKCS#8 PEM format (unencrypted)
- **Validity**: Reasonable expiration period (1 year recommended)

### Step 1: Create Certificate Authority

```bash
# Generate CA private key
openssl genrsa -out ca.key 4096

# Create CA certificate
openssl req -new -x509 -key ca.key -sha256 -subj "/CN=argocd-agent-ca" \
  -days 365 -out ca.crt

# Create CA secret
kubectl create secret tls argocd-agent-ca \
  --cert=ca.crt \
  --key=ca.key \
  --namespace=argocd
```

### Step 2: Create Principal Server Certificate

```bash
# Generate private key
openssl genrsa -out principal.key 4096

# Create certificate signing request
openssl req -new -key principal.key -out principal.csr \
  -subj "/CN=argocd-agent-principal"

# Create certificate extensions file
cat > principal.ext << EOF
authorityKeyIdentifier=keyid,issuer
basicConstraints=CA:FALSE
keyUsage=keyEncipherment,dataEncipherment,digitalSignature
extendedKeyUsage=serverAuth
subjectAltName=@alt_names

[alt_names]
DNS.1=localhost
DNS.2=argocd-agent-principal.argocd.svc.cluster.local
DNS.3=your-principal-domain.com
IP.1=127.0.0.1
EOF

# Sign the certificate
openssl x509 -req -in principal.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -out principal.crt -days 365 -sha256 -extfile principal.ext

# Create secret
kubectl create secret tls argocd-agent-principal-tls \
  --cert=principal.crt \
  --key=principal.key \
  --namespace=argocd
```

### Step 3: Create Resource Proxy Certificate

```bash
# Generate private key
openssl genrsa -out resource-proxy.key 4096

# Create CSR
openssl req -new -key resource-proxy.key -out resource-proxy.csr \
  -subj "/CN=argocd-agent-resource-proxy"

# Create extensions file
cat > resource-proxy.ext << EOF
authorityKeyIdentifier=keyid,issuer
basicConstraints=CA:FALSE
keyUsage=keyEncipherment,dataEncipherment,digitalSignature
extendedKeyUsage=serverAuth
subjectAltName=@alt_names

[alt_names]
DNS.1=localhost
DNS.2=argocd-agent-resource-proxy.argocd.svc.cluster.local
IP.1=127.0.0.1
EOF

# Sign the certificate
openssl x509 -req -in resource-proxy.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -out resource-proxy.crt -days 365 -sha256 -extfile resource-proxy.ext

# Create secret
kubectl create secret tls argocd-agent-resource-proxy-tls \
  --cert=resource-proxy.crt \
  --key=resource-proxy.key \
  --namespace=argocd
```

### Step 4: Create JWT Signing Key

```bash
# Generate RSA private key
openssl genrsa -out jwt.key 4096

# Convert to PKCS#8 format
openssl pkcs8 -topk8 -inform PEM -outform PEM -nocrypt -in jwt.key -out jwt-pkcs8.key

# Create secret
kubectl create secret generic argocd-agent-jwt \
  --from-file=jwt.key=jwt-pkcs8.key \
  --namespace=argocd
```

### Step 5: Create Agent Client Certificate

For each agent:

```bash
# Generate agent private key
openssl genrsa -out agent-client.key 4096

# Create CSR (CN must match agent name)
openssl req -new -key agent-client.key -out agent-client.csr \
  -subj "/CN=<agent-name>"

# Create extensions for client authentication
cat > agent-client.ext << EOF
authorityKeyIdentifier=keyid,issuer
basicConstraints=CA:FALSE
keyUsage=keyEncipherment,dataEncipherment,digitalSignature
extendedKeyUsage=clientAuth
EOF

# Sign with the CA
openssl x509 -req -in agent-client.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -out agent-client.crt -days 365 -sha256 -extfile agent-client.ext

# Create secret on agent cluster
kubectl create secret tls argocd-agent-client-tls \
  --cert=agent-client.crt \
  --key=agent-client.key \
  --namespace=argocd \
  --context <workload-cluster-context>

# Create CA secret on agent cluster (without private key)
kubectl create secret generic argocd-agent-ca \
  --from-file=ca.crt=ca.crt \
  --namespace=argocd \
  --context <workload-cluster-context>
```

## TLS Configuration Options

### Principal TLS Settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `principal.tls.min-version` | Minimum TLS version | `"tls1.3"` |
| `principal.tls.max-version` | Maximum TLS version | `""` (highest) |
| `principal.tls.ciphersuites` | Allowed cipher suites | `""` (Go defaults) |
| `principal.tls.curve-preferences` | Allowed curve / key-exchange preferences | `""` (Go defaults) |
| `principal.tls.client-cert.require` | [Deprecated](reference/principal.md#require-client-certificates). Still honored for now; redundant with `mtls:`; leave unset/`false` for `spiffe-jwt:`. | `false` |
| `principal.tls.client-cert.match-subject` | Validate cert CN matches agent name | `false` |

**Example - Strict TLS Configuration:**

```yaml
# ConfigMap
principal.tls.min-version: "tls1.3"
principal.auth: "mtls:subject:CN=([^,]+)"
principal.tls.client-cert.match-subject: "true"
```

### Agent TLS Settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `agent.tls.min-version` | Minimum TLS version | `""` (Go default) |
| `agent.tls.max-version` | Maximum TLS version | `""` (highest) |
| `agent.tls.ciphersuites` | Allowed cipher suites | `""` (Go defaults) |
| `agent.tls.client.insecure` | Skip server cert verification | `false` |

**List Available Cipher Suites and Curve Preferences:**

```bash
argocd-agent principal --tls-ciphersuites=list
argocd-agent principal --tls-curve-preferences=list
argocd-agent agent --tls-ciphersuites=list
```

## Certificate Rotation

### Using argocd-agentctl

```bash
# Rotate principal certificate
argocd-agentctl pki issue principal --upsert

# Rotate resource proxy certificate
argocd-agentctl pki issue resource-proxy --upsert

# Rotate JWT signing key
argocd-agentctl jwt create-key --upsert

# Rotate agent certificate
argocd-agentctl pki issue agent <agent-name> \
  --principal-context <control-plane-context> \
  --agent-context <workload-cluster-context> \
  --upsert
```

### Manual Rotation

1. Generate new certificates following the manual process above
2. Update secrets with new certificate data:
   ```bash
   kubectl create secret tls argocd-agent-principal-tls \
     --cert=new-principal.crt \
     --key=new-principal.key \
     --namespace=argocd \
     --dry-run=client -o yaml | kubectl apply -f -
   ```
3. Restart the component to load new certificates:
   ```bash
   kubectl rollout restart deployment argocd-agent-principal -n argocd
   ```

### Hot Reloading (Principal Only)

Hot reloading for TLS certificates is enabled by default. This will start a watch on either the file paths specified or specified Kubernetes secrets and change the TLS data
when changes occur.

Both file paths or Kubernetes secrets can be watched for updates but both client cert and CA cert must be set the same way. If for some reason the newly rotated certificate is
invalid, the principal will exit and enter a crash loop until valid certificates are applied. If for some reason you mixed sources the watcher will just not start.


## Troubleshooting

### Private Key in Agent Root CA

An agent that reports `contains a private key` in its root CA configuration exits at startup or on reload. The error identifies the PEM file or the Secret and field. Create a certificate-only Secret or file from the public CA bundle supplied by your issuer, then point the agent at that source. See [Agent client certificate reload](#agent-client-certificate-reload) for guidance if the signing key reached the workload cluster.

### Certificate Validation Errors

**Symptom**: "certificate signed by unknown authority" errors

**Solutions**:

1. Verify certificate chain:
   ```bash
   kubectl get secret argocd-agent-ca -n argocd -o jsonpath='{.data.tls\.crt}' | base64 -d > ca.crt
   kubectl get secret argocd-agent-principal-tls -n argocd -o jsonpath='{.data.tls\.crt}' | base64 -d > server.crt
   openssl verify -CAfile ca.crt server.crt
   ```

2. Check certificate SANs include the connection hostname:
   ```bash
   kubectl get secret argocd-agent-principal-tls -n argocd -o jsonpath='{.data.tls\.crt}' | \
     base64 -d | openssl x509 -text -noout | grep -A1 "Subject Alternative Name"
   ```

### Certificate Expiration

**Check expiration dates:**

```bash
# Principal certificate
kubectl get secret argocd-agent-principal-tls -n argocd -o jsonpath='{.data.tls\.crt}' | \
  base64 -d | openssl x509 -enddate -noout

# Agent certificate
kubectl get secret argocd-agent-client-tls -n argocd -o jsonpath='{.data.tls\.crt}' | \
  base64 -d | openssl x509 -enddate -noout
```

### Secret Not Found Errors

**Symptom**: Component fails to start with "secret not found" errors

**Solutions**:

1. Verify secrets exist:
   ```bash
   kubectl get secrets -n argocd | grep argocd-agent
   ```

2. Check secret names match configuration:
   ```bash
   kubectl get configmap argocd-agent-params -n argocd -o yaml | grep -i secret
   ```

3. Verify secrets have correct data fields:
   ```bash
   kubectl get secret argocd-agent-principal-tls -n argocd -o jsonpath='{.data}' | jq 'keys'
   ```

## Security Best Practices

1. **Use Organization PKI**: For production, integrate with your organization's PKI infrastructure
2. **Automate Rotation**: Use cert-manager or similar tools for automated certificate rotation
3. **Protect Private Keys**: Never commit private keys to version control
4. **Use Separate Certificates**: Use separate certificates for each component and agent
5. **Monitor Expiration**: Set up alerts for certificate expiration
6. **Restrict CA Access**: Keep the CA signing key with the issuer and distribute only public CA certificates to workload clusters
7. **Use Strong TLS Settings**: Enable TLS 1.3 and disable weak cipher suites
8. **Consider SPIRE for multi-cluster**: For deployments with many clusters, SPIRE eliminates per-agent certificate management

## Related Documentation

- [Authentication](authentication.md) - Configure authentication methods
- [Networking](networking.md) - Service mesh integration and connection management
- [Adding New Agents](../user-guide/adding-agents.md) - Complete agent setup guide
