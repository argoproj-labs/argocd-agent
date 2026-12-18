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

package principal

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/backend"
	"github.com/argoproj-labs/argocd-agent/internal/checkpoint"
	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/event/targets"
	"github.com/argoproj-labs/argocd-agent/internal/kube"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/manager/application"
	"github.com/argoproj-labs/argocd-agent/internal/manager/appproject"
	"github.com/argoproj-labs/argocd-agent/internal/metrics"
	"github.com/argoproj-labs/argocd-agent/internal/namedlock"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/internal/resync"
	"github.com/argoproj-labs/argocd-agent/internal/tracing"
	"github.com/argoproj-labs/argocd-agent/pkg/replication"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/semaphore"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/workqueue"
)

// skipReplication returns true for event targets that are operational noise and
// should not be forwarded to HA replicas. Replicas get fresh data from agents
// on promotion.
func skipReplication(target targets.EventTarget) bool {
	switch target {
	case targets.Heartbeat, targets.ClusterCacheInfoUpdate:
		return true
	default:
		return false
	}
}

// processRecvQueue processes an entry from the receiver queue, which holds the
// events received by agents. It will trigger updates of resources in the
// server's backend.
func (s *Server) processRecvQueue(ctx context.Context, agentName string, q workqueue.TypedRateLimitingInterface[*cloudevents.Event]) (*cloudevents.Event, error) {
	status := metrics.EventProcessingSuccess
	ev, shutdown := q.Get()

	if shutdown {
		s.logGrpcEvent().Tracef("Queue shutdown in progress")
		return nil, nil
	}

	if ev == nil {
		return nil, fmt.Errorf("nil item in receive queue")
	}

	logCtx := s.logGrpcEvent().WithFields(logrus.Fields{
		"module":       "QueueProcessor",
		"client":       agentName,
		"event_target": ev.DataSchema(),
		"event_type":   ev.Type(),
		"agent_name":   agentName,
		"event_id":     event.EventID(ev),
	})

	// Extract trace context from the incoming event
	ctx = tracing.ExtractTraceContext(ctx, ev)

	// Create trace span for incoming event processing, continuing the trace from agent
	spanName := fmt.Sprintf("%s.%s", event.Target(ev), ev.Type())
	ctx, span := tracing.Tracer().Start(ctx, spanName,
		trace.WithAttributes(
			tracing.AttrEventType.String(string(ev.Type())),
			tracing.AttrEventTarget.String(string(event.Target(ev))),
			tracing.AttrEventID.String(event.EventID(ev)),
			tracing.AttrResourceUID.String(event.ResourceID(ev)),
			tracing.AttrComponentType.String("principal"),
		),
	)
	defer span.End()

	// Start measuring time for event processing
	cp := checkpoint.NewCheckpoint("process_recv_queue")

	var err error
	target := event.Target(ev)

	// Start checkpoint step
	cp.Start(target.String())

	if logCtx.Logger != nil && logCtx.Logger.IsLevelEnabled(logrus.DebugLevel) {
		logCtx.Debugf("Queue size %d while processing event", q.Len())
	}

	logCtx.Debugf("Processing event %s", target)

	switch target {
	case targets.Application:
		err = s.processApplicationEvent(ctx, agentName, ev)
	case targets.AppProject:
		err = s.processAppProjectEvent(ctx, agentName, ev)
	case targets.Resource:
		err = s.processResourceEventResponse(ctx, agentName, ev)
	case targets.Redis:
		resReq := &event.RedisResponse{}
		err := ev.DataAs(resReq)
		if err == nil {
			logCtx.Infof("processRecvQueue %s %v", resReq.ConnectionUUID, resReq)
		}

		// Process redis responses on their own thread, as they may block
		go func() {
			_, redisSpan := tracing.Tracer().Start(ctx, "processRedisEventResponse")
			defer redisSpan.End()
			err = s.processRedisEventResponse(ctx, logCtx, agentName, ev)
			if err != nil {
				tracing.RecordError(redisSpan, err)
				logCtx.WithError(err).Error("unable to process redis event response")
			} else {
				tracing.SetSpanOK(redisSpan)
			}
		}()

	case targets.ResourceResync:
		err = s.processIncomingResourceResyncEvent(ctx, agentName, ev)
	case targets.ClusterCacheInfoUpdate:
		err = s.processClusterCacheInfoUpdateEvent(agentName, ev)
	case targets.Heartbeat:
		err = s.processHeartbeatEvent(agentName, ev)
	default:
		err = fmt.Errorf("unknown target: '%s'", target)
	}

	// Mark event as processed
	q.Done(ev)

	// Forward successfully processed events to replicas, skipping operational
	// noise that replicas don't need. Replicas get fresh data from agents on promotion.
	if err == nil && s.ha != nil && !skipReplication(target) {
		s.ha.ForwardEventForReplication(event.New(ev, target), agentName, replication.DirectionInbound)
	}

	// Stop and log checkpoint information
	cp.End()
	logCtx.Debug(cp.String())

	if s.metrics != nil {
		// ignore EventNotAllowed errors for metrics
		if err != nil {
			if event.IsEventNotAllowed(err) {
				status = metrics.EventProcessingNotAllowed
			} else {
				status = metrics.EventProcessingFail
				s.metrics.PrincipalErrors.WithLabelValues(target.String()).Inc()
			}
		}

		// store time taken by principal to process event in metrics
		s.metrics.EventProcessingTime.WithLabelValues(string(status), agentName, target.String()).Observe(cp.Duration().Seconds())
	}

	if err != nil {
		tracing.RecordError(span, err)
	} else {
		tracing.SetSpanOK(span)
	}

	return ev, err
}

// processApplicationEvent processes an incoming event that has an application
// target.
func (s *Server) processApplicationEvent(ctx context.Context, agentName string, ev *cloudevents.Event) error {
	incoming := &v1alpha1.Application{}
	err := ev.DataAs(incoming)
	if err != nil {
		return err
	}
	agentMode := s.agentMode(agentName)

	logCtx := s.logGrpcEvent().WithFields(logrus.Fields{
		"module":      "QueueProcessor",
		"client":      agentName,
		"mode":        agentMode.String(),
		"event":       ev.Type(),
		"incoming":    incoming.QualifiedName(),
		"resource_id": event.ResourceID(ev),
		"event_id":    event.EventID(ev),
	})

	// For autonomous agents, we may have to create the appropriate namespace
	// on the control plane on Create or SpecUpdate events.
	if agentMode.IsAutonomous() && (ev.Type() == event.Create.String() || ev.Type() == event.SpecUpdate.String()) {
		if created, err := s.createNamespaceIfNotExist(ctx, agentName); err != nil {
			return fmt.Errorf("could not create namespace %s: %w", agentName, err)
		} else if created {
			logCtx.Infof("Created namespace %s", agentName)
		}

		// AppProjects from the autonomous agents are prefixed with the agent name
		incoming.Spec.Project, err = appproject.PrefixedName(agentName, incoming.Spec.Project)
		if err != nil {
			return fmt.Errorf("could not prefix project name: %w", err)
		}

		// In autonomous mode, Drop ownerReferences from the agent-side resource
		// Having ownerReferences can lead to garbage-collection of the resource on the control plane, if owner is missing
		incoming.OwnerReferences = nil

		// Set the destination name to the cluster mapping for the agent
		cluster := s.clusterMgr.Mapping(agentName)
		if cluster == nil {
			return fmt.Errorf("cluster mapping not found for agent %s", agentName)
		}
		incoming.Spec.Destination.Name = cluster.Name
		incoming.Spec.Destination.Server = ""

		// Rewrite namespace for child Application entries in status.resources
		// so the UI navigates to child apps using the principal-side namespace
		for i, res := range incoming.Status.Resources {
			if res.Group == "argoproj.io" && res.Kind == "Application" {
				incoming.Status.Resources[i].Namespace = agentName
			}
		}
	}

	// When destination-based mapping is active, the agent may send apps under
	// its own installation namespace. The NamespaceRemappedAnnotation is a
	// boolean marker stamped by the agent when it remapped the app.
	if s.destinationBasedMapping && agentMode.IsManaged() {
		if _, ok := incoming.Annotations[manager.NamespaceRemappedAnnotation]; ok {
			if incoming.Namespace == s.agentNamespace(agentName) {
				incoming.SetNamespace(s.namespace)
			}
			delete(incoming.Annotations, manager.NamespaceRemappedAnnotation)
		}
	}

	switch ev.Type() {

	// App creation event will only be processed in autonomous mode
	case event.Create.String():
		if !agentMode.IsAutonomous() {
			logCtx.Debug("Discarding event, because agent is not in autonomous mode")
			return event.ErrEventDiscarded
		}

		s.sourceCache.Application.Set(incoming.UID, incoming.Spec)

		incoming.SetNamespace(agentName)
		_, err := s.appManager.Create(ctx, incoming, true)
		if err != nil {
			if !kerrors.IsAlreadyExists(err) {
				return fmt.Errorf("could not create application %s: %w", incoming.QualifiedName(), err)
			}

			// Check if the existing application is marked for deletion before attempting update
			existing, err := s.appManager.Get(ctx, incoming.Name, agentName)
			if err != nil {
				logCtx.WithError(err).Errorf("Application should exist before attempting to update")
				return nil
			}
			if existing.DeletionTimestamp != nil {
				logCtx.Trace("Application is marked for deletion, skipping update to avoid immutable field error")
				return nil
			}

			// Update the application if it already exists
			_, err = s.appManager.UpdateAutonomousApp(ctx, agentName, incoming)
			if err != nil {
				return fmt.Errorf("could not update application spec for %s: %w", incoming.QualifiedName(), err)
			}
		}
	// Spec updates are only allowed in autonomous mode
	case event.SpecUpdate.String():
		if !agentMode.IsAutonomous() {
			logCtx.Debug("Discarding event, because agent is not in autonomous mode")
			return event.NewEventNotAllowedErr("event type not allowed when mode is not autonomous")
		}

		// Check if the existing application is marked for deletion before attempting update
		existing, err := s.appManager.Get(ctx, incoming.Name, agentName)
		if err != nil {
			logCtx.WithError(err).Errorf("Application should exist before attempting to update")
			return nil
		}
		if existing.DeletionTimestamp != nil {
			logCtx.Trace("Application is marked for deletion, skipping update to avoid immutable field error")
			return nil
		}

		s.sourceCache.Application.Set(incoming.UID, incoming.Spec)

		_, err = s.appManager.UpdateAutonomousApp(ctx, agentName, incoming)
		if err != nil {
			return fmt.Errorf("could not update application spec for %s: %w", incoming.QualifiedName(), err)
		}
		logCtx.Infof("Updated application spec %s", incoming.QualifiedName())
	// Status updates are only allowed in managed mode
	case event.StatusUpdate.String():
		if !agentMode.IsManaged() {
			logCtx.Debug("Discarding event, because agent is not in managed mode")
			return event.NewEventNotAllowedErr("event type not allowed when mode is not managed")
		}

		// The incoming namespace is agent-supplied. Make sure it identifies an
		// application that is actually mapped to this agent before applying
		// the status (and any .operation) it carries.
		if err := s.assertManagedAgentOwnsApp(ctx, agentName, incoming.Namespace, incoming.Name); err != nil {
			if event.IsEventNotAllowed(err) {
				logCtx.WithError(err).Warn("Rejecting status update for an application the agent does not own")
				return err
			}
			return fmt.Errorf("could not update application status for %s: %w", incoming.QualifiedName(), err)
		}

		_, err := s.appManager.UpdateStatus(ctx, agentName, incoming)
		if err != nil {
			return fmt.Errorf("could not update application status for %s: %w", incoming.QualifiedName(), err)
		}
		logCtx.Infof("Updated application status %s", incoming.QualifiedName())
	// App deletion
	case event.Delete.String():
		if agentMode.IsAutonomous() {
			// Autonomous apps are always stored in the agent's namespace on the principal
			incoming.SetNamespace(agentName)

			// The mark must not interleave with the delete callback's recreate
			// decision; see Server.resourceLocks. The callback races the mark,
			// not the Delete, so Delete stays outside the lock.
			func() {
				key := applicationLockKey(incoming)
				s.resourceLocks.Lock(key)
				defer s.resourceLocks.Unlock(key)
				s.deletions.MarkExpected(incoming.UID)
			}()

			deletionPropagation := backend.DeletePropagationForeground
			err = s.appManager.Delete(ctx, agentName, incoming, &deletionPropagation)
			if err != nil {
				if kerrors.IsNotFound(err) {
					s.sourceCache.Application.Delete(incoming.UID)
					return nil
				}
				return fmt.Errorf("could not delete application %s: %w", incoming.QualifiedName(), err)
			}

			s.sourceCache.Application.Delete(incoming.UID)

			logCtx.Infof("Deleted application %s", incoming.QualifiedName())

		} else if agentMode.IsManaged() {

			// When destination-based mapping is disabled, apps are stored in the agent's namespace
			if !s.destinationBasedMapping {
				incoming.SetNamespace(agentName)
			}

			// The incoming namespace is agent-supplied, so check that the
			// application really is this agent's before acting on it.
			if err := s.assertManagedAgentOwnsApp(ctx, agentName, incoming.Namespace, incoming.Name); err != nil {
				if kerrors.IsNotFound(err) {
					return nil // nothing to delete
				}
				if event.IsEventNotAllowed(err) {
					logCtx.WithError(err).Warn("Rejecting delete for an application the agent does not own")
				}
				return err
			}

			app, err := s.appManager.Get(ctx, incoming.Name, incoming.Namespace)
			if err != nil {
				if kerrors.IsNotFound(err) {
					return nil // ignore not found error: no need to delete app if it doesn't exist
				}
				logCtx.WithError(err).Error("unexpected error when attempting to retrieve deleted Application")
				return err
			}

			// When we receive an 'application deleted' event from a managed agent, it should only cause the principal application to be deleted IF the principal Application is ALSO in the deletion state (deletionTimestamp is non-nil)
			if app.DeletionTimestamp == nil {
				logCtx.Warn("application was detected as deleted from managed agent, even though principal application is not in deletion state")
				return nil
			}

			// Remove the finalizers from the Application when it has been deleted from managed-agent
			if len(app.Finalizers) > 0 {
				_, err := s.appManager.RemoveFinalizers(ctx, app)
				if err != nil {
					logCtx.WithError(err).Error("unexpected error when attempting to update finalizers of deleted Application")
					return err
				}
			}

			deletionPropagation := backend.DeletePropagationForeground
			err = s.appManager.Delete(ctx, agentName, incoming, &deletionPropagation)
			if err != nil {
				if kerrors.IsNotFound(err) {
					return nil
				}
				return fmt.Errorf("could not delete application %s: %w", incoming.QualifiedName(), err)
			}
			logCtx.Infof("Deleted application %s", incoming.QualifiedName())

		} else {
			return fmt.Errorf("unexpected agent mode")
		}
	case event.Error.String():
		errData := &event.ErrorData{}
		err := ev.DataAs(errData)
		if err != nil {
			return err
		}

		if !agentMode.IsManaged() {
			logCtx.Debug("Discarding event, because agent is not in managed mode")
			return event.NewEventNotAllowedErr("event type not allowed when mode is not managed")
		}

		// errData.ResourceName/Namespace are agent-supplied and address the
		// application directly, so the ownership check applies here too.
		if err := s.assertManagedAgentOwnsApp(ctx, agentName, errData.ResourceNamespace, errData.ResourceName); err != nil {
			if event.IsEventNotAllowed(err) {
				logCtx.WithError(err).Warn("Rejecting error event for an application the agent does not own")
				return err
			}
			return fmt.Errorf("could not update application status for %s/%s: %w",
				errData.ResourceNamespace, errData.ResourceName, err)
		}

		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      errData.ResourceName,
				Namespace: errData.ResourceNamespace,
			},
			Status: v1alpha1.ApplicationStatus{
				Health: v1alpha1.AppHealthStatus{
					Status: health.HealthStatusDegraded,
				},
				Conditions: []v1alpha1.ApplicationCondition{
					{
						Type:    application.AppConditionAgentError.String(),
						Message: fmt.Sprintf("Error occurred on cluster managed by agent %s: %s", agentName, errData.Message),
					},
				},
			},
		}

		_, err = s.appManager.UpdateStatus(ctx, agentName, app)
		if err != nil {
			return fmt.Errorf("could not update application status for %s: %w", app.QualifiedName(), err)
		}

	default:
		return fmt.Errorf("unable to process event of type %s", ev.Type())
	}

	return nil
}

// processAppProjectEventRoleLine processes Argo CD RBAC line from AppProject resource of 'spec.roles[].policies[]', and returns a version of that line that has been translated for the target environment (for example, translating an autonomous agent AppProject to principal Argo CD)
// - If we can't translate the line (for example, it's not applicable or doesn't have the expected format), it is returned as-is
// - Only used for translating AppProjects from autonomous mode agents.
// params:
// - policyLineInputParam - As above
// - roleName - Value from .spec.roles[x].name
// - newAppprojectName - translated AppProject resource name
// - oldAppprojectName - untranslated AppProject resource name
// - autonomousAgentApplicationNamespace is the namespace (on principal cluster) within which Applications from autonomous agent cluster are stored.
// For reference:
// - https://argo-cd.readthedocs.io/en/stable/user-guide/projects/#configuring-rbac-with-projects
// - https://argo-cd.readthedocs.io/en/stable/operator-manual/rbac/
func processAppProjectEventRoleLine(policyLineInputParam string, roleName string, newAppprojectName string, oldAppprojectName string, autonomousAgentApplicationNamespace string) string {
	// Example policy line:
	// p, proj:my-project:read-only, applications, get, my-project/*, allow
	fields := strings.Split(policyLineInputParam, ",")
	if len(fields) != 6 {
		return policyLineInputParam
	}

	if strings.TrimSpace(fields[0]) != "p" { // Sanity test
		return policyLineInputParam
	}

	// We only attempt to transform these resources, return for any other resource
	resourceType := strings.TrimSpace(fields[2])
	switch resourceType {
	case "applications", "applicationsets", "logs", "exec":
	default:
		return policyLineInputParam
	}

	// Only process 'proj:' prefixed lines
	roleNameScopedToProject := strings.TrimSpace(fields[1])
	if !strings.HasPrefix(roleNameScopedToProject, "proj:") {
		return policyLineInputParam // This function doesn't touch non-'proj:' lines, so just return
	}

	// Replace field 1 if it's targeting a project (has 'proj:' prefix), AND that project matches oldAppprojectName, AND the role matches rolename
	parts := strings.SplitN(roleNameScopedToProject, ":", 3)
	if len(parts) == 3 {
		if parts[1] != oldAppprojectName {
			return policyLineInputParam // Unexpected value, return the line unmodified
		}
		if parts[2] != roleName {
			return policyLineInputParam // Unexpected value, return the line unmodified
		}
		// We've verified it matches 'proj:(proj name):(role name)', so we are safe to replace the proj value.
		parts[1] = newAppprojectName
		fields[1] = strings.Replace(fields[1], roleNameScopedToProject, strings.Join(parts, ":"), 1)
	}

	// Since Application in any namespace is enabled on principal in the autonomous case, the field must have this form:
	// <app-project>/<app-ns>/<app-name>
	// e.g. example-project/app-namespace/my-app
	//
	// We expect it will have this value pre-transform:
	// <app-project>/<app-name>
	objectValue := strings.TrimSpace(fields[4])

	// Replace field 4, from <app-project>/<app-name> -> <app-project>/<app-ns>/<app-name>, where app-ns is 'autonomousAgentApplicationNamespace'
	if parts := strings.Split(objectValue, "/"); len(parts) == 2 {
		projPart := parts[0]

		if projPart == oldAppprojectName { // Update appProject only value only if it matches
			projPart = newAppprojectName // appproject name on autonomous cluster -> appproject name on principal cluster
		} else {
			return policyLineInputParam // No match, so return the line unmodified
		}

		fields[4] = " " + projPart + "/" + autonomousAgentApplicationNamespace + "/" + parts[1]
	}

	return strings.Join(fields, ",")
}

func (s *Server) processAppProjectEvent(ctx context.Context, agentName string, ev *cloudevents.Event) error {
	incoming := &v1alpha1.AppProject{}
	err := ev.DataAs(incoming)
	if err != nil {
		return err
	}
	agentMode := s.agentMode(agentName)

	logCtx := s.logGrpcEvent().WithFields(logrus.Fields{
		"module":      "QueueProcessor",
		"client":      agentName,
		"mode":        agentMode.String(),
		"event":       ev.Type(),
		"incoming":    incoming.Name,
		"resource_id": event.ResourceID(ev),
		"event_id":    event.EventID(ev),
	})

	eventAppProjectIncomingName := incoming.Name

	// AppProjects coming from different autonomous agents could have the same name,
	// so we prefix the project name with the agent name
	if agentMode.IsAutonomous() {
		// Check prefix name beforehand so if it is invalid the old project that might still
		// exist will not be deleted.
		prefixedName, err := appproject.PrefixedName(agentName, incoming.Name)
		if err != nil {
			// The hashed scheme might be invalid so clean up old prefixed app project if this is a
			// delete event
			if ev.Type() == event.Delete.String() {
				deleteErr := s.deleteOldPrefixedAppProject(ctx, agentName, incoming)
				if deleteErr != nil {
					return fmt.Errorf("error could not delete old prefixed app project: %w", deleteErr)
				}
				s.sourceCache.AppProject.Delete(incoming.UID)
			}
			return fmt.Errorf("could not prefix project name: %w", err)
		}

		err = s.deleteOldPrefixedAppProject(ctx, agentName, incoming)
		if err != nil {
			return fmt.Errorf("could not delete old prefixed app project: %w", err)
		}

		incoming.Name = prefixedName
		// Set the source namespaces to allow the agent's namespace on the principal
		incoming.Spec.SourceNamespaces = []string{agentName}

		// In autonomous mode, Drop ownerReferences from the incoming resource
		// This can lead to garbage-collection of the resource on the control plane, if owner is missing For example, AppSet
		incoming.OwnerReferences = nil

		// Set all destinations to point to the agent cluster
		for i := range incoming.Spec.Destinations {
			incoming.Spec.Destinations[i].Name = agentName
			incoming.Spec.Destinations[i].Server = "*"
		}

		// Translate ProjectRole policies from autonomous context to principal context (see processAppProjectEventRoleLine for details)
		newRoles := make([]v1alpha1.ProjectRole, 0)
		for _, role := range incoming.Spec.Roles {

			newPolicies := make([]string, 0)
			for _, policy := range role.Policies {

				policy = processAppProjectEventRoleLine(policy, role.Name, incoming.Name, eventAppProjectIncomingName, agentName)
				newPolicies = append(newPolicies, policy)
			}
			role.Policies = newPolicies

			newRoles = append(newRoles, role)
		}
		incoming.Spec.Roles = newRoles
	}

	switch ev.Type() {

	// AppProject creation event will only be processed in autonomous mode
	case event.Create.String():
		if agentMode.IsAutonomous() {
			incoming.SetNamespace(s.namespace)

			s.sourceCache.AppProject.Set(incoming.UID, incoming.Spec)

			_, err := s.projectManager.Create(ctx, incoming, true)
			if err != nil {
				return fmt.Errorf("could not create app-project %s: %w", incoming.Name, err)
			}
		} else {
			logCtx.Debugf("Discarding event, because agent is not in autonomous mode")
			return event.ErrEventDiscarded
		}
	// AppProject spec updates are only allowed in autonomous mode
	case event.SpecUpdate.String():
		if !agentMode.IsAutonomous() {
			logCtx.Debug("Discarding event, because agent is not in autonomous mode")
			return event.NewEventNotAllowedErr("event type not allowed when mode is not autonomous")
		}

		incoming.SetNamespace(s.namespace)

		s.sourceCache.AppProject.Set(incoming.UID, incoming.Spec)

		_, err := s.projectManager.UpdateAppProject(ctx, incoming)
		if err != nil {
			return fmt.Errorf("could not update app-project %s: %w", incoming.Name, err)
		}
		logCtx.Infof("Updated appProject %s from agent %s", incoming.Name, agentName)
	// AppProject deletion
	case event.Delete.String():
		if !agentMode.IsAutonomous() {
			return event.NewEventNotAllowedErr("event type not allowed when mode is not autonomous")
		}

		incoming.SetNamespace(s.namespace)

		// The mark must be atomic with respect to the informer callback's recreate decision.
		func() {
			key := appProjectLockKey(incoming)
			s.resourceLocks.Lock(key)
			defer s.resourceLocks.Unlock(key)
			s.deletions.MarkExpected(incoming.UID)
		}()

		deletionPropagation := backend.DeletePropagationForeground
		err := s.projectManager.Delete(ctx, incoming, &deletionPropagation)
		if err != nil {
			if kerrors.IsNotFound(err) {
				s.sourceCache.AppProject.Delete(incoming.UID)
				return nil
			}
			return fmt.Errorf("could not delete app-project %s: %w", incoming.Name, err)
		}

		s.sourceCache.AppProject.Delete(incoming.UID)
		logCtx.Infof("Deleted app-project %s", incoming.Name)
	default:
		return fmt.Errorf("unable to process event of type %s", ev.Type())
	}

	return nil
}

// processClusterCacheInfoUpdateEvent processes the clusterCacheInfoUpdate event received from the agent.
// It updates the cluster cache stats in the principal's cluster cache.
func (s *Server) processClusterCacheInfoUpdateEvent(agentName string, ev *cloudevents.Event) error {
	clusterInfo := &event.ClusterCacheInfo{}
	err := ev.DataAs(clusterInfo)
	if err != nil {
		return err
	}

	agentMode := s.agentMode(agentName)
	s.logGrpcEvent().WithFields(logrus.Fields{
		"module":      "QueueProcessor",
		"client":      agentName,
		"mode":        agentMode.String(),
		"event":       ev.Type(),
		"resource_id": event.ResourceID(ev),
		"event_id":    event.EventID(ev),
	}).Debug("Processing clusterCacheInfoUpdate event")

	return s.clusterMgr.SetClusterCacheStats(clusterInfo, agentName)
}

// processHeartbeatEvent processes heartbeat ping events from agents.
// The ping keeps the gRPC stream active and prevents service mesh idle timeouts.
// No response is needed - ping itself should reset the service mesh idle timer.
func (s *Server) processHeartbeatEvent(agentName string, ev *cloudevents.Event) error {
	s.logGrpcEvent().WithFields(logrus.Fields{
		"module": "QueueProcessor",
		"client": agentName,
		"event":  ev.Type(),
	}).Debug("Received heartbeat")
	return nil
}

// processRedisEventResponse proceses (redis) messages received from agents:
// - These messages will be Get responses, initial Subscribe response, and (async) Subscribe notifications
func (s *Server) processRedisEventResponse(ctx context.Context, logCtx *logrus.Entry, agentName string, ev *cloudevents.Event) error {
	resReq := &event.RedisResponse{}
	err := ev.DataAs(resReq)
	if err != nil {
		return err
	}

	if resReq.ConnectionUUID == "" {
		return fmt.Errorf("invalid connectionID seen in redis messsage")
	}

	// Wait up to 30 seconds for event to be handled
	ctx, cancelFunc := context.WithTimeout(ctx, time.Second*30)
	defer cancelFunc()

	logCtx = logCtx.WithField("connectionUUID", resReq.ConnectionUUID).WithField("agent-name", agentName)

	if resReq.Body.PushFromSubscribe != nil {

		logCtx = logCtx.WithField("channelName", resReq.Body.PushFromSubscribe.ChannelName)

		logCtx.Tracef("handling PushFromSubscribe, retrieving tracked channel")

		// PushFromSubscribe is asynchronous, so we can't use event id tracker to find the corresponding channel.
		// - We instead use connection id, which maps directly to the connection from Argo CD
		trAgent, evChan := s.redisProxy.ConnectionIDTracker.Tracked(resReq.ConnectionUUID)
		if evChan == nil {
			logCtx.Debug("connection UUID is no longer in connectionIDTracker, likely the principal connection has closed")
			return nil
		}

		if trAgent != agentName {
			err := fmt.Errorf("agent mismap between event and tracking for PushFromSubscribe: '%s' '%s' '%s'", trAgent, agentName, resReq.ConnectionUUID)
			return err
		}

		logCtx.Tracef("handling PushFromSubscribe, sending message to tracked channel")

		// Forward the event back to the appropriate receiver via connection-specific channel.
		// NOTE: the receiver can StopTracking() and close this channel while a late agent
		// response is in-flight. Never panic the principal on "send on closed channel".
		err = safeSendCloudEvent(ctx, evChan, ev)

		if err == nil {
			logCtx.Tracef("handling PushFromSubscribe, sent message to tracked channel")
		} else {
			logCtx.WithError(err).Error("error waiting for response to be read")
		}

		return err
	}

	logCtx = logCtx.WithField("eventID", resReq.UUID)

	// For all other responses, we send the event on the eventIDTracker channel

	// We need to make sure that a) the event is tracked at all, and b) the
	// event is for the currently processed agent.
	trAgent, evChan := s.redisProxy.EventIDTracker.Tracked(resReq.UUID)
	if evChan == nil {
		logCtx.Errorf("redis response not tracked for eventID")
		return fmt.Errorf("redis response not tracked")
	}
	if trAgent != agentName {
		logCtx.Errorf("agent mismap between event and tracking: '%s' '%s'", trAgent, agentName)
		return fmt.Errorf("agent mismap between event and tracking: '%s' '%s'", trAgent, agentName)
	}

	logCtx.Trace("sending message to eventIDTracker channel")

	// Forward the message back to the appropriate receiver via event-specific channel.
	// NOTE: the receiver can StopTracking() and close this channel while a late agent
	// response is in-flight. Never panic the principal on "send on closed channel".
	err = safeSendCloudEvent(ctx, evChan, ev)

	logCtx.Trace("sent message to eventIDTracker channel")

	return err
}

// processResourceEventResponse will process a response to a resource request
// event.
func (s *Server) processResourceEventResponse(ctx context.Context, agentName string, ev *cloudevents.Event) error {
	UUID := event.EventID(ev)
	// We need to make sure that a) the event is tracked at all, and b) the
	// event is for the currently processed agent.
	trAgent, evChan := s.resourceProxy.Tracked(UUID)
	if evChan == nil {
		return fmt.Errorf("resource response not tracked")
	}
	if trAgent != agentName {
		return fmt.Errorf("agent mismap between event and tracking")
	}

	// Get the resource response body from the event
	resReq := &event.ResourceResponse{}
	err := ev.DataAs(resReq)
	if err != nil {
		return err
	}

	// There should be someone at the receiving end of the channel to read and
	// process the event. Typically, this will be the resource proxy. However,
	// we will not wait forever for the response to be read.
	// NOTE: the receiver can StopTracking() and close this channel while a late agent
	// response is in-flight. Never panic the principal on "send on closed channel".
	err = safeSendCloudEvent(ctx, evChan, ev)

	return err
}

// safeSendCloudEvent attempts to send a CloudEvent on a channel.
// If the channel is closed concurrently, it converts the resulting panic into
// a benign outcome (nil error), because the response is no longer needed.
func safeSendCloudEvent(ctx context.Context, ch chan *cloudevents.Event, ev *cloudevents.Event) (err error) {
	defer func() {
		if r := recover(); r != nil {
			// Channel was closed by StopTracking() while the response was in-flight.
			// Dropping the response is fine; crashing the principal is not.
			log().WithFields(logrus.Fields{
				"event_id": event.EventID(ev),
				"panic":    r,
			}).Warn("recovered from panic while sending cloud event, likely due to channel being closed")
			err = nil
		}
	}()
	select {
	case ch <- ev:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("error waiting for response to be read: %w", ctx.Err())
	}
}

// processIncomingResourceResyncEvent will handle the incoming resync events from the agent
func (s *Server) processIncomingResourceResyncEvent(ctx context.Context, agentName string, ev *cloudevents.Event) error {
	agentMode := s.agentMode(agentName)
	logCtx := s.logGrpcEvent().WithFields(logrus.Fields{
		"module":      "QueueProcessor",
		"client":      agentName,
		"mode":        agentMode.String(),
		"event":       ev.Type(),
		"resource_id": event.ResourceID(ev),
		"event_id":    event.EventID(ev),
	})

	dynClient, err := dynamic.NewForConfig(s.kubeClient.RestConfig)
	if err != nil {
		return err
	}

	sendQ := s.queues.SendQ(agentName)
	if sendQ == nil {
		return fmt.Errorf("queue not found for agent: %s", agentName)
	}

	resyncHandler := resync.NewRequestHandler(dynClient, sendQ, s.events, s.resources.Get(agentName), logCtx, manager.ManagerRolePrincipal, s.namespace).
		WithDestinationBasedMapping(s.destinationBasedMapping).
		WithPrincipalUID(s.principalUID).
		WithPeerNamespace(s.agentNamespace(agentName)).
		WithAppOwnerResolver(s.getAgentNameForApp)

	switch ev.Type() {
	case event.SyncedResourceList.String():
		if agentMode != types.AgentModeManaged {
			return fmt.Errorf("principal can only handle SyncedResourceList request in the managed mode")
		}

		incoming := &event.RequestSyncedResourceList{}
		if err := ev.DataAs(incoming); err != nil {
			return err
		}

		return resyncHandler.ProcessSyncedResourceListRequest(agentName, incoming)
	case event.ResponseSyncedResource.String():
		if agentMode != types.AgentModeAutonomous {
			return fmt.Errorf("principal can only handle SyncedResource request in autonomous mode")
		}

		incoming := &event.SyncedResource{}
		if err := ev.DataAs(incoming); err != nil {
			return err
		}

		// Using agentName as the namespace
		incoming.Namespace = agentName

		return resyncHandler.ProcessIncomingSyncedResource(ctx, incoming, agentName)
	case event.EventRequestUpdate.String():
		if agentMode != types.AgentModeManaged {
			return fmt.Errorf("principal can only handle request update in the managed mode")
		}

		incoming := &event.RequestUpdate{}
		if err := ev.DataAs(incoming); err != nil {
			return err
		}

		return resyncHandler.ProcessRequestUpdateEvent(ctx, agentName, agentMode, incoming)
	case event.EventRequestResourceResync.String():
		if agentMode != types.AgentModeAutonomous {
			return fmt.Errorf("principal can only handle ResourceResync request in autonomous mode")
		}

		incoming := &event.RequestResourceResync{}
		if err := ev.DataAs(incoming); err != nil {
			return err
		}

		return resyncHandler.ProcessIncomingResourceResyncRequest(ctx, agentName)
	default:
		return fmt.Errorf("invalid type of resource resync: %s", ev.Type())
	}
}

// eventProcessor is the main loop to process event from the receiver queue,
// i.e. events coming from the connect agents. It will process events from
// different agents in parallel, but it will not parallelize processing of
// events from the same queue. These latter events need to be processed in
// sequential order, in any case.
func (s *Server) eventProcessor(ctx context.Context) error {
	sem := semaphore.NewWeighted(s.options.eventProcessors)
	queueLock := namedlock.NewNamedLock()
	baseLogCtx := s.logGrpcEvent().WithField("module", "EventProcessor")
	for {
		queuesProcessed := 0
		for _, queueName := range s.queues.Names() {
			select {
			case <-ctx.Done():
				baseLogCtx.Infof("Shutting down event processor")
				return nil
			default:
				// Though unlikely, the agent might have disconnected, and
				// the queue will be gone. In this case, we'll just skip.
				q := s.queues.RecvQ(queueName)
				if q == nil {
					baseLogCtx.WithField("queueName", queueName).Debugf("Queue disappeared -- client probably has disconnected")
					break
				}

				// Since q.Get() is blocking, we want to make sure something is actually
				// in the queue before we try to grab it.
				if q.Len() == 0 {
					break
				}

				// We lock this specific queue, so that we won't process two
				// items of the same queue at the same time. Queues must be
				// processed in FIFO order, always.
				//
				// If it's not possible to get a lock (i.e. a lock is already
				// being held elsewhere), we continue with the next queue.
				if !queueLock.TryLock(queueName) {
					// logCtx.Tracef("Could not acquire queue lock, skipping queue")
					break
				}

				queueLogCtx := baseLogCtx.WithField("queueName", queueName)

				queuesProcessed += 1

				queueLogCtx.Trace("Acquired queue lock")

				err := sem.Acquire(ctx, 1)
				if err != nil {
					queueLogCtx.Tracef("Error acquiring semaphore: %v", err)
					queueLock.Unlock(queueName)
					break
				}

				queueLogCtx.Trace("Acquired semaphore")

				go func(agentName string, q workqueue.TypedRateLimitingInterface[*cloudevents.Event], logCtx *logrus.Entry) {
					defer func() {
						sem.Release(1)
						queueLock.Unlock(agentName)
					}()

					ev, err := s.processRecvQueue(ctx, agentName, q)
					if err != nil {
						logCtx.WithField("client", agentName).WithError(err).Errorf("Could not process agent receiver queue")
						// Don't send an ACK if it is a retryable error.
						if kube.IsRetryableError(err) {
							logCtx.Trace("Skipping ACK for retryable errors")
							return
						}
					}

					// processRecvQueue returns a nil event when the queue was
					// shut down or yielded no item. There is nothing to ACK in
					// that case, and dereferencing ev below would panic.
					if ev == nil {
						return
					}

					// Send an ACK if the event is processed successfully.
					sendQ := s.queues.SendQ(agentName)
					if sendQ == nil {
						logCtx.Debugf("Queue disappeared -- client probably has disconnected")
						return
					}
					logCtx = logCtx.WithFields(logrus.Fields{
						"resource_id": event.ResourceID(ev),
						"event_id":    event.EventID(ev),
						"type":        ev.Type(),
					})

					logCtx.Trace("sending an ACK for an event")
					sendQ.Add(s.events.ProcessedEvent(event.EventProcessed, event.New(ev, targets.EventAck)))
				}(queueName, q, queueLogCtx)
			}
		}
		// Give the CPU a little rest when no agents are connected
		if queuesProcessed == 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// StartEventProcessor will start the event processor, which processes items
// from all queues as the items appear in the queues. Processing will be
// performed in parallel, and in the background, until the context ctx is done.
//
// If an error occurs before the processor could be started, it will be
// returned.
func (s *Server) StartEventProcessor(ctx context.Context) error {
	var err error
	go func() {
		log().Infof("Starting event processor")
		err = s.eventProcessor(ctx)
	}()
	return err
}

func (s *Server) createNamespaceIfNotExist(ctx context.Context, name string) (bool, error) {
	if !s.autoNamespaceAllow {
		return false, nil
	}
	if s.autoNamespacePattern != nil {
		if !s.autoNamespacePattern.MatchString(name) {
			return false, nil
		}
	}
	// TODO: Handle namespaces that are currently being deleted in a graceful
	// way.
	_, err := s.kubeClient.Clientset.CoreV1().Namespaces().Get(ctx, name, v1.GetOptions{})
	if err != nil {
		if !kerrors.IsNotFound(err) {
			return false, err
		} else {
			_, err = s.kubeClient.Clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
				ObjectMeta: v1.ObjectMeta{
					Name:   name,
					Labels: s.autoNamespaceLabels,
				},
			},
				v1.CreateOptions{})
			return true, err
		}
	}
	return false, nil
}

// assertManagedAgentOwnsApp verifies that the incoming Application identified by
// (namespace, name) is actually mapped to the authenticated managed agent agentName.
//
// Without this check a managed agent could send status-update, error or
// delete events naming an Application that belongs to a *different* agent,
// and the principal would apply them (a confused-deputy). The check is only
// needed with destination-based mapping: with namespace-based mapping an
// agent's applications always live in a namespace equal to the agent name,
// and every write path pins the namespace to agentName before touching the
// backend, so cross-agent addressing is impossible by construction.
//
// Ownership is resolved with getAgentNameForApp - the very same predicate the
// principal uses to route applications *to* agents. Using one predicate for
// both directions guarantees that anything the principal would ever send to
// an agent is also accepted back from it, so the check cannot reject
// legitimate traffic.
//
// Errors from looking up the application (including NotFound) are returned
// unwrapped so that callers can keep their existing not-found semantics.
func (s *Server) assertManagedAgentOwnsApp(ctx context.Context, agentName, namespace, name string) error {
	if !s.destinationBasedMapping {
		return nil
	}

	existing, err := s.appManager.Get(ctx, name, namespace)
	if err != nil {
		return err
	}

	// A managed agent shouldn't update an application owned by an
	// autonomous agent.
	if s.isResourceFromAutonomousAgent(existing) {
		return event.NewEventNotAllowedErr(
			"managed agent %q may not modify application %s/%s, which belongs to an autonomous agent",
			agentName, namespace, name)
	}

	if owner := s.getAgentNameForApp(existing); owner != agentName {
		return event.NewEventNotAllowedErr(
			"agent %q may not modify application %s/%s, which is mapped to agent %q",
			agentName, namespace, name, owner)
	}

	return nil
}

// deleteOldPrefixAppProject checks to see if the old prefixed name AppProject exists.
// Before the <agent-name-hash>-<agent-name>-<project-name> scheme was used, AppProjects
// on an autonomous agent were set as <agent-name>-<project-name>. If you used a version
// where that was true then on update those AppProjects with the old scheme might still exist.
// This function deletes them by looking up the old AppProject and if it exists checking if its
// source uid matches the incoming AppProject and if so delete the old prefixed AppProject.
func (s *Server) deleteOldPrefixedAppProject(ctx context.Context, agentName string, incoming *v1alpha1.AppProject) error {
	oldPrefixedName := agentName + "-" + incoming.Name

	oldProject, err := s.projectManager.Get(ctx, oldPrefixedName, s.namespace)
	if err != nil {
		if kerrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	annotations := oldProject.GetAnnotations()
	oldSourceUID, ok := annotations[manager.SourceUIDAnnotation]
	if !ok {
		return nil
	}

	// Return early if they do not match because this may not be the same object
	if oldSourceUID != string(incoming.UID) {
		return nil
	}

	// Return early if the source namespaces on the old project do not match the agent's name
	// No source namespaces means this could be another app project so leave it alone
	if len(oldProject.Spec.SourceNamespaces) == 0 {
		return nil
	}
	if oldProject.Spec.SourceNamespaces[0] != agentName {
		return nil
	}

	func() {
		key := appProjectLockKey(oldProject)
		s.resourceLocks.Lock(key)
		defer s.resourceLocks.Unlock(key)
		s.deletions.MarkExpected(ktypes.UID(oldSourceUID))
	}()

	deletePropagation := backend.DeletePropagationForeground
	err = s.projectManager.Delete(ctx, oldProject, &deletePropagation)
	if err != nil {
		if kerrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	key := resources.NewResourceKeyFromAppProject(oldProject)
	s.resources.Remove(agentName, key)
	s.sourceCache.AppProject.Delete(oldProject.UID)
	return nil
}
