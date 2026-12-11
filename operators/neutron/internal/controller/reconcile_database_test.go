// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"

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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/job"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	"github.com/c5c3/cobaltcore/internal/common/testutil/simulators"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	neutronmetrics "github.com/c5c3/cobaltcore/operators/neutron/internal/metrics"
)

// dbConfigMapName stands in for what reconcileConfig hands the database step.
const dbConfigMapName = "neutron-config-abc"

// neutronJobKey addresses one of this CR's migration Jobs by its phase suffix.
func neutronJobKey(neutron *neutronv1alpha1.Neutron, suffix string) client.ObjectKey {
	return client.ObjectKey{Namespace: neutron.Namespace, Name: neutron.Name + "-" + suffix}
}

// getJob reads a migration Job the database step created, failing the test when
// it is absent.
func getJob(t *testing.T, r *NeutronReconciler, neutron *neutronv1alpha1.Neutron, suffix string) *batchv1.Job {
	t.Helper()
	var j batchv1.Job
	if err := r.Get(context.Background(), neutronJobKey(neutron, suffix), &j); err != nil {
		t.Fatalf("reading the %s Job: %v", suffix, err)
	}
	return &j
}

// expectNoJob asserts the named phase Job was never created.
func expectNoJob(t *testing.T, r *NeutronReconciler, neutron *neutronv1alpha1.Neutron, suffix string) {
	t.Helper()
	var j batchv1.Job
	err := r.Get(context.Background(), neutronJobKey(neutron, suffix), &j)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected no %s Job, got err=%v", suffix, err)
	}
}

// completedSyncJob returns the db-sync Job the database step builds, marked
// complete and carrying the UID the terminal-metric dedupe keys on. The fake
// client assigns no UID of its own, so a Job the step created itself would be
// counted afresh on every pass and the dedupe would look like it worked.
func completedSyncJob(neutron *neutronv1alpha1.Neutron, configMapName, uid string) *batchv1.Job {
	desired := database.SyncJob(neutronJobSetParams(neutron, configMapName))
	completed := desired.DeepCopy()
	completed.UID = types.UID(uid)
	completed.Annotations = map[string]string{job.PodSpecHashAnnotation: job.PodSpecHash(&desired.Spec.Template)}
	now := metav1.Now()
	completed.Status.Succeeded = 1
	completed.Status.CompletionTime = &now
	completed.Status.Conditions = []batchv1.JobCondition{
		{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
	}
	return completed
}

// upgradingNeutron returns a Neutron mid-release-bump: 2026.1 is installed, the
// spec requests 2026.2 in both the release and the image tag (the operator's
// bump-in-lockstep contract), and the installed image records the release the
// schema was actually migrated by.
func upgradingNeutron() *neutronv1alpha1.Neutron {
	neutron := validNeutron()
	neutron.Spec.OpenStackRelease = "2026.2"
	neutron.Spec.Image.Tag = "2026.2"
	neutron.Status.InstalledRelease = "2026.1"
	neutron.Status.InstalledImage = "ghcr.io/c5c3/neutron:2026.1"
	return neutron
}

// TestNeutronMaxUserConnections pins the connection-cap arithmetic. The cap is
// what the operator asks mariadb-operator for, and a value below the real
// concurrency does not degrade: the last processes to start fail their pool with
// MySQL error 1226 and crash-loop.
func TestNeutronMaxUserConnections(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*neutronv1alpha1.Neutron)
		want    int32
		because string
	}{
		{
			name: "default topology",
			want: 132,
			because: "3 API pods plus a surge and a Terminating pod run 2 uWSGI processes of 4 threads each pooling five connections plus three, " +
				"the two worker Deployments run 3 replicas plus a surge and a Terminating pod each pooling five, and two Jobs may overlap",
		},
		{
			name: "a stored threads: 1 keeps its meaning",
			mutate: func(n *neutronv1alpha1.Neutron) {
				n.Spec.APIServer = &neutronv1alpha1.APIServerSpec{
					UWSGI: &commonv1.UWSGISpec{Processes: 2, Threads: 1},
				}
			},
			want:    102,
			because: "a stored count wins over DefaultUWSGIThreads, so each API process pools five connections alone",
		},
		{
			name: "autoscaling raises the pod ceiling",
			mutate: func(n *neutronv1alpha1.Neutron) {
				n.Spec.Autoscaling = &neutronv1alpha1.AutoscalingSpec{MaxReplicas: 5}
			},
			want:    164,
			because: "an HPA owns the replica count, so the cap is sized for its ceiling rather than for spec.deployment.replicas",
		},
		{
			name: "uWSGI concurrency multiplies the API floor",
			mutate: func(n *neutronv1alpha1.Neutron) {
				n.Spec.APIServer = &neutronv1alpha1.APIServerSpec{
					UWSGI: &commonv1.UWSGISpec{Processes: 4, Threads: 2},
				}
			},
			want:    172,
			because: "every uWSGI thread beyond the first adds one connection to the five a process pools",
		},
		{
			name:    "worker replicas count twice",
			mutate:  func(n *neutronv1alpha1.Neutron) { n.Spec.Workers.Deployment.Replicas = 1 },
			want:    112,
			because: "the periodic workers and the ovn-maintenance worker each run the configured replica count",
		},
		{
			// The e2e scale suite's topology after its patch to five replicas. With one
			// connection counted per API process the cap came out at 18, and four API
			// pods held exactly 4 × 2 × 2 + 2 = 18 of them, so the fifth failed its pool
			// with error 1226 and never loaded its app. The fleet at five pods needs
			// 5 × 2 × 2 + 2 = 22 before a surge pod or a Job is counted.
			name: "five API pods with one worker of each kind",
			mutate: func(n *neutronv1alpha1.Neutron) {
				n.Spec.Deployment.Replicas = 5
				n.Spec.Workers.Deployment.Replicas = 1
			},
			want:    144,
			because: "the cap must cover every API process's pool across the whole fleet, plus the surge and the Terminating pod",
		},
		{
			// The nova Tempest legs' Neutron. Sized with two connections per API process
			// and one per worker the cap came out at 30, and the fleet ran into it under
			// the compute suite: eight API processes pool up to five connections each,
			// so Neutron answered 500 with MySQL error 1226 behind it.
			name: "two API pods of four processes with one worker of each kind",
			mutate: func(n *neutronv1alpha1.Neutron) {
				n.Spec.Deployment.Replicas = 2
				n.Spec.APIServer = &neutronv1alpha1.APIServerSpec{
					UWSGI: &commonv1.UWSGISpec{Processes: 4},
				}
				n.Spec.Workers.Deployment.Replicas = 1
			},
			want:    160,
			because: "eight API processes of four threads and two workers can hold 74 connections before a surge pod or a Job is counted",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			neutron := validNeutron()
			if tc.mutate != nil {
				tc.mutate(neutron)
			}
			g.Expect(neutronMaxUserConnections(neutron)).To(Equal(tc.want), tc.because)
		})
	}
}

// managedNeutronWithLiveCap returns a Neutron in managed database mode plus a
// ready MariaDB cluster and Database and the User an earlier pass left with
// liveCap, so a pass of reconcileDatabase reaches the User apply.
func managedNeutronWithLiveCap(liveCap int32) (*neutronv1alpha1.Neutron, []client.Object) {
	neutron := validNeutron()
	neutron.Spec.Database = commonv1.DatabaseSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: "mariadb"},
		Database:   "neutron",
		SecretRef:  commonv1.SecretRefSpec{Name: "neutron-db"},
	}
	cluster := &mariadbv1alpha1.MariaDB{ObjectMeta: metav1.ObjectMeta{Name: "mariadb", Namespace: testNamespace}}
	meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Running"})
	db := &mariadbv1alpha1.Database{ObjectMeta: metav1.ObjectMeta{Name: testNeutronName, Namespace: testNamespace}}
	meta.SetStatusCondition(&db.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Created"})
	user := &mariadbv1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: testNeutronName, Namespace: testNamespace},
		Spec:       mariadbv1alpha1.UserSpec{MaxUserConnections: liveCap},
	}
	return neutron, []client.Object{neutron, cluster, db, user}
}

// settledNeutronFleet returns the API and both worker Deployments, each settled
// for the default topology's sizing of 132.
func settledNeutronFleet(neutron *neutronv1alpha1.Neutron) (api, periodic, maintenance *appsv1.Deployment) {
	return testutil.SettledDeployment(testNamespace, neutron.Name, "132", 3),
		testutil.SettledDeployment(testNamespace, workerDeploymentName(neutron, componentPeriodicWorkers), "132", 3),
		testutil.SettledDeployment(testNamespace, workerDeploymentName(neutron, componentOVNMaintenanceWorker), "132", 3)
}

// neutronCapPass runs one reconcileDatabase pass and returns the cap the User
// carries afterwards.
func neutronCapPass(g Gomega, r *NeutronReconciler, neutron *neutronv1alpha1.Neutron) int32 {
	_, err := r.reconcileDatabase(context.Background(), r.Client, neutron, dbConfigMapName)
	g.Expect(err).WithOffset(1).NotTo(HaveOccurred())
	user := &mariadbv1alpha1.User{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testNeutronName}, user)).WithOffset(1).To(Succeed())
	return user.Spec.MaxUserConnections
}

// A pod on its way out still holds its connections, so a cap sized lower than
// the live one must wait until the API Deployment reports no Terminating pod.
func TestReconcileDatabase_HoldsTheCapWhileAPodTerminates(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron, objs := managedNeutronWithLiveCap(164)
	api, periodic, maintenance := settledNeutronFleet(neutron)
	api.Status.TerminatingReplicas = ptr.To[int32](1)
	r := newNeutronTestReconciler(append(objs, api, periodic, maintenance)...)

	g.Expect(neutronCapPass(g, r, neutron)).To(Equal(int32(164)))

	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(api), api)).To(Succeed())
	api.Status.TerminatingReplicas = nil
	g.Expect(r.Status().Update(ctx, api)).To(Succeed())
	g.Expect(neutronCapPass(g, r, neutron)).To(Equal(int32(132)))
}

// The worker Deployments pool connections under the same SQL user, so a worker
// still rolling holds the cap even while the API Deployment has settled.
func TestReconcileDatabase_AnUnsettledWorkerHoldsTheCap(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron, objs := managedNeutronWithLiveCap(164)
	api, periodic, maintenance := settledNeutronFleet(neutron)
	periodic.Status.UpdatedReplicas = 1
	r := newNeutronTestReconciler(append(objs, api, periodic, maintenance)...)

	g.Expect(neutronCapPass(g, r, neutron)).To(Equal(int32(164)))

	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(periodic), periodic)).To(Succeed())
	periodic.Status.UpdatedReplicas = 3
	g.Expect(r.Status().Update(ctx, periodic)).To(Succeed())
	g.Expect(neutronCapPass(g, r, neutron)).To(Equal(int32(132)))
}

// A fleet that cannot be read must not be taken for a settled one: the step
// fails before the provisioning flow applies anything.
func TestReconcileDatabase_FleetReadErrorStopsProvisioning(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron, objs := managedNeutronWithLiveCap(122)
	boom := errors.New("apiserver unavailable")
	r := newNeutronTestReconciler()
	r.Client = neutronFakeClientBuilder(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return boom
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

	_, err := r.reconcileDatabase(context.Background(), r.Client, neutron, dbConfigMapName)
	g.Expect(err).To(MatchError(boom))
	g.Expect(err.Error()).To(HavePrefix("checking the fleet before sizing the connection cap:"))
	user := &mariadbv1alpha1.User{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: testNeutronName}, user)).To(Succeed())
	g.Expect(user.Spec.MaxUserConnections).To(Equal(int32(122)), "no User was applied")
}

// TestReconcileDatabase_WaitsWithoutARenderedConfig covers the gate: the
// migration Job mounts the config ConfigMap as its whole /etc/neutron, so an
// empty name would render a volume the API server rejects on every pass.
func TestReconcileDatabase_WaitsWithoutARenderedConfig(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	r := newNeutronTestReconciler(neutron)

	res, err := r.reconcileDatabase(context.Background(), r.Client, neutron, "")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	cond := neutronCondition(neutron, "DatabaseReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonDatabaseWaitingForConfig))
	expectNoJob(t, r, neutron, "db-sync")
}

// TestReconcileDatabase_SyncJobCommandEnvAndMounts pins what the db-sync Job
// runs and what it can reach: both config files, both credential overrides, and
// the OVN client identity the [ovn] section of the mounted ml2_conf.ini names.
func TestReconcileDatabase_SyncJobCommandEnvAndMounts(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	r := newNeutronTestReconciler(neutron)

	_, err := r.reconcileDatabase(context.Background(), r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())

	syncJob := getJob(t, r, neutron, "db-sync")
	container := syncJob.Spec.Template.Spec.Containers[0]
	g.Expect(container.Command).To(Equal([]string{
		"neutron-db-manage",
		"--config-file", "/etc/neutron/neutron.conf",
		"--config-file", "/etc/neutron/ml2_conf.ini",
		"upgrade", "head",
	}))

	envNames := make(map[string]string, len(container.Env))
	for _, env := range container.Env {
		if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
			envNames[env.Name] = env.ValueFrom.SecretKeyRef.Name
		}
	}
	g.Expect(envNames).To(HaveKeyWithValue(database.ConnectionEnvVarName, database.ConnectionSecretName(neutron.Name)))
	g.Expect(envNames).To(HaveKeyWithValue(messaging.TransportURLEnvVarName, messaging.TransportURLSecretName(neutron.Name)))
	// The per-read cap would cut a long migration: only the API container
	// carries the socket timeouts.
	g.Expect(container.Env).NotTo(ContainElement(HaveField("Name", HaveSuffix("__CONNECTION_PARAMETERS"))))

	g.Expect(container.VolumeMounts).To(ContainElement(corev1.VolumeMount{
		Name: ovnTLSVolumeName, MountPath: ovnTLSMountPath, ReadOnly: true,
	}))
	var volumeNames []string
	for _, vol := range syncJob.Spec.Template.Spec.Volumes {
		volumeNames = append(volumeNames, vol.Name)
	}
	g.Expect(volumeNames).To(ConsistOf(configVolumeName, ovnTLSVolumeName),
		"a Job without database TLS mounts the config and the OVN identity, nothing else")

	// The Job carries no schema-check step: neutron-db-manage upgrade head is
	// idempotent, so a read-only second Job would assert nothing new.
	expectNoJob(t, r, neutron, "schema-check")
}

// TestReconcileDatabase_SyncJobProjectsDBTLSKeypair covers the conditional
// mount: the DSN in the derived Secret names ssl_ca/ssl_cert/ssl_key paths under
// dbTLSMountPath, so without the keypair every migration fails on an unopenable
// file.
func TestReconcileDatabase_SyncJobProjectsDBTLSKeypair(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	neutron.Spec.Database.TLS = &commonv1.DatabaseTLSSpec{
		Mode:                "verify-full",
		CABundleSecretRef:   commonv1.SecretRefSpec{Name: "neutron-db-ca"},
		ClientCertSecretRef: commonv1.SecretRefSpec{Name: "neutron-db-client"},
	}
	r := newNeutronTestReconciler(neutron)

	_, err := r.reconcileDatabase(context.Background(), r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())

	syncJob := getJob(t, r, neutron, "db-sync")
	tlsVol, tlsMount := neutronDBTLSVolumeAndMount(neutron)
	g.Expect(syncJob.Spec.Template.Spec.Volumes).To(ContainElement(tlsVol))
	g.Expect(syncJob.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(tlsMount))
}

// TestReconcileDatabase_FailedJobIsAHardError covers the failure path: a
// permanently failed db-sync surfaces as DBSyncFailed plus a returned error, so
// the controller backs off instead of reporting a schema it never migrated.
func TestReconcileDatabase_FailedJobIsAHardError(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	r := newNeutronTestReconciler(neutron)

	// First pass creates the Job; the fake client then marks it permanently failed.
	_, err := r.reconcileDatabase(context.Background(), r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	failed := getJob(t, r, neutron, "db-sync")
	failed.Status.Failed = 5
	failed.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	g.Expect(r.Status().Update(context.Background(), failed)).To(Succeed())

	_, err = r.reconcileDatabase(context.Background(), r.Client, neutron, dbConfigMapName)

	g.Expect(err).To(HaveOccurred())
	cond := neutronCondition(neutron, "DatabaseReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(database.ReasonDBSyncFailed))
	g.Expect(neutron.Status.InstalledRelease).To(BeEmpty(),
		"a failed migration must not promote the installed-release marker")
}

// TestReconcileDatabase_ImageReleaseMismatchBlocks pins the decoupled-field
// contract: the migration Jobs run spec.image while release tracking keys on
// spec.openStackRelease, so a tag-pinned image naming another release would
// promote installedRelease to a release the pods never migrated to. It requeues
// rather than erroring — the fields disagree, which an edit fixes, not a retry.
func TestReconcileDatabase_ImageReleaseMismatchBlocks(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	neutron.Spec.OpenStackRelease = "2026.2"
	neutron.Spec.Image.Tag = "2026.1"
	neutron.Status.InstalledRelease = "2026.1"
	r := newNeutronTestReconciler(neutron)

	res, err := r.reconcileDatabase(context.Background(), r.Client, neutron, dbConfigMapName)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	g.Expect(neutron.Status.UpgradePhase).To(BeEmpty())
	g.Expect(neutron.Status.TargetRelease).To(BeEmpty())
	cond := neutronCondition(neutron, "DatabaseReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonImageReleaseMismatch))
	expectNoJob(t, r, neutron, "db-sync")
	expectNoJob(t, r, neutron, "db-expand")
}

// TestReconcileDatabase_RejectedTransitions covers the release gate. Every case
// must refuse before a Job exists: once a phase Job has run, the schema has
// already moved.
func TestReconcileDatabase_RejectedTransitions(t *testing.T) {
	cases := []struct {
		name string
		// mutate turns the shared fixture into the rejected transition.
		mutate func(*neutronv1alpha1.Neutron)
		reason string
		// wantCause is the substring the returned error must carry, so the message
		// names the offending value rather than swallowing it.
		wantCause string
	}{
		{
			name: "downgrade",
			mutate: func(n *neutronv1alpha1.Neutron) {
				// Release and image tag name 2026.1 in lockstep, so the mismatch guard
				// passes and the downgrade is what the gate rejects.
				n.Spec.OpenStackRelease = "2026.1"
				n.Spec.Image.Tag = "2026.1"
				n.Status.InstalledRelease = "2026.2"
			},
			reason:    database.ReasonDowngradeNotSupported,
			wantCause: "downgrade",
		},
		{
			name: "non-sequential jump",
			mutate: func(n *neutronv1alpha1.Neutron) {
				n.Spec.OpenStackRelease = "2027.1"
				n.Spec.Image.Tag = "2027.1"
				n.Status.InstalledRelease = "2026.1" // skips 2026.2
			},
			reason:    database.ReasonUpgradePathInvalid,
			wantCause: "sequential",
		},
		{
			name: "unparseable installed release",
			mutate: func(n *neutronv1alpha1.Neutron) {
				n.Status.InstalledRelease = "not-a-release"
			},
			reason:    database.ReasonVersionParseError,
			wantCause: `invalid release format "not-a-release"`,
		},
		{
			name: "release bump leaving the image untouched",
			mutate: func(n *neutronv1alpha1.Neutron) {
				// Digest-pinned: nothing in the pod template changes, so the shared flow
				// would short-circuit on the completed Job and promote off a run of the
				// previous release's binary.
				n.Spec.Image.Tag = ""
				n.Spec.Image.Digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
				n.Spec.OpenStackRelease = "2026.2"
				n.Status.InstalledRelease = "2026.1"
				n.Status.InstalledImage = n.Spec.Image.Reference()
			},
			reason:    conditionReasonImageReleaseMismatch,
			wantCause: "leaves spec.image unchanged",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			neutron := validNeutron()
			tc.mutate(neutron)
			r := newNeutronTestReconciler(neutron)

			_, err := r.reconcileDatabase(context.Background(), r.Client, neutron, dbConfigMapName)

			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(tc.wantCause))
			g.Expect(neutron.Status.TargetRelease).To(BeEmpty())
			g.Expect(neutron.Status.UpgradePhase).To(BeEmpty())
			cond := neutronCondition(neutron, "DatabaseReady")
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(tc.reason))
			recorder, ok := r.Recorder.(*record.FakeRecorder)
			g.Expect(ok).To(BeTrue())
			g.Expect(collectEvents(recorder)).To(ContainElement(ContainSubstring("Warning " + tc.reason)))
			expectNoJob(t, r, neutron, "db-sync")
			expectNoJob(t, r, neutron, "db-expand")
		})
	}
}

// TestReconcileDatabase_InstalledMarkersPromotedOnSuccess covers the epilogue: a
// completed db-sync promotes the release marker, clears the in-flight target,
// and records the image that migrated the schema, which is what lets the release
// gate tell a real bump from a spec-only edit.
func TestReconcileDatabase_InstalledMarkersPromotedOnSuccess(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	r := newNeutronTestReconciler(neutron)

	_, err := r.reconcileDatabase(context.Background(), r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(simulators.SimulateJobComplete(context.Background(), r.Client, neutronJobKey(neutron, "db-sync"))).To(Succeed())

	res, err := r.reconcileDatabase(context.Background(), r.Client, neutron, dbConfigMapName)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(neutron.Status.InstalledRelease).To(Equal("2026.1"))
	g.Expect(neutron.Status.TargetRelease).To(BeEmpty())
	g.Expect(neutron.Status.InstalledImage).To(Equal("ghcr.io/c5c3/neutron:2026.1"))
	cond := neutronCondition(neutron, "DatabaseReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(database.ReasonDatabaseSynced))
}

// TestReconcileDatabase_DBSyncMetricEmittedOncePerUID pins the dedupe: a
// completed Job stays completed, so every later pass observes the same terminal
// state and the counter must not track the number of passes.
func TestReconcileDatabase_DBSyncMetricEmittedOncePerUID(t *testing.T) {
	g := NewGomegaWithT(t)
	g.Expect(neutronmetrics.Register()).To(Succeed())

	neutron := validNeutron()
	neutron.Name = "db-sync-metric"
	t.Cleanup(func() { neutronmetrics.DeleteForNeutron(neutron.Name, neutron.Namespace) })
	r := newNeutronTestReconciler(neutron, completedSyncJob(neutron, dbConfigMapName, "db-sync-metric-uid"))

	// The counter carries the terminal result, the duration histogram does not.
	counterLabels := map[string]string{
		"neutron": neutron.Name, "namespace": neutron.Namespace, "result": "succeeded",
	}
	durationLabels := map[string]string{"neutron": neutron.Name, "namespace": neutron.Namespace}
	for range 3 {
		_, err := r.reconcileDatabase(context.Background(), r.Client, neutron, dbConfigMapName)
		g.Expect(err).NotTo(HaveOccurred())
	}

	g.Expect(neutron.Annotations).To(HaveKey(dbJobUIDAnnotationKey("db-sync")),
		"the terminal metric must stamp the dedupe annotation so the run is counted once")
	g.Expect(counterValue(t, "neutron_operator_db_sync_total", counterLabels)).To(Equal(1.0))
	g.Expect(histogramSampleCount(t, "neutron_operator_db_sync_duration_seconds", durationLabels)).To(Equal(uint64(1)))
}

// TestReconcileDatabase_UpgradeWalk drives a 2026.1 → 2026.2 bump through every
// phase the shared flow runs, asserting the command each phase Job carries. The
// migrate phase is the neutron-specific one: neutron has no data-migration
// command, so the phase runs neutron-db-manage current, which prints the
// revision each branch sits at and exits 0.
//
// The RollingUpdate → Contracting flip is the deployment step's, so the walk
// stops at RollingUpdate, asserts no contract Job exists yet, and enters the
// contract phase the way that step would.
func TestReconcileDatabase_UpgradeWalk(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := upgradingNeutron()
	r := newNeutronTestReconciler(neutron)

	// Pass 1: the bump is detected and the flow is initiated.
	res, err := r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
	g.Expect(neutron.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseExpanding))
	g.Expect(neutron.Status.TargetRelease).To(Equal("2026.2"))

	// Pass 2: the expand Job is created and the phase waits on it.
	res, err = r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueUpgradeWait))
	g.Expect(getJob(t, r, neutron, "db-expand").Spec.Template.Spec.Containers[0].Command).To(Equal([]string{
		"neutron-db-manage",
		"--config-file", "/etc/neutron/neutron.conf",
		"--config-file", "/etc/neutron/ml2_conf.ini",
		"upgrade", "--expand",
	}))
	g.Expect(neutronCondition(neutron, "DatabaseReady").Reason).To(Equal(database.ReasonExpandInProgress))

	// Pass 3: the completed expand Job advances the phase.
	g.Expect(simulators.SimulateJobComplete(ctx, r.Client, neutronJobKey(neutron, "db-expand"))).To(Succeed())
	_, err = r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(neutron.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseMigrating))

	// Pass 4: the migrate Job reports the revision rather than migrating data.
	_, err = r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getJob(t, r, neutron, "db-migrate").Spec.Template.Spec.Containers[0].Command).To(Equal([]string{
		"neutron-db-manage",
		"--config-file", "/etc/neutron/neutron.conf",
		"--config-file", "/etc/neutron/ml2_conf.ini",
		"current",
	}))

	// Pass 5: the completed migrate Job hands over to the Deployment rollout.
	g.Expect(simulators.SimulateJobComplete(ctx, r.Client, neutronJobKey(neutron, "db-migrate"))).To(Succeed())
	_, err = r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(neutron.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseRollingUpdate))
	g.Expect(neutronCondition(neutron, "DatabaseReady").Reason).To(Equal(database.ReasonUpgradeRollingUpdate))

	// Pass 6: the schema is not contracted while the old image may still serve.
	_, err = r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	expectNoJob(t, r, neutron, "db-contract")
	g.Expect(neutron.Status.InstalledRelease).To(Equal("2026.1"))

	// The deployment step flips the phase once the rollout has drained the old
	// image (covered by the deployment test); from there the contract Job runs.
	neutron.Status.UpgradePhase = commonv1.UpgradePhaseContracting
	_, err = r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getJob(t, r, neutron, "db-contract").Spec.Template.Spec.Containers[0].Command).To(Equal([]string{
		"neutron-db-manage",
		"--config-file", "/etc/neutron/neutron.conf",
		"--config-file", "/etc/neutron/ml2_conf.ini",
		"upgrade", "--contract",
	}))

	// The completed contract Job promotes the release and clears the upgrade.
	g.Expect(simulators.SimulateJobComplete(ctx, r.Client, neutronJobKey(neutron, "db-contract"))).To(Succeed())
	res, err = r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(neutron.Status.InstalledRelease).To(Equal("2026.2"))
	g.Expect(neutron.Status.TargetRelease).To(BeEmpty())
	g.Expect(neutron.Status.UpgradePhase).To(BeEmpty())
	cond := neutronCondition(neutron, "DatabaseReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(database.ReasonDatabaseSynced))
}

// TestReconcileDatabase_UpgradePhaseFailureIsAHardError covers the phase-failure
// path: a permanently failed expand Job stops the walk with the shared reason
// and a Warning event, so the migrate phase never runs against a half-expanded
// schema.
func TestReconcileDatabase_UpgradePhaseFailureIsAHardError(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := upgradingNeutron()
	neutron.Status.TargetRelease = "2026.2"
	neutron.Status.UpgradePhase = commonv1.UpgradePhaseExpanding
	r := newNeutronTestReconciler(neutron)

	_, err := r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	failed := getJob(t, r, neutron, "db-expand")
	failed.Status.Failed = 5
	failed.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	g.Expect(r.Status().Update(ctx, failed)).To(Succeed())

	_, err = r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)

	g.Expect(err).To(HaveOccurred())
	cond := neutronCondition(neutron, "DatabaseReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(database.ReasonExpandFailed))
	g.Expect(neutron.Status.InstalledRelease).To(Equal("2026.1"))
	recorder, ok := r.Recorder.(*record.FakeRecorder)
	g.Expect(ok).To(BeTrue())
	g.Expect(collectEvents(recorder)).To(ContainElement(ContainSubstring("Warning ExpandFailed")))
}

// TestReconcileDatabase_AbortReachableWhileTheImageNamesTheTarget covers the
// escape hatch out of a wedged upgrade. Reverting spec.openStackRelease to the
// installed release is the shared flow's abort trigger, and the operator does
// that before touching spec.image, so the mismatch guard must stand aside: the
// pass has to delete the phase Jobs and clear the phase rather than requeue on
// ImageReleaseMismatch forever.
func TestReconcileDatabase_AbortReachableWhileTheImageNamesTheTarget(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := upgradingNeutron()
	neutron.Status.TargetRelease = "2026.2"
	neutron.Status.UpgradePhase = commonv1.UpgradePhaseExpanding
	r := newNeutronTestReconciler(neutron)

	// One mid-upgrade pass creates the expand Job the abort has to clean up.
	_, err := r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())
	getJob(t, r, neutron, "db-expand")

	// The abort edit: only spec.openStackRelease goes back to the installed
	// release, while spec.image.tag still names the target the upgrade was
	// heading for.
	neutron.Spec.OpenStackRelease = "2026.1"

	res, err := r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
	g.Expect(neutron.Status.UpgradePhase).To(BeEmpty())
	g.Expect(neutron.Status.TargetRelease).To(BeEmpty())
	g.Expect(neutron.Status.InstalledRelease).To(Equal("2026.1"))
	expectNoJob(t, r, neutron, "db-expand")
	if cond := neutronCondition(neutron, "DatabaseReady"); cond != nil {
		g.Expect(cond.Reason).NotTo(Equal(conditionReasonImageReleaseMismatch),
			"the mismatch guard must not block a revert-to-installed abort")
	}
	recorder, ok := r.Recorder.(*record.FakeRecorder)
	g.Expect(ok).To(BeTrue())
	g.Expect(collectEvents(recorder)).To(ContainElement(ContainSubstring("Normal UpgradeAborted")))
}

// TestReconcileDatabase_MidUpgradeImageDriftBlocks is the twin of the abort
// case: spec.openStackRelease still requests the target, so reverting
// spec.image.tag alone is drift rather than an abort. The shared flow's
// target-changed guard only watches spec.openStackRelease and would let it
// through, dispatching phase Jobs built from the previous release's binary.
func TestReconcileDatabase_MidUpgradeImageDriftBlocks(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := upgradingNeutron()
	neutron.Status.TargetRelease = "2026.2"
	neutron.Status.UpgradePhase = commonv1.UpgradePhaseExpanding
	neutron.Spec.Image.Tag = "2026.1"
	r := newNeutronTestReconciler(neutron)

	res, err := r.reconcileDatabase(ctx, r.Client, neutron, dbConfigMapName)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	cond := neutronCondition(neutron, "DatabaseReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonImageReleaseMismatch))
	// The upgrade state is untouched and no phase Job was dispatched.
	g.Expect(neutron.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseExpanding))
	g.Expect(neutron.Status.TargetRelease).To(Equal("2026.2"))
	expectNoJob(t, r, neutron, "db-expand")
}

// TestNeutronJobs_PodSettings pins the pod settings of the db-sync Job, the upgrade phases and the ovn-db-sync CronJob, which resolves its resources through the request floor: unset, every
// container renders the Job resources and no priority class or placement; the
// API Deployment's priority class and node selector carry over; spec.jobs
// overrides both.
func TestNeutronJobs_PodSettings(t *testing.T) {
	type pod struct {
		spec  corev1.PodSpec
		floor bool
	}
	podSpecs := func(o *neutronv1alpha1.Neutron) map[string]pod {
		return map[string]pod{
			"db-sync":     {spec: database.SyncJob(neutronJobSetParams(o, pinDeploymentConfigMapName)).Spec.Template.Spec, floor: false},
			"db-expand":   {spec: database.BuildJob(neutronJobSetParams(o, pinDeploymentConfigMapName), o.Spec.Image.Reference(), "db-expand", nil, 4).Spec.Template.Spec, floor: false},
			"ovn-db-sync": {spec: buildOVNDBSyncCronJob(o, pinDeploymentConfigMapName).Spec.JobTemplate.Spec.Template.Spec, floor: true},
		}
	}
	defaults := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("70m"), corev1.ResourceMemory: resource.MustParse("368Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("368Mi")},
	}
	floor := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("70m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
	}

	for _, tc := range []struct {
		name         string
		mutate       func(o *neutronv1alpha1.Neutron)
		wantPriority string
		wantSelector map[string]string
	}{
		{name: "defaults", mutate: func(*neutronv1alpha1.Neutron) {}},
		{
			name: "API Deployment fallback",
			mutate: func(o *neutronv1alpha1.Neutron) {
				o.Spec.Deployment.PriorityClassName = ptr.To("high")
				o.Spec.Deployment.NodeSelector = map[string]string{"a": "b"}
			},
			wantPriority: "high",
			wantSelector: map[string]string{"a": "b"},
		},
		{
			name: "spec.jobs override",
			mutate: func(o *neutronv1alpha1.Neutron) {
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
			o := validNeutron()
			tc.mutate(o)

			for name, p := range podSpecs(o) {
				want := defaults
				if p.floor {
					want = floor
				}
				g.Expect(p.spec.PriorityClassName).To(Equal(tc.wantPriority), name)
				g.Expect(p.spec.NodeSelector).To(Equal(tc.wantSelector), name)
				for _, c := range append(p.spec.InitContainers, p.spec.Containers...) {
					g.Expect(c.Resources).To(Equal(want), "%s/%s", name, c.Name)
				}
			}
		})
	}
}
