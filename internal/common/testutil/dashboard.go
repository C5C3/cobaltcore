// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/onsi/gomega"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/c5c3/cobaltcore/internal/common/instrumentation"
)

// EndToEndReconcilePanel is the title of the panel every operator dashboard
// ships for the built-in controller_runtime_reconcile_time_seconds histogram. It
// covers orchestration and status updates that the per-sub-reconciler histogram
// does not.
const EndToEndReconcilePanel = "End-to-end reconcile duration (controller-runtime)"

// dashboardProbe labels the samples AssertOperatorDashboard records, so they
// stay distinguishable if they ever leak into a live registry.
const dashboardProbe = "dashboard_test_probe"

// histogramSuffixes are the metric-family suffixes the Prometheus client emits
// for histograms. Dashboard expressions use _bucket with histogram_quantile(),
// and occasionally _sum or _count.
var histogramSuffixes = []string{"_bucket", "_sum", "_count"}

// metricNameRE matches any Prometheus identifier. The matches are filtered down
// to the operator's metric prefix, which drops PromQL keywords, label names and
// unrelated metric names.
var metricNameRE = regexp.MustCompile(`[a-zA-Z_:][a-zA-Z0-9_:]*`)

// OperatorDashboard describes an operator's shipped Grafana dashboard and the
// metrics surface AssertOperatorDashboard checks it against.
type OperatorDashboard struct {
	// Path is the dashboard file, relative to the test's package directory,
	// e.g. "nova-operator.json".
	Path string
	// UID is the dashboard uid provisioning relies on, e.g. "nova-operator".
	UID string
	// MetricPrefix is the operator's metric namespace without the trailing
	// underscore, e.g. "nova_operator". It is the prefix the controller hands to
	// instrumentation.NewMetrics.
	MetricPrefix string
	// MinPanels is the size of the operator's panel set.
	MinPanels int
	// RequiredPanels are the panel titles the dashboard must carry besides
	// EndToEndReconcilePanel, which every operator dashboard carries.
	RequiredPanels []string
	// RecordMetrics registers the operator's per-CR collectors and records one
	// sample on each, labelled with probe. Prometheus omits a metric family that
	// never received a sample, so a collector without one looks unregistered.
	// Nil when the operator has no per-CR collectors.
	RecordMetrics func(g gomega.Gomega, probe string)
	// DeleteMetrics removes the series RecordMetrics created, so later tests in
	// the same binary see a clean per-CR registry. Nil when RecordMetrics is.
	DeleteMetrics func(probe string)
}

// dashboard is the subset of the Grafana schema the checks read. Decoding only
// these fields ignores every other schema key (templating, fieldConfig, ...).
type dashboard struct {
	Title  string  `json:"title"`
	UID    string  `json:"uid"`
	Panels []panel `json:"panels"`
}

type panel struct {
	Type    string   `json:"type"`
	Title   string   `json:"title"`
	Targets []target `json:"targets"`
}

type target struct {
	RefID        string `json:"refId"`
	Expr         string `json:"expr"`
	LegendFormat string `json:"legendFormat"`
}

// AssertOperatorDashboard checks an operator's shipped Grafana dashboard in two
// subtests.
//
// ParsesAsJSON requires valid JSON with the stable uid, a title, at least
// MinPanels panels, a non-empty PromQL expression on every panel target, and
// every required panel title.
//
// ReferencesOnlyRegisteredMetrics guards against dashboard drift: every
// identifier with MetricPrefix that a panel target references has to map to a
// metric family the operator registers on ctrlmetrics.Registry. It registers
// the two surfaces the controller's RegisterMetrics exposes at startup: an
// instrumentation.NewMetrics instance with MetricPrefix, and the per-CR
// collectors through RecordMetrics. A test binary may therefore call
// AssertOperatorDashboard once per MetricPrefix; a second call is a duplicate
// registration.
func AssertOperatorDashboard(t *testing.T, d OperatorDashboard) {
	t.Helper()
	t.Run("ParsesAsJSON", func(t *testing.T) {
		assertDashboardPanels(t, d)
	})
	t.Run("ReferencesOnlyRegisteredMetrics", func(t *testing.T) {
		assertDashboardMetricsRegistered(t, d)
	})
}

func assertDashboardPanels(t *testing.T, d OperatorDashboard) {
	t.Helper()
	g := gomega.NewWithT(t)

	dash := loadDashboard(t, d.Path)

	g.Expect(dash.UID).To(gomega.Equal(d.UID),
		"dashboard uid must be stable for provisioning")
	g.Expect(dash.Title).NotTo(gomega.BeEmpty(),
		"dashboard must advertise a human-readable title")
	g.Expect(len(dash.Panels)).To(gomega.BeNumerically(">=", d.MinPanels),
		"dashboard must contain the %d panels of the operator dashboard set", d.MinPanels)

	// A panel without an expression renders blank in Grafana.
	titles := make(map[string]struct{}, len(dash.Panels))
	for i, p := range dash.Panels {
		titles[p.Title] = struct{}{}
		g.Expect(p.Targets).NotTo(gomega.BeEmpty(),
			"panel %d (%q) must define at least one target", i, p.Title)
		for j, tr := range p.Targets {
			g.Expect(strings.TrimSpace(tr.Expr)).NotTo(gomega.BeEmpty(),
				"panel %d target %d expr must not be empty", i, j)
		}
	}

	// Asserting each required panel by title makes a rename or an accidental
	// removal fail here.
	for _, title := range append([]string{EndToEndReconcilePanel}, d.RequiredPanels...) {
		g.Expect(titles).To(gomega.HaveKey(title),
			"dashboard must include the %q panel", title)
	}
}

func assertDashboardMetricsRegistered(t *testing.T, d OperatorDashboard) {
	t.Helper()
	g := gomega.NewWithT(t)
	prefix := d.MetricPrefix + "_"

	// The controller registers the same prefix on the same registry, so calling
	// its RegisterMetrics here in addition would be a duplicate registration.
	// The test binary is the only registrant of the prefix, so the mirrored
	// instance yields the metric families production emits.
	subReconcilerMetrics := instrumentation.NewMetrics(d.MetricPrefix)
	g.Expect(subReconcilerMetrics.Register(ctrlmetrics.Registry)).To(gomega.Succeed())
	subReconcilerMetrics.ObserveReconcileDuration(dashboardProbe, 0)
	subReconcilerMetrics.RecordReconcileError(dashboardProbe, dashboardProbe)
	if d.RecordMetrics != nil {
		d.RecordMetrics(g, dashboardProbe)
	}

	families, err := ctrlmetrics.Registry.Gather()
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"controller-runtime registry must gather without error")

	registered := make(map[string]struct{})
	for _, fam := range families {
		if name := fam.GetName(); strings.HasPrefix(name, prefix) {
			registered[name] = struct{}{}
		}
	}
	if d.DeleteMetrics != nil {
		d.DeleteMetrics(dashboardProbe)
	}
	g.Expect(registered).NotTo(gomega.BeEmpty(),
		"expected at least one %s* metric to be registered", prefix)

	dash := loadDashboard(t, d.Path)

	seen := make(map[string]struct{})
	for _, p := range dash.Panels {
		for _, tr := range p.Targets {
			for _, tok := range metricNameRE.FindAllString(tr.Expr, -1) {
				if strings.HasPrefix(tok, prefix) {
					seen[stripHistogramSuffix(tok)] = struct{}{}
				}
			}
		}
	}
	g.Expect(seen).NotTo(gomega.BeEmpty(),
		"dashboard must reference at least one %s* metric", prefix)

	for name := range seen {
		g.Expect(registered).To(gomega.HaveKey(name),
			"dashboard references metric %q which is not registered by the operator", name)
	}
}

// loadDashboard reads and decodes the dashboard file at path.
func loadDashboard(t *testing.T, path string) dashboard {
	t.Helper()
	g := gomega.NewWithT(t)

	raw, err := os.ReadFile(path) //nolint:gosec // G304: path is the test's own dashboard file
	g.Expect(err).NotTo(gomega.HaveOccurred(), "dashboard file %s must be readable", path)

	var d dashboard
	g.Expect(json.Unmarshal(raw, &d)).To(gomega.Succeed(),
		"dashboard %s must be valid JSON", path)
	return d
}

// stripHistogramSuffix returns the metric-family base name by trimming a
// histogram-family suffix (_bucket, _sum, _count). Other names are returned
// unchanged.
func stripHistogramSuffix(name string) string {
	for _, suf := range histogramSuffixes {
		if strings.HasSuffix(name, suf) {
			return strings.TrimSuffix(name, suf)
		}
	}
	return name
}
