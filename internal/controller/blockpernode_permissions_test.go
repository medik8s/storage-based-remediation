package controller

import (
	"context"
	"errors"
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	api "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

type permissionCreateClient struct {
	client.Client
	failKind string
	err      error
	creates  []string
}

type watcherDiscoveryMapper struct {
	meta.RESTMapper
	err error
}

func (m *watcherDiscoveryMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	if gk.Group == "security.openshift.io" && gk.Kind == "SecurityContextConstraints" {
		return &meta.RESTMapping{}, m.err
	}
	return m.RESTMapper.RESTMapping(gk, versions...)
}

type watcherDiscoveryClient struct {
	client.Client
	mapper meta.RESTMapper
}

func (c watcherDiscoveryClient) RESTMapper() meta.RESTMapper { return c.mapper }

func TestWatcherDiscoveryRetriesBeforeCreatingDeployment(t *testing.T) {
	for _, platform := range []string{"OpenShift", "Kubernetes"} {
		t.Run(platform, func(t *testing.T) {
			ctx := context.Background()
			config := watcherConfig()
			node := watcherNode("target")
			r := watcherReconciler(config, &node)
			r.isOpenShift = nil
			mapper := &watcherDiscoveryMapper{RESTMapper: r.RESTMapper()}
			r.Client = watcherDiscoveryClient{Client: r.Client, mapper: mapper}
			reconcile := func() error {
				t.Helper()
				if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
					t.Fatal(err)
				}
				_, err := r.reconcileBlockPerNode(ctx, config, "image")
				return err
			}
			version := schema.GroupVersion{Group: "security.openshift.io", Version: "v1"}
			incomplete := apiutil.ErrResourceDiscoveryFailed{version: &meta.NoResourceMatchError{PartialResource: version.WithResource("")}}
			for _, discoveryErr := range []error{apierrors.NewServiceUnavailable("discovery unavailable"), &incomplete} {
				mapper.err = discoveryErr
				if err := reconcile(); !errors.Is(err, discoveryErr) || r.isOpenShift != nil {
					t.Fatalf("inconclusive discovery was cached: %v", err)
				}
				deployments := &appsv1.DeploymentList{}
				if err := r.List(ctx, deployments, client.InNamespace(config.Namespace)); err != nil || len(deployments.Items) != 0 {
					t.Fatalf("inconclusive discovery created a watcher Deployment: %v", err)
				}
			}
			mapper.err = nil
			if platform == "Kubernetes" {
				mapper.err = &meta.NoKindMatchError{GroupKind: version.WithKind("SecurityContextConstraints").GroupKind()}
			}
			if err := reconcile(); err != nil {
				t.Fatal(err)
			}
			deployments := &appsv1.DeploymentList{}
			if err := r.List(ctx, deployments, client.InNamespace(config.Namespace)); err != nil || len(deployments.Items) != 1 {
				t.Fatalf("confirmed platform did not create one watcher Deployment: %v", err)
			}
			key := client.ObjectKey{Name: watcherSCCBindingName(config.Namespace)}
			err := r.Get(ctx, key, &rbacv1.ClusterRoleBinding{})
			if platform == "OpenShift" && err != nil || platform == "Kubernetes" && !apierrors.IsNotFound(err) {
				t.Fatalf("unexpected SCC binding on %s: %v", platform, err)
			}
		})
	}
}

func (c *permissionCreateClient) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	var kind string
	switch object.(type) {
	case *corev1.ServiceAccount:
		kind = "ServiceAccount"
	case *rbacv1.ClusterRoleBinding:
		kind = "ClusterRoleBinding"
	case *rbacv1.RoleBinding:
		kind = "RoleBinding"
	}
	c.creates = append(c.creates, kind)
	if kind == c.failKind {
		return c.err
	}
	return c.Client.Create(ctx, object, options...)
}

func TestPerNodePermissionsCreation(t *testing.T) {
	for _, entry := range []struct {
		name                string
		resourceName        string
		ensure              func(*StorageBasedRemediationConfigReconciler, context.Context, *api.StorageBasedRemediationConfig) error
		role                string
		serviceAccountError string
		bindingError        string
	}{
		{"watcher", watcherAccountName, (*StorageBasedRemediationConfigReconciler).ensureWatcherPermissions,
			"sbr-operator-sbr-watcher-role", "watcher service account belongs to another owner", "watcher binding belongs to another owner"},
	} {
		t.Run(entry.name, func(t *testing.T) {
			ctx := context.Background()
			config := watcherConfig()
			name := entry.resourceName
			managed := map[string]string{blockpernode.ConfigurationUIDLabel: string(config.UID), "app.kubernetes.io/managed-by": SBROperatorName}

			t.Run("create-and-repeat", func(t *testing.T) {
				r := watcherReconciler()
				for call := 0; call < 2; call++ {
					if err := entry.ensure(r, ctx, config); err != nil {
						t.Fatal(err)
					}
					sa := &corev1.ServiceAccount{}
					if err := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: name}, sa); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(sa.Labels, managed) {
						t.Fatalf("service account labels = %v, want %v", sa.Labels, managed)
					}
					binding := &rbacv1.ClusterRoleBinding{}
					if err := r.Get(ctx, client.ObjectKey{Name: name}, binding); err != nil {
						t.Fatal(err)
					}
					role := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: entry.role}
					subjects := []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: config.Namespace}}
					if !reflect.DeepEqual(binding.Labels, managed) || binding.RoleRef != role || !reflect.DeepEqual(binding.Subjects, subjects) {
						t.Fatalf("binding labels, role, or subjects changed: %+v", binding)
					}
					receiptBinding := &rbacv1.RoleBinding{}
					if err := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: watcherReceiptBinding}, receiptBinding); err != nil {
						t.Fatal(err)
					}
					role.Name = watcherReceiptRole
					if !ownedBy(receiptBinding, config.UID) || receiptBinding.RoleRef != role || !reflect.DeepEqual(receiptBinding.Subjects, subjects) {
						t.Fatalf("invalid namespaced watcher receipt binding: %+v", receiptBinding)
					}
				}
			})

			for _, resource := range []string{"service-account", "binding"} {
				for _, owner := range []string{"", "other-configuration"} {
					t.Run(resource+"-owner-"+owner, func(t *testing.T) {
						labels := map[string]string{"unrelated": "preserved"}
						if owner != "" {
							labels[blockpernode.ConfigurationUIDLabel] = owner
						}
						metadata := metav1.ObjectMeta{Name: name, ResourceVersion: "1", Labels: labels}
						var foreign client.Object
						wantError := entry.bindingError
						if resource == "service-account" {
							metadata.Namespace = config.Namespace
							foreign = &corev1.ServiceAccount{ObjectMeta: metadata}
							wantError = entry.serviceAccountError
						} else {
							foreign = &rbacv1.ClusterRoleBinding{ObjectMeta: metadata,
								RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "unrelated"},
								Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "unrelated", Namespace: "other"}}}
						}
						r := watcherReconciler(foreign)
						if err := r.Get(ctx, client.ObjectKeyFromObject(foreign), foreign); err != nil {
							t.Fatal(err)
						}
						before := foreign.DeepCopyObject()
						if err := entry.ensure(r, ctx, config); err == nil || err.Error() != wantError {
							t.Fatalf("ownership error = %v, want %q", err, wantError)
						}
						if err := r.Get(ctx, client.ObjectKeyFromObject(foreign), foreign); err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(foreign, before) {
							t.Fatal("controller changed the foreign resource")
						}
						if resource == "service-account" {
							if err := r.Get(ctx, client.ObjectKey{Name: name}, &rbacv1.ClusterRoleBinding{}); !apierrors.IsNotFound(err) {
								t.Fatalf("service account failure did not prevent binding creation: %v", err)
							}
						} else {
							sa := &corev1.ServiceAccount{}
							if err := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: name}, sa); err != nil {
								t.Fatal(err)
							}
							if !reflect.DeepEqual(sa.Labels, managed) {
								t.Fatal("binding failure changed the successful service account")
							}
						}
					})
				}
			}

			for _, failedKind := range []string{"ServiceAccount", "ClusterRoleBinding", "RoleBinding"} {
				t.Run("create-error-"+failedKind, func(t *testing.T) {
					r := watcherReconciler()
					failure := errors.New("permission creation failed")
					c := &permissionCreateClient{Client: r.Client, failKind: failedKind, err: failure}
					r.Client = c
					if err := entry.ensure(r, ctx, config); !errors.Is(err, failure) {
						t.Fatalf("create error = %v, want %v", err, failure)
					}
					wantCreates := []string{"ServiceAccount"}
					if failedKind != "ServiceAccount" {
						wantCreates = append(wantCreates, "ClusterRoleBinding")
						if failedKind == "RoleBinding" {
							wantCreates = append(wantCreates, "RoleBinding")
						}
						sa := &corev1.ServiceAccount{}
						if err := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: name}, sa); err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(sa.Labels, managed) {
							t.Fatal("binding failure changed the successful service account")
						}
					}
					if !reflect.DeepEqual(c.creates, wantCreates) {
						t.Fatalf("create operations = %v, want %v", c.creates, wantCreates)
					}
				})
			}
		})
	}
}

func TestWatcherSCCBindingIsOwnedAndRemovedSeparately(t *testing.T) {
	ctx := context.Background()
	config := watcherConfig()
	name := watcherSCCBindingName(config.Namespace)
	sharedRole := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: privilegedSCCRole}}
	agentBinding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: privilegedSCCRole + "-" + config.Namespace}}
	r := watcherReconciler(config, sharedRole, agentBinding)
	openShift := true
	r.isOpenShift = &openShift
	for range 2 {
		if err := r.ensureWatcherPermissions(ctx, config); err != nil {
			t.Fatal(err)
		}
	}
	binding := &rbacv1.ClusterRoleBinding{}
	key := client.ObjectKey{Name: name}
	if err := r.Get(ctx, key, binding); err != nil {
		t.Fatal(err)
	}
	if binding.Labels[blockpernode.ConfigurationUIDLabel] != string(config.UID) || !bindingGrantsRole(binding, privilegedSCCRole, watcherAccountName, config.Namespace) {
		t.Fatalf("invalid watcher SCC binding: %+v", binding)
	}
	binding.Labels[blockpernode.ConfigurationUIDLabel] = "other-uid"
	if err := r.Update(ctx, binding); err != nil {
		t.Fatal(err)
	}
	if err := r.removeWatcherPermissions(ctx, config); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, key, binding); err != nil || binding.Labels[blockpernode.ConfigurationUIDLabel] != "other-uid" {
		t.Fatalf("foreign watcher SCC binding changed: %+v %v", binding, err)
	}
	binding.Labels[blockpernode.ConfigurationUIDLabel] = string(config.UID)
	if err := r.Update(ctx, binding); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureWatcherPermissions(ctx, config); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
		t.Fatal(err)
	}
	if _, err := r.cleanupWatcherConfiguration(ctx, config, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, key, binding); !apierrors.IsNotFound(err) {
		t.Fatalf("watcher SCC binding remains: %v", err)
	}
	if err := r.removeWatcherPermissions(ctx, config); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []client.Object{sharedRole, agentBinding} {
		if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatalf("shared SCC permission missing: %v", err)
		}
	}
}
