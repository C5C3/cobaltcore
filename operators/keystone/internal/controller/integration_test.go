// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package controller contains integration tests for the Keystone reconciler (F002).
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	esov1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	esov1alpha1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1alpha1"
	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/c5c3/cobaltcore/internal/common/database"
	commontestutil "github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/internal/common/testutil/simulators"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	"github.com/c5c3/cobaltcore/internal/common/watch"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/keystone/internal/identity"
	identityfake "github.com/c5c3/cobaltcore/operators/keystone/internal/identity/fake"
	"github.com/c5c3/cobaltcore/operators/keystone/internal/testutil"
)

// integrationAdminPassword mirrors the password createPrerequisites seeds
// into the keystone-admin Secret so the fake identity server accepts the
// backend controller's password-method authentication.
const integrationAdminPassword = "admin-password" //nolint:gosec // G101 false positive: test fixture value.

// Test timeout constants for CI tuning.
const (
	// eventuallyTimeout is the default polling timeout for Eventually assertions.
	eventuallyTimeout = 30 * time.Second
	// eventuallyLongTimeout is used for MariaDB User/Grant CR polling, which
	// depends on the controller's RequeueDatabaseWait delay to discover readiness
	// changes on unwatched MariaDB types.
	eventuallyLongTimeout = 2 * RequeueDatabaseWait
	// pollInterval is the polling interval for Eventually assertions.
	pollInterval = 500 * time.Millisecond
)

// --- Shared Helpers ---

// setupEnvTestWithController wraps testutil.SetupKeystoneEnvTestWithController with
// the v1alpha1 scheme, webhook, and controller registration callbacks. Each opt
// is applied to the KeystoneReconciler right after it is built.
func setupEnvTestWithController(t testing.TB, opts ...func(*KeystoneReconciler)) (client.Client, context.Context, context.CancelFunc) {
	t.Helper()
	c, ctx, cancel, _ := setupEnvTestWithControllerAndIdentity(t, opts...)
	return c, ctx, cancel
}

// setupEnvTestWithControllerAndIdentity is setupEnvTestWithController plus
// the identity-backend wiring: both webhooks, both reconcilers, the backend
// field indexes, and the cross-wake watches. It additionally returns the fake
// identity server the KeystoneIdentityBackendReconciler is bound to so tests
// can seed/inspect domains.
func setupEnvTestWithControllerAndIdentity(t testing.TB, opts ...func(*KeystoneReconciler)) (client.Client, context.Context, context.CancelFunc, *identityfake.Server) {
	t.Helper()

	identityServer := identityfake.NewServer(integrationAdminPassword)
	t.Cleanup(identityServer.Close)

	c, ctx, cancel := testutil.SetupKeystoneEnvTestWithController(
		t,
		keystonev1alpha1.AddToScheme,
		func(mgr ctrl.Manager) error {
			if err := (&keystonev1alpha1.KeystoneWebhook{Client: mgr.GetClient()}).SetupWebhookWithManager(mgr); err != nil {
				return err
			}
			// The webhook manifests installed by envtest carry the
			// identity-backend entries (failurePolicy=Fail), so the handler
			// must be served here too.
			return (&keystonev1alpha1.KeystoneIdentityBackendWebhook{Client: mgr.GetClient()}).SetupWebhookWithManager(mgr)
		},
		func(mgr ctrl.Manager) error {
			r := &KeystoneReconciler{
				Client:     mgr.GetClient(),
				Scheme:     mgr.GetScheme(),
				Recorder:   mgr.GetEventRecorderFor("keystone-controller"),
				HTTPClient: testHealthyHTTPClient(),
				// envtest loads the fake HTTPRoute CRD from internal/common/testutil/fake_crds/gateway-api,
				// so the Gateway API kind is available to the reconciler. Mirror
				// what SetupWithManager would set from the RESTMapper at startup
				gatewayAPIAvailable: true,
				// The fake VerticalPodAutoscaler CRD loads into every envtest
				// too, so the VPA latch is true as it would be at startup.
				vpaAvailable: true,
			}
			for _, opt := range opts {
				opt(r)
			}
			// Register the Keystone field indexer so secretToKeystoneMapper's
			// MatchingFields lookup works in integration tests, mirroring what
			// SetupWithManager does in production. Using context.Background()
			// because the envtest context is not yet available at registration
			// time — same pattern as keystone_controller.go:525.
			if err := registerSecretNameIndex(context.Background(), mgr.GetFieldIndexer()); err != nil {
				return err
			}
			if err := registerIdentityBackendIndexes(context.Background(), mgr.GetFieldIndexer()); err != nil {
				return err
			}
			if err := ctrl.NewControllerManagedBy(mgr).
				For(&keystonev1alpha1.Keystone{}).
				Owns(&appsv1.Deployment{}).
				Owns(&corev1.Service{}).
				Owns(&corev1.ConfigMap{}).
				Owns(&batchv1.Job{}).
				Owns(&policyv1.PodDisruptionBudget{}).
				Owns(&autoscalingv2.HorizontalPodAutoscaler{}).
				Owns(&vpav1.VerticalPodAutoscaler{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
				Owns(&gatewayv1.HTTPRoute{}).
				Owns(&batchv1.CronJob{}).
				Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(
					secretToKeystoneWithBackendsMapper(mgr.GetClient()),
				)).
				Watches(&keystonev1alpha1.KeystoneIdentityBackend{}, handler.EnqueueRequestsFromMapFunc(
					identityBackendToKeystoneMapper(),
				)).
				WithOptions(controller.Options{SkipNameValidation: ptr.To(true)}).
				Complete(r); err != nil {
				return err
			}
			// The dedicated identity-backend controller, bound to the fake
			// identity server through the injectable factory.
			br := &KeystoneIdentityBackendReconciler{
				Client:   mgr.GetClient(),
				Scheme:   mgr.GetScheme(),
				Recorder: mgr.GetEventRecorderFor("keystoneidentitybackend-controller"),
				IdentityClientFactory: func(_ string, creds identity.Credentials) identity.Client {
					return identity.NewHTTPClient(identityServer.Endpoint(), creds, nil)
				},
			}
			return ctrl.NewControllerManagedBy(mgr).
				For(&keystonev1alpha1.KeystoneIdentityBackend{}, builder.WithPredicates(watch.CRUpdatePredicate())).
				Watches(&keystonev1alpha1.Keystone{}, handler.EnqueueRequestsFromMapFunc(
					keystoneToIdentityBackendsMapper(mgr.GetClient()),
				)).
				WithOptions(controller.Options{SkipNameValidation: ptr.To(true)}).
				Complete(br)
		},
	)
	return c, ctx, cancel, identityServer
}

// integrationBrownfieldKeystone returns a valid Keystone CR for brownfield mode integration
// tests (spec.database.host set, no clusterRef).
func integrationBrownfieldKeystone(name, namespace string) *keystonev1alpha1.Keystone {
	return &keystonev1alpha1.Keystone{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: keystonev1alpha1.KeystoneSpec{
			Deployment: keystonev1alpha1.DeploymentSpec{Replicas: 3},
			Image:      commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2026.1"},
			Database: commonv1.DatabaseSpec{
				Host:      "db.example.com",
				Port:      3306,
				Database:  "keystone",
				SecretRef: commonv1.SecretRefSpec{Name: "keystone-db"},
			},
			Cache: commonv1.CacheSpec{
				Backend: "dogpile.cache.pymemcache",
				Servers: []string{"mc:11211"},
			},
			Fernet: keystonev1alpha1.FernetSpec{
				RotationSchedule: "0 0 * * 0",
				MaxActiveKeys:    3,
			},
			Bootstrap: keystonev1alpha1.BootstrapSpec{
				AdminUser:              "admin",
				AdminPasswordSecretRef: commonv1.SecretRefSpec{Name: "keystone-admin"},
				Region:                 "RegionOne",
			},
		},
	}
}

// integrationManagedKeystone returns a valid Keystone CR for managed mode integration tests
// (spec.database.clusterRef set, no host).
func integrationManagedKeystone(name, namespace string) *keystonev1alpha1.Keystone {
	return &keystonev1alpha1.Keystone{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: keystonev1alpha1.KeystoneSpec{
			Deployment: keystonev1alpha1.DeploymentSpec{Replicas: 3},
			Image:      commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2026.1"},
			Database: commonv1.DatabaseSpec{
				ClusterRef: &corev1.LocalObjectReference{Name: "mariadb"},
				Port:       3306,
				Database:   "keystone",
				SecretRef:  commonv1.SecretRefSpec{Name: "keystone-db"},
			},
			Cache: commonv1.CacheSpec{
				Backend: "dogpile.cache.pymemcache",
				Servers: []string{"mc:11211"},
			},
			Fernet: keystonev1alpha1.FernetSpec{
				RotationSchedule: "0 0 * * 0",
				MaxActiveKeys:    3,
			},
			Bootstrap: keystonev1alpha1.BootstrapSpec{
				AdminUser:              "admin",
				AdminPasswordSecretRef: commonv1.SecretRefSpec{Name: "keystone-admin"},
				Region:                 "RegionOne",
			},
		},
	}
}

// ensureReadyClusterSecretStore creates or refreshes the OpenBao-backed
// ClusterSecretStore with a Ready=True condition. reconcileSecrets now gates
// on this status; without it every integration test would flip to
// SecretsReady=False with reason SecretStoreNotReady. Safe to call multiple
// times across namespaces since ClusterSecretStore is cluster-scoped.
func ensureReadyClusterSecretStore(t testing.TB, ctx context.Context, c client.Client) {
	t.Helper()
	g := NewGomegaWithT(t)

	store := &esov1.ClusterSecretStore{
		ObjectMeta: metav1.ObjectMeta{Name: "openbao-cluster-store"},
	}
	err := c.Get(ctx, client.ObjectKeyFromObject(store), store)
	if apierrors.IsNotFound(err) {
		g.Expect(c.Create(ctx, store)).To(Succeed(), "create ClusterSecretStore")
	} else {
		g.Expect(err).NotTo(HaveOccurred(), "get ClusterSecretStore")
	}

	store.Status = esov1.SecretStoreStatus{
		Conditions: []esov1.SecretStoreStatusCondition{
			{Type: esov1.SecretStoreReady, Status: corev1.ConditionTrue},
		},
	}
	g.Expect(c.Status().Update(ctx, store)).To(Succeed(), "update ClusterSecretStore status")
}

// createPrerequisites creates the ExternalSecret and Secret resources that the
// Keystone reconciler expects to find. It creates the DB credentials ExternalSecret
// and Secret (username+password), the admin credentials ExternalSecret and Secret
// (password), and calls SimulateExternalSecretSync for both.
func createPrerequisites(t testing.TB, ctx context.Context, c client.Client, ns string) {
	t.Helper()
	g := NewGomegaWithT(t)

	// Ensure the OpenBao-backed ClusterSecretStore reports Ready=True so
	// reconcileSecrets proceeds past the store gate.
	ensureReadyClusterSecretStore(t, ctx, c)

	// Create DB credentials ExternalSecret and Secret.
	dbES := &esov1.ExternalSecret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-db", Namespace: ns},
		Spec: esov1.ExternalSecretSpec{
			SecretStoreRef: esov1.SecretStoreRef{
				Kind: "ClusterSecretStore",
				Name: "openbao-cluster-store",
			},
			Target: esov1.ExternalSecretTarget{
				Name: "keystone-db",
			},
		},
	}
	g.Expect(c.Create(ctx, dbES)).To(Succeed(), "create DB ExternalSecret")

	dbSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-db", Namespace: ns},
		Data: map[string][]byte{
			"username": []byte("keystone"),
			"password": []byte("secret"),
		},
	}
	g.Expect(c.Create(ctx, dbSecret)).To(Succeed(), "create DB Secret")

	// Create admin credentials ExternalSecret and Secret.
	adminES := &esov1.ExternalSecret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-admin", Namespace: ns},
		Spec: esov1.ExternalSecretSpec{
			SecretStoreRef: esov1.SecretStoreRef{
				Kind: "ClusterSecretStore",
				Name: "openbao-cluster-store",
			},
			Target: esov1.ExternalSecretTarget{
				Name: "keystone-admin",
			},
		},
	}
	g.Expect(c.Create(ctx, adminES)).To(Succeed(), "create admin ExternalSecret")

	adminSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-admin", Namespace: ns},
		Data:       map[string][]byte{"password": []byte("admin-password")},
	}
	g.Expect(c.Create(ctx, adminSecret)).To(Succeed(), "create admin Secret")

	// Simulate ESO sync for both ExternalSecrets.
	g.Expect(simulators.SimulateExternalSecretSync(ctx, c, client.ObjectKey{Namespace: ns, Name: "keystone-db"})).
		To(Succeed(), "simulate DB ExternalSecret sync")
	g.Expect(simulators.SimulateExternalSecretSync(ctx, c, client.ObjectKey{Namespace: ns, Name: "keystone-admin"})).
		To(Succeed(), "simulate admin ExternalSecret sync")
}

// waitForCondition polls the Keystone CR until the named condition reaches the
// expected status, or the timeout is reached. Returns the condition.
func waitForCondition(t testing.TB, ctx context.Context, c client.Client, key types.NamespacedName, condType string, expectedStatus metav1.ConditionStatus, timeout time.Duration) *metav1.Condition {
	t.Helper()
	g := NewGomegaWithT(t)

	var cond *metav1.Condition
	g.Eventually(func() metav1.ConditionStatus {
		ks := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, ks); err != nil {
			return ""
		}
		cond = meta.FindStatusCondition(ks.Status.Conditions, condType)
		if cond == nil {
			return ""
		}
		return cond.Status
	}, timeout, pollInterval).Should(Equal(expectedStatus),
		fmt.Sprintf("condition %s should reach %s", condType, expectedStatus))

	return cond
}

// driveFullReconciliation simulates external dependencies to drive the
// reconciler through all phases to Ready=True. It waits for each phase's
// resources to appear before simulating their readiness.
func driveFullReconciliation(t testing.TB, ctx context.Context, c client.Client, ksName, ns string) {
	t.Helper()
	g := NewGomegaWithT(t)

	key := types.NamespacedName{Name: ksName, Namespace: ns}

	// Wait for SecretsReady=True (prerequisites already created).
	waitForCondition(t, ctx, c, key, "SecretsReady", metav1.ConditionTrue, eventuallyTimeout)

	// Wait for FernetKeysReady=True (reconciler creates fernet keys automatically).
	waitForCondition(t, ctx, c, key, "FernetKeysReady", metav1.ConditionTrue, eventuallyTimeout)

	// Wait for the db-sync Job to appear and simulate its completion.
	dbSyncKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-db-sync", ksName)}
	g.Eventually(func() error {
		return c.Get(ctx, dbSyncKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "db-sync Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, dbSyncKey)).To(Succeed(), "simulate db-sync Job completion")

	// Wait for the schema-check Job to appear and simulate its completion.
	schemaCheckKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-schema-check", ksName)}
	g.Eventually(func() error {
		return c.Get(ctx, schemaCheckKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "schema-check Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, schemaCheckKey)).To(Succeed(), "simulate schema-check Job completion")

	// Wait for DatabaseReady=True.
	waitForCondition(t, ctx, c, key, "DatabaseReady", metav1.ConditionTrue, eventuallyTimeout)

	// Wait for the Deployment to appear and simulate its readiness.
	deployKey := client.ObjectKey{Namespace: ns, Name: ksName}
	deploy := &appsv1.Deployment{}
	g.Eventually(func() error {
		return c.Get(ctx, deployKey, deploy)
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "Deployment should appear")
	g.Expect(simulators.SimulateDeploymentReady(ctx, c, deployKey, ptr.Deref(deploy.Spec.Replicas, 1))).To(Succeed(), "simulate Deployment ready")

	// Wait for DeploymentReady=True.
	waitForCondition(t, ctx, c, key, "DeploymentReady", metav1.ConditionTrue, eventuallyTimeout)

	// Wait for the bootstrap Job to appear and simulate its completion.
	bootstrapKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-bootstrap", ksName)}
	g.Eventually(func() error {
		return c.Get(ctx, bootstrapKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "bootstrap Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, bootstrapKey)).To(Succeed(), "simulate bootstrap Job completion")

	// Wait for BootstrapReady=True and then Ready=True.
	waitForCondition(t, ctx, c, key, "BootstrapReady", metav1.ConditionTrue, eventuallyTimeout)
	waitForCondition(t, ctx, c, key, "Ready", metav1.ConditionTrue, eventuallyTimeout)
}

// --- Task 2.1: Full reconcile brownfield test ---

func TestIntegration_FullReconcile_Brownfield(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	// Create isolated namespace.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-brownfield-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	// Create prerequisites.
	createPrerequisites(t, ctx, c, ns.Name)

	// Create brownfield Keystone CR.
	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	// Drive the full reconciliation to Ready=True.
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Fetch the final state.
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, updated)).To(Succeed())

	// Verify all 7 conditions are True.
	for _, condType := range []string{"SecretsReady", "FernetKeysReady", "DatabaseReady", "DeploymentReady", "HPAReady", "BootstrapReady", "Ready"} {
		cond := meta.FindStatusCondition(updated.Status.Conditions, condType)
		g.Expect(cond).NotTo(BeNil(), "condition %s should exist", condType)
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "condition %s should be True", condType)
	}

	// Verify Ready condition has reason AllReady.
	readyCond := meta.FindStatusCondition(updated.Status.Conditions, "Ready")
	g.Expect(readyCond.Reason).To(Equal("AllReady"))

	// Verify status.endpoint.
	expectedEndpoint := fmt.Sprintf("http://%s.%s.svc.cluster.local:5000/v3", ks.Name, ns.Name)
	g.Expect(updated.Status.Endpoint).To(Equal(expectedEndpoint), "status.endpoint should be set correctly")

	// Verify ObservedGeneration on all conditions.
	for _, cond := range updated.Status.Conditions {
		g.Expect(cond.ObservedGeneration).To(Equal(updated.Generation),
			"condition %s ObservedGeneration should match CR generation", cond.Type)
	}
}

// --- Task 2.2: Condition progression test ---

func TestIntegration_ConditionProgression(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-progression-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	// Ensure the ClusterSecretStore gate is open so this test still exercises
	// the per-ExternalSecret Ready progression rather than short-circuiting on
	// SecretStoreNotReady.
	ensureReadyClusterSecretStore(t, ctx, c)

	// Phase 0: Create the ExternalSecrets but NOT their materialized target
	// Secrets yet — real ESO creates the target Secret only when it syncs. The
	// reconciler checks the materialized Secret first (issue #361): with no
	// usable Secret and the ExternalSecret not yet Ready, SecretsReady stays
	// False.
	dbES := &esov1.ExternalSecret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-db", Namespace: ns.Name},
		Spec: esov1.ExternalSecretSpec{
			SecretStoreRef: esov1.SecretStoreRef{Kind: "ClusterSecretStore", Name: "openbao-cluster-store"},
			Target:         esov1.ExternalSecretTarget{Name: "keystone-db"},
		},
	}
	g.Expect(c.Create(ctx, dbES)).To(Succeed())

	adminES := &esov1.ExternalSecret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-admin", Namespace: ns.Name},
		Spec: esov1.ExternalSecretSpec{
			SecretStoreRef: esov1.SecretStoreRef{Kind: "ClusterSecretStore", Name: "openbao-cluster-store"},
			Target:         esov1.ExternalSecretTarget{Name: "keystone-admin"},
		},
	}
	g.Expect(c.Create(ctx, adminES)).To(Succeed())

	// Create the Keystone CR.
	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	// Phase 1: SecretsReady should be False; later conditions absent.
	waitForCondition(t, ctx, c, key, "SecretsReady", metav1.ConditionFalse, eventuallyTimeout)

	g.Consistently(func(ig Gomega) {
		ksState := &keystonev1alpha1.Keystone{}
		ig.Expect(c.Get(ctx, key, ksState)).To(Succeed())
		ig.Expect(meta.FindStatusCondition(ksState.Status.Conditions, "FernetKeysReady")).To(BeNil(),
			"FernetKeysReady should be absent when SecretsReady is False")
		ig.Expect(meta.FindStatusCondition(ksState.Status.Conditions, "DatabaseReady")).To(BeNil(),
			"DatabaseReady should be absent when SecretsReady is False")
		ig.Expect(meta.FindStatusCondition(ksState.Status.Conditions, "DeploymentReady")).To(BeNil(),
			"DeploymentReady should be absent when SecretsReady is False")
		ig.Expect(meta.FindStatusCondition(ksState.Status.Conditions, "HPAReady")).To(BeNil(),
			"HPAReady should be absent when SecretsReady is False")
		ig.Expect(meta.FindStatusCondition(ksState.Status.Conditions, "BootstrapReady")).To(BeNil(),
			"BootstrapReady should be absent when SecretsReady is False")
	}, 2*time.Second, pollInterval).Should(Succeed())

	// Phase 2: Simulate ESO sync → materialize the target Secrets and flip the
	// ExternalSecret Ready condition → SecretsReady=True, FernetKeysReady=True.
	dbSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-db", Namespace: ns.Name},
		Data: map[string][]byte{
			"username": []byte("keystone"),
			"password": []byte("secret"),
		},
	}
	g.Expect(c.Create(ctx, dbSecret)).To(Succeed())
	adminSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-admin", Namespace: ns.Name},
		Data:       map[string][]byte{"password": []byte("admin-password")},
	}
	g.Expect(c.Create(ctx, adminSecret)).To(Succeed())

	g.Expect(simulators.SimulateExternalSecretSync(ctx, c, client.ObjectKey{Namespace: ns.Name, Name: "keystone-db"})).
		To(Succeed())
	g.Expect(simulators.SimulateExternalSecretSync(ctx, c, client.ObjectKey{Namespace: ns.Name, Name: "keystone-admin"})).
		To(Succeed())

	waitForCondition(t, ctx, c, key, "SecretsReady", metav1.ConditionTrue, eventuallyTimeout)
	waitForCondition(t, ctx, c, key, "FernetKeysReady", metav1.ConditionTrue, eventuallyTimeout)

	// DatabaseReady should appear as False (DBSyncInProgress).
	dbCond := waitForCondition(t, ctx, c, key, "DatabaseReady", metav1.ConditionFalse, eventuallyTimeout)
	g.Expect(dbCond.Reason).To(Equal("DBSyncInProgress"), "DatabaseReady reason should be DBSyncInProgress")

	// Phase 3: Simulate db-sync completion → schema-check → DatabaseReady=True.
	dbSyncKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-db-sync", ks.Name)}
	g.Eventually(func() error {
		return c.Get(ctx, dbSyncKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Expect(simulators.SimulateJobComplete(ctx, c, dbSyncKey)).To(Succeed())

	// Wait for schema-check Job and simulate completion.
	schemaCheckKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-schema-check", ks.Name)}
	g.Eventually(func() error {
		return c.Get(ctx, schemaCheckKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Expect(simulators.SimulateJobComplete(ctx, c, schemaCheckKey)).To(Succeed())

	waitForCondition(t, ctx, c, key, "DatabaseReady", metav1.ConditionTrue, eventuallyTimeout)

	// DeploymentReady should appear as False (WaitingForDeployment).
	deployCond := waitForCondition(t, ctx, c, key, "DeploymentReady", metav1.ConditionFalse, eventuallyTimeout)
	g.Expect(deployCond.Reason).To(Equal("WaitingForDeployment"), "DeploymentReady reason should be WaitingForDeployment")

	// Phase 4: Simulate Deployment ready → DeploymentReady=True.
	deployKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	deploy := &appsv1.Deployment{}
	g.Eventually(func() error {
		return c.Get(ctx, deployKey, deploy)
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Expect(simulators.SimulateDeploymentReady(ctx, c, deployKey, ptr.Deref(deploy.Spec.Replicas, 1))).To(Succeed())

	waitForCondition(t, ctx, c, key, "DeploymentReady", metav1.ConditionTrue, eventuallyTimeout)

	// HPAReady should be True with reason HPANotRequired (no autoscaling configured).
	hpaCond := waitForCondition(t, ctx, c, key, "HPAReady", metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(hpaCond.Reason).To(Equal("HPANotRequired"), "HPAReady reason should be HPANotRequired when autoscaling is nil")

	// BootstrapReady should appear as False (BootstrapInProgress).
	bootstrapCond := waitForCondition(t, ctx, c, key, "BootstrapReady", metav1.ConditionFalse, eventuallyTimeout)
	g.Expect(bootstrapCond.Reason).To(Equal("BootstrapInProgress"), "BootstrapReady reason should be BootstrapInProgress")

	// Ready should NOT be True while BootstrapReady is False. Using
	// meta.IsStatusConditionTrue handles both the nil case (condition absent)
	// and the present-but-False case unconditionally.
	g.Consistently(func(ig Gomega) {
		ksState := &keystonev1alpha1.Keystone{}
		ig.Expect(c.Get(ctx, key, ksState)).To(Succeed())
		ig.Expect(meta.IsStatusConditionTrue(ksState.Status.Conditions, "Ready")).To(BeFalse(),
			"Ready condition should not be True while BootstrapReady is False")
	}, 2*time.Second, pollInterval).Should(Succeed())

	// Phase 5: Simulate bootstrap completion → BootstrapReady=True, Ready=True.
	bootstrapKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-bootstrap", ks.Name)}
	g.Eventually(func() error {
		return c.Get(ctx, bootstrapKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Expect(simulators.SimulateJobComplete(ctx, c, bootstrapKey)).To(Succeed())

	waitForCondition(t, ctx, c, key, "BootstrapReady", metav1.ConditionTrue, eventuallyTimeout)
	readyFinal := waitForCondition(t, ctx, c, key, "Ready", metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(readyFinal.Reason).To(Equal("AllReady"))
}

// --- Task 2.3: Resource creation, status endpoint, and observed generation tests ---

func TestIntegration_ResourceCreation(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-resources-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Verify all child resources exist.

	// Deployment.
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}, &appsv1.Deployment{})).
		To(Succeed(), "Deployment test-keystone should exist")

	// Service.
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}, &corev1.Service{})).
		To(Succeed(), "Service test-keystone should exist")

	// ConfigMap (immutable, hashed name: test-keystone-config-{hash}).
	configMaps := &corev1.ConfigMapList{}
	g.Expect(c.List(ctx, configMaps, client.InNamespace(ns.Name))).To(Succeed())
	var matchingCMs []corev1.ConfigMap
	for _, cm := range configMaps.Items {
		if strings.HasPrefix(cm.Name, "test-keystone-config-") {
			matchingCMs = append(matchingCMs, cm)
		}
	}
	g.Expect(matchingCMs).To(HaveLen(1), "expected exactly one immutable ConfigMap with prefix test-keystone-config-")
	g.Expect(matchingCMs[0].Immutable).NotTo(BeNil(), "ConfigMap should be immutable")
	g.Expect(*matchingCMs[0].Immutable).To(BeTrue(), "ConfigMap should be immutable")

	// Jobs.
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-db-sync"}, &batchv1.Job{})).
		To(Succeed(), "Job test-keystone-db-sync should exist")
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-bootstrap"}, &batchv1.Job{})).
		To(Succeed(), "Job test-keystone-bootstrap should exist")

	// CronJob.
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-fernet-rotate"}, &batchv1.CronJob{})).
		To(Succeed(), "CronJob test-keystone-fernet-rotate should exist")

	// Secret (fernet keys).
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-fernet-keys"}, &corev1.Secret{})).
		To(Succeed(), "Secret test-keystone-fernet-keys should exist")

	// RBAC resources.
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-fernet-rotate"}, &corev1.ServiceAccount{})).
		To(Succeed(), "ServiceAccount test-keystone-fernet-rotate should exist")
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-fernet-rotate"}, &rbacv1.Role{})).
		To(Succeed(), "Role test-keystone-fernet-rotate should exist")
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-fernet-rotate"}, &rbacv1.RoleBinding{})).
		To(Succeed(), "RoleBinding test-keystone-fernet-rotate should exist")

	// PushSecret.
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-fernet-keys-backup"}, &esov1alpha1.PushSecret{})).
		To(Succeed(), "PushSecret test-keystone-fernet-keys-backup should exist")

	// PodDisruptionBudget.
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}, &policyv1.PodDisruptionBudget{})).
		To(Succeed(), "PodDisruptionBudget test-keystone should exist")
}

func TestIntegration_StatusEndpoint(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-endpoint-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Verify status.endpoint.
	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, types.NamespacedName{Name: ks.Name, Namespace: ns.Name}, updated)).To(Succeed())

	expectedEndpoint := fmt.Sprintf("http://%s.%s.svc.cluster.local:5000/v3", ks.Name, ns.Name)
	g.Expect(updated.Status.Endpoint).To(Equal(expectedEndpoint), "status.endpoint should match expected format")
}

func TestIntegration_ObservedGeneration(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-obsgen-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Verify ObservedGeneration on all conditions.
	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, types.NamespacedName{Name: ks.Name, Namespace: ns.Name}, updated)).To(Succeed())

	for _, cond := range updated.Status.Conditions {
		g.Expect(cond.ObservedGeneration).To(Equal(updated.Generation),
			"condition %s ObservedGeneration should match CR generation", cond.Type)
	}
}

// --- Task 2.4: Full reconcile managed mode test ---

func TestIntegration_FullReconcile_Managed(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-managed-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	// Create prerequisites (same as brownfield — secrets are still needed).
	createPrerequisites(t, ctx, c, ns.Name)

	// Create a ready MariaDB cluster CR so the reconciler's cluster health
	// check passes.
	mdbCluster := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "mariadb", Namespace: ns.Name},
	}
	g.Expect(c.Create(ctx, mdbCluster)).To(Succeed(), "create MariaDB cluster CR")
	g.Expect(simulators.SimulateMariaDBReady(ctx, c, client.ObjectKey{Namespace: ns.Name, Name: "mariadb"}, 1)).
		To(Succeed(), "simulate MariaDB cluster ready")

	// Create managed-mode Keystone CR (uses spec.database.clusterRef).
	ks := integrationManagedKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	// Wait for SecretsReady=True.
	waitForCondition(t, ctx, c, key, "SecretsReady", metav1.ConditionTrue, eventuallyTimeout)

	// Wait for FernetKeysReady=True.
	waitForCondition(t, ctx, c, key, "FernetKeysReady", metav1.ConditionTrue, eventuallyTimeout)

	// In managed mode, the reconciler creates MariaDB CRs sequentially:
	// Database first, then User and Grant only after Database is ready.

	// Wait for Database CR to appear and verify DatabaseReady=False.
	dbKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	g.Eventually(func() error {
		return c.Get(ctx, dbKey, &mariadbv1alpha1.Database{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "MariaDB Database CR should appear")

	dbReadyCond := waitForCondition(t, ctx, c, key, "DatabaseReady", metav1.ConditionFalse, eventuallyTimeout)
	g.Expect(dbReadyCond.Reason).To(Equal("WaitingForDatabase"))

	// Simulate Database ready — this unblocks User/Grant creation.
	g.Expect(simulators.SimulateDatabaseReady(ctx, c, dbKey)).To(Succeed(), "simulate Database ready")

	// The controller watches the MariaDB cluster CR but not the Database,
	// User, or Grant CRs, so it relies on RequeueDatabaseWait to discover
	// their readiness changes. The reconciler creates User only after
	// Database is ready, and Grant only after User is ready, so we must
	// simulate each sequentially.

	// Wait for User CR to appear, then simulate User ready.
	userKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	g.Eventually(func() error {
		return c.Get(ctx, userKey, &mariadbv1alpha1.User{})
	}, eventuallyLongTimeout, pollInterval).Should(Succeed(), "MariaDB User CR should appear")
	g.Expect(simulators.SimulateUserReady(ctx, c, userKey)).To(Succeed(), "simulate User ready")

	// Wait for Grant CR to appear (created after User is ready), then simulate Grant ready.
	grantKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	g.Eventually(func() error {
		return c.Get(ctx, grantKey, &mariadbv1alpha1.Grant{})
	}, eventuallyLongTimeout, pollInterval).Should(Succeed(), "MariaDB Grant CR should appear")
	g.Expect(simulators.SimulateGrantReady(ctx, c, grantKey)).To(Succeed(), "simulate Grant ready")

	// Wait for the db-sync Job to appear and simulate its completion.
	// Uses eventuallyLongTimeout because the reconciler relies on RequeueDatabaseWait
	// to discover MariaDB readiness changes; after Grant becomes ready the next
	// reconciliation may be up to RequeueDatabaseWait away.
	dbSyncKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-db-sync", ks.Name)}
	g.Eventually(func() error {
		return c.Get(ctx, dbSyncKey, &batchv1.Job{})
	}, eventuallyLongTimeout, pollInterval).Should(Succeed(), "db-sync Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, dbSyncKey)).To(Succeed())

	// Wait for schema-check Job and simulate completion.
	schemaCheckKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-schema-check", ks.Name)}
	g.Eventually(func() error {
		return c.Get(ctx, schemaCheckKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "schema-check Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, schemaCheckKey)).To(Succeed())

	// Wait for DatabaseReady=True.
	waitForCondition(t, ctx, c, key, "DatabaseReady", metav1.ConditionTrue, eventuallyTimeout)

	// Wait for Deployment and simulate readiness.
	deployKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	deploy := &appsv1.Deployment{}
	g.Eventually(func() error {
		return c.Get(ctx, deployKey, deploy)
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Expect(simulators.SimulateDeploymentReady(ctx, c, deployKey, ptr.Deref(deploy.Spec.Replicas, 1))).To(Succeed())

	waitForCondition(t, ctx, c, key, "DeploymentReady", metav1.ConditionTrue, eventuallyTimeout)

	// Wait for bootstrap Job and simulate completion.
	bootstrapKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-bootstrap", ks.Name)}
	g.Eventually(func() error {
		return c.Get(ctx, bootstrapKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Expect(simulators.SimulateJobComplete(ctx, c, bootstrapKey)).To(Succeed())

	waitForCondition(t, ctx, c, key, "BootstrapReady", metav1.ConditionTrue, eventuallyTimeout)
	waitForCondition(t, ctx, c, key, "Ready", metav1.ConditionTrue, eventuallyTimeout)

	// Fetch final state and verify.
	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, updated)).To(Succeed())

	// All 7 conditions should be True.
	for _, condType := range []string{"SecretsReady", "FernetKeysReady", "DatabaseReady", "DeploymentReady", "HPAReady", "BootstrapReady", "Ready"} {
		cond := meta.FindStatusCondition(updated.Status.Conditions, condType)
		g.Expect(cond).NotTo(BeNil(), "condition %s should exist", condType)
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "condition %s should be True", condType)
	}

	// Ready reason should be AllReady.
	readyCond := meta.FindStatusCondition(updated.Status.Conditions, "Ready")
	g.Expect(readyCond.Reason).To(Equal("AllReady"))

	// Status endpoint should be set.
	expectedEndpoint := fmt.Sprintf("http://%s.%s.svc.cluster.local:5000/v3", ks.Name, ns.Name)
	g.Expect(updated.Status.Endpoint).To(Equal(expectedEndpoint))

	// Verify MariaDB CRs still exist with correct names.
	g.Expect(c.Get(ctx, dbKey, &mariadbv1alpha1.Database{})).To(Succeed(), "MariaDB Database CR should still exist")
	g.Expect(c.Get(ctx, userKey, &mariadbv1alpha1.User{})).To(Succeed(), "MariaDB User CR should still exist")
	g.Expect(c.Get(ctx, grantKey, &mariadbv1alpha1.Grant{})).To(Succeed(), "MariaDB Grant CR should still exist")
}

// --- Task/2.1: CronJob detailed spec test ---

func TestIntegration_CronJobDetailedSpec(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cronjob-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Fetch the Fernet rotation CronJob.
	cronJob := &batchv1.CronJob{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-fernet-rotate"}, cronJob)).
		To(Succeed(), "CronJob test-keystone-fernet-rotate should exist")

	// Verify schedule matches spec.fernet.rotationSchedule.
	g.Expect(cronJob.Spec.Schedule).To(Equal(ks.Spec.Fernet.RotationSchedule),
		"CronJob schedule should match spec.fernet.rotationSchedule")

	podSpec := cronJob.Spec.JobTemplate.Spec.Template.Spec
	expectedImage := fmt.Sprintf("%s:%s", ks.Spec.Image.Repository, ks.Spec.Image.Tag)

	// Verify ServiceAccountName.
	g.Expect(podSpec.ServiceAccountName).To(Equal(fmt.Sprintf("%s-fernet-rotate", ks.Name)),
		"CronJob should use the fernet-rotate ServiceAccount")

	// No init container: the rotate script copies the keys itself.
	g.Expect(podSpec.InitContainers).To(BeEmpty(), "CronJob should have no init container")

	// Verify main container: fernet-rotate.
	g.Expect(podSpec.Containers).To(HaveLen(1), "CronJob should have exactly one main container")
	mainContainer := podSpec.Containers[0]
	g.Expect(mainContainer.Name).To(Equal("fernet-rotate"))
	g.Expect(mainContainer.Image).To(Equal(expectedImage), "main container image should match spec")
	g.Expect(mainContainer.Command).To(Equal([]string{"/scripts/fernet_rotate.sh"}))

	// Verify main container env vars.
	envMap := map[string]corev1.EnvVar{}
	for _, env := range mainContainer.Env {
		envMap[env.Name] = env
	}
	g.Expect(envMap).To(HaveKey("SECRET_NAME"))
	// SECRET_NAME points at the staging Secret — CronJob SA cannot patch
	// the production Secret.
	g.Expect(envMap["SECRET_NAME"].Value).To(Equal(fmt.Sprintf("%s-fernet-keys-rotation", ks.Name)))

	g.Expect(envMap).To(HaveKey("SECRET_NAMESPACE"))
	g.Expect(envMap["SECRET_NAMESPACE"].ValueFrom).NotTo(BeNil(), "SECRET_NAMESPACE should use ValueFrom")
	g.Expect(envMap["SECRET_NAMESPACE"].ValueFrom.FieldRef).NotTo(BeNil(), "SECRET_NAMESPACE should use fieldRef")
	g.Expect(envMap["SECRET_NAMESPACE"].ValueFrom.FieldRef.FieldPath).To(Equal("metadata.namespace"))

	g.Expect(envMap).To(HaveKey("OS_fernet_tokens__max_active_keys"))
	g.Expect(envMap["OS_fernet_tokens__max_active_keys"].Value).To(Equal("3"),
		"OS_fernet_tokens__max_active_keys should match spec.fernet.maxActiveKeys")

	// Verify main container volume mounts.
	g.Expect(mainContainer.VolumeMounts).To(HaveLen(6))
	g.Expect(mainContainer.VolumeMounts[0].Name).To(Equal("fernet-keys"))
	g.Expect(mainContainer.VolumeMounts[0].MountPath).To(Equal("/etc/keystone/fernet-keys"))
	g.Expect(mainContainer.VolumeMounts[1].Name).To(Equal("credential-keys"))
	g.Expect(mainContainer.VolumeMounts[1].MountPath).To(Equal("/etc/keystone/credential-keys"))
	g.Expect(mainContainer.VolumeMounts[1].ReadOnly).To(BeTrue())
	g.Expect(mainContainer.VolumeMounts[2].Name).To(Equal("config"))
	g.Expect(mainContainer.VolumeMounts[2].MountPath).To(Equal("/etc/keystone/keystone.conf.d/"))
	g.Expect(mainContainer.VolumeMounts[2].ReadOnly).To(BeTrue())
	g.Expect(mainContainer.VolumeMounts[3].Name).To(Equal("scripts"))
	g.Expect(mainContainer.VolumeMounts[3].MountPath).To(Equal("/scripts"))
	g.Expect(mainContainer.VolumeMounts[3].ReadOnly).To(BeTrue())
	g.Expect(mainContainer.VolumeMounts[4].Name).To(Equal("fernet-keys-src"))
	g.Expect(mainContainer.VolumeMounts[4].MountPath).To(Equal("/fernet-keys-src"))
	g.Expect(mainContainer.VolumeMounts[4].ReadOnly).To(BeTrue())
	g.Expect(mainContainer.VolumeMounts[5].Name).To(Equal("rotation-state"))
	g.Expect(mainContainer.VolumeMounts[5].MountPath).To(Equal("/rotation-state"))
	g.Expect(mainContainer.VolumeMounts[5].ReadOnly).To(BeFalse())

	// Verify volumes: fernet-keys-src (Secret), fernet-keys (emptyDir), credential-keys (Secret), config (ConfigMap), scripts (ConfigMap),
	// and rotation-state (emptyDir).
	volMap := map[string]corev1.Volume{}
	for _, v := range podSpec.Volumes {
		volMap[v.Name] = v
	}
	g.Expect(volMap).To(HaveLen(6))

	g.Expect(volMap).To(HaveKey("rotation-state"))
	g.Expect(volMap["rotation-state"].EmptyDir).NotTo(BeNil(), "rotation-state volume should be an emptyDir")

	g.Expect(volMap).To(HaveKey("fernet-keys-src"))
	g.Expect(volMap["fernet-keys-src"].Secret).NotTo(BeNil(), "fernet-keys-src volume should be a Secret")
	g.Expect(volMap["fernet-keys-src"].Secret.SecretName).To(Equal(fmt.Sprintf("%s-fernet-keys", ks.Name)))

	g.Expect(volMap).To(HaveKey("fernet-keys"))
	g.Expect(volMap["fernet-keys"].EmptyDir).NotTo(BeNil(), "fernet-keys volume should be an emptyDir")

	g.Expect(volMap).To(HaveKey("credential-keys"))
	g.Expect(volMap["credential-keys"].Secret).NotTo(BeNil(), "credential-keys volume should be a Secret")
	g.Expect(volMap["credential-keys"].Secret.SecretName).To(Equal(fmt.Sprintf("%s-credential-keys", ks.Name)))

	g.Expect(volMap).To(HaveKey("config"))
	g.Expect(volMap["config"].ConfigMap).NotTo(BeNil(), "config volume should be a ConfigMap")
	g.Expect(volMap["config"].ConfigMap.Name).To(HavePrefix(fmt.Sprintf("%s-config-", ks.Name)),
		"config volume should reference a ConfigMap with the expected name prefix")

	g.Expect(volMap).To(HaveKey("scripts"))
	g.Expect(volMap["scripts"].ConfigMap).NotTo(BeNil(), "scripts volume should be a ConfigMap")
	g.Expect(volMap["scripts"].ConfigMap.Name).To(HavePrefix(fmt.Sprintf("%s-fernet-rotate-script-", ks.Name)),
		"scripts volume should reference a ConfigMap with the expected name prefix")
	g.Expect(volMap["scripts"].ConfigMap.DefaultMode).NotTo(BeNil())
	g.Expect(*volMap["scripts"].ConfigMap.DefaultMode).To(Equal(int32(0o555)))
}

// --- Task/2.2: Bootstrap Job detailed spec test ---

// driveReconciliationToBootstrapJob drives external dependencies through
// reconciliation phases until the bootstrap Job appears, without simulating
// bootstrap completion.
func driveReconciliationToBootstrapJob(t testing.TB, ctx context.Context, c client.Client, ksName, ns string) {
	t.Helper()
	g := NewGomegaWithT(t)

	key := types.NamespacedName{Name: ksName, Namespace: ns}

	waitForCondition(t, ctx, c, key, "SecretsReady", metav1.ConditionTrue, eventuallyTimeout)
	waitForCondition(t, ctx, c, key, "FernetKeysReady", metav1.ConditionTrue, eventuallyTimeout)

	dbSyncKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-db-sync", ksName)}
	g.Eventually(func() error {
		return c.Get(ctx, dbSyncKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "db-sync Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, dbSyncKey)).To(Succeed())

	// Wait for schema-check Job and simulate completion.
	schemaCheckKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-schema-check", ksName)}
	g.Eventually(func() error {
		return c.Get(ctx, schemaCheckKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "schema-check Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, schemaCheckKey)).To(Succeed())

	waitForCondition(t, ctx, c, key, "DatabaseReady", metav1.ConditionTrue, eventuallyTimeout)

	deployKey := client.ObjectKey{Namespace: ns, Name: ksName}
	deploy := &appsv1.Deployment{}
	g.Eventually(func() error {
		return c.Get(ctx, deployKey, deploy)
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Expect(simulators.SimulateDeploymentReady(ctx, c, deployKey, ptr.Deref(deploy.Spec.Replicas, 1))).To(Succeed())

	waitForCondition(t, ctx, c, key, "DeploymentReady", metav1.ConditionTrue, eventuallyTimeout)

	bootstrapKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-bootstrap", ksName)}
	g.Eventually(func() error {
		return c.Get(ctx, bootstrapKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "bootstrap Job should appear")
}

func TestIntegration_BootstrapJobDetailedSpec(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-bootstrap-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	// Drive reconciliation until bootstrap Job appears, without completing it.
	driveReconciliationToBootstrapJob(t, ctx, c, ks.Name, ns.Name)

	// Fetch the bootstrap Job.
	bootstrapJob := &batchv1.Job{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-bootstrap"}, bootstrapJob)).
		To(Succeed(), "bootstrap Job should exist")

	// Verify backoffLimit.
	g.Expect(bootstrapJob.Spec.BackoffLimit).NotTo(BeNil())
	g.Expect(*bootstrapJob.Spec.BackoffLimit).To(Equal(int32(4)), "backoffLimit should be 4")

	// (#415): ttlSecondsAfterFinished is intentionally unset so the
	// finished Job lingers as the RunJob pod-spec-hash state record and does
	// not trigger a TTL-driven re-creation loop.
	g.Expect(bootstrapJob.Spec.TTLSecondsAfterFinished).To(BeNil())

	// Verify container spec.
	podSpec := bootstrapJob.Spec.Template.Spec
	g.Expect(podSpec.Containers).To(HaveLen(1))
	container := podSpec.Containers[0]
	g.Expect(container.Name).To(Equal("bootstrap"))

	// Verify image.
	expectedImage := fmt.Sprintf("%s:%s", ks.Spec.Image.Repository, ks.Spec.Image.Tag)
	g.Expect(container.Image).To(Equal(expectedImage))

	// Verify command uses shell wrapper for idempotent bootstrap.
	// Since, the wrapper passes the admin/internal/public URLs and
	// region id through environment variables ($BOOTSTRAP_ADMIN_URL etc.)
	// rather than baking them into the script; the concrete values are
	// asserted below against container.Env.
	g.Expect(container.Command[:3]).To(Equal([]string{"/bin/sh", "-eu", "-c"}))
	g.Expect(container.Command[3]).To(ContainSubstring("keystone-manage --config-dir=/etc/keystone/keystone.conf.d/ bootstrap"))
	g.Expect(container.Command[3]).To(ContainSubstring(`--bootstrap-admin-url "$BOOTSTRAP_ADMIN_URL"`))
	g.Expect(container.Command[3]).To(ContainSubstring(`--bootstrap-region-id "$BOOTSTRAP_REGION_ID"`))
	g.Expect(container.Args).To(BeNil())

	// Verify env: BOOTSTRAP_PASSWORD from admin Secret,
	// OS_DATABASE__CONNECTION from the derived db-connection Secret
	// and the bootstrap region + URL env-vars passed to
	// keystone-manage bootstrap.
	expectedServiceURL := fmt.Sprintf("http://%s.%s.svc.cluster.local:5000/v3", ks.Name, ns.Name)
	g.Expect(container.Env).To(HaveLen(6))
	pwEnv := container.Env[0]
	g.Expect(pwEnv.Name).To(Equal("BOOTSTRAP_PASSWORD"))
	g.Expect(pwEnv.ValueFrom).NotTo(BeNil())
	g.Expect(pwEnv.ValueFrom.SecretKeyRef).NotTo(BeNil())
	g.Expect(pwEnv.ValueFrom.SecretKeyRef.Name).To(Equal(ks.Spec.Bootstrap.AdminPasswordSecretRef.Name),
		"BOOTSTRAP_PASSWORD should reference the admin password Secret")
	g.Expect(pwEnv.ValueFrom.SecretKeyRef.Key).To(Equal("password"))

	dbEnv := container.Env[1]
	g.Expect(dbEnv.Name).To(Equal("OS_DATABASE__CONNECTION"))
	g.Expect(dbEnv.ValueFrom).NotTo(BeNil())
	g.Expect(dbEnv.ValueFrom.SecretKeyRef).NotTo(BeNil())
	g.Expect(dbEnv.ValueFrom.SecretKeyRef.Name).To(Equal(ks.Name+"-db-connection"),
		"OS_DATABASE__CONNECTION should reference the derived db-connection Secret")
	g.Expect(dbEnv.ValueFrom.SecretKeyRef.Key).To(Equal(database.ConnectionSecretKey))

	g.Expect(container.Env[2].Name).To(Equal("BOOTSTRAP_REGION_ID"))
	g.Expect(container.Env[2].Value).To(Equal(ks.Spec.Bootstrap.Region))
	g.Expect(container.Env[3].Name).To(Equal("BOOTSTRAP_ADMIN_URL"))
	g.Expect(container.Env[3].Value).To(Equal(expectedServiceURL))
	g.Expect(container.Env[4].Name).To(Equal("BOOTSTRAP_INTERNAL_URL"))
	g.Expect(container.Env[4].Value).To(Equal(expectedServiceURL))
	g.Expect(container.Env[5].Name).To(Equal("BOOTSTRAP_PUBLIC_URL"))
	g.Expect(container.Env[5].Value).To(Equal(expectedServiceURL))

	// Verify config volume mount.
	g.Expect(container.VolumeMounts).To(HaveLen(2))
	g.Expect(container.VolumeMounts[0].Name).To(Equal("config"))
	g.Expect(container.VolumeMounts[0].MountPath).To(Equal("/etc/keystone/keystone.conf.d/"))
	g.Expect(container.VolumeMounts[0].ReadOnly).To(BeTrue())

	// Verify fernet-keys volume mount (: bootstrap needs fernet keys).
	g.Expect(container.VolumeMounts[1].Name).To(Equal("fernet-keys"))
	g.Expect(container.VolumeMounts[1].MountPath).To(Equal("/etc/keystone/fernet-keys/"))
	g.Expect(container.VolumeMounts[1].ReadOnly).To(BeTrue())

	// Verify config volume source is a ConfigMap with the expected name prefix.
	g.Expect(podSpec.Volumes).To(HaveLen(2))
	g.Expect(podSpec.Volumes[0].Name).To(Equal("config"))
	g.Expect(podSpec.Volumes[0].ConfigMap).NotTo(BeNil())
	g.Expect(podSpec.Volumes[0].ConfigMap.Name).To(HavePrefix(fmt.Sprintf("%s-config-", ks.Name)),
		"config volume should reference a ConfigMap with the expected name prefix")

	// Verify fernet-keys volume references the Secret.
	g.Expect(podSpec.Volumes[1].Name).To(Equal("fernet-keys"))
	g.Expect(podSpec.Volumes[1].Secret).NotTo(BeNil())
	g.Expect(podSpec.Volumes[1].Secret.SecretName).To(Equal(fmt.Sprintf("%s-fernet-keys", ks.Name)))

	// Verify RestartPolicy.
	g.Expect(podSpec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
}

// --- Task: PodDisruptionBudget tests ---

func TestIntegration_PDBSpec(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-pdb-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Fetch the PDB.
	pdb := &policyv1.PodDisruptionBudget{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}, pdb)).
		To(Succeed(), "PDB test-keystone should exist")

	// Verify labels match commonLabels.
	g.Expect(pdb.Labels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(pdb.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(pdb.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "keystone-operator"))

	// Verify selector matches selectorLabels.
	g.Expect(pdb.Spec.Selector).NotTo(BeNil())
	g.Expect(pdb.Spec.Selector.MatchLabels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(pdb.Spec.Selector.MatchLabels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))

	// Verify PDB selector matches Deployment selector.
	deploy := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}, deploy)).To(Succeed())
	g.Expect(pdb.Spec.Selector.MatchLabels).To(Equal(deploy.Spec.Selector.MatchLabels))

	// Replicas=3 → minAvailable=1.
	g.Expect(pdb.Spec.MinAvailable).NotTo(BeNil())
	g.Expect(*pdb.Spec.MinAvailable).To(Equal(intstr.FromInt32(1)))
	g.Expect(pdb.Spec.MaxUnavailable).To(BeNil())

	// Verify owner reference.
	g.Expect(pdb.OwnerReferences).To(HaveLen(1))
	g.Expect(pdb.OwnerReferences[0].Name).To(Equal("test-keystone"))
}

func TestIntegration_PDBUpdatedOnReplicaChange(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-pdb-replica-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	pdbKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}

	// Initial state: replicas=3 → minAvailable=1.
	pdb := &policyv1.PodDisruptionBudget{}
	g.Expect(c.Get(ctx, pdbKey, pdb)).To(Succeed())
	g.Expect(pdb.Spec.MinAvailable).NotTo(BeNil())
	g.Expect(pdb.Spec.MaxUnavailable).To(BeNil())

	// Update replicas to 1 → PDB should switch to maxUnavailable=1.
	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, updated)).To(Succeed())
	updated.Spec.Deployment.Replicas = 1
	g.Expect(c.Update(ctx, updated)).To(Succeed())

	// Wait for the controller to reconcile and update the PDB.
	g.Eventually(func() *intstr.IntOrString {
		p := &policyv1.PodDisruptionBudget{}
		if err := c.Get(ctx, pdbKey, p); err != nil {
			return nil
		}
		return p.Spec.MaxUnavailable
	}, eventuallyTimeout, pollInterval).ShouldNot(BeNil(), "PDB should switch to maxUnavailable")

	g.Expect(c.Get(ctx, pdbKey, pdb)).To(Succeed())
	g.Expect(*pdb.Spec.MaxUnavailable).To(Equal(intstr.FromInt32(1)))
	g.Expect(pdb.Spec.MinAvailable).To(BeNil())
}

// --- HPA integration tests ---

// integrationBrownfieldKeystoneWithAutoscaling returns a valid Keystone CR with autoscaling
// configured for integration tests.
func integrationBrownfieldKeystoneWithAutoscaling(name, namespace string, maxReplicas int32, cpuUtil *int32) *keystonev1alpha1.Keystone {
	ks := integrationBrownfieldKeystone(name, namespace)
	ks.Spec.Autoscaling = &keystonev1alpha1.AutoscalingSpec{
		MaxReplicas:          maxReplicas,
		TargetCPUUtilization: cpuUtil,
	}
	return ks
}

func TestIntegration_HPASpec(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-hpa-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	cpuUtil := int32(80)
	ks := integrationBrownfieldKeystoneWithAutoscaling("test-keystone", ns.Name, 10, &cpuUtil)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Fetch the HPA.
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}, hpa)).
		To(Succeed(), "HPA test-keystone should exist")

	// Verify ScaleTargetRef.
	g.Expect(hpa.Spec.ScaleTargetRef.Kind).To(Equal("Deployment"))
	g.Expect(hpa.Spec.ScaleTargetRef.Name).To(Equal("test-keystone"))
	g.Expect(hpa.Spec.ScaleTargetRef.APIVersion).To(Equal("apps/v1"))

	// MinReplicas defaults to spec.replicas (3) when not explicitly set.
	g.Expect(hpa.Spec.MinReplicas).NotTo(BeNil())
	g.Expect(*hpa.Spec.MinReplicas).To(Equal(int32(3)))

	// MaxReplicas.
	g.Expect(hpa.Spec.MaxReplicas).To(Equal(int32(10)))

	// CPU metric.
	g.Expect(hpa.Spec.Metrics).To(HaveLen(1))
	g.Expect(hpa.Spec.Metrics[0].Resource.Name).To(Equal(corev1.ResourceCPU))
	g.Expect(*hpa.Spec.Metrics[0].Resource.Target.AverageUtilization).To(Equal(int32(80)))

	// Verify labels.
	g.Expect(hpa.Labels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(hpa.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(hpa.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "keystone-operator"))

	// Verify owner reference.
	g.Expect(hpa.OwnerReferences).To(HaveLen(1))
	g.Expect(hpa.OwnerReferences[0].Name).To(Equal("test-keystone"))

	// Verify HPAReady condition.
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	ksState := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, ksState)).To(Succeed())
	hpaCond := meta.FindStatusCondition(ksState.Status.Conditions, "HPAReady")
	g.Expect(hpaCond).NotTo(BeNil())
	g.Expect(hpaCond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(hpaCond.Reason).To(Equal("HPAReady"))
}

func TestIntegration_HPAUpdatedOnAutoscalingChange(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-hpa-update-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	cpuUtil := int32(80)
	ks := integrationBrownfieldKeystoneWithAutoscaling("test-keystone", ns.Name, 10, &cpuUtil)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	hpaKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	// Initial state: maxReplicas=10.
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	g.Expect(c.Get(ctx, hpaKey, hpa)).To(Succeed())
	g.Expect(hpa.Spec.MaxReplicas).To(Equal(int32(10)))

	// Update maxReplicas to 20.
	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, updated)).To(Succeed())
	updated.Spec.Autoscaling.MaxReplicas = 20
	g.Expect(c.Update(ctx, updated)).To(Succeed())

	// Wait for the controller to reconcile and update the HPA. The ceiling also
	// sizes the SQL connection cap the Deployment records in an annotation, so
	// its generation advances and the loop stands in for the deployment
	// controller that observes it.
	driveReRenderUntil(t, ctx, c, ks.Name, ns.Name, "HPA maxReplicas should be updated to 20", func() bool {
		h := &autoscalingv2.HorizontalPodAutoscaler{}
		return c.Get(ctx, hpaKey, h) == nil && h.Spec.MaxReplicas == 20
	}, eventuallyTimeout)
}

func TestIntegration_HPADeletedWhenAutoscalingRemoved(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-hpa-delete-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	cpuUtil := int32(80)
	ks := integrationBrownfieldKeystoneWithAutoscaling("test-keystone", ns.Name, 10, &cpuUtil)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	hpaKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	// HPA should exist initially.
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	g.Expect(c.Get(ctx, hpaKey, hpa)).To(Succeed(), "HPA should exist when autoscaling is configured")

	// Remove autoscaling.
	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, updated)).To(Succeed())
	updated.Spec.Autoscaling = nil
	g.Expect(c.Update(ctx, updated)).To(Succeed())

	// Removing autoscaling restores the static spec.replicas on the Deployment.
	// A real HPA holds the Deployment at its minReplicas, but envtest runs no
	// HPA or Deployment controller, so the Deployment was left at its
	// create-time count of 1 and transiently goes not-ready when spec.replicas
	// is restored. Wait for the reconciler to write the restored count, then
	// re-simulate the Deployment Ready so the reconcile chain proceeds past the
	// Deployment readiness gate to the HPA cleanup step (issue #462).
	deployKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	deploy := &appsv1.Deployment{}
	g.Eventually(func() bool {
		if err := c.Get(ctx, deployKey, deploy); err != nil {
			return false
		}
		return ptr.Deref(deploy.Spec.Replicas, 0) == updated.Spec.Deployment.Replicas
	}, eventuallyTimeout, pollInterval).Should(BeTrue(), "Deployment replicas should be restored to spec.replicas after autoscaling is removed")
	g.Expect(simulators.SimulateDeploymentReady(ctx, c, deployKey, ptr.Deref(deploy.Spec.Replicas, 1))).
		To(Succeed(), "simulate Deployment ready at restored replica count")

	// Wait for the HPA to be deleted.
	g.Eventually(func() bool {
		h := &autoscalingv2.HorizontalPodAutoscaler{}
		err := c.Get(ctx, hpaKey, h)
		return err != nil
	}, eventuallyTimeout, pollInterval).Should(BeTrue(), "HPA should be deleted when autoscaling is removed")

	// Verify HPAReady condition switches to HPANotRequired.
	g.Eventually(func() string {
		ksState := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, ksState); err != nil {
			return ""
		}
		cond := meta.FindStatusCondition(ksState.Status.Conditions, "HPAReady")
		if cond == nil {
			return ""
		}
		return cond.Reason
	}, eventuallyTimeout, pollInterval).Should(Equal("HPANotRequired"), "HPAReady reason should be HPANotRequired")
}

// --- VerticalPodAutoscaler ---

func vpaReadyReason(t testing.TB, ctx context.Context, c client.Client, key types.NamespacedName) string {
	t.Helper()
	ks := &keystonev1alpha1.Keystone{}
	if err := c.Get(ctx, key, ks); err != nil {
		return ""
	}
	cond := meta.FindStatusCondition(ks.Status.Conditions, "VPAReady")
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return ""
	}
	return cond.Reason
}

// An opt-in creates the VPA in the CR's namespace, named and owned like the
// Deployment, and removing the block deletes it again.
func TestIntegration_VPA_CreatedWhenOptedInAndDeletedWhenRemoved(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-vpa-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	ks.Spec.Deployment.VerticalAutoscaling = &keystonev1alpha1.VerticalAutoscalingSpec{UpdateMode: "Off"}
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	vpaKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}
	vpa := &vpav1.VerticalPodAutoscaler{}
	g.Expect(c.Get(ctx, vpaKey, vpa)).To(Succeed(), "VerticalPodAutoscaler test-keystone should exist")
	g.Expect(vpa.Spec.TargetRef.APIVersion).To(Equal("apps/v1"))
	g.Expect(vpa.Spec.TargetRef.Kind).To(Equal("Deployment"))
	g.Expect(vpa.Spec.TargetRef.Name).To(Equal("test-keystone"))
	g.Expect(vpa.Spec.UpdatePolicy.UpdateMode).To(HaveValue(Equal(vpav1.UpdateModeOff)))
	g.Expect(vpa.Spec.ResourcePolicy.ContainerPolicies).To(HaveLen(1))
	g.Expect(vpa.Spec.ResourcePolicy.ContainerPolicies[0].ContainerName).To(Equal("*"))
	g.Expect(vpa.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(vpa.OwnerReferences).To(HaveLen(1))
	g.Expect(vpa.OwnerReferences[0].Name).To(Equal("test-keystone"))
	g.Eventually(func() string { return vpaReadyReason(t, ctx, c, key) },
		eventuallyTimeout, pollInterval).Should(Equal("VPAReady"))

	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, updated)).To(Succeed())
	updated.Spec.Deployment.VerticalAutoscaling = nil
	g.Expect(c.Update(ctx, updated)).To(Succeed())

	g.Eventually(func() bool {
		return apierrors.IsNotFound(c.Get(ctx, vpaKey, &vpav1.VerticalPodAutoscaler{}))
	}, eventuallyTimeout, pollInterval).Should(BeTrue(), "the VPA should be deleted once the opt-in is removed")
	g.Eventually(func() string { return vpaReadyReason(t, ctx, c, key) },
		eventuallyTimeout, pollInterval).Should(Equal("VPANotRequired"))
}

// An opt-in with InPlaceOrRecreate reaches the VPA. The fake VPA CRD is
// upstream's 1.8.0 schema, so the apply proves that schema admits what the
// operator renders for the mode.
func TestIntegration_VPA_InPlaceOrRecreateReachesTheVPA(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-vpa-inplace-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	ks.Spec.Deployment.VerticalAutoscaling = &keystonev1alpha1.VerticalAutoscalingSpec{UpdateMode: "InPlaceOrRecreate"}
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	vpaKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}
	vpa := &vpav1.VerticalPodAutoscaler{}
	g.Expect(c.Get(ctx, vpaKey, vpa)).To(Succeed(), "VerticalPodAutoscaler test-keystone should exist")
	g.Expect(vpa.Spec.TargetRef.Name).To(Equal("test-keystone"))
	g.Expect(vpa.Spec.UpdatePolicy.UpdateMode).To(HaveValue(Equal(vpav1.UpdateModeInPlaceOrRecreate)))
	g.Expect(vpa.Spec.UpdatePolicy.MinReplicas).To(BeNil())
	g.Eventually(func() string { return vpaReadyReason(t, ctx, c, key) },
		eventuallyTimeout, pollInterval).Should(Equal("VPAReady"))
}

// The recommender rewrites status.recommendation about once a minute, so a
// status write to the owned VPA must not wake the Keystone, while a spec drift
// must, and the next pass reverts it.
func TestIntegration_VPA_StatusPatchDoesNotWakeTheStep(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	// With the re-probe off, nothing requeues the Ready CR, so the VPA samples
	// below count only the passes a VPA event starts.
	c, ctx, _ := setupEnvTestWithController(t, func(r *KeystoneReconciler) { r.healthProbeCache.NoReprobe = true })

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-vpa-status-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	ks.Spec.Deployment.VerticalAutoscaling = &keystonev1alpha1.VerticalAutoscalingSpec{UpdateMode: "Off"}
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	vpaKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}
	g.Eventually(func() error { return c.Get(ctx, vpaKey, &vpav1.VerticalPodAutoscaler{}) },
		eventuallyTimeout, pollInterval).Should(Succeed())

	samples := func() uint64 {
		return histogramSampleCount(t, "keystone_operator_reconcile_duration_seconds",
			map[string]string{"sub_reconciler": "VPA"})
	}
	// Wait until the Keystone is quiet, so the window below measures the status
	// patch and nothing the bring-up still had in flight.
	var baseline uint64
	g.Eventually(func() bool {
		before := samples()
		time.Sleep(3 * time.Second)
		baseline = samples()
		return before == baseline
	}, eventuallyTimeout, pollInterval).Should(BeTrue(), "the Keystone should settle after Ready=True")

	vpa := &vpav1.VerticalPodAutoscaler{}
	g.Expect(c.Get(ctx, vpaKey, vpa)).To(Succeed())
	vpa.Status.Recommendation = &vpav1.RecommendedPodResources{
		ContainerRecommendations: []vpav1.RecommendedContainerResources{{
			ContainerName: "keystone",
			Target:        corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("300Mi")},
		}},
	}
	g.Expect(c.Status().Update(ctx, vpa)).To(Succeed())
	g.Consistently(samples, 5*time.Second, pollInterval).Should(Equal(baseline),
		"a status-only write to the VPA must not wake the VPA sub-reconciler")

	g.Expect(c.Get(ctx, vpaKey, vpa)).To(Succeed())
	vpa.Spec.UpdatePolicy.UpdateMode = ptr.To(vpav1.UpdateModeInitial)
	g.Expect(c.Update(ctx, vpa)).To(Succeed())
	g.Eventually(samples, eventuallyTimeout, pollInterval).Should(BeNumerically(">", baseline),
		"a spec change of the VPA must wake the VPA sub-reconciler")
	g.Eventually(func() vpav1.UpdateMode {
		got := &vpav1.VerticalPodAutoscaler{}
		if err := c.Get(ctx, vpaKey, got); err != nil || got.Spec.UpdatePolicy == nil {
			return ""
		}
		return ptr.Deref(got.Spec.UpdatePolicy.UpdateMode, "")
	}, eventuallyTimeout, pollInterval).Should(Equal(vpav1.UpdateModeOff), "the next pass reverts the drift")
}

// A Ready Keystone whose API stops answering turns KeystoneAPIReady and Ready
// False although no object changes, and True again once the API answers.
func TestIntegration_WedgedAPIDetectedWithoutEvent(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	doer := commontestutil.NewSwitchableDoer(http.StatusOK)
	c, ctx, _ := setupEnvTestWithController(t, func(r *KeystoneReconciler) { r.HTTPClient = doer })

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-wedged-api-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)
	key := client.ObjectKeyFromObject(ks)

	commontestutil.ExpectReprobeTracksAPI(t, doer, func(g Gomega) []metav1.Condition {
		var got keystonev1alpha1.Keystone
		g.Expect(c.Get(ctx, key, &got)).To(Succeed())
		return got.Status.Conditions
	}, conditionTypeKeystoneAPIReady, pollInterval)
}

// --- Task/4.1: Fresh deployment — InstalledRelease tracking ---

func TestIntegration_FreshDeployment_InstalledReleaseTracking(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-fresh-deploy-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Create brownfield Keystone CR with tag "2026.1".
	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	// Drive the full reconciliation to Ready=True.
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Fetch the final state.
	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, updated)).To(Succeed())

	// Verify status.installedRelease is set to spec.image.tag.
	g.Expect(updated.Status.InstalledRelease).To(Equal("2026.1"),
		"installedRelease should equal spec.image.tag after fresh deployment")

	// Verify no upgrade was triggered.
	g.Expect(string(updated.Status.UpgradePhase)).To(Equal(""),
		"upgradePhase should be empty for fresh deployment")
	g.Expect(updated.Status.TargetRelease).To(Equal(""),
		"targetRelease should be empty for fresh deployment")

	// Verify the db-sync Job used standard db_sync command without upgrade flags.
	dbSyncJob := &batchv1.Job{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-db-sync"}, dbSyncJob)).
		To(Succeed(), "standard db-sync Job should exist")
	container := dbSyncJob.Spec.Template.Spec.Containers[0]
	g.Expect(container.Command).To(Equal([]string{"/bin/sh", "-eu", "-c", dbSyncScript}),
		"db-sync command should run the reset pre-step, then db_sync without --expand/--migrate/--contract")
	g.Expect(container.Image).To(Equal(
		fmt.Sprintf("%s:%s", ks.Spec.Image.Repository, ks.Spec.Image.Tag),
	),
		"db-sync Job image should match spec.image.tag")

	// Verify no upgrade Jobs were created.
	for _, phase := range []string{"expand", "migrate", "contract"} {
		j := &batchv1.Job{}
		err := c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("test-keystone-db-%s", phase)}, j)
		g.Expect(err).To(HaveOccurred(),
			fmt.Sprintf("upgrade Job %s should not exist for fresh deployment", phase))
	}

	// Verify no regression: Ready=True with AllReady reason.
	readyCond := meta.FindStatusCondition(updated.Status.Conditions, "Ready")
	g.Expect(readyCond).NotTo(BeNil(), "Ready condition should exist")
	g.Expect(readyCond.Status).To(Equal(metav1.ConditionTrue), "Ready should be True")
	g.Expect(readyCond.Reason).To(Equal("AllReady"))
}

// --- Task/4.2: Full expand-migrate-contract upgrade cycle (through) ---

func TestIntegration_UpgradeCycle_ExpandMigrateContract(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-upgrade-cycle-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Create brownfield Keystone with initial release "2026.1".
	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	ks.Spec.Image.Tag = "2026.1"
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	// Drive initial deployment to Ready=True.
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Verify initial installedRelease.
	initial := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, initial)).To(Succeed())
	g.Expect(initial.Status.InstalledRelease).To(Equal("2026.1"),
		"installedRelease should be 2026.1 after initial deployment")

	expectedNewImage := fmt.Sprintf("%s:2026.2", ks.Spec.Image.Repository)

	// Capture the completed bootstrap Job from the initial release. A pure image
	// change must NOT re-run the bootstrap Job identity bootstrap is
	// one-time and gated on the admin-password digest, so it stays put across a
	// release upgrade while the migration Jobs (db-sync / schema-check /
	// expand / migrate / contract) re-run with the new image.
	oldImage := fmt.Sprintf("%s:2026.1", ks.Spec.Image.Repository)
	bootstrapKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-bootstrap", ks.Name)}
	preUpgradeBootstrap := &batchv1.Job{}
	g.Expect(c.Get(ctx, bootstrapKey, preUpgradeBootstrap)).To(Succeed())
	g.Expect(preUpgradeBootstrap.Spec.Template.Spec.Containers[0].Image).To(Equal(oldImage),
		"pre-upgrade bootstrap Job should carry the initial image")
	preUpgradeBootstrapUID := preUpgradeBootstrap.UID

	// --- Trigger upgrade: update image tag to 2026.2 ---
	current := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, current)).To(Succeed())
	current.Spec.Image.Tag = "2026.2"
	g.Expect(c.Update(ctx, current)).To(Succeed())

	// Phase 1: Expanding — expand Job with NEW image.
	g.Eventually(func() keystonev1alpha1.UpgradePhase {
		ks := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, ks); err != nil {
			return ""
		}
		return ks.Status.UpgradePhase
	}, eventuallyTimeout, pollInterval).Should(Equal(keystonev1alpha1.UpgradePhaseExpanding),
		"upgradePhase should transition to Expanding")

	// Verify targetRelease is set.
	ksState := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, ksState)).To(Succeed())
	g.Expect(ksState.Status.TargetRelease).To(Equal("2026.2"))

	expandKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-db-expand"}
	g.Eventually(func() error {
		return c.Get(ctx, expandKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "expand Job should appear")

	expandJob := &batchv1.Job{}
	g.Expect(c.Get(ctx, expandKey, expandJob)).To(Succeed())
	g.Expect(expandJob.Spec.Template.Spec.Containers[0].Image).To(Equal(expectedNewImage),
		"expand Job should use NEW image (target release)")
	g.Expect(expandJob.Spec.Template.Spec.Containers[0].Command).To(Equal([]string{
		"keystone-manage", "--config-dir=/etc/keystone/keystone.conf.d/", "db_sync", "--expand",
	}), "expand Job should use --expand flag")

	g.Expect(simulators.SimulateJobComplete(ctx, c, expandKey)).To(Succeed(), "simulate expand Job completion")

	// Phase 2: Migrating — migrate Job with NEW image.
	g.Eventually(func() keystonev1alpha1.UpgradePhase {
		ks := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, ks); err != nil {
			return ""
		}
		return ks.Status.UpgradePhase
	}, eventuallyTimeout, pollInterval).Should(Equal(keystonev1alpha1.UpgradePhaseMigrating),
		"upgradePhase should transition to Migrating")

	migrateKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-db-migrate"}
	g.Eventually(func() error {
		return c.Get(ctx, migrateKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "migrate Job should appear")

	migrateJob := &batchv1.Job{}
	g.Expect(c.Get(ctx, migrateKey, migrateJob)).To(Succeed())
	g.Expect(migrateJob.Spec.Template.Spec.Containers[0].Image).To(Equal(expectedNewImage),
		"migrate Job should use NEW image (target release)")
	g.Expect(migrateJob.Spec.Template.Spec.Containers[0].Command).To(Equal([]string{
		"keystone-manage", "--config-dir=/etc/keystone/keystone.conf.d/", "db_sync", "--migrate",
	}), "migrate Job should use --migrate flag")

	g.Expect(simulators.SimulateJobComplete(ctx, c, migrateKey)).To(Succeed(), "simulate migrate Job completion")

	// Phase 3: RollingUpdate — Deployment updated with NEW image.
	g.Eventually(func() keystonev1alpha1.UpgradePhase {
		ks := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, ks); err != nil {
			return ""
		}
		return ks.Status.UpgradePhase
	}, eventuallyTimeout, pollInterval).Should(Equal(keystonev1alpha1.UpgradePhaseRollingUpdate),
		"upgradePhase should transition to RollingUpdate")

	// Wait for Deployment to be updated with new image.
	deployKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	g.Eventually(func() string {
		d := &appsv1.Deployment{}
		if err := c.Get(ctx, deployKey, d); err != nil {
			return ""
		}
		if len(d.Spec.Template.Spec.Containers) == 0 {
			return ""
		}
		return d.Spec.Template.Spec.Containers[0].Image
	}, eventuallyTimeout, pollInterval).Should(Equal(expectedNewImage),
		"Deployment should be updated with new image during RollingUpdate")

	// Simulate Deployment rollout completion.
	deploy := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, deployKey, deploy)).To(Succeed())
	g.Expect(simulators.SimulateDeploymentReady(ctx, c, deployKey, ptr.Deref(deploy.Spec.Replicas, 1))).
		To(Succeed(), "simulate Deployment rollout with new image")

	// Phase 4: Contracting — contract Job with NEW image.
	g.Eventually(func() keystonev1alpha1.UpgradePhase {
		ks := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, ks); err != nil {
			return ""
		}
		return ks.Status.UpgradePhase
	}, eventuallyTimeout, pollInterval).Should(Equal(keystonev1alpha1.UpgradePhaseContracting),
		"upgradePhase should transition to Contracting")

	contractKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-db-contract"}
	g.Eventually(func() error {
		return c.Get(ctx, contractKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "contract Job should appear")

	contractJob := &batchv1.Job{}
	g.Expect(c.Get(ctx, contractKey, contractJob)).To(Succeed())
	g.Expect(contractJob.Spec.Template.Spec.Containers[0].Image).To(Equal(expectedNewImage),
		"contract Job should use NEW image")
	g.Expect(contractJob.Spec.Template.Spec.Containers[0].Command).To(Equal([]string{
		"keystone-manage", "--config-dir=/etc/keystone/keystone.conf.d/", "db_sync", "--contract",
	}), "contract Job should use --contract flag")

	g.Expect(simulators.SimulateJobComplete(ctx, c, contractKey)).To(Succeed(), "simulate contract Job completion")

	// Verify upgrade completion: installedRelease updated, phase/target cleared.
	g.Eventually(func() string {
		ks := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, ks); err != nil {
			return ""
		}
		return ks.Status.InstalledRelease
	}, eventuallyTimeout, pollInterval).Should(Equal("2026.2"),
		"installedRelease should be updated to 2026.2 after upgrade")

	postUpgrade := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, postUpgrade)).To(Succeed())
	g.Expect(postUpgrade.Status.TargetRelease).To(Equal(""),
		"targetRelease should be cleared after upgrade completes")
	g.Expect(string(postUpgrade.Status.UpgradePhase)).To(Equal(""),
		"upgradePhase should be cleared after upgrade completes")

	// Post-upgrade: the operator re-runs db_sync and bootstrap with the new image
	// because the PodSpec hash changed. Drive the remaining reconciliation.
	dbSyncKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-db-sync", ks.Name)}
	g.Eventually(func() bool {
		j := &batchv1.Job{}
		if err := c.Get(ctx, dbSyncKey, j); err != nil {
			return false
		}
		if len(j.Spec.Template.Spec.Containers) == 0 {
			return false
		}
		return j.Spec.Template.Spec.Containers[0].Image == expectedNewImage
	}, eventuallyTimeout, pollInterval).Should(BeTrue(), "db-sync Job should be re-created with new image")
	g.Expect(simulators.SimulateJobComplete(ctx, c, dbSyncKey)).To(Succeed(), "simulate post-upgrade db-sync completion")

	// Wait for schema-check Job re-created with new image.
	schemaCheckKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-schema-check", ks.Name)}
	g.Eventually(func() bool {
		j := &batchv1.Job{}
		if err := c.Get(ctx, schemaCheckKey, j); err != nil {
			return false
		}
		if len(j.Spec.Template.Spec.Containers) == 0 {
			return false
		}
		return j.Spec.Template.Spec.Containers[0].Image == expectedNewImage
	}, eventuallyTimeout, pollInterval).Should(BeTrue(), "schema-check Job should be re-created with new image")
	g.Expect(simulators.SimulateJobComplete(ctx, c, schemaCheckKey)).To(Succeed(), "simulate schema-check Job completion")

	waitForCondition(t, ctx, c, key, "DatabaseReady", metav1.ConditionTrue, eventuallyTimeout)

	// the bootstrap Job is NOT re-created on a pure image change — its
	// re-run is gated on the admin-password digest only, so the completed
	// bootstrap Job from the initial release stays in place and BootstrapReady
	// remains True. Re-running keystone-manage bootstrap across a cross-release
	// DB migration would otherwise fail on the migrated admin user.

	// Verify the system returns to Ready=True after the full upgrade cycle.
	waitForCondition(t, ctx, c, key, "Ready", metav1.ConditionTrue, eventuallyTimeout)

	// The retained bootstrap Job must be the same object (unchanged UID) carrying
	// the original image — proof the upgrade did not re-run it.
	postUpgradeBootstrap := &batchv1.Job{}
	g.Expect(c.Get(ctx, bootstrapKey, postUpgradeBootstrap)).To(Succeed())
	g.Expect(postUpgradeBootstrap.UID).To(Equal(preUpgradeBootstrapUID),
		"bootstrap Job must be retained across an image-only upgrade, not re-created")
	g.Expect(postUpgradeBootstrap.Spec.Template.Spec.Containers[0].Image).To(Equal(oldImage),
		"retained bootstrap Job must keep the original image")

	final := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, final)).To(Succeed())
	g.Expect(final.Status.InstalledRelease).To(Equal("2026.2"))
	g.Expect(final.Status.Endpoint).To(Equal(
		fmt.Sprintf("http://test-keystone.%s.svc.cluster.local:5000/v3", ns.Name),
	),
		"endpoint should still be set after upgrade")
}

// TestIntegration_UpgradeCycle_TagAndDigest drives a Keystone whose spec.image
// pins a digest beside its tag through a release upgrade on a real API server.
// The CRD admits both fields, the tag names the release, so the bump runs the
// expand, migrate and contract phases, and every phase Job and the Deployment
// run the new digest rather than the tag. No Chainsaw suite covers this: a kind
// node does not start an image it loaded by "repository@sha256:..." reference.
func TestIntegration_UpgradeCycle_TagAndDigest(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-upgrade-digest-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	const (
		oldDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		newDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)
	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	ks.Spec.Image.Tag = "2026.1"
	ks.Spec.Image.Digest = oldDigest
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	oldImage := ks.Spec.Image.Repository + "@" + oldDigest
	newImage := ks.Spec.Image.Repository + "@" + newDigest

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	initial := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, initial)).To(Succeed())
	g.Expect(initial.Status.InstalledRelease).To(Equal("2026.1"))
	g.Expect(initial.Status.InstalledImage).To(Equal(oldImage))

	// Move tag and digest to the next release in one update.
	initial.Spec.Image.Tag = "2026.2"
	initial.Spec.Image.Digest = newDigest
	g.Expect(c.Update(ctx, initial)).To(Succeed())

	waitForPhase := func(phase keystonev1alpha1.UpgradePhase) {
		t.Helper()
		g.Eventually(func() keystonev1alpha1.UpgradePhase {
			current := &keystonev1alpha1.Keystone{}
			if err := c.Get(ctx, key, current); err != nil {
				return ""
			}
			return current.Status.UpgradePhase
		}, eventuallyTimeout, pollInterval).Should(Equal(phase), "upgradePhase should reach %s", phase)
	}
	completePhaseJob := func(suffix string) {
		t.Helper()
		jobKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name + "-" + suffix}
		g.Eventually(func() string {
			j := &batchv1.Job{}
			if err := c.Get(ctx, jobKey, j); err != nil || len(j.Spec.Template.Spec.Containers) == 0 {
				return ""
			}
			return j.Spec.Template.Spec.Containers[0].Image
		}, eventuallyTimeout, pollInterval).Should(Equal(newImage), "%s Job should run the new digest", suffix)
		g.Expect(simulators.SimulateJobComplete(ctx, c, jobKey)).To(Succeed(), "simulate %s Job completion", suffix)
	}

	waitForPhase(keystonev1alpha1.UpgradePhaseExpanding)
	completePhaseJob("db-expand")
	waitForPhase(keystonev1alpha1.UpgradePhaseMigrating)
	completePhaseJob("db-migrate")
	waitForPhase(keystonev1alpha1.UpgradePhaseRollingUpdate)

	deployKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	g.Eventually(func() string {
		d := &appsv1.Deployment{}
		if err := c.Get(ctx, deployKey, d); err != nil || len(d.Spec.Template.Spec.Containers) == 0 {
			return ""
		}
		return d.Spec.Template.Spec.Containers[0].Image
	}, eventuallyTimeout, pollInterval).Should(Equal(newImage), "Deployment should run the new digest")
	deploy := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, deployKey, deploy)).To(Succeed())
	g.Expect(simulators.SimulateDeploymentReady(ctx, c, deployKey, ptr.Deref(deploy.Spec.Replicas, 1))).
		To(Succeed(), "simulate Deployment rollout with the new digest")

	waitForPhase(keystonev1alpha1.UpgradePhaseContracting)
	completePhaseJob("db-contract")

	g.Eventually(func() string {
		current := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, current); err != nil {
			return ""
		}
		return current.Status.InstalledRelease
	}, eventuallyTimeout, pollInterval).Should(Equal("2026.2"), "installedRelease should move to 2026.2")

	upgraded := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, upgraded)).To(Succeed())
	g.Expect(upgraded.Status.InstalledImage).To(Equal(newImage))
	g.Expect(upgraded.Status.UpgradePhase).To(BeEmpty())
	g.Expect(upgraded.Status.TargetRelease).To(BeEmpty())

	// The steady-state db-sync and schema-check Jobs re-run on the new digest.
	completePhaseJob("db-sync")
	completePhaseJob("schema-check")
	waitForCondition(t, ctx, c, key, "DatabaseReady", metav1.ConditionTrue, eventuallyTimeout)
	waitForCondition(t, ctx, c, key, "Ready", metav1.ConditionTrue, eventuallyTimeout)

	final := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, final)).To(Succeed())
	g.Expect(final.Status.InstalledRelease).To(Equal("2026.2"))
	g.Expect(final.Status.InstalledImage).To(Equal(newImage))
}

// --- Task/4.1: Trust flush CronJob lifecycle integration tests ---

// integrationBrownfieldKeystoneWithTrustFlush returns a valid Keystone CR with trustFlush
// configured for integration tests.
func integrationBrownfieldKeystoneWithTrustFlush(name, namespace, schedule string) *keystonev1alpha1.Keystone {
	ks := integrationBrownfieldKeystone(name, namespace)
	ks.Spec.TrustFlush = &keystonev1alpha1.TrustFlushSpec{
		Schedule: schedule,
	}
	return ks
}

func TestIntegration_TrustFlush_CronJobCreated(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-trustflush-create-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Create Keystone CR with trustFlush configured.
	ks := integrationBrownfieldKeystoneWithTrustFlush("test-keystone", ns.Name, "30 2 * * 0")
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Wait for the trust-flush CronJob to appear.
	cronJobKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-trust-flush"}
	cronJob := &batchv1.CronJob{}
	g.Eventually(func() error {
		return c.Get(ctx, cronJobKey, cronJob)
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "CronJob test-keystone-trust-flush should appear")

	// Verify schedule matches spec.trustFlush.schedule.
	g.Expect(cronJob.Spec.Schedule).To(Equal("30 2 * * 0"),
		"CronJob schedule should match spec.trustFlush.schedule")

	// Verify suspend defaults to false.
	g.Expect(cronJob.Spec.Suspend).NotTo(BeNil())
	g.Expect(*cronJob.Spec.Suspend).To(BeFalse(), "CronJob should not be suspended by default")

	// Verify container image matches spec.image.
	podSpec := cronJob.Spec.JobTemplate.Spec.Template.Spec
	expectedImage := fmt.Sprintf("%s:%s", ks.Spec.Image.Repository, ks.Spec.Image.Tag)
	g.Expect(podSpec.Containers).To(HaveLen(1))
	container := podSpec.Containers[0]
	g.Expect(container.Name).To(Equal("trust-flush"))
	g.Expect(container.Image).To(Equal(expectedImage))

	// Verify command includes keystone-manage trust_flush with --config-dir.
	g.Expect(container.Command).To(Equal([]string{
		"keystone-manage", "--config-dir=/etc/keystone/keystone.conf.d/", "trust_flush",
	}))

	// Verify volume mounts.
	g.Expect(container.VolumeMounts).To(HaveLen(3))
	mountMap := map[string]corev1.VolumeMount{}
	for _, vm := range container.VolumeMounts {
		mountMap[vm.Name] = vm
	}
	g.Expect(mountMap["config"].MountPath).To(Equal("/etc/keystone/keystone.conf.d/"))
	g.Expect(mountMap["config"].ReadOnly).To(BeTrue())
	g.Expect(mountMap["fernet-keys"].MountPath).To(Equal("/etc/keystone/fernet-keys"))
	g.Expect(mountMap["fernet-keys"].ReadOnly).To(BeTrue())
	g.Expect(mountMap["credential-keys"].MountPath).To(Equal("/etc/keystone/credential-keys"))
	g.Expect(mountMap["credential-keys"].ReadOnly).To(BeTrue())

	// Verify volumes reference correct ConfigMap and Secrets.
	volMap := map[string]corev1.Volume{}
	for _, v := range podSpec.Volumes {
		volMap[v.Name] = v
	}
	g.Expect(volMap).To(HaveLen(3))
	g.Expect(volMap["config"].ConfigMap).NotTo(BeNil())
	g.Expect(volMap["fernet-keys"].Secret).NotTo(BeNil())
	g.Expect(volMap["fernet-keys"].Secret.SecretName).To(Equal("test-keystone-fernet-keys"))
	g.Expect(volMap["credential-keys"].Secret).NotTo(BeNil())
	g.Expect(volMap["credential-keys"].Secret.SecretName).To(Equal("test-keystone-credential-keys"))

	// Verify RestartPolicy.
	g.Expect(podSpec.RestartPolicy).To(Equal(corev1.RestartPolicyOnFailure))

	// Verify commonLabels on CronJob.
	g.Expect(cronJob.Labels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(cronJob.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))

	// Verify ownerReference points to the Keystone CR.
	g.Expect(cronJob.OwnerReferences).To(HaveLen(1))
	g.Expect(cronJob.OwnerReferences[0].Name).To(Equal("test-keystone"))

	// Verify TrustFlushReady=True.
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	cond := waitForCondition(t, ctx, c, key, "TrustFlushReady", metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal("TrustFlushReady"))
	g.Expect(cond.Message).To(Equal("Trust flush CronJob is configured"))
}

func TestIntegration_TrustFlush_SuspendTruePreservesCronJob(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-trustflush-suspend-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Create Keystone CR with trustFlush configured.
	ks := integrationBrownfieldKeystoneWithTrustFlush("test-keystone", ns.Name, keystonev1alpha1.DefaultTrustFlushSchedule)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Verify CronJob exists before suspend.
	cronJobKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-trust-flush"}
	g.Eventually(func() error {
		return c.Get(ctx, cronJobKey, &batchv1.CronJob{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "CronJob should exist before suspend")

	// Pause the CronJob by setting spec.trustFlush.suspend=true. The CronJob
	// must be preserved (not deleted) — Suspend is the operator-supported way
	// to pause trust flushing without losing the resource.
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, updated)).To(Succeed())
	updated.Spec.TrustFlush.Suspend = true
	g.Expect(c.Update(ctx, updated)).To(Succeed())

	// Wait for the CronJob's *spec.Suspend to become true; the CronJob must
	// remain present AND the schedule must remain unchanged — pausing must not
	// alter cadence.
	cj := &batchv1.CronJob{}
	g.Eventually(func() bool {
		if err := c.Get(ctx, cronJobKey, cj); err != nil {
			return false
		}
		return cj.Spec.Suspend != nil && *cj.Spec.Suspend
	}, eventuallyTimeout, pollInterval).Should(BeTrue(),
		"CronJob *spec.Suspend should become true and the CronJob must be preserved (not deleted)")
	g.Expect(cj.Spec.Schedule).To(Equal(keystonev1alpha1.DefaultTrustFlushSchedule),
		"toggling spec.trustFlush.suspend must not change spec.trustFlush.schedule")

	// Verify TrustFlushReady=True with reason TrustFlushReady — the same
	// reason string as the condition type, matching the convention in
	// reconcile_trustflush.go.
	g.Eventually(func() string {
		ksState := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, ksState); err != nil {
			return ""
		}
		cond := meta.FindStatusCondition(ksState.Status.Conditions, "TrustFlushReady")
		if cond == nil {
			return ""
		}
		return cond.Reason
	}, eventuallyTimeout, pollInterval).Should(Equal("TrustFlushReady"),
		"TrustFlushReady reason should be TrustFlushReady when CronJob is suspended (still configured, just paused)")
}

// TestIntegration_TrustFlush_OmittedFieldMaterializedAndCronJobCreated verifies
// the new default behaviour: when a user omits
// spec.trustFlush, the defaulting webhook materializes
// &TrustFlushSpec{Schedule: DefaultTrustFlushSchedule, Suspend: false} on
// admission, the reconciler creates the trust-flush CronJob, and the
// TrustFlushReady condition reports the configured posture.
func TestIntegration_TrustFlush_OmittedFieldMaterializedAndCronJobCreated(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-trustflush-default-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Create Keystone CR without trustFlush (nil); the defaulting webhook
	// registered in setupEnvTestWithController materializes spec.trustFlush
	// on admission.
	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Re-fetch the CR and assert the webhook defaulted spec.trustFlush to
	// the documented hourly schedule with Suspend=false.
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	ksState := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, ksState)).To(Succeed())
	g.Expect(ksState.Spec.TrustFlush).NotTo(BeNil(),
		"defaulting webhook must materialize spec.trustFlush when omitted")
	g.Expect(ksState.Spec.TrustFlush.Schedule).To(Equal(keystonev1alpha1.DefaultTrustFlushSchedule),
		"defaulting webhook must populate spec.trustFlush.schedule with the hourly default")
	g.Expect(ksState.Spec.TrustFlush.Suspend).To(BeFalse(),
		"defaulting webhook must populate spec.trustFlush.suspend=false by default")

	// Assert the trust-flush CronJob EXISTS — the new default contract is
	// "trust flushing on by default".
	cronJobKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-trust-flush"}
	g.Eventually(func() error {
		return c.Get(ctx, cronJobKey, &batchv1.CronJob{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"trust-flush CronJob should exist when spec.trustFlush is defaulted by the webhook")

	// Assert TrustFlushReady=True with Reason=TrustFlushReady.
	cond := waitForCondition(t, ctx, c, key, "TrustFlushReady", metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal("TrustFlushReady"),
		"TrustFlushReady reason should be TrustFlushReady when the webhook defaults spec.trustFlush")
}

// TestIntegration_TrustFlush_PatchToNullReDefaultsAndPreservesCronJob verifies
// that patching spec.trustFlush back to JSON null re-runs the defaulting
// webhook on update (re-materializing the populated TrustFlushSpec) and that
// the existing CronJob is preserved (same UID, not delete-and-recreated)
// because the reconciler's EnsureCronJob path treats the same desired spec as
// a no-op.
func TestIntegration_TrustFlush_PatchToNullReDefaultsAndPreservesCronJob(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-trustflush-patch-null-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Create Keystone CR without trustFlush; the defaulting webhook
	// materializes spec.trustFlush on admission.
	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Capture the CronJob's UID for the post-patch identity check.
	cronJobKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-trust-flush"}
	originalCronJob := &batchv1.CronJob{}
	g.Eventually(func() error {
		return c.Get(ctx, cronJobKey, originalCronJob)
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"trust-flush CronJob should exist after initial reconciliation")
	originalUID := originalCronJob.UID
	g.Expect(originalUID).NotTo(BeEmpty(), "captured CronJob UID must be non-empty")

	// Patch spec.trustFlush back to literal JSON null via a JSON merge patch.
	// MergePatchType honours `null` as "remove this field", which the
	// defaulting webhook then re-materializes on the update admission pass
	// RawPatch keeps the literal `null` on the wire —
	// using client.MergeFrom with an in-memory object would round-trip
	// through Go's omitempty and never emit the null sentinel.
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	target := &keystonev1alpha1.Keystone{
		ObjectMeta: metav1.ObjectMeta{Name: ks.Name, Namespace: ns.Name},
	}
	g.Expect(c.Patch(ctx, target, client.RawPatch(
		types.MergePatchType,
		[]byte(`{"spec":{"trustFlush":null}}`),
	))).To(Succeed(), "patching spec.trustFlush to null must succeed")

	// Re-fetch the CR and assert the webhook re-defaulted spec.trustFlush on
	// the update admission pass.
	g.Eventually(func() *keystonev1alpha1.TrustFlushSpec {
		ksState := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, ksState); err != nil {
			return nil
		}
		return ksState.Spec.TrustFlush
	}, eventuallyTimeout, pollInterval).ShouldNot(BeNil(),
		"defaulting webhook must re-materialize spec.trustFlush after a patch-to-null on update")

	ksAfter := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, ksAfter)).To(Succeed())
	g.Expect(ksAfter.Spec.TrustFlush).NotTo(BeNil())
	g.Expect(ksAfter.Spec.TrustFlush.Schedule).To(Equal(keystonev1alpha1.DefaultTrustFlushSchedule),
		"webhook must re-default spec.trustFlush.schedule to the hourly default after patch-to-null")

	// Assert the CronJob still exists AND its UID matches the original —
	// proving the reconciler did not delete-and-recreate it.
	g.Consistently(func() types.UID {
		cj := &batchv1.CronJob{}
		if err := c.Get(ctx, cronJobKey, cj); err != nil {
			return ""
		}
		return cj.UID
	}, 2*time.Second, pollInterval).Should(Equal(originalUID),
		"trust-flush CronJob must be preserved with the same UID across patch-to-null/re-default")
}

// TestIntegration_GracefulShutdownSpec verifies that the preStop lifecycle hook,
// terminationGracePeriodSeconds, and startup probe survive a full reconciliation
// cycle through the API server.
func TestIntegration_GracefulShutdownSpec(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-graceful-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Fetch the Deployment.
	deploy := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}, deploy)).
		To(Succeed(), "Deployment test-keystone should exist")

	// Verify terminationGracePeriodSeconds 30s gives 5s for
	// preStop sleep + 25s for uWSGI to drain in-flight requests.
	g.Expect(deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).NotTo(BeNil(),
		"terminationGracePeriodSeconds must be set")
	g.Expect(*deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(int64(30)))

	// Find the keystone container.
	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil(), "keystone container must exist")

	// Verify preStop lifecycle hook 5-second sleep before
	// SIGTERM gives kube-proxy time to propagate endpoint removal.
	g.Expect(container.Lifecycle).NotTo(BeNil(), "Lifecycle must be set")
	g.Expect(container.Lifecycle.PreStop).NotTo(BeNil(), "PreStop hook must be set")
	g.Expect(container.Lifecycle.PreStop.Exec).NotTo(BeNil(), "PreStop must use exec")
	g.Expect(container.Lifecycle.PreStop.Exec.Command).To(Equal([]string{"/bin/sh", "-c", "sleep 5"}))

	// Verify startup probe httpGet /v3 port 5000 with generous
	// failure threshold to survive slow cold starts.
	g.Expect(container.StartupProbe).NotTo(BeNil(), "StartupProbe must be set")
	g.Expect(container.StartupProbe.HTTPGet).NotTo(BeNil(), "StartupProbe must use httpGet")
	g.Expect(container.StartupProbe.HTTPGet.Path).To(Equal("/v3"))
	g.Expect(container.StartupProbe.HTTPGet.Port.IntValue()).To(Equal(5000))
	g.Expect(container.StartupProbe.FailureThreshold).To(Equal(int32(30)))
	g.Expect(container.StartupProbe.PeriodSeconds).To(Equal(int32(10)))

	// Verify readiness probe (SC-CHAOS-006): an exec probe that TCP-connects to
	// the database from the keystone Pod, so a keystone-side loss of database
	// connectivity depools the Pod (DeploymentReady=False) rather than going
	// unobserved. /v3 is served without the database and cannot detect this.
	g.Expect(container.ReadinessProbe).NotTo(BeNil(), "ReadinessProbe must be set")
	g.Expect(container.ReadinessProbe.Exec).NotTo(BeNil(), "ReadinessProbe must use exec")
	g.Expect(container.ReadinessProbe.HTTPGet).To(BeNil(), "ReadinessProbe must not use httpGet (/v3 ignores the DB)")
	g.Expect(container.ReadinessProbe.Exec.Command).To(HaveLen(3))
	g.Expect(container.ReadinessProbe.Exec.Command[0]).To(Equal("/bin/sh"))
	g.Expect(container.ReadinessProbe.Exec.Command[2]).To(ContainSubstring("OS_DATABASE__CONNECTION"))
	g.Expect(container.ReadinessProbe.Exec.Command[2]).To(ContainSubstring("create_connection"))

	// Liveness must stay independent of the database so a DB outage depools the
	// Pod without restarting uWSGI.
	g.Expect(container.LivenessProbe).NotTo(BeNil(), "LivenessProbe must be set")
	g.Expect(container.LivenessProbe.TCPSocket).NotTo(BeNil(), "LivenessProbe must use a plain TCP check")
}

// --- Task/3.1: PolicyValidation gating tests ---

// driveReconciliationToPolicyValidation drives external dependencies through
// reconciliation phases until the policy validation Job appears, without
// simulating its completion. The Keystone CR MUST have spec.policyOverrides
// set so reconcilePolicyValidation creates a validation Job.
func driveReconciliationToPolicyValidation(t testing.TB, ctx context.Context, c client.Client, ksName, ns string) {
	t.Helper()
	g := NewGomegaWithT(t)

	key := types.NamespacedName{Name: ksName, Namespace: ns}

	// Wait for SecretsReady=True (prerequisites already created).
	waitForCondition(t, ctx, c, key, "SecretsReady", metav1.ConditionTrue, eventuallyTimeout)

	// Wait for FernetKeysReady=True (reconciler creates fernet keys automatically).
	waitForCondition(t, ctx, c, key, "FernetKeysReady", metav1.ConditionTrue, eventuallyTimeout)

	// Wait for the db-sync Job to appear and simulate its completion.
	dbSyncKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-db-sync", ksName)}
	g.Eventually(func() error {
		return c.Get(ctx, dbSyncKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "db-sync Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, dbSyncKey)).To(Succeed(), "simulate db-sync Job completion")

	// Wait for the schema-check Job to appear and simulate its completion.
	schemaCheckKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-schema-check", ksName)}
	g.Eventually(func() error {
		return c.Get(ctx, schemaCheckKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "schema-check Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, schemaCheckKey)).To(Succeed(), "simulate schema-check Job completion")

	// Wait for DatabaseReady=True.
	waitForCondition(t, ctx, c, key, "DatabaseReady", metav1.ConditionTrue, eventuallyTimeout)

	// Wait for the policy validation Job to appear.
	valJobKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-policy-validation", ksName)}
	g.Eventually(func() error {
		return c.Get(ctx, valJobKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "policy-validation Job should appear")
}

// TestIntegration_PolicyValidation_GatesDeployment verifies that when
// spec.policyOverrides is set, the reconciler creates a validation Job BEFORE
// the Deployment and does not set DeploymentReady until the validation Job
// completes.
func TestIntegration_PolicyValidation_GatesDeployment(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-policyval-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Create a brownfield Keystone CR WITH inline policy overrides.
	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	ks.Spec.PolicyOverrides = &commonv1.PolicySpec{
		Rules: map[string]string{
			"identity:list_projects": "role:admin",
		},
	}
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	// Drive reconciliation through secrets, fernet, database, network policy
	// until the policy validation Job appears.
	driveReconciliationToPolicyValidation(t, ctx, c, ks.Name, ns.Name)

	// PolicyValidReady should be False with reason PolicyValidationInProgress
	// while the validation Job is running.
	pvCond := waitForCondition(t, ctx, c, key, conditionTypePolicyValidReady, metav1.ConditionFalse, eventuallyTimeout)
	g.Expect(pvCond.Reason).To(Equal(conditionReasonPolicyValidationInProgress),
		"PolicyValidReady reason should be PolicyValidationInProgress")

	// DeploymentReady should be absent (nil) — the Deployment must NOT be
	// created while policy validation is pending.
	g.Consistently(func(ig Gomega) {
		ksState := &keystonev1alpha1.Keystone{}
		ig.Expect(c.Get(ctx, key, ksState)).To(Succeed())
		ig.Expect(meta.FindStatusCondition(ksState.Status.Conditions, "DeploymentReady")).To(BeNil(),
			"DeploymentReady should be absent while policy validation is in progress")
	}, 2*time.Second, pollInterval).Should(Succeed())

	// Simulate the policy validation Job completion.
	valJobKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-policy-validation", ks.Name)}
	g.Expect(simulators.SimulateJobComplete(ctx, c, valJobKey)).To(Succeed(),
		"simulate policy-validation Job completion")

	// PolicyValidReady should transition to True with reason PolicyValidationPassed.
	pvCond = waitForCondition(t, ctx, c, key, conditionTypePolicyValidReady, metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(pvCond.Reason).To(Equal(conditionReasonPolicyValidationPassed),
		"PolicyValidReady reason should be PolicyValidationPassed")

	// After validation passes, the Deployment should appear. Simulate readiness.
	deployKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	deploy := &appsv1.Deployment{}
	g.Eventually(func() error {
		return c.Get(ctx, deployKey, deploy)
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "Deployment should appear after validation passes")
	g.Expect(simulators.SimulateDeploymentReady(ctx, c, deployKey, ptr.Deref(deploy.Spec.Replicas, 1))).
		To(Succeed(), "simulate Deployment ready")

	// Wait for DeploymentReady=True.
	waitForCondition(t, ctx, c, key, "DeploymentReady", metav1.ConditionTrue, eventuallyTimeout)

	// Continue through bootstrap to Ready=True to verify full lifecycle works.
	bootstrapKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-bootstrap", ks.Name)}
	g.Eventually(func() error {
		return c.Get(ctx, bootstrapKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "bootstrap Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, bootstrapKey)).To(Succeed(),
		"simulate bootstrap Job completion")

	waitForCondition(t, ctx, c, key, "BootstrapReady", metav1.ConditionTrue, eventuallyTimeout)
	waitForCondition(t, ctx, c, key, "Ready", metav1.ConditionTrue, eventuallyTimeout)
}

// TestIntegration_PolicyValidation_NotRequired verifies that when
// spec.policyOverrides is nil, PolicyValidReady is set to True with reason
// PolicyValidationNotRequired and no validation Job is created.
func TestIntegration_PolicyValidation_NotRequired(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-policyval-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Create a brownfield Keystone CR WITHOUT policy overrides (default).
	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	// Drive the full reconciliation to Ready=True.
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Verify PolicyValidReady=True with reason PolicyValidationNotRequired.
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	cond := waitForCondition(t, ctx, c, key, conditionTypePolicyValidReady, metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal(conditionReasonPolicyValidationNotRequired),
		"PolicyValidReady reason should be PolicyValidationNotRequired when policyOverrides is nil")

	// Verify no policy-validation Job exists.
	valJobKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-policy-validation", ks.Name)}
	g.Consistently(func() bool {
		err := c.Get(ctx, valJobKey, &batchv1.Job{})
		return err != nil
	}, 2*time.Second, pollInterval).Should(BeTrue(),
		"policy-validation Job should not exist when policyOverrides is nil")
}

// --- Task/4.2: HTTPRoute sub-reconciler lifecycle tests ---

// testGatewayParentName is the synthetic Gateway that integration HTTPRoutes
// attach to. The real Gateway resource is not installed in envtest; only the
// HTTPRoute is observed, so a name is sufficient.
const testGatewayParentName = "openstack-gateway"

// driveReconciliationToDeployment drives the reconciler through the secrets,
// fernet, database, and deployment phases until DeploymentReady=True. This
// leaves the controller positioned to run reconcileHTTPRoute on its next
// reconcile iteration.
func driveReconciliationToDeployment(t testing.TB, ctx context.Context, c client.Client, ksName, ns string) {
	t.Helper()
	g := NewGomegaWithT(t)

	key := types.NamespacedName{Name: ksName, Namespace: ns}

	waitForCondition(t, ctx, c, key, "SecretsReady", metav1.ConditionTrue, eventuallyTimeout)
	waitForCondition(t, ctx, c, key, "FernetKeysReady", metav1.ConditionTrue, eventuallyTimeout)

	dbSyncKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-db-sync", ksName)}
	g.Eventually(func() error {
		return c.Get(ctx, dbSyncKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "db-sync Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, dbSyncKey)).To(Succeed(), "simulate db-sync Job completion")

	schemaCheckKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-schema-check", ksName)}
	g.Eventually(func() error {
		return c.Get(ctx, schemaCheckKey, &batchv1.Job{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "schema-check Job should appear")
	g.Expect(simulators.SimulateJobComplete(ctx, c, schemaCheckKey)).To(Succeed(), "simulate schema-check Job completion")

	waitForCondition(t, ctx, c, key, "DatabaseReady", metav1.ConditionTrue, eventuallyTimeout)

	deployKey := client.ObjectKey{Namespace: ns, Name: ksName}
	deploy := &appsv1.Deployment{}
	g.Eventually(func() error {
		return c.Get(ctx, deployKey, deploy)
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "Deployment should appear")
	g.Expect(simulators.SimulateDeploymentReady(ctx, c, deployKey, ptr.Deref(deploy.Spec.Replicas, 1))).
		To(Succeed(), "simulate Deployment ready")

	waitForCondition(t, ctx, c, key, "DeploymentReady", metav1.ConditionTrue, eventuallyTimeout)
}

// integrationKeystoneWithGateway returns a brownfield Keystone CR configured
// with spec.gateway pointing at testGatewayParentName and the given hostname
func integrationKeystoneWithGateway(name, namespace, hostname string) *keystonev1alpha1.Keystone {
	ks := integrationBrownfieldKeystone(name, namespace)
	ks.Spec.Gateway = &keystonev1alpha1.GatewaySpec{
		ParentRef: keystonev1alpha1.GatewayParentRefSpec{Name: testGatewayParentName},
		Hostname:  hostname,
	}
	return ks
}

// simulateHTTPRouteAccepted writes an Accepted=True condition onto the
// HTTPRoute's status.parents list, emulating the Gateway controller that would
// otherwise produce this transition. It is required for isHTTPRouteAccepted to
// return true in envtest, where no Gateway controller is running
func simulateHTTPRouteAccepted(t testing.TB, ctx context.Context, c client.Client, key client.ObjectKey) {
	t.Helper()
	g := NewGomegaWithT(t)

	route := &gatewayv1.HTTPRoute{}
	g.Expect(c.Get(ctx, key, route)).To(Succeed(), "get HTTPRoute to simulate acceptance")
	g.Expect(route.Spec.ParentRefs).NotTo(BeEmpty(), "HTTPRoute must have at least one parentRef")

	route.Status = gatewayv1.HTTPRouteStatus{
		RouteStatus: gatewayv1.RouteStatus{
			Parents: []gatewayv1.RouteParentStatus{
				{
					ParentRef:      route.Spec.ParentRefs[0],
					ControllerName: gatewayv1.GatewayController("envtest.c5c3.io/fake-gateway-controller"),
					Conditions: []metav1.Condition{
						{
							Type:               string(gatewayv1.RouteConditionAccepted),
							Status:             metav1.ConditionTrue,
							Reason:             "Accepted",
							Message:            "simulated Accepted=True for envtest",
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			},
		},
	}
	g.Expect(c.Status().Update(ctx, route)).To(Succeed(), "update HTTPRoute status with simulated acceptance")
}

// TestIntegration_HTTPRoute_PreservesThirdPartyAnnotation verifies the
// Server-Side Apply merge strategy of ensureHTTPRoute against a real API
// server: an annotation added by another field manager (e.g. a mesh controller)
// survives the operator dropping its own annotation, because the operator's
// field manager only owns the keys it sets. This is the cross-manager guarantee
// the fake client's deduced converter cannot simulate (it treats the
// annotations map atomically).
func TestIntegration_HTTPRoute_PreservesThirdPartyAnnotation(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-httproute-annot-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationKeystoneWithGateway("test-keystone", ns.Name, "keystone.example.com")
	ks.Spec.Gateway.Annotations = map[string]string{"konghq.com/plugins": "rate-limiting"}
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveReconciliationToDeployment(t, ctx, c, ks.Name, ns.Name)

	routeKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	route := &gatewayv1.HTTPRoute{}
	g.Eventually(func() error {
		if err := c.Get(ctx, routeKey, route); err != nil {
			return err
		}
		if _, ok := route.Annotations["konghq.com/plugins"]; !ok {
			return fmt.Errorf("operator annotation not yet present")
		}
		return nil
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "HTTPRoute should carry the operator-managed annotation")

	// A third party (a different field manager) adds an annotation the operator
	// does not manage.
	g.Eventually(func() error {
		if err := c.Get(ctx, routeKey, route); err != nil {
			return err
		}
		if route.Annotations == nil {
			route.Annotations = map[string]string{}
		}
		route.Annotations["sidecar.istio.io/inject"] = "false"
		return c.Update(ctx, route)
	}, eventuallyTimeout, pollInterval).Should(Succeed())

	// Drop the operator-managed annotation from the CR and let the operator
	// re-reconcile.
	g.Eventually(func() error {
		latest := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(ks), latest); err != nil {
			return err
		}
		latest.Spec.Gateway.Annotations = nil
		return c.Update(ctx, latest)
	}, eventuallyTimeout, pollInterval).Should(Succeed())

	// The operator's annotation is removed (it relinquished the key) while the
	// third party's annotation survives (a different manager owns it).
	g.Eventually(func() bool {
		if err := c.Get(ctx, routeKey, route); err != nil {
			return false
		}
		_, operatorKey := route.Annotations["konghq.com/plugins"]
		_, thirdParty := route.Annotations["sidecar.istio.io/inject"]
		return !operatorKey && thirdParty
	}, eventuallyTimeout, pollInterval).Should(BeTrue(),
		"operator annotation must be removed and third-party annotation preserved")
}

// TestIntegration_HTTPRoute_CreatedWhenGatewaySet verifies that configuring
// spec.gateway on a Keystone CR causes the operator to create an HTTPRoute
// with the correct parentRef/hostname/backendRef, to set HTTPRouteReady
// appropriately as acceptance is observed, and to own the HTTPRoute for
// garbage collection.
func TestIntegration_HTTPRoute_CreatedWhenGatewaySet(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-httproute-create-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	hostname := "keystone.example.com"
	ks := integrationKeystoneWithGateway("test-keystone", ns.Name, hostname)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveReconciliationToDeployment(t, ctx, c, ks.Name, ns.Name)

	// The HTTPRoute appears once reconcileHTTPRoute runs after DeploymentReady.
	routeKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	route := &gatewayv1.HTTPRoute{}
	g.Eventually(func() error {
		return c.Get(ctx, routeKey, route)
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "HTTPRoute should be created when spec.gateway is set")

	// Validate parentRef — Gateway referenced by name only.
	g.Expect(route.Spec.ParentRefs).To(HaveLen(1))
	g.Expect(string(route.Spec.ParentRefs[0].Name)).To(Equal(testGatewayParentName))

	// Validate hostname.
	g.Expect(route.Spec.Hostnames).To(HaveLen(1))
	g.Expect(string(route.Spec.Hostnames[0])).To(Equal(hostname))

	// Validate backendRef targets the {name} Service on port 5000.
	g.Expect(route.Spec.Rules).To(HaveLen(1))
	g.Expect(route.Spec.Rules[0].BackendRefs).To(HaveLen(1))
	backend := route.Spec.Rules[0].BackendRefs[0]
	g.Expect(string(backend.Name)).To(Equal(ks.Name))
	g.Expect(backend.Port).NotTo(BeNil())
	g.Expect(int32(*backend.Port)).To(Equal(int32(5000)))

	// Validate owner reference points to the Keystone CR (garbage collection).
	g.Expect(route.OwnerReferences).NotTo(BeEmpty())
	g.Expect(route.OwnerReferences[0].Name).To(Equal(ks.Name))
	g.Expect(route.OwnerReferences[0].Kind).To(Equal("Keystone"))

	// Without a Gateway controller in envtest the route is not yet accepted,
	// so HTTPRouteReady must be False/HTTPRouteNotAccepted.
	crKey := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	cond := waitForCondition(t, ctx, c, crKey, conditionTypeHTTPRouteReady, metav1.ConditionFalse, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal(conditionReasonHTTPRouteNotAccepted),
		"HTTPRouteReady reason should be HTTPRouteNotAccepted before the Gateway controller reports Accepted=True")

	// Simulate the Gateway controller writing Accepted=True on the HTTPRoute
	// status. The operator should pick this up on its next reconcile pass and
	// flip HTTPRouteReady to True/HTTPRouteAccepted.
	simulateHTTPRouteAccepted(t, ctx, c, routeKey)
	cond = waitForCondition(t, ctx, c, crKey, conditionTypeHTTPRouteReady, metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal(conditionReasonHTTPRouteAccepted),
		"HTTPRouteReady reason should be HTTPRouteAccepted once the Gateway controller accepts the route")
}

// TestIntegration_HTTPRoute_DeletedWhenGatewayRemoved verifies that removing
// spec.gateway from a CR deletes the HTTPRoute and transitions HTTPRouteReady
// to True/HTTPRouteNotRequired.
func TestIntegration_HTTPRoute_DeletedWhenGatewayRemoved(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-httproute-delete-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationKeystoneWithGateway("test-keystone", ns.Name, "keystone.example.com")
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveReconciliationToDeployment(t, ctx, c, ks.Name, ns.Name)

	routeKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	g.Eventually(func() error {
		return c.Get(ctx, routeKey, &gatewayv1.HTTPRoute{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "HTTPRoute should be created initially")

	// Remove spec.gateway via a spec patch to force the reconciler to delete
	// the HTTPRoute. Use a retry-loop against optimistic concurrency
	// rejections by re-reading and re-patching until the update sticks.
	crKey := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	g.Eventually(func() error {
		current := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, crKey, current); err != nil {
			return err
		}
		current.Spec.Gateway = nil
		return c.Update(ctx, current)
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "clear spec.gateway on the CR")

	// The HTTPRoute should be deleted.
	g.Eventually(func() bool {
		err := c.Get(ctx, routeKey, &gatewayv1.HTTPRoute{})
		return apierrors.IsNotFound(err)
	}, eventuallyTimeout, pollInterval).Should(BeTrue(), "HTTPRoute should be deleted after spec.gateway is removed")

	// HTTPRouteReady should transition to True/HTTPRouteNotRequired.
	cond := waitForCondition(t, ctx, c, crKey, conditionTypeHTTPRouteReady, metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal(conditionReasonHTTPRouteNotRequired),
		"HTTPRouteReady reason should be HTTPRouteNotRequired when spec.gateway is nil")
}

// TestIntegration_HTTPRoute_UpdatedWhenGatewayChanged verifies that changing
// spec.gateway.hostname on a CR updates the existing HTTPRoute in place
// without creating a duplicate.
func TestIntegration_HTTPRoute_UpdatedWhenGatewayChanged(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-httproute-update-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	originalHostname := "keystone.example.com"
	ks := integrationKeystoneWithGateway("test-keystone", ns.Name, originalHostname)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveReconciliationToDeployment(t, ctx, c, ks.Name, ns.Name)

	routeKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	g.Eventually(func() error {
		return c.Get(ctx, routeKey, &gatewayv1.HTTPRoute{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "HTTPRoute should be created initially")

	// Patch the hostname. The reconciler should update the existing HTTPRoute
	// instead of creating a duplicate.
	updatedHostname := "auth.example.com"
	crKey := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	g.Eventually(func() error {
		current := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, crKey, current); err != nil {
			return err
		}
		current.Spec.Gateway.Hostname = updatedHostname
		return c.Update(ctx, current)
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "patch spec.gateway.hostname")

	// The HTTPRoute hostname should reflect the new spec value.
	g.Eventually(func() string {
		route := &gatewayv1.HTTPRoute{}
		if err := c.Get(ctx, routeKey, route); err != nil {
			return ""
		}
		if len(route.Spec.Hostnames) == 0 {
			return ""
		}
		return string(route.Spec.Hostnames[0])
	}, eventuallyTimeout, pollInterval).Should(Equal(updatedHostname),
		"HTTPRoute.Spec.Hostnames should reflect the new spec.gateway.hostname")

	// No duplicate HTTPRoute should exist in the namespace.
	routes := &gatewayv1.HTTPRouteList{}
	g.Expect(c.List(ctx, routes, client.InNamespace(ns.Name))).To(Succeed())
	g.Expect(routes.Items).To(HaveLen(1), "exactly one HTTPRoute should exist after update")
}

// TestIntegration_HTTPRoute_EndpointDerivedFromGateway verifies that when
// spec.gateway is set, status.endpoint reflects the externally reachable URL
// https://{hostname}/v3 instead of the cluster-local Service DNS name
func TestIntegration_HTTPRoute_EndpointDerivedFromGateway(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-httproute-endpoint-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	hostname := "keystone.example.com"
	ks := integrationKeystoneWithGateway("test-keystone", ns.Name, hostname)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveReconciliationToDeployment(t, ctx, c, ks.Name, ns.Name)

	// status.endpoint is set by reconcileDeployment after DeploymentReady=True.
	crKey := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	expectedEndpoint := fmt.Sprintf("https://%s/v3", hostname)
	g.Eventually(func() string {
		updated := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, crKey, updated); err != nil {
			return ""
		}
		return updated.Status.Endpoint
	}, eventuallyTimeout, pollInterval).Should(Equal(expectedEndpoint),
		"status.endpoint should reflect https://{hostname}/v3 when spec.gateway is set")
}

// --- Task/4.1: Finalizer lifecycle — managed mode ---

// TestIntegration_FinalizerLifecycle_AddAndRemove verifies that the Keystone
// reconciler installs the finalizer on first observation of a managed-mode CR,
// and that deleting the CR drives finalizeDatabaseResources to issue Delete on
// every MariaDB Database, User, and Grant CR owned by the Keystone, followed
// by release of the Keystone finalizer so the CR is reclaimed from etcd
func TestIntegration_FinalizerLifecycle_AddAndRemove(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-finalizer-managed-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Create a ready MariaDB cluster CR so the reconciler's cluster health
	// check passes.
	mdbCluster := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "mariadb", Namespace: ns.Name},
	}
	g.Expect(c.Create(ctx, mdbCluster)).To(Succeed(), "create MariaDB cluster CR")
	g.Expect(simulators.SimulateMariaDBReady(ctx, c, client.ObjectKey{Namespace: ns.Name, Name: "mariadb"}, 1)).
		To(Succeed(), "simulate MariaDB cluster ready")

	// Create managed-mode Keystone CR.
	ks := integrationManagedKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	// Finalizer must be installed on first reconcile so a subsequent delete
	// is trapped and routed through reconcileDelete.
	g.Eventually(func() []string {
		ksState := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, ksState); err != nil {
			return nil
		}
		return ksState.Finalizers
	}, eventuallyTimeout, pollInterval).Should(ContainElement(keystoneFinalizer),
		"Keystone CR should carry the MariaDB finalizer after first reconcile")

	// Drive the reconciler through the managed-mode database phase so that
	// Database, User, and Grant CRs actually exist when the Keystone CR is
	// deleted — otherwise finalizeDatabaseResources would have nothing to do.
	dbKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	userKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	grantKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}

	g.Eventually(func() error {
		return c.Get(ctx, dbKey, &mariadbv1alpha1.Database{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "MariaDB Database CR should be created")
	g.Expect(simulators.SimulateDatabaseReady(ctx, c, dbKey)).To(Succeed())

	g.Eventually(func() error {
		return c.Get(ctx, userKey, &mariadbv1alpha1.User{})
	}, eventuallyLongTimeout, pollInterval).Should(Succeed(), "MariaDB User CR should be created")
	g.Expect(simulators.SimulateUserReady(ctx, c, userKey)).To(Succeed())

	g.Eventually(func() error {
		return c.Get(ctx, grantKey, &mariadbv1alpha1.Grant{})
	}, eventuallyLongTimeout, pollInterval).Should(Succeed(), "MariaDB Grant CR should be created")

	// Simulate ESO adopting both backup PushSecrets so the openbao-finalizer
	// Pass-0 adoption wait passes and the full deletion chain can run.
	// Without ESO in envtest both PushSecrets would remain unadopted and the
	// OpenBao finalizer would block forever, shadowing the MariaDB-finalizer
	// assertion this test is meant to make.
	fernetBackupKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-fernet-keys-backup", ks.Name)}
	credBackupKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-credential-keys-backup", ks.Name)}
	for _, key := range []client.ObjectKey{fernetBackupKey, credBackupKey} {
		g.Eventually(func() error {
			return c.Get(ctx, key, &esov1alpha1.PushSecret{})
		}, eventuallyTimeout, pollInterval).Should(Succeed(),
			"PushSecret %s should be provisioned", key)
		addESOFinalizerToPushSecret(t, ctx, c, key)
	}

	// Delete the Keystone CR; the API server sets DeletionTimestamp but blocks
	// removal from etcd while the finalizer is present.
	g.Expect(c.Delete(ctx, ks)).To(Succeed(), "delete Keystone CR")

	// After Pass-1 has issued Delete on both PushSecrets, clear the ESO
	// finalizers so the API server garbage-collects them — this mimics ESO
	// finishing its kv-v2 purge and is what allows Pass-2 to observe NotFound
	// and release the openbao finalizer.
	g.Eventually(func(ig Gomega) {
		for _, key := range []client.ObjectKey{fernetBackupKey, credBackupKey} {
			ps := &esov1alpha1.PushSecret{}
			ig.Expect(c.Get(ctx, key, ps)).To(Succeed(),
				"PushSecret %s should still exist while ESO finalizer is held", key)
			ig.Expect(ps.GetDeletionTimestamp().IsZero()).To(BeFalse(),
				"PushSecret %s should be Terminating after Pass-1 Delete", key)
		}
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	clearESOFinalizerFromPushSecret(t, ctx, c, fernetBackupKey)
	clearESOFinalizerFromPushSecret(t, ctx, c, credBackupKey)

	// Every MariaDB CR must be reclaimed. In envtest there is no MariaDB
	// operator, so Delete resolves synchronously; in production the MariaDB
	// operator completes the teardown asynchronously after the Keystone CR is
	// gone — but the finalizer has guaranteed a Delete was issued on each CR.
	g.Eventually(func(ig Gomega) {
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, dbKey, &mariadbv1alpha1.Database{}))).
			To(BeTrue(), "Database CR should be deleted")
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, userKey, &mariadbv1alpha1.User{}))).
			To(BeTrue(), "User CR should be deleted")
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, grantKey, &mariadbv1alpha1.Grant{}))).
			To(BeTrue(), "Grant CR should be deleted")
	}, eventuallyLongTimeout, pollInterval).Should(Succeed())

	// The reconciler releases the finalizer in the same pass that issued the
	// Deletes, so the API server garbage-collects the Keystone CR without
	// waiting on the MariaDB operator.
	g.Eventually(func() bool {
		return apierrors.IsNotFound(c.Get(ctx, key, &keystonev1alpha1.Keystone{}))
	}, eventuallyLongTimeout, pollInterval).Should(BeTrue(),
		"Keystone CR should be fully removed from etcd after finalizer release")
}

// --- Task/4.2: Finalizer lifecycle — brownfield mode ---

// TestIntegration_FinalizerBrownfieldDeletion verifies that a brownfield
// Keystone CR (Host-only, no ClusterRef) also carries the finalizer and that
// deletion completes cleanly without any MariaDB CR operations — since none
// were ever created.
func TestIntegration_FinalizerBrownfieldDeletion(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-finalizer-brownfield-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	// Finalizer must be installed even in brownfield mode so the Reconcile
	// path is uniform across both modes.
	g.Eventually(func() []string {
		ksState := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, ksState); err != nil {
			return nil
		}
		return ksState.Finalizers
	}, eventuallyTimeout, pollInterval).Should(ContainElement(keystoneFinalizer),
		"brownfield Keystone CR should carry the MariaDB finalizer")

	// Brownfield mode never creates MariaDB CRs; assert they are absent before
	// deletion so we can attribute post-deletion NotFound to "never existed"
	// rather than "deleted by the finalizer."
	mdbKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	g.Expect(apierrors.IsNotFound(c.Get(ctx, mdbKey, &mariadbv1alpha1.Database{}))).
		To(BeTrue(), "brownfield should not create a Database CR")
	g.Expect(apierrors.IsNotFound(c.Get(ctx, mdbKey, &mariadbv1alpha1.User{}))).
		To(BeTrue(), "brownfield should not create a User CR")
	g.Expect(apierrors.IsNotFound(c.Get(ctx, mdbKey, &mariadbv1alpha1.Grant{}))).
		To(BeTrue(), "brownfield should not create a Grant CR")

	// Brownfield Keystones still run reconcileFernetKeys / reconcileCredentialKeys,
	// so the backup PushSecrets exist and Pass-0 of finalizeOpenBaoSecrets
	// would block until ESO adopts them. Simulate ESO adoption (both
	// finalizers) so the deletion chain can run through Pass-1; we clear the
	// finalizers after Delete so the PushSecrets GC and Pass-2 releases the
	// openbao finalizer.
	fernetBackupKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-fernet-keys-backup", ks.Name)}
	credBackupKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-credential-keys-backup", ks.Name)}
	for _, key := range []client.ObjectKey{fernetBackupKey, credBackupKey} {
		g.Eventually(func() error {
			return c.Get(ctx, key, &esov1alpha1.PushSecret{})
		}, eventuallyTimeout, pollInterval).Should(Succeed(),
			"PushSecret %s should be provisioned", key)
		addESOFinalizerToPushSecret(t, ctx, c, key)
	}

	g.Expect(c.Delete(ctx, ks)).To(Succeed(), "delete brownfield Keystone CR")

	// Wait for Pass-1 Delete to flip both PushSecrets into Terminating, then
	// clear the ESO finalizers to mimic ESO finishing its kv-v2 purge so the
	// API server GCs the PushSecrets and Pass-2 can release the openbao
	// finalizer.
	g.Eventually(func(ig Gomega) {
		for _, key := range []client.ObjectKey{fernetBackupKey, credBackupKey} {
			ps := &esov1alpha1.PushSecret{}
			ig.Expect(c.Get(ctx, key, ps)).To(Succeed(),
				"PushSecret %s should still exist while ESO finalizer is held", key)
			ig.Expect(ps.GetDeletionTimestamp().IsZero()).To(BeFalse(),
				"PushSecret %s should be Terminating after Pass-1 Delete", key)
		}
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	clearESOFinalizerFromPushSecret(t, ctx, c, fernetBackupKey)
	clearESOFinalizerFromPushSecret(t, ctx, c, credBackupKey)

	// finalizeDatabaseResources treats every NotFound Delete as success, so
	// the first pass through reconcileDelete releases the finalizer and the
	// API server removes the CR from etcd.
	g.Eventually(func() bool {
		return apierrors.IsNotFound(c.Get(ctx, key, &keystonev1alpha1.Keystone{}))
	}, eventuallyTimeout, pollInterval).Should(BeTrue(),
		"brownfield Keystone CR should be removed from etcd without MariaDB operations")

	// Re-check that no MariaDB CRs were created at any point (i.e., the
	// finalizer did not accidentally reify them).
	g.Expect(apierrors.IsNotFound(c.Get(ctx, mdbKey, &mariadbv1alpha1.Database{}))).
		To(BeTrue(), "no Database CR should exist after brownfield deletion")
	g.Expect(apierrors.IsNotFound(c.Get(ctx, mdbKey, &mariadbv1alpha1.User{}))).
		To(BeTrue(), "no User CR should exist after brownfield deletion")
	g.Expect(apierrors.IsNotFound(c.Get(ctx, mdbKey, &mariadbv1alpha1.Grant{}))).
		To(BeTrue(), "no Grant CR should exist after brownfield deletion")
}

// --- Task 4.1 / 4.2: split-compute-write rotation integration tests ---

// eventuallyFindKeystoneEvent polls the Events API for an Event on the given
// Keystone CR with the matching reason and type. Returns the first match or
// fails the Eventually assertion.
func eventuallyFindKeystoneEvent(t testing.TB, ctx context.Context, c client.Client, ks *keystonev1alpha1.Keystone, reason, eventType string) corev1.Event {
	t.Helper()
	g := NewGomegaWithT(t)

	var match corev1.Event
	g.Eventually(func(ig Gomega) {
		events := &corev1.EventList{}
		ig.Expect(c.List(ctx, events, client.InNamespace(ks.Namespace))).To(Succeed())
		for _, e := range events.Items {
			if e.InvolvedObject.UID == ks.UID && e.Reason == reason && e.Type == eventType {
				match = e
				return
			}
		}
		ig.Expect(fmt.Errorf("no %s %s event yet for %s/%s", eventType, reason, ks.Namespace, ks.Name)).NotTo(HaveOccurred())
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		fmt.Sprintf(": expected %s/%s event on Keystone %s/%s", eventType, reason, ks.Namespace, ks.Name))
	return match
}

// setupRotationEnvTest drives the envtest controller through its initial
// reconciliation so the staging Secret, production Fernet Secret, and
// Keystone CR are all live for rotation-apply scenarios.
// It skips the test when envtest is unavailable, creates a per-test Namespace
// using nsGenerateName as the GenerateName prefix, seeds the namespace with
// prerequisite Secrets, creates a brownfield Keystone named "test-keystone",
// drives full reconciliation, and re-fetches the CR so the returned object
// carries a fresh UID/ResourceVersion for subsequent Updates and event
// lookups. Tests that need to vary the Keystone shape (managed mode, custom
// spec) must not use this helper.
func setupRotationEnvTest(t *testing.T, nsGenerateName string) (
	client.Client, context.Context, *keystonev1alpha1.Keystone, *corev1.Namespace,
) {
	t.Helper()
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: nsGenerateName}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	g.Expect(c.Get(ctx, types.NamespacedName{Name: ks.Name, Namespace: ns.Name}, ks)).
		To(Succeed(), "re-fetch Keystone CR post-reconcile")

	return c, ctx, ks, ns
}

// TestRotationApplyEndToEnd_EnvTest drives the full split-compute-write Fernet
// rotation flow in envtest the operator creates the empty
// staging Secret, the test simulates the CronJob PATCH with valid keys and a
// completion annotation, and the reconciler copies the keys onto the production
// Secret, deletes the staging Secret, and emits a FernetKeysRotated event.
func TestRotationApplyEndToEnd_EnvTest(t *testing.T) {
	g := NewGomegaWithT(t)
	c, ctx, ks, ns := setupRotationEnvTest(t, "test-rotation-apply-")

	// Assert the staging Secret exists with empty Data, correct label, and
	// an OwnerReference back to the Keystone CR.
	stagingKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-fernet-keys-rotation", ks.Name)}
	staging := &corev1.Secret{}
	g.Expect(c.Get(ctx, stagingKey, staging)).To(Succeed(), "staging Secret should exist")
	g.Expect(staging.Data).To(BeEmpty(), "staging Secret Data should start empty")
	g.Expect(staging.Labels).To(HaveKeyWithValue(StagingSecretLabelKey, "fernet-keys"))
	var ownsKs bool
	for _, or := range staging.OwnerReferences {
		if or.UID == ks.UID {
			ownsKs = true
			break
		}
	}
	g.Expect(ownsKs).To(BeTrue(), "staging Secret should be owned by the Keystone CR")

	// Capture the production Secret's pre-rotation Data for comparison below.
	prodKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-fernet-keys", ks.Name)}
	prodBefore := &corev1.Secret{}
	g.Expect(c.Get(ctx, prodKey, prodBefore)).To(Succeed(), "production Fernet Secret should exist")
	g.Expect(prodBefore.Data).NotTo(BeEmpty(), "production Secret should have been populated by the initial reconcile")

	// Simulate the CronJob PATCH with the exact write shape emitted by
	// fernet_rotate.sh: a strategic-merge PATCH carrying only the `data`
	// and `metadata.annotations` subtrees (TE2).
	// This exercises the real apply path end-to-end rather than masking it
	// with a full-object Update.
	stagedData := map[string][]byte{}
	for i := 0; i < 3; i++ {
		k, err := generateFernetKey()
		g.Expect(err).NotTo(HaveOccurred())
		stagedData[fmt.Sprintf("%d", i)] = []byte(k)
	}
	g.Expect(cronJobStrategicMergePatch(ctx, c, stagingKey, stagedData)).To(Succeed(),
		"stage CronJob output onto staging Secret")

	// Eventually: production Secret Data == staged Data.
	g.Eventually(func(ig Gomega) {
		got := &corev1.Secret{}
		ig.Expect(c.Get(ctx, prodKey, got)).To(Succeed())
		ig.Expect(got.Data).To(HaveLen(len(stagedData)))
		for k, v := range stagedData {
			ig.Expect(got.Data).To(HaveKeyWithValue(k, v))
		}
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"production Secret Data should be replaced with staged keys")

	// Eventually: the staging Secret's staged data and completion annotation
	// are gone. The operator deletes the staging Secret after applying and
	// ensureFernetStagingSecret re-creates it empty on the next reconcile —
	// so either NotFound OR a present-but-empty Secret without the
	// completion annotation is the correct terminal state.
	g.Eventually(func(ig Gomega) {
		got := &corev1.Secret{}
		err := c.Get(ctx, stagingKey, got)
		if apierrors.IsNotFound(err) {
			return
		}
		ig.Expect(err).NotTo(HaveOccurred())
		ig.Expect(got.Data).To(BeEmpty(),
			"staging Secret Data should be cleared after apply")
		ig.Expect(got.Annotations).NotTo(HaveKey(RotationCompletedAnnotation),
			"staging Secret completion annotation should be gone after apply")
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"staging Secret should be deleted or reset after successful apply")

	// Eventually: a Normal FernetKeysRotated event is emitted on the Keystone CR.
	eventuallyFindKeystoneEvent(t, ctx, c, ks, "FernetKeysRotated", corev1.EventTypeNormal)
}

// TestRotationApplyRejectsMalformedKeys_EnvTest verifies that a staging Secret
// with malformed Fernet keys (32-byte raw strings instead of 44-byte base64url)
// is rejected by the operator's validation step: production Secret is
// untouched, the staging Secret object is retained but its payload is cleared
// (Data emptied, completion annotation removed) so the next CronJob
// strategic-merge PATCH starts from an empty base, and a RotationRejected
// Warning event is emitted (issue #475).
func TestRotationApplyRejectsMalformedKeys_EnvTest(t *testing.T) {
	g := NewGomegaWithT(t)
	c, ctx, ks, ns := setupRotationEnvTest(t, "test-rotation-reject-")

	// Snapshot production Secret Data before staging malformed keys.
	prodKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-fernet-keys", ks.Name)}
	prodBefore := &corev1.Secret{}
	g.Expect(c.Get(ctx, prodKey, prodBefore)).To(Succeed())
	g.Expect(prodBefore.Data).NotTo(BeEmpty())
	dataBefore := map[string][]byte{}
	for k, v := range prodBefore.Data {
		dataBefore[k] = append([]byte(nil), v...)
	}

	// Stage malformed keys: 32-byte raw strings rather than 44-byte base64url
	// (fails validateRotationOutput on length).
	stagingKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-fernet-keys-rotation", ks.Name)}
	malformed := map[string][]byte{
		"0": []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa0"),
		"1": []byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1"),
		"2": []byte("ccccccccccccccccccccccccccccccc2"),
	}
	// Use the same strategic-merge PATCH shape the CronJob actually emits so
	// the validation rejection is exercised against the real write path
	// (TE2).
	g.Expect(cronJobStrategicMergePatch(ctx, c, stagingKey, malformed)).To(Succeed(),
		"stage malformed rotation output")

	// Eventually: Warning RotationRejected event appears on the Keystone CR.
	eventuallyFindKeystoneEvent(t, ctx, c, ks, "RotationRejected", corev1.EventTypeWarning)

	// Consistently: production Secret Data is unchanged.
	g.Consistently(func(ig Gomega) {
		got := &corev1.Secret{}
		ig.Expect(c.Get(ctx, prodKey, got)).To(Succeed())
		ig.Expect(got.Data).To(Equal(dataBefore),
			"production Secret must not be mutated by a rejected rotation")
	}, 2*time.Second, pollInterval).Should(Succeed())

	// Staging Secret retained but cleared: the operator empties Data and drops
	// the completion annotation on rejection so the next CronJob strategic-merge
	// PATCH starts from an empty base rather than accumulating leftover key
	// indices over the rejected payload (issue #475). The object itself is kept —
	// the RotationRejected event message, not the now-empty Data, is the
	// diagnostic of record. Wrapped in Eventually because the clearing Update
	// lands just after the RotationRejected event the wait above keys on
	// (issue #475).
	g.Eventually(func(ig Gomega) {
		retained := &corev1.Secret{}
		ig.Expect(c.Get(ctx, stagingKey, retained)).To(Succeed(),
			"staging Secret should be retained (not deleted) after a rejected apply (issue #475)")
		ig.Expect(retained.Data).To(BeEmpty(),
			"rejected staging Data must be cleared (issue #475)")
		ig.Expect(retained.Annotations).NotTo(HaveKey(RotationCompletedAnnotation),
			"rejected staging completion annotation must be removed (issue #475)")
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"staging Secret must be retained but cleared after a rejected apply (issue #475)")
}

// cronJobStrategicMergePatch emits the exact strategic-merge PATCH shape the
// fernet_rotate.sh / credential_rotate.sh CronJob scripts send to the staging
// Secret — `{"metadata":{"annotations":{"cobaltcore.c5c3.io/rotation-completed-at":"..."}}, "data":{...}}`
// — and writes it via the controller-runtime client. Using this in envtest
// (rather than c.Update) exercises the real write path so the operator's
// apply semantics are covered end-to-end (TE2).
func cronJobStrategicMergePatch(
	ctx context.Context,
	c client.Client,
	key client.ObjectKey,
	data map[string][]byte,
) error {
	payload := map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]string{
				RotationCompletedAnnotation: time.Now().UTC().Format(time.RFC3339),
			},
		},
		// json.Marshal encodes []byte values as base64 strings, which matches
		// the Secret.Data wire format.
		"data": data,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshalling CronJob PATCH payload: %w", err)
	}
	target := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
	}
	return c.Patch(ctx, target, client.RawPatch(types.StrategicMergePatchType, raw))
}

// TestRotationApplyReplacesDisjointIndices_EnvTest seeds the production
// Fernet Secret with a key at an index the staging payload does NOT mention,
// then simulates the CronJob PATCH with a 3-key staging payload at
// `{"0","1","2"}`, and asserts the operator's apply path fully replaces the
// production Data (length == staging length, stale disjoint index removed).
// This is the envtest regression guard for the strategic-merge-vs-replace
// bug (T1).
func TestRotationApplyReplacesDisjointIndices_EnvTest(t *testing.T) {
	g := NewGomegaWithT(t)
	c, ctx, ks, ns := setupRotationEnvTest(t, "test-rotation-disjoint-")

	// Seed production with a key at index "9" that the staging payload below
	// does NOT mention. Under strategic-merge-by-key (the bug this test
	// guards against) "9" would survive; under full-replacement Update it is
	// removed.
	prodKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-fernet-keys", ks.Name)}
	prodBefore := &corev1.Secret{}
	g.Expect(c.Get(ctx, prodKey, prodBefore)).To(Succeed())
	prodBefore.Data["9"] = []byte("pre-existing-disjoint-stale-key")
	g.Expect(c.Update(ctx, prodBefore)).To(Succeed(),
		"seed production with a disjoint index (T1)")

	// Stage a 3-key payload at indices {"0","1","2"} via the real CronJob
	// strategic-merge PATCH shape.
	stagingKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-fernet-keys-rotation", ks.Name)}
	stagedData := map[string][]byte{}
	for i := 0; i < 3; i++ {
		k, err := generateFernetKey()
		g.Expect(err).NotTo(HaveOccurred())
		stagedData[fmt.Sprintf("%d", i)] = []byte(k)
	}
	g.Expect(cronJobStrategicMergePatch(ctx, c, stagingKey, stagedData)).To(Succeed(),
		"stage CronJob output onto staging Secret (T1)")

	// Eventually: production Data exactly equals staging — length, keys,
	// and values. The disjoint stale index "9" must be gone.
	g.Eventually(func(ig Gomega) {
		got := &corev1.Secret{}
		ig.Expect(c.Get(ctx, prodKey, got)).To(Succeed())
		ig.Expect(got.Data).To(HaveLen(len(stagedData)),
			"production Data length must equal staging length")
		ig.Expect(got.Data).NotTo(HaveKey("9"),
			"stale disjoint index must be removed by full-replacement Update")
		for k, v := range stagedData {
			ig.Expect(got.Data).To(HaveKeyWithValue(k, v))
		}
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"production Secret must fully replace to staging keys, not merge (T1)")

	// A Normal FernetKeysRotated event is emitted on the Keystone CR.
	eventuallyFindKeystoneEvent(t, ctx, c, ks, "FernetKeysRotated", corev1.EventTypeNormal)
}

// --- ConfigMap/Secret separation via oslo.config env overrides ---

// TestIntegration_KeystonePodReachesDatabaseViaEnvOverride verifies the
// split: the keystone.conf ConfigMap must carry only the placeholder
// URL (never the real DB password), while the real URL is materialised into
// the derived <name>-db-connection Secret and injected into the Deployment
// pod spec via the OS_DATABASE__CONNECTION env var.
func TestIntegration_KeystonePodReachesDatabaseViaEnvOverride(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cc0080-env-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// the rendered keystone.conf ConfigMap carries the placeholder
	// URL and MUST NOT contain the upstream DB password.
	configMaps := &corev1.ConfigMapList{}
	g.Expect(c.List(ctx, configMaps, client.InNamespace(ns.Name))).To(Succeed())
	var conf string
	for _, cm := range configMaps.Items {
		if strings.HasPrefix(cm.Name, "test-keystone-config-") {
			conf = cm.Data["keystone.conf"]
			break
		}
	}
	g.Expect(conf).NotTo(BeEmpty(), "keystone.conf should exist in a test-keystone-config-* ConfigMap")
	g.Expect(conf).To(ContainSubstring(dbConnectionPlaceholder),
		"keystone.conf [database] connection must be the placeholder")
	// Guard against the specific leakage pattern: the rendered DB URL fragment
	// "<user>:<password>@" produced by url.UserPassword. createPrerequisites
	// seeds username=keystone, password=secret.
	g.Expect(conf).NotTo(ContainSubstring("keystone:secret@"),
		"keystone.conf must not contain the upstream DB credentials")

	// derived Secret exists with a single "connection" key whose
	// value is a valid pymysql URL carrying the real credentials.
	derivedKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-db-connection", ks.Name)}
	derived := &corev1.Secret{}
	g.Expect(c.Get(ctx, derivedKey, derived)).To(Succeed(),
		"derived db-connection Secret must exist")
	g.Expect(derived.Data).To(HaveLen(1), "derived Secret must contain exactly one key")
	connStr := string(derived.Data[database.ConnectionSecretKey])
	g.Expect(connStr).To(HavePrefix("mysql+pymysql://"),
		"derived connection must be a pymysql URL")
	g.Expect(connStr).To(ContainSubstring("keystone:secret@"),
		"derived connection must carry the upstream username and password")
	g.Expect(connStr).To(ContainSubstring("db.example.com"),
		"derived connection must carry the database host")
	g.Expect(derived.OwnerReferences).NotTo(BeEmpty(),
		"derived Secret must be owner-referenced by the Keystone CR")

	// the Deployment pod spec injects OS_DATABASE__CONNECTION sourced
	// from the derived Secret.
	deploy := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: ks.Name}, deploy)).
		To(Succeed())
	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil(), "keystone container must exist")
	g.Expect(container.Env).To(ContainElement(buildDBConnectionEnvVar(ks)),
		"Deployment container must carry OS_DATABASE__CONNECTION from derived Secret")
}

// TestIntegration_RecreateDerivedSecretWhenDeleted verifies that deleting the
// derived <name>-db-connection Secret triggers the secretToKeystoneMapper
// watch and causes reconciliation to re-create it.
func TestIntegration_RecreateDerivedSecretWhenDeleted(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	// With the re-probe off, nothing requeues the Ready CR, so only the Secret
	// watch can recreate the deleted Secret.
	c, ctx, _ := setupEnvTestWithController(t, func(r *KeystoneReconciler) { r.healthProbeCache.NoReprobe = true })

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cc0080-recreate-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	derivedKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-db-connection", ks.Name)}
	original := &corev1.Secret{}
	g.Expect(c.Get(ctx, derivedKey, original)).To(Succeed(),
		"derived db-connection Secret must exist before deletion")
	originalUID := original.UID
	originalConn := string(original.Data[database.ConnectionSecretKey])
	g.Expect(originalConn).NotTo(BeEmpty(), "derived Secret must carry a connection value")

	// Delete the derived Secret out-of-band, then expect the watch-driven
	// reconcile to recreate it with the same contents.
	g.Expect(c.Delete(ctx, original)).To(Succeed())

	g.Eventually(func(g Gomega) {
		recreated := &corev1.Secret{}
		g.Expect(c.Get(ctx, derivedKey, recreated)).To(Succeed())
		// A fresh object: different UID from the deleted one.
		g.Expect(recreated.UID).NotTo(Equal(originalUID),
			"derived Secret must be a freshly created object after deletion")
		g.Expect(recreated.Data[database.ConnectionSecretKey]).To(Equal([]byte(originalConn)),
			"recreated Secret must carry the same connection URL")
		g.Expect(recreated.OwnerReferences).NotTo(BeEmpty(),
			"recreated Secret must be owner-referenced by the Keystone CR")
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"controller must recreate deleted db-connection Secret")
}

// --- Task/4.1 and 4.2: OpenBao finalizer lifecycle tests ---

// addESOFinalizerToPushSecret simulates full ESO adoption of the PushSecret by
// attaching both ESO-owned finalizers:
//
//   - esoPushSecretFinalizer is the adoption signal checked by Pass-0 of
//     finalizeOpenBaoSecrets. ESO's PushSecret controller installs this on
//     first reconcile, so its presence is the operator's evidence that ESO
//     will honour DeletionPolicy=Delete on a subsequent client.Delete
//     .
//   - esoCleanupFinalizer is the finalizer ESO holds while it purges the
//     remote kv-v2 path. Its presence keeps the PushSecret in Terminating
//     state after client.Delete instead of immediate etcd removal, which is
//     what Pass-2 of finalizeOpenBaoSecrets observes and surfaces as
//     OpenBaoFinalizerBlocked.
//
// Installing both mirrors the production pairing — ESO's DeletionPolicy=Delete
// branch only fires once adoption has happened, at which point both finalizers
// are on the object.
func addESOFinalizerToPushSecret(t testing.TB, ctx context.Context, c client.Client, key client.ObjectKey) {
	t.Helper()
	g := NewGomegaWithT(t)

	ps := &esov1alpha1.PushSecret{}
	g.Expect(c.Get(ctx, key, ps)).To(Succeed(),
		"PushSecret %s must exist before adding ESO finalizers", key)

	changed := false
	if !controllerutil.ContainsFinalizer(ps, esoPushSecretFinalizer) {
		controllerutil.AddFinalizer(ps, esoPushSecretFinalizer)
		changed = true
	}
	if !controllerutil.ContainsFinalizer(ps, esoCleanupFinalizer) {
		controllerutil.AddFinalizer(ps, esoCleanupFinalizer)
		changed = true
	}
	if changed {
		g.Expect(c.Update(ctx, ps)).To(Succeed(),
			"add ESO finalizers to PushSecret %s", key)
	}
}

// addESOAdoptionFinalizerToPushSecret attaches only esoPushSecretFinalizer —
// the adoption signal. This simulates the narrow window after ESO has
// adopted a PushSecret (first reconcile has installed the adoption
// finalizer) but before a client.Delete has fired. Any finalizer still
// blocks etcd removal, so a subsequent Delete flips the object into
// Terminating exactly as it does with addESOFinalizerToPushSecret — use
// this helper when the test only needs to satisfy Pass-0 and does not
// care about modelling ESO's kv-v2 purge latency.
func addESOAdoptionFinalizerToPushSecret(t testing.TB, ctx context.Context, c client.Client, key client.ObjectKey) {
	t.Helper()
	g := NewGomegaWithT(t)

	ps := &esov1alpha1.PushSecret{}
	g.Expect(c.Get(ctx, key, ps)).To(Succeed(),
		"PushSecret %s must exist before adding ESO adoption finalizer", key)
	if !controllerutil.ContainsFinalizer(ps, esoPushSecretFinalizer) {
		controllerutil.AddFinalizer(ps, esoPushSecretFinalizer)
		g.Expect(c.Update(ctx, ps)).To(Succeed(),
			"add ESO adoption finalizer to PushSecret %s", key)
	}
}

// clearESOFinalizerFromPushSecret removes both ESO-owned finalizers, letting
// the API server garbage-collect the already-Terminating PushSecret —
// mimicking ESO completing its kv-v2 purge and releasing the object
func clearESOFinalizerFromPushSecret(t testing.TB, ctx context.Context, c client.Client, key client.ObjectKey) {
	t.Helper()
	g := NewGomegaWithT(t)

	g.Eventually(func() error {
		ps := &esov1alpha1.PushSecret{}
		if err := c.Get(ctx, key, ps); err != nil {
			return err
		}
		removedCleanup := controllerutil.RemoveFinalizer(ps, esoCleanupFinalizer)
		removedAdoption := controllerutil.RemoveFinalizer(ps, esoPushSecretFinalizer)
		if !removedCleanup && !removedAdoption {
			return nil
		}
		return c.Update(ctx, ps)
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"clear ESO finalizers from PushSecret %s", key)
}

// TestIntegration_OpenBaoFinalizerLifecycle_AddAndRemove verifies that the
// Keystone reconciler installs keystoneOpenBaoFinalizer on first reconcile,
// provisions the fernet-keys-backup and credential-keys-backup PushSecrets
// with DeletionPolicy=Delete, and on deletion drives finalizeOpenBaoSecrets
// to Delete both PushSecrets. The test attaches ESO's cleanup finalizer to
// each PushSecret so that Delete flips them into Terminating state (matching
// production where ESO holds the object while it purges the kv-v2 path);
// clearing that finalizer then lets the API server garbage-collect them,
// which is what unblocks the Keystone CR from etcd.
func TestIntegration_OpenBaoFinalizerLifecycle_AddAndRemove(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-openbao-finalizer-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Managed mode exercises both the MariaDB and OpenBao
	// finalizers on the same CR, matching production where a Keystone with
	// spec.database.clusterRef carries both. A Ready MariaDB cluster CR keeps
	// reconcileDatabase's cluster-health gate happy.
	mdbCluster := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "mariadb", Namespace: ns.Name},
	}
	g.Expect(c.Create(ctx, mdbCluster)).To(Succeed(), "create MariaDB cluster CR")
	g.Expect(simulators.SimulateMariaDBReady(ctx, c, client.ObjectKey{Namespace: ns.Name, Name: "mariadb"}, 1)).
		To(Succeed(), "simulate MariaDB cluster ready")

	ks := integrationManagedKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	ksKey := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	fernetKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-fernet-keys-backup", ks.Name)}
	credKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-credential-keys-backup", ks.Name)}

	// The OpenBao finalizer must be installed on first reconcile so a
	// subsequent delete is trapped through reconcileDeleteOpenBao.
	g.Eventually(func() bool {
		ksState := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, ksKey, ksState); err != nil {
			return false
		}
		return controllerutil.ContainsFinalizer(ksState, keystoneOpenBaoFinalizer)
	}, eventuallyTimeout, pollInterval).Should(BeTrue(),
		"Keystone CR should carry the OpenBao finalizer after first reconcile")

	// Both backup PushSecrets must be provisioned with DeletionPolicy=Delete
	// so that ESO purges the remote kv-v2 paths when the finalizer handler
	// Deletes them.
	for _, key := range []client.ObjectKey{fernetKey, credKey} {
		g.Eventually(func() error {
			return c.Get(ctx, key, &esov1alpha1.PushSecret{})
		}, eventuallyTimeout, pollInterval).Should(Succeed(),
			"PushSecret %s should be provisioned", key)

		ps := &esov1alpha1.PushSecret{}
		g.Expect(c.Get(ctx, key, ps)).To(Succeed())
		g.Expect(ps.Spec.DeletionPolicy).To(Equal(esov1alpha1.PushSecretDeletionPolicyDelete),
			"PushSecret %s must have DeletionPolicy=Delete so ESO purges the kv-v2 path", key)
	}

	// Attach the ESO cleanup finalizer to both PushSecrets before deleting
	// the CR. Without it the fake API server would remove them immediately on
	// the controller's Delete call, and the test would never exercise the
	// Terminating -> garbage-collected transition finalizeOpenBaoSecrets is
	// designed to handle.
	addESOFinalizerToPushSecret(t, ctx, c, fernetKey)
	addESOFinalizerToPushSecret(t, ctx, c, credKey)

	g.Expect(c.Delete(ctx, ks)).To(Succeed(), "delete Keystone CR")

	// finalizeOpenBaoSecrets now issues Delete on every backup PushSecret
	// up-front (pass 1) before verifying they are gone (pass 2), so both
	// PushSecrets transition to Terminating in parallel without ordering
	// constraints between them.
	g.Eventually(func(ig Gomega) {
		for _, key := range []client.ObjectKey{fernetKey, credKey} {
			ps := &esov1alpha1.PushSecret{}
			ig.Expect(c.Get(ctx, key, ps)).To(Succeed(),
				"PushSecret %s should still exist while ESO finalizer is held", key)
			ig.Expect(ps.GetDeletionTimestamp().IsZero()).To(BeFalse(),
				"PushSecret %s should be Terminating after CR deletion", key)
		}
	}, eventuallyTimeout, pollInterval).Should(Succeed())

	clearESOFinalizerFromPushSecret(t, ctx, c, fernetKey)
	clearESOFinalizerFromPushSecret(t, ctx, c, credKey)

	g.Eventually(func(ig Gomega) {
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, fernetKey, &esov1alpha1.PushSecret{}))).
			To(BeTrue(), "fernet-keys-backup PushSecret should be garbage-collected")
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, credKey, &esov1alpha1.PushSecret{}))).
			To(BeTrue(), "credential-keys-backup PushSecret should be garbage-collected")
	}, eventuallyLongTimeout, pollInterval).Should(Succeed())

	// Once both PushSecrets are NotFound, the next requeue drives
	// finalizeOpenBaoSecrets to done=true, releasing the OpenBao finalizer
	// (and the MariaDB finalizer was released earlier in the same termination
	// sequence), so the API server reclaims the Keystone CR from etcd
	g.Eventually(func() bool {
		return apierrors.IsNotFound(c.Get(ctx, ksKey, &keystonev1alpha1.Keystone{}))
	}, eventuallyLongTimeout, pollInterval).Should(BeTrue(),
		"Keystone CR should be removed from etcd after both finalizers release")
}

// TestIntegration_OpenBaoFinalizer_BlockedWhenPushSecretStuck verifies that
// when a backup PushSecret is held Terminating by ESO's cleanup finalizer,
// the reconciler keeps the Keystone CR alive and surfaces SecretsReady=False
// with reason OpenBaoFinalizerBlocked naming the stuck PushSecret. Clearing
// the finalizer then lets the termination complete and the CR is reclaimed
func TestIntegration_OpenBaoFinalizer_BlockedWhenPushSecretStuck(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-openbao-blocked-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	mdbCluster := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "mariadb", Namespace: ns.Name},
	}
	g.Expect(c.Create(ctx, mdbCluster)).To(Succeed(), "create MariaDB cluster CR")
	g.Expect(simulators.SimulateMariaDBReady(ctx, c, client.ObjectKey{Namespace: ns.Name, Name: "mariadb"}, 1)).
		To(Succeed(), "simulate MariaDB cluster ready")

	ks := integrationManagedKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	ksKey := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	fernetKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-fernet-keys-backup", ks.Name)}
	credKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-credential-keys-backup", ks.Name)}

	// Wait for both backup PushSecrets to be provisioned before we attach any
	// finalizer — otherwise the Update below races the reconciler's create.
	for _, key := range []client.ObjectKey{fernetKey, credKey} {
		g.Eventually(func() error {
			return c.Get(ctx, key, &esov1alpha1.PushSecret{})
		}, eventuallyTimeout, pollInterval).Should(Succeed(),
			"PushSecret %s should be provisioned", key)
	}

	// Attach the ESO cleanup finalizer ONLY to fernet-keys-backup so that a
	// subsequent client.Delete flips it into Terminating and stays there —
	// exercising Pass-2 of finalizeOpenBaoSecrets.
	addESOFinalizerToPushSecret(t, ctx, c, fernetKey)

	// Attach only the adoption finalizer to credential-keys-backup so Pass-0
	// of finalizeOpenBaoSecrets proceeds past it — otherwise the reconciler
	// would record WaitingForESOAdoption on credential-keys-backup and never
	// reach Pass-2 on fernet-keys-backup, shadowing the blocked condition
	// this test is meant to assert.
	addESOAdoptionFinalizerToPushSecret(t, ctx, c, credKey)

	g.Expect(c.Delete(ctx, ks)).To(Succeed(), "delete Keystone CR")

	// Because fernet-keys-backup is held Terminating, finalizeOpenBaoSecrets
	// returns done=false and records the blocked condition. The status update
	// persists through updateStatus so operators can see why the Keystone CR
	// has not finished deleting.
	g.Eventually(func(ig Gomega) {
		ksState := &keystonev1alpha1.Keystone{}
		ig.Expect(c.Get(ctx, ksKey, ksState)).To(Succeed())
		cond := meta.FindStatusCondition(ksState.Status.Conditions, "SecretsReady")
		ig.Expect(cond).NotTo(BeNil(), "SecretsReady condition must be present while finalizer is blocked")
		ig.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		ig.Expect(cond.Reason).To(Equal("OpenBaoFinalizerBlocked"))
		ig.Expect(cond.Message).To(ContainSubstring(fernetKey.Name),
			"blocked-condition message should name the stuck PushSecret")
	}, eventuallyLongTimeout, pollInterval).Should(Succeed())

	// The CR must still be present — the finalizer is holding it alive. Prove
	// it is not a stale Get by checking DeletionTimestamp is set.
	ksState := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, ksKey, ksState)).To(Succeed())
	g.Expect(ksState.GetDeletionTimestamp().IsZero()).To(BeFalse(),
		"Keystone CR should be Terminating while openbao finalizer is blocked")
	g.Expect(controllerutil.ContainsFinalizer(ksState, keystoneOpenBaoFinalizer)).To(BeTrue(),
		"openbao finalizer must still be present while blocked on stuck PushSecret")

	// Simulate ESO finishing its kv-v2 purge on both PushSecrets. The API
	// server garbage-collects them, the next reconcile observes them NotFound,
	// and the Keystone CR is reclaimed.
	clearESOFinalizerFromPushSecret(t, ctx, c, fernetKey)
	clearESOFinalizerFromPushSecret(t, ctx, c, credKey)

	g.Eventually(func() bool {
		return apierrors.IsNotFound(c.Get(ctx, ksKey, &keystonev1alpha1.Keystone{}))
	}, eventuallyLongTimeout, pollInterval).Should(BeTrue(),
		"Keystone CR should be removed from etcd after the stuck PushSecret clears")
}

// TestIntegrationKeystone_DeleteRacingESOAdoption exercises the Pass-0
// adoption wait in finalizeOpenBaoSecrets. When a Keystone CR is deleted before ESO has reconciled the
// backup PushSecrets — i.e. before esoPushSecretFinalizer has been
// installed — the operator must NOT issue Delete on those PushSecrets.
// A racing Delete in that window would remove the PushSecret from the API
// server outright, ESO would never observe the DeletionTimestamp, and the
// kv-v2 path in OpenBao would be orphaned (the CI incident in run
// 24842115250 that motivated this fix).
//
// The test walks the three distinct states the handler must traverse:
//
//  1. Racing delete: delete the Keystone CR before adoption. The handler
//     must record SecretsReady=False/Reason=WaitingForESOAdoption and
//     leave both PushSecrets live with zero DeletionTimestamp.
//  2. Adoption: install both ESO finalizers on each PushSecret, matching
//     what ESO would do after draining its workqueue. The handler must
//     now fire Delete (Pass-1), after which both PushSecrets are held
//     Terminating by esoCleanupFinalizer and the condition flips to
//     Reason=OpenBaoFinalizerBlocked.
//  3. Cleanup: clear the ESO finalizers. Both PushSecrets garbage-collect,
//     the next reconcile observes them NotFound, finalizeOpenBaoSecrets
//     returns done=true, and the API server reclaims the Keystone CR.
func TestIntegrationKeystone_DeleteRacingESOAdoption(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-openbao-race-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	mdbCluster := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "mariadb", Namespace: ns.Name},
	}
	g.Expect(c.Create(ctx, mdbCluster)).To(Succeed(), "create MariaDB cluster CR")
	g.Expect(simulators.SimulateMariaDBReady(ctx, c, client.ObjectKey{Namespace: ns.Name, Name: "mariadb"}, 1)).
		To(Succeed(), "simulate MariaDB cluster ready")

	ks := integrationManagedKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	ksKey := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	fernetKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-fernet-keys-backup", ks.Name)}
	credKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-credential-keys-backup", ks.Name)}

	// Both backup PushSecrets must be created first so deletion doesn't race
	// a missing object. We intentionally do NOT install any ESO finalizer
	// here — this is the point of the test: the operator must tolerate the
	// window between PushSecret creation and ESO's first reconcile
	for _, key := range []client.ObjectKey{fernetKey, credKey} {
		g.Eventually(func() error {
			return c.Get(ctx, key, &esov1alpha1.PushSecret{})
		}, eventuallyTimeout, pollInterval).Should(Succeed(),
			"PushSecret %s should be provisioned", key)
	}

	// Wait for the OpenBao finalizer so the subsequent Delete goes through
	// reconcileDeleteOpenBao rather than a straight cascade.
	g.Eventually(func() bool {
		ksState := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, ksKey, ksState); err != nil {
			return false
		}
		return controllerutil.ContainsFinalizer(ksState, keystoneOpenBaoFinalizer)
	}, eventuallyTimeout, pollInterval).Should(BeTrue(),
		"Keystone CR should carry the OpenBao finalizer before delete")

	g.Expect(c.Delete(ctx, ks)).To(Succeed(), "delete Keystone CR before ESO adopts")

	// Stage 1 — racing delete: finalizeOpenBaoSecrets must record
	// WaitingForESOAdoption and MUST NOT issue Delete on either PushSecret.
	// The message must name a concrete unadopted PushSecret so an SRE
	// reading `kubectl describe keystone` can see which resource is
	// blocking the handler.
	g.Eventually(func(ig Gomega) {
		ksState := &keystonev1alpha1.Keystone{}
		ig.Expect(c.Get(ctx, ksKey, ksState)).To(Succeed())
		cond := meta.FindStatusCondition(ksState.Status.Conditions, "SecretsReady")
		ig.Expect(cond).NotTo(BeNil(),
			"SecretsReady condition must be present while adoption is pending")
		ig.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		ig.Expect(cond.Reason).To(Equal("WaitingForESOAdoption"),
			"handler must gate Delete on ESO adoption to avoid orphaning the kv-v2 path")
		ig.Expect(cond.Message).To(SatisfyAny(
			ContainSubstring(fernetKey.Name),
			ContainSubstring(credKey.Name),
		), "adoption-wait message should name the unadopted PushSecret")
	}, eventuallyLongTimeout, pollInterval).Should(Succeed())

	// Both PushSecrets must still be live with zero DeletionTimestamp —
	// this is the core safety property of Pass-0. A single Delete here
	// would be the production bug the fix is guarding against
	for _, key := range []client.ObjectKey{fernetKey, credKey} {
		ps := &esov1alpha1.PushSecret{}
		g.Expect(c.Get(ctx, key, ps)).To(Succeed(),
			"PushSecret %s must still exist during adoption wait", key)
		g.Expect(ps.GetDeletionTimestamp().IsZero()).To(BeTrue(),
			"PushSecret %s must NOT be Terminating during adoption wait — "+
				"a racing Delete here orphans the kv-v2 path", key)
	}

	// The Keystone CR must still be alive — the openbao finalizer is
	// holding it, and that finalizer must not be released while Pass-0
	// is blocking.
	ksState := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, ksKey, ksState)).To(Succeed())
	g.Expect(ksState.GetDeletionTimestamp().IsZero()).To(BeFalse(),
		"Keystone CR should be Terminating while adoption wait holds the finalizer")
	g.Expect(controllerutil.ContainsFinalizer(ksState, keystoneOpenBaoFinalizer)).To(BeTrue(),
		"OpenBao finalizer must still be present while Pass-0 is blocking")
	// Capture the Keystone UID once — the cross-stage event-count assertion
	// at the end of this test runs after the CR has been garbage-collected,
	// so it cannot Get the CR to read the UID at that point.
	ksUID := ksState.UID

	// Across the adoption-wait window (stage 1) the reconciler must emit at
	// most one FinalizingOpenBaoSecrets event — preserving the exactly-once
	// contract. The preceding Eventually already spans well over one
	// commonreconcile.RequeueSecretPolling tick, so any regression that fires
	// the event per requeue would surface as stage1Finalizing>1 here. The
	// exactly-once gate (hasLiveOpenBaoBackupPushSecrets skipping unadopted
	// PushSecrets) means the expected count during stage 1 is 0; ≤1 is the
	// loosest assertion that still catches the per-requeue regression
	stage1Events := &corev1.EventList{}
	g.Expect(c.List(ctx, stage1Events, client.InNamespace(ns.Name))).To(Succeed())
	stage1Finalizing := 0
	for _, e := range stage1Events.Items {
		if e.InvolvedObject.UID == ksState.UID && e.Reason == "FinalizingOpenBaoSecrets" {
			stage1Finalizing++
		}
	}
	g.Expect(stage1Finalizing).To(BeNumerically("<=", 1),
		"FinalizingOpenBaoSecrets must fire at most once across the adoption-wait "+
			"window; a per-requeue emit regresses the exactly-once contract")

	// Stage 2 — adoption: install both ESO finalizers. addESOFinalizerToPushSecret
	// installs esoPushSecretFinalizer (the Pass-0 adoption signal) and
	// esoCleanupFinalizer (the Pass-2 cleanup finalizer), matching the
	// shape ESO leaves on a DeletionPolicy=Delete PushSecret after its
	// first reconcile.
	addESOFinalizerToPushSecret(t, ctx, c, fernetKey)
	addESOFinalizerToPushSecret(t, ctx, c, credKey)

	// The handler must now proceed past Pass-0, fire Delete on both
	// PushSecrets (Pass-1), and — because esoCleanupFinalizer holds them
	// Terminating — surface OpenBaoFinalizerBlocked from Pass-2
	g.Eventually(func(ig Gomega) {
		ksState := &keystonev1alpha1.Keystone{}
		ig.Expect(c.Get(ctx, ksKey, ksState)).To(Succeed())
		cond := meta.FindStatusCondition(ksState.Status.Conditions, "SecretsReady")
		ig.Expect(cond).NotTo(BeNil())
		ig.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		ig.Expect(cond.Reason).To(Equal("OpenBaoFinalizerBlocked"),
			"handler must advance from Pass-0 to Pass-2 once both PushSecrets are adopted")
	}, eventuallyLongTimeout, pollInterval).Should(Succeed())

	for _, key := range []client.ObjectKey{fernetKey, credKey} {
		ps := &esov1alpha1.PushSecret{}
		g.Expect(c.Get(ctx, key, ps)).To(Succeed(),
			"PushSecret %s should still exist while ESO finalizers hold it", key)
		g.Expect(ps.GetDeletionTimestamp().IsZero()).To(BeFalse(),
			"PushSecret %s should be Terminating after Pass-1 Delete", key)
	}

	// Stage 3 — ESO finishes its purge: clear both finalizers. The API
	// server garbage-collects the PushSecrets, Pass-2 observes NotFound,
	// the handler returns done=true, and the API server reclaims the
	// Keystone CR.
	clearESOFinalizerFromPushSecret(t, ctx, c, fernetKey)
	clearESOFinalizerFromPushSecret(t, ctx, c, credKey)

	g.Eventually(func(ig Gomega) {
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, fernetKey, &esov1alpha1.PushSecret{}))).
			To(BeTrue(), "fernet-keys-backup PushSecret should be garbage-collected")
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, credKey, &esov1alpha1.PushSecret{}))).
			To(BeTrue(), "credential-keys-backup PushSecret should be garbage-collected")
	}, eventuallyLongTimeout, pollInterval).Should(Succeed())

	g.Eventually(func() bool {
		return apierrors.IsNotFound(c.Get(ctx, ksKey, &keystonev1alpha1.Keystone{}))
	}, eventuallyLongTimeout, pollInterval).Should(BeTrue(),
		"Keystone CR should be removed from etcd once both PushSecrets GC")

	// Cross-stage bound: across stages 1+2+3, FinalizingOpenBaoSecrets must
	// fire at most twice. The expected count is exactly 1 — emitted once
	// when Pass-0 clears in stage 2 and Pass-1 fires Delete; subsequent
	// requeues see the PushSecrets in Terminating and hasLiveOpenBaoBackup-
	// PushSecrets returns false. The ≤2 bound also catches a staggered-
	// adoption regression where each partial adoption could otherwise
	// trigger a fresh Pass-1 emit. Events are
	// retained namespace-wide and outlive the involved Keystone CR, so the
	// list survives the final GC above; ksUID was captured in stage 1.
	allEvents := &corev1.EventList{}
	g.Expect(c.List(ctx, allEvents, client.InNamespace(ns.Name))).To(Succeed())
	totalFinalizing := 0
	for _, e := range allEvents.Items {
		if e.InvolvedObject.UID == ksUID && e.Reason == "FinalizingOpenBaoSecrets" {
			totalFinalizing++
		}
	}
	g.Expect(totalFinalizing).To(BeNumerically("<=", 2),
		"FinalizingOpenBaoSecrets must fire at most twice across the full "+
			"termination (stages 1+2+3); a per-requeue or per-partial-adoption "+
			"emit regresses the exactly-once contract")
}

// --- field-indexer-driven Secret watch ---

// TestIntegration_SecretEventTriggersReconcileViaIndexer verifies that the
// field indexer registered under KeystoneSecretNameIndexKey wires the
// Secret watch to the Keystone CR end-to-end: after the CR is created and
// the referenced Secrets exist, the reconciler observes the current
// generation via SecretsReady.ObservedGeneration, which is only possible
// when the indexer-backed mapper enqueued at least one reconcile request
func TestIntegration_SecretEventTriggersReconcileViaIndexer(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cc0087-indexer-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	// createPrerequisites creates both the keystone-db and keystone-admin
	// ExternalSecrets + Secrets and simulates ESO sync so SecretsReady can
	// flip to True.
	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	g.Eventually(func(ig Gomega) {
		got := &keystonev1alpha1.Keystone{}
		ig.Expect(c.Get(ctx, key, got)).To(Succeed())
		cond := meta.FindStatusCondition(got.Status.Conditions, "SecretsReady")
		ig.Expect(cond).NotTo(BeNil(),
			"SecretsReady condition should be set once the indexer-backed mapper enqueues a reconcile")
		// ObservedGeneration == Generation proves a reconcile has run
		// against the current spec (/).
		ig.Expect(cond.ObservedGeneration).To(Equal(got.Generation),
			"SecretsReady.ObservedGeneration must match the current Keystone generation")
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"indexer-driven Secret watch must cause the controller to reconcile the Keystone CR")
}

// TestIntegration_UnrelatedSecretDoesNotTriggerReconcile verifies the
// contract of the field indexer: a Secret event whose name is NOT present
// in KeystoneSecretNameIndexKey (i.e. not referenced by spec.database.secretRef.name
// or spec.bootstrap.adminPasswordSecretRef.name) MUST NOT drive a
// mapper-enqueued reconcile of the Keystone CR. Without the indexer the
// mapper would List every Keystone in the namespace and return a request
// for each, so this is the negative counterpart of
// TestIntegration_SecretEventTriggersReconcileViaIndexer.
func TestIntegration_UnrelatedSecretDoesNotTriggerReconcile(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cc0087-unrelated-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	// Drive the CR all the way to Ready=True so subsequent reconciles that
	// *are* triggered still produce no spec/status churn (steady state).
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	// Capture the steady-state ResourceVersion.
	stable := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, stable)).To(Succeed())
	stableRV := stable.ResourceVersion
	g.Expect(stableRV).NotTo(BeEmpty())

	// Create an unrelated Secret — a name NOT referenced by the Keystone CR
	// (keystone-db and keystone-admin are the only referenced names). This
	// Secret shares the namespace but is invisible to the indexer, so the
	// mapper must return no requests for this event.
	unrelated := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "unrelated-secret",
			Namespace: ns.Name,
		},
		Data: map[string][]byte{"key": []byte("value")},
	}
	g.Expect(c.Create(ctx, unrelated)).To(Succeed())

	// DECISION: The controller has periodic requeues that can advance the
	// Keystone's status (and hence ResourceVersion) independently of the
	// Secret event. To isolate the Secret-event contract, we bound the
	// observation window to ~1s — shorter than the controller's periodic
	// requeue cadence — and assert via Consistently that the Keystone's
	// ResourceVersion does not advance because of the unrelated Secret
	// event flowing through the mapper. If this proves flaky in CI, the
	// alternative discussed in the task brief is a sample-at-t0 vs.
	// sample-at-t1 check with ~500ms between samples.
	g.Consistently(func(ig Gomega) {
		got := &keystonev1alpha1.Keystone{}
		ig.Expect(c.Get(ctx, key, got)).To(Succeed())
		ig.Expect(got.ResourceVersion).To(Equal(stableRV),
			"Keystone ResourceVersion must not advance because of an unrelated Secret event")
	}, 1*time.Second, pollInterval/2).Should(Succeed(),
		"unrelated Secret events must not drive mapper-enqueued reconciles through the indexer")
}

// TestIntegration_IndexerRegistrationFailsManagerStartCleanly verifies that
// registerSecretNameIndex returns an error when the same key is registered
// twice against a single FieldIndexer, and that the error message mentions
// the index key so the failure is actionable in manager-startup logs
//
// Controller-runtime's FieldIndexer keys registrations by (GVK, field); a
// second registration for the same key returns an "indexer conflict" error.
// The test does NOT start the manager — IndexField is safely callable on
// the FieldIndexer before Start.
func TestIntegration_IndexerRegistrationFailsManagerStartCleanly(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	// DECISION: we use the minimal testutil helper (SetupMinimalEnvTest) to
	// avoid paying for webhook wiring and controller registration. The
	// helper returns an unstarted manager whose scheme knows the Keystone
	// type, which is all IndexField needs. We intentionally do NOT call
	// mgr.Start(ctx); IndexField is valid pre-Start.
	mgr, ctx, _ := testutil.SetupMinimalEnvTest(t, keystonev1alpha1.AddToScheme)

	indexer := mgr.GetFieldIndexer()

	// First registration must succeed.
	g.Expect(registerSecretNameIndex(ctx, indexer)).To(Succeed(),
		"first registration of KeystoneSecretNameIndexKey must succeed")

	// Second registration with the same key/extractor must fail. Controller-runtime
	// returns an "indexer conflict" error keyed by (GVK, field).
	err := registerSecretNameIndex(ctx, indexer)
	g.Expect(err).To(HaveOccurred(),
		"duplicate registration of KeystoneSecretNameIndexKey must return an error")
	g.Expect(err.Error()).To(ContainSubstring(KeystoneSecretNameIndexKey),
		"error message must mention the index key so manager-startup logs identify the conflict")
}

// --- graceful pod termination / rolling update ---

// TestIntegration_TerminationGracePeriodAppliedToDeployment verifies that user-
// supplied spec.terminationGracePeriodSeconds and spec.preStopSleepSeconds are
// propagated verbatim to the Deployment pod template and keystone
// container's preStop hook.
func TestIntegration_TerminationGracePeriodAppliedToDeployment(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-tgps-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	ks.Spec.Deployment.TerminationGracePeriodSeconds = ptr.To(int64(60))
	ks.Spec.Deployment.PreStopSleepSeconds = ptr.To(int64(10))
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	deploy := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}, deploy)).
		To(Succeed(), "Deployment test-keystone should exist")

	g.Expect(deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).NotTo(BeNil(),
		"terminationGracePeriodSeconds must be set")
	g.Expect(*deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(int64(60)))

	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil(), "keystone container must exist")
	g.Expect(container.Lifecycle).NotTo(BeNil(), "Lifecycle must be set")
	g.Expect(container.Lifecycle.PreStop).NotTo(BeNil(), "PreStop hook must be set")
	g.Expect(container.Lifecycle.PreStop.Exec).NotTo(BeNil(), "PreStop must use exec")
	g.Expect(container.Lifecycle.PreStop.Exec.Command).To(Equal([]string{"/bin/sh", "-c", "sleep 10"}))
}

// TestIntegration_DefaultStrategyAppliedToDeployment verifies that when
// spec.strategy is nil the reconciler applies the default RollingUpdate
// strategy with MaxUnavailable=0 and MaxSurge=1.
func TestIntegration_DefaultStrategyAppliedToDeployment(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-strategy-default-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(ks.Spec.Deployment.Strategy).To(BeNil(), "strategy must be left nil for default test")
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	deploy := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}, deploy)).
		To(Succeed(), "Deployment test-keystone should exist")

	g.Expect(deploy.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
	g.Expect(deploy.Spec.Strategy.RollingUpdate).NotTo(BeNil(), "RollingUpdate must be set")
	g.Expect(deploy.Spec.Strategy.RollingUpdate.MaxUnavailable).NotTo(BeNil())
	g.Expect(*deploy.Spec.Strategy.RollingUpdate.MaxUnavailable).To(Equal(intstr.FromInt(0)))
	g.Expect(deploy.Spec.Strategy.RollingUpdate.MaxSurge).NotTo(BeNil())
	g.Expect(*deploy.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(intstr.FromInt(1)))
}

// TestIntegration_StrategyOverrideAppliedToDeployment verifies that a user-
// supplied spec.strategy is propagated verbatim to the Deployment
func TestIntegration_StrategyOverrideAppliedToDeployment(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-strategy-override-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	ks.Spec.Deployment.Strategy = &appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{
			MaxUnavailable: ptr.To(intstr.FromString("25%")),
			MaxSurge:       ptr.To(intstr.FromString("25%")),
		},
	}
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	deploy := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone"}, deploy)).
		To(Succeed(), "Deployment test-keystone should exist")

	g.Expect(deploy.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
	g.Expect(deploy.Spec.Strategy.RollingUpdate).NotTo(BeNil(), "RollingUpdate must be set")
	g.Expect(deploy.Spec.Strategy.RollingUpdate.MaxUnavailable).NotTo(BeNil())
	g.Expect(*deploy.Spec.Strategy.RollingUpdate.MaxUnavailable).To(Equal(intstr.FromString("25%")))
	g.Expect(deploy.Spec.Strategy.RollingUpdate.MaxSurge).NotTo(BeNil())
	g.Expect(*deploy.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(intstr.FromString("25%")))
}

// TestIntegrationKeystone_PushSecretRemoteKeyIsPerCR verifies that two
// distinct Keystone CRs produce two backup PushSecrets with disjoint,
// fully-segmented RemoteKey values for the fernet-keys
// and credential-keys materials and for the Model B
// bootstrap/admin password material.
//
// Two CR-distinctness axes are exercised for every material:
//   - same namespace, DIFFERENT name (the original guard) — the
//     {name} path segment is what makes the RemoteKeys disjoint; and
//   - SAME name, DIFFERENT namespace (/) — names are
//     identical, so disjointness comes entirely from the {namespace} path
//     segment. This proves the namespace segment is load-bearing and that two
//     same-named Keystones in different namespaces never collide on the remote
//     kv-v2 store.
//
// Regression guard: before, the fernet/credential PushSecrets wrote to
// the shared path openstack/keystone/<material>; before the per-CR
// paths still omitted the namespace segment, so two same-named CRs in
// different namespaces would race on the remote kv-v2 store.
func TestIntegrationKeystone_PushSecretRemoteKeyIsPerCR(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	cases := []struct {
		material    string // kv-v2 leaf segment and PushSecret name suffix
		requirement string // spec requirement this row covers (/)
	}{
		{material: "fernet-keys", requirement: ""},
		{material: "credential-keys", requirement: ""},
	}

	for _, tc := range cases {
		t.Run(tc.material, func(t *testing.T) {
			c, ctx, _ := setupEnvTestWithController(t)

			// Axis 1 — same namespace, different name (original guard):
			// the {name} segment makes the two RemoteKeys disjoint.
			t.Run("same-namespace/different-name", func(t *testing.T) {
				assertFernetCredentialRemoteKeysDisjoint(
					t, ctx, c, tc.material, tc.requirement,
					"keystone-a", "keystone-b", false, /* differentNamespaces */
				)
			})

			// Axis 2 — same name, different namespace with
			// identical names, disjointness comes solely from the {namespace}
			// path segment.
			t.Run("same-name/different-namespace", func(t *testing.T) {
				assertFernetCredentialRemoteKeysDisjoint(t, ctx, c, tc.material, "", "keystone-shared", "keystone-shared", true /* differentNamespaces */)
			})
		})
	}

	// bootstrap/admin (Model B) — same name, different namespace. The admin-password backup PushSecret is Model B only and
	// clobber-safe, so it must be driven through the rotation apply flow.
	t.Run("bootstrap-admin/same-name/different-namespace", func(t *testing.T) {
		assertBootstrapAdminRemoteKeysDisjoint(t)
	})
}

// assertFernetCredentialRemoteKeysDisjoint creates two brownfield Keystone CRs
// (kA, kB), drives each to a full reconciliation, reads the per-material backup
// PushSecret ({name}-{material}-backup) for each, and asserts the two
// openstack/keystone/{namespace}/{name}/{material} RemoteKeys are disjoint and
// per-CR (/). When differentNamespaces is false the two
// CRs share one namespace and disjointness is driven by the {name} segment; when
// true each CR lives in its own GenerateName namespace (with its own
// createPrerequisites) and disjointness is driven by the {namespace} segment —
// every RemoteKey must then still contain its own namespace.
func assertFernetCredentialRemoteKeysDisjoint(
	t *testing.T,
	ctx context.Context,
	c client.Client,
	material, requirement string,
	nameA, nameB string,
	differentNamespaces bool,
) {
	t.Helper()
	g := NewGomegaWithT(t)

	makeNamespace := func() string {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-per-cr-" + material + "-",
		}}
		g.Expect(c.Create(ctx, ns)).To(Succeed())
		createPrerequisites(t, ctx, c, ns.Name)
		return ns.Name
	}

	nsA := makeNamespace()
	nsB := nsA
	if differentNamespaces {
		nsB = makeNamespace()
	}

	// In the shared-namespace axis kA and kB intentionally reuse the
	// namespace-scoped keystone-db and keystone-admin Secret refs created by
	// createPrerequisites: this asserts PushSecret RemoteKey distinctness, not
	// isolation of the read-only credential Secrets.
	kA := integrationBrownfieldKeystone(nameA, nsA)
	kB := integrationBrownfieldKeystone(nameB, nsB)
	g.Expect(c.Create(ctx, kA)).To(Succeed())
	g.Expect(c.Create(ctx, kB)).To(Succeed())

	driveFullReconciliation(t, ctx, c, kA.Name, kA.Namespace)
	driveFullReconciliation(t, ctx, c, kB.Name, kB.Namespace)

	psA := &esov1alpha1.PushSecret{}
	psB := &esov1alpha1.PushSecret{}
	pushSecretName := func(ks *keystonev1alpha1.Keystone) string {
		return ks.Name + "-" + material + "-backup"
	}
	g.Eventually(func() error {
		return c.Get(ctx, client.ObjectKey{Namespace: kA.Namespace, Name: pushSecretName(kA)}, psA)
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Eventually(func() error {
		return c.Get(ctx, client.ObjectKey{Namespace: kB.Namespace, Name: pushSecretName(kB)}, psB)
	}, eventuallyTimeout, pollInterval).Should(Succeed())

	g.Expect(psA.Spec.Data).ToNot(BeEmpty())
	g.Expect(psB.Spec.Data).ToNot(BeEmpty())

	keyA := psA.Spec.Data[0].Match.RemoteRef.RemoteKey
	keyB := psB.Spec.Data[0].Match.RemoteRef.RemoteKey

	wantA := "openstack/keystone/" + kA.Namespace + "/" + kA.Name + "/" + material
	wantB := "openstack/keystone/" + kB.Namespace + "/" + kB.Name + "/" + material

	g.Expect(keyA).To(Equal(wantA),
		kA.Name+" RemoteKey must embed namespace and CR name ("+requirement+")")
	g.Expect(keyB).To(Equal(wantB),
		kB.Name+" RemoteKey must embed namespace and CR name ("+requirement+")")
	g.Expect(keyA).ToNot(Equal(keyB),
		"RemoteKeys must be disjoint per-CR to prevent concurrent write collision")

	// Whichever axis distinguishes the two CRs, both segments must be present
	// in each RemoteKey; for the same-name/different-namespace axis the
	// {namespace} segment is the sole source of disjointness.
	g.Expect(keyA).To(ContainSubstring(kA.Namespace))
	g.Expect(keyA).To(ContainSubstring(kA.Name))
	g.Expect(keyB).To(ContainSubstring(kB.Namespace))
	g.Expect(keyB).To(ContainSubstring(kB.Name))
}

// assertBootstrapAdminRemoteKeysDisjoint brings up two SAME-name Model B
// Keystones in two DIFFERENT namespaces, drives the scheduled admin-password
// rotation apply flow in each so the clobber-safe bootstrap/admin backup
// PushSecret is ensured, then asserts the two
// bootstrap/{namespace}/{name}/admin RemoteKeys are per-CR and disjoint with
// the {namespace} segment as the sole source of disjointness.
//
// The bootstrap/admin PushSecret is withheld until the push-source Secret holds
// a valid (>=32-byte) password, so each CR must be driven through the same
// staging/commit sequence as TestIntegration_PasswordRotation_ApplyCommitsAndPushes.
func assertBootstrapAdminRemoteKeysDisjoint(t *testing.T) {
	t.Helper()
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	const sharedName = "keystone-shared"

	// driveAdminPasswordBackup stands up one Model B Keystone named sharedName
	// in its own namespace, drives the rotation apply flow, and returns the
	// RemoteKey of the resulting bootstrap/admin backup PushSecret.
	driveAdminPasswordBackup := func() (string, string) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-per-cr-bootstrap-admin-",
		}}
		g.Expect(c.Create(ctx, ns)).To(Succeed())
		createPrerequisites(t, ctx, c, ns.Name)

		ks := integrationBrownfieldKeystoneWithPasswordRotation(sharedName, ns.Name, "0 0 1 * *")
		g.Expect(c.Create(ctx, ks)).To(Succeed())
		driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

		// Simulate the CronJob run: stage a fresh >=32-byte password + completion
		// annotation so the operator commits it onto the push-source Secret and,
		// once that holds a valid password, ensures the clobber-safe PushSecret
		// (mirrors TestIntegration_PasswordRotation_ApplyCommitsAndPushes).
		const newPassword = "rotated-admin-password-0123456789abcdef" // 39 bytes >= 32 minimum
		stagingKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name + "-admin-password-rotation"}
		g.Expect(cronJobStrategicMergePatch(ctx, c, stagingKey, map[string][]byte{
			adminPasswordSecretKey: []byte(newPassword),
		})).To(Succeed(), "stage CronJob rotation output onto the staging Secret")

		pushSourceKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name + "-admin-password-next"}
		g.Eventually(func(ig Gomega) {
			got := &corev1.Secret{}
			ig.Expect(c.Get(ctx, pushSourceKey, got)).To(Succeed())
			ig.Expect(got.Data).To(HaveKeyWithValue(adminPasswordSecretKey, []byte(newPassword)))
			ig.Expect(got.Annotations).To(HaveKey(RotationCompletedAnnotation))
		}, eventuallyTimeout, pollInterval).Should(Succeed(),
			"push-source Secret should receive the rotated password and completion annotation")

		pushSecretKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name + "-admin-password-backup"}
		ps := &esov1alpha1.PushSecret{}
		g.Eventually(func() error {
			return c.Get(ctx, pushSecretKey, ps)
		}, eventuallyTimeout, pollInterval).Should(Succeed(),
			"bootstrap/admin PushSecret should be ensured once the push-source holds a valid password")
		g.Expect(ps.Spec.Data).To(HaveLen(1))

		key := ps.Spec.Data[0].Match.RemoteRef.RemoteKey
		g.Expect(key).To(Equal(fmt.Sprintf("bootstrap/%s/%s/admin", ks.Namespace, ks.Name)),
			"RemoteKey must be the per-CR OpenBao path bootstrap/{namespace}/{name}/admin")
		return key, ns.Name
	}

	keyA, nsA := driveAdminPasswordBackup()
	keyB, nsB := driveAdminPasswordBackup()

	g.Expect(nsA).ToNot(Equal(nsB), "the two same-name Keystones must live in different namespaces")
	g.Expect(keyA).To(ContainSubstring(nsA),
		"each bootstrap/admin RemoteKey must embed its own namespace")
	g.Expect(keyB).To(ContainSubstring(nsB),
		"each bootstrap/admin RemoteKey must embed its own namespace")
	g.Expect(keyA).ToNot(Equal(keyB),
		"bootstrap/admin RemoteKeys for two same-name CRs must be disjoint via the namespace segment")
}

// --- Sub-resource rename to bare CR name ---

// TestIntegration_ReconcileProducesRenamedSubResources end-to-end-validates
// that after a full reconciliation the operator emits every sub-resource at
// `<cr-name>` (no `-api` suffix). Symmetric with the per-builder unit tests
// (`TestBuildKeystoneDeployment_NameMatchesCR`, etc.) but exercises the live
// reconciler against envtest so any future regression in name composition is
// caught at the integration layer.
func TestIntegration_ReconcileProducesRenamedSubResources(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cc0095-rename-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// All operator-managed sub-resources must exist under the bare CR name.
	bareKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}

	g.Expect(c.Get(ctx, bareKey, &appsv1.Deployment{})).
		To(Succeed(), "Deployment must exist at <cr-name>")
	g.Expect(c.Get(ctx, bareKey, &corev1.Service{})).
		To(Succeed(), "Service must exist at <cr-name>")
	g.Expect(c.Get(ctx, bareKey, &policyv1.PodDisruptionBudget{})).
		To(Succeed(), "PodDisruptionBudget must exist at <cr-name>")
}

// TestIntegration_FreshReconcileEmitsNoLegacyApiSuffixedResources pins the
// post-rename steady state: starting from an empty namespace, a fresh
// reconcile must not emit any operator-managed sub-resource at the legacy
// `<cr-name>-api` name. // keystone-api-legacy: pre-rename name referenced for traceability.
// A regression here would either re-introduce the `-api` suffix in a builder,
// or leave dual-writes after a partial revert — both visible to live clients
//
// This test does NOT exercise upgrade-from-pre-existing orphan cleanup: it
// never pre-seeds legacy `<cr-name>-api` Deployment/Service/PDB, // keystone-api-legacy: pre-rename name referenced for traceability.
// so it cannot detect orphan persistence on a real upgrade path. See
// docs/reference/keystone-upgrade-flow.md for the manual cleanup runbook
// that currently covers that scenario.
func TestIntegration_FreshReconcileEmitsNoLegacyApiSuffixedResources(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cc0095-noorphans-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	legacyKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name + "-api"}

	err := c.Get(ctx, legacyKey, &appsv1.Deployment{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"no legacy <cr-name>-api Deployment must exist after reconcile ") // keystone-api-legacy: assertion pins absence of the pre-rename name.

	err = c.Get(ctx, legacyKey, &corev1.Service{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"no legacy <cr-name>-api Service must exist after reconcile ") // keystone-api-legacy: assertion pins absence of the pre-rename name.

	err = c.Get(ctx, legacyKey, &policyv1.PodDisruptionBudget{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"no legacy <cr-name>-api PodDisruptionBudget must exist after reconcile ") // keystone-api-legacy: assertion pins absence of the pre-rename name.
}

// --- Task 7.1: Metrics endpoint exposes Keystone operator collectors ---

// TestMetricsEndpointServesKeystoneOperatorCollectors proves the Keystone
// operator's Prometheus collectors are reachable in Prometheus text format on
// the controller-runtime metrics registry that the operator's metrics server
// would serve in production.
func TestMetricsEndpointServesKeystoneOperatorCollectors(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cc0089-metrics-endpoint-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	// Drive at least one full reconcile so that duration histogram samples
	// (and other collectors) are populated and observable by a scrape.
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// DECISION: the envtest manager runs with metrics BindAddress="0", which
	// disables the manager's metrics HTTP server. We therefore cannot scrape
	// mgr.GetMetricsServer() directly. Instead we serve the same registry
	// the production metrics server uses — controller-runtime's package-level
	// ctrlmetrics.Registry — through promhttp.HandlerFor via httptest. This
	// is contract-equivalent because the production metrics server wraps the
	// exact same Registry, so any series visible here is visible at the
	// real /metrics endpoint.
	srv := httptest.NewServer(promhttp.HandlerFor(ctrlmetrics.Registry, promhttp.HandlerOpts{}))
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/metrics", nil)
	g.Expect(err).NotTo(HaveOccurred(), "build /metrics request")

	resp, err := http.DefaultClient.Do(req)
	g.Expect(err).NotTo(HaveOccurred(), "GET /metrics")
	defer func() { _ = resp.Body.Close() }()

	g.Expect(resp.StatusCode).To(Equal(http.StatusOK), "/metrics should return 200")

	body, err := io.ReadAll(resp.Body)
	g.Expect(err).NotTo(HaveOccurred(), "read /metrics body")

	g.Expect(string(body)).To(ContainSubstring(
		"# TYPE keystone_operator_reconcile_duration_seconds histogram",
	),
		"Prometheus text exposition must declare the reconcile duration histogram")
}

// --- Task 7.2: Reconcile errors counter increments on induced failure ---

// The unit test that addresses Task 7.2 lives next to the other testReconciler
// pattern tests in keystone_controller_test.go, where it can use a fake client
// with interceptor.Funcs to inject a deterministic error from
// reconcileDBConnectionSecret. The interceptor approach is independent of
// whether the controller materializes the derived Secret via Update or
// Server-Side Apply, so it survives a future SSA migration without silently
// passing for the wrong reason (I-001 review feedback).
//
// See: TestReconcileErrorsTotalIncrementsOnInducedFailure in
// keystone_controller_test.go.

// --- spec.logging end-to-end roll/no-op behaviour ---

// configVolumeConfigMapName extracts the ConfigMap name backing the "config"
// volume on the keystone Deployment pod template. The reconciler always
// emits the keystone-config ConfigMap as a volume named "config" so this
// helper can be relied on by the logging tests below to detect a
// content-hash-driven roll.
func configVolumeConfigMapName(deploy *appsv1.Deployment) string {
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Name == "config" && v.ConfigMap != nil {
			return v.ConfigMap.Name
		}
	}
	return ""
}

// TestIntegration_LoggingDebugTogglesRollsConfigMapAndDeployment verifies
// that toggling spec.logging.debug from false to true causes the keystone
// config ConfigMap to be re-emitted under a new content-hashed name and
// that the Deployment's "config" volume is rewritten to reference the new
// ConfigMap. This is the end-to-end "logging change rolls the pod" guarantee
// that promises.
//
// The check on the new ConfigMap's keystone.conf data confirms the toggle
// actually flowed through the renderer (debug=true), not just that some
// arbitrary ConfigMap rewrite happened.
func TestIntegration_LoggingDebugTogglesRollsConfigMapAndDeployment(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cc0098-logging-roll-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Default LoggingSpec materialised by the webhook: Debug=false. We rely on
	// the defaulting webhook here (no explicit ks.Spec.Logging) so the test
	// also pins the contract that the webhook-emitted baseline produces a
	// stable starting ConfigMap.
	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	deployKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	deploy := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, deployKey, deploy)).To(Succeed(), "Deployment must exist after Ready=True")

	initialCMName := configVolumeConfigMapName(deploy)
	g.Expect(initialCMName).To(HavePrefix(fmt.Sprintf("%s-config-", ks.Name)),
		"initial config volume must reference a hashed config ConfigMap")
	initialGen := deploy.Generation

	// Patch spec.logging.debug to true. Use the typed Update path consistent
	// with TestIntegration_PDBUpdatedOnReplicaChange / TestIntegration_HPAMaxReplicasUpdated.
	updated := &keystonev1alpha1.Keystone{}
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	g.Expect(c.Get(ctx, key, updated)).To(Succeed())
	if updated.Spec.Logging == nil {
		updated.Spec.Logging = &keystonev1alpha1.LoggingSpec{Format: "text", Level: "INFO"}
	}
	updated.Spec.Logging.Debug = ptr.To(true)
	g.Expect(c.Update(ctx, updated)).To(Succeed())

	// The spec change makes the keystone-config ConfigMap re-emit under a new
	// hashed name, which mutates the db_sync and schema-check pod specs (their
	// "config" volume points at the new ConfigMap). RunJob detects the changed
	// pod-spec hash, deletes the completed Jobs, and re-creates them — the
	// reconciler then blocks on DBSyncInProgress until the replacements
	// complete. Drive both replacement Jobs to completion so reconcileDatabase
	// proceeds and reconcileDeployment is reached.
	dbSyncKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-db-sync", ks.Name)}
	g.Eventually(func(ig Gomega) {
		j := &batchv1.Job{}
		ig.Expect(c.Get(ctx, dbSyncKey, j)).To(Succeed(), "replacement db-sync Job should appear")
		ig.Expect(j.Status.Conditions).To(BeEmpty(), "replacement db-sync Job should not yet be marked complete")
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Expect(simulators.SimulateJobComplete(ctx, c, dbSyncKey)).To(Succeed(), "simulate replacement db-sync Job completion")

	schemaCheckKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-schema-check", ks.Name)}
	g.Eventually(func(ig Gomega) {
		j := &batchv1.Job{}
		ig.Expect(c.Get(ctx, schemaCheckKey, j)).To(Succeed(), "replacement schema-check Job should appear")
		ig.Expect(j.Status.Conditions).To(BeEmpty(), "replacement schema-check Job should not yet be marked complete")
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Expect(simulators.SimulateJobComplete(ctx, c, schemaCheckKey)).To(Succeed(), "simulate replacement schema-check Job completion")

	// Eventually the Deployment's config volume should reference a new
	// ConfigMap (content-hashed name changes because debug=true alters the
	// rendered keystone.conf).
	var newCMName string
	g.Eventually(func(ig Gomega) {
		d := &appsv1.Deployment{}
		ig.Expect(c.Get(ctx, deployKey, d)).To(Succeed())
		name := configVolumeConfigMapName(d)
		ig.Expect(name).NotTo(BeEmpty(), "config volume must remain present")
		ig.Expect(name).NotTo(Equal(initialCMName),
			"toggling spec.logging.debug must rewrite the Deployment's config volume to a new hashed ConfigMap")
		newCMName = name
	}, eventuallyTimeout, pollInterval).Should(Succeed())

	// The Deployment's pod template was rewritten; its generation must have
	// advanced. A new ReplicaSet would roll on a real cluster.
	g.Expect(c.Get(ctx, deployKey, deploy)).To(Succeed())
	g.Expect(deploy.Generation).To(BeNumerically(">", initialGen),
		"Deployment.Generation must advance when the config volume rolls")

	// The new ConfigMap must exist and carry debug=true in keystone.conf,
	// proving the toggle flowed through the renderer end-to-end.
	newCM := &corev1.ConfigMap{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: newCMName}, newCM)).
		To(Succeed(), "new hashed ConfigMap referenced by the rolled Deployment must exist")
	g.Expect(newCM.Data["keystone.conf"]).To(ContainSubstring("debug = true"),
		"rolled ConfigMap must carry the toggled spec.logging.debug=true")
}

// TestIntegration_LoggingNoOpReconcileDoesNotRollDeployment is the stability
// companion to TestIntegration_LoggingDebugTogglesRollsConfigMapAndDeployment:
// once the Deployment+ConfigMap are stable, a no-op reconcile (re-Update with
// an identical spec) MUST NOT rewrite the Deployment's config volume or
// advance Deployment.Generation. This pins the idempotence guarantee under
// logging-driven config rolls fire only on actual logging changes,
// not on routine reconciles.
func TestIntegration_LoggingNoOpReconcileDoesNotRollDeployment(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cc0098-logging-noop-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	// Pin an explicit LoggingSpec so a re-Update with the same spec is a true
	// no-op (rather than relying on the webhook to materialise the same
	// defaults each round-trip).
	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	ks.Spec.Logging = &keystonev1alpha1.LoggingSpec{
		Format: "text",
		Level:  "INFO",
		Debug:  ptr.To(false),
	}
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	deployKey := client.ObjectKey{Namespace: ns.Name, Name: ks.Name}
	deploy := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, deployKey, deploy)).To(Succeed(), "Deployment must exist after Ready=True")

	stableCMName := configVolumeConfigMapName(deploy)
	g.Expect(stableCMName).To(HavePrefix(fmt.Sprintf("%s-config-", ks.Name)),
		"stable config volume must reference a hashed config ConfigMap")
	stableGen := deploy.Generation

	// DECISION: there is no operator-supported "force reconcile" knob that is
	// guaranteed to be a true no-op (changing an annotation enqueues a
	// reconcile but is itself a metadata mutation). To exercise the no-op
	// path we re-Get and re-Update the Keystone with an identical spec —
	// this round-trips through the API server, advances ResourceVersion,
	// and triggers a reconcile via the controller's CR watch, but
	// metadata.generation MUST stay constant because no spec field changed.
	// We then assert the Deployment's config volume reference and generation
	// are unchanged via Consistently over a short observation window
	// (shorter than the controller's periodic requeue cadence) — the
	// counterpart to TestIntegration_UnrelatedSecretDoesNotTriggerReconcile.
	current := &keystonev1alpha1.Keystone{}
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	g.Expect(c.Get(ctx, key, current)).To(Succeed())
	preGeneration := current.Generation
	g.Expect(c.Update(ctx, current)).To(Succeed(),
		"re-Update with the same spec must succeed (no-op reconcile path)")

	// Sanity: the Keystone's spec generation must NOT advance (nothing in
	// .spec changed). Without this guard the test would silently degenerate
	// into a "did spec change" check.
	post := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, post)).To(Succeed())
	g.Expect(post.Generation).To(Equal(preGeneration),
		"Keystone.Generation must not advance on a no-op spec re-Update")

	// The Deployment's config volume name and generation must remain stable
	// across the no-op reconcile window.
	g.Consistently(func(ig Gomega) {
		d := &appsv1.Deployment{}
		ig.Expect(c.Get(ctx, deployKey, d)).To(Succeed())
		ig.Expect(configVolumeConfigMapName(d)).To(Equal(stableCMName),
			"no-op reconcile must NOT rewrite the Deployment's config volume")
		ig.Expect(d.Generation).To(Equal(stableGen),
			"no-op reconcile must NOT advance Deployment.Generation")
	}, 2*time.Second, pollInterval).Should(Succeed(),
		"no-op spec reconcile must be idempotent on the Deployment pod template")
}

// TestIntegration_DatabaseTLS_CertificateLifecycle verifies:
// applying a managed-mode Keystone CR with spec.database.tls.enabled=true
// causes the reconciler to issue a cert-manager Certificate named
// "<name>-db-client" owned by the Keystone CR. cert-manager itself is not
// running in envtest, so the Certificate never becomes Ready — the test
// therefore asserts that DatabaseTLSReady reaches False/CertificatePending
// (the well-defined waiting state), not the eventual Issued state.
func TestIntegration_DatabaseTLS_CertificateLifecycle(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "dbtls-lifecycle"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed(), "create namespace")
	createPrerequisites(t, ctx, c, ns.Name)

	// Managed-mode CR with DB TLS enabled. The CRD CEL rule + admission
	// webhook (/) require both *SecretRef.Name fields
	// to be set when tls.enabled is true; the *Secret objects themselves do
	// not need to exist for reconcileDatabaseTLS, which only emits the
	// Certificate spec and never reads the Secret bytes.
	ks := integrationManagedKeystone("test-keystone", ns.Name)
	ks.Spec.Database.TLS = &commonv1.DatabaseTLSSpec{
		Mode:                "verify-full",
		CABundleSecretRef:   commonv1.SecretRefSpec{Name: "openstack-db-server-ca"},
		ClientCertSecretRef: commonv1.SecretRefSpec{Name: "test-keystone-db-client"},
	}
	g.Expect(c.Create(ctx, ks)).To(Succeed(), "create TLS-enabled Keystone CR")
	key := types.NamespacedName{Namespace: ns.Name, Name: "test-keystone"}

	// 1. The cert-manager Certificate must appear and be controller-owned by
	//    the Keystone CR.
	certKey := types.NamespacedName{Namespace: ns.Name, Name: "test-keystone-db-client"}
	g.Eventually(func(ig Gomega) {
		cert := &certmanagerv1.Certificate{}
		ig.Expect(c.Get(ctx, certKey, cert)).To(Succeed())
		ig.Expect(cert.Spec.SecretName).To(Equal("test-keystone-db-client"))
		ig.Expect(cert.Spec.IssuerRef.Name).To(Equal(dbCAIssuerName))
		ig.Expect(cert.Spec.IssuerRef.Kind).To(Equal("ClusterIssuer"))
		ig.Expect(cert.Spec.Usages).To(ContainElement(certmanagerv1.UsageClientAuth))
		owner := metav1.GetControllerOf(cert)
		ig.Expect(owner).NotTo(BeNil(), "Certificate must have a controller ownerRef")
		ig.Expect(owner.Name).To(Equal("test-keystone"))
		ig.Expect(owner.Kind).To(Equal("Keystone"))
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"cert-manager Certificate must be created and owned by the Keystone CR")

	// 2. DatabaseTLSReady must reach False with reason CertificatePending —
	//    cert-manager is not running in envtest so the Certificate never
	//    becomes Ready; the operator must report the pending state honestly.
	cond := waitForCondition(t, ctx, c, key, conditionTypeDatabaseTLSReady, metav1.ConditionFalse, eventuallyTimeout)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(reasonCertificatePending),
		"DatabaseTLSReady reason must be CertificatePending while the Certificate has no Ready=True status")
}

// --- Task 3.1 admin-password rotation cutover ---

// TestIntegration_AdminPasswordRotationCutover verifies the end-to-end rotation
// cutover under envtest once a Keystone CR is Ready, rotating
// the keystone-admin Secret's `password` makes the operator detect the stale
// bootstrap Job (its cobaltcore.c5c3.io/admin-password-hash no longer matches), delete
// it, and recreate a bootstrap Job carrying the new SHA-256 digest. Completing the
// recreated Job drives BootstrapReady and Ready back to True.
func TestIntegration_AdminPasswordRotationCutover(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-adminpw-rotate-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	// Reach Ready=True with the initial admin password ("admin-password").
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	bootstrapKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-bootstrap", ks.Name)}

	// Capture the initial bootstrap Job UID and confirm it carries the OLD hash.
	oldJob := &batchv1.Job{}
	g.Expect(c.Get(ctx, bootstrapKey, oldJob)).To(Succeed())
	oldUID := oldJob.UID
	g.Expect(oldUID).NotTo(BeEmpty())
	oldSum := sha256.Sum256([]byte("admin-password"))
	g.Expect(oldJob.Spec.Template.ObjectMeta.Annotations).To(HaveKeyWithValue(
		adminPasswordHashAnnotation, hex.EncodeToString(oldSum[:]),
	),
		"initial bootstrap Job must carry the initial admin-password hash")

	// Rotate the admin password by updating the keystone-admin Secret directly,
	// simulating an ESO Owner-policy write of a new OpenBao value.
	const newPassword = "rotated-admin-password"
	adminSecret := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "keystone-admin"}, adminSecret)).To(Succeed())
	adminSecret.Data["password"] = []byte(newPassword)
	g.Expect(c.Update(ctx, adminSecret)).To(Succeed())
	newSum := sha256.Sum256([]byte(newPassword))
	newHash := hex.EncodeToString(newSum[:])

	// The operator must delete the stale bootstrap Job and recreate it with a
	// fresh UID and the NEW admin-password hash.
	g.Eventually(func(ig Gomega) {
		j := &batchv1.Job{}
		ig.Expect(c.Get(ctx, bootstrapKey, j)).To(Succeed())
		ig.Expect(j.UID).NotTo(Equal(oldUID),
			"rotated password must recreate the bootstrap Job with a new UID")
		ig.Expect(j.Spec.Template.ObjectMeta.Annotations).To(HaveKeyWithValue(
			adminPasswordHashAnnotation, newHash,
		),
			"recreated bootstrap Job must carry the rotated admin-password hash")
	}, eventuallyTimeout, pollInterval).Should(Succeed())

	// Completing the recreated Job drives BootstrapReady and Ready back to True.
	g.Expect(simulators.SimulateJobComplete(ctx, c, bootstrapKey)).To(Succeed())
	waitForCondition(t, ctx, c, key, "BootstrapReady", metav1.ConditionTrue, eventuallyTimeout)
	waitForCondition(t, ctx, c, key, "Ready", metav1.ConditionTrue, eventuallyTimeout)
}

// --- Task 3.2 admin-password no-churn ---

// TestIntegration_AdminPasswordUnchangedNoChurn verifies that re-reconciling a
// Ready Keystone WITHOUT rotating the admin password does not churn the bootstrap
// Job: its UID stays stable and Ready stays True. This guards
// the idempotent half of the rotation gate — an unchanged password must not
// recreate the Job.
func TestIntegration_AdminPasswordUnchangedNoChurn(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-adminpw-nochurn-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	bootstrapKey := client.ObjectKey{Namespace: ns.Name, Name: fmt.Sprintf("%s-bootstrap", ks.Name)}

	// Capture the completed bootstrap Job UID.
	bootstrapJob := &batchv1.Job{}
	g.Expect(c.Get(ctx, bootstrapKey, bootstrapJob)).To(Succeed())
	stableUID := bootstrapJob.UID
	g.Expect(stableUID).NotTo(BeEmpty())

	// Re-trigger reconciliation WITHOUT touching the admin Secret by annotating
	// the Keystone CR (a metadata-only update enqueues the CR via the For() watch
	// and does not advance .Generation). The admin password is unchanged, so the
	// bootstrap Job's admin-password hash still matches and the Job must NOT be
	// recreated.
	current := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, current)).To(Succeed())
	if current.Annotations == nil {
		current.Annotations = map[string]string{}
	}
	current.Annotations["test.c5c3.io/nudge"] = "1"
	g.Expect(c.Update(ctx, current)).To(Succeed())

	// Across the reconcile window the bootstrap Job UID must remain stable and
	// Ready must stay True — no delete/recreate churn.
	g.Consistently(func(ig Gomega) {
		j := &batchv1.Job{}
		ig.Expect(c.Get(ctx, bootstrapKey, j)).To(Succeed())
		ig.Expect(j.UID).To(Equal(stableUID),
			"unchanged admin password must not recreate the bootstrap Job")

		ksState := &keystonev1alpha1.Keystone{}
		ig.Expect(c.Get(ctx, key, ksState)).To(Succeed())
		ig.Expect(meta.IsStatusConditionTrue(ksState.Status.Conditions, "Ready")).To(BeTrue(),
			"Ready must stay True when the admin password is unchanged")
	}, 3*time.Second, pollInterval).Should(Succeed())
}

// --- Model B: scheduled admin-password rotation envtest coverage ---

// integrationBrownfieldKeystoneWithPasswordRotation returns a brownfield Keystone
// CR with Model B scheduled admin-password rotation enabled, mirroring integrationBrownfieldKeystoneWithTrustFlush. PasswordLength
// is pinned to DefaultPasswordRotationLength so the generated-password length the
// CronJob is told to produce — and the operator-side validation floor — are
// deterministic in envtest regardless of whether the defaulting webhook runs.
func integrationBrownfieldKeystoneWithPasswordRotation(name, namespace, schedule string) *keystonev1alpha1.Keystone {
	ks := integrationBrownfieldKeystone(name, namespace)
	ks.Spec.PasswordRotation = &keystonev1alpha1.PasswordRotationSpec{
		Enabled:        true,
		Schedule:       schedule,
		PasswordLength: keystonev1alpha1.DefaultPasswordRotationLength,
	}
	return ks
}

// TestIntegration_PasswordRotation_CronJobShape verifies the scheduled
// admin-password rotation CronJob's shape end-to-end through the API server
// once a rotation-enabled Keystone reaches Ready,
// the operator creates <name>-admin-password-rotate carrying the spec schedule,
// the rotate-script command, SECRET_NAME pointing at the staging Secret (never
// the push-source Secret), and a fieldRef SECRET_NAMESPACE, and reports
// PasswordRotationReady=True / PasswordRotationConfigured.
func TestIntegration_PasswordRotation_CronJobShape(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-pwrotate-shape-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	const schedule = "0 0 1 * *"
	ks := integrationBrownfieldKeystoneWithPasswordRotation("test-keystone", ns.Name, schedule)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// The rotation CronJob must appear.
	cronJobKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-rotate"}
	cronJob := &batchv1.CronJob{}
	g.Eventually(func() error {
		return c.Get(ctx, cronJobKey, cronJob)
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"admin-password rotation CronJob should appear")

	// Schedule mirrors spec.passwordRotation.schedule.
	g.Expect(cronJob.Spec.Schedule).To(Equal(schedule),
		"CronJob schedule must match spec.passwordRotation.schedule")

	// Suspend defaults to false.
	g.Expect(cronJob.Spec.Suspend).NotTo(BeNil())
	g.Expect(*cronJob.Spec.Suspend).To(BeFalse(), "CronJob must not be suspended by default")

	// Container shape: single container, rotate-script command.
	podSpec := cronJob.Spec.JobTemplate.Spec.Template.Spec
	g.Expect(podSpec.Containers).To(HaveLen(1))
	container := podSpec.Containers[0]
	g.Expect(container.Name).To(Equal("admin-password-rotate"))
	g.Expect(container.Command).To(Equal([]string{"/scripts/admin_password_rotate.sh"}))

	// Env: SECRET_NAME points at the staging Secret; SECRET_NAMESPACE is a
	// fieldRef to the pod namespace.
	envMap := map[string]corev1.EnvVar{}
	for _, e := range container.Env {
		envMap[e.Name] = e
	}
	g.Expect(envMap["SECRET_NAME"].Value).To(Equal("test-keystone-admin-password-rotation"),
		"SECRET_NAME must point at the staging Secret, never the push-source Secret")
	secretNamespaceEnv, ok := envMap["SECRET_NAMESPACE"]
	g.Expect(ok).To(BeTrue(), "SECRET_NAMESPACE env must be set")
	g.Expect(secretNamespaceEnv.ValueFrom).NotTo(BeNil())
	g.Expect(secretNamespaceEnv.ValueFrom.FieldRef).NotTo(BeNil())
	g.Expect(secretNamespaceEnv.ValueFrom.FieldRef.FieldPath).To(Equal("metadata.namespace"))

	// ServiceAccount, commonLabels, and ownerRef.
	g.Expect(podSpec.ServiceAccountName).To(Equal("test-keystone-admin-password-rotate"))
	g.Expect(cronJob.Labels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(cronJob.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(cronJob.OwnerReferences).To(HaveLen(1))
	g.Expect(cronJob.OwnerReferences[0].Name).To(Equal("test-keystone"))

	// PasswordRotationReady=True with reason PasswordRotationConfigured.
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	cond := waitForCondition(t, ctx, c, key, "PasswordRotationReady", metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal("PasswordRotationConfigured"))
}

// TestIntegration_PasswordRotation_SuspendTruePreservesSiblings verifies that
// setting spec.passwordRotation.suspend=true pauses the CronJob
// (*spec.Suspend becomes true) WITHOUT deleting it or any sibling resource and
// without altering the schedule. Suspend is the operator's
// supported way to pause rotation; it must never tear down Model B resources.
func TestIntegration_PasswordRotation_SuspendTruePreservesSiblings(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-pwrotate-suspend-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	const schedule = "0 0 1 * *"
	ks := integrationBrownfieldKeystoneWithPasswordRotation("test-keystone", ns.Name, schedule)
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	cronJobKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-rotate"}
	g.Eventually(func() error {
		return c.Get(ctx, cronJobKey, &batchv1.CronJob{})
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "rotation CronJob should exist before suspend")

	// Pause via spec.passwordRotation.suspend=true.
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, updated)).To(Succeed())
	updated.Spec.PasswordRotation.Suspend = true
	g.Expect(c.Update(ctx, updated)).To(Succeed())

	// *spec.Suspend must become true while the CronJob is preserved.
	cj := &batchv1.CronJob{}
	g.Eventually(func() bool {
		if err := c.Get(ctx, cronJobKey, cj); err != nil {
			return false
		}
		return cj.Spec.Suspend != nil && *cj.Spec.Suspend
	}, eventuallyTimeout, pollInterval).Should(BeTrue(),
		"CronJob *spec.Suspend should become true and the CronJob must be preserved")
	g.Expect(cj.Spec.Schedule).To(Equal(schedule),
		"toggling spec.passwordRotation.suspend must not change the schedule")

	// Every sibling resource must survive suspend — pausing is not teardown
	g.Consistently(func(ig Gomega) {
		ig.Expect(c.Get(ctx, cronJobKey, &batchv1.CronJob{})).To(Succeed(), "CronJob preserved")
		ig.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-rotation"}, &corev1.Secret{})).
			To(Succeed(), "staging Secret preserved")
		ig.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-next"}, &corev1.Secret{})).
			To(Succeed(), "push-source Secret preserved")
		ig.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-rotate"}, &corev1.ServiceAccount{})).
			To(Succeed(), "ServiceAccount preserved")
	}, 2*time.Second, pollInterval).Should(Succeed(),
		"suspend must pause the CronJob without deleting any sibling resource")

	// Still reported ready while paused.
	cond := waitForCondition(t, ctx, c, key, "PasswordRotationReady", metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal("PasswordRotationConfigured"))
}

// TestIntegration_PasswordRotation_ApplyCommitsAndPushes drives the full Model B
// apply flow in envtest the operator
// creates the empty push-source Secret and withholds the PushSecret while it is
// empty; the test simulates the CronJob PATCHing a fresh password + completion
// annotation onto the staging Secret; the reconciler commits the password onto
// the push-source Secret, deletes staging, emits AdminPasswordRotated, and — now
// that the push-source holds a valid password — ensures the clobber-safe
// PushSecret targeting the per-CR OpenBao path.
func TestIntegration_PasswordRotation_ApplyCommitsAndPushes(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-pwrotate-apply-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystoneWithPasswordRotation("test-keystone", ns.Name, "0 0 1 * *")
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)
	g.Expect(c.Get(ctx, types.NamespacedName{Name: ks.Name, Namespace: ns.Name}, ks)).
		To(Succeed(), "re-fetch Keystone CR post-reconcile for event lookups")

	// The operator-owned push-source Secret exists and starts empty.
	pushSourceKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-next"}
	pushSource := &corev1.Secret{}
	g.Eventually(func() error {
		return c.Get(ctx, pushSourceKey, pushSource)
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "push-source Secret should exist")
	g.Expect(pushSource.Data).To(BeEmpty(), "push-source Secret Data should start empty")

	// Clobber-safe gate: no PushSecret while the push-source is empty, so the
	// per-CR bootstrap/{namespace}/{name}/admin OpenBao value is never overwritten
	// with an empty payload (per-CR path).
	pushSecretKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-backup"}
	g.Consistently(func() bool {
		return apierrors.IsNotFound(c.Get(ctx, pushSecretKey, &esov1alpha1.PushSecret{}))
	}, 2*time.Second, pollInterval).Should(BeTrue(),
		"no PushSecret must exist until the push-source Secret holds a valid password")

	// Simulate the CronJob run: stage a fresh >=32-byte password + completion
	// annotation via the real strategic-merge PATCH shape the rotate script
	// emits.
	const newPassword = "rotated-admin-password-0123456789abcdef" // 39 bytes >= 32 minimum
	stagingKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-rotation"}
	g.Expect(cronJobStrategicMergePatch(ctx, c, stagingKey, map[string][]byte{
		adminPasswordSecretKey: []byte(newPassword),
	})).To(Succeed(), "stage CronJob rotation output onto the staging Secret")

	// The operator commits the staged password onto the push-source Secret and
	// stamps the completion annotation.
	g.Eventually(func(ig Gomega) {
		got := &corev1.Secret{}
		ig.Expect(c.Get(ctx, pushSourceKey, got)).To(Succeed())
		ig.Expect(got.Data).To(HaveKeyWithValue(adminPasswordSecretKey, []byte(newPassword)))
		ig.Expect(got.Annotations).To(HaveKey(RotationCompletedAnnotation))
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"push-source Secret should receive the rotated password and completion annotation")

	// Staging Secret is deleted, or re-created empty without the completion
	// annotation on the next reconcile (mirrors the Fernet apply terminal state).
	g.Eventually(func(ig Gomega) {
		got := &corev1.Secret{}
		err := c.Get(ctx, stagingKey, got)
		if apierrors.IsNotFound(err) {
			return
		}
		ig.Expect(err).NotTo(HaveOccurred())
		ig.Expect(got.Data).To(BeEmpty(), "staging Secret Data should be cleared after apply")
		ig.Expect(got.Annotations).NotTo(HaveKey(RotationCompletedAnnotation),
			"staging Secret completion annotation should be gone after apply")
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"staging Secret should be deleted or reset after a successful apply")

	// A Normal AdminPasswordRotated event is emitted on the Keystone CR.
	eventuallyFindKeystoneEvent(t, ctx, c, ks, "AdminPasswordRotated", corev1.EventTypeNormal)

	// With a valid push-source password, the clobber-safe PushSecret is ensured,
	// selecting the push-source Secret and targeting the per-CR OpenBao path
	// bootstrap/{namespace}/{name}/admin (per-CR scoping).
	ps := &esov1alpha1.PushSecret{}
	g.Eventually(func() error {
		return c.Get(ctx, pushSecretKey, ps)
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"PushSecret should be ensured once the push-source holds a valid password")
	g.Expect(ps.Spec.Selector.Secret).NotTo(BeNil())
	g.Expect(ps.Spec.Selector.Secret.Name).To(Equal("test-keystone-admin-password-next"))
	g.Expect(ps.Spec.Data).To(HaveLen(1))
	g.Expect(ps.Spec.Data[0].Match.RemoteRef.RemoteKey).To(Equal(fmt.Sprintf("bootstrap/%s/%s/admin", ks.Namespace, ks.Name)),
		"RemoteKey must be the per-CR OpenBao path bootstrap/{namespace}/{name}/admin")
}

// TestIntegration_PasswordRotation_DisableTearsDownAllResources verifies the
// disabled/teardown branch flipping
// spec.passwordRotation.enabled to false removes every Model B
// resource (CronJob, staging + push-source Secrets, the split RBAC trio, the
// PushSecret, and the rotate-script ConfigMaps) and reports
// PasswordRotationReady=True / RotationDisabled.
func TestIntegration_PasswordRotation_DisableTearsDownAllResources(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-pwrotate-disable-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystoneWithPasswordRotation("test-keystone", ns.Name, "0 0 1 * *")
	g.Expect(c.Create(ctx, ks)).To(Succeed())

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	cronJobKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-rotate"}
	stagingKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-rotation"}
	pushSourceKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-next"}
	saKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-rotate"}
	pushSecretKey := client.ObjectKey{Namespace: ns.Name, Name: "test-keystone-admin-password-backup"}

	// Confirm the Model B resources exist while rotation is enabled.
	g.Eventually(func(ig Gomega) {
		ig.Expect(c.Get(ctx, cronJobKey, &batchv1.CronJob{})).To(Succeed())
		ig.Expect(c.Get(ctx, stagingKey, &corev1.Secret{})).To(Succeed())
		ig.Expect(c.Get(ctx, pushSourceKey, &corev1.Secret{})).To(Succeed())
		ig.Expect(c.Get(ctx, saKey, &corev1.ServiceAccount{})).To(Succeed())
		ig.Expect(c.Get(ctx, saKey, &rbacv1.Role{})).To(Succeed())
		ig.Expect(c.Get(ctx, saKey, &rbacv1.RoleBinding{})).To(Succeed())
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"Model B resources should exist while rotation is enabled")

	// Disable rotation: spec.passwordRotation.enabled=false.
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	updated := &keystonev1alpha1.Keystone{}
	g.Expect(c.Get(ctx, key, updated)).To(Succeed())
	updated.Spec.PasswordRotation.Enabled = false
	g.Expect(c.Update(ctx, updated)).To(Succeed())

	// Every Model B resource must be torn down; deletes tolerate NotFound so the
	// terminal state is "all gone".
	g.Eventually(func(ig Gomega) {
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, cronJobKey, &batchv1.CronJob{}))).To(BeTrue(), "CronJob removed")
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, stagingKey, &corev1.Secret{}))).To(BeTrue(), "staging Secret removed")
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, pushSourceKey, &corev1.Secret{}))).To(BeTrue(), "push-source Secret removed")
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, saKey, &corev1.ServiceAccount{}))).To(BeTrue(), "ServiceAccount removed")
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, saKey, &rbacv1.Role{}))).To(BeTrue(), "Role removed")
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, saKey, &rbacv1.RoleBinding{}))).To(BeTrue(), "RoleBinding removed")
		ig.Expect(apierrors.IsNotFound(c.Get(ctx, pushSecretKey, &esov1alpha1.PushSecret{}))).To(BeTrue(), "PushSecret removed")

		// No hash-suffixed rotate-script ConfigMap may remain.
		cmList := &corev1.ConfigMapList{}
		ig.Expect(c.List(ctx, cmList, client.InNamespace(ns.Name))).To(Succeed())
		for _, cm := range cmList.Items {
			ig.Expect(strings.HasPrefix(cm.Name, "test-keystone-admin-password-rotate-script")).To(BeFalse(),
				"rotate-script ConfigMap %q must be pruned on disable", cm.Name)
		}
	}, eventuallyTimeout, pollInterval).Should(Succeed(),
		"disabling rotation must remove every Model B resource")

	// PasswordRotationReady=True with reason RotationDisabled.
	cond := waitForCondition(t, ctx, c, key, "PasswordRotationReady", metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal("RotationDisabled"))
}

// --- KeystoneIdentityBackend end-to-end flows ---

// waitForBackendCondition polls until the named condition on the backend CR
// reaches the expected status, returning the condition.
func waitForBackendCondition(t testing.TB, ctx context.Context, c client.Client, key types.NamespacedName, condType string, expectedStatus metav1.ConditionStatus, timeout time.Duration) *metav1.Condition {
	t.Helper()
	g := NewGomegaWithT(t)
	var match *metav1.Condition
	g.Eventually(func() bool {
		var b keystonev1alpha1.KeystoneIdentityBackend
		if err := c.Get(ctx, key, &b); err != nil {
			return false
		}
		cond := meta.FindStatusCondition(b.Status.Conditions, condType)
		if cond == nil || cond.Status != expectedStatus {
			return false
		}
		match = cond
		return true
	}, timeout, pollInterval).Should(BeTrue(), "backend condition %s should become %s", condType, expectedStatus)
	return match
}

// integrationIdentityBackend returns a valid LDAP backend CR attached to the
// given Keystone, with the bind Secret named <name>-bind.
func integrationIdentityBackend(name, namespace, keystoneName, domain string, policy keystonev1alpha1.DomainDeletionPolicy) *keystonev1alpha1.KeystoneIdentityBackend {
	return &keystonev1alpha1.KeystoneIdentityBackend{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: keystonev1alpha1.KeystoneIdentityBackendSpec{
			KeystoneRef: keystonev1alpha1.KeystoneRefSpec{Name: keystoneName},
			Domain: keystonev1alpha1.DomainSpec{
				Name:           domain,
				Mode:           keystonev1alpha1.DomainModeManage,
				DeletionPolicy: policy,
			},
			Type: keystonev1alpha1.IdentityBackendTypeLDAP,
			LDAP: &keystonev1alpha1.LDAPBackendSpec{
				URL:                      "ldap://openldap.example.com:389",
				BindCredentialsSecretRef: commonv1.SecretRefSpec{Name: name + "-bind"},
				Suffix:                   "dc=example,dc=com",
				Users:                    keystonev1alpha1.LDAPUserSpec{TreeDN: "ou=people,dc=example,dc=com"},
			},
		},
	}
}

// integrationBindSecret returns the bind-credentials Secret for a backend
// created by integrationIdentityBackend.
func integrationBindSecret(backendName, namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: backendName + "-bind", Namespace: namespace},
		Data: map[string][]byte{
			"username": []byte("cn=admin,dc=example,dc=com"),
			"password": []byte("bind-pw"),
		},
	}
}

// driveReRenderUntil keeps the envtest cluster converging through config
// re-renders while waiting for done() to become true: a re-render (e.g. the
// domains projection flipping) changes the pod-spec hash, so the reconciler
// re-creates the db-sync/schema-check Jobs and rolls the Deployment — and
// envtest has no kubelet to complete either. The loop re-simulates Job
// completion and Deployment readiness whenever the reconciler resets them.
func driveReRenderUntil(t testing.TB, ctx context.Context, c client.Client, ksName, ns string, message string, done func() bool, timeout time.Duration) {
	t.Helper()
	g := NewGomegaWithT(t)
	dbSyncKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-db-sync", ksName)}
	schemaKey := client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("%s-schema-check", ksName)}
	deployKey := client.ObjectKey{Namespace: ns, Name: ksName}
	g.Eventually(func() bool {
		for _, key := range []client.ObjectKey{dbSyncKey, schemaKey} {
			var job batchv1.Job
			if err := c.Get(ctx, key, &job); err == nil && job.Status.Succeeded == 0 {
				_ = simulators.SimulateJobComplete(ctx, c, key)
			}
		}
		var deploy appsv1.Deployment
		if err := c.Get(ctx, deployKey, &deploy); err == nil &&
			deploy.Status.ObservedGeneration != deploy.Generation {
			_ = simulators.SimulateDeploymentReady(ctx, c, deployKey, ptr.Deref(deploy.Spec.Replicas, 1))
		}
		return done()
	}, timeout, pollInterval).Should(BeTrue(), message)
}

// backendConditionIs reports whether the named condition on the backend has
// the given status — the done() predicate for driveReRenderUntil.
func backendConditionIs(ctx context.Context, c client.Client, key types.NamespacedName, condType string, status metav1.ConditionStatus) func() bool {
	return func() bool {
		var b keystonev1alpha1.KeystoneIdentityBackend
		if err := c.Get(ctx, key, &b); err != nil {
			return false
		}
		cond := meta.FindStatusCondition(b.Status.Conditions, condType)
		return cond != nil && cond.Status == status
	}
}

// TestIntegrationIdentityBackend_FullAttachAndDeleteFlow drives the whole
// backend lifecycle against a live API server and the fake identity API:
// attach after the Keystone is Ready (the late-attach path), watch the domain
// get provisioned, the per-domain config land in the content-hashed domains
// Secret, the Deployment mount it, both CRs turn Ready — then delete the
// backend (deletionPolicy Delete) and watch de-projection precede the
// disable+delete of the domain while the Keystone stays Ready.
func TestIntegrationIdentityBackend_FullAttachAndDeleteFlow(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _, identityServer := setupEnvTestWithControllerAndIdentity(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-idbackend-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	// Zero-backend baseline: IdentityBackendsReady is True/NotRequired.
	ksKey := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	cond := waitForCondition(t, ctx, c, ksKey, conditionTypeIdentityBackendsReady, metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal(conditionReasonIdentityBackendsNotRequired))

	// Late-attach: bind Secret + backend CR.
	g.Expect(c.Create(ctx, integrationBindSecret("corp-ldap", ns.Name))).To(Succeed())
	backend := integrationIdentityBackend("corp-ldap", ns.Name, ks.Name, "corp", keystonev1alpha1.DomainDeletionPolicyDelete)
	g.Expect(c.Create(ctx, backend)).To(Succeed())

	backendKey := types.NamespacedName{Name: "corp-ldap", Namespace: ns.Name}
	domainReady := waitForBackendCondition(t, ctx, c, backendKey, conditionTypeDomainReady, metav1.ConditionTrue, eventuallyLongTimeout)
	g.Expect(domainReady.Reason).To(Equal(conditionReasonDomainProvisioned))
	g.Expect(identityServer.GetDomainByName("corp")).NotTo(BeNil(), "the domain must exist on the identity API")

	// The projection lands: domains Secret rendered, Deployment mounts it.
	// The re-render recreates the db Jobs and rolls the Deployment, so the
	// wait keeps re-simulating their completion.
	driveReRenderUntil(t, ctx, c, ks.Name, ns.Name,
		"backend must become Ready after the projection lands",
		backendConditionIs(ctx, c, backendKey, "Ready", metav1.ConditionTrue),
		eventuallyLongTimeout)

	var deploy appsv1.Deployment
	g.Expect(c.Get(ctx, types.NamespacedName{Name: ks.Name, Namespace: ns.Name}, &deploy)).To(Succeed())
	var domainsSecretName string
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Name == domainsVolumeName {
			domainsSecretName = v.Secret.SecretName
		}
	}
	g.Expect(domainsSecretName).To(HavePrefix(ks.Name+"-domains-"), "Deployment must mount the content-hashed domains Secret")

	var domainsSecret corev1.Secret
	g.Expect(c.Get(ctx, types.NamespacedName{Name: domainsSecretName, Namespace: ns.Name}, &domainsSecret)).To(Succeed())
	g.Expect(domainsSecret.Data).To(HaveKey("keystone.corp.conf"))
	g.Expect(string(domainsSecret.Data["keystone.corp.conf"])).To(ContainSubstring("driver = ldap"))

	// The rendered keystone.conf turned the domain machinery on.
	var configMaps corev1.ConfigMapList
	g.Expect(c.List(ctx, &configMaps, client.InNamespace(ns.Name))).To(Succeed())
	var confWithDomains string
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Name == "config" && v.ConfigMap != nil {
			var cm corev1.ConfigMap
			g.Expect(c.Get(ctx, types.NamespacedName{Name: v.ConfigMap.Name, Namespace: ns.Name}, &cm)).To(Succeed())
			confWithDomains = cm.Data["keystone.conf"]
		}
	}
	g.Expect(confWithDomains).To(ContainSubstring("domain_specific_drivers_enabled = true"))
	g.Expect(confWithDomains).To(ContainSubstring("domain_config_dir = /etc/keystone/domains"))

	// The aggregated condition flips and the Keystone stays Ready.
	cond = waitForCondition(t, ctx, c, ksKey, conditionTypeIdentityBackendsReady, metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal(conditionReasonAllBackendsProjected))
	waitForCondition(t, ctx, c, ksKey, "Ready", metav1.ConditionTrue, eventuallyTimeout)

	// Teardown: deletionPolicy Delete must de-project first, then disable and
	// delete the domain, then release the finalizer.
	g.Expect(c.Delete(ctx, backend)).To(Succeed())
	// The de-projection is another re-render: keep completing the recreated
	// db Jobs so the Deployment update lands and the finalizer can release.
	driveReRenderUntil(t, ctx, c, ks.Name, ns.Name,
		"backend must be released after de-projection",
		func() bool {
			var b keystonev1alpha1.KeystoneIdentityBackend
			return apierrors.IsNotFound(c.Get(ctx, backendKey, &b))
		},
		eventuallyLongTimeout)

	g.Expect(identityServer.GetDomainByName("corp")).To(BeNil(), "deletionPolicy Delete must remove the domain")

	// The Deployment dropped the domains volume and the Keystone stays Ready.
	g.Eventually(func() bool {
		var d appsv1.Deployment
		if err := c.Get(ctx, types.NamespacedName{Name: ks.Name, Namespace: ns.Name}, &d); err != nil {
			return false
		}
		for _, v := range d.Spec.Template.Spec.Volumes {
			if v.Name == domainsVolumeName {
				return false
			}
		}
		return true
	}, eventuallyLongTimeout, pollInterval).Should(BeTrue(), "domains volume must be de-projected")
	cond = waitForCondition(t, ctx, c, ksKey, conditionTypeIdentityBackendsReady, metav1.ConditionTrue, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal(conditionReasonIdentityBackendsNotRequired))
	waitForCondition(t, ctx, c, ksKey, "Ready", metav1.ConditionTrue, eventuallyTimeout)
}

// TestIntegrationIdentityBackend_RetainPolicyKeepsDomain verifies the default
// Retain policy: deleting the backend de-projects the config but leaves the
// provisioned domain untouched on the identity API.
func TestIntegrationIdentityBackend_RetainPolicyKeepsDomain(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _, identityServer := setupEnvTestWithControllerAndIdentity(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-idretain-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	g.Expect(c.Create(ctx, integrationBindSecret("retain-ldap", ns.Name))).To(Succeed())
	backend := integrationIdentityBackend("retain-ldap", ns.Name, ks.Name, "retained", keystonev1alpha1.DomainDeletionPolicyRetain)
	g.Expect(c.Create(ctx, backend)).To(Succeed())

	backendKey := types.NamespacedName{Name: "retain-ldap", Namespace: ns.Name}
	waitForBackendCondition(t, ctx, c, backendKey, conditionTypeDomainReady, metav1.ConditionTrue, eventuallyLongTimeout)
	driveReRenderUntil(t, ctx, c, ks.Name, ns.Name,
		"backend must become Ready after the projection lands",
		backendConditionIs(ctx, c, backendKey, "Ready", metav1.ConditionTrue),
		eventuallyLongTimeout)

	g.Expect(c.Delete(ctx, backend)).To(Succeed())
	driveReRenderUntil(t, ctx, c, ks.Name, ns.Name,
		"backend must be released after de-projection",
		func() bool {
			var b keystonev1alpha1.KeystoneIdentityBackend
			return apierrors.IsNotFound(c.Get(ctx, backendKey, &b))
		},
		eventuallyLongTimeout)

	g.Expect(identityServer.GetDomainByName("retained")).NotTo(BeNil(),
		"Retain (the default) must leave the domain in place")
}

// integrationOIDCBackend returns a valid OIDC backend CR attached to the
// given Keystone: explicit discovery endpoints (no metadata fetch), one
// issuer-gated mapping rule, and one declarative group with a domain-scoped
// role assignment. The client Secret is named <name>-client.
func integrationOIDCBackend(name, namespace, keystoneName, domain string) *keystonev1alpha1.KeystoneIdentityBackend {
	return &keystonev1alpha1.KeystoneIdentityBackend{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: keystonev1alpha1.KeystoneIdentityBackendSpec{
			KeystoneRef: keystonev1alpha1.KeystoneRefSpec{Name: keystoneName},
			Domain: keystonev1alpha1.DomainSpec{
				Name: domain,
				Mode: keystonev1alpha1.DomainModeManage,
			},
			Type: keystonev1alpha1.IdentityBackendTypeOIDC,
			OIDC: &keystonev1alpha1.OIDCBackendSpec{
				Issuer:          "https://idp.example.com/realms/cobaltcore",
				ClientID:        "keystone",
				ClientSecretRef: commonv1.SecretRefSpec{Name: name + "-client"},
				Endpoints: &keystonev1alpha1.OIDCEndpointsSpec{
					AuthorizationEndpoint: "https://idp.example.com/realms/cobaltcore/protocol/openid-connect/auth",
					TokenEndpoint:         "https://idp.example.com/realms/cobaltcore/protocol/openid-connect/token",
					JWKSURI:               "https://idp.example.com/realms/cobaltcore/protocol/openid-connect/certs",
				},
			},
			Mappings: []keystonev1alpha1.MappingRuleSpec{{
				Local: []keystonev1alpha1.MappingLocalRuleSpec{{
					User:   &keystonev1alpha1.MappingUserSpec{Name: "{0}"},
					Groups: "{1}",
				}},
				Remote: []keystonev1alpha1.MappingRemoteRuleSpec{
					{Type: "HTTP_OIDC_PREFERRED_USERNAME"},
					{Type: "HTTP_OIDC_ISS", AnyOneOf: []string{"https://idp.example.com/realms/cobaltcore"}},
				},
			}},
			Groups: []keystonev1alpha1.FederationGroupSpec{{
				Name: "federated-users",
				RoleAssignments: []keystonev1alpha1.FederationRoleAssignmentSpec{
					{Role: "member", Domain: true},
				},
			}},
		},
	}
}

// TestIntegrationOIDCBackend_FullAttachAndDeleteFlow drives an OIDC backend
// against a live API server (webhook + CEL active) and the fake identity API:
// attach after the Keystone is Ready, watch the federation objects get
// provisioned and the federation Secret land in the Deployment as the
// mod_auth_openidc sidecar, then delete the backend and watch de-projection,
// federation-object teardown, and finalizer release.
func TestIntegrationOIDCBackend_FullAttachAndDeleteFlow(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _, identityServer := setupEnvTestWithControllerAndIdentity(t)
	identityServer.SeedRole("member")

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-oidcbackend-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	ks.Spec.Federation = &keystonev1alpha1.FederationSpec{
		ProxyImage: &commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone-federation-proxy", Tag: "latest"},
	}
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	g.Expect(c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "corp-oidc-client", Namespace: ns.Name},
		Data:       map[string][]byte{"clientSecret": []byte("rp-secret")},
	})).To(Succeed())
	backend := integrationOIDCBackend("corp-oidc", ns.Name, ks.Name, "corp")
	g.Expect(c.Create(ctx, backend)).To(Succeed())

	backendKey := types.NamespacedName{Name: "corp-oidc", Namespace: ns.Name}
	waitForBackendCondition(t, ctx, c, backendKey, conditionTypeDomainReady, metav1.ConditionTrue, eventuallyLongTimeout)
	waitForBackendCondition(t, ctx, c, backendKey, conditionTypeFederationObjectsReady, metav1.ConditionTrue, eventuallyLongTimeout)
	waitForBackendCondition(t, ctx, c, backendKey, conditionTypeMappingsReady, metav1.ConditionTrue, eventuallyLongTimeout)

	// The federation objects exist on the identity API with the spec shape.
	idp := identityServer.IdentityProvider("corp-oidc")
	g.Expect(idp).NotTo(BeNil())
	g.Expect(idp.RemoteIDs).To(ConsistOf("https://idp.example.com/realms/cobaltcore"))
	g.Expect(identityServer.Mapping("corp-oidc-mapping")).NotTo(BeNil())
	g.Expect(identityServer.Protocol("corp-oidc", "openid")).NotTo(BeNil())

	// The projection lands: sidecar + federation Secret in the Deployment,
	// backend fully Ready. The re-render rolls the Deployment, so keep
	// re-simulating readiness.
	driveReRenderUntil(t, ctx, c, ks.Name, ns.Name,
		"OIDC backend must become Ready after the projection lands",
		backendConditionIs(ctx, c, backendKey, "Ready", metav1.ConditionTrue),
		eventuallyLongTimeout)

	var deploy appsv1.Deployment
	g.Expect(c.Get(ctx, types.NamespacedName{Name: ks.Name, Namespace: ns.Name}, &deploy)).To(Succeed())
	containerNames := make([]string, 0, len(deploy.Spec.Template.Spec.Containers))
	for _, ct := range deploy.Spec.Template.Spec.Containers {
		containerNames = append(containerNames, ct.Name)
	}
	g.Expect(containerNames).To(ConsistOf("keystone", "federation-proxy"))
	var federationSecretName string
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Name == federationMetadataVolumeName {
			federationSecretName = v.Secret.SecretName
		}
	}
	g.Expect(federationSecretName).To(HavePrefix(ks.Name + "-federation-"))

	var fedSecret corev1.Secret
	g.Expect(c.Get(ctx, types.NamespacedName{Name: federationSecretName, Namespace: ns.Name}, &fedSecret)).To(Succeed())
	g.Expect(fedSecret.Data).To(HaveKey("proxy.conf"))
	g.Expect(fedSecret.Data).To(HaveKey("corp-oidc.client"))

	// The Service switched its targetPort to the sidecar.
	var svc corev1.Service
	g.Expect(c.Get(ctx, types.NamespacedName{Name: ks.Name, Namespace: ns.Name}, &svc)).To(Succeed())
	g.Expect(svc.Spec.Ports[0].TargetPort.IntValue()).To(Equal(int(federationProxyPort)))

	ksKey := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}
	waitForCondition(t, ctx, c, ksKey, "Ready", metav1.ConditionTrue, eventuallyTimeout)

	// Teardown: delete de-projects, removes the federation objects, and
	// releases the finalizer; the sidecar disappears with the projection.
	g.Expect(c.Delete(ctx, backend)).To(Succeed())
	driveReRenderUntil(t, ctx, c, ks.Name, ns.Name,
		"OIDC backend must be released after de-projection",
		func() bool {
			var b keystonev1alpha1.KeystoneIdentityBackend
			return apierrors.IsNotFound(c.Get(ctx, backendKey, &b))
		},
		eventuallyLongTimeout)

	g.Expect(identityServer.IdentityProvider("corp-oidc")).To(BeNil(), "the identity provider must be torn down")
	g.Expect(identityServer.Mapping("corp-oidc-mapping")).To(BeNil(), "the mapping must be torn down")

	g.Eventually(func() bool {
		var d appsv1.Deployment
		if err := c.Get(ctx, types.NamespacedName{Name: ks.Name, Namespace: ns.Name}, &d); err != nil {
			return false
		}
		return len(d.Spec.Template.Spec.Containers) == 1
	}, eventuallyLongTimeout, pollInterval).Should(BeTrue(), "the sidecar must be de-projected")
	waitForCondition(t, ctx, c, ksKey, "Ready", metav1.ConditionTrue, eventuallyTimeout)
}

// ensureReadySecretStore creates or refreshes a namespaced SecretStore with a
// Ready=True condition in namespace. The namespaced-store readiness path is one
// the production stack uses nowhere today, so the store-ref integration tests
// materialise it here (issue #605).
func ensureReadySecretStore(t testing.TB, ctx context.Context, c client.Client, name, namespace string) {
	t.Helper()
	g := NewGomegaWithT(t)

	store := &esov1.SecretStore{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	err := c.Get(ctx, client.ObjectKeyFromObject(store), store)
	if apierrors.IsNotFound(err) {
		g.Expect(c.Create(ctx, store)).To(Succeed(), "create SecretStore")
	} else {
		g.Expect(err).NotTo(HaveOccurred(), "get SecretStore")
	}

	store.Status = esov1.SecretStoreStatus{
		Conditions: []esov1.SecretStoreStatusCondition{
			{Type: esov1.SecretStoreReady, Status: corev1.ConditionTrue},
		},
	}
	g.Expect(c.Status().Update(ctx, store)).To(Succeed(), "update SecretStore status")
}

// TestIntegration_NamespacedSecretStoreGatesSecretsReady verifies that a
// Keystone selecting a namespaced SecretStore gates SecretsReady on THAT store,
// not the shared cluster store: while the cluster store is Ready but the
// namespaced store is absent, SecretsReady stays False; once the namespaced
// store reports Ready, SecretsReady flips True (issue #605).
func TestIntegration_NamespacedSecretStoreGatesSecretsReady(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-nsstore-gate-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	// createPrerequisites makes the cluster store Ready plus the DB/admin
	// ExternalSecrets and materialized Secrets — everything the Keystone needs
	// EXCEPT the namespaced store it selects.
	createPrerequisites(t, ctx, c, ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	ks.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
		Kind: commonv1.SecretStoreKindNamespaced,
		Name: "openbao-tenant-store",
	}
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	// The namespaced store does not exist yet, so SecretsReady must be False even
	// though the cluster store is Ready — proving the gate follows the ref.
	cond := waitForCondition(t, ctx, c, key, "SecretsReady", metav1.ConditionFalse, eventuallyTimeout)
	g.Expect(cond.Reason).To(Equal("SecretStoreNotReady"))
	g.Expect(cond.Message).To(ContainSubstring("openbao-tenant-store"))

	// Bring the namespaced store up → SecretsReady flips True.
	ensureReadySecretStore(t, ctx, c, "openbao-tenant-store", ns.Name)
	waitForCondition(t, ctx, c, key, "SecretsReady", metav1.ConditionTrue, eventuallyTimeout)
}

// TestIntegration_SecretStoreSwitch_KeepsBackupPushSecretsInPlace is the
// move-never-recreate lock for the irreplaceable fernet/credential keys: when a
// Keystone's spec.secretStoreRef is switched from the shared cluster store to a
// namespaced store, the backup PushSecrets are updated IN PLACE (same UID, same
// name, same RemoteKey) — never deleted and re-created — while their store ref
// re-points to the tenant store (issue #605).
func TestIntegration_SecretStoreSwitch_KeepsBackupPushSecretsInPlace(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestWithController(t)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-store-switch-"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	createPrerequisites(t, ctx, c, ns.Name)
	// Bring the tenant store up front so the reconcile chain proceeds past the
	// secrets gate immediately after the ref flip.
	ensureReadySecretStore(t, ctx, c, "openbao-tenant-store", ns.Name)

	ks := integrationBrownfieldKeystone("test-keystone", ns.Name)
	g.Expect(c.Create(ctx, ks)).To(Succeed())
	key := types.NamespacedName{Name: ks.Name, Namespace: ns.Name}

	driveFullReconciliation(t, ctx, c, ks.Name, ns.Name)

	backups := []string{"test-keystone-fernet-keys-backup", "test-keystone-credential-keys-backup"}
	origUID := map[string]types.UID{}
	origRemoteKey := map[string]string{}
	for _, name := range backups {
		ps := &esov1alpha1.PushSecret{}
		g.Eventually(func() error {
			return c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: name}, ps)
		}, eventuallyTimeout, pollInterval).Should(Succeed(), name+" should exist")
		g.Expect(ps.Spec.SecretStoreRefs).To(HaveLen(1))
		g.Expect(ps.Spec.SecretStoreRefs[0].Kind).To(Equal("ClusterSecretStore"),
			name+" starts on the shared cluster store")
		origUID[name] = ps.UID
		origRemoteKey[name] = ps.Spec.Data[0].Match.RemoteRef.RemoteKey
	}

	// Flip the store reference to the namespaced tenant store.
	g.Eventually(func() error {
		cur := &keystonev1alpha1.Keystone{}
		if err := c.Get(ctx, key, cur); err != nil {
			return err
		}
		cur.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
			Kind: commonv1.SecretStoreKindNamespaced,
			Name: "openbao-tenant-store",
		}
		return c.Update(ctx, cur)
	}, eventuallyTimeout, pollInterval).Should(Succeed())

	// The backup PushSecrets must re-point to the tenant store while their
	// identity (UID) and backing OpenBao object (name + RemoteKey) are untouched.
	for _, name := range backups {
		g.Eventually(func(ig Gomega) {
			ps := &esov1alpha1.PushSecret{}
			ig.Expect(c.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: name}, ps)).To(Succeed())
			ig.Expect(ps.Spec.SecretStoreRefs).To(HaveLen(1))
			ig.Expect(ps.Spec.SecretStoreRefs[0].Kind).To(Equal("SecretStore"), name+" re-points to the tenant store")
			ig.Expect(ps.Spec.SecretStoreRefs[0].Name).To(Equal("openbao-tenant-store"))
			ig.Expect(ps.UID).To(Equal(origUID[name]), name+" must be updated in place, not re-created")
			ig.Expect(ps.Spec.Data[0].Match.RemoteRef.RemoteKey).To(Equal(origRemoteKey[name]),
				name+" backing OpenBao path must not move")
		}, eventuallyTimeout, pollInterval).Should(Succeed())
	}
}
