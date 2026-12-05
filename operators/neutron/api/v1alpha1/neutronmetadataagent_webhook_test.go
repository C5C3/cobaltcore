// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"context"
	"strings"
	"testing"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// validNeutronMetadataAgent returns a minimal NeutronMetadataAgent CR that
// passes every validation rule: the image it runs and the chassis it attaches
// to. Tests mutate single fields to exercise individual rules.
func validNeutronMetadataAgent() *NeutronMetadataAgent {
	return &NeutronMetadataAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "test-agent", Namespace: "openstack"},
		Spec: NeutronMetadataAgentSpec{
			OpenStackRelease: "2026.1",
			Image: commonv1.ImageSpec{
				Repository: "ghcr.io/c5c3/neutron",
				Tag:        "2026.1",
			},
			ChassisRef: OVNChassisRef{Name: "chassis"},
		},
	}
}

// --- Defaulting webhook ---

// The Nova metadata leaves are filled only when the block that carries them is
// present: a nil spec.novaMetadata stays nil, because the agent then renders
// none of the keys and the oslo defaults apply.
func TestNeutronMetadataAgentDefault_NovaMetadata(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &NeutronMetadataAgentWebhook{}

	absent := validNeutronMetadataAgent()
	g.Expect(w.Default(context.Background(), absent)).To(gomega.Succeed())
	g.Expect(absent.Spec.NovaMetadata).To(gomega.BeNil())

	present := validNeutronMetadataAgent()
	present.Spec.NovaMetadata = &NovaMetadataSpec{
		Host:            "nova-metadata.openstack.svc.cluster.local",
		SharedSecretRef: &commonv1.SecretRefSpec{Name: "metadata-proxy-secret"},
	}
	g.Expect(w.Default(context.Background(), present)).To(gomega.Succeed())
	g.Expect(present.Spec.NovaMetadata.Port).To(gomega.Equal(DefaultNovaMetadataPort))
	g.Expect(present.Spec.NovaMetadata.Protocol).To(gomega.Equal(DefaultNovaMetadataProtocol))
	g.Expect(present.Spec.NovaMetadata.SharedSecretRef.Key).To(gomega.Equal("shared_secret"))

	explicit := validNeutronMetadataAgent()
	explicit.Spec.NovaMetadata = &NovaMetadataSpec{
		Port:            18775,
		Protocol:        "https",
		SharedSecretRef: &commonv1.SecretRefSpec{Name: "metadata-proxy-secret", Key: "proxy-secret"},
	}
	g.Expect(w.Default(context.Background(), explicit)).To(gomega.Succeed())
	g.Expect(explicit.Spec.NovaMetadata.Port).To(gomega.Equal(int32(18775)))
	g.Expect(explicit.Spec.NovaMetadata.Protocol).To(gomega.Equal("https"))
	g.Expect(explicit.Spec.NovaMetadata.SharedSecretRef.Key).To(gomega.Equal("proxy-secret"))
	g.Expect(explicit.Spec.NovaMetadata.CABundleSecretRef).To(gomega.BeNil())

	caDefaulted := validNeutronMetadataAgent()
	caDefaulted.Spec.NovaMetadata = &NovaMetadataSpec{
		Protocol:          "https",
		CABundleSecretRef: &commonv1.SecretRefSpec{Name: "nova-metadata-ca"},
	}
	g.Expect(w.Default(context.Background(), caDefaulted)).To(gomega.Succeed())
	g.Expect(caDefaulted.Spec.NovaMetadata.CABundleSecretRef.Key).To(gomega.Equal("ca.crt"))

	caExplicit := validNeutronMetadataAgent()
	caExplicit.Spec.NovaMetadata = &NovaMetadataSpec{
		Protocol:          "https",
		CABundleSecretRef: &commonv1.SecretRefSpec{Name: "nova-metadata-ca", Key: "bundle.pem"},
	}
	g.Expect(w.Default(context.Background(), caExplicit)).To(gomega.Succeed())
	g.Expect(caExplicit.Spec.NovaMetadata.CABundleSecretRef.Key).To(gomega.Equal("bundle.pem"))
}

// spec.logging is materialized so downstream reconciler code dereferences it
// unconditionally.
func TestNeutronMetadataAgentDefault_MaterializesLogging(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &NeutronMetadataAgentWebhook{}

	obj := validNeutronMetadataAgent()
	g.Expect(w.Default(context.Background(), obj)).To(gomega.Succeed())
	g.Expect(obj.Spec.Logging).NotTo(gomega.BeNil())
	g.Expect(obj.Spec.Logging.Format).To(gomega.Equal("text"))
	g.Expect(obj.Spec.Logging.Level).To(gomega.Equal("INFO"))
	g.Expect(obj.Spec.Logging.Debug).To(gomega.HaveValue(gomega.BeFalse()))

	explicit := validNeutronMetadataAgent()
	explicit.Spec.Logging = &LoggingSpec{Format: "json", Level: "DEBUG"}
	g.Expect(w.Default(context.Background(), explicit)).To(gomega.Succeed())
	g.Expect(explicit.Spec.Logging.Format).To(gomega.Equal("json"))
	g.Expect(explicit.Spec.Logging.Level).To(gomega.Equal("DEBUG"))
}

// --- Validating webhook ---

func TestNeutronMetadataAgentValidateCreate_AcceptedShapes(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*NeutronMetadataAgent)
	}{
		{
			name:   "minimal",
			mutate: func(*NeutronMetadataAgent) {},
		},
		{
			name: "every optional block set",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.Messaging = &commonv1.MessagingSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "rabbitmq"},
				}
				o.Spec.NovaMetadata = &NovaMetadataSpec{
					Host:            "nova-metadata.openstack.svc.cluster.local",
					Port:            8775,
					Protocol:        "https",
					SharedSecretRef: &commonv1.SecretRefSpec{Name: "metadata-proxy-secret", Key: "shared_secret"},
				}
				o.Spec.Resources = corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
				}
				o.Spec.Logging = &LoggingSpec{Format: "json", Level: "WARNING"}
				o.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}
				o.Spec.ExtraConfig = map[string]map[string]string{
					"DEFAULT": {"metadata_workers": "2"},
				}
			},
		},
		{
			name: "brownfield messaging",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.Messaging = &commonv1.MessagingSpec{
					SecretRef: &commonv1.SecretRefSpec{Name: "neutron-transport-url", Key: "transport_url"},
				}
			},
		},
		{
			name: "digest-pinned image",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.Image.Tag = ""
				o.Spec.Image.Digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			},
		},
		{
			name: "image with tag and digest",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.Image.Digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			},
		},
		{
			name:   "zero metadataWorkers serves requests in the main process",
			mutate: func(o *NeutronMetadataAgent) { o.Spec.MetadataWorkers = ptr.To(int32(0)) },
		},
		{
			name:   "unset metadataWorkers",
			mutate: func(o *NeutronMetadataAgent) { o.Spec.MetadataWorkers = nil },
		},
		{
			name: "https agent with a CA bundle",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.NovaMetadata = &NovaMetadataSpec{
					Host:              "nova-metadata.example.test",
					Port:              443,
					Protocol:          "https",
					SharedSecretRef:   &commonv1.SecretRefSpec{Name: "metadata-proxy-secret", Key: "shared_secret"},
					CABundleSecretRef: &commonv1.SecretRefSpec{Name: "nova-metadata-ca", Key: "ca.crt"},
				}
			},
		},
		// auth_ca_cert is owned but not Rejected: an extraConfig value is
		// rendered and reported, never refused.
		{
			name: "extraConfig auth_ca_cert is admitted",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.ExtraConfig = map[string]map[string]string{
					"DEFAULT": {"auth_ca_cert": "/etc/ssl/certs/ca-certificates.crt"},
				}
			},
		},
		// root_helper is owned but not Rejected: a custom image may need another
		// helper, so an extraConfig value is rendered and reported.
		{
			name: "extraConfig agent root_helper is admitted",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.ExtraConfig = map[string]map[string]string{
					"agent": {"root_helper": "sudo"},
				}
			},
		},
		{
			name: "extraConfig nova_metadata_insecure is admitted",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.ExtraConfig = map[string]map[string]string{
					"DEFAULT": {"nova_metadata_insecure": "true"},
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &NeutronMetadataAgentWebhook{}

			obj := validNeutronMetadataAgent()
			tc.mutate(obj)
			_, err := w.ValidateCreate(context.Background(), obj)
			g.Expect(err).NotTo(gomega.HaveOccurred())
		})
	}
}

func TestNeutronMetadataAgentValidateCreate_RejectionTable(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(o *NeutronMetadataAgent)
		wantSub string
	}{
		{
			name:    "empty chassisRef name rejected",
			mutate:  func(o *NeutronMetadataAgent) { o.Spec.ChassisRef.Name = "" },
			wantSub: "chassisRef.name must be set",
		},
		{
			name: "chassisRef name with a newline rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.ChassisRef.Name = "chassis\novn_sb_connection = tcp:attacker.example:6642"
			},
			wantSub: "must not contain a newline or carriage return",
		},
		{
			name:    "image with neither tag nor digest rejected",
			mutate:  func(o *NeutronMetadataAgent) { o.Spec.Image.Tag = "" },
			wantSub: "at least one of image.tag or image.digest must be set",
		},
		{
			name:    "image without a repository rejected",
			mutate:  func(o *NeutronMetadataAgent) { o.Spec.Image.Repository = "" },
			wantSub: "spec.image.repository",
		},
		{
			name: "both messaging modes set rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.Messaging = &commonv1.MessagingSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "rabbitmq"},
					SecretRef:  &commonv1.SecretRefSpec{Name: "neutron-transport-url"},
				}
			},
			wantSub: "exactly one of clusterRef or secretRef must be set",
		},
		{
			name:    "neither messaging mode set rejected",
			mutate:  func(o *NeutronMetadataAgent) { o.Spec.Messaging = &commonv1.MessagingSpec{} },
			wantSub: "exactly one of clusterRef or secretRef must be set",
		},
		{
			name:    "zero novaMetadata port rejected",
			mutate:  func(o *NeutronMetadataAgent) { o.Spec.NovaMetadata = &NovaMetadataSpec{Port: 0} },
			wantSub: "port must be between 1 and 65535",
		},
		{
			name:    "out-of-range novaMetadata port rejected",
			mutate:  func(o *NeutronMetadataAgent) { o.Spec.NovaMetadata = &NovaMetadataSpec{Port: 70000} },
			wantSub: "port must be between 1 and 65535",
		},
		{
			name: "unsupported novaMetadata protocol rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.NovaMetadata = &NovaMetadataSpec{Port: 8775, Protocol: "ftp"}
			},
			wantSub: "protocol must be http or https",
		},
		{
			name: "sharedSecretRef without a name rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.NovaMetadata = &NovaMetadataSpec{
					Port:            8775,
					SharedSecretRef: &commonv1.SecretRefSpec{Key: "shared_secret"},
				}
			},
			wantSub: "sharedSecretRef.name must be set",
		},
		{
			name: "caBundleSecretRef with protocol http rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.NovaMetadata = &NovaMetadataSpec{
					Port:              8775,
					Protocol:          "http",
					CABundleSecretRef: &commonv1.SecretRefSpec{Name: "nova-metadata-ca", Key: "ca.crt"},
				}
			},
			wantSub: `spec.novaMetadata.caBundleSecretRef: Invalid value: "nova-metadata-ca": ` +
				"caBundleSecretRef requires protocol https: the agent verifies the Nova metadata API's certificate only over TLS",
		},
		{
			name: "caBundleSecretRef with an empty protocol rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.NovaMetadata = &NovaMetadataSpec{
					Port:              8775,
					CABundleSecretRef: &commonv1.SecretRefSpec{Name: "nova-metadata-ca", Key: "ca.crt"},
				}
			},
			wantSub: `spec.novaMetadata.caBundleSecretRef: Invalid value: "nova-metadata-ca": ` +
				"caBundleSecretRef requires protocol https: the agent verifies the Nova metadata API's certificate only over TLS",
		},
		{
			name: "caBundleSecretRef without a name rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.NovaMetadata = &NovaMetadataSpec{
					Port:              8775,
					Protocol:          "https",
					CABundleSecretRef: &commonv1.SecretRefSpec{Key: "ca.crt"},
				}
			},
			wantSub: "spec.novaMetadata.caBundleSecretRef.name: Required value: " +
				"caBundleSecretRef.name must be set when spec.novaMetadata.caBundleSecretRef is configured",
		},
		{
			name: "novaMetadata host with a newline rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.NovaMetadata = &NovaMetadataSpec{
					Port: 8775,
					Host: "nova.example\nmetadata_proxy_shared_secret = hunter2",
				}
			},
			wantSub: "must not contain a newline or carriage return",
		},
		{
			name: "unknown logging level rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.Logging = &LoggingSpec{Level: "TRACE"}
			},
			wantSub: "spec.logging.level",
		},
		{
			name: "empty targetClusterRef name rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: ""}
			},
			wantSub: "target cluster name must be set",
		},
		// The local OVS database is what ties the agent to the ports on its node.
		// Rendering an override would point it at another node's database, before
		// the ExtraConfigHealthy condition could surface it.
		{
			name: "rejected owned key in extraConfig",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.ExtraConfig = map[string]map[string]string{
					"ovs": {"ovsdb_connection": "tcp:attacker.example:6640"},
				}
			},
			wantSub: "ovsdb_connection is managed via",
		},
		{
			name: "unknown extraConfig option rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.ExtraConfig = map[string]map[string]string{
					"ovs": {"not_an_option": "x"},
				}
			},
			wantSub: "no such option in the neutron 2026.1 option catalog",
		},
		{
			name: "extraConfig value with a newline rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.ExtraConfig = map[string]map[string]string{
					"DEFAULT": {"metadata_workers": "2\nmetadata_proxy_shared_secret = hunter2"},
				}
			},
			wantSub: "extraConfig key and value must not contain a newline or carriage return",
		},
		{
			name:    "negative metadataWorkers rejected",
			mutate:  func(o *NeutronMetadataAgent) { o.Spec.MetadataWorkers = ptr.To(int32(-1)) },
			wantSub: "spec.metadataWorkers: Invalid value: -1: metadataWorkers must be non-negative",
		},
		{
			name: "verticalAutoscaling foreign resource rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.VerticalAutoscaling = &VerticalAutoscalingSpec{
					UpdateMode: "Off",
					MinAllowed: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
				}
			},
			wantSub: `spec.verticalAutoscaling.minAllowed[ephemeral-storage]: Unsupported value: "ephemeral-storage"`,
		},
		{
			name: "verticalAutoscaling minAllowed above maxAllowed rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.VerticalAutoscaling = &VerticalAutoscalingSpec{
					UpdateMode: "Off",
					MinAllowed: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
					MaxAllowed: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				}
			},
			wantSub: `spec.verticalAutoscaling.minAllowed[cpu]: Invalid value: "2": must not exceed maxAllowed`,
		},
		{
			name: "verticalAutoscaling updateMode outside the enum rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Sometimes"}
			},
			wantSub: `spec.verticalAutoscaling.updateMode: Unsupported value: "Sometimes"`,
		},
		{
			name: "verticalAutoscaling minReplicas zero rejected",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Auto", MinReplicas: ptr.To(int32(0))}
			},
			wantSub: "spec.verticalAutoscaling.minReplicas: Invalid value: 0: must be at least 1",
		},
		{
			name:    "openStackRelease below the release floor rejected",
			mutate:  func(o *NeutronMetadataAgent) { o.Spec.OpenStackRelease = "2025.2" },
			wantSub: `spec.openStackRelease: Invalid value: "2025.2": must be 2026.1 or later`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &NeutronMetadataAgentWebhook{}

			obj := validNeutronMetadataAgent()
			tc.mutate(obj)
			_, err := w.ValidateCreate(context.Background(), obj)
			g.Expect(err).To(gomega.HaveOccurred())
			g.Expect(err.Error()).To(gomega.ContainSubstring(tc.wantSub))
		})
	}
}

// TestNeutronMetadataAgentValidate_ReleaseFloor pins the release floor on spec.openStackRelease:
// a create at 2026.1 is admitted, a change to a release below it is rejected,
// and an update that keeps a stored release below it is admitted with one
// warning, so the CR stays editable.
func TestNeutronMetadataAgentValidate_ReleaseFloor(t *testing.T) {
	w := &NeutronMetadataAgentWebhook{}

	t.Run("create at the floor accepted", func(t *testing.T) {
		g := gomega.NewWithT(t)
		obj := validNeutronMetadataAgent()
		obj.Spec.OpenStackRelease = "2026.1"
		_, err := w.ValidateCreate(context.Background(), obj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
	})

	t.Run("update keeping a release below the floor warns", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validNeutronMetadataAgent()
		oldObj.Spec.OpenStackRelease = "2025.2"
		newObj := oldObj.DeepCopy()
		warnings, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(warnings).To(gomega.HaveExactElements(gomega.ContainSubstring("below 2026.1")))
	})

	t.Run("update to a release below the floor rejected", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validNeutronMetadataAgent()
		newObj := oldObj.DeepCopy()
		newObj.Spec.OpenStackRelease = "2025.2"
		_, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).To(gomega.HaveOccurred())
		g.Expect(err.Error()).To(gomega.ContainSubstring("openStackRelease"))
		g.Expect(err.Error()).To(gomega.ContainSubstring("2026.1 or later"))
	})

	t.Run("update between supported releases accepted", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validNeutronMetadataAgent()
		newObj := oldObj.DeepCopy()
		newObj.Spec.OpenStackRelease = "2026.2"
		warnings, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(warnings).NotTo(gomega.ContainElement(gomega.ContainSubstring("below 2026.1")))
	})
}

// metadata.name becomes the app.kubernetes.io/instance label value on every
// child, and the owner-name label value on the children of a placed CR.
// Kubernetes caps a label value at 63 characters, and nothing else in the CRD
// bounds the name.
func TestNeutronMetadataAgentValidateCreate_NameLengthBoundedByLabelValue(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &NeutronMetadataAgentWebhook{}

	atLimit := validNeutronMetadataAgent()
	atLimit.Name = strings.Repeat("a", MaxNeutronMetadataAgentNameLength)
	_, err := w.ValidateCreate(context.Background(), atLimit)
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"a name that still fits a label value must be accepted")

	tooLong := validNeutronMetadataAgent()
	tooLong.Name = strings.Repeat("a", MaxNeutronMetadataAgentNameLength+1)
	_, err = w.ValidateCreate(context.Background(), tooLong)
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("metadata.name")))
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("app.kubernetes.io/instance")))
}

// The bound is create-only, for the reason the sibling kinds document: the name
// is immutable, so on update it could only fire against a grandfathered CR, and
// the validating webhook also sees the finalizer-removal update.
func TestNeutronMetadataAgentValidateUpdate_OverlongNameStaysUpdatable(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &NeutronMetadataAgentWebhook{}

	grandfathered := validNeutronMetadataAgent()
	grandfathered.Name = strings.Repeat("a", MaxNeutronMetadataAgentNameLength+1)
	grandfathered.Finalizers = []string{"neutron.openstack.c5c3.io/finalizer"}

	deleting := grandfathered.DeepCopy()
	deleting.Finalizers = nil

	_, err := w.ValidateUpdate(context.Background(), grandfathered, deleting)
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"an over-long grandfathered CR must stay updatable, or its deletion never completes")
}

// --- Update-only rules ---

// An agent re-pointed at another chassis lands on another set of nodes, whose
// local OVS databases carry none of the ports it was answering for.
func TestNeutronMetadataAgentValidateUpdate_ChassisRefChangeRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &NeutronMetadataAgentWebhook{}

	old := validNeutronMetadataAgent()
	newObj := validNeutronMetadataAgent()
	newObj.Spec.ChassisRef.Name = "other-chassis"

	_, err := w.ValidateUpdate(context.Background(), old, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("chassisRef is immutable"))
}

func TestNeutronMetadataAgentValidateUpdate_TargetClusterRefTransitions(t *testing.T) {
	withRef := func(name string) *NeutronMetadataAgent {
		o := validNeutronMetadataAgent()
		if name != "" {
			o.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: name}
		}
		return o
	}
	tests := []struct {
		name       string
		old, newer *NeutronMetadataAgent
		wantErr    bool
	}{
		{name: "added rejected", old: withRef(""), newer: withRef("edge-1"), wantErr: true},
		{name: "removed rejected", old: withRef("edge-1"), newer: withRef(""), wantErr: true},
		{name: "renamed rejected", old: withRef("edge-1"), newer: withRef("edge-2"), wantErr: true},
		{name: "unchanged accepted", old: withRef("edge-1"), newer: withRef("edge-1"), wantErr: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &NeutronMetadataAgentWebhook{}

			_, err := w.ValidateUpdate(context.Background(), tc.old, tc.newer)
			if !tc.wantErr {
				g.Expect(err).NotTo(gomega.HaveOccurred())
				return
			}
			g.Expect(err).To(gomega.HaveOccurred())
			g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef is immutable"))
		})
	}
}

// The catalog check is re-run on update only when one of its inputs changed, so a
// CR whose extraConfig went stale-invalid against a regenerated catalog stays
// editable through every other field.
func TestNeutronMetadataAgentValidateUpdate_ExtraConfigCatalogGate(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &NeutronMetadataAgentWebhook{}

	stale := validNeutronMetadataAgent()
	stale.Spec.ExtraConfig = map[string]map[string]string{
		"ovs": {"not_an_option": "x"},
	}

	relabelled := stale.DeepCopy()
	relabelled.Labels = map[string]string{"team": "network"}
	_, err := w.ValidateUpdate(context.Background(), stale, relabelled)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	edited := stale.DeepCopy()
	edited.Spec.ExtraConfig = map[string]map[string]string{
		"ovs": {"still_not_an_option": "x"},
	}
	_, err = w.ValidateUpdate(context.Background(), stale, edited)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("no such option in the neutron 2026.1 option catalog"))
}

// TestValidateAgent_BGPBelowFirstRelease pins the release rule of spec.bgp on
// the agent: the Forbidden of the Neutron CR below 2026.2, admitted from 2026.2
// on, and no rule at all without the block.
func TestValidateAgent_BGPBelowFirstRelease(t *testing.T) {
	w := &NeutronMetadataAgentWebhook{}

	t.Run("2026.1 rejected", func(t *testing.T) {
		g := gomega.NewWithT(t)
		obj := validNeutronMetadataAgent()
		obj.Spec.BGP = &NeutronMetadataAgentBGPSpec{}
		_, err := w.ValidateCreate(context.Background(), obj)
		g.Expect(err).To(gomega.HaveOccurred())
		g.Expect(err.Error()).To(gomega.ContainSubstring(
			"spec.bgp: Forbidden: the ovn-bgp service plugin and agent extension exist from OpenStack 2026.2 on; spec.openStackRelease is 2026.1"))
	})

	t.Run("2026.2 accepted", func(t *testing.T) {
		g := gomega.NewWithT(t)
		obj := validNeutronMetadataAgent()
		obj.Spec.OpenStackRelease = "2026.2"
		obj.Spec.Image.Tag = "2026.2"
		obj.Spec.BGP = &NeutronMetadataAgentBGPSpec{}
		_, err := w.ValidateCreate(context.Background(), obj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
	})

	t.Run("update setting the block and the release together accepted", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validNeutronMetadataAgent()
		newObj := oldObj.DeepCopy()
		newObj.Spec.OpenStackRelease = "2026.2"
		newObj.Spec.Image.Tag = "2026.2"
		newObj.Spec.BGP = &NeutronMetadataAgentBGPSpec{}
		_, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
	})
}

// TestValidateAgent_RejectsNBConnectionInExtraConfig pins the four Northbound
// keys the agent renders with spec.bgp as Rejected owned keys: each override is
// refused at admission, with or without the block.
func TestValidateAgent_RejectsNBConnectionInExtraConfig(t *testing.T) {
	for _, tc := range []struct {
		key     string
		wantSub string
	}{
		{key: "ovn_nb_connection", wantSub: "ovn_nb_connection is managed via spec.chassisRef"},
		{key: "ovn_nb_private_key", wantSub: "ovn_nb_private_key is managed via operator-computed"},
		{key: "ovn_nb_certificate", wantSub: "ovn_nb_certificate is managed via operator-computed"},
		{key: "ovn_nb_ca_cert", wantSub: "ovn_nb_ca_cert is managed via operator-computed"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			g := gomega.NewWithT(t)
			obj := validNeutronMetadataAgent()
			obj.Spec.ExtraConfig = map[string]map[string]string{"ovn": {tc.key: "x"}}
			_, err := (&NeutronMetadataAgentWebhook{}).ValidateCreate(context.Background(), obj)
			g.Expect(err).To(gomega.HaveOccurred())
			g.Expect(err.Error()).To(gomega.ContainSubstring(tc.wantSub))
		})
	}
}

// TestValidateAgentUpdate_CarriedNBKeyIsKeptWithAWarning covers an agent the
// option catalog admitted with an [ovn] ovn_nb_* override before the key became
// Rejected: an update that carries the value over unchanged is admitted with a
// warning, so the agent stays updatable down to its finalizer removal, while an
// update that changes the value or sets spec.bgp is refused.
func TestValidateAgentUpdate_CarriedNBKeyIsKeptWithAWarning(t *testing.T) {
	w := &NeutronMetadataAgentWebhook{}
	stored := validNeutronMetadataAgent()
	stored.Spec.ExtraConfig = map[string]map[string]string{"ovn": {"ovn_nb_connection": "ssl:10.0.0.1:6641"}}

	t.Run("carried over unchanged", func(t *testing.T) {
		g := gomega.NewWithT(t)
		updated := stored.DeepCopy()
		updated.Spec.Image.Tag = "2026.1-next"

		warnings, err := w.ValidateUpdate(context.Background(), stored, updated)

		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(warnings).To(gomega.ContainElement(gomega.And(
			gomega.ContainSubstring("spec.extraConfig[ovn][ovn_nb_connection]"),
			gomega.ContainSubstring("the value this object was admitted with is kept"))))
	})

	t.Run("changed", func(t *testing.T) {
		g := gomega.NewWithT(t)
		updated := stored.DeepCopy()
		updated.Spec.ExtraConfig["ovn"]["ovn_nb_connection"] = "ssl:10.0.0.2:6641"

		_, err := w.ValidateUpdate(context.Background(), stored, updated)

		g.Expect(err).To(gomega.HaveOccurred())
		g.Expect(err.Error()).To(gomega.ContainSubstring("ovn_nb_connection is managed via spec.chassisRef"))
	})

	// With spec.bgp the agent renders the key itself and the override would win
	// over the operator's Northbound address.
	t.Run("carried into spec.bgp", func(t *testing.T) {
		g := gomega.NewWithT(t)
		updated := stored.DeepCopy()
		updated.Spec.OpenStackRelease = "2026.2"
		updated.Spec.Image.Tag = "2026.2"
		updated.Spec.BGP = &NeutronMetadataAgentBGPSpec{}

		warnings, err := w.ValidateUpdate(context.Background(), stored, updated)

		g.Expect(err).To(gomega.HaveOccurred())
		g.Expect(err.Error()).To(gomega.ContainSubstring("ovn_nb_connection is managed via spec.chassisRef"))
		g.Expect(warnings).NotTo(gomega.ContainElement(
			gomega.ContainSubstring("the value this object was admitted with is kept")))
	})

	// spec.bgp takes the carry-over from the four Northbound keys only: a
	// Rejected key the agent renders without the block stays carried.
	t.Run("other keys carried into spec.bgp", func(t *testing.T) {
		g := gomega.NewWithT(t)
		other := validNeutronMetadataAgent()
		other.Spec.ExtraConfig = map[string]map[string]string{
			"DEFAULT": {"metadata_proxy_shared_secret": "s3cret"},
			"ovn":     {"ovn_sb_ca_cert": "/etc/ssl/sb-ca.crt"},
		}
		updated := other.DeepCopy()
		updated.Spec.OpenStackRelease = "2026.2"
		updated.Spec.Image.Tag = "2026.2"
		updated.Spec.BGP = &NeutronMetadataAgentBGPSpec{}

		warnings, err := w.ValidateUpdate(context.Background(), other, updated)

		g.Expect(err).NotTo(gomega.HaveOccurred())
		for _, path := range []string{
			"spec.extraConfig[DEFAULT][metadata_proxy_shared_secret]",
			"spec.extraConfig[ovn][ovn_sb_ca_cert]",
		} {
			g.Expect(warnings).To(gomega.ContainElement(gomega.And(
				gomega.ContainSubstring(path),
				gomega.ContainSubstring("the value this object was admitted with is kept"))), path)
		}
	})
}

// TestValidateAgent_ExtensionsOverrideIsAdmitted pins [agent] extensions as a
// Reported owned key: the override is admitted and surfaced through
// ExtraConfigHealthy instead.
func TestValidateAgent_ExtensionsOverrideIsAdmitted(t *testing.T) {
	g := gomega.NewWithT(t)
	obj := validNeutronMetadataAgent()
	obj.Spec.ExtraConfig = map[string]map[string]string{"agent": {"extensions": "metadata"}}
	_, err := (&NeutronMetadataAgentWebhook{}).ValidateCreate(context.Background(), obj)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}
