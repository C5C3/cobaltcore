// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package database

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

const (
	// ConnectionSecretKey is the only Data key in the derived
	// <instance>-db-connection Secret. It mirrors the env override key used at
	// runtime (OS_DATABASE__CONNECTION) to keep the wiring obvious for the
	// deployment reconciler that consumes it.
	ConnectionSecretKey = "connection"

	// ConnectionEnvVarName is the oslo.config env override key for
	// [database].connection. The OS_<GROUP>__<OPTION> form wins over the
	// ConfigMap value at runtime, so service containers read the real DB URL from
	// the derived Secret instead of from the ConfigMap.
	ConnectionEnvVarName = "OS_DATABASE__CONNECTION"

	// ReasonWaitingForDBCredentials is the readiness-condition reason set while
	// the upstream (ESO-synced) credentials Secret or its required keys are
	// missing, so a derived Secret is never materialised with partial
	// credentials.
	ReasonWaitingForDBCredentials = "WaitingForDBCredentials"

	// ReasonDatabaseMaxScaleBypassed is the Warning event reason recorded when
	// the MariaDB names a MaxScale in spec.maxScaleRef that the connection does
	// not go through (see ResolveEndpoint).
	ReasonDatabaseMaxScaleBypassed = "DatabaseMaxScaleBypassed"

	// TLSCAFileName / TLSCertFileName / TLSKeyFileName are the file names the
	// db-tls keypair is projected under in-pod. They are the default keys
	// cert-manager writes into the issued client Secret with default keyEncoding.
	// Both the ssl_ca/ssl_cert/ssl_key DSN parameters (TLSFilePaths) and the
	// workload volume projection reference these constants, so the DSN paths and
	// the mount layout stay in lockstep. If a future task overrides
	// cert-manager's secretTemplate keys, update these constants in lockstep.
	TLSCAFileName   = "ca.crt"
	TLSCertFileName = "tls.crt"
	TLSKeyFileName  = "tls.key"
)

// ConnectionSecretName returns the name of the derived DB-connection Secret for
// the given instance ("<instanceName>-db-connection").
func ConnectionSecretName(instanceName string) string {
	return instanceName + "-db-connection"
}

// ConnectionEnvVar returns the EnvVar that overrides [database].connection by
// sourcing the URL from the derived <instanceName>-db-connection Secret produced
// by ReconcileConnectionSecret. Every pod-spec builder that needs database
// access uses this helper to avoid string duplication. It is the "database"
// specialisation of ConnectionEnvVarForSection.
func ConnectionEnvVar(instanceName string) corev1.EnvVar {
	return ConnectionEnvVarForSection(instanceName, "database")
}

// ConnectionEnvVarForSection returns the EnvVar that overrides
// [<section>].connection for services that keep their database options in a
// section other than [database]. The env name follows oslo.config's
// OS_<GROUP>__<OPTION> override form with the group upper-cased, so section
// "placement_database" yields OS_PLACEMENT_DATABASE__CONNECTION. The URL is
// sourced from the derived <instanceName>-db-connection Secret produced by
// ReconcileConnectionSecret, so the section only selects the override name.
func ConnectionEnvVarForSection(instanceName, section string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: "OS_" + strings.ToUpper(section) + "__CONNECTION",
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: ConnectionSecretName(instanceName),
				},
				Key: ConnectionSecretKey,
			},
		},
	}
}

// socketTimeoutParameters bounds the connection attempt and every socket read
// and write of an API front end's database connections (pymysql
// connect_timeout, read_timeout and write_timeout). A connection attempt fails
// after 5 s with PyMySQL's OperationalError 2003 instead of holding a uWSGI
// thread for PyMySQL's default of 10 s; 5 s still covers two lost SYNs, which
// the kernel sends again after 1 s and 3 s. Only API containers carry it: the
// Jobs never call SocketTimeoutEnvVars.
const socketTimeoutParameters = "connect_timeout=5&read_timeout=10&write_timeout=10"

// connectionParametersOption is the oslo.db option the socket timeouts set.
// The opt-out key and the variable name both derive from it.
const connectionParametersOption = "connection_parameters"

// SocketTimeoutEnvVars returns one OS_<SECTION>__CONNECTION_PARAMETERS
// variable per section, valued socketTimeoutParameters, for every section of
// sections that no extraConfig block gives a connection_parameters key. A nil
// or empty extraConfig yields one variable per section, in the order given; no
// sections yield an empty slice.
//
// oslo.db appends the value to the DSN query string, so a request on a
// connection a database outage killed fails after the timeout instead of
// pinning its worker for the TCP retransmit window. Only API containers carry
// the variable: the per-read cap would cut a long migration or bulk delete,
// and the db-sync Jobs read the same config file as the API. oslo.config reads
// the environment before the config files, so a variable would beat a user's
// extraConfig value; a present key, the empty string included, therefore
// leaves the section to the user.
func SocketTimeoutEnvVars(extraConfig map[string]map[string]string, sections ...string) []corev1.EnvVar {
	env := make([]corev1.EnvVar, 0, len(sections))
	for _, section := range sections {
		if userSetsConnectionParameters(extraConfig, section) {
			continue
		}
		env = append(env, corev1.EnvVar{
			Name:  "OS_" + strings.ToUpper(section) + "__" + strings.ToUpper(connectionParametersOption),
			Value: socketTimeoutParameters,
		})
	}
	return env
}

// userSetsConnectionParameters reports whether any extraConfig block that
// oslo.config reads as section carries connection_parameters. oslo.config
// lower-cases every group name but DEFAULT, so a [Database] block is read as
// [database]. Each key counts by the option name iniOptionName reads from it.
func userSetsConnectionParameters(extraConfig map[string]map[string]string, section string) bool {
	for name, keys := range extraConfig {
		if lowerASCII(name) != lowerASCII(section) {
			continue
		}
		for key := range keys {
			if iniOptionName(key) == connectionParametersOption {
				return true
			}
		}
	}
	return false
}

// iniOptionName returns the option name oslo.config's iniparser reads from the
// rendered "key = value" line of key. A line that starts with a space or a tab
// continues the previous value and names no option. On any other line the name
// ends at the first ':' or '=', and Python's str.strip() drops the whitespace
// around it, U+001C-U+001F included, which unicode.IsSpace keeps.
func iniOptionName(key string) string {
	if strings.HasPrefix(key, " ") || strings.HasPrefix(key, "\t") {
		return ""
	}
	if i := strings.IndexAny(key, ":="); i >= 0 {
		key = key[:i]
	}
	return strings.TrimFunc(key, func(r rune) bool {
		return unicode.IsSpace(r) || ('\x1c' <= r && r <= '\x1f')
	})
}

// lowerASCII maps A-Z to a-z and keeps every other rune. For the section names
// the operators pass it gives the same match as Python's str.lower(), which
// oslo.config applies to group names: the only non-ASCII rune str.lower() maps
// into ASCII is the Kelvin sign U+212A (to k), and none of the names has a k.
// strings.EqualFold also pairs U+017F (ſ) with s, so it would take a
// [databaſe] block, a group of its own for oslo.config, for [database].
func lowerASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// TLSFilePaths returns the in-pod file paths consumed by the ssl_ca/ssl_cert/
// ssl_key DSN parameters when the db-tls Secret is mounted at mountPath.
// Centralising the layout here keeps the DSN assembly and the workload mount
// points in lockstep.
func TLSFilePaths(mountPath string) TLSPaths {
	return TLSPaths{
		CA:   mountPath + TLSCAFileName,
		Cert: mountPath + TLSCertFileName,
		Key:  mountPath + TLSKeyFileName,
	}
}

// ConnectionSecretFlowParams carries everything ReconcileConnectionSecret needs.
// The service-specific parts — the owner CR, the instance naming, the
// DatabaseSpec, the in-pod TLS mount path, and the condition vocabulary — are
// supplied by the caller; the read-assemble-materialise flow is identical across
// operators.
type ConnectionSecretFlowParams struct {
	Client client.Client
	Scheme *runtime.Scheme
	// Recorder receives the DatabaseMaxScaleBypassed Warning; nil records
	// nothing.
	Recorder record.EventRecorder
	// Owner is the CR that owns the derived Secret.
	Owner client.Object
	// InstanceName drives the derived Secret name and the Static-mode username.
	InstanceName string
	// Namespace is the namespace of both the upstream and derived Secrets.
	Namespace string
	// Database is the shared DatabaseSpec (credentials Secret ref, host, TLS).
	Database *commonv1.DatabaseSpec
	// TLSMountPath is the in-pod directory the db-tls keypair is projected under;
	// the ssl_* DSN parameters reference files inside it.
	TLSMountPath string
	// Conditions is the CR's condition slice, mutated in place.
	Conditions *[]metav1.Condition
	// Generation is stamped onto every condition the flow writes.
	Generation int64
	// ConditionType is the readiness condition the flow reports on (for example
	// "SecretsReady").
	ConditionType string
	// RequeueAfter is the polling interval while the upstream credentials are not
	// yet available.
	RequeueAfter time.Duration
}

// ReconcileConnectionSecret derives the database connection URL from the upstream
// credentials Secret and writes it to the derived <instance>-db-connection
// Secret. When the upstream Secret or its required keys are missing it sets the
// readiness condition False with reason WaitingForDBCredentials and requeues; it
// never writes a derived Secret with empty credentials.
//
// The host comes from ResolveEndpoint: a single-writer MaxScale, the
// <name>-primary Service of a Galera or replication MariaDB, or the MariaDB's
// own Service. When the MariaDB names a MaxScale the connection does not go
// through, the flow records a DatabaseMaxScaleBypassed Warning on the owner.
// A resolver error returns before the derived Secret is read or written.
//
// It returns the SHA-256 digest of the assembled DSN so the deployment step can
// roll the Pods when a Dynamic (engine-issued) credential rotates or the
// database route changes, without reading the Secret content itself; the
// digest is empty on the requeue/error paths where no derived Secret was
// materialised.
func ReconcileConnectionSecret(ctx context.Context, p ConnectionSecretFlowParams) (ctrl.Result, string, error) {
	upstreamKey := client.ObjectKey{
		Namespace: p.Namespace,
		Name:      p.Database.SecretRef.Name,
	}

	// waitForCredentials records the readiness condition False /
	// WaitingForDBCredentials and returns the polling requeue with an empty
	// digest, so a derived Secret is never materialised with partial credentials.
	waitForCredentials := func(msg string) (ctrl.Result, string, error) {
		conditions.SetCondition(p.Conditions, metav1.Condition{
			Type:               p.ConditionType,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: p.Generation,
			Reason:             ReasonWaitingForDBCredentials,
			Message:            msg,
		})
		return ctrl.Result{RequeueAfter: p.RequeueAfter}, "", nil
	}

	// Read the upstream credentials Secret exactly once so the username and
	// password are taken from a single, consistent object version. Reading each
	// half with a separate cache Get opens a window in which ESO's atomic Secret
	// update can land between the two reads, splicing one dynamic MySQL user's
	// username onto another user's password and yielding a DSN that can never
	// authenticate.
	secret := &corev1.Secret{}
	if err := p.Client.Get(ctx, upstreamKey, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return waitForCredentials(fmt.Sprintf("Upstream database credentials Secret %s/%s not found",
				upstreamKey.Namespace, upstreamKey.Name))
		}
		return ctrl.Result{}, "", fmt.Errorf("reading database credentials Secret %s/%s: %w",
			upstreamKey.Namespace, upstreamKey.Name, err)
	}

	// In Static managed mode the MariaDB User CR name (= InstanceName) is the
	// MySQL username, so it is not read from the Secret. Brownfield mode and
	// Dynamic managed mode both take "username" from the upstream Secret — the
	// dynamic engine issues an ephemeral username (e.g. v-kube-...) alongside the
	// password, so the username is not derivable from the CR name.
	username, ok := ResolveUsername(p.Database, p.InstanceName, secret.Data)
	if !ok {
		return waitForCredentials(fmt.Sprintf("Upstream database credentials Secret %s/%s missing key %q",
			upstreamKey.Namespace, upstreamKey.Name, "username"))
	}

	pw, ok := secret.Data["password"]
	if !ok {
		return waitForCredentials(fmt.Sprintf("Upstream database credentials Secret %s/%s missing key %q",
			upstreamKey.Namespace, upstreamKey.Name, "password"))
	}
	password := string(pw)

	ep, err := ResolveEndpoint(ctx, p.Client, p.Database, p.Namespace)
	if err != nil {
		return ctrl.Result{}, "", fmt.Errorf("resolving database endpoint: %w", err)
	}
	if ep.BypassReason != "" && p.Recorder != nil {
		p.Recorder.Eventf(p.Owner, corev1.EventTypeWarning, ReasonDatabaseMaxScaleBypassed, "%s; connecting to %s",
			ep.BypassMessage(p.Namespace, p.Database.ClusterRef.Name), ep.HostPort())
	}

	// Build the query parameters via url.Values so the optional ssl_* keys
	// compose cleanly with the always-present charset=utf8. url.Values.Encode()
	// sorts keys lexically, yielding a deterministic, stable DSN across
	// reconciles.
	query := url.Values{}
	query.Set("charset", "utf8")
	if err := AppendTLSParams(p.Database.TLS, TLSFilePaths(p.TLSMountPath), query); err != nil {
		return ctrl.Result{}, "", fmt.Errorf("assembling database TLS DSN parameters: %w", err)
	}
	// BuildDSN assembles the pymysql URL (RFC 3986 userinfo encoding, literal "/"
	// preserved in the ssl_* query values so alembic's ConfigParser never sees
	// "%" interpolation syntax) and returns its rollout digest.
	connStr, digest := BuildDSN(username, password,
		ep.HostPort(), p.Database.Database, query)

	derivedKey := client.ObjectKey{
		Namespace: p.Namespace,
		Name:      ConnectionSecretName(p.InstanceName),
	}
	logResolved := func() {
		log.FromContext(ctx).Info("database endpoint resolved",
			"route", string(ep.Route), "host", ep.HostPort(), "secret", derivedKey.String())
	}

	existing := &corev1.Secret{}
	err = p.Client.Get(ctx, derivedKey, existing)
	if apierrors.IsNotFound(err) {
		derived := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      derivedKey.Name,
				Namespace: derivedKey.Namespace,
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				ConnectionSecretKey: []byte(connStr),
			},
		}
		if err := multicluster.Claim(p.Client, p.Scheme, p.Owner, derived); err != nil {
			return ctrl.Result{}, "", fmt.Errorf("setting owner reference on derived Secret %s/%s: %w",
				derived.Namespace, derived.Name, err)
		}
		if err := p.Client.Create(ctx, derived); err != nil {
			return ctrl.Result{}, "", fmt.Errorf("creating derived Secret %s/%s: %w",
				derived.Namespace, derived.Name, err)
		}
		logResolved()
		return ctrl.Result{}, digest, nil
	}
	if err != nil {
		return ctrl.Result{}, "", fmt.Errorf("getting derived Secret %s/%s: %w",
			derivedKey.Namespace, derivedKey.Name, err)
	}

	// The derived Secret must contain exactly the one "connection" key; replace
	// Data wholesale on any drift (value change OR extra keys present).
	current, ok := existing.Data[ConnectionSecretKey]
	if len(existing.Data) != 1 || !ok || string(current) != connStr {
		existing.Data = map[string][]byte{
			ConnectionSecretKey: []byte(connStr),
		}
		if err := p.Client.Update(ctx, existing); err != nil {
			return ctrl.Result{}, "", fmt.Errorf("updating derived Secret %s/%s: %w",
				existing.Namespace, existing.Name, err)
		}
		logResolved()
	}

	return ctrl.Result{}, digest, nil
}
