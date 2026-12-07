// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"context"
	"fmt"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/multicluster"
)

// resourceCtors is the single source of truth for the set of MariaDB CR kinds
// owned by a database-backed service CR, so adding a new kind (e.g. Backup)
// only requires appending one entry here. A kind that exists once per schema
// rather than once per user must be appended to additionalResourceCtors as
// well. Each ctor returns a zeroed pointer suitable for Get/Delete.
var resourceCtors = []func() client.Object{
	func() client.Object { return &mariadbv1alpha1.Database{} },
	func() client.Object { return &mariadbv1alpha1.User{} },
	func() client.Object { return &mariadbv1alpha1.Grant{} },
}

// additionalResourceCtors is the set of MariaDB CR kinds one additional schema
// of a block owns. There is no User: the additional schemas share the block's
// User, which resourceCtors already covers.
var additionalResourceCtors = []func() client.Object{
	func() client.Object { return &mariadbv1alpha1.Database{} },
	func() client.Object { return &mariadbv1alpha1.Grant{} },
}

// FinalizeOwnedResources requests deletion of the managed Database, User and
// Grant named after owner, as FinalizeOwnedInstance does for a block whose
// instance name is the owner's name and that has no additional schema.
func FinalizeOwnedResources(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object) (bool, error) {
	return FinalizeOwnedInstance(ctx, c, scheme, owner, owner.GetName())
}

// FinalizeOwnedInstance requests deletion of the Database, User and Grant named
// instanceName in the owner's namespace, and of the Database and Grant of every
// additional schema in additionalDatabaseNames, each named by
// AdditionalResourceName: the shape ReconcileProvision provisions for one
// block. It deletes only what owner controls, through its owner reference or,
// on a target cluster, its ownership labels, and pins each Delete to the UID
// and resourceVersion that passed that check. It reports whether a new deletion
// was requested. Callers skip this hook for a brownfield block, which never had
// MariaDB CRs created for it.
//
// It does not wait for the CRs to disappear. Waiting deadlocked concurrent
// deletions: as long as the owning finalizer held the CR in etcd, garbage
// collection could not cascade-delete the owned Deployment, so the service Pod
// kept its connections open, so the MariaDB operator could not DROP DATABASE, so
// the Database CR stayed Terminating, and the finalizer never released. An
// already-terminating child is therefore skipped: it finishes under the MariaDB
// operator once the released finalizer lets the Pods go.
func FinalizeOwnedInstance(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object,
	instanceName string, additionalDatabaseNames ...string,
) (bool, error) {
	requested := false
	finalize := func(name string, ctors []func() client.Object) error {
		key := client.ObjectKey{Namespace: owner.GetNamespace(), Name: name}
		for _, ctor := range ctors {
			obj := ctor()
			if err := c.Get(ctx, key, obj); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return fmt.Errorf("checking %T %s: %w", obj, key, err)
			}
			if !obj.GetDeletionTimestamp().IsZero() {
				continue
			}
			owned := metav1.IsControlledBy(obj, owner)
			if multicluster.IsRemote(c) {
				var err error
				owned, err = multicluster.Controls(scheme, owner, obj)
				if err != nil {
					return err
				}
			}
			if !owned {
				continue
			}
			// Revalidate the exact observation: a replacement or a change of
			// controller between the read and the delete must survive.
			uid, rv := obj.GetUID(), obj.GetResourceVersion()
			if err := c.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return fmt.Errorf("deleting owned %T %s: %w", obj, key, err)
			}
			requested = true
		}
		return nil
	}

	if err := finalize(instanceName, resourceCtors); err != nil {
		return requested, err
	}
	for _, schema := range additionalDatabaseNames {
		if err := finalize(AdditionalResourceName(instanceName, schema), additionalResourceCtors); err != nil {
			return requested, err
		}
	}
	return requested, nil
}
