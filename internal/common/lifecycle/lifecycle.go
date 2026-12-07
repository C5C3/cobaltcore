// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package lifecycle orders the reconcile steps shared by service operators.
package lifecycle

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	"github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// Fields exposes the service-specific spec and status on a fetched CR.
type Fields[S any] struct {
	Target             *commonv1.TargetClusterRefSpec
	Suspended          bool
	Status             *S
	CopyStatus         func() *S
	ObservedGeneration *int64
}

// Service runs the shared reconciliation stages around a controller’s workload
// and cleanup hooks.
//
// Finalizer and then AdditionalFinalizers are installed in order, one per pass,
// before the remote-children finalizer of a CR that names a target cluster. An
// empty Finalizer leaves a local CR to garbage collection. Finalize must release
// Finalizer and AdditionalFinalizers, and Sweep the remote-children finalizer;
// either may be nil when it has none to release. OnNotFound, when set, runs on
// the pass that finds the CR gone.
type Service[T interface {
	client.Object
	DeepCopy() T
}, S any] struct {
	Client               client.Client
	Resolver             multicluster.ClusterResolver
	Recorder             record.EventRecorder
	Skeleton             reconcile.Skeleton[T, S]
	Finalizer            string
	AdditionalFinalizers []string
	TargetCondition      string
	Fields               func(T) Fields[S]
	Sync                 func(context.Context, client.Client, T) (ctrl.Result, error)
	Finalize             func(context.Context, client.Client, T) (ctrl.Result, error)
	Sweep                func(context.Context, client.Client, T) (ctrl.Result, error)
	OnNotFound           func(ctrl.Request)
}

// Reconcile resolves the target and observes each required finalizer on a fresh
// read before Sync can create children. After Sync it aggregates Ready and
// writes changed status, even when Sync returns an error.
//
// Deletion takes precedence over suspension and runs only while the CR holds a
// finalizer of this Service. Finalize runs first, and a requeue or error from it
// defers Sweep, which runs only while the remote-children finalizer is held. A
// deletion pass that leaves the CR in place writes changed status like Sync
// does. Both cleanup hooks receive a nil child client if the target stays
// unresolved through the abandonment window.
func (s Service[T, S]) Reconcile(ctx context.Context, req ctrl.Request, obj T) (ctrl.Result, error) {
	if err := s.Client.Get(ctx, req.NamespacedName, obj); err != nil {
		if apierrors.IsNotFound(err) && s.OnNotFound != nil {
			s.OnNotFound(req)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	fields := s.Fields(obj)
	deletion := obj.GetDeletionTimestamp()
	if deletion.IsZero() {
		if stop, result, err := reconcile.GateSuspend(ctx, s.Client, s.Recorder, obj, s.Skeleton.Conditions(obj), fields.Suspended); stop || err != nil {
			return result, err
		}
	}

	// Resuming may already have persisted the removal of Suspended.
	before := fields.CopyStatus()
	persist := func(result ctrl.Result, err error) (ctrl.Result, error) {
		return s.Skeleton.UpdateStatus(ctx, s.Client, obj, before, fields.Status, func() {
			*fields.ObservedGeneration = obj.GetGeneration()
		}, result, err)
	}
	unavailable := func(err error) (ctrl.Result, error) {
		s.Skeleton.MarkFailed(obj, s.TargetCondition, multicluster.TargetClusterUnavailable, err)
		return persist(ctrl.Result{RequeueAfter: reconcile.RequeueSecretPolling}, nil)
	}

	if !deletion.IsZero() {
		if !slices.ContainsFunc(s.finalizers(true), func(name string) bool {
			return controllerutil.ContainsFinalizer(obj, name)
		}) {
			return ctrl.Result{}, nil
		}
		children, wait := multicluster.ResolveChildrenClientForDeletion(ctx, s.Resolver, s.Client, fields.Target, *deletion)
		if wait {
			return unavailable(fmt.Errorf("target cluster %s does not resolve; waiting at least %s before abandoning its children", fields.Target.Name, multicluster.AbandonAfter))
		}
		if s.Finalize != nil {
			if result, err := s.Finalize(ctx, children, obj); !result.IsZero() || err != nil {
				return persist(result, err)
			}
		}
		if controllerutil.ContainsFinalizer(obj, multicluster.RemoteChildrenFinalizer) {
			if result, err := s.Sweep(ctx, children, obj); !result.IsZero() || err != nil {
				return persist(result, err)
			}
		}
		return ctrl.Result{}, nil
	}

	children, err := multicluster.ResolveChildrenClient(ctx, s.Resolver, s.Client, fields.Target)
	if err != nil {
		return unavailable(err)
	}
	for _, name := range s.finalizers(fields.Target != nil) {
		added, err := reconcile.EnsureFinalizer(ctx, s.Client, obj, name)
		if err != nil {
			return ctrl.Result{}, err
		}
		if added {
			return ctrl.Result{RequeueAfter: reconcile.RequeueNextPass}, nil
		}
	}
	return persist(s.Sync(ctx, children, obj))
}

// finalizers lists the finalizers this Service installs, in installation order.
func (s Service[T, S]) finalizers(remote bool) []string {
	names := make([]string, 0, len(s.AdditionalFinalizers)+2)
	if s.Finalizer != "" {
		names = append(names, s.Finalizer)
	}
	names = append(names, s.AdditionalFinalizers...)
	if remote {
		names = append(names, multicluster.RemoteChildrenFinalizer)
	}
	return names
}
