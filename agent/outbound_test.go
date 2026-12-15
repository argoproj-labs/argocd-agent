package agent

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/argoproj-labs/argocd-agent/internal/argocd/cluster"
	backend_mocks "github.com/argoproj-labs/argocd-agent/internal/backend/mocks"
	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/manager/repository"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/pkg/client"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj-labs/argocd-agent/test/fake/kube"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	cacheutil "github.com/argoproj/argo-cd/v3/util/cache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

func Test_addAppCreationToQueue(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	t.Run("Add some application in autonomous mode", func(t *testing.T) {
		app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "agent"}}
		a.addAppCreationToQueue(app)
		defer a.appManager.ClearManaged()

		// Should have an event in queue
		require.Equal(t, 1, a.queues.SendQ(defaultQueueName).Len())
		ev, _ := a.queues.SendQ(defaultQueueName).Get()
		assert.NotNil(t, ev)
		// Queue should be empty after get
		assert.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())

		// App should be managed by now
		assert.True(t, a.appManager.IsManaged("agent/guestbook"))
	})

	t.Run("Add some application in managed mode", func(t *testing.T) {
		app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "agent"}}
		a.mode = types.AgentModeManaged
		defer func() {
			a.mode = types.AgentModeAutonomous
			a.appManager.ClearManaged()
		}()
		a.addAppCreationToQueue(app)

		// Should not have an event in queue
		require.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())

		// App should be managed by now
		assert.True(t, a.appManager.IsManaged("agent/guestbook"))
	})

	t.Run("Add some application that is already managed", func(t *testing.T) {
		a.appManager.Manage("agent/guestbook")
		defer a.appManager.ClearManaged()
		app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "agent"}}
		a.addAppCreationToQueue(app)

		// Should have an update event in queue (creation for already-managed app is forwarded as update)
		items := a.queues.SendQ(defaultQueueName).Len()
		assert.Equal(t, 1, items)
		ev, _ := a.queues.SendQ(defaultQueueName).Get()
		assert.NotNil(t, ev)
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())

		// App should be managed by now
		assert.True(t, a.appManager.IsManaged("agent/guestbook"))
	})

	t.Run("Use the default queue irrespective of the Client ID", func(t *testing.T) {
		defer a.appManager.ClearManaged()
		a.remote.SetClientID("notexisting")
		app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "testapp", Namespace: "agent"}}
		a.addAppCreationToQueue(app)

		// Should have an event in queue
		items := a.queues.SendQ(defaultQueueName).Len()
		assert.Equal(t, 1, items)

		// App should be managed by now
		assert.True(t, a.appManager.IsManaged("agent/testapp"))
	})
}

func Test_addAppUpdateToQueue(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	t.Run("Update event for autonomous agent", func(t *testing.T) {
		app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "agent"}}
		// App must be already managed for event to be generated
		_ = a.appManager.Manage("agent/guestbook")
		a.mode = types.AgentModeAutonomous
		a.addAppUpdateToQueue(app, app)
		defer a.appManager.Unmanage("agent/guestbook")

		ev, _ := a.queues.SendQ(defaultQueueName).Get()
		require.NotNil(t, ev)
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
	})

	t.Run("Update event for managed agent", func(t *testing.T) {
		app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "agent", Annotations: map[string]string{
			manager.SourceUIDAnnotation: "sourceuid",
		}}}
		// App must be already managed for event to be generated
		_ = a.appManager.Manage("agent/guestbook")
		a.mode = types.AgentModeManaged
		a.addAppUpdateToQueue(app, app)
		defer a.appManager.Unmanage("agent/guestbook")

		ev, _ := a.queues.SendQ(defaultQueueName).Get()
		require.NotNil(t, ev)
		assert.Equal(t, event.StatusUpdate.String(), ev.Type())
	})

	t.Run("Update event for unmanaged application", func(t *testing.T) {
		app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "agent"}}
		a.addAppUpdateToQueue(app, app)
		defer a.appManager.Unmanage("agent/guestbook")
		require.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())
	})

	t.Run("Update event for managed agent where application has no source uid", func(t *testing.T) {
		app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "agent"}}
		_ = a.appManager.Manage("agent/guestbook")
		a.mode = types.AgentModeManaged
		a.addAppUpdateToQueue(app, app)
		defer a.appManager.Unmanage("agent/guestbook")
		require.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())
	})
}

func Test_addAppDeletionToQueue(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	t.Run("Deletion event for managed application on autonomous agent", func(t *testing.T) {
		app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "agent"}}
		// App must be already managed for event to be generated
		_ = a.appManager.Manage("agent/guestbook")
		a.addAppDeletionToQueue(app)
		ev, _ := a.queues.SendQ(defaultQueueName).Get()
		assert.Equal(t, event.Delete.String(), ev.Type())
		require.False(t, a.appManager.IsManaged("agent/guestbook"))
	})
	t.Run("Deletion event for managed application on managed agent", func(t *testing.T) {
		app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "agent"}}
		a.mode = types.AgentModeManaged
		defer func() {
			a.mode = types.AgentModeAutonomous
		}()
		// Delete events will be sent for managed applications on managed agent, whether or not the application is managed.
		_ = a.appManager.Manage("agent/guestbook")
		require.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())
		a.addAppDeletionToQueue(app)
		require.Equal(t, 1, a.queues.SendQ(defaultQueueName).Len())
		require.False(t, a.appManager.IsManaged("agent/guestbook"))
	})
	t.Run("Deletion event for unmanaged application", func(t *testing.T) {
		a, _ := newAgent(t)
		a.remote.SetClientID("agent")
		a.mode = types.AgentModeAutonomous

		app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{Name: "guestbook", Namespace: "agent"}}
		// App must be already managed for event to be generated
		a.addAppDeletionToQueue(app)
		items := a.queues.SendQ(defaultQueueName)
		assert.Equal(t, 0, items.Len())
		require.False(t, a.appManager.IsManaged("agent/guestbook"))
	})
	t.Run("Recreation of application from principal when deleted", func(t *testing.T) {
		// Create a fresh agent for this test
		testAgent, _ := newAgent(t)
		testAgent.remote.SetClientID("agent")
		testAgent.emitter = event.NewEventSource("principal")
		testAgent.mode = types.AgentModeManaged

		// Create an app with source UID annotation (from principal)
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "guestbook",
				Namespace: "agent",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation: "uid-123",
				},
			},
		}

		// App must be already managed for event to be generated
		_ = testAgent.appManager.Manage("agent/guestbook")
		defer testAgent.appManager.ClearManaged()

		// Don't mark the deletion as expected, so it should be recreated
		testAgent.addAppDeletionToQueue(app)

		// Should have recreated the app (no event in queue because recreation happened)
		assert.Equal(t, 0, testAgent.queues.SendQ(defaultQueueName).Len())

		// Verify the app is still managed (recreated)
		assert.True(t, testAgent.appManager.IsManaged("agent/guestbook"))
	})
	t.Run("No recreation when deletion is expected from principal", func(t *testing.T) {
		// Create a fresh agent for this test
		testAgent, _ := newAgent(t)
		testAgent.remote.SetClientID("agent")
		testAgent.emitter = event.NewEventSource("principal")
		testAgent.mode = types.AgentModeManaged

		// Create an app with source UID annotation (from principal)
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "guestbook",
				Namespace: "agent",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation: "uid-123",
				},
			},
		}

		// App must be already managed for event to be generated
		_ = testAgent.appManager.Manage("agent/guestbook")
		defer testAgent.appManager.ClearManaged()

		// Mark the deletion as expected
		testAgent.deletions.MarkExpected(k8stypes.UID("uid-123"))

		testAgent.addAppDeletionToQueue(app)

		// Should have sent delete event (not recreated)
		assert.Equal(t, 1, testAgent.queues.SendQ(defaultQueueName).Len())
		ev, _ := testAgent.queues.SendQ(defaultQueueName).Get()
		assert.Equal(t, event.Delete.String(), ev.Type())
	})
}

func Test_recreateTransform(t *testing.T) {
	t.Run("Ignore action does not modify the app", func(t *testing.T) {
		a, _ := newAgent(t)
		a.recreateAction = manager.RecreateActionIgnore

		app := &v1alpha1.Application{
			Status: v1alpha1.ApplicationStatus{
				OperationState: &v1alpha1.OperationState{
					Phase: "Succeeded",
				},
			},
		}

		logCtx := log().WithField("test", true)
		transform := a.recreateTransform(logCtx)
		transform(app)

		assert.NotNil(t, app.Status.OperationState)
		assert.Equal(t, "Succeeded", string(app.Status.OperationState.Phase))
		assert.Nil(t, app.Operation)
	})

	t.Run("ClearStatus action clears operationState", func(t *testing.T) {
		a, _ := newAgent(t)
		a.recreateAction = manager.RecreateActionClearStatus

		app := &v1alpha1.Application{
			Status: v1alpha1.ApplicationStatus{
				OperationState: &v1alpha1.OperationState{
					Phase: "Succeeded",
				},
			},
		}

		logCtx := log().WithField("test", true)
		transform := a.recreateTransform(logCtx)
		transform(app)

		assert.Nil(t, app.Status.OperationState)
		assert.Nil(t, app.Operation)
	})

	t.Run("Resync action sets Operation.Sync on the app", func(t *testing.T) {
		a, _ := newAgent(t)
		a.recreateAction = manager.RecreateActionResync

		app := &v1alpha1.Application{
			Status: v1alpha1.ApplicationStatus{
				OperationState: &v1alpha1.OperationState{
					Phase: "Succeeded",
				},
			},
		}

		logCtx := log().WithField("test", true)
		transform := a.recreateTransform(logCtx)
		transform(app)

		require.NotNil(t, app.Operation)
		assert.NotNil(t, app.Operation.Sync)
		assert.NotNil(t, app.Status.OperationState)
	})
}

func Test_deleteNamespaceCallback(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")
	err := a.queues.Create("agent")
	require.NoError(t, err)

	t.Run("Delete queue with same name as namespace", func(t *testing.T) {
		ns := &corev1.Namespace{ObjectMeta: v1.ObjectMeta{Name: "agent"}}
		a.deleteNamespaceCallback(ns)
		require.False(t, a.queues.HasQueuePair("agent"))
		// Recreate queue so that following tests will work
		a.queues.Create("agent")
	})
	t.Run("Unrelated namespace deletion", func(t *testing.T) {
		ns := &corev1.Namespace{ObjectMeta: v1.ObjectMeta{Name: "argocd"}}
		a.deleteNamespaceCallback(ns)
		require.True(t, a.queues.HasQueuePair("agent"))
	})
}

func Test_addAppProjectCreationToQueue(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	t.Run("Add appProject in autonomous mode", func(t *testing.T) {
		appProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{Name: "test-project", Namespace: "agent"}}
		a.addAppProjectCreationToQueue(appProject)
		defer a.projectManager.ClearManaged()

		// Should have an event in queue
		require.Equal(t, 1, a.queues.SendQ(defaultQueueName).Len())
		ev, _ := a.queues.SendQ(defaultQueueName).Get()
		assert.NotNil(t, ev)
		assert.Equal(t, event.Create.String(), ev.Type())
		// Queue should be empty after get
		assert.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())

		// AppProject should be managed by now
		assert.True(t, a.projectManager.IsManaged("test-project"))
	})

	t.Run("Add appProject in managed mode", func(t *testing.T) {
		appProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{Name: "test-project", Namespace: "agent"}}
		a.mode = types.AgentModeManaged
		defer func() {
			a.mode = types.AgentModeAutonomous
			a.projectManager.ClearManaged()
		}()
		a.addAppProjectCreationToQueue(appProject)

		// Should not have an event in queue in managed mode
		require.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())

		// AppProject should be managed by now
		assert.True(t, a.projectManager.IsManaged("test-project"))
	})

	t.Run("Add appProject that is already managed", func(t *testing.T) {
		a.projectManager.Manage("test-project")
		defer a.projectManager.ClearManaged()
		appProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{Name: "test-project", Namespace: "agent"}}
		a.addAppProjectCreationToQueue(appProject)

		// Should not have an event in queue because it's already managed
		items := a.queues.SendQ(defaultQueueName).Len()
		assert.Equal(t, 0, items)

		// AppProject should still be managed
		assert.True(t, a.projectManager.IsManaged("test-project"))
	})

	t.Run("Use the default queue irrespective of the Client ID", func(t *testing.T) {
		defer a.projectManager.ClearManaged()
		a.remote.SetClientID("notexisting")
		appProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{Name: "test-project", Namespace: "agent"}}
		a.addAppProjectCreationToQueue(appProject)

		// Should have an event in queue
		items := a.queues.SendQ(defaultQueueName).Len()
		assert.Equal(t, 1, items)

		// AppProject should be managed by now
		assert.True(t, a.projectManager.IsManaged("test-project"))
	})
}

func Test_addAppProjectUpdateToQueue(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	t.Run("Update event for autonomous agent", func(t *testing.T) {
		appProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{Name: "test-project", Namespace: "agent"}}
		// AppProject must be already managed for event to be generated
		_ = a.projectManager.Manage("test-project")
		a.mode = types.AgentModeAutonomous
		a.addAppProjectUpdateToQueue(appProject, appProject)
		defer a.projectManager.Unmanage("test-project")

		ev, _ := a.queues.SendQ(defaultQueueName).Get()
		require.NotNil(t, ev)
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
	})

	t.Run("Update event for managed agent", func(t *testing.T) {
		appProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{Name: "test-project", Namespace: "agent"}}
		// AppProject must be already managed for event to be generated
		_ = a.projectManager.Manage("test-project")
		a.mode = types.AgentModeManaged
		a.addAppProjectUpdateToQueue(appProject, appProject)
		defer func() {
			a.mode = types.AgentModeAutonomous
			a.projectManager.Unmanage("test-project")
		}()

		// Should not have an event in queue in managed mode
		require.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())
	})

	t.Run("Update event for unmanaged appProject", func(t *testing.T) {
		appProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{Name: "test-project", Namespace: "agent"}}
		a.addAppProjectUpdateToQueue(appProject, appProject)

		// Should not have an event in queue for unmanaged appProject
		require.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())
	})

	t.Run("Ignore change for already seen resource version", func(t *testing.T) {
		appProject := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:            "test-project",
				Namespace:       "agent",
				ResourceVersion: "12345",
			},
		}
		// AppProject must be already managed for the change to be checked
		_ = a.projectManager.Manage("test-project")
		defer a.projectManager.Unmanage("test-project")

		// Mark this change as already seen
		a.projectManager.IgnoreChange("test-project", "12345")
		defer a.projectManager.ClearIgnored()

		a.addAppProjectUpdateToQueue(appProject, appProject)

		// Should not have an event in queue for ignored change
		require.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())
	})

	t.Run("Handle missing default queue gracefully", func(t *testing.T) {
		appProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{Name: "test-project", Namespace: "agent"}}
		// AppProject must be already managed for event to be generated
		_ = a.projectManager.Manage("test-project")
		defer a.projectManager.Unmanage("test-project")

		// Delete the default queue to simulate it being missing
		err := a.queues.Delete(defaultQueueName, true)
		require.NoError(t, err)

		a.addAppProjectUpdateToQueue(appProject, appProject)

		// Should not have an event in any queue since default queue is missing
		// Recreate the queue for other tests
		err = a.queues.Create(defaultQueueName)
		require.NoError(t, err)
	})
}

func Test_addAppProjectDeletionToQueue(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	t.Run("Deletion event for managed appProject on autonomous agent", func(t *testing.T) {
		appProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{Name: "test-project", Namespace: "agent"}}
		// AppProject must be already managed for proper cleanup
		_ = a.projectManager.Manage("test-project")
		a.addAppProjectDeletionToQueue(appProject)

		ev, _ := a.queues.SendQ(defaultQueueName).Get()
		assert.Equal(t, event.Delete.String(), ev.Type())
		require.False(t, a.projectManager.IsManaged("test-project"))
	})

	t.Run("Deletion event for managed appProject on managed agent", func(t *testing.T) {
		appProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{Name: "test-project", Namespace: "agent"}}
		a.mode = types.AgentModeManaged
		defer func() {
			a.mode = types.AgentModeAutonomous
		}()
		// AppProject must be already managed for proper cleanup
		_ = a.projectManager.Manage("test-project")
		a.addAppProjectDeletionToQueue(appProject)

		// Should not have an event in queue in managed mode
		require.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())
		// AppProject should still be managed
		require.True(t, a.projectManager.IsManaged("test-project"))
	})

	t.Run("Deletion event for unmanaged appProject", func(t *testing.T) {
		appProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{Name: "test-project", Namespace: "agent"}}
		// AppProject is not managed, but deletion should proceed anyways
		a.addAppProjectDeletionToQueue(appProject)

		ev, _ := a.queues.SendQ(defaultQueueName).Get()
		assert.Equal(t, event.Delete.String(), ev.Type())
		require.False(t, a.projectManager.IsManaged("test-project"))
	})
}

func Test_addClusterCacheInfoUpdateToQueue(t *testing.T) {
	miniRedis, err := miniredis.Run()
	require.NoError(t, err)
	require.NotNil(t, miniRedis)
	defer miniRedis.Close()

	kubec := kube.NewKubernetesFakeClientWithApps("argocd")
	remote, err := client.NewRemote("127.0.0.1", 8080)
	require.NoError(t, err)

	a, err := NewAgent(context.TODO(), kubec, "argocd", WithRemote(remote), WithRedisHost(miniRedis.Addr()), WithCacheRefreshInterval(10*time.Second), WithInformerSyncTimeout(10*time.Second))
	require.NoError(t, err)

	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	// First populate the cache with dummy data
	clusterMgr, err := cluster.NewManager(a.context, a.namespace, miniRedis.Addr(), "", cacheutil.RedisCompressionGZip, a.kubeClient.Clientset, nil)
	require.NoError(t, err)
	err = clusterMgr.MapCluster("test-agent", &v1alpha1.Cluster{
		Name:   "test-cluster",
		Server: "https://kubernetes.default.svc",
	})
	require.NoError(t, err)

	// Set dummy cluster cache stats
	clusterMgr.SetClusterCacheStats(&event.ClusterCacheInfo{
		ApplicationsCount: 5,
		APIsCount:         10,
		ResourcesCount:    100,
	}, "test-agent")

	// Should not have an event in queue
	require.Equal(t, 0, a.queues.SendQ(defaultQueueName).Len())

	// Add a cluster cache info update event to the queue
	a.addClusterCacheInfoUpdateToQueue()

	// Should have an event in queue
	require.Equal(t, 1, a.queues.SendQ(defaultQueueName).Len())
}

func Test_handleRepositoryCreation(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	t.Run("Skip repository event in autonomous mode", func(t *testing.T) {
		repo := &corev1.Secret{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-repo",
				Namespace: "argocd",
			},
		}

		// Set to autonomous mode
		a.mode = types.AgentModeAutonomous
		defer func() {
			a.mode = types.AgentModeManaged // Reset to default
		}()

		initialResourceCount := a.resources.Len()
		a.handleRepositoryCreation(repo)

		// Should not add to resources or manage
		assert.Equal(t, initialResourceCount, a.resources.Len())
		assert.False(t, a.repoManager.IsManaged("test-repo"))
	})

	t.Run("Skip already managed repository in managed mode", func(t *testing.T) {
		repo := &corev1.Secret{
			ObjectMeta: v1.ObjectMeta{
				Name:      "existing-repo",
				Namespace: "argocd",
			},
		}

		// Set to managed mode
		a.mode = types.AgentModeManaged

		// Pre-manage the repository
		err := a.repoManager.Manage("existing-repo")
		require.NoError(t, err)
		defer a.repoManager.ClearManaged()

		initialResourceCount := a.resources.Len()
		a.handleRepositoryCreation(repo)

		assert.Equal(t, initialResourceCount+1, a.resources.Len())
		assert.True(t, a.repoManager.IsManaged("existing-repo"))
	})

	t.Run("Successfully handle new repository in managed mode", func(t *testing.T) {
		repo := &corev1.Secret{
			ObjectMeta: v1.ObjectMeta{
				Name:      "new-repo",
				Namespace: "argocd",
			},
		}

		// Set to managed mode
		a.mode = types.AgentModeManaged
		defer a.repoManager.ClearManaged()

		initialResourceCount := a.resources.Len()
		a.handleRepositoryCreation(repo)

		// Should add to resources and manage
		assert.Equal(t, initialResourceCount+1, a.resources.Len())
		assert.True(t, a.repoManager.IsManaged("new-repo"))
	})
}

func Test_handleRepositoryUpdate(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	oldRepo := &corev1.Secret{
		ObjectMeta: v1.ObjectMeta{
			Name:            "test-repo",
			Namespace:       "argocd",
			ResourceVersion: "1",
		},
	}

	newRepo := &corev1.Secret{
		ObjectMeta: v1.ObjectMeta{
			Name:            "test-repo",
			Namespace:       "argocd",
			ResourceVersion: "2",
		},
	}

	t.Run("Skip repository update in autonomous mode", func(t *testing.T) {
		// Set to autonomous mode
		a.mode = types.AgentModeAutonomous
		defer func() {
			a.mode = types.AgentModeManaged // Reset to default
		}()

		// Should not panic or cause issues
		a.handleRepositoryUpdate(oldRepo, newRepo)

		// Should not be managed
		assert.False(t, a.repoManager.IsManaged("test-repo"))
	})

	t.Run("Skip ignored change in managed mode", func(t *testing.T) {
		// Set to managed mode
		a.mode = types.AgentModeManaged

		// Pre-manage the repository and ignore the change
		err := a.repoManager.Manage("test-repo")
		require.NoError(t, err)
		err = a.repoManager.IgnoreChange("test-repo", "2")
		require.NoError(t, err)
		defer a.repoManager.ClearManaged()

		// Should skip due to ignored change
		a.handleRepositoryUpdate(oldRepo, newRepo)

		// Should still be managed but no further action taken
		assert.True(t, a.repoManager.IsManaged("test-repo"))
	})

	t.Run("Skip update for unmanaged repository", func(t *testing.T) {
		// Set to managed mode
		a.mode = types.AgentModeManaged

		// Repository is not managed
		assert.False(t, a.repoManager.IsManaged("test-repo"))

		// Should skip because repository is not managed
		a.handleRepositoryUpdate(oldRepo, newRepo)

		// Should still not be managed
		assert.False(t, a.repoManager.IsManaged("test-repo"))
	})

	t.Run("Process valid repository update", func(t *testing.T) {
		// Set to managed mode
		a.mode = types.AgentModeManaged

		// Pre-manage the repository
		err := a.repoManager.Manage("test-repo")
		require.NoError(t, err)
		defer a.repoManager.ClearManaged()

		// Should process the update successfully
		a.handleRepositoryUpdate(oldRepo, newRepo)

		// Should still be managed
		assert.True(t, a.repoManager.IsManaged("test-repo"))
	})
}

func Test_handleRepositoryDeletion(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	repo := &corev1.Secret{
		ObjectMeta: v1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "argocd",
		},
	}

	t.Run("Skip repository deletion in autonomous mode", func(t *testing.T) {
		// Set to autonomous mode
		a.mode = types.AgentModeAutonomous
		defer func() {
			a.mode = types.AgentModeManaged // Reset to default
		}()

		// Add repository to resources first
		a.resources.Add(resources.NewResourceKeyFromRepository(repo))
		initialResourceCount := a.resources.Len()

		a.handleRepositoryDeletion(repo)

		// Should not remove from resources even in autonomous mode
		assert.Equal(t, initialResourceCount, a.resources.Len())
		// Should not be managed
		assert.False(t, a.repoManager.IsManaged("test-repo"))
	})

	t.Run("Skip deletion for unmanaged repository", func(t *testing.T) {
		// Set to managed mode
		a.mode = types.AgentModeManaged

		// Add repository to resources
		a.resources.Add(resources.NewResourceKeyFromRepository(repo))
		initialResourceCount := a.resources.Len()

		// Repository is not managed
		assert.False(t, a.repoManager.IsManaged("test-repo"))

		a.handleRepositoryDeletion(repo)

		// Should remove from resources but skip unmanage
		assert.Equal(t, initialResourceCount-1, a.resources.Len())
		assert.False(t, a.repoManager.IsManaged("test-repo"))
	})

	t.Run("Recreate repository after unauthorized deletion without owner references", func(t *testing.T) {
		a.mode = types.AgentModeManaged
		be := backend_mocks.NewRepository(t)
		oldRepoManager := a.repoManager
		a.repoManager = repository.NewManager(be, "argocd", true)
		defer func() { a.repoManager = oldRepoManager }()

		deleted := &corev1.Secret{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-repo",
				Namespace: "argocd",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation: "source-uid",
				},
				OwnerReferences: []v1.OwnerReference{
					{
						APIVersion: "external-secrets.io/v1",
						Kind:       "ExternalSecret",
						Name:       "test-repo",
						UID:        "owner-uid",
					},
				},
			},
		}

		var recreated *corev1.Secret
		be.On("Create", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			recreated = args.Get(1).(*corev1.Secret)
		}).Return(deleted, nil)

		a.handleRepositoryDeletion(deleted)

		require.NotNil(t, recreated)
		assert.Empty(t, recreated.OwnerReferences)
		assert.Equal(t, "source-uid", string(recreated.UID))
		assert.NotEmpty(t, deleted.OwnerReferences, "the deleted object must not be modified")
	})

	t.Run("Recreate repository keeps owner references in autonomous mode", func(t *testing.T) {
		a.mode = types.AgentModeAutonomous
		defer func() { a.mode = types.AgentModeManaged }()
		be := backend_mocks.NewRepository(t)
		oldRepoManager := a.repoManager
		a.repoManager = repository.NewManager(be, "argocd", true)
		defer func() { a.repoManager = oldRepoManager }()

		deleted := &corev1.Secret{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-repo",
				Namespace: "argocd",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation: "source-uid",
				},
				OwnerReferences: []v1.OwnerReference{
					{
						APIVersion: "external-secrets.io/v1",
						Kind:       "ExternalSecret",
						Name:       "test-repo",
						UID:        "owner-uid",
					},
				},
			},
		}

		var recreated *corev1.Secret
		be.On("Create", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			recreated = args.Get(1).(*corev1.Secret)
		}).Return(deleted, nil)

		a.handleRepositoryDeletion(deleted)

		require.NotNil(t, recreated)
		assert.Equal(t, deleted.OwnerReferences, recreated.OwnerReferences)
	})
}

func Test_handleGPGKeyCreation(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	t.Run("Skip GPG key event in autonomous mode", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: v1.ObjectMeta{
				Name:      "argocd-gpg-keys-cm",
				Namespace: "argocd",
			},
		}

		a.mode = types.AgentModeAutonomous
		defer func() {
			a.mode = types.AgentModeManaged
		}()

		initialResourceCount := a.resources.Len()
		a.handleGPGKeyCreation(cm)

		assert.Equal(t, initialResourceCount, a.resources.Len())
		assert.False(t, a.gpgKeyManager.IsManaged("argocd-gpg-keys-cm"))
	})

	t.Run("Skip already managed GPG key in managed mode", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: v1.ObjectMeta{
				Name:      "argocd-gpg-keys-cm",
				Namespace: "argocd",
			},
		}

		a.mode = types.AgentModeManaged

		err := a.gpgKeyManager.Manage("argocd-gpg-keys-cm")
		require.NoError(t, err)
		defer a.gpgKeyManager.ClearManaged()

		initialResourceCount := a.resources.Len()
		a.handleGPGKeyCreation(cm)

		assert.Equal(t, initialResourceCount+1, a.resources.Len())
		assert.True(t, a.gpgKeyManager.IsManaged("argocd-gpg-keys-cm"))
	})

	t.Run("Successfully handle new GPG key in managed mode", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: v1.ObjectMeta{
				Name:      "new-gpg-keys-cm",
				Namespace: "argocd",
			},
		}

		a.mode = types.AgentModeManaged
		defer a.gpgKeyManager.ClearManaged()

		initialResourceCount := a.resources.Len()
		a.handleGPGKeyCreation(cm)

		assert.Equal(t, initialResourceCount+1, a.resources.Len())
		assert.True(t, a.gpgKeyManager.IsManaged("new-gpg-keys-cm"))
	})
}

func Test_handleGPGKeyUpdate(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	oldCM := &corev1.ConfigMap{
		ObjectMeta: v1.ObjectMeta{
			Name:            "argocd-gpg-keys-cm",
			Namespace:       "argocd",
			ResourceVersion: "1",
		},
	}

	newCM := &corev1.ConfigMap{
		ObjectMeta: v1.ObjectMeta{
			Name:            "argocd-gpg-keys-cm",
			Namespace:       "argocd",
			ResourceVersion: "2",
		},
	}

	t.Run("Skip GPG key update in autonomous mode", func(t *testing.T) {
		a.mode = types.AgentModeAutonomous
		defer func() {
			a.mode = types.AgentModeManaged
		}()

		// Should not panic or cause issues
		a.handleGPGKeyUpdate(oldCM, newCM)

		// Should not be managed
		assert.False(t, a.gpgKeyManager.IsManaged("argocd-gpg-keys-cm"))
	})

	t.Run("Skip ignored change in managed mode", func(t *testing.T) {
		a.mode = types.AgentModeManaged

		// Pre-manage the GPG key and ignore the change
		err := a.gpgKeyManager.Manage("argocd-gpg-keys-cm")
		require.NoError(t, err)
		err = a.gpgKeyManager.IgnoreChange("argocd-gpg-keys-cm", "2")
		require.NoError(t, err)
		defer a.gpgKeyManager.ClearManaged()

		// Should skip because the change is ignored
		a.handleGPGKeyUpdate(oldCM, newCM)

		// Should still be managed but no further action taken
		assert.True(t, a.gpgKeyManager.IsManaged("argocd-gpg-keys-cm"))
	})

	t.Run("Skip update for unmanaged GPG key", func(t *testing.T) {
		a.mode = types.AgentModeManaged

		assert.False(t, a.gpgKeyManager.IsManaged("argocd-gpg-keys-cm"))

		// Should skip because the GPG key is not managed
		a.handleGPGKeyUpdate(oldCM, newCM)

		// Should still not be managed
		assert.False(t, a.gpgKeyManager.IsManaged("argocd-gpg-keys-cm"))
	})

	t.Run("Process valid GPG key update", func(t *testing.T) {
		a.mode = types.AgentModeManaged

		err := a.gpgKeyManager.Manage("argocd-gpg-keys-cm")
		require.NoError(t, err)
		defer a.gpgKeyManager.ClearManaged()

		// Should process the update successfully
		a.handleGPGKeyUpdate(oldCM, newCM)

		// Should still be managed
		assert.True(t, a.gpgKeyManager.IsManaged("argocd-gpg-keys-cm"))
	})

	t.Run("Revert local modification to managed GPG key", func(t *testing.T) {
		a.mode = types.AgentModeManaged

		originalData := map[string]string{
			"4AEE18F83AFDEB23": "original-key-data",
		}

		sourceUID := k8stypes.UID("test-source-uid")
		existingCM := &corev1.ConfigMap{
			ObjectMeta: v1.ObjectMeta{
				Name:      "argocd-gpg-keys-cm",
				Namespace: "argocd",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation: string(sourceUID),
				},
			},
			Data: originalData,
		}
		_, err := a.kubeClient.Clientset.CoreV1().ConfigMaps("argocd").Create(context.Background(), existingCM, v1.CreateOptions{})
		require.NoError(t, err)
		defer a.kubeClient.Clientset.CoreV1().ConfigMaps("argocd").Delete(context.Background(), "argocd-gpg-keys-cm", v1.DeleteOptions{})

		err = a.gpgKeyManager.Manage("argocd-gpg-keys-cm")
		require.NoError(t, err)
		defer a.gpgKeyManager.ClearManaged()

		a.sourceCache.GPGKey.Set(sourceUID, originalData)

		// Make a local modification to the GPG key
		tamperedCM := existingCM.DeepCopy()
		tamperedCM.Data["7AEE18F83AFDEB23"] = "new-key-data"
		tamperedCM.ResourceVersion = "3"

		a.handleGPGKeyUpdate(existingCM, tamperedCM)

		// Verify the ConfigMap was reverted to the original data
		reverted, err := a.kubeClient.Clientset.CoreV1().ConfigMaps("argocd").Get(context.Background(), "argocd-gpg-keys-cm", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, originalData, reverted.Data)
		_, ok := reverted.Data["7AEE18F83AFDEB23"]
		assert.False(t, ok)
	})
}

func Test_handleGPGKeyDeletion(t *testing.T) {
	a, _ := newAgent(t)
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	cm := &corev1.ConfigMap{
		ObjectMeta: v1.ObjectMeta{
			Name:      "argocd-gpg-keys-cm",
			Namespace: "argocd",
		},
	}

	t.Run("Skip GPG key deletion in autonomous mode", func(t *testing.T) {
		a.mode = types.AgentModeAutonomous
		defer func() {
			a.mode = types.AgentModeManaged
		}()

		a.resources.Add(resources.NewResourceKeyFromGPGKey(cm))
		initialResourceCount := a.resources.Len()

		a.handleGPGKeyDeletion(cm)

		assert.Equal(t, initialResourceCount, a.resources.Len())
		assert.False(t, a.gpgKeyManager.IsManaged("argocd-gpg-keys-cm"))
	})

	t.Run("Skip deletion for unmanaged GPG key", func(t *testing.T) {
		a.mode = types.AgentModeManaged

		a.resources.Add(resources.NewResourceKeyFromGPGKey(cm))
		initialResourceCount := a.resources.Len()

		assert.False(t, a.gpgKeyManager.IsManaged("argocd-gpg-keys-cm"))

		a.handleGPGKeyDeletion(cm)

		assert.Equal(t, initialResourceCount-1, a.resources.Len())
		assert.False(t, a.gpgKeyManager.IsManaged("argocd-gpg-keys-cm"))
	})
}

// Test_addAppUpdateToQueue_DoesNotMutateInformerObject covers the object the
// informer hands the callback. It belongs to the informer's shared cache, so
// the drift correction must work on a copy: it rewrites spec and annotations
// before the API write is known to have succeeded, and every other reader of
// that cache would otherwise see a correction that may never be persisted.
func Test_addAppUpdateToQueue_DoesNotMutateInformerObject(t *testing.T) {
	const mirrored = common.AnnotationKeyAppSkipReconcile

	onCluster := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{
			Name: "guestbook", Namespace: "argocd",
			Annotations: map[string]string{
				manager.SourceUIDAnnotation: "sourceuid",
				mirrored:                    "drifted",
			},
		},
		Spec: v1alpha1.ApplicationSpec{Project: "drifted"},
	}

	a, _ := newAgentManaged(t, onCluster.DeepCopy())
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")

	desired := onCluster.DeepCopy()
	desired.Spec.Project = "default"
	desired.Annotations[mirrored] = "true"
	a.sourceCache.Application.Set("sourceuid", a.appManager.CacheState(desired))

	require.NoError(t, a.appManager.Manage("argocd/guestbook"))
	defer a.appManager.Unmanage("argocd/guestbook")

	// This is the object the informer owns.
	informerObject := onCluster.DeepCopy()
	a.addAppUpdateToQueue(informerObject, informerObject)

	assert.Equal(t, "drifted", informerObject.Spec.Project,
		"the informer's object must not be rewritten by the revert")
	assert.Equal(t, "drifted", informerObject.Annotations[mirrored],
		"the informer's object must not be rewritten by the revert")

	// The event still carries the corrected state, as it did before.
	require.Equal(t, 1, a.queues.SendQ(defaultQueueName).Len())
	ev, _ := a.queues.SendQ(defaultQueueName).Get()
	require.NotNil(t, ev)
	sent := &v1alpha1.Application{}
	require.NoError(t, ev.DataAs(sent))
	assert.Equal(t, "default", sent.Spec.Project)
	assert.Equal(t, "true", sent.Annotations[mirrored])
}
