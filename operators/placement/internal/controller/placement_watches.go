// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Watch event mappers for the Placement reconciler. Kept in one place so the
// controller file stays focused on its reconcile chain while the Secret and
// cross-CR event-to-request plumbing lives here, mirroring glance_watches.go.
package controller

import (
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	"github.com/c5c3/cobaltcore/internal/common/secrets"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	"github.com/c5c3/cobaltcore/internal/common/watch"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// secretToPlacementMapper returns a MapFunc that maps Secret events to reconcile
// requests for Placement CRs that either reference the Secret by name (resolved
// via the PlacementSecretNameIndexKey field indexer) or own it via an
// OwnerReference with Kind=Placement and APIVersion in the Placement API group.
// It binds the shared watch.SecretToOwnersMapper to the Placement types; the
// group-only owner-ref match and the cached staleness Get live there.
func secretToPlacementMapper(c client.Reader) handler.MapFunc {
	return watch.SecretToOwnersMapper(c, watch.SecretMapperConfig{
		IndexKey:   PlacementSecretNameIndexKey,
		NewList:    func() client.ObjectList { return &placementv1alpha1.PlacementList{} },
		OwnerGroup: placementv1alpha1.GroupVersion.Group,
		OwnerKind:  "Placement",
		NewObject:  func() client.Object { return &placementv1alpha1.Placement{} },
	})
}

// mariaDBToPlacementMapper returns a MapFunc that maps MariaDB cluster events to
// reconcile requests for Placement CRs whose spec.database.clusterRef targets the
// MariaDB by name in the same namespace. It binds the shared
// watch.ClusterRefMapper to the Placement list type and its database clusterRef.
func mariaDBToPlacementMapper(c client.Reader) handler.MapFunc {
	return watch.ClusterRefMapper(c,
		func() client.ObjectList { return &placementv1alpha1.PlacementList{} },
		placementDatabaseClusterRef)
}

// maxScaleToPlacementMapper returns a MapFunc that maps MaxScale events to
// reconcile requests for Placement CRs whose spec.database.clusterRef names the
// MariaDB the MaxScale's spec.mariaDbRef names, in the same namespace. The
// MaxScale's spec decides whether the database connection routes through it.
func maxScaleToPlacementMapper(c client.Reader) handler.MapFunc {
	return watch.MaxScaleToClusterRefMapper(c,
		func() client.ObjectList { return &placementv1alpha1.PlacementList{} },
		placementDatabaseClusterRef)
}

// placementDatabaseClusterRef returns the name of the MariaDB a Placement CR's
// spec.database.clusterRef names, or "" for a brownfield database.
func placementDatabaseClusterRef(o client.Object) string {
	p, ok := o.(*placementv1alpha1.Placement)
	if !ok || p.Spec.Database.ClusterRef == nil {
		return ""
	}
	return p.Spec.Database.ClusterRef.Name
}

// placementPolicyConfigMapRef is the watch.PolicyConfigMapIndexKey extractor for Placement.
var placementPolicyConfigMapRef = watch.PolicyConfigMapRef(func(p *placementv1alpha1.Placement) *commonv1.PolicySpec {
	return p.Spec.PolicyOverrides
})

// memcachedToPlacementMapper returns a MapFunc that maps Memcached events to
// reconcile requests for Placement CRs whose spec.cache.clusterRef targets the
// Memcached by name in the same namespace. It binds the shared
// watch.ClusterRefMapper to the Placement list type and its cache clusterRef.
func memcachedToPlacementMapper(c client.Reader) handler.MapFunc {
	return watch.ClusterRefMapper(c,
		func() client.ObjectList { return &placementv1alpha1.PlacementList{} },
		func(o client.Object) string {
			cr, ok := o.(*placementv1alpha1.Placement)
			if !ok || cr.Spec.Cache.ClusterRef == nil {
				return ""
			}
			return cr.Spec.Cache.ClusterRef.Name
		})
}

// storeToPlacementMapper returns a MapFunc that enqueues the Placement CRs whose
// effective secret store reference resolves to the changed store object.
// watchedKind selects which store scope this mapper is registered against — a
// cluster-scoped ClusterSecretStore (shared across namespaces) or a namespaced
// SecretStore (per tenant). A Placement that omits spec.secretStoreRef resolves
// to the shared cluster store via secrets.EffectiveStoreRef, so the default
// backend-outage fan-out is preserved while a Placement pinned to a namespaced
// store is only woken by its own store. It binds the shared watch.StoreRefFanOut
// to the Placement list type.
func storeToPlacementMapper(c client.Reader, watchedKind commonv1.SecretStoreRefKind) handler.MapFunc {
	return watch.StoreRefFanOut(c, watchedKind,
		func() client.ObjectList { return &placementv1alpha1.PlacementList{} },
		func(o client.Object) commonv1.SecretStoreRefSpec {
			p, ok := o.(*placementv1alpha1.Placement)
			if !ok {
				return commonv1.SecretStoreRefSpec{}
			}
			return secrets.EffectiveStoreRef(p.Spec.SecretStoreRef)
		})
}
