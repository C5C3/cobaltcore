// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package apply

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	"sigs.k8s.io/structured-merge-diff/v6/typed"
	"sigs.k8s.io/structured-merge-diff/v6/value"

	"github.com/c5c3/cobaltcore/internal/common/multicluster"
)

// FieldManager is the Server-Side Apply field manager used by EnsureObject. It
// is a stable, descriptive name so the operator's field ownership is tracked
// consistently and conflicts (between two managers of the same field) surface
// reliably.
const FieldManager = "cobaltcore-operator"

// EnsureObject creates or updates obj using Server-Side Apply under fieldManager
// and sets owner as the controller reference so obj is garbage-collected when
// owner is deleted.
//
// Under SSA the field manager owns only the fields the builder actually sets, so
// server-defaulted fields the builder omits (e.g. a +kubebuilder:default value
// on an omitempty field) are never claimed and therefore never overwritten —
// repeated applies of an unchanged desired object are no-ops and converge,
// unlike a whole-object Update that rewrites the spec on every pass.
//
// The apply is wrapped in retry.RetryOnConflict so a benign FieldManagerConflict
// is absorbed as an internal retry rather than surfacing as transient condition
// noise. On success obj is overwritten with the server response, so callers may
// read fresh status (e.g. readiness) from obj without an extra Get.
//
// A client marked by multicluster.Remote writes to a target cluster, where a
// reference to owner names a UID that cluster cannot resolve. Such a child is
// applied with no owner reference at all and carries the ownership labels
// instead, and a live object those labels do not already name is refused rather
// than adopted. Every other client takes the local path, unchanged.
func EnsureObject[T client.Object](ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, obj T, fieldManager string) error {
	return ensureObject(ctx, c, scheme, owner, obj, fieldManager, false)
}

// EnsureObjectIfChanged is EnsureObject for a child of a kind the caller may
// get, watched or not. It reads the child first and sends no apply when the one
// EnsureObject would send cannot change it; obj is then decoded from the child as
// read, as it would have been from the apply response.
//
// An apply changes nothing exactly when the two tests the API server itself
// runs both pass: the live child, merged with obj under the kind's schema, is
// still the live child, and the field set obj spells is the one fieldManager's
// managed-fields entry records, so there is no field to take over from another
// manager and none to relinquish. Every drift fails one of them, because a
// write by any other manager takes the fields it changes away from
// fieldManager. An absent child, a failed read, and a kind typeConverter does
// not describe are applied as EnsureObject applies them.
//
// The read is never an informer cache's and starts none (see readLive): a cache
// can still show a converged, healthy child after the API server has seen it
// fail or roll back, and obj would carry that stale readiness to the caller. A
// target-cluster child is decided from the read its adoption check makes anyway.
func EnsureObjectIfChanged[T client.Object](ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, obj T, fieldManager string) error {
	return ensureObject(ctx, c, scheme, owner, obj, fieldManager, true)
}

// ensureObject is EnsureObject, and EnsureObjectIfChanged when ifChanged is set.
func ensureObject[T client.Object](ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, obj T, fieldManager string, ifChanged bool) error {
	if multicluster.IsRemote(c) {
		return ensureRemoteObject(ctx, c, scheme, owner, obj, fieldManager, ifChanged)
	}
	if err := controllerutil.SetControllerReference(owner, obj, scheme); err != nil {
		return fmt.Errorf("setting owner reference on %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	var live *unstructured.Unstructured
	if gvk, err := apiutil.GVKForObject(obj, scheme); ifChanged && err == nil {
		live, _ = readLive(ctx, c, gvk, obj)
	}
	return ensureUnownedObject(ctx, c, scheme, obj, live, fieldManager)
}

// readLive reads obj's live state through r from the API server, and is nil
// whenever it errs. The Get goes into an unstructured object of gvk, which a
// controller-runtime client serves uncached unless built with
// client.CacheOptions.Unstructured, as no operator here is; so the read starts
// no informer either. The answer is kept as the server sent it, not decoded into
// obj's Go type: no field the live object omits survives from the desired one,
// and no field a newer writer set that the type lacks is lost before unchanged
// compares, such as an option inside an atomic list, which an apply replaces.
func readLive(ctx context.Context, r client.Reader, gvk schema.GroupVersionKind, obj client.Object) (*unstructured.Unstructured, error) {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gvk)
	if err := r.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
		return nil, err
	}
	return live, nil
}

// ensureRemoteObject is EnsureObject against a target cluster: obj is claimed by
// the ownership labels rather than by a controller owner reference and applied
// unowned, because on that cluster a reference to owner names an absent UID and
// leaves the child one kind registration away from being collected as an orphan.
//
// A same-named object somebody else provisioned is refused instead of adopted.
// Adopting it would be doubly destructive: the apply overwrites its spec, and
// the labels stamped on it get it deleted at teardown. The refusal is
// multicluster.Claim's own, taken on the LIVE object, because that is where the
// UID and the labels answering "is this ours?" sit. The desired object, which no
// API server has ever seen, cannot answer for them. Claiming the live object is
// the check and nothing more: Claim rewrites a copy, live stays the child as
// read for unchanged to decide on, and obj is what gets applied.
//
// The pre-check reads through multicluster.LiveReader, that is, through the
// target cluster's own uncached API reader. Reading through c instead would
// decide adoption from a cache that may still trail the cluster it describes,
// and would pull every kind this function touches into an informer on the
// target — including the kinds nothing else there reads.
//
// One limit the code cannot show: Server-Side Apply sheds the fields the shared
// field manager owned and no longer asserts. A remote child written before
// ownership moved to the labels therefore loses its dangling controller owner
// reference on the first pass after that move, without anyone rewriting it.
// EnsureObjectIfChanged cannot skip that pass: the manager's entry still records
// the reference, which obj no longer spells.
func ensureRemoteObject[T client.Object](ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, obj T, fieldManager string, ifChanged bool) error {
	gvk, err := apiutil.GVKForObject(obj, scheme)
	if err != nil {
		return fmt.Errorf("resolving GVK for %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}

	live, err := readLive(ctx, multicluster.LiveReader(c), gvk, obj)
	switch {
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		// Nothing to adopt: the object is absent, or its kind is not installed on
		// the target cluster at all. The apply reports the second case itself.
	case err != nil:
		return fmt.Errorf("checking for a pre-existing %s %s/%s before adopting it: %w",
			gvk.Kind, obj.GetNamespace(), obj.GetName(), err)
	default:
		if err := multicluster.Claim(c, scheme, owner, live.DeepCopy()); err != nil {
			return err
		}
	}

	// Both Claim errors are returned as they are. Each already names the object
	// it failed on, and prefixing a refusal that spells out what it refuses and
	// why would only say the same thing twice.
	if err := multicluster.Claim(c, scheme, owner, obj); err != nil {
		return err
	}
	if !ifChanged {
		live = nil
	}
	return ensureUnownedObject(ctx, c, scheme, obj, live, fieldManager)
}

// EnsureUnownedObject creates or updates obj using Server-Side Apply under
// fieldManager, setting NO owner reference. It is EnsureObject's apply core, and
// the two share it so their SSA behavior (GVK stamping, metadata stripping,
// conflict retry, response decode) cannot drift.
//
// Use it for a child in a DIFFERENT namespace than its owner: Kubernetes rejects
// a cross-namespace controller owner reference — garbage collection only cascades
// within one namespace — so such a child cannot be owned, and EnsureObject would
// fail before the apply. Ownership and cleanup of an unowned child are the
// caller's responsibility: stamp it with ownership labels the controller can
// resolve, and delete it explicitly (a finalizer-driven teardown), because
// nothing garbage-collects it when the owner goes.
func EnsureUnownedObject[T client.Object](ctx context.Context, c client.Client, scheme *runtime.Scheme, obj T, fieldManager string) error {
	return ensureUnownedObject(ctx, c, scheme, obj, nil, fieldManager)
}

// ensureUnownedObject is EnsureUnownedObject, sending no apply when live, the
// child as last read, shows the apply cannot change it (EnsureObjectIfChanged).
func ensureUnownedObject[T client.Object](ctx context.Context, c client.Client, scheme *runtime.Scheme, obj T, live *unstructured.Unstructured, fieldManager string) error {
	// Server-Side Apply requires apiVersion/kind in the request body, but
	// objects built in-code carry an empty TypeMeta, so resolve and stamp the
	// GVK before converting to the unstructured apply configuration.
	gvk, err := apiutil.GVKForObject(obj, scheme)
	if err != nil {
		return fmt.Errorf("resolving GVK for %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}

	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return fmt.Errorf("converting %s %s/%s to unstructured: %w", gvk.Kind, obj.GetNamespace(), obj.GetName(), err)
	}
	u := &unstructured.Unstructured{Object: raw}
	u.SetGroupVersionKind(gvk)
	// Strip server-managed metadata and the status subresource from the apply
	// body: they are not part of the desired state the operator owns, and a
	// resourceVersion would impose optimistic concurrency that ForceOwnership is
	// meant to avoid.
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(u.Object, "metadata", "resourceVersion")
	unstructured.RemoveNestedField(u.Object, "metadata", "managedFields")
	unstructured.RemoveNestedField(u.Object, "status")

	if current := unchanged(scheme, live, u, fieldManager); current != nil {
		u = current
	} else if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(fieldManager), client.ForceOwnership)
	}); err != nil {
		return fmt.Errorf("applying %s %s/%s: %w", gvk.Kind, obj.GetNamespace(), obj.GetName(), err)
	}

	// The apply response is written back into u, unless u is the live child the
	// apply was skipped for; decode it into obj so callers observe the state the
	// apply left (status, defaulted fields) without a re-Get.
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, obj); err != nil {
		return fmt.Errorf("decoding applied %s %s/%s: %w", gvk.Kind, obj.GetNamespace(), obj.GetName(), err)
	}
	return nil
}

// identity is the part of every apply body the API server never records as
// owned: the type and the name of the object (its strip list, less the fields
// an apply body never carries).
var identity = fieldpath.NewSet(
	fieldpath.MakePathOrDie("apiVersion"),
	fieldpath.MakePathOrDie("kind"),
	fieldpath.MakePathOrDie("metadata", "name"),
	fieldpath.MakePathOrDie("metadata", "namespace"),
)

// unchanged returns live when applying desired over it under fieldManager would
// change nothing, and nil otherwise; any failure to tell is nil. It runs the API
// server's own two tests under the kind's schema (typeConverter): merging
// desired into live leaves live as it is, and the field set desired spells is
// the one fieldManager's entry records. live is the server's answer as sent, so
// a null desired spells where live has nothing fails the first test and is
// applied, never skipped.
func unchanged(scheme *runtime.Scheme, live, desired *unstructured.Unstructured, fieldManager string) *unstructured.Unstructured {
	if live == nil {
		return nil
	}
	owned := &fieldpath.Set{}
	i := slices.IndexFunc(live.GetManagedFields(), func(e metav1.ManagedFieldsEntry) bool {
		return e.Manager == fieldManager && e.Operation == metav1.ManagedFieldsOperationApply &&
			e.Subresource == "" && e.APIVersion == desired.GetAPIVersion() && e.FieldsV1 != nil
	})
	if i < 0 || owned.FromJSON(live.GetManagedFields()[i].FieldsV1.GetRawReader()) != nil {
		return nil
	}
	types, err := typeConverter(scheme)
	if err != nil {
		return nil
	}
	liveTyped, err := types.ObjectToTyped(live, typed.AllowDuplicates)
	if err != nil {
		return nil
	}
	desiredTyped, err := types.ObjectToTyped(desired)
	if err != nil {
		return nil
	}
	merged, err := liveTyped.Merge(desiredTyped)
	if err != nil {
		return nil
	}
	set, err := desiredTyped.ToFieldSet()
	if err != nil || !owned.Equals(set.Difference(identity)) || !value.Equals(merged.AsValue(), liveTyped.AsValue()) {
		return nil
	}
	return live
}
