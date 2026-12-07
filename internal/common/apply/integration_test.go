// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package apply

import (
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	envtestutil "github.com/c5c3/cobaltcore/internal/common/testutil/envtest"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func integrationDeployment(ns string) *appsv1.Deployment {
	labels := map[string]string{"app": "ssa-demo"}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ssa-demo", Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c", Image: "busybox:latest"}},
				},
			},
		},
	}
}

// TestIntegration_EnsureObject_convergesWithoutRewrite verifies that re-applying
// an unchanged desired object is a no-op: the API server detects no field-level
// change under the operator's field manager and leaves the resourceVersion (and
// thus generation) untouched. This is the convergence guarantee the Update-based
// helpers lacked.
func TestIntegration_EnsureObject_convergesWithoutRewrite(t *testing.T) {
	envtestutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	ctx := t.Context()
	scheme := envtestutil.BuildScheme(gatewayv1.Install)
	c, cfg := envtestutil.StartEnvTestWithConfig(t, scheme, []string{filepath.Join("..", "testutil", "fake_crds", "gateway-api")})

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-apply-converge"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: ns.Name}}
	g.Expect(c.Create(ctx, owner)).To(Succeed())

	g.Expect(EnsureObject(ctx, c, scheme, owner, integrationDeployment(ns.Name), FieldManager)).To(Succeed())

	first := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Name: "ssa-demo", Namespace: ns.Name}, first)).To(Succeed())
	g.Expect(first.OwnerReferences).To(HaveLen(1))

	// Apply the identical desired object again.
	g.Expect(EnsureObject(ctx, c, scheme, owner, integrationDeployment(ns.Name), FieldManager)).To(Succeed())

	second := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Name: "ssa-demo", Namespace: ns.Name}, second)).To(Succeed())
	g.Expect(second.ResourceVersion).To(Equal(first.ResourceVersion),
		"re-applying an unchanged object must not rewrite it")
	g.Expect(second.Generation).To(Equal(first.Generation))

	// EnsureObjectIfChanged does not even send it, despite every field the server
	// defaulted, and hands back the Deployment as the API server has it: still
	// counting an old-template pod, while the manager's cache shows it rolled out.
	second.Status = appsv1.DeploymentStatus{ObservedGeneration: second.Generation, Replicas: 2, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	g.Expect(c.Status().Update(ctx, second)).To(Succeed())
	rolledOut := second.DeepCopy()
	rolledOut.Status.Replicas = 1
	stale := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rolledOut).WithReturnManagedFields().Build()
	cached, err := client.New(cfg, client.Options{Scheme: scheme, Cache: &client.CacheOptions{Reader: stale}})
	g.Expect(err).NotTo(HaveOccurred())
	counted := &applyCounter{Client: cached}
	watched := integrationDeployment(ns.Name)
	g.Expect(EnsureObjectIfChanged(ctx, counted, scheme, owner, watched, FieldManager)).To(Succeed())
	g.Expect(counted.applies).To(BeZero(), "a converged child must not be applied")
	g.Expect(watched.ObjectMeta).To(Equal(second.ObjectMeta))
	g.Expect(watched.Spec).To(Equal(second.Spec))
	g.Expect(watched.Status).To(Equal(second.Status))

	// A change, by contrast, is applied over the same defaults.
	watched = integrationDeployment(ns.Name)
	watched.Spec.Template.Spec.Containers[0].Image = "busybox:1.36"
	g.Expect(EnsureObjectIfChanged(ctx, counted, scheme, owner, watched, FieldManager)).To(Succeed())
	g.Expect(counted.applies).To(Equal(1))
	g.Expect(watched.Generation).To(Equal(second.Generation + 1))

	// So is a field a newer build wrote under the same manager before a rollback,
	// though this build's Go type cannot decode it: an option inside a route's
	// atomic rule list, which the apply replaces as a whole.
	route := func() *gatewayv1.HTTPRoute {
		return &gatewayv1.HTTPRoute{
			TypeMeta:   metav1.TypeMeta{APIVersion: gatewayv1.GroupVersion.String(), Kind: "HTTPRoute"},
			ObjectMeta: metav1.ObjectMeta{Name: "skew", Namespace: ns.Name},
			Spec:       gatewayv1.HTTPRouteSpec{Rules: []gatewayv1.HTTPRouteRule{{Name: ptr.To[gatewayv1.SectionName]("api")}}},
		}
	}
	newer, err := runtime.DefaultUnstructuredConverter.ToUnstructured(route())
	g.Expect(err).NotTo(HaveOccurred())
	newer["spec"].(map[string]any)["rules"].([]any)[0].(map[string]any)["futureOption"] = "on"
	planted := &unstructured.Unstructured{Object: newer}
	g.Expect(EnsureObject(ctx, c, scheme, owner, planted, FieldManager)).To(Succeed())
	g.Expect(EnsureObjectIfChanged(ctx, counted, scheme, owner, route(), FieldManager)).To(Succeed())
	g.Expect(EnsureObjectIfChanged(ctx, counted, scheme, owner, route(), FieldManager)).To(Succeed())
	g.Expect(counted.applies).To(Equal(2), "the unknown option must be applied away, once")
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(planted), planted)).To(Succeed())
	g.Expect(planted.Object["spec"]).To(HaveKeyWithValue("rules", ConsistOf(Not(HaveKey("futureOption")))))
}

// TestIntegration_EnsureObject_takesOverFromUpdate verifies that EnsureObject can
// adopt an object first written with a plain Create/Update (whole-object
// ownership). ForceOwnership lets the apply field manager take over the fields it
// sets without surfacing a conflict — the migration path from the old Update
// helpers to SSA.
func TestIntegration_EnsureObject_takesOverFromUpdate(t *testing.T) {
	envtestutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := envtestutil.SetupEnvTest(t)
	scheme := envtestutil.SharedScheme()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-apply-takeover"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: ns.Name}}
	g.Expect(c.Create(ctx, owner)).To(Succeed())

	// Pre-create with a plain client Create (default field manager), mimicking an
	// object originally written by the Update-based helper.
	pre := integrationDeployment(ns.Name)
	g.Expect(c.Create(ctx, pre)).To(Succeed())

	// Now adopt it via SSA: should succeed without a conflict error.
	desired := integrationDeployment(ns.Name)
	desired.Spec.Template.Spec.Containers[0].Image = "busybox:1.36"
	g.Expect(EnsureObject(ctx, c, scheme, owner, desired, FieldManager)).To(Succeed())

	fetched := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Name: "ssa-demo", Namespace: ns.Name}, fetched)).To(Succeed())
	g.Expect(fetched.Spec.Template.Spec.Containers[0].Image).To(Equal("busybox:1.36"))
	g.Expect(fetched.OwnerReferences).To(HaveLen(1))
}

// TestIntegration_EnsureObject_remoteShedsOwnerReference proves the self-heal the
// target-cluster path relies on, which only a real API server can show: a child
// written before ownership moved to the labels carries a controller owner
// reference under the shared field manager, and the first apply that no longer
// asserts that field is what removes it, because Server-Side Apply drops the
// fields its manager stops claiming. On a target cluster that reference names a
// UID nothing there can resolve, so shedding it is the point.
func TestIntegration_EnsureObject_remoteShedsOwnerReference(t *testing.T) {
	envtestutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := envtestutil.SetupEnvTest(t)
	scheme := envtestutil.SharedScheme()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-apply-remote"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: ns.Name}}
	g.Expect(c.Create(ctx, owner)).To(Succeed())

	// The child as an operator predating the labels left it: same field manager,
	// owner-referenced.
	g.Expect(EnsureObject(ctx, c, scheme, owner, integrationDeployment(ns.Name), FieldManager)).To(Succeed())
	pre := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Name: "ssa-demo", Namespace: ns.Name}, pre)).To(Succeed())
	g.Expect(pre.OwnerReferences).To(HaveLen(1))

	// The same desired object, now written through a target-cluster client. The
	// pre-check recognizes the reference as this owner's own and re-applies, even
	// on the watched path, whose pre-read must not take the child as converged.
	remote := multicluster.Remote(c)
	g.Expect(EnsureObjectIfChanged(ctx, remote, scheme, owner, integrationDeployment(ns.Name), FieldManager)).To(Succeed())

	fetched := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Name: "ssa-demo", Namespace: ns.Name}, fetched)).To(Succeed())
	g.Expect(fetched.OwnerReferences).To(BeEmpty(),
		"the apply must shed the reference its field manager no longer asserts")
	g.Expect(fetched.Labels).To(HaveKeyWithValue(multicluster.OwnerKindLabel, "ConfigMap"))
	g.Expect(fetched.Labels).To(HaveKeyWithValue(multicluster.OwnerNameLabel, "owner"))
	g.Expect(fetched.Labels).To(HaveKeyWithValue(multicluster.OwnerNamespaceLabel, ns.Name))
}
