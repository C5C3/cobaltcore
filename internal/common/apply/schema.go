// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package apply

import (
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/client-go/applyconfigurations"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	smdschema "sigs.k8s.io/structured-merge-diff/v6/schema"
	"sigs.k8s.io/structured-merge-diff/v6/typed"
)

// crdTypes describes the custom resources an EnsureObjectIfChanged caller
// writes, down to what unchanged() needs: the maps on the paths their builders
// render that the shipped CRD merges key by key. Every other value is atomic, as
// a CRD list without x-kubernetes-list-type and an x-kubernetes-map-type: atomic
// object (a VPA's targetRef, a MariaDB User's passwordSecretKeyRef) are, and as
// which a scalar is recorded the same. The mariadb-operator's Database, User
// and Grant share one description, since only mariaDbRef is such a map in all
// three.
//
// A cluster whose CRD disagrees fails the managed-fields test and is applied:
// a map one side merges and the other replaces is recorded as its keys on one
// side and as itself on the other. Only an empty map is recorded alike on both,
// so no builder may render a map declared here empty.
const crdTypes = `types:
- name: io.k8s.sigs.gateway-api.apis.v1.HTTPRoute
  map:
    fields:
    - {name: metadata, type: {namedType: io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta}}
    - {name: spec, type: {map: {elementType: {namedType: __untyped_atomic_}}}}
    elementType: {namedType: __untyped_atomic_}
- name: io.k8s.autoscaler.vertical-pod-autoscaler.pkg.apis.autoscaling.k8s.io.v1.VerticalPodAutoscaler
  map:
    fields:
    - {name: metadata, type: {namedType: io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta}}
    - name: spec
      type:
        map:
          fields:
          - {name: updatePolicy, type: {map: {elementType: {namedType: __untyped_atomic_}}}}
          - {name: resourcePolicy, type: {map: {elementType: {namedType: __untyped_atomic_}}}}
          elementType: {namedType: __untyped_atomic_}
    elementType: {namedType: __untyped_atomic_}
- name: com.github.mariadb-operator.mariadb-operator.v26.api.v1alpha1.Database
  map: &mariadbSQLResource
    fields:
    - {name: metadata, type: {namedType: io.k8s.apimachinery.pkg.apis.meta.v1.ObjectMeta}}
    - name: spec
      type:
        map:
          fields:
          - {name: mariaDbRef, type: {map: {elementType: {namedType: __untyped_atomic_}}}}
          elementType: {namedType: __untyped_atomic_}
    elementType: {namedType: __untyped_atomic_}
- {name: com.github.mariadb-operator.mariadb-operator.v26.api.v1alpha1.User, map: *mariadbSQLResource}
- {name: com.github.mariadb-operator.mariadb-operator.v26.api.v1alpha1.Grant, map: *mariadbSQLResource}
`

// parser is client-go's schema, which describes every built-in kind and the
// ObjectMeta a CRD's schema embeds as well, extended by crdTypes. Both halves
// are constants, so it is built once.
var parser = sync.OnceValues(func() (*typed.Parser, error) {
	cm, err := applyconfigurations.NewTypeConverter(clientgoscheme.Scheme).
		ObjectToTyped(&corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}})
	if err != nil {
		return nil, err
	}
	crds, err := typed.NewParser(crdTypes)
	if err != nil {
		return nil, err
	}
	return &typed.Parser{Schema: smdschema.Schema{Types: append(slices.Clip(cm.Schema().Types), crds.Schema.Types...)}}, nil
})

// typeConverter is the schema unchanged() runs its tests under.
func typeConverter(scheme *runtime.Scheme) (managedfields.TypeConverter, error) {
	p, err := parser()
	if err != nil {
		return nil, err
	}
	return managedfields.NewSchemeTypeConverter(scheme, p), nil
}
