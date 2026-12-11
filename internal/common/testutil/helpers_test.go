// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"path/filepath"
	"testing"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
)

func TestAssertOperatorDashboard_AcceptsADashboardOnTheRegisteredMetrics(t *testing.T) {
	var recorded, deleted []string
	AssertOperatorDashboard(t, OperatorDashboard{
		Path:         filepath.Join("testdata", "dashboard.json"),
		UID:          "example-operator",
		MetricPrefix: "testutil_example_operator",
		MinPanels:    2,
		RequiredPanels: []string{
			"Sub-reconciler duration p95",
		},
		RecordMetrics: func(_ gomega.Gomega, probe string) { recorded = append(recorded, probe) },
		DeleteMetrics: func(probe string) { deleted = append(deleted, probe) },
	})

	g := gomega.NewWithT(t)
	g.Expect(recorded).To(gomega.Equal([]string{dashboardProbe}),
		"the per-CR collectors are recorded once, with the probe label")
	g.Expect(deleted).To(gomega.Equal(recorded),
		"the probe series are deleted again")
}

func TestStripHistogramSuffix(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(stripHistogramSuffix("x_seconds_bucket")).To(gomega.Equal("x_seconds"))
	g.Expect(stripHistogramSuffix("x_seconds_sum")).To(gomega.Equal("x_seconds"))
	g.Expect(stripHistogramSuffix("x_seconds_count")).To(gomega.Equal("x_seconds"))
	g.Expect(stripHistogramSuffix("x_errors_total")).To(gomega.Equal("x_errors_total"))
}

func TestAssertRemoteChildKindsRegistered_AcceptsObjectKindsOfTheScheme(t *testing.T) {
	scheme := runtime.NewScheme()
	gomega.NewWithT(t).Expect(clientgoscheme.AddToScheme(scheme)).To(gomega.Succeed())

	AssertRemoteChildKindsRegistered(t, scheme,
		corev1.SchemeGroupVersion.WithKind("Secret"),
		corev1.SchemeGroupVersion.WithKind("Service"),
	)
}

func TestAssertSchemeRecognizes_AcceptsObjectAndListKinds(t *testing.T) {
	scheme := runtime.NewScheme()
	gomega.NewWithT(t).Expect(clientgoscheme.AddToScheme(scheme)).To(gomega.Succeed())

	AssertSchemeRecognizes(t, scheme,
		corev1.SchemeGroupVersion.WithKind("Secret"),
		schema.GroupVersionKind{Version: "v1", Kind: "SecretList"},
	)
}

func TestAssertChartAdmitsServiceTargetPort_ChecksTheTargetPort(t *testing.T) {
	chart := filepath.Join("testdata", "chart")
	pod := map[string]string{"app.kubernetes.io/name": "example"}
	svc := &corev1.Service{Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
		{Port: 80, TargetPort: intstr.FromInt32(8080)},
	}}}

	AssertChartAdmitsServiceTargetPort(t, chart, pod, svc)

	g := gomega.NewWithT(t)
	g.Expect(ChartEgressAdmits(t, chart, pod, 80)).To(gomega.BeFalse(),
		"the fixture admits only the target port, so the helper must not read the Service port")
	g.Expect(ChartEgressAdmits(t, chart, map[string]string{"app.kubernetes.io/name": "other"}, 8080)).To(gomega.BeFalse())
}
