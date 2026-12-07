// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"context"
	"fmt"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/c5c3/cobaltcore/internal/common/apply"
	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	"github.com/c5c3/cobaltcore/internal/common/reconcile"
)

// EnsureDatabase creates a MariaDB Database CR if it does not exist or applies
// its desired state via Server-Side Apply if it already exists. It returns
// (true, nil) when the Database has a Ready condition with status True,
// (false, nil) when it exists but is not yet ready, and (false, error) on
// unexpected failures. Server-defaulted fields the builder omits are not
// claimed, so a converged Database, like a converged User or Grant, is not
// applied at all; readiness is read from the server-fresh apply response, or
// from the uncached read that showed the apply would change nothing.
func EnsureDatabase(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, db *mariadbv1alpha1.Database) (bool, error) {
	if err := apply.EnsureObjectIfChanged(ctx, c, scheme, owner, db, apply.FieldManager); err != nil {
		return false, err
	}
	return isDatabaseReady(db), nil
}

// isDatabaseReady returns true if the Database has a Ready condition with
// status True.
func isDatabaseReady(db *mariadbv1alpha1.Database) bool {
	return conditions.IsReady(db.Status.Conditions)
}

// EnsureDatabaseUser creates or updates a MariaDB User CR and a Grant CR. It
// returns (true, nil) when both User and Grant have a Ready condition with
// status True, (false, nil) when either is not yet ready, and (false, error)
// on unexpected failures.
func EnsureDatabaseUser(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, user *mariadbv1alpha1.User, grant *mariadbv1alpha1.Grant) (bool, error) {
	userReady, err := ensureUser(ctx, c, scheme, owner, user)
	if err != nil {
		return false, err
	}
	if !userReady {
		// Wait for the MySQL-level user to exist before creating the Grant.
		// The MariaDB operator requires the user to be reconciled into an
		// actual MySQL user before a GRANT statement can succeed.
		return false, nil
	}

	return ensureGrant(ctx, c, scheme, owner, grant)
}

func ensureUser(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, user *mariadbv1alpha1.User) (bool, error) {
	if err := apply.EnsureObjectIfChanged(ctx, c, scheme, owner, user, apply.FieldManager); err != nil {
		return false, err
	}
	return isUserReady(user), nil
}

// ensureGrant applies a Grant for a User that already exists. The caller has
// seen the User report Ready, because the mariadb-operator can only issue the
// GRANT once the SQL user exists. It returns (true, nil) when the Grant has a
// Ready condition with status True, (false, nil) when it exists but is not yet
// ready, and (false, error) on unexpected failures.
func ensureGrant(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, grant *mariadbv1alpha1.Grant) (bool, error) {
	if err := apply.EnsureObjectIfChanged(ctx, c, scheme, owner, grant, apply.FieldManager); err != nil {
		return false, err
	}
	return isGrantReady(grant), nil
}

// isUserReady returns true if the User has a Ready condition with status
// True.
func isUserReady(user *mariadbv1alpha1.User) bool {
	return conditions.IsReady(user.Status.Conditions)
}

// isGrantReady returns true if the Grant has a Ready condition with status
// True.
func isGrantReady(grant *mariadbv1alpha1.Grant) bool {
	return conditions.IsReady(grant.Status.Conditions)
}

// FinalizeService is the Finalize hook of a service CR whose schema may be
// managed. It is a no-op when owner does not carry finalizer. In managed mode it
// requests deletion of the Database, User, and Grant owner controls through
// FinalizeOwnedResources and holds the finalizer for wait whenever it requested
// one, so the schema teardown starts before the owner-ref chain disappears; it
// never waits for the children to disappear. A brownfield CR skips that step.
// It then releases finalizer through mgmt and runs forget, the per-CR
// bookkeeping keyed on the name and namespace alone, also for a CR already gone.
// A 409 requeues after reconcile.RequeueNextPass without running forget.
//
// A nil children client means the target cluster owner named is no longer
// registered. Its MariaDB CRs cannot be reached and stay behind, a Warning event
// carries abandoned, and the finalizer is released anyway: holding it would
// only strand the CR in Terminating.
func FinalizeService(ctx context.Context, mgmt, children client.Client, recorder record.EventRecorder, scheme *runtime.Scheme,
	owner client.Object, finalizer string, managed bool, wait time.Duration, abandoned string, forget func(),
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(owner, finalizer) {
		return ctrl.Result{}, nil
	}

	if children == nil {
		recorder.Event(owner, corev1.EventTypeWarning, "RemoteChildrenAbandoned", abandoned)
	} else if managed {
		requested, err := FinalizeOwnedResources(ctx, children, scheme, owner)
		if err != nil {
			return ctrl.Result{}, err
		}
		if requested {
			gvk, err := multicluster.OwnerGVK(scheme, owner)
			if err != nil {
				return ctrl.Result{}, err
			}
			recorder.Event(owner, corev1.EventTypeNormal, "FinalizingDatabase",
				"Cleaning up MariaDB Database, User, and Grant before removing "+gvk.Kind)
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		recorder.Event(owner, corev1.EventTypeNormal, "DatabaseFinalized",
			"Owned MariaDB resources are absent or terminating; releasing finalizer")
	}

	outcome, err := reconcile.RemoveFinalizer(ctx, mgmt, owner, finalizer)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("removing finalizer: %w", err)
	}
	if outcome == reconcile.FinalizerConflict {
		return ctrl.Result{RequeueAfter: reconcile.RequeueNextPass}, nil
	}
	forget()
	return ctrl.Result{}, nil
}
