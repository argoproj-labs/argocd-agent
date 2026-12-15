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

package principal

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/argocd/cluster"
	"github.com/argoproj-labs/argocd-agent/internal/backend/mocks"
	"github.com/argoproj-labs/argocd-agent/internal/cache"
	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/kube"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/manager/application"
	"github.com/argoproj-labs/argocd-agent/internal/manager/appproject"
	"github.com/argoproj-labs/argocd-agent/internal/manager/repository"
	"github.com/argoproj-labs/argocd-agent/internal/queue"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/pkg/replication"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	fakekube "github.com/argoproj-labs/argocd-agent/test/fake/kube"
	synccommon "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	cacheutil "github.com/argoproj/argo-cd/v3/util/cache"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/util/workqueue"
)

func TestMapAppProjectToAgents(t *testing.T) {
	tests := []struct {
		name       string
		appProject v1alpha1.AppProject
		agents     map[string]types.AgentMode
		want       map[string]bool
		dstMapping bool
	}{
		{
			name: "matches single agent",
			appProject: v1alpha1.AppProject{
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-*"},
					},
					SourceNamespaces: []string{"cluster-1"},
				},
			},
			agents: map[string]types.AgentMode{
				"cluster-1": types.AgentModeManaged,
				"cluster-2": types.AgentModeAutonomous,
			},
			want: map[string]bool{
				"cluster-1": true,
			},
		},
		{
			name: "matches multiple agents",
			appProject: v1alpha1.AppProject{
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-*"},
					},
					SourceNamespaces: []string{"*"},
				},
			},
			agents: map[string]types.AgentMode{
				"cluster-1": types.AgentModeManaged,
				"cluster-2": types.AgentModeManaged,
			},
			want: map[string]bool{
				"cluster-1": true,
				"cluster-2": true,
			},
		},
		{
			name: "doesn't match the destination",
			appProject: v1alpha1.AppProject{
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "test-*"},
					},
					SourceNamespaces: []string{"cluster-1"},
				},
			},
			agents: map[string]types.AgentMode{
				"cluster-1": types.AgentModeManaged,
				"cluster-2": types.AgentModeAutonomous,
			},
			want: map[string]bool{},
		},
		{
			name: "doesn't match the sourceNamespace",
			appProject: v1alpha1.AppProject{
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-*"},
					},
					SourceNamespaces: []string{"random"},
				},
			},
			agents: map[string]types.AgentMode{
				"cluster-1": types.AgentModeManaged,
				"cluster-2": types.AgentModeManaged,
			},
			want: map[string]bool{},
		},
		{
			name: "destination-based mapping - agent only matches destination name",
			appProject: v1alpha1.AppProject{
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-1"},
					},
				},
			},
			agents: map[string]types.AgentMode{
				"cluster-1": types.AgentModeManaged,
				"cluster-2": types.AgentModeManaged,
			},
			want: map[string]bool{
				"cluster-1": true,
			},
			dstMapping: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{
				namespaceMap:            tt.agents,
				destinationBasedMapping: tt.dstMapping,
			}
			got := s.mapAppProjectToAgents(tt.appProject)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSyncAppProjectUpdatesToAgents(t *testing.T) {
	tests := []struct {
		name                 string
		oldAppProject        v1alpha1.AppProject
		newAppProject        v1alpha1.AppProject
		agents               map[string]types.AgentMode
		expectedAgentsDelete []string
		expectedAgentsUpdate []string
	}{
		{
			name: "agent added - sends create event",
			oldAppProject: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-project",
				},
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-1"},
					},
					SourceNamespaces: []string{"cluster-1"},
				},
			},
			newAppProject: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-project",
				},
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-1"},
						{Name: "cluster-2"},
					},
					SourceNamespaces: []string{"*"},
				},
			},
			agents: map[string]types.AgentMode{
				"cluster-1": types.AgentModeManaged,
				"cluster-2": types.AgentModeManaged,
			},
			expectedAgentsDelete: []string{},
			expectedAgentsUpdate: []string{"cluster-1", "cluster-2"},
		},
		{
			name: "agent removed - sends delete event",
			oldAppProject: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-project",
				},
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-*"},
					},
					SourceNamespaces: []string{"*"},
				},
			},
			newAppProject: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-project",
				},
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-1"},
					},
					SourceNamespaces: []string{"cluster-1"},
				},
			},
			agents: map[string]types.AgentMode{
				"cluster-1": types.AgentModeManaged,
				"cluster-2": types.AgentModeManaged,
			},
			expectedAgentsDelete: []string{"cluster-2"},
			expectedAgentsUpdate: []string{"cluster-1"},
		},
		{
			name: "mixed changes - delete from one, update another, add new",
			oldAppProject: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-project",
				},
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-1"},
						{Name: "cluster-2"},
					},
					SourceNamespaces: []string{"*"},
				},
			},
			newAppProject: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-project",
				},
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-2"},
						{Name: "cluster-3"},
					},
					SourceNamespaces: []string{"*"},
				},
			},
			agents: map[string]types.AgentMode{
				"cluster-1": types.AgentModeManaged,
				"cluster-2": types.AgentModeManaged,
				"cluster-3": types.AgentModeManaged,
			},
			expectedAgentsDelete: []string{"cluster-1"},
			expectedAgentsUpdate: []string{"cluster-2", "cluster-3"},
		},
		{
			name: "no changes - only updates existing agents",
			oldAppProject: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-project",
				},
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-*"},
					},
					SourceNamespaces: []string{"*"},
				},
			},
			newAppProject: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-project",
				},
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-*"},
					},
					SourceNamespaces: []string{"*"},
				},
			},
			agents: map[string]types.AgentMode{
				"cluster-1": types.AgentModeManaged,
				"cluster-2": types.AgentModeManaged,
			},
			expectedAgentsDelete: []string{},
			expectedAgentsUpdate: []string{"cluster-1", "cluster-2"},
		},
		{
			name: "autonomous agents ignored",
			oldAppProject: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-project",
				},
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-*"},
					},
					SourceNamespaces: []string{"*"},
				},
			},
			newAppProject: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-project",
				},
				Spec: v1alpha1.AppProjectSpec{
					Destinations: []v1alpha1.ApplicationDestination{
						{Name: "cluster-*"},
					},
					SourceNamespaces: []string{"*"},
				},
			},
			agents: map[string]types.AgentMode{
				"cluster-1": types.AgentModeAutonomous,
				"cluster-2": types.AgentModeManaged,
			},
			expectedAgentsDelete: []string{},
			expectedAgentsUpdate: []string{"cluster-2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup mocks
			sentEvents := make(map[string][]*cloudevents.Event)

			// Create server with mock dependencies
			s := &Server{
				queues:       queue.NewSendRecvQueues(),
				events:       event.NewEventSource("test"),
				namespaceMap: tt.agents,
			}

			// Create mock queues for each agent
			for agentName := range tt.agents {
				err := s.queues.Create(agentName)
				require.NoError(t, err)
			}

			// Create a logger for testing
			logCtx := logrus.WithField("test", "syncAppProjectUpdatesToAgents")

			// Execute the function under test
			s.syncAppProjectUpdatesToAgents(context.Background(), &tt.oldAppProject, &tt.newAppProject, logCtx)

			// Collect events from all queues
			var deleteEventCount, updateEventCount int
			var agentsWithDeletes, agentsWithUpdates []string

			for agentName := range tt.agents {
				q := s.queues.SendQ(agentName)
				require.NotNil(t, q)

				for q.Len() > 0 {
					ev, shutdown := q.Get()
					require.False(t, shutdown)
					require.NotNil(t, ev)

					if sentEvents[agentName] == nil {
						sentEvents[agentName] = []*cloudevents.Event{}
					}
					sentEvents[agentName] = append(sentEvents[agentName], ev)

					// Count event types
					switch ev.Type() {
					case event.Delete.String():
						deleteEventCount++
						agentsWithDeletes = append(agentsWithDeletes, agentName)
					case event.SpecUpdate.String():
						updateEventCount++
						agentsWithUpdates = append(agentsWithUpdates, agentName)
					}

					q.Done(ev)
				}
			}

			// Verify event counts
			assert.Equal(t, len(tt.expectedAgentsDelete), deleteEventCount, "Delete event count mismatch")
			assert.Equal(t, len(tt.expectedAgentsUpdate), updateEventCount, "Update event count mismatch")

			// Verify which agents received delete events
			assert.ElementsMatch(t, tt.expectedAgentsDelete, agentsWithDeletes, "Agents with delete events mismatch")

			// Verify which agents received update events
			assert.ElementsMatch(t, tt.expectedAgentsUpdate, agentsWithUpdates, "Agents with update events mismatch")
		})
	}
}

func TestIsResourceFromAutonomousAgent(t *testing.T) {
	tests := []struct {
		name         string
		project      v1alpha1.AppProject
		namespaceMap map[string]types.AgentMode
		want         bool
	}{
		{
			name: "source-uid with autonomous mode",
			project: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-project",
					Namespace: "agent1",
					Annotations: map[string]string{
						manager.SourceUIDAnnotation: "some-uid",
					},
				},
			},
			namespaceMap: map[string]types.AgentMode{"agent1": types.AgentModeAutonomous},
			want:         true,
		},
		{
			name: "source-uid with managed mode is not autonomous",
			project: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-project",
					Namespace: "agent1",
					Annotations: map[string]string{
						manager.SourceUIDAnnotation: "some-uid",
					},
				},
			},
			namespaceMap: map[string]types.AgentMode{"agent1": types.AgentModeManaged},
			want:         false,
		},
		{
			name: "source-uid with unknown mode is not autonomous",
			project: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-project",
					Namespace: "agent1",
					Annotations: map[string]string{
						manager.SourceUIDAnnotation: "some-uid",
					},
				},
			},
			namespaceMap: map[string]types.AgentMode{},
			want:         false,
		},
		{
			name: "project without annotations is not autonomous",
			project: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-project",
					Namespace: "agent1",
				},
			},
			namespaceMap: map[string]types.AgentMode{"agent1": types.AgentModeAutonomous},
			want:         false,
		},
		{
			name: "project with empty annotations is not autonomous",
			project: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-project",
					Namespace:   "agent1",
					Annotations: map[string]string{},
				},
			},
			namespaceMap: map[string]types.AgentMode{"agent1": types.AgentModeAutonomous},
			want:         false,
		},
		{
			name: "project with other annotations but no SourceUID is not autonomous",
			project: v1alpha1.AppProject{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-project",
					Namespace: "agent1",
					Annotations: map[string]string{
						"other-annotation": "value",
					},
				},
			},
			namespaceMap: map[string]types.AgentMode{"agent1": types.AgentModeAutonomous},
			want:         false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{namespaceMap: tt.namespaceMap}
			got := s.isResourceFromAutonomousAgent(&tt.project)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestServer_newRepositoryCallback(t *testing.T) {
	tests := []struct {
		name             string
		repositorySecret *corev1.Secret
		namespaceMap     map[string]types.AgentMode
		projectSetup     func(*mocks.AppProject)
		expectEvents     bool
		expectedAgents   []string
		shouldError      bool
	}{
		{
			name: "successful repository creation with single agent",
			repositorySecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-repo",
					Namespace: "argocd",
					UID:       "repo-uid-123",
				},
				Data: map[string][]byte{
					"project": []byte("default"),
					"url":     []byte("https://github.com/example/repo.git"),
				},
			},
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeManaged,
				"agent2": types.AgentModeAutonomous,
			},
			projectSetup: func(mockProjectBackend *mocks.AppProject) {
				project := &v1alpha1.AppProject{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "default",
						Namespace: "argocd",
					},
					Spec: v1alpha1.AppProjectSpec{
						Destinations: []v1alpha1.ApplicationDestination{
							{Name: "agent1"},
						},
						SourceNamespaces: []string{"agent1"},
					},
				}
				mockProjectBackend.On("Get", mock.Anything, "default", "argocd").Return(project, nil)
			},
			expectEvents:   true,
			expectedAgents: []string{"agent1"},
			shouldError:    false,
		},
		{
			name: "repository without project data should skip",
			repositorySecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-repo",
					Namespace: "argocd",
					UID:       "repo-uid-123",
				},
				Data: map[string][]byte{
					"url": []byte("https://github.com/example/repo.git"),
					// no "project" key
				},
			},
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeManaged,
			},
			projectSetup:   func(mockProjectBackend *mocks.AppProject) {},
			expectEvents:   false,
			expectedAgents: []string{},
			shouldError:    false,
		},
		{
			name: "repository with multiple matching agents",
			repositorySecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multi-agent-repo",
					Namespace: "argocd",
					UID:       "repo-uid-456",
				},
				Data: map[string][]byte{
					"project": []byte("multi-agent-project"),
					"url":     []byte("https://github.com/example/multi-repo.git"),
				},
			},
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeManaged,
				"agent2": types.AgentModeManaged,
				"agent3": types.AgentModeAutonomous, // should be ignored
			},
			projectSetup: func(mockProjectBackend *mocks.AppProject) {
				project := &v1alpha1.AppProject{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "multi-agent-project",
						Namespace: "argocd",
					},
					Spec: v1alpha1.AppProjectSpec{
						Destinations: []v1alpha1.ApplicationDestination{
							{Name: "agent*"},
						},
						SourceNamespaces: []string{"agent1", "agent2"},
					},
				}
				mockProjectBackend.On("Get", mock.Anything, "multi-agent-project", "argocd").Return(project, nil)
			},
			expectEvents:   true,
			expectedAgents: []string{"agent1", "agent2"},
			shouldError:    false,
		},
		{
			name: "project not found should return early",
			repositorySecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "orphaned-repo",
					Namespace: "argocd",
					UID:       "repo-uid-789",
				},
				Data: map[string][]byte{
					"project": []byte("nonexistent-project"),
					"url":     []byte("https://github.com/example/orphaned.git"),
				},
			},
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeManaged,
			},
			projectSetup: func(mockProjectBackend *mocks.AppProject) {
				mockProjectBackend.On("Get", mock.Anything, "nonexistent-project", "argocd").Return(nil, assert.AnError)
			},
			expectEvents:   false,
			expectedAgents: []string{},
			shouldError:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup mock project backend
			mockProjectBackend := &mocks.AppProject{}
			tt.projectSetup(mockProjectBackend)

			// Create project manager with mock backend
			projectManager, err := appproject.NewAppProjectManager(mockProjectBackend, "argocd")
			require.NoError(t, err)

			// Create server with dependencies
			s := &Server{
				ctx:            context.Background(),
				queues:         queue.NewSendRecvQueues(),
				events:         event.NewEventSource("test"),
				namespaceMap:   tt.namespaceMap,
				projectManager: projectManager,
				resources:      resources.NewAgentResources(),
				repoToAgents:   NewMapToSet(),
				projectToRepos: NewMapToSet(),
			}

			// Create queues for agents
			for agentName := range tt.namespaceMap {
				err := s.queues.Create(agentName)
				require.NoError(t, err)
			}

			// Execute the function under test
			s.newRepositoryCallback(tt.repositorySecret)

			if tt.expectEvents {
				// Verify events were sent to expected agents
				var eventsReceived []string
				for _, agentName := range tt.expectedAgents {
					q := s.queues.SendQ(agentName)
					require.NotNil(t, q)

					if q.Len() > 0 {
						ev, shutdown := q.Get()
						require.False(t, shutdown)
						require.NotNil(t, ev)

						// Verify event type is repository create
						assert.Equal(t, event.Create.String(), ev.Type())

						eventsReceived = append(eventsReceived, agentName)
						q.Done(ev)
					}
				}

				assert.ElementsMatch(t, tt.expectedAgents, eventsReceived, "Events should be sent to expected agents")

				// Verify projectToRepos mapping was updated
				repoSet := s.projectToRepos.Get(string(tt.repositorySecret.Data["project"]))
				assert.True(t, repoSet[tt.repositorySecret.Name], "Repository should be added to project mapping")

				// Verify repoToAgents mapping was updated for each agent
				for _, agentName := range tt.expectedAgents {
					agentSet := s.repoToAgents.Get(tt.repositorySecret.Name)
					assert.True(t, agentSet[agentName], "Agent should be added to repository mapping")
				}
			} else {
				// Verify no events were sent
				for agentName := range tt.namespaceMap {
					q := s.queues.SendQ(agentName)
					require.NotNil(t, q)
					assert.Equal(t, 0, q.Len(), "No events should be sent when not expected")
				}
			}

			// Verify mock expectations
			mockProjectBackend.AssertExpectations(t)
		})
	}
}

func TestServer_syncRepositoryUpdatesToAgents(t *testing.T) {
	// Helper to create a secret with project
	createSecret := func(project string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "test-repo", Namespace: "argocd"},
			Data:       map[string][]byte{"project": []byte(project), "url": []byte("https://example.com/repo.git")},
		}
	}

	// Helper to create a project with agent destinations
	createProject := func(name string, agents ...string) *v1alpha1.AppProject {
		var destinations []v1alpha1.ApplicationDestination
		for _, agent := range agents {
			destinations = append(destinations, v1alpha1.ApplicationDestination{Name: agent})
		}
		return &v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "argocd"},
			Spec:       v1alpha1.AppProjectSpec{Destinations: destinations, SourceNamespaces: agents},
		}
	}

	// Helper to setup server and execute function
	executeTest := func(t *testing.T, mockBackend *mocks.AppProject, oldSecret, newSecret *corev1.Secret, existingMapping map[string]bool) (deleteEvents, updateEvents []string, finalMapping map[string]bool) {
		projectManager, _ := appproject.NewAppProjectManager(mockBackend, "argocd")
		s := &Server{
			ctx:            context.Background(),
			queues:         queue.NewSendRecvQueues(),
			events:         event.NewEventSource("test"),
			projectManager: projectManager,
			repoToAgents:   NewMapToSet(),
			projectToRepos: NewMapToSet(),
			namespaceMap:   map[string]types.AgentMode{"agent1": types.AgentModeManaged, "agent2": types.AgentModeManaged},
		}

		// Setup existing mapping and queues
		for agent := range existingMapping {
			s.repoToAgents.Add("test-repo", agent)
		}
		s.queues.Create("agent1")
		s.queues.Create("agent2")

		// Execute function
		logCtx := logrus.WithField("test", "syncRepositoryUpdatesToAgents")
		s.syncRepositoryUpdatesToAgents(context.Background(), oldSecret, newSecret, logCtx)

		// Collect events
		for _, agent := range []string{"agent1", "agent2"} {
			if q := s.queues.SendQ(agent); q != nil {
				for q.Len() > 0 {
					ev, _ := q.Get()
					switch ev.Type() {
					case event.Delete.String():
						deleteEvents = append(deleteEvents, agent)
					case event.SpecUpdate.String():
						updateEvents = append(updateEvents, agent)
					}
					q.Done(ev)
				}
			}
		}

		return deleteEvents, updateEvents, s.repoToAgents.Get("test-repo")
	}

	t.Run("repository changes project - agents migrate", func(t *testing.T) {
		// Repository moves from "old-project" (agent1) to "new-project" (agent2)
		mockBackend := &mocks.AppProject{}
		mockBackend.On("Get", mock.Anything, "old-project", "argocd").Return(createProject("old-project", "agent1"), nil)
		mockBackend.On("Get", mock.Anything, "new-project", "argocd").Return(createProject("new-project", "agent2"), nil)

		oldSecret := createSecret("old-project")
		newSecret := createSecret("new-project")
		existingMapping := map[string]bool{"agent1": true}

		deleteEvents, updateEvents, finalMapping := executeTest(t, mockBackend, oldSecret, newSecret, existingMapping)

		// agent1 should get delete event, agent2 should get update event
		assert.ElementsMatch(t, []string{"agent1"}, deleteEvents)
		assert.ElementsMatch(t, []string{"agent2"}, updateEvents)
		assert.Equal(t, map[string]bool{"agent2": true}, finalMapping)
		mockBackend.AssertExpectations(t)
	})

	t.Run("repository updated within same project", func(t *testing.T) {
		// Repository URL changes but stays in same project - both agents get updates
		mockBackend := &mocks.AppProject{}
		project := createProject("same-project", "agent1", "agent2")
		mockBackend.On("Get", mock.Anything, "same-project", "argocd").Return(project, nil).Twice()

		oldSecret := createSecret("same-project")
		newSecret := createSecret("same-project")
		newSecret.Data["url"] = []byte("https://different-url.com/repo.git") // Change URL
		existingMapping := map[string]bool{"agent1": true, "agent2": true}

		deleteEvents, updateEvents, finalMapping := executeTest(t, mockBackend, oldSecret, newSecret, existingMapping)

		// No deletes, both agents get updates
		assert.Empty(t, deleteEvents)
		assert.ElementsMatch(t, []string{"agent1", "agent2"}, updateEvents)
		assert.Equal(t, map[string]bool{"agent1": true, "agent2": true}, finalMapping)
		mockBackend.AssertExpectations(t)
	})

	t.Run("old project deleted - uses cached mapping", func(t *testing.T) {
		// Old project no longer exists, function uses cached repo-to-agents mapping
		mockBackend := &mocks.AppProject{}
		mockBackend.On("Get", mock.Anything, "deleted-project", "argocd").Return(nil, errors.NewNotFound(schema.GroupResource{}, "deleted-project"))
		mockBackend.On("Get", mock.Anything, "new-project", "argocd").Return(createProject("new-project", "agent2"), nil)

		oldSecret := createSecret("deleted-project")
		newSecret := createSecret("new-project")
		existingMapping := map[string]bool{"agent1": true} // Cached from when project existed

		deleteEvents, updateEvents, finalMapping := executeTest(t, mockBackend, oldSecret, newSecret, existingMapping)

		// Cached agent1 gets delete, new agent2 gets update
		assert.ElementsMatch(t, []string{"agent1"}, deleteEvents)
		assert.ElementsMatch(t, []string{"agent2"}, updateEvents)
		assert.Equal(t, map[string]bool{"agent2": true}, finalMapping)
		mockBackend.AssertExpectations(t)
	})

	t.Run("new project lookup fails", func(t *testing.T) {
		// Can't fetch new project - only cleanup happens, no new agents get the repo
		mockBackend := &mocks.AppProject{}
		mockBackend.On("Get", mock.Anything, "old-project", "argocd").Return(createProject("old-project", "agent1"), nil)
		mockBackend.On("Get", mock.Anything, "bad-project", "argocd").Return(nil, assert.AnError)

		oldSecret := createSecret("old-project")
		newSecret := createSecret("bad-project")
		existingMapping := map[string]bool{"agent1": true}

		deleteEvents, updateEvents, finalMapping := executeTest(t, mockBackend, oldSecret, newSecret, existingMapping)

		// Only cleanup happens
		assert.ElementsMatch(t, []string{"agent1"}, deleteEvents)
		assert.Empty(t, updateEvents)
		assert.Empty(t, finalMapping)
		mockBackend.AssertExpectations(t)
	})

	t.Run("old secret missing project field", func(t *testing.T) {
		// Malformed old secret - function should return early
		s := &Server{events: event.NewEventSource("test"), queues: queue.NewSendRecvQueues()}
		s.queues.Create("agent1")

		oldSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "test-repo", Namespace: "argocd"},
			Data:       map[string][]byte{"url": []byte("https://example.com/repo.git")}, // No project field
		}
		newSecret := createSecret("new-project")
		logCtx := logrus.WithField("test", "missing-project")

		s.syncRepositoryUpdatesToAgents(context.Background(), oldSecret, newSecret, logCtx)

		// No events should be sent
		q := s.queues.SendQ("agent1")
		assert.Equal(t, 0, q.Len())
	})

	t.Run("new secret missing project field", func(t *testing.T) {
		mockBackend := &mocks.AppProject{}
		mockBackend.On("Get", mock.Anything, "old-project", "argocd").Return(createProject("old-project", "agent1"), nil)

		projectManager, _ := appproject.NewAppProjectManager(mockBackend, "argocd")
		s := &Server{
			events:         event.NewEventSource("test"),
			queues:         queue.NewSendRecvQueues(),
			projectManager: projectManager,
			repoToAgents:   NewMapToSet(),
			projectToRepos: NewMapToSet(),
		}
		s.queues.Create("agent1")

		oldSecret := createSecret("old-project")

		// Malformed new secret - function should return early
		newSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "test-repo", Namespace: "argocd"},
			Data:       map[string][]byte{"url": []byte("https://example.com/repo.git")}, // No project field
		}
		logCtx := logrus.WithField("test", "missing-project")

		s.syncRepositoryUpdatesToAgents(context.Background(), oldSecret, newSecret, logCtx)

		// No events should be sent
		q := s.queues.SendQ("agent1")
		assert.Equal(t, 0, q.Len())
	})
}

func TestServer_deleteRepositoryCallback(t *testing.T) {
	// Helper to create a secret with project
	createSecret := func(name, project string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "argocd"},
			Data:       map[string][]byte{"project": []byte(project), "url": []byte("https://example.com/repo.git")},
		}
	}

	// Helper to create a project with agent destinations
	createProject := func(name string, agents ...string) *v1alpha1.AppProject {
		var destinations []v1alpha1.ApplicationDestination
		for _, agent := range agents {
			destinations = append(destinations, v1alpha1.ApplicationDestination{Name: agent})
		}
		return &v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "argocd"},
			Spec:       v1alpha1.AppProjectSpec{Destinations: destinations, SourceNamespaces: agents},
		}
	}

	// Helper to setup server and execute function
	executeTest := func(t *testing.T, mockBackend *mocks.AppProject, secret *corev1.Secret, existingRepoMapping, existingProjectMapping map[string]bool) (deleteEvents []string, finalRepoMapping map[string]bool, finalProjectMapping map[string]bool) {
		projectManager, _ := appproject.NewAppProjectManager(mockBackend, "argocd")
		s := &Server{
			ctx:            context.Background(),
			queues:         queue.NewSendRecvQueues(),
			events:         event.NewEventSource("test"),
			projectManager: projectManager,
			repoToAgents:   NewMapToSet(),
			projectToRepos: NewMapToSet(),
			resources:      resources.NewAgentResources(),
			namespaceMap:   map[string]types.AgentMode{"agent1": types.AgentModeManaged, "agent2": types.AgentModeManaged},
		}

		// Setup existing mappings
		for agent := range existingRepoMapping {
			s.repoToAgents.Add(secret.Name, agent)
		}
		for repo := range existingProjectMapping {
			s.projectToRepos.Add(string(secret.Data["project"]), repo)
		}

		// Setup queues
		s.queues.Create("agent1")
		s.queues.Create("agent2")

		// Execute function
		s.deleteRepositoryCallback(secret)

		// Collect events
		for _, agent := range []string{"agent1", "agent2"} {
			if q := s.queues.SendQ(agent); q != nil {
				for q.Len() > 0 {
					ev, _ := q.Get()
					if ev.Type() == event.Delete.String() {
						deleteEvents = append(deleteEvents, agent)
					}
					q.Done(ev)
				}
			}
		}

		return deleteEvents, s.repoToAgents.Get(secret.Name), s.projectToRepos.Get(string(secret.Data["project"]))
	}

	t.Run("deletes repository from active project", func(t *testing.T) {
		// Repository exists in active project - should send delete events to project's agents
		mockBackend := &mocks.AppProject{}
		mockBackend.On("Get", mock.Anything, "active-project", "argocd").Return(createProject("active-project", "agent1", "agent2"), nil)

		secret := createSecret("test-repo", "active-project")
		existingRepoMapping := map[string]bool{"agent1": true, "agent2": true}
		existingProjectMapping := map[string]bool{"test-repo": true}

		deleteEvents, finalRepoMapping, finalProjectMapping := executeTest(t, mockBackend, secret, existingRepoMapping, existingProjectMapping)

		// Both agents should get delete events
		assert.ElementsMatch(t, []string{"agent1", "agent2"}, deleteEvents)
		// Repository should be removed from all mappings
		assert.Empty(t, finalRepoMapping)
		assert.Empty(t, finalProjectMapping)
		mockBackend.AssertExpectations(t)
	})

	t.Run("deletes repository using cached mapping when project deleted", func(t *testing.T) {
		// Project no longer exists - should use cached repo-to-agents mapping
		mockBackend := &mocks.AppProject{}
		mockBackend.On("Get", mock.Anything, "deleted-project", "argocd").Return(nil, errors.NewNotFound(schema.GroupResource{}, "deleted-project"))

		secret := createSecret("test-repo", "deleted-project")
		existingRepoMapping := map[string]bool{"agent1": true} // Cached from when project existed
		existingProjectMapping := map[string]bool{"test-repo": true}

		deleteEvents, finalRepoMapping, finalProjectMapping := executeTest(t, mockBackend, secret, existingRepoMapping, existingProjectMapping)

		// Cached agent should get delete event
		assert.ElementsMatch(t, []string{"agent1"}, deleteEvents)
		// Repository should be removed from all mappings
		assert.Empty(t, finalRepoMapping)
		assert.Empty(t, finalProjectMapping)
		mockBackend.AssertExpectations(t)
	})

	t.Run("handles project lookup failure", func(t *testing.T) {
		// Project lookup fails with non-NotFound error - should return early
		mockBackend := &mocks.AppProject{}
		mockBackend.On("Get", mock.Anything, "bad-project", "argocd").Return(nil, assert.AnError)

		secret := createSecret("test-repo", "bad-project")
		existingRepoMapping := map[string]bool{"agent1": true}
		existingProjectMapping := map[string]bool{"test-repo": true}

		deleteEvents, finalRepoMapping, finalProjectMapping := executeTest(t, mockBackend, secret, existingRepoMapping, existingProjectMapping)

		// No events should be sent due to error
		assert.Empty(t, deleteEvents)
		// Mappings should remain unchanged
		assert.Equal(t, map[string]bool{"agent1": true}, finalRepoMapping)
		assert.Equal(t, map[string]bool{"test-repo": true}, finalProjectMapping)
		mockBackend.AssertExpectations(t)
	})

	t.Run("handles no matching agents", func(t *testing.T) {
		// Project exists but has no matching agents
		mockBackend := &mocks.AppProject{}
		mockBackend.On("Get", mock.Anything, "empty-project", "argocd").Return(createProject("empty-project"), nil) // No agents

		secret := createSecret("test-repo", "empty-project")
		existingRepoMapping := map[string]bool{} // No existing mapping
		existingProjectMapping := map[string]bool{"test-repo": true}

		deleteEvents, _, finalProjectMapping := executeTest(t, mockBackend, secret, existingRepoMapping, existingProjectMapping)

		// No events should be sent
		assert.Empty(t, deleteEvents)
		// Project mapping should still be cleaned up
		assert.Empty(t, finalProjectMapping)
		mockBackend.AssertExpectations(t)
	})

	t.Run("handles missing project field", func(t *testing.T) {
		// Repository secret missing project field - should return early
		s := &Server{
			events:         event.NewEventSource("test"),
			queues:         queue.NewSendRecvQueues(),
			repoToAgents:   NewMapToSet(),
			projectToRepos: NewMapToSet(),
		}
		s.queues.Create("agent1")

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "test-repo", Namespace: "argocd"},
			Data:       map[string][]byte{"url": []byte("https://example.com/repo.git")}, // No project field
		}

		// Setup some existing state that should remain unchanged
		s.repoToAgents.Add("test-repo", "agent1")
		s.projectToRepos.Add("some-project", "test-repo")

		s.deleteRepositoryCallback(secret)

		// No events should be sent
		q := s.queues.SendQ("agent1")
		assert.Equal(t, 0, q.Len())
		// State should remain unchanged
		assert.Equal(t, map[string]bool{"agent1": true}, s.repoToAgents.Get("test-repo"))
		assert.Equal(t, map[string]bool{"test-repo": true}, s.projectToRepos.Get("some-project"))
	})
}

func TestServer_deleteAppCallback_AutonomousAgent(t *testing.T) {
	tests := []struct {
		name           string
		app            *v1alpha1.Application
		shouldRecreate bool // Whether app should be recreated (unauthorized deletion)
		shouldError    bool // Whether recreation should fail
		setupMocks     func(*mocks.Application)
	}{
		{
			name: "legitimate deletion from autonomous agent - should allow",
			app: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "autonomous-agent",
					UID:       "app-uid-123",
					Annotations: map[string]string{
						manager.SourceUIDAnnotation: "source-uid-456",
					},
				},
				Spec: v1alpha1.ApplicationSpec{
					Project: "default",
				},
			},
			shouldRecreate: false,
			shouldError:    false,
			setupMocks: func(mockBackend *mocks.Application) {
				// No mocks needed - deletion should proceed normally
			},
		},
		{
			name: "unauthorized deletion by user - should recreate",
			app: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "autonomous-agent",
					UID:       "app-uid-123",
					Annotations: map[string]string{
						manager.SourceUIDAnnotation: "source-uid-456",
					},
				},
				Spec: v1alpha1.ApplicationSpec{
					Project: "default",
				},
			},
			shouldRecreate: true,
			shouldError:    false,
			setupMocks: func(mockBackend *mocks.Application) {
				// Mock successful recreation
				mockBackend.On("Create", mock.Anything, mock.MatchedBy(func(app *v1alpha1.Application) bool {
					return app.Name == "test-app" &&
						app.Namespace == "autonomous-agent" &&
						app.ResourceVersion == "" &&
						app.DeletionTimestamp == nil
				})).Return(&v1alpha1.Application{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-app",
						Namespace: "autonomous-agent",
						UID:       "new-uid-789",
					},
				}, nil)
			},
		},
		{
			name: "unauthorized deletion with recreation failure",
			app: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "autonomous-agent",
					UID:       "app-uid-123",
					Annotations: map[string]string{
						manager.SourceUIDAnnotation: "source-uid-456",
					},
				},
				Spec: v1alpha1.ApplicationSpec{
					Project: "default",
				},
			},
			shouldRecreate: true,
			shouldError:    true,
			setupMocks: func(mockBackend *mocks.Application) {
				// Mock recreation failure
				mockBackend.On("Create", mock.Anything, mock.Anything).Return(nil, errors.NewInternalError(fmt.Errorf("creation failed")))
			},
		},
		{
			name: "non-autonomous agent app - should not affect normal flow",
			app: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "managed-agent",
					UID:       "app-uid-123",
					// No SourceUIDAnnotation - not from autonomous agent
				},
				Spec: v1alpha1.ApplicationSpec{
					Project: "default",
				},
			},
			shouldRecreate: false,
			shouldError:    false,
			setupMocks: func(mockBackend *mocks.Application) {
				// No mocks needed - should follow normal deletion flow
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup mocks
			mockAppBackend := &mocks.Application{}
			tt.setupMocks(mockAppBackend)

			// Create application manager with mock backend
			appManager, err := application.NewApplicationManager(mockAppBackend, "argocd")
			require.NoError(t, err)

			// Create server with dependencies
			s := &Server{
				ctx:         context.Background(),
				queues:      queue.NewSendRecvQueues(),
				events:      event.NewEventSource("test"),
				resources:   resources.NewAgentResources(),
				appManager:  appManager,
				sourceCache: cache.NewSourceCache(),
				deletions:   manager.NewDeletionTracker(),
				namespaceMap: map[string]types.AgentMode{
					"autonomous-agent": types.AgentModeAutonomous,
				},
			}

			// Create send queue for the agent
			err = s.queues.Create(tt.app.Namespace)
			require.NoError(t, err)

			sourceUID := tt.app.Annotations[manager.SourceUIDAnnotation]
			if tt.shouldRecreate {
				s.deletions.Unmark(k8stypes.UID(sourceUID))
			} else {
				s.deletions.MarkExpected(k8stypes.UID(sourceUID))
			}

			// Execute the callback
			s.deleteAppCallback(tt.app)

			// Verify behavior
			if tt.shouldRecreate {
				// If recreation was expected, verify the Create call was made
				mockAppBackend.AssertExpectations(t)
			}

			// Verify queue state
			sendQ := s.queues.SendQ(tt.app.Namespace)
			if tt.shouldRecreate {
				// If we recreated, callback should have returned early - no events in queue
				assert.Equal(t, 0, sendQ.Len(), "Queue should be empty when recreation happens")
			} else if !s.isResourceFromAutonomousAgent(tt.app) {
				// If not autonomous agent app, normal deletion flow should add event to queue
				assert.Equal(t, 1, sendQ.Len(), "Queue should contain delete event for normal apps")
			}
		})
	}
}

func TestServer_deleteAppCallback(t *testing.T) {
	t.Run("handle delete app callback for namespace-based mapping", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"managed-agent": types.AgentModeManaged},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
			appToAgent:   newConcurrentStringMap(),
		}

		err = s.queues.Create("managed-agent")
		require.NoError(t, err)

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-app",
				Namespace: "managed-agent",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
			},
		}

		// Pre-populate tracking
		s.resources.Add("managed-agent", resources.NewResourceKeyFromApp(app))

		s.deleteAppCallback(app)

		// Verify delete event was sent to the queue
		sendQ := s.queues.SendQ("managed-agent")
		require.NotNil(t, sendQ)
		assert.Equal(t, 1, sendQ.Len())

		if sendQ.Len() > 0 {
			ev, shutdown := sendQ.Get()
			require.False(t, shutdown)
			assert.Equal(t, event.Delete.String(), ev.Type())

			deletedApp := &v1alpha1.Application{}
			b := ev.Data()
			err := json.Unmarshal(b, deletedApp)
			require.NoError(t, err)
			assert.Equal(t, app.Name, deletedApp.Name)
			sendQ.Done(ev)
		}

		// Verify resource tracking was removed
		agentResources := s.resources.GetAllResources("managed-agent")
		assert.Len(t, agentResources, 0)
	})

	t.Run("handle delete app callback for destination-based mapping", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:                     context.Background(),
			queues:                  queue.NewSendRecvQueues(),
			events:                  event.NewEventSource("test"),
			namespaceMap:            map[string]types.AgentMode{},
			appManager:              appManager,
			resources:               resources.NewAgentResources(),
			appToAgent:              newConcurrentStringMap(),
			destinationBasedMapping: true,
		}

		err = s.queues.Create("target-cluster")
		require.NoError(t, err)

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd", // Different from destination
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Destination: v1alpha1.ApplicationDestination{
					Name: "target-cluster", // This should be used as agent name
				},
			},
		}

		// Pre-populate tracking with destination name
		s.resources.Add("target-cluster", resources.NewResourceKeyFromApp(app))
		s.appToAgent.Set(app.QualifiedName(), "target-cluster")

		s.deleteAppCallback(app)

		// Verify delete event was sent to the correct queue (target-cluster, not argocd)
		sendQ := s.queues.SendQ("target-cluster")
		require.NotNil(t, sendQ)
		assert.Equal(t, 1, sendQ.Len())

		if sendQ.Len() > 0 {
			ev, shutdown := sendQ.Get()
			require.False(t, shutdown)
			assert.Equal(t, event.Delete.String(), ev.Type())

			deletedApp := &v1alpha1.Application{}
			b := ev.Data()
			err := json.Unmarshal(b, deletedApp)
			require.NoError(t, err)
			assert.Equal(t, app.Name, deletedApp.Name)
			sendQ.Done(ev)
		}

		// Verify resource tracking was removed from destination cluster
		agentResources := s.resources.GetAllResources("target-cluster")
		assert.Len(t, agentResources, 0)

		// Verify app-to-agent mapping was removed
		agents := s.appToAgent.Get(app.QualifiedName())
		assert.Empty(t, agents)
	})

	t.Run("skips queue creation for agent without cluster mapping", func(t *testing.T) {
		mockBackend := &mocks.Application{}
		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		clusterMgr := &cluster.Manager{}

		s := &Server{
			ctx:        context.Background(),
			queues:     queue.NewSendRecvQueues(),
			events:     event.NewEventSource("test"),
			resources:  resources.NewAgentResources(),
			appToAgent: newConcurrentStringMap(),
			appManager: appManager,
			clusterMgr: clusterMgr,
		}

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-app",
				Namespace: "deregistered-agent",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
			},
		}

		s.deleteAppCallback(app)

		// No queue should be created for deregistered agent
		assert.False(t, s.queues.HasQueuePair("deregistered-agent"))
	})
}

func TestServer_newAppCallback(t *testing.T) {
	t.Run("sends create event to queue using namespace-based mapping", func(t *testing.T) {
		s := &Server{
			ctx:        context.Background(),
			queues:     queue.NewSendRecvQueues(),
			events:     event.NewEventSource("test"),
			resources:  resources.NewAgentResources(),
			appToAgent: newConcurrentStringMap(),
		}

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-app",
				Namespace: "managed-agent",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
			},
		}

		s.newAppCallback(app)

		// Verify event was added to queue
		sendQ := s.queues.SendQ("managed-agent")
		require.NotNil(t, sendQ)
		assert.Equal(t, 1, sendQ.Len())

		ev, shutdown := sendQ.Get()
		require.False(t, shutdown)
		assert.Equal(t, event.Create.String(), ev.Type())

		// Verify event contains the app
		receivedApp := &v1alpha1.Application{}
		err := json.Unmarshal(ev.Data(), receivedApp)
		require.NoError(t, err)
		assert.Equal(t, app.Name, receivedApp.Name)
		assert.Equal(t, app.Namespace, receivedApp.Namespace)
		sendQ.Done(ev)

		// Verify resource tracking
		agentResources := s.resources.GetAllResources("managed-agent")
		assert.Len(t, agentResources, 1)
		assert.Equal(t, app.Name, agentResources[0].Name)

		assert.Empty(t, s.appToAgent.Get("managed-agent/test-app"))
	})

	t.Run("sends create event using destination-based mapping", func(t *testing.T) {
		s := &Server{
			ctx:                     context.Background(),
			queues:                  queue.NewSendRecvQueues(),
			events:                  event.NewEventSource("test"),
			resources:               resources.NewAgentResources(),
			appToAgent:              newConcurrentStringMap(),
			destinationBasedMapping: true,
		}

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-app",
				Namespace: "argocd", // Different from agent name
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Destination: v1alpha1.ApplicationDestination{
					Name: "target-cluster", // This should be used as agent name
				},
			},
		}

		s.newAppCallback(app)

		// Verify event was added to the correct queue (target-cluster, not argocd)
		sendQ := s.queues.SendQ("target-cluster")
		require.NotNil(t, sendQ)
		assert.Equal(t, 1, sendQ.Len())

		ev, shutdown := sendQ.Get()
		require.False(t, shutdown)
		assert.Equal(t, event.Create.String(), ev.Type())
		sendQ.Done(ev)

		// Verify app-to-agent mapping was tracked
		agent := s.appToAgent.Get("argocd/test-app")
		assert.Equal(t, "target-cluster", agent)

		// Verify resource tracking uses destination name
		agentResources := s.resources.GetAllResources("target-cluster")
		assert.Len(t, agentResources, 1)
		assert.Equal(t, app.Name, agentResources[0].Name)
	})

	t.Run("destination.name is empty, should not process the app", func(t *testing.T) {
		s := &Server{
			ctx:                     context.Background(),
			queues:                  queue.NewSendRecvQueues(),
			events:                  event.NewEventSource("test"),
			resources:               resources.NewAgentResources(),
			appToAgent:              newConcurrentStringMap(),
			destinationBasedMapping: true,
		}

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-app",
				Namespace: "fallback-agent",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Destination: v1alpha1.ApplicationDestination{
					Name: "", // Empty - should fall back to namespace
				},
			},
		}

		s.newAppCallback(app)

		// Should not process the app
		assert.Zero(t, s.queues.Len())
	})

	t.Run("skips app targeting agent without cluster mapping", func(t *testing.T) {
		clusterMgr := &cluster.Manager{}

		s := &Server{
			ctx:        context.Background(),
			queues:     queue.NewSendRecvQueues(),
			events:     event.NewEventSource("test"),
			resources:  resources.NewAgentResources(),
			appToAgent: newConcurrentStringMap(),
			clusterMgr: clusterMgr,
		}

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-app",
				Namespace: "deregistered-agent",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
			},
		}

		s.newAppCallback(app)

		// No queue should be created
		assert.False(t, s.queues.HasQueuePair("deregistered-agent"))
		// No resource tracking
		assert.Empty(t, s.resources.GetAllResources("deregistered-agent"))
		// No app-to-agent tracking
		assert.Empty(t, s.appToAgent.Get("deregistered-agent/test-app"))
	})

	t.Run("processes app when cluster mapping exists", func(t *testing.T) {
		clusterMgr, err := cluster.NewManager(context.Background(), "argocd", "", "", "", kubefake.NewSimpleClientset(), nil)
		require.NoError(t, err)
		require.NoError(t, clusterMgr.MapCluster("registered-agent", &v1alpha1.Cluster{Name: "registered-agent", Server: "https://registered.example.com"}))

		s := &Server{
			ctx:        context.Background(),
			queues:     queue.NewSendRecvQueues(),
			events:     event.NewEventSource("test"),
			resources:  resources.NewAgentResources(),
			appToAgent: newConcurrentStringMap(),
			clusterMgr: clusterMgr,
		}

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-app",
				Namespace: "registered-agent",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
			},
		}

		s.newAppCallback(app)

		// Queue should be created and event added
		assert.True(t, s.queues.HasQueuePair("registered-agent"))
		sendQ := s.queues.SendQ("registered-agent")
		require.NotNil(t, sendQ)
		assert.Equal(t, 1, sendQ.Len())
		// Resource tracking should be populated
		assert.Len(t, s.resources.GetAllResources("registered-agent"), 1)
	})
}

func TestServer_updateAppCallback(t *testing.T) {
	t.Run("managed agent update sends event to queue", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"managed-agent": types.AgentModeManaged},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
		}

		err = s.queues.Create("managed-agent")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "managed-agent", ResourceVersion: "1"},
		}
		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "managed-agent", ResourceVersion: "2"},
		}

		s.updateAppCallback(oldApp, newApp)

		sendQ := s.queues.SendQ("managed-agent")
		assert.Equal(t, 1, sendQ.Len())

		if sendQ.Len() > 0 {
			ev, _ := sendQ.Get()
			assert.Equal(t, event.SpecUpdate.String(), ev.Type())
			app := &v1alpha1.Application{}
			b := ev.Data()
			err := json.Unmarshal(b, app)
			require.NoError(t, err)
			assert.Equal(t, newApp, app)
			sendQ.Done(ev)
		}
	})

	t.Run("resource version already marked as ignored", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"managed-agent": types.AgentModeManaged},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
		}

		err = s.queues.Create("managed-agent")
		require.NoError(t, err)

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "managed-agent", ResourceVersion: "1"},
		}

		err = s.appManager.IgnoreChange("managed-agent/test-app", "1")
		require.NoError(t, err)

		s.updateAppCallback(app, app)
		sendQ := s.queues.SendQ("managed-agent")
		assert.Equal(t, 0, sendQ.Len(), "Call with ignored version should not queue events")
	})

	t.Run("autonomous agent without cache entry processes normally", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"autonomous-agent": types.AgentModeAutonomous},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
			sourceCache:  cache.NewSourceCache(),
		}

		err = s.queues.Create("autonomous-agent")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "1",
				Annotations: map[string]string{manager.SourceUIDAnnotation: "uid-123"},
			},
		}
		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "2",
				Annotations: map[string]string{manager.SourceUIDAnnotation: "uid-123"},
			},
		}

		s.updateAppCallback(oldApp, newApp)

		sendQ := s.queues.SendQ("autonomous-agent")
		assert.Equal(t, 1, sendQ.Len())
	})

	t.Run("updates to autonomous apps are reverted", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd", application.WithRole(manager.ManagerRolePrincipal))
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"autonomous-agent": types.AgentModeAutonomous},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
			sourceCache:  cache.NewSourceCache(),
		}

		err = s.queues.Create("autonomous-agent")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "1",
				Annotations: map[string]string{manager.SourceUIDAnnotation: "uid-123"},
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
			},
		}
		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "2",
				Annotations: map[string]string{manager.SourceUIDAnnotation: "uid-123"},
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "random-project",
			},
		}

		sourceUID := k8stypes.UID(oldApp.Annotations[manager.SourceUIDAnnotation])
		s.sourceCache.Application.Set(sourceUID, s.appManager.CacheState(oldApp))
		defer s.sourceCache.Application.Delete(sourceUID)

		mockBackend.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldApp, nil)
		mockBackend.On("SupportsPatch").Return(true)
		mockBackend.On("Patch", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(oldApp, nil)

		s.updateAppCallback(oldApp, newApp)

		sendQ := s.queues.SendQ("autonomous-agent")
		assert.Equal(t, 0, sendQ.Len())
	})

	t.Run("autonomous agent finalizer removal during deletion", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"autonomous-agent": types.AgentModeAutonomous},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
			sourceCache:  cache.NewSourceCache(),
		}

		err = s.queues.Create("autonomous-agent")
		require.NoError(t, err)

		deletionTime := metav1.Now()
		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "1",
				Annotations:       map[string]string{manager.SourceUIDAnnotation: "uid-123"},
				DeletionTimestamp: &deletionTime,
				Finalizers:        []string{"resources-finalizer.argocd.argoproj.io"},
			},
		}
		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "2",
				Annotations:       map[string]string{manager.SourceUIDAnnotation: "uid-123"},
				DeletionTimestamp: &deletionTime,
				Finalizers:        []string{"resources-finalizer.argocd.argoproj.io"},
			},
		}

		appWithoutFinalizers := newApp.DeepCopy()
		appWithoutFinalizers.Finalizers = nil

		got := &v1alpha1.Application{}
		mockBackend.On("Get", mock.Anything, "test-app", "autonomous-agent").Return(newApp, nil)
		mockBackend.On("SupportsPatch").Return(false)
		mockBackend.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			got = args.Get(1).(*v1alpha1.Application)
		}).Return(appWithoutFinalizers, nil)

		s.updateAppCallback(oldApp, newApp)

		assert.Equal(t, appWithoutFinalizers, got)
		sendQ := s.queues.SendQ("autonomous-agent")
		assert.Equal(t, 1, sendQ.Len())
	})

	t.Run("autonomous agent finalizer removal marks deletion as expected", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		deletions := manager.NewDeletionTracker()
		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"autonomous-agent": types.AgentModeAutonomous},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
			sourceCache:  cache.NewSourceCache(),
			deletions:    deletions,
		}

		err = s.queues.Create("autonomous-agent")
		require.NoError(t, err)

		deletionTime := metav1.Now()
		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "2",
				Annotations:       map[string]string{manager.SourceUIDAnnotation: "uid-xyz"},
				DeletionTimestamp: &deletionTime,
				Finalizers:        []string{"resources-finalizer.argocd.argoproj.io"},
			},
		}
		appWithoutFinalizers2 := newApp.DeepCopy()
		appWithoutFinalizers2.Finalizers = nil

		mockBackend.On("Get", mock.Anything, "test-app", "autonomous-agent").Return(newApp, nil)
		mockBackend.On("SupportsPatch").Return(false)
		mockBackend.On("Update", mock.Anything, mock.Anything).Return(appWithoutFinalizers2, nil)

		s.updateAppCallback(newApp, newApp)

		// Deletion must be pre-registered so deleteAppCallback won't recreate the app.
		assert.True(t, deletions.RemoveExpected(k8stypes.UID("uid-xyz")), "expected deletion to be marked as expected after finalizer removal")
	})

	t.Run("operation sent as separate SetOperation event on nil to non-nil transition", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"managed-agent": types.AgentModeManaged},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
		}

		err = s.queues.Create("managed-agent")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "managed-agent", ResourceVersion: "1"},
		}
		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "managed-agent", ResourceVersion: "2"},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{
					Revision: "HEAD",
				},
			},
		}

		s.updateAppCallback(oldApp, newApp)

		sendQ := s.queues.SendQ("managed-agent")
		// Two events: SpecUpdate (no operation) + SetOperation (with operation)
		assert.Equal(t, 2, sendQ.Len())

		// First event: SpecUpdate with operation stripped
		ev, _ := sendQ.Get()
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
		app := &v1alpha1.Application{}
		err = json.Unmarshal(ev.Data(), app)
		require.NoError(t, err)
		require.Nil(t, app.Operation, "SpecUpdate must not carry the operation")
		sendQ.Done(ev)

		// Second event: SetOperation carrying the operation
		ev, _ = sendQ.Get()
		assert.Equal(t, event.SetOperation.String(), ev.Type())
		app = &v1alpha1.Application{}
		err = json.Unmarshal(ev.Data(), app)
		require.NoError(t, err)
		require.NotNil(t, app.Operation)
		assert.Equal(t, newApp.Operation, app.Operation)
		sendQ.Done(ev)

		// Subsequent non-nil → non-nil update: only SpecUpdate, no SetOperation
		oldApp = newApp.DeepCopy()
		s.updateAppCallback(oldApp, newApp)

		assert.Equal(t, 1, sendQ.Len())
		ev, _ = sendQ.Get()
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
		app = &v1alpha1.Application{}
		err = json.Unmarshal(ev.Data(), app)
		require.NoError(t, err)
		require.Nil(t, app.Operation, "SpecUpdate must not carry the operation even when non-nil on both old and new")
		sendQ.Done(ev)
	})

	t.Run("autonomous agent also receives SetOperation on nil to non-nil transition", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"autonomous-agent": types.AgentModeAutonomous},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
			sourceCache:  cache.NewSourceCache(),
		}

		err = s.queues.Create("autonomous-agent")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "1",
				Annotations: map[string]string{manager.SourceUIDAnnotation: "uid-123"},
			},
		}
		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "2",
				Annotations: map[string]string{manager.SourceUIDAnnotation: "uid-123"},
			},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{Revision: "HEAD"},
			},
		}

		s.updateAppCallback(oldApp, newApp)

		sendQ := s.queues.SendQ("autonomous-agent")
		assert.Equal(t, 2, sendQ.Len())

		ev, _ := sendQ.Get()
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
		app := &v1alpha1.Application{}
		err = json.Unmarshal(ev.Data(), app)
		require.NoError(t, err)
		require.Nil(t, app.Operation, "SpecUpdate must not carry the operation for autonomous agents either")
		sendQ.Done(ev)

		ev, _ = sendQ.Get()
		assert.Equal(t, event.SetOperation.String(), ev.Type())
		app = &v1alpha1.Application{}
		err = json.Unmarshal(ev.Data(), app)
		require.NoError(t, err)
		require.NotNil(t, app.Operation)
		sendQ.Done(ev)
	})

	t.Run("autonomous agent still receives SetOperation when annotation drift is reverted", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd", application.WithRole(manager.ManagerRolePrincipal))
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"autonomous-agent": types.AgentModeAutonomous},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
			sourceCache:  cache.NewSourceCache(),
		}

		err = s.queues.Create("autonomous-agent")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "1",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation:                 "uid-123",
					v1alpha1.AnnotationKeyManifestGeneratePaths: ".",
				},
			},
		}
		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "2",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation:                 "uid-123",
					v1alpha1.AnnotationKeyManifestGeneratePaths: "/drifted",
				},
			},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{Revision: "HEAD"},
			},
		}

		revertedOnCluster := oldApp.DeepCopy()
		revertedOnCluster.ResourceVersion = "3"
		revertedOnCluster.Operation = newApp.Operation.DeepCopy()

		sourceUID := k8stypes.UID(oldApp.Annotations[manager.SourceUIDAnnotation])
		s.sourceCache.Application.Set(sourceUID, s.appManager.CacheState(oldApp))
		defer s.sourceCache.Application.Delete(sourceUID)

		mockBackend.On("Get", mock.Anything, "test-app", "autonomous-agent").Return(newApp.DeepCopy(), nil).Once()
		mockBackend.On("SupportsPatch").Return(true).Once()
		mockBackend.On("Patch", mock.Anything, "test-app", "autonomous-agent", mock.Anything).Return(revertedOnCluster, nil).Once()

		s.updateAppCallback(oldApp, newApp)

		sendQ := s.queues.SendQ("autonomous-agent")
		require.Equal(t, 1, sendQ.Len(), "only SetOperation should be queued; SpecUpdate with drifted annotations must not be sent")

		ev, _ := sendQ.Get()
		assert.Equal(t, event.SetOperation.String(), ev.Type())
		app := &v1alpha1.Application{}
		err = json.Unmarshal(ev.Data(), app)
		require.NoError(t, err)
		require.NotNil(t, app.Operation)
		assert.Equal(t, newApp.Operation, app.Operation)
		assert.Equal(t, ".", app.Annotations[v1alpha1.AnnotationKeyManifestGeneratePaths],
			"SetOperation must not carry drifted annotations")
		sendQ.Done(ev)
	})

	// A refresh is a one-shot request, not state, so the revert leaves it on
	// the application. Without an operation transition the callback used to
	// return as soon as anything was reverted, and because the corrective
	// write's own resourceVersion is ignored, its informer event did not carry
	// the request either: the refresh was lost.
	t.Run("autonomous agent still receives a refresh request when annotation drift is reverted", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd", application.WithRole(manager.ManagerRolePrincipal))
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"autonomous-agent": types.AgentModeAutonomous},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
			sourceCache:  cache.NewSourceCache(),
		}

		err = s.queues.Create("autonomous-agent")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "1",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation:                 "uid-123",
					v1alpha1.AnnotationKeyManifestGeneratePaths: ".",
				},
			},
		}
		// The same write drifts a mirrored annotation and asks for a refresh.
		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "2",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation:                 "uid-123",
					v1alpha1.AnnotationKeyManifestGeneratePaths: "/drifted",
					v1alpha1.AnnotationKeyRefresh:               "normal",
				},
			},
		}

		revertedOnCluster := oldApp.DeepCopy()
		revertedOnCluster.ResourceVersion = "3"
		revertedOnCluster.Annotations[v1alpha1.AnnotationKeyRefresh] = "normal"

		sourceUID := k8stypes.UID(oldApp.Annotations[manager.SourceUIDAnnotation])
		s.sourceCache.Application.Set(sourceUID, s.appManager.CacheState(oldApp))
		defer s.sourceCache.Application.Delete(sourceUID)

		mockBackend.On("Get", mock.Anything, "test-app", "autonomous-agent").Return(newApp.DeepCopy(), nil).Once()
		mockBackend.On("SupportsPatch").Return(true).Once()
		mockBackend.On("Patch", mock.Anything, "test-app", "autonomous-agent", mock.Anything).Return(revertedOnCluster, nil).Once()

		s.updateAppCallback(oldApp, newApp)

		sendQ := s.queues.SendQ("autonomous-agent")
		require.Equal(t, 1, sendQ.Len(), "the refresh request must still be delivered")

		ev, _ := sendQ.Get()
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
		app := &v1alpha1.Application{}
		err = json.Unmarshal(ev.Data(), app)
		require.NoError(t, err)
		assert.Equal(t, "normal", app.Annotations[v1alpha1.AnnotationKeyRefresh])
		assert.Equal(t, ".", app.Annotations[v1alpha1.AnnotationKeyManifestGeneratePaths],
			"the corrected copy must be sent, not the drifted one")
		sendQ.Done(ev)
	})

	t.Run("a reverted update that only repeats an existing refresh queues nothing", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd", application.WithRole(manager.ManagerRolePrincipal))
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"autonomous-agent": types.AgentModeAutonomous},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
			sourceCache:  cache.NewSourceCache(),
		}

		err = s.queues.Create("autonomous-agent")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "1",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation:                 "uid-123",
					v1alpha1.AnnotationKeyManifestGeneratePaths: ".",
					v1alpha1.AnnotationKeyRefresh:               "normal",
				},
			},
		}
		newApp := oldApp.DeepCopy()
		newApp.ResourceVersion = "2"
		newApp.Annotations[v1alpha1.AnnotationKeyManifestGeneratePaths] = "/drifted"

		sourceUID := k8stypes.UID(oldApp.Annotations[manager.SourceUIDAnnotation])
		s.sourceCache.Application.Set(sourceUID, s.appManager.CacheState(oldApp))
		defer s.sourceCache.Application.Delete(sourceUID)

		mockBackend.On("Get", mock.Anything, "test-app", "autonomous-agent").Return(newApp.DeepCopy(), nil).Once()
		mockBackend.On("SupportsPatch").Return(true).Once()
		mockBackend.On("Patch", mock.Anything, "test-app", "autonomous-agent", mock.Anything).Return(oldApp.DeepCopy(), nil).Once()

		s.updateAppCallback(oldApp, newApp)

		assert.Equal(t, 0, s.queues.SendQ("autonomous-agent").Len(),
			"the refresh was already forwarded; a drift-only update must queue nothing")
	})

	t.Run("autonomous agent does not dispatch SetOperation or revert for an already-ignored resourceVersion", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd", application.WithRole(manager.ManagerRolePrincipal))
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"autonomous-agent": types.AgentModeAutonomous},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
			sourceCache:  cache.NewSourceCache(),
		}

		err = s.queues.Create("autonomous-agent")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "1",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation:                 "uid-123",
					v1alpha1.AnnotationKeyManifestGeneratePaths: ".",
				},
			},
		}
		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-app", Namespace: "autonomous-agent", ResourceVersion: "2",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation:                 "uid-123",
					v1alpha1.AnnotationKeyManifestGeneratePaths: "/drifted",
				},
			},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{Revision: "HEAD"},
			},
		}

		require.NoError(t, s.appManager.IgnoreChange(newApp.QualifiedName(), newApp.ResourceVersion))
		s.sourceCache.Application.Set("uid-123", s.appManager.CacheState(oldApp))

		s.updateAppCallback(oldApp, newApp)

		sendQ := s.queues.SendQ("autonomous-agent")
		assert.Equal(t, 0, sendQ.Len())
		mockBackend.AssertNotCalled(t, "Get", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("send terminate operation event if the operation is terminating", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:          context.Background(),
			queues:       queue.NewSendRecvQueues(),
			events:       event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{"managed-agent": types.AgentModeManaged},
			appManager:   appManager,
			resources:    resources.NewAgentResources(),
		}

		err = s.queues.Create("managed-agent")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "managed-agent", ResourceVersion: "1"},
			Status: v1alpha1.ApplicationStatus{
				OperationState: &v1alpha1.OperationState{
					Phase: synccommon.OperationRunning,
				},
			},
		}
		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{Name: "test-app", Namespace: "managed-agent", ResourceVersion: "2"},
			Status: v1alpha1.ApplicationStatus{
				OperationState: &v1alpha1.OperationState{
					Phase: synccommon.OperationTerminating,
				},
			},
		}

		s.updateAppCallback(oldApp, newApp)

		sendQ := s.queues.SendQ("managed-agent")
		assert.Equal(t, 1, sendQ.Len())

		if sendQ.Len() > 0 {
			ev, _ := sendQ.Get()
			assert.Equal(t, event.TerminateOperation.String(), ev.Type())
			sendQ.Done(ev)
		}
	})

	t.Run("update with destination-based mapping", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:                     context.Background(),
			queues:                  queue.NewSendRecvQueues(),
			events:                  event.NewEventSource("test"),
			namespaceMap:            map[string]types.AgentMode{},
			appManager:              appManager,
			resources:               resources.NewAgentResources(),
			appToAgent:              newConcurrentStringMap(),
			destinationBasedMapping: true,
		}

		// Create queue for the destination cluster
		err = s.queues.Create("target-cluster")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-app",
				Namespace:       "argocd", // Different from destination name
				ResourceVersion: "1",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Destination: v1alpha1.ApplicationDestination{
					Name: "target-cluster", // This should be used as agent name
				},
			},
		}

		s.newAppCallback(oldApp)
		assert.Equal(t, 1, s.queues.Len())
		drainQueue(t, s.queues.SendQ("target-cluster"))

		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-app",
				Namespace:       "argocd",
				ResourceVersion: "2",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "updated-project",
				Destination: v1alpha1.ApplicationDestination{
					Name: "target-cluster", // Same destination
				},
			},
		}

		s.updateAppCallback(oldApp, newApp)

		// Verify event was added to the correct queue (target-cluster, not argocd)
		sendQ := s.queues.SendQ("target-cluster")
		require.NotNil(t, sendQ)
		assert.Equal(t, 1, sendQ.Len())

		if sendQ.Len() > 0 {
			ev, shutdown := sendQ.Get()
			require.False(t, shutdown)
			assert.Equal(t, event.SpecUpdate.String(), ev.Type())

			app := &v1alpha1.Application{}
			b := ev.Data()
			err := json.Unmarshal(b, app)
			require.NoError(t, err)
			assert.Equal(t, newApp, app)
			sendQ.Done(ev)
		}

		// Verify app-to-agent mapping is maintained
		agent := s.appToAgent.Get("argocd/test-app")
		assert.Equal(t, "target-cluster", agent)

		// Verify resource tracking uses destination name
		agentResources := s.resources.GetAllResources("target-cluster")
		assert.Len(t, agentResources, 1)
		assert.Equal(t, newApp.Name, agentResources[0].Name)
	})

	t.Run("update changes destination in destination-based mapping", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:                     context.Background(),
			queues:                  queue.NewSendRecvQueues(),
			events:                  event.NewEventSource("test"),
			namespaceMap:            map[string]types.AgentMode{},
			appManager:              appManager,
			resources:               resources.NewAgentResources(),
			appToAgent:              newConcurrentStringMap(),
			destinationBasedMapping: true,
		}

		// Create queues for both clusters
		err = s.queues.Create("cluster-1")
		require.NoError(t, err)
		err = s.queues.Create("cluster-2")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-app",
				Namespace:       "argocd",
				ResourceVersion: "1",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Destination: v1alpha1.ApplicationDestination{
					Name: "cluster-1", // Old destination
				},
			},
		}

		s.newAppCallback(oldApp)
		drainQueue(t, s.queues.SendQ("cluster-1"))

		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-app",
				Namespace:       "argocd",
				ResourceVersion: "2",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Destination: v1alpha1.ApplicationDestination{
					Name: "cluster-2", // New destination
				},
			},
		}

		s.updateAppCallback(oldApp, newApp)

		// Verify delete event was sent to old cluster
		sendQ1 := s.queues.SendQ("cluster-1")
		require.NotNil(t, sendQ1)
		assert.Equal(t, 1, sendQ1.Len())

		if sendQ1.Len() > 0 {
			ev, shutdown := sendQ1.Get()
			require.False(t, shutdown)
			assert.Equal(t, event.Delete.String(), ev.Type())
			sendQ1.Done(ev)
		}

		// Verify spec update event was sent to new cluster
		sendQ2 := s.queues.SendQ("cluster-2")
		require.NotNil(t, sendQ2)
		assert.Equal(t, 1, sendQ2.Len())

		if sendQ2.Len() > 0 {
			ev, shutdown := sendQ2.Get()
			require.False(t, shutdown)
			assert.Equal(t, event.SpecUpdate.String(), ev.Type())
			sendQ2.Done(ev)
		}

		// Verify app-to-agent mapping was updated
		agent := s.appToAgent.Get("argocd/test-app")
		assert.Equal(t, "cluster-2", agent)

		// Verify resource tracking was updated
		agentResources1 := s.resources.GetAllResources("cluster-1")
		assert.Len(t, agentResources1, 0, "Old cluster should have no resources")

		agentResources2 := s.resources.GetAllResources("cluster-2")
		assert.Len(t, agentResources2, 1, "New cluster should have the resource")
		assert.Equal(t, newApp.Name, agentResources2[0].Name)
	})

	t.Run("destination-based mapping with empty new destination", func(t *testing.T) {
		mockBackend := &mocks.Application{}

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:                     context.Background(),
			queues:                  queue.NewSendRecvQueues(),
			events:                  event.NewEventSource("test"),
			namespaceMap:            map[string]types.AgentMode{},
			appManager:              appManager,
			resources:               resources.NewAgentResources(),
			appToAgent:              newConcurrentStringMap(),
			destinationBasedMapping: true,
		}

		// Create queues for both clusters
		err = s.queues.Create("cluster-1")
		require.NoError(t, err)

		oldApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-app",
				Namespace:       "argocd",
				ResourceVersion: "1",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Destination: v1alpha1.ApplicationDestination{
					Name: "cluster-1", // Old destination
				},
			},
		}

		s.newAppCallback(oldApp)
		drainQueue(t, s.queues.SendQ("cluster-1"))

		newApp := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-app",
				Namespace:       "argocd",
				ResourceVersion: "2",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Destination: v1alpha1.ApplicationDestination{
					Name: "", // Empty destination
				},
			},
		}

		s.updateAppCallback(oldApp, newApp)

		// Verify delete event was sent to old cluster
		sendQ1 := s.queues.SendQ("cluster-1")
		require.NotNil(t, sendQ1)
		assert.Equal(t, 1, sendQ1.Len())

		if sendQ1.Len() > 0 {
			ev, shutdown := sendQ1.Get()
			require.False(t, shutdown)
			assert.Equal(t, event.Delete.String(), ev.Type())
			sendQ1.Done(ev)
		}

		assert.Equal(t, 1, s.queues.Len())

		// Verify app-to-agent mapping was removed
		assert.Empty(t, s.appToAgent.Get("argocd/test-app"))

		// Verify resource tracking was removed
		agentResources1 := s.resources.GetAllResources("cluster-1")
		assert.Len(t, agentResources1, 0, "Old cluster should have no resources")
	})

	t.Run("skips queue creation for agent without cluster mapping", func(t *testing.T) {
		mockBackend := &mocks.Application{}
		mockBackend.On("IsChangeIgnored", mock.Anything, mock.Anything).Return(false)

		appManager, err := application.NewApplicationManager(mockBackend, "argocd")
		require.NoError(t, err)

		clusterMgr := &cluster.Manager{}

		s := &Server{
			ctx:        context.Background(),
			queues:     queue.NewSendRecvQueues(),
			events:     event.NewEventSource("test"),
			resources:  resources.NewAgentResources(),
			appToAgent: newConcurrentStringMap(),
			appManager: appManager,
			clusterMgr: clusterMgr,
		}

		app := &v1alpha1.Application{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-app",
				Namespace: "deregistered-agent",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
			},
		}

		s.updateAppCallback(app, app)

		// No queue should be created for deregistered agent
		assert.False(t, s.queues.HasQueuePair("deregistered-agent"))
	})
}

func newTestClusterManager(t *testing.T) *cluster.Manager {
	t.Helper()
	m, err := cluster.NewManager(context.Background(), "default", "", "", cacheutil.RedisCompressionGZip, fakekube.NewFakeKubeClient("default"), nil)
	require.NoError(t, err)
	return m
}

func TestServer_handleAppAgentChange(t *testing.T) {
	tests := []struct {
		name                    string
		destinationBasedMapping bool
		namespaceMap            map[string]types.AgentMode
		clusterMgr              *cluster.Manager
		oldApp                  *v1alpha1.Application
		newApp                  *v1alpha1.Application
		expectedDeleteAgent     string
		expectedDeleteEvent     bool
		expectedAddAgent        string
		shouldTrackApp          bool
	}{
		{
			name:                    "destination changed - moves app from old to new agent",
			destinationBasedMapping: true,
			oldApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "old-agent",
					},
				},
			},
			newApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "new-agent",
					},
				},
			},
			expectedDeleteAgent: "old-agent",
			expectedDeleteEvent: true,
			expectedAddAgent:    "new-agent",
			shouldTrackApp:      true,
		},
		{
			name:                    "destination unchanged - no action taken",
			destinationBasedMapping: true,
			oldApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "same-agent",
					},
				},
			},
			newApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "same-agent",
					},
				},
			},
			expectedDeleteAgent: "",
			expectedDeleteEvent: false,
			expectedAddAgent:    "",
			shouldTrackApp:      false,
		},
		{
			name:                    "destination-based mapping disabled - no action taken",
			destinationBasedMapping: false,
			oldApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "old-agent",
					},
				},
			},
			newApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "new-agent",
					},
				},
			},
			expectedDeleteAgent: "",
			expectedDeleteEvent: false,
			expectedAddAgent:    "",
			shouldTrackApp:      false,
		},
		{
			name:                    "old agent empty - only adds to new agent",
			destinationBasedMapping: true,
			oldApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "",
					},
				},
			},
			newApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "new-agent",
					},
				},
			},
			expectedDeleteAgent: "",
			expectedDeleteEvent: false,
			expectedAddAgent:    "new-agent",
			shouldTrackApp:      true,
		},
		{
			name:                    "new agent empty - only removes from old agent",
			destinationBasedMapping: true,
			oldApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "old-agent",
					},
				},
			},
			newApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "",
					},
				},
			},
			expectedDeleteAgent: "old-agent",
			expectedDeleteEvent: true,
			expectedAddAgent:    "",
			shouldTrackApp:      false,
		},
		{
			name:                    "autonomous resource - no action taken",
			destinationBasedMapping: true,
			namespaceMap:            map[string]types.AgentMode{"default": types.AgentModeAutonomous},
			oldApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "old-agent",
					},
				},
			},
			newApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
					Annotations: map[string]string{
						manager.SourceUIDAnnotation: "uid-123",
					},
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "new-agent",
					},
				},
			},
			expectedDeleteAgent: "",
			expectedDeleteEvent: false,
			expectedAddAgent:    "",
			shouldTrackApp:      false,
		},
		{
			name:                    "new agent has no cluster mapping - does not poison appToAgent",
			destinationBasedMapping: true,
			clusterMgr:              newTestClusterManager(t),
			oldApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "old-agent",
					},
				},
			},
			newApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "local-cluster",
					},
				},
			},
			expectedDeleteAgent: "old-agent",
			expectedDeleteEvent: true,
			expectedAddAgent:    "",
			shouldTrackApp:      false,
		},
		{
			name:                    "new agent has a live cluster mapping - tracks normally",
			destinationBasedMapping: true,
			clusterMgr:              newTestClusterManager(t),
			oldApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "old-agent",
					},
				},
			},
			newApp: &v1alpha1.Application{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-app",
					Namespace: "default",
				},
				Spec: v1alpha1.ApplicationSpec{
					Destination: v1alpha1.ApplicationDestination{
						Name: "new-agent",
					},
				},
			},
			expectedDeleteAgent: "old-agent",
			expectedDeleteEvent: true,
			expectedAddAgent:    "new-agent",
			shouldTrackApp:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.clusterMgr != nil && tt.expectedAddAgent != "" && tt.shouldTrackApp {
				require.NoError(t, tt.clusterMgr.MapCluster(tt.expectedAddAgent, &v1alpha1.Cluster{Name: tt.expectedAddAgent}))
			}

			s := &Server{
				ctx:                     context.Background(),
				queues:                  queue.NewSendRecvQueues(),
				events:                  event.NewEventSource("test"),
				resources:               resources.NewAgentResources(),
				appToAgent:              newConcurrentStringMap(),
				destinationBasedMapping: tt.destinationBasedMapping,
				namespaceMap:            tt.namespaceMap,
				clusterMgr:              tt.clusterMgr,
			}

			// Create queues for agents involved
			if tt.expectedDeleteAgent != "" {
				s.queues.Create(tt.expectedDeleteAgent)
				s.resources.Add(tt.expectedDeleteAgent, resources.NewResourceKeyFromApp(tt.oldApp))
				s.appToAgent.Set(tt.oldApp.QualifiedName(), tt.expectedDeleteAgent)
			}
			if tt.expectedAddAgent != "" {
				s.queues.Create(tt.expectedAddAgent)
			}

			logCtx := logrus.WithField("test", "handleAppAgentChange")

			// Execute the function under test
			s.handleAppAgentChange(context.Background(), tt.oldApp, tt.newApp, logCtx)

			// Verify delete event sent if expected
			if tt.expectedDeleteEvent && tt.expectedDeleteAgent != "" {
				q := s.queues.SendQ(tt.expectedDeleteAgent)
				require.NotNil(t, q)
				assert.Greater(t, q.Len(), 0, "Expected delete event in queue")

				if q.Len() > 0 {
					ev, shutdown := q.Get()
					require.False(t, shutdown)
					assert.Equal(t, event.Delete.String(), ev.Type())
					q.Done(ev)
				}
			}

			// Verify app tracking if expected
			if tt.shouldTrackApp && tt.expectedAddAgent != "" {
				trackedAgent := s.appToAgent.Get(tt.newApp.QualifiedName())
				assert.Equal(t, tt.expectedAddAgent, trackedAgent, "App should be tracked to new agent")
			}

			// Verify app not tracked if not expected
			if !tt.shouldTrackApp {
				trackedAgent := s.appToAgent.Get(tt.newApp.QualifiedName())
				assert.Empty(t, trackedAgent, "App should not be tracked")
			}

			// Verify resources added/removed
			if tt.expectedDeleteAgent != "" {
				resourceKey := resources.NewResourceKeyFromApp(tt.oldApp)
				assert.NotContainsf(t, s.resources.Get(tt.expectedDeleteAgent).GetAll(), resourceKey, "Resource should be removed from old agent")
			}

			if tt.expectedAddAgent != "" {
				resourceKey := resources.NewResourceKeyFromApp(tt.newApp)
				assert.Containsf(t, s.resources.Get(tt.expectedAddAgent).GetAll(), resourceKey, "Resource should be added to new agent")
			}
		})
	}
}

func TestServer_newGPGKeyCallback(t *testing.T) {
	tests := []struct {
		name           string
		cm             *corev1.ConfigMap
		namespaceMap   map[string]types.AgentMode
		expectEvents   bool
		expectedAgents []string
	}{
		{
			name: "successful GPG key creation with single managed agent",
			cm: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "argocd-gpg-keys-cm",
					Namespace: "argocd",
					UID:       "gpg-uid-123",
				},
				Data: map[string]string{
					"my-key": "-----BEGIN PGP PUBLIC KEY BLOCK-----\n...",
				},
			},
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeManaged,
				"agent2": types.AgentModeAutonomous,
			},
			expectEvents:   true,
			expectedAgents: []string{"agent1"},
		},
		{
			name: "GPG key creation with multiple managed agents",
			cm: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "argocd-gpg-keys-cm",
					Namespace: "argocd",
					UID:       "gpg-uid-456",
				},
				Data: map[string]string{
					"key1": "-----BEGIN PGP PUBLIC KEY BLOCK-----\nkey1...",
					"key2": "-----BEGIN PGP PUBLIC KEY BLOCK-----\nkey2...",
				},
			},
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeManaged,
				"agent2": types.AgentModeManaged,
				"agent3": types.AgentModeAutonomous,
			},
			expectEvents:   true,
			expectedAgents: []string{"agent1", "agent2"},
		},
		{
			name: "GPG key creation with no managed agents",
			cm: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "argocd-gpg-keys-cm",
					Namespace: "argocd",
					UID:       "gpg-uid-789",
				},
			},
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeAutonomous,
			},
			expectEvents:   false,
			expectedAgents: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{
				ctx:          context.Background(),
				queues:       queue.NewSendRecvQueues(),
				events:       event.NewEventSource("test"),
				namespaceMap: tt.namespaceMap,
				resources:    resources.NewAgentResources(),
			}

			for agentName := range tt.namespaceMap {
				err := s.queues.Create(agentName)
				require.NoError(t, err)
			}

			s.newGPGKeyCallback(tt.cm)

			if tt.expectEvents {
				var eventsReceived []string
				for _, agentName := range tt.expectedAgents {
					q := s.queues.SendQ(agentName)
					require.NotNil(t, q)
					require.Equal(t, 1, q.Len())

					if q.Len() > 0 {
						ev, shutdown := q.Get()
						require.False(t, shutdown)
						require.NotNil(t, ev)

						assert.Equal(t, event.Create.String(), ev.Type())

						eventsReceived = append(eventsReceived, agentName)
						q.Done(ev)
					}
				}
				assert.ElementsMatch(t, tt.expectedAgents, eventsReceived)
			} else {
				for agentName := range tt.namespaceMap {
					q := s.queues.SendQ(agentName)
					require.NotNil(t, q)
					assert.Equal(t, 0, q.Len())
				}
			}
		})
	}
}

func TestServer_syncGPGKeyToManagedAgents(t *testing.T) {
	t.Run("sends create event to all managed agents", func(t *testing.T) {
		s := &Server{
			ctx:    context.Background(),
			queues: queue.NewSendRecvQueues(),
			events: event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeManaged,
				"agent2": types.AgentModeManaged,
				"agent3": types.AgentModeAutonomous,
			},
			resources: resources.NewAgentResources(),
		}

		s.queues.Create("agent1")
		s.queues.Create("agent2")
		s.queues.Create("agent3")

		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "argocd-gpg-keys-cm",
				Namespace: "argocd",
			},
		}

		logCtx := logrus.WithField("test", "syncGPGKeyToManagedAgents")
		s.syncGPGKeyToManagedAgents(context.Background(), cm, event.Create, logCtx)

		assert.Equal(t, 1, s.queues.SendQ("agent1").Len())
		assert.Equal(t, 1, s.queues.SendQ("agent2").Len())
		assert.Equal(t, 0, s.queues.SendQ("agent3").Len())
	})

	t.Run("sends delete event and removes resources", func(t *testing.T) {
		s := &Server{
			ctx:    context.Background(),
			queues: queue.NewSendRecvQueues(),
			events: event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeManaged,
			},
			resources: resources.NewAgentResources(),
		}

		s.queues.Create("agent1")

		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "argocd-gpg-keys-cm",
				Namespace: "argocd",
			},
		}

		s.resources.Add("agent1", resources.NewResourceKeyFromGPGKey(cm))
		assert.Equal(t, 1, len(s.resources.GetAllResources("agent1")))

		logCtx := logrus.WithField("test", "syncGPGKeyToManagedAgents")
		s.syncGPGKeyToManagedAgents(context.Background(), cm, event.Delete, logCtx)

		assert.Equal(t, 1, s.queues.SendQ("agent1").Len())

		ev, shutdown := s.queues.SendQ("agent1").Get()
		require.False(t, shutdown)
		assert.Equal(t, event.Delete.String(), ev.Type())
		s.queues.SendQ("agent1").Done(ev)

		assert.Equal(t, 0, len(s.resources.GetAllResources("agent1")))
	})

	t.Run("sends update event and adds resources", func(t *testing.T) {
		s := &Server{
			ctx:    context.Background(),
			queues: queue.NewSendRecvQueues(),
			events: event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeManaged,
			},
			resources: resources.NewAgentResources(),
		}

		s.queues.Create("agent1")

		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "argocd-gpg-keys-cm",
				Namespace: "argocd",
			},
		}

		logCtx := logrus.WithField("test", "syncGPGKeyToManagedAgents")
		s.syncGPGKeyToManagedAgents(context.Background(), cm, event.SpecUpdate, logCtx)

		assert.Equal(t, 1, s.queues.SendQ("agent1").Len())

		ev, shutdown := s.queues.SendQ("agent1").Get()
		require.False(t, shutdown)
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
		s.queues.SendQ("agent1").Done(ev)

		assert.Equal(t, 1, len(s.resources.GetAllResources("agent1")))
	})
}

func TestServer_deleteGPGKeyCallback(t *testing.T) {
	t.Run("sends delete event to managed agents", func(t *testing.T) {
		s := &Server{
			ctx:    context.Background(),
			queues: queue.NewSendRecvQueues(),
			events: event.NewEventSource("test"),
			namespaceMap: map[string]types.AgentMode{
				"agent1": types.AgentModeManaged,
				"agent2": types.AgentModeAutonomous,
			},
			resources: resources.NewAgentResources(),
		}

		s.queues.Create("agent1")
		s.queues.Create("agent2")

		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "argocd-gpg-keys-cm",
				Namespace: "argocd",
			},
		}

		s.resources.Add("agent1", resources.NewResourceKeyFromGPGKey(cm))

		s.deleteGPGKeyCallback(cm)

		assert.Equal(t, 1, s.queues.SendQ("agent1").Len())
		assert.Equal(t, 0, s.queues.SendQ("agent2").Len())

		ev, shutdown := s.queues.SendQ("agent1").Get()
		require.False(t, shutdown)
		assert.Equal(t, event.Delete.String(), ev.Type())
		s.queues.SendQ("agent1").Done(ev)
	})
}

func drainQueue(t *testing.T, q workqueue.TypedRateLimitingInterface[*cloudevents.Event]) {
	for q.Len() > 0 {
		ev, shutdown := q.Get()
		if shutdown {
			break
		}
		q.Done(ev)
	}
}

func newServerWithHA(t *testing.T) (*Server, *HAComponents) {
	t.Helper()
	ctx := context.Background()

	mockRepoBackend := &mocks.Repository{}
	mockRepoBackend.On("Create", mock.Anything, mock.AnythingOfType("*v1.Secret")).Return(&corev1.Secret{}, nil).Maybe()

	mockProjectBackend := &mocks.AppProject{}
	projectManager, err := appproject.NewAppProjectManager(mockProjectBackend, "argocd")
	require.NoError(t, err)

	repoManager := repository.NewManager(mockRepoBackend, "argocd", false)

	s := &Server{
		ctx:            ctx,
		queues:         queue.NewSendRecvQueues(),
		events:         event.NewEventSource("test"),
		namespaceMap:   map[string]types.AgentMode{"agent1": types.AgentModeManaged},
		projectManager: projectManager,
		repoManager:    repoManager,
		resources:      resources.NewAgentResources(),
		repoToAgents:   NewMapToSet(),
		projectToRepos: NewMapToSet(),
	}
	require.NoError(t, s.queues.Create("agent1"))

	components, err := NewHAComponents(ctx, s)
	require.NoError(t, err)
	require.NoError(t, components.Controller.Start())

	s.ha = components

	return s, components
}

func TestServer_newRepositoryCallback_ForwardsToHA(t *testing.T) {
	mockProjectBackend := &mocks.AppProject{}
	project := &v1alpha1.AppProject{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "argocd"},
		Spec: v1alpha1.AppProjectSpec{
			Destinations:     []v1alpha1.ApplicationDestination{{Name: "agent1"}},
			SourceNamespaces: []string{"agent1"},
		},
	}
	mockProjectBackend.On("Get", mock.Anything, "default", "argocd").Return(project, nil)

	mockRepoBackend := &mocks.Repository{}
	mockRepoBackend.On("Create", mock.Anything, mock.AnythingOfType("*v1.Secret")).Return(&corev1.Secret{}, nil).Maybe()

	projectManager, err := appproject.NewAppProjectManager(mockProjectBackend, "argocd")
	require.NoError(t, err)

	repoManager := repository.NewManager(mockRepoBackend, "argocd", false)

	ctx := context.Background()
	s := &Server{
		ctx:            ctx,
		queues:         queue.NewSendRecvQueues(),
		events:         event.NewEventSource("test"),
		namespaceMap:   map[string]types.AgentMode{"agent1": types.AgentModeManaged},
		projectManager: projectManager,
		repoManager:    repoManager,
		resources:      resources.NewAgentResources(),
		repoToAgents:   NewMapToSet(),
		projectToRepos: NewMapToSet(),
	}
	require.NoError(t, s.queues.Create("agent1"))

	components, err := NewHAComponents(ctx, s)
	require.NoError(t, err)
	require.NoError(t, components.Controller.Start())
	s.ha = components

	before := components.ReplicationForwarder.CurrentSequenceNum()

	repo := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "fwd-repo", Namespace: "argocd", UID: "uid-fwd"},
		Data:       map[string][]byte{"project": []byte("default"), "url": []byte("https://github.com/example/repo.git")},
	}
	s.newRepositoryCallback(repo)

	after := components.ReplicationForwarder.CurrentSequenceNum()
	assert.Greater(t, after, before, "forwarding should increment sequence number")
}

func TestServer_deleteRepositoryCallback_ForwardsToHA(t *testing.T) {
	mockProjectBackend := &mocks.AppProject{}
	project := &v1alpha1.AppProject{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "argocd"},
		Spec: v1alpha1.AppProjectSpec{
			Destinations:     []v1alpha1.ApplicationDestination{{Name: "agent1"}},
			SourceNamespaces: []string{"agent1"},
		},
	}
	mockProjectBackend.On("Get", mock.Anything, "default", "argocd").Return(project, nil)

	mockRepoBackend := &mocks.Repository{}

	projectManager, err := appproject.NewAppProjectManager(mockProjectBackend, "argocd")
	require.NoError(t, err)

	repoManager := repository.NewManager(mockRepoBackend, "argocd", false)

	ctx := context.Background()
	s := &Server{
		ctx:            ctx,
		queues:         queue.NewSendRecvQueues(),
		events:         event.NewEventSource("test"),
		namespaceMap:   map[string]types.AgentMode{"agent1": types.AgentModeManaged},
		projectManager: projectManager,
		repoManager:    repoManager,
		resources:      resources.NewAgentResources(),
		repoToAgents:   NewMapToSet(),
		projectToRepos: NewMapToSet(),
	}
	require.NoError(t, s.queues.Create("agent1"))

	components, err := NewHAComponents(ctx, s)
	require.NoError(t, err)
	require.NoError(t, components.Controller.Start())
	s.ha = components

	repo := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "del-fwd-repo", Namespace: "argocd", UID: "uid-del"},
		Data:       map[string][]byte{"project": []byte("default"), "url": []byte("https://github.com/example/repo.git")},
	}
	s.repoToAgents.Add(repo.Name, "agent1")
	s.projectToRepos.Add("default", repo.Name)

	before := components.ReplicationForwarder.CurrentSequenceNum()

	s.deleteRepositoryCallback(repo)

	after := components.ReplicationForwarder.CurrentSequenceNum()
	assert.Greater(t, after, before, "forwarding should increment sequence number")
}

func TestServer_deleteAppProjectCallback_SyncsRepositories(t *testing.T) {
	t.Run("deleting project sends repo delete events to agents", func(t *testing.T) {
		repoSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "test-repo", Namespace: "argocd"},
			Data:       map[string][]byte{"project": []byte("test-project"), "url": []byte("https://example.com/repo.git")},
		}

		mockProjectBackend := &mocks.AppProject{}
		mockProjectBackend.On("Get", mock.Anything, "test-project", "argocd").
			Return(nil, errors.NewNotFound(schema.GroupResource{}, "test-project"))

		projectManager, err := appproject.NewAppProjectManager(mockProjectBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:            context.Background(),
			queues:         queue.NewSendRecvQueues(),
			events:         event.NewEventSource("test"),
			namespaceMap:   map[string]types.AgentMode{"agent1": types.AgentModeManaged},
			projectManager: projectManager,
			resources:      resources.NewAgentResources(),
			repoToAgents:   NewMapToSet(),
			projectToRepos: NewMapToSet(),
			kubeClient:     &kube.KubernetesClient{Clientset: kubefake.NewSimpleClientset(repoSecret)},
		}

		require.NoError(t, s.queues.Create("agent1"))
		s.repoToAgents.Add("test-repo", "agent1")
		s.projectToRepos.Add("test-project", "test-repo")

		appProject := &v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: "test-project", Namespace: "argocd"},
			Spec: v1alpha1.AppProjectSpec{
				Destinations:     []v1alpha1.ApplicationDestination{{Name: "agent1"}},
				SourceNamespaces: []string{"agent1"},
			},
		}

		s.deleteAppProjectCallback(appProject)

		q := s.queues.SendQ("agent1")
		require.NotNil(t, q)

		var deleteCount, appProjectDeleteCount int
		for q.Len() > 0 {
			ev, shutdown := q.Get()
			require.False(t, shutdown)
			switch ev.DataSchema() {
			case "repository":
				assert.Equal(t, event.Delete.String(), ev.Type())
				deleteCount++
			case "appproject":
				appProjectDeleteCount++
			}
			q.Done(ev)
		}
		assert.Equal(t, 1, deleteCount, "Should have 1 repo delete event from syncRepositoriesForProject")
		assert.Equal(t, 1, appProjectDeleteCount, "Should have 1 appproject delete event")

		assert.Empty(t, s.repoToAgents.Get("test-repo"), "Repo-to-agents mapping should be cleaned up")

		mockProjectBackend.AssertExpectations(t)
	})

	t.Run("deleting project with multiple repos and agents", func(t *testing.T) {
		repo1 := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "repo-1", Namespace: "argocd"},
			Data:       map[string][]byte{"project": []byte("multi-project"), "url": []byte("https://example.com/repo1.git")},
		}
		repo2 := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "repo-2", Namespace: "argocd"},
			Data:       map[string][]byte{"project": []byte("multi-project"), "url": []byte("https://example.com/repo2.git")},
		}

		mockProjectBackend := &mocks.AppProject{}
		mockProjectBackend.On("Get", mock.Anything, "multi-project", "argocd").
			Return(nil, errors.NewNotFound(schema.GroupResource{}, "multi-project"))

		projectManager, err := appproject.NewAppProjectManager(mockProjectBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:            context.Background(),
			queues:         queue.NewSendRecvQueues(),
			events:         event.NewEventSource("test"),
			namespaceMap:   map[string]types.AgentMode{"agent1": types.AgentModeManaged, "agent2": types.AgentModeManaged},
			projectManager: projectManager,
			resources:      resources.NewAgentResources(),
			repoToAgents:   NewMapToSet(),
			projectToRepos: NewMapToSet(),
			kubeClient:     &kube.KubernetesClient{Clientset: kubefake.NewSimpleClientset(repo1, repo2)},
		}

		require.NoError(t, s.queues.Create("agent1"))
		require.NoError(t, s.queues.Create("agent2"))

		s.repoToAgents.Add("repo-1", "agent1")
		s.repoToAgents.Add("repo-1", "agent2")
		s.repoToAgents.Add("repo-2", "agent1")
		s.projectToRepos.Add("multi-project", "repo-1")
		s.projectToRepos.Add("multi-project", "repo-2")

		appProject := &v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: "multi-project", Namespace: "argocd"},
			Spec: v1alpha1.AppProjectSpec{
				Destinations:     []v1alpha1.ApplicationDestination{{Name: "agent*"}},
				SourceNamespaces: []string{"agent1", "agent2"},
			},
		}

		s.deleteAppProjectCallback(appProject)

		repoDeleteEvents := map[string]int{}
		for _, agentName := range []string{"agent1", "agent2"} {
			q := s.queues.SendQ(agentName)
			for q.Len() > 0 {
				ev, _ := q.Get()
				if ev.DataSchema() == "repository" && ev.Type() == event.Delete.String() {
					repoDeleteEvents[agentName]++
				}
				q.Done(ev)
			}
		}
		assert.Equal(t, 2, repoDeleteEvents["agent1"], "agent1 should get delete events for both repos")
		assert.Equal(t, 1, repoDeleteEvents["agent2"], "agent2 should get delete event for repo-1")

		assert.Empty(t, s.repoToAgents.Get("repo-1"))
		assert.Empty(t, s.repoToAgents.Get("repo-2"))
	})

	t.Run("deleting project with missing repo secret logs error and continues", func(t *testing.T) {
		existingRepo := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "existing-repo", Namespace: "argocd"},
			Data:       map[string][]byte{"project": []byte("test-project"), "url": []byte("https://example.com/repo.git")},
		}

		mockProjectBackend := &mocks.AppProject{}
		mockProjectBackend.On("Get", mock.Anything, "test-project", "argocd").
			Return(nil, errors.NewNotFound(schema.GroupResource{}, "test-project"))

		projectManager, err := appproject.NewAppProjectManager(mockProjectBackend, "argocd")
		require.NoError(t, err)

		// Only "existing-repo" is in the fake client; "deleted-repo" is not
		s := &Server{
			ctx:            context.Background(),
			queues:         queue.NewSendRecvQueues(),
			events:         event.NewEventSource("test"),
			namespaceMap:   map[string]types.AgentMode{"agent1": types.AgentModeManaged},
			projectManager: projectManager,
			resources:      resources.NewAgentResources(),
			repoToAgents:   NewMapToSet(),
			projectToRepos: NewMapToSet(),
			kubeClient:     &kube.KubernetesClient{Clientset: kubefake.NewSimpleClientset(existingRepo)},
		}

		require.NoError(t, s.queues.Create("agent1"))

		// Stale mapping entry: "deleted-repo" no longer exists in the cluster
		s.repoToAgents.Add("deleted-repo", "agent1")
		s.repoToAgents.Add("existing-repo", "agent1")
		s.projectToRepos.Add("test-project", "deleted-repo")
		s.projectToRepos.Add("test-project", "existing-repo")

		appProject := &v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: "test-project", Namespace: "argocd"},
			Spec: v1alpha1.AppProjectSpec{
				Destinations:     []v1alpha1.ApplicationDestination{{Name: "agent1"}},
				SourceNamespaces: []string{"agent1"},
			},
		}

		s.deleteAppProjectCallback(appProject)

		q := s.queues.SendQ("agent1")
		var repoDeleteCount int
		for q.Len() > 0 {
			ev, _ := q.Get()
			if ev.DataSchema() == "repository" && ev.Type() == event.Delete.String() {
				repoDeleteCount++
			}
			q.Done(ev)
		}
		assert.Equal(t, 1, repoDeleteCount, "Should still process existing-repo even when deleted-repo is missing")
		assert.Empty(t, s.repoToAgents.Get("existing-repo"), "Existing repo mapping should be cleaned up")
		assert.Equal(t, map[string]bool{"agent1": true}, s.repoToAgents.Get("deleted-repo"),
			"Stale mapping for missing repo should remain since it was never processed")
	})

	t.Run("deleting project with no repos in mapping is a no-op for repos", func(t *testing.T) {
		mockProjectBackend := &mocks.AppProject{}
		projectManager, err := appproject.NewAppProjectManager(mockProjectBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:            context.Background(),
			queues:         queue.NewSendRecvQueues(),
			events:         event.NewEventSource("test"),
			namespaceMap:   map[string]types.AgentMode{"agent1": types.AgentModeManaged},
			projectManager: projectManager,
			resources:      resources.NewAgentResources(),
			repoToAgents:   NewMapToSet(),
			projectToRepos: NewMapToSet(),
			kubeClient:     &kube.KubernetesClient{Clientset: kubefake.NewSimpleClientset()},
		}

		require.NoError(t, s.queues.Create("agent1"))

		appProject := &v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: "empty-project", Namespace: "argocd"},
			Spec: v1alpha1.AppProjectSpec{
				Destinations:     []v1alpha1.ApplicationDestination{{Name: "agent1"}},
				SourceNamespaces: []string{"agent1"},
			},
		}

		s.deleteAppProjectCallback(appProject)

		q := s.queues.SendQ("agent1")
		var repoDeleteCount int
		for q.Len() > 0 {
			ev, _ := q.Get()
			if ev.DataSchema() == "repository" {
				repoDeleteCount++
			}
			q.Done(ev)
		}
		assert.Equal(t, 0, repoDeleteCount, "No repo events when project has no repos")
	})
}

func TestServer_updateAppProjectCallback_SyncsRepositories(t *testing.T) {
	t.Run("updating project rules reconciles repos to agents", func(t *testing.T) {
		repoSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "test-repo", Namespace: "argocd"},
			Data:       map[string][]byte{"project": []byte("test-project"), "url": []byte("https://example.com/repo.git")},
		}

		// After update, the project only includes agent1
		updatedProject := &v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: "test-project", Namespace: "argocd"},
			Spec: v1alpha1.AppProjectSpec{
				Destinations:     []v1alpha1.ApplicationDestination{{Name: "agent1"}},
				SourceNamespaces: []string{"agent1"},
			},
		}
		mockProjectBackend := &mocks.AppProject{}
		mockProjectBackend.On("Get", mock.Anything, "test-project", "argocd").Return(updatedProject, nil)

		projectManager, err := appproject.NewAppProjectManager(mockProjectBackend, "argocd")
		require.NoError(t, err)

		s := &Server{
			ctx:            context.Background(),
			queues:         queue.NewSendRecvQueues(),
			events:         event.NewEventSource("test"),
			namespaceMap:   map[string]types.AgentMode{"agent1": types.AgentModeManaged, "agent2": types.AgentModeManaged},
			projectManager: projectManager,
			resources:      resources.NewAgentResources(),
			repoToAgents:   NewMapToSet(),
			projectToRepos: NewMapToSet(),
			kubeClient:     &kube.KubernetesClient{Clientset: kubefake.NewSimpleClientset(repoSecret)},
		}

		require.NoError(t, s.queues.Create("agent1"))
		require.NoError(t, s.queues.Create("agent2"))

		// Before update: repo was on both agents
		s.repoToAgents.Add("test-repo", "agent1")
		s.repoToAgents.Add("test-repo", "agent2")
		s.projectToRepos.Add("test-project", "test-repo")

		oldProject := &v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: "test-project", Namespace: "argocd"},
			Spec: v1alpha1.AppProjectSpec{
				Destinations:     []v1alpha1.ApplicationDestination{{Name: "agent*"}},
				SourceNamespaces: []string{"agent1", "agent2"},
			},
		}

		s.updateAppProjectCallback(oldProject, updatedProject)

		// agent2 should receive a repo delete event from syncRepositoriesForProject
		q2 := s.queues.SendQ("agent2")
		var agent2RepoDeletes int
		for q2.Len() > 0 {
			ev, _ := q2.Get()
			if ev.DataSchema() == "repository" && ev.Type() == event.Delete.String() {
				agent2RepoDeletes++
			}
			q2.Done(ev)
		}
		assert.Equal(t, 1, agent2RepoDeletes, "agent2 should get a repo delete event after losing project access")

		// agent1 should receive a repo update event from syncRepositoriesForProject
		q1 := s.queues.SendQ("agent1")
		var agent1RepoUpdates int
		for q1.Len() > 0 {
			ev, _ := q1.Get()
			if ev.DataSchema() == "repository" && ev.Type() == event.SpecUpdate.String() {
				agent1RepoUpdates++
			}
			q1.Done(ev)
		}
		assert.Equal(t, 1, agent1RepoUpdates, "agent1 should get a repo update event to stay in sync")

		assert.False(t, s.repoToAgents.Get("test-repo")["agent2"], "agent2 should be removed from repo mapping")
		assert.True(t, s.repoToAgents.Get("test-repo")["agent1"], "agent1 should remain in repo mapping")
	})
}

func TestServer_syncRepositoriesForProject(t *testing.T) {
	t.Run("non-existent project should not panic", func(t *testing.T) {
		s := &Server{
			ctx:            context.Background(),
			queues:         queue.NewSendRecvQueues(),
			events:         event.NewEventSource("test"),
			repoToAgents:   NewMapToSet(),
			projectToRepos: NewMapToSet(),
			kubeClient:     &kube.KubernetesClient{Clientset: kubefake.NewSimpleClientset()},
		}

		require.NoError(t, s.queues.Create("agent1"))
		logCtx := logrus.WithField("test", "syncRepositoriesForProject")

		// Should not panic
		s.syncRepositoriesForProject(context.Background(), "nonexistent-project", "argocd", logCtx)

		q := s.queues.SendQ("agent1")
		assert.Equal(t, 0, q.Len())
	})
}

func TestServer_syncRepositoryUpdatesToAgents_ForwardsToHA(t *testing.T) {
	mockProjectBackend := &mocks.AppProject{}
	project := &v1alpha1.AppProject{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "argocd"},
		Spec: v1alpha1.AppProjectSpec{
			Destinations:     []v1alpha1.ApplicationDestination{{Name: "agent1"}},
			SourceNamespaces: []string{"agent1"},
		},
	}
	mockProjectBackend.On("Get", mock.Anything, "default", "argocd").Return(project, nil).Maybe()

	mockRepoBackend := &mocks.Repository{}

	projectManager, err := appproject.NewAppProjectManager(mockProjectBackend, "argocd")
	require.NoError(t, err)

	repoManager := repository.NewManager(mockRepoBackend, "argocd", false)

	ctx := context.Background()
	s := &Server{
		ctx:            ctx,
		queues:         queue.NewSendRecvQueues(),
		events:         event.NewEventSource("test"),
		namespaceMap:   map[string]types.AgentMode{"agent1": types.AgentModeManaged},
		projectManager: projectManager,
		repoManager:    repoManager,
		resources:      resources.NewAgentResources(),
		repoToAgents:   NewMapToSet(),
		projectToRepos: NewMapToSet(),
	}
	require.NoError(t, s.queues.Create("agent1"))

	components, err := NewHAComponents(ctx, s)
	require.NoError(t, err)
	require.NoError(t, components.Controller.Start())
	s.ha = components

	s.repoToAgents.Add("sync-repo", "agent1")

	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sync-repo", Namespace: "argocd"},
		Data:       map[string][]byte{"project": []byte("default"), "url": []byte("https://github.com/example/old.git")},
	}
	newSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sync-repo", Namespace: "argocd"},
		Data:       map[string][]byte{"project": []byte("default"), "url": []byte("https://github.com/example/new.git")},
	}

	before := components.ReplicationForwarder.CurrentSequenceNum()

	logCtx := logrus.WithField("test", "syncRepositoryUpdatesToAgents_ForwardsToHA")
	s.syncRepositoryUpdatesToAgents(ctx, oldSecret, newSecret, logCtx)

	after := components.ReplicationForwarder.CurrentSequenceNum()
	assert.Greater(t, after, before, "forwarding should increment sequence number")

	_ = replication.DirectionOutbound
}

// TestAppProjectDeleteRace_RevertExcludesMarkExpected is the regression test for
// issue #1112. Rather than trying to hit the interleaving by chance, it asserts
// the property that makes it unreachable: while the callback is inside its
// check-and-recreate section, the real queue-processor path cannot mark the
// deletion as expected.
func TestAppProjectDeleteRace_RevertExcludesMarkExpected(t *testing.T) {
	const (
		agentName   = "agent-autonomous"
		ns          = "argocd"
		rawName     = "sample"
		projectName = "agent-autonomous-sample"
		sourceUID   = "source-uid-1112"
	)

	createEntered := make(chan struct{})
	releaseCreate := make(chan struct{})

	mockProjBackend := &mocks.AppProject{}
	mockProjBackend.On("Delete", mock.Anything, projectName, ns, mock.Anything).Return(nil)
	// Block inside Create so the callback is suspended mid-decision: it has
	// already observed "no expected deletion" and is about to recreate.
	mockProjBackend.On("Create", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			close(createEntered)
			<-releaseCreate
		}).
		Return(&v1alpha1.AppProject{
			ObjectMeta: metav1.ObjectMeta{Name: projectName, Namespace: ns},
		}, nil)

	projectManager, err := appproject.NewAppProjectManager(mockProjBackend, ns)
	require.NoError(t, err)

	s := &Server{
		ctx:            context.Background(),
		namespace:      ns,
		options:        &ServerOptions{},
		queues:         queue.NewSendRecvQueues(),
		events:         event.NewEventSource("test"),
		resources:      resources.NewAgentResources(),
		projectManager: projectManager,
		sourceCache:    cache.NewSourceCache(),
		deletions:      manager.NewDeletionTracker(),
		namespaceMap: map[string]types.AgentMode{
			agentName: types.AgentModeAutonomous,
		},
	}
	require.NoError(t, s.queues.Create(agentName))

	outbound := &v1alpha1.AppProject{
		ObjectMeta: metav1.ObjectMeta{
			Name:        projectName,
			Namespace:   ns,
			UID:         "principal-uid",
			Annotations: map[string]string{manager.SourceUIDAnnotation: sourceUID},
		},
		Spec: v1alpha1.AppProjectSpec{SourceNamespaces: []string{agentName}},
	}
	require.True(t, s.isAppProjectFromAutonomousAgent(outbound),
		"test fixture must be recognised as coming from an autonomous agent")

	// The informer thread: observes the user's deletion and starts reverting it.
	callbackDone := make(chan struct{})
	go func() {
		defer close(callbackDone)
		s.deleteAppProjectCallback(outbound)
	}()

	select {
	case <-createEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the revert to reach Create")
	}

	// The queue processor: the agent's own deletion of the same project arrives
	// while the revert above is still in flight. This drives the real
	// processAppProjectEvent rather than inlining the lock, so removing the lock
	// from either path fails this test.
	incoming := &v1alpha1.AppProject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rawName,
			Namespace: agentName,
			UID:       sourceUID,
		},
	}
	ev := cloudevents.NewEvent()
	ev.SetDataSchema("appproject")
	ev.SetType(event.Delete.String())
	require.NoError(t, ev.SetData(cloudevents.ApplicationJSON, incoming))

	processed := make(chan error, 1)
	go func() {
		processed <- s.processAppProjectEvent(context.Background(), agentName, &ev)
	}()

	// This is the invariant. Without the lock the mark lands here, the revert's
	// Create completes afterwards, and the project is orphaned.
	select {
	case <-processed:
		t.Fatal("queue processor marked the deletion while the revert was mid-decision: " +
			"the two paths are not mutually exclusive and the resource can be orphaned")
	case <-time.After(200 * time.Millisecond):
	}

	close(releaseCreate)

	select {
	case err := <-processed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("queue processor never acquired the lock after the revert finished")
	}
	<-callbackDone

	// The mark the processor took must have been consumed by nothing else, and
	// the project must actually have been deleted on the backend.
	mockProjBackend.AssertExpectations(t)
}
