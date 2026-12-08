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

/*
Package backend provides the interface for implementing Application providers.
*/
package backend

import (
	"context"
	"time"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type ContextKey string

const ForUpdateContextKey ContextKey = "forUpdate"

type ApplicationSelector struct {

	// Labels is not currently implemented.
	Labels map[string]string

	// Names is not currently implemented.
	Names []string

	// Namespaces is used by the 'List' Application interface function to restrict the list of Applications returned to a specific set of Namespaces.
	Namespaces []string

	// Projects is not currently implemented.
	Projects []string
}

type AppProjectSelector struct {
	// Labels is not currently implemented.
	Labels map[string]string

	// Namespace is used by the 'List' AppProject interface function to restrict the list of AppProjects returned to a Namespace.
	Namespace string

	// Names is not currently implemented.
	Names []string
}

type ApplicationSetSelector struct {
	// Namespaces restricts the list to specific namespaces. Empty means all namespaces.
	Namespaces []string
}

type RepositorySelector struct {
	// Namespace is used by the 'List' Repository interface function to restrict the list of Repositories returned to a specific Namespaces.
	Namespace string

	Labels map[string]string
}

// DeletionPropagation is based on the kubernetes DeletionPropagation API, and follows its behaviours for deletion propagation,
// specifically that it controls how deletion will propagate to the dependents of the object (and corresponding GC behaviour)
type DeletionPropagation string

const (
	// Orphans the dependents: the object is deleted, the dependents are not.
	DeletePropagationOrphan DeletionPropagation = "Orphan"

	// The object is deleted, and any dependent objects are deleted in the background.
	DeletePropagationBackground DeletionPropagation = "Background"

	// The object continues to exist until all dependents are deleted. This same behaviour cascades to dependent objects.
	DeletePropagationForeground DeletionPropagation = "Foreground"
)

// Application defines a generic interface to store/track Argo CD Application state, via ApplicationManager.
//
// As of this writing (August 2024), the only implementation is a Kubernetes-based backend (KubernetesBackend in 'internal/backend/kubernetes/application') but other backends (e.g. RDBMS-backed) could be implemented in the future.
type Application interface {
	List(ctx context.Context, selector ApplicationSelector) ([]v1alpha1.Application, error)
	Create(ctx context.Context, app *v1alpha1.Application) (*v1alpha1.Application, error)
	Get(ctx context.Context, name string, namespace string) (*v1alpha1.Application, error)
	Delete(ctx context.Context, name string, namespace string, deletionPropagation *DeletionPropagation) error
	Update(ctx context.Context, app *v1alpha1.Application) (*v1alpha1.Application, error)
	PatchStatus(ctx context.Context, name string, namespace string, patch []byte) (*v1alpha1.Application, error)
	Patch(ctx context.Context, name string, namespace string, patch []byte) (*v1alpha1.Application, error)
	SupportsPatch() bool
	StartInformer(ctx context.Context) error
	EnsureSynced(duration time.Duration) error
}

// AppProject defines a generic interface to store/track Argo CD AppProject state, via AppProjectManager.
//
// As of this writing (August 2024), the only implementation is a Kubernetes-based backend (KubernetesBackend in 'internal/backend/kubernetes/appproject') but other backends (e.g. RDBMS-backed) could be implemented in the future.
type AppProject interface {
	List(ctx context.Context, selector AppProjectSelector) ([]v1alpha1.AppProject, error)
	Create(ctx context.Context, app *v1alpha1.AppProject) (*v1alpha1.AppProject, error)
	Get(ctx context.Context, name string, namespace string) (*v1alpha1.AppProject, error)
	Delete(ctx context.Context, name string, namespace string, deletionPropagation *DeletionPropagation) error
	Update(ctx context.Context, app *v1alpha1.AppProject) (*v1alpha1.AppProject, error)
	Patch(ctx context.Context, name string, namespace string, patch []byte) (*v1alpha1.AppProject, error)
	SupportsPatch() bool
	StartInformer(ctx context.Context) error
	EnsureSynced(duration time.Duration) error
}

// Repository defines a generic interface to store/track Argo CD Repository secrets.
type Repository interface {
	List(ctx context.Context, selector RepositorySelector) ([]corev1.Secret, error)
	Create(ctx context.Context, app *corev1.Secret) (*corev1.Secret, error)
	Get(ctx context.Context, name string, namespace string) (*corev1.Secret, error)
	Delete(ctx context.Context, name string, namespace string, deletionPropagation *DeletionPropagation) error
	Update(ctx context.Context, app *corev1.Secret) (*corev1.Secret, error)
	Patch(ctx context.Context, name string, namespace string, patch []byte) (*corev1.Secret, error)
	SupportsPatch() bool
	StartInformer(ctx context.Context) error
	EnsureSynced(duration time.Duration) error
}

// GPGKey defines a generic interface to store/track the Argo CD GPG keys ConfigMap.
type GPGKey interface {
	Get(ctx context.Context, name string, namespace string) (*corev1.ConfigMap, error)
	Create(ctx context.Context, cm *corev1.ConfigMap) (*corev1.ConfigMap, error)
	Update(ctx context.Context, cm *corev1.ConfigMap) (*corev1.ConfigMap, error)
	Delete(ctx context.Context, name string, namespace string, opts metav1.DeleteOptions) error
	StartInformer(ctx context.Context) error
	EnsureSynced(duration time.Duration) error
}

// Namespace defines a generic interface to track agent namespaces.
type Namespace interface {
	StartInformer(ctx context.Context) error
	EnsureSynced(duration time.Duration) error
}

// ApplicationSet defines a generic interface to store/track Argo CD ApplicationSet state.
type ApplicationSet interface {
	List(ctx context.Context, selector ApplicationSetSelector) ([]v1alpha1.ApplicationSet, error)
	Create(ctx context.Context, appSet *v1alpha1.ApplicationSet) (*v1alpha1.ApplicationSet, error)
	Get(ctx context.Context, name string, namespace string) (*v1alpha1.ApplicationSet, error)
	Delete(ctx context.Context, name string, namespace string, deletionPropagation *DeletionPropagation) error
	Update(ctx context.Context, appSet *v1alpha1.ApplicationSet) (*v1alpha1.ApplicationSet, error)
	StartInformer(ctx context.Context) error
	EnsureSynced(duration time.Duration) error
}
