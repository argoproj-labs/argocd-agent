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
	"testing"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/event/targets"

	realkube "github.com/argoproj-labs/argocd-agent/internal/kube"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/manager/appproject"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj-labs/argocd-agent/principal/resourceproxy"
	"github.com/argoproj-labs/argocd-agent/test/fake/kube"
	wqmock "github.com/argoproj-labs/argocd-agent/test/mocks/k8s-workqueue"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

func Test_EventProcessorRoutesACKToMatchingQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, err := NewServer(ctx, kube.NewKubernetesFakeClientWithApps("argocd"), "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
	require.NoError(t, err)
	s.events = event.NewEventSource("test")

	require.NoError(t, s.queues.Create("mesh-a-ea1t-us"))
	require.NoError(t, s.queues.Create("mesh-b-ea1t-us"))

	evs := event.NewEventSource("test")

	heartbeatA := evs.HeartbeatEvent("mesh-a-ea1t-us")
	heartbeatA.SetExtension("eventid", "mesh-a-heartbeat")
	heartbeatA.SetExtension("resourceid", "mesh-a-heartbeat")

	heartbeatB := evs.HeartbeatEvent("mesh-b-ea1t-us")
	heartbeatB.SetExtension("eventid", "mesh-b-heartbeat")
	heartbeatB.SetExtension("resourceid", "mesh-b-heartbeat")

	s.queues.RecvQ("mesh-a-ea1t-us").Add(heartbeatA)
	s.queues.RecvQ("mesh-b-ea1t-us").Add(heartbeatB)

	done := make(chan struct{})
	go func() {
		_ = s.eventProcessor(ctx)
		close(done)
	}()

	require.Eventually(t, func() bool {
		return s.queues.SendQ("mesh-a-ea1t-us").Len() == 1 && s.queues.SendQ("mesh-b-ea1t-us").Len() == 1
	}, 2*time.Second, 10*time.Millisecond)

	ackA, shutdown := s.queues.SendQ("mesh-a-ea1t-us").Get()
	require.False(t, shutdown)
	require.NotNil(t, ackA)
	require.Equal(t, event.EventProcessed.String(), ackA.Type())
	require.Equal(t, "mesh-a-heartbeat", event.EventID(ackA))
	s.queues.SendQ("mesh-a-ea1t-us").Done(ackA)

	ackB, shutdown := s.queues.SendQ("mesh-b-ea1t-us").Get()
	require.False(t, shutdown)
	require.NotNil(t, ackB)
	require.Equal(t, event.EventProcessed.String(), ackB.Type())
	require.Equal(t, "mesh-b-heartbeat", event.EventID(ackB))
	s.queues.SendQ("mesh-b-ea1t-us").Done(ackB)

	cancel()
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("eventProcessor did not stop after context cancellation")
	}
}

func Test_ProcessRecvQueueGuards(t *testing.T) {
	t.Run("Queue shutdown yields no event and no error", func(t *testing.T) {
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return((*cloudevents.Event)(nil), true)
		s, err := NewServer(context.Background(), kube.NewKubernetesFakeClientWithApps("argocd"), "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		got, err := s.processRecvQueue(context.Background(), "foo", wq)
		assert.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("Nil item yields an error", func(t *testing.T) {
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return((*cloudevents.Event)(nil), false)
		s, err := NewServer(context.Background(), kube.NewKubernetesFakeClientWithApps("argocd"), "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		got, err := s.processRecvQueue(context.Background(), "foo", wq)
		assert.ErrorContains(t, err, "nil item in receive queue")
		assert.Nil(t, got)
		wq.AssertNotCalled(t, "Done")
	})
}

func Test_InvalidEvents(t *testing.T) {
	t.Run("Unknown event schema", func(t *testing.T) {
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("unknown")
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)
		s, err := NewServer(context.Background(), kube.NewKubernetesFakeClientWithApps("argocd"), "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		got, err := s.processRecvQueue(context.Background(), "foo", wq)
		assert.ErrorContains(t, err, "unknown target")
		assert.Equal(t, ev, *got)
	})

	t.Run("Unknown event type", func(t *testing.T) {
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType("application")
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)
		s, err := NewServer(context.Background(), kube.NewKubernetesFakeClientWithApps("argocd"), "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		got, err := s.processRecvQueue(context.Background(), "foo", wq)
		assert.ErrorContains(t, err, "unable to process event of type application")
		assert.Equal(t, ev, *got)
	})

	t.Run("Invalid data in event", func(t *testing.T) {
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.Create.String())
		ev.SetData(cloudevents.ApplicationJSON, "something")
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)
		s, err := NewServer(context.Background(), kube.NewKubernetesFakeClientWithApps("argocd"), "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		got, err := s.processRecvQueue(context.Background(), "foo", wq)
		assert.ErrorContains(t, err, "failed to unmarshal")
		assert.Equal(t, ev, *got)
	})
}

func Test_CreateEvents(t *testing.T) {
	t.Run("Create application in managed mode", func(t *testing.T) {
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.Create.String())
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)
		s, err := NewServer(context.Background(), kube.NewKubernetesFakeClientWithApps("argocd"), "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		got, err := s.processRecvQueue(context.Background(), "foo", wq)
		assert.ErrorIs(t, err, event.ErrEventDiscarded)
		assert.Equal(t, ev, *got)
	})

	t.Run("Update the application if it already exists", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "foo",
					Path:           ".",
					TargetRevision: "HEAD",
				},
			},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{
					Revision: "abc",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced},
			},
		}
		fac := kube.NewKubernetesFakeClientWithApps("argocd", app)
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.Create.String())
		// Update the application before sending the event
		app.Spec.Source.TargetRevision = "test"
		ev.SetData(cloudevents.ApplicationJSON, app)
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithAutoNamespaceCreate(true, "", nil), WithRedisProxyDisabled())
		s.Start(context.Background(), make(chan error))
		s.clusterMgr.MapCluster("argocd", &v1alpha1.Cluster{Name: "argocd", Server: "https://argocd.com"})
		require.NoError(t, err)
		s.setAgentMode("argocd", types.AgentModeAutonomous)
		got, err := s.processRecvQueue(context.Background(), "argocd", wq)
		assert.Equal(t, ev, *got)
		assert.NoError(t, err)
		// Check if the application was updated
		napp, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications("argocd").Get(context.TODO(), "test", v1.GetOptions{})
		assert.NoError(t, err)
		require.NotNil(t, napp)
		require.Equal(t, app.Spec.Source.TargetRevision, napp.Spec.Source.TargetRevision)
	})

	t.Run("Create application in autonomous mode", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
				OwnerReferences: []v1.OwnerReference{
					{
						APIVersion: "argoproj.io/v1alpha1",
						Kind:       "ApplicationSet",
						Name:       "test",
						UID:        "test",
					},
				},
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "test",
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "foo",
					Path:           ".",
					TargetRevision: "HEAD",
				},
			},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{
					Revision: "abc",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced},
			},
		}
		fac := kube.NewKubernetesFakeClientWithApps("argocd", app)
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.Create.String())
		ev.SetData(cloudevents.ApplicationJSON, app)
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithAutoNamespaceCreate(true, "", nil), WithRedisProxyDisabled())
		require.NoError(t, err)
		s.clusterMgr.MapCluster("foo", &v1alpha1.Cluster{Name: "foo", Server: "https://foo.com"})
		s.setAgentMode("foo", types.AgentModeAutonomous)
		got, err := s.processRecvQueue(context.Background(), "foo", wq)
		assert.Equal(t, ev, *got)
		assert.NoError(t, err)
		napp, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications("foo").Get(context.TODO(), "test", v1.GetOptions{})
		assert.NoError(t, err)
		require.NotNil(t, napp)
		assert.Equal(t, "HEAD", napp.Spec.Source.TargetRevision)
		// OwnerReferences should be dropped on the control-plane application
		assert.Empty(t, napp.OwnerReferences)
		// Check that the destination is set to the cluster mapping
		assert.Equal(t, "foo", napp.Spec.Destination.Name)
		assert.Equal(t, "", napp.Spec.Destination.Server)
		assert.Nil(t, napp.Operation)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, napp.Status.Sync.Status)
		prefixedName, err := appproject.PrefixedName("foo", app.Spec.Project)
		assert.Nil(t, err)
		assert.Equal(t, prefixedName, napp.Spec.Project)
		ns, err := fac.Clientset.CoreV1().Namespaces().Get(context.TODO(), "foo", v1.GetOptions{})
		assert.NoError(t, err)
		assert.NotNil(t, ns)
	})
	t.Run("Create application in autonomous mode rewrites child app namespaces in status.resources", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "parent-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://github.com/example/apps",
					Path:           ".",
					TargetRevision: "HEAD",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced},
				Resources: []v1alpha1.ResourceStatus{
					{
						Group:     "argoproj.io",
						Kind:      "Application",
						Name:      "child-app",
						Namespace: "argocd",
						Version:   "v1alpha1",
						Status:    v1alpha1.SyncStatusCodeSynced,
					},
					{
						Group:     "apps",
						Kind:      "Deployment",
						Name:      "my-deploy",
						Namespace: "default",
						Version:   "v1",
						Status:    v1alpha1.SyncStatusCodeSynced,
					},
				},
			},
		}
		fac := kube.NewKubernetesFakeClientWithApps("argocd", app)
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.Create.String())
		ev.SetData(cloudevents.ApplicationJSON, app)
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithAutoNamespaceCreate(true, "", nil), WithRedisProxyDisabled())
		require.NoError(t, err)
		s.clusterMgr.MapCluster("agent-staging", &v1alpha1.Cluster{Name: "agent-staging", Server: "https://staging.com"})
		s.setAgentMode("agent-staging", types.AgentModeAutonomous)
		_, err = s.processRecvQueue(context.Background(), "agent-staging", wq)
		assert.NoError(t, err)
		napp, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications("agent-staging").Get(context.TODO(), "parent-app", v1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, napp)
		require.Len(t, napp.Status.Resources, 2)
		// Child Application namespace should be rewritten to the agent name (principal-side namespace)
		assert.Equal(t, "agent-staging", napp.Status.Resources[0].Namespace)
		assert.Equal(t, "Application", napp.Status.Resources[0].Kind)
		// Non-Application resources should retain their original namespace
		assert.Equal(t, "default", napp.Status.Resources[1].Namespace)
		assert.Equal(t, "Deployment", napp.Status.Resources[1].Kind)
	})
	t.Run("Create pre-existing application in autonomous mode", func(t *testing.T) {
		app := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
				OwnerReferences: []v1.OwnerReference{
					{
						APIVersion: "argoproj.io/v1alpha1",
						Kind:       "ApplicationSet",
						Name:       "test",
						UID:        "test",
					},
				},
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "foo",
					Path:           ".",
					TargetRevision: "HEAD",
				},
			},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{
					Revision: "abc",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced},
			},
		}
		exapp := app.DeepCopy()
		exapp.Namespace = "foo"
		exapp.OwnerReferences = nil
		fac := kube.NewKubernetesFakeClientWithApps("argocd", exapp)
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.Create.String())
		ev.SetData(cloudevents.ApplicationJSON, app)
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		s, err := NewServer(ctx, fac, "argocd",
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)

		defer func() {
			_ = s.Shutdown()
		}()

		err = s.Start(ctx, make(chan error))
		require.NoError(t, err)

		s.clusterMgr.MapCluster("foo", &v1alpha1.Cluster{Name: "foo", Server: "https://foo.com"})
		s.setAgentMode("foo", types.AgentModeAutonomous)
		got, err := s.processRecvQueue(ctx, "foo", wq)
		assert.Nil(t, err)
		require.Equal(t, ev, *got)
		napp, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications("foo").Get(ctx, "test", v1.GetOptions{})
		assert.NoError(t, err)
		require.NotNil(t, napp)
		assert.Empty(t, napp.OwnerReferences)
		// Check that the destination is set to the cluster mapping
		assert.Equal(t, "foo", napp.Spec.Destination.Name)
		assert.Equal(t, "", napp.Spec.Destination.Server)
	})
}

func Test_StatusUpdateEvents(t *testing.T) {
	t.Run("Namespace-based mapping updates app in agent-name namespace", func(t *testing.T) {
		principalNs := "argocd"
		agentName := "my-cluster"

		existingApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: agentName,
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "foo",
					Path:           ".",
					TargetRevision: "HEAD",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps(principalNs, existingApp)

		incomingApp := existingApp.DeepCopy()
		incomingApp.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.StatusUpdate.String())
		ev.SetData(cloudevents.ApplicationJSON, incomingApp)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, err := NewServer(ctx, fac, principalNs,
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)
		defer func() { _ = s.Shutdown() }()
		err = s.Start(ctx, make(chan error))
		require.NoError(t, err)

		s.setAgentMode(agentName, types.AgentModeManaged)

		err = s.processApplicationEvent(ctx, agentName, &ev)
		assert.NoError(t, err)

		updated, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(agentName).Get(ctx, "test", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, updated.Status.Sync.Status)
	})

	t.Run("Destination-based mapping remaps via annotation to principal namespace", func(t *testing.T) {
		principalNs := "argocd"
		agentNs := "argocd-agent"
		agentName := "my-cluster"

		existingApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: principalNs,
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "foo",
					Path:           ".",
					TargetRevision: "HEAD",
				},
				Destination: v1alpha1.ApplicationDestination{Name: agentName},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps(principalNs, existingApp)

		incomingApp := existingApp.DeepCopy()
		incomingApp.SetNamespace(agentNs)
		incomingApp.Annotations = map[string]string{
			manager.NamespaceRemappedAnnotation: "true",
		}
		incomingApp.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.StatusUpdate.String())
		ev.SetData(cloudevents.ApplicationJSON, incomingApp)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, err := NewServer(ctx, fac, principalNs,
			WithGeneratedTokenSigningKey(),
			WithDestinationBasedMapping(true),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)
		defer func() { _ = s.Shutdown() }()
		err = s.Start(ctx, make(chan error))
		require.NoError(t, err)

		s.setAgentMode(agentName, types.AgentModeManaged)
		s.setAgentNamespace(agentName, agentNs)

		err = s.processApplicationEvent(ctx, agentName, &ev)
		assert.NoError(t, err)

		updated, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(principalNs).Get(ctx, "test", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, updated.Status.Sync.Status)
	})

	t.Run("Destination-based mapping does not remap without annotation", func(t *testing.T) {
		principalNs := "argocd"
		agentNs := "argocd-agent"
		agentName := "my-cluster"

		// The app genuinely lives in the agent's namespace on both sides
		// (no remapping occurred on the agent, so no annotation was stamped).
		existingApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: agentNs,
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "foo",
					Path:           ".",
					TargetRevision: "HEAD",
				},
				Destination: v1alpha1.ApplicationDestination{Name: agentName},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps(principalNs, existingApp)

		incomingApp := existingApp.DeepCopy()
		incomingApp.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.StatusUpdate.String())
		ev.SetData(cloudevents.ApplicationJSON, incomingApp)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, err := NewServer(ctx, fac, principalNs,
			WithGeneratedTokenSigningKey(),
			WithDestinationBasedMapping(true),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)
		defer func() { _ = s.Shutdown() }()
		err = s.Start(ctx, make(chan error))
		require.NoError(t, err)

		s.setAgentMode(agentName, types.AgentModeManaged)
		s.setAgentNamespace(agentName, agentNs)

		err = s.processApplicationEvent(ctx, agentName, &ev)
		assert.NoError(t, err)

		// Without the annotation the namespace should NOT be remapped;
		// the update must land in the agent's namespace.
		updated, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(agentNs).Get(ctx, "test", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, updated.Status.Sync.Status)
	})

	t.Run("Tenant namespace different from agent namespace not remapped", func(t *testing.T) {
		principalNs := "argocd"
		agentNs := "argocd-agent"
		agentName := "my-cluster"
		tenantNs := "team-a"

		existingApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "tenant-app",
				Namespace: tenantNs,
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "foo",
					Path:           ".",
					TargetRevision: "HEAD",
				},
				Destination: v1alpha1.ApplicationDestination{Name: agentName},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps(principalNs, existingApp)

		incomingApp := existingApp.DeepCopy()
		incomingApp.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.StatusUpdate.String())
		ev.SetData(cloudevents.ApplicationJSON, incomingApp)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, err := NewServer(ctx, fac, principalNs,
			WithGeneratedTokenSigningKey(),
			WithDestinationBasedMapping(true),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)
		defer func() { _ = s.Shutdown() }()
		err = s.Start(ctx, make(chan error))
		require.NoError(t, err)

		s.setAgentMode(agentName, types.AgentModeManaged)
		s.setAgentNamespace(agentName, agentNs)

		err = s.processApplicationEvent(ctx, agentName, &ev)
		assert.NoError(t, err)

		updated, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(tenantNs).Get(ctx, "tenant-app", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, updated.Status.Sync.Status)
	})

	t.Run("Destination-based mapping without namespace remapping", func(t *testing.T) {
		principalNs := "argocd"
		appNs := "app-ns"
		agentName := "my-cluster"

		existingApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: appNs,
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "foo",
					Path:           ".",
					TargetRevision: "HEAD",
				},
				Destination: v1alpha1.ApplicationDestination{Name: agentName},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps(principalNs, existingApp)

		incomingApp := existingApp.DeepCopy()
		incomingApp.SetNamespace(appNs)
		incomingApp.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.StatusUpdate.String())
		ev.SetData(cloudevents.ApplicationJSON, incomingApp)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, err := NewServer(ctx, fac, principalNs,
			WithGeneratedTokenSigningKey(),
			WithDestinationBasedMapping(true),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)
		defer func() { _ = s.Shutdown() }()
		err = s.Start(ctx, make(chan error))
		require.NoError(t, err)

		s.setAgentMode(agentName, types.AgentModeManaged)

		err = s.processApplicationEvent(ctx, agentName, &ev)
		assert.NoError(t, err)

		updated, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(appNs).Get(ctx, "test", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, updated.Status.Sync.Status)
	})
}

func Test_UpdateEvents(t *testing.T) {
	t.Run("Spec update for autonomous mode succeeds", func(t *testing.T) {
		upApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
				OwnerReferences: []v1.OwnerReference{
					{
						APIVersion: "argoproj.io/v1alpha1",
						Kind:       "ApplicationSet",
						Name:       "test",
						UID:        "test",
					},
				},
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "foo",
					Path:           ".",
					TargetRevision: "HEAD",
				},
			},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{
					Revision: "abc",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced},
			},
		}
		exApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "foo",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "foo",
					Path:           ".",
					TargetRevision: "main",
				},
			},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{
					Revision: "abc",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced},
			},
		}
		fac := kube.NewKubernetesFakeClientWithApps("argocd", exApp)
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.SpecUpdate.String())
		ev.SetData(cloudevents.ApplicationJSON, upApp)
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, err := NewServer(ctx, fac, "argocd",
			WithGeneratedTokenSigningKey(),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)

		defer func() {
			_ = s.Shutdown()
		}()

		err = s.Start(ctx, make(chan error))
		require.NoError(t, err)

		s.setAgentMode("foo", types.AgentModeAutonomous)
		s.clusterMgr.MapCluster("foo", &v1alpha1.Cluster{Name: "foo", Server: "https://foo.com"})
		got, err := s.processRecvQueue(ctx, "foo", wq)
		require.Equal(t, ev, *got)
		assert.NoError(t, err)
		napp, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications("foo").Get(ctx, "test", v1.GetOptions{})
		assert.NoError(t, err)
		require.NotNil(t, napp)
		assert.Equal(t, "HEAD", napp.Spec.Source.TargetRevision)
		// OwnerReferences should be dropped on spec update in autonomous mode
		assert.Empty(t, napp.OwnerReferences)
		// Check that the destination is set to the cluster mapping
		assert.Equal(t, "foo", napp.Spec.Destination.Name)
		assert.Equal(t, "", napp.Spec.Destination.Server)
		assert.NotNil(t, napp.Operation)
		assert.Equal(t, upApp.Operation, napp.Operation)
		prefixedName, _ := appproject.PrefixedName("foo", "default")
		assert.Equal(t, prefixedName, napp.Spec.Project)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, napp.Status.Sync.Status)
	})

	t.Run("SpecUpdate in autonomous mode rewrites child app namespaces in status.resources", func(t *testing.T) {
		upApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "parent-app",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Project: "default",
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "https://github.com/example/apps",
					Path:           ".",
					TargetRevision: "HEAD",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced},
				Resources: []v1alpha1.ResourceStatus{
					{
						Group:     "argoproj.io",
						Kind:      "Application",
						Name:      "child-app",
						Namespace: "argocd",
						Version:   "v1alpha1",
						Status:    v1alpha1.SyncStatusCodeSynced,
					},
					{
						Group:     "apps",
						Kind:      "Deployment",
						Name:      "my-deploy",
						Namespace: "default",
						Version:   "v1",
						Status:    v1alpha1.SyncStatusCodeSynced,
					},
				},
			},
		}
		exApp := upApp.DeepCopy()
		exApp.Namespace = "agent-staging"
		fac := kube.NewKubernetesFakeClientWithApps("argocd", exApp)
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.SpecUpdate.String())
		ev.SetData(cloudevents.ApplicationJSON, upApp)
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, err := NewServer(ctx, fac, "argocd",
			WithGeneratedTokenSigningKey(),
			WithAutoNamespaceCreate(true, "", nil),
			WithRedisProxyDisabled(),
		)
		require.NoError(t, err)

		defer func() {
			_ = s.Shutdown()
		}()

		err = s.Start(ctx, make(chan error))
		require.NoError(t, err)

		s.clusterMgr.MapCluster("agent-staging", &v1alpha1.Cluster{Name: "agent-staging", Server: "https://staging.com"})
		s.setAgentMode("agent-staging", types.AgentModeAutonomous)
		_, err = s.processRecvQueue(ctx, "agent-staging", wq)
		assert.NoError(t, err)
		napp, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications("agent-staging").Get(ctx, "parent-app", v1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, napp)
		require.Len(t, napp.Status.Resources, 2)
		assert.Equal(t, "agent-staging", napp.Status.Resources[0].Namespace)
		assert.Equal(t, "Application", napp.Status.Resources[0].Kind)
		assert.Equal(t, "default", napp.Status.Resources[1].Namespace)
		assert.Equal(t, "Deployment", napp.Status.Resources[1].Kind)
	})
	t.Run("Spec update for managed mode fails", func(t *testing.T) {
		upApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
			},
			Spec: v1alpha1.ApplicationSpec{
				Source: &v1alpha1.ApplicationSource{
					RepoURL:        "foo",
					Path:           ".",
					TargetRevision: "HEAD",
				},
			},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{
					Revision: "abc",
				},
			},
			Status: v1alpha1.ApplicationStatus{
				Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced},
			},
		}
		fac := kube.NewKubernetesFakeClientWithApps("argocd")
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.SpecUpdate.String())
		ev.SetData(cloudevents.ApplicationJSON, upApp)
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		s.setAgentMode("foo", types.AgentModeManaged)
		got, err := s.processRecvQueue(context.Background(), "foo", wq)
		require.Equal(t, ev, *got)
		assert.ErrorContains(t, err, "event type not allowed")
	})
}

func Test_DeleteEvents_ManagedMode(t *testing.T) {
	type test struct {
		name                            string
		deletionTimestampSetOnPrincipal bool
	}

	tests := []test{
		{
			name:                            "Delete event from managed mode agent should allow deletion if principal is already being deleted",
			deletionTimestampSetOnPrincipal: true,
		},
		{
			name:                            "Delete event from managed mode agent should NOT allow deletion if principal is NOT already being deleted",
			deletionTimestampSetOnPrincipal: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			delApp := &v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:       "test",
					Namespace:  "foo",
					Finalizers: []string{},
				},
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						RepoURL:        "foo",
						Path:           ".",
						TargetRevision: "HEAD",
					},
				},
				Operation: &v1alpha1.Operation{
					Sync: &v1alpha1.SyncOperation{
						Revision: "abc",
					},
				},
				Status: v1alpha1.ApplicationStatus{
					Sync: v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeSynced},
				},
			}

			if test.deletionTimestampSetOnPrincipal {
				delApp.DeletionTimestamp = new(v1.Time{Time: time.Now()})
			}

			// Create fake client with the application already in it
			fac := kube.NewKubernetesFakeClientWithApps("argocd", delApp)

			ev := cloudevents.NewEvent()
			ev.SetDataSchema("application")
			ev.SetType(event.Delete.String())
			ev.SetData(cloudevents.ApplicationJSON, delApp)
			wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
			wq.On("Get").Return(&ev, false)
			wq.On("Done", &ev)
			wq.On("Len").Return(0)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			s, err := NewServer(ctx, fac, "argocd",
				WithGeneratedTokenSigningKey(),
			)
			require.NoError(t, err)

			defer func() {
				_ = s.Shutdown()
			}()

			err = s.Start(ctx, make(chan error))
			require.NoError(t, err)

			s.setAgentMode("foo", types.AgentModeManaged)

			var cachedApp *v1alpha1.Application
			for range 20 {
				cachedApp, err = s.appManager.Get(ctx, delApp.Name, delApp.Namespace)
				if err == nil {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			require.NoError(t, err)

			if test.deletionTimestampSetOnPrincipal {
				require.NotNil(t, cachedApp.DeletionTimestamp)
			}

			got, err := s.processRecvQueue(ctx, "foo", wq)
			require.NoError(t, err)

			if test.deletionTimestampSetOnPrincipal {
				require.NoError(t, err)
				require.Equal(t, ev, *got)
				_, err = fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(delApp.Namespace).Get(ctx, delApp.Name, v1.GetOptions{})
				require.True(t, apierrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
				_, err = fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(delApp.Namespace).Get(ctx, delApp.Name, v1.GetOptions{})
				require.NoError(t, err)
			}
		})
	}
}

func Test_createNamespaceIfNotExists(t *testing.T) {
	t.Run("Namespace creation is not enabled", func(t *testing.T) {
		fac := kube.NewKubernetesFakeClientWithApps("argocd")
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		created, err := s.createNamespaceIfNotExist(context.TODO(), "test")
		assert.False(t, created)
		assert.NoError(t, err)
	})
	t.Run("Pattern matches and namespace is created", func(t *testing.T) {
		fac := kube.NewKubernetesFakeClientWithApps("argocd")
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithAutoNamespaceCreate(true, "^[a-z]+$", nil), WithRedisProxyDisabled())
		require.NoError(t, err)
		created, err := s.createNamespaceIfNotExist(context.TODO(), "test")
		assert.True(t, created)
		assert.NoError(t, err)
	})

	t.Run("Pattern does not match and namespace is not created", func(t *testing.T) {
		fac := kube.NewKubernetesFakeClientWithApps("argocd")
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithAutoNamespaceCreate(true, "^[a]+$", nil), WithRedisProxyDisabled())
		require.NoError(t, err)
		created, err := s.createNamespaceIfNotExist(context.TODO(), "test")
		assert.False(t, created)
		assert.NoError(t, err)
	})

	t.Run("Namespace is created only once", func(t *testing.T) {
		fac := kube.NewKubernetesFakeClientWithApps("argocd")
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithAutoNamespaceCreate(true, "", nil), WithRedisProxyDisabled())
		require.NoError(t, err)
		created, err := s.createNamespaceIfNotExist(context.TODO(), "test")
		assert.True(t, created)
		assert.NoError(t, err)
		created, err = s.createNamespaceIfNotExist(context.TODO(), "test")
		assert.False(t, created)
		assert.NoError(t, err)
	})
}

func Test_processAppProjectEvent(t *testing.T) {
	t.Run("Create appproject in managed mode", func(t *testing.T) {
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("appproject")
		ev.SetType(event.Create.String())
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)
		s, err := NewServer(context.Background(), kube.NewKubernetesFakeClientWithApps("argocd"), "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		got, err := s.processRecvQueue(context.Background(), "foo", wq)
		require.Equal(t, ev, *got)
		assert.ErrorIs(t, err, event.ErrEventDiscarded)
	})

	t.Run("Create appProject in autonomous mode", func(t *testing.T) {
		project := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
				OwnerReferences: []v1.OwnerReference{
					{
						APIVersion: "argoproj.io/v1alpha1",
						Kind:       "ApplicationSet",
						Name:       "owner",
						UID:        "uid-1",
					},
				},
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"foo"},
				Destinations: []v1alpha1.ApplicationDestination{
					{
						Name:   "original-cluster",
						Server: "https://original.server.com",
					},
					{
						Name:   "another-cluster",
						Server: "https://another.server.com",
					},
				},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps("argocd")
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("appproject")
		ev.SetType(event.Create.String())
		ev.SetData(cloudevents.ApplicationJSON, project)

		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)

		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		s.setAgentMode("foo", types.AgentModeAutonomous)

		_, err = s.processRecvQueue(context.Background(), "foo", wq)
		assert.NoError(t, err)

		projName, err := appproject.PrefixedName("foo", project.Name)
		assert.Nil(t, err)

		// Check that the AppProject was created with the prefixed name
		createdProject, err := fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects("argocd").Get(context.TODO(), projName, v1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, projName, createdProject.Name)
		// OwnerReferences should be dropped on the control-plane appProject
		assert.Empty(t, createdProject.OwnerReferences)

		// Check that SourceNamespaces is set to the agent name
		assert.Equal(t, []string{"foo"}, createdProject.Spec.SourceNamespaces)

		// Check that all destinations are updated to point to the agent cluster
		assert.Len(t, createdProject.Spec.Destinations, 2)
		for _, dest := range createdProject.Spec.Destinations {
			assert.Equal(t, "foo", dest.Name)
			assert.Equal(t, "*", dest.Server)
		}
	})

	t.Run("Update appProject in autonomous mode", func(t *testing.T) {
		projName, _ := appproject.PrefixedName("foo", "test")
		project := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      projName,
				Namespace: "argocd",
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"foo"},
				Destinations: []v1alpha1.ApplicationDestination{
					{
						Name:   "original-cluster",
						Server: "https://original.server.com",
					},
				},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps("argocd", project)
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("appproject")
		ev.SetType(event.SpecUpdate.String())

		updatedProject := project.DeepCopy()
		// include owner refs in update payload and ensure they are dropped
		updatedProject.OwnerReferences = []v1.OwnerReference{{APIVersion: "argoproj.io/v1alpha1", Kind: "ApplicationSet", Name: "owner2", UID: "uid-2"}}
		updatedProject.Spec.Description = "updated"
		updatedProject.Name = "test" // Use original name (will be prefixed)
		ev.SetData(cloudevents.ApplicationJSON, updatedProject)

		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)

		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		s.setAgentMode("foo", types.AgentModeAutonomous)

		_, err = s.processRecvQueue(context.Background(), "foo", wq)
		assert.NoError(t, err)

		projName, err = appproject.PrefixedName("foo", updatedProject.Name)
		assert.Nil(t, err)

		// Check that the AppProject was updated with the correct changes
		got, err := fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects("argocd").Get(context.TODO(), projName, v1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, updatedProject.Spec.Description, got.Spec.Description)
		// OwnerReferences should be dropped on update as well
		assert.Empty(t, got.OwnerReferences)

		// Check that SourceNamespaces is set to the agent name
		assert.Equal(t, []string{"foo"}, got.Spec.SourceNamespaces)

		// Check that all destinations are updated to point to the agent cluster
		assert.Len(t, got.Spec.Destinations, 1)
		assert.Equal(t, "foo", got.Spec.Destinations[0].Name)
		assert.Equal(t, "*", got.Spec.Destinations[0].Server)
	})

	t.Run("Delete AppProject in managed mode", func(t *testing.T) {
		upApp := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"foo"},
			},
		}
		fac := kube.NewKubernetesFakeClientWithApps("argocd")
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("appproject")
		ev.SetType(event.Delete.String())
		ev.SetData(cloudevents.ApplicationJSON, upApp)
		wq := wqmock.NewTypedRateLimitingInterface[*cloudevents.Event](t)
		wq.On("Get").Return(&ev, false)
		wq.On("Done", &ev)
		wq.On("Len").Return(0)
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		s.setAgentMode("foo", types.AgentModeManaged)
		got, err := s.processRecvQueue(context.Background(), "foo", wq)
		require.Equal(t, ev, *got)
		assert.ErrorContains(t, err, "event type not allowed")
	})

	t.Run("Create AppProject sets correct namespace in autonomous mode", func(t *testing.T) {
		principalNamespace := "argocd-principal"
		agentName := "test-agent"

		project := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-project",
				Namespace: "wrong-namespace", // This should be overridden
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{
					{
						Name:   "test-cluster",
						Server: "https://test.server.com",
					},
				},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps(principalNamespace)
		s, err := NewServer(context.Background(), fac, principalNamespace, WithGeneratedTokenSigningKey())
		require.NoError(t, err)
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("appproject")
		ev.SetType(event.Create.String())
		err = ev.SetData(cloudevents.ApplicationJSON, project)
		require.NoError(t, err)

		err = s.processAppProjectEvent(context.Background(), agentName, &ev)
		assert.NoError(t, err)

		// Verify the project was created with the correct namespace
		prefixedName, err := appproject.PrefixedName(agentName, project.Name)
		require.NoError(t, err)

		createdProject, err := fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects(principalNamespace).Get(context.Background(), prefixedName, v1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, principalNamespace, createdProject.Namespace, "Project should be created in principal namespace")
	})

	t.Run("Update AppProject sets correct namespace in autonomous mode", func(t *testing.T) {
		principalNamespace := "argocd-principal"
		agentName := "test-agent"

		// Create existing project first
		projName, _ := appproject.PrefixedName("test-agent", "test-project")
		existingProject := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      projName,
				Namespace: principalNamespace,
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{
					{
						Name:   "test-cluster",
						Server: "https://test.server.com",
					},
				},
				SourceNamespaces: []string{agentName},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps(principalNamespace, existingProject)
		s, err := NewServer(context.Background(), fac, principalNamespace, WithGeneratedTokenSigningKey())
		require.NoError(t, err)
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		// Update project with wrong namespace
		updatedProject := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-project",    // Original name (will be prefixed)
				Namespace: "wrong-namespace", // This should be overridden
			},
			Spec: v1alpha1.AppProjectSpec{
				Description: "Updated description",
				SourceRepos: []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{
					{
						Name:   "test-cluster",
						Server: "https://test.server.com",
					},
				},
			},
		}

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("appproject")
		ev.SetType(event.SpecUpdate.String())
		err = ev.SetData(cloudevents.ApplicationJSON, updatedProject)
		require.NoError(t, err)

		err = s.processAppProjectEvent(context.Background(), agentName, &ev)
		assert.NoError(t, err)

		// Verify the project was updated with the correct namespace
		prefixedName, err := appproject.PrefixedName(agentName, updatedProject.Name)
		require.NoError(t, err)

		updatedProjectResult, err := fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects(principalNamespace).Get(context.Background(), prefixedName, v1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, principalNamespace, updatedProjectResult.Namespace, "Project should be updated in principal namespace")
		assert.Equal(t, "Updated description", updatedProjectResult.Spec.Description, "Project should have updated description")
	})

	t.Run("Delete AppProject uses correct namespace in autonomous mode", func(t *testing.T) {
		principalNamespace := "argocd-principal"
		agentName := "test-agent"

		// Create existing project first
		projName, _ := appproject.PrefixedName("test-agent", "test-project")
		existingProject := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      projName,
				Namespace: principalNamespace,
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{
					{
						Name:   "test-cluster",
						Server: "https://test.server.com",
					},
				},
				SourceNamespaces: []string{agentName},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps(principalNamespace, existingProject)
		s, err := NewServer(context.Background(), fac, principalNamespace, WithGeneratedTokenSigningKey())
		require.NoError(t, err)
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		// Delete project with wrong namespace
		projectToDelete := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-project",    // Original name (will be prefixed)
				Namespace: "wrong-namespace", // This should be overridden
			},
		}

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("appproject")
		ev.SetType(event.Delete.String())
		err = ev.SetData(cloudevents.ApplicationJSON, projectToDelete)
		require.NoError(t, err)

		err = s.processAppProjectEvent(context.Background(), agentName, &ev)
		assert.NoError(t, err)

		// Verify the project was deleted from the correct namespace
		prefixedName, err := appproject.PrefixedName(agentName, projectToDelete.Name)
		require.NoError(t, err)

		_, err = fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects(principalNamespace).Get(context.Background(), prefixedName, v1.GetOptions{})
		assert.True(t, err != nil, "Project should be deleted")
	})

	t.Run("Principal running in different namespace preserves correct namespace", func(t *testing.T) {
		principalNamespace := "custom-principal-namespace"
		agentName := "test-agent"

		project := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-project",
				Namespace: "agent-namespace", // Different from principal
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{
					{
						Name:   "test-cluster",
						Server: "https://test.server.com",
					},
				},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps(principalNamespace)
		s, err := NewServer(context.Background(), fac, principalNamespace, WithGeneratedTokenSigningKey())
		require.NoError(t, err)
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("appproject")
		ev.SetType(event.Create.String())
		err = ev.SetData(cloudevents.ApplicationJSON, project)
		require.NoError(t, err)

		err = s.processAppProjectEvent(context.Background(), agentName, &ev)
		assert.NoError(t, err)

		// Verify the project was created with the principal's namespace, not the agent's
		prefixedName, err := appproject.PrefixedName(agentName, project.Name)
		require.NoError(t, err)

		createdProject, err := fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects(principalNamespace).Get(context.Background(), prefixedName, v1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, principalNamespace, createdProject.Namespace, "Project should be created in principal namespace, not agent namespace")
	})

	t.Run("Create AppProject in autonomous mode translates role policies", func(t *testing.T) {
		agentName := "agent-auto"

		project := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "my-project",
				Namespace: "argocd",
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{
					{Name: "cluster", Server: "https://cluster.example.com"},
				},
				Roles: []v1alpha1.ProjectRole{
					{
						Name: "read-only",
						Policies: []string{
							"p, proj:my-project:read-only, applications, get, my-project/*, allow",
							"p, proj:my-project:read-only, logs, get, my-project/*, allow",
						},
					},
					{
						Name: "deployer",
						Policies: []string{
							"p, proj:my-project:deployer, applications, sync, my-project/my-app, allow",
						},
					},
				},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps("argocd")
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("appproject")
		ev.SetType(event.Create.String())
		err = ev.SetData(cloudevents.ApplicationJSON, project)
		require.NoError(t, err)

		err = s.processAppProjectEvent(context.Background(), agentName, &ev)
		assert.NoError(t, err)

		prefixedName, err := appproject.PrefixedName(agentName, "my-project")
		require.NoError(t, err)

		created, err := fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects("argocd").Get(context.Background(), prefixedName, v1.GetOptions{})
		require.NoError(t, err)

		require.Len(t, created.Spec.Roles, 2)

		readOnly := created.Spec.Roles[0]
		assert.Equal(t, "read-only", readOnly.Name)
		require.Len(t, readOnly.Policies, 2)
		assert.Equal(t, "p, proj:"+prefixedName+":read-only, applications, get, "+prefixedName+"/"+agentName+"/*, allow", readOnly.Policies[0])
		assert.Equal(t, "p, proj:"+prefixedName+":read-only, logs, get, "+prefixedName+"/"+agentName+"/*, allow", readOnly.Policies[1])

		deployer := created.Spec.Roles[1]
		assert.Equal(t, "deployer", deployer.Name)
		require.Len(t, deployer.Policies, 1)
		assert.Equal(t, "p, proj:"+prefixedName+":deployer, applications, sync, "+prefixedName+"/"+agentName+"/my-app, allow", deployer.Policies[0])
	})

	t.Run("Update AppProject in autonomous mode translates role policies", func(t *testing.T) {
		agentName := "agent-auto"
		prefixedName, err := appproject.PrefixedName(agentName, "my-project")
		require.NoError(t, err)

		existingProject := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      prefixedName,
				Namespace: "argocd",
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos:      []string{"*"},
				SourceNamespaces: []string{agentName},
				Destinations: []v1alpha1.ApplicationDestination{
					{Name: agentName, Server: "*"},
				},
			},
		}

		fac := kube.NewKubernetesFakeClientWithApps("argocd", existingProject)
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		updatedProject := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "my-project",
				Namespace: "argocd",
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceRepos: []string{"*"},
				Destinations: []v1alpha1.ApplicationDestination{
					{Name: "cluster", Server: "https://cluster.example.com"},
				},
				Roles: []v1alpha1.ProjectRole{
					{
						Name: "admin",
						Policies: []string{
							"p, proj:my-project:admin, applications, *, my-project/*, allow",
						},
					},
				},
			},
		}

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("appproject")
		ev.SetType(event.SpecUpdate.String())
		err = ev.SetData(cloudevents.ApplicationJSON, updatedProject)
		require.NoError(t, err)

		err = s.processAppProjectEvent(context.Background(), agentName, &ev)
		assert.NoError(t, err)

		got, err := fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects("argocd").Get(context.Background(), prefixedName, v1.GetOptions{})
		require.NoError(t, err)

		require.Len(t, got.Spec.Roles, 1)
		assert.Equal(t, "admin", got.Spec.Roles[0].Name)
		require.Len(t, got.Spec.Roles[0].Policies, 1)
		assert.Equal(t, "p, proj:"+prefixedName+":admin, applications, *, "+prefixedName+"/"+agentName+"/*, allow", got.Spec.Roles[0].Policies[0])
	})
}

func Test_processResourceEventResponse(t *testing.T) {
	t.Run("Successful processing of event", func(t *testing.T) {
		rp, err := resourceproxy.New("127.0.0.1:0")
		require.NoError(t, err)
		s := &Server{resourceProxy: rp}
		rch, err := s.resourceProxy.Track("123", "agent")
		require.NoError(t, err)
		require.NotNil(t, rch)
		go func() {
			<-rch
		}()
		evs := event.NewEventSource("agent")
		sentEv := evs.NewResourceResponseEvent("123", 200, "OK")
		err = s.processResourceEventResponse(context.TODO(), "agent", sentEv)
		assert.NoError(t, err)
	})

	t.Run("Timeout waiting for event", func(t *testing.T) {
		rp, err := resourceproxy.New("127.0.0.1:0")
		require.NoError(t, err)
		s := &Server{resourceProxy: rp}
		rch, err := s.resourceProxy.Track("123", "agent")
		require.NoError(t, err)
		require.NotNil(t, rch)
		evs := event.NewEventSource("agent")
		sentEv := evs.NewResourceResponseEvent("123", 200, "OK")
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()
		err = s.processResourceEventResponse(ctx, "agent", sentEv)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("Response for untracked resource", func(t *testing.T) {
		rp, err := resourceproxy.New("127.0.0.1:0")
		require.NoError(t, err)
		s := &Server{resourceProxy: rp}
		rch, err := s.resourceProxy.Track("123", "agent")
		require.NoError(t, err)
		require.NotNil(t, rch)
		evs := event.NewEventSource("agent")
		sentEv := evs.NewResourceResponseEvent("124", 200, "OK")
		err = s.processResourceEventResponse(context.TODO(), "agent", sentEv)
		assert.ErrorContains(t, err, "response not tracked")
	})

	t.Run("Response for wrong agent", func(t *testing.T) {
		rp, err := resourceproxy.New("127.0.0.1:0")
		require.NoError(t, err)
		s := &Server{resourceProxy: rp}
		rch, err := s.resourceProxy.Track("123", "other")
		require.NoError(t, err)
		require.NotNil(t, rch)
		evs := event.NewEventSource("agent")
		sentEv := evs.NewResourceResponseEvent("123", 200, "OK")
		err = s.processResourceEventResponse(context.TODO(), "agent", sentEv)
		assert.ErrorContains(t, err, "agent mismap")
	})
}

func Test_processIncomingResourceResyncEvent(t *testing.T) {
	ctx := context.Background()
	agentName := "test"

	fakeClient := kube.NewKubernetesFakeClientWithApps(agentName)
	fakeClient.RestConfig = &rest.Config{}

	s, err := NewServer(ctx, fakeClient, agentName, WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
	assert.Nil(t, err)

	err = s.queues.Create(agentName)
	assert.Nil(t, err)
	s.events = event.NewEventSource("test")

	t.Run("discard SyncedResourceList in autonomous mode", func(t *testing.T) {
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		ev, err := s.events.RequestSyncedResourceListEvent([]byte{})
		assert.Nil(t, err)

		expected := "principal can only handle SyncedResourceList request in the managed mode"
		err = s.processIncomingResourceResyncEvent(ctx, agentName, ev)
		assert.Equal(t, expected, err.Error())
	})

	t.Run("process SyncedResourceList in managed mode", func(t *testing.T) {
		s.setAgentMode(agentName, types.AgentModeManaged)

		ev, err := s.events.RequestSyncedResourceListEvent([]byte{})
		assert.Nil(t, err)

		err = s.processIncomingResourceResyncEvent(ctx, agentName, ev)
		assert.Nil(t, err)
	})

	t.Run("process SyncedResource in autonomous mode", func(t *testing.T) {
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		res := resources.ResourceKey{
			Name: "sample",
			Kind: "Application",
		}
		ev, err := s.events.SyncedResourceEvent(res)
		assert.Nil(t, err)

		err = s.processIncomingResourceResyncEvent(ctx, agentName, ev)
		assert.NotNil(t, err)
	})

	t.Run("discard SyncedResource in managed mode", func(t *testing.T) {
		s.setAgentMode(agentName, types.AgentModeManaged)

		ev, err := s.events.SyncedResourceEvent(resources.ResourceKey{})
		assert.Nil(t, err)

		expected := "principal can only handle SyncedResource request in autonomous mode"
		err = s.processIncomingResourceResyncEvent(ctx, agentName, ev)
		assert.Equal(t, expected, err.Error())
	})

	t.Run("process request update in managed mode", func(t *testing.T) {
		s.setAgentMode(agentName, types.AgentModeManaged)

		update := &event.RequestUpdate{
			Name: "test",
			Kind: "Application",
		}
		ev, err := s.events.RequestUpdateEvent(update)
		assert.Nil(t, err)

		err = s.processIncomingResourceResyncEvent(ctx, agentName, ev)
		assert.NotNil(t, err)
	})

	t.Run("discard request update in autonomous mode", func(t *testing.T) {
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		update := &event.RequestUpdate{}
		ev, err := s.events.RequestUpdateEvent(update)
		assert.Nil(t, err)

		expected := "principal can only handle request update in the managed mode"
		err = s.processIncomingResourceResyncEvent(ctx, agentName, ev)
		assert.Equal(t, expected, err.Error())
	})

	t.Run("process ResourceResync in autonomous mode", func(t *testing.T) {
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		ev, err := s.events.RequestResourceResyncEvent()
		assert.Nil(t, err)

		err = s.processIncomingResourceResyncEvent(ctx, agentName, ev)
		assert.Nil(t, err)
	})

	t.Run("discard ResourceResync in managed mode", func(t *testing.T) {
		s.setAgentMode(agentName, types.AgentModeManaged)

		ev, err := s.events.RequestResourceResyncEvent()
		assert.Nil(t, err)

		expected := "principal can only handle ResourceResync request in autonomous mode"
		err = s.processIncomingResourceResyncEvent(ctx, agentName, ev)
		assert.Equal(t, expected, err.Error())
	})
}

func Test_processAppProjectEventRoleLine(t *testing.T) {
	for _, resourceType := range []string{"applications", "applicationsets", "logs", "exec"} {
		t.Run(fmt.Sprintf("Supported resource type %s is translated", resourceType), func(t *testing.T) {
			input := fmt.Sprintf("p, proj:my-project:read-only, %s, get, my-project/*, allow", resourceType)
			expected := fmt.Sprintf("p, proj:agent-my-project:read-only, %s, get, agent-my-project/agent-ns/*, allow", resourceType)
			result := processAppProjectEventRoleLine(input, "read-only", "agent-my-project", "my-project", "agent-ns")
			assert.Equal(t, expected, result)
		})
	}

	t.Run("Unsupported resource type is returned as-is", func(t *testing.T) {
		input := "p, proj:my-project:read-only, repositories, get, my-project/*, allow"
		result := processAppProjectEventRoleLine(input, "read-only", "agent-my-project", "my-project", "agent-ns")
		assert.Equal(t, input, result)
	})

	t.Run("Wrong number of fields returns input as-is", func(t *testing.T) {
		input := "p, proj:my-project:read-only, applications, get, my-project/*"
		result := processAppProjectEventRoleLine(input, "read-only", "agent-my-project", "my-project", "agent-ns")
		assert.Equal(t, input, result)
	})

	t.Run("Non-p policy type returns input as-is", func(t *testing.T) {
		input := "g, admin, role:admin"
		result := processAppProjectEventRoleLine(input, "read-only", "agent-my-project", "my-project", "agent-ns")
		assert.Equal(t, input, result)
	})

	t.Run("Project name mismatch in field 1 returns input as-is", func(t *testing.T) {
		input := "p, proj:other-project:read-only, applications, get, my-project/*, allow"
		result := processAppProjectEventRoleLine(input, "read-only", "agent-my-project", "my-project", "agent-ns")
		assert.Equal(t, input, result)
	})

	t.Run("Role name mismatch in field 1 returns input as-is", func(t *testing.T) {
		input := "p, proj:my-project:admin, applications, get, my-project/*, allow"
		result := processAppProjectEventRoleLine(input, "read-only", "agent-my-project", "my-project", "agent-ns")
		assert.Equal(t, input, result)
	})

	t.Run("Non-proj prefix in field 1 leaves it unchanged", func(t *testing.T) {
		input := "p, role:my-role, applications, get, my-project/*, allow"
		result := processAppProjectEventRoleLine(input, "read-only", "agent-my-project", "my-project", "agent-ns")
		assert.Equal(t, "p, role:my-role, applications, get, my-project/*, allow", result)
	})

	t.Run("Field 4 with three parts is not transformed", func(t *testing.T) {
		input := "p, proj:my-project:read-only, applications, get, my-project/ns/app, allow"
		result := processAppProjectEventRoleLine(input, "read-only", "agent-my-project", "my-project", "agent-ns")
		assert.Equal(t, "p, proj:agent-my-project:read-only, applications, get, my-project/ns/app, allow", result)
	})

	t.Run("Field 4 with single value is not transformed", func(t *testing.T) {
		input := "p, proj:my-project:read-only, applications, get, *, allow"
		result := processAppProjectEventRoleLine(input, "read-only", "agent-my-project", "my-project", "agent-ns")
		assert.Equal(t, "p, proj:agent-my-project:read-only, applications, get, *, allow", result)
	})

	t.Run("Deny action is preserved", func(t *testing.T) {
		input := "p, proj:my-project:read-only, applications, get, my-project/*, deny"
		result := processAppProjectEventRoleLine(input, "read-only", "agent-my-project", "my-project", "agent-ns")
		assert.Equal(t, "p, proj:agent-my-project:read-only, applications, get, agent-my-project/agent-ns/*, deny", result)
	})

	t.Run("Specific app name in field 4 is preserved", func(t *testing.T) {
		input := "p, proj:my-project:deployer, applications, sync, my-project/my-app, allow"
		result := processAppProjectEventRoleLine(input, "deployer", "agent-my-project", "my-project", "agent-ns")
		assert.Equal(t, "p, proj:agent-my-project:deployer, applications, sync, agent-my-project/agent-ns/my-app, allow", result)
	})
}

func Test_processClusterCacheInfoUpdateEvent(t *testing.T) {
	t.Run("Returns error when event data is invalid", func(t *testing.T) {
		agentName := "test-agent"

		// Create a event with invalid data
		ev := cloudevents.NewEvent()
		ev.SetDataSchema(targets.ClusterCacheInfoUpdate.String())
		ev.SetType(event.ClusterCacheInfoUpdate.String())
		err := ev.SetData(cloudevents.ApplicationJSON, "invalid-json-data")
		require.NoError(t, err)

		// Create a server with fake client
		fac := kube.NewKubernetesFakeClientWithApps("argocd")
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		err = s.processClusterCacheInfoUpdateEvent(agentName, &ev)
		assert.Error(t, err)
		assert.ErrorContains(t, err, "failed to unmarshal")
	})

	t.Run("Processes event with correct data", func(t *testing.T) {
		agentName := "unmapped-agent"
		clusterInfo := &event.ClusterCacheInfo{
			ApplicationsCount: 3,
			APIsCount:         6,
			ResourcesCount:    50,
		}

		// Create a event
		ev := cloudevents.NewEvent()
		ev.SetDataSchema(targets.ClusterCacheInfoUpdate.String())
		ev.SetType(event.ClusterCacheInfoUpdate.String())
		ev.SetExtension("eventid", "test-event-456")
		ev.SetExtension("resourceid", "test-resource-456")
		err := ev.SetData(cloudevents.ApplicationJSON, clusterInfo)
		require.NoError(t, err)

		// Create a server with fake client
		fac := kube.NewKubernetesFakeClientWithApps("argocd")
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey(), WithRedisProxyDisabled())
		require.NoError(t, err)
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		err = s.processClusterCacheInfoUpdateEvent(agentName, &ev)

		// Should get error about agent not being mapped, the error is expected
		// as goal of this test is to verify only processClusterCacheInfoUpdateEvent logic
		assert.Error(t, err)
		assert.ErrorContains(t, err, "not mapped to any cluster")
	})
}

// These tests cover the ownership checks that stop one managed agent from
// addressing another agent's Application through the inbound event path.

const (
	ownerAgent    = "agent-owner"
	attackerAgent = "agent-attacker"
	ownerPrincNs  = "argocd"
)

// ownedApp builds a managed Application that is mapped to agentName via
// spec.destination.name, which is what destination-based mapping routes on.
func ownedApp(name, namespace, agentName string) *v1alpha1.Application {
	return &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL:        "foo",
				Path:           ".",
				TargetRevision: "HEAD",
			},
			Destination: v1alpha1.ApplicationDestination{Name: agentName},
		},
		Status: v1alpha1.ApplicationStatus{
			Sync:   v1alpha1.SyncStatus{Status: v1alpha1.SyncStatusCodeOutOfSync},
			Health: v1alpha1.AppHealthStatus{Status: health.HealthStatusHealthy},
		},
	}
}

// newOwnershipTestServer starts a principal with the given mapping mode and
// the supplied applications already present in its backend.
func newOwnershipTestServer(t *testing.T, ctx context.Context, destinationBasedMapping bool, apps ...*v1alpha1.Application) (*Server, *realkube.KubernetesClient) {
	t.Helper()

	objs := make([]runtime.Object, 0, len(apps))
	for _, a := range apps {
		objs = append(objs, a)
	}

	fac := kube.NewKubernetesFakeClientWithApps(ownerPrincNs, objs...)

	opts := []ServerOption{
		WithGeneratedTokenSigningKey(),
		WithRedisProxyDisabled(),
	}
	if destinationBasedMapping {
		opts = append(opts, WithDestinationBasedMapping(true))
	}

	s, err := NewServer(ctx, fac, ownerPrincNs, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Shutdown() })

	require.NoError(t, s.Start(ctx, make(chan error)))
	return s, fac
}

func statusUpdateEvent(t *testing.T, app *v1alpha1.Application) cloudevents.Event {
	t.Helper()
	ev := cloudevents.NewEvent()
	ev.SetDataSchema("application")
	ev.SetType(event.StatusUpdate.String())
	require.NoError(t, ev.SetData(cloudevents.ApplicationJSON, app))
	return ev
}

func Test_assertManagedAgentOwnsApp(t *testing.T) {
	victim := ownedApp("victim", ownerPrincNs, ownerAgent)

	autonomousApp := ownedApp("auto-app", "agent-autonomous", "some-cluster")
	autonomousApp.Annotations = map[string]string{manager.SourceUIDAnnotation: "uid-1"}

	t.Run("namespace-based mapping skips the check entirely", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, _ := newOwnershipTestServer(t, ctx, false, victim)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)
		s.setAgentMode(attackerAgent, types.AgentModeManaged)

		// Even naming another agent's application is fine here: the caller
		// pins the namespace to the agent name before touching the backend,
		// so the address can never resolve to a foreign application.
		require.NoError(t, s.assertManagedAgentOwnsApp(ctx, attackerAgent, ownerPrincNs, "victim"))
	})

	t.Run("destination-based mapping allows the owning agent", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, _ := newOwnershipTestServer(t, ctx, true, victim)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)

		require.NoError(t, s.assertManagedAgentOwnsApp(ctx, ownerAgent, ownerPrincNs, "victim"))
	})

	t.Run("destination-based mapping rejects a foreign agent", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, _ := newOwnershipTestServer(t, ctx, true, victim)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)
		s.setAgentMode(attackerAgent, types.AgentModeManaged)

		err := s.assertManagedAgentOwnsApp(ctx, attackerAgent, ownerPrincNs, "victim")
		require.Error(t, err)
		assert.True(t, event.IsEventNotAllowed(err), "expected an EventNotAllowed error, got %v", err)
	})

	t.Run("destination-based mapping rejects a managed agent targeting an autonomous app", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, _ := newOwnershipTestServer(t, ctx, true, autonomousApp)
		s.setAgentMode("agent-autonomous", types.AgentModeAutonomous)
		s.setAgentMode(attackerAgent, types.AgentModeManaged)

		err := s.assertManagedAgentOwnsApp(ctx, attackerAgent, "agent-autonomous", "auto-app")
		require.Error(t, err)
		assert.True(t, event.IsEventNotAllowed(err), "expected an EventNotAllowed error, got %v", err)
	})

	t.Run("destination-based mapping surfaces not-found unchanged", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, _ := newOwnershipTestServer(t, ctx, true)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)

		err := s.assertManagedAgentOwnsApp(ctx, ownerAgent, ownerPrincNs, "does-not-exist")
		require.Error(t, err)
		assert.True(t, apierrors.IsNotFound(err), "not-found must stay recognisable to callers, got %v", err)
	})
}

func Test_StatusUpdateOwnership(t *testing.T) {
	t.Run("destination-based mapping rejects a cross-agent status update", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		victim := ownedApp("victim", ownerPrincNs, ownerAgent)
		s, fac := newOwnershipTestServer(t, ctx, true, victim)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)
		s.setAgentMode(attackerAgent, types.AgentModeManaged)

		forged := victim.DeepCopy()
		forged.Status.Health.Status = health.HealthStatusDegraded
		forged.Operation = &v1alpha1.Operation{Sync: &v1alpha1.SyncOperation{}}
		ev := statusUpdateEvent(t, forged)

		err := s.processApplicationEvent(ctx, attackerAgent, &ev)
		require.Error(t, err)
		assert.True(t, event.IsEventNotAllowed(err), "expected an EventNotAllowed error, got %v", err)

		// Neither the status nor the planted operation may have landed.
		after, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(ownerPrincNs).Get(ctx, "victim", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, health.HealthStatusHealthy, after.Status.Health.Status)
		assert.Nil(t, after.Operation)
	})

	t.Run("destination-based mapping accepts the owning agent", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		app := ownedApp("mine", ownerPrincNs, ownerAgent)
		s, fac := newOwnershipTestServer(t, ctx, true, app)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)

		update := app.DeepCopy()
		update.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced
		ev := statusUpdateEvent(t, update)

		require.NoError(t, s.processApplicationEvent(ctx, ownerAgent, &ev))

		after, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(ownerPrincNs).Get(ctx, "mine", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, v1alpha1.SyncStatusCodeSynced, after.Status.Sync.Status)
	})

	t.Run("namespace-based mapping confines a forged namespace to the sender", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// Under namespace-based mapping each agent's apps live in a namespace
		// named after the agent. The attacker names the victim's namespace.
		victim := ownedApp("victim", ownerAgent, ownerAgent)
		attackersOwn := ownedApp("victim", attackerAgent, attackerAgent)

		s, fac := newOwnershipTestServer(t, ctx, false, victim, attackersOwn)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)
		s.setAgentMode(attackerAgent, types.AgentModeManaged)

		forged := victim.DeepCopy()
		forged.Status.Health.Status = health.HealthStatusDegraded
		ev := statusUpdateEvent(t, forged)

		// This succeeds, but the write is pinned into the attacker's own
		// namespace - that pinning is precisely why namespace-based mapping
		// never had this issue, and it must keep working unchanged.
		require.NoError(t, s.processApplicationEvent(ctx, attackerAgent, &ev))

		untouched, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(ownerAgent).Get(ctx, "victim", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, health.HealthStatusHealthy, untouched.Status.Health.Status,
			"the victim's application must not be affected by another agent's status update")

		own, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(attackerAgent).Get(ctx, "victim", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, health.HealthStatusDegraded, own.Status.Health.Status,
			"the agent's own application should still receive the update")
	})
}

func Test_ErrorEventOwnership(t *testing.T) {
	errorEvent := func(t *testing.T, namespace, name string) cloudevents.Event {
		t.Helper()
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.Error.String())
		require.NoError(t, ev.SetData(cloudevents.ApplicationJSON, &event.ErrorData{
			ResourceName:      name,
			ResourceNamespace: namespace,
			Message:           "something went wrong",
		}))
		return ev
	}

	t.Run("destination-based mapping rejects a cross-agent error event", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		victim := ownedApp("victim", ownerPrincNs, ownerAgent)
		s, fac := newOwnershipTestServer(t, ctx, true, victim)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)
		s.setAgentMode(attackerAgent, types.AgentModeManaged)

		ev := errorEvent(t, ownerPrincNs, "victim")
		err := s.processApplicationEvent(ctx, attackerAgent, &ev)
		require.Error(t, err)
		assert.True(t, event.IsEventNotAllowed(err), "expected an EventNotAllowed error, got %v", err)

		after, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(ownerPrincNs).Get(ctx, "victim", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, health.HealthStatusHealthy, after.Status.Health.Status)
		assert.Empty(t, after.Status.Conditions)
	})

	t.Run("destination-based mapping keeps an app that truly lives in the agent namespace", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		app := ownedApp("mine", "argocd-agent", ownerAgent)
		s, fac := newOwnershipTestServer(t, ctx, true, app)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)
		s.setAgentNamespace(ownerAgent, "argocd-agent")

		ev := errorEvent(t, "argocd-agent", "mine")
		require.NoError(t, s.processApplicationEvent(ctx, ownerAgent, &ev))

		after, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications("argocd-agent").Get(ctx, "mine", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, health.HealthStatusDegraded, after.Status.Health.Status)
	})

	t.Run("namespace-based mapping applies the error in the agent namespace", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		app := ownedApp("mine", ownerAgent, ownerAgent)
		s, fac := newOwnershipTestServer(t, ctx, false, app)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)

		ev := errorEvent(t, "argocd", "mine")
		require.NoError(t, s.processApplicationEvent(ctx, ownerAgent, &ev))

		after, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(ownerAgent).Get(ctx, "mine", v1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, health.HealthStatusDegraded, after.Status.Health.Status)
	})
}

func Test_DeleteEventOwnership_ManagedMode(t *testing.T) {
	deleteEvent := func(t *testing.T, app *v1alpha1.Application) cloudevents.Event {
		t.Helper()
		ev := cloudevents.NewEvent()
		ev.SetDataSchema("application")
		ev.SetType(event.Delete.String())
		require.NoError(t, ev.SetData(cloudevents.ApplicationJSON, app))
		return ev
	}

	deletingApp := func(name, namespace, agentName string) *v1alpha1.Application {
		app := ownedApp(name, namespace, agentName)
		app.Finalizers = []string{"resources-finalizer.argocd.argoproj.io"}
		app.DeletionTimestamp = new(v1.Time{Time: time.Now()})
		return app
	}

	t.Run("destination-based mapping rejects a cross-agent delete of a deleting app", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		victim := deletingApp("victim", ownerPrincNs, ownerAgent)
		s, fac := newOwnershipTestServer(t, ctx, true, victim)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)
		s.setAgentMode(attackerAgent, types.AgentModeManaged)

		ev := deleteEvent(t, victim)
		err := s.processApplicationEvent(ctx, attackerAgent, &ev)
		require.Error(t, err)
		assert.True(t, event.IsEventNotAllowed(err), "expected an EventNotAllowed error, got %v", err)

		// The finalizer must survive: stripping it would let the application
		// disappear before the real owner finished cleaning up its cluster.
		after, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(ownerPrincNs).Get(ctx, "victim", v1.GetOptions{})
		require.NoError(t, err)
		assert.NotEmpty(t, after.Finalizers, "a foreign agent must not be able to strip finalizers")
	})

	t.Run("destination-based mapping allows the owning agent to complete a delete", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		app := deletingApp("mine", ownerPrincNs, ownerAgent)
		s, fac := newOwnershipTestServer(t, ctx, true, app)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)

		ev := deleteEvent(t, app)
		require.NoError(t, s.processApplicationEvent(ctx, ownerAgent, &ev))

		_, err := fac.ApplicationsClientset.ArgoprojV1alpha1().Applications(ownerPrincNs).Get(ctx, "mine", v1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "the owning agent's delete should have gone through, got %v", err)
	})

	t.Run("destination-based mapping ignores a delete for an unknown app", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		s, _ := newOwnershipTestServer(t, ctx, true)
		s.setAgentMode(ownerAgent, types.AgentModeManaged)

		ev := deleteEvent(t, ownedApp("ghost", ownerPrincNs, ownerAgent))
		// Not-found must stay a silent no-op, exactly as before the check.
		require.NoError(t, s.processApplicationEvent(ctx, ownerAgent, &ev))
	})
}

func Test_deleteOldPrefixedAppProject(t *testing.T) {
	agentName := "test-agent"
	uid := "uid-1234-abcd"

	autonomousAgentProject := &v1alpha1.AppProject{
		ObjectMeta: v1.ObjectMeta{
			Name:      "sample",
			Namespace: "argocd",
			UID:       k8stypes.UID(uid),
		},
	}

	oldPrincipalProject := &v1alpha1.AppProject{
		ObjectMeta: v1.ObjectMeta{
			Name:      agentName + "-sample",
			Namespace: "argocd",
			Annotations: map[string]string{
				manager.SourceUIDAnnotation: uid,
			},
		},
		Spec: v1alpha1.AppProjectSpec{
			SourceNamespaces: []string{agentName},
		},
	}

	prefixedName, err := appproject.PrefixedName(agentName, "sample")
	require.NoError(t, err)

	principalProject := &v1alpha1.AppProject{
		ObjectMeta: v1.ObjectMeta{
			Name:      prefixedName,
			Namespace: "argocd",
		},
		Spec: v1alpha1.AppProjectSpec{
			SourceNamespaces: []string{agentName},
		},
	}

	t.Run("if old app project exists it gets deleted", func(t *testing.T) {
		fac := kube.NewKubernetesFakeClientWithApps("argocd", oldPrincipalProject, principalProject)
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey())
		require.NoError(t, err)

		err = s.deleteOldPrefixedAppProject(context.Background(), agentName, autonomousAgentProject)
		require.NoError(t, err)

		_, err = fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects("argocd").Get(context.Background(), agentName+"-sample", v1.GetOptions{})
		require.True(t, k8serrors.IsNotFound(err), "the old app project still exists")

		_, err = fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects("argocd").Get(context.Background(), prefixedName, v1.GetOptions{})
		require.NoError(t, err)
	})

	t.Run("if old app project does not exist no error is returned", func(t *testing.T) {
		fac := kube.NewKubernetesFakeClientWithApps("argocd", principalProject)
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey())
		require.NoError(t, err)

		err = s.deleteOldPrefixedAppProject(context.Background(), agentName, autonomousAgentProject)
		require.NoError(t, err)

		_, err = fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects("argocd").Get(context.Background(), prefixedName, v1.GetOptions{})
		require.NoError(t, err)
	})

	t.Run("process app project event deletes old app project if it exists", func(t *testing.T) {
		fac := kube.NewKubernetesFakeClientWithApps("argocd", oldPrincipalProject)
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey())
		require.NoError(t, err)
		s.setAgentMode(agentName, types.AgentModeAutonomous)

		ev := cloudevents.NewEvent()
		ev.SetDataSchema("appproject")
		ev.SetType(event.Create.String())
		err = ev.SetData(cloudevents.ApplicationJSON, autonomousAgentProject)
		require.NoError(t, err)

		err = s.processAppProjectEvent(context.Background(), agentName, &ev)
		assert.NoError(t, err)

		_, err = fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects("argocd").Get(context.Background(), agentName+"-sample", v1.GetOptions{})
		require.True(t, k8serrors.IsNotFound(err), "the old app project still exists")

		_, err = fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects("argocd").Get(context.Background(), prefixedName, v1.GetOptions{})
		require.NoError(t, err)
	})

	t.Run("if old app project does not have the source namespace of the agent name does not delete it", func(t *testing.T) {
		project := oldPrincipalProject.DeepCopy()
		project.Spec.SourceNamespaces = []string{"not-agent-name"}

		fac := kube.NewKubernetesFakeClientWithApps("argocd", project, principalProject)
		s, err := NewServer(context.Background(), fac, "argocd", WithGeneratedTokenSigningKey())
		require.NoError(t, err)

		err = s.deleteOldPrefixedAppProject(context.Background(), agentName, autonomousAgentProject)
		require.NoError(t, err)

		_, err = fac.ApplicationsClientset.ArgoprojV1alpha1().AppProjects("argocd").Get(context.Background(), agentName+"-sample", v1.GetOptions{})
		require.NoError(t, err)
	})
}
