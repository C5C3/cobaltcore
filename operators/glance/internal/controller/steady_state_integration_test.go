// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package controller

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	"github.com/c5c3/cobaltcore/internal/common/testutil/simulators"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/glance/internal/testutil"
)

// revisions maps "Kind/name" to "uid/resourceVersion" for the Glance and every
// object of a kind a Glance pass writes in ns.
func revisions(g Gomega, ctx context.Context, r client.Reader, ns string) map[string]string {
	revs := map[string]string{}
	for kind, list := range map[string]client.ObjectList{
		"ConfigMap": &corev1.ConfigMapList{}, "Secret": &corev1.SecretList{}, "Service": &corev1.ServiceList{},
		"Deployment": &appsv1.DeploymentList{}, "PodDisruptionBudget": &policyv1.PodDisruptionBudgetList{},
		"NetworkPolicy": &networkingv1.NetworkPolicyList{}, "Job": &batchv1.JobList{}, "CronJob": &batchv1.CronJobList{},
		"Glance": &glancev1alpha1.GlanceList{},
	} {
		g.Expect(r.List(ctx, list, client.InNamespace(ns))).To(Succeed())
		g.Expect(meta.EachListItem(list, func(o runtime.Object) error {
			obj := o.(client.Object)
			revs[kind+"/"+obj.GetName()] = string(obj.GetUID()) + "/" + obj.GetResourceVersion()
			return nil
		})).To(Succeed())
	}
	return revs
}

// changed lists the objects added, removed, recreated or written between two revisions.
func changed(before, after map[string]string) []string {
	all := maps.Clone(before)
	maps.Copy(all, after)
	var keys []string
	for k := range all {
		if before[k] != after[k] {
			keys = append(keys, k)
		}
	}
	return keys
}

// passWrites collects the mutating requests sent under one tagged context.
type passWrites struct {
	sync.Mutex
	reqs []string
}

type passWritesKey struct{}

// writeRecorder wraps the manager's HTTP transport. It records each non-GET
// request whose context carries passWrites, whatever the client, subresource
// or response, so the manager's own reconciles never count.
type writeRecorder struct{ http.RoundTripper }

func (w writeRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if p, ok := req.Context().Value(passWritesKey{}).(*passWrites); ok && req.Method != http.MethodGet {
		p.Lock()
		p.reqs = append(p.reqs, req.Method+" "+req.URL.Path)
		p.Unlock()
	}
	return w.RoundTripper.RoundTrip(req)
}

// expectIdlePass waits until the controller's cache holds what the API server
// persists, runs the production Reconcile once, and requires that the pass
// sends no mutating request, not even a no-op apply or a delete of an absent
// object, and that no revision moves. It returns the revisions it left in place.
func expectIdlePass(t *testing.T, ctx context.Context, c client.Client, r *GlanceReconciler, key types.NamespacedName) map[string]string {
	t.Helper()
	g := NewGomegaWithT(t)
	var before map[string]string
	g.Eventually(func(ig Gomega) {
		before = revisions(ig, ctx, c, key.Namespace)
		ig.Expect(revisions(ig, ctx, r.Client, key.Namespace)).To(Equal(before))
	}, eventuallyTimeout, pollInterval).Should(Succeed(), "the controller cache should catch up")
	pass := &passWrites{}
	_, err := r.Reconcile(context.WithValue(ctx, passWritesKey{}, pass), ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pass.reqs).To(BeEmpty(), "the pass should send no mutating request")
	g.Expect(revisions(g, ctx, c, key.Namespace)).To(Equal(before), "the pass should write nothing")
	return before
}

// configVolume returns the volume of spec that mounts the rendered config.
func configVolume(spec *corev1.PodSpec) *corev1.ConfigMapVolumeSource {
	for _, v := range spec.Volumes {
		if v.ConfigMap != nil && strings.HasPrefix(v.ConfigMap.Name, "glance-config-") {
			return v.ConfigMap
		}
	}
	return &corev1.ConfigMapVolumeSource{}
}

// TestIntegrationGlance_SteadyStateAndRolloutScope locks the configuration half
// of the operator contract (issue #1809) on the Glance pilot. A real Reconcile
// over a converged Glance, or one parked at a rollout gate, sends no write. A
// rendered-config edit adds one revision and re-runs db-sync, then moves only
// the config volume of the API Deployment and, after its rollout, of the purge
// CronJob; the previous revision is retained. A service-user password edit moves
// only the authtoken-hash annotation of the API pods.
func TestIntegrationGlance_SteadyStateAndRolloutScope(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	var r *GlanceReconciler
	c, ctx, _ := setupEnvTestWithController(t, true, func(live *GlanceReconciler) { r = live })
	ns := createTestNamespace(t, ctx, c)
	createGlancePrerequisites(t, ctx, c, ns)
	g.Expect(c.Create(ctx, integrationS3CredentialsSecret("store", ns))).To(Succeed())
	g.Expect(c.Create(ctx, integrationBackend("store", ns, "glance", true))).To(Succeed())
	g.Expect(c.Create(ctx, integrationGlance("glance", ns))).To(Succeed())

	key := types.NamespacedName{Name: "glance", Namespace: ns}
	deployKey := client.ObjectKey{Namespace: ns, Name: "glance"}
	dbSyncKey := client.ObjectKey{Namespace: ns, Name: "glance-db-sync"}
	purgeKey := client.ObjectKey{Namespace: ns, Name: dbPurgeCronJobName("glance")}
	gate := func(condType string) string {
		return waitForGlanceCondition(t, ctx, c, key, condType, metav1.ConditionFalse, eventuallyLongTimeout).Reason
	}
	// envtest runs no Job or Deployment controllers, so both are simulated.
	rollOut := func() map[string]string {
		g.Expect(simulators.SimulateDeploymentReady(ctx, c, deployKey, 1)).To(Succeed())
		waitForGlanceCondition(t, ctx, c, key, "Ready", metav1.ConditionTrue, eventuallyLongTimeout)
		return expectIdlePass(t, ctx, c, r, key)
	}

	g.Eventually(func() error { return c.Get(ctx, dbSyncKey, &batchv1.Job{}) }, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Expect(simulators.SimulateJobComplete(ctx, c, dbSyncKey)).To(Succeed())
	g.Eventually(func() error { return c.Get(ctx, deployKey, &appsv1.Deployment{}) }, eventuallyLongTimeout, pollInterval).Should(Succeed())
	installed := rollOut()

	var oldDeploy, deploy appsv1.Deployment
	var oldPurge, purge batchv1.CronJob
	var job batchv1.Job
	g.Expect(c.Get(ctx, deployKey, &oldDeploy)).To(Succeed())
	g.Expect(c.Get(ctx, purgeKey, &oldPurge)).To(Succeed())
	oldConfig := configVolume(&oldDeploy.Spec.Template.Spec).Name

	// A config edit re-runs db-sync against a new revision while the workloads wait.
	g.Expect(c.Patch(ctx, &glancev1alpha1.Glance{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns}},
		client.RawPatch(types.MergePatchType, []byte(`{"spec":{"logging":{"debug":true}}}`)))).To(Succeed())
	g.Expect(gate("DatabaseReady")).To(Equal(database.ReasonDBSyncInProgress))
	syncing := expectIdlePass(t, ctx, c, r, key)
	g.Expect(c.Get(ctx, dbSyncKey, &job)).To(Succeed())
	newConfig := configVolume(&job.Spec.Template.Spec).Name
	g.Expect(changed(installed, syncing)).To(ConsistOf("ConfigMap/"+newConfig, "Job/glance-db-sync", "Glance/glance"))

	// Then only the config volume of the API pods moves; the purge CronJob and
	// the mounted revision wait for the rollout.
	g.Expect(simulators.SimulateJobComplete(ctx, c, dbSyncKey)).To(Succeed())
	g.Expect(gate("DeploymentReady")).To(Equal(conditionReasonWaitingForDeployment))
	rolling := expectIdlePass(t, ctx, c, r, key)
	g.Expect(changed(syncing, rolling)).To(ConsistOf("Job/glance-db-sync", "Deployment/glance", "Glance/glance"))
	g.Expect(c.Get(ctx, deployKey, &deploy)).To(Succeed())
	want := oldDeploy.Spec.DeepCopy()
	configVolume(&want.Template.Spec).Name = newConfig
	g.Expect(deploy.Spec).To(Equal(*want), "a config edit should move only the config volume of the Deployment")

	configured := rollOut()
	g.Expect(changed(installed, configured)).To(ConsistOf(
		"ConfigMap/"+newConfig, "Job/glance-db-sync", "Deployment/glance", "CronJob/"+purgeKey.Name, "Glance/glance"))
	g.Expect(configured).To(HaveKey("ConfigMap/"+oldConfig), "the previous revision should be retained for rollback")
	g.Expect(c.Get(ctx, purgeKey, &purge)).To(Succeed())
	wantPurge := oldPurge.Spec.DeepCopy()
	configVolume(&wantPurge.JobTemplate.Spec.Template.Spec).Name = newConfig
	g.Expect(purge.Spec).To(Equal(*wantPurge), "a config edit should move only the config volume of the purge CronJob")

	// A password edit rolls the API pods through the authtoken-hash annotation only.
	g.Expect(c.Get(ctx, deployKey, &oldDeploy)).To(Succeed())
	g.Expect(c.Patch(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "glance-service-user", Namespace: ns}},
		client.RawPatch(types.MergePatchType, []byte(`{"stringData":{"password":"svc-pw-rotated"}}`)))).To(Succeed())
	g.Expect(gate("DeploymentReady")).To(Equal(conditionReasonWaitingForDeployment))
	g.Expect(c.Get(ctx, deployKey, &deploy)).To(Succeed())
	want = oldDeploy.Spec.DeepCopy()
	want.Template.Annotations[authTokenHashAnnotation] = secrets.AdminPasswordDigest("svc-pw-rotated")
	g.Expect(deploy.Spec).To(Equal(*want), "a password edit should move only the authtoken-hash annotation")
	g.Expect(changed(configured, rollOut())).To(ConsistOf("Deployment/glance", "Glance/glance", "Secret/glance-service-user"),
		"a password edit should render no revision and re-run no Job")
}

// TestIntegrationGlance_ManagedDatabaseIdlePass holds a Glance whose schema is
// managed (spec.database.clusterRef) to the same idle pass, under the Database,
// User and Grant CRDs the mariadb-operator module ships rather than the minimal
// fakes, so a skipped apply is checked against the managed fields a cluster
// records. A converged pass applies none of the three CRs. A connection cap a
// DBA drops from the User, which the CRD default refills, is taken back by one
// apply of the User alone. A Grant the mariadb-operator fails turns
// DatabaseReady False on the next pass, which applies no MariaDB CR.
func TestIntegrationGlance_ManagedDatabaseIdlePass(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	var r *GlanceReconciler
	c, ctx, _ := setupEnvTestWithController(t, true, func(live *GlanceReconciler) { r = live })
	mod, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/mariadb-operator/mariadb-operator/v26").Output()
	g.Expect(err).NotTo(HaveOccurred(), "locating the mariadb-operator module for its CRDs")
	for _, plural := range []string{"databases", "users", "grants"} {
		raw, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(mod)), "config", "crd", "bases", "k8s.mariadb.com_"+plural+".yaml"))
		g.Expect(err).NotTo(HaveOccurred())
		crd := &unstructured.Unstructured{}
		g.Expect(yaml.Unmarshal(raw, &crd.Object)).To(Succeed())
		g.Expect(c.Patch(ctx, crd, client.Merge)).To(Succeed(), "the shipped schema should replace the fake one")
	}

	ns := createTestNamespace(t, ctx, c)
	createGlancePrerequisites(t, ctx, c, ns)
	mariadb := &mariadbv1alpha1.MariaDB{ObjectMeta: metav1.ObjectMeta{Name: "mariadb", Namespace: ns}}
	g.Expect(c.Create(ctx, mariadb)).To(Succeed())
	g.Expect(simulators.SimulateMariaDBReady(ctx, c, client.ObjectKeyFromObject(mariadb), 1)).To(Succeed())
	g.Expect(c.Create(ctx, integrationS3CredentialsSecret("store", ns))).To(Succeed())
	g.Expect(c.Create(ctx, integrationBackend("store", ns, "glance", true))).To(Succeed())
	glance := integrationGlance("glance", ns)
	glance.Spec.Database = commonv1.DatabaseSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: mariadb.Name}, Database: "glance", SecretRef: glance.Spec.Database.SecretRef,
	}
	g.Expect(c.Create(ctx, glance)).To(Succeed())

	// envtest runs no mariadb-operator, and the Glance watches its MariaDB, not
	// the CRs it applies: each turns Ready once applied, and a MariaDB event
	// wakes the Glance in place of the RequeueDatabaseWait poll.
	key := types.NamespacedName{Name: "glance", Namespace: ns}
	for i, ready := range []func(context.Context, client.Client, client.ObjectKey) error{
		simulators.SimulateDatabaseReady, simulators.SimulateUserReady, simulators.SimulateGrantReady,
	} {
		g.Eventually(func() error { return ready(ctx, c, key) }, eventuallyTimeout, pollInterval).Should(Succeed())
		g.Expect(c.Patch(ctx, mariadb, client.RawPatch(types.MergePatchType,
			fmt.Appendf(nil, `{"metadata":{"annotations":{"wake":"%d"}}}`, i)))).To(Succeed())
	}
	dbSyncKey := client.ObjectKey{Namespace: ns, Name: "glance-db-sync"}
	g.Eventually(func() error { return simulators.SimulateJobComplete(ctx, c, dbSyncKey) }, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Eventually(func() error { return simulators.SimulateDeploymentReady(ctx, c, key, 1) }, eventuallyLongTimeout, pollInterval).Should(Succeed())
	waitForGlanceCondition(t, ctx, c, key, "Ready", metav1.ConditionTrue, eventuallyLongTimeout)
	expectIdlePass(t, ctx, c, r, key)

	// The 10 s health-check pass may take the cap back before this pass does;
	// the DBA then drops it again.
	pass := func() []string {
		p := &passWrites{}
		_, err := r.Reconcile(context.WithValue(ctx, passWritesKey{}, p), ctrl.Request{NamespacedName: key})
		g.Expect(err).NotTo(HaveOccurred())
		return p.reqs
	}
	user := &mariadbv1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns}}
	g.Eventually(func(g Gomega) {
		g.Expect(c.Patch(ctx, user, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"maxUserConnections":null}}`)),
			client.FieldOwner("dba"))).To(Succeed())
		g.Expect(user.Spec.MaxUserConnections).To(Equal(int32(10)), "the CRD default should refill the dropped cap")
		g.Expect(pass()).To(ConsistOf("PATCH /apis/k8s.mariadb.com/v1alpha1/namespaces/" + ns + "/users/glance"))
	}, eventuallyTimeout, pollInterval).Should(Succeed())
	g.Expect(c.Get(ctx, key, user)).To(Succeed())
	g.Expect(user.Spec.MaxUserConnections).To(Equal(glanceMaxUserConnections(glance)))
	expectIdlePass(t, ctx, c, r, key)

	grant := &mariadbv1alpha1.Grant{}
	g.Expect(c.Get(ctx, key, grant)).To(Succeed())
	meta.SetStatusCondition(&grant.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionFalse, Reason: "Failed", Message: "GRANT failed",
	})
	g.Expect(c.Status().Update(ctx, grant)).To(Succeed())
	g.Expect(pass()).NotTo(ContainElement(ContainSubstring("/k8s.mariadb.com/")))
	g.Expect(waitForGlanceCondition(t, ctx, c, key, "DatabaseReady", metav1.ConditionFalse, eventuallyTimeout).Reason).
		To(Equal(database.ReasonWaitingForDatabase))
}
