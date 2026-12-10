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

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/auth"
	"github.com/argoproj-labs/argocd-agent/internal/backend"
	"github.com/argoproj-labs/argocd-agent/internal/checkpoint"
	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/event/targets"
	"github.com/argoproj-labs/argocd-agent/internal/logging"
	"github.com/argoproj-labs/argocd-agent/internal/logging/logfields"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/manager/application"
	"github.com/argoproj-labs/argocd-agent/internal/metrics"
	"github.com/argoproj-labs/argocd-agent/internal/resync"
	"github.com/argoproj-labs/argocd-agent/internal/tracing"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/glob"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

/*
This file contains a collection of callbacks to process inbound events.

Inbound events are those coming through our gRPC interface, e.g. those that
were received from a server.
*/

const defaultResourceRequestTimeout = 5 * time.Second

// defaultResourceProxyConcurrency is the default number of resource requests
// the agent is willing to process concurrently. The control plane's cluster
// cache sync issues one discovery request per API group in a burst, so this
// should be high enough to absorb such a burst without queueing. It can be
// overridden with the ARGOCD_AGENT_RESOURCE_PROXY_CONCURRENCY environment
// variable.
const defaultResourceProxyConcurrency = 50

func (a *Agent) processIncomingEvent(ev *event.Event) error {
	// Extract trace context from the incoming event
	ctx := tracing.ExtractTraceContext(a.context, ev.CloudEvent())

	// Create trace span for incoming event processing, continuing the trace from principal
	spanName := fmt.Sprintf("%s.%s", ev.Target().String(), ev.Type().String())
	ctx, span := tracing.Tracer().Start(ctx, spanName,
		trace.WithAttributes(
			tracing.AttrEventType.String(string(ev.Type())),
			tracing.AttrEventTarget.String(ev.Target().String()),
			tracing.AttrEventID.String(ev.EventID()),
			tracing.AttrResourceUID.String(ev.ResourceID()),
			tracing.AttrAgentMode.String(a.mode.String()),
			tracing.AttrComponentType.String("agent"),
		),
	)
	defer span.End()

	// Start measuring time for event processing
	cp := checkpoint.NewCheckpoint("process_recv_queue")

	if a.metrics != nil {
		if sentAt := event.SentAt(ev.CloudEvent()); sentAt != nil {
			a.metrics.PropagationLatency.WithLabelValues(ev.Target().String()).Observe(time.Since(*sentAt).Seconds())
		}
	}

	status := metrics.EventProcessingSuccess

	// Start checkpoint step
	cp.Start(ev.Target().String())

	var err error
	switch ev.Target() {
	case targets.Application:
		err = a.processIncomingApplication(ev)
	case targets.AppProject:
		err = a.processIncomingAppProject(ev)
	case targets.Repository:
		err = a.processIncomingRepository(ev)
	case targets.GPGKey:
		err = a.processIncomingGPGKey(ev)
	case targets.Resource:
		// Process resource requests in separate goroutines, so that a burst
		// of them does not serialize on the event thread. The control plane
		// syncing its cluster cache issues one discovery request per API
		// group, and each request blocks on a round trip to the local API
		// server; served one at a time, total latency grows linearly with
		// the number of API groups and trips the control plane's timeouts.
		// Concurrency is bounded by a semaphore to protect the local API
		// server.
		select {
		case a.resourceProcSem <- struct{}{}:
		case <-a.context.Done():
			return nil
		}
		go func() {
			defer func() { <-a.resourceProcSem }()
			_, resourceSpan := tracing.Tracer().Start(ctx, "resource.async_processing")
			defer resourceSpan.End()
			resErr := a.processIncomingResourceRequest(ev)
			if resErr != nil {
				tracing.RecordError(resourceSpan, resErr)
				a.logGrpcEvent().WithError(resErr).Errorf("Unable to process incoming resource request event")
			} else {
				tracing.SetSpanOK(resourceSpan)
			}
		}()
	case targets.ResourceResync:
		err = a.processIncomingResourceResyncEvent(ev)
	case targets.Redis:
		go func() {
			// Process request in a separate go routine, to avoid blocking the event thread on redis I/O
			_, redisSpan := tracing.Tracer().Start(ctx, "redis.async_processing")
			defer redisSpan.End()
			err := a.processIncomingRedisRequest(ev)
			if err != nil {
				tracing.RecordError(redisSpan, err)
				a.logGrpcEvent().WithError(err).Errorf("Unable to process incoming redis event")
			} else {
				tracing.SetSpanOK(redisSpan)
			}
		}()
	case targets.ContainerLog:
		err = a.processIncomingContainerLogRequest(ev)
	case targets.Terminal:
		// Process terminal request in a separate goroutine to avoid blocking the event thread
		go func() {
			if termErr := a.processIncomingTerminalRequest(ev); termErr != nil && !isShellNotFoundError(termErr) {
				a.logGrpcEvent().WithError(termErr).Errorf("Unable to process incoming terminal event")
			}
		}()
	default:
		err = fmt.Errorf("unknown event target - processIncomingEvent: %s", ev.Target())
	}

	cp.End()

	if err != nil {
		tracing.RecordError(span, err)
	} else {
		tracing.SetSpanOK(span)
	}

	if a.metrics != nil {
		if err != nil {
			// ignore EventDiscarded errors for metrics
			if event.IsEventDiscarded(err) {
				status = metrics.EventProcessingDiscarded
			} else {
				status = metrics.EventProcessingFail
				a.metrics.AgentErrors.WithLabelValues(ev.Target().String()).Inc()
			}
		}

		// store time taken by agent to process event in metrics
		a.metrics.EventProcessingTime.WithLabelValues(string(status), string(a.mode), ev.Target().String()).Observe(cp.Duration().Seconds())
	}

	return err
}

func (a *Agent) processIncomingApplication(ev *event.Event) error {
	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method":      "processIncomingApplication",
		"event_id":    ev.EventID(),
		"resource_id": ev.ResourceID(),
	})
	incomingApp, err := ev.Application()
	if err != nil {
		return err
	}

	// Drop annotations that must not be established locally. A principal
	// running an older version does not filter them on the way out, so an
	// event can still carry them.
	//
	// One allow list for the whole event: the filter, the cached snapshot and
	// the write all have to agree, or a reload in between makes a key the
	// filter stripped look to the merge like one the principal deleted.
	policy := a.appManager.AnnotationPolicy()
	a.appManager.FilterIncomingAnnotations(incomingApp, policy)

	// Determine the target namespace for the application.
	// When destination-based mapping is enabled and the agent is in a different
	// namespace than the principal, getTargetNamespaceForApp falls back to the
	// agent's own namespace.
	targetNamespace := a.getTargetNamespaceForApp(incomingApp)
	incomingApp.SetNamespace(targetNamespace)

	principalUID := event.PrincipalUID(ev.CloudEvent())

	var identity *application.IdentityCompareResult

	if a.mode == types.AgentModeManaged {
		// Carry the principal identity from the CloudEvent extension into the
		// Application annotations so that downstream managed update paths
		// (including the normal UpdateManagedApp) can adopt it on pre-upgrade
		// resources.
		if principalUID != "" {
			if incomingApp.Annotations == nil {
				incomingApp.Annotations = make(map[string]string)
			}
			incomingApp.Annotations[manager.PrincipalUIDAnnotation] = principalUID
		}

		identity, err = a.appManager.CompareIdentity(a.context, incomingApp, principalUID)
		if err != nil {
			return fmt.Errorf("failed to compare identity of app: %w", err)
		}

		if identity.ExistingMissingSourceUID && ev.Type() != event.Create {
			return fmt.Errorf("source UID annotation is not found for app: %s", incomingApp.Name)
		}

		// In managed mode, Drop ownerReferences from the incoming resource
		// This can lead to garbage-collection of the resource on the agent cluster, if referenced owner is missing. For example, AppSet
		incomingApp.OwnerReferences = nil
	}

	switch ev.Type() {
	case event.Create:
		if a.mode == types.AgentModeManaged {
			err = a.syncManagedApplication(logCtx, incomingApp, identity, principalUID, policy)
		} else {
			_, err = a.createApplication(incomingApp, principalUID, policy)
			if err != nil {
				logging.LogActionError(logCtx, "application", "create", incomingApp, err)
			}
		}
	case event.SpecUpdate:
		if a.mode == types.AgentModeManaged {
			err = a.syncManagedApplication(logCtx, incomingApp, identity, principalUID, policy)
		} else {
			_, err = a.updateApplication(incomingApp, policy)
			if err != nil {
				logging.LogActionError(logCtx, "application", "update", incomingApp, err)
			}
		}
	case event.SetOperation:
		logCtx.Trace("Received a SetOperation event")
		if a.mode == types.AgentModeManaged {
			if !identity.Exists {
				return fmt.Errorf("refusing SetOperation: app %s does not exist", incomingApp.QualifiedName())
			}
			if !identity.SourceUIDMatch {
				return fmt.Errorf("refusing SetOperation: source UID mismatch for app %s", incomingApp.QualifiedName())
			}
		}

		_, err = a.appManager.SetOperation(a.context, incomingApp)
		if err != nil {
			logging.LogActionError(logCtx, "application", "set-operation", incomingApp, err)
		}
	case event.TerminateOperation:
		logCtx.Trace("Received a TerminateOperation event")
		_, err = a.appManager.TerminateOperation(a.context, incomingApp)
		if err != nil {
			logging.LogActionError(logCtx, "application", "terminate-operation", incomingApp, err)
		}
	case event.Delete:
		err = a.deleteApplicationFromEvent(incomingApp, principalUID)
		if err != nil {
			logging.LogActionError(logCtx, "application", "delete", incomingApp, err)
		}
	default:
		logCtx.Warnf("Received an unknown event: %s. Protocol mismatch?", ev.Type())
	}

	return err
}

// rewriteDestinationForManagedAgent sets the destination to in-cluster, matching
// the normal managed-agent create/update path. Without this, transition updates
// would leave the principal-side destination on the agent's Application.
func (a *Agent) rewriteDestinationForManagedAgent(app *v1alpha1.Application) {
	app.Spec.Destination.Server = ""
	app.Spec.Destination.Name = "in-cluster"
}

func sourceUIDForApp(app *v1alpha1.Application) ktypes.UID {
	if app.Annotations != nil {
		if sourceUID := app.Annotations[manager.SourceUIDAnnotation]; sourceUID != "" {
			return ktypes.UID(sourceUID)
		}
	}
	return app.UID
}

func (a *Agent) updateManagedApplicationIdentity(incomingApp *v1alpha1.Application, principalUID string, pinned ...*manager.AnnotationPolicy) error {
	resolvedSourceUID := sourceUIDForApp(incomingApp)
	a.rewriteDestinationForManagedAgent(incomingApp)
	_, err := a.appManager.UpdateManagedApp(a.context, incomingApp, application.ManagedIdentity{
		SourceUID:    string(resolvedSourceUID),
		PrincipalUID: principalUID,
	}, pinned...)
	if err != nil {
		return err
	}
	a.sourceCache.Application.Set(resolvedSourceUID, a.appManager.CacheState(incomingApp, pinned...))
	return nil
}

func (a *Agent) syncManagedApplication(logCtx *logrus.Entry, incomingApp *v1alpha1.Application, identity *application.IdentityCompareResult, principalUID string, pinned ...*manager.AnnotationPolicy) error {
	if identity == nil || !identity.Exists {
		logCtx.Debug("Application does not exist locally. Creating")
		if _, err := a.createApplication(incomingApp, principalUID, pinned...); err != nil {
			return fmt.Errorf("could not create incoming app: %w", err)
		}
		return nil
	}

	action := identityAction(identity)
	switch action {
	case identityActionUpdate:
		logCtx.Debug("Application identity matches. Updating")
		_, err := a.updateApplication(incomingApp, pinned...)
		if err != nil {
			return fmt.Errorf("could not update existing app: %w", err)
		}
		return nil
	case identityActionTransition:
		logCtx.Info("Principal transition detected. Transitioning in-place")
		if err := a.updateManagedApplicationIdentity(incomingApp, principalUID, pinned...); err != nil {
			return fmt.Errorf("could not transition app: %w", err)
		}
		return nil
	case identityActionUpdateStampUID:
		logCtx.Info("Source-uid missing (AppSet wipe). Updating + stamping")
		if err := a.updateManagedApplicationIdentity(incomingApp, principalUID, pinned...); err != nil {
			return fmt.Errorf("could not update app after source-uid wipe: %w", err)
		}
		return nil
	case identityActionMismatch:
		switch a.effectiveMismatchPolicy(incomingApp) {
		case manager.MismatchPolicyUpsert:
			logCtx.Info("Source UID mismatch, upsert policy: updating in-place")
			if err := a.updateManagedApplicationIdentity(incomingApp, principalUID, pinned...); err != nil {
				return fmt.Errorf("could not upsert app on source-uid mismatch: %w", err)
			}
			return nil
		default:
			// The informer cache can still hold an app this agent has already
			// deleted, e.g. when the principal deletes and immediately re-creates
			// it. Check the cluster before refusing to replace an unmanaged app.
			if !a.appManager.IsManaged(incomingApp.QualifiedName()) {
				ctx := context.WithValue(a.context, backend.ForUpdateContextKey, true)
				_, err := a.appManager.Get(ctx, incomingApp.Name, incomingApp.Namespace)
				if apierrors.IsNotFound(err) {
					logCtx.Debug("Source UID mismatch, but existing app is already deleted. Creating incoming app")
					if _, err := a.createApplication(incomingApp, principalUID, pinned...); err != nil {
						return fmt.Errorf("could not create incoming app: %w", err)
					}
					return nil
				}
				if err != nil {
					return fmt.Errorf("could not get existing app: %w", err)
				}
			}
			logCtx.Debug("Source UID mismatch. Deleting existing app")
			if err := a.deleteApplication(incomingApp); err != nil {
				return fmt.Errorf("could not delete existing app: %w", err)
			}
			logCtx.Debug("Creating incoming app after deleting existing app")
			if _, err := a.createApplication(incomingApp, principalUID, pinned...); err != nil {
				return fmt.Errorf("could not create incoming app: %w", err)
			}
			return nil
		}
	case identityActionAdoptExistingApp:
		logCtx.WithField(logfields.Application, incomingApp.GetName()).Info("Application already exists on agent, adopting existing app")
		switch a.effectiveAdoptionPolicy(incomingApp) {
		case manager.AdoptionPolicyAlways:
			logCtx.WithField(logfields.Application, incomingApp.GetName()).Info("Adopting existing application")
			if err := a.updateManagedApplicationIdentity(incomingApp, principalUID, pinned...); err != nil {
				return fmt.Errorf("could not adopt app: %w", err)
			}
		case manager.AdoptionPolicyNever:
			logCtx.WithField(logfields.Application, incomingApp.GetName()).Info("Existing application is set to not be adopted")
			errData := &event.ErrorData{}
			errData.ResourceNamespace = incomingApp.Namespace
			errData.ResourceName = incomingApp.Name
			errData.Message = "Adoption policy for application is set to never. Either change the policy and recreate the app on the principal or delete the existing app on the agent."
			return a.addErrorEventToQueue(targets.Application, errData)
		}
		return nil
	default:
		return fmt.Errorf("unknown identity action for app %s", incomingApp.QualifiedName())
	}
}

type identityActionType int

const (
	// identityActionUpdate: source-uid matches, same principal. Normal update path.
	identityActionUpdate identityActionType = iota

	// identityActionMismatch: source-uid changed on the same principal,
	// meaning the resource was deleted and recreated on the principal side.
	// The actual reconciliation action is determined by effectiveMismatchPolicy.
	identityActionMismatch

	// identityActionTransition: principal-uid changed (HA failover detected).
	// The new principal has different resource UIDs, but the resource is
	// logically the same. Adopt the new identity in-place without disruption.
	identityActionTransition

	// identityActionUpdateStampUID: same principal, but source-uid is missing
	// on the incoming resource (e.g. AppSet controller reconciled and wiped
	// annotations). Safe to update in-place and re-stamp the source-uid.
	identityActionUpdateStampUID

	// identityActionAdoptExistingApp: principals targeted app exists on the
	// agent already. Stamp existing app with source-uid if allowed.
	identityActionAdoptExistingApp
)

// effectiveMismatchPolicy returns the mismatch policy for the given incoming resource.
// The annotation on the resource takes precedence over the global agent policy.
func (a *Agent) effectiveMismatchPolicy(incoming metav1.Object) manager.SourceUIDMismatchPolicy {
	if annotations := incoming.GetAnnotations(); annotations != nil {
		if val, ok := annotations[manager.MismatchPolicyAnnotation]; ok {
			p := manager.SourceUIDMismatchPolicy(val)
			if p == manager.MismatchPolicyRecreate || p == manager.MismatchPolicyUpsert {
				return p
			}
			logrus.Warnf("unknown source-uid-mismatch-policy annotation value %q on %s/%s, falling back to global policy",
				val, incoming.GetNamespace(), incoming.GetName())
		}
	}
	return a.mismatchPolicy
}

func stampSourceUID(meta *metav1.ObjectMeta, uid string) {
	if meta.Annotations == nil {
		meta.Annotations = make(map[string]string)
	}
	meta.Annotations[manager.SourceUIDAnnotation] = uid
}

// identityAction determines how the agent should handle an incoming resource
// based on principal and source identity comparison.
//
// Priority: principal transition > missing source-uid > source-uid match > mismatch
func identityAction(r *application.IdentityCompareResult) identityActionType {
	if r.PrincipalTransition {
		return identityActionTransition
	}
	if r.MissingSourceUID && r.PrincipalUIDMatch {
		return identityActionUpdateStampUID
	}
	if r.SourceUIDMatch {
		return identityActionUpdate
	}
	// Pre-upgrade resource (no principal-uid) with a source-uid mismatch:
	// we can't distinguish "same principal recreated the app" from "different
	// principal after failover" because the resource was never stamped.
	// Transition in-place to avoid disruption — the annotation will be
	// adopted on this update so future failovers are detected correctly.
	if r.AdoptedPrincipalUID && !r.SourceUIDMatch {
		return identityActionTransition
	}

	if r.Exists && r.ExistingMissingSourceUID {
		return identityActionAdoptExistingApp
	}

	return identityActionMismatch
}

func (a *Agent) processIncomingAppProject(ev *event.Event) error {
	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method":      "processIncomingAppProject",
		"event_id":    ev.EventID(),
		"resource_id": ev.ResourceID(),
	})
	incomingAppProject, err := ev.AppProject()
	if err != nil {
		return err
	}

	// AppProjects must exist in the same namespace as the agent
	incomingAppProject.SetNamespace(a.namespace)

	// TODO: Extend principal-aware identity comparison to AppProjects so a
	// principal failover does not look like a source-uid mismatch and force an
	// unnecessary delete/recreate on the managed agent.
	exists, sourceUIDMatch, err := a.projectManager.CompareSourceUID(a.context, incomingAppProject)
	if err != nil {
		return fmt.Errorf("failed to validate source UID of appProject: %w", err)
	}

	if a.mode == types.AgentModeManaged {
		// In managed mode, Drop ownerReferences from the incoming resource
		// This can lead to garbage-collection of the resource on the agent cluster, if referenced owner is missing. For example, AppSet
		incomingAppProject.OwnerReferences = nil
	}

	switch ev.Type() {
	case event.Create:
		if exists {
			if sourceUIDMatch {
				logCtx.Debug("Received a Create event for an existing appProject. Updating the existing appProject")
				_, err := a.updateAppProject(incomingAppProject)
				if err != nil {
					return fmt.Errorf("could not update the existing appProject: %w", err)
				}
				return nil
			}
			return a.resolveAppProjectSourceUIDMismatch(logCtx, incomingAppProject)
		}

		_, err = a.createAppProject(incomingAppProject)
		if err != nil {
			logging.LogActionError(logCtx, "appproject", "create", incomingAppProject, err)
		}
	case event.SpecUpdate:
		if !exists {
			logCtx.Debug("Received an Update event for an appProject that doesn't exist. Creating the incoming appProject")
			if _, err := a.createAppProject(incomingAppProject); err != nil {
				return fmt.Errorf("could not create incoming appProject: %w", err)
			}
			return nil
		}

		if !sourceUIDMatch {
			return a.resolveAppProjectSourceUIDMismatch(logCtx, incomingAppProject)
		}

		_, err = a.updateAppProject(incomingAppProject)
		if err != nil {
			logging.LogActionError(logCtx, "appproject", "update", incomingAppProject, err)
		}
	case event.Delete:
		err = a.deleteAppProject(incomingAppProject)
		if err != nil {
			logging.LogActionError(logCtx, "appproject", "delete", incomingAppProject, err)
		}
	default:
		logCtx.Warnf("Received an unknown event: %s. Protocol mismatch?", ev.Type())
	}

	return err
}

// resolveAppProjectSourceUIDMismatch handles Create/SpecUpdate when an AppProject
// already exists locally with a missing or different source-UID.
func (a *Agent) resolveAppProjectSourceUIDMismatch(logCtx *logrus.Entry, incoming *v1alpha1.AppProject) error {
	existing, err := a.projectManager.Get(a.context, incoming.Name, incoming.Namespace)
	if err != nil {
		return fmt.Errorf("failed to get existing appProject for source-UID mismatch: %w", err)
	}

	_, hasSourceUID := existing.Annotations[manager.SourceUIDAnnotation]
	// Pre-installed AppProjects may not have source-UID annotation and the deletion may fail with "is not managed" error.
	// Adopt the existing AppProject in-place to avoid this issue.
	if !hasSourceUID || !a.projectManager.IsManaged(incoming.Name) {
		logCtx.Info("Adopting existing AppProject (missing source-UID or not managed)")
		stampSourceUID(&incoming.ObjectMeta, string(incoming.UID))
		_, err = a.updateAppProject(incoming)
		return err
	}

	if a.effectiveMismatchPolicy(incoming) == manager.MismatchPolicyUpsert {
		logCtx.Info("AppProject source UID mismatch, upsert policy: updating in-place")
		stampSourceUID(&incoming.ObjectMeta, string(incoming.UID))
		_, err = a.updateAppProject(incoming)
		return err
	}

	logCtx.Debug("Source UID mismatch between the incoming and existing appProject. Deleting the existing appProject")
	if err := a.deleteAppProject(incoming); err != nil {
		return fmt.Errorf("could not delete existing appProject prior to creation: %w", err)
	}

	logCtx.Debug("Creating the incoming appProject after deleting the existing appProject")
	if _, err := a.createAppProject(incoming); err != nil {
		return fmt.Errorf("could not create incoming appProject after deleting existing appProject: %w", err)
	}
	return nil
}

func (a *Agent) processIncomingRepository(ev *event.Event) error {
	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method":      "processIncomingRepository",
		"event_id":    ev.EventID(),
		"resource_id": ev.ResourceID(),
	})

	incomingRepo, err := ev.Repository()
	if err != nil {
		return err
	}

	// Repository secrets must exist in the same namespace as the agent
	incomingRepo.SetNamespace(a.namespace)

	var exists, sourceUIDMatch bool

	// Source UID annotation is not present for repos on the autonomous agent since it is the source of truth.
	if a.mode == types.AgentModeManaged {
		// TODO: Extend principal-aware identity comparison to repositories so a
		// principal failover does not look like a source-uid mismatch and force an
		// unnecessary delete/recreate on the managed agent.
		exists, sourceUIDMatch, err = a.repoManager.CompareSourceUID(a.context, incomingRepo)
		if err != nil {
			return fmt.Errorf("failed to compare the source UID of app: %w", err)
		}

		// In managed mode, Drop ownerReferences from the incoming resource
		// This can lead to garbage-collection of the resource on the agent cluster, if referenced owner is missing. For example, ExternalSecret
		incomingRepo.OwnerReferences = nil
	}

	switch ev.Type() {
	case event.Create:
		if exists {
			if sourceUIDMatch {
				logCtx.Debug("Received a Create event for an existing repository. Updating the existing repository")
				_, err := a.updateRepository(incomingRepo)
				if err != nil {
					return fmt.Errorf("could not update the existing repository: %w", err)
				}
				return nil
			} else {
				if a.effectiveMismatchPolicy(incomingRepo) == manager.MismatchPolicyUpsert {
					logCtx.Info("Repository source UID mismatch, upsert policy: updating in-place")
					stampSourceUID(&incomingRepo.ObjectMeta, string(incomingRepo.UID))
					_, err := a.updateRepository(incomingRepo)
					return err
				}
				logCtx.Debug("A repository already exists with a different source UID. Deleting the existing repository")
				if err := a.deleteRepository(incomingRepo); err != nil {
					return fmt.Errorf("could not delete existing repository prior to creation: %w", err)
				}
			}
		}

		_, err = a.createRepository(incomingRepo)
		if err != nil {
			logging.LogActionError(logCtx, "repository", "create", incomingRepo, err)
		}

	case event.SpecUpdate:
		if !exists {
			logCtx.Debug("Received an Update event for a repository that doesn't exist. Creating the incoming repository")
			if _, err := a.createRepository(incomingRepo); err != nil {
				return fmt.Errorf("could not create incoming repository: %w", err)
			}
			return nil
		}

		if !sourceUIDMatch {
			if a.effectiveMismatchPolicy(incomingRepo) == manager.MismatchPolicyUpsert {
				logCtx.Info("Repository source UID mismatch, upsert policy: updating in-place")
				stampSourceUID(&incomingRepo.ObjectMeta, string(incomingRepo.UID))
				_, err := a.updateRepository(incomingRepo)
				return err
			}
			logCtx.Debug("Source UID mismatch for repository. Deleting the existing repository")
			if err := a.deleteRepository(incomingRepo); err != nil {
				return fmt.Errorf("could not delete existing repository prior to creation: %w", err)
			}
			logCtx.Debug("Creating the incoming repository after deleting the existing repository")
			if _, err := a.createRepository(incomingRepo); err != nil {
				return fmt.Errorf("could not create incoming repository after deleting existing repository: %w", err)
			}
			return nil
		}

		_, err = a.updateRepository(incomingRepo)
		if err != nil {
			logging.LogActionError(logCtx, "repository", "update", incomingRepo, err)
		}

	case event.Delete:
		err = a.deleteRepository(incomingRepo)
		if err != nil {
			logging.LogActionError(logCtx, "repository", "delete", incomingRepo, err)
		}
	default:
		logCtx.Warnf("Received an unknown event: %s. Protocol mismatch?", ev.Type())
	}

	return err
}

// processIncomingResourceResyncEvent handles all the resync events that are
// exchanged with the agent/principal restarts
func (a *Agent) processIncomingResourceResyncEvent(ev *event.Event) error {
	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method":      "processIncomingResourceResyncEvent",
		"agent":       a.remote.ClientID(),
		"mode":        a.mode,
		"event":       ev.Type(),
		"resource_id": ev.ResourceID(),
	})

	dynClient, err := dynamic.NewForConfig(a.kubeClient.RestConfig)
	if err != nil {
		return err
	}

	sendQ := a.queues.SendQ(defaultQueueName)
	if sendQ == nil {
		return fmt.Errorf("send queue not found for the default queue pair")
	}

	resyncHandler := resync.NewRequestHandler(dynClient, sendQ, a.emitter, a.resources, logCtx, manager.ManagerRoleAgent, a.namespace).
		WithDestinationBasedMapping(a.destinationBasedMapping).
		WithIgnoreUnmanagedApps(a.ignoreUnmanagedApps).
		WithAnnotationFilter(a.annotationFilter).
		WithPeerNamespace(a.principalNS())
	subject := &auth.AuthSubject{}
	err = json.Unmarshal([]byte(a.remote.ClientID()), subject)
	if err != nil {
		return fmt.Errorf("failed to extract agent name from client ID: %w", err)
	}

	agentName := subject.ClientID

	switch ev.Type() {
	case event.SyncedResourceList:
		if a.mode != types.AgentModeAutonomous {
			return fmt.Errorf("agent can only handle SyncedResourceList request in the autonomous mode")
		}

		req, err := ev.RequestSyncedResourceList()
		if err != nil {
			return err
		}

		return resyncHandler.ProcessSyncedResourceListRequest(agentName, req)
	case event.ResponseSyncedResource:
		if a.mode != types.AgentModeManaged {
			return fmt.Errorf("agent can only handle SyncedResource request in the managed mode")
		}

		req, err := ev.SyncedResource()
		if err != nil {
			return err
		}

		return resyncHandler.ProcessIncomingSyncedResource(a.context, req, agentName)
	case event.EventRequestUpdate:
		if a.mode != types.AgentModeAutonomous {
			return fmt.Errorf("agent can only handle RequestUpdate in the autonomous mode")
		}

		incoming, err := ev.RequestUpdate()
		if err != nil {
			return err
		}

		// For autonomous agents, the principal stores AppProjects with a prefixed name (agent-name + "-" + project-name).
		// When the principal sends a RequestUpdate, it uses the prefixed name. We need to strip the prefix
		// before looking up the resource locally.
		if incoming.Kind == "AppProject" {
			prefix := agentName + "-"
			if len(incoming.Name) > len(prefix) && incoming.Name[:len(prefix)] == prefix {
				incoming.Name = incoming.Name[len(prefix):]
			}
		}

		return resyncHandler.ProcessRequestUpdateEvent(a.context, agentName, a.mode, incoming)
	case event.EventRequestResourceResync:
		if a.mode != types.AgentModeManaged {
			return fmt.Errorf("agent can only handle ResourceResync request in the managed mode")
		}

		return resyncHandler.ProcessIncomingResourceResyncRequest(a.context, agentName)
	default:
		return fmt.Errorf("invalid type of resource resync: %s", ev.Type())
	}
}

// createApplication creates an Application upon an event in the agent's work
// queue. principalUID is stamped on the resource if non-empty.
func (a *Agent) createApplication(incoming *v1alpha1.Application, principalUID string, pinned ...*manager.AnnotationPolicy) (*v1alpha1.Application, error) {
	// Determine the target namespace for the application
	targetNamespace := a.getTargetNamespaceForApp(incoming)
	incoming.SetNamespace(targetNamespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method": "CreateApplication",
		"app":    incoming.QualifiedName(),
	})

	// In modes other than "managed", we don't process new application events
	// that are incoming.
	if a.mode != types.AgentModeManaged {
		logCtx.Info("Discarding this event, because agent is not in managed mode")
		return nil, event.NewEventDiscardedErr("cannot create application: agent is not in managed mode")
	}

	// If we receive a new app event for an app we already manage, it usually
	// means that we're out-of-sync from the control plane.
	//
	// TODO(jannfis): Handle this situation properly instead of throwing an error.
	if a.appManager.IsManaged(incoming.QualifiedName()) {
		logCtx.Info("Discarding this event, because application is already managed on this agent")
		return nil, event.NewEventDiscardedErr("application %s is already managed", incoming.QualifiedName())
	}

	// Create the namespace if it doesn't exist and the option is enabled
	if a.destinationBasedMapping {
		if !a.isNamespaceAllowed(targetNamespace) {
			return nil, fmt.Errorf("namespace %s is not permitted: not in allowed namespaces list", targetNamespace)
		}

		if a.createNamespace {
			if err := a.ensureNamespaceExists(targetNamespace); err != nil {
				return nil, fmt.Errorf("failed to ensure namespace %s exists: %w", targetNamespace, err)
			}
		}
	}

	// Get rid of some fields that we do not want to have on the application
	// as we start fresh.
	if incoming.Annotations != nil {
		delete(incoming.Annotations, "kubectl.kubernetes.io/last-applied-configuration")
	}

	// Set target cluster to a sensible value
	// TODO(jannfis): Make this actually configurable per agent
	incoming.Spec.Destination.Server = ""
	incoming.Spec.Destination.Name = "in-cluster"

	if a.mode == types.AgentModeManaged {
		// Store app spec in cache
		a.sourceCache.Application.Set(sourceUIDForApp(incoming), a.appManager.CacheState(incoming, pinned...))
	}

	created, err := a.appManager.CreateWithPrincipalUID(a.context, incoming, principalUID)
	if apierrors.IsAlreadyExists(err) {
		logCtx.Debug("application already exists")
		return created, nil
	}

	return created, err
}

func (a *Agent) updateApplication(incoming *v1alpha1.Application, pinned ...*manager.AnnotationPolicy) (*v1alpha1.Application, error) {
	// Determine the target namespace for the application
	targetNamespace := a.getTargetNamespaceForApp(incoming)
	incoming.SetNamespace(targetNamespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method":          "UpdateApplication",
		"app":             incoming.QualifiedName(),
		"resourceVersion": incoming.ResourceVersion,
	})

	if a.appManager.IsChangeIgnored(incoming.QualifiedName(), incoming.ResourceVersion) {
		logCtx.Tracef("Discarding this event, because agent has seen this version %s already", incoming.ResourceVersion)
		return nil, event.NewEventDiscardedErr("the version %s has already been seen by this agent", incoming.ResourceVersion)
	} else {
		logCtx.Tracef("New resource version: %s", incoming.ResourceVersion)
	}

	// Create the namespace if it doesn't exist and the option is enabled
	if a.destinationBasedMapping {
		if !a.isNamespaceAllowed(targetNamespace) {
			return nil, fmt.Errorf("namespace %s is not permitted: not in allowed namespaces list", targetNamespace)
		}

		if a.createNamespace {
			if err := a.ensureNamespaceExists(targetNamespace); err != nil {
				return nil, fmt.Errorf("failed to ensure namespace %s exists: %w", targetNamespace, err)
			}
		}
	}

	// Set target cluster to a sensible value
	// TODO(jannfis): Make this actually configurable per agent
	incoming.Spec.Destination.Server = ""
	incoming.Spec.Destination.Name = "in-cluster"

	var err error
	var napp *v1alpha1.Application
	switch a.mode {
	case types.AgentModeManaged:

		// Update app spec in cache
		logCtx.Tracef("Calling update spec for this event")
		a.sourceCache.Application.Set(sourceUIDForApp(incoming), a.appManager.CacheState(incoming, pinned...))

		napp, err = a.appManager.UpdateManagedApp(a.context, incoming, application.ManagedIdentity{}, pinned...)
	case types.AgentModeAutonomous:
		logCtx.Tracef("Calling update operation for this event")
		napp, err = a.appManager.UpdateOperation(a.context, incoming)
	default:
		err = fmt.Errorf("unknown operation mode: %s", a.mode)
	}
	return napp, err
}

// deleteApplicationFromEvent processes a Delete event from the principal. The
// source UID carried by app is the one of the application being deleted, so
// if the application is already gone from the cluster (e.g. because it was
// deleted on the agent at the same time it was deleted on the principal) the
// deletion is still marked as expected and the stale source cache entry is
// dropped. Otherwise the agent would recreate the application from stale
// state and the recreated application could never be deleted again.
//
// This must only be used for Delete events. On a source UID mismatch, app is
// the new application, and marking its source UID as an expected deletion
// would allow a later user-initiated deletion of the recreated application.
//
// The principal sends the Delete of an application and the Create of its
// replacement under different resource IDs, so they can reach the agent in
// any order. If the application on the cluster was already replaced by a
// newer one from the same principal, the Delete is stale and is ignored.
func (a *Agent) deleteApplicationFromEvent(app *v1alpha1.Application, principalUID string) error {
	sourceUID := sourceUIDForApp(app)
	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method": "DeleteApplication",
		"app":    app.QualifiedName(),
	})

	if a.mode == types.AgentModeManaged && principalUID != "" {
		ctx := context.WithValue(a.context, backend.ForUpdateContextKey, true)
		existing, err := a.appManager.Get(ctx, app.Name, a.getTargetNamespaceForApp(app))
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("could not get existing app: %w", err)
		}
		if err == nil && existing.Annotations[manager.PrincipalUIDAnnotation] == principalUID {
			if existingSourceUID := existing.Annotations[manager.SourceUIDAnnotation]; existingSourceUID != "" &&
				existingSourceUID != string(sourceUID) && existingSourceUID != string(app.UID) {
				logCtx.Infof("Ignoring delete of source UID %s, application was already replaced by source UID %s", sourceUID, existingSourceUID)
				return nil
			}
		}
	}

	err := a.deleteApplication(app)
	if err == nil || !apierrors.IsNotFound(err) {
		return err
	}

	logCtx.Debug("application is not found, perhaps it is already deleted")
	a.deletions.MarkExpected(sourceUID)
	if a.mode == types.AgentModeManaged {
		a.sourceCache.Application.Delete(sourceUID)
	}
	if err := a.appManager.Unmanage(app.QualifiedName()); err != nil {
		logCtx.Warnf("Could not unmanage app %s: %v", app.QualifiedName(), err)
	}
	return nil
}

func (a *Agent) deleteApplication(app *v1alpha1.Application) error {
	// Determine the target namespace for the application
	targetNamespace := a.getTargetNamespaceForApp(app)
	app.SetNamespace(targetNamespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method": "DeleteApplication",
		"app":    app.QualifiedName(),
	})

	// If we receive an update app event for an app we don't know about yet it
	// means that we're out-of-sync from the control plane.
	//
	// TODO(jannfis): Handle this situation properly instead of throwing an error.
	if !a.appManager.IsManaged(app.QualifiedName()) {
		return fmt.Errorf("application %s is not managed", app.QualifiedName())
	}

	// Fetch the source UID of the existing app to mark it as expected deletion.
	// A NotFound error is returned to the caller on purpose: only the caller
	// knows whether the source UID of app is the one whose deletion should be
	// recorded as expected (see deleteApplicationFromEvent).
	app, err := a.appManager.Get(a.context, app.Name, app.Namespace)
	if err != nil {
		return err
	}

	sourceUID := app.Annotations[manager.SourceUIDAnnotation]
	a.deletions.MarkExpected(ktypes.UID(sourceUID))

	deletionPropagation := backend.DeletePropagationBackground
	err = a.appManager.Delete(a.context, a.namespace, app, &deletionPropagation)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logCtx.Debug("application is not found, perhaps it is already deleted")
			if a.mode == types.AgentModeManaged {
				a.sourceCache.Application.Delete(sourceUIDForApp(app))
			}
			if err := a.appManager.Unmanage(app.QualifiedName()); err != nil {
				logCtx.Warnf("Could not unmanage app %s: %v", app.QualifiedName(), err)
			}
			return nil
		}
		return err
	}

	if a.mode == types.AgentModeManaged {
		a.sourceCache.Application.Delete(sourceUIDForApp(app))
	}

	err = a.appManager.Unmanage(app.QualifiedName())
	if err != nil {
		a.logGrpcEvent().Warnf("Could not unmanage app %s: %v", app.QualifiedName(), err)
	}
	return nil
}

// createAppProject creates an AppProject upon an event in the agent's work
// queue.
func (a *Agent) createAppProject(incoming *v1alpha1.AppProject) (*v1alpha1.AppProject, error) {
	// AppProjects must exist in the same namespace as the agent
	incoming.SetNamespace(a.namespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method":     "CreateAppProject",
		"appProject": incoming.Name,
	})

	// In modes other than "managed", we don't process new AppProject events
	// that are incoming.
	if a.mode != types.AgentModeManaged {
		logCtx.Trace("Discarding this event, because agent is not in managed mode")
		return nil, event.NewEventDiscardedErr("cannot create appproject: agent is not in managed mode")
	}

	// If we receive a new AppProject event for an AppProject we already manage, it usually
	// means that we're out-of-sync from the control plane.
	if a.projectManager.IsManaged(incoming.Name) {
		logCtx.Trace("AppProject is already managed on this agent. Updating the existing AppProject")
		return a.updateAppProject(incoming)
	}

	logCtx.Infof("Creating a new AppProject on behalf of an incoming event")

	a.sourceCache.AppProject.Set(incoming.UID, incoming.Spec)

	// Get rid of some fields that we do not want to have on the AppProject
	// as we start fresh.
	if incoming.Annotations != nil {
		delete(incoming.Annotations, "kubectl.kubernetes.io/last-applied-configuration")
	}

	created, err := a.projectManager.Create(a.context, incoming, true)
	if apierrors.IsAlreadyExists(err) {
		logCtx.Debug("appProject already exists")
	}
	return created, err
}

func (a *Agent) updateAppProject(incoming *v1alpha1.AppProject) (*v1alpha1.AppProject, error) {
	// AppProjects must exist in the same namespace as the agent
	incoming.SetNamespace(a.namespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method":          "UpdateAppProject",
		"appProject":      incoming.Name,
		"resourceVersion": incoming.ResourceVersion,
	})

	newlyManaged := false
	if !a.projectManager.IsManaged(incoming.Name) {
		// Prefer update+manage over create when the resource may already exist
		// locally (e.g. Argo CD's pre-installed default AppProject).
		logCtx.Trace("AppProject is not managed on this agent. Managing and updating")
		if err := a.projectManager.Manage(incoming.Name); err != nil {
			return nil, fmt.Errorf("could not manage appProject prior to update: %w", err)
		}
		newlyManaged = true
	}

	if a.projectManager.IsChangeIgnored(incoming.Name, incoming.ResourceVersion) {
		logCtx.Tracef("Discarding this event, because agent has seen this version %s already", incoming.ResourceVersion)
		return nil, event.NewEventDiscardedErr("the version %s has already been seen by this agent", incoming.ResourceVersion)
	} else {
		logCtx.Tracef("New resource version: %s", incoming.ResourceVersion)
	}

	a.sourceCache.AppProject.Set(incoming.UID, incoming.Spec)

	logCtx.Tracef("Calling update spec for this event")
	updated, err := a.projectManager.UpdateAppProject(a.context, incoming)
	if err != nil {
		if newlyManaged {
			if errUnmanage := a.projectManager.Unmanage(incoming.Name); errUnmanage != nil {
				logCtx.Errorf("Could not unmanage appProject %s: %v", incoming.Name, errUnmanage)
			}
		}
		return nil, err
	}
	return updated, nil
}

func (a *Agent) deleteAppProject(project *v1alpha1.AppProject) error {
	// AppProjects must exist in the same namespace as the agent
	project.SetNamespace(a.namespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method":     "DeleteAppProject",
		"appProject": project.Name,
	})

	// If we receive an update appproject event for an AppProject we don't know about yet it
	// means that we're out-of-sync from the control plane.
	//
	// TODO(jannfis): Handle this situation properly instead of throwing an error.
	if !a.projectManager.IsManaged(project.Name) {
		return fmt.Errorf("appProject %s is not managed", project.Name)
	}

	// Fetch the source UID of the existing appProject to mark it as expected deletion.
	project, err := a.projectManager.Get(a.context, project.Name, project.Namespace)
	if err != nil {
		return err
	}

	sourceUID := project.Annotations[manager.SourceUIDAnnotation]
	a.deletions.MarkExpected(ktypes.UID(sourceUID))

	deletionPropagation := backend.DeletePropagationBackground
	err = a.projectManager.Delete(a.context, project, &deletionPropagation)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logCtx.Debug("appProject not found, perhaps it is already deleted")
			a.sourceCache.AppProject.Delete(project.UID)
			return nil
		}
		return err
	}

	a.sourceCache.AppProject.Delete(project.UID)

	err = a.projectManager.Unmanage(project.Name)
	if err != nil {
		a.logGrpcEvent().Warnf("Could not unmanage appProject %s: %v", project.Name, err)
	}
	return nil
}

// createRepository creates a Repository upon an event in the agent's work queue.
func (a *Agent) createRepository(incoming *corev1.Secret) (*corev1.Secret, error) {
	// Repository secrets must exist in the same namespace as the agent
	incoming.SetNamespace(a.namespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method": "CreateRepository",
		"repo":   incoming.Name,
	})

	// In modes other than "managed", we don't process new repository events
	// that are incoming.
	if a.mode.IsAutonomous() {
		logCtx.Info("Discarding this event, because agent is not in managed mode")
		return nil, event.NewEventDiscardedErr("cannot create repository: agent is not in managed mode")
	}

	// If we receive a new Repository event for a Repository we already manage, it usually
	// means that we're out-of-sync from the control plane.
	if a.repoManager.IsManaged(incoming.Name) {
		logCtx.Trace("Repository is already managed on this agent. Updating the existing Repository")
		return a.updateRepository(incoming)
	}

	if incoming.Annotations == nil {
		incoming.Annotations = make(map[string]string)
	}

	a.sourceCache.Repository.Set(incoming.UID, incoming.Data)

	// Get rid of some fields that we do not want to have on the repository as we start fresh.
	delete(incoming.Annotations, "kubectl.kubernetes.io/last-applied-configuration")

	created, err := a.repoManager.Create(a.context, incoming, true)
	if apierrors.IsAlreadyExists(err) {
		logCtx.Debug("repository already exists")
		return created, nil
	}

	return created, err
}

func (a *Agent) updateRepository(incoming *corev1.Secret) (*corev1.Secret, error) {
	// Repository secrets must exist in the same namespace as the agent
	incoming.SetNamespace(a.namespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method":          "UpdateRepository",
		"repo":            incoming.Name,
		"resourceVersion": incoming.ResourceVersion,
	})

	if !a.repoManager.IsManaged(incoming.Name) {
		logCtx.Trace("Repository is not managed on this agent. Creating the new Repository")
		return a.createRepository(incoming)
	}

	if a.repoManager.IsChangeIgnored(incoming.Name, incoming.ResourceVersion) {
		logCtx.Tracef("Discarding this event, because agent has seen this version %s already", incoming.ResourceVersion)
		return nil, event.NewEventDiscardedErr("the version %s has already been seen by this agent", incoming.ResourceVersion)
	} else {
		logCtx.Tracef("New resource version: %s", incoming.ResourceVersion)
	}

	a.sourceCache.Repository.Set(incoming.UID, incoming.Data)

	return a.repoManager.UpdateManagedRepository(a.context, incoming)
}

func (a *Agent) deleteRepository(repo *corev1.Secret) error {
	// Repository secrets must exist in the same namespace as the agent
	repo.SetNamespace(a.namespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method": "DeleteRepository",
		"repo":   repo.Name,
	})

	if !a.repoManager.IsManaged(repo.Name) {
		return fmt.Errorf("repository %s is not managed", repo.Name)
	}

	// Fetch the source UID of the existing repository to mark it as expected deletion.
	repo, err := a.repoManager.Get(a.context, repo.Name, repo.Namespace)
	if err != nil {
		return err
	}

	sourceUID := repo.Annotations[manager.SourceUIDAnnotation]
	a.deletions.MarkExpected(ktypes.UID(sourceUID))

	deletionPropagation := backend.DeletePropagationBackground
	err = a.repoManager.Delete(a.context, repo.Name, repo.Namespace, &deletionPropagation)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logCtx.Debug("repository is not found, perhaps it is already deleted")
			a.sourceCache.Repository.Delete(repo.UID)
			return nil
		}
		return err
	}

	a.sourceCache.Repository.Delete(repo.UID)

	err = a.repoManager.Unmanage(repo.Name)
	if err != nil {
		a.logGrpcEvent().Warnf("Could not unmanage repository %s: %v", repo.Name, err)
	}

	return nil
}

// processIncomingGPGKey processes an incoming GPG key event.
func (a *Agent) processIncomingGPGKey(ev *event.Event) error {
	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method":      "processIncomingGPGKey",
		"event_id":    ev.EventID(),
		"resource_id": ev.ResourceID(),
	})

	incomingCM, err := ev.GPGKey()
	if err != nil {
		return err
	}

	if a.mode != types.AgentModeManaged {
		return event.NewEventDiscardedErr("cannot process GPG key, agent is not in managed mode")
	}

	incomingCM.SetNamespace(a.namespace)
	incomingCM.OwnerReferences = nil

	var exists, sourceUIDMatch bool
	exists, sourceUIDMatch, err = a.gpgKeyManager.CompareSourceUID(a.context, incomingCM)
	if err != nil {
		return fmt.Errorf("failed to compare source UID of GPG key ConfigMap: %w", err)
	}

	switch ev.Type() {
	case event.Create:
		if exists {
			if sourceUIDMatch {
				logCtx.Debug("Received a Create event for an existing GPG key. Updating the existing GPG key")
				_, err := a.updateGPGKey(incomingCM)
				if err != nil {
					return fmt.Errorf("could not update the existing GPG key: %w", err)
				}
				return nil
			} else {
				if a.effectiveMismatchPolicy(incomingCM) == manager.MismatchPolicyUpsert {
					logCtx.Info("GPG key source UID mismatch, upsert policy: updating in-place")
					stampSourceUID(&incomingCM.ObjectMeta, string(incomingCM.UID))
					_, err := a.updateGPGKey(incomingCM)
					return err
				}
				logCtx.Debug("GPG key already exists with a different source UID. Deleting the existing GPG key")
				if err := a.deleteGPGKey(incomingCM); err != nil {
					return fmt.Errorf("could not delete existing GPG key prior to creation: %w", err)
				}
			}
		}

		_, err = a.createGPGKey(incomingCM)
		if err != nil {
			logging.LogActionError(logCtx, "gpgkey", "create", incomingCM, err)
		}

	case event.SpecUpdate:
		if !exists {
			logCtx.Debug("Received an Update event for a GPG key that doesn't exist. Creating the incoming GPG key")
			if _, err := a.createGPGKey(incomingCM); err != nil {
				return fmt.Errorf("could not create incoming GPG key: %w", err)
			}
			return nil
		}

		if !sourceUIDMatch {
			if a.effectiveMismatchPolicy(incomingCM) == manager.MismatchPolicyUpsert {
				logCtx.Info("GPG key source UID mismatch, upsert policy: updating in-place")
				stampSourceUID(&incomingCM.ObjectMeta, string(incomingCM.UID))
				_, err := a.updateGPGKey(incomingCM)
				return err
			}
			logCtx.Debug("Source UID mismatch between the incoming GPG key and existing GPG key. Deleting the existing GPG key")
			if err := a.deleteGPGKey(incomingCM); err != nil {
				return fmt.Errorf("could not delete existing GPG key prior to creation: %w", err)
			}

			logCtx.Debug("Creating the incoming GPG key after deleting the existing one")
			if _, err := a.createGPGKey(incomingCM); err != nil {
				return fmt.Errorf("could not create incoming GPG key after deleting existing GPG key: %w", err)
			}
			return nil
		}

		_, err = a.updateGPGKey(incomingCM)
		if err != nil {
			logging.LogActionError(logCtx, "gpgkey", "update", incomingCM, err)
		}

	case event.Delete:
		err = a.deleteGPGKey(incomingCM)
		if err != nil {
			logging.LogActionError(logCtx, "gpgkey", "delete", incomingCM, err)
		}
	default:
		logCtx.Warnf("Received an unknown event: %s. Protocol mismatch?", ev.Type())
	}

	return err
}

func (a *Agent) createGPGKey(incoming *corev1.ConfigMap) (*corev1.ConfigMap, error) {
	incoming.SetNamespace(a.namespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method": "CreateGPGKey",
		"gpgKey": incoming.Name,
	})

	if a.gpgKeyManager.IsManaged(incoming.Name) {
		logCtx.Trace("GPG key is already managed on this agent. Updating the existing GPG key")
		return a.updateGPGKey(incoming)
	}

	if incoming.Annotations == nil {
		incoming.Annotations = make(map[string]string)
	}
	a.sourceCache.GPGKey.Set(incoming.UID, incoming.Data)

	created, err := a.gpgKeyManager.Create(a.context, incoming, true)
	if apierrors.IsAlreadyExists(err) {
		logCtx.Debug("GPG key already exists, updating the existing GPG key")
		if manageErr := a.gpgKeyManager.Manage(incoming.Name); manageErr != nil {
			logCtx.Debugf("Could not manage GPG key: %v", manageErr)
		}
		return a.gpgKeyManager.UpdateManagedGPGKey(a.context, incoming)
	}
	return created, err
}

func (a *Agent) updateGPGKey(incoming *corev1.ConfigMap) (*corev1.ConfigMap, error) {
	incoming.SetNamespace(a.namespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method":          "UpdateGPGKey",
		"gpgKey":          incoming.Name,
		"resourceVersion": incoming.ResourceVersion,
	})

	if !a.gpgKeyManager.IsManaged(incoming.Name) {
		logCtx.Trace("GPG key is not managed on this agent. Creating the new GPG key")
		return a.createGPGKey(incoming)
	}

	if a.gpgKeyManager.IsChangeIgnored(incoming.Name, incoming.ResourceVersion) {
		logCtx.Tracef("Discarding this event, because agent has seen this version %s already", incoming.ResourceVersion)
		return nil, event.NewEventDiscardedErr("the version %s has already been seen by this agent", incoming.ResourceVersion)
	} else {
		logCtx.Tracef("New resource version: %s", incoming.ResourceVersion)
	}

	a.sourceCache.GPGKey.Set(incoming.UID, incoming.Data)
	return a.gpgKeyManager.UpdateManagedGPGKey(a.context, incoming)
}

func (a *Agent) deleteGPGKey(cm *corev1.ConfigMap) error {
	cm.SetNamespace(a.namespace)

	logCtx := a.logGrpcEvent().WithFields(logrus.Fields{
		"method": "DeleteGPGKey",
		"gpgKey": cm.Name,
	})

	if !a.gpgKeyManager.IsManaged(cm.Name) {
		return fmt.Errorf("GPG key ConfigMap %s is not managed", cm.Name)
	}

	existing, err := a.gpgKeyManager.Get(a.context, cm.Name, cm.Namespace)
	if err != nil {
		return err
	}

	sourceUID := existing.Annotations[manager.SourceUIDAnnotation]
	expectedUID := ktypes.UID(sourceUID)
	a.deletions.MarkExpected(expectedUID)

	deletionPropagation := backend.DeletePropagationBackground
	err = a.gpgKeyManager.Delete(a.context, cm.Name, cm.Namespace, &deletionPropagation)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logCtx.Debug("GPG key ConfigMap is not found, perhaps it is already deleted")
			a.sourceCache.GPGKey.Delete(existing.UID)
			a.deletions.Unmark(expectedUID)
			if unmanageErr := a.gpgKeyManager.Unmanage(cm.Name); unmanageErr != nil {
				logCtx.Debugf("Could not unmanage GPG key ConfigMap %s: %v", cm.Name, unmanageErr)
			}
			return nil
		}
		return err
	}

	a.sourceCache.GPGKey.Delete(existing.UID)

	err = a.gpgKeyManager.Unmanage(cm.Name)
	if err != nil {
		a.logGrpcEvent().Warnf("Could not unmanage GPG key ConfigMap %s: %v", cm.Name, err)
	}

	return nil
}

// getTargetNamespaceForApp returns the namespace where the application should
// be created on the agent. In destination-based mapping + managed mode, apps
// whose namespace matches the principal's namespace are remapped to the agent's
// own namespace. When remapping occurs a boolean annotation is stamped so that
// the principal can unambiguously identify the app as remapped.
func (a *Agent) getTargetNamespaceForApp(app *v1alpha1.Application) string {
	if a.destinationBasedMapping && a.mode == types.AgentModeManaged {
		principalNS := a.principalNS()
		if principalNS == "" {
			log().Errorf("principal namespace is not set, cannot remap application %s", app.QualifiedName())
			return app.Namespace
		}
		if principalNS != "" && app.Namespace == principalNS && a.namespace != principalNS {
			if app.Annotations == nil {
				app.Annotations = make(map[string]string)
			}
			app.Annotations[manager.NamespaceRemappedAnnotation] = "true"
			return a.namespace
		}
		return app.Namespace
	}
	return a.namespace
}

// isNamespaceAllowed checks if the given namespace is in the agent's allowed namespaces list.
func (a *Agent) isNamespaceAllowed(namespace string) bool {
	allowedList := append([]string{a.namespace}, a.allowedNamespaces...)
	return glob.MatchStringInList(allowedList, namespace, glob.REGEXP)
}

// ensureNamespaceExists creates the namespace if it doesn't exist.
// This is used when destinationBasedMapping is enabled to ensure
// the target namespace exists before creating applications.
func (a *Agent) ensureNamespaceExists(namespace string) error {
	// Check if namespace already exists
	_, err := a.kubeClient.Clientset.CoreV1().Namespaces().Get(a.context, namespace, metav1.GetOptions{})
	if err == nil {
		// Namespace already exists
		return nil
	}

	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to check if namespace %s exists: %w", namespace, err)
	}

	// Create the namespace
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: namespace,
		},
	}

	_, err = a.kubeClient.Clientset.CoreV1().Namespaces().Create(a.context, ns, metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("failed to create namespace %s: %w", namespace, err)
	}

	log().Infof("Created namespace %s", namespace)
	return nil
}

// effectiveAdoptionPolicy gets the adoption policy for the existing appilcation
// The annotation takes precedence over the global default
func (a *Agent) effectiveAdoptionPolicy(incoming metav1.Object) manager.AdoptionPolicy {
	existing, err := a.appManager.Get(a.context, incoming.GetName(), incoming.GetNamespace())
	if err != nil {
		log().WithError(err).WithField(logfields.Application, incoming.GetName()).Errorf("Failed to get application to check adoption policy, falling back to default policy")
		return a.adoptionPolicy
	}

	if annotations := existing.GetAnnotations(); annotations != nil {
		if policy, ok := annotations[manager.AdoptionPolicyAnnotation]; ok {
			p := manager.AdoptionPolicy(policy)
			if p == manager.AdoptionPolicyAlways || p == manager.AdoptionPolicyNever {
				return p
			}
			log().Warnf("unknown adoption policy annotation value %q on %s/%s, defaulting to global option", policy, existing.GetNamespace(), existing.GetName())
		}
	}
	return a.adoptionPolicy
}
