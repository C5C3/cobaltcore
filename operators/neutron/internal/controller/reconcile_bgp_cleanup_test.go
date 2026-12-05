// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/job"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil/simulators"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// bgpCleanupJobKey addresses the cleanup Job of the shared fixture.
var bgpCleanupJobKey = client.ObjectKey{Namespace: testNamespace, Name: testNeutronName + "-bgp-cleanup"}

// testOVNEndpoints is what the endpoint step resolves for the shared fixture.
var testOVNEndpoints = resolvedOVNEndpoints{nbAddress: testNorthboundAddress, sbAddress: testSouthboundAddress}

// detachedNeutron returns a Neutron whose spec.bgp was cleared after a
// configuration loading the plugin was written: the state the cleanup Job runs
// in. The generation is past the one the plugin was enabled at.
func detachedNeutron() *neutronv1alpha1.Neutron {
	neutron := validNeutron()
	neutron.Generation = 3
	neutron.Status.BGPTopologyPresent = true
	return neutron
}

// pluginFreeDeployments returns the API Deployment and the two worker
// Deployments rolled out onto deploymentConfigMapName, the configuration
// without the plugin.
func pluginFreeDeployments(neutron *neutronv1alpha1.Neutron) []client.Object {
	return append(readyWorkerDeployments(neutron), readyNeutronDeployment(neutron))
}

// ownedBGPCleanupJob returns a cleanup Job the Neutron controls, carrying the
// rerun key generation and the given terminal condition, or none when it is
// empty.
func ownedBGPCleanupJob(neutron *neutronv1alpha1.Neutron, generation string,
	condition batchv1.JobConditionType,
) *batchv1.Job {
	cleanup := buildBGPCleanupJob(neutron, testOVNEndpoints)
	cleanup.Annotations = map[string]string{job.PodSpecHashAnnotation: generation}
	cleanup.OwnerReferences = []metav1.OwnerReference{{
		APIVersion:         neutronv1alpha1.GroupVersion.String(),
		Kind:               "Neutron",
		Name:               neutron.Name,
		UID:                neutron.UID,
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}}
	if condition != "" {
		cleanup.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue}}
	}
	return cleanup
}

// getBGPCleanupJob reads the cleanup Job, returning nil when it is absent.
func getBGPCleanupJob(t *testing.T, c client.Client) *batchv1.Job {
	t.Helper()
	var cleanup batchv1.Job
	err := c.Get(context.Background(), bgpCleanupJobKey, &cleanup)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("reading the cleanup Job: %v", err)
	}
	return &cleanup
}

// bgpEvents drains the events the reconciler recorded.
func bgpEvents(r *NeutronReconciler) []string {
	rec, ok := r.Recorder.(*record.FakeRecorder)
	if !ok {
		return nil
	}
	return collectEvents(rec)
}

// TestBGPPluginConfigured pins how the step reads the plugin off the spec: the
// operator's own list follows spec.bgp, and a service_plugins override decides
// alone, because it wins the merge key by key.
func TestBGPPluginConfigured(t *testing.T) {
	cases := []struct {
		name     string
		bgp      bool
		override *string
		want     bool
	}{
		{name: "neither spec.bgp nor an override", want: false},
		{name: "spec.bgp", bgp: true, want: true},
		{name: "an override dropping the plugin under spec.bgp", bgp: true, override: ptr.To("ovn-router"), want: false},
		{name: "an override adding the plugin", override: ptr.To("ovn-router, ovn-bgp"), want: true},
		{name: "an override naming a longer plugin", override: ptr.To("ovn-router,ovn-bgp-extra"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			neutron := validNeutron()
			if tc.bgp {
				neutron.Spec.BGP = &neutronv1alpha1.NeutronBGPSpec{}
			}
			if tc.override != nil {
				neutron.Spec.ExtraConfig = map[string]map[string]string{"DEFAULT": {"service_plugins": *tc.override}}
			}
			g.Expect(bgpPluginConfigured(neutron)).To(Equal(tc.want))
		})
	}
}

// TestReconcileBGPCleanup_NotRequired covers a Neutron that never loaded the
// plugin: nothing is read and no Job is created.
func TestReconcileBGPCleanup_NotRequired(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	r := newNeutronTestReconciler(neutron)

	res, err := r.reconcileBGPCleanup(context.Background(), r.Client, neutron, deploymentConfigMapName,
		testOVNEndpoints)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	cond := neutronCondition(neutron, conditionTypeBGPReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonBGPNotRequired))
	g.Expect(getBGPCleanupJob(t, r.Client)).To(BeNil())
	g.Expect(bgpEvents(r)).To(BeEmpty())
}

// TestReconcileBGPCleanup_PluginEnabled covers a re-attach: with the plugin
// configured again a cleanup Job still in flight is deleted, so it cannot remove
// the rows the plugin rebuilds, while a finished one and one this Neutron does
// not control stay.
func TestReconcileBGPCleanup_PluginEnabled(t *testing.T) {
	cases := []struct {
		name      string
		job       func(*neutronv1alpha1.Neutron) *batchv1.Job
		wantGone  bool
		wantNoJob bool
	}{
		{name: "no Job", wantNoJob: true},
		{
			name: "a running Job is deleted",
			job: func(n *neutronv1alpha1.Neutron) *batchv1.Job {
				return ownedBGPCleanupJob(n, "2", "")
			},
			wantGone: true,
		},
		{
			name: "a completed Job stays",
			job: func(n *neutronv1alpha1.Neutron) *batchv1.Job {
				return ownedBGPCleanupJob(n, "2", batchv1.JobComplete)
			},
		},
		{
			name: "a failed Job stays",
			job: func(n *neutronv1alpha1.Neutron) *batchv1.Job {
				return ownedBGPCleanupJob(n, "2", batchv1.JobFailed)
			},
		},
		{
			name: "a running Job another controller owns stays",
			job: func(n *neutronv1alpha1.Neutron) *batchv1.Job {
				cleanup := ownedBGPCleanupJob(n, "2", "")
				cleanup.OwnerReferences[0].UID = "somebody-else"
				return cleanup
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			neutron := detachedNeutron()
			neutron.Spec.BGP = &neutronv1alpha1.NeutronBGPSpec{}
			objs := []client.Object{neutron}
			if tc.job != nil {
				objs = append(objs, tc.job(neutron))
			}
			r := newNeutronTestReconciler(objs...)

			res, err := r.reconcileBGPCleanup(context.Background(), r.Client, neutron, deploymentConfigMapName,
				testOVNEndpoints)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			cond := neutronCondition(neutron, conditionTypeBGPReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(cond.Reason).To(Equal(conditionReasonBGPPluginEnabled))
			g.Expect(neutron.Status.BGPTopologyPresent).To(BeTrue(), "the plugin keeps its rows")
			cleanup := getBGPCleanupJob(t, r.Client)
			if tc.wantGone || tc.wantNoJob {
				g.Expect(cleanup).To(BeNil())
			} else {
				g.Expect(cleanup).NotTo(BeNil())
			}
		})
	}
}

// TestReconcileBGPCleanup_WaitsForThePluginFreeRollout covers the gate: the
// rows go only once the API Deployment and both worker Deployments run nothing
// but pods of the configuration without the plugin, because a pod still loading
// it rebuilds what the Job removes.
func TestReconcileBGPCleanup_WaitsForThePluginFreeRollout(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(n *neutronv1alpha1.Neutron, objs []client.Object) []client.Object
		waiting string
	}{
		{
			name: "the API Deployment does not exist",
			mutate: func(n *neutronv1alpha1.Neutron, _ []client.Object) []client.Object {
				return readyWorkerDeployments(n)
			},
			waiting: "Deployment " + testNeutronName,
		},
		{
			name: "the API Deployment mounts the previous ConfigMap",
			mutate: func(n *neutronv1alpha1.Neutron, _ []client.Object) []client.Object {
				api := buildNeutronDeployment(n, "neutron-config-with-bgp", "", "", "", "", "")
				markDeploymentRolledOut(api)
				return append(readyWorkerDeployments(n), api)
			},
			waiting: "Deployment " + testNeutronName,
		},
		{
			name: "the periodic workers have not rolled out",
			mutate: func(_ *neutronv1alpha1.Neutron, objs []client.Object) []client.Object {
				deploy := objs[0].(*appsv1.Deployment)
				deploy.Status.UpdatedReplicas = 0
				return objs
			},
			waiting: "Deployment " + testNeutronName + "-" + componentPeriodicWorkers,
		},
		{
			name: "a maintenance worker pod is terminating",
			mutate: func(_ *neutronv1alpha1.Neutron, objs []client.Object) []client.Object {
				deploy := objs[1].(*appsv1.Deployment)
				deploy.Status.TerminatingReplicas = ptr.To(int32(1))
				return objs
			},
			waiting: "Deployment " + testNeutronName + "-" + componentOVNMaintenanceWorker,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			neutron := detachedNeutron()
			objs := append(tc.mutate(neutron, pluginFreeDeployments(neutron)), neutron)
			r := newNeutronTestReconciler(objs...)

			res, err := r.reconcileBGPCleanup(context.Background(), r.Client, neutron, deploymentConfigMapName,
				testOVNEndpoints)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
			cond := neutronCondition(neutron, conditionTypeBGPReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(conditionReasonBGPCleanupPending))
			g.Expect(cond.Message).To(ContainSubstring("Waiting for " + tc.waiting + " to run only pods"))
			g.Expect(cond.Message).To(ContainSubstring("Job " + bgpCleanupJobKey.Name))
			g.Expect(getBGPCleanupJob(t, r.Client)).To(BeNil())
			g.Expect(neutron.Status.BGPTopologyPresent).To(BeTrue())
		})
	}
}

// TestReconcileBGPCleanup_RunsTheJobOnce walks a detach: the Job is created
// once the rollout is plugin-free, reported while it runs, and its completion
// clears the flag and records one event, after which the step reports nothing
// left to do and creates no second Job.
func TestReconcileBGPCleanup_RunsTheJobOnce(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := detachedNeutron()
	r := newNeutronTestReconciler(append(pluginFreeDeployments(neutron), neutron)...)
	run := func() (bool, error) {
		res, err := r.reconcileBGPCleanup(ctx, r.Client, neutron, deploymentConfigMapName, testOVNEndpoints)
		return res.RequeueAfter == commonreconcile.RequeueDeploymentPolling, err
	}

	requeued, err := run()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(requeued).To(BeTrue())
	cleanup := getBGPCleanupJob(t, r.Client)
	g.Expect(cleanup).NotTo(BeNil())
	g.Expect(cleanup.Annotations).To(HaveKeyWithValue(job.PodSpecHashAnnotation, "3"),
		"the rerun key is the generation")
	g.Expect(metav1.IsControlledBy(cleanup, neutron)).To(BeTrue())
	cond := neutronCondition(neutron, conditionTypeBGPReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonBGPCleanupRunning))
	g.Expect(cond.Message).To(Equal("Job neutron-bgp-cleanup is removing the bgp-* rows from the Northbound database"))
	g.Expect(neutron.Status.BGPTopologyPresent).To(BeTrue())

	g.Expect(simulators.SimulateJobComplete(ctx, r.Client, bgpCleanupJobKey)).To(Succeed())
	requeued, err = run()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(requeued).To(BeFalse())
	g.Expect(neutron.Status.BGPTopologyPresent).To(BeFalse())
	cond = neutronCondition(neutron, conditionTypeBGPReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonBGPNotRequired))
	g.Expect(cond.Message).To(ContainSubstring("Job neutron-bgp-cleanup removed the rows"))
	g.Expect(bgpEvents(r)).To(ConsistOf(
		"Normal BGPTopologyRemoved Job neutron-bgp-cleanup removed the bgp-* rows of the ovn-bgp plugin " +
			"from the Northbound database; its pod log counts them per table"))

	requeued, err = run()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(requeued).To(BeFalse())
	g.Expect(neutronCondition(neutron, conditionTypeBGPReady).Reason).To(Equal(conditionReasonBGPNotRequired))
	g.Expect(bgpEvents(r)).To(BeEmpty(), "a cleared flag records no second event")
}

// TestReconcileBGPCleanup_FailedJob covers a cleanup that did not remove the
// rows: the condition and a Warning event name the Job, the flag stays so the
// cleanup is not forgotten, and the step returns no error and no requeue, so
// the steps behind it still run. Deleting the Job runs it again.
func TestReconcileBGPCleanup_FailedJob(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := detachedNeutron()
	failed := ownedBGPCleanupJob(neutron, "3", batchv1.JobFailed)
	r := newNeutronTestReconciler(append(pluginFreeDeployments(neutron), neutron, failed)...)

	res, err := r.reconcileBGPCleanup(ctx, r.Client, neutron, deploymentConfigMapName, testOVNEndpoints)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(neutron.Status.BGPTopologyPresent).To(BeTrue())
	cond := neutronCondition(neutron, conditionTypeBGPReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonBGPCleanupFailed))
	g.Expect(cond.Message).To(ContainSubstring("Job neutron-bgp-cleanup did not remove the bgp-* rows"))
	g.Expect(cond.Message).To(ContainSubstring("Delete the Job to run it again"))
	events := bgpEvents(r)
	g.Expect(events).To(HaveLen(1))
	g.Expect(events[0]).To(HavePrefix("Warning BGPCleanupFailed Job neutron-bgp-cleanup did not remove"))

	g.Expect(r.Client.Delete(ctx, failed)).To(Succeed())
	res, err = r.reconcileBGPCleanup(ctx, r.Client, neutron, deploymentConfigMapName, testOVNEndpoints)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
	g.Expect(neutronCondition(neutron, conditionTypeBGPReady).Reason).To(Equal(conditionReasonBGPCleanupRunning))
	g.Expect(getBGPCleanupJob(t, r.Client)).NotTo(BeNil())
}

// TestReconcileBGPCleanup_ALaterDetachRunsAgain covers attach, detach, attach,
// detach: the Job the first detach completed carries an older generation, so
// the second detach replaces it rather than reading its completion as its own.
func TestReconcileBGPCleanup_ALaterDetachRunsAgain(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := detachedNeutron()
	neutron.Generation = 5
	previous := ownedBGPCleanupJob(neutron, "3", batchv1.JobComplete)
	r := newNeutronTestReconciler(append(pluginFreeDeployments(neutron), neutron, previous)...)

	res, err := r.reconcileBGPCleanup(ctx, r.Client, neutron, deploymentConfigMapName, testOVNEndpoints)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
	g.Expect(neutron.Status.BGPTopologyPresent).To(BeTrue())
	g.Expect(neutronCondition(neutron, conditionTypeBGPReady).Reason).To(Equal(conditionReasonBGPCleanupRunning))
	g.Expect(bgpEvents(r)).To(BeEmpty())
	cleanup := getBGPCleanupJob(t, r.Client)
	g.Expect(cleanup).NotTo(BeNil())
	g.Expect(cleanup.Annotations).To(HaveKeyWithValue(job.PodSpecHashAnnotation, "5"))
	g.Expect(cleanup.Status.Conditions).To(BeEmpty(), "a new Job replaced the completed one")
}

// TestReconcileBGPCleanup_ReadFailurePropagates covers an API error on the
// gate's read: it is returned with the Deployment named, and the condition is
// left to the pipeline's error attribution.
func TestReconcileBGPCleanup_ReadFailurePropagates(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := detachedNeutron()
	boom := errors.New("etcdserver: request timed out")
	c := neutronFakeClientBuilder(neutron).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
				opts ...client.GetOption,
			) error {
				if _, isDeployment := obj.(*appsv1.Deployment); isDeployment {
					return boom
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

	_, err := r.reconcileBGPCleanup(context.Background(), r.Client, neutron, deploymentConfigMapName,
		testOVNEndpoints)

	g.Expect(err).To(MatchError(boom))
	g.Expect(err).To(MatchError(ContainSubstring("reading Deployment " + testNeutronName)))
	g.Expect(neutronCondition(neutron, conditionTypeBGPReady)).To(BeNil())
}

// TestReconcileBGPCleanup_ReattachJobErrorsPropagate covers the API errors of
// a re-attach: a failed read or delete of the cleanup Job is returned with the
// Job named and reports no BGPPluginEnabled, because a Job left running would
// go on removing the rows the plugin rebuilds. A Job already being deleted is
// not deleted again.
func TestReconcileBGPCleanup_ReattachJobErrorsPropagate(t *testing.T) {
	boom := errors.New("etcdserver: request timed out")
	reattached := func() *neutronv1alpha1.Neutron {
		neutron := detachedNeutron()
		neutron.Spec.BGP = &neutronv1alpha1.NeutronBGPSpec{}
		return neutron
	}

	t.Run("reading the Job fails", func(t *testing.T) {
		g := NewGomegaWithT(t)
		neutron := reattached()
		c := neutronFakeClientBuilder(neutron).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
					opts ...client.GetOption,
				) error {
					if _, isJob := obj.(*batchv1.Job); isJob {
						return boom
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}).
			Build()
		r := &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

		_, err := r.reconcileBGPCleanup(context.Background(), r.Client, neutron, deploymentConfigMapName,
			testOVNEndpoints)

		g.Expect(err).To(MatchError(boom))
		g.Expect(err).To(MatchError(ContainSubstring("reading BGP cleanup Job " + bgpCleanupJobKey.Name)))
		g.Expect(neutronCondition(neutron, conditionTypeBGPReady)).To(BeNil())
	})

	t.Run("deleting the running Job fails", func(t *testing.T) {
		g := NewGomegaWithT(t)
		neutron := reattached()
		c := neutronFakeClientBuilder(neutron, ownedBGPCleanupJob(neutron, "3", "")).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
					opts ...client.DeleteOption,
				) error {
					if _, isJob := obj.(*batchv1.Job); isJob {
						return boom
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()
		r := &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

		_, err := r.reconcileBGPCleanup(context.Background(), r.Client, neutron, deploymentConfigMapName,
			testOVNEndpoints)

		g.Expect(err).To(MatchError(boom))
		g.Expect(err).To(MatchError(ContainSubstring("deleting BGP cleanup Job " + bgpCleanupJobKey.Name)))
		g.Expect(neutronCondition(neutron, conditionTypeBGPReady)).To(BeNil())
		g.Expect(getBGPCleanupJob(t, r.Client)).NotTo(BeNil())
	})

	t.Run("a Job already being deleted is left to finish", func(t *testing.T) {
		g := NewGomegaWithT(t)
		neutron := reattached()
		deleting := ownedBGPCleanupJob(neutron, "3", "")
		deleting.Finalizers = []string{"test.c5c3.io/hold"}
		deleting.DeletionTimestamp = ptr.To(metav1.Now())
		deletes := 0
		c := neutronFakeClientBuilder(neutron, deleting).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
					opts ...client.DeleteOption,
				) error {
					deletes++
					return cl.Delete(ctx, obj, opts...)
				},
			}).
			Build()
		r := &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

		res, err := r.reconcileBGPCleanup(context.Background(), r.Client, neutron, deploymentConfigMapName,
			testOVNEndpoints)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsZero()).To(BeTrue())
		g.Expect(deletes).To(BeZero())
		g.Expect(neutronCondition(neutron, conditionTypeBGPReady).Reason).To(Equal(conditionReasonBGPPluginEnabled))
	})
}

// TestReconcileBGPCleanup_JobCreateFailurePropagates covers a cleanup Job the
// API refuses to create: the error is returned with the step named, the flag
// stays so the next pass tries again, and no removal is reported.
func TestReconcileBGPCleanup_JobCreateFailurePropagates(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := detachedNeutron()
	boom := errors.New("admission webhook denied the request")
	c := neutronFakeClientBuilder(append(pluginFreeDeployments(neutron), neutron)...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption,
			) error {
				if _, isJob := obj.(*batchv1.Job); isJob {
					return boom
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

	_, err := r.reconcileBGPCleanup(context.Background(), r.Client, neutron, deploymentConfigMapName,
		testOVNEndpoints)

	g.Expect(err).To(MatchError(boom))
	g.Expect(err).To(MatchError(ContainSubstring("running BGP cleanup Job")))
	g.Expect(neutron.Status.BGPTopologyPresent).To(BeTrue())
	g.Expect(getBGPCleanupJob(t, r.Client)).To(BeNil())
	g.Expect(bgpEvents(r)).To(BeEmpty())
}

// TestNeutronReconcile_BGPCleanupRunsAfterWorkers pins the place of the cleanup
// step in the Neutron pipeline. It runs directly behind Workers: the gate
// compares the ConfigMap each worker Deployment mounts with the one Config
// rendered on the same pass, and Workers is the step that writes those
// Deployments. It runs ahead of the unnamed parallel group, which it hands its
// poll to.
func TestNeutronReconcile_BGPCleanupRunsAfterWorkers(t *testing.T) {
	g := NewGomegaWithT(t)
	r := &NeutronReconciler{}

	var names []string
	for _, step := range r.pipelineSteps(nil, validNeutron()) {
		names = append(names, step.Name)
	}

	cleanup := slices.Index(names, "BGPCleanup")
	g.Expect(cleanup).To(BeNumerically(">", 0), "the pipeline runs BGPCleanup behind another step: %v", names)
	g.Expect(names[cleanup-1]).To(Equal("Workers"), "BGPCleanup directly follows Workers: %v", names)
	g.Expect(slices.Index(names, "")).To(BeNumerically(">", cleanup),
		"the parallel group runs behind BGPCleanup: %v", names)
}

// TestNeutronReconcile_WaitingCleanupRunsTheParallelGroup covers a detach that
// waits for the plugin-free rollout: the pass still runs every member of the
// parallel group, so an edit to the network policy, the gateway or the
// autoscaler lands and the API health is probed, and it ends with the cleanup's
// poll.
func TestNeutronReconcile_WaitingCleanupRunsTheParallelGroup(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := detachedNeutron()
	r := newNeutronTestReconciler(neutron)
	steps := r.pipelineSteps(r.Client, neutron)
	cleanup := slices.IndexFunc(steps, func(s commonreconcile.Step) bool { return s.Name == "BGPCleanup" })
	g.Expect(cleanup).To(BeNumerically(">=", 0))

	res, err := commonreconcile.RunPipeline(context.Background(), instrumenter.Instrument, steps[cleanup:])

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(BeNumerically(">", 0))
	g.Expect(res.RequeueAfter).To(BeNumerically("<=", commonreconcile.RequeueDeploymentPolling))
	g.Expect(neutronCondition(neutron, conditionTypeBGPReady).Reason).To(Equal(conditionReasonBGPCleanupPending))
	for _, sub := range r.parallelSteps(r.Client, testOVNEndpoints, 0) {
		g.Expect(neutronCondition(neutron, sub.ConditionType)).NotTo(BeNil(),
			"the parallel member %s ran while the cleanup waits", sub.Name)
	}
}

// TestBuildBGPCleanupJob pins the Job's shape: one attempt within a deadline,
// the Neutron image running the script, and nothing mounted or sourced beyond
// the OVN client identity and the Northbound address, because the script reads
// neither the database nor the broker.
func TestBuildBGPCleanupJob(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := detachedNeutron()

	cleanup := buildBGPCleanupJob(neutron, testOVNEndpoints)

	g.Expect(cleanup.Name).To(Equal(bgpCleanupJobKey.Name))
	g.Expect(cleanup.Namespace).To(Equal(testNamespace))
	g.Expect(cleanup.Labels).To(Equal(componentLabels(neutron, componentBGPCleanup)))
	g.Expect(cleanup.Spec.BackoffLimit).To(Equal(ptr.To(int32(0))))
	g.Expect(cleanup.Spec.ActiveDeadlineSeconds).To(Equal(ptr.To(int64(600))))
	pod := cleanup.Spec.Template.Spec
	g.Expect(cleanup.Spec.Template.Labels).To(Equal(cleanup.Labels))
	g.Expect(pod.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
	g.Expect(pod.SecurityContext.FSGroup).To(Equal(ptr.To(deployment.OpenStackUID)))
	g.Expect(pod.Volumes).To(HaveLen(1))
	g.Expect(pod.Volumes[0].Secret).NotTo(BeNil())
	g.Expect(pod.Volumes[0].Secret.SecretName).To(Equal(ovnClientSecretName(neutron)))
	g.Expect(pod.Containers).To(HaveLen(1))
	c := pod.Containers[0]
	g.Expect(c.Name).To(Equal("bgp-cleanup"))
	g.Expect(c.Image).To(Equal(neutron.Spec.Image.Reference()))
	g.Expect(c.Command).To(Equal([]string{"python3", "-c", bgpCleanupScript}))
	g.Expect(c.Env).To(Equal([]corev1.EnvVar{{Name: "OVN_NB_CONNECTION", Value: testNorthboundAddress}}))
	g.Expect(c.EnvFrom).To(BeEmpty())
	g.Expect(c.VolumeMounts).To(Equal([]corev1.VolumeMount{{
		Name: pod.Volumes[0].Name, MountPath: ovnTLSMountPath, ReadOnly: true,
	}}))
	g.Expect(c.SecurityContext).To(Equal(deployment.RestrictedSecurityContext()))
	g.Expect(c.TerminationMessagePolicy).To(Equal(corev1.TerminationMessageFallbackToLogsOnError))
	g.Expect(c.Resources.Requests).NotTo(BeEmpty(), "the Job pod carries the request floor")
}

// The Python stubs the script runs against. They stand in for ovs.stream and
// the three ovsdbapp modules the script imports, and read and write files in
// the directory FAKE_NB_STATE names: nb.json holds the rows, unreachable the
// number of attempts that find no database, schema_error an error the first
// attempt raises instead, start_error the error the API raises when its
// connection does not start, and refuse the error the commit of transaction
// number refuse_txn (1 when absent) raises. Every call lands in calls, one line
// each, which is the test's view of what the script asked the database for.
var bgpCleanupStubs = map[string]string{
	"fakenb.py": `import os
import time

STATE = os.environ["FAKE_NB_STATE"]


def path(name):
    return os.path.join(STATE, name)


def log(line):
    with open(path("calls"), "a") as f:
        f.write(line + "\n")


def read(name):
    try:
        with open(path(name)) as f:
            return f.read()
    except FileNotFoundError:
        return None


# The script waits 5 s between attempts; the stub records the wait instead.
time.sleep = lambda seconds: log("sleep %s" % seconds)
`,
	"ovs/__init__.py": "",
	"ovs/stream.py": `import fakenb


class Stream:
    @staticmethod
    def ssl_set_private_key_file(name):
        fakenb.log("ssl private key " + name)

    @staticmethod
    def ssl_set_certificate_file(name):
        fakenb.log("ssl certificate " + name)

    @staticmethod
    def ssl_set_ca_cert_file(name):
        fakenb.log("ssl ca cert " + name)
`,
	"ovsdbapp/__init__.py":                       "",
	"ovsdbapp/backend/__init__.py":               "",
	"ovsdbapp/backend/ovs_idl/__init__.py":       "",
	"ovsdbapp/schema/__init__.py":                "",
	"ovsdbapp/schema/ovn_northbound/__init__.py": "",
	"ovsdbapp/backend/ovs_idl/connection.py": `import fakenb


class OvsdbIdl:
    @staticmethod
    def from_server(address, schema, helper_tables=None):
        fakenb.log("from_server %s %s %s" % (address, schema, ",".join(helper_tables or ["all tables"])))
        left = int(fakenb.read("unreachable") or "0")
        if left > 0:
            with open(fakenb.path("unreachable"), "w") as f:
                f.write(str(left - 1))
            raise Exception("Could not retrieve schema from %s" % address)
        failure = fakenb.read("schema_error")
        if failure is not None:
            raise Exception(failure)
        return object()


class Connection:
    def __init__(self, idl, timeout):
        fakenb.log("connection timeout %s" % timeout)
`,
	"ovsdbapp/schema/ovn_northbound/impl_idl.py": `import contextlib
import json
import uuid

import fakenb


class Row:
    def __init__(self, name, ports=()):
        self.name = name
        self.uuid = uuid.uuid5(uuid.NAMESPACE_URL, name)
        self.ports = list(ports)


class Table:
    def __init__(self, rows):
        self.rows = {row.uuid: row for row in rows}


class Transaction:
    def __init__(self):
        self.commands = []

    def add(self, command):
        self.commands.append(command)


class OvnNbApiIdlImpl:
    transactions = 0

    def __init__(self, conn):
        failure = fakenb.read("start_error")
        if failure is not None:
            raise RuntimeError(failure)
        data = json.loads(fakenb.read("nb.json"))
        switches = [Row(s["name"], [Row(p) for p in s.get("ports", [])]) for s in data.get("Logical_Switch", [])]
        self.tables = {
            "Logical_Router": Table([Row(n) for n in data.get("Logical_Router", [])]),
            "Logical_Switch": Table(switches),
            "HA_Chassis_Group": Table([Row(n) for n in data.get("HA_Chassis_Group", [])]),
        }
        self.names = {}
        for table in self.tables.values():
            for row in table.rows.values():
                self.names[row.uuid] = row.name
                for port in row.ports:
                    self.names[port.uuid] = port.name

    def command(self, verb, record, **kwargs):
        args = "".join(" %s=%s" % (k, self.names.get(v, v)) for k, v in sorted(kwargs.items()))
        return "%s %s%s" % (verb, self.names[record], args)

    def lr_del(self, router, if_exists=False):
        return self.command("lr_del", router, if_exists=if_exists)

    def ls_del(self, switch, if_exists=False):
        return self.command("ls_del", switch, if_exists=if_exists)

    def lsp_del(self, port, switch=None, if_exists=False):
        return self.command("lsp_del", port, switch=switch, if_exists=if_exists)

    def ha_chassis_group_del(self, name, if_exists=False):
        return self.command("ha_chassis_group_del", name, if_exists=if_exists)

    @contextlib.contextmanager
    def transaction(self, check_error=False):
        OvnNbApiIdlImpl.transactions += 1
        txn = Transaction()
        yield txn
        fakenb.log("transaction check_error=%s" % check_error)
        for command in txn.commands:
            fakenb.log(command)
        refusal = fakenb.read("refuse")
        if refusal is not None and str(OvnNbApiIdlImpl.transactions) == (fakenb.read("refuse_txn") or "1"):
            raise RuntimeError(refusal)
        fakenb.log("commit")
`,
}

// bgpCleanupNB is a Northbound database holding the rows of one attached
// deployment: the plugin's two routers, a peer switch with its own port, the
// port the plugin put on Neutron's provider switch, and an HA chassis group,
// beside Neutron's own router, switch, port and group.
const bgpCleanupNB = `{
  "Logical_Router": ["bgp-lr-main", "neutron-7c1f0b9e", "bgp-lr-chassis-node-1"],
  "Logical_Switch": [
    {"name": "bgp-ls-peer-node-1", "ports": ["bgp-lsp-peer-node-1-r"]},
    {"name": "neutron-0a1b2c3d", "ports": ["4c5d6e7f", "bgp-lsp-provider-main"]}
  ],
  "HA_Chassis_Group": ["default_ha_chassis_group", "bgp-hcg-node-1"]
}`

// The lines every run starts with: the client identity the pods mount, then
// the first attempt at the Northbound address, which monitors the four tables
// the script reads and no other.
var bgpCleanupPreamble = []string{
	"ssl private key /etc/ovn/tls/tls.key",
	"ssl certificate /etc/ovn/tls/tls.crt",
	"ssl ca cert /etc/ovn/tls/ca.crt",
	"from_server " + testNorthboundAddress +
		" OVN_Northbound Logical_Router,Logical_Switch,Logical_Switch_Port,HA_Chassis_Group",
}

// bgpCleanupRun is what one run of the script left behind.
type bgpCleanupRun struct {
	exitCode int
	output   string
	calls    []string
}

// runBGPCleanupScript runs the shipped script against the stubs with the given
// state files, skipping when python3 is absent.
func runBGPCleanupScript(t *testing.T, state map[string]string) bgpCleanupRun {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	stubs := t.TempDir()
	for name, content := range bgpCleanupStubs {
		file := filepath.Join(stubs, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatalf("creating %s: %v", filepath.Dir(file), err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatalf("writing %s: %v", file, err)
		}
	}
	dir := t.TempDir()
	for name, content := range state {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}

	cmd := exec.CommandContext(t.Context(), "python3", "-c", bgpCleanupScript)
	cmd.Env = append(os.Environ(),
		"PYTHONPATH="+stubs,
		"PYTHONDONTWRITEBYTECODE=1",
		"FAKE_NB_STATE="+dir,
		"OVN_NB_CONNECTION="+testNorthboundAddress)
	out, err := cmd.CombinedOutput()
	run := bgpCleanupRun{output: string(out)}
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		run.exitCode = exitErr.ExitCode()
	case err != nil:
		t.Fatalf("running the script: %v\n%s", err, out)
	}
	calls, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "calls")))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reading the calls: %v", err)
	}
	run.calls = strings.Split(strings.TrimSuffix(string(calls), "\n"), "\n")
	return run
}

// TestBGPCleanupScript_RemovesTheBGPRowsOnly pins the rows the script removes:
// the plugin's rows by prefix, the port on Neutron's switch from that switch,
// and the port on the plugin's own switch with the switch. Neutron's rows stay.
// The groups follow in a second transaction, because a port of bgp-lr-main
// references each until the first commit garbage-collects it; both check their
// error.
func TestBGPCleanupScript_RemovesTheBGPRowsOnly(t *testing.T) {
	g := NewGomegaWithT(t)

	run := runBGPCleanupScript(t, map[string]string{"nb.json": bgpCleanupNB})

	g.Expect(run.exitCode).To(BeZero(), run.output)
	g.Expect(run.output).To(Equal("removed 2 Logical_Router, 1 Logical_Switch, 1 Logical_Switch_Port and " +
		"1 HA_Chassis_Group rows named bgp-* from the Northbound database at " + testNorthboundAddress + "\n"))
	g.Expect(run.calls).To(Equal(append(append([]string{}, bgpCleanupPreamble...),
		"connection timeout 180",
		"transaction check_error=True",
		"lr_del bgp-lr-main if_exists=True",
		"lr_del bgp-lr-chassis-node-1 if_exists=True",
		"ls_del bgp-ls-peer-node-1 if_exists=True",
		"lsp_del bgp-lsp-provider-main if_exists=True switch=neutron-0a1b2c3d",
		"commit",
		"transaction check_error=True",
		"ha_chassis_group_del bgp-hcg-node-1 if_exists=True",
		"commit",
	)))
}

// TestBGPCleanupScript_OnlyGroupsLeft covers the database a run leaves when it
// stopped between its two transactions: the next run removes the groups alone
// and opens no empty transaction for the rest.
func TestBGPCleanupScript_OnlyGroupsLeft(t *testing.T) {
	g := NewGomegaWithT(t)

	run := runBGPCleanupScript(t, map[string]string{
		"nb.json": `{"Logical_Router": ["neutron-7c1f0b9e"], "HA_Chassis_Group": ["bgp-hcg-node-1"]}`,
	})

	g.Expect(run.exitCode).To(BeZero(), run.output)
	g.Expect(run.output).To(Equal("removed 0 Logical_Router, 0 Logical_Switch, 0 Logical_Switch_Port and " +
		"1 HA_Chassis_Group rows named bgp-* from the Northbound database at " + testNorthboundAddress + "\n"))
	g.Expect(run.calls).To(Equal(append(append([]string{}, bgpCleanupPreamble...),
		"connection timeout 180",
		"transaction check_error=True",
		"ha_chassis_group_del bgp-hcg-node-1 if_exists=True",
		"commit",
	)))
}

// TestBGPCleanupScript_NothingToRemove covers a database the plugin never
// wrote to, or one a previous run emptied: no transaction, exit 0.
func TestBGPCleanupScript_NothingToRemove(t *testing.T) {
	g := NewGomegaWithT(t)

	run := runBGPCleanupScript(t, map[string]string{
		"nb.json": `{"Logical_Router": ["neutron-7c1f0b9e"], "Logical_Switch": [{"name": "neutron-0a1b2c3d", "ports": ["4c5d6e7f"]}]}`,
	})

	g.Expect(run.exitCode).To(BeZero(), run.output)
	g.Expect(run.output).To(Equal("no bgp-* row in the Northbound database; nothing was removed\n"))
	g.Expect(run.calls).NotTo(ContainElement(HavePrefix("transaction")))
}

// TestBGPCleanupScript_RetriesAnUnreachableDatabase covers a Northbound
// database that does not answer yet: every attempt is reported with the
// address and retried after 5 seconds until one connects.
func TestBGPCleanupScript_RetriesAnUnreachableDatabase(t *testing.T) {
	g := NewGomegaWithT(t)

	run := runBGPCleanupScript(t, map[string]string{"nb.json": bgpCleanupNB, "unreachable": "2"})

	g.Expect(run.exitCode).To(BeZero(), run.output)
	retry := "cannot reach the Northbound database at " + testNorthboundAddress + "; retrying in 5 s\n"
	g.Expect(run.output).To(HavePrefix(retry + retry + "removed 2 Logical_Router"))
	attempt := bgpCleanupPreamble[3]
	g.Expect(run.calls[3:8]).To(Equal([]string{attempt, "sleep 5", attempt, "sleep 5", attempt}))
	g.Expect(run.calls).To(ContainElement("commit"))
}

// TestBGPCleanupScript_RefusedTransaction covers a transaction the database
// refuses: the script exits 1 naming the address, the error and the rows that
// transaction was removing, which is what the termination message carries. A
// refused first transaction leaves the groups untouched for the next run.
func TestBGPCleanupScript_RefusedTransaction(t *testing.T) {
	const refusal = "OVSDB Error: referential integrity violation"
	prefix := "removing "
	suffix := " from the Northbound database at " + testNorthboundAddress + " failed: " + refusal + "\n"

	t.Run("the first transaction", func(t *testing.T) {
		g := NewGomegaWithT(t)

		run := runBGPCleanupScript(t, map[string]string{"nb.json": bgpCleanupNB, "refuse": refusal})

		g.Expect(run.exitCode).To(Equal(1), run.output)
		g.Expect(run.output).To(Equal(prefix +
			"bgp-lr-chassis-node-1, bgp-lr-main, bgp-ls-peer-node-1, bgp-lsp-provider-main" + suffix))
		g.Expect(run.calls).NotTo(ContainElement("commit"))
		g.Expect(run.calls).NotTo(ContainElement(HavePrefix("ha_chassis_group_del")))
	})

	t.Run("the second transaction", func(t *testing.T) {
		g := NewGomegaWithT(t)

		run := runBGPCleanupScript(t, map[string]string{"nb.json": bgpCleanupNB, "refuse": refusal, "refuse_txn": "2"})

		g.Expect(run.exitCode).To(Equal(1), run.output)
		g.Expect(run.output).To(Equal(prefix + "bgp-hcg-node-1" + suffix))
		g.Expect(run.calls).To(ContainElement("commit"), "the routers, switches and ports are gone")
	})
}

// TestBGPCleanupScript_ConnectionThatDoesNotStart covers a database that hands
// out its schema but does not finish the initial sync within the 180-second
// timeout: the script exits 1 naming the address and the error.
func TestBGPCleanupScript_ConnectionThatDoesNotStart(t *testing.T) {
	g := NewGomegaWithT(t)

	run := runBGPCleanupScript(t, map[string]string{"nb.json": bgpCleanupNB, "start_error": "Timeout"})

	g.Expect(run.exitCode).To(Equal(1), run.output)
	g.Expect(run.output).To(Equal("connecting to the Northbound database at " + testNorthboundAddress +
		" failed: Timeout\n"))
	g.Expect(run.calls).NotTo(ContainElement(HavePrefix("transaction")))
}

// TestBGPCleanupScript_OtherConnectionErrorsAreNotRetried covers an error that
// is not an unreachable database, such as a rejected certificate: retrying
// cannot fix it, so the script fails at once with the traceback.
func TestBGPCleanupScript_OtherConnectionErrorsAreNotRetried(t *testing.T) {
	g := NewGomegaWithT(t)

	run := runBGPCleanupScript(t, map[string]string{
		"nb.json":      bgpCleanupNB,
		"schema_error": "ssl: certificate verify failed",
	})

	g.Expect(run.exitCode).To(Equal(1), run.output)
	g.Expect(run.output).To(ContainSubstring("Traceback"))
	g.Expect(run.output).To(ContainSubstring("Exception: ssl: certificate verify failed"))
	g.Expect(run.calls).To(Equal(bgpCleanupPreamble))
}
