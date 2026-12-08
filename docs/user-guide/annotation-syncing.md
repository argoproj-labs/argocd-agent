# Application annotation syncing

Not every annotation on an Argo CD `Application` should travel between the
principal and an agent. Some describe state the source of truth owns, some are
argocd-agent's own bookkeeping, and some are meaningless outside the cluster
they were set on. argocd-agent classifies each annotation and applies the
behaviour that class requires.

## The three behaviours

### Source of truth to peer

The peer's copy of the annotation is wholly owned by the source of truth: the
**principal** for a managed agent, the **agent** for an autonomous one.

- Added or updated on the source of truth: added or updated on the peer.
- Deleted on the source of truth: deleted on the peer.
- Changed directly on the peer: reverted.

These annotations follow it:

| Annotation | Purpose |
|---|---|
| `notice.argocd.argoproj.io/*` | User-visible notices on an Application |
| `argocd.argoproj.io/manifest-generate-paths` | Narrows which repository paths trigger manifest generation |
| `argocd.argoproj.io/skip-reconcile` | Tells the application controller to skip the Application |

### Ignored

Any annotation argocd-agent does not recognise is left alone:

- It is **not** transferred to the peer, nor included in anything the peer
  receives.
- It is **never** reverted. An annotation you set on an agent's Application
  stays exactly as you set it, and survives unrelated updates from the
  principal.

This is what lets another controller — or you, by hand — annotate an
Application on either side without argocd-agent fighting it.

These Argo CD annotations are ignored deliberately, because they are only
meaningful on a *child* Application inside an app-of-apps, and argocd-agent
never transfers a parent app-of-apps between control planes:

- `argocd.argoproj.io/compare-options`
- `argocd.argoproj.io/hook`
- `argocd.argoproj.io/hook-delete-policy`
- `argocd.argoproj.io/sync-options`
- `argocd.argoproj.io/sync-wave`
- `argocd.argoproj.io/ignore-resource-updates`

### Preserved

A preserved annotation is carried over rather than mirrored: it is taken from
the peer when the peer has it, and is otherwise kept as it is. The generic
merge never deletes one. Two kinds of annotation behave this way.

**Bookkeeping a controller writes** — `argocd.argoproj.io/source-uid`,
`argocd.argoproj.io/principal-uid`, `argocd.argoproj.io/namespace-remapped`
and everything under `argocd-agent.argoproj.io/` are argocd-agent's own, and
identify the resource and drive synchronization;
`notified.notifications.argoproj.io` belongs to Argo CD's notifications
engine, which stores delivery state on the principal's copy. You do not set
any of them.

**Policy overrides you do set**, each narrowing a global agent flag to a
single Application:

| Annotation | Set it on | Overrides |
|---|---|---|
| [`argocd.argoproj.io/source-uid-mismatch-policy`](../configuration/reference/agent.md#source-uid-mismatch-policy) | the principal's copy | `--source-uid-mismatch-policy` |
| [`argocd.argoproj.io/adoption-policy`](../configuration/reference/agent.md#application-adoption) | the agent's copy | `--adoption-policy` |

Being preserved is what makes each work. The mismatch policy is read from the
Application the agent receives, so it has to travel from the principal
untouched. The adoption policy is read from the Application already on the
agent, so it has to survive updates arriving from the principal.

Set each one on the side the table names, and on that side only. Surviving an
update means not being deleted by one: a preserved annotation is still taken
from the incoming copy whenever that copy carries the key. So an adoption
policy on the principal's Application overrides the agent's rather than
deferring to it, and the two disagreeing is resolved in the principal's
favour on its next update.

## The refresh annotation

A refresh is a one-shot *request* rather than state: something sets it, the
Argo CD application controller acts on it, and then removes it. Argo CD writes
two annotations for a single request, and argocd-agent special-cases both, in
both directions and in both agent modes:

- `argocd.argoproj.io/refresh`
- `argocd.argoproj.io/refresh-timestamp`

The behaviour is:

- The agent's application controller is what performs a refresh, in either
  mode. The control plane runs none for the Applications it hands to an
  agent — and in a [hybrid](./managed-agent/hybrid-architecture.md) setup the
  one it does run is kept off them by `skip-reconcile`.
- Request a refresh on the principal's copy and it travels down for the agent
  to carry out. One case does not: a principal-side update that also
  terminates a running sync travels as a termination event, which the agent
  handles by setting the operation's phase and nothing else. The annotations
  ride along on the event, but no part of that path applies them, so a refresh
  requested in the same update has to be requested again afterwards.
- Request one on the agent's copy and its own controller performs it without
  waiting on anything. The request travels up as well, but the principal does
  not reliably show it: a controller that consumes the request before the
  event carrying it has been sent leaves one event where there were two, and
  that one no longer carries the annotation. Nothing is lost by this — the
  refresh has already happened — and the two sides do not end up disagreeing.
- The controller removes the annotations once it has refreshed, and that
  removal propagates back, so neither side is left with a stale request.

They cannot be added to the allow list, because argocd-agent manages their
lifecycle itself.

## Allowing additional annotations

To make annotations belonging to another controller travel — the usual case is
[argocd-image-updater](https://github.com/argoproj-labs/argocd-image-updater) —
add them to the allow list. Allow-listed keys then follow the standard source of
truth to peer behaviour above.

The list has to be set on **both** the principal and the agent. The value is a
comma-separated list of glob patterns.

!!! warning "Keep the two sides identical"
    The principal and each agent evaluate their own copy of the allow list.
    argocd-agent does not reconcile the two for you, and while they disagree a
    value can be **lost**, not merely left untransferred: a side that mirrors
    the key treats its absence from an incoming payload as a deletion and
    removes the copy it holds. Mismatched lists also make every resync report a
    difference for the Applications that carry the annotation, so the source of
    truth re-sends them on each cycle.

    Change the list on both sides together. That narrows the window but does
    not close it, and the two directions close it differently. An event an
    agent has queued was rendered under the list in force when it was built
    and is not redrawn, so it arrives after the change and is merged under the
    new list. The principal instead filters each event as it goes on the wire,
    on every send and every retry, so narrowing its list drops the key from an
    event already queued or still awaiting an acknowledgement — and the agent
    reads that absence as a deletion. A lost value comes
    back on the next update the source of truth makes to that Application, or
    on the resync an agent runs once at startup. Reconnecting does not repeat
    that resync, so an Application nothing else touches stays short of the
    value until the agent is restarted.

### With Helm

Set the chart value. Each chart writes the key into the params ConfigMap it
also tells its component to watch.

On the principal:

```yaml
principal:
  application:
    annotationsAllowList: "argocd-image-updater.argoproj.io/*"
```

On each agent:

```yaml
applicationAnnotationsAllowList: "argocd-image-updater.argoproj.io/*"
```

### With the plain manifests

Edit the `argocd-agent-params` ConfigMap directly. That name belongs to the
plain manifests: a Helm release names the ConfigMap after itself and points
its component at that name through `ARGOCD_AGENT_PARAMS_CONFIGMAP` /
`ARGOCD_PRINCIPAL_PARAMS_CONFIGMAP`, so creating an `argocd-agent-params`
alongside a Helm install has no effect.

With the default values that name is `<release>-agent-helm-params` for an
agent and `<release>-argocd-agent-principal-params` for the principal. Take
both as examples rather than as rules: `fullnameOverride` replaces the stem,
a release name that already contains the chart name is not prefixed with it
twice — the release `argocd-agent-principal` gives
`argocd-agent-principal-params` — and anything past 63 characters is
truncated and hashed. Confirm yours with
`kubectl get cm -n argocd | grep params`.

On the principal:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-agent-params
data:
  principal.application.annotations.allow-list: "argocd-image-updater.argoproj.io/*"
```

On each agent:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-agent-params
data:
  agent.application.annotations.allow-list: "argocd-image-updater.argoproj.io/*"
```

### With flags and environment variables

`--application-annotations-allow-list`,
`ARGOCD_PRINCIPAL_APPLICATION_ANNOTATIONS_ALLOW_LIST` and
`ARGOCD_AGENT_APPLICATION_ANNOTATIONS_ALLOW_LIST` set the same list, but are
read only at startup, and the ConfigMap overrides them whenever the key is
present — which is also what makes an empty value useful, as the only way to
switch off a flag-configured list without a restart.

!!! warning "Delete the ConfigMap key if you configure the list by flag"
    What counts is whether the key is **present**, not what it holds, and the
    manifests under `install/kubernetes` ship it present and empty. A component
    started with the flag therefore has its list cleared as soon as its informer
    first reads that ConfigMap, at startup, without anyone editing anything.
    Remove the key to let the flag decide, or configure the list in the
    ConfigMap instead.

### When a change takes effect

Editing the ConfigMap key takes effect without restarting the component, but
it only governs what argocd-agent does from that point on. It does not reach
back over the Applications already synced, and the edit itself pushes nothing:

- An annotation the new pattern allows, already on the source of truth but not
  on the peer, is copied across the next time the source of truth updates that
  Application. Restarting the agent also transfers it, because the resync the
  agent runs once on startup compares mirrored annotations alongside the spec.
- Drift in an allow-listed annotation is likewise not reverted until that same
  next update, and that covers the keys the list already held as much as the
  one just added. The snapshot argocd-agent compares against was taken under
  the previous list, so it has no record of a newly allowed key, and treating
  that absence as a deletion would destroy the value. Rather than guess which
  of its keys are still trustworthy, argocd-agent falls back to the built-in
  classes for that whole snapshot, which leaves every allow-listed annotation
  alone until a new snapshot replaces it.

Spec drift, and drift in the built-in mirrored annotations, is corrected as
usual throughout.

### Patterns that are rejected

Unrecognised annotations are exactly what the allow list is for, so any of them
may be listed. What a pattern may **not** capture is:

- the [preserved](#preserved) annotations, including
  `argocd.argoproj.io/source-uid`, everything under `argocd-agent.argoproj.io/`,
  the two policy overrides and the refresh annotations — these already reach the
  side that reads them, and mirroring them instead would let a peer overwrite
  identity or control state, or revert a policy you set locally
- `argocd.argoproj.io/tracking-id` and `argocd.argoproj.io/installation-id`,
  which Argo CD reads together to decide which instance owns a resource
- `kubectl.kubernetes.io/last-applied-configuration`, which embeds a copy of
  the object including its original namespace
- the six app-of-apps annotations listed under
  [Ignored](#ignored), which are meaningless on the peer by definition

An entry that is not valid glob syntax, such as `example.com/[`, is rejected
on the same terms.

A rejected pattern is logged and skipped; the rest of the list still applies,
and the component keeps running, so a typo cannot take it down.

A broad pattern such as `argocd.argoproj.io/*` or `*` is therefore rejected
outright, because it would capture `argocd.argoproj.io/source-uid` among
others. List the specific prefixes you need instead.

Do not read the absence of a warning as approval, though. The check matches
each reserved key literally and rejects anything that *begins* with
`argocd-agent.argoproj.io/`, so a pattern reaching those keys only through a
wildcard — `argocd-agent.argoproj.i?/example`, say — is accepted. It still
does nothing for the keys it was aimed at, and only covers whatever else it
happens to match. A reserved key keeps its behaviour either way: its class is
decided before the allow list is consulted, so no entry can change it.

## Why unknown annotations are not synced

Before this behaviour existed, argocd-agent copied the whole annotation map
between the two sides. That had two consequences worth knowing about if you are
upgrading:

- Annotations that are meaningless on the peer were propagated anyway.
- An annotation set locally on one side was silently destroyed the next time the
  source of truth updated the Application for any reason — including a change
  that had nothing to do with annotations.

If you were relying on an arbitrary annotation being copied across, add it to
the allow list. That only works for a key the list may capture. One it
[rejects](#patterns-that-are-rejected) — `argocd.argoproj.io/sync-wave`, say,
which used to travel with everything else — stays where it is set, because its
class is decided before the allow list is consulted.
