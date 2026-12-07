// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/config"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// runPoolConfig runs the PoolConfig step with the contract name resolved.
func runPoolConfig(t *testing.T, cr *novav1alpha1.NovaCompute, objs ...client.Object) (*NovaComputeReconciler, *novaComputePass) {
	t.Helper()
	r := newNovaComputeTestReconciler(nil, objs...)
	pass := &novaComputePass{secretName: testContract}
	_, err := r.reconcileNovaComputeConfig(context.Background(), r.Client, cr, pass)
	NewGomegaWithT(t).Expect(err).NotTo(HaveOccurred())
	return r, pass
}

func TestNovaComputePoolDefaults(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(novaComputePoolDefaults(validNovaCompute())).To(Equal(map[string]map[string]string{
		"DEFAULT":          {"compute_driver": "libvirt.LibvirtDriver", "state_path": "/var/lib/nova"},
		"libvirt":          {"virt_type": "kvm", "connection_uri": "qemu:///system", "live_migration_scheme": "tls", "live_migration_with_native_tls": "true"},
		"os_vif_ovs":       {"ovsdb_connection": "unix:/run/openvswitch/db.sock"},
		"oslo_concurrency": {"lock_path": "/var/lib/nova/tmp"},
		"vnc":              {"server_listen": "$my_ip"},
	}))

	custom := validNovaCompute()
	custom.Spec.Libvirt = novav1alpha1.NovaComputeLibvirtSpec{
		VirtType: "qemu", CPUMode: "custom", CPUModels: []string{"Haswell-noTSX", "Skylake-Client"}, ImagesType: "qcow2",
	}
	g.Expect(novaComputePoolDefaults(custom)["libvirt"]).To(Equal(map[string]string{
		"virt_type": "qemu", "connection_uri": "qemu:///system",
		"cpu_mode": "custom", "cpu_models": "Haswell-noTSX,Skylake-Client", "images_type": "qcow2",
		"live_migration_scheme": "tls", "live_migration_with_native_tls": "true",
	}))

	// The migration transport does not depend on spec.libvirt: an empty block
	// still renders TLS.
	zero := validNovaCompute()
	zero.Spec.Libvirt = novav1alpha1.NovaComputeLibvirtSpec{}
	g.Expect(novaComputePoolDefaults(zero)["libvirt"]).To(And(
		HaveKeyWithValue("live_migration_scheme", "tls"),
		HaveKeyWithValue("live_migration_with_native_tls", "true"),
	))

	hostModel := validNovaCompute()
	hostModel.Spec.Libvirt.CPUMode = "host-model"
	g.Expect(novaComputePoolDefaults(hostModel)["libvirt"]).NotTo(HaveKey("cpu_models"))

	// A CR that bypassed the schema default still renders kvm.
	bare := validNovaCompute()
	bare.Spec.Libvirt.VirtType = ""
	g.Expect(novaComputePoolDefaults(bare)["libvirt"]).To(HaveKeyWithValue("virt_type", "kvm"))
}

// TestNovaComputePoolDefaults_OnlyOwnedOrDefaultKeys pins the registry to the
// renderer: every rendered key is either owned or one of the two defaults the
// registry documents as not owned.
func TestNovaComputePoolDefaults_OnlyOwnedOrDefaultKeys(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validNovaCompute()
	cr.Spec.Libvirt = novav1alpha1.NovaComputeLibvirtSpec{
		VirtType: "kvm", CPUMode: "custom", CPUModels: []string{"Haswell"}, ImagesType: "raw",
	}
	cr.Spec.EndpointCABundleSecretRef = &commonv1.SecretRefSpec{Name: testEndpointCASecret}

	owned := map[string]bool{"DEFAULT/compute_driver": true, "vnc/server_listen": true}
	for _, k := range novav1alpha1.NovaComputeOwnedConfigKeys {
		owned[k.Section+"/"+k.Key] = true
	}
	for section, keys := range novaComputePoolDefaults(cr) {
		for key := range keys {
			g.Expect(owned).To(HaveKey(section+"/"+key), "rendered %s/%s is neither owned nor a documented default", section, key)
		}
	}
}

func TestReconcileNovaComputeConfig_WaitsForTheContract(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validNovaCompute()
	r := newNovaComputeTestReconciler(nil)

	result, err := r.reconcileNovaComputeConfig(context.Background(), r.Client, cr, &novaComputePass{secretName: testContract})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := novaComputeCondition(cr, conditionTypeConfigReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonWaitingForComputeConfig))
	g.Expect(cond.Message).To(ContainSubstring("nova-compute-config not found in namespace openstack on the local cluster"))
	g.Expect(cond.Message).To(ContainSubstring("docs/guides/nova/connect-a-compute-cluster.md"))
}

func TestReconcileNovaComputeConfig_IncompleteContract(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validNovaCompute()
	contract := computeContractSecret("pw")
	delete(contract.Data, transportURLKey)
	contract.Data[passwordKey] = nil
	r := newNovaComputeTestReconciler(nil, contract)

	result, err := r.reconcileNovaComputeConfig(context.Background(), r.Client, cr, &novaComputePass{secretName: testContract})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := novaComputeCondition(cr, conditionTypeConfigReady)
	g.Expect(cond.Reason).To(Equal(conditionReasonComputeConfigIncomplete))
	g.Expect(cond.Message).To(ContainSubstring("lacks transport_url, password"))
}

func TestReconcileNovaComputeConfig_RendersThePool(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validNovaCompute()
	cr.Spec.ExtraConfig = map[string]map[string]string{
		"DEFAULT": {"compute_driver": "fake.FakeDriverWithoutFakeNodes"},
		"libvirt": {"virt_type": "qemu"},
	}
	r, pass := runPoolConfig(t, cr, computeContractSecret("pw"))

	g.Expect(pass.configMapName).To(HavePrefix(testPoolName + "-config-"))
	g.Expect(pass.configHash).To(HaveLen(64))
	cond := novaComputeCondition(cr, conditionTypeConfigReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonConfigRendered))

	cm := &corev1.ConfigMap{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: pass.configMapName}, cm)).To(Succeed())
	g.Expect(cm.Data[poolConfigFile]).To(ContainSubstring("compute_driver = fake.FakeDriverWithoutFakeNodes"))
	g.Expect(cm.Data[poolConfigFile]).To(ContainSubstring("virt_type = qemu"))
	// Overriding a reported [libvirt] key leaves the migration transport alone.
	g.Expect(cm.Data[poolConfigFile]).To(ContainSubstring("live_migration_scheme = tls"))
	g.Expect(cm.Data[poolConfigFile]).To(ContainSubstring("live_migration_with_native_tls = true"))
	g.Expect(cm.Data[poolConfigFile]).NotTo(ContainSubstring("pw"))

	// The override of an owned key is honored and reported.
	health := novaComputeCondition(cr, config.ConditionTypeExtraConfigHealthy)
	g.Expect(health).NotTo(BeNil())
	g.Expect(health.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(health.Message).To(ContainSubstring("virt_type"))
}

// TestReconcileNovaComputeConfig_RendersRaisedRequestBounds pins that a pool
// override of a fragment bound lands in the pool file, which nova-compute reads
// after the fragment, so the pool's value is the one in force.
func TestReconcileNovaComputeConfig_RendersRaisedRequestBounds(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validNovaCompute()
	cr.Spec.ExtraConfig = map[string]map[string]string{
		"neutron":            {"timeout": "120"},
		"placement":          {"timeout": "120"},
		"cinder":             {"timeout": "120"},
		"keystone_authtoken": {"http_connect_timeout": "30"},
	}
	r, pass := runPoolConfig(t, cr, computeContractSecret("pw"))

	cm := &corev1.ConfigMap{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: pass.configMapName}, cm)).To(Succeed())
	poolFile := cm.Data[poolConfigFile]
	g.Expect(sectionOf(t, poolFile, "neutron")).To(ContainSubstring("timeout = 120\n"))
	g.Expect(sectionOf(t, poolFile, "placement")).To(ContainSubstring("timeout = 120\n"))
	g.Expect(sectionOf(t, poolFile, "cinder")).To(ContainSubstring("timeout = 120\n"))
	g.Expect(sectionOf(t, poolFile, "keystone_authtoken")).To(ContainSubstring("http_connect_timeout = 30\n"))
}

// TestReconcileNovaComputeConfig_RendersTLSMigrationWithoutOverrides pins the
// migration transport for a pool without spec.extraConfig: it needs no
// override, and nothing is reported as overridden.
func TestReconcileNovaComputeConfig_RendersTLSMigrationWithoutOverrides(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validNovaCompute()
	cr.Spec.ExtraConfig = nil
	r, pass := runPoolConfig(t, cr, computeContractSecret("pw"))

	cm := &corev1.ConfigMap{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: pass.configMapName}, cm)).To(Succeed())
	g.Expect(cm.Data[poolConfigFile]).To(ContainSubstring("live_migration_scheme = tls"))
	g.Expect(cm.Data[poolConfigFile]).To(ContainSubstring("live_migration_with_native_tls = true"))

	health := novaComputeCondition(cr, config.ConditionTypeExtraConfigHealthy)
	g.Expect(health).NotTo(BeNil())
	g.Expect(health.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(health.Reason).To(Equal(config.ConditionReasonNoOwnedKeysOverridden))
}

func TestReconcileNovaComputeConfig_HashFollowsTheContract(t *testing.T) {
	g := NewGomegaWithT(t)
	_, first := runPoolConfig(t, validNovaCompute(), computeContractSecret("pw-1"))
	_, again := runPoolConfig(t, validNovaCompute(), computeContractSecret("pw-1"))
	_, rotated := runPoolConfig(t, validNovaCompute(), computeContractSecret("pw-2"))

	g.Expect(again.configHash).To(Equal(first.configHash))
	g.Expect(rotated.configHash).NotTo(Equal(first.configHash))
}

// poolCAPath is the bundle's file in the pod of a pool that names one.
const poolCAPath = "/etc/nova/endpoint-ca/ca.crt"

// TestReconcileNovaComputeConfig_RendersTheEndpointCA pins the pool file of a
// pool with a bundle of its own. nova-compute reads it after the contract
// fragment, so these seven options win over the contract's.
func TestReconcileNovaComputeConfig_RendersTheEndpointCA(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := endpointCANovaCompute()
	r, pass := runPoolConfig(t, cr, computeContractSecret("pw"),
		endpointCASecret(map[string][]byte{"ca.crt": testCABundle(t)}))

	cm := &corev1.ConfigMap{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: pass.configMapName}, cm)).To(Succeed())
	poolFile := cm.Data[poolConfigFile]
	for _, section := range []string{"keystone_authtoken", "service_user", "placement", "neutron", "glance", "cinder"} {
		g.Expect(strings.TrimSpace(sectionOf(t, poolFile, section))).To(Equal("cafile = "+poolCAPath), "[%s]", section)
	}
	g.Expect(strings.TrimSpace(sectionOf(t, poolFile, "barbican"))).To(Equal("verify_ssl_path = " + poolCAPath))
	g.Expect(novaComputeCondition(cr, conditionTypeConfigReady).Status).To(Equal(metav1.ConditionTrue))
	g.Expect(novaComputeCondition(cr, config.ConditionTypeExtraConfigHealthy).Status).To(Equal(metav1.ConditionTrue),
		"the operator's own options are no override")

	g.Expect(endpointCALines(novaComputePoolDefaults(validNovaCompute()))).To(BeEmpty(),
		"a pool without the reference keeps the contract's options")
}

// TestReconcileNovaComputeConfig_ExtraConfigCAFileWins covers the override that
// predates the field, with the field and without it: the value is rendered, and
// the key is reported.
func TestReconcileNovaComputeConfig_ExtraConfigCAFileWins(t *testing.T) {
	for name, cr := range map[string]*novav1alpha1.NovaCompute{
		"with the field":    endpointCANovaCompute(),
		"without the field": validNovaCompute(),
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr.Spec.ExtraConfig = map[string]map[string]string{
				"placement": {"cafile": "/etc/nova/compute-config/ca.crt"},
			}
			r, pass := runPoolConfig(t, cr, computeContractSecret("pw"),
				endpointCASecret(map[string][]byte{"ca.crt": testCABundle(t)}))

			cm := &corev1.ConfigMap{}
			g.Expect(r.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: pass.configMapName}, cm)).To(Succeed())
			g.Expect(strings.TrimSpace(sectionOf(t, cm.Data[poolConfigFile], "placement"))).
				To(Equal("cafile = /etc/nova/compute-config/ca.crt"))
			health := novaComputeCondition(cr, config.ConditionTypeExtraConfigHealthy)
			g.Expect(health.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(health.Message).To(ContainSubstring("[placement] cafile"))
		})
	}
}

// TestReconcileNovaComputeConfig_WaitsForTheBundle covers the missing Secret of
// a placed pool: the message names the Secret, the namespace and the cluster.
func TestReconcileNovaComputeConfig_WaitsForTheBundle(t *testing.T) {
	for cluster, ref := range map[string]*commonv1.TargetClusterRefSpec{
		"the local cluster":        nil,
		"target cluster compute-a": {Name: "compute-a"},
	} {
		t.Run(cluster, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := endpointCANovaCompute()
			cr.Spec.TargetClusterRef = ref
			r := newNovaComputeTestReconciler(nil, computeContractSecret("pw"))
			pass := &novaComputePass{secretName: testContract}

			result, err := r.reconcileNovaComputeConfig(context.Background(), r.Client, cr, pass)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(pass.configMapName).To(BeEmpty())
			cond := novaComputeCondition(cr, conditionTypeConfigReady)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("WaitingForEndpointCABundle"))
			g.Expect(cond.Message).To(Equal(
				"endpoint CA bundle Secret nova-endpoint-ca not found in namespace openstack on " + cluster))
		})
	}
}

// TestReconcileNovaComputeConfig_IncompleteBundle covers a Secret that holds no
// certificate under the key the reference names, or under ca.crt.
func TestReconcileNovaComputeConfig_IncompleteBundle(t *testing.T) {
	for _, tc := range []struct {
		name, key, wantKey string
		data               map[string][]byte
	}{
		{name: "key absent", wantKey: "ca.crt", data: map[string][]byte{"tls.crt": []byte("x")}},
		{name: "empty value", wantKey: "ca.crt", data: map[string][]byte{"ca.crt": {}}},
		{name: "no certificate", wantKey: "ca.crt", data: map[string][]byte{"ca.crt": []byte("not a bundle")}},
		{name: "named key absent", key: "bundle.pem", wantKey: "bundle.pem", data: map[string][]byte{"ca.crt": testCABundle(t)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := endpointCANovaCompute()
			cr.Spec.EndpointCABundleSecretRef.Key = tc.key
			r := newNovaComputeTestReconciler(nil, computeContractSecret("pw"), endpointCASecret(tc.data))

			result, err := r.reconcileNovaComputeConfig(context.Background(), r.Client, cr,
				&novaComputePass{secretName: testContract})

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			cond := novaComputeCondition(cr, conditionTypeConfigReady)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal("EndpointCABundleIncomplete"))
			g.Expect(cond.Message).To(Equal(fmt.Sprintf(
				"endpoint CA bundle Secret openstack/nova-endpoint-ca lacks a PEM certificate under key %q", tc.wantKey)))
		})
	}
}

// TestReconcileNovaComputeConfig_BundleReadFailure covers a read that fails for
// another reason than a missing Secret.
func TestReconcileNovaComputeConfig_BundleReadFailure(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := endpointCANovaCompute()
	boom := errors.New("the API server is unavailable")
	c := novaFakeClientBuilder(computeContractSecret("pw")).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption,
		) error {
			if key.Name == testEndpointCASecret {
				return boom
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}).Build()
	r := &NovaComputeReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}

	_, err := r.reconcileNovaComputeConfig(context.Background(), r.Client, cr, &novaComputePass{secretName: testContract})

	g.Expect(err).To(MatchError(boom))
	g.Expect(err.Error()).To(Equal(
		"getting endpoint CA bundle Secret openstack/nova-endpoint-ca: the API server is unavailable"))
	cond := novaComputeCondition(cr, conditionTypeConfigReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
}

// TestReconcileNovaComputeConfig_HashWithoutABundle pins the hash of a pool
// without the reference, so an operator upgrade rolls no pool. The expected
// value is computed here from the documented format, so a change to
// computeConfigHash itself fails this test as well.
func TestReconcileNovaComputeConfig_HashWithoutABundle(t *testing.T) {
	g := NewGomegaWithT(t)
	contract := computeContractSecret("pw")
	_, pass := runPoolConfig(t, validNovaCompute(), contract)

	h := sha256.New()
	for _, key := range slices.Sorted(maps.Keys(contract.Data)) {
		_, _ = fmt.Fprintf(h, "%s=%s\n", key, contract.Data[key])
	}
	g.Expect(pass.configHash).To(Equal(hex.EncodeToString(h.Sum(nil))))
	g.Expect(pass.configHash).To(Equal(computeConfigHash(contract)))
}

// TestReconcileNovaComputeConfig_HashFollowsTheBundle pins the hash of a pool
// with a bundle: stable while nothing changes, and another one once the bundle,
// the contract or the reference does.
func TestReconcileNovaComputeConfig_HashFollowsTheBundle(t *testing.T) {
	g := NewGomegaWithT(t)
	bundle, rotated := testCABundle(t), testCABundle(t)
	hash := func(cr *novav1alpha1.NovaCompute, password string, bundle []byte) string {
		_, pass := runPoolConfig(t, cr, computeContractSecret(password),
			endpointCASecret(map[string][]byte{"ca.crt": bundle}))
		return pass.configHash
	}

	first := hash(endpointCANovaCompute(), "pw", bundle)
	sum := sha256.Sum256([]byte(computeConfigHash(computeContractSecret("pw")) + "\n" + string(bundle)))
	g.Expect(first).To(Equal(hex.EncodeToString(sum[:])))
	g.Expect(hash(endpointCANovaCompute(), "pw", bundle)).To(Equal(first))
	g.Expect(hash(endpointCANovaCompute(), "pw", rotated)).NotTo(Equal(first), "a changed bundle rolls the pods")
	g.Expect(hash(endpointCANovaCompute(), "pw-2", bundle)).NotTo(Equal(first), "the contract still does")
	g.Expect(hash(validNovaCompute(), "pw", bundle)).NotTo(Equal(first))
}

// TestReconcileNovaComputeConfig_PrunesTheHistory pins the retention: the
// mounted ConfigMap plus the three newest before it.
func TestReconcileNovaComputeConfig_PrunesTheHistory(t *testing.T) {
	g := NewGomegaWithT(t)
	r := newNovaComputeTestReconciler(nil, computeContractSecret("pw"))
	ctx := context.Background()
	for i := range 5 {
		cr := validNovaCompute()
		cr.Spec.ExtraConfig = map[string]map[string]string{"DEFAULT": {"debug": fmt.Sprint(i)}}
		_, err := r.reconcileNovaComputeConfig(ctx, r.Client, cr, &novaComputePass{secretName: testContract})
		g.Expect(err).NotTo(HaveOccurred())
	}

	var list corev1.ConfigMapList
	g.Expect(r.List(ctx, &list, client.InNamespace(testNamespace))).To(Succeed())
	g.Expect(list.Items).To(HaveLen(defaultConfigMapRetainCount + 1))
}

// TestReconcileNovaComputeConfig_KeepsTheRevisionALivePodMounts covers a pool
// whose pods are replaced only when their node is drained (the OnDelete
// strategy): a pod started on an old revision keeps mounting it, and mounts it
// again when restarted in place, so the prune keeps it however many revisions
// followed.
func TestReconcileNovaComputeConfig_KeepsTheRevisionALivePodMounts(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cr := validNovaCompute()
	r, pass := runPoolConfig(t, cr, computeContractSecret("pw"))
	current := &corev1.ConfigMap{}
	g.Expect(r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: pass.configMapName}, current)).To(Succeed())
	stale := func(i int) string { return fmt.Sprintf("%s-config-stale%d", cr.Name, i) }
	for i := range 5 { // five older revisions, the oldest first
		g.Expect(r.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: stale(i), Namespace: testNamespace, Labels: current.Labels, OwnerReferences: current.OwnerReferences,
			CreationTimestamp: metav1.NewTime(time.Unix(int64(i+1), 0)),
		}})).To(Succeed())
	}
	g.Expect(r.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "nova-compute-old", Namespace: testNamespace, Labels: novaComputeSelectorLabels(cr)},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: novaComputeComponent, Image: "nova"}},
			Volumes: []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: stale(0)}},
			}}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	})).To(Succeed())

	_, err := r.reconcileNovaComputeConfig(ctx, r.Client, cr, &novaComputePass{secretName: testContract})

	g.Expect(err).NotTo(HaveOccurred())
	var list corev1.ConfigMapList
	g.Expect(r.List(ctx, &list, client.InNamespace(testNamespace))).To(Succeed())
	g.Expect(list.Items).To(ConsistOf(HaveField("Name", pass.configMapName), HaveField("Name", stale(0)),
		HaveField("Name", stale(2)), HaveField("Name", stale(3)), HaveField("Name", stale(4))))
}
