// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const (
	connInstance  = "keystone"
	connNamespace = resolveNS
	connTLSMount  = "/etc/keystone/db-tls/"
)

func connScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	_ = mariadbv1alpha1.AddToScheme(s)
	return s
}

func connOwner() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "keystone-owner", Namespace: connNamespace, UID: "conn-uid"}}
}

func upstreamSecret(data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-db", Namespace: connNamespace},
		Data:       data,
	}
}

func staticDBSpec() *commonv1.DatabaseSpec {
	return &commonv1.DatabaseSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: "mariadb"},
		Database:   "keystone",
		SecretRef:  commonv1.SecretRefSpec{Name: "keystone-db"},
	}
}

func connParams(c client.Client, s *runtime.Scheme, owner client.Object, spec *commonv1.DatabaseSpec, conds *[]metav1.Condition) ConnectionSecretFlowParams {
	return ConnectionSecretFlowParams{
		Client:        c,
		Scheme:        s,
		Owner:         owner,
		InstanceName:  connInstance,
		Namespace:     connNamespace,
		Database:      spec,
		TLSMountPath:  connTLSMount,
		Conditions:    conds,
		Generation:    1,
		ConditionType: "SecretsReady",
		RequeueAfter:  15 * time.Second,
	}
}

// --- helpers ---

func TestConnectionSecretName(t *testing.T) {
	g := NewWithT(t)
	g.Expect(ConnectionSecretName("keystone")).To(Equal("keystone-db-connection"))
}

func TestConnectionEnvVar(t *testing.T) {
	g := NewWithT(t)
	e := ConnectionEnvVar("keystone")
	g.Expect(e.Name).To(Equal(ConnectionEnvVarName))
	g.Expect(e.ValueFrom.SecretKeyRef.Name).To(Equal("keystone-db-connection"))
	g.Expect(e.ValueFrom.SecretKeyRef.Key).To(Equal(ConnectionSecretKey))
}

func TestConnectionEnvVarForSection(t *testing.T) {
	g := NewWithT(t)
	// Placement keeps its database options in [placement_database], so the
	// oslo.config override must be named after that section.
	e := ConnectionEnvVarForSection("placement-sample", "placement_database")
	g.Expect(e.Name).To(Equal("OS_PLACEMENT_DATABASE__CONNECTION"))
	g.Expect(e.ValueFrom.SecretKeyRef.Name).To(Equal("placement-sample-db-connection"))
	g.Expect(e.ValueFrom.SecretKeyRef.Key).To(Equal(ConnectionSecretKey))

	// The legacy helper is exactly the "database"-section specialisation, so
	// existing callers keep their OS_DATABASE__CONNECTION spelling.
	g.Expect(ConnectionEnvVar(connInstance)).To(Equal(ConnectionEnvVarForSection(connInstance, "database")))
}

func TestSocketTimeoutEnvVars(t *testing.T) {
	const value = "connect_timeout=5&read_timeout=10&write_timeout=10"
	databaseVar := corev1.EnvVar{Name: "OS_DATABASE__CONNECTION_PARAMETERS", Value: value}
	apiDatabaseVar := corev1.EnvVar{Name: "OS_API_DATABASE__CONNECTION_PARAMETERS", Value: value}

	tests := []struct {
		name        string
		extraConfig map[string]map[string]string
		sections    []string
		want        []corev1.EnvVar
	}{
		{
			name:     "nil extraConfig and one section yield one variable with the connect timeout",
			sections: []string{"database"},
			want:     []corev1.EnvVar{databaseVar},
		},
		{
			name:     "an empty section list yields an empty slice",
			sections: []string{},
			want:     []corev1.EnvVar{},
		},
		{
			name:     "nil extraConfig yields one plain variable per section in order",
			sections: []string{"database", "api_database"},
			want:     []corev1.EnvVar{databaseVar, apiDatabaseVar},
		},
		{
			name:        "empty extraConfig behaves like nil",
			extraConfig: map[string]map[string]string{},
			sections:    []string{"database", "api_database"},
			want:        []corev1.EnvVar{databaseVar, apiDatabaseVar},
		},
		{
			name: "a user value disables only its own section",
			extraConfig: map[string]map[string]string{
				"database":     {"connection_parameters": "read_timeout=60&write_timeout=60"},
				"api_database": {},
			},
			sections: []string{"database", "api_database"},
			want:     []corev1.EnvVar{apiDatabaseVar},
		},
		{
			name:        "an empty user value disables the section too",
			extraConfig: map[string]map[string]string{"database": {"connection_parameters": ""}},
			sections:    []string{"database"},
			want:        []corev1.EnvVar{},
		},
		{
			// oslo.config lower-cases every group name but DEFAULT, so the
			// rendered [Database] block is the [database] section.
			name:        "a mixed-case section block disables its section too",
			extraConfig: map[string]map[string]string{"Database": {"connection_parameters": "read_timeout=60&write_timeout=60"}},
			sections:    []string{"database", "api_database"},
			want:        []corev1.EnvVar{apiDatabaseVar},
		},
		{
			// str.lower() keeps U+017F, so oslo.config reads this block as the
			// group "databaſe", which oslo.db never consults.
			name:        "a block that only Unicode-folds to the section keeps the variable",
			extraConfig: map[string]map[string]string{"databaſe": {"connection_parameters": "read_timeout=60&write_timeout=60"}},
			sections:    []string{"database"},
			want:        []corev1.EnvVar{databaseVar},
		},
		{
			// oslo.config's iniparser strips the key, so it still sets
			// [database] connection_parameters.
			name:        "a key with trailing whitespace disables its section too",
			extraConfig: map[string]map[string]string{"database": {"connection_parameters ": "read_timeout=60&write_timeout=60"}},
			sections:    []string{"database"},
			want:        []corev1.EnvVar{},
		},
		{
			// Python's str.strip() also drops U+001C-U+001F, so oslo.config
			// reads this key as connection_parameters.
			name:        "a key padded with an information separator disables its section too",
			extraConfig: map[string]map[string]string{"database": {"connection_parameters\x1f": "read_timeout=60&write_timeout=60"}},
			sections:    []string{"database"},
			want:        []corev1.EnvVar{},
		},
		{
			// The iniparser ends the name at the first ':' or '=', so this line
			// sets connection_parameters to "x = read_timeout=60&write_timeout=60".
			name:        "a key with a colon after the option name disables its section too",
			extraConfig: map[string]map[string]string{"database": {"connection_parameters:x": "read_timeout=60&write_timeout=60"}},
			sections:    []string{"database"},
			want:        []corev1.EnvVar{},
		},
		{
			// A rendered line that starts with a space continues the previous
			// value, so oslo.config never sets connection_parameters from it.
			name:        "a key with a leading space keeps the variable",
			extraConfig: map[string]map[string]string{"database": {" connection_parameters": "read_timeout=60&write_timeout=60"}},
			sections:    []string{"database"},
			want:        []corev1.EnvVar{databaseVar},
		},
		{
			name:        "a key with a leading tab keeps the variable",
			extraConfig: map[string]map[string]string{"database": {"\tconnection_parameters": "read_timeout=60&write_timeout=60"}},
			sections:    []string{"database"},
			want:        []corev1.EnvVar{databaseVar},
		},
		{
			name:        "a section block without the key keeps the variable",
			extraConfig: map[string]map[string]string{"database": {"max_pool_size": "10"}},
			sections:    []string{"database"},
			want:        []corev1.EnvVar{databaseVar},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			// Equal on the whole slice pins the order, the names, the literal
			// value and the nil ValueFrom of every entry.
			g.Expect(SocketTimeoutEnvVars(tt.extraConfig, tt.sections...)).To(Equal(tt.want))
		})
	}

	t.Run("no sections yield an empty slice", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(SocketTimeoutEnvVars(nil)).To(HaveLen(0))
	})

	t.Run("the section name is upper-cased like the connection override", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(SocketTimeoutEnvVars(nil, "placement_database")).To(Equal([]corev1.EnvVar{
			{Name: "OS_PLACEMENT_DATABASE__CONNECTION_PARAMETERS", Value: value},
		}))
	})
}

func TestTLSFilePaths(t *testing.T) {
	g := NewWithT(t)
	p := TLSFilePaths("/etc/keystone/db-tls/")
	g.Expect(p.CA).To(Equal("/etc/keystone/db-tls/ca.crt"))
	g.Expect(p.Cert).To(Equal("/etc/keystone/db-tls/tls.crt"))
	g.Expect(p.Key).To(Equal("/etc/keystone/db-tls/tls.key"))
}

// --- waiting gates ---

func TestReconcileConnectionSecret_upstreamMissing(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(owner).Build()

	res, digest, err := ReconcileConnectionSecret(context.Background(), connParams(c, s, owner, staticDBSpec(), &conds))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(digest).To(BeEmpty())
	g.Expect(res.RequeueAfter).To(Equal(15 * time.Second))
	cond := findCond(conds, "SecretsReady")
	g.Expect(cond.Reason).To(Equal(ReasonWaitingForDBCredentials))
	g.Expect(cond.Message).To(ContainSubstring("not found"))
	// No derived Secret was materialised.
	sec := &corev1.Secret{}
	err = c.Get(context.Background(), client.ObjectKey{Name: "keystone-db-connection", Namespace: connNamespace}, sec)
	g.Expect(err).To(HaveOccurred())
}

func TestReconcileConnectionSecret_brownfieldMissingUsername(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	// Brownfield: username must come from the Secret; here only password is set.
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, upstreamSecret(map[string][]byte{"password": []byte("pw")})).
		Build()
	spec := &commonv1.DatabaseSpec{Host: "db.example.com", Database: "keystone", SecretRef: commonv1.SecretRefSpec{Name: "keystone-db"}}

	res, digest, err := ReconcileConnectionSecret(context.Background(), connParams(c, s, owner, spec, &conds))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(digest).To(BeEmpty())
	g.Expect(res.RequeueAfter).To(Equal(15 * time.Second))
	g.Expect(findCond(conds, "SecretsReady").Message).To(ContainSubstring(`missing key "username"`))
}

func TestReconcileConnectionSecret_missingPassword(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	// Static managed mode: username derived from the CR name, but password absent.
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, upstreamSecret(map[string][]byte{})).
		Build()

	_, digest, err := ReconcileConnectionSecret(context.Background(), connParams(c, s, owner, staticDBSpec(), &conds))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(digest).To(BeEmpty())
	g.Expect(findCond(conds, "SecretsReady").Message).To(ContainSubstring(`missing key "password"`))
}

// --- happy path ---

func TestReconcileConnectionSecret_createsStaticSecret(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, upstreamSecret(map[string][]byte{"password": []byte("s3cr3t")})).
		Build()

	res, digest, err := ReconcileConnectionSecret(context.Background(), connParams(c, s, owner, staticDBSpec(), &conds))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(digest).NotTo(BeEmpty())

	derived := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Name: "keystone-db-connection", Namespace: connNamespace}, derived)).To(Succeed())
	// Exactly one "connection" key, owned by the owner.
	g.Expect(derived.Data).To(HaveLen(1))
	conn := string(derived.Data[ConnectionSecretKey])
	// Static managed mode: username is the CR name; host is the MariaDB Service DNS.
	g.Expect(conn).To(HavePrefix("mysql+pymysql://keystone:s3cr3t@mariadb.openstack.svc:3306/keystone"))
	g.Expect(conn).To(ContainSubstring("charset=utf8"))
	g.Expect(derived.OwnerReferences).To(HaveLen(1))
	g.Expect(derived.OwnerReferences[0].Name).To(Equal("keystone-owner"))
}

// TestReconcileConnectionSecret_remoteCreatesLabelledAndUnowned pins the
// target-cluster path: the derived Secret is stamped with the ownership labels
// and carries no owner reference, because a reference to a CR on another cluster
// names a UID this one cannot resolve.
func TestReconcileConnectionSecret_remoteCreatesLabelledAndUnowned(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	c := multicluster.Remote(fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, upstreamSecret(map[string][]byte{"password": []byte("s3cr3t")})).
		Build())

	_, digest, err := ReconcileConnectionSecret(context.Background(), connParams(c, s, owner, staticDBSpec(), &conds))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(digest).NotTo(BeEmpty())

	derived := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Name: "keystone-db-connection", Namespace: connNamespace}, derived)).To(Succeed())
	g.Expect(derived.Data).To(HaveLen(1))
	g.Expect(derived.Labels).To(Equal(map[string]string{
		multicluster.OwnerKindLabel:      "ConfigMap",
		multicluster.OwnerNameLabel:      "keystone-owner",
		multicluster.OwnerNamespaceLabel: connNamespace,
	}))
	g.Expect(derived.OwnerReferences).To(BeEmpty(), "a remote child must carry no owner reference")
}

func TestReconcileConnectionSecret_dynamicUsesSecretUsername(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	spec := staticDBSpec()
	spec.CredentialsMode = commonv1.CredentialsModeDynamic
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, upstreamSecret(map[string][]byte{"username": []byte("v-kube-abc"), "password": []byte("pw")})).
		Build()

	_, _, err := ReconcileConnectionSecret(context.Background(), connParams(c, s, owner, spec, &conds))
	g.Expect(err).NotTo(HaveOccurred())
	derived := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Name: "keystone-db-connection", Namespace: connNamespace}, derived)).To(Succeed())
	g.Expect(string(derived.Data[ConnectionSecretKey])).To(HavePrefix("mysql+pymysql://v-kube-abc:pw@"))
}

func TestReconcileConnectionSecret_tlsParamsUseLiteralSlash(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	spec := staticDBSpec()
	spec.TLS = &commonv1.DatabaseTLSSpec{
		Mode:                "verify-full",
		CABundleSecretRef:   commonv1.SecretRefSpec{Name: "db-ca"},
		ClientCertSecretRef: commonv1.SecretRefSpec{Name: "db-client"},
	}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, upstreamSecret(map[string][]byte{"password": []byte("pw")})).
		Build()

	_, _, err := ReconcileConnectionSecret(context.Background(), connParams(c, s, owner, spec, &conds))
	g.Expect(err).NotTo(HaveOccurred())
	derived := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Name: "keystone-db-connection", Namespace: connNamespace}, derived)).To(Succeed())
	conn := string(derived.Data[ConnectionSecretKey])
	// The ssl_ca path keeps its literal "/" (not %2F) so alembic's ConfigParser
	// never sees "%" interpolation syntax.
	g.Expect(conn).To(ContainSubstring("ssl_ca=" + connTLSMount + "ca.crt"))
	g.Expect(conn).To(ContainSubstring("ssl_verify_identity=true"))
	g.Expect(conn).NotTo(ContainSubstring("%2F"))
}

// --- drift repair & digest stability ---

func TestReconcileConnectionSecret_repairsDrift(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	// A pre-existing derived Secret with a stale value AND an extra key.
	stale := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-db-connection", Namespace: connNamespace},
		Data:       map[string][]byte{ConnectionSecretKey: []byte("stale"), "extra": []byte("x")},
	}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, stale, upstreamSecret(map[string][]byte{"password": []byte("pw")})).
		Build()

	_, _, err := ReconcileConnectionSecret(context.Background(), connParams(c, s, owner, staticDBSpec(), &conds))
	g.Expect(err).NotTo(HaveOccurred())
	derived := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Name: "keystone-db-connection", Namespace: connNamespace}, derived)).To(Succeed())
	// Data is replaced wholesale: the extra key is gone and the value refreshed.
	g.Expect(derived.Data).To(HaveLen(1))
	g.Expect(string(derived.Data[ConnectionSecretKey])).NotTo(Equal("stale"))
}

func TestReconcileConnectionSecret_digestChangesWithCredentials(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	ctx := context.Background()

	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, upstreamSecret(map[string][]byte{"password": []byte("pw1")})).
		Build()
	_, d1, err := ReconcileConnectionSecret(ctx, connParams(c, s, owner, staticDBSpec(), &conds))
	g.Expect(err).NotTo(HaveOccurred())

	// A second reconcile with the same credentials yields a stable digest.
	_, d1again, err := ReconcileConnectionSecret(ctx, connParams(c, s, owner, staticDBSpec(), &conds))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(d1again).To(Equal(d1))

	// Rotating the password changes the digest so the pods roll.
	rotated := upstreamSecret(map[string][]byte{"password": []byte("pw2")})
	g.Expect(c.Update(ctx, rotated)).To(Succeed())
	_, d2, err := ReconcileConnectionSecret(ctx, connParams(c, s, owner, staticDBSpec(), &conds))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(d2).NotTo(Equal(d1))
}

func findCond(conds []metav1.Condition, t string) *metav1.Condition {
	for i := range conds {
		if conds[i].Type == t {
			return &conds[i]
		}
	}
	return nil
}

// --- database route ---

// connectionValue returns the "connection" value of the derived Secret.
func connectionValue(g Gomega, c client.Client) string {
	derived := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Name: "keystone-db-connection", Namespace: connNamespace}, derived)).To(Succeed())
	return string(derived.Data[ConnectionSecretKey])
}

func TestReconcileConnectionSecret_hostFollowsRoute(t *testing.T) {
	tests := []struct {
		name    string
		objects []client.Object
		want    string
	}{
		{
			name:    "galera connects to the primary Service",
			objects: []client.Object{mariaDB(withGalera(true))},
			want:    "@mariadb-primary.openstack.svc:3306/",
		},
		{
			name:    "a single-writer MaxScale is the host",
			objects: []client.Object{mariaDB(withGalera(true), withMaxScaleRef("")), maxScale(singleWriter())},
			want:    "@mxs.openstack.svc:3306/",
		},
		{
			name:    "a single instance connects to its Service",
			objects: []client.Object{mariaDB()},
			want:    "@mariadb.openstack.svc:3306/",
		},
		{
			name: "a missing MariaDB connects to the Service name",
			want: "@mariadb.openstack.svc:3306/",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			s := connScheme()
			owner := connOwner()
			var conds []metav1.Condition
			c := fake.NewClientBuilder().WithScheme(s).
				WithObjects(append(tc.objects, owner, upstreamSecret(map[string][]byte{"password": []byte("pw")}))...).
				Build()

			rec := record.NewFakeRecorder(10)
			p := connParams(c, s, owner, staticDBSpec(), &conds)
			p.Recorder = rec
			_, digest, err := ReconcileConnectionSecret(context.Background(), p)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(digest).NotTo(BeEmpty())
			g.Expect(connectionValue(g, c)).To(ContainSubstring(tc.want))
			g.Expect(rec.Events).To(BeEmpty(), "a route that bypasses no MaxScale records no event")
		})
	}
}

func TestReconcileConnectionSecret_digestChangesWithRoute(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	ctx := context.Background()
	mdb := mariaDB()
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, mdb, upstreamSecret(map[string][]byte{"password": []byte("pw")})).
		Build()

	_, single, err := ReconcileConnectionSecret(ctx, connParams(c, s, owner, staticDBSpec(), &conds))
	g.Expect(err).NotTo(HaveOccurred())

	// Only the topology changes; the credentials stay the same.
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(mdb), mdb)).To(Succeed())
	mdb.Spec.Galera = &mariadbv1alpha1.Galera{Enabled: true}
	g.Expect(c.Update(ctx, mdb)).To(Succeed())

	_, primary, err := ReconcileConnectionSecret(ctx, connParams(c, s, owner, staticDBSpec(), &conds))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(primary).NotTo(Equal(single), "a new route must roll the pods")
	g.Expect(connectionValue(g, c)).To(ContainSubstring("@mariadb-primary.openstack.svc:3306/"))
}

func TestReconcileConnectionSecret_maxScaleBypassRecordsWarning(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	ctx := context.Background()
	readSplit := service(func(svc *mariadbv1alpha1.MaxScaleService) { svc.Params["max_slave_connections"] = "1" })
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, mariaDB(withGalera(true), withMaxScaleRef("")), maxScale(readSplit),
			upstreamSecret(map[string][]byte{"password": []byte("pw")})).
		Build()

	rec := record.NewFakeRecorder(10)
	p := connParams(c, s, owner, staticDBSpec(), &conds)
	p.Recorder = rec
	const want = "Warning DatabaseMaxScaleBypassed MariaDB openstack/mariadb names MaxScale mxs, " +
		"which the operator does not route through (MaxScaleNotSingleWriter); " +
		"connecting to mariadb-primary.openstack.svc:3306"
	for pass := 1; pass <= 2; pass++ {
		_, _, err := ReconcileConnectionSecret(ctx, p)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(rec.Events).To(HaveLen(1), "pass %d records exactly one event", pass)
		g.Expect(<-rec.Events).To(Equal(want))
	}
	g.Expect(connectionValue(g, c)).To(ContainSubstring("@mariadb-primary.openstack.svc:3306/"))

	// Without a recorder the bypass still connects to the primary Service.
	p.Recorder = nil
	_, digest, err := ReconcileConnectionSecret(ctx, p)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(digest).NotTo(BeEmpty())
}

func TestReconcileConnectionSecret_resolverErrorLeavesSecret(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	ctx := context.Background()
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "keystone-db-connection", Namespace: connNamespace},
		Data:       map[string][]byte{ConnectionSecretKey: []byte("mysql+pymysql://keystone:old@mariadb.openstack.svc:3306/keystone")},
	}
	counter := &getCounter{fail: map[string]error{"MariaDB": apierrors.NewServiceUnavailable("etcd leader lost")}}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, existing, upstreamSecret(map[string][]byte{"password": []byte("pw")})).
		WithInterceptorFuncs(counter.funcs()).
		Build()
	before := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(existing), before)).To(Succeed())

	res, digest, err := ReconcileConnectionSecret(ctx, connParams(c, s, owner, staticDBSpec(), &conds))
	g.Expect(err).To(MatchError(ContainSubstring("resolving database endpoint")))
	g.Expect(err).To(MatchError(ContainSubstring("getting MariaDB openstack/mariadb")))
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(digest).To(BeEmpty())

	after := &corev1.Secret{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(existing), after)).To(Succeed())
	g.Expect(after.Data).To(Equal(before.Data))
	g.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
}

func TestReconcileConnectionSecret_brownfieldDSNUnchanged(t *testing.T) {
	g := NewWithT(t)
	s := connScheme()
	owner := connOwner()
	var conds []metav1.Condition
	spec := &commonv1.DatabaseSpec{
		Host:      "db.example.com",
		Port:      3307,
		Database:  "keystone",
		SecretRef: commonv1.SecretRefSpec{Name: "keystone-db"},
	}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(owner, upstreamSecret(map[string][]byte{"username": []byte("u"), "password": []byte("pw")})).
		Build()

	_, _, err := ReconcileConnectionSecret(context.Background(), connParams(c, s, owner, spec, &conds))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(connectionValue(g, c)).To(Equal("mysql+pymysql://u:pw@db.example.com:3307/keystone?charset=utf8"))
}
