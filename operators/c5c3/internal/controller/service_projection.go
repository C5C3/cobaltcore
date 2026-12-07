// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
)

// deferUntilPrerequisitesReady is the in-memory gate a service projection opens
// with. It reads the prerequisite conditions in the order given and, at the
// first that is not True for cp's current generation, sets conditionType False
// with reason "WaitingFor<prerequisite>" (KeystoneReady waits as
// "WaitingForKeystone") and reports that the caller must return the result with
// a nil error, a keystoneInfraGateRequeueAfter requeue.
//
// The gate reads the verdicts the earlier steps of the same pass wrote, and each
// of them stamps cp's generation. A True carrying an older generation is one
// that step did not rewrite on this pass, so it was observed against a spec that
// has since changed and does not open the gate.
func deferUntilPrerequisitesReady(
	ctx context.Context, cp *c5c3v1alpha1.ControlPlane, conditionType string, prerequisites ...string,
) (ctrl.Result, bool) {
	service := strings.TrimSuffix(conditionType, "Ready")
	for _, prerequisite := range prerequisites {
		cond := conditions.GetCondition(cp.Status.Conditions, prerequisite)
		if cond != nil && cond.Status == metav1.ConditionTrue && cond.ObservedGeneration == cp.Generation {
			continue
		}
		message := fmt.Sprintf("%s is not True; %s projection deferred", prerequisite, service)
		if cond != nil && cond.Status == metav1.ConditionTrue {
			message = fmt.Sprintf("%s is True only for generation %d, not %d; %s projection deferred",
				prerequisite, cond.ObservedGeneration, cp.Generation, service)
		}
		name := strings.TrimSuffix(prerequisite, "Ready")
		log.FromContext(ctx).Info(fmt.Sprintf("%s not ready, deferring %s projection", name, service))
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionType,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: cp.Generation,
			Reason:             "WaitingFor" + name,
			Message:            message,
		})
		return ctrl.Result{RequeueAfter: keystoneInfraGateRequeueAfter}, true
	}
	return ctrl.Result{}, false
}

// serviceChildProjection returns the ProjectChild parameters the ControlPlane's
// service projections share, worded for the service conditionType names
// ("<service>Ready"): "<service>Ready" once the child reports Ready for its
// current generation, "WaitingFor<service>" with an infraRequeueAfter requeue
// until then, "<service>ProjectionRejected" for an Invalid (HTTP 422) rejection,
// which means the projected spec violates a CRD or webhook rule and is kept
// distinct so the wedge is diagnosable from the condition, and "<service>Error"
// for any other apply error. Every condition carries cp's generation.
//
// A caller whose wording differs overrides the field on the returned value.
func serviceChildProjection[T client.Object](
	cp *c5c3v1alpha1.ControlPlane, conditionType string, child T, unowned bool,
	childConditions func(T) []metav1.Condition,
) commonreconcile.ChildProjectionParams[T] {
	service := strings.TrimSuffix(conditionType, "Ready")
	return commonreconcile.ChildProjectionParams[T]{
		Child:          child,
		ConditionType:  conditionType,
		ReadyReason:    service + "Ready",
		ReadyMessage:   fmt.Sprintf("Projected %s CR is ready", service),
		WaitingReason:  "WaitingFor" + service,
		WaitingMessage: fmt.Sprintf("%s %q is not ready", service, child.GetName()),
		RejectedReason: service + "ProjectionRejected",
		RejectedMessage: func(err error) string {
			return fmt.Sprintf("%s API server rejected the projected spec; reconcile the ControlPlane spec to a "+
				"valid projection to recover: %v", service, err)
		},
		ErrorReason:     service + "Error",
		ErrorMessage:    func(err error) string { return fmt.Sprintf("create-or-update %s: %v", service, err) },
		WaitRequeue:     infraRequeueAfter,
		Conditions:      &cp.Status.Conditions,
		Generation:      cp.Generation,
		ChildConditions: childConditions,
		Unowned:         unowned,
	}
}
