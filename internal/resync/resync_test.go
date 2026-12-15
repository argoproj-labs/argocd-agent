// Copyright 2025 The argocd-agent Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resync

import (
	"context"
	"fmt"
	"testing"

	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/queue"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

const (
	testAgentName = "test"
)

func Test_ProcessIncomingSyncedResourceList(t *testing.T) {
	resNum := 10
	handler := createFakeHandler(t)

	t.Run("return nil if there are no resources", func(t *testing.T) {
		incoming := &event.RequestSyncedResourceList{
			Checksum: []byte("test"),
		}

		err := handler.ProcessSyncedResourceListRequest(testAgentName, incoming)
		assert.Nil(t, err)
	})

	t.Run("return nil if checksum matches", func(t *testing.T) {
		for i := range resNum {
			name := fmt.Sprintf("test-%d", i)
			testResource := resources.ResourceKey{
				Name:      name,
				Namespace: name,
				Kind:      "Application",
				UID:       name,
			}
			handler.resources.Add(testResource)
		}

		expChecksum := handler.resources.Checksum()

		incoming := &event.RequestSyncedResourceList{
			Checksum: expChecksum,
		}

		err := handler.ProcessSyncedResourceListRequest(testAgentName, incoming)
		assert.Nil(t, err)

		assert.Zero(t, handler.sendQ.Len())
	})

	t.Run("send SyncedResource event for all resources if the checksum doesn't match", func(t *testing.T) {
		testResources := make([]resources.ResourceKey, resNum)
		for i := range resNum {
			name := fmt.Sprintf("test-%d", i)
			testResource := resources.ResourceKey{
				Name:      name,
				Namespace: name,
				Kind:      "Application",
				UID:       name,
			}
			handler.resources.Add(testResource)
			testResources[i] = testResource
		}

		incoming := &event.RequestSyncedResourceList{
			Checksum: []byte("random"),
		}

		err := handler.ProcessSyncedResourceListRequest(testAgentName, incoming)
		assert.Nil(t, err)

		assert.Equal(t, handler.sendQ.Len(), resNum)

		for range resNum {
			ev, shutdown := handler.sendQ.Get()
			assert.False(t, shutdown)
			assert.Equal(t, event.ResponseSyncedResource.String(), ev.Type())
		}
	})
}

func Test_ProcessIncomingSyncedResource(t *testing.T) {
	handler := createFakeHandler(t)

	t.Run("create request update without checksum if resource not found", func(t *testing.T) {
		incoming := &event.SyncedResource{
			Name:      "test-app",
			Namespace: "default",
			Kind:      "Application",
			UID:       "test-uid",
		}

		err := handler.ProcessIncomingSyncedResource(context.Background(), incoming, testAgentName)
		assert.Nil(t, err)

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.EventRequestUpdate.String(), ev.Type())

		got := &event.RequestUpdate{}
		err = ev.DataAs(got)
		assert.Nil(t, err)
		assert.Empty(t, got.Checksum)
	})

	t.Run("create request update with checksum if resource exists", func(t *testing.T) {
		resource := fakeUnresApp()
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation: "source-uid",
		})

		gvr, err := getGroupVersionResource("Application")
		assert.Nil(t, err)

		_, err = handler.dynClient.Resource(gvr).Namespace("default").
			Create(context.Background(), resource, v1.CreateOptions{})
		assert.Nil(t, err)

		incoming := &event.SyncedResource{
			Name:      "test-app",
			Namespace: "default",
			Kind:      "Application",
			UID:       "test-uid",
		}

		err = handler.ProcessIncomingSyncedResource(context.Background(), incoming, testAgentName)
		assert.Nil(t, err)

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.EventRequestUpdate.String(), ev.Type())

		got := &event.RequestUpdate{}
		err = ev.DataAs(got)
		assert.Nil(t, err)
		checksum, err := generateSpecChecksum(resource)
		assert.Nil(t, err)
		assert.Equal(t, checksum, got.Checksum)
	})
}

func Test_ProcessIncomingSyncedResource_MissingSourceUID(t *testing.T) {
	gvr, err := getGroupVersionResource("Application")
	require.Nil(t, err)

	newHandlerWithFlag := func(t *testing.T, ignore bool) *RequestHandler {
		t.Helper()
		h := createFakeHandler(t)
		h.WithIgnoreUnmanagedApps(ignore)
		return h
	}

	setupApp := func(t *testing.T, h *RequestHandler, withAnnotation bool) {
		t.Helper()
		resource := fakeUnresApp()
		if withAnnotation {
			resource.SetAnnotations(map[string]string{manager.SourceUIDAnnotation: "source-uid"})
		}
		_, err := h.dynClient.Resource(gvr).Namespace("default").Create(context.Background(), resource, v1.CreateOptions{})
		require.Nil(t, err)
	}

	incoming := &event.SyncedResource{
		Name:      "test-app",
		Namespace: "default",
		Kind:      "Application",
		UID:       "test-uid",
	}

	t.Run("flag disabled: missing source-uid returns wrapped sentinel error", func(t *testing.T) {
		h := newHandlerWithFlag(t, false)
		setupApp(t, h, false)

		err := h.ProcessIncomingSyncedResource(context.Background(), incoming, testAgentName)
		assert.ErrorIs(t, err, ErrSourceUIDNotFound)
		assert.Equal(t, 0, h.sendQ.Len())
	})

	t.Run("flag enabled: missing source-uid suppresses error and sends nothing", func(t *testing.T) {
		h := newHandlerWithFlag(t, true)
		setupApp(t, h, false)

		err := h.ProcessIncomingSyncedResource(context.Background(), incoming, testAgentName)
		assert.Nil(t, err)
		assert.Equal(t, 0, h.sendQ.Len())
	})

	t.Run("flag enabled: present source-uid still sends request update", func(t *testing.T) {
		h := newHandlerWithFlag(t, true)
		setupApp(t, h, true)

		err := h.ProcessIncomingSyncedResource(context.Background(), incoming, testAgentName)
		assert.Nil(t, err)
		assert.Equal(t, 1, h.sendQ.Len())
	})
}

func Test_ProcessIncomingResourceResyncRequest(t *testing.T) {
	handler := createFakeHandler(t)

	t.Run("send request updates for all resources", func(t *testing.T) {
		resource := fakeUnresApp()
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation: "source-uid",
		})

		gvr, err := getGroupVersionResource("Application")
		assert.Nil(t, err)

		_, err = handler.dynClient.Resource(gvr).Namespace("default").
			Create(context.Background(), resource, v1.CreateOptions{})
		assert.Nil(t, err)

		handler.resources.Add(resources.ResourceKey{
			Name:      "test-app",
			Namespace: "default",
			Kind:      "Application",
			UID:       "test-uid",
		})

		err = handler.ProcessIncomingResourceResyncRequest(context.Background(), testAgentName)
		assert.Nil(t, err)

		assert.Equal(t, 1, handler.sendQ.Len())
		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.EventRequestUpdate.String(), ev.Type())
		got := &event.RequestUpdate{}
		err = ev.DataAs(got)
		assert.Nil(t, err)
		checksum, err := generateSpecChecksum(resource)
		assert.Nil(t, err)
		assert.Equal(t, checksum, got.Checksum)
	})
}

func Test_generateSpecChecksum(t *testing.T) {
	t.Run("generate checksum for valid resource", func(t *testing.T) {
		resource := fakeUnresApp()

		checksum, err := generateSpecChecksum(resource)
		assert.Nil(t, err)
		assert.NotNil(t, checksum)
	})

	t.Run("return error if spec field is missing", func(t *testing.T) {
		resource := fakeUnresApp()
		delete(resource.Object, "spec")

		_, err := generateSpecChecksum(resource)
		assert.NotNil(t, err)
		assert.Equal(t, "spec field not found for resource: test-app", err.Error())
	})

	t.Run("return error if spec field is not a map", func(t *testing.T) {
		resource := fakeUnresApp()
		resource.Object["spec"] = "invalid-spec"

		_, err := generateSpecChecksum(resource)
		assert.NotNil(t, err)
		assert.Equal(t, "unable to convert the spec object of Application:test-app to a map", err.Error())
	})

	t.Run("generate checksum for resource with destination field", func(t *testing.T) {
		resource := fakeUnresApp()
		resource.Object["spec"] = map[string]any{
			"project":     "default",
			"destination": "in-cluster",
		}

		checksum, err := generateSpecChecksum(resource)
		assert.Nil(t, err)
		assert.NotNil(t, checksum)
	})
}

// Test_resourceChecksum covers the annotations going into the checksum. A
// spec-only checksum reports two sides that differ purely in a mirrored
// annotation as identical, and resync is the only thing that would otherwise
// notice such drift after a restart: the agent caches whatever it finds
// locally as the desired state, so the drift becomes permanent.
func Test_resourceChecksum(t *testing.T) {
	const mirrored = common.AnnotationKeyAppSkipReconcile

	filter := manager.NewAnnotationFilter(nil)
	sum := func(t *testing.T, anns map[string]string) ([]byte, []byte) {
		t.Helper()
		res := fakeUnresApp()
		res.SetAnnotations(anns)
		specOnly, err := generateSpecChecksum(res)
		require.NoError(t, err)
		withAnnotations, err := resourceChecksum(res, filter.MirrorOnly(res.GetAnnotations()))
		require.NoError(t, err)
		return specOnly, withAnnotations
	}

	plainSpec, plain := sum(t, nil)
	setSpec, set := sum(t, map[string]string{mirrored: "true"})
	driftedSpec, drifted := sum(t, map[string]string{mirrored: "false"})
	localSpec, local := sum(t, map[string]string{mirrored: "true", "example.com/local": "yes"})

	t.Run("a mirrored annotation changes the checksum", func(t *testing.T) {
		assert.NotEqual(t, plain, set, "setting a mirrored annotation is a difference")
		assert.NotEqual(t, set, drifted, "changing its value is a difference")

		// The spec-only checksum is what resync used to compare, and it is
		// blind to both: that is the drift it never reported.
		assert.Equal(t, plainSpec, setSpec)
		assert.Equal(t, setSpec, driftedSpec)
	})

	t.Run("an annotation that never travels is not drift", func(t *testing.T) {
		assert.Equal(t, set, local)
		assert.Equal(t, setSpec, localSpec)
	})

	t.Run("a resource with no mirrored annotations keeps the spec checksum", func(t *testing.T) {
		assert.Equal(t, plainSpec, plain,
			"peers must only ever disagree over resources that carry a mirrored annotation")
	})

	t.Run("only Application annotations are considered", func(t *testing.T) {
		r := &RequestHandler{annotationFilter: filter}
		app := fakeUnresApp()
		app.SetAnnotations(map[string]string{mirrored: "true"})
		assert.Equal(t, map[string]string{mirrored: "true"}, r.mirroredAnnotations(app))

		project := fakeUnresAppProject("default", nil)
		project.SetAnnotations(map[string]string{mirrored: "true"})
		assert.Nil(t, r.mirroredAnnotations(project))

		// A handler without a filter behaves as it always has.
		assert.Nil(t, (&RequestHandler{}).mirroredAnnotations(app))
	})
}

func Test_newRequestUpdateFromObject(t *testing.T) {
	t.Run("return ErrSourceUIDNotFound when annotation missing", func(t *testing.T) {
		resource := fakeUnresApp()

		_, err := newRequestUpdateFromObject(resource, "Application", "argocd", nil)
		assert.ErrorIs(t, err, ErrSourceUIDNotFound)
	})

	t.Run("return ErrSourceUIDNotFound when annotations nil", func(t *testing.T) {
		resource := fakeUnresApp()
		resource.SetAnnotations(nil)

		_, err := newRequestUpdateFromObject(resource, "Application", "argocd", nil)
		assert.ErrorIs(t, err, ErrSourceUIDNotFound)
	})

	t.Run("return request update when annotation present", func(t *testing.T) {
		resource := fakeUnresApp()
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation: "source-uid-123",
		})

		reqUpdate, err := newRequestUpdateFromObject(resource, "Application", "argocd", nil)
		assert.Nil(t, err)
		assert.NotNil(t, reqUpdate)
		assert.Equal(t, "test-app", reqUpdate.Name)
		assert.Equal(t, "default", reqUpdate.Namespace)
		assert.Equal(t, "Application", reqUpdate.Kind)
		assert.Equal(t, "source-uid-123", reqUpdate.UID)
		assert.NotEmpty(t, reqUpdate.Checksum)
	})

	t.Run("no remap without peerNamespace", func(t *testing.T) {
		resource := fakeUnresApp()
		resource.SetNamespace("argocd-agent")
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation:         "source-uid-123",
			manager.NamespaceRemappedAnnotation: "true",
		})

		reqUpdate, err := newRequestUpdateFromObject(resource, "Application", "", nil)
		assert.NotNil(t, err)
		assert.Nil(t, reqUpdate)
		assert.Contains(t, err.Error(), "peer namespace is not set, cannot remap application test-app")
	})

	t.Run("remaps namespace when peerNamespace and annotation present", func(t *testing.T) {
		resource := fakeUnresApp()
		resource.SetNamespace("argocd-agent")
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation:         "source-uid-123",
			manager.NamespaceRemappedAnnotation: "true",
		})

		reqUpdate, err := newRequestUpdateFromObject(resource, "Application", "argocd", nil)
		assert.Nil(t, err)
		assert.NotNil(t, reqUpdate)
		assert.Equal(t, "argocd", reqUpdate.Namespace, "should remap to peerNamespace")
	})

	t.Run("no remap for non-Application kind even with annotation", func(t *testing.T) {
		resource := fakeUnresApp()
		resource.SetNamespace("argocd-agent")
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation:         "source-uid-123",
			manager.NamespaceRemappedAnnotation: "true",
		})

		reqUpdate, err := newRequestUpdateFromObject(resource, "AppProject", "argocd", nil)
		assert.Nil(t, err)
		assert.NotNil(t, reqUpdate)
		assert.Equal(t, "argocd-agent", reqUpdate.Namespace, "non-Application kinds should not be remapped")
	})
}

func Test_sendRequestUpdate(t *testing.T) {
	ctx := context.Background()

	t.Run("skip resource without source UID annotation when ignore flag enabled", func(t *testing.T) {
		handler := createFakeHandler(t).WithIgnoreUnmanagedApps(true)

		resource := fakeUnresApp()

		gvr, err := getGroupVersionResource("Application")
		assert.Nil(t, err)

		_, err = handler.dynClient.Resource(gvr).Namespace("default").
			Create(ctx, resource, v1.CreateOptions{})
		assert.Nil(t, err)

		err = handler.sendRequestUpdate(ctx, resources.ResourceKey{
			Name:      "test-app",
			Namespace: "default",
			Kind:      "Application",
			UID:       "test-uid",
		})

		assert.Nil(t, err)
		assert.Zero(t, handler.sendQ.Len())
	})

	t.Run("error on resource without source UID annotation when ignore flag disabled", func(t *testing.T) {
		handler := createFakeHandler(t)

		resource := fakeUnresApp()

		gvr, err := getGroupVersionResource("Application")
		assert.Nil(t, err)

		_, err = handler.dynClient.Resource(gvr).Namespace("default").
			Create(ctx, resource, v1.CreateOptions{})
		assert.Nil(t, err)

		err = handler.sendRequestUpdate(ctx, resources.ResourceKey{
			Name:      "test-app",
			Namespace: "default",
			Kind:      "Application",
			UID:       "test-uid",
		})

		assert.NotNil(t, err)
		assert.Contains(t, err.Error(), "source UID annotation not found")
	})

	t.Run("send request update for resource with source UID annotation", func(t *testing.T) {
		handler := createFakeHandler(t)

		resource := fakeUnresApp()
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation: "source-uid",
		})

		gvr, err := getGroupVersionResource("Application")
		assert.Nil(t, err)

		_, err = handler.dynClient.Resource(gvr).Namespace("default").
			Create(ctx, resource, v1.CreateOptions{})
		assert.Nil(t, err)

		err = handler.sendRequestUpdate(ctx, resources.ResourceKey{
			Name:      "test-app",
			Namespace: "default",
			Kind:      "Application",
			UID:       "test-uid",
		})

		assert.Nil(t, err)
		assert.Equal(t, 1, handler.sendQ.Len())

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.EventRequestUpdate.String(), ev.Type())
	})

	t.Run("return error for non-existent resource", func(t *testing.T) {
		handler := createFakeHandler(t)

		err := handler.sendRequestUpdate(ctx, resources.ResourceKey{
			Name:      "non-existent",
			Namespace: "default",
			Kind:      "Application",
			UID:       "test-uid",
		})

		assert.NotNil(t, err)
		assert.Contains(t, err.Error(), "failed to get resource")
	})
}

func Test_SendRequestUpdates(t *testing.T) {
	ctx := context.Background()

	t.Run("skip resources without source UID when ignore flag enabled", func(t *testing.T) {
		handler := createFakeHandler(t).WithIgnoreUnmanagedApps(true)

		gvr, err := getGroupVersionResource("Application")
		assert.Nil(t, err)

		resourceWithAnnotation := fakeUnresApp()
		resourceWithAnnotation.SetName("app-with-annotation")
		resourceWithAnnotation.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation: "source-uid",
		})
		_, err = handler.dynClient.Resource(gvr).Namespace("default").
			Create(ctx, resourceWithAnnotation, v1.CreateOptions{})
		assert.Nil(t, err)

		resourceWithoutAnnotation := fakeUnresApp()
		resourceWithoutAnnotation.SetName("app-without-annotation")
		_, err = handler.dynClient.Resource(gvr).Namespace("default").
			Create(ctx, resourceWithoutAnnotation, v1.CreateOptions{})
		assert.Nil(t, err)

		handler.resources.Add(resources.ResourceKey{
			Name:      "app-with-annotation",
			Namespace: "default",
			Kind:      "Application",
			UID:       "uid-1",
		})
		handler.resources.Add(resources.ResourceKey{
			Name:      "app-without-annotation",
			Namespace: "default",
			Kind:      "Application",
			UID:       "uid-2",
		})

		handler.SendRequestUpdates(ctx)

		assert.Equal(t, 1, handler.sendQ.Len())

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.EventRequestUpdate.String(), ev.Type())

		got := &event.RequestUpdate{}
		err = ev.DataAs(got)
		assert.Nil(t, err)
		assert.Equal(t, "app-with-annotation", got.Name)
	})

	t.Run("skip all unmanaged resources when ignore flag enabled", func(t *testing.T) {
		handler := createFakeHandler(t).WithIgnoreUnmanagedApps(true)

		gvr, err := getGroupVersionResource("Application")
		assert.Nil(t, err)

		for i := range 3 {
			resource := fakeUnresApp()
			resource.SetName(fmt.Sprintf("unmanaged-app-%d", i))
			_, err = handler.dynClient.Resource(gvr).Namespace("default").
				Create(ctx, resource, v1.CreateOptions{})
			assert.Nil(t, err)

			handler.resources.Add(resources.ResourceKey{
				Name:      fmt.Sprintf("unmanaged-app-%d", i),
				Namespace: "default",
				Kind:      "Application",
				UID:       fmt.Sprintf("uid-%d", i),
			})
		}

		handler.SendRequestUpdates(ctx)

		assert.Zero(t, handler.sendQ.Len())
	})
}

func Test_ProcessRequestUpdateEvent(t *testing.T) {
	ctx := context.Background()
	handler := createFakeHandler(t)
	handler.namespace = "default"

	t.Run("return nil if resource exists and checksum matches", func(t *testing.T) {
		resource := fakeUnresApp()

		gvr, err := getGroupVersionResource("Application")
		assert.Nil(t, err)

		_, err = handler.dynClient.Resource(gvr).Namespace("default").Create(ctx, resource, v1.CreateOptions{})
		assert.Nil(t, err)

		checksum, err := generateSpecChecksum(resource)
		assert.Nil(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      "test-app",
			Namespace: "default",
			Kind:      "Application",
			Checksum:  checksum,
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeAutonomous, reqUpdate)
		assert.Nil(t, err)
		assert.Zero(t, handler.sendQ.Len())

		err = handler.dynClient.Resource(gvr).Namespace("default").Delete(ctx, resource.GetName(), v1.DeleteOptions{})
		assert.Nil(t, err)
	})

	t.Run("send delete event if resource does not exist", func(t *testing.T) {
		reqUpdate := &event.RequestUpdate{
			Name:      "non-existent-app",
			Namespace: "default",
			Kind:      "Application",
		}

		err := handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeAutonomous, reqUpdate)
		assert.Nil(t, err)

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.Delete.String(), ev.Type())
	})

	t.Run("send spec update event if checksum does not match", func(t *testing.T) {
		resource := fakeUnresApp()

		gvr, err := getGroupVersionResource("Application")
		assert.Nil(t, err)

		_, err = handler.dynClient.Resource(gvr).Namespace("default").Create(ctx, resource, v1.CreateOptions{})
		assert.Nil(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      "test-app",
			Namespace: "default",
			Kind:      "Application",
			Checksum:  []byte("invalid-checksum"),
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeAutonomous, reqUpdate)
		assert.Nil(t, err)

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())

		err = handler.dynClient.Resource(gvr).Namespace("default").Delete(ctx, resource.GetName(), v1.DeleteOptions{})
		assert.Nil(t, err)
	})
}

func Test_ProcessRequestUpdateEvent_AppProject(t *testing.T) {
	ctx := context.Background()
	gvr, err := getGroupVersionResource("AppProject")
	require.NoError(t, err)

	sendSpecUpdate := func(t *testing.T, handler *RequestHandler, mode types.AgentMode, res *unstructured.Unstructured) *v1alpha1.AppProject {
		t.Helper()
		_, err := handler.dynClient.Resource(gvr).Namespace(handler.namespace).Create(ctx, res, v1.CreateOptions{})
		require.NoError(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      res.GetName(),
			Namespace: handler.namespace,
			Kind:      "AppProject",
			Checksum:  []byte("invalid-checksum"),
		}
		require.NoError(t, handler.ProcessRequestUpdateEvent(ctx, testAgentName, mode, reqUpdate))
		require.Equal(t, 1, handler.sendQ.Len())

		ev, shutdown := handler.sendQ.Get()
		require.False(t, shutdown)
		require.Equal(t, event.SpecUpdate.String(), ev.Type())
		got := &v1alpha1.AppProject{}
		require.NoError(t, ev.DataAs(got))
		return got
	}

	// The principal translates the destinations of an autonomous agent's
	// AppProject itself, so the agent must send them exactly as they are on
	// its own cluster, even when they don't name the agent.
	t.Run("autonomous agent resync keeps the destinations of its AppProject", func(t *testing.T) {
		destinations := []v1alpha1.ApplicationDestination{
			{Server: "https://kubernetes.default.svc", Namespace: "*"},
			{Name: "in-cluster", Namespace: "guestbook"},
		}
		handler := createFakeHandler(t)

		got := sendSpecUpdate(t, handler, types.AgentModeAutonomous, fakeUnresAppProject("p1", destinations))
		assert.Equal(t, destinations, got.Spec.Destinations)
	})

	// The principal only sends the destinations that are relevant to a managed
	// agent, rewritten to the agent's local cluster.
	t.Run("principal resync sends the destinations of the managed agent", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.role = manager.ManagerRolePrincipal

		got := sendSpecUpdate(t, handler, types.AgentModeManaged, fakeUnresAppProject("p1", []v1alpha1.ApplicationDestination{
			{Name: testAgentName, Server: "*", Namespace: "apps"},
			{Name: "other-agent", Server: "*", Namespace: "apps"},
		}))
		assert.Equal(t, []v1alpha1.ApplicationDestination{
			{Name: "in-cluster", Server: "https://kubernetes.default.svc", Namespace: "apps"},
		}, got.Spec.Destinations)
	})
}

func Test_generateSpecChecksum_ConfigMap(t *testing.T) {
	t.Run("generate checksum for ConfigMap using data field", func(t *testing.T) {
		resource := fakeUnresGPGKey()

		checksum, err := generateSpecChecksum(resource)
		assert.Nil(t, err)
		assert.NotNil(t, checksum)
	})

	t.Run("generate checksum for ConfigMap with no data field", func(t *testing.T) {
		resource := fakeUnresGPGKey()
		delete(resource.Object, "data")

		checksum, err := generateSpecChecksum(resource)
		assert.Nil(t, err)
		assert.NotNil(t, checksum)
	})

	t.Run("return error if data field is missing for Secret", func(t *testing.T) {
		resource := &unstructured.Unstructured{}
		resource.SetGroupVersionKind(schema.GroupVersionKind{
			Group: "", Version: "v1", Kind: "Secret",
		})
		resource.SetName("test-secret")
		resource.SetNamespace("argocd")

		_, err := generateSpecChecksum(resource)
		assert.NotNil(t, err)
		assert.Contains(t, err.Error(), "data field not found")
	})
}

func Test_sendRequestUpdate_GPGKey(t *testing.T) {
	ctx := context.Background()

	t.Run("send request update for GPGKey resource", func(t *testing.T) {
		handler := createFakeHandler(t)

		resource := fakeUnresGPGKey()
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation: "source-uid",
		})

		gvr, err := getGroupVersionResource("GPGKey")
		assert.Nil(t, err)

		_, err = handler.dynClient.Resource(gvr).Namespace("argocd").
			Create(ctx, resource, v1.CreateOptions{})
		assert.Nil(t, err)

		err = handler.sendRequestUpdate(ctx, resources.ResourceKey{
			Name:      "argocd-gpg-keys-cm",
			Namespace: "argocd",
			Kind:      "GPGKey",
			UID:       "gpg-uid",
		})

		assert.Nil(t, err)
		assert.Equal(t, 1, handler.sendQ.Len())

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.EventRequestUpdate.String(), ev.Type())
	})
}

func Test_ProcessRequestUpdateEvent_GPGKey(t *testing.T) {
	ctx := context.Background()

	t.Run("return nil if GPGKey exists and checksum matches", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.namespace = "argocd"

		resource := fakeUnresGPGKey()

		gvr, err := getGroupVersionResource("GPGKey")
		assert.Nil(t, err)

		_, err = handler.dynClient.Resource(gvr).Namespace("argocd").Create(ctx, resource, v1.CreateOptions{})
		assert.Nil(t, err)

		checksum, err := generateSpecChecksum(resource)
		assert.Nil(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      "argocd-gpg-keys-cm",
			Namespace: "argocd",
			Kind:      "GPGKey",
			Checksum:  checksum,
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeAutonomous, reqUpdate)
		assert.Nil(t, err)
		assert.Zero(t, handler.sendQ.Len())
	})

	t.Run("send delete event if GPGKey does not exist", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.namespace = "argocd"

		reqUpdate := &event.RequestUpdate{
			Name:      "non-existent-gpg-keys",
			Namespace: "argocd",
			Kind:      "GPGKey",
		}

		err := handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeAutonomous, reqUpdate)
		assert.Nil(t, err)

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.Delete.String(), ev.Type())
	})

	t.Run("send spec update event if GPGKey checksum does not match", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.namespace = "argocd"

		resource := fakeUnresGPGKey()

		gvr, err := getGroupVersionResource("GPGKey")
		assert.Nil(t, err)

		_, err = handler.dynClient.Resource(gvr).Namespace("argocd").Create(ctx, resource, v1.CreateOptions{})
		assert.Nil(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      "argocd-gpg-keys-cm",
			Namespace: "argocd",
			Kind:      "GPGKey",
			Checksum:  []byte("invalid-checksum"),
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeAutonomous, reqUpdate)
		assert.Nil(t, err)

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
	})
}

func Test_ProcessRequestUpdateEvent_PeerNamespaceRemap(t *testing.T) {
	ctx := context.Background()
	gvr, err := getGroupVersionResource("Application")
	require.Nil(t, err)

	t.Run("annotation-resolved namespace finds app on principal", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.role = manager.ManagerRolePrincipal
		handler.namespace = "argocd"
		handler.destinationBasedMapping = true
		handler.peerNamespace = "argocd-agent"

		resource := fakeUnresApp()
		resource.SetNamespace("argocd")
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation: "source-uid",
		})
		_, err := handler.dynClient.Resource(gvr).Namespace("argocd").Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		checksum, err := generateSpecChecksum(resource)
		require.Nil(t, err)

		// newRequestUpdateFromObject resolves the original-namespace annotation,
		// so the RequestUpdate already carries the correct principal namespace.
		reqUpdate := &event.RequestUpdate{
			Name:      "test-app",
			Namespace: "argocd",
			Kind:      "Application",
			Checksum:  checksum,
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeManaged, reqUpdate)
		assert.Nil(t, err)
		assert.Zero(t, handler.sendQ.Len(), "checksum matches, nothing to send")
	})

	t.Run("principal sends delete when app truly missing after remap", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.role = manager.ManagerRolePrincipal
		handler.namespace = "argocd"
		handler.destinationBasedMapping = true
		handler.peerNamespace = "argocd-agent"

		// The agent's newRequestUpdateFromObject resolves the
		// OriginalNamespaceAnnotation, so the RequestUpdate arrives with
		// the principal-side namespace ("argocd"), not the agent's local one.
		reqUpdate := &event.RequestUpdate{
			Name:      "missing-app",
			Namespace: "argocd",
			Kind:      "Application",
		}

		err := handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeManaged, reqUpdate)
		assert.Nil(t, err)

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.Delete.String(), ev.Type())
	})

	t.Run("principal does not remap tenant namespace", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.role = manager.ManagerRolePrincipal
		handler.namespace = "argocd"
		handler.destinationBasedMapping = true
		handler.peerNamespace = "argocd-agent"

		resource := fakeUnresApp()
		resource.SetNamespace("tenant-apps")
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation: "source-uid",
		})
		_, err := handler.dynClient.Resource(gvr).Namespace("tenant-apps").Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		checksum, err := generateSpecChecksum(resource)
		require.Nil(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      "test-app",
			Namespace: "tenant-apps",
			Kind:      "Application",
			Checksum:  checksum,
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeManaged, reqUpdate)
		assert.Nil(t, err)
		assert.Zero(t, handler.sendQ.Len(), "checksum matches in tenant namespace, nothing to send")
	})

	t.Run("principal does not remap app in agent namespace", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.role = manager.ManagerRolePrincipal
		handler.namespace = "argocd"
		handler.destinationBasedMapping = true
		handler.peerNamespace = "argocd-agent"

		resource := fakeUnresApp()
		resource.SetNamespace("argocd-agent")
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation: "source-uid",
		})
		_, err := handler.dynClient.Resource(gvr).Namespace("argocd-agent").Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		checksum, err := generateSpecChecksum(resource)
		require.Nil(t, err)

		// An app that genuinely lives in the agent's namespace on both
		// sides (no remapping occurred, no annotation) must be looked up
		// in the agent's namespace, not remapped to the principal's.
		reqUpdate := &event.RequestUpdate{
			Name:      "test-app",
			Namespace: "argocd-agent",
			Kind:      "Application",
			Checksum:  checksum,
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeManaged, reqUpdate)
		assert.Nil(t, err)
		assert.Zero(t, handler.sendQ.Len(), "checksum matches in agent namespace, nothing to send")
	})
}

func Test_ProcessIncomingSyncedResource_PeerNamespaceRemap(t *testing.T) {
	ctx := context.Background()
	gvr, err := getGroupVersionResource("Application")
	require.Nil(t, err)

	t.Run("agent remaps principal namespace to its own namespace", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.namespace = "argocd-agent"
		handler.destinationBasedMapping = true
		handler.peerNamespace = "argocd"

		resource := fakeUnresApp()
		resource.SetNamespace("argocd-agent")
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation:         "source-uid",
			manager.NamespaceRemappedAnnotation: "true",
		})
		_, err := handler.dynClient.Resource(gvr).Namespace("argocd-agent").Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		incoming := &event.SyncedResource{
			Name:      "test-app",
			Namespace: "argocd",
			Kind:      "Application",
			UID:       "test-uid",
		}

		err = handler.ProcessIncomingSyncedResource(ctx, incoming, testAgentName)
		assert.Nil(t, err)

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.EventRequestUpdate.String(), ev.Type())

		got := &event.RequestUpdate{}
		err = ev.DataAs(got)
		assert.Nil(t, err)
		assert.NotEmpty(t, got.Checksum, "should have checksum because app was found after remap")
		assert.Equal(t, "argocd", got.Namespace, "emitted RequestUpdate must carry the principal namespace via the annotation")
	})

	t.Run("agent does not remap tenant namespace", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.namespace = "argocd-agent"
		handler.destinationBasedMapping = true
		handler.peerNamespace = "argocd"

		resource := fakeUnresApp()
		resource.SetNamespace("tenant-apps")
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation: "source-uid",
		})
		_, err := handler.dynClient.Resource(gvr).Namespace("tenant-apps").Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		incoming := &event.SyncedResource{
			Name:      "test-app",
			Namespace: "tenant-apps",
			Kind:      "Application",
			UID:       "test-uid",
		}

		err = handler.ProcessIncomingSyncedResource(ctx, incoming, testAgentName)
		assert.Nil(t, err)

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)

		got := &event.RequestUpdate{}
		err = ev.DataAs(got)
		assert.Nil(t, err)
		assert.NotEmpty(t, got.Checksum, "should have checksum because app was found in tenant namespace")
	})
}

func Test_ProcessIncomingSyncedResource_NonAppKindUsesLocalNamespace(t *testing.T) {
	ctx := context.Background()
	gvr, err := getGroupVersionResource("GPGKey")
	require.Nil(t, err)

	t.Run("GPGKey lookup uses local namespace even when peer reports different namespace", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.namespace = "argocd-agent"

		resource := fakeUnresGPGKey()
		resource.SetNamespace("argocd-agent")
		resource.SetAnnotations(map[string]string{
			manager.SourceUIDAnnotation: "source-uid",
		})
		_, err := handler.dynClient.Resource(gvr).Namespace("argocd-agent").Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		// The principal reports the GPG key under its own namespace ("argocd"),
		// but on the agent it lives in "argocd-agent". The lookup must use
		// r.namespace, not the incoming namespace.
		incoming := &event.SyncedResource{
			Name:      "argocd-gpg-keys-cm",
			Namespace: "argocd",
			Kind:      "GPGKey",
			UID:       "gpg-uid",
		}

		err = handler.ProcessIncomingSyncedResource(ctx, incoming, testAgentName)
		assert.Nil(t, err)

		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.EventRequestUpdate.String(), ev.Type())

		got := &event.RequestUpdate{}
		err = ev.DataAs(got)
		assert.Nil(t, err)
		assert.NotEmpty(t, got.Checksum, "should have checksum because GPG key was found in local namespace")
	})
}

func createFakeHandler(t *testing.T) *RequestHandler {
	evs := event.NewEventSource("test")

	agentName := "test"
	queues := queue.NewSendRecvQueues()

	err := queues.Create(agentName)
	assert.Nil(t, err)

	dynClient := fake.NewSimpleDynamicClient(&runtime.Scheme{})
	res := resources.NewResources()
	return NewRequestHandler(dynClient, queues.SendQ(agentName), evs, res, logrus.NewEntry(logrus.New()), manager.ManagerRoleAgent, "argocd")
}

func fakeUnresApp() *unstructured.Unstructured {
	resource := &unstructured.Unstructured{}
	resource.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "argoproj.io",
		Version: "v1alpha1",
		Kind:    "Application",
	})
	resource.SetName("test-app")
	resource.SetNamespace("default")
	resource.SetUID("test-uid")
	resource.Object["spec"] = map[string]any{
		"project": "default",
	}
	return resource
}

func fakeUnresAppProject(name string, destinations []v1alpha1.ApplicationDestination) *unstructured.Unstructured {
	dsts := make([]any, 0, len(destinations))
	for _, d := range destinations {
		dsts = append(dsts, map[string]any{"name": d.Name, "server": d.Server, "namespace": d.Namespace})
	}
	resource := &unstructured.Unstructured{}
	resource.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "argoproj.io",
		Version: "v1alpha1",
		Kind:    "AppProject",
	})
	resource.SetName(name)
	resource.SetNamespace("argocd")
	resource.SetUID("project-uid")
	resource.Object["spec"] = map[string]any{
		"destinations":     dsts,
		"sourceNamespaces": []any{testAgentName},
	}
	return resource
}

func fakeUnresGPGKey() *unstructured.Unstructured {
	resource := &unstructured.Unstructured{}
	resource.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "",
		Version: "v1",
		Kind:    "ConfigMap",
	})
	resource.SetName("argocd-gpg-keys-cm")
	resource.SetNamespace("argocd")
	resource.SetUID("gpg-uid")
	resource.Object["data"] = map[string]any{
		"7AEE18F83AFDEB23": "test-gpg-key-data",
	}
	return resource
}

// destinationOwnerResolver mimics the principal's getAgentNameForApp for
// managed applications under destination-based mapping: the owning agent is
// spec.destination.name.
func destinationOwnerResolver(app *v1alpha1.Application) string {
	return app.Spec.Destination.Name
}

// fakeUnresAppWithDestination builds an unstructured Application in namespace
// that is mapped to destName via spec.destination.name.
func fakeUnresAppWithDestination(name, namespace, destName string) *unstructured.Unstructured {
	resource := fakeUnresApp()
	resource.SetName(name)
	resource.SetNamespace(namespace)
	resource.SetAnnotations(map[string]string{
		manager.SourceUIDAnnotation: "source-uid",
	})
	resource.Object["spec"] = map[string]any{
		"project": "default",
		"destination": map[string]any{
			"name":      destName,
			"namespace": "guestbook",
		},
	}
	return resource
}

// Test_ProcessRequestUpdateEvent_Ownership covers the check that stops a
// managed agent from using a resync request update to read back (and keep
// resyncing) an Application that belongs to a different agent. Under
// destination-based mapping the namespace in the request is agent-supplied
// and therefore does not identify the owner on its own.
func Test_ProcessRequestUpdateEvent_Ownership(t *testing.T) {
	ctx := context.Background()
	gvr, err := getGroupVersionResource("Application")
	require.Nil(t, err)

	const victimAgent = "agent-owner"

	newPrincipalHandler := func(t *testing.T, destinationBasedMapping bool) *RequestHandler {
		handler := createFakeHandler(t)
		handler.role = manager.ManagerRolePrincipal
		handler.namespace = "argocd"
		handler.destinationBasedMapping = destinationBasedMapping
		handler.peerNamespace = "argocd-agent"
		return handler.WithAppOwnerResolver(destinationOwnerResolver)
	}

	t.Run("principal ignores a request update for another agent's application", func(t *testing.T) {
		handler := newPrincipalHandler(t, true)

		// The application lives in a tenant namespace and belongs to
		// victimAgent, not to the requesting agent (testAgentName).
		resource := fakeUnresAppWithDestination("victim-app", "tenant-apps", victimAgent)
		_, err := handler.dynClient.Resource(gvr).Namespace("tenant-apps").Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		// A deliberately mismatched checksum: without the ownership check
		// this would make the principal reply with the full Application spec.
		reqUpdate := &event.RequestUpdate{
			Name:      "victim-app",
			Namespace: "tenant-apps",
			Kind:      "Application",
			Checksum:  []byte("deliberately-wrong"),
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeManaged, reqUpdate)
		assert.Nil(t, err, "an unauthorised request should be handled, not surfaced as an error")

		// The requester is told to drop its stale copy, but must not be sent
		// the owner's spec: a delete event carries only name/namespace/UID.
		require.Equal(t, 1, handler.sendQ.Len())
		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.Delete.String(), ev.Type(),
			"the principal must not leak another agent's Application spec back to the requester")

		leaked := &v1alpha1.Application{}
		require.NoError(t, ev.DataAs(leaked))
		assert.Empty(t, leaked.Spec.Destination.Name, "the delete event must not carry the owner's spec")
		assert.Nil(t, leaked.Spec.Source, "the delete event must not carry the owner's spec")
		assert.Equal(t, "victim-app", leaked.Name)
	})

	t.Run("principal stays silent when the application's owner cannot be determined", func(t *testing.T) {
		handler := newPrincipalHandler(t, true)

		// No destination name: the principal cannot route this Application to
		// anyone, so ownership is inconclusive rather than "someone else's".
		// Deleting on a guess could prune live workloads, so nothing is sent.
		resource := fakeUnresAppWithDestination("unrouted-app", "tenant-apps", "")
		_, err := handler.dynClient.Resource(gvr).Namespace("tenant-apps").Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      "unrouted-app",
			Namespace: "tenant-apps",
			Kind:      "Application",
			Checksum:  []byte("deliberately-wrong"),
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeManaged, reqUpdate)
		assert.Nil(t, err)
		assert.Zero(t, handler.sendQ.Len(),
			"an inconclusive ownership result must not trigger a destructive delete")
	})

	t.Run("principal answers a request update for the agent's own application", func(t *testing.T) {
		handler := newPrincipalHandler(t, true)

		resource := fakeUnresAppWithDestination("own-app", "tenant-apps", testAgentName)
		_, err := handler.dynClient.Resource(gvr).Namespace("tenant-apps").Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      "own-app",
			Namespace: "tenant-apps",
			Kind:      "Application",
			Checksum:  []byte("deliberately-wrong"),
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeManaged, reqUpdate)
		assert.Nil(t, err)

		require.Equal(t, 1, handler.sendQ.Len(), "the owning agent should receive a spec update")
		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
	})

	t.Run("namespace-based mapping is unaffected by the ownership check", func(t *testing.T) {
		handler := newPrincipalHandler(t, false)

		// With namespace-based mapping the lookup namespace is forced to the
		// agent name, so the agent can only ever address its own apps. The
		// destination name is irrelevant here and must not cause a rejection.
		resource := fakeUnresAppWithDestination("own-app", testAgentName, "some-other-cluster")
		_, err := handler.dynClient.Resource(gvr).Namespace(testAgentName).Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      "own-app",
			Namespace: "whatever-the-agent-claims",
			Kind:      "Application",
			Checksum:  []byte("deliberately-wrong"),
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeManaged, reqUpdate)
		assert.Nil(t, err)

		require.Equal(t, 1, handler.sendQ.Len(), "namespace-based mapping must keep working unchanged")
		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
	})

	t.Run("autonomous agent side is never subjected to the check", func(t *testing.T) {
		// ProcessRequestUpdateEvent is shared with autonomous agents, which
		// legitimately receive request updates from the principal. The role
		// guard must keep them out of the ownership check entirely - this is
		// the regression this subtest exists for.
		handler := createFakeHandler(t)
		handler.role = manager.ManagerRoleAgent
		handler.namespace = "argocd"
		handler.destinationBasedMapping = true
		// An agent never has a resolver, but set one that would reject
		// everything to prove the role guard - not the nil check - is what
		// keeps the agent path open.
		handler = handler.WithAppOwnerResolver(func(app *v1alpha1.Application) string { return "never-matches" })

		resource := fakeUnresAppWithDestination("auto-app", "argocd", "some-cluster")
		_, err := handler.dynClient.Resource(gvr).Namespace("argocd").Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      "auto-app",
			Namespace: "argocd",
			Kind:      "Application",
			Checksum:  []byte("deliberately-wrong"),
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeAutonomous, reqUpdate)
		assert.Nil(t, err)

		require.Equal(t, 1, handler.sendQ.Len(),
			"an autonomous agent must still answer request updates from the principal")
		ev, shutdown := handler.sendQ.Get()
		assert.False(t, shutdown)
		assert.Equal(t, event.SpecUpdate.String(), ev.Type())
	})

	t.Run("missing resolver falls back to the previous behaviour", func(t *testing.T) {
		handler := createFakeHandler(t)
		handler.role = manager.ManagerRolePrincipal
		handler.namespace = "argocd"
		handler.destinationBasedMapping = true
		handler.peerNamespace = "argocd-agent"
		// No WithAppOwnerResolver call.

		resource := fakeUnresAppWithDestination("own-app", "tenant-apps", testAgentName)
		_, err := handler.dynClient.Resource(gvr).Namespace("tenant-apps").Create(ctx, resource, v1.CreateOptions{})
		require.Nil(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      "own-app",
			Namespace: "tenant-apps",
			Kind:      "Application",
			Checksum:  []byte("deliberately-wrong"),
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeManaged, reqUpdate)
		assert.Nil(t, err)
		assert.Equal(t, 1, handler.sendQ.Len())
	})

	t.Run("AppProject requests are not affected by the Application check", func(t *testing.T) {
		handler := newPrincipalHandler(t, true)

		appProject := fakeUnresAppProject("default", []v1alpha1.ApplicationDestination{
			{Name: testAgentName, Namespace: "*"},
		})
		projGVR, err := getGroupVersionResource("AppProject")
		require.Nil(t, err)
		_, err = handler.dynClient.Resource(projGVR).Namespace("argocd").Create(ctx, appProject, v1.CreateOptions{})
		require.Nil(t, err)

		reqUpdate := &event.RequestUpdate{
			Name:      "default",
			Namespace: "argocd",
			Kind:      "AppProject",
			Checksum:  []byte("deliberately-wrong"),
		}

		err = handler.ProcessRequestUpdateEvent(ctx, testAgentName, types.AgentModeManaged, reqUpdate)
		assert.Nil(t, err)
		assert.Equal(t, 1, handler.sendQ.Len(), "AppProject resync must keep using its own relevance check")
	})
}

func Test_isApplicationRelevant(t *testing.T) {
	handler := createFakeHandler(t)
	logCtx := handler.log

	t.Run("nil resolver skips the check", func(t *testing.T) {
		res := fakeUnresAppWithDestination("app", "ns", "other-agent")
		owner, relevant, err := handler.isApplicationRelevant(logCtx, testAgentName, res)
		require.Nil(t, err)
		assert.True(t, relevant)
		assert.Empty(t, owner)
	})

	withResolver := createFakeHandler(t).WithAppOwnerResolver(destinationOwnerResolver)

	t.Run("owner matches", func(t *testing.T) {
		res := fakeUnresAppWithDestination("app", "ns", testAgentName)
		owner, relevant, err := withResolver.isApplicationRelevant(logCtx, testAgentName, res)
		require.Nil(t, err)
		assert.True(t, relevant)
		assert.Equal(t, testAgentName, owner)
	})

	t.Run("owner differs", func(t *testing.T) {
		res := fakeUnresAppWithDestination("app", "ns", "other-agent")
		owner, relevant, err := withResolver.isApplicationRelevant(logCtx, testAgentName, res)
		require.Nil(t, err)
		assert.False(t, relevant)
		assert.Equal(t, "other-agent", owner, "a known owner lets the caller send a delete")
	})

	t.Run("empty destination name is never owned", func(t *testing.T) {
		// An Application without a destination name cannot be routed to any
		// agent under destination-based mapping, so it must not be claimable.
		res := fakeUnresAppWithDestination("app", "ns", "")
		owner, relevant, err := withResolver.isApplicationRelevant(logCtx, testAgentName, res)
		require.Nil(t, err)
		assert.False(t, relevant)
		assert.Empty(t, owner, "an empty owner marks the result inconclusive, not someone else's")
	})
}
