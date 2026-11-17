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
	"sync"

	"github.com/argoproj-labs/argocd-agent/internal/blocklist"
	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/event/targets"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/manager/appproject"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/internal/tracing"
	"github.com/argoproj-labs/argocd-agent/pkg/replication"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	synccommon "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
)

const (
	operationcreate = "create"
	operationupdate = "update"
	operationdelete = "delete"
)

// stampEvent stamps the principal identity on the event and injects trace context.
func (s *Server) stampEvent(ctx context.Context, ev *cloudevents.Event) {
	if s.principalUID != "" {
		event.SetPrincipalUID(ev, s.principalUID)
	}
	tracing.InjectTraceContext(ctx, ev)
}

// newAppCallback is executed when a new application event was emitted from
// the informer and needs to be sent out to an agent. If the receiving agent
// is in autonomous mode, this event will be discarded.
func (s *Server) newAppCallback(outbound *v1alpha1.Application) {
	logCtx := log().WithFields(logrus.Fields{
		"component":        "EventCallback",
		"event":            "application_new",
		"application_name": outbound.Name,
	})

	agentName := s.getAgentNameForApp(outbound)
	if agentName == "" {
		logCtx.Error("Failed to get agent name for application")
		return
	}

	if !s.IsActive() {
		return
	}

	ctx, span := s.startSpan(operationcreate, "Application", outbound)
	defer span.End()

	logCtx = logCtx.WithField("queue", agentName)

	if s.clusterMgr != nil && !s.clusterMgr.HasMapping(agentName) {
		logCtx.Error("Application is targeting an invalid agent, skipping creation")
		return
	}

	if !s.queues.HasQueuePair(agentName) {
		if err := s.queues.Create(agentName); err != nil {
			logCtx.WithError(err).Error("failed to create a queue pair for agent")
			return
		}
		logCtx.Trace("Created a new queue pair for the agent")
	}
	q := s.queues.SendQ(agentName)
	if q == nil {
		logCtx.Errorf("Help! queue pair for agent %s disappeared!", agentName)
		return
	}

	s.resources.Add(agentName, resources.NewResourceKeyFromApp(outbound))
	s.trackAppToAgent(outbound, agentName)

	ev := s.events.ApplicationEvent(event.Create, outbound)
	// Inject trace context into the event for propagation to agent
	s.stampEvent(ctx, ev)
	q.Add(ev)
	s.ha.ForwardEventForReplication(event.New(ev, targets.Application), agentName, replication.DirectionOutbound)
	logCtx.Tracef("Added app %s to send queue, total length now %d", outbound.QualifiedName(), q.Len())

	if s.metrics != nil {
		s.metrics.ApplicationCreated.Inc()
	}
}

func (s *Server) updateAppCallback(old *v1alpha1.Application, new *v1alpha1.Application) {
	logCtx := log().WithFields(logrus.Fields{
		"component":        "EventCallback",
		"event":            "application_update",
		"application_name": old.Name,
	})

	if !s.IsActive() {
		return
	}
	s.watchLock.Lock()
	defer s.watchLock.Unlock()

	ctx, span := s.startSpan(operationupdate, "Application", old)
	defer span.End()

	if s.destinationBasedMapping {
		s.handleAppAgentChange(ctx, old, new, logCtx)
	}

	agentName := s.getAgentNameForApp(new)
	if agentName == "" {
		logCtx.Error("Failed to get agent name for application")
		return
	}

	logCtx = logCtx.WithField("queue", agentName)

	if s.clusterMgr != nil && !s.clusterMgr.HasMapping(agentName) {
		logCtx.Warn("Application is targeting an invalid agent, skipping update")
		return
	}

	s.resources.Add(agentName, resources.NewResourceKeyFromApp(new))
	s.trackAppToAgent(new, agentName)

	reverted := false
	var revertedApp *v1alpha1.Application
	if s.isResourceFromAutonomousAgent(new) {
		// Remove finalizers from autonomous agent applications if it is being deleted
		if new.DeletionTimestamp != nil && len(new.Finalizers) > 0 {
			updated, err := s.appManager.RemoveFinalizers(s.ctx, new)
			if err != nil {
				logCtx.WithError(err).Error("Failed to remove finalizers from autonomous application")
			} else {
				logCtx.Debug("Removed finalizers from autonomous application to allow deletion")
				new = updated
				// Register the expected deletion so deleteAppCallback won't recreate it.
				// The lock is redundant while both callbacks share one informer
				// goroutine, but it is uncontended and keeps every MarkExpected
				// on the principal consistent. Only place holding both locks.
				if s.deletions != nil {
					if srcUID, ok := new.Annotations[manager.SourceUIDAnnotation]; ok && srcUID != "" {
						func() {
							key := applicationLockKey(new)
							s.resourceLocks.Lock(key)
							defer s.resourceLocks.Unlock(key)
							s.deletions.MarkExpected(ktypes.UID(srcUID))
						}()
					}
				}
			}
		}
	}

	// Capture ignore status before RevertAutonomousAppChanges, which writes a
	// corrective update and replaces the app's ignored resourceVersion.
	if s.appManager.IsChangeIgnored(new.QualifiedName(), new.ResourceVersion) {
		logCtx.WithField("resource_version", new.ResourceVersion).Debugf("Resource version has already been seen")
		return
	}

	if s.isResourceFromAutonomousAgent(new) {
		// Revert modifications on autonomous agent applications
		revertedApp = new.DeepCopy()
		if s.appManager.RevertAutonomousAppChanges(s.ctx, revertedApp, s.sourceCache.Application) {
			logCtx.Trace("Modifications to the application are reverted")
			reverted = true
		}
	}

	terminateOperation := isTerminateOperation(old, new)
	setOperation := !terminateOperation && old.Operation == nil && new.Operation != nil
	// A trigger is a one-shot request rather than state, so the revert leaves
	// it in place and it still has to reach the agent. The corrective write's
	// own resourceVersion is ignored, so its informer event will not carry it
	// either.
	refreshRequested := triggerRequested(old, new)
	if reverted && !terminateOperation && !setOperation && !refreshRequested {
		return
	}

	if !s.queues.HasQueuePair(agentName) {
		if err := s.queues.Create(agentName); err != nil {
			logCtx.WithError(err).Error("failed to create a queue pair for agent")
			return
		}
		logCtx.Trace("Created a new queue pair for the agent")
	}
	q := s.queues.SendQ(agentName)
	if q == nil {
		logCtx.Error("Help! Queue pair has disappeared!")
		return
	}

	var ev *cloudevents.Event
	if terminateOperation {
		target := new
		if reverted {
			target = revertedApp
		}
		ev = s.events.ApplicationEvent(event.TerminateOperation, target)
	} else if !reverted {
		// DeepCopy to avoid mutating the informer object.
		// Strip the operation from SpecUpdate; operations are
		// delivered via a dedicated SetOperation event instead.
		out := new.DeepCopy()
		out.Operation = nil
		ev = s.events.ApplicationEvent(event.SpecUpdate, out)
	} else if refreshRequested {
		// The drift is corrected, so there is nothing about the application
		// left to send, but the trigger it also carries still has to cross.
		// SpecUpdate is the only event that transports annotations, so it
		// goes out on the corrected copy rather than the drifted one.
		out := revertedApp.DeepCopy()
		out.Operation = nil
		ev = s.events.ApplicationEvent(event.SpecUpdate, out)
	}

	if ev != nil {
		// Inject trace context into the event for propagation to agent
		s.stampEvent(ctx, ev)
		q.Add(ev)
		s.ha.ForwardEventForReplication(event.New(ev, targets.Application), agentName, replication.DirectionOutbound)
		logCtx.WithField("event_type", ev.Type()).Tracef("Added app to send queue, total length now %d", q.Len())
	}

	// When a new operation appears (nil → non-nil), send it as a separate
	// SetOperation event so that it is not overwritten by the next SpecUpdate.
	// This still runs when autonomous drift was reverted so the operation is not
	// dropped while the reverted update's own resourceVersion is ignored.
	if setOperation {
		target := new
		if reverted {
			target = revertedApp
		}
		opEv := s.events.ApplicationEvent(event.SetOperation, target)
		tracing.InjectTraceContext(ctx, opEv)
		q.Add(opEv)
		s.ha.ForwardEventForReplication(event.New(opEv, targets.Application), agentName, replication.DirectionOutbound)
		logCtx.WithField("event_type", opEv.Type()).Trace("Added SetOperation to send queue")
	}

	if s.metrics != nil {
		s.metrics.ApplicationUpdated.Inc()
	}
}

func (s *Server) deleteAppCallback(outbound *v1alpha1.Application) {
	logCtx := log().WithFields(logrus.Fields{
		"component":        "EventCallback",
		"event":            "application_delete",
		"application_name": outbound.Name,
	})

	agentName := s.getAgentNameForApp(outbound)
	if agentName == "" {
		logCtx.Error("Failed to get agent name for application")
		return
	}

	if !s.IsActive() {
		return
	}

	s.resources.Remove(agentName, resources.NewResourceKeyFromApp(outbound))
	s.untrackAppToAgent(outbound)

	ctx, span := s.startSpan(operationdelete, "Application", outbound)
	defer span.End()

	logCtx = logCtx.WithField("queue", agentName)

	// Revert user-initiated deletion on autonomous agent applications
	if s.isResourceFromAutonomousAgent(outbound) {
		// Locked across the whole check-and-recreate: a mark landing midway
		// would have us recreate an app the agent has already deleted.
		reverted, err := func() (bool, error) {
			key := applicationLockKey(outbound)
			s.resourceLocks.Lock(key)
			defer s.resourceLocks.Unlock(key)
			return manager.RevertUserInitiatedDeletion(s.ctx, outbound, s.deletions, s.appManager, logCtx)
		}()
		if err != nil {
			logCtx.WithError(err).Error("failed to revert invalid deletion of application")
			return
		}
		if reverted {
			logCtx.Trace("Deleted application is recreated")
			return
		}
	}

	if !s.queues.HasQueuePair(agentName) {
		if s.clusterMgr != nil && !s.clusterMgr.HasMapping(agentName) {
			logCtx.Warn("Application is targeting an invalid agent, skipping deletion")
			return
		}
		if err := s.queues.Create(agentName); err != nil {
			logCtx.WithError(err).Error("failed to create a queue pair for agent")
			return
		}
		logCtx.Trace("Created a new queue pair for the agent")
	}
	q := s.queues.SendQ(agentName)
	if q == nil {
		logCtx.Error("Help! Queue pair has disappeared!")
		return
	}
	ev := s.events.ApplicationEvent(event.Delete, outbound)
	// Inject trace context into the event for propagation to agent
	s.stampEvent(ctx, ev)
	logCtx.WithField("event", "DeleteApp").WithField("sendq_len", q.Len()+1).Tracef("Added event to send queue")
	q.Add(ev)
	s.ha.ForwardEventForReplication(event.New(ev, targets.Application), agentName, replication.DirectionOutbound)

	if s.metrics != nil {
		s.metrics.ApplicationDeleted.Inc()
	}
}

// newAppProjectCallback is executed when a new AppProject event was emitted from
// the informer and needs to be sent out to an agent. If the receiving agent
// is in autonomous mode, this event will be discarded.
func (s *Server) newAppProjectCallback(outbound *v1alpha1.AppProject) {
	logCtx := log().WithFields(logrus.Fields{
		"component":       "EventCallback",
		"queue":           outbound.Namespace,
		"event":           "appproject_new",
		"appproject_name": outbound.Name,
	})

	// Check if this AppProject was created by an autonomous agent
	if s.isAppProjectFromAutonomousAgent(outbound) {
		if s.IsActive() {
			if len(outbound.Spec.SourceNamespaces) > 0 {
				agentName := outbound.Spec.SourceNamespaces[0]
				s.resources.Add(agentName, resources.NewResourceKeyFromAppProject(outbound))
			}
		}
		logCtx.Debugf("Discarding event, because the appProject is managed by an autonomous agent")
		return
	}

	if !s.IsActive() {
		return
	}

	s.resources.Add(outbound.Namespace, resources.NewResourceKeyFromAppProject(outbound))

	ctx, span := s.startSpan(operationcreate, "AppProject", outbound)
	defer span.End()

	if s.metrics != nil {
		s.metrics.AppProjectCreated.Inc()
	}

	agents := s.mapAppProjectToAgents(*outbound)
	for agent := range agents {
		q := s.queues.SendQ(agent)
		if q == nil {
			logCtx.Errorf("Queue pair not found for agent %s", agent)
			continue
		}

		agentAppProject := appproject.AgentSpecificAppProject(*outbound, agent, s.destinationBasedMapping, types.AgentModeManaged)
		ev := s.events.AppProjectEvent(event.Create, &agentAppProject)
		// Inject trace context into the event for propagation to agent
		s.stampEvent(ctx, ev)
		q.Add(ev)
		logCtx.Tracef("Added appProject %s to send queue, total length now %d", outbound.Name, q.Len())
	}

	ev := s.events.AppProjectEvent(event.Create, outbound)
	s.ha.ForwardEventForReplication(event.New(ev, targets.AppProject), outbound.Namespace, replication.DirectionOutbound)

	// Reconcile repositories that reference this project.
	s.syncRepositoriesForProject(ctx, outbound.Name, outbound.Namespace, logCtx)
}

func (s *Server) updateAppProjectCallback(old *v1alpha1.AppProject, new *v1alpha1.AppProject) {
	if !s.IsActive() {
		return
	}

	if s.isAppProjectFromAutonomousAgent(new) {
		if len(new.Spec.SourceNamespaces) > 0 {
			agentName := new.Spec.SourceNamespaces[0]
			s.resources.Add(agentName, resources.NewResourceKeyFromAppProject(new))
		}
	} else {
		s.resources.Add(new.Namespace, resources.NewResourceKeyFromAppProject(new))
	}
	s.watchLock.Lock()
	defer s.watchLock.Unlock()

	ctx, span := s.startSpan(operationupdate, "AppProject", old)
	defer span.End()

	logCtx := log().WithFields(logrus.Fields{
		"component":       "EventCallback",
		"queue":           old.Namespace,
		"event":           "appproject_update",
		"appproject_name": old.Name,
	})

	// Check if this AppProject was created by an autonomous agent
	if s.isAppProjectFromAutonomousAgent(new) {
		// Revert modifications on autonomous agent appProjects
		reverted, err := s.projectManager.RevertAppProjectChanges(s.ctx, new, s.sourceCache.AppProject)
		if err != nil {
			logCtx.WithError(err).Error("failed to revert modifications done to appProject")
			return
		}
		if reverted {
			logCtx.Debugf("Modifications done to appProject are reverted")
			return
		}
	}

	if len(new.Finalizers) > 0 && len(new.Finalizers) != len(old.Finalizers) {
		var err error
		tmp, err := s.projectManager.RemoveFinalizers(s.ctx, new)
		if err != nil {
			logCtx.WithError(err).Warnf("Could not remove finalizer")
		} else {
			logCtx.Debug("Removed finalizer")
			new = tmp
		}
	}
	if s.projectManager.IsChangeIgnored(new.Name, new.ResourceVersion) {
		logCtx.WithField("resource_version", new.ResourceVersion).Debugf("Resource version has already been seen")
		return
	}

	if !s.isAppProjectFromAutonomousAgent(new) {
		s.syncAppProjectUpdatesToAgents(ctx, old, new, logCtx)
	} // For the autonomous case, on principal, there is no need to send AppProject updates to autonomous agents.

	ev := s.events.AppProjectEvent(event.SpecUpdate, new)
	s.ha.ForwardEventForReplication(event.New(ev, targets.AppProject), new.Namespace, replication.DirectionOutbound)

	// The project rules could have been updated. Reconcile repositories that reference this project.
	s.syncRepositoriesForProject(ctx, new.Name, new.Namespace, logCtx)

	if s.metrics != nil {
		s.metrics.AppProjectUpdated.Inc()
	}
}

func (s *Server) deleteAppProjectCallback(outbound *v1alpha1.AppProject) {
	logCtx := log().WithFields(logrus.Fields{
		"component":       "EventCallback",
		"queue":           outbound.Namespace,
		"event":           "appproject_delete",
		"appproject_name": outbound.Name,
	})

	// Revert user-initiated deletion on autonomous agent applications
	if s.isAppProjectFromAutonomousAgent(outbound) {
		if s.IsActive() {
			// The expected-deletion check and the recreate must be atomic with
			// respect to the queue processor marking an incoming deletion as expected,
			// otherwise a project the agent has already deleted can be recreated here.
			reverted, err := func() (bool, error) {
				key := appProjectLockKey(outbound)
				s.resourceLocks.Lock(key)
				defer s.resourceLocks.Unlock(key)
				return manager.RevertUserInitiatedDeletion(s.ctx, outbound, s.deletions, s.projectManager, logCtx)
			}()
			if err != nil {
				logCtx.WithError(err).Error("failed to revert invalid deletion of appProject")
				return
			}
			if reverted {
				logCtx.Trace("Deleted appProject is recreated")
				return
			}
			if len(outbound.Spec.SourceNamespaces) > 0 {
				agentName := outbound.Spec.SourceNamespaces[0]
				s.resources.Remove(agentName, resources.NewResourceKeyFromAppProject(outbound))
			}
		}
		logCtx.Debugf("Discarding event, because the appProject is managed by an autonomous agent")
		return
	}

	if !s.IsActive() {
		return
	}

	s.resources.Remove(outbound.Namespace, resources.NewResourceKeyFromAppProject(outbound))

	ctx, span := s.startSpan(operationdelete, "AppProject", outbound)
	defer span.End()

	agents := s.mapAppProjectToAgents(*outbound)
	for agent := range agents {
		q := s.queues.SendQ(agent)
		if q == nil {
			logCtx.Errorf("Queue pair not found for agent %s", agent)
			continue
		}

		agentAppProject := appproject.AgentSpecificAppProject(*outbound, agent, s.destinationBasedMapping, types.AgentModeManaged)
		ev := s.events.AppProjectEvent(event.Delete, &agentAppProject)
		// Inject trace context into the event for propagation to agent
		s.stampEvent(ctx, ev)
		q.Add(ev)
		logCtx.WithField("sendq_len", q.Len()+1).Tracef("Added appProject delete event to send queue")
	}

	ev := s.events.AppProjectEvent(event.Delete, outbound)
	s.ha.ForwardEventForReplication(event.New(ev, targets.AppProject), outbound.Namespace, replication.DirectionOutbound)

	// Project is deleted, remove all repositories and credentials that reference this project
	s.syncRepositoriesForProject(ctx, outbound.Name, outbound.Namespace, logCtx)

	if s.metrics != nil {
		s.metrics.AppProjectDeleted.Inc()
	}
}

// newAppSetCallback forwards ApplicationSet create events to the replication layer only.
// ApplicationSets are principal-local resources; agents don't receive them directly.
func (s *Server) newAppSetCallback(outbound *v1alpha1.ApplicationSet) {
	if !s.IsActive() {
		return
	}
	ev := s.events.ApplicationSetEvent(event.Create, outbound)
	s.ha.ForwardEventForReplication(event.New(ev, targets.ApplicationSet), "", replication.DirectionOutbound)

	if s.metrics != nil {
		s.metrics.AppSetCreated.Inc()
	}
}

func (s *Server) updateAppSetCallback(old *v1alpha1.ApplicationSet, new *v1alpha1.ApplicationSet) {
	if !s.IsActive() {
		return
	}
	ev := s.events.ApplicationSetEvent(event.SpecUpdate, new)
	s.ha.ForwardEventForReplication(event.New(ev, targets.ApplicationSet), "", replication.DirectionOutbound)

	if s.metrics != nil {
		s.metrics.AppSetUpdated.Inc()
	}
}

func (s *Server) deleteAppSetCallback(outbound *v1alpha1.ApplicationSet) {
	if !s.IsActive() {
		return
	}
	ev := s.events.ApplicationSetEvent(event.Delete, outbound)
	s.ha.ForwardEventForReplication(event.New(ev, targets.ApplicationSet), "", replication.DirectionOutbound)

	if s.metrics != nil {
		s.metrics.AppSetDeleted.Inc()
	}
}

func (s *Server) newRepositoryCallback(outbound *corev1.Secret) {
	ctx, span := s.startSpan(operationcreate, "Repository", outbound)
	defer span.End()

	logCtx := log().WithFields(logrus.Fields{
		"component": "EventCallback",
		"event":     "repository_create",
		"repo_name": outbound.Name,
	})

	logCtx.Info("New repository event")

	projectName, ok := outbound.Data["project"]
	if !ok {
		logCtx.Error("Repository secret is not project scoped")
		return
	}

	s.projectToRepos.Add(string(projectName), outbound.Name)

	project, err := s.projectManager.Get(s.ctx, string(projectName), outbound.Namespace)
	if err != nil {
		logCtx.WithError(err).Error("failed to get the project referenced by the repository secret")
		return
	}

	agents := s.mapAppProjectToAgents(*project)
	if len(agents) == 0 {
		logCtx.Tracef("No matching agents found for project %s", projectName)
		return
	}

	for agent := range agents {
		q := s.queues.SendQ(agent)
		if q == nil {
			logCtx.Errorf("Queue pair not found for agent %s", agent)
			continue
		}
		s.resources.Add(agent, resources.NewResourceKeyFromRepository(outbound))

		ev := s.events.RepositoryEvent(event.Create, outbound)
		// Inject trace context into the event for propagation to agent
		s.stampEvent(ctx, ev)
		q.Add(ev)
		s.ha.ForwardEventForReplication(event.New(ev, targets.Repository), agent, replication.DirectionOutbound)

		s.repoToAgents.Add(outbound.Name, agent)
		logCtx.Tracef("Added repository %s to send queue, total length now %d", outbound.Name, q.Len())
	}

	if s.metrics != nil {
		s.metrics.RepositoryCreated.Inc()
	}
}

func (s *Server) updateRepositoryCallback(old, new *corev1.Secret) {
	ctx, span := s.startSpan(operationupdate, "Repository", old)
	defer span.End()

	logCtx := log().WithFields(logrus.Fields{
		"component": "EventCallback",
		"event":     "repository_update",
		"repo_name": old.Name,
	})

	logCtx.Info("Update repository event")

	s.syncRepositoryUpdatesToAgents(ctx, old, new, logCtx)

	if s.metrics != nil {
		s.metrics.RepositoryUpdated.Inc()
	}
}

func (s *Server) deleteRepositoryCallback(outbound *corev1.Secret) {
	ctx, span := s.startSpan(operationdelete, "Repository", outbound)
	defer span.End()

	logCtx := log().WithFields(logrus.Fields{
		"component": "EventCallback",
		"event":     "repository_delete",
		"repo_name": outbound.Name,
	})

	logCtx.Info("Delete repository event")

	projectName, ok := outbound.Data["project"]
	if !ok {
		logCtx.Error("Repository secret is not project scoped")
		return
	}

	var agents map[string]bool

	project, err := s.projectManager.Get(s.ctx, string(projectName), outbound.Namespace)
	if err != nil {
		if !errors.IsNotFound(err) {
			logCtx.WithError(err).Error("failed to get the project referenced by the repository secret")
			return
		}

		logCtx.Tracef("Project %s is deleted. Using cached repo-agents mapping to delete repository", projectName)

		// Project is deleted. Use the cached repo-agents map to avoid orphaned repositories on the agent clusters.
		agents = s.repoToAgents.Get(outbound.Name)
	} else {
		agents = s.mapAppProjectToAgents(*project)
	}

	s.projectToRepos.Delete(string(projectName), outbound.Name)
	if len(agents) == 0 {
		logCtx.Tracef("No matching agents found for project %s", projectName)
		return
	}

	for agent := range agents {
		q := s.queues.SendQ(agent)
		if q == nil {
			logCtx.Errorf("Queue pair not found for agent %s", agent)
			continue
		}

		s.resources.Remove(agent, resources.NewResourceKeyFromRepository(outbound))

		ev := s.events.RepositoryEvent(event.Delete, outbound)
		// Inject trace context into the event for propagation to agent
		s.stampEvent(ctx, ev)
		q.Add(ev)
		s.ha.ForwardEventForReplication(event.New(ev, targets.Repository), agent, replication.DirectionOutbound)

		s.repoToAgents.Delete(outbound.Name, agent)
		logCtx.WithField("sendq_len", q.Len()+1).Tracef("Added repository delete event to send queue")
	}

	if s.metrics != nil {
		s.metrics.RepositoryDeleted.Inc()
	}
}

func (s *Server) newGPGKeyCallback(outbound *corev1.ConfigMap) {
	ctx, span := s.startSpan(operationcreate, "GPGKey", outbound)
	defer span.End()

	logCtx := log().WithFields(logrus.Fields{
		"component": "EventCallback",
		"event":     "gpgkey_create",
	})

	logCtx.Info("New GPG key ConfigMap event")

	s.syncGPGKeyToManagedAgents(ctx, outbound, event.Create, logCtx)

	if s.metrics != nil {
		s.metrics.GPGKeyCount.Set(float64(len(outbound.Data)))
	}
}

func (s *Server) updateGPGKeyCallback(old, new *corev1.ConfigMap) {
	ctx, span := s.startSpan(operationupdate, "GPGKey", old)
	defer span.End()

	logCtx := log().WithFields(logrus.Fields{
		"component": "EventCallback",
		"event":     "gpgkey_update",
	})

	logCtx.Info("Update GPG key ConfigMap event")

	s.syncGPGKeyToManagedAgents(ctx, new, event.SpecUpdate, logCtx)

	if s.metrics != nil {
		s.metrics.GPGKeyCount.Set(float64(len(new.Data)))
	}
}

func (s *Server) deleteGPGKeyCallback(outbound *corev1.ConfigMap) {
	ctx, span := s.startSpan(operationdelete, "GPGKey", outbound)
	defer span.End()

	logCtx := log().WithFields(logrus.Fields{
		"component": "EventCallback",
		"event":     "gpgkey_delete",
	})

	logCtx.Info("Delete GPG key ConfigMap event")

	s.syncGPGKeyToManagedAgents(ctx, outbound, event.Delete, logCtx)

	if s.metrics != nil {
		s.metrics.GPGKeyCount.Set(0)
	}
}

func (s *Server) syncGPGKeyToManagedAgents(ctx context.Context, cm *corev1.ConfigMap, evType event.EventType, logCtx *logrus.Entry) {
	s.clientLock.RLock()
	defer s.clientLock.RUnlock()

	for agentName, mode := range s.namespaceMap {
		if mode != types.AgentModeManaged {
			continue
		}

		q := s.queues.SendQ(agentName)
		if q == nil {
			logCtx.Errorf("Queue pair not found for agent %s", agentName)
			continue
		}

		ev := s.events.GPGKeyEvent(evType, cm)
		tracing.InjectTraceContext(ctx, ev)
		q.Add(ev)

		if evType == event.Delete {
			s.resources.Remove(agentName, resources.NewResourceKeyFromGPGKey(cm))
		} else {
			s.resources.Add(agentName, resources.NewResourceKeyFromGPGKey(cm))
		}
		logCtx.WithField("agent", agentName).Tracef("Added GPG key event to send queue")
	}
}

// deleteNamespaceCallback is called when the user deletes the agent namespace.
// Since there is no namespace we can remove the queue associated with this agent.
func (s *Server) deleteNamespaceCallback(outbound *corev1.Namespace) {
	logCtx := log().WithFields(logrus.Fields{
		"component":      "EventCallback",
		"queue":          outbound.Name,
		"event":          "namespace_delete",
		"namespace_name": outbound.Name,
	})

	if !s.queues.HasQueuePair(outbound.Name) {
		return
	}

	s.cleanupAgentState(outbound.Name)

	logCtx.Tracef("Deleted the queue pair since the agent namespace is deleted")
}

// mapAppProjectToAgents returns the set of managed agents that should receive this AppProject.
func (s *Server) mapAppProjectToAgents(appProject v1alpha1.AppProject) map[string]bool {
	agents := map[string]bool{}
	s.clientLock.RLock()
	defer s.clientLock.RUnlock()
	for agentName, mode := range s.namespaceMap {
		if mode != types.AgentModeManaged {
			continue
		}

		// Skip agents that don't have a valid agent cluster secret
		if s.clusterMgr != nil && !s.clusterMgr.HasMapping(agentName) {
			continue
		}

		if appproject.DoesAgentMatchWithProject(agentName, appProject, s.destinationBasedMapping) {
			agents[agentName] = true
		}
	}

	return agents
}

// syncAppProjectUpdatesToAgents sends the AppProject update events to the relevant clusters.
// It sends delete events to the clusters that no longer match the given AppProject.
func (s *Server) syncAppProjectUpdatesToAgents(ctx context.Context, old, new *v1alpha1.AppProject, logCtx *logrus.Entry) {

	if s.isAppProjectFromAutonomousAgent(new) || s.isAppProjectFromAutonomousAgent(old) {
		return
	}

	oldAgents := s.mapAppProjectToAgents(*old)
	newAgents := s.mapAppProjectToAgents(*new)

	deletedAgents := map[string]bool{}

	// Delete the appProject from clusters that no longer match the new appProject
	for agent := range oldAgents {
		if _, ok := newAgents[agent]; ok {
			continue
		}

		q := s.queues.SendQ(agent)
		if q == nil {
			logCtx.Errorf("Queue pair not found for agent %s", agent)
			continue
		}

		agentAppProject := appproject.AgentSpecificAppProject(*new, agent, s.destinationBasedMapping, types.AgentModeManaged)
		ev := s.events.AppProjectEvent(event.Delete, &agentAppProject)
		// Inject trace context into the event for propagation to agent
		s.stampEvent(ctx, ev)
		q.Add(ev)
		logCtx.Tracef("Sent a delete event for an AppProject for a removed cluster")
		deletedAgents[agent] = true
	}

	// Update the appProjects in the existing clusters
	for agent := range newAgents {
		if _, ok := deletedAgents[agent]; ok {
			continue
		}

		q := s.queues.SendQ(agent)
		if q == nil {
			logCtx.Errorf("Queue pair not found for agent %s", agent)
			continue
		}

		agentAppProject := appproject.AgentSpecificAppProject(*new, agent, s.destinationBasedMapping, types.AgentModeManaged)
		ev := s.events.AppProjectEvent(event.SpecUpdate, &agentAppProject)
		// Inject trace context into the event for propagation to agent
		s.stampEvent(ctx, ev)
		q.Add(ev)
		logCtx.Tracef("Added appProject %s update event to send queue", new.Name)
	}
}

// syncRepositoryUpdatesToAgents sends the repository update events to the relevant agents.
// It sends delete events to the agents that no longer match the given project.
func (s *Server) syncRepositoryUpdatesToAgents(ctx context.Context, old, new *corev1.Secret, logCtx *logrus.Entry) {
	oldAgents := map[string]bool{}
	newAgents := map[string]bool{}

	oldProjectName, ok := old.Data["project"]
	if !ok {
		logCtx.Error("Repository secret is not project scoped")
		return
	}

	oldproject, err := s.projectManager.Get(s.ctx, string(oldProjectName), old.Namespace)
	if err != nil {
		if !errors.IsNotFound(err) {
			logCtx.WithError(err).Error("failed to get the project that was previously referenced by the repository secret")
			return
		}
	} else {
		oldAgents = s.mapAppProjectToAgents(*oldproject)
	}

	// Add the agents that were previously synced for this repository
	for agent := range s.repoToAgents.Get(old.Name) {
		oldAgents[agent] = true
	}

	newProjectName, ok := new.Data["project"]
	if !ok {
		logCtx.Error("Repository secret is not project scoped")
		return
	}

	newProject, err := s.projectManager.Get(s.ctx, string(newProjectName), new.Namespace)
	if err != nil {
		if !errors.IsNotFound(err) {
			logCtx.WithError(err).Error("failed to get the project that is currently referenced by the repository secret")
		}
	} else {
		newAgents = s.mapAppProjectToAgents(*newProject)
	}

	if oldproject != nil && newProject != nil && oldproject.Name != newProject.Name {
		// The project name has changed. Delete the repository from the old project.
		s.projectToRepos.Delete(oldproject.Name, new.Name)
		s.projectToRepos.Add(newProject.Name, new.Name)
	}

	// Delete the repository from agents that no longer match the new project
	for agent := range oldAgents {
		// If the agent is still in the newAgents map, it means the repository is still valid for the agent
		if _, ok := newAgents[agent]; ok {
			continue
		}

		q := s.queues.SendQ(agent)
		if q == nil {
			logCtx.Errorf("Queue pair not found for agent %s", agent)
			continue
		}

		ev := s.events.RepositoryEvent(event.Delete, new)
		// Inject trace context into the event for propagation to agent
		s.stampEvent(ctx, ev)
		q.Add(ev)
		s.ha.ForwardEventForReplication(event.New(ev, targets.Repository), agent, replication.DirectionOutbound)

		s.repoToAgents.Delete(new.Name, agent)

		logCtx.Tracef("Sent a repository delete event for an agent that no longer matches the project")
	}

	// Update the repositories in the existing agents
	for agent := range newAgents {

		q := s.queues.SendQ(agent)
		if q == nil {
			logCtx.Errorf("Queue pair not found for agent %s", agent)
			continue
		}

		ev := s.events.RepositoryEvent(event.SpecUpdate, new)
		// Inject trace context into the event for propagation to agent
		s.stampEvent(ctx, ev)
		q.Add(ev)
		s.ha.ForwardEventForReplication(event.New(ev, targets.Repository), agent, replication.DirectionOutbound)

		s.repoToAgents.Add(new.Name, agent)

		logCtx.Tracef("Added repository %s update event to send queue", new.Name)
	}
}

func (s *Server) syncRepositoriesForProject(ctx context.Context, projectName, ns string, logCtx *logrus.Entry) {
	repositories := s.projectToRepos.Get(projectName)
	for repoName := range repositories {
		logCtx.Tracef("Syncing repository %s for project %s", repoName, projectName)

		repo, err := s.kubeClient.Clientset.CoreV1().Secrets(ns).Get(s.ctx, repoName, metav1.GetOptions{})
		if err != nil {
			logCtx.WithError(err).Error("failed to get the repository secret")
			continue
		}

		s.syncRepositoryUpdatesToAgents(ctx, repo, repo, logCtx)
	}
}

// isResourceFromAutonomousAgent checks if a Kubernetes resource was created by an autonomous agent.
// It requires both the source-uid annotation AND that the namespace maps to an autonomous agent mode,
// because replicated resources also carry the source-uid annotation.
func (s *Server) isResourceFromAutonomousAgent(resource metav1.Object) bool {
	annotations := resource.GetAnnotations()
	if annotations == nil {
		return false
	}
	if _, ok := annotations[manager.SourceUIDAnnotation]; !ok {
		return false
	}
	return s.agentMode(resource.GetNamespace()) == types.AgentModeAutonomous
}

// isAppProjectFromAutonomousAgent detects autonomous AppProjects.
// Mirrored autonomous AppProjects live in the
// principal namespace, so we also check Spec.SourceNamespaces[0] (agent name).
func (s *Server) isAppProjectFromAutonomousAgent(project *v1alpha1.AppProject) bool {
	if project == nil {
		return false
	}
	if s.isResourceFromAutonomousAgent(project) {
		return true
	}
	annotations := project.GetAnnotations()
	if annotations == nil {
		return false
	}
	if _, ok := annotations[manager.SourceUIDAnnotation]; !ok {
		return false
	}
	if len(project.Spec.SourceNamespaces) == 0 {
		return false
	}
	return s.agentMode(project.Spec.SourceNamespaces[0]) == types.AgentModeAutonomous
}

// triggerRequested reports whether this update newly asks the peer to act on
// a trigger annotation, i.e. whether it requests a refresh. A trigger that is
// unchanged between old and new has already been forwarded, and one that was
// removed is a consumption rather than a request.
func triggerRequested(old, new *v1alpha1.Application) bool {
	for _, key := range manager.TriggerAnnotations {
		value, ok := new.Annotations[key]
		if !ok {
			continue
		}
		if previous, had := old.Annotations[key]; !had || previous != value {
			return true
		}
	}
	return false
}

func isTerminateOperation(old, new *v1alpha1.Application) bool {
	return old.Status.OperationState != nil &&
		old.Status.OperationState.Phase != synccommon.OperationTerminating &&
		new.Status.OperationState != nil &&
		new.Status.OperationState.Phase == synccommon.OperationTerminating
}

// getAgentNameForApp returns the agent name that should handle the given application.
// If destination-based mapping is enabled, the agent name is determined from
// spec.destination.name. Otherwise, the agent name is the application's namespace.
func (s *Server) getAgentNameForApp(app *v1alpha1.Application) string {
	if s.isResourceFromAutonomousAgent(app) {
		return app.Namespace
	}

	if s.destinationBasedMapping {
		// Use destination.name as the agent identifier
		return app.Spec.Destination.Name
	}
	return app.Namespace
}

// trackAppToAgent stores the mapping from application qualified name to agent name.
// This is used by the redis proxy to route requests to the correct agent when
// destination-based mapping is enabled.
func (s *Server) trackAppToAgent(app *v1alpha1.Application, agentName string) {
	if s.destinationBasedMapping && s.appToAgent != nil {
		s.appToAgent.Set(app.QualifiedName(), agentName)
	}
}

// untrackAppToAgent removes the mapping from application qualified name to agent name.
func (s *Server) untrackAppToAgent(app *v1alpha1.Application) {
	if s.destinationBasedMapping && s.appToAgent != nil {
		s.appToAgent.Delete(app.QualifiedName())
	}
}

// GetAgentForApp returns the agent name for the given application based on
// the app's namespace and name. This is used by the redis proxy to route
// requests to the correct agent when destination-based mapping is enabled.
// Returns empty string if the app is not tracked or destination-based mapping is disabled.
func (s *Server) GetAgentForApp(namespace, name string) string {
	if !s.destinationBasedMapping {
		// In namespace-based mapping, the namespace is the agent name
		return namespace
	}
	if s.appToAgent == nil {
		return ""
	}
	qualifiedName := fmt.Sprintf("%s/%s", namespace, name)
	return s.appToAgent.Get(qualifiedName)
}

// handleAppAgentChange handles the case when an application's destination.name changes,
// meaning it needs to be moved from one agent to another.
func (s *Server) handleAppAgentChange(ctx context.Context, old, new *v1alpha1.Application, logCtx *logrus.Entry) {
	if s.isResourceFromAutonomousAgent(old) || s.isResourceFromAutonomousAgent(new) {
		return
	}

	oldAgentName := old.Spec.Destination.Name
	newAgentName := new.Spec.Destination.Name

	if !s.destinationBasedMapping || (oldAgentName == newAgentName) {
		return
	}

	logCtx.Info("Application destination changed, moving app from old agent to new agent")

	if oldAgentName != "" {
		// Remove mapping and delete the app from the old agent
		s.untrackAppToAgent(old)
		s.resources.Remove(oldAgentName, resources.NewResourceKeyFromApp(old))

		if !s.queues.HasQueuePair(oldAgentName) {
			if s.clusterMgr == nil || s.clusterMgr.HasMapping(oldAgentName) {
				if err := s.queues.Create(oldAgentName); err != nil {
					logCtx.WithError(err).Error("failed to create queue pair for old agent")
				}
			}
		}
		if oldQ := s.queues.SendQ(oldAgentName); oldQ != nil {
			deleteEv := s.events.ApplicationEvent(event.Delete, old)
			s.stampEvent(ctx, deleteEv)
			oldQ.Add(deleteEv)
			logCtx.Debug("Sent delete event to old agent")
		}

	}

	if newAgentName != "" {
		// Only map to the new agent if it's actually a connected agent, otherwise we'd
		// poison the Redis proxy routing for an app that isn't agent-managed.
		if s.clusterMgr == nil || s.clusterMgr.HasMapping(newAgentName) {
			s.trackAppToAgent(new, newAgentName)
			s.resources.Add(newAgentName, resources.NewResourceKeyFromApp(new))
		}
	}
}

// startSpan creates a trace span for a principal callback with common attributes.
// Returns the context with the span and the span itself for defer cleanup.
func (s *Server) startSpan(operation, resourceKind string, obj metav1.Object) (context.Context, trace.Span) {
	if !tracing.IsEnabled() {
		return s.ctx, trace.SpanFromContext(s.ctx)
	}

	agentMode := types.AgentModeManaged
	if s.isResourceFromAutonomousAgent(obj) {
		agentMode = types.AgentModeAutonomous
	}

	spanName := fmt.Sprintf("%s.%s", resourceKind, operation)
	return tracing.Tracer().Start(s.ctx, spanName,
		trace.WithAttributes(
			tracing.AttrComponentType.String("principal"),
			tracing.AttrOperationType.String(operation),
			tracing.AttrAgentName.String(obj.GetNamespace()),
			tracing.AttrResourceName.String(obj.GetName()),
			tracing.AttrResourceKind.String(resourceKind),
			tracing.AttrAgentMode.String(agentMode.String()),
			tracing.AttrResourceUID.String(string(obj.GetUID())),
		),
	)
}

// concurrentMap should not be accessed via `m` field. To consume this map, use the `Get`, `Set`, and `Delete` methods.
// Likewise, especially do not range over `m` field, as this is an unsynchronized operation.
type concurrentMap[K comparable, V any] struct {
	mu sync.RWMutex
	m  map[K]V
}

func newConcurrentStringMap() *concurrentMap[string, string] {
	return &concurrentMap[string, string]{m: make(map[string]string)}
}

func (c *concurrentMap[K, V]) Get(key K) V {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.m[key]
}

func (c *concurrentMap[K, V]) Set(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[key] = value
}

func (c *concurrentMap[K, V]) Delete(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, key)
}

// DeleteByValue removes all entries whose value equals the given value.
func (c *concurrentMap[K, V]) DeleteByValue(value V, eq func(a, b V) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.m {
		if eq(v, value) {
			delete(c.m, k)
		}
	}
}

// trackAgentFingerprint records the mapping from a certificate fingerprint to
// the connected agent name. This is used by the blocklist informer callback
// to disconnect an agent by fingerprint without requiring an agent name in the
// blocklist entry.
func (s *Server) trackAgentFingerprint(agentName, fingerprint string) {
	s.blocklist.TrackAgent(fingerprint, agentName)
}

// addBlocklistCallback is called by the informer when the blocklist ConfigMap
// is first added.
func (s *Server) addBlocklistCallback(cm *corev1.ConfigMap) {
	s.updateBlocklistCallback(nil, cm)
}

// updateBlocklistCallback is called by the informer when the blocklist
// ConfigMap is updated. It replaces the in-memory blocklist with
// the entries from the ConfigMap and disconnects all blocklisted agents.
func (s *Server) updateBlocklistCallback(_, newCM *corev1.ConfigMap) {
	if s.blocklist == nil {
		return
	}
	fingerprints := blocklist.FingerprintsFromConfigMapData(newCM.Data)
	s.blocklist.Replace(fingerprints)
	log().Infof("Reloaded TLS blocklist: %d entries", s.blocklist.Len())
	s.disconnectBlocklisted(fingerprints)
}

// deleteBlocklistCallback is called by the informer when the blocklist
// ConfigMap is deleted. It clears the in-memory blocklist so that previously
// blocked agents can reconnect.
func (s *Server) deleteBlocklistCallback(cm *corev1.ConfigMap) {
	if s.blocklist == nil {
		return
	}
	s.blocklist.Replace([]string{})
	log().Info("Blocklist ConfigMap deleted, cleared in-memory blocklist")
}

// disconnectBlocklisted terminates active connections for all blocklisted
// fingerprints. It resolves the agent name from the in-memory
// fingerprint-to-agent mapping.
func (s *Server) disconnectBlocklisted(fingerprints []string) {
	if s.eventStreamSrv == nil {
		return
	}
	for _, fp := range fingerprints {
		agentName := s.blocklist.AgentForFingerprint(fp)
		if agentName == "" {
			continue
		}
		if s.eventStreamSrv.DisconnectAgent(agentName) {
			log().Infof("Disconnected blocklisted agent %s (fingerprint: %s)", agentName, fp)
		}
	}
}
