# Getting started

!!! note
    argocd-agent setup involves several components including certificate management, Argo CD configuration, and principal/agent deployment. This guide walks you through each step. As the project progresses and hopefully gains more contributors, we will come up with means to smoothen both, the initial installation and day 2 operations.

## Preface

Installing and getting *argocd-agent* running involves a few things right now. A broad overview of the tasks at hand:

* Creating and maintaining a TLS certificate authority (CA) on your cluster. You can also use an existing CA, if you have one.
* Installation and configuration of parts of Argo CD on the central [control plane cluster](../concepts/components-terminology.md#control-plane-cluster), as well as on each [workload cluster](../concepts/components-terminology.md#workload-cluster)
* Installation and configuration of *argocd-agent*'s [principal](../concepts/components-terminology.md#principal) component on the control plane cluster
* Installation and configuration of *argocd-agent*'s [agent](../concepts/components-terminology.md#agent) component on each workload cluster
* Issuing TLS server certificates for the principal
* Issuing TLS client certificates for each agent

Some or all of these tasks may already be automated, depending on which platform(s) you will be working with.

## Choosing the proper name for each agent

Each agent must have a unique name assigned to it, which will stay the same over the agent's span of life.

When choosing a name, consider the following:

* Naming rules for an agent are equal to [naming rules for Kubernetes namespaces](https://kubernetes.io/docs/concepts/overview/working-with-objects/names/#dns-label-names), and must follow the [DNS label standard](https://kubernetes.io/docs/concepts/overview/working-with-objects/names/#dns-label-names).
* The name of an agent should clearly identify the agent, and the cluster it is running on. The name of an agent will be visible as the destination cluster in Argo CD.
* The name of an agent must be unique among all clusters known to Argo CD. In particular, it must not be the same as the name of a cluster that is already registered in Argo CD (for example, a regular cluster secret for the cluster the agent runs on), otherwise Argo CD is unable to resolve `spec.destination.name` and reports `there are 2 clusters with the same name`. A suffix such as `-agent` can be used to tell the two apart (e.g. `my-cluster-agent`).
* With namespace-based mapping (deprecated, the default before v1.0.0), a namespace with the same name as the agent will be created on the control plane cluster. These namespaces must be accessible by the Argo CD API server on the control plane through apps-in-any-namespace configuration. With destination-based mapping, per-agent namespaces are not required.
* The name of the agent must be part of its TLS client certificate's subject

## Choosing the right operational mode for each agent

As described in the chapter about [operational modes of agents](../concepts/agent-modes.md), each agent can operate in one of several modes. Each mode comes with its own pros and cons, and you want to consider the right mode for each agent.

It's perfectly fine to run a mixed-mode scenario, where some of the agents run in one mode while other agents run in different modes.

If in doubt, it's recommended to start using the [managed mode](../user-guide/managed-agent/index.md) for your agents.

## Choosing the agent mapping mode

In addition to the operational mode, you must choose how Applications are routed to managed agents. argocd-agent supports two [mapping modes](../user-guide/managed-agent/agent-mapping.md):

* **Namespace-based mapping** (deprecated, the default before v1.0.0): Each agent has a dedicated namespace on the control plane. Applications placed in that namespace are routed to the agent. Simple to set up but limited multi-tenancy.

* **Destination-based mapping**: Applications use `spec.destination.name` to specify the target agent, regardless of their namespace. Provides better multi-tenancy support and matches traditional Argo CD's routing model.

If you are migrating from a traditional multi-cluster Argo CD setup, destination-based mapping provides the most familiar experience since it uses the same `spec.destination.name` field.

See [Agent Mapping Modes](../user-guide/managed-agent/agent-mapping.md) for a detailed comparison.

## Argo CD Component Placement

The *argocd-agent* architecture requires specific Argo CD components to be deployed on different clusters. Understanding this placement is crucial for a successful setup.

### Control Plane Cluster Components

The control plane cluster hosts the centralized Argo CD components that provide the unified interface and management capabilities:

| Component | Purpose | Required |
|-----------|---------|----------|
| **argocd-server** | Web UI and API server | ✅ Yes |
| **argocd-repo-server** | Git repository access and manifest generation | ✅ Yes |
| **argocd-redis** | Caching and session storage | ✅ Yes |
| **argocd-dex-server** | SSO and authentication (optional) | ⚠️ Optional |
| **argocd-application-controller** | Application reconciliation | ❌ **Not in the default setup** |
| **argocd-applicationset-controller** | ApplicationSet management | ❌ **Out of scope** |

!!! warning "Application Controller on Control Plane"
    In the default setup described in this guide, the Argo CD application controller is **not** deployed on the control plane cluster. Applications for agents are reconciled by the application controller on the workload clusters, where it can directly access and manage Kubernetes resources. Running an additional application controller on the control plane would otherwise conflict with the agents.

    If you need an application controller on the control plane cluster, for example to use app-of-apps with managed agents or to run argocd-agent alongside an existing Argo CD installation, see the [Hybrid Architecture](../user-guide/managed-agent/hybrid-architecture.md) guide, which assumes an existing Argo CD installation (including an application controller) on the control plane cluster. It describes the isolation mechanisms (label selectors and the `skip-reconcile` annotation, which requires Argo CD v3.4+) needed to keep the two from conflicting.

### Workload Cluster Components

Each workload cluster runs the components responsible for actual application deployment and resource management:

| Component | Purpose | Required |
|-----------|---------|----------|
| **argocd-application-controller** | Reconciles applications and manages resources | ✅ Yes |
| **argocd-repo-server** | Local Git repository access for the controller | ✅ Yes |
| **argocd-redis** | Local caching for the application controller | ✅ Yes |
| **argocd-server** | Web UI and API (runs on control plane) | ❌ No |
| **argocd-dex-server** | Authentication (handled by control plane) | ❌ No |
| **argocd-applicationset-controller** | ApplicationSet processing | ⚠️ Mode-dependent |

!!! note "ApplicationSet Controller Placement"
    - **Managed mode**: ApplicationSet controller is **not deployed** on workload clusters, as ApplicationSets are managed centrally
    - **Autonomous mode**: ApplicationSet controller **may be deployed** if agents need to create their own ApplicationSets

### Component Communication Flow

```
Control Plane Cluster                    Workload Cluster
┌─────────────────────┐                 ┌─────────────────────┐
│                     │                 │                     │
│ ┌─────────────────┐ │                 │ ┌─────────────────┐ │
│ │   argocd-server │ │◄────────────────┤ │     Agent       │ │
│ │                 │ │  Resource Proxy │ │                 │ │
│ └─────────────────┘ │                 │ └─────────────────┘ │
│                     │                 │         │           │
│ ┌─────────────────┐ │                 │         ▼           │
│ │   Principal     │ │◄────────────────┤ ┌─────────────────┐ │
│ │                 │ │   gRPC/mTLS     │ │ App Controller  │ │
│ └─────────────────┘ │                 │ │                 │ │
│                     │                 │ └─────────────────┘ │
└─────────────────────┘                 └─────────────────────┘
```

The control plane components provide centralized management, while workload cluster components handle the actual deployment and reconciliation of applications in their respective environments.

## Requirements

### Clusters

You will need admin-level access to at least two Kubernetes clusters: One cluster for hosting the [control plane components](../concepts/components-terminology.md#control-plane-cluster), and one or more clusters to host the [workload cluster components](../concepts/components-terminology.md#workload-cluster).

You must be able to expose certain services on the control plane cluster, such as the principal's gRPC service, to be reachable by components on the workload cluster.

!!!hint
    You can use the awesome [vcluster](https://github.com/loft-sh/vcluster) project to partition an existing cluster (such as a microk8s running on your laptop) into multiple, fully isolated clusters. We do this with our official development and end-to-end testing environments, too!

### PKI

With static mTLS, the agent uses a public CA bundle to verify the principal's server certificate. The principal uses its own trust bundle to verify each agent's client certificate. Distribute only the public CA certificates to workload clusters and provision each agent's client certificate and private key separately. See [TLS & Certificates](../configuration/tls-certificates.md) for setup instructions.

If you already have a PKI, you can use it to issue client certificates for your agents and configure the principal to recognize their identities. See [mTLS certificate requirements](../configuration/authentication.md#certificate-requirements).

For testing purposes, we deliver a CLI tool ("*argocd-agentctl*") that can setup a bare-bones PKI for you, and makes it easy to issue the correct certificates to the right places. This tool is highly experimental, and it should **under no circumstances** be used for production purposes.
