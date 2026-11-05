# Adding Agents Declaratively

[Adding New Agents](./adding-agents.md) registers an agent with `argocd-agentctl`. The CLI does not do anything special: it creates ordinary Kubernetes resources. You can create the same resources from manifests instead, for example when the control plane is managed with GitOps or when the CLI has no access to the cluster.

This page describes those resources, with the cluster secret that maps an agent on the principal in most detail.

!!! tip "Looking for automated onboarding?"
    With [agent self-registration (Beta)](./self-registration.md) the principal creates the cluster secret itself when an agent connects for the first time.

## What an Agent Needs

| Resource | Cluster | Imperative command | Declarative equivalent |
|----------|---------|-------------------------|------------------------|
| Cluster secret `cluster-<agent-name>` | Principal | `argocd-agentctl agent create` | [The Cluster Secret](#the-cluster-secret) |
| Namespace `<agent-name>` (namespace-based mapping and autonomous agents only) | Principal | `kubectl create namespace` | [The Agent Namespace](#the-agent-namespace) |
| Secrets `argocd-agent-client-tls` and `argocd-agent-ca` | Agent | `argocd-agentctl pki issue agent` | [The Agent's Own Credentials](#the-agents-own-credentials) |

The one-time setup of the principal (certificate authority, principal and resource proxy certificates, JWT signing key, shared client certificate) is not specific to an agent. [TLS & Certificates](../configuration/tls-certificates.md) describes how to create it with cert-manager or by hand, except for the shared client certificate, which is covered in [The Shared Client Certificate](#the-shared-client-certificate).

## The Cluster Secret

The principal learns about an agent from an Argo CD cluster secret in its own namespace. The same secret tells Argo CD how to reach the agent's cluster through the principal's resource proxy.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: cluster-my-agent
  namespace: argocd
  labels:
    argocd.argoproj.io/secret-type: cluster
    argocd-agent.argoproj-labs.io/agent-name: my-agent
  annotations:
    argocd.argoproj.io/skip-reconcile: "true"
    managed-by: argocd-agent
type: Opaque
stringData:
  name: my-agent
  server: https://argocd-agent-resource-proxy.argocd.svc.cluster.local:9090?agentName=my-agent
  config: |
    {
      "bearerToken": "<resource proxy token for my-agent>",
      "tlsClientConfig": {
        "insecure": false,
        "certData": "<base64-encoded shared client certificate>",
        "keyData": "<base64-encoded shared client key>",
        "caData": "<base64-encoded CA certificate>"
      }
    }
```

| Field | Value | Read by |
|-------|-------|---------|
| `metadata.namespace` | The namespace the principal runs in. The principal does not look at secrets anywhere else. | Principal, Argo CD |
| `metadata.name` | `cluster-<agent-name>`. The mapping does not depend on the name, but self-registration looks the secret up by it, and so do `argocd-agentctl agent inspect`, `reconfigure` and `print-tls`. `agent list` prints the name without the prefix. | Principal (self-registration), CLI |
| Label `argocd.argoproj.io/secret-type` | `cluster`. Marks the secret as an Argo CD cluster. | Principal, Argo CD |
| Label `argocd-agent.argoproj-labs.io/agent-name` | The agent's name. This label is what maps the secret to an agent, see [How an Agent Is Mapped](#how-an-agent-is-mapped). | Principal |
| Annotation `argocd.argoproj.io/skip-reconcile` | `"true"`. Keeps the application controller on the control plane from reconciling Applications that target the agent. Requires Argo CD v3.4 or later, see [Hybrid Architecture](./managed-agent/hybrid-architecture.md#skip-reconcile-annotation). | Argo CD |
| Annotation `managed-by` | `argocd-agent`. `argocd-agentctl validate` only checks cluster secrets that carry it. | CLI |
| `name` | The agent's name. Argo CD resolves `spec.destination.name` against this field, so it must be unique among all cluster secrets. The principal sets it as the destination of the Applications it receives from an autonomous agent. | Argo CD, Principal |
| `server` | The address of the principal's resource proxy as Argo CD reaches it, with the agent's name in the `agentName` query parameter. The host must be one of the names in the resource proxy's server certificate, because Argo CD verifies it. The principal uses the parameter to match AppProject destinations that are given as a server URL, and `argocd-agentctl validate` expects the URL to use `https`. | Argo CD, Principal, CLI |
| `config` | The credentials Argo CD uses for the resource proxy: a token that identifies the agent and a client certificate, see [Resource Proxy Credentials](#resource-proxy-credentials). | Argo CD |

The agent's name has to follow the [agent naming requirements](./adding-agents.md#agent-naming-requirements).

!!! important
    The example uses the fully qualified service name of the resource proxy, which is the name in the certificate issued by the cert-manager and manual procedures in [TLS & Certificates](../configuration/tls-certificates.md). `argocd-agentctl agent create` writes `argocd-agent-resource-proxy:9090` unless `--resource-proxy-server` is given. Use whichever name your resource proxy certificate contains.

### Resource Proxy Credentials

Argo CD connects to the resource proxy with two credentials from `config`:

* `bearerToken` identifies the agent. It is a JWT signed with the principal's JWT signing key, with the agent's name as subject. The resource proxy takes the agent's name from it.
* `tlsClientConfig` holds a client certificate that every cluster secret shares. The resource proxy only accepts connections that present a client certificate signed by the certificate authority it trusts for client certificates, the secret `argocd-agent-ca` in the principal's namespace unless the principal is started with a different `--resource-proxy-ca-secret-name`. Its extended key usage has to allow client authentication: either the certificate has none, or the list includes `client auth`.

`caData` is the certificate of the authority that signed the resource proxy's server certificate. Argo CD uses it to verify the resource proxy.

!!! note "Cluster secrets without a token"
    Cluster secrets created before the shared client certificate have no `bearerToken` and a client certificate of their own, with the agent's name as common name (CN). The resource proxy still accepts them and takes the agent's name from the CN, but this method is deprecated. New cluster secrets should use a token.

#### The Shared Client Certificate

`argocd-agentctl` and [self-registration](./self-registration.md) read the shared client certificate from the secret `argocd-agent-shared-client-tls` in the principal's namespace. With cert-manager, issue it from the CA issuer of [TLS & Certificates](../configuration/tls-certificates.md#using-cert-manager):

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: argocd-agent-shared-client-tls
  namespace: argocd
spec:
  secretName: argocd-agent-shared-client-tls
  issuerRef:
    name: argocd-agent-ca
    kind: Issuer
  commonName: argocd-agent-shared-client
  usages:
  - digital signature
  - key encipherment
  - client auth
```

Without cert-manager, `argocd-agentctl pki issue shared-client` creates the same secret from the CLI's PKI.

#### The Token

The token is a JWT signed with RS512 by the key in the field `jwt.key` of the secret `argocd-agent-jwt` in the principal's namespace. The resource proxy accepts it if these claims are set:

| Claim | Value |
|-------|-------|
| `iss` | `argocd-agent-server` |
| `aud` | `argocd-agent-server-resource-proxy` |
| `sub` | The agent's name |

!!! warning "The token does not expire"
    A resource proxy token has no expiry and the principal keeps no list of issued tokens, so a token stays valid as long as the principal uses the key that signed it. The only way to revoke one is to rotate the JWT signing key, which invalidates the tokens of all agents. Treat the token like a password.

#### Generating the Manifest

The cluster secret holds the token and the shared client certificate, base64-encoded PEM on a single line. This script signs a token with `openssl`, reads the shared client certificate and writes the cluster secret manifest, so you can create the secret YAML without `argocd-agentctl`. It needs read access to the secrets `argocd-agent-jwt` and `argocd-agent-shared-client-tls`:

```bash
AGENT=my-agent
NAMESPACE=argocd
RESOURCE_PROXY=argocd-agent-resource-proxy.${NAMESPACE}.svc.cluster.local:9090

# One request for both values, so a renewal cannot leave a certificate and key that do not match.
{ read -r CERT; read -r KEY; } < <(kubectl get secret argocd-agent-shared-client-tls -n "${NAMESPACE}" -o jsonpath='{.data.tls\.crt}{"\n"}{.data.tls\.key}{"\n"}')
CA=$(kubectl get secret argocd-agent-resource-proxy-tls -n "${NAMESPACE}" -o jsonpath='{.data.ca\.crt}')
CA=${CA:-$(kubectl get secret argocd-agent-ca -n "${NAMESPACE}" -o jsonpath='{.data.tls\.crt}')}
JWT_KEY=$(kubectl get secret argocd-agent-jwt -n "${NAMESPACE}" -o jsonpath='{.data.jwt\.key}')

if [ -z "${CERT}" ] || [ -z "${KEY}" ] || [ -z "${CA}" ] || [ -z "${JWT_KEY}" ]; then
  echo "secret argocd-agent-shared-client-tls is missing tls.crt or tls.key, secret argocd-agent-jwt is missing jwt.key, or no CA was found in argocd-agent-resource-proxy-tls (ca.crt) or argocd-agent-ca (tls.crt)" >&2
  exit 1
fi

b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
NOW=$(date +%s)
HEADER=$(printf '{"alg":"RS512","typ":"JWT"}' | b64url)
CLAIMS=$(printf '{"iss":"argocd-agent-server","aud":["argocd-agent-server-resource-proxy"],"sub":"%s","nbf":%s,"iat":%s}' "${AGENT}" "${NOW}" "${NOW}" | b64url)
SIGNATURE=$(printf '%s' "${HEADER}.${CLAIMS}" | openssl dgst -sha512 -sign <(printf '%s' "${JWT_KEY}" | openssl base64 -d -A) | b64url)
if [ -z "${SIGNATURE}" ]; then
  echo "could not sign the token with the key in argocd-agent-jwt" >&2
  exit 1
fi
TOKEN="${HEADER}.${CLAIMS}.${SIGNATURE}"

# The manifest holds a private key and the token, so keep it readable by its owner only.
touch "cluster-${AGENT}.yaml"
chmod 600 "cluster-${AGENT}.yaml"

cat > "cluster-${AGENT}.yaml" <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: cluster-${AGENT}
  namespace: ${NAMESPACE}
  labels:
    argocd.argoproj.io/secret-type: cluster
    argocd-agent.argoproj-labs.io/agent-name: "${AGENT}"
  annotations:
    argocd.argoproj.io/skip-reconcile: "true"
    managed-by: argocd-agent
type: Opaque
stringData:
  name: "${AGENT}"
  server: https://${RESOURCE_PROXY}?agentName=${AGENT}
  config: |
    {
      "bearerToken": "${TOKEN}",
      "tlsClientConfig": {
        "insecure": false,
        "certData": "${CERT}",
        "keyData": "${KEY}",
        "caData": "${CA}"
      }
    }
EOF
```

The example takes `caData` from the `ca.crt` of the secret `argocd-agent-resource-proxy-tls`, which is the authority that signed the resource proxy's server certificate. Certificates made with `argocd-agentctl pki issue` or by hand have no `ca.crt`, so the example falls back to `tls.crt` of the secret `argocd-agent-ca`, the authority that signs the certificates in that guide. If a different authority signed your server certificate, set `caData` to its certificate instead. When the script falls back to `argocd-agent-ca`, keep in mind that this secret also holds the CA's private key, and anyone who can read it can issue certificates for any agent. If the account that runs the script should not have that access, set `CA` from a copy of the CA certificate instead.

cert-manager only fills `ca.crt` for issuers that expose their certificate authority, such as the CA issuer used in that guide. With certificate files created by hand, encode them first, for example with `base64 < client.crt | tr -d '\n'`.

cert-manager renews the shared client certificate in the secret `argocd-agent-shared-client-tls` before it expires, but it does not update the cluster secrets built from it, which keep the copy of the old certificate. Once that certificate expires, the resource proxy rejects the connections from Argo CD for every agent. Repeat the steps above for each agent after a renewal and apply the new manifests, or let the tool that manages the cluster secrets do it. The token does not depend on the certificate and can be kept.

!!! warning "The secret contains a private key and a token"
    Do not commit the generated manifest to Git as it is. Store it with the secret management tool you already use for Argo CD cluster secrets, such as Sealed Secrets or External Secrets.

If you only want to avoid the PKI managed by `argocd-agentctl`, the CLI can also build the cluster secret from certificates you provide. `argocd-agentctl agent create <agent-name> --tls-from-secret <secret> --ca-from-secret <secret> --resource-proxy-server argocd-agent-resource-proxy.argocd.svc.cluster.local:9090` reads `tls.crt`, `tls.key` and `ca.crt` from existing secrets instead of `argocd-agent-shared-client-tls`, and signs the token with the key in `argocd-agent-jwt`. Without `--resource-proxy-server` the CLI writes `argocd-agent-resource-proxy:9090`, a name that the resource proxy certificates in [TLS & Certificates](../configuration/tls-certificates.md) do not contain, so Argo CD would fail to verify them. Use a host that is in your resource proxy certificate.

### How an Agent Is Mapped

The principal maps a cluster secret to an agent by the value of the `argocd-agent.argoproj-labs.io/agent-name` label. It watches the cluster secrets in its namespace, so a new secret takes effect without a restart.

Which agent an Application is sent to depends on the [mapping mode](./managed-agent/agent-mapping.md):

* With **destination-based mapping**, it is the agent named in `spec.destination.name`. This is why the `name` field and the label carry the same value.
* With **namespace-based mapping**, it is the agent whose name equals the Application's namespace on the principal.

In both modes the agent must have a cluster secret. Without one, the principal does not send Applications to a managed agent and logs:

```text
Application is targeting an invalid agent, skipping creation
```

Applications coming from an autonomous agent are rejected as well, with the error `cluster mapping not found for agent <name>`.

A few rules follow from the way the mapping is kept:

* One agent maps to one cluster secret. Do not create a second secret with the label of an agent that is already mapped. The principal logs `Agent <name> is already mapped to cluster <cluster>` and ignores the new secret at first, but a later change to either secret, or the removal of either one, can replace or remove the agent's mapping. If it happens, remove the duplicate and restart the principal.
* Do not rename an agent by changing the label of its secret. The principal refuses the change if the new name is already mapped, and otherwise neither cleans up the old agent nor resynchronizes the new one. Delete the secret and create a new one instead.
* When the secret is deleted, the principal disconnects the agent and discards its state.

## The Agent Namespace

With namespace-based mapping, the Applications of a managed agent live in a namespace named after the agent on the principal's cluster. Autonomous agents use such a namespace in both mapping modes: the principal writes the Applications it receives from the agent into it.

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: my-agent
```

The namespace also has to be allowed on the principal and in Argo CD. [Namespaces](../configuration/namespaces.md) describes both settings and how the principal can create the namespaces of autonomous agents itself.

Managed agents with destination-based mapping do not need a namespace per agent.

## The Agent's Own Credentials

The agent authenticates to the principal with a client certificate of its own, stored on the agent's cluster. It is a different certificate from the shared client certificate in the cluster secret.

| Secret | Namespace | Keys | Content |
|--------|-----------|------|---------|
| `argocd-agent-client-tls` | The agent's namespace | `tls.crt`, `tls.key` | Client certificate with the agent's name as CN, signed by the principal's certificate authority |
| `argocd-agent-ca` | The agent's namespace | `ca.crt` or `tls.crt` | Certificate of the authority that signed the principal's server certificate, without the private key. The agent uses it to verify the principal and reads every key of the secret as a certificate, so the secret must not contain a private key. In [TLS & Certificates](../configuration/tls-certificates.md) the same authority also signs the client certificates, but if your server certificate comes from a different authority, use that one here |

[TLS & Certificates](../configuration/tls-certificates.md) shows how to issue both with [cert-manager](../configuration/tls-certificates.md#using-cert-manager) or [by hand](../configuration/tls-certificates.md#manual-certificate-management). With cert-manager, the agent's certificate is renewed in the secret `<cluster-name>-agent` on the principal cluster, not in the copy on the agent cluster. Copy it to `argocd-agent-client-tls` again after each renewal, before the old certificate expires. The agent itself is deployed as described in [Adding New Agents](./adding-agents.md#step-5-deploy-agent-to-workload-cluster). The default agent configuration uses userpass, so set `agent.creds` to `mtls:^CN=(.+)$` and restart the agent, as shown in [Step 6](./adding-agents.md#step-6-configuration).

## Verification

The CLI reads the same resources, so it can be used to check agents that were created from manifests:

```bash
# The agent is listed
argocd-agentctl agent list --principal-context <control-plane-context>

# The cluster secret can be parsed
argocd-agentctl agent inspect my-agent --principal-context <control-plane-context>

# Runs all checks of the principal installation. Among them: the cluster secrets
# have an https server, the agentName parameter and the skip-reconcile annotation
argocd-agentctl validate principal \
  --principal-context <control-plane-context> \
  --principal-namespace argocd
```

`agent inspect` expects a single certificate in the cluster secret. If the client certificate was issued by an intermediate CA, `certData` has to carry the chain and the principal accepts it, but `agent inspect` reports it as invalid.

Once the agent is connected, the cluster shows a successful connection status in Argo CD. That status only means the agent opened its event stream. It does not show that the resource proxy accepts the token and the client certificate in the cluster secret. To check that too, open the logs of a workload pod on the agent's cluster in the Argo CD UI, which goes through the resource proxy. This needs the setup described in [Live Resources](./live-resources.md): the Argo CD server has to use the [Redis proxy](./live-resources.md#configure-argo-cd-to-use-redis-proxy), and the agent only reads what its [RBAC](./live-resources.md#rbac-requirements) allows. With the default agent permissions the logs fail with a permission error even when the credentials are right. The principal log tells the two cases apart: it logs `Successfully authenticated via bearer token` when it accepts the token, and `Authentication failed` when it does not.

## Related Documentation

* [Adding New Agents](./adding-agents.md)
* [Agent self-registration (Beta)](./self-registration.md)
* [Agent Mapping Modes](./managed-agent/agent-mapping.md)
* [TLS & Certificates](../configuration/tls-certificates.md)
* [Namespaces](../configuration/namespaces.md)
