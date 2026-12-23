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

package e2e

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/manager/appproject"
	"github.com/argoproj-labs/argocd-agent/test/e2e/fixture"
	argoapp "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type CacheTestSuite struct {
	fixture.BaseSuite
}

func TestCacheTestSuite(t *testing.T) {
	suite.Run(t, new(CacheTestSuite))
}

func (suite *CacheTestSuite) TearDownTest() {
	suite.BaseSuite.TearDownTest()
}

func (suite *CacheTestSuite) SetupTest() {
	if !fixture.IsProcessRunning(fixture.PrincipalName, suite.T()) {
		// Start the principal if it is not running and wait for it to be ready
		suite.Require().NoError(fixture.StartProcess(fixture.PrincipalName, suite.T()))
		fixture.CheckReadiness(suite.T(), fixture.PrincipalName)
	} else {
		// If principal is already running, verify that it is ready
		fixture.CheckReadiness(suite.T(), fixture.PrincipalName)
	}

	if !fixture.IsProcessRunning(fixture.AgentManagedName, suite.T()) {
		// Start the agent if it is not running and wait for it to be ready
		suite.Require().NoError(fixture.StartProcess(fixture.AgentManagedName, suite.T()))
		fixture.CheckReadiness(suite.T(), fixture.AgentManagedName)
	} else {
		// If agent is already running, verify that it is ready
		fixture.CheckReadiness(suite.T(), fixture.AgentManagedName)
	}

	suite.BaseSuite.SetupTest()
}

// This test validates the scenario when a user creates an application in principal and it is deployed in managed-cluster by agent.
// Now if user tries to directly change the application in managed-cluster, then agent should revert those changes.
// But when user makes changes in principal, then they are successfully propagated to managed-cluster.
func (suite *CacheTestSuite) Test_RevertManagedClusterChanges() {
	requires := suite.Require()

	// Create a managed application in the principal-cluster and ensure it is deployed into managed-cluster
	app := createApp(suite.Ctx, suite.PrincipalClient, requires)
	principalKey := fixture.ToNamespacedName(&app)
	agentKey := types.NamespacedName{Name: app.Name, Namespace: fixture.ManagedAgentAppNamespace()}
	app = validateManagedAppCreated(suite.Ctx, suite.ManagedAgentClient, suite.PrincipalClient, principalKey, agentKey, requires)

	// Case 1: Modify the application directly in the managed-cluster,
	// but changes are reverted to be in sync with principal
	updateAppInfo(suite.Ctx, suite.ManagedAgentClient, agentKey, []string{"a", "b"}, requires)
	validateAppReverted(suite.Ctx, suite.ManagedAgentClient, &app, agentKey, requires, suite.T())

	// Case 2:  Modify the application on the principal-cluster and
	// ensure new updates are propagated to the managed-cluster
	updateAppInfo(suite.Ctx, suite.PrincipalClient, principalKey, []string{"a", "b"}, requires)
	validateAppInfoUpdated(suite.Ctx, suite.ManagedAgentClient, agentKey, []string{"a", "b"}, requires)

	// Case 3: Again modify the application directly in the managed-agent,
	// but this time application is reverted to state of Case 2.
	updateAppInfo(suite.Ctx, suite.ManagedAgentClient, agentKey, []string{"x", "y"}, requires)
	requires.NoError(suite.PrincipalClient.Get(suite.Ctx, principalKey, &app, metav1.GetOptions{}))
	app.Spec.Destination.Name = "in-cluster"
	app.Spec.Destination.Server = ""
	validateAppReverted(suite.Ctx, suite.ManagedAgentClient, &app, agentKey, requires, suite.T())
}

// This test validates the scenario when agent is disconnected with principal and then user tries
// to directly changes the application in managed-cluster, in this case agent should revert those changes.
func (suite *CacheTestSuite) Test_RevertDisconnectedManagedClusterChanges() {
	requires := suite.Require()

	// Create a managed application in the principal-cluster and ensure it is deployed into managed-cluster
	app := createApp(suite.Ctx, suite.PrincipalClient, requires)
	principalKey := fixture.ToNamespacedName(&app)
	agentKey := types.NamespacedName{Name: app.Name, Namespace: fixture.ManagedAgentAppNamespace()}
	app = validateManagedAppCreated(suite.Ctx, suite.ManagedAgentClient, suite.PrincipalClient, principalKey, agentKey, requires)

	// Case 1: Agent is disconnected with principal, now modify the application directly in the managed-cluster,
	// but changes should be reverted, to be in sync with last known state of principal application
	requires.NoError(fixture.StopProcess(fixture.PrincipalName, suite.T()))
	requires.Eventually(func() bool {
		return !fixture.IsProcessRunning(fixture.PrincipalName, suite.T())
	}, 30*time.Second, 1*time.Second)

	updateAppInfo(suite.Ctx, suite.ManagedAgentClient, agentKey, []string{"a", "b"}, requires)
	validateAppReverted(suite.Ctx, suite.ManagedAgentClient, &app, agentKey, requires, suite.T())

	// Case 2: Agent is reconnected with principal and now changes done in principal should reflect in managed-cluster
	requires.NoError(fixture.StartProcess(fixture.PrincipalName, suite.T()))
	fixture.CheckReadiness(suite.T(), fixture.PrincipalName)

	updateAppInfo(suite.Ctx, suite.PrincipalClient, principalKey, []string{"a", "b"}, requires)
	validateAppInfoUpdated(suite.Ctx, suite.ManagedAgentClient, agentKey, []string{"a", "b"}, requires)
}

// This test is to validate the case when agent is restarted and managed-cluster app is still in sync with principal,
// hence no update events are sent from principal to agent. In this case agent internally recreates application cache
// and still reverts any direct changes done in managed-cluster.
func (suite *CacheTestSuite) Test_CacheRecreatedOnRestart() {
	requires := suite.Require()

	// Create a managed application in the principal-cluster and ensure it is deployed into managed-cluster
	app := createApp(suite.Ctx, suite.PrincipalClient, requires)
	principalKey := fixture.ToNamespacedName(&app)
	agentKey := types.NamespacedName{Name: app.Name, Namespace: fixture.ManagedAgentAppNamespace()}
	app = validateManagedAppCreated(suite.Ctx, suite.ManagedAgentClient, suite.PrincipalClient, principalKey, agentKey, requires)

	// Case 1: Agent is restarted, now make direct changes in the managed-cluster,
	// but they should be reverted to be in sync with last known state of principal app
	fixture.RestartAgent(suite.T(), fixture.AgentManagedName)
	fixture.CheckReadiness(suite.T(), fixture.AgentManagedName)

	updateAppInfo(suite.Ctx, suite.ManagedAgentClient, agentKey, []string{"a", "b"}, requires)
	validateAppReverted(suite.Ctx, suite.ManagedAgentClient, &app, agentKey, requires, suite.T())

	// Case 2:  Modify the application on the principal-cluster and
	// ensure new updates are propagated to the managed-cluster
	updateAppInfo(suite.Ctx, suite.PrincipalClient, principalKey, []string{"a", "b"}, requires)
	validateAppInfoUpdated(suite.Ctx, suite.ManagedAgentClient, agentKey, []string{"a", "b"}, requires)
}

// This test validates the scenario when agent is down, but user still makes changes in application manifest
// directly on managed-cluster, but when agent is up again, it should revert those changes.
func (suite *CacheTestSuite) Test_RevertManagedClusterOfflineChanges() {
	requires := suite.Require()

	// Create a managed application in the principal-cluster and ensure it is deployed into managed-cluster
	app := createApp(suite.Ctx, suite.PrincipalClient, requires)
	principalKey := fixture.ToNamespacedName(&app)
	agentKey := types.NamespacedName{Name: app.Name, Namespace: fixture.ManagedAgentAppNamespace()}
	app = validateManagedAppCreated(suite.Ctx, suite.ManagedAgentClient, suite.PrincipalClient, principalKey, agentKey, requires)

	// Agent in not running, but still make changes in the managed-cluster application manifest.
	// When agent is restarted, these changes should be reverted to be in sync with principal.
	requires.Eventually(func() bool {
		return fixture.IsProcessRunning(fixture.AgentManagedName, suite.T())
	}, 60*time.Second, 1*time.Second)

	requires.NoError(fixture.StopProcess(fixture.AgentManagedName, suite.T()))
	requires.Eventually(func() bool {
		return !fixture.IsProcessRunning(fixture.AgentManagedName, suite.T())
	}, 60*time.Second, 1*time.Second)

	updateAppInfo(suite.Ctx, suite.ManagedAgentClient, agentKey, []string{"a", "b"}, requires)

	requires.NoError(fixture.StartProcess(fixture.AgentManagedName, suite.T()))
	fixture.CheckReadiness(suite.T(), fixture.AgentManagedName)
	validateAppReverted(suite.Ctx, suite.ManagedAgentClient, &app, agentKey, requires, suite.T())
}

// This test validates the scenario when a user creates an application in autonomous-agent and it is synced to the control-plane.
// Now if user tries to directly change the application on the control-plane, then principal should revert those changes.
func (suite *CacheTestSuite) Test_RevertAutonomousAppChanges() {
	requires := suite.Require()

	// Create an autonomous app on the workload cluster and ensure it is synced to the control-plane
	app := createAutonomousApp(suite.Ctx, suite.AutonomousAgentClient, requires)

	agentKey := fixture.ToNamespacedName(&app)
	principalKey := types.NamespacedName{Name: app.Name, Namespace: "agent-autonomous"}

	principalApp := argoapp.Application{}
	requires.Eventually(func() bool {
		err := suite.PrincipalClient.Get(suite.Ctx, principalKey, &principalApp, metav1.GetOptions{})
		return err == nil
	}, 30*time.Second, 1*time.Second)

	// Case 1: Modify the application directly on the control-plane and the changes
	// should be reverted to be in sync with the autonomous agent.

	suite.PrincipalClient.EnsureApplicationUpdate(suite.Ctx, principalKey, func(app *argoapp.Application) error {
		app.Spec.Info = []argoapp.Info{{Name: "a", Value: "b"}}
		return nil
	}, metav1.UpdateOptions{})

	requires.Eventually(func() bool {
		principalApp = argoapp.Application{}
		err := suite.PrincipalClient.Get(suite.Ctx, principalKey, &principalApp, metav1.GetOptions{})
		return err == nil && len(principalApp.Spec.Info) == 0
	}, 30*time.Second, 1*time.Second)

	// Case 2:  Modify the application on the workload cluster and
	// ensure new updates are propagated to the control-plane.
	updateAppInfo(suite.Ctx, suite.AutonomousAgentClient, agentKey, []string{"a", "b"}, requires)
	validateAppInfoUpdated(suite.Ctx, suite.PrincipalClient, principalKey, []string{"a", "b"}, requires)

	// Case 3: Again modify the application directly on the control-plane,
	// but this time application is reverted to state of Case 2.
	updateAppInfo(suite.Ctx, suite.PrincipalClient, principalKey, []string{"x", "y"}, requires)
	requires.NoError(suite.AutonomousAgentClient.Get(suite.Ctx, agentKey, &app, metav1.GetOptions{}))

	requires.Eventually(func() bool {
		principalApp = argoapp.Application{}
		err := suite.PrincipalClient.Get(suite.Ctx, principalKey, &principalApp, metav1.GetOptions{})
		if err != nil {
			return false
		}
		return len(principalApp.Spec.Info) == 1 && principalApp.Spec.Info[0].Name == "a" && principalApp.Spec.Info[0].Value == "b"
	}, 30*time.Second, 1*time.Second)
}

// This test validates the scenario when a user creates an application in autonomous-agent and it is synced to the control-plane.
// Now if user tries to delete the application on the control-plane, then principal should recreate it immediately.
func (suite *CacheTestSuite) Test_RevertAutonomousAppDeletion() {
	requires := suite.Require()

	// Create an autonomous app on the workload cluster and ensure it is synced to the control-plane
	app := createAutonomousApp(suite.Ctx, suite.AutonomousAgentClient, requires)

	principalKey := types.NamespacedName{Name: app.Name, Namespace: "agent-autonomous"}

	principalApp := argoapp.Application{}
	requires.Eventually(func() bool {
		err := suite.PrincipalClient.Get(suite.Ctx, principalKey, &principalApp, metav1.GetOptions{})
		return err == nil
	}, 30*time.Second, 1*time.Second)

	// Delete the application directly on the control-plane and the application
	// should be recreated to be in sync with the autonomous agent.

	err := suite.PrincipalClient.Delete(suite.Ctx, &principalApp, metav1.DeleteOptions{})
	requires.NoError(err)

	requires.Eventually(func() bool {
		principalApp = argoapp.Application{}
		err := suite.PrincipalClient.Get(suite.Ctx, principalKey, &principalApp, metav1.GetOptions{})
		return err == nil
	}, 30*time.Second, 1*time.Second)
}

// This test validates the scenario when a user deletes an application directly in the managed-cluster,
// the agent should detect the unauthorized deletion and recreate the application to match principal.
func (suite *CacheTestSuite) Test_RevertManagedAppDeletion() {
	requires := suite.Require()
	t := suite.T()

	// Create a managed application in the principal-cluster and ensure it is deployed into managed-cluster
	app := createApp(suite.Ctx, suite.PrincipalClient, requires)
	principalKey := fixture.ToNamespacedName(&app)
	agentKey := types.NamespacedName{Name: app.Name, Namespace: fixture.ManagedAgentAppNamespace()}
	app = validateManagedAppCreated(suite.Ctx, suite.ManagedAgentClient, suite.PrincipalClient, principalKey, agentKey, requires)

	t.Log("Delete application directly from managed agent")
	requires.NoError(suite.ManagedAgentClient.Delete(suite.Ctx, &argoapp.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:      app.Name,
			Namespace: fixture.ManagedAgentAppNamespace(),
		},
	}, metav1.DeleteOptions{}))

	t.Log("Verify application is automatically recreated on managed agent")
	requires.Eventually(func() bool {
		got := argoapp.Application{}
		err := suite.ManagedAgentClient.Get(suite.Ctx, agentKey, &got, metav1.GetOptions{})
		return err == nil
	}, 60*time.Second, 2*time.Second)

	t.Log("Verify recreated application matches principal's desired spec")
	validateAppReverted(suite.Ctx, suite.ManagedAgentClient, &app, agentKey, requires, t)
}

func (suite *CacheTestSuite) Test_RevertAppProjectUpdatesManagedMode() {
	requires := suite.Require()

	// Create an appProject on the control-plane cluster and ensure it is synced to the workload cluster
	appProject := sampleAppProject(fixture.PrincipalNamespace)

	err := suite.PrincipalClient.Create(suite.Ctx, appProject, metav1.CreateOptions{})
	requires.NoError(err)

	projKey := types.NamespacedName{Name: appProject.Name, Namespace: fixture.ManagedAgentNamespace}

	requires.Eventually(func() bool {
		appProject := argoapp.AppProject{}
		err := suite.ManagedAgentClient.Get(suite.Ctx, projKey, &appProject, metav1.GetOptions{})
		if err != nil {
			fmt.Println("error getting appProject", err)
			return false
		}
		return true
	}, 30*time.Second, 1*time.Second)

	// Modify the appProject on the workload cluster and ensure the change is reverted to be in sync with the control-plane
	err = suite.ManagedAgentClient.EnsureAppProjectUpdate(suite.Ctx, projKey, func(appProject *argoapp.AppProject) error {
		appProject.Spec.Description = "random"
		return nil
	}, metav1.UpdateOptions{})
	requires.NoError(err)

	requires.Eventually(func() bool {
		got := argoapp.AppProject{}
		err := suite.ManagedAgentClient.Get(suite.Ctx, projKey, &got, metav1.GetOptions{})
		return err == nil && reflect.DeepEqual(appProject.Spec.Description, got.Spec.Description)
	}, 30*time.Second, 1*time.Second)

	// Delete the appProject from the workload cluster and ensure it is recreated to be in sync with the control-plane
	managedAppProject := &argoapp.AppProject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      appProject.Name,
			Namespace: fixture.ManagedAgentNamespace,
		},
	}
	err = suite.ManagedAgentClient.Delete(suite.Ctx, managedAppProject, metav1.DeleteOptions{})
	requires.NoError(err)

	requires.Eventually(func() bool {
		got := argoapp.AppProject{}
		err := suite.ManagedAgentClient.Get(suite.Ctx, projKey, &got, metav1.GetOptions{})
		return err == nil && reflect.DeepEqual(appProject.Spec.Description, got.Spec.Description)
	}, 30*time.Second, 1*time.Second)
}

func (suite *CacheTestSuite) Test_RevertAppProjectUpdatesAutonomousMode() {
	requires := suite.Require()

	// Create an appProject on the workload cluster and ensure it is synced to the control-plane
	appProject := sampleAppProject(fixture.AutonomousAgentNamespace)

	err := suite.AutonomousAgentClient.Create(suite.Ctx, appProject, metav1.CreateOptions{})
	requires.NoError(err)

	autonomousProjName, _ := appproject.PrefixedName("agent-autonomous", appProject.Name)
	principalKey := types.NamespacedName{Name: autonomousProjName, Namespace: fixture.PrincipalNamespace}

	requires.Eventually(func() bool {
		appProject := argoapp.AppProject{}
		err := suite.PrincipalClient.Get(suite.Ctx, principalKey, &appProject, metav1.GetOptions{})
		if err != nil {
			fmt.Println("error getting appProject", err)
			return false
		}
		return true
	}, 30*time.Second, 1*time.Second)

	// Modify the appProject on the control-plane and ensure the change is reverted to be in sync with the agent
	err = suite.PrincipalClient.EnsureAppProjectUpdate(suite.Ctx, principalKey, func(appProject *argoapp.AppProject) error {
		appProject.Spec.Description = "random"
		return nil
	}, metav1.UpdateOptions{})
	requires.NoError(err)

	requires.Eventually(func() bool {
		got := argoapp.AppProject{}
		err := suite.PrincipalClient.Get(suite.Ctx, principalKey, &got, metav1.GetOptions{})
		return err == nil && reflect.DeepEqual(appProject.Spec.Description, got.Spec.Description)
	}, 30*time.Second, 1*time.Second)

	// Delete the appProject from the control-plane and ensure it is recreated to be in sync with the agent
	principalAppProject := &argoapp.AppProject{
		ObjectMeta: metav1.ObjectMeta{
			Name:      autonomousProjName,
			Namespace: fixture.PrincipalNamespace,
		},
	}
	err = suite.PrincipalClient.Delete(suite.Ctx, principalAppProject, metav1.DeleteOptions{})
	requires.NoError(err)

	requires.Eventually(func() bool {
		got := argoapp.AppProject{}
		err := suite.PrincipalClient.Get(suite.Ctx, principalKey, &got, metav1.GetOptions{})
		return err == nil && reflect.DeepEqual(appProject.Spec.Description, got.Spec.Description)
	}, 30*time.Second, 1*time.Second)
}

func (suite *CacheTestSuite) Test_RevertRepositoryUpdatesManagedMode() {
	requires := suite.Require()

	// Create an appProject on the control-plane cluster and ensure it is synced to the workload cluster
	appProject := sampleAppProject(fixture.PrincipalNamespace)

	err := suite.PrincipalClient.Create(suite.Ctx, appProject, metav1.CreateOptions{})
	requires.NoError(err)

	projKey := types.NamespacedName{Name: appProject.Name, Namespace: fixture.ManagedAgentNamespace}

	requires.Eventually(func() bool {
		appProject := argoapp.AppProject{}
		err := suite.ManagedAgentClient.Get(suite.Ctx, projKey, &appProject, metav1.GetOptions{})
		if err != nil {
			fmt.Println("error getting appProject", err)
			return false
		}
		return true
	}, 30*time.Second, 1*time.Second)

	// Create a repository on the control-plane cluster and ensure it is synced to the workload cluster
	repository := sampleRepository()
	err = suite.PrincipalClient.Create(suite.Ctx, repository, metav1.CreateOptions{})
	requires.NoError(err)
	repoKey := types.NamespacedName{Name: repository.Name, Namespace: fixture.ManagedAgentNamespace}

	requires.Eventually(func() bool {
		repository := corev1.Secret{}
		err := suite.ManagedAgentClient.Get(suite.Ctx, repoKey, &repository, metav1.GetOptions{})
		return err == nil
	}, 30*time.Second, 1*time.Second)

	// Modify the repository on the workload cluster and ensure the change is reverted to be in sync with the control-plane
	err = suite.ManagedAgentClient.EnsureRepositoryUpdate(suite.Ctx, repoKey, func(repository *corev1.Secret) error {
		repository.Data["url"] = []byte("https://github.com/example/repo-updated.git")
		return nil
	}, metav1.UpdateOptions{})
	requires.NoError(err)

	requires.Eventually(func() bool {
		got := corev1.Secret{}
		err := suite.ManagedAgentClient.Get(suite.Ctx, repoKey, &got, metav1.GetOptions{})
		return err == nil && reflect.DeepEqual(repository.Data["url"], got.Data["url"])
	}, 30*time.Second, 1*time.Second)

	// Delete the repository from the workload cluster and ensure it is recreated to be in sync with the control-plane
	managedRepository := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      repository.Name,
			Namespace: fixture.ManagedAgentNamespace,
		},
	}
	err = suite.ManagedAgentClient.Delete(suite.Ctx, managedRepository, metav1.DeleteOptions{})
	requires.NoError(err)

	requires.Eventually(func() bool {
		got := corev1.Secret{}
		err := suite.ManagedAgentClient.Get(suite.Ctx, repoKey, &got, metav1.GetOptions{})
		return err == nil && reflect.DeepEqual(repository.Data["url"], got.Data["url"])
	}, 30*time.Second, 1*time.Second)
}

func createApp(ctx context.Context, client fixture.KubeClient, requires *require.Assertions, opts ...struct{ Name, Namespace string }) argoapp.Application {
	// If opts are provided, use them, otherwise use default values
	name := "guestbook"
	namespace := "guestbook"
	if len(opts) > 0 {
		name = opts[0].Name
		namespace = opts[0].Namespace
	}

	app := argoapp.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: fixture.ManagedPrincipalAppNamespace(),
		},
		Spec: argoapp.ApplicationSpec{
			Project: "default",
			Source: &argoapp.ApplicationSource{
				RepoURL:        "https://github.com/argoproj/argocd-example-apps",
				TargetRevision: "HEAD",
				Path:           "kustomize-guestbook",
			},
			Destination: fixture.ManagedDestination(namespace),
			SyncPolicy: &argoapp.SyncPolicy{
				SyncOptions: argoapp.SyncOptions{
					"CreateNamespace=true",
				},
			},
		},
	}
	requires.NoError(client.Create(ctx, &app, metav1.CreateOptions{}))
	return app
}

func createAutonomousApp(ctx context.Context, client fixture.KubeClient, requires *require.Assertions) argoapp.Application {
	app := argoapp.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "guestbook",
			Namespace: fixture.AutonomousAgentNamespace,
		},
		Spec: argoapp.ApplicationSpec{
			Project: "default",
			Source: &argoapp.ApplicationSource{
				RepoURL:        "https://github.com/argoproj/argocd-example-apps",
				TargetRevision: "HEAD",
				Path:           "kustomize-guestbook",
			},
			Destination: argoapp.ApplicationDestination{
				Server:    fixture.AgentClusterServerURL,
				Namespace: "guestbook",
			},
			SyncPolicy: &argoapp.SyncPolicy{
				SyncOptions: argoapp.SyncOptions{
					"CreateNamespace=true",
				},
			},
		},
	}
	requires.NoError(client.Create(ctx, &app, metav1.CreateOptions{}))
	return app
}

func validateManagedAppCreated(ctx context.Context, mClient fixture.KubeClient, pClient fixture.KubeClient, principalKey types.NamespacedName, agentKey types.NamespacedName, requires *require.Assertions) argoapp.Application {
	app := argoapp.Application{}
	requires.NoError(pClient.Get(ctx, principalKey, &app, metav1.GetOptions{}))
	// The destination on the agent will be set to "in-cluster"
	app.Spec.Destination.Name = "in-cluster"
	app.Spec.Destination.Server = ""

	// Check that the spec field of agent app matches with principal app
	mapp := argoapp.Application{}
	requires.Eventually(func() bool {
		err := mClient.Get(ctx, agentKey, &mapp, metav1.GetOptions{})
		return err == nil && reflect.DeepEqual(&app.Spec, &mapp.Spec)
	}, 90*time.Second, 2*time.Second)

	return app
}

func updateAppInfo(ctx context.Context, client fixture.KubeClient, key types.NamespacedName, info []string, requires *require.Assertions) {
	requires.Eventually(func() bool {
		err := client.EnsureApplicationUpdate(ctx, key, func(app *argoapp.Application) error {
			app.Spec.Info = []argoapp.Info{
				{
					Name:  info[0],
					Value: info[1],
				},
			}
			return nil
		}, metav1.UpdateOptions{})
		if err != nil {
			fmt.Printf("Error updating app info for %v: %v\n", key, err)
		}
		return err == nil
	}, 30*time.Second, 2*time.Second)
}

func validateAppInfoUpdated(ctx context.Context, client fixture.KubeClient, key types.NamespacedName, info []string, requires *require.Assertions) {
	requires.Eventually(func() bool {
		app := argoapp.Application{}
		err := client.Get(ctx, key, &app, metav1.GetOptions{})
		return err == nil &&
			len(app.Spec.Info) == 1 &&
			app.Spec.Info[0].Name == info[0] &&
			app.Spec.Info[0].Value == info[1]
	}, 90*time.Second, 2*time.Second)
}

func validateAppReverted(ctx context.Context, client fixture.KubeClient, app *argoapp.Application, key types.NamespacedName, requires *require.Assertions, t *testing.T) {
	requires.Eventually(func() bool {
		mapp := argoapp.Application{}
		err := client.Get(ctx, key, &mapp, metav1.GetOptions{})
		if err != nil {
			t.Logf("Get error in validateAppReverted: %v", err)
		}
		return err == nil &&
			reflect.DeepEqual(&app.Spec, &mapp.Spec)
	}, 90*time.Second, 2*time.Second)
}
