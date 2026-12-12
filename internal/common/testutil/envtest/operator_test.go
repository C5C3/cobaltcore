// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"path/filepath"
	"runtime"
	"testing"

	. "github.com/onsi/gomega"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// thisModule is resolved at package initialisation, the way every operator's
// testutil package resolves its Operator.Dir.
var thisModule = CallerModuleDir()

func TestCallerModuleDir_FindsTheModuleOfTheCallingFile(t *testing.T) {
	g := NewGomegaWithT(t)
	_, file, _, ok := runtime.Caller(0)
	g.Expect(ok).To(BeTrue())
	want := filepath.Join(filepath.Dir(file), "..", "..")

	g.Expect(CallerModuleDir()).To(Equal(want),
		"internal/common holds the go.mod nearest to this file")
	g.Expect(thisModule).To(Equal(want),
		"a package-level initialiser resolves the module of the file that declares it")
	g.Expect(filepath.Join(thisModule, "go.mod")).To(BeARegularFile())
}

func TestOperator_PathsHangOffTheModuleDir(t *testing.T) {
	g := NewGomegaWithT(t)
	op := Operator{Name: "Neutron", Dir: "/repo/operators/neutron", SiblingCRDs: []string{"ovn"}}

	g.Expect(op.CRDDir()).To(Equal("/repo/operators/neutron/config/crd/bases"))
	g.Expect(op.WebhookDir()).To(Equal("/repo/operators/neutron/config/webhook"))
	g.Expect(op.CRDDirs()).To(Equal([]string{
		"/repo/operators/neutron/config/crd/bases",
		"/repo/operators/ovn/config/crd/bases",
	}))
	g.Expect(op.ControllerCRDDirs()).To(Equal(append(op.CRDDirs(), CommonFakeCRDDirs()...)),
		"the controller setup adds every shared fake CRD dir after the operator's own")
}

func TestOperator_ControllerSchemeAddsTheExternalGroupsAndTheOwnOneLast(t *testing.T) {
	g := NewGomegaWithT(t)
	own := schema.GroupVersionKind{Group: "example.c5c3.io", Version: "v1alpha1", Kind: "Example"}
	var order []string
	addOwn := func(s *k8sruntime.Scheme) error {
		order = append(order, "own")
		s.AddKnownTypeWithName(own, &k8sruntime.Unknown{})
		return nil
	}
	external := func(s *k8sruntime.Scheme) error {
		order = append(order, "gateway")
		return gatewayv1.Install(s)
	}
	op := Operator{ControllerSchemes: []func(*k8sruntime.Scheme) error{external}}

	s := op.ControllerScheme(addOwn)

	g.Expect(order).To(Equal([]string{"gateway", "own"}))
	g.Expect(s.Recognizes(own)).To(BeTrue())
	g.Expect(s.Recognizes(schema.GroupVersionKind{Group: gatewayv1.GroupName, Version: "v1", Kind: "HTTPRoute"})).To(BeTrue())
	g.Expect(s.Recognizes(schema.GroupVersionKind{Version: "v1", Kind: "Secret"})).To(BeTrue(),
		"BuildScheme registers the client-go kinds first")
	g.Expect(op.ControllerSchemes).To(HaveLen(1),
		"building a scheme must not grow the operator's own list")

	g.Expect(op.ControllerScheme(addOwn)).NotTo(BeIdenticalTo(s),
		"every call builds a fresh scheme")
}
