// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/job"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
)

// dbConfigSecretName is the rendered config Secret the database step mounts in
// the migration Job. The database tests never render it, so any stable name
// does.
const dbConfigSecretName = "test-barbican-config-abc"

// syncJobKey is the object key of the db-sync Job built for the shared test
// fixture.
var syncJobKey = client.ObjectKey{Namespace: testNamespace, Name: testBarbicanName + "-db-sync"}

// indexJobKey is the object key of the db-index Job built for the shared test
// fixture.
var indexJobKey = client.ObjectKey{Namespace: testNamespace, Name: testBarbicanName + "-db-index"}

// managedBarbican returns a Barbican in managed database mode (ClusterRef set),
// the mode in which the shared provisioning flow gates on the MariaDB cluster's
// readiness.
func managedBarbican() *barbicanv1alpha1.Barbican {
	barbican := testBarbican()
	barbican.Spec.Database = commonv1.DatabaseSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: "mariadb"},
		Database:   "barbican",
		SecretRef:  commonv1.SecretRefSpec{Name: "barbican-db"},
	}
	return barbican
}

// upgradingBarbican returns a Barbican mid-release-bump: 2026.1 is installed and
// the spec requests 2026.2 in both the release and the image tag, so a schema
// migration is in flight.
func upgradingBarbican() *barbicanv1alpha1.Barbican {
	barbican := testBarbican()
	barbican.Spec.OpenStackRelease = "2026.2"
	barbican.Spec.Image.Tag = "2026.2"
	barbican.Status.InstalledRelease = "2026.1"
	return barbican
}

// terminatedSyncJob returns the db-sync Job for barbican marked terminal with
// the given condition type, carrying the desired pod-spec hash (so the runner
// accepts it as the current Job) and a stable UID for the terminal-metric
// dedupe.
func terminatedSyncJob(barbican *barbicanv1alpha1.Barbican, condType batchv1.JobConditionType, uid string) *batchv1.Job {
	return terminatedJob(database.SyncJob(barbicanJobSetParams(barbican, dbConfigSecretName)), condType, uid)
}

// terminatedIndexJob is terminatedSyncJob for the db-index Job.
func terminatedIndexJob(barbican *barbicanv1alpha1.Barbican, condType batchv1.JobConditionType, uid string) *batchv1.Job {
	return terminatedJob(dbIndexJob(barbicanJobSetParams(barbican, dbConfigSecretName)), condType, uid)
}

// terminatedJob returns desired marked terminal with the given condition type,
// carrying its pod-spec hash and the given UID.
func terminatedJob(desired *batchv1.Job, condType batchv1.JobConditionType, uid string) *batchv1.Job {
	now := metav1.Now()
	j := desired.DeepCopy()
	j.UID = types.UID(uid)
	j.Annotations = map[string]string{job.PodSpecHashAnnotation: job.PodSpecHash(&desired.Spec.Template)}
	j.Status.Conditions = []batchv1.JobCondition{
		{Type: condType, Status: corev1.ConditionTrue, LastTransitionTime: now},
	}
	if condType == batchv1.JobComplete {
		j.Status.Succeeded = 1
		j.Status.CompletionTime = &now
	} else {
		j.Status.Failed = 5
	}
	return j
}

// expectNoSyncJob asserts that no db-sync Job was created for the shared test
// fixture — the observable difference between a rejected release transition and
// an accepted one.
func expectNoSyncJob(t *testing.T, r *BarbicanReconciler) {
	t.Helper()
	g := NewGomegaWithT(t)
	var syncJob batchv1.Job
	err := r.Get(context.Background(), syncJobKey, &syncJob)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no migration Job may run on this path")
}

// expectNoIndexJob asserts that no db-index Job was created for the shared
// test fixture: it runs only after a completed db-sync.
func expectNoIndexJob(t *testing.T, r *BarbicanReconciler) {
	t.Helper()
	g := NewGomegaWithT(t)
	var indexJob batchv1.Job
	err := r.Get(context.Background(), indexJobKey, &indexJob)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the db-index Job may not run on this path")
}

// barbicanMaxUserConnections must track the CR's own worker topology: every
// uWSGI worker holds a pooled connection once loaded, so a cap below
// pods × processes × threads can never let the fleet become fully ready (the
// last workers fail their start-up store sync with MySQL error 1226 and
// --need-app crash-loops their pod). Every rolling fleet counts a surge pod and
// one Terminating pod on top of its replicas, so the default topology of two
// processes of DefaultUWSGIThreads (4) threads sizes to 42.
func TestBarbicanMaxUserConnections(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*barbicanv1alpha1.Barbican)
		expected int32
	}{
		{
			name:     "defaults reserve a surge and a Terminating pod",
			mutate:   func(*barbicanv1alpha1.Barbican) {},
			expected: (3+2)*2*4 + 2,
		},
		{
			name: "stored one thread keeps its meaning",
			mutate: func(b *barbicanv1alpha1.Barbican) {
				b.Spec.APIServer = &barbicanv1alpha1.APIServerSpec{
					UWSGI: &barbicanv1alpha1.UWSGISpec{Processes: 2, Threads: 1},
				}
			},
			expected: (3+2)*2*1 + 2,
		},
		{
			name: "raised process count raises the cap",
			mutate: func(b *barbicanv1alpha1.Barbican) {
				b.Spec.Deployment.Replicas = 3
				b.Spec.APIServer = &barbicanv1alpha1.APIServerSpec{
					UWSGI: &barbicanv1alpha1.UWSGISpec{Processes: 4},
				}
			},
			expected: (3+2)*4*4 + 2,
		},
		{
			name: "threads multiply per-worker concurrency",
			mutate: func(b *barbicanv1alpha1.Barbican) {
				b.Spec.APIServer = &barbicanv1alpha1.APIServerSpec{
					UWSGI: &barbicanv1alpha1.UWSGISpec{Processes: 2, Threads: 2},
				}
			},
			expected: (3+2)*2*2 + 2,
		},
		{
			name: "autoscaling sizes for the HPA ceiling",
			mutate: func(b *barbicanv1alpha1.Barbican) {
				b.Spec.Autoscaling = &barbicanv1alpha1.AutoscalingSpec{MaxReplicas: 5}
				b.Spec.APIServer = &barbicanv1alpha1.APIServerSpec{
					UWSGI: &barbicanv1alpha1.UWSGISpec{Processes: 4},
				}
			},
			expected: (5+2)*4*4 + 2,
		},
		{
			name: "zero-valued replicas normalize to the default",
			mutate: func(b *barbicanv1alpha1.Barbican) {
				b.Spec.Deployment.Replicas = 0
			},
			expected: (3+2)*2*4 + 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			barbican := testBarbican()
			tc.mutate(barbican)
			g.Expect(barbicanMaxUserConnections(barbican)).To(Equal(tc.expected))
		})
	}
}

// The sized cap must actually reach the provisioned User CR: the tempest
// topology (3 replicas x 4 processes = 12 pooled connections) exceeded the CRD
// default of 10 and crash-looped a pod at every cold start until the operator
// owned the field.
func TestReconcileDatabase_SizesTheUserConnectionCap(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := managedBarbican()
	barbican.Spec.APIServer = &barbicanv1alpha1.APIServerSpec{
		UWSGI: &barbicanv1alpha1.UWSGISpec{Processes: 4},
	}

	readyMariaDB := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "mariadb", Namespace: testNamespace},
	}
	meta.SetStatusCondition(&readyMariaDB.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "Running",
	})
	readyDatabase := &mariadbv1alpha1.Database{
		ObjectMeta: metav1.ObjectMeta{Name: testBarbicanName, Namespace: testNamespace},
	}
	meta.SetStatusCondition(&readyDatabase.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "Created",
	})
	r := newBarbicanTestReconciler(barbican, readyMariaDB, readyDatabase)

	_, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)
	g.Expect(err).NotTo(HaveOccurred())

	user := &mariadbv1alpha1.User{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Name: testBarbicanName, Namespace: testNamespace}, user)).To(Succeed())
	g.Expect(user.Spec.MaxUserConnections).To(Equal(int32((3+2)*4*4 + 2)))
}

// capHoldObjects seeds a ready MariaDB cluster and Database plus a live User
// whose spec.maxUserConnections is liveCap, so a pass of reconcileDatabase
// reaches the User apply with a cap to hold.
func capHoldObjects(liveCap int32) []client.Object {
	readyMariaDB := &mariadbv1alpha1.MariaDB{
		ObjectMeta: metav1.ObjectMeta{Name: "mariadb", Namespace: testNamespace},
	}
	meta.SetStatusCondition(&readyMariaDB.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "Running",
	})
	readyDatabase := &mariadbv1alpha1.Database{
		ObjectMeta: metav1.ObjectMeta{Name: testBarbicanName, Namespace: testNamespace},
	}
	meta.SetStatusCondition(&readyDatabase.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "Created",
	})
	liveUser := &mariadbv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: testBarbicanName, Namespace: testNamespace},
		Spec:       mariadbv1alpha1.UserSpec{MaxUserConnections: liveCap},
	}
	return []client.Object{readyMariaDB, readyDatabase, liveUser}
}

// passAndReadCap runs one reconcileDatabase pass and returns the cap the User
// carries afterwards.
func passAndReadCap(g Gomega, r *BarbicanReconciler, barbican *barbicanv1alpha1.Barbican) int32 {
	_, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)
	g.Expect(err).WithOffset(1).NotTo(HaveOccurred())
	user := &mariadbv1alpha1.User{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Name: testBarbicanName, Namespace: testNamespace}, user)).WithOffset(1).To(Succeed())
	return user.Spec.MaxUserConnections
}

// updateAPIDeployment rewrites the API Deployment of the test Barbican through
// mutate, as the operator and the deployment controller would between passes.
// The object and its status subresource are written one after the other, each
// from a fresh read, because each write keeps the other half as stored.
func updateAPIDeployment(g Gomega, r *BarbicanReconciler, barbican *barbicanv1alpha1.Barbican, mutate func(*appsv1.Deployment)) {
	ctx := context.Background()
	key := client.ObjectKey{Name: subResourceName(barbican), Namespace: testNamespace}
	deploy := &appsv1.Deployment{}
	g.Expect(r.Get(ctx, key, deploy)).WithOffset(1).To(Succeed())
	mutate(deploy)
	g.Expect(r.Update(ctx, deploy)).WithOffset(1).To(Succeed())
	g.Expect(r.Get(ctx, key, deploy)).WithOffset(1).To(Succeed())
	mutate(deploy)
	g.Expect(r.Status().Update(ctx, deploy)).WithOffset(1).To(Succeed())
}

// A pod on its way out still holds its connections, so a cap sized lower than
// the live one must wait until the Deployment reports no Terminating pod.
func TestReconcileDatabase_HoldsTheCapWhileAPodTerminates(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := managedBarbican()
	api := testutil.SettledDeployment(testNamespace, subResourceName(barbican), "42", 3)
	api.Status.TerminatingReplicas = ptr.To[int32](1)
	r := newBarbicanTestReconciler(append(capHoldObjects(82), barbican, api)...)

	g.Expect(passAndReadCap(g, r, barbican)).To(Equal(int32(82)))

	updateAPIDeployment(g, r, barbican, func(d *appsv1.Deployment) { d.Status.TerminatingReplicas = nil })
	g.Expect(passAndReadCap(g, r, barbican)).To(Equal(int32(42)))
}

// The Database step runs before the Deployment step, so a lowered process
// count sizes the cap down while the old pods still run four workers each: the
// cap holds until the Deployment carries the new sizing and every pod runs the
// new template.
func TestReconcileDatabase_HoldsTheCapForALoweredProcessCount(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := managedBarbican()
	barbican.Spec.APIServer = &barbicanv1alpha1.APIServerSpec{
		UWSGI: &barbicanv1alpha1.UWSGISpec{Processes: 2},
	}
	g.Expect(barbicanConnectionCapSizing(barbican)).To(Equal("42"))
	api := testutil.SettledDeployment(testNamespace, subResourceName(barbican), "82", 3)
	r := newBarbicanTestReconciler(append(capHoldObjects((3+2)*4*4+2), barbican, api)...)

	g.Expect(passAndReadCap(g, r, barbican)).To(Equal(int32(82)), "the Deployment still carries the old sizing")

	updateAPIDeployment(g, r, barbican, func(d *appsv1.Deployment) {
		d.Annotations[deployment.SQLConnectionCapAnnotation] = "42"
		d.Status.UpdatedReplicas = 1
	})
	g.Expect(passAndReadCap(g, r, barbican)).To(Equal(int32(82)), "old-template pods still run")

	updateAPIDeployment(g, r, barbican, func(d *appsv1.Deployment) { d.Status.UpdatedReplicas = 3 })
	g.Expect(passAndReadCap(g, r, barbican)).To(Equal(int32(42)))
}

// A scale-down sizes the cap for the smaller fleet at once, while the surplus
// pod still holds its connections; the cap follows once the Deployment runs
// the replicas the spec asks for.
func TestReconcileDatabase_HoldsTheCapThroughAScaleDown(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := managedBarbican()
	barbican.Spec.Deployment.Replicas = 2
	g.Expect(barbicanConnectionCapSizing(barbican)).To(Equal("34"))
	api := testutil.SettledDeployment(testNamespace, subResourceName(barbican), "34", 3)
	r := newBarbicanTestReconciler(append(capHoldObjects(42), barbican, api)...)

	g.Expect(passAndReadCap(g, r, barbican)).To(Equal(int32(42)))

	updateAPIDeployment(g, r, barbican, func(d *appsv1.Deployment) {
		d.Status.Replicas = 2
		d.Status.UpdatedReplicas = 2
	})
	g.Expect(passAndReadCap(g, r, barbican)).To(Equal(int32(34)))
}

// A fleet that cannot be read must not be taken for a settled one: the step
// fails before the provisioning flow applies anything.
func TestReconcileDatabase_FleetReadErrorStopsProvisioning(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := managedBarbican()
	boom := errors.New("apiserver unavailable")
	r := newBarbicanTestReconciler()
	r.Client = barbicanFakeClientBuilder(append(capHoldObjects(22), barbican)...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return boom
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

	_, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)
	g.Expect(err).To(MatchError(boom))
	g.Expect(err.Error()).To(HavePrefix("checking the fleet before sizing the connection cap:"))
	user := &mariadbv1alpha1.User{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Name: testBarbicanName, Namespace: testNamespace}, user)).To(Succeed())
	g.Expect(user.Spec.MaxUserConnections).To(Equal(int32(22)), "no User was applied")
}

// TestReconcileDatabase_SyncJobCommandAndMounts pins what the migration
// actually runs and reads: barbican-manage resolves barbican.conf through
// oslo.config's search path, so the config Secret has to land on that path, and
// the DB URL arrives through the env override rather than the rendered file.
func TestReconcileDatabase_SyncJobCommandAndMounts(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	r := newBarbicanTestReconciler(barbican)

	_, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)
	g.Expect(err).NotTo(HaveOccurred())

	var syncJob batchv1.Job
	g.Expect(r.Get(context.Background(), syncJobKey, &syncJob)).To(Succeed())

	container := syncJob.Spec.Template.Spec.Containers[0]
	g.Expect(container.Command).To(Equal([]string{"barbican-manage", "db", "upgrade"}))
	g.Expect(container.VolumeMounts[0].MountPath).To(Equal("/etc/barbican"))

	// The rendered config is a Secret, not a ConfigMap: barbican.conf carries the
	// vault plugin's approle_role_id.
	g.Expect(syncJob.Spec.Template.Spec.Volumes).To(HaveLen(1))
	g.Expect(syncJob.Spec.Template.Spec.Volumes[0].ConfigMap).To(BeNil())
	g.Expect(syncJob.Spec.Template.Spec.Volumes[0].Secret.SecretName).To(Equal(dbConfigSecretName))

	var connEnv *corev1.EnvVar
	for i := range container.Env {
		if container.Env[i].Name == "OS_DATABASE__CONNECTION" {
			connEnv = &container.Env[i]
		}
	}
	g.Expect(connEnv).NotTo(BeNil(),
		"the db-sync Job overrides [database] connection via env, not via the config Secret")
	g.Expect(connEnv.ValueFrom.SecretKeyRef.Name).To(Equal(database.ConnectionSecretName(barbican.Name)))
	// The per-read cap would cut a long migration: only the API container
	// carries the socket timeouts.
	g.Expect(container.Env).NotTo(ContainElement(HaveField("Name", HaveSuffix("__CONNECTION_PARAMETERS"))))
}

// TestReconcileDatabase_SyncJobProjectsDBTLSKeypair pins the db-sync Job against
// the DSN the same CR derives: with database TLS enabled, the
// <name>-db-connection Secret carries ssl_ca/ssl_cert/ssl_key paths under
// dbTLSMountPath, so a Job pod without that mount cannot open them and
// barbican-manage fails every migration until the backoff limit is burned.
func TestReconcileDatabase_SyncJobProjectsDBTLSKeypair(t *testing.T) {
	g := NewGomegaWithT(t)

	// Disabled: no volume, no mount.
	plain := database.SyncJob(barbicanJobSetParams(testBarbican(), dbConfigSecretName))
	for _, v := range plain.Spec.Template.Spec.Volumes {
		g.Expect(v.Name).NotTo(Equal(dbTLSVolumeName))
	}

	barbican := testBarbican()
	barbican.Spec.Database.TLS = &commonv1.DatabaseTLSSpec{
		Mode:                "verify-full",
		CABundleSecretRef:   commonv1.SecretRefSpec{Name: "barbican-db-ca"},
		ClientCertSecretRef: commonv1.SecretRefSpec{Name: "barbican-db-client"},
	}
	r := newBarbicanTestReconciler(barbican)

	_, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)
	g.Expect(err).NotTo(HaveOccurred())

	var syncJob batchv1.Job
	g.Expect(r.Get(context.Background(), syncJobKey, &syncJob)).To(Succeed())

	tlsVol, tlsMount := barbicanDBTLSVolumeAndMount(barbican)
	g.Expect(syncJob.Spec.Template.Spec.Volumes).To(ContainElement(tlsVol))
	g.Expect(syncJob.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(tlsMount))
	g.Expect(tlsMount.MountPath).To(Equal(dbTLSMountPath),
		"the mount must land on the directory the derived DSN's ssl_* paths point at")
}

func TestReconcileDatabase_ProvisionGatesOnClusterReady(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := managedBarbican()
	// The referenced MariaDB cluster does not exist yet, so provisioning gates.
	r := newBarbicanTestReconciler(barbican)

	res, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	cond := barbicanCondition(barbican, "DatabaseReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(database.ReasonClusterNotReady))
	expectNoSyncJob(t, r)
}

// A first install whose secret stores are not ready yet has no rendered config
// to migrate against. The migration Job mounts that Secret as its whole
// /etc/barbican, so building one with an empty name would render a volume the
// API server rejects and wedge every pass on the Job create.
func TestReconcileDatabase_WaitsWithoutARenderedConfig(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	r := newBarbicanTestReconciler(barbican)

	res, err := r.reconcileDatabase(context.Background(), r.Client, barbican, "")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	cond := barbicanCondition(barbican, "DatabaseReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonWaitingForSecretStores))
	expectNoSyncJob(t, r)
	expectNoIndexJob(t, r)
}

func TestReconcileDatabase_FreshInstallRunsOneJob(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican() // InstalledRelease empty
	r := newBarbicanTestReconciler(barbican)

	res, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))

	var jobs batchv1.JobList
	g.Expect(r.List(context.Background(), &jobs, client.InNamespace(testNamespace))).To(Succeed())
	g.Expect(jobs.Items).To(HaveLen(1),
		"the migration is one Job, not a phase chain, and db-index waits for it")
	g.Expect(jobs.Items[0].Name).To(Equal(syncJobKey.Name))

	cond := barbicanCondition(barbican, "DatabaseReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(database.ReasonDBSyncInProgress))
	g.Expect(barbican.Status.TargetRelease).To(BeEmpty(),
		"a fresh install converges to its only release; there is no bump to advertise")
}

func TestReconcileDatabase_InstalledReleasePromotedOnSuccess(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican() // InstalledRelease empty, OpenStackRelease 2026.1
	r := newBarbicanTestReconciler(barbican,
		terminatedSyncJob(barbican, batchv1.JobComplete, "sync-complete-uid"),
		terminatedIndexJob(barbican, batchv1.JobComplete, "index-complete-uid"))

	res, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(barbican.Status.InstalledRelease).To(Equal("2026.1"),
		"installedRelease is promoted to spec.openStackRelease on db-sync success")
	g.Expect(barbican.Status.InstalledImage).To(Equal(barbican.Spec.Image.Reference()),
		"installedImage is recorded once db-sync and db-index have both completed")
	g.Expect(barbican.Status.TargetRelease).To(BeEmpty())
	cond := barbicanCondition(barbican, "DatabaseReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(database.ReasonDatabaseSynced))

	// The terminal metric stamped its dedupe annotation on the CR.
	g.Expect(barbican.Annotations).To(HaveKey(dbJobUIDAnnotationKey("db-sync")))
}

// TestReconcileDatabase_IndexJobRunsAfterDBSync walks the passes between a
// completed db-sync and a completed db-index: the release is promoted at once,
// so the clean-up and the release gate see the migration as done, while
// installedImage waits for the index Job and the step requeues on its short
// interval without an event.
func TestReconcileDatabase_IndexJobRunsAfterDBSync(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := upgradingBarbican()
	// The gate accepted the bump on an earlier pass.
	barbican.Status.TargetRelease = "2026.2"
	barbican.Status.InstalledImage = "ghcr.io/c5c3/barbican:2026.1"
	r := newBarbicanTestReconciler(barbican, terminatedSyncJob(barbican, batchv1.JobComplete, "sync-complete-uid"))

	for pass := 1; pass <= 2; pass++ {
		res, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)

		g.Expect(err).NotTo(HaveOccurred(), "pass %d", pass)
		g.Expect(res.RequeueAfter).To(Equal(RequeueDBIndexWait), "pass %d", pass)
		g.Expect(res.RequeueAfter).To(Equal(5*time.Second), "pass %d", pass)
		cond := barbicanCondition(barbican, "DatabaseReady")
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse), "pass %d", pass)
		g.Expect(cond.Reason).To(Equal(conditionReasonDBIndexInProgress), "pass %d", pass)
		g.Expect(cond.Message).To(Equal("Job " + indexJobKey.Name + " is running"))
		g.Expect(barbican.Status.InstalledRelease).To(Equal("2026.2"),
			"installedRelease is promoted when db-sync completes, before the index Job")
		g.Expect(barbican.Status.InstalledImage).To(Equal("ghcr.io/c5c3/barbican:2026.1"),
			"installedImage waits for the index Job")
		g.Expect(barbican.Status.TargetRelease).To(BeEmpty())
		g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(BeEmpty(), "pass %d", pass)
	}

	var indexJob batchv1.Job
	g.Expect(r.Get(context.Background(), indexJobKey, &indexJob)).To(Succeed())
	g.Expect(indexJob.Spec.Template.Spec.Containers[0].Image).To(Equal(barbican.Spec.Image.Reference()))
	g.Expect(metav1.IsControlledBy(&indexJob, barbican)).To(BeTrue(),
		"the Barbican owns the index Job, so it is collected with the CR")
}

// TestReconcileDatabase_FailedIndexJobIsAHardError covers an index Job that
// exhausted its backoff limit: the condition, the Warning event, and the
// returned error that makes the controller back off. The terminal metric stays
// a db-sync metric, and installedImage is not recorded.
func TestReconcileDatabase_FailedIndexJobIsAHardError(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	r := newBarbicanTestReconciler(barbican,
		terminatedSyncJob(barbican, batchv1.JobComplete, "sync-complete-uid"),
		terminatedIndexJob(barbican, batchv1.JobFailed, "index-failed-uid"))

	_, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)

	g.Expect(err).To(HaveOccurred())
	g.Expect(errors.Is(err, job.ErrJobFailed)).To(BeTrue())
	cond := barbicanCondition(barbican, "DatabaseReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonDBIndexFailed))
	g.Expect(cond.Message).To(HavePrefix("Job " + indexJobKey.Name + " failed: "))
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).
		To(ContainElement(HavePrefix("Warning " + conditionReasonDBIndexFailed)))
	g.Expect(barbican.Status.InstalledRelease).To(Equal("2026.1"))
	g.Expect(barbican.Status.InstalledImage).To(BeEmpty())
	g.Expect(barbican.Annotations).NotTo(HaveKey(dbJobUIDAnnotationKey("db-index")),
		"the index Job is never recorded as a db-sync run")
}

// TestReconcileDatabase_FailedJobIsAHardError covers the failure path: the
// condition, the Warning event, and the returned error that makes the controller
// back off instead of hammering a migration that cannot succeed.
func TestReconcileDatabase_FailedJobIsAHardError(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	failed := terminatedSyncJob(barbican, batchv1.JobFailed, "sync-failed-uid")
	r := newBarbicanTestReconciler(barbican, failed)

	_, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)

	g.Expect(err).To(HaveOccurred(),
		"a permanently failed db-sync surfaces as a reconcile error so the controller backs off")
	cond := barbicanCondition(barbican, "DatabaseReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(database.ReasonDBSyncFailed))
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).
		To(ContainElement(ContainSubstring("Warning " + database.ReasonDBSyncFailed)))
	g.Expect(barbican.Annotations).To(HaveKey(dbJobUIDAnnotationKey("db-sync")),
		"the terminal metric bridge must stamp the dedupe annotation on the failure path too")
}

// TestReconcileDatabase_ReleaseBumpTracksTargetRelease walks an accepted
// sequential bump: the target is advertised while the Job runs against the new
// release's image, and it is cleared once the sync flow promotes the installed
// release.
func TestReconcileDatabase_ReleaseBumpTracksTargetRelease(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := upgradingBarbican()
	r := newBarbicanTestReconciler(barbican)

	res, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	g.Expect(barbican.Status.TargetRelease).To(Equal("2026.2"))
	g.Expect(barbican.Status.InstalledRelease).To(Equal("2026.1"),
		"the marker only moves once the schema is actually migrated")

	var syncJob batchv1.Job
	g.Expect(r.Get(context.Background(), syncJobKey, &syncJob)).To(Succeed())
	g.Expect(syncJob.Spec.Template.Spec.Containers[0].Image).To(Equal("ghcr.io/c5c3/barbican:2026.2"),
		"the migration runs the release being upgraded to")

	// The Job completes.
	now := metav1.Now()
	syncJob.Status.Succeeded = 1
	syncJob.Status.CompletionTime = &now
	syncJob.Status.Conditions = []batchv1.JobCondition{
		{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
	}
	g.Expect(r.Status().Update(context.Background(), &syncJob)).To(Succeed())

	// The release is promoted, and the index Job runs.
	res, err = r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDBIndexWait))
	g.Expect(barbicanCondition(barbican, "DatabaseReady").Reason).To(Equal(conditionReasonDBIndexInProgress))
	g.Expect(barbican.Status.InstalledRelease).To(Equal("2026.2"))
	g.Expect(barbican.Status.InstalledImage).To(BeEmpty())
	g.Expect(barbican.Status.TargetRelease).To(BeEmpty(),
		"a CR that reached its target advertises no target")

	// The index Job completes.
	var indexJob batchv1.Job
	g.Expect(r.Get(context.Background(), indexJobKey, &indexJob)).To(Succeed())
	indexJob.Status.Succeeded = 1
	indexJob.Status.CompletionTime = &now
	indexJob.Status.Conditions = []batchv1.JobCondition{
		{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
	}
	g.Expect(r.Status().Update(context.Background(), &indexJob)).To(Succeed())

	res, err = r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(barbican.Status.InstalledRelease).To(Equal("2026.2"))
	g.Expect(barbican.Status.InstalledImage).To(Equal(barbican.Spec.Image.Reference()))
	g.Expect(barbican.Status.TargetRelease).To(BeEmpty())
}

// TestReconcileDatabase_RejectedTransitions walks every arm of the release gate.
// All four reject before a Job is launched, which is the point: a migration the
// gate would refuse must never touch the schema.
func TestReconcileDatabase_RejectedTransitions(t *testing.T) {
	cases := []struct {
		name string
		// mutate turns the shared fixture into the rejected transition.
		mutate func(*barbicanv1alpha1.Barbican)
		reason string
		// wantCause is the substring the returned error must carry, so the message
		// names the offending value rather than swallowing it.
		wantCause string
	}{
		{
			name: "downgrade",
			mutate: func(b *barbicanv1alpha1.Barbican) {
				// Release and image tag name 2026.1 in lockstep, so the mismatch guard
				// passes and the downgrade is what the gate rejects.
				b.Spec.OpenStackRelease = "2026.1"
				b.Spec.Image.Tag = "2026.1"
				b.Status.InstalledRelease = "2026.2"
			},
			reason:    database.ReasonDowngradeNotSupported,
			wantCause: "downgrade",
		},
		{
			name: "non-sequential jump",
			mutate: func(b *barbicanv1alpha1.Barbican) {
				b.Spec.OpenStackRelease = "2027.1"
				b.Spec.Image.Tag = "2027.1"
				b.Status.InstalledRelease = "2026.1" // skips 2026.2
			},
			reason:    database.ReasonUpgradePathInvalid,
			wantCause: "sequential",
		},
		{
			name: "unparseable installed release",
			mutate: func(b *barbicanv1alpha1.Barbican) {
				b.Status.InstalledRelease = "not-a-release"
			},
			reason:    database.ReasonVersionParseError,
			wantCause: `invalid release format "not-a-release"`,
		},
		{
			name: "release bump leaving the image untouched",
			mutate: func(b *barbicanv1alpha1.Barbican) {
				// Digest-pinned: nothing in the pod template changes, so the shared flow
				// would short-circuit on the completed Job and promote off a run of the
				// previous release's binary.
				b.Spec.Image.Tag = ""
				b.Spec.Image.Digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
				b.Spec.OpenStackRelease = "2026.2"
				b.Status.InstalledRelease = "2026.1"
				b.Status.InstalledImage = b.Spec.Image.Reference()
			},
			reason:    conditionReasonImageReleaseMismatch,
			wantCause: "leaves spec.image unchanged",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			barbican := testBarbican()
			tc.mutate(barbican)
			r := newBarbicanTestReconciler(barbican)

			_, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)

			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tc.wantCause))
			g.Expect(barbican.Status.TargetRelease).To(BeEmpty())
			cond := barbicanCondition(barbican, "DatabaseReady")
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(tc.reason))
			g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).
				To(ContainElement(ContainSubstring("Warning " + tc.reason)))
			expectNoSyncJob(t, r)
			expectNoIndexJob(t, r)
		})
	}
}

// TestReconcileDatabase_ReleaseGateReadsTheCompletedSyncJob pins the gate's
// second record of the migrating image. While the db-index Job runs or has
// failed, installedRelease is promoted but installedImage still names the
// image before, so a digest-pinned release bump that keeps the image would
// pass the installedImage comparison, short-circuit on the completed db-sync
// Job, and promote off a run of the previous release's binary. The gate
// therefore compares spec.image with the completed db-sync Job as well, unless
// it accepted the bump on an earlier pass.
func TestReconcileDatabase_ReleaseGateReadsTheCompletedSyncJob(t *testing.T) {
	const (
		specDigest      = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
		installedDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		otherDigest     = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)
	digestPinned := func() *barbicanv1alpha1.Barbican {
		b := testBarbican()
		b.Spec.Image.Tag = ""
		b.Spec.Image.Digest = specDigest
		b.Spec.OpenStackRelease = "2026.2"
		b.Status.InstalledRelease = "2026.1"
		b.Status.InstalledImage = "ghcr.io/c5c3/barbican@" + installedDigest
		return b
	}
	runningIndexJob := func(b *barbicanv1alpha1.Barbican) *batchv1.Job {
		desired := dbIndexJob(barbicanJobSetParams(b, dbConfigSecretName))
		desired.Annotations = map[string]string{job.PodSpecHashAnnotation: job.PodSpecHash(&desired.Spec.Template)}
		return desired
	}
	unreadableSyncJob := interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key == syncJobKey {
				return apierrors.NewServiceUnavailable("etcd leader changed")
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}

	for _, tc := range []struct {
		name string
		// seed returns the Jobs the pass finds beside the CR.
		seed        func(b *barbicanv1alpha1.Barbican) []client.Object
		target      string
		funcs       *interceptor.Funcs
		wantErr     string
		wantReason  string
		wantTarget  string
		wantRelease string
	}{
		{
			name: "index Job running, digest unchanged",
			seed: func(b *barbicanv1alpha1.Barbican) []client.Object {
				return []client.Object{terminatedSyncJob(b, batchv1.JobComplete, "sync-uid"), runningIndexJob(b)}
			},
			wantErr:     "leaves spec.image unchanged (ghcr.io/c5c3/barbican@" + specDigest + ")",
			wantReason:  conditionReasonImageReleaseMismatch,
			wantRelease: "2026.1",
		},
		{
			name: "index Job failed, digest unchanged",
			seed: func(b *barbicanv1alpha1.Barbican) []client.Object {
				return []client.Object{
					terminatedSyncJob(b, batchv1.JobComplete, "sync-uid"),
					terminatedIndexJob(b, batchv1.JobFailed, "index-uid"),
				}
			},
			wantErr:     "leaves spec.image unchanged",
			wantReason:  conditionReasonImageReleaseMismatch,
			wantRelease: "2026.1",
		},
		{
			name: "bump accepted on an earlier pass",
			seed: func(b *barbicanv1alpha1.Barbican) []client.Object {
				return []client.Object{terminatedSyncJob(b, batchv1.JobComplete, "sync-uid")}
			},
			target:      "2026.2",
			wantReason:  conditionReasonDBIndexInProgress,
			wantRelease: "2026.2",
		},
		{
			name: "new digest",
			seed: func(b *barbicanv1alpha1.Barbican) []client.Object {
				previous := b.DeepCopy()
				previous.Spec.Image.Digest = otherDigest
				return []client.Object{terminatedSyncJob(previous, batchv1.JobComplete, "sync-uid")}
			},
			wantReason:  database.ReasonDBSyncInProgress,
			wantTarget:  "2026.2",
			wantRelease: "2026.1",
		},
		{
			name: "db-sync Job unreadable",
			seed: func(b *barbicanv1alpha1.Barbican) []client.Object {
				return []client.Object{terminatedSyncJob(b, batchv1.JobComplete, "sync-uid")}
			},
			funcs:       &unreadableSyncJob,
			wantErr:     "reading the db-sync Job for the release gate: getting Job " + syncJobKey.String(),
			wantRelease: "2026.1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			barbican := digestPinned()
			barbican.Status.TargetRelease = tc.target
			builder := barbicanFakeClientBuilder(append([]client.Object{barbican}, tc.seed(barbican)...)...)
			if tc.funcs != nil {
				builder = builder.WithInterceptorFuncs(*tc.funcs)
			}
			rec := record.NewFakeRecorder(50)
			r := &BarbicanReconciler{Client: builder.Build(), Scheme: testScheme(), Recorder: rec}

			_, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)

			if tc.wantErr != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.wantErr))
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(barbican.Status.TargetRelease).To(Equal(tc.wantTarget))
			g.Expect(barbican.Status.InstalledRelease).To(Equal(tc.wantRelease))
			if tc.wantReason != "" {
				g.Expect(barbicanCondition(barbican, "DatabaseReady").Reason).To(Equal(tc.wantReason))
			}
			if tc.wantReason == conditionReasonImageReleaseMismatch {
				g.Expect(collectEvents(rec)).To(ContainElement(HavePrefix("Warning " + conditionReasonImageReleaseMismatch)))
				var syncJob batchv1.Job
				g.Expect(r.Get(context.Background(), syncJobKey, &syncJob)).To(Succeed())
				g.Expect(string(syncJob.UID)).To(Equal("sync-uid"), "a refused bump leaves the db-sync Job alone")
			}
			if tc.funcs != nil {
				expectNoIndexJob(t, r)
			}
		})
	}
}

// TestReconcileDatabase_ImageReleaseMismatchBlocks pins the decoupled-field
// contract: the migration Job runs spec.image while release tracking keys on
// spec.openStackRelease, so a tag-pinned image naming another release would
// promote installedRelease to a release the pods never migrated to. Unlike the
// gate rejections it requeues rather than erroring — the fields disagree, which
// an edit fixes, not a retry.
func TestReconcileDatabase_ImageReleaseMismatchBlocks(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	// The release was bumped but the image tag was left behind.
	barbican.Spec.OpenStackRelease = "2026.2"
	barbican.Spec.Image.Tag = "2026.1"
	barbican.Status.InstalledRelease = "2026.1"
	r := newBarbicanTestReconciler(barbican)

	res, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	g.Expect(barbican.Status.TargetRelease).To(BeEmpty(),
		"the release gate is never reached while the fields disagree")
	g.Expect(barbican.Status.InstalledRelease).To(Equal("2026.1"))
	cond := barbicanCondition(barbican, "DatabaseReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonImageReleaseMismatch))
	expectNoSyncJob(t, r)
	expectNoIndexJob(t, r)
}

// TestReconcileDatabase_DigestPinnedImageSkipsMismatchCheck covers the digest
// escape hatch: a digest-pinned image carries no tag to compare, so
// spec.openStackRelease is taken at its word and the migration proceeds.
func TestReconcileDatabase_DigestPinnedImageSkipsMismatchCheck(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Spec.Image.Tag = ""
	barbican.Spec.Image.Digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	r := newBarbicanTestReconciler(barbican)

	res, err := r.reconcileDatabase(context.Background(), r.Client, barbican, dbConfigSecretName)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	cond := barbicanCondition(barbican, "DatabaseReady")
	g.Expect(cond.Reason).To(Equal(database.ReasonDBSyncInProgress),
		"the digest-pinned image is not blocked by the tag/release comparison")

	var syncJob batchv1.Job
	g.Expect(r.Get(context.Background(), syncJobKey, &syncJob)).To(Succeed())
	g.Expect(syncJob.Spec.Template.Spec.Containers[0].Image).To(ContainSubstring("@sha256:"))
}

// TestBarbicanJobs_PodSettings pins the pod settings of the db-sync and db-index Jobs and the db-clean CronJob: unset, every
// container renders the Job resources and no priority class or placement; the
// API Deployment's priority class and node selector carry over; spec.jobs
// overrides both.
func TestBarbicanJobs_PodSettings(t *testing.T) {
	podSpecs := func(o *barbicanv1alpha1.Barbican) map[string]corev1.PodSpec {
		return map[string]corev1.PodSpec{
			"db-sync":  database.SyncJob(barbicanJobSetParams(o, dbConfigSecretName)).Spec.Template.Spec,
			"db-index": dbIndexJob(barbicanJobSetParams(o, dbConfigSecretName)).Spec.Template.Spec,
			"db-clean": dbCleanCronJob(o, dbCleanConfigSecretName).Spec.JobTemplate.Spec.Template.Spec,
		}
	}
	defaults := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("70m"), corev1.ResourceMemory: resource.MustParse("368Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("368Mi")},
	}

	for _, tc := range []struct {
		name         string
		mutate       func(o *barbicanv1alpha1.Barbican)
		wantPriority string
		wantSelector map[string]string
	}{
		{name: "defaults", mutate: func(*barbicanv1alpha1.Barbican) {}},
		{
			name: "API Deployment fallback",
			mutate: func(o *barbicanv1alpha1.Barbican) {
				o.Spec.Deployment.PriorityClassName = ptr.To("high")
				o.Spec.Deployment.NodeSelector = map[string]string{"a": "b"}
			},
			wantPriority: "high",
			wantSelector: map[string]string{"a": "b"},
		},
		{
			name: "spec.jobs override",
			mutate: func(o *barbicanv1alpha1.Barbican) {
				o.Spec.Deployment.PriorityClassName = ptr.To("high")
				o.Spec.Deployment.NodeSelector = map[string]string{"a": "b"}
				o.Spec.Jobs = &commonv1.JobSpec{
					JobBaseSpec:       commonv1.JobBaseSpec{PriorityClassName: ptr.To("low")},
					NodePlacementSpec: commonv1.NodePlacementSpec{NodeSelector: map[string]string{"pool": "jobs"}},
				}
			},
			wantPriority: "low",
			wantSelector: map[string]string{"pool": "jobs"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			o := dbCleanBarbican()
			tc.mutate(o)

			for name, spec := range podSpecs(o) {
				g.Expect(spec.PriorityClassName).To(Equal(tc.wantPriority), name)
				g.Expect(spec.NodeSelector).To(Equal(tc.wantSelector), name)
				for _, c := range append(spec.InitContainers, spec.Containers...) {
					g.Expect(c.Resources).To(Equal(defaults), "%s/%s", name, c.Name)
				}
			}
		})
	}
}
