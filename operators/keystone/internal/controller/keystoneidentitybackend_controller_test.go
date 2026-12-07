// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonconditions "github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/keystone/internal/identity"
	identityfake "github.com/c5c3/cobaltcore/operators/keystone/internal/identity/fake"
)

const testAdminPassword = "admin-pw"

// testKeystoneWithReadyAPI returns testKeystone() with KeystoneAPIReady=True
// so the backend controller's API gate passes.
func testKeystoneWithReadyAPI() *keystonev1alpha1.Keystone {
	ks := testKeystone()
	ks.Status.Conditions = []metav1.Condition{{
		Type:               conditionTypeKeystoneAPIReady,
		Status:             metav1.ConditionTrue,
		Reason:             conditionReasonAPIHealthy,
		LastTransitionTime: metav1.Now(),
	}}
	return ks
}

// testAdminSecret returns the bootstrap admin password Secret referenced by
// testKeystone, carrying the password the fake identity server accepts.
func testAdminSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-admin", Namespace: "default"},
		Data:       map[string][]byte{"password": []byte(testAdminPassword)},
	}
}

// newBackendTestReconciler builds a KeystoneIdentityBackendReconciler wired
// to the given fake identity server and a fake client pre-loaded with objs.
func newBackendTestReconciler(srv *identityfake.Server, objs ...runtime.Object) *KeystoneIdentityBackendReconciler {
	s := testScheme()
	cb := fake.NewClientBuilder().WithScheme(s)
	for _, obj := range objs {
		cb = cb.WithRuntimeObjects(obj)
	}
	cb = cb.WithStatusSubresource(&keystonev1alpha1.Keystone{}, &keystonev1alpha1.KeystoneIdentityBackend{})
	return &KeystoneIdentityBackendReconciler{
		Client:   cb.Build(),
		Scheme:   s,
		Recorder: record.NewFakeRecorder(10),
		IdentityClientFactory: func(_ string, creds identity.Credentials) identity.Client {
			// Redirect the cluster-local endpoint to the fake server; the
			// credentials flow through unchanged so bad-password paths stay
			// exercisable.
			return identity.NewHTTPClient(srv.Endpoint(), creds, nil)
		},
	}
}

// backendRequest builds the reconcile request for a backend fixture.
func backendRequest(b *keystonev1alpha1.KeystoneIdentityBackend) reconcile.Request {
	return reconcile.Request{NamespacedName: client.ObjectKeyFromObject(b)}
}

// getBackend re-reads the backend from the fake client.
func getBackend(t *testing.T, c client.Client, name string) *keystonev1alpha1.KeystoneIdentityBackend {
	t.Helper()
	var b keystonev1alpha1.KeystoneIdentityBackend
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &b); err != nil {
		t.Fatalf("re-reading backend %s: %v", name, err)
	}
	return &b
}

// expectBackendEvent asserts the reconciler's FakeRecorder received an event
// containing the substring.
func expectBackendEvent(g Gomega, r *KeystoneIdentityBackendReconciler, substring string) {
	fakeRecorder := r.Recorder.(*record.FakeRecorder)
	g.Expect(fakeRecorder.Events).To(Receive(ContainSubstring(substring)))
}

// reconcileBackendTwice runs Reconcile twice: the first pass installs the
// finalizer and requeues, the second does the actual work.
func reconcileBackendTwice(t *testing.T, r *KeystoneIdentityBackendReconciler, b *keystonev1alpha1.KeystoneIdentityBackend) (ctrl.Result, error) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), backendRequest(b)); err != nil {
		t.Fatalf("finalizer pass: %v", err)
	}
	return r.Reconcile(context.Background(), backendRequest(b))
}

func TestBackendReconcile_ManageCreatesDomain(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	_, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())

	updated := getBackend(t, r.Client, "corp-ldap")
	cond := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeDomainReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonDomainProvisioned))
	g.Expect(updated.Status.DomainID).NotTo(BeEmpty())
	g.Expect(srv.GetDomainByName("corp")).NotTo(BeNil())
	expectBackendEvent(g, r, "Normal DomainCreated")
}

// TestBackendReconcile_ManageKeepsItsDomainWhenTheStatusWriteConflicts covers
// the pass that creates the domain and then loses its end-of-pass status write
// to a conflict. Status.DomainID is the only record that the domain is this
// backend's own, and that write happens after the federation provisioning and
// the projection check, seconds after the read at the top of the pass. With
// the ID held only in memory until then, the next pass found the domain by
// name, took it for a foreign one and stayed at DomainAlreadyExists for good.
func TestBackendReconcile_ManageKeepsItsDomainWhenTheStatusWriteConflicts(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}

	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())
	conflicts := 1
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*keystonev1alpha1.KeystoneIdentityBackend); ok && conflicts > 0 {
				conflicts--
				return apierrors.NewConflict(
					schema.GroupResource{Group: keystonev1alpha1.GroupVersion.Group, Resource: "keystoneidentitybackends"},
					obj.GetName(), errors.New("the object has been modified"))
			}
			return c.SubResource(subResource).Update(ctx, obj, opts...)
		},
	})

	result, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred(), "the creating pass requeues after the lost status write instead of failing")
	g.Expect(result.RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", commonreconcile.RequeueNextPass)))
	created := srv.GetDomainByName("corp")
	g.Expect(created).NotTo(BeNil(), "the domain exists in Keystone although the status write failed")

	_, err = r.Reconcile(context.Background(), backendRequest(backend))
	g.Expect(err).NotTo(HaveOccurred())

	updated := getBackend(t, r.Client, "corp-ldap")
	cond := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeDomainReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Reason).To(Equal(conditionReasonDomainProvisioned), "the backend must recognise the domain it created")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(updated.Status.DomainID).To(Equal(created.ID))
}

func TestBackendReconcile_ManageNeverSeizesForeignDomain(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)
	srv.SeedDomain("corp", "someone else's", true)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	_, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())

	updated := getBackend(t, r.Client, "corp-ldap")
	cond := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeDomainReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonDomainAlreadyExists))
	g.Expect(cond.Message).To(ContainSubstring("Adopt"))
	g.Expect(updated.Status.DomainID).To(BeEmpty(), "a foreign domain must never be recorded as ours")
	g.Expect(srv.MutatingRequests()).To(BeEmpty(), "no mutation may touch the foreign domain")
}

func TestBackendReconcile_AdoptResolvesAndNeverMutates(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)
	id := srv.SeedDomain("corp", "pre-existing", true)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Spec.Domain.Mode = keystonev1alpha1.DomainModeAdopt
	// Adopt must not even reconcile drift: a diverging description stays.
	backend.Spec.Domain.Description = "different description"
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	_, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())

	updated := getBackend(t, r.Client, "corp-ldap")
	cond := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeDomainReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonDomainAdopted))
	g.Expect(updated.Status.DomainID).To(Equal(id))
	g.Expect(srv.MutatingRequests()).To(BeEmpty(), "Adopt must never mutate the domain")
	g.Expect(srv.GetDomain(id).Description).To(Equal("pre-existing"))
	expectBackendEvent(g, r, "Normal DomainAdopted")
}

func TestBackendReconcile_AdoptMissingDomainWaits(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Spec.Domain.Mode = keystonev1alpha1.DomainModeAdopt
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	result, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(RequeueDatabaseWait))

	updated := getBackend(t, r.Client, "corp-ldap")
	cond := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeDomainReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonDomainNotFound))
}

func TestBackendReconcile_WaitsForKeystoneAPI(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystone() // no KeystoneAPIReady condition
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	result, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue(), "the Keystone watch wakes us; no requeue timer")

	updated := getBackend(t, r.Client, "corp-ldap")
	cond := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeDomainReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonWaitingForKeystoneAPI))
	g.Expect(srv.Requests()).To(BeEmpty(), "no identity call before the API is ready")
}

func TestBackendReconcile_KeystoneNotFound(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, backend)

	result, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue())

	updated := getBackend(t, r.Client, "corp-ldap")
	cond := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeDomainReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonKeystoneNotFound))
	// The aggregate Ready mirrors the failure.
	ready := commonconditions.GetCondition(updated.Status.Conditions, "Ready")
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
}

func TestBackendReconcile_AdminSecretMissingWaits(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, ks, backend) // admin Secret absent

	result, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	updated := getBackend(t, r.Client, "corp-ldap")
	cond := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeDomainReady)
	g.Expect(cond.Reason).To(Equal(conditionReasonAdminSecretUnavailable))
}

// testProjectedDeployment returns the rolled-out Keystone Deployment carrying
// the projection volumes: the domains volume when domainsSecretName is
// non-empty, the federation volumes when federationSecretName is. The status
// is stamped fully converged (every replica updated, ready, available, and
// counted at the observed generation) so the fixture passes
// deployment.RolledOut.
func testProjectedDeployment(ks *keystonev1alpha1.Keystone, domainsSecretName, federationSecretName string) *appsv1.Deployment {
	var volumes []corev1.Volume
	if domainsSecretName != "" {
		vol, _ := domainsVolumeAndMount(domainsSecretName)
		volumes = append(volumes, vol)
	}
	if federationSecretName != "" {
		for _, name := range []string{federationProxyConfigVolumeName, federationMetadataVolumeName, federationMellonVolumeName} {
			volumes = append(volumes, corev1.Volume{
				Name: name,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{SecretName: federationSecretName},
				},
			})
		}
	}
	replicas := ks.Spec.Deployment.Replicas
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: subResourceName(ks), Namespace: ks.Namespace, Generation: 1},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Volumes: volumes},
			},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1,
			Replicas:           replicas,
			UpdatedReplicas:    replicas,
			ReadyReplicas:      replicas,
			AvailableReplicas:  replicas,
		},
	}
}

func TestBackendReconcile_ConfigProjectedFlipsOnDeploymentObservation(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	domainsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-keystone-domains-abcd1234", Namespace: "default"},
		Data:       map[string][]byte{domainConfFileName("corp"): []byte("[ldap]\n")},
	}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret(),
		testProjectedDeployment(ks, "test-keystone-domains-abcd1234", ""), domainsSecret)

	result, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue())

	updated := getBackend(t, r.Client, "corp-ldap")
	projected := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeConfigProjected)
	g.Expect(projected.Status).To(Equal(metav1.ConditionTrue))
	ready := commonconditions.GetCondition(updated.Status.Conditions, "Ready")
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(ready.Reason).To(Equal("AllReady"))
	updated.Generation++
	_, _ = r.updateStatus(context.Background(), updated, &updated.Status, ctrl.Result{}, nil)
	g.Expect(commonconditions.GetCondition(updated.Status.Conditions, "Ready").Message).To(ContainSubstring("last observed generation"))
}

// TestSAMLBackendReconcile_ConfigProjectedPublishesSPMetadataSecretName pins
// the SAML ConfigProjected observation (federation-mellon volume + IdP-metadata
// key) and that the backend controller publishes the SP metadata export Secret
// name once the config is projected.
func TestSAMLBackendReconcile_ConfigProjectedPublishesSPMetadataSecretName(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)
	srv.SeedRole("member")

	ks := testKeystoneWithReadyAPI()
	backend := testSAMLBackend("corp-saml", "corp")
	fedSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-keystone-federation-abcd1234", Namespace: "default"},
		Data:       map[string][]byte{samlIdPMetadataKeyName("corp-saml"): []byte("<EntityDescriptor/>")},
	}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret(),
		testProjectedDeployment(ks, "", fedSecret.Name), fedSecret)

	_, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())

	updated := getBackend(t, r.Client, "corp-saml")
	projected := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeConfigProjected)
	g.Expect(projected).NotTo(BeNil())
	g.Expect(projected.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(updated.Status.SAMLSPMetadataSecretName).To(Equal("test-keystone-saml-sp-metadata"))
	ready := commonconditions.GetCondition(updated.Status.Conditions, "Ready")
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(ready.Reason).To(Equal("AllReady"))
}

func TestBackendReconcile_ConfigNotProjectedRequeuesAsSafetyNet(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	// Deployment exists (fully rolled out) but has no domains volume yet.
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret(),
		testProjectedDeployment(ks, "", ""))

	result, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling),
		"a converged Keystone status emits no watch event, so the poll is the liveness backstop")

	updated := getBackend(t, r.Client, "corp-ldap")
	projected := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeConfigProjected)
	g.Expect(projected.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(projected.Reason).To(Equal(conditionReasonWaitingForProjection))
}

// A config that the pod template mounts but that has not rolled out to every
// replica is not running yet: the condition must trail the rollout instead of
// reporting a config only the template carries.
func TestBackendReconcile_RolloutPendingReportsWaitingForRollout(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	domainsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-keystone-domains-abcd1234", Namespace: "default"},
		Data:       map[string][]byte{domainConfFileName("corp"): []byte("[ldap]\n")},
	}
	deploy := testProjectedDeployment(ks, "test-keystone-domains-abcd1234", "")
	deploy.Status.UpdatedReplicas = ks.Spec.Deployment.Replicas - 1
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret(), deploy, domainsSecret)

	result, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	updated := getBackend(t, r.Client, "corp-ldap")
	projected := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeConfigProjected)
	g.Expect(projected.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(projected.Reason).To(Equal(conditionReasonWaitingForRollout))
}

// With no Keystone Deployment at all the config is simply not projected: the
// first-install path reports WaitingForProjection, never an error.
func TestBackendReconcile_DeploymentAbsentWaitsForProjection(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	result, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	updated := getBackend(t, r.Client, "corp-ldap")
	projected := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeConfigProjected)
	g.Expect(projected.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(projected.Reason).To(Equal(conditionReasonWaitingForProjection))
}

// deletingBackend returns a backend fixture mid-deletion with the finalizer
// installed and Status.DomainID recorded.
func deletingBackend(domainID string, policy keystonev1alpha1.DomainDeletionPolicy, mode keystonev1alpha1.DomainMode) *keystonev1alpha1.KeystoneIdentityBackend {
	b := testIdentityBackend("corp-ldap", "corp")
	b.Spec.Domain.DeletionPolicy = policy
	b.Spec.Domain.Mode = mode
	b.Status.DomainID = domainID
	now := metav1.Now()
	b.DeletionTimestamp = &now
	b.Finalizers = []string{identityBackendFinalizerName}
	return b
}

func TestBackendDelete_RetainSkipsIdentityAPI(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)
	id := srv.SeedDomain("corp", "", true)

	ks := testKeystoneWithReadyAPI()
	backend := deletingBackend(id, keystonev1alpha1.DomainDeletionPolicyRetain, keystonev1alpha1.DomainModeManage)
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	result, err := r.Reconcile(context.Background(), backendRequest(backend))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue())

	g.Expect(srv.Requests()).To(BeEmpty(), "Retain must not touch the identity API")
	g.Expect(srv.GetDomain(id)).NotTo(BeNil(), "the domain must survive")
	var gone keystonev1alpha1.KeystoneIdentityBackend
	err = r.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "corp-ldap"}, &gone)
	g.Expect(err).To(HaveOccurred(), "finalizer released, backend gone")
}

func TestBackendDelete_DeletePolicyDisablesThenDeletes(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)
	id := srv.SeedDomain("corp", "", true)

	ks := testKeystoneWithReadyAPI()
	backend := deletingBackend(id, keystonev1alpha1.DomainDeletionPolicyDelete, keystonev1alpha1.DomainModeManage)
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	result, err := r.Reconcile(context.Background(), backendRequest(backend))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue())

	g.Expect(srv.GetDomain(id)).To(BeNil(), "the domain must be deleted")

	// Order contract: disable (PATCH) strictly before delete (DELETE).
	var patchIdx, deleteIdx int
	for i, req := range srv.Requests() {
		if strings.HasPrefix(req, "PATCH /v3/domains/") {
			patchIdx = i
		}
		if strings.HasPrefix(req, "DELETE /v3/domains/") {
			deleteIdx = i
		}
	}
	g.Expect(patchIdx).To(BeNumerically(">", 0))
	g.Expect(deleteIdx).To(BeNumerically(">", patchIdx), "domain must be disabled before deletion")

	expectBackendEvent(g, r, "Normal DomainDisabled")
	expectBackendEvent(g, r, "Normal DomainDeleted")
}

// TestBackendDelete_DomainDeleteFaultRetriesOnBoundedPoll covers a failed
// disable or delete under deletionPolicy Delete: the teardown warns, keeps the
// finalizer and the domain, and retries on the bounded poll instead of failing
// the reconcile or releasing the backend.
func TestBackendDelete_DomainDeleteFaultRetriesOnBoundedPoll(t *testing.T) {
	cases := []struct {
		name        string
		method      string
		wantEnabled bool
		// events are the expected events in emission order.
		events []string
	}{
		{
			name:        "disable fails",
			method:      http.MethodPatch,
			wantEnabled: true,
			events:      []string{`Warning DomainDeleteFailed Disabling domain "corp" failed`},
		},
		{
			name:        "delete fails",
			method:      http.MethodDelete,
			wantEnabled: false,
			events:      []string{"Normal DomainDisabled", `Warning DomainDeleteFailed Deleting domain "corp" failed`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			srv := identityfake.NewServer(testAdminPassword)
			t.Cleanup(srv.Close)
			id := srv.SeedDomain("corp", "", true)

			ks := testKeystoneWithReadyAPI()
			backend := deletingBackend(id, keystonev1alpha1.DomainDeletionPolicyDelete, keystonev1alpha1.DomainModeManage)
			r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())
			srv.InjectFault(identityfake.Fault{Method: tc.method, Path: "/v3/domains/" + id, Status: http.StatusInternalServerError})

			result, err := r.Reconcile(ctx, backendRequest(backend))
			g.Expect(err).NotTo(HaveOccurred(), "a failed teardown step retries on the poll, not through the error path")
			g.Expect(result.RequeueAfter).To(Equal(RequeueDatabaseWait))
			g.Expect(backendHasFinalizer(t, r.Client, "corp-ldap")).To(BeTrue())
			domain := srv.GetDomain(id)
			g.Expect(domain).NotTo(BeNil())
			g.Expect(domain.Enabled).To(Equal(tc.wantEnabled))
			for _, ev := range tc.events {
				expectBackendEvent(g, r, ev)
			}

			srv.ClearFaults()
			result, err = r.Reconcile(ctx, backendRequest(backend))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.IsZero()).To(BeTrue())
			g.Expect(srv.GetDomain(id)).To(BeNil())
			var gone keystonev1alpha1.KeystoneIdentityBackend
			err = r.Get(ctx, client.ObjectKey{Namespace: "default", Name: "corp-ldap"}, &gone)
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "finalizer released, backend gone")
		})
	}
}

func TestBackendDelete_AdoptedDomainAlwaysRetained(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)
	id := srv.SeedDomain("corp", "", true)

	ks := testKeystoneWithReadyAPI()
	// Even an explicit Delete policy must not delete an ADOPTED domain.
	backend := deletingBackend(id, keystonev1alpha1.DomainDeletionPolicyDelete, keystonev1alpha1.DomainModeAdopt)
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	_, err := r.Reconcile(context.Background(), backendRequest(backend))
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(srv.Requests()).To(BeEmpty(), "adopted domains are never touched on deletion")
	g.Expect(srv.GetDomain(id)).NotTo(BeNil())
}

func TestBackendDelete_WaitsForDeProjection(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)
	id := srv.SeedDomain("corp", "", true)

	ks := testKeystoneWithReadyAPI()
	backend := deletingBackend(id, keystonev1alpha1.DomainDeletionPolicyDelete, keystonev1alpha1.DomainModeManage)
	domainsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-keystone-domains-abcd1234", Namespace: "default"},
		Data:       map[string][]byte{domainConfFileName("corp"): []byte("[ldap]\n")},
	}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret(),
		testProjectedDeployment(ks, "test-keystone-domains-abcd1234", ""), domainsSecret)
	ctx := context.Background()

	// Still projected: the finalizer must hold and no domain call may fire.
	result, err := r.Reconcile(ctx, backendRequest(backend))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(srv.GetDomain(id)).NotTo(BeNil())
	g.Expect(backendHasFinalizer(t, r.Client, "corp-ldap")).To(BeTrue())

	// De-projection happened (the sub-reconciler re-rendered without us).
	var secret corev1.Secret
	g.Expect(r.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-keystone-domains-abcd1234"}, &secret)).To(Succeed())
	secret.Data = map[string][]byte{}
	g.Expect(r.Client.Update(ctx, &secret)).To(Succeed())

	result, err = r.Reconcile(ctx, backendRequest(backend))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue())
	g.Expect(srv.GetDomain(id)).To(BeNil(), "domain deleted only after de-projection")
}

// backendHasFinalizer re-reads the backend and reports whether
// the identity-backend finalizer is still present.
func backendHasFinalizer(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	var b keystonev1alpha1.KeystoneIdentityBackend
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &b); err != nil {
		return false
	}
	for _, f := range b.Finalizers {
		if f == identityBackendFinalizerName {
			return true
		}
	}
	return false
}

func TestBackendDelete_KeystoneGoneFastPathReleasesFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)
	id := srv.SeedDomain("corp", "", true)

	// No Keystone CR at all: the whole stack is being torn down.
	backend := deletingBackend(id, keystonev1alpha1.DomainDeletionPolicyDelete, keystonev1alpha1.DomainModeManage)
	r := newBackendTestReconciler(srv, backend)

	result, err := r.Reconcile(context.Background(), backendRequest(backend))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue())

	var gone keystonev1alpha1.KeystoneIdentityBackend
	err = r.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "corp-ldap"}, &gone)
	g.Expect(err).To(HaveOccurred(), "finalizer released despite the missing Keystone (fail open)")
	g.Expect(srv.GetDomain(id)).NotTo(BeNil(), "no API to clean through; the domain is retained")
}

// TestBackendReconcile_FinalizerReleaseConflictRequeues pins a release on a
// copy older than the stored backend: the pass requeues after RequeueNextPass
// without an error and keeps the finalizer, and the next pass releases it from
// a fresh read.
func TestBackendReconcile_FinalizerReleaseConflictRequeues(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)
	id := srv.SeedDomain("corp", "", true)

	backend := deletingBackend(id, keystonev1alpha1.DomainDeletionPolicyDelete, keystonev1alpha1.DomainModeManage)
	r := newBackendTestReconciler(srv, backend)
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.ConflictFirstUpdate())
	ctx := context.Background()
	key := client.ObjectKey{Namespace: "default", Name: "corp-ldap"}

	result, err := r.Reconcile(ctx, backendRequest(backend))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
	var persisted keystonev1alpha1.KeystoneIdentityBackend
	g.Expect(r.Get(ctx, key, &persisted)).To(Succeed())
	g.Expect(persisted.Finalizers).To(ContainElement(identityBackendFinalizerName))

	_, err = r.Reconcile(ctx, backendRequest(backend))

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(r.Get(ctx, key, &persisted))).To(BeTrue())
}

func TestBackendDelete_AdminSecretGoneFailsOpenWithWarning(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)
	id := srv.SeedDomain("corp", "", true)

	ks := testKeystoneWithReadyAPI()
	backend := deletingBackend(id, keystonev1alpha1.DomainDeletionPolicyDelete, keystonev1alpha1.DomainModeManage)
	r := newBackendTestReconciler(srv, ks, backend) // admin Secret absent

	result, err := r.Reconcile(context.Background(), backendRequest(backend))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue())

	g.Expect(srv.GetDomain(id)).NotTo(BeNil(), "domain retained when the credential is gone")
	expectBackendEvent(g, r, "Warning DomainDeleteFailed")
}

// The description drift path must only write when there is drift, and the
// domain this CR created must be re-recognized by its recorded ID.
func TestBackendReconcile_ManageReconcilesDescriptionDrift(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Spec.Domain.Description = "managed by cobaltcore"
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	_, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())
	created := srv.GetDomainByName("corp")
	g.Expect(created.Description).To(Equal("managed by cobaltcore"))

	// Out-of-band drift: description changed and domain disabled.
	g.Expect(r.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "corp-ldap"}, backend)).To(Succeed())
	d := srv.GetDomain(created.ID)
	g.Expect(d).NotTo(BeNil())
	// Mutate server-side state directly.
	idc := identity.NewHTTPClient(srv.Endpoint(), identity.Credentials{Username: "admin", Password: testAdminPassword}, nil)
	g.Expect(idc.UpdateDomain(context.Background(), created.ID, ptr.To(false), ptr.To("drifted"))).To(Succeed())

	_, err = r.Reconcile(context.Background(), backendRequest(backend))
	g.Expect(err).NotTo(HaveOccurred())

	repaired := srv.GetDomain(created.ID)
	g.Expect(repaired.Description).To(Equal("managed by cobaltcore"))
	g.Expect(repaired.Enabled).To(BeTrue(), "Manage mode re-enables its own domain")
}

// A provisioned DomainReady must ride out an identity-API outage: demoting it
// would trip the keystone-side D-gate, de-project the backend, and re-trigger
// the very Deployment rollout that made the API unreachable (the
// oidc-federation e2e oscillation). The transient failure surfaces as a
// reconcile error (workqueue backoff), not as a condition flip.
func TestBackendReconcile_ProvisionedDomainSurvivesIdentityAPIOutage(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	_, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())
	provisioned := getBackend(t, r.Client, "corp-ldap")
	g.Expect(commonconditions.GetCondition(provisioned.Status.Conditions, conditionTypeDomainReady).Status).
		To(Equal(metav1.ConditionTrue))

	// The identity API goes away (e.g. the projection rollout switched the
	// Service targetPort to a not-yet-ready sidecar).
	srv.Close()

	_, err = r.Reconcile(context.Background(), backendRequest(backend))
	g.Expect(err).To(HaveOccurred(), "the outage must surface through the error path")

	updated := getBackend(t, r.Client, "corp-ldap")
	cond := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeDomainReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "an unreachable API says nothing about the provisioned domain")
	g.Expect(cond.Reason).To(Equal(conditionReasonDomainProvisioned))
	g.Expect(updated.Status.DomainID).NotTo(BeEmpty())
}

// TestBackendReconcile_IdentityAPIFaultReportsIdentityAPIError covers an
// identity-API failure before the first successful provisioning, where no
// provisioned True guards the condition: DomainReady reports IdentityAPIError,
// the error goes to the workqueue, nothing is half-created, and the first pass
// after the fault provisions the domain.
func TestBackendReconcile_IdentityAPIFaultReportsIdentityAPIError(t *testing.T) {
	cases := []struct {
		name     string
		fault    identityfake.Fault
		messages []string
		// mutating is the request log's mutating subset after the faulted pass.
		mutating []string
	}{
		{
			name:     "domain lookup fails",
			fault:    identityfake.Fault{Method: http.MethodGet, Path: "/v3/domains", Status: http.StatusServiceUnavailable},
			messages: []string{`looking up domain "corp"`, "503"},
		},
		{
			name:     "domain create fails",
			fault:    identityfake.Fault{Method: http.MethodPost, Path: "/v3/domains", Status: http.StatusInternalServerError},
			messages: []string{`creating domain "corp"`, "500"},
			mutating: []string{"POST /v3/domains"},
		},
		{
			name:     "token request fails",
			fault:    identityfake.Fault{Method: http.MethodPost, Path: "/v3/auth/tokens", Status: http.StatusServiceUnavailable},
			messages: []string{"looking up domain", "authenticating against", "unexpected HTTP 503"},
		},
		{
			name:     "token connection drops",
			fault:    identityfake.Fault{Method: http.MethodPost, Path: "/v3/auth/tokens", CloseConnection: true},
			messages: []string{"looking up domain", "EOF"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			srv := identityfake.NewServer(testAdminPassword)
			t.Cleanup(srv.Close)

			ks := testKeystoneWithReadyAPI()
			backend := testIdentityBackend("corp-ldap", "corp")
			backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
			r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())
			srv.InjectFault(tc.fault)

			result, err := reconcileBackendTwice(t, r, backend)
			g.Expect(err).To(HaveOccurred())
			g.Expect(errors.Is(err, identity.ErrNotFound)).To(BeFalse())
			g.Expect(result.IsZero()).To(BeTrue())

			failed := getBackend(t, r.Client, "corp-ldap")
			cond := commonconditions.GetCondition(failed.Status.Conditions, conditionTypeDomainReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(conditionReasonIdentityAPIError))
			for _, m := range tc.messages {
				g.Expect(cond.Message).To(ContainSubstring(m))
			}
			g.Expect(failed.Status.DomainID).To(BeEmpty())
			g.Expect(srv.MutatingRequests()).To(Equal(tc.mutating))
			g.Expect(srv.GetDomainByName("corp")).To(BeNil())

			srv.ClearFaults()
			_, err = r.Reconcile(context.Background(), backendRequest(backend))
			g.Expect(err).NotTo(HaveOccurred())

			provisioned := getBackend(t, r.Client, "corp-ldap")
			cond = commonconditions.GetCondition(provisioned.Status.Conditions, conditionTypeDomainReady)
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(cond.Reason).To(Equal(conditionReasonDomainProvisioned))
			domain := srv.GetDomainByName("corp")
			g.Expect(domain).NotTo(BeNil())
			g.Expect(provisioned.Status.DomainID).To(Equal(domain.ID))
			expectBackendEvent(g, r, "Normal DomainCreated")
		})
	}
}

// A failed drift write on a provisioned domain surfaces as a reconcile error
// while DomainReady stays True: the IdentityAPIError demotion is transient and
// dropped. The write goes through on the first pass after the fault.
func TestBackendReconcile_UpdateFaultPreservesProvisionedDomain(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	_, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())

	live := getBackend(t, r.Client, "corp-ldap")
	live.Spec.Domain.Description = "renamed"
	g.Expect(r.Update(ctx, live)).To(Succeed())
	srv.InjectFault(identityfake.Fault{Method: http.MethodPatch, Path: "/v3/domains/", Status: http.StatusInternalServerError})

	_, err = r.Reconcile(ctx, backendRequest(backend))
	g.Expect(err).To(MatchError(ContainSubstring(`updating domain "corp"`)))
	cond := commonconditions.GetCondition(getBackend(t, r.Client, "corp-ldap").Status.Conditions, conditionTypeDomainReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonDomainProvisioned))
	g.Expect(srv.GetDomainByName("corp").Description).To(BeEmpty(), "the failed PATCH wrote nothing")

	srv.ClearFaults()
	_, err = r.Reconcile(ctx, backendRequest(backend))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(srv.GetDomainByName("corp").Description).To(Equal("renamed"))
}

// A provisioned DomainReady must equally ride out a KeystoneAPIReady=False
// window: every OIDC attach rolls the Keystone Deployment, so the API-ready
// gate goes False transiently on the happy path.
func TestBackendReconcile_ProvisionedDomainSurvivesKeystoneAPIFlap(t *testing.T) {
	g := NewGomegaWithT(t)
	srv := identityfake.NewServer(testAdminPassword)
	t.Cleanup(srv.Close)

	ks := testKeystoneWithReadyAPI()
	backend := testIdentityBackend("corp-ldap", "corp")
	backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
	r := newBackendTestReconciler(srv, ks, backend, testAdminSecret())

	_, err := reconcileBackendTwice(t, r, backend)
	g.Expect(err).NotTo(HaveOccurred())

	// The projection rollout flips KeystoneAPIReady to False.
	var liveKS keystonev1alpha1.Keystone
	g.Expect(r.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "test-keystone"}, &liveKS)).To(Succeed())
	commonconditions.SetCondition(&liveKS.Status.Conditions, metav1.Condition{
		Type:   conditionTypeKeystoneAPIReady,
		Status: metav1.ConditionFalse,
		Reason: "DeploymentNotReady",
	})
	g.Expect(r.Status().Update(context.Background(), &liveKS)).To(Succeed())

	requestsBefore := len(srv.Requests())
	result, err := r.Reconcile(context.Background(), backendRequest(backend))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.IsZero()).To(BeTrue(), "the Keystone watch wakes us when the API returns")

	updated := getBackend(t, r.Client, "corp-ldap")
	cond := commonconditions.GetCondition(updated.Status.Conditions, conditionTypeDomainReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "a not-yet-ready Keystone must not demote the provisioned domain")
	g.Expect(cond.Reason).To(Equal(conditionReasonDomainProvisioned))
	g.Expect(srv.Requests()).To(HaveLen(requestsBefore), "no identity call while the API gate is closed")
}

// The transient/authoritative demotion split at the setter level: transient
// observation failures preserve a provisioned True, authoritative findings
// and initial provisioning still demote, and True always upserts.
func TestUpsertBackendCondition_TransientDemotionPreservesProvisioned(t *testing.T) {
	cases := []struct {
		name       string
		current    *metav1.Condition
		status     metav1.ConditionStatus
		reason     string
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name:       "transient demotion of provisioned True is dropped",
			current:    &metav1.Condition{Type: conditionTypeDomainReady, Status: metav1.ConditionTrue, Reason: conditionReasonDomainProvisioned},
			status:     metav1.ConditionFalse,
			reason:     conditionReasonIdentityAPIError,
			wantStatus: metav1.ConditionTrue,
			wantReason: conditionReasonDomainProvisioned,
		},
		{
			name:       "authoritative demotion of provisioned True lands",
			current:    &metav1.Condition{Type: conditionTypeDomainReady, Status: metav1.ConditionTrue, Reason: conditionReasonDomainProvisioned},
			status:     metav1.ConditionFalse,
			reason:     conditionReasonDomainAlreadyExists,
			wantStatus: metav1.ConditionFalse,
			wantReason: conditionReasonDomainAlreadyExists,
		},
		{
			name:       "transient demotion before first provisioning lands",
			current:    nil,
			status:     metav1.ConditionFalse,
			reason:     conditionReasonWaitingForKeystoneAPI,
			wantStatus: metav1.ConditionFalse,
			wantReason: conditionReasonWaitingForKeystoneAPI,
		},
		{
			name:       "transient demotion of an already-False condition lands",
			current:    &metav1.Condition{Type: conditionTypeDomainReady, Status: metav1.ConditionFalse, Reason: conditionReasonDomainNotFound},
			status:     metav1.ConditionFalse,
			reason:     conditionReasonAdminSecretUnavailable,
			wantStatus: metav1.ConditionFalse,
			wantReason: conditionReasonAdminSecretUnavailable,
		},
		{
			name:       "promotion to True always lands",
			current:    &metav1.Condition{Type: conditionTypeDomainReady, Status: metav1.ConditionFalse, Reason: conditionReasonWaitingForKeystoneAPI},
			status:     metav1.ConditionTrue,
			reason:     conditionReasonDomainProvisioned,
			wantStatus: metav1.ConditionTrue,
			wantReason: conditionReasonDomainProvisioned,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			backend := testIdentityBackend("corp-ldap", "corp")
			backend.Status = keystonev1alpha1.KeystoneIdentityBackendStatus{}
			if tc.current != nil {
				tc.current.LastTransitionTime = metav1.Now()
				backend.Status.Conditions = []metav1.Condition{*tc.current}
			}

			upsertBackendCondition(backend, conditionTypeDomainReady, tc.status, tc.reason, "test message")

			cond := commonconditions.GetCondition(backend.Status.Conditions, conditionTypeDomainReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(tc.wantStatus))
			g.Expect(cond.Reason).To(Equal(tc.wantReason))
		})
	}
}
