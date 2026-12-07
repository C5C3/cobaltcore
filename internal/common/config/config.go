// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/multicluster"
)

// RenderINI renders a map of INI sections into an INI format string.
// Sections are sorted alphabetically for deterministic output.
// Keys within each section are sorted alphabetically.
// Section names must be non-empty; an empty section name produces "[]",
// which is invalid INI. Callers are responsible for ensuring non-empty
// section names before calling this function.
//
// It is the single-valued adapter over RenderINIMulti: every key renders as
// exactly one "key = value" line. Callers needing an oslo MultiStrOpt (a key
// repeated once per value, e.g. [federation] trusted_dashboard) lift their
// merged map with LiftSections and render with RenderINIMulti.
func RenderINI(sections map[string]map[string]string) string {
	return RenderINIMulti(LiftSections(sections))
}

// RenderINIMulti renders a map of INI sections whose values are ordered slices
// into an INI format string, emitting one "key = value" line per slice element
// in slice order. This is the wire form oslo.config's MultiStrOpt consumes: a
// repeated key accumulates into a list, so [federation] trusted_dashboard with
// two origins must appear as two separate lines rather than one joined value.
//
// Sections and keys are sorted alphabetically for deterministic output — the
// rendered config feeds a content-addressed ConfigMap name, so an unstable
// order would churn the name on every reconcile. Values within a key keep
// their slice order, since oslo preserves it and callers may depend on the
// first entry (e.g. a preferred dashboard origin).
//
// A key whose slice is empty is omitted entirely, so an absent option falls
// back to oslo's compiled-in default rather than being overridden with an
// empty value. A section with no rendered keys still emits its header, which
// matches RenderINI's behavior for an empty section map.
func RenderINIMulti(sections map[string]map[string][]string) string {
	if len(sections) == 0 {
		return ""
	}

	sectionNames := make([]string, 0, len(sections))
	for name := range sections {
		sectionNames = append(sectionNames, name)
	}
	sort.Strings(sectionNames)

	var b strings.Builder
	for i, name := range sectionNames {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "[%s]\n", name)

		keys := make([]string, 0, len(sections[name]))
		for k := range sections[name] {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, k := range keys {
			for _, v := range sections[name][k] {
				fmt.Fprintf(&b, "%s = %s\n", k, v)
			}
		}
	}
	return b.String()
}

// LiftSections converts a single-valued section map into the multi-valued
// shape RenderINIMulti consumes, lifting each value to a one-element slice.
// It returns a new map without mutating the input, so callers may set
// multi-valued keys on the result after merging their single-valued defaults
// and user overrides through MergeDefaults.
func LiftSections(sections map[string]map[string]string) map[string]map[string][]string {
	if sections == nil {
		return nil
	}
	out := make(map[string]map[string][]string, len(sections))
	for section, kvs := range sections {
		lifted := make(map[string][]string, len(kvs))
		for k, v := range kvs {
			lifted[k] = []string{v}
		}
		out[section] = lifted
	}
	return out
}

// ControlCharError reports a rendered INI option name or value that carries a
// newline or carriage return. RenderINI writes keys and values verbatim as
// "key = value", so either character injects further INI lines into the
// rendered section. Section is the INI section the offending option belongs to
// and is the only detail the error carries.
type ControlCharError struct{ Section string }

// Error returns "[<Section>] option name or value contains a newline or
// carriage-return character".
func (e *ControlCharError) Error() string {
	return "[" + e.Section + "] option name or value contains a newline or carriage-return character"
}

// IsControlCharError reports whether err wraps a *ControlCharError. A caller
// that added context with fmt.Errorf still recognizes the fault and can skip
// the offending object rather than fail its whole step.
func IsControlCharError(err error) bool {
	var target *ControlCharError
	return stderrors.As(err, &target)
}

// CheckNoControlChars returns a *ControlCharError for section when any key or
// value of options contains a newline or carriage return, and nil otherwise. A
// nil or empty map passes.
//
// Renderers run it as the last line of defense behind the validating webhook.
// The webhook rejects CR-set option names and values up front, but it never
// reads the Secret-sourced values a renderer merges in, and a CR written past
// admission reaches the renderer unvalidated.
func CheckNoControlChars(section string, options map[string]string) error {
	for k, v := range options {
		if strings.ContainsAny(k, "\n\r") || strings.ContainsAny(v, "\n\r") {
			return &ControlCharError{Section: section}
		}
	}
	return nil
}

// MergeDefaults merges user-provided config with operator defaults.
// User values take precedence over defaults. Returns a new map without
// mutating the inputs.
func MergeDefaults(userConfig, defaults map[string]map[string]string) map[string]map[string]string {
	result := make(map[string]map[string]string)

	// Copy all defaults first.
	for section, kvs := range defaults {
		result[section] = make(map[string]string, len(kvs))
		for k, v := range kvs {
			result[section][k] = v
		}
	}

	// Overlay user config (user values win).
	for section, kvs := range userConfig {
		if _, ok := result[section]; !ok {
			result[section] = make(map[string]string, len(kvs))
		}
		for k, v := range kvs {
			result[section][k] = v
		}
	}

	return result
}

// RenderServiceINI applies service defaults over plugin sections, user overrides
// over both, then wires the operator-generated policy file when present.
func RenderServiceINI(defaults, plugins, overrides map[string]map[string]string, policyPath string) string {
	merged := defaults
	if len(plugins) > 0 {
		merged = MergeDefaults(defaults, plugins)
	}
	if len(overrides) > 0 {
		merged = MergeDefaults(overrides, merged)
	}
	return RenderINI(InjectOsloPolicyConfig(merged, policyPath))
}

// RenderSortedPairs joins a map into the comma-separated "key<sep>value" list an
// oslo option consumes — sep is "=" for oslo.log's default_log_levels CSV, ":"
// for an oslo DictOpt. The keys are sorted alphabetically so the rendered config
// — and therefore the immutable ConfigMap content hash — is independent of Go's
// randomized map iteration order; unsorted, a reconcile that changed nothing
// would rotate the ConfigMap and roll the Deployment. An empty map renders "".
func RenderSortedPairs(m map[string]string, sep string) string {
	pairs := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		pairs = append(pairs, k+sep+m[k])
	}
	return strings.Join(pairs, ",")
}

// RenderLoggingConf builds the logging.conf an OpenStack service ships when
// spec.logging.format == "json" and points oslo.log at via log_config_append. It
// wires oslo_log.formatters.JSONFormatter to a stderr StreamHandler so the API
// container emits one JSON record per log line. The six-section shape is the
// minimal file Python's logging.config.fileConfig grammar accepts: three index
// sections ([loggers], [handlers], [formatters]) plus one named subsection per
// declared root logger / handler / formatter.
func RenderLoggingConf(level string) string {
	return strings.Join([]string{
		"[loggers]",
		"keys = root",
		"",
		"[handlers]",
		"keys = stderr",
		"",
		"[formatters]",
		"keys = json",
		"",
		"[logger_root]",
		"level = " + level,
		"handlers = stderr",
		"",
		"[handler_stderr]",
		"class = StreamHandler",
		"args = (sys.stderr,)",
		// level = NOTSET defers filtering to [logger_root]: the handler emits
		// every record the root logger forwards. Hardcoding the root level here
		// would silently shadow spec.logging.level; do not "fix" this.
		"level = NOTSET",
		"formatter = json",
		"",
		"[formatter_json]",
		"class = oslo_log.formatters.JSONFormatter",
		"",
	}, "\n")
}

// ConfigBaseLabelKey is the label key applied to immutable ConfigMaps created
// by CreateImmutableConfigMap, identifying the base name that generated them.
// PruneImmutableConfigMaps uses this label as a server-side selector to avoid
// listing all ConfigMaps in the namespace.
const ConfigBaseLabelKey = "cobaltcore.c5c3.io/config-base"

// hashTruncateLen is the number of hex characters kept from the SHA-256
// content hash when building immutable ConfigMap name suffixes. 8 hex chars
// (32 bits) yield a collision probability of ~1 in 4 billion per base name,
// which is acceptable for ConfigMap naming.
const hashTruncateLen = 8

// CreateImmutableConfigMap creates an immutable ConfigMap with a content-hash
// suffix appended to the base name. The hash ensures configuration changes
// result in new ConfigMap names, triggering pod restarts. It returns the
// actual name of the created ConfigMap (with hash suffix).
//
// A ConfigMap owner already controls under that name is returned as is: the
// name is content-addressed, so it already carries data, and a repeated call
// reads it and writes nothing.
//
// Note: Old ConfigMaps with the same baseName but different hash suffixes
// accumulate during the owner's lifetime since GC only removes them when the
// owner is deleted. Callers (reconcilers) should prune obsolete ConfigMaps
// after rolling updates complete to avoid unbounded growth.
func CreateImmutableConfigMap(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, baseName, namespace string, data map[string]string) (string, error) {
	// Compute deterministic hash from data. Keys are sorted and encoded using
	// length-prefixed format "len:key=len:value\n" to make each entry
	// self-delimiting regardless of content (e.g. values with embedded
	// newlines or '=' characters).
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	h := sha256.New()
	for _, k := range keys {
		_, _ = fmt.Fprintf(h, "%d:%s=%d:%s\n", len(k), k, len(data[k]), data[k])
	}
	hash := hex.EncodeToString(h.Sum(nil))[:hashTruncateLen]
	name := fmt.Sprintf("%s-%s", baseName, hash)

	immutable := true
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				ConfigBaseLabelKey: baseName,
			},
		},
		Data:      data,
		Immutable: &immutable,
	}

	if err := createImmutable(ctx, c, scheme, owner, cm, &corev1.ConfigMap{}, "ConfigMap"); err != nil {
		return "", err
	}
	return name, nil
}

// CreateImmutableSecret creates an immutable Secret with a content-hash
// suffix appended to the base name, mirroring CreateImmutableConfigMap for
// data that must not live in a ConfigMap (e.g. rendered per-domain keystone
// config files carrying LDAP bind passwords). The hash ensures content
// changes result in new Secret names, triggering pod restarts. It returns the
// actual name of the created Secret (with hash suffix). Like
// CreateImmutableConfigMap, it reads an owned Secret already holding the name
// and writes nothing.
//
// Note: Old Secrets with the same baseName but different hash suffixes
// accumulate during the owner's lifetime since GC only removes them when the
// owner is deleted. Callers (reconcilers) should prune obsolete Secrets after
// rolling updates complete via PruneImmutableSecrets to avoid unbounded growth.
func CreateImmutableSecret(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, baseName, namespace string, data map[string][]byte) (string, error) {
	// Compute deterministic hash from data using the same length-prefixed
	// "len:key=len:value\n" encoding as CreateImmutableConfigMap so each entry
	// is self-delimiting regardless of content.
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	h := sha256.New()
	for _, k := range keys {
		_, _ = fmt.Fprintf(h, "%d:%s=%d:%s\n", len(k), k, len(data[k]), data[k])
	}
	hash := hex.EncodeToString(h.Sum(nil))[:hashTruncateLen]
	name := fmt.Sprintf("%s-%s", baseName, hash)

	immutable := true
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				ConfigBaseLabelKey: baseName,
			},
		},
		Data:      data,
		Immutable: &immutable,
	}

	if err := createImmutable(ctx, c, scheme, owner, secret, &corev1.Secret{}, "Secret"); err != nil {
		return "", err
	}
	return name, nil
}

// createImmutable claims obj, the hash-named immutable child
// CreateImmutableConfigMap or CreateImmutableSecret built, for owner and makes
// sure it exists. existing is an empty object of obj's type for the reads to
// land in, and kind names obj in errors.
//
// It reads before it creates. The name is content-addressed and the object
// immutable, so an object owner controls under that name already holds the
// wanted content and is left untouched. The steady-state pass then costs one
// cached read instead of a create the API server rejects with AlreadyExists.
//
// The read only short-circuits a hit. When it misses, because the cache has not
// caught up with an object an earlier pass created or because the read failed,
// the create runs as before. An AlreadyExists from it falls back to a second
// read, and either way the object found faces the same ownership check.
func createImmutable(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner, obj, existing client.Object, kind string) error {
	key := client.ObjectKeyFromObject(obj)
	if err := multicluster.Claim(c, scheme, owner, obj); err != nil {
		return fmt.Errorf("setting owner reference on %s %s/%s: %w", kind, key.Namespace, key.Name, err)
	}

	if c.Get(ctx, key, existing) != nil {
		err := c.Create(ctx, obj)
		if err == nil {
			return nil
		}
		if !errors.IsAlreadyExists(err) {
			return fmt.Errorf("creating %s %s/%s: %w", kind, key.Namespace, key.Name, err)
		}
		if getErr := c.Get(ctx, key, existing); getErr != nil {
			return fmt.Errorf("fetching existing %s %s/%s: %w", kind, key.Namespace, key.Name, getErr)
		}
	}

	// Verify the existing object is owned by the expected owner to guard
	// against stale GC artefacts or accidental name collisions.
	owned, err := multicluster.Controls(scheme, owner, existing)
	if err != nil {
		return fmt.Errorf("checking ownership of existing %s %s/%s: %w", kind, key.Namespace, key.Name, err)
	}
	if !owned {
		return fmt.Errorf("existing %s %s/%s is not owned by %s/%s",
			kind, key.Namespace, key.Name, owner.GetNamespace(), owner.GetName())
	}
	return nil
}

// InjectOsloPolicyConfig returns a config map with oslo_policy configuration
// injected. If policyFilePath is non-empty, it creates a deep copy of the
// input map (via MergeDefaults), ensures the oslo_policy section exists, sets
// the policy_file key, and returns the copy without mutating the input.
// If policyFilePath is empty,
// it returns the original config reference unchanged (no copy is made).
func InjectOsloPolicyConfig(config map[string]map[string]string, policyFilePath string) map[string]map[string]string {
	if policyFilePath == "" {
		return config
	}
	// MergeDefaults(config, nil) is used as a deep-copy operation: it copies
	// all sections and keys from config into a new map with no defaults.
	result := MergeDefaults(config, nil)
	if result["oslo_policy"] == nil {
		result["oslo_policy"] = make(map[string]string)
	}
	result["oslo_policy"]["policy_file"] = policyFilePath
	return result
}

// PruneOptions parameterizes PruneImmutableConfigMaps. Grouping the three
// previously-positional string arguments (BaseName, Namespace, CurrentName)
// into a named struct removes the transposition hazard of a four-string
// signature and makes call sites self-documenting.
type PruneOptions struct {
	// BaseName is the ConfigMap base name (the ConfigBaseLabelKey value) whose
	// hash-suffixed history is pruned.
	BaseName string
	// Namespace is the namespace the ConfigMaps live in.
	Namespace string
	// CurrentName is the actively-mounted ConfigMap that must never be pruned.
	// Empty prunes every historical ConfigMap for the base name.
	CurrentName string
	// InUse returns extra names pinned by workloads. It runs only when there
	// is history to delete. A failed observation leaves the history intact.
	InUse func(context.Context) (sets.Set[string], error)
	// Retain is the number of newest historical ConfigMaps to keep in addition
	// to CurrentName. Negative values are clamped to zero.
	Retain int
}

// PruneImmutableConfigMaps deletes stale immutable ConfigMaps that were
// previously created by CreateImmutableConfigMap. It retains the newest
// opts.Retain historical ConfigMaps (by CreationTimestamp) plus the currently
// active one identified by opts.CurrentName. This prevents unbounded
// accumulation of immutable ConfigMaps across reconcile cycles.
//
// Among ConfigMaps that share a CreationTimestamp — common because the
// timestamp has one-second granularity and several may be written in the same
// reconcile — the sort breaks ties deterministically by name (descending), so
// repeated runs prune and retain the same objects rather than an arbitrary
// subset.
//
// Only ConfigMaps owner owns are pruned, and scheme is what answers that: a
// ConfigMap on a target cluster carries the ownership labels instead of a
// controller owner reference, and resolving owner's kind for those labels needs
// the scheme. Without the label recognition a target cluster's config history
// would never be pruned and would grow without bound.
//
// Known limitation: ConfigMaps created before the ConfigBaseLabelKey label was
// introduced lack the label and are invisible to the server-side
// selector used by this function. These pre-existing ConfigMaps will not be
// pruned but are bounded in number (no new unlabeled ConfigMaps are created
// after the upgrade) and will be garbage-collected by Kubernetes when the
// owning CR is deleted, since they carry a controller owner reference.
func PruneImmutableConfigMaps(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, opts PruneOptions) error {
	var allConfigMaps corev1.ConfigMapList
	if err := c.List(ctx, &allConfigMaps, client.InNamespace(opts.Namespace), client.MatchingLabels{ConfigBaseLabelKey: opts.BaseName}); err != nil {
		return fmt.Errorf("listing ConfigMaps in namespace %s: %w", opts.Namespace, err)
	}
	items := make([]client.Object, 0, len(allConfigMaps.Items))
	for i := range allConfigMaps.Items {
		items = append(items, &allConfigMaps.Items[i])
	}
	return pruneImmutableObjects(ctx, c, scheme, owner, opts, items, "ConfigMap")
}

// PruneImmutableSecrets deletes stale immutable Secrets previously created by
// CreateImmutableSecret, with the same retain/tie-break/ownership semantics as
// PruneImmutableConfigMaps. Retain: 0 combined with an empty CurrentName
// removes every historical Secret for the base name — the full-cleanup path a
// caller takes when the feature that produced the Secrets is turned off.
func PruneImmutableSecrets(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, opts PruneOptions) error {
	var allSecrets corev1.SecretList
	if err := c.List(ctx, &allSecrets, client.InNamespace(opts.Namespace), client.MatchingLabels{ConfigBaseLabelKey: opts.BaseName}); err != nil {
		return fmt.Errorf("listing Secrets in namespace %s: %w", opts.Namespace, err)
	}
	items := make([]client.Object, 0, len(allSecrets.Items))
	for i := range allSecrets.Items {
		items = append(items, &allSecrets.Items[i])
	}
	return pruneImmutableObjects(ctx, c, scheme, owner, opts, items, "Secret")
}

// pruneImmutableObjects implements the shared prune algorithm for the
// ConfigMap and Secret flavors: filter to the owner's hash-suffixed history
// (never the CurrentName), sort newest-first with a deterministic name
// tie-break, and delete everything past the retain count. kind is only used
// for error/log messages.
func pruneImmutableObjects(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, opts PruneOptions, items []client.Object, kind string) error {
	logger := log.FromContext(ctx)

	// Clamp negative retain to 0 to prevent panics from misconfigured values.
	retain := opts.Retain
	if retain < 0 {
		retain = 0
	}

	prefix := opts.BaseName + "-"
	var candidates []client.Object
	for _, obj := range items {
		if !strings.HasPrefix(obj.GetName(), prefix) {
			continue
		}
		if obj.GetName() == opts.CurrentName {
			continue
		}
		owned, err := multicluster.Controls(scheme, owner, obj)
		if err != nil {
			return fmt.Errorf("checking ownership of %s %s/%s: %w", kind, opts.Namespace, obj.GetName(), err)
		}
		if !owned {
			continue
		}
		candidates = append(candidates, obj)
	}

	// Sort candidates by CreationTimestamp descending (newest first). Use a
	// stable sort with a name tie-break so same-second objects retain a
	// deterministic order across runs.
	sort.SliceStable(candidates, func(i, j int) bool {
		ti, tj := candidates[i].GetCreationTimestamp().Time, candidates[j].GetCreationTimestamp().Time
		if ti.Equal(tj) {
			return candidates[i].GetName() > candidates[j].GetName()
		}
		return ti.After(tj)
	})

	if len(candidates) <= retain {
		return nil
	}

	var pinned sets.Set[string]
	if opts.InUse != nil {
		var err error
		pinned, err = opts.InUse(ctx)
		if err != nil {
			return err
		}
	}
	for _, obj := range candidates[retain:] {
		if pinned.Has(obj.GetName()) {
			continue
		}
		if err := client.IgnoreNotFound(c.Delete(ctx, obj)); err != nil {
			return fmt.Errorf("deleting stale %s %s/%s: %w", kind, opts.Namespace, obj.GetName(), err)
		}
		logger.Info("pruned stale immutable "+kind, "name", obj.GetName(), "namespace", opts.Namespace, "baseName", opts.BaseName, "ownerName", owner.GetName(), "ownerUID", owner.GetUID())
	}

	return nil
}
