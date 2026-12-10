# argocd-agentctl

This document will explain how to use argocd-agentctl to assist in management of argocd-agent components.

## Available Commands

These are the available commands for argocd-agentctl. Some commands have subcommands, which are detailed in the sections below.

`agent` - Inspect and manage agent configuration

`validate` - (formerly `check-config`): Validate principal and agent configurations by running a series of tests

`config` - Operations related to config file for argocd-agentctl

`ha` - Manage principal HA state (status, promote, demote)

`jwt` - Inspect and manage JWT signing keys

`blocklist` - Manage the TLS certificate blocklist

`pki` - Inspect and manage the principal's PKI **(NOT FOR PRODUCTION USE)**

## Global Flags

The tool supports the following global flags for specifying which principal or agent cluster to target.
They are as follows:

```
--config string                The path to the local config file to use (default "$HOME/.config/argocd-agent/ctl.conf")

--agent string                 The symbolic name of an agent in the config file
--agent-context string         The Kubernetes context of the agent
--agent-namespace string       The Kubernetes namespace the agent is installed in (default "argocd")

--principal string             The symbolic name of a principal in the config file
--principal-context string     The Kubernetes context of the principal
--principal-namespace string   The Kubernetes namespace the principal is installed in (default "argocd")
```

Below is the priority of flags for both the agent and principal:

**Agent:**

(Highest Priority)

1. `--agent-context` and  `--agent-namespace` flags
2. `--agent` flag
3. Current context selected in kubeconfig in `argocd` namespace (no flags or default provided)

(Lowest Priority)

**Principal:**

(Highest Priority)

1. `--principal-context` and  `--principal-namespace` flags
2. `--principal` flag
3. Default Principal in Config
4. Current context selected in kubeconfig in `argocd` namespace (no flags or default provided)

(Lowest Priority)

## Local Configuration

argocd-agentctl supports a local configuration file to enhance ease of use.
This file lets you refer to principals/agents by a symbolic name when calling the command line,
stopping you from needing to provide the `--principal/agent-context` and `--principal/agent-namespace` flags.

The format for the config is below. You can either copy and paste this to the default path at `$HOME/.config/argocd-agent/ctl.conf`
or use the `config create` command to generate a config file from your kubeconfig.

It also supports setting a default principal that will be selected when you do not provide any flags.

Below is the format of the config file.

```
contexts:
    principals:
        hub:
            kube-context: hub-context
            namespace: argocd
    agents:
        spoke-a:
            kube-context: spokea-context
            namespace: argocd
        spoke-b:
            kube-context: spokeb-context
            namespace: argocd
default-principal: hub
```

## `agent` Command

Inspect and manage agent configuration

**Subcommands:**

`create` - Create a new agent configuration

New cluster Secrets configure Argo CD to use a shared TLS client certificate and a per-agent JWT for resource-proxy access.

Generating a separate TLS client certificate for each agent's resource-proxy access is **deprecated**. For existing cluster Secrets that use this method, the resource proxy still identifies the agent by the certificate's common name.

By default, the CLI reads the signing key from the `argocd-agent-jwt` Secret in the principal namespace. To sign locally, pass `--jwt-key /path/to/jwt.key` with the running principal's PEM-encoded PKCS#8 RSA private key.

By default, `agent create` reads the shared client certificate and key from `argocd-agent-shared-client-tls` in the principal namespace. If that Secret has no `ca.crt`, the CLI reads `tls.crt` from `argocd-agent-ca`. To use other Secrets, pass `--tls-from-secret` and `--ca-from-secret` together. The TLS Secret must contain `tls.crt` and `tls.key`, and the CA Secret must contain `ca.crt`. References accept `name` or `namespace/name`. Both flags can point to the same Secret if it contains all three keys.

Run `pki issue shared-client` once if the default shared client Secret is missing.

```bash
argocd-agentctl pki issue shared-client \
  --principal-context "$PRINCIPAL_CONTEXT" --principal-namespace "$PRINCIPAL_NAMESPACE"

argocd-agentctl agent create my-agent \
  --principal-context "$PRINCIPAL_CONTEXT" --principal-namespace "$PRINCIPAL_NAMESPACE"
```

Set `--resource-proxy-server` if your proxy uses a different address from the default `argocd-agent-resource-proxy:9090`. The proxy address must match a SAN in the proxy's server certificate.

`inspect` - Inspect agent configuration

`list` - List configured agents

`print-tls` - Print a TLS asset of an agent to stdout (`cert`, `key`, or `ca`)

`reconfigure` - Reconfigures an agent's properties

  - `--days`: Client certificate validity in days when using `--reissue-client-cert` (default: 180). Must not exceed the signing CA's remaining validity.
  - `--reissue-token` replaces an existing resource proxy bearer token. It reads the signing key from the `argocd-agent-jwt` Secret by default and accepts the same `--jwt-key` option as `agent create`. The previous token remains valid while the principal accepts its signing key.

## `check-config` Command

Validate principal and agent configurations

**Subcommands:**

`agent` - Validate agent configuration (and principal cross-checks)

`principal` - Validate principal configuration

## `config` Command

Operations related to config file for argocd-agentctl

`add` - Add new entries to the local config file

`create` - Creates and populates a local user config file for Argo CD Agent by parsing the kubernetes config file

`delete` - Delete entries from the local config file

`edit` - Edit entries in the local config file

`list` - List components in the config

## `jwt` Command

The jwt command provides functions to create, inspect and manage JWT signing keys for argocd-agent
principal. JWT signing keys are used by the principal to sign authentication tokens for agents.

**Subcommands:**

`create-key` - Create a JWT signing key and store it in a Kubernetes secret

`delete-key` - Delete the JWT signing key secret

`inspect-key` - Inspect the JWT signing key

## `blocklist` Command

Manage the TLS certificate blocklist for the principal. Agents whose certificate
fingerprints appear in the blocklist are immediately disconnected and prevented
from reconnecting. See [TLS Certificate Blocklist](../operations/blocklist.md) for
full details.

**Subcommands:**

`add <fingerprint>` - Add a certificate fingerprint to the blocklist

`remove <fingerprint>` - Remove a certificate fingerprint from the blocklist

`list` - List all fingerprints currently in the blocklist

## `ha` Command

Manage the principal's HA state. See [HA Failover Operations](../operations/ha-failover.md) for procedures.

**Subcommands:**

`status` - Show current HA state

`promote` - Transition to ACTIVE

  - `--force`: Skip safety check (replication stream still active)

`demote` - Transition ACTIVE to REPLICATING

  - `--force`: Skip confirmation prompt

**Connection Flags (all subcommands):**

| Flag | Description |
|------|-------------|
| `--address` | Direct address of the admin endpoint (`host:port`) |
| `--tls-cert` | Path to client certificate file (required for mTLS) |
| `--tls-key` | Path to client private key file (required for mTLS) |
| `--tls-ca` | Path to CA certificate for verifying the server (required for mTLS) |

**Example:**

```bash
argocd-agentctl ha status \
  --address principal:8405 \
  --tls-cert=admin.crt \
  --tls-key=admin.key \
  --tls-ca=ca.crt
```

## `pki` Command **(NOT FOR PRODUCTION USE)**

The pki command provides functions to inspect and manage a public key infrastructure
(PKI) for argocd-agent. Its whole purpose is to get you started without having
to go through hoops with a real CA.

DO NOT USE THE PKI OR THE CERTIFICATES ISSUED BY IT FOR ANY SERIOUS PURPOSE.
DO NOT EVEN THINK ABOUT USING THEM SOMEWHERE IN A PRODUCTION ENVIRONMENT,
OR TO PROTECT ANY KIND OF DATA.

`delete` - Delete the configured PKI

`dump` - Print PKI's CA data in PEM format to stdout. Use `--cert` to export only the public CA certificate for an agent.

`init` - NON-PROD!! Initialize the PKI for use with argocd-agent

  - `--days`: Certificate validity in days (default: 3650, ~10 years)

`inspect` - NON-PROD!! Inspect the configured PKI

`issue` - NON-PROD!! Issue TLS certificates signed by the PKI's CA

  Subcommands: `principal`, `resource-proxy`, `agent <name>`, `ha-admin`

  `issue agent <name>` creates the agent's client certificate and private key in `argocd-agent-client-tls` and copies the public CA certificate to `argocd-agent-ca` on the workload cluster.

  - `--days`: Certificate validity in days (default: 180, ~6 months). For leaf certificates, must not exceed the signing CA's remaining validity.
  - `ha-admin` specific flags:
    - `--name`: Common name for the admin certificate (default: `ha-admin`)
    - `--upsert`: Update an existing certificate if it exists

`propagate` - NON-PROD!! Copy the public CA certificate to the agent's `argocd-agent-ca` Secret
