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
	"sync/atomic"
	"testing"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	fakeappclient "github.com/argoproj/argo-cd/v3/pkg/client/clientset/versioned/fake"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/argoproj-labs/argocd-agent/internal/auth"
	"github.com/argoproj-labs/argocd-agent/internal/backend"
	backend_mocks "github.com/argoproj-labs/argocd-agent/internal/backend/mocks"
	"github.com/argoproj-labs/argocd-agent/internal/event"
	"github.com/argoproj-labs/argocd-agent/internal/event/targets"
	"github.com/argoproj-labs/argocd-agent/internal/kube"
	"github.com/argoproj-labs/argocd-agent/internal/manager"
	"github.com/argoproj-labs/argocd-agent/internal/manager/application"
	"github.com/argoproj-labs/argocd-agent/internal/manager/appproject"
	"github.com/argoproj-labs/argocd-agent/internal/manager/gpgkey"
	"github.com/argoproj-labs/argocd-agent/internal/manager/repository"
	"github.com/argoproj-labs/argocd-agent/internal/resources"
	"github.com/argoproj-labs/argocd-agent/pkg/types"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	ktypes "k8s.io/apimachinery/pkg/types"
)

func Test_CreateApplication(t *testing.T) {
	a, _ := newAgent(t)
	be := backend_mocks.NewApplication(t)
	var err error
	a.appManager, err = application.NewApplicationManager(be, "argocd", application.WithAllowUpsert(true))
	require.NoError(t, err)
	require.NotNil(t, a)
	app := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{
		Name:      "test",
		Namespace: "default",
		OwnerReferences: []v1.OwnerReference{
			{
				APIVersion: "argoproj.io/v1alpha1",
				Kind:       "ApplicationSet",
				Name:       "owner",
				UID:        "uid-1",
			},
		},
	}}
	t.Run("Discard event in unmanaged mode", func(t *testing.T) {
		napp, err := a.createApplication(app, "")
		require.Nil(t, napp)
		require.ErrorContains(t, err, "not in managed mode")
	})

	t.Run("Discard event because app is already managed", func(t *testing.T) {
		defer a.appManager.Unmanage(app.QualifiedName())
		a.mode = types.AgentModeManaged
		a.appManager.Manage(app.QualifiedName())
		napp, err := a.createApplication(app, "")
		require.ErrorContains(t, err, "is already managed")
		require.Nil(t, napp)
	})

	t.Run("Create application", func(t *testing.T) {
		defer a.appManager.Unmanage(app.QualifiedName())
		a.mode = types.AgentModeManaged
		createMock := be.On("Create", mock.Anything, mock.Anything).Return(&v1alpha1.Application{}, nil)
		defer createMock.Unset()
		napp, err := a.createApplication(app, "")
		require.NoError(t, err)
		require.NotNil(t, napp)
		require.Empty(t, napp.OwnerReferences, "OwnerReferences should not be applied on managed app")
	})

	t.Run("Create application with destination based mapping", func(t *testing.T) {
		defer func() {
			a.destinationBasedMapping = false
			a.createNamespace = false
			a.allowedNamespaces = []string{}
		}()

		a.destinationBasedMapping = true
		a.createNamespace = true
		a.allowedNamespaces = []string{"principal-*"}

		defer a.appManager.Unmanage(app.QualifiedName())
		a.mode = types.AgentModeManaged

		newApp := app.DeepCopy()
		newApp.Namespace = "principal-namespace"

		createMock := be.On("Create", mock.Anything, mock.Anything).Return(newApp, nil)
		defer createMock.Unset()
		napp, err := a.createApplication(newApp, "")
		require.NoError(t, err)
		require.NotNil(t, napp)

		// Ensure that a new namespace is created
		ns, err := a.kubeClient.Clientset.CoreV1().Namespaces().Get(context.Background(), "principal-namespace", v1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, newApp.Namespace, ns.Name)

		require.NotEqual(t, a.namespace, newApp.Namespace)
		require.Equal(t, "principal-namespace", newApp.Namespace, "Namespace should not be modified in destination based mapping")
	})
}

func Test_ProcessIncomingAppWithUIDMismatch(t *testing.T) {
	a, _ := newAgent(t)
	a.context = context.Background()
	a.mode = types.AgentModeManaged
	evs := event.NewEventSource("test")
	var be *backend_mocks.Application
	var getMock, createMock, deleteMock, supportsPatchMock, updateMock *mock.Call

	// incomingApp is the app sent by the principal
	incomingApp := &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{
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
	}}

	// oldApp is the app that is already present on the agent
	oldApp := incomingApp.DeepCopy()

	incomingApp.UID = ktypes.UID("new_uid")

	// createdApp is the app that is finally created on the cluster.
	createdApp := incomingApp.DeepCopy()
	createdApp.UID = ktypes.UID("random_uid")
	createdApp.Annotations = map[string]string{
		// the final version of the app should have the source UID from the incomingApp
		manager.SourceUIDAnnotation: string(incomingApp.UID),
	}

	configureManager := func(t *testing.T, mode manager.ManagerMode) {
		t.Helper()
		oldApp.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		be = backend_mocks.NewApplication(t)
		var err error
		a.appManager, err = application.NewApplicationManager(be, "argocd", application.WithAllowUpsert(true),
			application.WithRole(manager.ManagerRoleAgent), application.WithMode(mode))
		require.NoError(t, err)
		require.NotNil(t, a)

		// Get is used to retrieve the oldApp and compare its UID annotation.
		getMock = be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldApp, nil)

		// Create is used to create the latest version of the app on the agent.
		createMock = be.On("Create", mock.Anything, mock.Anything).Return(createdApp, nil)

		supportsPatchMock = be.On("SupportsPatch").Return(false)
		updateMock = be.On("Update", mock.Anything, mock.Anything).Return(oldApp, nil)

		// Delete is used to delete the oldApp from the agent.
		deleteMock = be.On("Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(nil)
	}

	unsetMocks := func(t *testing.T) {
		t.Helper()
		getMock.Unset()
		createMock.Unset()
		deleteMock.Unset()
		supportsPatchMock.Unset()
		updateMock.Unset()
	}

	t.Run("Create: Old app with diff UID must be deleted before creating the incoming app", func(t *testing.T) {
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		ev := event.New(evs.ApplicationEvent(event.Create, incomingApp), targets.Application)
		err := a.processIncomingApplication(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		// compare the UID, delete old app, and create a new app.
		expectedCalls := []string{"Get", "Get", "Delete", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check if the new app has the updated source UID annotation.
		appInterface := be.Calls[3].ReturnArguments[0]
		latestApp, ok := appInterface.(*v1alpha1.Application)
		require.True(t, ok)
		require.Equal(t, string(incomingApp.UID), latestApp.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Create: Old app with the same UID must be updated", func(t *testing.T) {
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		// The incoming app's UID matches with the UID in the annotation
		newApp := incomingApp.DeepCopy()
		newApp.UID = ktypes.UID("old_uid")
		newApp.Labels = map[string]string{
			"name": "test",
		}

		ev := event.New(evs.ApplicationEvent(event.Create, newApp), targets.Application)
		err := a.processIncomingApplication(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		expectedCalls := []string{"Get", "Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		appInterface := be.Calls[3].ReturnArguments[0]
		latestApp, ok := appInterface.(*v1alpha1.Application)
		require.True(t, ok)
		require.Equal(t, newApp.Labels, latestApp.Labels)
	})

	// The principal deletes the app and immediately creates it again with the
	// same name. The informer cache keeps returning oldApp until it observes
	// the deletion; liveGet is what the cluster returns in the meantime.
	recreateWithStaleCache := func(t *testing.T, liveGet func(name string) (*v1alpha1.Application, error)) (calls []string, err error) {
		t.Helper()
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()
		prevCtx := a.context
		a.context = context.Background()
		defer func() { a.context = prevCtx }()

		getMock.Unset()
		getMock = be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(
			func(ctx context.Context, name, _ string) (*v1alpha1.Application, error) {
				if forUpdate, _ := ctx.Value(backend.ForUpdateContextKey).(bool); forUpdate {
					return liveGet(name)
				}
				return oldApp, nil
			}, nil)

		deletedApp := oldApp.DeepCopy()
		deletedApp.UID = ktypes.UID("old_uid")
		ev := event.New(evs.ApplicationEvent(event.Delete, deletedApp), targets.Application)
		require.NoError(t, a.processIncomingApplication(ev))
		deleteCallIdx := len(be.Calls)

		ev = event.New(evs.ApplicationEvent(event.Create, incomingApp), targets.Application)
		err = a.processIncomingApplication(ev)
		for _, call := range be.Calls[deleteCallIdx:] {
			calls = append(calls, call.Method)
		}
		if err == nil {
			require.True(t, a.appManager.IsManaged(incomingApp.QualifiedName()))
			created, ok := be.Calls[len(be.Calls)-1].Arguments[1].(*v1alpha1.Application)
			require.True(t, ok)
			require.Equal(t, string(incomingApp.UID), created.Annotations[manager.SourceUIDAnnotation])
		}
		return calls, err
	}

	t.Run("Create: Re-created app must be created when the informer cache still holds the deleted app", func(t *testing.T) {
		calls, err := recreateWithStaleCache(t, func(name string) (*v1alpha1.Application, error) {
			return nil, kerrors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "application"}, name)
		})
		require.NoError(t, err)
		require.Equal(t, []string{"Get", "Get", "Create"}, calls)
	})

	t.Run("Create: Unmanaged app still present in the cluster must not be deleted", func(t *testing.T) {
		calls, err := recreateWithStaleCache(t, func(string) (*v1alpha1.Application, error) {
			return oldApp, nil
		})
		require.ErrorContains(t, err, "is not managed")
		require.NotContains(t, calls, "Delete")
		require.NotContains(t, calls, "Create")
	})

	t.Run("Create: Error reading the app from the cluster must be returned", func(t *testing.T) {
		calls, err := recreateWithStaleCache(t, func(string) (*v1alpha1.Application, error) {
			return nil, kerrors.NewTooManyRequests("slow down", 1)
		})
		require.True(t, kerrors.IsTooManyRequests(err))
		require.NotContains(t, calls, "Delete")
		require.NotContains(t, calls, "Create")
	})

	// deleteWithLiveGet processes a Delete event for deleted, sent by the
	// principal with principalUID, while liveGet returns what the cluster holds.
	deleteWithLiveGet := func(t *testing.T, principalUID string, deleted *v1alpha1.Application, liveGet func() (*v1alpha1.Application, error)) (calls []string, managed bool, err error) {
		t.Helper()
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()
		prevCtx := a.context
		a.context = context.Background()
		defer func() { a.context = prevCtx }()

		getMock.Unset()
		getMock = be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(
			func(ctx context.Context, _, _ string) (*v1alpha1.Application, error) {
				if forUpdate, _ := ctx.Value(backend.ForUpdateContextKey).(bool); forUpdate {
					return liveGet()
				}
				return oldApp, nil
			}, nil)

		ce := evs.ApplicationEvent(event.Delete, deleted)
		if principalUID != "" {
			event.SetPrincipalUID(ce, principalUID)
		}
		err = a.processIncomingApplication(event.New(ce, targets.Application))
		for _, call := range be.Calls {
			calls = append(calls, call.Method)
		}
		return calls, a.appManager.IsManaged(oldApp.QualifiedName()), err
	}

	liveAppWith := func(sourceUID, principalUID string) func() (*v1alpha1.Application, error) {
		return func() (*v1alpha1.Application, error) {
			app := oldApp.DeepCopy()
			app.Annotations = map[string]string{
				manager.SourceUIDAnnotation:    sourceUID,
				manager.PrincipalUIDAnnotation: principalUID,
			}
			return app, nil
		}
	}

	// deletedApp is the app with source UID old_uid that the principal deletes.
	deletedApp := func() *v1alpha1.Application {
		app := oldApp.DeepCopy()
		app.UID = ktypes.UID("old_uid")
		return app
	}

	t.Run("Delete: Stale delete must not delete the app that replaced it", func(t *testing.T) {
		calls, managed, err := deleteWithLiveGet(t, "principal-A", deletedApp(), liveAppWith("new_uid", "principal-A"))
		require.NoError(t, err)
		require.NotContains(t, calls, "Delete")
		require.True(t, managed)
	})

	t.Run("Delete: App with the same source UID must be deleted", func(t *testing.T) {
		calls, _, err := deleteWithLiveGet(t, "principal-A", deletedApp(), liveAppWith("old_uid", "principal-A"))
		require.NoError(t, err)
		require.Contains(t, calls, "Delete")
	})

	t.Run("Delete: App stamped with the UID of the deleted app must be deleted", func(t *testing.T) {
		deleted := deletedApp()
		deleted.Annotations = map[string]string{manager.SourceUIDAnnotation: "primary_uid"}
		calls, _, err := deleteWithLiveGet(t, "principal-A", deleted, liveAppWith("old_uid", "principal-A"))
		require.NoError(t, err)
		require.Contains(t, calls, "Delete")
	})

	t.Run("Delete: App stamped by another principal must be deleted", func(t *testing.T) {
		calls, _, err := deleteWithLiveGet(t, "principal-A", deletedApp(), liveAppWith("new_uid", "principal-B"))
		require.NoError(t, err)
		require.Contains(t, calls, "Delete")
	})

	t.Run("Delete: Event without principal UID must delete the app", func(t *testing.T) {
		calls, _, err := deleteWithLiveGet(t, "", deletedApp(), liveAppWith("new_uid", "principal-A"))
		require.NoError(t, err)
		require.Contains(t, calls, "Delete")
	})

	t.Run("Delete: Error reading the app from the cluster must be returned", func(t *testing.T) {
		calls, managed, err := deleteWithLiveGet(t, "principal-A", deletedApp(), func() (*v1alpha1.Application, error) {
			return nil, kerrors.NewTooManyRequests("slow down", 1)
		})
		require.True(t, kerrors.IsTooManyRequests(err))
		require.NotContains(t, calls, "Delete")
		require.True(t, managed)
	})

	t.Run("Update: Old app with diff UID must be deleted and a new app must be created", func(t *testing.T) {
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		// Create an Update event for the new app
		ev := event.New(evs.ApplicationEvent(event.SpecUpdate, incomingApp), targets.Application)
		err := a.processIncomingApplication(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		// compare the UID, delete old app, and create a new app.
		expectedCalls := []string{"Get", "Get", "Delete", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check if the new app has the updated source UID annotation.
		appInterface := be.Calls[3].ReturnArguments[0]

		latestApp, ok := appInterface.(*v1alpha1.Application)
		require.True(t, ok)
		require.Equal(t, string(incomingApp.UID), latestApp.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Update: incoming app must be created if it doesn't exist while handling update event", func(t *testing.T) {
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		newApp := incomingApp.DeepCopy()
		newApp.Name = "new-app"

		getMock.Unset()
		notFoundError := kerrors.NewNotFound(schema.GroupResource{
			Group: "argoproj.io", Resource: "application",
		}, newApp.Name)
		getMock = be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(nil, notFoundError)

		createMock.Unset()
		createMock = be.On("Create", mock.Anything, mock.Anything).Return(newApp, nil)

		// Create an Update event for the new app
		ev := event.New(evs.ApplicationEvent(event.SpecUpdate, newApp), targets.Application)
		err := a.processIncomingApplication(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		expectedCalls := []string{"Get", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check if the new app has been created.
		appInterface := be.Calls[1].ReturnArguments[0]
		latestApp, ok := appInterface.(*v1alpha1.Application)
		require.True(t, ok)
		require.Equal(t, newApp, latestApp)
	})

	t.Run("Update: Don't compare source UID for the autonomous agent", func(t *testing.T) {
		configureManager(t, manager.ManagerModeAutonomous)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		a.mode = types.AgentModeAutonomous
		defer func() {
			a.mode = types.AgentModeManaged
		}()

		// Create a fake sync operation for the autonomous agent app.
		newApp := incomingApp.DeepCopy()
		newApp.Operation = &v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{
				Revision: "1.0.0",
			},
		}

		updateMock.Unset()
		updateMock = be.On("Update", mock.Anything, mock.Anything).Return(newApp, nil)

		ev := event.New(evs.ApplicationEvent(event.SpecUpdate, newApp), targets.Application)
		err := a.processIncomingApplication(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		expectedCalls := []string{"Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		appInterface := be.Calls[2].ReturnArguments[0]
		latestApp, ok := appInterface.(*v1alpha1.Application)
		require.True(t, ok)
		require.Equal(t, newApp.Operation, latestApp.Operation)
	})

	t.Run("Delete: Old app with diff UID must be deleted", func(t *testing.T) {
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		// Create a delete event for the new app
		ev := event.New(evs.ApplicationEvent(event.Delete, incomingApp), targets.Application)
		err := a.processIncomingApplication(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		// compare the UID and delete old app
		expectedCalls := []string{"Get", "Get", "Delete"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
		require.False(t, a.appManager.IsManaged(incomingApp.QualifiedName()))
	})

	t.Run("Delete: App already deleted on the agent must not be recreated", func(t *testing.T) {
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		// The app was deleted on the agent at the same time it was deleted on
		// the principal, so it is gone from the cluster before the Delete event
		// from the principal is processed.
		getMock.Unset()
		notFoundError := kerrors.NewNotFound(schema.GroupResource{
			Group: "argoproj.io", Resource: "application",
		}, incomingApp.Name)
		getMock = be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(nil, notFoundError)

		a.sourceCache.Application.Set(incomingApp.UID, incomingApp.Spec)

		ev := event.New(evs.ApplicationEvent(event.Delete, incomingApp), targets.Application)
		err := a.processIncomingApplication(ev)
		require.NoError(t, err)

		// Identity check and lookup of the existing app, but no Delete or Create
		expectedCalls := []string{"Get", "Get"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// The stale source cache entry must be dropped and the deletion marked
		// as expected, so the agent does not recreate the app.
		require.False(t, a.sourceCache.Application.Contains(incomingApp.UID))
		require.True(t, a.deletions.RemoveExpected(incomingApp.UID))
		require.False(t, a.appManager.IsManaged(incomingApp.QualifiedName()))
	})

	t.Run("Create: Old app gone before delete on UID mismatch must not mark the new UID as expected", func(t *testing.T) {
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		// Start from a clean deletion tracker; earlier sub-tests leave entries.
		a.deletions.Unmark(incomingApp.UID)
		a.deletions.Unmark(ktypes.UID("old_uid"))

		// The identity check still sees the old app, but it disappears before
		// deleteApplication looks it up again.
		getMock.Unset()
		notFoundError := kerrors.NewNotFound(schema.GroupResource{
			Group: "argoproj.io", Resource: "application",
		}, incomingApp.Name)
		getMock = be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldApp, nil).Once()
		be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(nil, notFoundError).Once()

		ev := event.New(evs.ApplicationEvent(event.Create, incomingApp), targets.Application)
		err := a.processIncomingApplication(ev)
		require.Error(t, err)

		// The NotFound error must be surfaced, without deleting or creating.
		expectedCalls := []string{"Get", "Get"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// The source UID of the incoming app must not be marked as an expected
		// deletion, otherwise a later user-initiated deletion of the recreated
		// app would not be reverted.
		require.False(t, a.deletions.RemoveExpected(incomingApp.UID))
		require.False(t, a.deletions.RemoveExpected(ktypes.UID("old_uid")))
	})

	t.Run("SpecUpdate: upsert policy skips delete and updates in-place", func(t *testing.T) {
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		a.mismatchPolicy = manager.MismatchPolicyUpsert
		defer func() { a.mismatchPolicy = manager.MismatchPolicyRecreate }()

		ev := event.New(evs.ApplicationEvent(event.SpecUpdate, incomingApp), targets.Application)
		err := a.processIncomingApplication(ev)
		require.Nil(t, err)

		// Upsert: Get (identity check) + Update only — no Delete, no Create
		expectedCalls := []string{"Get", "Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})

	t.Run("Create: upsert policy skips delete and updates in-place", func(t *testing.T) {
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		a.mismatchPolicy = manager.MismatchPolicyUpsert
		defer func() { a.mismatchPolicy = manager.MismatchPolicyRecreate }()

		ev := event.New(evs.ApplicationEvent(event.Create, incomingApp), targets.Application)
		err := a.processIncomingApplication(ev)
		require.Nil(t, err)

		// Upsert on Create: Get (identity check) + Update only — no Delete, no Create
		expectedCalls := []string{"Get", "Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})

	// A late event for an older app that is being deleted must leave the app
	// that replaced it alone, whatever the mismatch policy.
	for _, policy := range []manager.SourceUIDMismatchPolicy{manager.MismatchPolicyRecreate, manager.MismatchPolicyUpsert} {
		for _, evType := range []event.EventType{event.Create, event.SpecUpdate} {
			t.Run(fmt.Sprintf("%s: %s policy keeps the existing app for a terminating app", evType, policy), func(t *testing.T) {
				configureManager(t, manager.ManagerModeManaged)
				defer unsetMocks(t)
				a.appManager.Manage(oldApp.QualifiedName())
				defer a.appManager.ClearManaged()

				a.mismatchPolicy = policy
				defer func() { a.mismatchPolicy = manager.MismatchPolicyRecreate }()

				terminating := incomingApp.DeepCopy()
				terminating.DeletionTimestamp = ptr.To(v1.Now())
				ev := event.New(evs.ApplicationEvent(evType, terminating), targets.Application)
				require.NoError(t, a.processIncomingApplication(ev))

				be.AssertNotCalled(t, "Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
				be.AssertNotCalled(t, "Create", mock.Anything, mock.Anything)
				be.AssertNotCalled(t, "Update", mock.Anything, mock.Anything)
			})
		}
	}

	// The informer cache may still show the old app after an in-place upsert
	// wrote the incoming source UID. The deletion must still go through.
	t.Run("terminating app whose source UID only matches on the cluster is deleted", func(t *testing.T) {
		configureManager(t, manager.ManagerModeManaged)
		defer unsetMocks(t)
		a.appManager.Manage(oldApp.QualifiedName())
		defer a.appManager.ClearManaged()

		upserted := oldApp.DeepCopy()
		upserted.Annotations = map[string]string{manager.SourceUIDAnnotation: string(incomingApp.UID)}
		// The live read must be registered before the cached one, which matches any context.
		getMock.Unset()
		be.On("Get", mock.MatchedBy(func(ctx context.Context) bool {
			forUpdate, _ := ctx.Value(backend.ForUpdateContextKey).(bool)
			return forUpdate
		}), mock.Anything, mock.Anything).Return(upserted, nil)
		getMock =be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldApp, nil)

		terminating := incomingApp.DeepCopy()
		terminating.DeletionTimestamp = ptr.To(v1.Now())
		ev := event.New(evs.ApplicationEvent(event.SpecUpdate, terminating), targets.Application)
		require.NoError(t, a.processIncomingApplication(ev))

		be.AssertCalled(t, "Delete", mock.Anything, "test", "argocd", mock.Anything)
		be.AssertNotCalled(t, "Create", mock.Anything, mock.Anything)
	})
}

func Test_processIncomingApplication_AutonomousUpdateDoesNotStampPrincipalUID(t *testing.T) {
	a, _ := newAgent(t)
	a.mode = types.AgentModeAutonomous

	be := backend_mocks.NewApplication(t)
	var err error
	a.appManager, err = application.NewApplicationManager(be, "argocd", application.WithAllowUpsert(true),
		application.WithRole(manager.ManagerRoleAgent), application.WithMode(manager.ManagerModeAutonomous))
	require.NoError(t, err)

	existingApp := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{
			Name:      "test",
			Namespace: "argocd",
		},
	}
	incomingApp := existingApp.DeepCopy()
	incomingApp.Operation = &v1alpha1.Operation{
		Sync: &v1alpha1.SyncOperation{
			Revision: "1.0.0",
		},
	}

	getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(existingApp, nil)
	defer getMock.Unset()
	supportsPatchMock := be.On("SupportsPatch").Return(false)
	defer supportsPatchMock.Unset()

	var updatedArg *v1alpha1.Application
	updateMock := be.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		updatedArg = args.Get(1).(*v1alpha1.Application).DeepCopy()
	}).Return(existingApp.DeepCopy(), nil)
	defer updateMock.Unset()

	evs := event.NewEventSource("test")
	ce := evs.ApplicationEvent(event.SpecUpdate, incomingApp)
	event.SetPrincipalUID(ce, "principal-B")

	err = a.processIncomingApplication(event.New(ce, targets.Application))
	require.NoError(t, err)
	require.NotNil(t, updatedArg)
	assert.NotContains(t, updatedArg.Annotations, manager.PrincipalUIDAnnotation)
}

func Test_ProcessIncomingApplicationSetOperation(t *testing.T) {
	evs := event.NewEventSource("test")

	t.Run("SetOperation on managed agent updates the operation field", func(t *testing.T) {
		a, _ := newAgent(t)
		a.mode = types.AgentModeManaged
		a.context = context.Background()

		be := backend_mocks.NewApplication(t)
		var err error
		a.appManager, err = application.NewApplicationManager(be, "argocd",
			application.WithAllowUpsert(true),
			application.WithRole(manager.ManagerRoleAgent),
			application.WithMode(manager.ManagerModeManaged),
		)
		require.NoError(t, err)

		existingApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation: "uid-from-principal",
				},
			},
		}

		incomingApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
				UID:       "uid-from-principal",
			},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{
					Revision: "abc123",
				},
			},
		}

		updatedApp := existingApp.DeepCopy()
		updatedApp.Operation = incomingApp.Operation
		updatedApp.ResourceVersion = "2"

		be.On("SupportsPatch").Return(false)
		be.On("Get", mock.Anything, "test", "argocd").Return(existingApp, nil)
		be.On("Update", mock.Anything, mock.Anything).Return(updatedApp, nil)

		ev := event.New(evs.ApplicationEvent(event.SetOperation, incomingApp), targets.Application)
		err = a.processIncomingApplication(ev)
		require.NoError(t, err)

		// First Get is from CompareSourceUID, second Get is from SetManagedOperation's update()
		expectedCalls := []string{"Get", "Get", "SupportsPatch", "Update"}
		var gotCalls []string
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Verify only the operation was set on the existing app (not spec or status)
		updateArg := be.Calls[3].Arguments[1].(*v1alpha1.Application)
		require.NotNil(t, updateArg.Operation)
		require.Equal(t, "abc123", updateArg.Operation.Sync.Revision)
	})

	t.Run("SetOperation on autonomous agent updates the operation field", func(t *testing.T) {
		a, _ := newAgent(t)
		a.mode = types.AgentModeAutonomous
		a.context = context.Background()

		be := backend_mocks.NewApplication(t)
		var err error
		a.appManager, err = application.NewApplicationManager(be, "argocd",
			application.WithAllowUpsert(true),
			application.WithRole(manager.ManagerRoleAgent),
			application.WithMode(manager.ManagerModeAutonomous),
		)
		require.NoError(t, err)

		existingApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
			},
		}

		incomingApp := existingApp.DeepCopy()
		incomingApp.Operation = &v1alpha1.Operation{
			Sync: &v1alpha1.SyncOperation{
				Revision: "def456",
			},
		}

		updatedApp := existingApp.DeepCopy()
		updatedApp.Operation = incomingApp.Operation
		updatedApp.ResourceVersion = "2"

		be.On("SupportsPatch").Return(false)
		be.On("Get", mock.Anything, "test", "argocd").Return(existingApp, nil)
		be.On("Update", mock.Anything, mock.Anything).Return(updatedApp, nil)

		ev := event.New(evs.ApplicationEvent(event.SetOperation, incomingApp), targets.Application)
		err = a.processIncomingApplication(ev)
		require.NoError(t, err)

		expectedCalls := []string{"Get", "SupportsPatch", "Update"}
		var gotCalls []string
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		updateArg := be.Calls[2].Arguments[1].(*v1alpha1.Application)
		require.NotNil(t, updateArg.Operation)
		require.Equal(t, "def456", updateArg.Operation.Sync.Revision)
	})

	t.Run("SetOperation rejected when source UID does not match in managed mode", func(t *testing.T) {
		a, _ := newAgent(t)
		a.mode = types.AgentModeManaged
		a.context = context.Background()

		be := backend_mocks.NewApplication(t)
		var err error
		a.appManager, err = application.NewApplicationManager(be, "argocd",
			application.WithAllowUpsert(true),
			application.WithRole(manager.ManagerRoleAgent),
			application.WithMode(manager.ManagerModeManaged),
		)
		require.NoError(t, err)

		existingApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
				Annotations: map[string]string{
					manager.SourceUIDAnnotation: "old-principal-uid",
				},
			},
		}

		incomingApp := &v1alpha1.Application{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
				UID:       "different-principal-uid",
			},
			Operation: &v1alpha1.Operation{
				Sync: &v1alpha1.SyncOperation{Revision: "abc123"},
			},
		}

		be.On("Get", mock.Anything, "test", "argocd").Return(existingApp, nil)

		ev := event.New(evs.ApplicationEvent(event.SetOperation, incomingApp), targets.Application)
		err = a.processIncomingApplication(ev)
		require.Error(t, err)
		require.Contains(t, err.Error(), "source UID mismatch")
	})
}

func Test_ProcessIncomingAppProjectWithUIDMismatch(t *testing.T) {
	a, _ := newAgent(t)
	a.mode = types.AgentModeManaged
	evs := event.NewEventSource("test")
	var be *backend_mocks.AppProject
	var getMock, createMock, deleteMock, supportsPatchMock, updateMock *mock.Call

	// incomingAppProject is the appProject sent by the principal
	incomingAppProject := &v1alpha1.AppProject{ObjectMeta: v1.ObjectMeta{
		Name:      "test",
		Namespace: "argocd",
	}}

	// oldAppProject is the appProject that is already present on the agent
	oldAppProject := incomingAppProject.DeepCopy()
	oldAppProject.Annotations = map[string]string{
		manager.SourceUIDAnnotation: "old_uid",
	}

	incomingAppProject.UID = ktypes.UID("new_uid")

	// createdAppProject is the final version of appProject created on the cluster.
	createdAppProject := incomingAppProject.DeepCopy()
	createdAppProject.UID = ktypes.UID("random_uid")
	createdAppProject.Annotations = map[string]string{
		manager.SourceUIDAnnotation: string(incomingAppProject.UID),
	}

	configureManager := func(t *testing.T) {
		t.Helper()
		be = backend_mocks.NewAppProject(t)
		var err error
		a.projectManager, err = appproject.NewAppProjectManager(be, "argocd", appproject.WithAllowUpsert(true))
		require.NoError(t, err)
		require.NotNil(t, a)

		// Get is used to retrieve the oldAppProject and compare its UID annotation.
		// DeepCopy so updateFn mutations don't pollute later subtests.
		getMock = be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldAppProject.DeepCopy(), nil)

		// Create is used to create the latest version of the appProject on the agent.
		createMock = be.On("Create", mock.Anything, mock.Anything).Return(createdAppProject, nil)

		supportsPatchMock = be.On("SupportsPatch").Return(false)
		updateMock = be.On("Update", mock.Anything, mock.Anything).Return(oldAppProject.DeepCopy(), nil)

		// Delete is used to delete the oldAppProject from the agent.
		deleteMock = be.On("Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(nil)
	}

	unsetMocks := func(t *testing.T) {
		t.Helper()
		getMock.Unset()
		createMock.Unset()
		deleteMock.Unset()
		supportsPatchMock.Unset()
		updateMock.Unset()
	}

	t.Run("Create: Old appProject with diff UID must be deleted before creating the incoming appProject", func(t *testing.T) {
		configureManager(t)
		defer unsetMocks(t)
		a.projectManager.Manage(oldAppProject.Name)
		defer a.projectManager.ClearManaged()
		ev := event.New(evs.AppProjectEvent(event.Create, incomingAppProject), targets.AppProject)
		err := a.processIncomingAppProject(ev)
		require.Nil(t, err)

		// compare UID, re-get for mismatch resolution, delete old, create new
		expectedCalls := []string{"Get", "Get", "Get", "Delete", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check the AppProject argument passed to Create has the correct source UID.
		createdArg, ok := be.Calls[4].Arguments.Get(1).(*v1alpha1.AppProject)
		require.True(t, ok)
		require.Equal(t, string(incomingAppProject.UID), createdArg.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Create: Old appProject with the same UID must be updated", func(t *testing.T) {
		configureManager(t)
		defer unsetMocks(t)
		a.projectManager.Manage(oldAppProject.Name)
		defer a.projectManager.ClearManaged()

		// The incoming app's UID matches with the UID in the annotation
		newAppProject := incomingAppProject.DeepCopy()
		newAppProject.UID = ktypes.UID("old_uid")
		newAppProject.Labels = map[string]string{
			"name": "test",
		}

		ev := event.New(evs.AppProjectEvent(event.Create, newAppProject), targets.AppProject)
		err := a.processIncomingAppProject(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		expectedCalls := []string{"Get", "Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Assert against the object passed to Update (after updateFn applied labels).
		updatedArg, ok := be.Calls[3].Arguments.Get(1).(*v1alpha1.AppProject)
		require.True(t, ok)
		require.Equal(t, newAppProject.Labels, updatedArg.Labels)
	})

	t.Run("Update: Old appProject with diff UID must be deleted and a new appProject must be created", func(t *testing.T) {
		configureManager(t)
		defer unsetMocks(t)
		a.projectManager.Manage(oldAppProject.Name)
		defer a.projectManager.ClearManaged()

		// Create an Update event for the new appProject
		ev := event.New(evs.AppProjectEvent(event.SpecUpdate, incomingAppProject), targets.AppProject)
		err := a.processIncomingAppProject(ev)
		require.Nil(t, err)

		// compare UID, re-get for mismatch resolution, delete old, create new
		expectedCalls := []string{"Get", "Get", "Get", "Delete", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check the AppProject argument passed to Create has the correct source UID.
		createdArg, ok := be.Calls[4].Arguments.Get(1).(*v1alpha1.AppProject)
		require.True(t, ok)
		require.Equal(t, string(incomingAppProject.UID), createdArg.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Update: incoming appProject must be created if it doesn't exist while handling update event", func(t *testing.T) {
		configureManager(t)
		defer unsetMocks(t)
		a.projectManager.Manage(oldAppProject.Name)
		defer a.projectManager.ClearManaged()

		newAppProject := incomingAppProject.DeepCopy()
		newAppProject.Name = "new-app-project"

		getMock.Unset()
		notFoundError := kerrors.NewNotFound(schema.GroupResource{
			Group: "argoproj.io", Resource: "appproject",
		}, newAppProject.Name)
		getMock = be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(nil, notFoundError)

		createMock.Unset()
		createMock = be.On("Create", mock.Anything, mock.Anything).Return(newAppProject, nil)

		// Create an Update event for the new appProject
		ev := event.New(evs.AppProjectEvent(event.SpecUpdate, newAppProject), targets.AppProject)
		err := a.processIncomingAppProject(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		expectedCalls := []string{"Get", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check if the new app has been created.
		appInterface := be.Calls[1].ReturnArguments[0]
		latestApp, ok := appInterface.(*v1alpha1.AppProject)
		require.True(t, ok)
		require.Equal(t, newAppProject, latestApp)
	})

	t.Run("Delete: Old appProject with the same UID must be deleted", func(t *testing.T) {
		configureManager(t)
		defer unsetMocks(t)
		a.projectManager.Manage(oldAppProject.Name)
		defer a.projectManager.ClearManaged()

		// Create a delete event for the new appProject
		ev := event.New(evs.AppProjectEvent(event.Delete, incomingAppProject), targets.AppProject)
		err := a.processIncomingAppProject(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		// compare the UID and delete old appProject
		expectedCalls := []string{"Get", "Get", "Delete"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
		require.False(t, a.appManager.IsManaged(incomingAppProject.Name))
	})

	t.Run("Create: Existing AppProject without source UID annotation should be adopted", func(t *testing.T) {
		beMissing := backend_mocks.NewAppProject(t)
		var err error
		a.projectManager, err = appproject.NewAppProjectManager(beMissing, "argocd", appproject.WithAllowUpsert(true))
		require.NoError(t, err)

		existingAppProject := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
				UID:       ktypes.UID("existing_uid"),
			},
		}

		getMockMissing := beMissing.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(existingAppProject, nil)
		beMissing.On("SupportsPatch").Return(false)
		updateMockMissing := beMissing.On("Update", mock.Anything, mock.Anything).Return(createdAppProject, nil)

		defer func() {
			getMockMissing.Unset()
			updateMockMissing.Unset()
		}()

		// Not managed — matches the pre-installed default AppProject failure mode
		ev := event.New(evs.AppProjectEvent(event.Create, incomingAppProject), targets.AppProject)
		err = a.processIncomingAppProject(ev)
		require.NoError(t, err)
		require.True(t, a.projectManager.IsManaged(existingAppProject.Name))

		expectedCalls := []string{"Get", "Get", "Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range beMissing.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})

	t.Run("Update: Existing AppProject without source UID annotation should be adopted", func(t *testing.T) {
		beMissing := backend_mocks.NewAppProject(t)
		var err error
		a.projectManager, err = appproject.NewAppProjectManager(beMissing, "argocd", appproject.WithAllowUpsert(true))
		require.NoError(t, err)

		existingAppProject := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
				UID:       ktypes.UID("existing_uid"),
			},
		}

		getMockMissing := beMissing.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(existingAppProject, nil)
		beMissing.On("SupportsPatch").Return(false)
		updateMockMissing := beMissing.On("Update", mock.Anything, mock.Anything).Return(createdAppProject, nil)

		defer func() {
			getMockMissing.Unset()
			updateMockMissing.Unset()
		}()

		ev := event.New(evs.AppProjectEvent(event.SpecUpdate, incomingAppProject), targets.AppProject)
		err = a.processIncomingAppProject(ev)
		require.NoError(t, err)
		require.True(t, a.projectManager.IsManaged(existingAppProject.Name))

		expectedCalls := []string{"Get", "Get", "Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range beMissing.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})

	t.Run("Delete: Existing AppProject without source UID annotation should be deleted", func(t *testing.T) {
		// Setup separate backend for this test to avoid mock conflicts
		beMissing := backend_mocks.NewAppProject(t)
		var err error
		a.projectManager, err = appproject.NewAppProjectManager(beMissing, "argocd", appproject.WithAllowUpsert(true))
		require.NoError(t, err)

		// Setup for missing source UID scenario
		existingAppProject := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test",
				Namespace: "argocd",
				UID:       ktypes.UID("existing_uid"),
			},
		}

		// Configure separate backend
		getMockMissing := beMissing.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(existingAppProject, nil)
		deleteMockMissing := beMissing.On("Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

		defer func() {
			getMockMissing.Unset()
			deleteMockMissing.Unset()
		}()

		a.projectManager.Manage(existingAppProject.Name)
		defer a.projectManager.ClearManaged()

		ev := event.New(evs.AppProjectEvent(event.Delete, incomingAppProject), targets.AppProject)
		err = a.processIncomingAppProject(ev)

		// Delete events should succeed after deleting the existing AppProject
		require.NoError(t, err)

		// Verify the sequence: Get (to compare UID), Delete (existing)
		expectedCalls := []string{"Get", "Get", "Delete"}
		gotCalls := []string{}
		for _, call := range beMissing.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})

	t.Run("Create: unmanaged AppProject with mismatched source UID should be adopted", func(t *testing.T) {
		beUnmanaged := backend_mocks.NewAppProject(t)
		var err error
		a.projectManager, err = appproject.NewAppProjectManager(beUnmanaged, "argocd", appproject.WithAllowUpsert(true))
		require.NoError(t, err)

		existingAppProject := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "default",
				Namespace: "argocd",
				UID:       ktypes.UID("local_uid"),
				Annotations: map[string]string{
					manager.SourceUIDAnnotation: "stale_uid",
				},
			},
		}

		getMock := beUnmanaged.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(existingAppProject, nil)
		beUnmanaged.On("SupportsPatch").Return(false)
		updateMock := beUnmanaged.On("Update", mock.Anything, mock.Anything).Return(createdAppProject, nil)
		defer func() {
			getMock.Unset()
			updateMock.Unset()
		}()

		incomingDefault := incomingAppProject.DeepCopy()
		incomingDefault.Name = "default"
		incomingDefault.UID = ktypes.UID("principal_uid")

		ev := event.New(evs.AppProjectEvent(event.SpecUpdate, incomingDefault), targets.AppProject)
		err = a.processIncomingAppProject(ev)
		require.NoError(t, err)
		require.True(t, a.projectManager.IsManaged("default"))
	})

	t.Run("Create: upsert policy skips delete and updates in-place", func(t *testing.T) {
		configureManager(t)
		defer unsetMocks(t)
		a.projectManager.Manage(oldAppProject.Name)
		defer a.projectManager.ClearManaged()

		a.mismatchPolicy = manager.MismatchPolicyUpsert
		defer func() { a.mismatchPolicy = manager.MismatchPolicyRecreate }()

		ev := event.New(evs.AppProjectEvent(event.Create, incomingAppProject), targets.AppProject)
		err := a.processIncomingAppProject(ev)
		require.Nil(t, err)

		expectedCalls := []string{"Get", "Get", "Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})

	t.Run("SpecUpdate: upsert policy skips delete and updates in-place", func(t *testing.T) {
		configureManager(t)
		defer unsetMocks(t)
		a.projectManager.Manage(oldAppProject.Name)
		defer a.projectManager.ClearManaged()

		a.mismatchPolicy = manager.MismatchPolicyUpsert
		defer func() { a.mismatchPolicy = manager.MismatchPolicyRecreate }()

		ev := event.New(evs.AppProjectEvent(event.SpecUpdate, incomingAppProject), targets.AppProject)
		err := a.processIncomingAppProject(ev)
		require.Nil(t, err)

		expectedCalls := []string{"Get", "Get", "Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})
}

func Test_UpdateApplication(t *testing.T) {
	a, _ := newAgent(t)
	be := backend_mocks.NewApplication(t)
	var err error
	a.appManager, err = application.NewApplicationManager(be, "argocd", application.WithAllowUpsert(true))
	require.NoError(t, err)
	require.NotNil(t, a)
	app := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{
			Name:            "test",
			Namespace:       "default",
			ResourceVersion: "12345",
			OwnerReferences: []v1.OwnerReference{
				{
					APIVersion: "argoproj.io/v1alpha1",
					Kind:       "ApplicationSet",
					Name:       "owner",
					UID:        "uid-1",
				},
			},
		},
	}
	t.Run("Discard event because version has been seen already", func(t *testing.T) {
		defer a.appManager.ClearIgnored()
		a.appManager.IgnoreChange(fmt.Sprintf("%s/test", a.namespace), "12345")
		napp, err := a.updateApplication(app)
		require.Nil(t, napp)
		require.ErrorContains(t, err, "has already been seen")
	})

	t.Run("Update application using patch in managed mode", func(t *testing.T) {
		a.mode = types.AgentModeManaged
		a.appManager, err = application.NewApplicationManager(be, "argocd", application.WithAllowUpsert(true), application.WithMode(manager.ManagerModeManaged), application.WithRole(manager.ManagerRoleAgent))
		getEvent := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Application{}, nil)
		defer getEvent.Unset()
		supportsPatchEvent := be.On("SupportsPatch").Return(true)
		defer supportsPatchEvent.Unset()
		patchEvent := be.On("Patch", mock.Anything, "test", "argocd", mock.Anything).Return(&v1alpha1.Application{}, nil)
		defer patchEvent.Unset()
		napp, err := a.updateApplication(app)
		require.NoError(t, err)
		require.NotNil(t, napp)
		require.Empty(t, napp.OwnerReferences, "OwnerReferences should not be applied on managed app")
	})

	t.Run("Update application using update in managed mode", func(t *testing.T) {
		a.mode = types.AgentModeManaged
		a.appManager, err = application.NewApplicationManager(be, "argocd", application.WithAllowUpsert(true), application.WithMode(manager.ManagerModeManaged), application.WithRole(manager.ManagerRoleAgent))
		getEvent := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Application{}, nil)
		defer getEvent.Unset()
		supportsPatchEvent := be.On("SupportsPatch").Return(false)
		defer supportsPatchEvent.Unset()
		patchEvent := be.On("Update", mock.Anything, mock.Anything).Return(&v1alpha1.Application{}, nil)
		defer patchEvent.Unset()
		napp, err := a.updateApplication(app)
		require.NoError(t, err)
		require.NotNil(t, napp)
		require.Empty(t, napp.OwnerReferences, "OwnerReferences should not be applied on managed app")
	})

	t.Run("Managed mode caches spec by resolved source uid", func(t *testing.T) {
		a.mode = types.AgentModeManaged
		a.sourceCache.Application.Clear()
		a.appManager, err = application.NewApplicationManager(be, "argocd", application.WithAllowUpsert(true), application.WithMode(manager.ManagerModeManaged), application.WithRole(manager.ManagerRoleAgent))

		appWithInheritedSourceUID := app.DeepCopy()
		appWithInheritedSourceUID.UID = ktypes.UID("new-principal-uid")
		appWithInheritedSourceUID.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old-source-uid",
		}
		appWithInheritedSourceUID.Spec = v1alpha1.ApplicationSpec{
			Project: "default",
		}

		getEvent := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Application{}, nil)
		defer getEvent.Unset()
		supportsPatchEvent := be.On("SupportsPatch").Return(false)
		defer supportsPatchEvent.Unset()
		updateEvent := be.On("Update", mock.Anything, mock.Anything).Return(&v1alpha1.Application{}, nil)
		defer updateEvent.Unset()

		napp, err := a.updateApplication(appWithInheritedSourceUID)
		require.NoError(t, err)
		require.NotNil(t, napp)

		cachedSpec, ok := a.sourceCache.Application.Get(ktypes.UID("old-source-uid"))
		require.True(t, ok)
		assert.Equal(t, appWithInheritedSourceUID.Spec, cachedSpec)

		_, ok = a.sourceCache.Application.Get(ktypes.UID("new-principal-uid"))
		require.False(t, ok)
	})

	t.Run("Update application using patch in autonomous mode", func(t *testing.T) {
		a.mode = types.AgentModeAutonomous
		a.appManager, err = application.NewApplicationManager(be, "argocd", application.WithAllowUpsert(true), application.WithMode(manager.ManagerModeAutonomous), application.WithRole(manager.ManagerRoleAgent))

		getEvent := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Application{}, nil)
		defer getEvent.Unset()
		supportsPatchEvent := be.On("SupportsPatch").Return(true)
		defer supportsPatchEvent.Unset()
		patchEvent := be.On("Patch", mock.Anything, "test", "argocd", mock.Anything).Return(&v1alpha1.Application{}, nil)
		defer patchEvent.Unset()
		napp, err := a.updateApplication(app)
		require.NoError(t, err)
		require.NotNil(t, napp)
	})

	t.Run("Update application using update in autonomous mode", func(t *testing.T) {
		a.mode = types.AgentModeAutonomous
		a.appManager, err = application.NewApplicationManager(be, "argocd", application.WithAllowUpsert(true), application.WithMode(manager.ManagerModeAutonomous), application.WithRole(manager.ManagerRoleAgent))

		getEvent := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.Application{}, nil)
		defer getEvent.Unset()
		supportsPatchEvent := be.On("SupportsPatch").Return(false)
		defer supportsPatchEvent.Unset()
		patchEvent := be.On("Update", mock.Anything, mock.Anything).Return(&v1alpha1.Application{}, nil)
		defer patchEvent.Unset()
		napp, err := a.updateApplication(app)
		require.NoError(t, err)
		require.NotNil(t, napp)
	})
}

func Test_CreateAppProject(t *testing.T) {
	a, _ := newAgent(t)
	be := backend_mocks.NewAppProject(t)
	var err error
	a.projectManager, err = appproject.NewAppProjectManager(be, "argocd", appproject.WithAllowUpsert(true))
	require.NoError(t, err)
	require.NotNil(t, a)
	project := &v1alpha1.AppProject{
		ObjectMeta: v1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			OwnerReferences: []v1.OwnerReference{
				{
					APIVersion: "argoproj.io/v1alpha1",
					Kind:       "Application",
					Name:       "owner",
					UID:        "uid-1",
				},
			},
		}, Spec: v1alpha1.AppProjectSpec{
			SourceNamespaces: []string{"default", "argocd"},
		},
	}

	t.Run("Discard event in unmanaged mode", func(t *testing.T) {
		napp, err := a.createAppProject(project)
		require.Nil(t, napp)
		require.ErrorContains(t, err, "not in managed mode")
	})

	t.Run("Update appproject when already managed", func(t *testing.T) {
		defer a.projectManager.Unmanage(project.Name)
		a.mode = types.AgentModeManaged
		a.projectManager.Manage(project.Name)

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.AppProject{}, nil)
		defer getMock.Unset()

		supportsPatchMock := be.On("SupportsPatch").Return(false)
		defer supportsPatchMock.Unset()

		updateMock := be.On("Update", mock.Anything, mock.Anything).Return(&v1alpha1.AppProject{}, nil)
		defer updateMock.Unset()

		napp, err := a.createAppProject(project)
		require.NoError(t, err)
		require.NotNil(t, napp)
		require.Empty(t, napp.OwnerReferences, "OwnerReferences should not be applied on managed app project")
	})

	t.Run("Create appproject", func(t *testing.T) {
		defer a.projectManager.Unmanage(project.Name)
		a.mode = types.AgentModeManaged
		createMock := be.On("Create", mock.Anything, mock.Anything).Return(&v1alpha1.AppProject{}, nil)
		defer createMock.Unset()
		napp, err := a.createAppProject(project)
		require.NoError(t, err)
		require.NotNil(t, napp)
		require.Empty(t, napp.OwnerReferences, "OwnerReferences should not be applied on managed app project")
	})
}

func Test_UpdateAppProject(t *testing.T) {
	a, _ := newAgent(t)
	be := backend_mocks.NewAppProject(t)
	var err error
	a.projectManager, err = appproject.NewAppProjectManager(be, "argocd", appproject.WithAllowUpsert(true))
	require.NoError(t, err)
	require.NotNil(t, a)
	project := &v1alpha1.AppProject{
		ObjectMeta: v1.ObjectMeta{
			Name:            "test",
			Namespace:       "argocd",
			ResourceVersion: "12345",
			OwnerReferences: []v1.OwnerReference{
				{
					APIVersion: "argoproj.io/v1alpha1",
					Kind:       "Application",
					Name:       "owner",
					UID:        "uid-1",
				},
			},
		},
		Spec: v1alpha1.AppProjectSpec{
			SourceNamespaces: []string{"default", "argocd"},
		},
	}

	t.Run("Update appproject using patch", func(t *testing.T) {
		a.mode = types.AgentModeManaged
		a.projectManager, err = appproject.NewAppProjectManager(be, "argocd", appproject.WithAllowUpsert(true), appproject.WithMode(manager.ManagerModeManaged), appproject.WithRole(manager.ManagerRoleAgent))
		a.projectManager.Manage(project.Name)
		defer a.projectManager.Unmanage(project.Name)
		getEvent := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.AppProject{}, nil)
		defer getEvent.Unset()
		supportsPatchEvent := be.On("SupportsPatch").Return(true)
		defer supportsPatchEvent.Unset()
		patchEvent := be.On("Patch", mock.Anything, "test", "argocd", mock.Anything).Return(&v1alpha1.AppProject{}, nil)
		defer patchEvent.Unset()
		napp, err := a.updateAppProject(project)
		require.NoError(t, err)
		require.NotNil(t, napp)
		require.Empty(t, napp.OwnerReferences, "OwnerReferences should not be applied on managed app project")
	})

	t.Run("Create the appproject if it doesn't exist", func(t *testing.T) {
		a.mode = types.AgentModeManaged
		a.projectManager, err = appproject.NewAppProjectManager(be, "argocd", appproject.WithAllowUpsert(true), appproject.WithMode(manager.ManagerModeManaged), appproject.WithRole(manager.ManagerRoleAgent))
		notFoundError := kerrors.NewNotFound(schema.GroupResource{
			Group: "argoproj.io", Resource: "appproject",
		}, project.Name)
		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(nil, notFoundError)
		defer getMock.Unset()
		createMock := be.On("Create", mock.Anything, mock.Anything).Return(&v1alpha1.AppProject{}, nil)
		defer createMock.Unset()
		napp, err := a.updateAppProject(project)
		require.NoError(t, err)
		require.NotNil(t, napp)
		require.Empty(t, napp.OwnerReferences, "OwnerReferences should not be applied on managed app project")
		require.True(t, a.projectManager.IsManaged(project.Name))
	})

	// Namespace handling tests
	t.Run("CreateAppProject sets correct namespace", func(t *testing.T) {
		agentNamespace := "agent-namespace"
		a, _ := newAgent(t)
		a.namespace = agentNamespace
		a.mode = types.AgentModeManaged

		be := backend_mocks.NewAppProject(t)
		var err error
		a.projectManager, err = appproject.NewAppProjectManager(be, agentNamespace, appproject.WithAllowUpsert(true))
		require.NoError(t, err)

		project := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-project",
				Namespace: "wrong-namespace", // This should be overridden
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceNamespaces: []string{"default"},
			},
		}

		// Mock the backend Create method and capture the project passed to it
		var capturedProject *v1alpha1.AppProject
		createMock := be.On("Create", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			capturedProject = args[1].(*v1alpha1.AppProject)
		}).Return(&v1alpha1.AppProject{}, nil)
		defer createMock.Unset()

		_, err = a.createAppProject(project)
		require.NoError(t, err)

		// Verify that the namespace was set correctly
		require.NotNil(t, capturedProject, "Project should have been passed to backend")
		assert.Equal(t, agentNamespace, capturedProject.Namespace, "Project namespace should be set to agent namespace")
		assert.Equal(t, "test-project", capturedProject.Name, "Project name should remain unchanged")
	})

	t.Run("UpdateAppProject sets correct namespace", func(t *testing.T) {
		agentNamespace := "agent-namespace"
		a, _ := newAgent(t)
		a.namespace = agentNamespace
		a.mode = types.AgentModeManaged

		be := backend_mocks.NewAppProject(t)
		var err error
		a.projectManager, err = appproject.NewAppProjectManager(be, agentNamespace,
			appproject.WithAllowUpsert(true),
			appproject.WithMode(manager.ManagerModeManaged),
			appproject.WithRole(manager.ManagerRoleAgent))
		require.NoError(t, err)

		project := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:            "test-project",
				Namespace:       "wrong-namespace", // This should be overridden
				ResourceVersion: "12345",
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceNamespaces: []string{"default"},
			},
		}

		// Set up project as managed
		a.projectManager.Manage(project.Name)
		defer a.projectManager.Unmanage(project.Name)

		// Mock the backend methods
		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&v1alpha1.AppProject{}, nil)
		defer getMock.Unset()

		supportsPatchMock := be.On("SupportsPatch").Return(true)
		defer supportsPatchMock.Unset()

		// Capture the namespace passed to Patch method
		var capturedNamespace string
		patchMock := be.On("Patch", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			capturedNamespace = args[2].(string)
		}).Return(&v1alpha1.AppProject{}, nil)
		defer patchMock.Unset()

		_, err = a.updateAppProject(project)
		require.NoError(t, err)

		// Verify that the namespace was set correctly in the patch call
		assert.Equal(t, agentNamespace, capturedNamespace, "Patch should use agent namespace")
	})

	t.Run("DeleteAppProject sets correct namespace", func(t *testing.T) {
		agentNamespace := "agent-namespace"
		a, _ := newAgent(t)
		a.namespace = agentNamespace
		a.mode = types.AgentModeManaged

		be := backend_mocks.NewAppProject(t)
		var err error
		a.projectManager, err = appproject.NewAppProjectManager(be, agentNamespace, appproject.WithAllowUpsert(true))
		require.NoError(t, err)

		project := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-project",
				Namespace: "wrong-namespace", // This should be overridden
				Annotations: map[string]string{
					manager.SourceUIDAnnotation: "uid-1",
				},
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceNamespaces: []string{"default"},
			},
		}

		// Set up project as managed
		a.projectManager.Manage(project.Name)

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(project, nil)
		defer getMock.Unset()

		// Mock the backend Delete method and capture the namespace passed to it
		var capturedNamespace string
		deleteMock := be.On("Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			capturedNamespace = args[2].(string)
		}).Return(nil)
		defer deleteMock.Unset()

		err = a.deleteAppProject(project)
		require.NoError(t, err)

		// Verify that the namespace was set correctly
		assert.Equal(t, agentNamespace, capturedNamespace, "Delete should use agent namespace")
	})

	t.Run("AppProject operations with custom agent namespace", func(t *testing.T) {
		customAgentNamespace := "custom-agent-ns"
		a, _ := newAgent(t)
		a.namespace = customAgentNamespace
		a.mode = types.AgentModeManaged

		be := backend_mocks.NewAppProject(t)
		var err error
		a.projectManager, err = appproject.NewAppProjectManager(be, customAgentNamespace, appproject.WithAllowUpsert(true))
		require.NoError(t, err)

		project := &v1alpha1.AppProject{
			ObjectMeta: v1.ObjectMeta{
				Name:      "test-project",
				Namespace: "principal-namespace", // Different from agent
				Annotations: map[string]string{
					manager.SourceUIDAnnotation: "uid-1",
				},
			},
			Spec: v1alpha1.AppProjectSpec{
				SourceNamespaces: []string{"default"},
			},
		}

		// Test Create
		var capturedCreateProject *v1alpha1.AppProject
		createMock := be.On("Create", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			capturedCreateProject = args[1].(*v1alpha1.AppProject)
		}).Return(&v1alpha1.AppProject{}, nil)

		_, err = a.createAppProject(project)
		require.NoError(t, err)
		createMock.Unset()

		// Verify that the namespace was overridden to agent namespace
		require.NotNil(t, capturedCreateProject, "Project should have been passed to backend")
		assert.Equal(t, customAgentNamespace, capturedCreateProject.Namespace, "Project namespace should be set to custom agent namespace")
		assert.NotEqual(t, "principal-namespace", capturedCreateProject.Namespace, "Project namespace should not remain as principal namespace")

		// Test Delete
		a.projectManager.Manage(project.Name)

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(project, nil)
		defer getMock.Unset()

		var capturedDeleteNamespace string
		deleteMock := be.On("Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			capturedDeleteNamespace = args[2].(string)
		}).Return(nil)

		err = a.deleteAppProject(project)
		require.NoError(t, err)
		deleteMock.Unset()

		// Verify that the namespace was overridden to agent namespace
		assert.Equal(t, customAgentNamespace, capturedDeleteNamespace, "Delete should use custom agent namespace")
		assert.NotEqual(t, "principal-namespace", capturedDeleteNamespace, "Delete should not use principal namespace")
	})
}

func Test_ProcessIncomingRepositoryDropsOwnerReferences(t *testing.T) {
	evs := event.NewEventSource("test")
	incomingRepo := &corev1.Secret{
		ObjectMeta: v1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "argocd",
			UID:       ktypes.UID("source_uid"),
			OwnerReferences: []v1.OwnerReference{
				{
					APIVersion: "external-secrets.io/v1",
					Kind:       "ExternalSecret",
					Name:       "test-repo",
					UID:        "owner_uid",
				},
			},
		},
		Data: map[string][]byte{
			"url": []byte("https://github.com/test/repo"),
		},
	}

	a, _ := newAgent(t)
	a.mode = types.AgentModeManaged
	be := backend_mocks.NewRepository(t)
	a.repoManager = repository.NewManager(be, "argocd", true)

	notFound := kerrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, incomingRepo.Name)
	be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(nil, notFound)
	var created *corev1.Secret
	be.On("Create", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		created = args.Get(1).(*corev1.Secret)
	}).Return(incomingRepo, nil)

	ev := event.New(evs.RepositoryEvent(event.Create, incomingRepo), targets.Repository)
	require.NoError(t, a.processIncomingRepository(ev))
	require.NotNil(t, created)
	require.Empty(t, created.OwnerReferences, "OwnerReferences should not be applied on managed repository")
}

func Test_ProcessIncomingRepositoryUpdateDropsOwnerReferences(t *testing.T) {
	evs := event.NewEventSource("test")
	incomingRepo := &corev1.Secret{
		ObjectMeta: v1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "argocd",
			UID:       ktypes.UID("source_uid"),
			OwnerReferences: []v1.OwnerReference{
				{
					APIVersion: "external-secrets.io/v1",
					Kind:       "ExternalSecret",
					Name:       "test-repo",
					UID:        "owner_uid",
				},
			},
		},
		Data: map[string][]byte{
			"url": []byte("https://github.com/test/repo"),
		},
	}
	existing := incomingRepo.DeepCopy()
	existing.UID = ""
	existing.Annotations = map[string]string{manager.SourceUIDAnnotation: "source_uid"}

	a, _ := newAgent(t)
	a.mode = types.AgentModeManaged
	be := backend_mocks.NewRepository(t)
	a.repoManager = repository.NewManager(be, "argocd", true)
	require.NoError(t, a.repoManager.Manage(incomingRepo.Name))

	be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(existing, nil)
	be.On("SupportsPatch").Return(false)
	var updated *corev1.Secret
	be.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		updated = args.Get(1).(*corev1.Secret)
	}).Return(existing, nil)

	ev := event.New(evs.RepositoryEvent(event.SpecUpdate, incomingRepo), targets.Repository)
	require.NoError(t, a.processIncomingRepository(ev))
	require.NotNil(t, updated)
	require.Empty(t, updated.OwnerReferences, "OwnerReferences should be removed from managed repository on update")
}

func Test_ProcessIncomingRepositoryWithUIDMismatch(t *testing.T) {
	evs := event.NewEventSource("test")

	// incomingRepo is the repository sent by the principal
	incomingRepo := &corev1.Secret{
		ObjectMeta: v1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "argocd",
		},
		Type: "Opaque",
		Data: map[string][]byte{
			"url": []byte("https://github.com/test/repo"),
		},
	}

	// oldRepo is the repository that is already present on the agent
	oldRepo := incomingRepo.DeepCopy()

	incomingRepo.UID = ktypes.UID("new_uid")

	// createdRepo is the repository that is finally created on the cluster.
	createdRepo := incomingRepo.DeepCopy()
	createdRepo.UID = ktypes.UID("random_uid")
	createdRepo.Annotations = map[string]string{
		// the final version of the repo should have the source UID from the incomingRepo
		manager.SourceUIDAnnotation: string(incomingRepo.UID),
	}

	createAgent := func(t *testing.T) (*Agent, *backend_mocks.Repository) {
		t.Helper()
		a, _ := newAgent(t)
		a.mode = types.AgentModeManaged
		be := backend_mocks.NewRepository(t)
		a.repoManager = repository.NewManager(be, "argocd", true)
		return a, be
	}

	t.Run("Create: Old repository with diff UID must be deleted before creating the incoming repository", func(t *testing.T) {
		a, be := createAgent(t)

		oldRepo.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.repoManager.Manage(oldRepo.Name)
		defer a.repoManager.ClearManaged()

		// Set up mock expectations
		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldRepo, nil)
		defer getMock.Unset()
		createMock := be.On("Create", mock.Anything, mock.Anything).Return(createdRepo, nil)
		defer createMock.Unset()
		deleteMock := be.On("Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		defer deleteMock.Unset()

		ev := event.New(evs.RepositoryEvent(event.Create, incomingRepo), targets.Repository)
		err := a.processIncomingRepository(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		// compare the UID, delete old repo, and create a new repo.
		expectedCalls := []string{"Get", "Get", "Delete", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check if the new repo has the updated source UID annotation.
		repoInterface := be.Calls[3].ReturnArguments[0]
		latestRepo, ok := repoInterface.(*corev1.Secret)
		require.True(t, ok)
		require.Equal(t, string(incomingRepo.UID), latestRepo.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Create: Old repository with the same UID must be updated", func(t *testing.T) {
		a, be := createAgent(t)

		oldRepo.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.repoManager.Manage(oldRepo.Name)
		defer a.repoManager.ClearManaged()

		// The incoming repo's UID matches with the UID in the annotation
		newRepo := incomingRepo.DeepCopy()
		newRepo.UID = ktypes.UID("old_uid")
		newRepo.Labels = map[string]string{
			"name": "test",
		}

		// Set up mock expectations
		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldRepo, nil)
		defer getMock.Unset()
		supportsPatchMock := be.On("SupportsPatch").Return(false)
		defer supportsPatchMock.Unset()

		updatedRepo := newRepo.DeepCopy()
		updatedRepo.Annotations = map[string]string{
			manager.SourceUIDAnnotation: string(newRepo.UID),
		}
		updateMock := be.On("Update", mock.Anything, mock.Anything).Return(updatedRepo, nil)
		defer updateMock.Unset()

		ev := event.New(evs.RepositoryEvent(event.Create, newRepo), targets.Repository)
		err := a.processIncomingRepository(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		expectedCalls := []string{"Get", "Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		repoInterface := be.Calls[3].ReturnArguments[0]
		latestRepo, ok := repoInterface.(*corev1.Secret)
		require.True(t, ok)
		require.Equal(t, newRepo.Labels, latestRepo.Labels)

		require.Equal(t, string(newRepo.UID), latestRepo.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Update: Old repository with diff UID must be deleted and a new repository must be created", func(t *testing.T) {
		a, be := createAgent(t)

		oldRepo.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.repoManager.Manage(oldRepo.Name)
		defer a.repoManager.ClearManaged()

		// Set up mock expectations
		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldRepo, nil)
		defer getMock.Unset()
		createMock := be.On("Create", mock.Anything, mock.Anything).Return(createdRepo, nil)
		defer createMock.Unset()
		deleteMock := be.On("Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		defer deleteMock.Unset()

		// Create an Update event for the new repository
		ev := event.New(evs.RepositoryEvent(event.SpecUpdate, incomingRepo), targets.Repository)
		err := a.processIncomingRepository(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		// compare the UID, delete old repo, and create a new repo.
		expectedCalls := []string{"Get", "Get", "Delete", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check if the new repository has the same source UID annotation as the incoming repository.
		repoInterface := be.Calls[3].ReturnArguments[0]

		latestRepo, ok := repoInterface.(*corev1.Secret)
		require.True(t, ok)
		require.Equal(t, string(incomingRepo.UID), latestRepo.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Update: incoming repository must be created if it doesn't exist while handling update event", func(t *testing.T) {
		a, be := createAgent(t)

		newRepo := incomingRepo.DeepCopy()

		// Set up mock expectations
		notFoundError := kerrors.NewNotFound(schema.GroupResource{
			Group: "", Resource: "secret",
		}, newRepo.Name)
		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(nil, notFoundError)
		defer getMock.Unset()
		createMock := be.On("Create", mock.Anything, mock.Anything).Return(createdRepo, nil)
		defer createMock.Unset()

		// Create an Update event for the new repository
		ev := event.New(evs.RepositoryEvent(event.SpecUpdate, newRepo), targets.Repository)
		err := a.processIncomingRepository(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		expectedCalls := []string{"Get", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check if the new repository has the same source UID annotation as the incoming repository.
		repoInterface := be.Calls[1].ReturnArguments[0]
		latestRepo, ok := repoInterface.(*corev1.Secret)
		require.True(t, ok)
		require.Equal(t, createdRepo, latestRepo)
		require.Equal(t, string(newRepo.UID), latestRepo.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Delete: Old repository with diff UID must be deleted", func(t *testing.T) {
		a, be := createAgent(t)

		oldRepo.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.repoManager.Manage(oldRepo.Name)
		defer a.repoManager.ClearManaged()

		// Set up mock expectations
		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldRepo, nil)
		defer getMock.Unset()
		deleteMock := be.On("Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		defer deleteMock.Unset()

		// Create a delete event for the new repository
		ev := event.New(evs.RepositoryEvent(event.Delete, incomingRepo), targets.Repository)
		err := a.processIncomingRepository(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		// compare the UID and delete old repository
		expectedCalls := []string{"Get", "Get", "Delete"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
		require.False(t, a.repoManager.IsManaged(incomingRepo.Name))
	})

	t.Run("Unknown event type should not do anything", func(t *testing.T) {
		a, be := createAgent(t)

		oldRepo.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}

		// Even for unknown event types, CompareSourceUID is called in managed mode
		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldRepo, nil)
		defer getMock.Unset()

		// Create an unknown event type
		ev := event.New(evs.RepositoryEvent(event.EventType("Unknown"), incomingRepo), targets.Repository)
		err := a.processIncomingRepository(ev)
		require.Nil(t, err)

		// Only the Get call for CompareSourceUID should be made, no other backend operations
		expectedCalls := []string{"Get"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})

	t.Run("Create: upsert policy skips delete and updates in-place", func(t *testing.T) {
		a, be := createAgent(t)
		oldRepo.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.repoManager.Manage(oldRepo.Name)
		defer a.repoManager.ClearManaged()

		a.mismatchPolicy = manager.MismatchPolicyUpsert

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldRepo, nil)
		defer getMock.Unset()
		supportsPatchMock := be.On("SupportsPatch").Return(false)
		defer supportsPatchMock.Unset()
		updateMock := be.On("Update", mock.Anything, mock.Anything).Return(incomingRepo, nil)
		defer updateMock.Unset()

		ev := event.New(evs.RepositoryEvent(event.Create, incomingRepo), targets.Repository)
		err := a.processIncomingRepository(ev)
		require.Nil(t, err)

		expectedCalls := []string{"Get", "Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})

	t.Run("SpecUpdate: upsert policy skips delete and updates in-place", func(t *testing.T) {
		a, be := createAgent(t)
		oldRepo.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.repoManager.Manage(oldRepo.Name)
		defer a.repoManager.ClearManaged()

		a.mismatchPolicy = manager.MismatchPolicyUpsert

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldRepo, nil)
		defer getMock.Unset()
		supportsPatchMock := be.On("SupportsPatch").Return(false)
		defer supportsPatchMock.Unset()
		updateMock := be.On("Update", mock.Anything, mock.Anything).Return(incomingRepo, nil)
		defer updateMock.Unset()

		ev := event.New(evs.RepositoryEvent(event.SpecUpdate, incomingRepo), targets.Repository)
		err := a.processIncomingRepository(ev)
		require.Nil(t, err)

		expectedCalls := []string{"Get", "Get", "SupportsPatch", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})
}

func Test_CreateRepository(t *testing.T) {
	a, _ := newAgent(t)
	be := backend_mocks.NewRepository(t)
	repoMgr := repository.NewManager(be, "argocd", true)
	repoMgr.ManagedResources = manager.NewManagedResources()
	repoMgr.ObservedResources = manager.NewObservedResources()
	a.repoManager = repoMgr
	require.NotNil(t, a)
	repo := &corev1.Secret{
		ObjectMeta: v1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
		},
		Type: "Opaque",
		Data: map[string][]byte{
			"url": []byte("https://github.com/test/repo"),
		},
	}
	t.Run("Discard event in unmanaged mode", func(t *testing.T) {
		nrepo, err := a.createRepository(repo)
		require.Nil(t, nrepo)
		require.ErrorContains(t, err, "not in managed mode")
	})

	t.Run("Repository already managed calls updateRepository", func(t *testing.T) {
		defer a.repoManager.Unmanage(repo.Name)
		a.mode = types.AgentModeManaged
		a.repoManager.Manage(repo.Name)

		// Mock the backend calls that updateRepository makes
		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&corev1.Secret{}, nil)
		defer getMock.Unset()
		supportsPatchMock := be.On("SupportsPatch").Return(false)
		defer supportsPatchMock.Unset()
		updateMock := be.On("Update", mock.Anything, mock.Anything).Return(&corev1.Secret{}, nil)
		defer updateMock.Unset()

		nrepo, err := a.createRepository(repo)
		require.NoError(t, err)
		require.NotNil(t, nrepo)
	})

	t.Run("Create repository", func(t *testing.T) {
		defer a.repoManager.Unmanage(repo.Name)
		a.mode = types.AgentModeManaged
		createMock := be.On("Create", mock.Anything, mock.Anything).Return(&corev1.Secret{}, nil)
		defer createMock.Unset()
		nrepo, err := a.createRepository(repo)
		require.NoError(t, err)
		require.NotNil(t, nrepo)
	})
}

func Test_UpdateRepository(t *testing.T) {
	a, _ := newAgent(t)
	be := backend_mocks.NewRepository(t)
	repoMgr := repository.NewManager(be, "argocd", true)
	repoMgr.ManagedResources = manager.NewManagedResources()
	repoMgr.ObservedResources = manager.NewObservedResources()
	a.repoManager = repoMgr
	require.NotNil(t, a)
	repo := &corev1.Secret{
		ObjectMeta: v1.ObjectMeta{
			Name:            "test",
			Namespace:       "default",
			ResourceVersion: "12345",
		},
		Type: "Opaque",
		Data: map[string][]byte{
			"url": []byte("https://github.com/test/repo"),
		},
	}
	t.Run("Discard event because version has been seen already", func(t *testing.T) {
		a.mode = types.AgentModeManaged
		a.repoManager.Manage(repo.Name)
		defer a.repoManager.Unmanage(repo.Name)
		defer a.repoManager.ClearIgnored()
		a.repoManager.IgnoreChange(repo.Name, "12345")
		nrepo, err := a.updateRepository(repo)
		require.Nil(t, nrepo)
		require.ErrorContains(t, err, "has already been seen")
	})

	t.Run("Update repository using patch in managed mode", func(t *testing.T) {
		a.mode = types.AgentModeManaged
		a.repoManager.Manage(repo.Name)
		defer a.repoManager.Unmanage(repo.Name)

		getEvent := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&corev1.Secret{}, nil)
		defer getEvent.Unset()
		supportsPatchEvent := be.On("SupportsPatch").Return(true)
		defer supportsPatchEvent.Unset()
		patchEvent := be.On("Patch", mock.Anything, "test", "argocd", mock.Anything).Return(&corev1.Secret{}, nil)
		defer patchEvent.Unset()
		nrepo, err := a.updateRepository(repo)
		require.NoError(t, err)
		require.NotNil(t, nrepo)
	})

	t.Run("Update repository using update in managed mode", func(t *testing.T) {
		a.mode = types.AgentModeManaged
		a.repoManager.Manage(repo.Name)
		defer a.repoManager.Unmanage(repo.Name)

		getEvent := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&corev1.Secret{}, nil)
		defer getEvent.Unset()
		supportsPatchEvent := be.On("SupportsPatch").Return(false)
		defer supportsPatchEvent.Unset()
		updateEvent := be.On("Update", mock.Anything, mock.Anything).Return(&corev1.Secret{}, nil)
		defer updateEvent.Unset()
		nrepo, err := a.updateRepository(repo)
		require.NoError(t, err)
		require.NotNil(t, nrepo)
	})
}

func Test_processIncomingResourceResyncEvent(t *testing.T) {
	a, _ := newAgent(t)
	a.kubeClient.RestConfig = &rest.Config{}
	a.namespace = "test"
	a.context = context.Background()

	subject := &auth.AuthSubject{
		ClientID: "test",
	}
	subjectJSON, err := json.Marshal(subject)
	if err != nil {
		t.Fatalf("Failed to marshal subject: %v", err)
	}
	a.remote.SetClientID(string(subjectJSON))
	fmt.Println("a.remote.ClientID()", a.remote.ClientID())
	err = a.queues.Create(a.remote.ClientID())
	assert.Nil(t, err)
	a.emitter = event.NewEventSource("test")

	t.Run("discard SyncedResourceList request in managed mode", func(t *testing.T) {
		a.mode = types.AgentModeManaged

		ev, err := a.emitter.RequestSyncedResourceListEvent([]byte{})
		assert.Nil(t, err)

		expected := "agent can only handle SyncedResourceList request in the autonomous mode"
		err = a.processIncomingResourceResyncEvent(event.New(ev, targets.ResourceResync))
		assert.Equal(t, expected, err.Error())
	})

	t.Run("process SyncedResourceList request in autonomous mode", func(t *testing.T) {
		a.mode = types.AgentModeAutonomous

		ev, err := a.emitter.RequestSyncedResourceListEvent([]byte{})
		assert.Nil(t, err)

		err = a.processIncomingResourceResyncEvent(event.New(ev, targets.ResourceResync))
		assert.Nil(t, err)
	})

	t.Run("process SyncedResources in managed mode", func(t *testing.T) {
		a.mode = types.AgentModeManaged

		res := resources.ResourceKey{
			Name:      "sample",
			Namespace: "test",
			Kind:      "Application",
		}
		ev, err := a.emitter.SyncedResourceEvent(res)
		assert.Nil(t, err)

		err = a.processIncomingResourceResyncEvent(event.New(ev, targets.ResourceResync))
		assert.NotNil(t, err)
	})

	t.Run("discard SyncedResources in autonomous mode", func(t *testing.T) {
		a.mode = types.AgentModeAutonomous

		ev, err := a.emitter.SyncedResourceEvent(resources.ResourceKey{})
		assert.Nil(t, err)

		expected := "agent can only handle SyncedResource request in the managed mode"
		err = a.processIncomingResourceResyncEvent(event.New(ev, targets.ResourceResync))
		assert.Equal(t, expected, err.Error())
	})

	t.Run("process request update in autonomous mode", func(t *testing.T) {
		a.mode = types.AgentModeAutonomous

		update := &event.RequestUpdate{
			Name: "test",
			Kind: "Application",
		}
		ev, err := a.emitter.RequestUpdateEvent(update)
		assert.Nil(t, err)

		err = a.processIncomingResourceResyncEvent(event.New(ev, targets.ResourceResync))
		assert.NotNil(t, err)
	})

	t.Run("discard request update in managed mode", func(t *testing.T) {
		a.mode = types.AgentModeManaged

		update := &event.RequestUpdate{}
		ev, err := a.emitter.RequestUpdateEvent(update)
		assert.Nil(t, err)

		expected := "agent can only handle RequestUpdate in the autonomous mode"
		err = a.processIncomingResourceResyncEvent(event.New(ev, targets.ResourceResync))
		assert.Equal(t, expected, err.Error())
	})

	t.Run("process RequestResourceResync in managed mode", func(t *testing.T) {
		a.mode = types.AgentModeManaged

		ev, err := a.emitter.RequestResourceResyncEvent()
		assert.Nil(t, err)

		err = a.processIncomingResourceResyncEvent(event.New(ev, targets.ResourceResync))
		assert.Nil(t, err)
	})

	t.Run("discard RequestResourceResync in autonomous mode", func(t *testing.T) {
		a.mode = types.AgentModeAutonomous

		ev, err := a.emitter.RequestResourceResyncEvent()
		assert.Nil(t, err)

		expected := "agent can only handle ResourceResync request in the managed mode"
		err = a.processIncomingResourceResyncEvent(event.New(ev, targets.ResourceResync))
		assert.Equal(t, expected, err.Error())
	})
}

func Test_ProcessIncomingGPGKey(t *testing.T) {
	evs := event.NewEventSource("test")

	incomingCM := &corev1.ConfigMap{
		ObjectMeta: v1.ObjectMeta{
			Name:      "argocd-gpg-keys-cm",
			Namespace: "argocd",
		},
		Data: map[string]string{
			"my-key": "-----BEGIN PGP PUBLIC KEY BLOCK-----\n...",
		},
	}

	oldCM := incomingCM.DeepCopy()

	incomingCM.UID = ktypes.UID("new_uid")

	createdCM := incomingCM.DeepCopy()
	createdCM.UID = ktypes.UID("random_uid")
	createdCM.Annotations = map[string]string{
		manager.SourceUIDAnnotation: string(incomingCM.UID),
	}

	createAgent := func(t *testing.T) (*Agent, *backend_mocks.GPGKey) {
		t.Helper()
		a, _ := newAgent(t)
		a.mode = types.AgentModeManaged
		be := backend_mocks.NewGPGKey(t)
		a.gpgKeyManager = gpgkey.NewManager(be, "argocd")
		return a, be
	}

	t.Run("Create: Old GPG key with different UID must be deleted before creating the incoming GPG key", func(t *testing.T) {
		a, be := createAgent(t)

		oldCM.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.gpgKeyManager.Manage(oldCM.Name)
		defer a.gpgKeyManager.ClearManaged()

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldCM, nil)
		defer getMock.Unset()
		createMock := be.On("Create", mock.Anything, mock.Anything).Return(createdCM, nil)
		defer createMock.Unset()
		deleteMock := be.On("Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		defer deleteMock.Unset()

		ev := event.New(evs.GPGKeyEvent(event.Create, incomingCM), targets.GPGKey)
		err := a.processIncomingGPGKey(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		// compare the UID, delete old GPG key, and create a new GPG key.
		expectedCalls := []string{"Get", "Get", "Delete", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check if the new GPG key has the updated source UID annotation.
		cmInterface := be.Calls[3].ReturnArguments[0]
		latestCM, ok := cmInterface.(*corev1.ConfigMap)
		require.True(t, ok)
		require.Equal(t, string(incomingCM.UID), latestCM.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Create: Old GPG key with the same UID must be updated", func(t *testing.T) {
		a, be := createAgent(t)

		oldCM.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.gpgKeyManager.Manage(oldCM.Name)
		defer a.gpgKeyManager.ClearManaged()

		// The incoming GPG key's UID matches with the UID in the annotation
		newCM := incomingCM.DeepCopy()
		newCM.UID = ktypes.UID("old_uid")
		newCM.Labels = map[string]string{
			"name": "test",
		}

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldCM, nil)
		defer getMock.Unset()

		updatedCM := newCM.DeepCopy()
		updatedCM.Annotations = map[string]string{
			manager.SourceUIDAnnotation: string(newCM.UID),
		}
		updateMock := be.On("Update", mock.Anything, mock.Anything).Return(updatedCM, nil)
		defer updateMock.Unset()

		ev := event.New(evs.GPGKeyEvent(event.Create, newCM), targets.GPGKey)
		err := a.processIncomingGPGKey(ev)
		require.Nil(t, err)

		// Check if the API calls were made in the same order:
		expectedCalls := []string{"Get", "Get", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		cmInterface := be.Calls[2].ReturnArguments[0]
		latestCM, ok := cmInterface.(*corev1.ConfigMap)
		require.True(t, ok)
		require.Equal(t, newCM.Labels, latestCM.Labels)
		require.Equal(t, string(newCM.UID), latestCM.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Update: Old GPG key with different UID must be deleted and a new GPG key must be created", func(t *testing.T) {
		a, be := createAgent(t)

		oldCM.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.gpgKeyManager.Manage(oldCM.Name)
		defer a.gpgKeyManager.ClearManaged()

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldCM, nil)
		defer getMock.Unset()
		createMock := be.On("Create", mock.Anything, mock.Anything).Return(createdCM, nil)
		defer createMock.Unset()
		deleteMock := be.On("Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		defer deleteMock.Unset()

		// Create an Update event for the incoming GPG key
		ev := event.New(evs.GPGKeyEvent(event.SpecUpdate, incomingCM), targets.GPGKey)
		err := a.processIncomingGPGKey(ev)
		require.Nil(t, err)

		expectedCalls := []string{"Get", "Get", "Delete", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check if the new GPG key has the updated source UID annotation.
		cmInterface := be.Calls[3].ReturnArguments[0]
		latestCM, ok := cmInterface.(*corev1.ConfigMap)
		require.True(t, ok)
		require.Equal(t, string(incomingCM.UID), latestCM.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Update: incoming GPG key must be created if it doesn't exist while handling update event", func(t *testing.T) {
		a, be := createAgent(t)

		newCM := incomingCM.DeepCopy()

		notFoundError := kerrors.NewNotFound(schema.GroupResource{
			Group: "", Resource: "configmap",
		}, newCM.Name)
		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(nil, notFoundError)
		defer getMock.Unset()
		createMock := be.On("Create", mock.Anything, mock.Anything).Return(createdCM, nil)
		defer createMock.Unset()

		// Create an Update event for the incoming GPG key
		ev := event.New(evs.GPGKeyEvent(event.SpecUpdate, newCM), targets.GPGKey)
		err := a.processIncomingGPGKey(ev)
		require.Nil(t, err)

		expectedCalls := []string{"Get", "Create"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)

		// Check if the new GPG key has the updated source UID annotation.
		cmInterface := be.Calls[1].ReturnArguments[0]
		latestCM, ok := cmInterface.(*corev1.ConfigMap)
		require.True(t, ok)
		require.Equal(t, createdCM, latestCM)
		require.Equal(t, string(newCM.UID), latestCM.Annotations[manager.SourceUIDAnnotation])
	})

	t.Run("Delete: Old GPG key must be deleted", func(t *testing.T) {
		a, be := createAgent(t)

		oldCM.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.gpgKeyManager.Manage(oldCM.Name)
		defer a.gpgKeyManager.ClearManaged()

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldCM, nil)
		defer getMock.Unset()
		deleteMock := be.On("Delete", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		defer deleteMock.Unset()

		// Create a delete event for the incoming GPG key
		ev := event.New(evs.GPGKeyEvent(event.Delete, incomingCM), targets.GPGKey)
		err := a.processIncomingGPGKey(ev)
		require.Nil(t, err)

		expectedCalls := []string{"Get", "Get", "Delete"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
		require.False(t, a.gpgKeyManager.IsManaged(incomingCM.Name))
	})

	t.Run("Unknown event type should not do anything", func(t *testing.T) {
		a, be := createAgent(t)

		oldCM.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldCM, nil)
		defer getMock.Unset()

		// Create an unknown event type
		ev := event.New(evs.GPGKeyEvent(event.EventType("Unknown"), incomingCM), targets.GPGKey)
		err := a.processIncomingGPGKey(ev)
		require.Nil(t, err)

		// Only the Get call for CompareSourceUID should be made, no other backend operations
		expectedCalls := []string{"Get"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})

	t.Run("Create: upsert policy skips delete and updates in-place", func(t *testing.T) {
		a, be := createAgent(t)
		oldCM.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.gpgKeyManager.Manage(oldCM.Name)
		defer a.gpgKeyManager.ClearManaged()

		a.mismatchPolicy = manager.MismatchPolicyUpsert

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldCM, nil)
		defer getMock.Unset()
		updateMock := be.On("Update", mock.Anything, mock.Anything).Return(incomingCM, nil)
		defer updateMock.Unset()

		ev := event.New(evs.GPGKeyEvent(event.Create, incomingCM), targets.GPGKey)
		err := a.processIncomingGPGKey(ev)
		require.Nil(t, err)

		expectedCalls := []string{"Get", "Get", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})

	t.Run("SpecUpdate: upsert policy skips delete and updates in-place", func(t *testing.T) {
		a, be := createAgent(t)
		oldCM.Annotations = map[string]string{
			manager.SourceUIDAnnotation: "old_uid",
		}
		a.gpgKeyManager.Manage(oldCM.Name)
		defer a.gpgKeyManager.ClearManaged()

		a.mismatchPolicy = manager.MismatchPolicyUpsert

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(oldCM, nil)
		defer getMock.Unset()
		updateMock := be.On("Update", mock.Anything, mock.Anything).Return(incomingCM, nil)
		defer updateMock.Unset()

		ev := event.New(evs.GPGKeyEvent(event.SpecUpdate, incomingCM), targets.GPGKey)
		err := a.processIncomingGPGKey(ev)
		require.Nil(t, err)

		expectedCalls := []string{"Get", "Get", "Update"}
		gotCalls := []string{}
		for _, call := range be.Calls {
			gotCalls = append(gotCalls, call.Method)
		}
		require.Equal(t, expectedCalls, gotCalls)
	})
}

func Test_CreateGPGKey(t *testing.T) {
	a, _ := newAgent(t)
	be := backend_mocks.NewGPGKey(t)
	gpgMgr := gpgkey.NewManager(be, "argocd")
	a.gpgKeyManager = gpgMgr
	a.mode = types.AgentModeManaged
	require.NotNil(t, a)
	cm := &corev1.ConfigMap{
		ObjectMeta: v1.ObjectMeta{
			Name:      "argocd-gpg-keys-cm",
			Namespace: "argocd",
		},
		Data: map[string]string{
			"my-key": "-----BEGIN PGP PUBLIC KEY BLOCK-----\n...",
		},
	}

	t.Run("GPG key already managed calls updateGPGKey", func(t *testing.T) {
		defer a.gpgKeyManager.Unmanage(cm.Name)
		a.gpgKeyManager.Manage(cm.Name)

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&corev1.ConfigMap{}, nil)
		defer getMock.Unset()
		updateMock := be.On("Update", mock.Anything, mock.Anything).Return(&corev1.ConfigMap{}, nil)
		defer updateMock.Unset()

		ncm, err := a.createGPGKey(cm)
		require.NoError(t, err)
		require.NotNil(t, ncm)
	})

	t.Run("Create GPG key", func(t *testing.T) {
		defer a.gpgKeyManager.Unmanage(cm.Name)
		createMock := be.On("Create", mock.Anything, mock.Anything).Return(&corev1.ConfigMap{}, nil)
		defer createMock.Unset()
		ncm, err := a.createGPGKey(cm)
		require.NoError(t, err)
		require.NotNil(t, ncm)
	})
}

func Test_UpdateGPGKey(t *testing.T) {
	a, _ := newAgent(t)
	be := backend_mocks.NewGPGKey(t)
	gpgMgr := gpgkey.NewManager(be, "argocd")
	a.gpgKeyManager = gpgMgr
	a.mode = types.AgentModeManaged
	require.NotNil(t, a)
	cm := &corev1.ConfigMap{
		ObjectMeta: v1.ObjectMeta{
			Name:            "argocd-gpg-keys-cm",
			Namespace:       "argocd",
			ResourceVersion: "12345",
		},
		Data: map[string]string{
			"my-key": "-----BEGIN PGP PUBLIC KEY BLOCK-----\n...",
		},
	}

	t.Run("Discard event because version has been seen already", func(t *testing.T) {
		a.gpgKeyManager.Manage(cm.Name)
		defer a.gpgKeyManager.Unmanage(cm.Name)
		defer a.gpgKeyManager.ClearIgnored()
		a.gpgKeyManager.IgnoreChange(cm.Name, "12345")
		ncm, err := a.updateGPGKey(cm)
		require.Nil(t, ncm)
		require.ErrorContains(t, err, "has already been seen")
	})

	t.Run("Update GPG key in managed mode", func(t *testing.T) {
		a.gpgKeyManager.Manage(cm.Name)
		defer a.gpgKeyManager.Unmanage(cm.Name)

		getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(&corev1.ConfigMap{}, nil)
		defer getMock.Unset()
		updateMock := be.On("Update", mock.Anything, mock.Anything).Return(&corev1.ConfigMap{}, nil)
		defer updateMock.Unset()
		ncm, err := a.updateGPGKey(cm)
		require.NoError(t, err)
		require.NotNil(t, ncm)
	})
}

func Test_identityAction(t *testing.T) {
	tests := []struct {
		name     string
		result   *application.IdentityCompareResult
		expected identityActionType
	}{
		{
			name: "same principal, same source-uid → update",
			result: &application.IdentityCompareResult{
				Exists:            true,
				SourceUIDMatch:    true,
				PrincipalUIDMatch: true,
			},
			expected: identityActionUpdate,
		},
		{
			name: "same principal, different source-uid → delete/recreate",
			result: &application.IdentityCompareResult{
				Exists:            true,
				SourceUIDMatch:    false,
				PrincipalUIDMatch: true,
			},
			expected: identityActionMismatch,
		},
		{
			name: "same principal, missing source-uid → stamp",
			result: &application.IdentityCompareResult{
				Exists:            true,
				MissingSourceUID:  true,
				PrincipalUIDMatch: true,
			},
			expected: identityActionUpdateStampUID,
		},
		{
			name: "different principal → transition",
			result: &application.IdentityCompareResult{
				Exists:              true,
				SourceUIDMatch:      false,
				PrincipalUIDMatch:   false,
				PrincipalTransition: true,
			},
			expected: identityActionTransition,
		},
		{
			name: "different principal, missing source-uid → transition takes priority",
			result: &application.IdentityCompareResult{
				Exists:              true,
				MissingSourceUID:    true,
				PrincipalUIDMatch:   false,
				PrincipalTransition: true,
			},
			expected: identityActionTransition,
		},
		{
			name: "backward compat: no principal-uid, source-uid match → update",
			result: &application.IdentityCompareResult{
				Exists:              true,
				SourceUIDMatch:      true,
				PrincipalUIDMatch:   true,
				MissingPrincipalUID: true,
			},
			expected: identityActionUpdate,
		},
		{
			name: "backward compat: no principal-uid, source-uid mismatch → delete/recreate",
			result: &application.IdentityCompareResult{
				Exists:              true,
				SourceUIDMatch:      false,
				PrincipalUIDMatch:   true,
				MissingPrincipalUID: true,
			},
			expected: identityActionMismatch,
		},
		{
			name: "adopted principal-uid, source-uid mismatch → transition (pre-upgrade failover)",
			result: &application.IdentityCompareResult{
				Exists:              true,
				SourceUIDMatch:      false,
				PrincipalUIDMatch:   true,
				AdoptedPrincipalUID: true,
			},
			expected: identityActionTransition,
		},
		{
			name: "adopted principal-uid, source-uid match → update",
			result: &application.IdentityCompareResult{
				Exists:              true,
				SourceUIDMatch:      true,
				PrincipalUIDMatch:   true,
				AdoptedPrincipalUID: true,
			},
			expected: identityActionUpdate,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action := identityAction(tt.result)
			assert.Equal(t, tt.expected, action)
		})
	}
}

func Test_processIncomingApplication_TransitionUsesResolvedSourceUID(t *testing.T) {
	a, _ := newAgent(t)
	a.mode = types.AgentModeManaged

	be := backend_mocks.NewApplication(t)
	var err error
	a.appManager, err = application.NewApplicationManager(be, "argocd", application.WithAllowUpsert(true),
		application.WithRole(manager.ManagerRoleAgent), application.WithMode(manager.ManagerModeManaged))
	require.NoError(t, err)

	existingApp := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{
			Name:      "test",
			Namespace: "argocd",
			Annotations: map[string]string{
				manager.SourceUIDAnnotation:    "old-source-uid",
				manager.PrincipalUIDAnnotation: "principal-A",
			},
		},
	}
	incomingApp := existingApp.DeepCopy()
	incomingApp.UID = ktypes.UID("new-principal-uid")
	incomingApp.Annotations[manager.SourceUIDAnnotation] = "old-source-uid"

	getMock := be.On("Get", mock.Anything, mock.Anything, mock.Anything).Return(existingApp, nil)
	defer getMock.Unset()
	supportsPatchMock := be.On("SupportsPatch").Return(false)
	defer supportsPatchMock.Unset()

	var updatedArg *v1alpha1.Application
	updateMock := be.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		updatedArg = args.Get(1).(*v1alpha1.Application).DeepCopy()
	}).Return(existingApp.DeepCopy(), nil)
	defer updateMock.Unset()

	evs := event.NewEventSource("test")
	ce := evs.ApplicationEvent(event.SpecUpdate, incomingApp)
	event.SetPrincipalUID(ce, "principal-B")

	err = a.processIncomingApplication(event.New(ce, targets.Application))
	require.NoError(t, err)
	require.NotNil(t, updatedArg)
	assert.Equal(t, "old-source-uid", updatedArg.Annotations[manager.SourceUIDAnnotation])
	assert.True(t, a.sourceCache.Application.Contains(ktypes.UID("old-source-uid")))
	assert.False(t, a.sourceCache.Application.Contains(ktypes.UID("new-principal-uid")))
}

func Test_getTargetNamespaceForApp(t *testing.T) {
	tests := []struct {
		name                    string
		agentNamespace          string
		principalNamespace      string
		destinationBasedMapping bool
		agentMode               types.AgentMode
		appNamespace            string
		expected                string
		expectAnnotation        bool
	}{
		{
			name:                    "Remaps principal namespace to agent namespace and stamps annotation",
			agentNamespace:          "argocd-agent",
			principalNamespace:      "argocd",
			destinationBasedMapping: true,
			agentMode:               types.AgentModeManaged,
			appNamespace:            "argocd",
			expected:                "argocd-agent",
			expectAnnotation:        true,
		},
		{
			name:                    "No remap and no annotation when app namespace differs from principal",
			agentNamespace:          "argocd-agent",
			principalNamespace:      "argocd",
			destinationBasedMapping: true,
			agentMode:               types.AgentModeManaged,
			appNamespace:            "tenant-apps",
			expected:                "tenant-apps",
			expectAnnotation:        false,
		},
		{
			name:                    "Tenant namespace same as agent namespace gets no annotation",
			agentNamespace:          "argocd-agent",
			principalNamespace:      "argocd",
			destinationBasedMapping: true,
			agentMode:               types.AgentModeManaged,
			appNamespace:            "argocd-agent",
			expected:                "argocd-agent",
			expectAnnotation:        false,
		},
		{
			name:                    "Falls back to agent namespace without destination-based mapping",
			agentNamespace:          "argocd-agent",
			principalNamespace:      "argocd",
			destinationBasedMapping: false,
			agentMode:               types.AgentModeManaged,
			appNamespace:            "argocd",
			expected:                "argocd-agent",
			expectAnnotation:        false,
		},
		{
			name:                    "Falls back to agent namespace in autonomous mode",
			agentNamespace:          "argocd-agent",
			principalNamespace:      "argocd",
			destinationBasedMapping: true,
			agentMode:               types.AgentModeAutonomous,
			appNamespace:            "argocd",
			expected:                "argocd-agent",
			expectAnnotation:        false,
		},
		{
			name:                    "Same namespace on agent and principal skips annotation",
			agentNamespace:          "argocd",
			principalNamespace:      "argocd",
			destinationBasedMapping: true,
			agentMode:               types.AgentModeManaged,
			appNamespace:            "argocd",
			expected:                "argocd",
			expectAnnotation:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &Agent{
				namespace:               tt.agentNamespace,
				principalNamespace:      tt.principalNamespace,
				destinationBasedMapping: tt.destinationBasedMapping,
				mode:                    tt.agentMode,
			}
			app := &v1alpha1.Application{
				ObjectMeta: v1.ObjectMeta{
					Name:      "myapp",
					Namespace: tt.appNamespace,
				},
			}
			result := a.getTargetNamespaceForApp(app)
			assert.Equal(t, tt.expected, result)

			_, hasAnnotation := app.Annotations[manager.NamespaceRemappedAnnotation]
			if tt.expectAnnotation {
				assert.True(t, hasAnnotation, "expected namespace-remapped annotation")
				assert.Equal(t, "true", app.Annotations[manager.NamespaceRemappedAnnotation])
			} else {
				assert.False(t, hasAnnotation, "did not expect namespace-remapped annotation")
			}
		})
	}
}

func Test_processIncomingApplication_AdoptsExistingApplications(t *testing.T) {
	a, _ := newAgent(t)
	a.mode = types.AgentModeManaged
	a.emitter = event.NewEventSource("test")
	var be *backend_mocks.Application
	var getMock, updateMock, patchMock *mock.Call
	var updatedApp *v1alpha1.Application

	incomingApp := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{
			Name:      "test-app",
			Namespace: "argocd",
			UID:       ktypes.UID("new-app"),
		},
	}

	existingApp := incomingApp.DeepCopy()
	existingApp.UID = ktypes.UID("existing-app")

	expectedPrincipalUID := "principal-uid"

	configureManager := func(t *testing.T, app *v1alpha1.Application) {
		t.Helper()
		be = backend_mocks.NewApplication(t)
		var err error
		a.appManager, err = application.NewApplicationManager(be, "argocd",
			application.WithAllowUpsert(true),
			application.WithRole(manager.ManagerRoleAgent),
			application.WithMode(manager.ManagerModeManaged))
		require.NoError(t, err)

		getMock = be.On("Get", mock.Anything, "test-app", "argocd").Return(app, nil)

		updateMock = be.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			updatedApp = args.Get(1).(*v1alpha1.Application).DeepCopy()
		}).Return(app, nil)

		patchMock = be.On("SupportsPatch").Return(false)
	}

	unsetMocks := func(t *testing.T) {
		t.Helper()
		getMock.Unset()
		updateMock.Unset()
		patchMock.Unset()
	}

	clearUpdatedApp := func() {
		updatedApp = nil
	}

	t.Run("Existing application gets stamped with principal uid when enabled", func(t *testing.T) {
		defer unsetMocks(t)
		defer clearUpdatedApp()

		configureManager(t, existingApp.DeepCopy())

		evs := event.NewEventSource("test-app")
		ce := evs.ApplicationEvent(event.Create, incomingApp)
		event.SetPrincipalUID(ce, expectedPrincipalUID)

		err := a.processIncomingApplication(event.New(ce, targets.Application))
		require.NoError(t, err)
		require.NotNil(t, updatedApp)
		require.NotNil(t, updatedApp.Annotations)

		sourceUID, exists := updatedApp.Annotations[manager.SourceUIDAnnotation]
		require.True(t, exists)
		require.Equal(t, string(incomingApp.UID), sourceUID)

		principalUID, exists := updatedApp.Annotations[manager.PrincipalUIDAnnotation]
		require.True(t, exists)
		require.Equal(t, expectedPrincipalUID, principalUID)
	})

	t.Run("Existing application does not get principal uid when adoption is disabled on existing application", func(t *testing.T) {
		defer unsetMocks(t)
		defer clearUpdatedApp()

		existingAppWithAnnotation := existingApp.DeepCopy()
		existingAppWithAnnotation.SetAnnotations(map[string]string{
			manager.AdoptionPolicyAnnotation: string(manager.AdoptionPolicyNever),
		})
		configureManager(t, existingAppWithAnnotation)

		evs := event.NewEventSource("test-app")
		ce := evs.ApplicationEvent(event.Create, incomingApp)
		event.SetPrincipalUID(ce, expectedPrincipalUID)

		err := a.processIncomingApplication(event.New(ce, targets.Application))
		require.NoError(t, err)
		require.Nil(t, updatedApp)
	})

	t.Run("Existing application does not get principal uid when adoption is disabled globally", func(t *testing.T) {
		defer unsetMocks(t)
		defer clearUpdatedApp()

		a.adoptionPolicy = manager.AdoptionPolicyNever

		configureManager(t, existingApp.DeepCopy())

		evs := event.NewEventSource("test-app")
		ce := evs.ApplicationEvent(event.Create, incomingApp)
		event.SetPrincipalUID(ce, expectedPrincipalUID)

		err := a.processIncomingApplication(event.New(ce, targets.Application))
		require.NoError(t, err)
		require.Nil(t, updatedApp)
	})

	t.Run("Existing application gets stamped if adoption is globally disabled but enabled on app", func(t *testing.T) {
		defer unsetMocks(t)
		defer clearUpdatedApp()

		a.adoptionPolicy = manager.AdoptionPolicyNever

		existingAppWithAnnotation := existingApp.DeepCopy()
		existingAppWithAnnotation.SetAnnotations(map[string]string{
			manager.AdoptionPolicyAnnotation: string(manager.AdoptionPolicyAlways),
		})
		configureManager(t, existingAppWithAnnotation)

		evs := event.NewEventSource("test-app")
		ce := evs.ApplicationEvent(event.Create, incomingApp)
		event.SetPrincipalUID(ce, expectedPrincipalUID)

		err := a.processIncomingApplication(event.New(ce, targets.Application))
		require.NoError(t, err)
		require.NotNil(t, updatedApp)
		require.NotNil(t, updatedApp.Annotations)

		sourceUID, exists := updatedApp.Annotations[manager.SourceUIDAnnotation]
		require.True(t, exists)
		require.Equal(t, string(incomingApp.UID), sourceUID)

		principalUID, exists := updatedApp.Annotations[manager.PrincipalUIDAnnotation]
		require.True(t, exists)
		require.Equal(t, expectedPrincipalUID, principalUID)
	})
}

func Test_ProcessIncomingApplication_Terminating(t *testing.T) {
	newIncoming := func() *v1alpha1.Application {
		return &v1alpha1.Application{ObjectMeta: v1.ObjectMeta{
			Name:        "guestbook",
			Namespace:   "argocd",
			Annotations: map[string]string{manager.SourceUIDAnnotation: "source-uid"},
		}}
	}

	tests := []struct {
		name        string
		eventType   event.EventType
		terminating bool
		wantCreated bool
	}{
		{name: "create event for an application that is not terminating", eventType: event.Create, wantCreated: true},
		{name: "spec update for an application that is not terminating", eventType: event.SpecUpdate, wantCreated: true},
		{name: "create event for an application that is being deleted", eventType: event.Create, terminating: true},
		{name: "spec update for an application that is being deleted", eventType: event.SpecUpdate, terminating: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, kubec := newAgentManaged(t)
			a.context = context.Background()
			incoming := newIncoming()
			if tt.terminating {
				incoming.DeletionTimestamp = ptr.To(v1.Now())
			}
			ce := event.NewEventSource("principal").ApplicationEvent(tt.eventType, incoming)

			err := a.processIncomingApplication(event.New(ce, targets.Application))

			require.NoError(t, err)
			_, err = kubec.ApplicationsClientset.ArgoprojV1alpha1().Applications("argocd").Get(context.Background(), "guestbook", v1.GetOptions{})
			if tt.wantCreated {
				require.NoError(t, err)
			} else {
				require.True(t, kerrors.IsNotFound(err), "an application that is being deleted must not be created")
			}
		})
	}
}

// Test_ManagedDeleteWithTransientUpdateFailure covers the principal deleting an
// application while the agent's update that carries the deletionTimestamp
// fails with an error that is worth retrying. The deletion goes through, so the
// event must be ACKed, and a redelivery must not bring the application back.
func Test_ManagedDeleteWithTransientUpdateFailure(t *testing.T) {
	existing := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{
			Name:        "guestbook",
			Namespace:   "argocd",
			Annotations: map[string]string{manager.SourceUIDAnnotation: "source-uid"},
		},
	}

	a, kubec := newAgentManaged(t, existing.DeepCopy())
	a.context = context.Background()
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")
	require.NoError(t, a.appManager.Manage(existing.QualifiedName()))

	appC, ok := kubec.ApplicationsClientset.(*fakeappclient.Clientset)
	require.True(t, ok)
	var failures atomic.Int32
	transient := func(k8stesting.Action) (bool, runtime.Object, error) {
		if failures.Add(1) == 1 {
			return true, nil, kerrors.NewInternalError(fmt.Errorf("the update failed"))
		}
		return false, nil, nil
	}
	appC.PrependReactor("patch", "applications", transient)
	appC.PrependReactor("update", "applications", transient)

	incoming := existing.DeepCopy()
	incoming.DeletionTimestamp = ptr.To(v1.Now())
	ev := event.New(event.NewEventSource("principal").ApplicationEvent(event.SpecUpdate, incoming), targets.Application)
	appGone := func(t *testing.T) {
		t.Helper()
		_, err := appC.ArgoprojV1alpha1().Applications("argocd").Get(context.Background(), "guestbook", v1.GetOptions{})
		require.True(t, kerrors.IsNotFound(err), "expected the application to be gone, got err=%v", err)
	}

	err := a.processIncomingEvent(ev)

	require.NoError(t, err, "the deletion went through, so the event must be ACKed")
	require.Equal(t, int32(1), failures.Load(), "the update must have failed once")
	appGone(t)

	// What the informer does once the application is gone.
	a.addAppDeletionToQueue(existing.DeepCopy())
	require.False(t, a.appManager.IsManaged(existing.QualifiedName()))

	// The principal sends the event again, e.g. because the ACK got lost.
	require.NoError(t, a.processIncomingEvent(ev))
	appGone(t)
}

// Test_ManagedDeleteRetriesWhenFinalizersMustChange covers the same failure as
// above for an event that also removes a finalizer. The deletion does not
// remove finalizers, so the event must not be ACKed before the update went
// through.
func Test_ManagedDeleteRetriesWhenFinalizersMustChange(t *testing.T) {
	existing := &v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{
			Name:        "guestbook",
			Namespace:   "argocd",
			Annotations: map[string]string{manager.SourceUIDAnnotation: "source-uid"},
			Finalizers:  []string{"resources-finalizer.argocd.argoproj.io"},
		},
	}

	a, kubec := newAgentManaged(t, existing.DeepCopy())
	a.context = context.Background()
	a.remote.SetClientID("agent")
	a.emitter = event.NewEventSource("principal")
	require.NoError(t, a.appManager.Manage(existing.QualifiedName()))

	appC, ok := kubec.ApplicationsClientset.(*fakeappclient.Clientset)
	require.True(t, ok)
	var failures atomic.Int32
	appC.PrependReactor("patch", "applications", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failures.Add(1) == 1 {
			return true, nil, kerrors.NewInternalError(fmt.Errorf("the update failed"))
		}
		return false, nil, nil
	})
	// Like a real API server, which keeps an application with finalizers, the fake one must not delete it.
	appC.PrependReactor("delete", "applications", func(k8stesting.Action) (bool, runtime.Object, error) {
		current, err := appC.Tracker().Get(v1alpha1.SchemeGroupVersion.WithResource("applications"), "argocd", "guestbook")
		if err == nil && len(current.(*v1alpha1.Application).Finalizers) > 0 {
			return true, nil, kerrors.NewConflict(schema.GroupResource{Group: "argoproj.io", Resource: "applications"}, "guestbook", fmt.Errorf("finalizers are still set"))
		}
		return false, nil, nil
	})

	incoming := existing.DeepCopy()
	incoming.Finalizers = nil
	incoming.DeletionTimestamp = ptr.To(v1.Now())
	ev := event.New(event.NewEventSource("principal").ApplicationEvent(event.SpecUpdate, incoming), targets.Application)

	err := a.processIncomingEvent(ev)

	require.Error(t, err)
	require.True(t, kube.IsRetryableError(err), "the agent skips the ACK for retryable errors: %v", err)
	got, getErr := appC.ArgoprojV1alpha1().Applications("argocd").Get(context.Background(), "guestbook", v1.GetOptions{})
	require.NoError(t, getErr, "the application must stay until its finalizers are removed")
	require.Equal(t, existing.Finalizers, got.Finalizers)

	require.NoError(t, a.processIncomingEvent(ev), "the retry removes the finalizers and deletes the application")
	_, getErr = appC.ArgoprojV1alpha1().Applications("argocd").Get(context.Background(), "guestbook", v1.GetOptions{})
	require.True(t, kerrors.IsNotFound(getErr), "expected the application to be gone, got err=%v", getErr)
}
