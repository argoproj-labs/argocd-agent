// Copyright 2025 The argocd-agent Authors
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

package resync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/logging/logfields"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/manager/appproject"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	cloudevent "github.com/cloudevents/sdk-go/v2/event"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/workqueue"
)

// ErrSourceUIDNotFound is returned when a resource does not have the source UID annotation.
// Resources without this annotation are not managed by the agent and should be skipped.
var ErrSourceUIDNotFound = errors.New("source UID annotation not found")

// RequestHandler handles all the resync requests that are exchanged when the agent/principal process restarts.
// Depending on the agent mode, the sync messages are common to both the agent and the principal.
type RequestHandler struct {
	dynClient dynamic.Interface

	sendQ workqueue.TypedRateLimitingInterface[*cloudevent.Event]

	events *event.EventSource

	resources *resources.Resources

	log *logrus.Entry

	// role refers to the role of the current process, either 'principal'/'agent'
	role manager.ManagerRole

	namespace string

	// destinationBasedMapping indicates that applications should be looked up
	// by their actual namespace instead of assuming the agent name is the namespace.
	// This is used when destination-based mapping is enabled on the principal.
	destinationBasedMapping bool

	// ignoreUnmanagedApps indicates that resources without the source UID annotation
	// should be silently skipped during resync instead of causing an error.
	ignoreUnmanagedApps bool

	// principalUID is stamped on outgoing events so that agents can detect
	// principal transitions during resync after a failover.
	principalUID string

	// peerNamespace is the Kubernetes namespace where the peer (agent or principal)
	// is installed. Used with destinationBasedMapping to remap namespaces
	// during resync lookups when agent and principal are in different namespaces.
	peerNamespace string

	// annotationFilter decides which Application annotations the source of
	// truth owns, and therefore which ones resync compares; see
	// resourceChecksum. Nil compares the spec alone.
	annotationFilter *manager.AnnotationFilter

	// appOwnerResolver resolves the name of the agent an Application is mapped
	// to. It is only set by the principal, which needs it to verify that a
	// resync request from an agent refers to one of that agent's own
	// Applications. It is nil on agents, where resync requests always come
	// from the principal and no such check applies.
	appOwnerResolver func(app *v1alpha1.Application) string
}

func NewRequestHandler(dynClient dynamic.Interface, queue workqueue.TypedRateLimitingInterface[*cloudevent.Event], events *event.EventSource, resources *resources.Resources, log *logrus.Entry, role manager.ManagerRole, namespace string) *RequestHandler {
	return &RequestHandler{
		dynClient: dynClient,
		sendQ:     queue,
		events:    events,
		log:       log,
		resources: resources,
		role:      role,
		namespace: namespace,
	}
}

// WithPrincipalUID sets the principal identity that will be stamped on all
// outgoing events during resync. Required for agents to correctly handle
// principal transitions after failover.
func (r *RequestHandler) WithPrincipalUID(uid string) *RequestHandler {
	r.principalUID = uid
	return r
}

// WithDestinationBasedMapping sets whether destination-based mapping is enabled.
func (r *RequestHandler) WithDestinationBasedMapping(enabled bool) *RequestHandler {
	r.destinationBasedMapping = enabled
	return r
}

// WithPeerNamespace sets the namespace of the peer (agent or principal).
func (r *RequestHandler) WithPeerNamespace(ns string) *RequestHandler {
	r.peerNamespace = ns
	return r
}

// WithAppOwnerResolver sets the function used to resolve which agent an
// Application is mapped to. Only the principal sets this; it must be the same
// predicate the principal uses to route Applications to agents, so that the
// ownership check can never reject a legitimate request.
func (r *RequestHandler) WithAppOwnerResolver(fn func(app *v1alpha1.Application) string) *RequestHandler {
	r.appOwnerResolver = fn
	return r
}

// WithAnnotationFilter sets the filter that decides which Application
// annotations the source of truth owns. Both peers must be given one, and
// they must agree, or every resync will report a difference.
func (r *RequestHandler) WithAnnotationFilter(f *manager.AnnotationFilter) *RequestHandler {
	r.annotationFilter = f
	return r
}

// WithIgnoreUnmanagedApps sets whether resources without the source UID annotation
// should be silently skipped during resync. When enabled, unmanaged resources
// (those not created via the agent) will be ignored instead of causing errors.
func (r *RequestHandler) WithIgnoreUnmanagedApps(enabled bool) *RequestHandler {
	r.ignoreUnmanagedApps = enabled
	return r
}

func (r *RequestHandler) ProcessSyncedResourceListRequest(agentName string, req *event.RequestSyncedResourceList) error {
	r.log.Trace("Received a request for synced resource list event")

	if r.resources == nil || r.resources.Len() == 0 {
		r.log.Trace("No resources found for this agent. Skip sending synced resources")
		return nil
	}

	checksum := r.resources.Checksum()
	if bytes.Equal(req.Checksum, checksum) {
		r.log.Info("Agent and Principal checksums match. Skip sending synced resources")
		return nil
	}

	// At this stage we know that the agent and the principal are out of sync.
	// We need to send synced resources to the agent.

	r.log.Info("Agent and Principal checksums don't match, sending synced resource event for each resource")

	resources := r.resources.GetAll()
	for _, res := range resources {
		ev, err := r.events.SyncedResourceEvent(res)
		if err != nil {
			return fmt.Errorf("failed to create synced resource event: %w", err)
		}

		r.log.WithField(logfields.Name, res.Name).WithField(logfields.Kind, res.Kind).Trace("Sent synced resource event")
		r.sendQ.Add(ev)
	}

	return nil
}

func (r *RequestHandler) ProcessIncomingSyncedResource(ctx context.Context, incoming *event.SyncedResource, agentID string) error {
	logCtx := r.log.WithFields(logrus.Fields{
		logfields.Kind:      incoming.Kind,
		logfields.Namespace: incoming.Namespace,
		logfields.Name:      incoming.Name,
		logfields.UID:       incoming.UID,
	})

	logCtx.Trace("Received a synced resource event")

	var reqUpdate *event.RequestUpdate

	gvr, err := getGroupVersionResource(incoming.Kind)
	if err != nil {
		return err
	}

	// Determine the local namespace for the lookup. Non-Application kinds
	// always live in the Argo CD namespace regardless of what the peer reports.
	lookupNamespace := incoming.Namespace
	switch incoming.Kind {
	case "AppProject", "Repository", "GPGKey":
		lookupNamespace = r.namespace
	case "Application":
		// For Applications with destination-based mapping, remap the namespace
		// if the app exists in the peer's namespace
		if r.destinationBasedMapping {
			if r.peerNamespace == "" {
				return fmt.Errorf("peer namespace is not set, cannot remap application %s", incoming.Name)
			}

			if incoming.Namespace == r.peerNamespace {
				lookupNamespace = r.namespace
			}
		}
	}

	// Check if the given resource exists locally
	resClient := r.dynClient.Resource(gvr)
	res, err := resClient.Namespace(lookupNamespace).Get(ctx, incoming.Name, v1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}

		// The incoming app is not found locally
		reqUpdate = event.NewRequestUpdate(incoming.Name, incoming.Namespace, incoming.Kind, "", nil)
	} else {
		reqUpdate, err = newRequestUpdateFromObject(res, incoming.Kind, r.peerNamespace, r.mirroredAnnotations(res))
		if err != nil {
			if errors.Is(err, ErrSourceUIDNotFound) && r.ignoreUnmanagedApps {
				logCtx.WithField(logfields.Name, res.GetName()).Debug("skipping resource without source UID annotation")
				return nil
			}
			return fmt.Errorf("newRequestUpdateFromObject failed: %w", err)
		}
	}

	reqUpdateEvent, err := r.events.RequestUpdateEvent(reqUpdate)
	if err != nil {
		return err
	}

	r.sendQ.Add(reqUpdateEvent)
	logCtx.Trace("Sent a request update event after processing the synced resource request")

	return nil
}

func (r *RequestHandler) ProcessIncomingResourceResyncRequest(ctx context.Context, queueID string) error {
	r.log.Trace("Received a request for resource resync")

	resources := r.resources.GetAll()
	for _, resource := range resources {
		logCtx := logCtxForResourceKey(r.log, resource)
		if err := r.sendRequestUpdate(ctx, resource); err != nil {
			logCtx.WithError(err).Error("Failed to send request update")
			continue
		}
		logCtx.Trace("Sent a request update event")
	}

	return nil
}

func (r *RequestHandler) SendRequestUpdates(ctx context.Context) {
	resources := r.resources.GetAll()
	for _, resource := range resources {
		logCtx := logCtxForResourceKey(r.log, resource)
		if err := r.sendRequestUpdate(ctx, resource); err != nil {
			logCtx.WithError(err).Error("Failed to send request update")
			continue
		}
	}
}

func (r *RequestHandler) sendRequestUpdate(ctx context.Context, resource resources.ResourceKey) error {
	gvr, err := getGroupVersionResource(resource.Kind)
	if err != nil {
		return err
	}

	resClient := r.dynClient.Resource(gvr)
	res, err := resClient.Namespace(resource.Namespace).Get(ctx, resource.Name, v1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get resource: %w", err)
	}
	logCtx := logCtxForResourceKey(r.log, resource)
	reqUpdate, err := newRequestUpdateFromObject(res, resource.Kind, r.peerNamespace, r.mirroredAnnotations(res))
	if err != nil {
		if errors.Is(err, ErrSourceUIDNotFound) && r.ignoreUnmanagedApps {
			logCtx.Debug("skipping resource without source UID annotation")
			return nil
		}
		return fmt.Errorf("failed to construct a request update from resource %s: %w", resource.Name, err)
	}

	ev, err := r.events.RequestUpdateEvent(reqUpdate)
	if err != nil {
		return fmt.Errorf("failed to create request update event: %w", err)
	}

	r.sendQ.Add(ev)
	logCtx.Trace("Sent a request update event")
	return nil
}

func (r *RequestHandler) ProcessRequestUpdateEvent(ctx context.Context, agentName string, agentMode types.AgentMode, reqUpdate *event.RequestUpdate) error {
	logCtx := logCtxForRequestUpdate(r.log, reqUpdate)

	logCtx.Trace("Received a request for the resource update event")

	// Sanity test:
	// Principal should only accept 'request-update' events from managed agent
	// Autonomous agent can accept request-update events
	// Managed agent should never accept request-update events
	// Agent mode should be set
	if r.role == manager.ManagerRolePrincipal && agentMode != types.AgentModeManaged {
		return fmt.Errorf("principal should only process requestUpdate events from managed mode agents")
	} else if r.role == manager.ManagerRoleAgent && agentMode != types.AgentModeAutonomous {
		return fmt.Errorf("managed mode agents should not process requestUpdate events; only autonomous agents should process them")
	} else if agentMode == types.AgentModeUnknown {
		return fmt.Errorf("agent mode is unknown")
	}

	gvr, err := getGroupVersionResource(reqUpdate.Kind)
	if err != nil {
		return err
	}

	// Depending on the role, the namespace of the resource may be different.
	namespace := r.namespace
	switch reqUpdate.Kind {
	case "AppProject", "Repository", "GPGKey":
		// AppProjects, Repositories, and GPG keys always live in the Argo CD namespace
		// regardless of whether this is principal or agent
		namespace = r.namespace
	case "Application":
		if r.role == manager.ManagerRolePrincipal {
			if r.destinationBasedMapping {
				// With destination-based mapping, applications can be in any namespace
				// on the principal. The agent's newRequestUpdateFromObject resolves
				// the reqUpdate.Namespace to the correct principal-side namespace
				// based on the presence of the NamespaceRemappedAnnotation.
				namespace = reqUpdate.Namespace
			} else {
				// With namespace-based mapping, applications on the principal are in the agent's namespace
				namespace = agentName
			}
		} else {
			// Applications on autonomous agents live in the agent's Argo CD namespace
			namespace = r.namespace
		}
	}

	// Check if the given resource exists locally
	resClient := r.dynClient.Resource(gvr)
	res, err := resClient.Namespace(namespace).Get(ctx, reqUpdate.Name, v1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}

		logCtx.Trace("Resource not found on the source namespace")

		// The resource doesn't exist on the source. So, send a delete event to remove the orphaned resource from the peer.
		return r.handleDeletedResource(logCtx, reqUpdate)
	}

	// Verify the Application really is mapped to the requesting agent before
	// replying with its spec, otherwise any managed agent could read (and keep resyncing)
	// another agent's Applications.
	//
	// This deliberately only applies to the principal: ProcessRequestUpdateEvent
	// is shared with autonomous agents, which legitimately receive request
	// updates from the principal and must not be subjected to this check.
	if r.role == manager.ManagerRolePrincipal && reqUpdate.Kind == "Application" && r.destinationBasedMapping {
		owner, isRelevant, err := r.isApplicationRelevant(logCtx, agentName, res)
		if err != nil {
			return err
		}
		if !isRelevant {
			if owner == "" {
				// Ownership is inconclusive - for example the destination was
				// momentarily cleared mid-edit.
				logCtx.Trace("Could not determine the owner of the application, leaving the agent's copy alone")
				return nil
			}

			// The application belongs to a different agent, so the requester
			// is holding a stale copy - send a delete event to remove the orphaned resource from the peer.
			logCtx.WithField("owner", owner).Trace("Sending a request to delete the stale application")
			return r.handleDeletedResource(logCtx, reqUpdate)
		}
	}

	// If the resource is AppProject/Repository, we need to ensure that it is still relevant with the current AppProject rules.
	if r.role == manager.ManagerRolePrincipal && (reqUpdate.Kind == "AppProject" || reqUpdate.Kind == "Repository") {
		err, isRelevant := r.isAppProjectRelevant(ctx, logCtx, agentName, reqUpdate, res)
		if err != nil {
			return err
		}

		if !isRelevant {
			logCtx.Trace("AppProject/Repository no longer relevant to the agent. Sent a delete event to remove the resource")
			return nil
		}
	}

	// The resource exists on the source. Compare the checksum and check if we need to send a SpecUpdate event.
	checksum, err := resourceChecksum(res, r.mirroredAnnotations(res))
	if err != nil {
		return fmt.Errorf("failed to generate checksum for resource %s/%s: %w", res.GetKind(), res.GetName(), err)
	}

	// Do nothing if the incoming spec and the existing spec matches
	if bytes.Equal(checksum[:], reqUpdate.Checksum) {
		logCtx.Trace("Checksum of the incoming request update matches with the local resource")
		return nil
	}

	logCtx.Trace("Checksums do not match. Sending a specUpdate event")

	return r.handleUpdatedResource(logCtx, reqUpdate, res, agentName, agentMode)
}

func (r *RequestHandler) handleUpdatedResource(logCtx *logrus.Entry, reqUpdate *event.RequestUpdate, res *unstructured.Unstructured, agentName string, agentMode types.AgentMode) error {

	// Sanity test the context of this function call
	if r.role == manager.ManagerRolePrincipal && agentMode != types.AgentModeManaged {
		return fmt.Errorf("principal should only send specupdates to managed mode agents, not autonomous")
	} else if r.role == manager.ManagerRoleAgent && agentMode != types.AgentModeAutonomous {
		return fmt.Errorf("managed mode agents should not send specupdates; only autonomous agents")
	} else if agentMode == types.AgentModeUnknown {
		return fmt.Errorf("agent mode is unknown")
	}

	resBytes, err := res.MarshalJSON()
	if err != nil {
		return err
	}

	switch reqUpdate.Kind {
	case "Application":
		app := &v1alpha1.Application{}
		err := json.Unmarshal(resBytes, app)
		if err != nil {
			return err
		}

		ev := r.events.ApplicationEvent(event.SpecUpdate, app)
		r.stampPrincipalUID(ev)
		logCtx.Trace("Sending a request to update the application")
		r.sendQ.Add(ev)

	case "AppProject":
		appProject := &v1alpha1.AppProject{}
		err := json.Unmarshal(resBytes, appProject)
		if err != nil {
			return err
		}

		// The principal narrows an AppProject down to what is relevant for a
		// managed agent. An autonomous agent sends its AppProject as it is,
		// like it does for live updates, because the principal translates the
		// destinations itself and would otherwise be left with none.
		if r.role == manager.ManagerRolePrincipal {
			*appProject = appproject.AgentSpecificAppProject(*appProject, agentName, r.destinationBasedMapping, agentMode)
		}
		ev := r.events.AppProjectEvent(event.SpecUpdate, appProject)
		logCtx.Trace("Sending a request to update the appProject")
		r.sendQ.Add(ev)

	case "GPGKey":
		cm := &corev1.ConfigMap{}
		err := json.Unmarshal(resBytes, cm)
		if err != nil {
			return err
		}

		ev := r.events.GPGKeyEvent(event.SpecUpdate, cm)
		logCtx.Trace("Sending a request to update the GPG key ConfigMap")
		r.sendQ.Add(ev)
	default:
		return fmt.Errorf("unknown resource Kind: %s", reqUpdate.Kind)
	}

	return nil
}

func (r *RequestHandler) stampPrincipalUID(ev *cloudevent.Event) {
	if r.principalUID != "" {
		event.SetPrincipalUID(ev, r.principalUID)
	}
}

// isApplicationRelevant reports whether the Application res is mapped to
// agentName, i.e. whether the principal would route this Application to that
// agent in the first place.
//
// The resolved owner is returned alongside, so the caller can tell "this
// belongs to a different agent" (owner set) apart from "ownership could not
// be determined" (owner empty). Those warrant different responses: the former
// means the requester is holding a stale copy, the latter is inconclusive and
// must not be acted on destructively.
func (r *RequestHandler) isApplicationRelevant(logCtx *logrus.Entry, agentName string, res *unstructured.Unstructured) (owner string, relevant bool, err error) {
	if r.appOwnerResolver == nil {
		return "", true, nil
	}

	resBytes, err := res.MarshalJSON()
	if err != nil {
		return "", false, err
	}

	app := &v1alpha1.Application{}
	if err := json.Unmarshal(resBytes, app); err != nil {
		return "", false, fmt.Errorf("could not unmarshal application for ownership check: %w", err)
	}

	owner = r.appOwnerResolver(app)
	if owner != agentName {
		logCtx.WithField("owner", owner).Trace("Application is not mapped to the requesting agent")
		return owner, false, nil
	}

	return owner, true, nil
}

// isAppProjectRelevant checks if the incoming AppProject/Repository is still relevant to the agent based on the AppProject rules.
// If the AppProject/Repository is no longer relevant to the agent, it sends a delete event to remove the orphaned resource from the peer.
func (r *RequestHandler) isAppProjectRelevant(ctx context.Context, logCtx *logrus.Entry, agentName string, reqUpdate *event.RequestUpdate, res *unstructured.Unstructured) (error, bool) {
	resBytes, err := res.MarshalJSON()
	if err != nil {
		return err, false
	}

	switch reqUpdate.Kind {
	case "AppProject":
		appProject := &v1alpha1.AppProject{}
		err := json.Unmarshal(resBytes, appProject)
		if err != nil {
			return err, false
		}

		if appproject.DoesAgentMatchWithProject(agentName, *appProject, r.destinationBasedMapping) {
			// The AppProject is still relevant to the agent
			logCtx.Trace("AppProject is still relevant to the agent")
			return nil, true
		}

		// The AppProject is no longer relevant to the agent. Send a delete event to remove the orphaned resource from the peer.
		ev := r.events.AppProjectEvent(event.Delete, appProject)
		logCtx.Trace("Sending a request to delete the orphaned appProject")
		r.sendQ.Add(ev)
		return nil, false

	case "Repository":
		repository := &corev1.Secret{}
		err := json.Unmarshal(resBytes, repository)
		if err != nil {
			return err, false
		}

		projectNameBytes := repository.Data["project"]
		projectName := string(projectNameBytes)
		if projectName == "" {
			return fmt.Errorf("project name not found for repository: %s", repository.GetName()), false
		}

		gvr, err := getGroupVersionResource("AppProject")
		if err != nil {
			return err, false
		}

		resClient := r.dynClient.Resource(gvr)
		unres, err := resClient.Namespace(repository.GetNamespace()).Get(ctx, projectName, v1.GetOptions{})
		if err != nil {
			return err, false
		}

		unresBytes, err := unres.MarshalJSON()
		if err != nil {
			return err, false
		}

		appProject := &v1alpha1.AppProject{}
		err = json.Unmarshal(unresBytes, appProject)
		if err != nil {
			return err, false
		}

		if appproject.DoesAgentMatchWithProject(agentName, *appProject, r.destinationBasedMapping) {
			// The AppProject is still relevant to the agent
			logCtx.Trace("AppProject is still relevant to the agent. Checking the repository for updates")
			return nil, true
		}

		// The Repository is no longer relevant to the agent. Send a delete event to remove the orphaned resource from the peer.
		ev := r.events.RepositoryEvent(event.Delete, repository)
		logCtx.Trace("Sending a request to delete the orphaned repository")
		r.sendQ.Add(ev)
		return nil, false

	default:
		return fmt.Errorf("unknown resource Kind: %s", reqUpdate.Kind), false
	}
}

func (r *RequestHandler) handleDeletedResource(logCtx *logrus.Entry, reqUpdate *event.RequestUpdate) error {
	switch reqUpdate.Kind {
	case "Application":
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      reqUpdate.Name,
				Namespace: reqUpdate.Namespace,
				UID:       ktypes.UID(reqUpdate.UID),
			},
		}

		ev := r.events.ApplicationEvent(event.Delete, app)
		r.stampPrincipalUID(ev)
		logCtx.Trace("Sending a request to delete the orphaned application")
		r.sendQ.Add(ev)
		return nil

	case "AppProject":
		appProject := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      reqUpdate.Name,
				Namespace: reqUpdate.Namespace,
				UID:       ktypes.UID(reqUpdate.UID),
			},
		}
		ev := r.events.AppProjectEvent(event.Delete, appProject)
		logCtx.Trace("Sending a request to delete the orphaned appProject")
		r.sendQ.Add(ev)
		return nil

	case "GPGKey":
		cm := &corev1.ConfigMap{
			ObjectMeta: v1.ObjectMeta{
				Name:      reqUpdate.Name,
				Namespace: reqUpdate.Namespace,
				UID:       ktypes.UID(reqUpdate.UID),
			},
		}
		ev := r.events.GPGKeyEvent(event.Delete, cm)
		logCtx.Trace("Sending a request to delete the orphaned GPG key ConfigMap")
		r.sendQ.Add(ev)
		return nil
	default:
		return fmt.Errorf("unknown resource Kind: %s", reqUpdate.Kind)
	}
}

func newRequestUpdateFromObject(res *unstructured.Unstructured, kind string, peerNamespace string, mirroredAnnotations map[string]string) (*event.RequestUpdate, error) {
	// RequestUpdate is always sent by the peer. So, the object must have the source UID annotation
	annotations := res.GetAnnotations()
	sourceUID, ok := annotations[manager.SourceUIDAnnotation]
	if !ok {
		return nil, ErrSourceUIDNotFound
	}

	checksum, err := resourceChecksum(res, mirroredAnnotations)
	if err != nil {
		return nil, fmt.Errorf("failed to generate checksum for resource %s/%s: %w", res.GetKind(), res.GetName(), err)
	}

	namespace := res.GetNamespace()
	if _, found := annotations[manager.NamespaceRemappedAnnotation]; found && kind == "Application" {
		if peerNamespace == "" {
			return nil, fmt.Errorf("peer namespace is not set, cannot remap application %s", res.GetName())
		}
		namespace = peerNamespace
	}

	reqUpdate := event.NewRequestUpdate(res.GetName(), namespace, kind, sourceUID, checksum[:])
	return reqUpdate, nil
}

func getGroupVersionResource(kind string) (schema.GroupVersionResource, error) {
	switch kind {
	case "Application":
		return schema.GroupVersionResource{
			Group:    "argoproj.io",
			Resource: "applications",
			Version:  "v1alpha1",
		}, nil
	case "AppProject":
		return schema.GroupVersionResource{
			Group:    "argoproj.io",
			Resource: "appprojects",
			Version:  "v1alpha1",
		}, nil
	case "Repository":
		return schema.GroupVersionResource{
			Group:    "",
			Resource: "secrets",
			Version:  "v1",
		}, nil
	case "GPGKey":
		return schema.GroupVersionResource{
			Group:    "",
			Resource: "configmaps",
			Version:  "v1",
		}, nil
	default:
		return schema.GroupVersionResource{}, fmt.Errorf("unexpected Kind: %s", kind)
	}
}

// mirroredAnnotations returns the annotations of res that the source of truth
// owns, or nil when none apply. Only an Application carries them.
func (r *RequestHandler) mirroredAnnotations(res *unstructured.Unstructured) map[string]string {
	if r.annotationFilter == nil || res.GetKind() != "Application" {
		return nil
	}
	return r.annotationFilter.MirrorOnly(res.GetAnnotations())
}

// resourceChecksum identifies the synchronised content of res: its spec, plus
// the annotations the source of truth owns.
//
// The annotations are mirrored onto the peer just as the spec is, so a
// spec-only checksum reports a resource that has drifted in one of them as
// identical on both sides. Nothing else would catch it: an agent that
// restarts while an annotation is drifted caches the drifted value as the
// desired state.
//
// A resource with no mirrored annotations keeps the plain spec checksum, so
// peers only ever disagree over resources that carry one.
func resourceChecksum(res *unstructured.Unstructured, mirroredAnnotations map[string]string) ([]byte, error) {
	checksum, err := generateSpecChecksum(res)
	if err != nil {
		return nil, err
	}
	if len(mirroredAnnotations) == 0 {
		return checksum, nil
	}
	// Marshalling a map[string]string sorts the keys, so the result does not
	// depend on map iteration order.
	annotationBytes, err := json.Marshal(mirroredAnnotations)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal mirrored annotations of %s/%s: %w", res.GetKind(), res.GetName(), err)
	}
	combined := sha256.Sum256(append(checksum, annotationBytes...))
	return combined[:], nil
}

func generateSpecChecksum(resObj *unstructured.Unstructured) ([]byte, error) {
	res := resObj.DeepCopy()

	var resSpec any
	var ok bool
	if res.GetKind() == "Secret" || res.GetKind() == "ConfigMap" {
		resSpec, ok = res.Object["data"]
		if !ok {
			if res.GetKind() == "ConfigMap" {
				logrus.Debugf("ConfigMap %s has no data field, using empty map for checksum", res.GetName())
				resSpec = map[string]any{}
			} else {
				return nil, fmt.Errorf("data field not found for resource: %s", res.GetName())
			}
		}
	} else {
		resSpec, ok = res.Object["spec"]
		if !ok {
			return nil, fmt.Errorf("spec field not found for resource: %s", res.GetName())
		}
	}

	specMap, ok := resSpec.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unable to convert the spec object of %s:%s to a map", res.GetKind(), res.GetName())
	}

	// The destination field will be modified to "in-cluster" by the agent.
	// Principal and the agent checksums will differ if we don't remove the destination field.
	delete(specMap, "destination")

	specBytes, err := json.Marshal(resSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal application spec: %w", err)
	}

	checksum := sha256.Sum256(specBytes)

	return checksum[:], nil
}

func logCtxForResourceKey(logCtx *logrus.Entry, resource resources.ResourceKey) *logrus.Entry {
	return logCtx.WithFields(logrus.Fields{
		logfields.UID:       resource.UID,
		logfields.Name:      resource.Name,
		logfields.Kind:      resource.Kind,
		logfields.Namespace: resource.Namespace,
	})
}

func logCtxForRequestUpdate(logCtx *logrus.Entry, reqUpdate *event.RequestUpdate) *logrus.Entry {
	return logCtx.WithFields(logrus.Fields{
		logfields.UID:       reqUpdate.UID,
		logfields.Name:      reqUpdate.Name,
		logfields.Kind:      reqUpdate.Kind,
		logfields.Namespace: reqUpdate.Namespace,
	})
}
