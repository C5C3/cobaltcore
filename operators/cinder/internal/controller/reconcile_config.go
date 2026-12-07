// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/config"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/keystoneauth"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	"github.com/c5c3/cobaltcore/internal/common/policy"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

// cinderConfigDir is the in-pod directory the rendered config ConfigMap is
// mounted at (oslo.config --config-dir). The migration Jobs
// (reconcile_database.go) and the API, scheduler, volume and backup workloads
// mount the same path, so the policy and logging file references below stay in
// lockstep with the files beside them.
const cinderConfigDir = "/etc/cinder/cinder.conf.d"

// cinderBackendsConfigDir is the in-pod directory each cinder-volume mounts its
// backend projection at. The nfs_shares_config option rendered per backend
// (reconcile_backends.go) names a file inside it.
const cinderBackendsConfigDir = "/etc/cinder/backends.conf.d"

// configVolumeName is the pod volume the workload steps project the rendered
// config ConfigMap through. reconcileConfig reads it back off the live
// Deployment to recover the last-good artefacts when a rendered section is
// unusable — a naming contract shared with the workload steps.
const configVolumeName = "config"

// The data keys of the rendered config ConfigMap.
//
// The whole ConfigMap is what the migration Jobs mount at cinderConfigDir, so
// every key here is a file oslo.config sees in the config directory. Only the
// *.conf files are parsed as configuration; logging.ini and policy.yaml are
// referenced by the options that consume them. logging.ini carries the .ini
// suffix for exactly that reason: named .conf, oslo would parse the oslo.log
// fileConfig document as service configuration.
const (
	cinderConfDataKey    = "cinder.conf"
	schedulerConfDataKey = "scheduler.conf"
	loggingINIDataKey    = "logging.ini"
	policyYAMLDataKey    = "policy.yaml"
)

// File paths inside cinderConfigDir the rendered options point at.
const (
	// loggingINIPath is the oslo.log fileConfig path [DEFAULT] log_config_append
	// names while spec.logging.format is json.
	loggingINIPath = cinderConfigDir + "/" + loggingINIDataKey
	// policyFilePath is the oslo.policy path [oslo_policy] policy_file names
	// while spec.policyOverrides is set.
	policyFilePath = cinderConfigDir + "/" + policyYAMLDataKey
)

// Paths the cinder image ships its static data files at. Cinder's setup.cfg
// installs etc/cinder/* under <prefix>/etc/cinder, and the image puts the
// venv it builds from the cinder lock at /var/lib/openstack
// (images/cinder/image.nix), so the two must stay in lockstep. The oslo
// defaults (/etc/cinder/…) do not exist in the config-free image, which is
// why both options are rendered explicitly.
const (
	// apiPasteConfigPath is the WSGI pipeline definition [DEFAULT]
	// api_paste_config names. It is what puts keystonemiddleware in front of the
	// API.
	apiPasteConfigPath = "/var/lib/openstack/etc/cinder/api-paste.ini"
	// resourceFiltersPath is the query-filter allow-list [DEFAULT]
	// resource_query_filters_file names. Without it the API filters nothing.
	resourceFiltersPath = "/var/lib/openstack/etc/cinder/resource_filters.json"
)

// Writable in-pod paths. Every process runs on a read-only root filesystem, so
// each of these is a volume the workload steps mount.
const (
	// cinderStatePath is [DEFAULT] state_path, the root cinder derives its
	// working directories from.
	cinderStatePath = "/var/lib/cinder"
	// cinderConversionDir is [DEFAULT] image_conversion_dir, the scratch space a
	// create-volume-from-image conversion writes the intermediate image to.
	cinderConversionDir = cinderStatePath + "/conversion"
	// cinderLockPath is [oslo_concurrency] lock_path, the directory the
	// process-local file locks live in.
	cinderLockPath = cinderStatePath + "/tmp"
	// cinderCoordinationURL is [coordination] backend_url. The file driver takes
	// its locks inside the pod rather than across the fleet, which is what the
	// single-writer topology needs: the volume and backup services own their
	// storage through a host identity, and each runs exactly one pod.
	cinderCoordinationURL = "file://" + cinderStatePath + "/coordination"
)

// The RabbitMQ CA bundle mount. [oslo_messaging_rabbit] ssl_ca_file names the
// file, and the workload steps project the bundle Secret at the directory.
const (
	rabbitmqCAMountPath = "/etc/rabbitmq-ca"
	rabbitmqCAFilePath  = rabbitmqCAMountPath + "/ca.crt"
)

// privsepHelperCommand is the command line the two privsep contexts start their
// privileged helper with. It repeats the config directory because the helper is
// a fresh process that loads the same configuration the unprivileged service
// did, and the config-free image ships no /etc/cinder/cinder.conf for it to fall
// back to.
const privsepHelperCommand = "privsep-helper --config-dir " + cinderConfigDir

// dbConnectionPlaceholder is the placeholder URL written to the [database]
// connection key in cinder.conf. The real URL is injected at runtime via the
// OS_DATABASE__CONNECTION env var sourced from the derived
// <cinder.Name>-db-connection Secret (oslo.config OS_<GROUP>__<OPTION>
// override). The placeholder MUST be a syntactically valid pymysql URL so
// oslo.config parses the file cleanly before the env override is applied.
const dbConnectionPlaceholder = "mysql+pymysql://placeholder"

// configArtifacts names the immutable config ConfigMap the config step produced
// (or, when a rendered section is unusable, the one the live Deployment
// currently mounts). The database step consumes configMapName; the workload
// steps mount the named keys.
type configArtifacts struct {
	// configMapName is the content-hashed cinder.conf ConfigMap.
	configMapName string
	// dataKeys are the ConfigMap's data keys, sorted. The workload steps project
	// a subset of them per process, so they need to know which optional files
	// (logging.ini, policy.yaml) this render produced.
	dataKeys []string
}

// reconcileConfig renders cinder.conf and scheduler.conf into an immutable
// ConfigMap (plus logging.ini and policy.yaml when applicable) and returns the
// artefact names for the database and workload steps. Config failures flip
// SecretsReady=False (the Config→SecretsReady mapping the sibling operators use)
// so the aggregate Ready cannot stay stale-True at the new generation.
//
// Every cluster input (the managed cache's server list, the policy ConfigMap)
// is resolved before anything is rendered, so a failed observation never feeds
// a partial render: it writes no ConfigMap, the running pods keep the revision
// they mount, and the next pass retries. The superseded revisions are pruned by
// pruneArtifactHistory once the workloads have rolled onto this one.
//
// A rendered section carrying a control character does NOT re-render: it returns
// the artefacts the live Deployment currently mounts, so the running pods keep
// their last-good config instead of a document with injected INI lines, and
// empty names on first install.
func (r *CinderReconciler) reconcileConfig(ctx context.Context, children client.Client,
	cinder *cinderv1alpha1.Cinder,
) (ctrl.Result, configArtifacts, error) {
	// The extraConfig ownership guard is a pure function of the spec. The
	// ExtraConfigHealthy condition it maintains is informational and deliberately
	// stays out of the Ready aggregation.
	config.RecordExtraConfigHealth(r.Recorder, cinder, &cinder.Status.Conditions, cinder.Generation,
		config.FindOwnedOverrides(cinder.Spec.ExtraConfig, cinderv1alpha1.OwnedConfigKeys))

	managed, err := cache.ManagedServers(ctx, children, cinder.Namespace, &cinder.Spec.Cache)
	if err != nil {
		err = fmt.Errorf("resolving cache servers: %w", err)
		markConfigFailed(cinder, err)
		return ctrl.Result{}, configArtifacts{}, err
	}
	policyYAML, err := policy.BuildPolicyYAML(ctx, children, cinder.Namespace, cinder.Spec.PolicyOverrides)
	if err != nil {
		markConfigFailed(cinder, err)
		return ctrl.Result{}, configArtifacts{}, fmt.Errorf("building policy: %w", err)
	}

	data, err := renderCinderConfig(cinder, cache.ResolveServers(&cinder.Spec.Cache, managed), policyYAML)
	if err != nil {
		markConfigFailed(cinder, err)
		return r.lastGoodArtifacts(ctx, children, cinder)
	}

	configMapName, err := config.CreateImmutableConfigMap(ctx, children, r.Scheme, cinder,
		configBaseName(cinder), cinder.Namespace, data)
	if err != nil {
		markConfigFailed(cinder, err)
		return ctrl.Result{}, configArtifacts{}, fmt.Errorf("creating config ConfigMap: %w", err)
	}

	return ctrl.Result{}, configArtifacts{
		configMapName: configMapName,
		dataKeys:      slices.Sorted(maps.Keys(data)),
	}, nil
}

// configBaseName is the base name the content-hashed config ConfigMaps of one
// Cinder share.
func configBaseName(cinder *cinderv1alpha1.Cinder) string {
	return cinder.Name + "-config"
}

// renderCinderConfig renders the payload of the immutable config ConfigMap from
// the CR and the inputs reconcileConfig resolved, and nothing else. extraConfig
// overrides the operator defaults (the true escape hatch; the ownership guard
// reports what it took over), and a non-empty policyYAML wires
// [oslo_policy] policy_file at the file it ships beside.
//
// It is the last line of defense behind the validating webhook: a newline in an
// option name or value injects further INI lines into the rendered section, and
// the webhook never sees a CR written past admission. The merged sections are
// checked in name order so the reported one is the same on every pass, and a
// finding returns an error instead of a payload.
func renderCinderConfig(cinder *cinderv1alpha1.Cinder, cacheServers, policyYAML string) (map[string]string, error) {
	var policyPath string
	if policyYAML != "" {
		policyPath = policyFilePath
	}
	merged := config.InjectOsloPolicyConfig(
		config.MergeDefaults(cinder.Spec.ExtraConfig, operatorDefaults(cinder, cacheServers)), policyPath)
	for _, section := range slices.Sorted(maps.Keys(merged)) {
		if err := config.CheckNoControlChars(section, merged[section]); err != nil {
			return nil, err
		}
	}

	data := map[string]string{
		cinderConfDataKey: config.RenderINI(merged),
		// The scheduler overlay. Every scheduler pod registers under one identity
		// however many replicas run: schedulers are peers that hold no state, so a
		// per-pod identity would only fill the service registry with entries no
		// volume is keyed by.
		schedulerConfDataKey: "[DEFAULT]\nhost = " + cinder.Name + "-scheduler\n",
	}
	if logging := commonv1.EffectiveLogging(cinder.Spec.Logging); logging.Format == "json" {
		data[loggingINIDataKey] = config.RenderLoggingConf(logging.Level)
	}
	if policyYAML != "" {
		data[policyYAMLDataKey] = policyYAML
	}
	return data, nil
}

// pruneArtifactHistory deletes the superseded revisions of the content-hashed
// artefacts this pass rendered: the config ConfigMaps, and the projection
// Secrets of every projected volume backend and of the projected backup target.
// Each base name keeps its current revision plus defaultConfigMapRetainCount
// historical ones for a rollback.
//
// It runs only after a converged pass, and returns without deleting anything
// while any Deployment of this Cinder has not finished rolling onto its current
// pod template: the pods of the previous ReplicaSet still mount the revisions
// it names, and a restart of one of them would find its volume gone. Jobs have
// no rollout to wait for, so a revision a Job still reads — a migration or a
// service-remove run, or a purge run started from an older CronJob template — is
// kept until that Job is gone.
func (r *CinderReconciler) pruneArtifactHistory(ctx context.Context, children client.Client,
	cinder *cinderv1alpha1.Cinder, state *pipelineState,
) error {
	if state.art.configMapName == "" {
		return nil
	}
	var deployments appsv1.DeploymentList
	if err := children.List(ctx, &deployments, client.InNamespace(cinder.Namespace),
		client.MatchingLabels(commonLabels(cinder))); err != nil {
		return fmt.Errorf("checking the rollouts before pruning: %w", err)
	}
	for i := range deployments.Items {
		if !deployment.RolledOut(&deployments.Items[i]) {
			return nil
		}
	}

	// The migration Jobs carry no label this Cinder could select them by, so every
	// Job in the namespace pins what it reads; the pruner still only selects
	// candidates by owner and base name. One observation serves every prune below.
	jobs := config.NewInUseLookup(config.JobReferences(children, cinder.Namespace))
	if err := config.PruneImmutableConfigMaps(ctx, children, r.Scheme, cinder, config.PruneOptions{
		BaseName:    configBaseName(cinder),
		Namespace:   cinder.Namespace,
		CurrentName: state.art.configMapName,
		InUse:       jobs.ConfigMaps,
		Retain:      defaultConfigMapRetainCount,
	}); err != nil {
		return fmt.Errorf("pruning config ConfigMaps: %w", err)
	}

	for _, backend := range state.backends {
		if err := config.PruneImmutableSecrets(ctx, children, r.Scheme, cinder, config.PruneOptions{
			BaseName:    backendSecretBaseName(cinder, backend.name),
			Namespace:   cinder.Namespace,
			CurrentName: backend.secretName,
			InUse:       jobs.Secrets,
			Retain:      defaultConfigMapRetainCount,
		}); err != nil {
			return fmt.Errorf("pruning backend Secrets for %q: %w", backend.name, err)
		}
	}
	if backup := state.backup; backup != nil {
		if err := config.PruneImmutableSecrets(ctx, children, r.Scheme, cinder, config.PruneOptions{
			BaseName:    backupSecretBaseName(cinder, backup.name),
			Namespace:   cinder.Namespace,
			CurrentName: backup.secretName,
			InUse:       jobs.Secrets,
			Retain:      defaultConfigMapRetainCount,
		}); err != nil {
			return fmt.Errorf("pruning backup Secrets for %q: %w", backup.name, err)
		}
	}
	return nil
}

// operatorDefaults builds the operator-owned cinder.conf sections from the CRD
// spec: the static [DEFAULT]/[database]/[oslo_*] scaffolding plus the Keystone,
// key-manager, image-service and logging conditionals. It is a pure function of
// the spec and cacheServers, the list cache.ResolveServers returned (no cluster
// access), so the registry drift-guard test can call it directly to assert the
// rendered defaults stay in lockstep with cinderv1alpha1.OwnedConfigKeys.
//
// [DEFAULT] enabled_backends is deliberately absent. Each cinder-volume serves
// exactly one backend and gets a per-backend overlay naming it
// (reconcile_backends.go), so the key never belongs in the document the API and
// the scheduler read.
func operatorDefaults(cinder *cinderv1alpha1.Cinder, cacheServers string) map[string]map[string]string {
	logging := commonv1.EffectiveLogging(cinder.Spec.Logging)

	// The WSGI pipeline api-paste.ini serves the API through. keystone is the
	// only one of them that runs keystonemiddleware, so a Cinder deployed without
	// the Keystone integration says so in the file rather than naming a pipeline
	// whose middleware has no credentials to authenticate with.
	authStrategy := "noauth"
	if cinder.Spec.KeystoneEndpoint != "" {
		authStrategy = "keystone"
	}

	defaults := map[string]map[string]string{
		"DEFAULT": {
			"auth_strategy":               authStrategy,
			"api_paste_config":            apiPasteConfigPath,
			"resource_query_filters_file": resourceFiltersPath,
			"state_path":                  cinderStatePath,
			"image_conversion_dir":        cinderConversionDir,
			// The identity half the operator owns. cinder appends "@<backend>" to
			// it per volume service, and the volumes a backend owns are keyed by the
			// result, so it is derived from the CR name and never from a pod.
			"host": cinder.Name,
			// Route oslo.log records to stderr so kubectl logs surfaces them.
			"use_stderr": "true",
			// oslo.log gates several extra-verbose code paths on the debug flag
			// specifically, independent of the root logger level. Debug is a
			// nil-preserving *bool: nil renders as the default (false).
			"debug": fmt.Sprintf("%t", logging.Debug != nil && *logging.Debug),
			// The bound of every request of cinder's Glance session. cinder builds
			// that session from this key (cinder/image/glance.py), on the noauth
			// path too, and never reads the registered [glance] timeout, so the
			// key renders whether or not the Keystone sections do.
			"glance_request_timeout": strconv.Itoa(keystoneauth.ClientTimeoutSeconds),
		},
		"database": {
			// The real URL is materialized by reconcileDBConnectionSecret into a
			// derived Secret and injected at runtime via OS_DATABASE__CONNECTION.
			"connection": dbConnectionPlaceholder,
		},
		"oslo_messaging_rabbit": messaging.RabbitSection(cinder.Spec.Messaging.TLS, rabbitmqCAFilePath),
		// Volume lifecycle notifications are not consumed by anything this
		// deployment runs, so they are dropped at the source rather than published
		// into a queue nothing drains.
		"oslo_messaging_notifications": {"driver": "noop"},
		"oslo_concurrency":             {"lock_path": cinderLockPath},
		"coordination":                 {"backend_url": cinderCoordinationURL},
		// The two privsep contexts the volume and backup services run privileged
		// operations through. capabilities is rendered empty on purpose: the pod's
		// security context grants none, so the helper keeps none, and rendering the
		// key rather than omitting it is what makes it the operator's to own.
		"cinder_sys_admin": {"helper_command": privsepHelperCommand, "capabilities": ""},
		"privsep_osbrick":  {"helper_command": privsepHelperCommand, "capabilities": ""},
	}

	// The image service create-volume-from-image reads through. Omitted when
	// unset, so a Cinder with Keystone resolves Glance from the catalog instead.
	if cinder.Spec.GlanceEndpoint != "" {
		defaults["DEFAULT"]["glance_api_servers"] = cinder.Spec.GlanceEndpoint
	}
	// The project and user the image-volume cache owns its volumes as, so a
	// cached volume belongs to the deployment rather than to whichever tenant's
	// request populated the cache.
	if tenant := cinder.Spec.InternalTenant; tenant != nil {
		defaults["DEFAULT"]["cinder_internal_tenant_project_id"] = tenant.ProjectID
		defaults["DEFAULT"]["cinder_internal_tenant_user_id"] = tenant.UserID
	}
	// PerLoggerLevels render into oslo.log's default_log_levels CSV; empty omits
	// the key so oslo.log keeps its compiled-in defaults.
	if levels := config.RenderSortedPairs(logging.PerLoggerLevels, "="); levels != "" {
		defaults["DEFAULT"]["default_log_levels"] = levels
	}
	// format=json ships a logging.ini and points oslo.log at it via
	// log_config_append.
	if logging.Format == "json" {
		defaults["DEFAULT"]["log_config_append"] = loggingINIPath
	}

	if serviceUser := keystoneServiceUser(cinder); serviceUser != nil {
		params := keystoneauth.SectionParams{
			AuthURL:            cinder.Spec.KeystoneEndpoint,
			WWWAuthenticateURI: cinder.Spec.EffectiveKeystonePublicEndpoint(),
			Username:           serviceUser.Username,
			ProjectName:        serviceUser.ProjectName,
			UserDomainName:     serviceUser.UserDomainName,
			ProjectDomainName:  serviceUser.ProjectDomainName,
			RegionName:         cinder.Spec.Region,
			MemcachedServers:   cacheServers,
		}
		defaults["keystone_authtoken"] = keystoneauth.Section(params)
		// The same account, sending a token of cinder's own alongside the user's,
		// so a long-running call to Glance or Barbican outlives the user token.
		defaults["service_user"] = keystoneauth.ServiceUserSection(params)
		// The same account once more, for the calls cinder-volume makes to Nova
		// on its own behalf rather than the user's: the assisted snapshot an
		// online snapshot of an attached volume goes through (remotefs drivers),
		// which cinder builds with privileged_user=True and therefore from this
		// section's auth_type (cinder/compute/nova.py). Without it cinder falls
		// back to the token of the request it is serving, rebuilt from an RPC
		// context that no longer carries the project domain, and Keystone
		// answers 400 "Expecting to find domain in project". The internal
		// interface is the catalog entry a colocated control plane can reach,
		// as the sibling operators pin for their own client sections.
		defaults["nova"] = novaSection(params)
	}

	// castellan reaches Barbican with the Keystone credentials above, so the
	// block carries the endpoint alone. The nil-Barbican case belongs to a CR
	// that bypassed the union rule: nothing is rendered, and an encrypted volume
	// type fails at use rather than the operator failing at render.
	if km := cinder.Spec.KeyManager; km != nil && km.Barbican != nil {
		defaults["key_manager"] = map[string]string{"backend": "barbican"}
		defaults["barbican"] = map[string]string{
			"barbican_endpoint": km.Barbican.Endpoint,
			// The endpoint is configured explicitly, so the catalog lookup the type
			// selects never runs; pinning it keeps castellan off the public entry
			// if it ever does.
			"barbican_endpoint_type": "internal",
			"auth_endpoint":          cinder.Spec.KeystoneEndpoint,
			// castellan registers the session options for [barbican] but hands
			// timeout to its session only with the castellan patch the image
			// build applies (nix/lib/python-env.nix).
			"timeout": strconv.Itoa(keystoneauth.ClientTimeoutSeconds),
		}
	}

	return defaults
}

// novaSection renders [nova], the credentials cinder-volume calls Nova with on
// its own behalf, resolved from the Keystone catalog on the internal interface.
// The password stays out of the map: it arrives through the OS_NOVA__PASSWORD
// override cinderWorkloadEnv injects, like the two identity sections' passwords.
func novaSection(params keystoneauth.SectionParams) map[string]string {
	section := keystoneauth.ClientSection(params)
	section["interface"] = "internal"
	return section
}

// keystoneServiceUser returns the service account the Keystone sections render
// from, or nil when this Cinder configures no Keystone integration. The CEL
// pairing rule on CinderSpec keeps spec.keystoneEndpoint and spec.serviceUser
// together, so the two-field check only splits for a CR written past admission;
// such a CR still renders auth_strategy = keystone and fails at startup for want
// of credentials, rather than crashing the reconcile. The account carries the
// defaults the webhook applies (CinderSpec.EffectiveServiceUser), so a CR
// written past admission renders the same identity an admitted one does.
func keystoneServiceUser(cinder *cinderv1alpha1.Cinder) *cinderv1alpha1.ServiceUserSpec {
	if cinder.Spec.KeystoneEndpoint == "" {
		return nil
	}
	return cinder.Spec.EffectiveServiceUser()
}

// lastGoodArtifacts returns the config ConfigMap the running Cinder API
// Deployment currently mounts, so an unusable render keeps the last-good config
// instead of replacing it. The data keys come from the volume's Items, which is
// how the workload step projects the per-process file subset. On first install
// (no Deployment yet) it returns empty artefacts.
func (r *CinderReconciler) lastGoodArtifacts(ctx context.Context, children client.Client,
	cinder *cinderv1alpha1.Cinder,
) (ctrl.Result, configArtifacts, error) {
	var deploy appsv1.Deployment
	key := client.ObjectKey{Namespace: cinder.Namespace, Name: cinder.Name}
	if err := children.Get(ctx, key, &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, configArtifacts{}, nil
		}
		return ctrl.Result{}, configArtifacts{}, fmt.Errorf("fetching Deployment %s for last-good config: %w", key, err)
	}

	var art configArtifacts
	for _, volume := range deploy.Spec.Template.Spec.Volumes {
		if volume.Name != configVolumeName || volume.ConfigMap == nil {
			continue
		}
		art.configMapName = volume.ConfigMap.Name
		for _, item := range volume.ConfigMap.Items {
			art.dataKeys = append(art.dataKeys, item.Key)
		}
		slices.Sort(art.dataKeys)
		break
	}
	return ctrl.Result{}, art, nil
}
