// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"encoding/json"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// sizingLeaves flattens s into its JSON leaves, keyed by slash-separated path,
// so a test can assert which values a profile sets without walking every type.
func sizingLeaves(t *testing.T, s SizingSpec) map[string]any {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal sizing: %v", err)
	}
	var tree map[string]any
	if err := json.Unmarshal(raw, &tree); err != nil {
		t.Fatalf("unmarshal sizing: %v", err)
	}
	leaves := map[string]any{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		m, ok := v.(map[string]any)
		if !ok {
			leaves[prefix] = v
			return
		}
		for k, child := range m {
			p := k
			if prefix != "" {
				p = prefix + "/" + k
			}
			walk(p, child)
		}
	}
	walk("", tree)
	return leaves
}

func TestBuiltinSizing_StandardMatchesTodaysConstants(t *testing.T) {
	g := NewWithT(t)
	three := float64(commonv1.DefaultReplicas)
	one := float64(novav1alpha1.DefaultComponentReplicas)

	// Standard sets replica counts, the database volume size, the Galera
	// applier threads and the database connection limit, and nothing else: no
	// resources, processes, threads, workers, placement, spread or
	// autoscaling, so every other value stays with the child operators.
	g.Expect(sizingLeaves(t, BuiltinSizing(SizingProfileStandard))).To(Equal(map[string]any{
		"database/replicas":          three,
		"database/storageSize":       commonv1.DatabaseStorageSizeDefault,
		"database/applierThreads":    float64(StandardDatabaseApplierThreads),
		"database/maxConnections":    float64(StandardDatabaseMaxConnections),
		"cache/replicas":             three,
		"messaging/replicas":         three,
		"keystone/api/replicas":      three,
		"horizon/api/replicas":       three,
		"glance/api/replicas":        three,
		"placement/api/replicas":     three,
		"barbican/api/replicas":      three,
		"neutron/api/replicas":       three,
		"neutron/workers/replicas":   three,
		"cinder/api/replicas":        three,
		"cinder/scheduler/replicas":  float64(1),
		"nova/api/replicas":          three,
		"nova/metadata/replicas":     one,
		"nova/scheduler/replicas":    one,
		"nova/conductor/replicas":    one,
		"nova/consoleProxy/replicas": one,
	}))
	g.Expect(commonv1.DatabaseStorageSizeDefault).To(Equal("100Gi"))
	g.Expect(StandardDatabaseApplierThreads).To(Equal(int32(4)))
	g.Expect(StandardDatabaseMaxConnections).To(Equal(int32(1000)))
}

func TestBuiltinSizing_MinimalCarriesTable(t *testing.T) {
	g := NewWithT(t)
	serviceCPU := "15m"
	leaves := sizingLeaves(t, BuiltinSizing(SizingProfileMinimal))

	for _, svc := range []string{"keystone", "glance", "placement", "barbican", "neutron", "cinder", "nova"} {
		g.Expect(leaves).To(HaveKeyWithValue(svc+"/api/replicas", float64(1)), svc)
		g.Expect(leaves).To(HaveKeyWithValue(svc+"/api/processes", float64(1)), svc)
		g.Expect(leaves).To(HaveKeyWithValue(svc+"/api/threads", float64(1)), svc)
		g.Expect(leaves).To(HaveKeyWithValue(svc+"/api/resources/requests/cpu", serviceCPU), svc)
		g.Expect(leaves).To(HaveKeyWithValue(svc+"/jobs/resources/requests/cpu", serviceCPU), svc)
	}
	g.Expect(leaves).To(HaveKeyWithValue("horizon/api/replicas", float64(1)))
	g.Expect(leaves).To(HaveKeyWithValue("horizon/api/resources/requests/cpu", serviceCPU))
	// The dashboard keeps two processes of one thread: one process would queue
	// the readiness probe behind a slow request, and four threads would move
	// the node budget hack/ci-check-node-budget.sh gates.
	g.Expect(leaves).To(HaveKeyWithValue("horizon/api/processes", float64(2)))
	g.Expect(leaves).To(HaveKeyWithValue("horizon/api/threads", float64(1)))
	g.Expect(leaves).To(HaveKeyWithValue("neutron/workers/replicas", float64(1)))
	g.Expect(leaves).To(HaveKeyWithValue("neutron/workers/resources/requests/cpu", serviceCPU))
	g.Expect(leaves).To(HaveKeyWithValue("cinder/scheduler/replicas", float64(1)))
	g.Expect(leaves).To(HaveKeyWithValue("cinder/scheduler/resources/requests/cpu", serviceCPU))
	g.Expect(leaves).To(HaveKeyWithValue("cinder/volume/resources/requests/cpu", serviceCPU))
	g.Expect(leaves).To(HaveKeyWithValue("cinder/backup/resources/requests/cpu", serviceCPU))
	g.Expect(leaves).To(HaveKeyWithValue("nova/metadata/replicas", float64(1)))
	g.Expect(leaves).To(HaveKeyWithValue("nova/metadata/processes", float64(1)))
	g.Expect(leaves).To(HaveKeyWithValue("nova/metadata/threads", float64(1)))
	g.Expect(leaves).To(HaveKeyWithValue("nova/metadata/resources/requests/cpu", serviceCPU))
	for _, c := range []string{"scheduler", "conductor"} {
		g.Expect(leaves).To(HaveKeyWithValue("nova/"+c+"/replicas", float64(1)), c)
		g.Expect(leaves).To(HaveKeyWithValue("nova/"+c+"/workers", float64(1)), c)
		g.Expect(leaves).To(HaveKeyWithValue("nova/"+c+"/resources/requests/cpu", serviceCPU), c)
	}
	g.Expect(leaves).To(HaveKeyWithValue("nova/consoleProxy/replicas", float64(1)))
	g.Expect(leaves).To(HaveKeyWithValue("nova/consoleProxy/resources/requests/cpu", serviceCPU))

	g.Expect(leaves).To(HaveKeyWithValue("database/replicas", float64(1)))
	g.Expect(leaves).To(HaveKeyWithValue("database/storageSize", "512Mi"))
	g.Expect(leaves).NotTo(HaveKey("database/applierThreads"), "a single-replica database runs no Galera")
	g.Expect(leaves).NotTo(HaveKey("database/maxConnections"),
		"Minimal's services hold one thread each, far below the server default of 151")
	g.Expect(leaves).To(HaveKeyWithValue("database/resources/requests/cpu", "65m"))
	g.Expect(leaves).To(HaveKeyWithValue("database/resources/requests/memory", "1Gi"))
	g.Expect(leaves).To(HaveKeyWithValue("database/resources/limits/memory", "1Gi"))
	g.Expect(leaves).To(HaveKeyWithValue("cache/replicas", float64(1)))
	g.Expect(leaves).To(HaveKeyWithValue("cache/resources/requests/cpu", "15m"))
	g.Expect(leaves).To(HaveKeyWithValue("cache/resources/requests/memory", "96Mi"))
	g.Expect(leaves).To(HaveKeyWithValue("cache/resources/limits/memory", "96Mi"))
	g.Expect(leaves).To(HaveKeyWithValue("messaging/replicas", float64(1)))
	g.Expect(leaves).To(HaveKeyWithValue("messaging/resources/requests/cpu", "815m"))
	g.Expect(leaves).To(HaveKeyWithValue("messaging/resources/requests/memory", "1Gi"))
	g.Expect(leaves).To(HaveKeyWithValue("messaging/resources/limits/memory", "1Gi"))
	g.Expect(leaves).To(HaveKeyWithValue("secretStore/resources/requests/cpu", "35m"))
	g.Expect(leaves).To(HaveKeyWithValue("secretStore/resources/requests/memory", "64Mi"))
	g.Expect(leaves).To(HaveKeyWithValue("secretStore/resources/limits/memory", "64Mi"))

	// Neither profile sets placement, spread, autoscaling, a disruption budget
	// or a priority class, and the federation proxy keeps the Keystone
	// operator's own default.
	for key := range leaves {
		g.Expect(key).NotTo(ContainSubstring("nodeSelector"))
		g.Expect(key).NotTo(ContainSubstring("tolerations"))
		g.Expect(key).NotTo(ContainSubstring("priorityClassName"))
		g.Expect(key).NotTo(ContainSubstring("spreadConstraints"))
		g.Expect(key).NotTo(ContainSubstring("autoscaling"))
		g.Expect(key).NotTo(ContainSubstring("verticalAutoscaling"))
		g.Expect(key).NotTo(ContainSubstring("podDisruptionBudget"))
		g.Expect(key).NotTo(ContainSubstring("federationProxy"))
	}
}

// minimalBrokerIdleFootprint is the Minimal broker's mem_used with all 32 of
// its queues empty, measured on the lab on 2026-10-07 (#1298).
const minimalBrokerIdleFootprint int64 = 236 * 1024 * 1024

// brokerWatermark returns the memory high watermark, in bytes, of a RabbitMQ
// broker limited to limit bytes: the Cluster Operator (v2.23.0,
// removeHeadroom) sets total_memory_available_override_value to
// limit - limit/5, and RabbitMQ 4.3.4 alarms at 0.6 of that value.
func brokerWatermark(limit int64) int64 {
	override := limit - limit/5
	return override * 6 / 10
}

func TestBuiltinSizing_MinimalBrokerHeadroom(t *testing.T) {
	g := NewWithT(t)

	// At the 512Mi limit the lab ran, the formula gives the threshold the
	// broker logged ("vm_memory_high_watermark set. ... allowed:257698038"),
	// which the idle footprint alone nearly filled.
	labLimit := resource.MustParse("512Mi")
	labWatermark := brokerWatermark(labLimit.Value())
	g.Expect(labWatermark).To(Equal(int64(257698038)))
	g.Expect(labWatermark).To(BeNumerically("<", 2*minimalBrokerIdleFootprint))

	res := BuiltinSizing(SizingProfileMinimal).Messaging.Resources
	g.Expect(res).NotTo(BeNil())
	request := res.Requests[corev1.ResourceMemory]
	limit := res.Limits[corev1.ResourceMemory]
	// The scheduler reserves the whole limit the watermark is derived from.
	g.Expect(request.Equal(limit)).To(BeTrue(),
		"memory request %s must equal the memory limit %s", request.String(), limit.String())

	watermark := brokerWatermark(limit.Value())
	g.Expect(watermark).To(BeNumerically(">", 2*minimalBrokerIdleFootprint),
		"watermark (limit - limit/5) * 6 / 10 = %d bytes at limit %s must exceed twice the idle footprint (2 * %d bytes)",
		watermark, limit.String(), minimalBrokerIdleFootprint)
}

// Neither built-in profile opts a component into a VerticalPodAutoscaler: the
// VPA needs a cluster that serves it, which no profile can assume.
func TestBuiltinSizing_SetsNoVerticalAutoscaling(t *testing.T) {
	for _, name := range []SizingProfileName{SizingProfileMinimal, SizingProfileStandard} {
		t.Run(string(name), func(t *testing.T) {
			g := NewWithT(t)
			raw, err := json.Marshal(BuiltinSizing(name))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(string(raw)).NotTo(ContainSubstring("verticalAutoscaling"))
		})
	}
}

// Neither built-in profile sets a disruption budget, so a ControlPlane that
// sets none projects none and every API keeps the operators' default rule.
func TestBuiltinSizing_SetsNoPodDisruptionBudget(t *testing.T) {
	for _, name := range []SizingProfileName{SizingProfileMinimal, SizingProfileStandard} {
		t.Run(string(name), func(t *testing.T) {
			g := NewWithT(t)
			raw, err := json.Marshal(BuiltinSizing(name))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(string(raw)).NotTo(ContainSubstring("podDisruptionBudget"))
		})
	}
}

// Neither built-in profile sets an anti-affinity mode: a multi-replica
// backing service takes its default from the projection, so a profile that
// raises a replica count gets it too.
func TestBuiltinSizing_SetsNoAntiAffinity(t *testing.T) {
	for _, name := range []SizingProfileName{SizingProfileMinimal, SizingProfileStandard} {
		t.Run(string(name), func(t *testing.T) {
			g := NewWithT(t)
			raw, err := json.Marshal(BuiltinSizing(name))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(string(raw)).NotTo(ContainSubstring("antiAffinity"))
		})
	}
}

func TestBuiltinSizing_ReturnsFreshCopy(t *testing.T) {
	g := NewWithT(t)
	for _, name := range []SizingProfileName{SizingProfileMinimal, SizingProfileStandard} {
		first := BuiltinSizing(name)
		*first.Keystone.API.Replicas = 42
		first.Database.StorageSize = "1Ti"
		first.NodeSelector = map[string]string{"a": "b"}
		if first.Cache.Resources != nil {
			first.Cache.Resources.Limits[corev1.ResourceMemory] = resource.MustParse("9Gi")
		}

		next := BuiltinSizing(name)
		g.Expect(next.Keystone.API.Replicas).NotTo(Equal(ptr.To[int32](42)), string(name))
		g.Expect(next.Database.StorageSize).NotTo(Equal("1Ti"), string(name))
		g.Expect(next.NodeSelector).To(BeNil(), string(name))
		if next.Cache.Resources != nil {
			g.Expect(next.Cache.Resources.Limits.Memory().String()).To(Equal("96Mi"), string(name))
		}
	}
}

func TestBuiltinSizing_UnknownIsStandard(t *testing.T) {
	g := NewWithT(t)
	standard := BuiltinSizing(SizingProfileStandard)
	g.Expect(BuiltinSizing("")).To(Equal(standard))
	g.Expect(BuiltinSizing("Large")).To(Equal(standard))
	g.Expect(BuiltinSizing(SizingProfileMinimal)).NotTo(Equal(standard))
}
