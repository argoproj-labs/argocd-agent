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

package application

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	"github.com/argoproj-labs/argocd-agent/internal/backend"
	"github.com/argoproj-labs/argocd-agent/internal/cache"
	"github.com/argoproj-labs/argocd-agent/internal/logging"
	"github.com/argoproj-labs/argocd-agent/internal/logging/logfields"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	synccommon "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/sirupsen/logrus"
	"github.com/wI2L/jsondiff"
	ty "k8s.io/apimachinery/pkg/types"
)

type (
	updateTransformer func(existing, incoming *v1alpha1.Application)
	patchTransformer  func(existing, incoming *v1alpha1.Application) (jsondiff.Patch, error)
)

// LastUpdatedAnnotation is a label put on applications which contains the time
// when an update was last received for this Application
const LastUpdatedAnnotation = "argocd-agent.argoproj.io/last-updated"

// AppConditionType defines ApplicationConditionTypes to be used to report errors on the
// principal's application
type AppConditionType string

// AppConditionAgentError is the error condition for errors on the Agent side
const AppConditionAgentError AppConditionType = "AgentError"

// ApplicationManager manages Argo CD application resources on a given backend.
//
// It provides primitives to create, update, upsert and delete applications.
type ApplicationManager struct {
	allowUpsert        bool
	applicationBackend backend.Application
	role               manager.ManagerRole
	// mode is only set when Role is ManagerRoleAgent
	mode manager.ManagerMode
	// namespace is not guaranteed to have a value in all cases. For instance, this value is empty for principal when the principal is running on cluster.
	namespace string
	// ManagedResources is a list of apps we manage, key is qualified name in form '(namespace of Application CR)/(name of Application CR)', value is not used.
	manager.ManagedResources
	// ObservedResources, key is qualified name of the application, value is the Application's .metadata.resourceValue field
	manager.ObservedResources
	// deletions tracks valid deletions from the source.
	deletions *manager.DeletionTracker

	// destinationBasedMapping enables destination-based mapping mode where
	// applications are stored in their original namespace rather than the agent's namespace.
	destinationBasedMapping bool

	// annotationFilter decides which annotations an update coming from the peer
	// is allowed to establish, update or remove on the local copy. It is never
	// nil after NewApplicationManager; a manager built without an explicit
	// filter gets one with an empty allow list.
	annotationFilter *manager.AnnotationFilter
}

// ApplicationManagerOption is a callback function to set an option to the Application
// manager
type ApplicationManagerOption func(*ApplicationManager)

// WithAllowUpsert sets the upsert operations allowed flag
func WithAllowUpsert(upsert bool) ApplicationManagerOption {
	return func(m *ApplicationManager) {
		m.allowUpsert = upsert
	}
}

// WithRole sets the role of the Application manager
func WithRole(role manager.ManagerRole) ApplicationManagerOption {
	return func(m *ApplicationManager) {
		m.role = role
	}
}

// WithMode sets the mode of the Application manager
func WithMode(mode manager.ManagerMode) ApplicationManagerOption {
	return func(m *ApplicationManager) {
		m.mode = mode
	}
}

// WithDeletionTracker is used to track valid deletions from the source.
func WithDeletionTracker(d *manager.DeletionTracker) ApplicationManagerOption {
	return func(m *ApplicationManager) {
		m.deletions = d
	}
}

func WithDestinationBasedMapping(enabled bool) ApplicationManagerOption {
	return func(m *ApplicationManager) {
		m.destinationBasedMapping = enabled
	}
}

// WithAnnotationFilter sets the annotation filter used to decide which
// annotations an incoming update may establish on the local Application.
func WithAnnotationFilter(f *manager.AnnotationFilter) ApplicationManagerOption {
	return func(m *ApplicationManager) {
		m.annotationFilter = f
	}
}

// NewApplicationManager initializes and returns a new Manager with the given backend and
// options.
func NewApplicationManager(be backend.Application, namespace string, opts ...ApplicationManagerOption) (*ApplicationManager, error) {
	m := &ApplicationManager{}
	for _, o := range opts {
		o(m)
	}
	m.applicationBackend = be
	m.ObservedResources = manager.NewObservedResources()
	m.ManagedResources = manager.NewManagedResources()
	m.namespace = namespace
	if m.annotationFilter == nil {
		m.annotationFilter = manager.NewAnnotationFilter(nil)
	}

	if m.role == manager.ManagerRolePrincipal && m.mode != manager.ManagerModeUnset {
		return nil, fmt.Errorf("mode should be unset when role is principal")
	}

	return m, nil
}

// StartBackend informs the backend to run startup logic, which usually means beginning to listen for events.
// For example, in the case of the Kubernetes backend, the shared informer is started, which will listen for Application events from the watch api of the K8s cluster.
func (m *ApplicationManager) StartBackend(ctx context.Context) error {
	return m.applicationBackend.StartInformer(ctx)
}

// EnsureSynced waits until either the backend indicates it has fully synced, or the
// timeout has been reached (which will return an error)
func (m *ApplicationManager) EnsureSynced(duration time.Duration) error {
	return m.applicationBackend.EnsureSynced(duration)
}

// stampLastUpdated "stamps" an application with the last updated label
func stampLastUpdated(app *v1alpha1.Application) {
	if app.Annotations == nil {
		app.Annotations = make(map[string]string)
	}
	app.Annotations[LastUpdatedAnnotation] = time.Now().Format(time.RFC3339Nano)
}

// Create creates the application app using the Manager's application backend.
// - 'addChangeToIgnoreList' field controls whether or not the resourceVersion of the resource will be ignored if it is seen again (because it is considered to already have been processed). If true, the resource will be added to the ignore list. If false, it will not (false is useful for a few specific cases, like the 'a user deletes a managed agent Application resource, which needs to be reverted by agent' case)
func (m *ApplicationManager) Create(ctx context.Context, app *v1alpha1.Application, addChangeToIgnoreList bool) (*v1alpha1.Application, error) {

	// A new Application must neither specify ResourceVersion nor Generation
	app.ResourceVersion = ""
	app.Generation = 0

	// We never want Operation to be set on the principal's side.
	if m.role == manager.ManagerRolePrincipal {
		app.Operation = nil
		stampLastUpdated(app)
	}

	if app.Annotations == nil {
		app.Annotations = make(map[string]string)
	}
	if app.Annotations[manager.SourceUIDAnnotation] == "" {
		app.Annotations[manager.SourceUIDAnnotation] = string(app.UID)
	}

	created, err := m.applicationBackend.Create(ctx, app)
	if err == nil {
		logging.LogActionCreate(log().WithField("application", app.QualifiedName()), "application", created)
		if err := m.Manage(created.QualifiedName()); err != nil {
			log().Warnf("Could not manage app %s: %v", created.QualifiedName(), err)
		}
		if addChangeToIgnoreList {
			if err := m.IgnoreChange(created.QualifiedName(), created.ResourceVersion); err != nil {
				log().Warnf("Could not ignore change %s for app %s: %v", created.ResourceVersion, created.QualifiedName(), err)
			}
		}
	}

	return created, err
}

// CreateWithPrincipalUID creates the application and stamps the principal-uid
// annotation alongside the source-uid. Used by the managed agent when the
// principal's identity is known from the CloudEvent.
func (m *ApplicationManager) CreateWithPrincipalUID(ctx context.Context, app *v1alpha1.Application, principalUID string) (*v1alpha1.Application, error) {
	if principalUID != "" {
		if app.Annotations == nil {
			app.Annotations = make(map[string]string)
		}
		app.Annotations[manager.PrincipalUIDAnnotation] = principalUID
	}
	return m.Create(ctx, app, true)
}

// Upsert creates the application or updates it if it already exists.
// Used by HA replication to write resources to the replica cluster.
//
// onExisting, when given, is called on every update attempt with the object
// just read from the cluster and the payload that is about to be written. A
// caller whose payload is only part of the truth — an agent event, whose
// annotation map has been through that agent's outbound filter — uses it to
// combine the two. Running it inside the retry is what keeps it working from
// the object as it is now: a merge computed before the read would restore a
// value another writer has since deleted, and would be reused unchanged by
// every retry.
func (m *ApplicationManager) Upsert(ctx context.Context, app *v1alpha1.Application, onExisting ...func(existing, incoming *v1alpha1.Application)) (*v1alpha1.Application, error) {
	created, err := m.Create(ctx, app, true)
	if err == nil {
		return created, nil
	}
	if !errors.IsAlreadyExists(err) {
		return nil, err
	}

	// The payload as it arrived. Each attempt starts from a copy of it, so
	// that what one attempt merged in from the cluster is not mistaken by the
	// next for something the peer sent.
	incoming := app.DeepCopy()

	// Each attempt has to read the live object, as update does. The backend
	// otherwise serves this from the informer, whose copy does not advance
	// just because a conflict says it is behind, so every retry would resend
	// the same stale resourceVersion and the budget would run out.
	ctxForUpdate := context.WithValue(ctx, backend.ForUpdateContextKey, true)

	var originalOnCluster *v1alpha1.Application
	var updated *v1alpha1.Application
	err = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var ierr error
		originalOnCluster, ierr = m.applicationBackend.Get(ctxForUpdate, app.Name, app.Namespace)
		if ierr != nil {
			return fmt.Errorf("get existing application for upsert: %w", ierr)
		}
		attempt := incoming.DeepCopy()
		for _, merge := range onExisting {
			if merge != nil {
				merge(originalOnCluster, attempt)
			}
		}
		// UID must match the replica's existing object — the primary and replica
		// assign different UIDs to the same-named resource. Without this, etcd
		// rejects the update with a storage precondition error (Code 4).
		attempt.ResourceVersion = originalOnCluster.ResourceVersion
		attempt.UID = originalOnCluster.UID
		// Do NOT preserve the existing source-uid here. Create() already stamped
		// source-uid = primary's UID before the AlreadyExists error. Preserving
		// the existing value would allow a stale/wrong source-uid (e.g. from a
		// previous failover where the AppSet created the app with a replica UID)
		// to permanently override the correct primary UID from the snapshot.
		if m.role == manager.ManagerRolePrincipal {
			attempt.Operation = nil
			stampLastUpdated(attempt)
		}
		updated, ierr = m.applicationBackend.Update(ctx, attempt)
		return ierr
	})
	if err != nil {
		return nil, err
	}
	logging.LogActionUpdate(log().WithField("application", updated.QualifiedName()), "application", originalOnCluster, updated)
	if err := m.IgnoreChange(updated.QualifiedName(), updated.ResourceVersion); err != nil {
		log().Warnf("Could not ignore change %s for app %s: %v", updated.ResourceVersion, updated.QualifiedName(), err)
	}
	return updated, nil
}

func (m *ApplicationManager) Get(ctx context.Context, name, namespace string) (*v1alpha1.Application, error) {
	return m.applicationBackend.Get(ctx, name, namespace)
}

// ManagedIdentity carries the resolved identity that should be stamped on a
// managed application update. Zero values mean "preserve whatever is already
// known from the existing or incoming object".
type ManagedIdentity struct {
	SourceUID    string
	PrincipalUID string
}

func resolveManagedIdentity(existing, incoming *v1alpha1.Application, identity ManagedIdentity) ManagedIdentity {
	resolved := identity

	if resolved.SourceUID == "" {
		resolved.SourceUID = existing.Annotations[manager.SourceUIDAnnotation]
	}
	if resolved.SourceUID == "" && incoming.Annotations != nil {
		resolved.SourceUID = incoming.Annotations[manager.SourceUIDAnnotation]
	}

	if resolved.PrincipalUID == "" {
		resolved.PrincipalUID = existing.Annotations[manager.PrincipalUIDAnnotation]
	}
	if resolved.PrincipalUID == "" && incoming.Annotations != nil {
		resolved.PrincipalUID = incoming.Annotations[manager.PrincipalUIDAnnotation]
	}

	return resolved
}

func applyManagedIdentity(existing, incoming *v1alpha1.Application, identity ManagedIdentity) {
	if incoming.Annotations == nil {
		incoming.Annotations = make(map[string]string)
	}
	// Trigger annotations are settled by applyPeerAnnotations, which runs
	// first: a request the principal is making now wins, one the agent still
	// holds is retained otherwise. Copying the agent's value back over that
	// result would drop the new request.

	resolved := resolveManagedIdentity(existing, incoming, identity)
	if resolved.SourceUID != "" {
		incoming.Annotations[manager.SourceUIDAnnotation] = resolved.SourceUID
	}
	if resolved.PrincipalUID != "" {
		incoming.Annotations[manager.PrincipalUIDAnnotation] = resolved.PrincipalUID
	}
}

// UpdateManagedApp updates the Application resource on the agent when it is in
// managed mode.
//
// The app on the agent will inherit labels and annotations as well as the spec
// and any operation field of the incoming application. A possibly existing
// refresh annotation on the agent's app will be retained, because it will be
// removed by the agent's application controller.
func (m *ApplicationManager) UpdateManagedApp(ctx context.Context, incoming *v1alpha1.Application, identity ManagedIdentity, pinnedPolicy ...*manager.AnnotationPolicy) (*v1alpha1.Application, error) {
	logCtx := log().WithFields(logrus.Fields{
		"component":       "UpdateManaged",
		"application":     incoming.QualifiedName(),
		"resourceVersion": incoming.ResourceVersion,
	})

	if !m.destinationBasedMapping {
		incoming.SetNamespace(m.namespace)
	}

	if m.role != manager.ManagerRoleAgent || m.mode != manager.ManagerModeManaged {
		return nil, fmt.Errorf("updatedManagedApp should be called on a managed agent, only")
	}

	deletionTimestampChanged := false
	policy := m.effectivePolicy(pinnedPolicy)

	updated, originalOnCluster, err := m.update(ctx, m.allowUpsert, incoming, func(existing, incoming *v1alpha1.Application) {
		// The principal is the source of truth here, but only for the
		// annotations it is allowed to own. Anything set locally on the agent
		// survives this update.
		m.applyPeerAnnotations(policy, existing, incoming, false)
		applyManagedIdentity(existing, incoming, identity)
		existing.Annotations = incoming.Annotations
		existing.Labels = incoming.Labels
		existing.Finalizers = incoming.Finalizers
		existing.Spec = *incoming.Spec.DeepCopy()
		existing.Operation = operationToUse(existing, incoming)

		if incoming.DeletionTimestamp != nil && existing.DeletionTimestamp == nil {
			deletionTimestampChanged = true
		}
	}, func(existing, incoming *v1alpha1.Application) (jsondiff.Patch, error) {
		m.applyPeerAnnotations(policy, existing, incoming, false)
		applyManagedIdentity(existing, incoming, identity)

		if incoming.DeletionTimestamp != nil && existing.DeletionTimestamp == nil {
			deletionTimestampChanged = true
		}

		// Annotations are left out of the diff and patched key by key below:
		// diffing the map lets it collapse into a single add or remove of
		// /metadata/annotations, which would carry away whatever another
		// writer put there between the read and the patch. See annotationPatch.
		target := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Labels:     incoming.Labels,
				Finalizers: incoming.Finalizers,
			},
			Spec:      incoming.Spec,
			Operation: operationToUse(existing, incoming),
		}
		source := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Labels:     existing.Labels,
				Finalizers: existing.Finalizers,
			},
			Spec:      existing.Spec,
			Operation: existing.Operation,
		}
		patch, err := jsondiff.Compare(source, target)
		if err != nil {
			return nil, err
		}
		return append(annotationPatch(existing, incoming.Annotations), patch...), nil
	})
	if err == nil {
		if updated.Generation > 1 {
			logging.LogActionUpdate(logCtx, "application", originalOnCluster, updated)
		}
		if err := m.IgnoreChange(updated.QualifiedName(), updated.ResourceVersion); err != nil {
			logCtx.Warnf("Couldn't unignore change %s for app %s: %v", updated.ResourceVersion, updated.QualifiedName(), err)
		}
	}

	if deletionTimestampChanged {
		logCtx.Infof("deletionTimestamp of managed agent changed from nil to non-nil, so deleting Application")
		// Mark this as a valid deletion so the callback does not treat it as a user-initiated deletion.
		if m.deletions != nil {
			if v, ok := updated.Annotations[manager.SourceUIDAnnotation]; ok {
				m.deletions.MarkExpected(ty.UID(v))
			}
		}

		if err := m.applicationBackend.Delete(ctx, incoming.Name, incoming.Namespace, ptr.To(backend.DeletePropagationForeground)); err != nil {
			return nil, err
		}
		logging.LogActionDelete(logCtx, "application", incoming.Namespace, incoming.Name)
	}

	return updated, err
}

// IdentityCompareResult captures the full comparison between an incoming
// resource and the existing resource on the agent. The agent uses this to
// decide whether to update, delete/recreate, or transition in-place.
type IdentityCompareResult struct {
	Exists                   bool
	SourceUIDMatch           bool
	PrincipalUIDMatch        bool
	PrincipalTransition      bool // principal-uid changed (failover detected)
	MissingSourceUID         bool // incoming has no source-uid (AppSet wiped it)
	MissingPrincipalUID      bool // no principal-uid in event (pre-upgrade principal)
	AdoptedPrincipalUID      bool // existing had no principal-uid; incoming's was accepted as-is
	ExistingMissingSourceUID bool // existing application does not have a source-uid (exists before principal does)
}

// CompareIdentity checks an existing app against the incoming app and
// principal identity. It returns a structured result the agent uses to
// implement the principal-transition decision matrix.
func (m *ApplicationManager) CompareIdentity(ctx context.Context, incoming *v1alpha1.Application, principalUID string) (*IdentityCompareResult, error) {
	if !m.destinationBasedMapping {
		incoming.SetNamespace(m.namespace)
	}

	result := &IdentityCompareResult{
		MissingPrincipalUID: principalUID == "",
	}

	existing, err := m.applicationBackend.Get(ctx, incoming.Name, incoming.Namespace)
	if err != nil {
		if errors.IsNotFound(err) {
			return result, nil
		}
		return nil, err
	}

	result.Exists = true

	existingSourceUID, hasSourceUID := existing.Annotations[manager.SourceUIDAnnotation]
	if !hasSourceUID {
		result.ExistingMissingSourceUID = true
		return result, nil
	}

	incomingUID := string(incoming.UID)
	if srcUID, ok := incoming.Annotations[manager.SourceUIDAnnotation]; ok && srcUID != "" {
		incomingUID = srcUID
	}
	if incomingUID == "" {
		result.MissingSourceUID = true
	} else {
		result.SourceUIDMatch = incomingUID == existingSourceUID
	}

	existingPrincipalUID := existing.Annotations[manager.PrincipalUIDAnnotation]
	if principalUID != "" && existingPrincipalUID != "" {
		result.PrincipalUIDMatch = principalUID == existingPrincipalUID
		result.PrincipalTransition = principalUID != existingPrincipalUID
	} else if principalUID != "" && existingPrincipalUID == "" {
		// First event with principal-uid on a resource that predates this feature.
		// Treat as same principal (adoption).
		result.PrincipalUIDMatch = true
		result.AdoptedPrincipalUID = true
	} else {
		// No principal-uid in event → backward compat, treat as same principal.
		result.PrincipalUIDMatch = true
	}

	return result, nil
}

// principalOwnedAnnotations lists the annotations that are written on the
// principal's copy of an application and are unknown to the agent. They are
// retained across updates received from the agent.
var principalOwnedAnnotations = []string{
	manager.SourceUIDAnnotation,
	manager.NotifiedAnnotation,
}

// preservePrincipalAnnotations carries principal-owned annotations from the
// existing application over to the incoming one before the incoming
// annotation set is applied. State written on the principal's copy of the
// application (the source UID mapping, the notifications engine's delivery
// tracking) is unknown to the agent, so an update inherited verbatim from
// the agent would otherwise delete it.
func preservePrincipalAnnotations(existing, incoming *v1alpha1.Application) {
	for _, key := range principalOwnedAnnotations {
		if v, ok := existing.Annotations[key]; ok {
			if incoming.Annotations == nil {
				incoming.Annotations = make(map[string]string)
			}
			incoming.Annotations[key] = v
		}
	}
}

// PinnedAutonomousAnnotations pins the allow list in effect now and returns
// the two steps an inbound event from an autonomous agent takes against it:
// filter, which drops what may never be established on this cluster, and
// merge, which Upsert runs against the copy already there inside its retry.
//
// They are handed out together because they have to agree. A list reloaded
// between them would let filter strip a key merge then treats as mirrored,
// deleting a local value that either list on its own would have kept.
func (m *ApplicationManager) PinnedAutonomousAnnotations() (
	filter func(app *v1alpha1.Application),
	merge func(existing, incoming *v1alpha1.Application),
) {
	policy := m.annotationFilter.Policy()

	return func(app *v1alpha1.Application) {
			filterAnnotations(policy, app)
		},
		func(existing, incoming *v1alpha1.Application) {
			m.mergeAutonomousAnnotations(policy, existing, incoming)
		}
}

// mergeAutonomousAnnotations rewrites incoming.Annotations to the set the
// principal keeps for an Application an autonomous agent owns, given the copy
// already on the cluster.
//
// It is the annotation half of UpdateAutonomousApp, reached through
// PinnedAutonomousAnnotations by the HA replica, which writes a replicated
// agent event with Upsert and would otherwise take that agent-filtered map
// as the whole truth.
//
// The source UID is the exception. It names the agent-side Application the
// event came from, so the event is the authority on it: a value already on
// the replica may be left from an earlier failover, where the local
// ApplicationSet created the Application and stamped a UID of its own. Upsert
// declines to carry the existing value over for that same reason, and its
// Create supplies the object's own UID when the event names none.
func (m *ApplicationManager) mergeAutonomousAnnotations(policy *manager.AnnotationPolicy, existing, incoming *v1alpha1.Application) {
	sourceUID, fromEvent := incoming.Annotations[manager.SourceUIDAnnotation]

	m.applyPeerAnnotations(policy, existing, incoming, true)
	preservePrincipalAnnotations(existing, incoming)

	if fromEvent {
		incoming.Annotations[manager.SourceUIDAnnotation] = sourceUID
	}
}

// effectivePolicy returns the policy a write should classify annotations
// with: the one the caller pinned, or failing that the one in effect now.
//
// A revert pins one. It decides what the source of truth still owns against
// the policy its cached snapshot was taken under, and the write has to reach
// the same verdict: classifying afresh would let the write govern a key the
// revert had just decided it could not speak for.
func (m *ApplicationManager) effectivePolicy(pinned []*manager.AnnotationPolicy) *manager.AnnotationPolicy {
	for _, p := range pinned {
		if p != nil {
			return p
		}
	}
	return m.annotationFilter.Policy()
}

// applyPeerAnnotations rewrites incoming.Annotations to the set that should end
// up on the local copy of the application, given what arrived from the peer.
//
// Annotations the source of truth owns are taken from the peer, including their
// removal; annotations argocd-agent owns are carried over; everything else on
// the local object is left alone and everything else on the incoming object is
// discarded. See the annotation classification in internal/manager for detail.
//
// sotOwnsTriggers must be set when the peer is the source of truth for the
// trigger annotations (refresh and its timestamp). The generic
// merge deliberately never deletes a preserved key, but a trigger is consumed
// and removed by whichever application controller acts on it, and that removal
// has to reach the other side. Without this, a consumed trigger would stick to
// the peer's copy for ever.
func (m *ApplicationManager) applyPeerAnnotations(policy *manager.AnnotationPolicy, existing, incoming *v1alpha1.Application, sotOwnsTriggers bool) {
	present := make(map[string]bool, len(manager.TriggerAnnotations))
	for _, key := range manager.TriggerAnnotations {
		_, present[key] = incoming.Annotations[key]
	}

	incoming.Annotations = policy.Merge(existing.Annotations, incoming.Annotations)

	if !sotOwnsTriggers {
		return
	}
	for _, key := range manager.TriggerAnnotations {
		if !present[key] {
			delete(incoming.Annotations, key)
		}
	}
}

// syncedTriggerAnnotations returns the local object's annotations with the
// peer's trigger annotations applied, leaving every other annotation alone.
// The result is nil when empty, so an object without annotations does not
// gain a map it does not need.
//
// peerRequests says which end of the trigger lifecycle the peer is on.
//
// When set, the peer originates requests: a trigger it carries replaces what
// is stored, and one it omits says nothing, so a stored request survives.
//
// When clear, the peer consumes them — its application controller acts on a
// trigger and then removes it — so an omitted trigger has been consumed and
// clears the stored request. One it still carries is an echo of a request
// made here, never a newer one, and is written only when nothing is stored:
// otherwise a report built before a second request landed would put the
// refresh=normal the peer was holding back over a stored refresh=hard.
func syncedTriggerAnnotations(existing, incoming map[string]string, peerRequests bool) map[string]string {
	out := make(map[string]string, len(existing)+len(manager.TriggerAnnotations))
	maps.Copy(out, existing)

	for _, key := range manager.TriggerAnnotations {
		value, ok := incoming[key]
		if !ok {
			if !peerRequests {
				delete(out, key)
			}
			continue
		}
		if _, stored := out[key]; stored && !peerRequests {
			continue
		}
		out[key] = value
	}

	if len(out) == 0 {
		return nil
	}
	return out
}

// annotationKeyPathPrefix is the JSON Pointer prefix of an operation that
// addresses one annotation key, as opposed to the map as a whole.
const annotationKeyPathPrefix = "/metadata/annotations/"

// annotationPatchPathEscaper escapes an annotation key as an RFC 6901 JSON
// Pointer reference token.
var annotationPatchPathEscaper = strings.NewReplacer("~", "~0", "/", "~1")

// annotationPatch returns the JSON Patch operations that turn the annotations
// currently on existing into want.
//
// Operations address individual keys. Diffing the map as a whole collapses
// into a single remove of /metadata/annotations once the result is empty,
// which also deletes anything written between the read and the patch: a JSON
// Patch carries no precondition, so that write does not conflict and
// RetryOnConflict never retries it.
//
// An application with no annotations cannot be patched key by key, because
// JSON Patch will not add a key to a map that does not exist. That one case
// has to create the map, which replaces whatever is there, so it is guarded
// by a test on the resourceVersion that was read. Another writer creating the
// map first changes that version and the whole patch is rejected; update
// rereads and builds a key-level patch on the next attempt.
//
// The converse needs no precondition here: if another writer takes the map
// away, the key-level operations address a path that is gone and the server
// rejects them, which update also rereads and rebuilds. See shouldRetry.
func annotationPatch(existing *v1alpha1.Application, want map[string]string) jsondiff.Patch {
	if len(existing.Annotations) == 0 {
		if len(want) == 0 {
			return nil
		}
		add := jsondiff.Operation{
			Type:  jsondiff.OperationAdd,
			Path:  "/metadata/annotations",
			Value: want,
		}
		if existing.ResourceVersion == "" {
			// Nothing to assert: the field is omitted from the JSON when it is
			// empty, so the test would fail outright. Only a synthetic object
			// gets here; a real one always carries a version.
			return jsondiff.Patch{add}
		}
		return jsondiff.Patch{
			{
				Type:  jsondiff.OperationTest,
				Path:  "/metadata/resourceVersion",
				Value: existing.ResourceVersion,
			},
			add,
		}
	}

	current := existing.Annotations

	// The keys are visited in order so that the patch is deterministic, which
	// keeps it comparable in tests and in logs.
	keys := make([]string, 0, len(current)+len(want))
	for k := range current {
		keys = append(keys, k)
	}
	for k := range want {
		if _, ok := current[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	var patch jsondiff.Patch
	for _, k := range keys {
		path := annotationKeyPathPrefix + annotationPatchPathEscaper.Replace(k)
		newValue, keep := want[k]
		oldValue, had := current[k]
		switch {
		case !keep:
			patch = append(patch, jsondiff.Operation{Type: jsondiff.OperationRemove, Path: path})
		case !had:
			patch = append(patch, jsondiff.Operation{Type: jsondiff.OperationAdd, Path: path, Value: newValue})
		case oldValue != newValue:
			patch = append(patch, jsondiff.Operation{Type: jsondiff.OperationReplace, Path: path, Value: newValue})
		}
	}
	return patch
}

// FilterIncomingAnnotations drops the annotations that must never be
// established on the local copy of an application that arrived from the peer.
//
// This is applied at the inbound event boundary rather than inside Create,
// because Create is also used to recreate a locally deleted application from
// the object on this cluster: filtering there would delete the peer's own
// annotations as a side effect of a revert.
// It takes the same optional pinned policy as the write that follows it. An
// event is filtered on arrival and merged some way further on, and a list
// reloaded in between would let the filter strip a key the merge then calls
// mirrored, reading its absence as a deletion of the local value.
func (m *ApplicationManager) FilterIncomingAnnotations(app *v1alpha1.Application, pinnedPolicy ...*manager.AnnotationPolicy) {
	filterAnnotations(m.effectivePolicy(pinnedPolicy), app)
}

// AnnotationPolicy returns the allow list in effect now, to pin across the
// several steps of handling one event. Hand it to each of them so that a
// reload cannot leave two of them disagreeing over a key.
func (m *ApplicationManager) AnnotationPolicy() *manager.AnnotationPolicy {
	return m.annotationFilter.Policy()
}

func filterAnnotations(policy *manager.AnnotationPolicy, app *v1alpha1.Application) {
	if app == nil {
		return
	}
	app.Annotations = policy.Outbound(app.Annotations)
}

// UpdateAutonomousApp updates the Application resource on the control plane side
// when the agent is in autonomous mode. It will update changes to .spec and
// .status fields along with syncing labels and annotations.
//
// This method is usually only executed by the control plane for updates that
// are received by agents in autonomous mode.
func (m *ApplicationManager) UpdateAutonomousApp(ctx context.Context, namespace string, incoming *v1alpha1.Application, pinnedPolicy ...*manager.AnnotationPolicy) (*v1alpha1.Application, error) {
	logCtx := log().WithFields(logrus.Fields{
		"component":       "UpdateAutonomous",
		"application":     incoming.QualifiedName(),
		"resourceVersion": incoming.ResourceVersion,
	})

	incoming.SetNamespace(namespace)
	if m.role == manager.ManagerRolePrincipal {
		stampLastUpdated(incoming)
	} else {
		return nil, fmt.Errorf("UpdateAutonomousApp should only be called from principal")
	}
	policy := m.effectivePolicy(pinnedPolicy)

	updated, originalOnCluster, err := m.update(ctx, true, incoming, func(existing, incoming *v1alpha1.Application) {
		// The autonomous agent is the source of truth, including for the
		// refresh annotation: its application controller removes the
		// annotation once it has refreshed, and that removal must land on the
		// principal rather than leaving a refresh stuck here for ever.
		m.applyPeerAnnotations(policy, existing, incoming, true)
		preservePrincipalAnnotations(existing, incoming)

		existing.Annotations = incoming.Annotations
		existing.Labels = incoming.Labels
		if existing.DeletionTimestamp == nil {
			existing.DeletionTimestamp = incoming.DeletionTimestamp
		}
		if existing.DeletionGracePeriodSeconds == nil {
			existing.DeletionGracePeriodSeconds = incoming.DeletionGracePeriodSeconds
		}
		existing.Finalizers = incoming.Finalizers
		existing.Spec = incoming.Spec
		existing.Status = *incoming.Status.DeepCopy()
		existing.Operation = incoming.Operation.DeepCopy()
		logCtx.Infof("Updating")
	}, func(existing, incoming *v1alpha1.Application) (jsondiff.Patch, error) {
		m.applyPeerAnnotations(policy, existing, incoming, true)
		preservePrincipalAnnotations(existing, incoming)

		// Annotations are left out of the diff and patched key by key below.
		// Carrying them here reported only the keys that actually changed,
		// which is what stopped an annotation set on the principal from being
		// silently dropped, but the map can still collapse into a single add
		// or remove of /metadata/annotations and take a concurrent writer's
		// key with it. annotationPatch gives the same per-key result and
		// guards the one case that has to create the map.
		target := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Labels:     incoming.Labels,
				Finalizers: incoming.Finalizers,
			},
			Spec:      incoming.Spec,
			Status:    incoming.Status,
			Operation: incoming.Operation,
		}
		if existing.DeletionTimestamp == nil && incoming.DeletionTimestamp != nil {
			target.DeletionTimestamp = incoming.DeletionTimestamp
			target.DeletionGracePeriodSeconds = incoming.DeletionGracePeriodSeconds
		}
		source := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				DeletionTimestamp:          existing.DeletionTimestamp,
				DeletionGracePeriodSeconds: existing.DeletionGracePeriodSeconds,
				Finalizers:                 existing.Finalizers,
			},
			Spec:      existing.Spec,
			Status:    existing.Status,
			Operation: existing.Operation,
		}
		patch, err := jsondiff.Compare(source, target)
		if err != nil {
			return nil, err
		}
		return append(annotationPatch(existing, incoming.Annotations), patch...), nil
	})
	if err == nil {
		if err := m.IgnoreChange(updated.QualifiedName(), updated.ResourceVersion); err != nil {
			logCtx.Warnf("Could not unignore change %s for app %s: %v", updated.ResourceVersion, updated.QualifiedName(), err)
		}
		logging.LogActionUpdate(logCtx.WithField(logfields.NewResourceVersion, updated.ResourceVersion), "application", originalOnCluster, updated)
	}
	return updated, err
}

// UpdateStatus updates the application on the server for updates sent by an
// agent that operates in managed mode.
//
// The app on the server will inherit the status field of the incoming app.
// Additionally, if a refresh annotation exists on the app on the app of the
// server, but not in the incoming app, the annotation will be removed. Any
// operation field on the existing resource will be removed as well.
func (m *ApplicationManager) UpdateStatus(ctx context.Context, namespace string, incoming *v1alpha1.Application) (*v1alpha1.Application, error) {
	logCtx := log().WithFields(logrus.Fields{
		"component":       "UpdateStatus",
		"application":     incoming.QualifiedName(),
		"resourceVersion": incoming.ResourceVersion,
	})

	if !m.destinationBasedMapping {
		incoming.SetNamespace(namespace)
	}
	if m.role == manager.ManagerRolePrincipal {
		stampLastUpdated(incoming)
	} else {
		return nil, fmt.Errorf("UpdateStatus should only be called on principal")
	}

	updated, originalOnCluster, err := m.update(ctx, false, incoming, func(existing, incoming *v1alpha1.Application) {
		// The principal owns a managed application's annotations, so a status
		// update coming back from the agent must not establish them here. Only
		// the triggers cross, because the agent's application controller is
		// what consumes and removes them. This mirrors the patch transformer
		// below, which works from the same helper.
		existing.Annotations = syncedTriggerAnnotations(existing.Annotations, incoming.Annotations, false)
		existing.Labels = incoming.Labels
		existing.Status = *incoming.Status.DeepCopy()
		existing.Operation = incoming.Operation
	}, func(existing, incoming *v1alpha1.Application) (jsondiff.Patch, error) {
		// The principal owns a managed application's annotations, so only the
		// trigger annotations may cross back from the agent: the agent's
		// application controller is what consumes and removes them, and that
		// has to be reflected here.
		triggers := syncedTriggerAnnotations(existing.Annotations, incoming.Annotations, false)

		target := &v1alpha1.Application{
			Status:    incoming.Status,
			Operation: incoming.Operation,
		}
		source := &v1alpha1.Application{
			Status:    existing.Status,
			Operation: existing.Operation,
		}
		patch, err := jsondiff.Compare(source, target)
		if err != nil {
			return nil, err
		}
		// The annotations are patched key by key rather than diffed as a map,
		// so that consuming a trigger cannot take an unrelated annotation with
		// it. See annotationPatch.
		patch = append(annotationPatch(existing, triggers), patch...)

		// If there is no status yet on our application (this happens when the
		// application was just created), we need to make sure to initialize
		// it properly.
		if reflect.DeepEqual(existing.Status, v1alpha1.ApplicationStatus{}) {
			patch = append([]jsondiff.Operation{{Type: "replace", Path: "/status", Value: v1alpha1.ApplicationStatus{}}}, patch...)
		}

		return patch, err
	})
	if err == nil {
		if err := m.IgnoreChange(updated.QualifiedName(), updated.ResourceVersion); err != nil {
			logCtx.Warnf("Could not ignore change %s for app %s: %v", updated.ResourceVersion, updated.QualifiedName(), err)
		}
		logging.LogActionUpdate(logCtx, "application", originalOnCluster, updated)
	}
	return updated, err
}

// UpdateOperation is used to update the .operation field of the application
// resource to initiate a sync. Additionally, any labels and annotations that
// are used to trigger an action (such as, refresh) will be set on the target
// resource.
//
// This method is usually executed only by an agent in autonomous mode, because
// it has the leading version of the resource and we are not supposed to change
// its Application manifests.
func (m *ApplicationManager) UpdateOperation(ctx context.Context, incoming *v1alpha1.Application) (*v1alpha1.Application, error) {
	logCtx := log().WithFields(logrus.Fields{
		"component":       "UpdateOperation",
		"application":     incoming.QualifiedName(),
		"resourceVersion": incoming.ResourceVersion,
	})

	if !m.role.IsAgent() || !m.mode.IsAutonomous() {
		return nil, fmt.Errorf("UpdateOperation should only be called by an agent in autonomous mode: %v %v", m.role, m.mode)
	}

	updated, originalOnCluster, err := m.update(ctx, false, incoming, func(existing, incoming *v1alpha1.Application) {
		// The autonomous agent holds the leading version of this application,
		// so an update from the principal may deliver an operation and a
		// refresh request but must not rewrite the agent's annotations.
		existing.Annotations = syncedTriggerAnnotations(existing.Annotations, incoming.Annotations, true)
		existing.Labels = incoming.Labels
		existing.Operation = operationToUse(existing, incoming)
		existing.Status = *incoming.Status.DeepCopy()
	}, func(existing, incoming *v1alpha1.Application) (jsondiff.Patch, error) {
		// The agent owns its own annotations; the principal may only deliver
		// trigger requests, i.e. a refresh. The same helper as the update
		// path above, so the two cannot drift apart.
		triggers := syncedTriggerAnnotations(existing.Annotations, incoming.Annotations, true)

		// Annotations are patched key by key rather than diffed as part of
		// the object: an application with none at all has to have the map
		// created, and annotationPatch guards that against another writer
		// having created it since the read. See annotationPatch.
		patch, err := jsondiff.Compare(
			&v1alpha1.Application{Operation: existing.Operation},
			&v1alpha1.Application{Operation: operationToUse(existing, incoming)},
			jsondiff.SkipCompact(),
		)
		if err != nil {
			return nil, err
		}
		return append(annotationPatch(existing, triggers), patch...), nil
	})
	if err == nil {
		if err := m.IgnoreChange(updated.QualifiedName(), updated.ResourceVersion); err != nil {
			logCtx.Warnf("Could not ignore change %s for app %s: %v", updated.ResourceVersion, updated.QualifiedName(), err)
		}
		logging.LogActionUpdate(logCtx, "application", originalOnCluster, updated)
	}
	return updated, err
}

// SetOperation sets the .operation field on an agent's Application without touching spec or status.
// It is used to deliver principal-initiated sync operations to the agent as an independent event.
func (m *ApplicationManager) SetOperation(ctx context.Context, incoming *v1alpha1.Application) (*v1alpha1.Application, error) {
	logCtx := log().WithFields(logrus.Fields{
		"component":   "SetOperation",
		"application": incoming.QualifiedName(),
	})

	if !m.role.IsAgent() {
		return nil, fmt.Errorf("SetOperation should only be called by an agent: %v", m.role)
	}

	if !m.destinationBasedMapping {
		incoming.SetNamespace(m.namespace)
	}

	updated, originalOnCluster, err := m.update(ctx, false, incoming, func(existing, incoming *v1alpha1.Application) {
		existing.Operation = operationToUse(existing, incoming)
	}, func(existing, incoming *v1alpha1.Application) (jsondiff.Patch, error) {
		target := &v1alpha1.Application{
			Operation: operationToUse(existing, incoming),
		}
		source := &v1alpha1.Application{
			Operation: existing.Operation,
		}
		return jsondiff.Compare(source, target, jsondiff.SkipCompact())
	})
	if err == nil {
		if err := m.IgnoreChange(updated.QualifiedName(), updated.ResourceVersion); err != nil {
			logCtx.Warnf("Could not ignore change %s for app %s: %v", updated.ResourceVersion, updated.QualifiedName(), err)
		}
		logging.LogActionUpdate(logCtx, "application", originalOnCluster, updated)
	}
	return updated, err
}

func operationToUse(existing, incoming *v1alpha1.Application) *v1alpha1.Operation {
	// Preserve existing operation if the incoming operation is nil
	if incoming.Operation == nil {
		return existing.Operation
	}

	// Don't update Operation if the app is terminating
	if existing.Status.OperationState != nil {
		if existing.Status.OperationState.Phase == synccommon.OperationTerminating {
			return existing.Operation
		}
	}

	return incoming.Operation.DeepCopy()
}

// TerminateOperation aborts a running sync operation by setting .status.operationState.phase to Terminating.
func (m *ApplicationManager) TerminateOperation(ctx context.Context, incoming *v1alpha1.Application) (*v1alpha1.Application, error) {
	if !m.destinationBasedMapping {
		incoming.SetNamespace(m.namespace)
	}
	logCtx := log().WithFields(logrus.Fields{
		"component":       "TerminateOperation",
		"application":     incoming.QualifiedName(),
		"resourceVersion": incoming.ResourceVersion,
		"namespace":       incoming.Namespace,
	})

	if !m.role.IsAgent() {
		return nil, fmt.Errorf("TerminateOperation should only be called by an agent: %s", incoming.Name)
	}

	existing, err := m.applicationBackend.Get(ctx, incoming.Name, incoming.Namespace)
	if err != nil {
		return nil, fmt.Errorf("failed to get application %s: %w", incoming.QualifiedName(), err)
	}

	if existing.Status.OperationState == nil {
		return nil, fmt.Errorf("application %s has no operation state", incoming.QualifiedName())
	}

	patch := jsondiff.Patch{
		jsondiff.Operation{
			Type:  "add",
			Path:  "/status/operationState/phase",
			Value: synccommon.OperationTerminating,
		},
	}

	jsonpatch, err := json.Marshal(&patch)
	if err != nil {
		return nil, fmt.Errorf("could not marshal jsonpatch: %w", err)
	}

	updated, err := m.applicationBackend.Patch(ctx, incoming.Name, incoming.Namespace, jsonpatch)
	if err != nil {
		return nil, fmt.Errorf("failed to terminate operation for %s: %w", incoming.QualifiedName(), err)
	}

	logCtx.WithField(logfields.NewResourceVersion, updated.ResourceVersion).Infof("Set operation phase to Terminating")
	return updated, nil
}

// Delete will delete an application resource. If Delete is called by the
// principal, any existing finalizers will be removed before deletion is
// attempted.
// 'deletionPropagation' follows the corresponding K8s behaviour, defaulting to Foreground if nil.
func (m *ApplicationManager) Delete(ctx context.Context, namespace string, incoming *v1alpha1.Application, deletionPropagation *backend.DeletionPropagation) error {
	removeFinalizer := false
	logCtx := log().WithFields(logrus.Fields{
		"component":       "DeleteOperation",
		"application":     incoming.QualifiedName(),
		"resourceVersion": incoming.ResourceVersion,
	})
	if m.role.IsPrincipal() {
		removeFinalizer = true
	}

	if removeFinalizer {
		updated, err := m.RemoveFinalizers(ctx, incoming)
		if err == nil {
			logCtx.Debugf("Removed finalizer for app %s", updated.QualifiedName())
		} else {
			return fmt.Errorf("error removing finalizer: %w", err)
		}
	}

	err := m.applicationBackend.Delete(ctx, incoming.Name, incoming.Namespace, deletionPropagation)
	if err == nil {
		logging.LogActionDelete(logCtx, "application", incoming.Namespace, incoming.Name)
	}
	return err
}

// update updates an existing Application resource on the Manager m's backend
// to match the incoming resource. If the backend supports patch, the existing
// resource will be patched, otherwise it will be updated.
//
// For a patch operation, patchFn is executed to calculate the patch that will
// be applied. Likewise, for an update operation, updateFn is executed to
// determine the final resource state to be updated.
//
// If upsert is set to true, and the Application resource does not yet exist
// on the backend, it will be created.
//
// The updated application will be returned on success, otherwise an error will
// be returned.
func (m *ApplicationManager) update(ctx context.Context, upsert bool, incoming *v1alpha1.Application, updateFn updateTransformer, patchFn patchTransformer) (*v1alpha1.Application, *v1alpha1.Application, error) {
	var updated *v1alpha1.Application

	if ctx == nil {
		ctx = context.Background()
	}
	ctxForUpdate := context.WithValue(ctx, backend.ForUpdateContextKey, true)

	var originalOnCluster *v1alpha1.Application

	// Two kinds of patch the server rejects as invalid rather than as a
	// conflict, both of which mean the object moved under the read:
	//
	//   - one carrying a test operation, whose precondition no longer holds;
	//   - one addressing an annotation key another writer has since removed,
	//     or whose map that writer emptied. JSON Patch will not address a
	//     path that is absent, and these patches do remove keys: a consumed
	//     trigger, or a mirrored annotation the source of truth deleted.
	//
	// Rereading and rebuilding is the same answer a conflict gets, so retry
	// those too. A patch that asserts nothing and addresses no annotation key
	// still fails on the first rejection rather than on the fourth.
	//
	// Only the first of the two says so on its own: a precondition can fail
	// for no other reason. An annotation key is also on every patch that
	// stamps last-updated, so a request the server would reject whatever it
	// read has one too. That case is told apart below, by asking whether the
	// object moved at all.
	patchRetryable := false
	shouldRetry := func(err error) bool {
		return errors.IsConflict(err) || (patchRetryable && errors.IsInvalid(err))
	}

	err := retry.OnError(retry.DefaultBackoff, shouldRetry, func() error {
		patchRetryable = false
		precondition := false
		existing, ierr := m.applicationBackend.Get(ctxForUpdate, incoming.Name, incoming.Namespace)
		if ierr != nil {
			if errors.IsNotFound(ierr) && upsert {
				updated, ierr = m.Create(ctx, incoming.DeepCopy(), true)
				return ierr
			} else {
				return fmt.Errorf("error updating application %s: %w", incoming.QualifiedName(), ierr)
			}
		} else {
			originalOnCluster = existing.DeepCopy()
			incomingCopy := incoming.DeepCopy()
			if m.applicationBackend.SupportsPatch() && patchFn != nil {
				patch, err := patchFn(existing, incomingCopy)
				if err != nil {
					return fmt.Errorf("could not create patch: %w", err)
				}
				for _, op := range patch {
					if op.Type == jsondiff.OperationTest {
						precondition = true
					}
					if precondition || strings.HasPrefix(op.Path, annotationKeyPathPrefix) {
						patchRetryable = true
					}
				}
				jsonpatch, err := json.Marshal(patch)
				if err != nil {
					return fmt.Errorf("could not marshal jsonpatch: %w", err)
				}
				updated, ierr = m.applicationBackend.Patch(ctx, incoming.Name, incoming.Namespace, jsonpatch)

				// Every path in this patch was built from the copy just read,
				// so if nothing has written to the object since, they all
				// still resolve and the server is rejecting the request
				// itself. Rereading would only rebuild the same patch.
				if patchRetryable && !precondition && errors.IsInvalid(ierr) {
					live, gerr := m.applicationBackend.Get(ctxForUpdate, incoming.Name, incoming.Namespace)
					if gerr == nil && live.ResourceVersion == existing.ResourceVersion {
						patchRetryable = false
					}
				}
			} else {
				if updateFn != nil {
					updateFn(existing, incomingCopy)
				}
				updated, ierr = m.applicationBackend.Update(ctx, existing)
			}
		}
		return ierr
	})
	return updated, originalOnCluster, err
}

// RemoveFinalizers will remove finalizers on an existing application
func (m *ApplicationManager) RemoveFinalizers(ctx context.Context, incoming *v1alpha1.Application) (*v1alpha1.Application, error) {
	updated, originalOnCluster, err := m.update(ctx, false, incoming, func(existing, _ *v1alpha1.Application) {
		existing.Finalizers = nil
	}, func(existing, _ *v1alpha1.Application) (jsondiff.Patch, error) {
		var err error
		var patch jsondiff.Patch
		target := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Finalizers: nil,
			},
		}
		source := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Finalizers: existing.Finalizers,
			},
		}
		patch, err = jsondiff.Compare(source, target, jsondiff.SkipCompact())
		return patch, err
	})
	if err == nil {
		logging.LogActionUpdate(log().WithField("application", incoming.QualifiedName()), "application", originalOnCluster, updated)
	}
	return updated, err
}

func (m *ApplicationManager) List(ctx context.Context, selector backend.ApplicationSelector) ([]v1alpha1.Application, error) {
	return m.applicationBackend.List(ctx, selector)
}

// ClearOperationState removes the operationState from an application's status.
func (m *ApplicationManager) ClearOperationState(ctx context.Context, app *v1alpha1.Application) error {
	logCtx := log().WithFields(logrus.Fields{
		"component":   "ClearOperationState",
		"application": app.Namespace + "/" + app.Name,
	})
	// Retrieve the current contents of the existing app, so we can log (roughly) what we are patching against. This is not used for the patch.
	origApp, err := m.applicationBackend.Get(ctx, app.Name, app.Namespace)
	if err != nil {
		// Log the error, but continue: this Get is optional, and there is no need to block the Patch
		logging.LogActionError(logCtx, "application", "clear-operation-state", app, err)
	}
	updated, err := m.applicationBackend.Patch(ctx, app.Name, app.Namespace,
		[]byte(`[{"op":"replace","path":"/status/operationState","value":null}]`))
	if err != nil {
		logging.LogActionError(logCtx, "application", "clear-operation-state", app, err)
		return err
	}
	logging.LogActionUpdate(logCtx, "application", origApp, updated)
	return nil
}

// restoreFromCache reports whether app drifted from the cached
// source-of-truth state and, if so, rewrites app to match it.
//
// Both the spec and the mirrored annotations are considered. Annotations the
// source of truth does not own are left untouched, so one that the peer's
// operator set locally survives the revert.
//
// The policy it reached that verdict under is returned with it, for the write
// to classify by. Letting the write classify afresh would undo the narrowing
// below: a key this declined to govern would be governed anyway, and deleted
// off the peer if the copy being reverted happens to predate it.
func (m *ApplicationManager) restoreFromCache(app *v1alpha1.Application, cached cache.ApplicationState) (bool, *manager.AnnotationPolicy, map[string]string) {
	specDrifted := !reflect.DeepEqual(cached.Spec, app.Spec)

	// One policy for the stamp check, the comparison and the restore below. A
	// list that changed between any two of them would mean deciding the
	// snapshot is current and then applying a different list to it.
	policy := m.annotationFilter.Policy()

	// The snapshot holds only the keys mirrored when it was taken, so after an
	// allow-list edit a key missing from it may never have been recorded
	// rather than deleted, and enforcing that would destroy a value the peer
	// holds. Only the keys the list governs are in doubt though: narrowing to
	// the built-in policy classifies those as ignored, leaving them untouched,
	// while drift in the rest is still corrected.
	if cached.AnnotationPolicy != policy.Generation() {
		policy = manager.BuiltInPolicy()
	}

	mirrored := policy.MirrorOnly(cached.Annotations)
	annotationsDrifted := !maps.Equal(mirrored, policy.MirrorOnly(app.Annotations))

	if !specDrifted && !annotationsDrifted {
		return false, policy, mirrored
	}

	app.Spec = cached.Spec
	app.Annotations = policy.RestoreMirrored(app.Annotations, mirrored)
	return true, policy, mirrored
}

// revertDrift writes the correction restoreFromCache decided on: the spec and
// the mirrored annotations come from the cache, everything else from the
// application as it stands now.
//
// It is built from the live read on each attempt rather than from app, which
// reached the drift callback by way of an informer and can be behind. Merging
// that copy in would carry its annotations over wholesale, replaying a
// trigger the local controller has since consumed or dropping one it has
// since been handed — neither of which is the drift being corrected.
func (m *ApplicationManager) revertDrift(ctx context.Context, app *v1alpha1.Application, spec v1alpha1.ApplicationSpec, mirrored map[string]string, policy *manager.AnnotationPolicy) error {
	logCtx := log().WithFields(logrus.Fields{
		"component":   "revertDrift",
		"application": app.QualifiedName(),
	})

	// The cache entry was found by source UID, but the write below finds the
	// application by name. A delete and recreate in between would write one
	// application's state onto another, so identity is rechecked per attempt.
	sourceUID := app.Annotations[manager.SourceUIDAnnotation]
	isSameApplication := func(existing *v1alpha1.Application) bool {
		if existing.Annotations[manager.SourceUIDAnnotation] == sourceUID {
			return true
		}
		logCtx.Debugf("Not reverting %s: it is no longer the application the correction was computed for",
			existing.QualifiedName())
		return false
	}

	// An empty patch is still a request: the server answers it with the stored
	// object, whose version belongs to whoever wrote last. Ignoring that one
	// would withhold their change from the peer — a refresh, say.
	corrected := true

	updated, originalOnCluster, err := m.update(ctx, false, app, func(existing, _ *v1alpha1.Application) {
		if !isSameApplication(existing) {
			corrected = false
			return
		}
		existing.Spec = *spec.DeepCopy()
		existing.Annotations = policy.RestoreMirrored(existing.Annotations, mirrored)
	}, func(existing, _ *v1alpha1.Application) (jsondiff.Patch, error) {
		if !isSameApplication(existing) {
			corrected = false
			return nil, nil
		}
		patch, err := jsondiff.Compare(
			&v1alpha1.Application{Spec: existing.Spec},
			&v1alpha1.Application{Spec: spec},
			jsondiff.SkipCompact(),
		)
		if err != nil {
			return nil, err
		}
		want := policy.RestoreMirrored(existing.Annotations, mirrored)
		full := append(annotationPatch(existing, want), patch...)
		corrected = len(full) > 0
		return full, nil
	})
	if err != nil {
		return err
	}
	if !corrected {
		return nil
	}

	// The correction is this component's own write, so it must not come back
	// round as an event the peer is told about.
	if ierr := m.IgnoreChange(updated.QualifiedName(), updated.ResourceVersion); ierr != nil {
		logCtx.Warnf("Could not ignore change %s for app %s: %v", updated.ResourceVersion, updated.QualifiedName(), ierr)
	}
	logging.LogActionUpdate(logCtx, "application", originalOnCluster, updated)
	return nil
}

// CacheState returns the part of app that the source of truth owns, for
// storing in the source cache so that later drift on the peer can be detected.
func (m *ApplicationManager) CacheState(app *v1alpha1.Application, pinnedPolicy ...*manager.AnnotationPolicy) cache.ApplicationState {
	// The snapshot and the generation stamped on it have to come from the same
	// list, or the stamp claims a completeness the snapshot does not have.
	// When the app came off an event, that has to be the list its annotations
	// were filtered under too, or the stamp vouches for keys the filter had
	// already dropped.
	policy := m.effectivePolicy(pinnedPolicy)
	return cache.ApplicationState{
		Spec:             app.Spec,
		Annotations:      policy.MirrorOnly(app.Annotations),
		AnnotationPolicy: policy.Generation(),
	}
}

// RevertManagedAppChanges compares the actual spec and mirrored annotations
// with the ones stored in cache. If they don't match, the application is
// reverted to be in sync with the cache, which is the same as the principal.
func (m *ApplicationManager) RevertManagedAppChanges(ctx context.Context, app *v1alpha1.Application, appCache *cache.ResourceCache[cache.ApplicationState]) bool {
	logCtx := log().WithFields(logrus.Fields{
		"component":       "RevertManagedAppChanges",
		"application":     app.QualifiedName(),
		"resourceVersion": app.ResourceVersion,
	})

	// Same as the autonomous case below: UpdateManagedApp used to refuse this
	// for anything but a managed agent, and revertDrift does not.
	sourceUID, exists := app.Annotations[manager.SourceUIDAnnotation]
	if exists && m.mode == manager.ManagerModeManaged && m.role == manager.ManagerRoleAgent {
		if cached, ok := appCache.Get(ty.UID(sourceUID)); ok {
			logCtx.Debugf("Application %s is available in agent cache", app.Name)

			if drifted, policy, mirrored := m.restoreFromCache(app, cached); drifted {
				logCtx.Infof("Reverting modifications done in application: %s", app.Name)
				if err := m.revertDrift(ctx, app, cached.Spec, mirrored, policy); err != nil {
					logCtx.Errorf("Unable to revert modifications done in application: %s. Error: %v", app.Name, err)
					return false
				}
				return true
			}
		} else {
			logCtx.Errorf("Application %s is not available in agent cache", app.Name)
		}
	}
	return false
}

// RevertAutonomousAppChanges compares the actual spec and mirrored
// annotations with the ones stored in cache. If they don't match, the
// application is reverted to be in sync with the cache, which is the same as
// the agent cluster.
func (m *ApplicationManager) RevertAutonomousAppChanges(ctx context.Context, app *v1alpha1.Application, appCache *cache.ResourceCache[cache.ApplicationState]) bool {
	logCtx := log().WithFields(logrus.Fields{
		"component":       "RevertAutonomousAppChanges",
		"application":     app.QualifiedName(),
		"resourceVersion": app.ResourceVersion,
	})

	// The principal holds the peer copy of an autonomous application, so only
	// it has anything to revert. The check used to fall out of
	// UpdateAutonomousApp refusing the write; revertDrift goes straight to
	// the backend, so it has to be made here.
	if m.role != manager.ManagerRolePrincipal {
		return false
	}

	sourceUID, exists := app.Annotations[manager.SourceUIDAnnotation]
	if !exists {
		return false
	}

	if cached, ok := appCache.Get(ty.UID(sourceUID)); ok {
		logCtx.Debugf("Application %s is available in agent cache", app.Name)

		if drifted, policy, mirrored := m.restoreFromCache(app, cached); drifted {
			logCtx.Infof("Reverting modifications to the application: %s", app.Name)
			if err := m.revertDrift(ctx, app, cached.Spec, mirrored, policy); err != nil {
				logCtx.Errorf("Unable to revert modifications done in application: %s. Error: %v", app.Name, err)
				return false
			}
			return true
		}
	} else {
		logCtx.Errorf("Application %s is not available in agent cache", app.Name)
	}

	return false
}

func log() *logrus.Entry {
	return logrus.WithField("component", "AppManager")
}

func (c AppConditionType) String() string {
	return string(c)
}
