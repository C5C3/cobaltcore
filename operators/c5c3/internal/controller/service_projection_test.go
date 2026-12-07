// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the shared service-projection helpers (deferUntilPrerequisitesReady,
// serviceChildProjection) and their wiring into each service projection.
package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// TestDeferUntilPrerequisitesReady covers the shared gate on Neutron's two
// prerequisites at generation 3: the first in call order that is not True for
// the current generation names the wait, a missing condition is not True, a True
// observed for generation 2 is named as such, and a gate that passes writes
// nothing.
func TestDeferUntilPrerequisitesReady(t *testing.T) {
	const keystone, ovn = conditionTypeKeystoneReady, conditionTypeOVNReady
	for _, tt := range []struct {
		name        string
		statuses    map[string]metav1.ConditionStatus
		stale       []string
		wantReason  string
		wantMessage string
	}{
		{
			"a missing condition is not True",
			map[string]metav1.ConditionStatus{ovn: metav1.ConditionFalse},
			nil,
			"WaitingForKeystone", "KeystoneReady is not True; Neutron projection deferred",
		},
		{
			"a True for an earlier generation",
			map[string]metav1.ConditionStatus{keystone: metav1.ConditionTrue, ovn: metav1.ConditionTrue},
			[]string{keystone},
			"WaitingForKeystone", "KeystoneReady is True only for generation 2, not 3; Neutron projection deferred",
		},
		{
			"a stale False once the first is current",
			map[string]metav1.ConditionStatus{keystone: metav1.ConditionTrue, ovn: metav1.ConditionFalse},
			[]string{ovn},
			"WaitingForOVN", "OVNReady is not True; Neutron projection deferred",
		},
		{"all current", map[string]metav1.ConditionStatus{keystone: metav1.ConditionTrue, ovn: metav1.ConditionTrue}, nil, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := &c5c3v1alpha1.ControlPlane{ObjectMeta: metav1.ObjectMeta{Generation: 3}}
			for conditionType, status := range tt.statuses {
				observed := cp.Generation
				if slices.Contains(tt.stale, conditionType) {
					observed--
				}
				conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
					Type: conditionType, Status: status, ObservedGeneration: observed, Reason: "Test",
				})
			}

			res, wait := deferUntilPrerequisitesReady(context.Background(), cp, conditionTypeNeutronReady, keystone, ovn)

			cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeNeutronReady)
			if tt.wantReason == "" {
				g.Expect(wait).To(BeFalse())
				g.Expect(res.IsZero()).To(BeTrue())
				g.Expect(cond).To(BeNil(), "a gate that passes must leave the service's condition to the projection")
				return
			}
			g.Expect(wait).To(BeTrue())
			g.Expect(res.RequeueAfter).To(Equal(keystoneInfraGateRequeueAfter))
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.ObservedGeneration).To(Equal(cp.Generation))
			g.Expect(cond.Reason).To(Equal(tt.wantReason))
			g.Expect(cond.Message).To(Equal(tt.wantMessage))
		})
	}
}

// TestServiceProjections_DeferOnTheirPrerequisites drives each service projection
// into its gate: a prerequisite that is not True holds the service's condition
// on it, requeues on the gate interval, and projects no child. Nova's Placement
// gate is covered by TestReconcileNova_GatedOnPlacementReady.
func TestServiceProjections_DeferOnTheirPrerequisites(t *testing.T) {
	type reconcileFunc func(*ControlPlaneReconciler, context.Context, *c5c3v1alpha1.ControlPlane) (ctrl.Result, error)
	for _, tc := range []struct {
		service, prerequisite string
		cp                    func() *c5c3v1alpha1.ControlPlane
		newReconciler         func(*testing.T, ...client.Object) *ControlPlaneReconciler
		reconcile             reconcileFunc
		children              client.ObjectList
	}{
		{
			"Glance", "Keystone", glanceControlPlane, newGlanceTestReconciler,
			(*ControlPlaneReconciler).reconcileGlance, &glancev1alpha1.GlanceList{},
		},
		{
			"Placement", "Keystone", placementControlPlane, newPlacementTestReconciler,
			(*ControlPlaneReconciler).reconcilePlacement, &placementv1alpha1.PlacementList{},
		},
		{
			"Barbican", "Keystone", barbicanControlPlane, newBarbicanTestReconciler,
			(*ControlPlaneReconciler).reconcileBarbican, &barbicanv1alpha1.BarbicanList{},
		},
		{
			"Cinder", "Keystone", cinderControlPlane, newCinderTestReconciler,
			(*ControlPlaneReconciler).reconcileCinder, &cinderv1alpha1.CinderList{},
		},
		{
			"Nova", "Keystone", novaControlPlane, newNovaTestReconciler,
			(*ControlPlaneReconciler).reconcileNova, &novav1alpha1.NovaList{},
		},
		{
			"Neutron", "Keystone", neutronControlPlane, newNeutronTestReconciler,
			(*ControlPlaneReconciler).reconcileNeutron, &neutronv1alpha1.NeutronList{},
		},
		{
			"Neutron", "OVN", neutronControlPlane, newNeutronTestReconciler,
			(*ControlPlaneReconciler).reconcileNeutron, &neutronv1alpha1.NeutronList{},
		},
	} {
		t.Run(tc.service+" on "+tc.prerequisite, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := tc.cp()
			conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
				Type: tc.prerequisite + "Ready", Status: metav1.ConditionFalse, ObservedGeneration: cp.Generation, Reason: "Test",
			})
			r := tc.newReconciler(t, cp)

			res, err := tc.reconcile(r, context.Background(), cp)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(keystoneInfraGateRequeueAfter))
			cond := conditions.GetCondition(cp.Status.Conditions, tc.service+"Ready")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("WaitingFor" + tc.prerequisite))
			g.Expect(cond.Message).To(Equal(tc.prerequisite + "Ready is not True; " + tc.service + " projection deferred"))
			g.Expect(r.Client.List(context.Background(), tc.children)).To(Succeed())
			g.Expect(meta.LenList(tc.children)).To(BeZero())
		})
	}
}

// TestServiceChildProjection_Vocabulary pins the condition vocabulary every
// projection built on serviceChildProjection reports in.
func TestServiceChildProjection_Vocabulary(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := &c5c3v1alpha1.ControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "cp", Namespace: "default", Generation: 4}}
	child := &placementv1alpha1.Placement{ObjectMeta: metav1.ObjectMeta{Name: "cp-placement", Namespace: "placement"}}
	child.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "AllReady"}}

	p := serviceChildProjection(cp, conditionTypePlacementReady, child, true,
		func(pl *placementv1alpha1.Placement) []metav1.Condition { return pl.Status.Conditions })

	g.Expect(p.Child).To(BeIdenticalTo(child))
	g.Expect(p.ConditionType).To(Equal(conditionTypePlacementReady))
	g.Expect(p.ReadyReason).To(Equal("PlacementReady"))
	g.Expect(p.ReadyMessage).To(Equal("Projected Placement CR is ready"))
	g.Expect(p.WaitingReason).To(Equal("WaitingForPlacement"))
	g.Expect(p.WaitingMessage).To(Equal(`Placement "cp-placement" is not ready`))
	g.Expect(p.RejectedReason).To(Equal("PlacementProjectionRejected"))
	g.Expect(p.RejectedMessage(errors.New("boom"))).To(Equal("Placement API server rejected the projected spec; " +
		"reconcile the ControlPlane spec to a valid projection to recover: boom"))
	g.Expect(p.ErrorReason).To(Equal("PlacementError"))
	g.Expect(p.ErrorMessage(errors.New("boom"))).To(Equal("create-or-update Placement: boom"))
	g.Expect(p.WaitRequeue).To(Equal(infraRequeueAfter))
	g.Expect(p.Conditions).To(BeIdenticalTo(&cp.Status.Conditions))
	g.Expect(p.Generation).To(Equal(int64(4)))
	g.Expect(p.Unowned).To(BeTrue())
	g.Expect(p.ChildConditions(child)).To(Equal(child.Status.Conditions))
}

// TestReconcileGlance_StaleChildReadyIsNotMirrored pins the generation-aware
// mirror on a service projection: a Ready left over from the generation before
// the projected spec change keeps GlanceReady waiting until the child reports
// Ready for the generation the apply produced.
func TestReconcileGlance_StaleChildReadyIsNotMirrored(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := glanceControlPlane()
	existing := &glancev1alpha1.Glance{
		ObjectMeta: metav1.ObjectMeta{Name: glanceName(cp), Namespace: cp.GlanceNamespace(), Generation: 2},
	}
	ready := metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 1, Reason: "AllReady"}
	existing.Status.Conditions = []metav1.Condition{ready}
	r := newGlanceTestReconciler(t, cp, existing)
	ctx := context.Background()

	res, err := r.reconcileGlance(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: infraRequeueAfter}))
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeGlanceReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.ObservedGeneration).To(Equal(cp.Generation))
	g.Expect(cond.Reason).To(Equal("WaitingForGlance"))
	g.Expect(cond.Message).To(Equal(fmt.Sprintf("Glance %q is not ready", glanceName(cp))))

	gl := getProjectedGlance(t, r.Client, cp)
	ready.ObservedGeneration = gl.Generation
	conditions.SetCondition(&gl.Status.Conditions, ready)
	g.Expect(r.Client.Status().Update(ctx, gl)).To(Succeed())

	res, err = r.reconcileGlance(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	cond = conditions.GetCondition(cp.Status.Conditions, conditionTypeGlanceReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("GlanceReady"))
}
