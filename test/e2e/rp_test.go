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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/argoproj-labs/argocd-agent/internal/config"
	"github.com/argoproj-labs/argocd-agent/internal/tlsutil"
	"github.com/argoproj-labs/argocd-agent/test/e2e/fixture"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

type ResourceProxyTestSuite struct {
	fixture.BaseSuite
}

// getRpClient returns a http.Client suitable to access the resource proxy
func (suite *ResourceProxyTestSuite) getRpClient(agentName string) *http.Client {
	requires := suite.Require()

	pc, err := kubernetes.NewForConfig(suite.PrincipalClient.Config)
	requires.NoError(err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Read agent root CA
	caCert, err := tlsutil.TLSCertFromSecret(ctx, pc, fixture.PrincipalNamespace, config.SecretNamePrincipalCA)
	requires.NoError(err)
	requires.NotNil(caCert)
	certPool := x509.NewCertPool()
	certPool.AddCert(caCert.Leaf)

	// Generate client certificate
	ccert, ckey, err := tlsutil.GenerateClientCertificate(agentName, caCert.Leaf, caCert.PrivateKey, tlsutil.DefaultLeafCertValidityDays, tlsutil.KeyGenOptions{})
	requires.NoError(err)
	tlsCert, err := tls.X509KeyPair([]byte(ccert), []byte(ckey))
	requires.NoError(err)

	// Build our HTTP client
	tlsConfig := &tls.Config{
		RootCAs:      certPool,
		Certificates: []tls.Certificate{tlsCert},
	}
	client := http.Client{Transport: &http.Transport{
		TLSClientConfig: tlsConfig,
	}}

	return &client
}

func (suite *ResourceProxyTestSuite) Test_ResourceProxy_HTTP() {

	// This test assumes that resource proxy is available at 127.0.0.1, which is not true when agent is on cluster.
	fixture.SkipIfAgentInClusterEnvVarIsSet(suite.T())

	requires := suite.Require()

	rpClient := suite.getRpClient("agent-managed")

	depl := &appsv1.Deployment{}
	err := suite.ManagedAgentClient.Get(context.TODO(), types.NamespacedName{Namespace: fixture.ManagedAgentNamespace, Name: "argocd-repo-server"}, depl, v1.GetOptions{})
	requires.NoError(err)
	requires.Equal(fixture.ManagedAgentNamespace, depl.Namespace)
	requires.Equal("argocd-repo-server", depl.Name)

	err = suite.ManagedAgentClient.EnsureDeploymentUpdate(context.TODO(), fixture.ToNamespacedName(depl), func(d *appsv1.Deployment) error {
		// Add Argo CD tracking annotation to make it a managed resource
		if d.Annotations == nil {
			d.Annotations = make(map[string]string)
		}
		d.Annotations["argocd.argoproj.io/tracking-id"] = fmt.Sprintf("argocd-repo-server:apps/Deployment:%s/argocd-repo-server", fixture.ManagedAgentNamespace)
		return nil
	}, v1.UpdateOptions{})
	requires.NoError(err)

	// Managed agents should respond swiftly
	resp, err := rpClient.Get(fmt.Sprintf("https://127.0.0.1:9090/apis/apps/v1/namespaces/%s/deployments/argocd-repo-server", fixture.ManagedAgentNamespace))
	requires.NoError(err)
	requires.NotNil(resp)
	requires.Equal(http.StatusOK, resp.StatusCode)

	// Check whether we have a "good" resource
	resource, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	requires.NoError(err)
	depl = &appsv1.Deployment{}
	err = json.Unmarshal(resource, depl)
	requires.NoError(err)
	requires.Equal("argocd-repo-server", depl.Name)
	requires.Equal(fixture.ManagedAgentNamespace, depl.Namespace)

	// Request an unmanaged resource
	resp, err = rpClient.Get(fmt.Sprintf("https://127.0.0.1:9090/apis/apps/v1/namespaces/%s/deployments/argocd-redis", fixture.ManagedAgentNamespace))
	requires.NoError(err)
	requires.NotNil(resp)
	requires.NotEqual(http.StatusNotFound, resp.StatusCode)
	resp.Body.Close()

	// Request the API discovery endpoint
	resp, err = rpClient.Get("https://127.0.0.1:9090/apis/apps/v1")
	requires.NoError(err)
	requires.NotNil(resp)
	requires.NotEqual(http.StatusNotFound, resp.StatusCode)
	resource, err = io.ReadAll(resp.Body)
	requires.NoError(err)
	fmt.Printf("%s", resource)
	resp.Body.Close()

	// argocd-server should not exist on the agent
	resp, err = rpClient.Get(fmt.Sprintf("https://127.0.0.1:9090/apis/apps/v1/namespaces/%s/deployments/argocd-server", fixture.ManagedAgentNamespace))
	requires.NoError(err)
	requires.NotNil(resp)
	requires.Equal(http.StatusNotFound, resp.StatusCode)
	resp.Body.Close()

	// Other methods should be forbidden as of now
	for _, m := range []string{http.MethodConnect, http.MethodOptions, http.MethodPut} {
		resp, err = rpClient.Do(&http.Request{
			Method: m,
			URL:    &url.URL{Scheme: "https", Host: "127.0.0.1:9090", Path: fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/argocd-server", fixture.ManagedAgentNamespace)},
		})
		requires.NoError(err)
		requires.NotNil(resp)
		requires.Equal(http.StatusForbidden, resp.StatusCode)
	}

	// Unknown agent
	rpClient = suite.getRpClient("unknown-agent")
	resp, err = rpClient.Get(fmt.Sprintf("https://127.0.0.1:9090/apis/apps/v1/namespaces/%s/deployments/argocd-repo-server", fixture.ManagedAgentNamespace))
	requires.NoError(err)
	requires.NotNil(resp)
	requires.Equal(http.StatusBadGateway, resp.StatusCode)
}

func (suite *ResourceProxyTestSuite) argoClient() *fixture.ArgoRestClient {
	requires := suite.Require()
	argoEndpoint, err := fixture.GetArgoCDServerEndpoint(suite.PrincipalClient)
	requires.NoError(err)
	password, err := fixture.GetInitialAdminSecret(suite.PrincipalClient)
	requires.NoError(err)
	argoClient := fixture.NewArgoClient(argoEndpoint, "admin", password)
	requires.NoError(argoClient.Login())
	return argoClient
}

func (suite *ResourceProxyTestSuite) validateResourceProxyViaArgoAPI(argoClient *fixture.ArgoRestClient, appName string) *v1alpha1.Application {
	requires := suite.Require()
	// Create a managed application in the principal's cluster
	app := v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{
			Name:      appName,
			Namespace: fixture.ManagedPrincipalAppNamespace(),
		},
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Source: &v1alpha1.ApplicationSource{
				RepoURL:        "https://github.com/argoproj/argocd-example-apps",
				TargetRevision: "HEAD",
				Path:           "kustomize-guestbook",
			},
			Destination: v1alpha1.ApplicationDestination{
				Name:      "agent-managed",
				Namespace: "guestbook",
			},
			SyncPolicy: &v1alpha1.SyncPolicy{
				Automated: &v1alpha1.SyncPolicyAutomated{},
				SyncOptions: v1alpha1.SyncOptions{
					"CreateNamespace=true",
				},
			},
		},
	}

	err := suite.PrincipalClient.Create(suite.Ctx, &app, metav1.CreateOptions{})
	requires.NoError(err)

	// Wait until the app is synced and healthy
	retries := 0
	requires.Eventually(func() bool {
		app := &v1alpha1.Application{}
		err = suite.PrincipalClient.Get(suite.Ctx, types.NamespacedName{
			Namespace: fixture.ManagedPrincipalAppNamespace(),
			Name:      appName,
		}, app, v1.GetOptions{})
		if err != nil {
			return false
		}
		if app.Status.Sync.Status == v1alpha1.SyncStatusCodeSynced && app.Status.Health.Status == health.HealthStatusHealthy {
			return true
		} else {
			// Sometimes, the sync hangs on the workload cluster. We trigger
			// a sync every 5th or so retry.
			if retries > 0 && retries%5 == 0 {
				suite.T().Logf("Triggering re-sync")
				err = argoClient.Sync(app)
				if err != nil {
					suite.T().Logf("Re-sync failed: %v", err)
				}
			}
			retries += 1
		}
		return false
	}, 60*time.Second, 1*time.Second)
	requires.NoError(err)

	deployment, err := suite.getLiveGuestbookDeployment(argoClient, &app)
	requires.NoError(err)
	requires.Equal("Deployment", deployment.Kind)
	requires.Equal("kustomize-guestbook-ui", deployment.Name)

	// Getting a non-existing resource must result in failure
	_, err = argoClient.GetResource(&app,
		"apps", "v1", "Deployment", "guestbook", "kustomize-guestbook-backend", suite.T())
	requires.Error(err)
	return &app
}

func (suite *ResourceProxyTestSuite) getLiveGuestbookDeployment(argoClient *fixture.ArgoRestClient, app *v1alpha1.Application) (*appsv1.Deployment, error) {
	resource, err := argoClient.GetResource(app,
		"apps", "v1", "Deployment", "guestbook", "kustomize-guestbook-ui", suite.T())
	if err != nil {
		return nil, err
	}
	var deployment appsv1.Deployment
	if err := json.Unmarshal([]byte(resource), &deployment); err != nil {
		return nil, err
	}
	return &deployment, nil
}

// Test_ResourceProxy_Argo tests resource proxy via Argo CD API with manually created cluster secret
func (suite *ResourceProxyTestSuite) Test_ResourceProxy_Argo() {
	suite.validateResourceProxyViaArgoAPI(suite.argoClient(), "guestbook-rp")
}

func (suite *ResourceProxyTestSuite) Test_ResourceProxy_LegacyClientCertificate() {
	requires := suite.Require()
	const agentName = fixture.AgentManagedName
	client := suite.PrincipalClient
	secret, err := fixture.GetClusterSecret(suite.Ctx, client, agentName)
	requires.NoError(err)
	originalConfig := secret.Data["config"]
	cluster, err := db.SecretToCluster(secret)
	requires.NoError(err)

	ca, err := tlsutil.TLSCertFromSecret(suite.Ctx, client.Clientset, fixture.PrincipalNamespace, config.SecretNamePrincipalCA)
	requires.NoError(err)
	cert, key, err := tlsutil.GenerateClientCertificate(agentName, ca.Leaf, ca.PrivateKey, tlsutil.DefaultLeafCertValidityDays, tlsutil.KeyGenOptions{})
	requires.NoError(err)

	// Legacy cluster Secrets identify the agent solely by its client certificate's common name.
	tlsConfig := cluster.Config.TLSClientConfig
	tlsConfig.CertData, tlsConfig.KeyData = []byte(cert), []byte(key)
	secret.Data["config"], err = json.Marshal(v1alpha1.ClusterConfig{TLSClientConfig: tlsConfig})
	requires.NoError(err)

	// Write a annotation with the resource version so Argo CD can acknowledge this exact Secret update.
	annotationKey := "argocd-agent.argoproj-labs.io/e2e-legacy-cert"
	resourceVersion := secret.ResourceVersion
	previousAnnotation, hadAnnotation := secret.Annotations[annotationKey]
	metav1.SetMetaDataAnnotation(&secret.ObjectMeta, annotationKey, resourceVersion)
	secrets := client.Clientset.CoreV1().Secrets(fixture.PrincipalNamespace)
	updated, err := secrets.Update(suite.Ctx, secret, metav1.UpdateOptions{})
	requires.NoError(err)

	defer func() {
		suite.NoError(fixture.EnsureUpdate(suite.Ctx, client, secret, func(obj fixture.KubeObject) {
			s := obj.(*corev1.Secret)
			s.Data["config"] = originalConfig
			if hadAnnotation {
				metav1.SetMetaDataAnnotation(&s.ObjectMeta, annotationKey, previousAnnotation)
			} else {
				delete(s.Annotations, annotationKey)
			}
		}))
	}()

	legacy, err := db.SecretToCluster(updated)
	requires.NoError(err)
	requires.True(legacy.Config.BearerToken == "", "legacy cluster Secret must contain no bearer token")
	clientCert, err := tls.X509KeyPair(legacy.Config.CertData, legacy.Config.KeyData)
	requires.NoError(err)
	requires.Equal(agentName, clientCert.Leaf.Subject.CommonName)
	argoClient := suite.argoClient()
	// Wait for Argo CD's Secret informer so a cached JWT cannot satisfy the live read.
	requires.Eventually(func() bool {
		annotations, err := argoClient.ClusterAnnotations(agentName)
		return err == nil && annotations[annotationKey] == resourceVersion
	}, 30*time.Second, time.Second, "Argo CD must observe the certificate-only cluster configuration")
	suite.validateResourceProxyViaArgoAPI(argoClient, "guestbook-rp-cert")
}

func (suite *ResourceProxyTestSuite) Test_ResourceProxy_ManualToken() {
	t := suite.T()
	fixture.SkipIfAgentInClusterEnvVarIsSet(t)
	requires := suite.Require()
	agentName := fixture.AgentManagedName
	secrets := suite.PrincipalClient.Clientset.CoreV1().Secrets(fixture.PrincipalNamespace)

	// Use the CLI built by make setup-e2e and target the principal vcluster.
	executeCtlCommand := func(args ...string) {
		ctx, cancel := context.WithTimeout(suite.Ctx, 30*time.Second)
		defer cancel()
		flags := []string{"--principal-context", "vcluster-control-plane", "--principal-namespace", fixture.PrincipalNamespace}
		output, err := exec.CommandContext(ctx, "../../dist/argocd-agentctl", append(flags, args...)...).CombinedOutput()
		requires.NoError(err, "argocd-agentctl %s: %s", strings.Join(args, " "), output)
	}

	// Save original cluster secret to be restored on exit.
	originalSecret, err := fixture.GetClusterSecret(suite.Ctx, suite.PrincipalClient, agentName)
	requires.NoError(err)
	proxyURL, err := url.Parse(string(originalSecret.Data["server"]))
	requires.NoError(err)

	// Deleting original cluster secret.
	requires.NoError(fixture.StopProcess(agentName, t))
	defer func() {
		fixture.RestartAgent(t, agentName)
		fixture.CheckReadiness(t, agentName)
	}()
	requires.Eventually(func() bool {
		return !fixture.IsProcessRunning(agentName, t)
	}, 30*time.Second, time.Second)

	// Replace the original cluster secret so the CLI can provision it using the shared certificate from setup-e2e.
	requires.NoError(fixture.DeleteClusterSecret(suite.Ctx, suite.PrincipalClient, agentName))
	defer func() {
		err := fixture.DeleteClusterSecret(suite.Ctx, suite.PrincipalClient, agentName)
		if !errors.IsNotFound(err) {
			suite.NoError(err)
		}
		originalSecret.ResourceVersion = ""
		originalSecret.UID = ""
		_, err = secrets.Create(suite.Ctx, originalSecret, metav1.CreateOptions{})
		suite.NoError(err)
	}()

	executeCtlCommand("agent", "create", agentName, "--resource-proxy-server", proxyURL.Host)
	secret, err := fixture.GetClusterSecret(suite.Ctx, suite.PrincipalClient, agentName)
	requires.NoError(err)
	createdUID := secret.UID
	before, err := db.SecretToCluster(secret)
	requires.NoError(err)
	requires.NotEmpty(before.Config.BearerToken)
	clientCert, err := tls.X509KeyPair(before.Config.CertData, before.Config.KeyData)
	requires.NoError(err)
	// With a different certificate CN, a successful live read requires the JWT to identify this agent.
	requires.NotEqual(agentName, clientCert.Leaf.Subject.CommonName, "live reads must use the token to select the managed agent")

	requires.NoError(fixture.StartProcess(agentName, t))
	fixture.CheckReadiness(t, agentName)
	// The fixture syncs the guestbook app and fetches its live Deployment through Argo CD.
	argoClient := suite.argoClient()
	app := suite.validateResourceProxyViaArgoAPI(argoClient, "guestbook-rp-token")

	// The original JWT stays valid after reissue. Make Argo CD observe an authentication failure first.
	invalidConfig := before.Config
	const invalidToken = "invalid-test-token"
	invalidConfig.BearerToken = invalidToken
	data, err := json.Marshal(invalidConfig)
	requires.NoError(err)
	requires.NoError(fixture.EnsureUpdate(suite.Ctx, suite.PrincipalClient, secret, func(obj fixture.KubeObject) {
		obj.(*corev1.Secret).Data["config"] = data
	}))
	requires.EventuallyWithT(func(c *assert.CollectT) {
		_, err := suite.getLiveGuestbookDeployment(argoClient, app)
		assert.ErrorContains(c, err, "the server has asked for the client to provide credentials")
	}, 30*time.Second, time.Second, "the resource proxy must reject the invalid JWT")

	// Reissue in place and wait for the same live read to recover.
	executeCtlCommand("agent", "reconfigure", agentName, "--reissue-token")
	reissued, err := fixture.GetClusterSecret(suite.Ctx, suite.PrincipalClient, agentName)
	requires.NoError(err)
	requires.Equal(createdUID, reissued.UID)
	after, err := db.SecretToCluster(reissued)
	requires.NoError(err)
	requires.NotEmpty(after.Config.BearerToken)
	requires.True(after.Config.BearerToken != before.Config.BearerToken && after.Config.BearerToken != invalidToken, "expected a newly issued token")
	requires.True(slices.Equal(before.Config.CertData, after.Config.CertData) &&
		slices.Equal(before.Config.KeyData, after.Config.KeyData) && slices.Equal(before.Config.CAData, after.Config.CAData), "TLS material should be preserved")
	requires.EventuallyWithT(func(c *assert.CollectT) {
		deployment, err := suite.getLiveGuestbookDeployment(argoClient, app)
		if assert.NoError(c, err) {
			assert.Equal(c, "Deployment", deployment.Kind)
			assert.Equal(c, "kustomize-guestbook-ui", deployment.Name)
		}
	}, 30*time.Second, time.Second, "Argo CD must read the live Deployment using the reissued JWT")
}

// Test_SelfRegisteredSecret_ResourceProxy tests resource proxy via Argo CD API with self-registered cluster secret
func (suite *ResourceProxyTestSuite) Test_SelfRegisteredSecret_ResourceProxy() {

	requires := suite.Require()

	// Get original secret before any modifications for restoration later
	originalSecret, err := fixture.GetClusterSecret(suite.Ctx, suite.PrincipalClient, fixture.AgentManagedName)
	requires.NoError(err)

	// Enable self-registration
	requires.NoError(fixture.EnableSelfAgentRegistration(suite.Ctx, suite.PrincipalClient, suite.ManagedAgentClient, nil))
	defer func() {
		// Disable self-registration
		_ = fixture.DisableSelfAgentRegistration(suite.Ctx, suite.PrincipalClient)

		// Delete the self-registered secret
		_ = fixture.DeleteClusterSecret(suite.Ctx, suite.PrincipalClient, fixture.AgentManagedName)

		// Restore the original secret
		originalSecret.ResourceVersion = "" // Clear for recreation
		originalSecret.UID = ""
		_ = suite.PrincipalClient.Create(suite.Ctx, originalSecret, metav1.CreateOptions{})

		// Restart to use restored secret
		fixture.RestartAgent(suite.T(), fixture.PrincipalName)
		fixture.CheckReadiness(suite.T(), fixture.PrincipalName)
		fixture.RestartAgent(suite.T(), fixture.AgentManagedName)
		fixture.CheckReadiness(suite.T(), fixture.AgentManagedName)
	}()

	// Stop agent
	err = fixture.StopProcess(fixture.AgentManagedName, suite.T())
	requires.NoError(err)
	requires.Eventually(func() bool {
		return !fixture.IsProcessRunning(fixture.AgentManagedName, suite.T())
	}, 30*time.Second, 1*time.Second)

	// Delete manual secret
	err = fixture.DeleteClusterSecret(suite.Ctx, suite.PrincipalClient, fixture.AgentManagedName)
	requires.NoError(err)

	// Wait for secret to be deleted
	requires.Eventually(func() bool {
		return !fixture.ClusterSecretExists(suite.Ctx, suite.PrincipalClient, fixture.AgentManagedName)
	}, 10*time.Second, 1*time.Second)

	// Restart principal with self-registration enabled
	fixture.RestartAgent(suite.T(), fixture.PrincipalName)
	fixture.CheckReadiness(suite.T(), fixture.PrincipalName)

	// Restart agent to trigger self-registration
	fixture.RestartAgent(suite.T(), fixture.AgentManagedName)
	fixture.CheckReadiness(suite.T(), fixture.AgentManagedName)

	// Wait for self-registered secret to be created
	requires.Eventually(func() bool {
		return fixture.ClusterSecretExists(suite.Ctx, suite.PrincipalClient, fixture.AgentManagedName)
	}, 30*time.Second, 1*time.Second, "Self-registered cluster secret should be created")

	suite.T().Log("Self-registered secret created, now testing resource proxy via Argo CD API")

	// Run the same resource proxy validation with a different app name to avoid conflicts
	suite.validateResourceProxyViaArgoAPI(suite.argoClient(), "guestbook-rp-selfreg")
}

func (suite *ResourceProxyTestSuite) Test_ResourceProxy_ResourceActions() {
	requires := suite.Require()

	ctx := context.Background()
	deploymentActionKey := "resource.customizations.actions.apps_Deployment"

	updateResourceAction := func(updateFn func(argocdCM *corev1.ConfigMap)) {
		err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			argocdCM := &corev1.ConfigMap{}
			err := suite.PrincipalClient.Get(ctx, types.NamespacedName{Name: "argocd-cm", Namespace: fixture.PrincipalNamespace}, argocdCM, metav1.GetOptions{})
			if err != nil {
				return err
			}

			// update resource action
			updateFn(argocdCM)
			return suite.PrincipalClient.Update(ctx, argocdCM, metav1.UpdateOptions{})
		})
		requires.NoError(err)
	}

	// Create a custom action for a deployment in the argocd-cm
	updateResourceAction(func(argocdCM *corev1.ConfigMap) {
		argocdCM.Data[deploymentActionKey] = getCustomResourceAction()
	})

	defer func() {
		updateResourceAction(func(argocdCM *corev1.ConfigMap) {
			if _, ok := argocdCM.Data[deploymentActionKey]; !ok {
				return
			}
			delete(argocdCM.Data, deploymentActionKey)
		})

		// delete a resource created by action
		newCM := &corev1.ConfigMap{}
		err := suite.ManagedAgentClient.Get(ctx, types.NamespacedName{Name: "test-cm", Namespace: "guestbook"},
			newCM, metav1.GetOptions{})
		if errors.IsNotFound(err) {
			return
		}
		requires.NoError(err)

		err = suite.ManagedAgentClient.Delete(ctx, newCM, metav1.DeleteOptions{})
		requires.NoError(err)
	}()

	// Get the Argo server endpoint to use
	argoEndpoint, err := fixture.GetArgoCDServerEndpoint(suite.PrincipalClient)
	requires.NoError(err)
	appName := "guestbook-ui"

	// Read admin secret from principal's cluster
	pwdSecret := &corev1.Secret{}
	err = suite.PrincipalClient.Get(context.Background(),
		types.NamespacedName{Namespace: fixture.PrincipalNamespace, Name: "argocd-initial-admin-secret"}, pwdSecret, v1.GetOptions{})
	requires.NoError(err)

	argoClient := fixture.NewArgoClient(argoEndpoint, "admin", string(pwdSecret.Data["password"]))
	err = argoClient.Login()
	requires.NoError(err)

	// Create a managed application in the principal's cluster
	app := v1alpha1.Application{
		ObjectMeta: v1.ObjectMeta{
			Name:      appName,
			Namespace: fixture.ManagedPrincipalAppNamespace(),
		},
		Spec: v1alpha1.ApplicationSpec{
			Project: "default",
			Source: &v1alpha1.ApplicationSource{
				RepoURL:        "https://github.com/argoproj/argocd-example-apps",
				TargetRevision: "HEAD",
				Path:           "kustomize-guestbook",
			},
			Destination: v1alpha1.ApplicationDestination{
				Name:      "agent-managed",
				Namespace: "guestbook",
			},
			SyncPolicy: &v1alpha1.SyncPolicy{
				Automated: &v1alpha1.SyncPolicyAutomated{},
				SyncOptions: v1alpha1.SyncOptions{
					"CreateNamespace=true",
				},
			},
		},
	}

	err = suite.PrincipalClient.Create(suite.Ctx, &app, metav1.CreateOptions{})
	requires.NoError(err)

	// Wait until the app is synced and healthy
	retries := 0
	requires.Eventually(func() bool {
		app := &v1alpha1.Application{}
		err = suite.PrincipalClient.Get(suite.Ctx, types.NamespacedName{
			Namespace: fixture.ManagedPrincipalAppNamespace(), Name: appName,
		}, app, v1.GetOptions{})
		if err != nil {
			return false
		}
		if app.Status.Sync.Status == v1alpha1.SyncStatusCodeSynced && app.Status.Health.Status == health.HealthStatusHealthy {
			return true
		} else {
			// Sometimes, the sync hangs on the workload cluster. We trigger
			// a sync every 5th or so retry.
			if retries > 0 && retries%5 == 0 {
				suite.T().Logf("Triggering re-sync")
				err = argoClient.Sync(app)
				if err != nil {
					suite.T().Logf("Re-sync failed: %v", err)
				}
			}
			retries += 1
		}
		return false
	}, 60*time.Second, 1*time.Second)
	requires.NoError(err)

	requires.Eventually(func() bool {
		actions, err := argoClient.ListResourceActions(&app, "apps", "v1", "Deployment", "guestbook", "kustomize-guestbook-ui")
		requires.NoError(err)

		return slices.Contains(actions, "Test")
	}, 30*time.Second, 1*time.Second)

	argocdCM := &corev1.ConfigMap{}
	err = suite.PrincipalClient.Get(ctx, types.NamespacedName{Name: "argocd-cm", Namespace: fixture.PrincipalNamespace}, argocdCM, metav1.GetOptions{})
	requires.NoError(err)

	err = argoClient.RunResourceAction(&app, "Test",
		"apps", "v1", "Deployment", "guestbook", "kustomize-guestbook-ui")

	requires.NoError(err)

	// Check if a new resource is created after running the resource action
	requires.Eventually(func() bool {
		newCM := &corev1.ConfigMap{}
		err = suite.ManagedAgentClient.Get(ctx, types.NamespacedName{Name: "test-cm", Namespace: "guestbook"},
			newCM, metav1.GetOptions{})

		if err != nil {
			return false
		}

		return newCM.Data["testKey"] == "testValue"
	}, 20*time.Second, 1*time.Second)

	// Check if an existing resource is patched after running the resource action
	requires.Eventually(func() bool {
		deployment := &appsv1.Deployment{}
		err = suite.ManagedAgentClient.Get(ctx, types.NamespacedName{Name: "kustomize-guestbook-ui", Namespace: "guestbook"},
			deployment, metav1.GetOptions{})

		if err != nil {
			return false
		}

		return deployment.Labels["test-label"] == "test"
	}, 20*time.Second, 1*time.Second)
}

func getCustomResourceAction() string {
	return `  discovery.lua: |
    actions = {}
    actions["Test"] = {}
    return actions
  definitions:
    - name: Test
      action.lua: |
        -- Create a new ConfigMap
        cm = {}
        cm.apiVersion = "v1"
        cm.kind = "ConfigMap"
        cm.metadata = {}
        cm.metadata.name = "test-cm"
        cm.metadata.namespace = obj.metadata.namespace     
        cm.data = {}
        cm.data.testKey = "testValue"
        impactedResource1 = {}
        impactedResource1.operation = "create"
        impactedResource1.resource = cm
        
        -- Patch the original Object
        if obj.metadata.labels == nil then
          obj.metadata.labels = {}
        end
        obj.metadata.labels["test-label"] = "test"
        impactedResource2 = {}
        impactedResource2.operation = "patch"
        impactedResource2.resource = obj
        result = {}
        result[1] = impactedResource1
        result[2] = impactedResource2
        return result`
}

func (suite *ResourceProxyTestSuite) Test_ResourceProxy_Subresources() {
	// This test assumes that resource proxy is available at 127.0.0.1, which is not true when agent is on cluster.
	fixture.SkipIfAgentInClusterEnvVarIsSet(suite.T())

	requires := suite.Require()

	rpClient := suite.getRpClient("agent-managed")

	// First, ensure we have a deployment to test with
	depl := &appsv1.Deployment{}
	err := suite.ManagedAgentClient.Get(context.TODO(), types.NamespacedName{Namespace: fixture.ManagedAgentNamespace, Name: "argocd-repo-server"}, depl, v1.GetOptions{})
	requires.NoError(err)
	requires.Equal(fixture.ManagedAgentNamespace, depl.Namespace)
	requires.Equal("argocd-repo-server", depl.Name)

	err = suite.ManagedAgentClient.EnsureDeploymentUpdate(context.TODO(), fixture.ToNamespacedName(depl), func(d *appsv1.Deployment) error {
		// Add Argo CD tracking annotation to make it a managed resource
		if d.Annotations == nil {
			d.Annotations = make(map[string]string)
		}
		d.Annotations["argocd.argoproj.io/tracking-id"] = fmt.Sprintf("argocd-repo-server:apps/Deployment:%s/argocd-repo-server", fixture.ManagedAgentNamespace)
		return nil
	}, v1.UpdateOptions{})
	requires.NoError(err)

	// Test GET request for status subresource
	resp, err := rpClient.Get(fmt.Sprintf("https://127.0.0.1:9090/apis/apps/v1/namespaces/%s/deployments/argocd-repo-server/status", fixture.ManagedAgentNamespace))
	requires.NoError(err)
	requires.NotNil(resp)
	requires.Equal(http.StatusOK, resp.StatusCode)

	// Read and verify the status response
	resource, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	requires.NoError(err)
	statusDepl := &appsv1.Deployment{}
	err = json.Unmarshal(resource, statusDepl)
	requires.NoError(err)
	requires.Equal("argocd-repo-server", statusDepl.Name)
	requires.Equal(fixture.ManagedAgentNamespace, statusDepl.Namespace)
	// Status should have status field populated
	requires.NotNil(statusDepl.Status)

	// Test GET request for scale subresource
	resp, err = rpClient.Get(fmt.Sprintf("https://127.0.0.1:9090/apis/apps/v1/namespaces/%s/deployments/argocd-repo-server/scale", fixture.ManagedAgentNamespace))
	requires.NoError(err)
	requires.NotNil(resp)
	requires.Equal(http.StatusOK, resp.StatusCode)

	// Read and verify the scale response
	resource, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	requires.NoError(err)
	// The scale response should be a Scale object, not a Deployment
	var scale map[string]any
	err = json.Unmarshal(resource, &scale)
	requires.NoError(err)
	requires.Contains(scale, "kind")
	requires.Contains(scale, "spec")
	requires.Contains(scale, "status")

	// Test that subresource of unmanaged resource returns 404
	resp, err = rpClient.Get(fmt.Sprintf("https://127.0.0.1:9090/apis/apps/v1/namespaces/%s/deployments/argocd-server/status", fixture.ManagedAgentNamespace))
	requires.NoError(err)
	requires.NotNil(resp)
	requires.Equal(http.StatusNotFound, resp.StatusCode)
	resp.Body.Close()

	// Test POST request for a subresource (eviction endpoint)
	// This test verifies that POST requests to subresources work correctly
	// We'll test with a pod eviction endpoint - it should fail with 404 since the pod doesn't exist,
	// but this proves the subresource routing works
	postData := fmt.Appendf(nil, `{"apiVersion":"policy/v1","kind":"Eviction","metadata":{"name":"test-pod","namespace":"%s"}}`, fixture.ManagedAgentNamespace)
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("https://127.0.0.1:9090/api/v1/namespaces/%s/pods/test-pod/eviction", fixture.ManagedAgentNamespace),
		io.NopCloser(strings.NewReader(string(postData))))
	requires.NoError(err)
	req.Header.Set("Content-Type", "application/json")
	resp, err = rpClient.Do(req)
	requires.NoError(err)
	requires.NotNil(resp)
	// This will return 404 since test-pod doesn't exist, but it proves the routing works
	requires.Equal(http.StatusNotFound, resp.StatusCode)
	resp.Body.Close()
}

func TestResourceProxyTestSuite(t *testing.T) {
	suite.Run(t, new(ResourceProxyTestSuite))
}
