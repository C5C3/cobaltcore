// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package deployment

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/gateway"
	envtestutil "github.com/c5c3/cobaltcore/internal/common/testutil/envtest"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func intPtr(v int32) *int32 { return &v }

func TestIntegration_EnsureDeployment(t *testing.T) {
	envtestutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := envtestutil.SetupEnvTest(t)
	scheme := envtestutil.SharedScheme()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-deploy-ensure"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	owner := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "deploy-owner", Namespace: ns.Name},
	}
	g.Expect(c.Create(ctx, owner)).To(Succeed())

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "integration-deploy",
			Namespace: ns.Name,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: intPtr(1),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "integ-test"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "integ-test"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "test", Image: "busybox:latest"},
					},
				},
			},
		},
	}

	// Create.
	ready, err := EnsureDeployment(ctx, c, scheme, owner, deploy)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ready).To(BeFalse(), "newly created deployment should not be ready")

	created := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(deploy), created)).To(Succeed())
	g.Expect(created.OwnerReferences).To(HaveLen(1))
	g.Expect(created.OwnerReferences[0].Name).To(Equal("deploy-owner"))

	// Update replicas.
	updated := deploy.DeepCopy()
	updated.Spec.Replicas = intPtr(3)
	ready, err = EnsureDeployment(ctx, c, scheme, owner, updated)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ready).To(BeFalse())

	fetched := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(deploy), fetched)).To(Succeed())
	g.Expect(*fetched.Spec.Replicas).To(Equal(int32(3)))
}

func TestIntegration_EnsureDeployment_idempotent(t *testing.T) {
	envtestutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := envtestutil.SetupEnvTest(t)
	scheme := envtestutil.SharedScheme()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-deploy-idem"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	owner := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "deploy-owner-idem", Namespace: ns.Name},
	}
	g.Expect(c.Create(ctx, owner)).To(Succeed())

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "idem-deploy",
			Namespace: ns.Name,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: intPtr(1),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "idem"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "idem"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "test", Image: "busybox:latest"},
					},
				},
			},
		},
	}

	_, err := EnsureDeployment(ctx, c, scheme, owner, deploy)
	g.Expect(err).NotTo(HaveOccurred())
	_, err = EnsureDeployment(ctx, c, scheme, owner, deploy)
	g.Expect(err).NotTo(HaveOccurred())

	list := &appsv1.DeploymentList{}
	g.Expect(c.List(ctx, list, client.InNamespace(ns.Name))).To(Succeed())
	g.Expect(list.Items).To(HaveLen(1))
}

func TestIntegration_EnsureService(t *testing.T) {
	envtestutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := envtestutil.SetupEnvTest(t)
	scheme := envtestutil.SharedScheme()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-svc-ensure"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	owner := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-owner", Namespace: ns.Name},
	}
	g.Expect(c.Create(ctx, owner)).To(Succeed())

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "integration-svc",
			Namespace: ns.Name,
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "integ-test"},
			Ports: []corev1.ServicePort{
				{Port: 80, Protocol: corev1.ProtocolTCP},
			},
		},
	}

	// Create.
	g.Expect(EnsureService(ctx, c, scheme, owner, svc)).To(Succeed())

	created := &corev1.Service{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(svc), created)).To(Succeed())
	g.Expect(created.OwnerReferences).To(HaveLen(1))
	g.Expect(created.Spec.Ports[0].Port).To(Equal(int32(80)))

	// Update should preserve ClusterIP.
	assignedIP := created.Spec.ClusterIP
	g.Expect(assignedIP).NotTo(BeEmpty())

	updated := svc.DeepCopy()
	updated.Spec.Ports = []corev1.ServicePort{
		{Port: 8080, Protocol: corev1.ProtocolTCP},
	}
	g.Expect(EnsureService(ctx, c, scheme, owner, updated)).To(Succeed())

	fetched := &corev1.Service{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(svc), fetched)).To(Succeed())
	g.Expect(fetched.Spec.ClusterIP).To(Equal(assignedIP))
	g.Expect(fetched.Spec.Ports[0].Port).To(Equal(int32(8080)))
}

// TestIntegration_EnsureService_preservesNodePort verifies that a NodePort
// assigned by the API server survives an apply: the builder leaves NodePort
// unset, so the operator's field manager never owns it and Server-Side Apply
// keeps the assigned value.
func TestIntegration_EnsureService_preservesNodePort(t *testing.T) {
	envtestutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := envtestutil.SetupEnvTest(t)
	scheme := envtestutil.SharedScheme()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-svc-nodeport"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "svc-owner-np", Namespace: ns.Name}}
	g.Expect(c.Create(ctx, owner)).To(Succeed())

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "nodeport-svc", Namespace: ns.Name},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeNodePort,
			Selector: map[string]string{"app": "np"},
			Ports:    []corev1.ServicePort{{Port: 80, Protocol: corev1.ProtocolTCP}},
		},
	}
	g.Expect(EnsureService(ctx, c, scheme, owner, svc)).To(Succeed())

	created := &corev1.Service{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(svc), created)).To(Succeed())
	assignedNodePort := created.Spec.Ports[0].NodePort
	g.Expect(assignedNodePort).NotTo(BeZero())

	// Re-apply the builder's view (NodePort still unset) and a selector change.
	updated := svc.DeepCopy()
	updated.Spec.Selector = map[string]string{"app": "np", "tier": "api"}
	g.Expect(EnsureService(ctx, c, scheme, owner, updated)).To(Succeed())

	fetched := &corev1.Service{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(svc), fetched)).To(Succeed())
	g.Expect(fetched.Spec.Ports[0].NodePort).To(Equal(assignedNodePort), "API-server-assigned NodePort must survive the apply")
	g.Expect(fetched.Spec.Selector).To(HaveKeyWithValue("tier", "api"))
}

// TestIntegration_EnsureDeployment_convergedApplyIsNoOp verifies that
// re-applying an unchanged Deployment does not rewrite it: the resourceVersion
// is unchanged after the second EnsureDeployment, so the operator no longer
// issues a write on every reconcile pass.
func TestIntegration_EnsureDeployment_convergedApplyIsNoOp(t *testing.T) {
	envtestutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := envtestutil.SetupEnvTest(t)
	scheme := envtestutil.SharedScheme()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-deploy-noop"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "deploy-owner-noop", Namespace: ns.Name}}
	g.Expect(c.Create(ctx, owner)).To(Succeed())

	build := func() *appsv1.Deployment {
		labels := map[string]string{"app": "noop"}
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "noop-deploy", Namespace: ns.Name},
			Spec: appsv1.DeploymentSpec{
				Replicas: intPtr(1),
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox:latest"}}},
				},
			},
		}
	}

	_, err := EnsureDeployment(ctx, c, scheme, owner, build())
	g.Expect(err).NotTo(HaveOccurred())
	first := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Name: "noop-deploy", Namespace: ns.Name}, first)).To(Succeed())

	_, err = EnsureDeployment(ctx, c, scheme, owner, build())
	g.Expect(err).NotTo(HaveOccurred())
	second := &appsv1.Deployment{}
	g.Expect(c.Get(ctx, client.ObjectKey{Name: "noop-deploy", Namespace: ns.Name}, second)).To(Succeed())

	g.Expect(second.ResourceVersion).To(Equal(first.ResourceVersion),
		"a converged Deployment must not be rewritten on the next reconcile")
}

func TestIntegration_EnsureService_idempotent(t *testing.T) {
	envtestutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := envtestutil.SetupEnvTest(t)
	scheme := envtestutil.SharedScheme()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-svc-idem"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	owner := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "svc-owner-idem", Namespace: ns.Name},
	}
	g.Expect(c.Create(ctx, owner)).To(Succeed())

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "idem-svc",
			Namespace: ns.Name,
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "idem"},
			Ports: []corev1.ServicePort{
				{Port: 80, Protocol: corev1.ProtocolTCP},
			},
		},
	}

	g.Expect(EnsureService(ctx, c, scheme, owner, svc)).To(Succeed())
	g.Expect(EnsureService(ctx, c, scheme, owner, svc)).To(Succeed())

	list := &corev1.ServiceList{}
	g.Expect(c.List(ctx, list, client.InNamespace(ns.Name))).To(Succeed())
	g.Expect(list.Items).To(HaveLen(1))
}

// TestIntegration_CRDChildrenAppliedOnlyOnChange proves on the VPA CRD this
// repository ships and the upstream HTTPRoute CRD, defaults and all, that a
// converged child of either kind is not applied, whatever another manager or a
// status writer does beside it, and that every change of the child's own fields
// is applied exactly once: owned drift, a dropped owner reference, and a field
// the builder stops rendering. A skipped pass still hands back fresh status.
func TestIntegration_CRDChildrenAppliedOnlyOnChange(t *testing.T) {
	envtestutil.SkipIfEnvTestUnavailable(t)
	gatewayAPI, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/gateway-api").Output()
	if err != nil {
		t.Fatalf("locating the gateway-api module for its HTTPRoute CRD: %v", err)
	}
	scheme := envtestutil.BuildScheme(vpav1.AddToScheme, gatewayv1.Install)
	c, cfg := envtestutil.StartEnvTestWithConfig(t, scheme, []string{
		filepath.Join("..", "testutil", "fake_crds", "vertical-pod-autoscaler"),
		filepath.Join(strings.TrimSpace(string(gatewayAPI)), "config", "crd", "standard", "gateway.networking.k8s.io_httproutes.yaml"),
	})
	g := NewGomegaWithT(t)
	ctx := t.Context()
	owner := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "crd-owner", Namespace: "default"}}
	g.Expect(c.Create(ctx, owner)).To(Succeed())
	watched, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	g.Expect(err).NotTo(HaveOccurred())
	ops := &failingOps{}
	counted := interceptor.NewClient(watched, ops.funcs())
	labels := map[string]string{"app.kubernetes.io/name": "svc"}

	vpa := func(minReplicas *int32) func() error {
		return func() error {
			_, err := ReconcileVPAs(ctx, counted, scheme, owner, VPAFlowParams{
				Targets: []VPATarget{{Kind: "Deployment", Name: "svc", Spec: &commonv1.VerticalAutoscalingSpec{
					UpdateMode: "Off", MinReplicas: minReplicas,
				}}},
				Namespace: "default", Labels: labels, LocalAvailable: true,
				Conditions: &[]metav1.Condition{}, ConditionType: vpaCondition,
			})
			return err
		}
	}
	var accepted bool
	route := func(annotations map[string]string) func() error {
		return func() error {
			r := gateway.BuildHTTPRoute(&commonv1.GatewaySpec{
				Hostname: "svc.example.com", Annotations: annotations,
				ParentRef: commonv1.GatewayParentRefSpec{Name: "gw"},
			}, gateway.RouteParams{Name: "svc", Namespace: "default", Labels: labels, BackendService: "svc", BackendPort: 80})
			err := gateway.EnsureHTTPRoute(ctx, counted, scheme, owner, r)
			accepted = gateway.IsHTTPRouteAccepted(r)
			return err
		}
	}
	child := func(apiVersion, kind string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": apiVersion, "kind": kind,
			"metadata": map[string]any{"name": "svc", "namespace": "default"},
		}}
	}
	condition := `{"type":"Accepted","status":"True","reason":"Accepted","message":"","lastTransitionTime":"2026-12-07T00:00:00Z"}`

	for name, tc := range map[string]struct {
		obj                    *unstructured.Unstructured
		ensure, relinquish     func() error
		status, foreign, drift string
		driftPath, droppedPath []string
		statusHandedBack       *bool
	}{
		"VerticalPodAutoscaler": {
			obj:    child(VPAGVK.GroupVersion().String(), VPAGVK.Kind),
			ensure: vpa(ptr.To(int32(2))), relinquish: vpa(nil),
			status:  `{"status":{"conditions":[` + strings.Replace(condition, "Accepted", "RecommendationProvided", 1) + `]}}`,
			foreign: `{"metadata":{"labels":{"theirs":"x"}},"spec":{"recommenders":[{"name":"theirs"}]}}`,
			drift:   `{"spec":{"updatePolicy":{"updateMode":"Recreate"}}}`, driftPath: []string{"spec", "updatePolicy", "updateMode"},
			droppedPath: []string{"spec", "updatePolicy", "minReplicas"},
		},
		"HTTPRoute": {
			obj:    child(gatewayv1.GroupVersion.String(), "HTTPRoute"),
			ensure: route(map[string]string{"note": "ours"}), relinquish: route(nil),
			status: `{"status":{"parents":[{"parentRef":{"name":"gw"},"controllerName":"example.com/gateway","conditions":[` +
				condition + `]}]}}`,
			foreign: `{"metadata":{"labels":{"theirs":"x"},"annotations":{"theirs":"x"}}}`,
			drift:   `{"spec":{"hostnames":["drift.example.com"]}}`, driftPath: []string{"spec", "hostnames"},
			droppedPath: []string{"metadata", "annotations", "note"}, statusHandedBack: &accepted,
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ops.calls = nil
			applies := func() int {
				return len(slices.DeleteFunc(slices.Clone(ops.calls), func(op string) bool { return op != "apply" }))
			}
			read := func() *unstructured.Unstructured {
				u := tc.obj.DeepCopy()
				g.Expect(c.Get(ctx, client.ObjectKeyFromObject(u), u)).To(Succeed())
				return u
			}
			patch := func(body string) client.Patch { return client.RawPatch(types.MergePatchType, []byte(body)) }

			g.Expect(tc.ensure()).To(Succeed())
			created := read()
			g.Expect(tc.ensure()).To(Succeed())
			g.Expect(applies()).To(Equal(1), "a converged child must not be applied")
			g.Expect(read().GetResourceVersion()).To(Equal(created.GetResourceVersion()))

			g.Expect(c.Status().Patch(ctx, tc.obj.DeepCopy(), patch(tc.status), client.FieldOwner("theirs"))).To(Succeed())
			g.Expect(c.Patch(ctx, tc.obj.DeepCopy(), patch(tc.foreign), client.FieldOwner("theirs"))).To(Succeed())
			g.Expect(tc.ensure()).To(Succeed())
			g.Expect(applies()).To(Equal(1), "fields of another manager and a status write are no drift")
			if tc.statusHandedBack != nil {
				g.Expect(*tc.statusHandedBack).To(BeTrue(), "a skipped pass must hand back the status as read")
			}

			for _, drift := range []string{tc.drift, `{"metadata":{"ownerReferences":null}}`} {
				g.Expect(c.Patch(ctx, tc.obj.DeepCopy(), patch(drift), client.FieldOwner("theirs"))).To(Succeed())
				g.Expect(tc.ensure()).To(Succeed())
				g.Expect(tc.ensure()).To(Succeed())
			}
			g.Expect(applies()).To(Equal(3), "each drift is applied over exactly once")
			live := read()
			want, _, _ := unstructured.NestedFieldNoCopy(created.Object, tc.driftPath...)
			got, _, _ := unstructured.NestedFieldNoCopy(live.Object, tc.driftPath...)
			g.Expect(got).To(Equal(want), "owned drift must be restored")
			g.Expect(live.GetOwnerReferences()).To(Equal(created.GetOwnerReferences()))

			g.Expect(tc.relinquish()).To(Succeed())
			g.Expect(tc.relinquish()).To(Succeed())
			g.Expect(applies()).To(Equal(4), "a field the builder stops rendering is relinquished once")
			live = read()
			_, found, _ := unstructured.NestedFieldNoCopy(live.Object, tc.droppedPath...)
			g.Expect(found).To(BeFalse())
			g.Expect(live.GetLabels()).To(HaveKeyWithValue("theirs", "x"), "another manager's field must survive every apply")
		})
	}
}
