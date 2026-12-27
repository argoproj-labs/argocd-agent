# Getting Started with Kubernetes

This comprehensive guide will walk you through setting up argocd-agent on Kubernetes, including installing Argo CD on both the control plane and workload clusters, deploying the principal and agent components, and connecting your first agent using mutual TLS (mTLS) authentication.

!!! info "Component Placement Overview"
    Before proceeding, make sure you understand [which Argo CD components run where](../index.md#argo-cd-component-placement). This guide follows those placement requirements strictly.

## Prerequisites

Before starting, ensure you have:

### Clusters

- **At least two Kubernetes clusters**: One for the control plane and one or more for workloads
- **Administrative access** to all clusters with `kubectl` configured
- **Network connectivity** from workload clusters to the control plane cluster

### Tools

- `kubectl` (v1.20 or later)
- `argocd-agentctl` CLI tool ([download from releases](https://github.com/argoproj-labs/argocd-agent/releases))
- `kustomize` (optional, for customization)

### Agent Planning

- **Unique agent names** following [DNS label standards](https://kubernetes.io/docs/concepts/overview/working-with-objects/names/#dns-label-names)
- **Networking plan** for exposing the principal service to agents
- **Decision on agent mode**: autonomous or managed for each agent

## Architecture Overview

```
Control Plane Cluster           Workload Cluster(s)
┌─────────────────────┐        ┌─────────────────────┐
│ ┌─────────────────┐ │        │ ┌─────────────────┐ │
│ │   Argo CD       │ │        │ │   Argo CD       │ │
│ │ ┌─────────────┐ │ │        │ │ ┌─────────────┐ │ │
│ │ │ API Server  │ │ │◄──────┐│ │ │   App       │ │ │
│ │ │ Repository  │ │ │       ││ │ │ Controller  │ │ │
│ │ │ Redis       │ │ │       ││ │ │ Repository  │ │ │
│ │ │ Dex (SSO)   │ │ │       ││ │ │ Redis       │ │ │
│ │ └─────────────┘ │ │       ││ │ └─────────────┘ │
│ └─────────────────┘ │       ││ └─────────────────┘ │
│ ┌─────────────────┐ │       ││ ┌─────────────────┐ │
│ │   Principal     │ │◄──────┘│ │     Agent       │ │
│ │ ┌─────────────┐ │ │        │ │                 │ │
│ │ │ gRPC Server │ │ │        │ │                 │ │
│ │ │ Resource    │ │ │        │ │                 │ │
│ │ │ Proxy       │ │ │        │ │                 │ │
│ │ └─────────────┘ │ │        │ └─────────────────┘ │
│ └─────────────────┘ │        └─────────────────────┘
└─────────────────────┘
```

## Step 1: Control Plane Setup

### 1.1 Create Namespace

```bash
kubectl create namespace argocd --context <control-plane-context>
```

### 1.2 Install Argo CD on Control Plane

Install a customized Argo CD instance that excludes components that will run on workload clusters replacing <release-branch> with the release you wish to use:

!!! note "Server-side apply required"
    The Argo CD manifest is large and exceeds Kubernetes annotation size limits when using client-side apply. Server-side apply prevents annotation size failures.

```bash
# Apply the principal-specific Argo CD configuration
kubectl apply -n argocd \
  --server-side  \
  -k 'https://github.com/argoproj-labs/argocd-agent/install/kubernetes/argo-cd/principal?ref=<release-branch>' \
  --context <control-plane-context>
```

This configuration includes:

- ✅ **argocd-server** (API and UI)
- ✅ **argocd-dex-server** (SSO, if needed)
- ✅ **argocd-redis** (state storage)
- ✅ **argocd-repo-server** (Git repository access)
- ❌ **argocd-application-controller** (runs on workload clusters only)
- **argocd-applicationset-controller** (optional)

!!! warning "Critical Component Placement"
    In the setup described in this guide, the **argocd-application-controller** is **not** deployed on the control plane cluster. It runs on the workload clusters, where it has direct access to manage Kubernetes resources.

    If you need an application controller on the control plane cluster, for example to use app-of-apps with managed agents or to run argocd-agent alongside an existing Argo CD installation, see the [Hybrid Architecture](../../user-guide/managed-agent/hybrid-architecture.md) guide, which assumes an existing Argo CD installation (including an application controller) on the control plane cluster.

### 1.3 Configure Apps-in-Any-Namespace

Update the Argo CD server configuration to enable apps-in-any-namespace:

```bash
kubectl patch configmap argocd-cmd-params-cm -n argocd --context <control-plane-context> \
  --patch '{"data":{"application.namespaces":"*"}}'

# Restart the server to apply changes
kubectl rollout restart deployment argocd-server -n argocd --context <control-plane-context>
```

### 1.4 Expose Argo CD UI (Optional)

```bash
# Option 1: Port forwarding (development)
kubectl port-forward svc/argocd-server -n argocd 8080:443 --context <control-plane-context>

# Option 2: LoadBalancer (production)
kubectl patch svc argocd-server -n argocd --context <control-plane-context> \
  --patch '{"spec":{"type":"LoadBalancer"}}'

# Option 3: Ingress (production with custom domain)
# Create your own ingress resource based on your ingress controller
```

## Step 2: PKI Setup

### 2.1 Initialize Certificate Authority

```bash
# Initialize the PKI
argocd-agentctl pki init \
  --principal-context <control-plane-context> \
  --principal-namespace argocd
```

### 2.2 Generate Principal Certificates

```bash
# Issue gRPC server certificate (agents connect to this)
argocd-agentctl pki issue principal \
  --principal-context <control-plane-context> \
  --principal-namespace argocd \
  --ip 127.0.0.1,<principal-external-ip> \
  --dns localhost,<principal-dns-name> \
  --upsert

# Issue resource proxy certificate (Argo CD connects to this)
argocd-agentctl pki issue resource-proxy \
  --principal-context <control-plane-context> \
  --principal-namespace argocd \
  --ip 127.0.0.1,<resource-proxy-ip> \
  --dns localhost,<resource-proxy-dns> \
  --upsert
```

Replace placeholders:

- `<principal-external-ip>`: External IP where agents will reach the principal
- `<principal-dns-name>`: DNS name for the principal service
- `<resource-proxy-ip>`: IP for the resource proxy (usually cluster-internal)
- `<resource-proxy-dns>`: DNS name for resource proxy

### 2.3 Create JWT Signing Key

```bash
argocd-agentctl jwt create-key \
  --principal-context <control-plane-context> \
  --principal-namespace argocd \
  --upsert
```

## Step 3: Install Principal

### 3.1 Deploy Principal Component

Change <release-branch> to the release you wish to use:

```bash
kubectl apply -n argocd \
  -k 'https://github.com/argoproj-labs/argocd-agent/install/kubernetes/principal?ref=<release-branch>' \
  --context <control-plane-context>
```

The principal is pre-configured to use mTLS authentication by default. You can verify this configuration:

```bash
# Check the principal authentication configuration
kubectl get configmap argocd-agent-params -n argocd --context <control-plane-context> \
  -o jsonpath='{.data.principal\.auth}'
# Should output: mtls:CN=([^,]+)
```

Update principal configuration:

```bash
# Allow principal to operate in agent's namespace (only used with namespace-based mapping)
kubectl patch configmap argocd-agent-params -n argocd --context <control-plane-context> \
  --patch "{\"data\":{
    \"principal.allowed-namespaces\":\"my-first-agent\"
  }}"

# Restart the principal to apply changes
kubectl rollout restart deployment argocd-agent-principal -n argocd --context <control-plane-context>
```

### 3.2 Expose Principal Service

The principal's gRPC service needs to be accessible from workload clusters:

```bash
# Option 1: LoadBalancer
kubectl patch svc argocd-agent-principal -n argocd --context <control-plane-context> \
  --patch '{"spec":{"type":"LoadBalancer"}}'

# Option 2: NodePort
kubectl patch svc argocd-agent-principal -n argocd --context <control-plane-context> \
  --patch '{"spec":{"type":"NodePort","ports":[{"port":8443,"nodePort":30443}]}}'
```

### 3.3 Verify Principal Installation

```bash
# Check pod status
kubectl get pods -n argocd --context <control-plane-context> | grep principal

# Check logs
kubectl logs -n argocd deployment/argocd-agent-principal --context <control-plane-context>

# Expected log output:
# INFO[0001] Starting argocd-agent-principal v0.1.0
# INFO[0002] gRPC server listening on :8443
# INFO[0003] Resource proxy started on :9090
```

## Step 4: Workload Cluster Setup

### 4.1 Choose Agent Mode

- **Managed Mode**: Principal manages Applications, agent executes them
-  **Autonomous Mode**: Agent manages its own Applications, principal provides observability

For this guide, we'll use **managed mode** as it's simpler for getting started. For autonomous mode, replace `agent-managed` with `agent-autonomous` in the following commands.

### 4.2 Create Namespace

```bash
kubectl create namespace argocd --context <workload-cluster-context>
```

### 4.3 Install Argo CD on Workload Cluster

Replace <release-branch> with the release you wish to use:

```bash
# For managed agents
kubectl apply -n argocd \
  --server-side \
  -k 'https://github.com/argoproj-labs/argocd-agent/install/kubernetes/argo-cd/agent-managed?ref=<release-branch>' \
  --context <workload-cluster-context>

# For autonomous agents (alternative)
# kubectl apply -n argocd \
#   --server-side \
#   -k 'https://github.com/argoproj-labs/argocd-agent/install/kubernetes/argo-cd/agent-autonomous?ref=<release-branch>' \
#   --context <workload-cluster-context>
```

This configuration includes:

- ✅ **argocd-application-controller** (reconciles applications - **required on workload clusters**)
- ✅ **argocd-repo-server** (Git access for the application controller)
- ✅ **argocd-redis** (local state for the application controller)
- ❌ **argocd-server** (runs on control plane only)
- ❌ **argocd-dex-server** (runs on control plane only)
- ❌ **argocd-applicationset-controller** (managed agents don't run their own, see [ApplicationSets — managed agents](../../user-guide/managed-agent/applicationsets-managed-mode.md))

!!! info "Why Application Controller Runs Here"
    The **argocd-application-controller** runs on workload clusters because it needs direct access to the Kubernetes API to create, update, and delete resources. The argocd-agent facilitates communication between the control plane and these controllers, enabling centralized management while maintaining local execution.

## Step 5: Create and Connect Your First Agent

### 5.1 Create Agent Configuration

```bash
# Issue the shared resource proxy client certificate once
argocd-agentctl pki issue shared-client \
  --principal-context <control-plane-context> \
  --principal-namespace argocd

# Create agent configuration on the principal
argocd-agentctl agent create my-first-agent \
  --principal-context <control-plane-context> \
  --principal-namespace argocd \
  --resource-proxy-server <principal-external-ip>:9090
```

### 5.2 Issue Agent Client Certificate

```bash
argocd-agentctl pki issue agent my-first-agent \
  --principal-context <control-plane-context> \
  --agent-context <workload-cluster-context> \
  --agent-namespace argocd \
  --upsert
```

This command installs two Secrets in the workload cluster. `argocd-agent-client-tls` holds the agent's certificate and private key, and `argocd-agent-ca` holds only the public CA certificate used to verify the principal.

### 5.3 Propagate Certificate Authority to Agent

Use this optional step for an existing agent whose public CA Secret is missing. Step 5.2 already creates the Secret for a new agent.

```bash
argocd-agentctl pki propagate \
  --principal-context <control-plane-context> \
  --principal-namespace argocd \
  --agent-context <workload-cluster-context> \
  --agent-namespace argocd
```

### 5.4 Verify Certificate Installation

Verify that both Secrets exist in the workload cluster.

```bash
# Verify the client certificate secret exists
kubectl get secret argocd-agent-client-tls -n argocd --context <workload-cluster-context>

# Verify the CA certificate secret exists
kubectl get secret argocd-agent-ca -n argocd --context <workload-cluster-context>
```

### 5.5 Create Agent Namespace on Principal

For managed agents using **namespace-based mapping** (deprecated, the default before v1.0.0), create a namespace on the principal where the agent's Applications will be created and managed:

```bash
kubectl create namespace my-first-agent --context <control-plane-context>
```

!!! tip "Using Destination-Based Mapping?"
    With destination-based mapping, the default, you can skip this step. It routes Applications to agents via `spec.destination.name` and does not require per-agent namespaces. Continue to [Step 5.6](#56-deploy-agent).

### 5.6 Deploy Agent

Replace <release-branch> with the version of the release you wish to use:

```bash
kubectl apply -n argocd \
  -k 'https://github.com/argoproj-labs/argocd-agent/install/kubernetes/agent?ref=<release-branch>' \
  --context <workload-cluster-context>
```

### 5.7 Configure Agent Connection

Update the agent configuration to connect to your principal using mTLS authentication:

```bash
kubectl patch configmap argocd-agent-params -n argocd --context <workload-cluster-context> \
  --patch "{\"data\":{
    \"agent.server.address\":\"<principal-external-ip>\",
    \"agent.server.port\":\"8443\",
    \"agent.mode\":\"managed\",
    \"agent.creds\":\"mtls:any\"
  }}"

# Restart the agent to apply changes
kubectl rollout restart deployment argocd-agent-agent -n argocd --context <workload-cluster-context>
```

## Step 6: Verification

### 6.1 Check Agent Connection

```bash
# Check agent logs
kubectl logs -n argocd deployment/argocd-agent-agent --context <workload-cluster-context>

# Expected output:
# INFO[0001] Starting argocd-agent (agent) v0.1.0 (ns=argocd, mode=managed, auth=mtls)
# INFO[0002] Authentication successful
# INFO[0003] Connected to argocd-agent-principal v0.1.0
```

### 6.2 Verify Principal Recognizes Agent

```bash
# Check principal logs
kubectl logs -n argocd deployment/argocd-agent-principal --context <control-plane-context>

# Expected output:
# INFO[0001] Agent my-first-agent connected successfully
# INFO[0002] Creating a new queue pair for client my-first-agent
```

### 6.3 List Connected Agents

```bash
argocd-agentctl agent list \
  --principal-context <control-plane-context> \
  --principal-namespace argocd
```

### 6.4 Test Application Synchronization (Managed Mode)

Propagate a default AppProject from principal to the agent:

```bash
kubectl patch appproject default -n argocd \
  --context <control-plane-context> --type='merge' \
  --patch='{"spec":{"sourceNamespaces":["*"],"destinations":[{"name":"*","namespace":"*","server":"*"}]}}'
```

Verify the AppProject is synchronized to the agent:

```bash
# Check that the AppProject appears on the workload cluster
kubectl get appprojs -n argocd --context <workload-cluster-context>
```

!!! note
    If you pinned `--destination-based-mapping=false` (or `principal.destination-based-mapping: "false"`), the Application below does not reach the agent. Enable destination-based mapping first, as described in [Configuring Destination-Based Mapping](#configuring-destination-based-mapping).

Create a test application on the principal. `spec.destination.name` selects the agent. An Application in the principal's namespace (`argocd`) is created in the agent's namespace on the workload cluster:

```bash
cat <<EOF | kubectl apply -f - --context <control-plane-context>
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: test-app
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://github.com/argoproj/argocd-example-apps
    targetRevision: HEAD
    path: guestbook
  destination:
    name: my-first-agent
    namespace: guestbook
  syncPolicy:
    syncOptions:
    - CreateNamespace=true
EOF
```

Verify the application is synchronized to the agent:

```bash
# Check that the application exists on the principal
kubectl get applications -n argocd --context <control-plane-context>

# Check that the application appears on the workload cluster
kubectl get applications -n argocd --context <workload-cluster-context>
```

Access the Argo CD UI to see your agent and its applications!

## Configuring Destination-Based Mapping

Destination-based mapping is the default since v1.0.0, so a fresh installation that follows the steps above already uses it and only needs [Enable on Agent](#enable-on-agent) and the principal steps in [Test Application Synchronization](#test-application-synchronization-destination-based-mapping) to test Applications outside the principal's namespace. Follow all the steps below if your installation pinned `--destination-based-mapping=false`, or if you are upgrading from a release before v1.0.0 and want to switch.

### Why Use Destination-Based Mapping?

- Multiple teams can share an agent without needing separate namespaces per team
- Applications can live in any namespace on the principal
- Familiar to users of traditional Argo CD's `destination.name` cluster targeting
- Recommended for ApplicationSets that target multiple agents from a single resource
- Better multi-tenancy support

### Enable on Principal

```bash
kubectl patch configmap argocd-agent-params -n argocd --context <control-plane-context> \
  --patch '{"data":{
    "principal.destination-based-mapping":"true"
  }}'

# Restart the principal to apply changes
kubectl rollout restart deployment argocd-agent-principal -n argocd --context <control-plane-context>
```

### Enable on Agent

The patches below set `agent.allowed-namespaces` and `application.namespaces` to `team-ns` only. If either key already lists namespaces, add `team-ns` to the comma-separated list instead of replacing it, or Applications in the other namespaces stop being reconciled.

```bash
kubectl patch configmap argocd-agent-params -n argocd --context <workload-cluster-context> \
  --patch '{"data":{
    "agent.destination-based-mapping":"true",
    "agent.create-namespace":"true",
    "agent.allowed-namespaces":"team-ns"
  }}'

# Restart the agent to apply changes
kubectl rollout restart deployment argocd-agent-agent -n argocd --context <workload-cluster-context>

# Allow the application controller to reconcile Applications in team-ns
kubectl patch configmap argocd-cmd-params-cm -n argocd --context <workload-cluster-context> \
  --patch '{"data":{"application.namespaces":"team-ns"}}'

# Restart the application controller to apply changes
kubectl rollout restart statefulset argocd-application-controller -n argocd --context <workload-cluster-context>
```

### Test Application Synchronization (Destination-Based Mapping)

With destination-based mapping, Applications can live in any namespace. Before creating the test Application, prepare the namespace and ensure the principal is allowed to operate in it:

```bash
# Create the namespace for the test Application on the control plane
kubectl create namespace team-ns --context <control-plane-context>

# Allow the principal to operate in team-ns (in addition to the agent namespace)
kubectl patch configmap argocd-agent-params -n argocd --context <control-plane-context> \
  --patch '{"data":{
    "principal.allowed-namespaces":"my-first-agent,team-ns"
  }}'

# Restart the principal to apply the updated allowed-namespaces
kubectl rollout restart deployment argocd-agent-principal -n argocd --context <control-plane-context>
```

!!! tip
    The `default` AppProject was already patched with `sourceNamespaces: ["*"]` in [Step 6.4](#64-test-application-synchronization-managed-mode), so it already permits Applications from `team-ns`.

Now create a test application that uses `spec.destination.name` to target the agent:

```bash
cat <<EOF | kubectl apply -f - --context <control-plane-context>
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: test-app-dbm
  namespace: team-ns  # Applications can live in any namespace
spec:
  project: default
  source:
    repoURL: https://github.com/argoproj/argocd-example-apps
    targetRevision: HEAD
    path: guestbook
  destination:
    name: my-first-agent  # Routes to agent by name
    namespace: guestbook
  syncPolicy:
    syncOptions:
    - CreateNamespace=true
EOF
```

Verify the application is synchronized to the agent:

```bash
# Check that the application exists on the principal
kubectl get applications -n team-ns --context <control-plane-context>

# Check that the application appears on the workload cluster (in its original namespace)
kubectl get applications -n team-ns --context <workload-cluster-context>
```

!!! note "Namespace Preservation"
    With destination-based mapping, the Application's namespace from the principal is preserved on the agent side. If your Application is in namespace `team-ns` on the principal, it will also be in namespace `team-ns` on the agent (unlike namespace-based mapping where it's always placed in the agent's configured namespace).

## Next Steps

### Security Hardening
1. **Replace development certificates** with production-grade PKI
2. **Configure proper RBAC** in Argo CD
3. **Set up network policies** to restrict traffic
4. **Enable audit logging** for compliance

### Scaling
1. **Add more agents** using the [Adding Agents guide](../../user-guide/adding-agents.md)
2. **Configure AppProjects** for multi-tenancy
3. **Set up ApplicationSets** for automated app deployment
4. **Implement GitOps workflows** with your Git repositories

### Operations
1. **Monitor agent connectivity** and health
2. **Set up backup procedures** for Argo CD state
3. **Plan certificate rotation** schedules
4. **Configure alerts** for agent disconnections

## Troubleshooting

### Common Issues

**Agent Cannot Connect**:
```bash
# Check network connectivity
kubectl run debug --rm -it --image=busybox --context <workload-cluster-context> \
  -- nc -zv <principal-external-ip> 8443

# Verify certificates
kubectl get secrets -n argocd --context <workload-cluster-context> | grep tls

# Check client certificate
kubectl get secret argocd-agent-client-tls -n argocd --context <workload-cluster-context> -o yaml
```

**Principal Service Not Accessible**:
```bash
# Check service status
kubectl get svc argocd-agent-principal -n argocd --context <control-plane-context>

# For LoadBalancer, check external IP assignment
kubectl describe svc argocd-agent-principal -n argocd --context <control-plane-context>
```

**Applications Not Syncing**:
```bash
# Check principal logs for sync errors
kubectl logs -n argocd deployment/argocd-agent-principal --context <control-plane-context>

# Verify namespace exists on principal (managed mode with namespace-based mapping)
kubectl get namespace my-first-agent --context <control-plane-context>

# Check application controller logs on workload cluster
kubectl logs -n argocd deployment/argocd-application-controller --context <workload-cluster-context>
```

**Certificate Issues**:

If the agent reports a private key in its root CA source, see [Private Key in Agent Root CA](../../configuration/tls-certificates.md#private-key-in-agent-root-ca).

```bash
# Regenerate agent certificate
argocd-agentctl pki issue agent my-first-agent \
  --principal-context <control-plane-context> \
  --agent-context <workload-cluster-context> \
  --agent-namespace argocd \
  --upsert

# Check certificate validity
kubectl get secret argocd-agent-client-tls -n argocd --context <workload-cluster-context> \
  -o jsonpath='{.data.tls\.crt}' | base64 -d | openssl x509 -text -noout
```

**Missing Server Secretkey**:
```bash
# The application status contains:
status:
  conditions:
  - lastTransitionTime: "2025-09-22T16:20:56Z"
    message: 'error getting cluster by name "in-cluster": server.secretkey is missing'
    type: InvalidSpecError
```

```bash
# Create a random server.secretkey
kubectl patch secret argocd-secret -n argocd \
  --context <workload-cluster-context> \
  --patch='{"data":{"server.secretkey":"'$(openssl rand -base64 32 | base64 -w 0)'"}}'
```

## Related Documentation

- [Agent Modes](../../concepts/agent-modes.md) - Understanding autonomous vs managed modes
- [Adding More Agents](../../user-guide/adding-agents.md) - Scale your deployment
- [Application Synchronization — managed agents](../../user-guide/managed-agent/applications-managed-mode.md) - How apps sync between clusters (managed mode)
- [Application Synchronization — autonomous agents](../../user-guide/autonomous-agent/applications-autonomous-mode.md) - How apps sync between clusters (autonomous mode)
- [AppProject synchronization — managed agents](../../user-guide/managed-agent/appprojects-managed-mode.md) - Managing project boundaries (managed mode)
- [AppProject synchronization — autonomous agents](../../user-guide/autonomous-agent/appprojects-autonomous-mode.md) - Managing project boundaries (autonomous mode)
- [Live Resources](../../user-guide/live-resources.md) - Viewing resources across clusters
