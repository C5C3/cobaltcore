// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"context"
	"fmt"
	"net/url"
	"regexp"

	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/c5c3/cobaltcore/internal/common/naming"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	"github.com/c5c3/cobaltcore/internal/common/validation"
	commonwebhook "github.com/c5c3/cobaltcore/internal/common/webhook"
)

// PythonSettingName matches a valid Python identifier. extraConfig keys are
// rendered verbatim as the left-hand side of a `NAME = <literal>` assignment
// in local_settings.py, so a key that is not an identifier could inject
// arbitrary statements (an embedded newline) or evade the exact-match
// SECRET_KEY guard (a trailing space). Anything outside this set is rejected.
var PythonSettingName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// The uWSGI counts of the dashboard container when spec.uwsgi leaves them
// unset. The defaulting webhook writes neither into the resource: the
// reconciler resolves them at render time, for the command and the default
// memory, so a stored count keeps its meaning.
const (
	// DefaultUWSGIProcesses is the uWSGI worker process count of the
	// dashboard. Two processes keep the readiness probe answered while one
	// process serves a slow request.
	DefaultUWSGIProcesses int32 = commonv1.DefaultUWSGIProcesses

	// DefaultUWSGIThreads is the thread count of each uWSGI worker process of
	// the dashboard. Horizon has no Tempest leg, so four threads are held to
	// the e2e-controlplane-sso job, whose ControlPlane sets
	// sizing.horizon.api.threads: 4, and to the suites under
	// tests/e2e/horizon/, as recorded in the uWSGI thread check of
	// docs/reference/testing/sizing-calibration.md.
	DefaultUWSGIThreads int32 = 4
)

// HorizonWebhook implements defaulting and validation webhooks for the
// Horizon CRD. Client is injected at startup for cluster-scoped resource
// lookups (e.g. PriorityClass validation). Production wiring injects
// mgr.GetAPIReader() — a direct, uncached reader — so admission never rejects
// a just-created object from a stale informer cache and no lazy informer
// start happens inside the webhook timeout.
// +kubebuilder:object:generate=false
type HorizonWebhook struct {
	commonwebhook.NoopDeleteValidator[*Horizon]

	Client client.Reader
}

// Compile-time interface checks.
var (
	_ admission.Defaulter[*Horizon] = &HorizonWebhook{}
	_ admission.Validator[*Horizon] = &HorizonWebhook{}
)

// +kubebuilder:webhook:path=/mutate-horizon-openstack-c5c3-io-v1alpha1-horizon,mutating=true,failurePolicy=fail,sideEffects=None,groups=horizon.openstack.c5c3.io,resources=horizons,verbs=create;update,versions=v1alpha1,name=mhorizon.kb.io,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-horizon-openstack-c5c3-io-v1alpha1-horizon,mutating=false,failurePolicy=fail,sideEffects=None,groups=horizon.openstack.c5c3.io,resources=horizons,verbs=create;update,versions=v1alpha1,name=vhorizon.kb.io,admissionReviewVersions=v1
// The validating webhook reads the PriorityClasses the spec names
// (validation.PriorityClassExists).
// +kubebuilder:rbac:groups=scheduling.k8s.io,resources=priorityclasses,verbs=get,roleName=horizon-webhook

// SetupWebhookWithManager registers the defaulting and validating webhooks with the manager.
func (w *HorizonWebhook) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return builder.WebhookManagedBy[*Horizon](mgr, &Horizon{}).
		WithDefaulter(w).
		WithValidator(w).
		Complete()
}

// Default implements admission.Defaulter[*Horizon]. It sets spec fields to
// their documented defaults when they carry zero values, following the
// keystone webhook's non-mutating discipline: optional pointer blocks are
// only partially filled when explicitly present, except spec.logging which is
// materialized so downstream reconciler code never sees a nil pointer.
func (w *HorizonWebhook) Default(_ context.Context, obj *Horizon) error {
	// Shared-type defaults (replicas) are applied by the
	// commonv1.DeploymentSpec Default method so they cannot drift across
	// operators.
	obj.Spec.Deployment.Default()
	obj.Spec.Cache.Backend = obj.Spec.EffectiveCacheBackend()
	obj.Spec.SecretKeyRef.Key = obj.Spec.EffectiveSecretKeyKey()
	// Materialize spec.logging with the production baseline (Format=text,
	// Level=INFO, Debug=false) via the shared LoggingSpec Default method.
	if obj.Spec.Logging == nil {
		obj.Spec.Logging = &LoggingSpec{}
	}
	obj.Spec.Logging.Default()
	if err := defaultWebSSO(field.NewPath("spec", "websso"), obj.Spec.WebSSO); err != nil {
		return apierrors.NewInvalid(
			schema.GroupKind{Group: GroupVersion.Group, Kind: "Horizon"},
			obj.Name,
			field.ErrorList{err},
		)
	}
	DefaultMultiDomain(obj.Spec.MultiDomain)
	return nil
}

// defaultWebSSO materializes the local-credentials fallback on an enabled
// websso block. Horizon's login form replaces the plain username/password
// prompt with the WEBSSO_CHOICES dropdown, so a choices list carrying only
// federated entries would lock out every local account — including the
// bootstrap admin, and including every account in an LDAP-backed domain.
// Prepending the fallback (rather than appending) also makes it the entry the
// form opens on, matching the InitialChoice default below.
//
// Both early exits below exist because mutating admission runs BEFORE schema
// validation and before the validating webhook, so anything this function
// writes is what those two gates get to see:
//
//   - An empty choices list is left untouched. Prepending would synthesize a
//     valid list out of an invalid CR, making the "choices is required when
//     enabled" rule unreachable: an operator who forgot choices would silently
//     get an SSO-enabled login page whose only entry is the local form.
//   - A full list that carries no credentials choice is REJECTED rather than
//     grown past the MaxItems bound, which would surface as a rejection naming
//     one more choice than the operator submitted.
//
// A nil or disabled block is left untouched so the renderer keeps emitting
// nothing at all.
func defaultWebSSO(fldPath *field.Path, websso *WebSSOSpec) *field.Error {
	if websso == nil || !websso.Enabled || len(websso.Choices) == 0 {
		return nil
	}
	hasCredentials := false
	for _, c := range websso.Choices {
		if c.ID == DefaultWebSSOLocalChoiceID {
			hasCredentials = true
			break
		}
	}
	if !hasCredentials {
		if len(websso.Choices) >= maxWebSSOChoices {
			return field.Invalid(fldPath.Child("choices"), len(websso.Choices),
				fmt.Sprintf("must have at most %d entries when no choice carries id %q: the local-credentials "+
					"fallback is prepended, which would grow the list past the %d-item bound",
					maxWebSSOChoices-1, DefaultWebSSOLocalChoiceID, maxWebSSOChoices))
		}
		websso.Choices = append([]WebSSOChoice{{
			ID:    DefaultWebSSOLocalChoiceID,
			Label: DefaultWebSSOLocalChoiceLabel,
		}}, websso.Choices...)
	}
	if websso.InitialChoice == "" {
		websso.InitialChoice = DefaultWebSSOLocalChoiceID
	}
	return nil
}

// DefaultMultiDomain materializes the default Keystone domain on an enabled
// multi-domain block so the login form has a domain to fall back to when the
// user supplies none.
//
// It is exported for the ControlPlane projection, which must resolve an
// empty defaultDomain exactly as this defaulter does.
func DefaultMultiDomain(md *MultiDomainSpec) {
	if md == nil || !md.Enabled {
		return
	}
	md.DefaultDomain = md.EffectiveDefaultDomain()
}

// ValidateCreate implements admission.Validator[*Horizon].
//
// Horizon carries no spec.openStackRelease, so the release floor
// (validation.OpenStackReleaseFloor) applies to spec.image.tag when the tag
// parses as a release; an image without a tag or a tag such as "latest" names
// none and is skipped.
func (w *HorizonWebhook) ValidateCreate(ctx context.Context, obj *Horizon) (admission.Warnings, error) {
	floorErrs, _ := validation.OpenStackReleaseFloor(field.NewPath("spec", "image", "tag"), "", obj.Spec.Image.Tag)
	return nil, w.validate(ctx, obj, floorErrs)
}

// ValidateUpdate implements admission.Validator[*Horizon].
//
// spec.targetClusterRef is compared across both revisions here, the webhook-layer
// twin of the two transition CEL rules on HorizonSpec.
//
// spec.image.tag is held to the release floor when it parses as a release: a
// change to a release below release.MinimumSupported is rejected, and an
// unchanged tag below it is admitted with a warning, so an unrelated edit never
// wedges the CR.
func (w *HorizonWebhook) ValidateUpdate(ctx context.Context, oldObj, newObj *Horizon) (admission.Warnings, error) {
	updateErrs := validation.TargetClusterRefImmutable(
		field.NewPath("spec", "targetClusterRef"),
		oldObj.Spec.TargetClusterRef,
		newObj.Spec.TargetClusterRef,
	)
	floorErrs, floorWarnings := validation.OpenStackReleaseFloor(
		field.NewPath("spec", "image", "tag"), oldObj.Spec.Image.Tag, newObj.Spec.Image.Tag)
	return floorWarnings, w.validate(ctx, newObj, append(updateErrs, floorErrs...))
}

// validate runs all validation rules against the Horizon spec, accumulating
// every violation so users see the full list in one admission response.
// ctx is required for cluster-scoped lookups (PriorityClass validation).
// extra carries the errors accumulated by the caller (the release floor, and on
// update the targetClusterRef immutability check) so they aggregate into the
// single Invalid error alongside the rest.
func (w *HorizonWebhook) validate(ctx context.Context, h *Horizon, extra field.ErrorList) error {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")

	// Defense-in-depth replicas check alongside the
	// +kubebuilder:validation:Minimum=1 marker.
	if h.Spec.Deployment.Replicas < 1 {
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("deployment", "replicas"),
			h.Spec.Deployment.Replicas,
			"replicas must be at least 1",
		))
	}

	// Defense-in-depth image tag-or-digest check alongside the
	// +kubebuilder:validation:XValidation rule on commonv1.ImageSpec: at least
	// one of tag or digest must be set.
	allErrs = append(allErrs, validation.ImageTagOrDigest(specPath.Child("image"), h.Spec.Image)...)

	// Defense-in-depth uWSGI count checks alongside the
	// +kubebuilder:validation:Minimum=1 markers on UWSGISpec. A zero is how the
	// typed object carries an unset count, so the webhook rejects only a
	// negative one and leaves an explicit zero to the schema.
	allErrs = append(allErrs, validateUWSGI(specPath.Child("uwsgi"), h.Spec.UWSGI)...)

	// Defense-in-depth cache mutual-exclusivity check alongside the
	// +kubebuilder:validation:XValidation CEL rule on the shared commonv1
	// type, via the shared validator.
	allErrs = append(allErrs, validation.CacheXOR(specPath.Child("cache"), &h.Spec.Cache)...)
	allErrs = append(allErrs, validation.SecretStoreRef(specPath.Child("secretStoreRef"), h.Spec.SecretStoreRef)...)
	allErrs = append(allErrs, validation.TargetClusterRef(specPath.Child("targetClusterRef"), h.Spec.TargetClusterRef)...)

	// Defense-in-depth keystoneEndpoint URL check alongside the
	// +kubebuilder:validation:Pattern=^https?:// marker. The dashboard hands
	// the value verbatim to django-openstack-auth, so an unparseable URL or a
	// missing host would only surface as a login failure at runtime.
	allErrs = append(allErrs, validateKeystoneEndpoint(specPath.Child("keystoneEndpoint"), h.Spec.KeystoneEndpoint)...)

	// Defense-in-depth secretKeyRef check alongside the
	// +kubebuilder:validation:MinLength=1 marker on SecretRefSpec.Name.
	if h.Spec.SecretKeyRef.Name == "" {
		allErrs = append(allErrs, field.Required(
			specPath.Child("secretKeyRef", "name"),
			"secretKeyRef.name must be set (the Django SECRET_KEY Secret)",
		))
	}

	// SECRET_KEY must never enter the rendered local_settings.py ConfigMap:
	// the reconciler injects it via the HORIZON_SECRET_KEY env var sourced
	// from spec.secretKeyRef. An extraConfig assignment would render after
	// the env lookup and override it with plaintext key material.
	if _, ok := h.Spec.ExtraConfig["SECRET_KEY"]; ok {
		allErrs = append(allErrs, field.Forbidden(
			specPath.Child("extraConfig").Key("SECRET_KEY"),
			"SECRET_KEY is managed via spec.secretKeyRef and must not be set in extraConfig",
		))
	}
	// extraConfig keys are emitted verbatim as assignment targets in the
	// rendered local_settings.py, so any key that is not a valid Python
	// identifier is a code-injection vector. CEL cannot constrain
	// preserve-unknown-fields map keys, so the webhook is the sole
	// admission-time enforcement point; the pysettings renderer re-validates
	// as the last line of defense.
	for name := range h.Spec.ExtraConfig {
		if name == "" {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("extraConfig"),
				name,
				"extraConfig setting name must not be empty",
			))
			continue
		}
		if !PythonSettingName.MatchString(name) {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("extraConfig").Key(name),
				name,
				"extraConfig setting name must be a valid Python identifier ([A-Za-z_][A-Za-z0-9_]*)",
			))
		}
	}

	allErrs = append(allErrs, validateWebSSO(specPath, h)...)
	allErrs = append(allErrs, validateMultiDomain(specPath, h)...)
	allErrs = append(allErrs, ValidateSession(specPath.Child("session"), specPath.Child("extraConfig"),
		h.Spec.Session, h.Spec.Cache.Backend, h.Spec.ExtraConfig)...)

	// Defense-in-depth logging validation alongside the CRD enum markers on
	// LoggingSpec.Format / .Level. Map values cannot be expressed as a CRD
	// enum on additionalProperties, so the per-logger level check has no
	// schema-layer counterpart — the webhook is the only enforcement point
	// for that case.
	if h.Spec.Logging != nil {
		loggingPath := specPath.Child("logging")
		validLevels := map[string]struct{}{
			"DEBUG":    {},
			"INFO":     {},
			"WARNING":  {},
			"ERROR":    {},
			"CRITICAL": {},
		}
		if h.Spec.Logging.Format != "" && h.Spec.Logging.Format != "text" && h.Spec.Logging.Format != "json" {
			allErrs = append(allErrs, field.NotSupported(
				loggingPath.Child("format"),
				h.Spec.Logging.Format,
				[]string{"text", "json"},
			))
		}
		if h.Spec.Logging.Level != "" {
			if _, ok := validLevels[h.Spec.Logging.Level]; !ok {
				allErrs = append(allErrs, field.NotSupported(
					loggingPath.Child("level"),
					h.Spec.Logging.Level,
					[]string{"DEBUG", "INFO", "WARNING", "ERROR", "CRITICAL"},
				))
			}
		}
		perLoggerPath := loggingPath.Child("perLoggerLevels")
		for name, lvl := range h.Spec.Logging.PerLoggerLevels {
			if name == "" {
				allErrs = append(allErrs, field.Invalid(
					perLoggerPath,
					name,
					"logger name must not be empty",
				))
				continue
			}
			if _, ok := validLevels[lvl]; !ok {
				allErrs = append(allErrs, field.Invalid(
					perLoggerPath.Key(name),
					lvl,
					"level must be one of DEBUG, INFO, WARNING, ERROR, CRITICAL",
				))
			}
		}
	}

	// Defense-in-depth range check on spec.deployment.terminationGracePeriodSeconds
	// alongside the +kubebuilder:validation:Minimum=10 marker.
	if h.Spec.Deployment.TerminationGracePeriodSeconds != nil && *h.Spec.Deployment.TerminationGracePeriodSeconds < 10 {
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("deployment", "terminationGracePeriodSeconds"),
			*h.Spec.Deployment.TerminationGracePeriodSeconds,
			"terminationGracePeriodSeconds must be at least 10",
		))
	}
	// Defense-in-depth range check on spec.deployment.preStopSleepSeconds
	// alongside the +kubebuilder:validation:Minimum=0 marker.
	if h.Spec.Deployment.PreStopSleepSeconds != nil && *h.Spec.Deployment.PreStopSleepSeconds < 0 {
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("deployment", "preStopSleepSeconds"),
			*h.Spec.Deployment.PreStopSleepSeconds,
			"preStopSleepSeconds must be non-negative",
		))
	}

	// preStopSleepSeconds must be strictly less than
	// terminationGracePeriodSeconds so there is a non-zero drain window
	// between the end of the preStop sleep and the forced kubelet kill.
	// Resolve nil pointers to the reconciler's effective defaults so the
	// cross-field rule holds even when one or both pointers are omitted.
	resolvedGrace := commonv1.DefaultTerminationGracePeriodSeconds
	if h.Spec.Deployment.TerminationGracePeriodSeconds != nil {
		resolvedGrace = *h.Spec.Deployment.TerminationGracePeriodSeconds
	}
	resolvedPreStop := commonv1.DefaultPreStopSleepSeconds
	if h.Spec.Deployment.PreStopSleepSeconds != nil {
		resolvedPreStop = *h.Spec.Deployment.PreStopSleepSeconds
	}
	if resolvedPreStop >= resolvedGrace {
		allErrs = append(allErrs, field.Invalid(
			specPath.Child("deployment", "preStopSleepSeconds"),
			resolvedPreStop,
			fmt.Sprintf("preStopSleepSeconds (%d) must be strictly less than terminationGracePeriodSeconds (%d)", resolvedPreStop, resolvedGrace),
		))
	}

	// spec.deployment.strategy sanity check — a Recreate strategy must not
	// carry a RollingUpdate block because the Deployment controller would
	// reject the object at apply time.
	if h.Spec.Deployment.Strategy != nil {
		if h.Spec.Deployment.Strategy.Type == appsv1.RecreateDeploymentStrategyType && h.Spec.Deployment.Strategy.RollingUpdate != nil {
			allErrs = append(allErrs, field.Invalid(
				specPath.Child("deployment", "strategy", "rollingUpdate"),
				h.Spec.Deployment.Strategy.RollingUpdate,
				"rollingUpdate must not be set when strategy.type is Recreate",
			))
		}
	}

	// Defense-in-depth autoscaling validation alongside kubebuilder markers
	// and CEL rules.
	if h.Spec.Autoscaling != nil {
		autoscalingPath := specPath.Child("autoscaling")
		if h.Spec.Autoscaling.MaxReplicas < 1 {
			allErrs = append(allErrs, field.Invalid(
				autoscalingPath.Child("maxReplicas"),
				h.Spec.Autoscaling.MaxReplicas,
				"maxReplicas must be at least 1",
			))
		}
		if h.Spec.Autoscaling.MinReplicas != nil && *h.Spec.Autoscaling.MinReplicas < 1 {
			allErrs = append(allErrs, field.Invalid(
				autoscalingPath.Child("minReplicas"),
				*h.Spec.Autoscaling.MinReplicas,
				"minReplicas must be at least 1",
			))
		}
		if h.Spec.Autoscaling.MinReplicas != nil && *h.Spec.Autoscaling.MinReplicas > h.Spec.Autoscaling.MaxReplicas {
			allErrs = append(allErrs, field.Invalid(
				autoscalingPath.Child("minReplicas"),
				*h.Spec.Autoscaling.MinReplicas,
				"minReplicas must not exceed maxReplicas",
			))
		}
		// When minReplicas is unset, the reconciler defaults it to
		// spec.deployment.replicas. Reject configurations where the implicit
		// default would exceed maxReplicas, which would produce an HPA
		// rejected by the API server.
		if h.Spec.Autoscaling.MinReplicas == nil && h.Spec.Deployment.Replicas > h.Spec.Autoscaling.MaxReplicas {
			allErrs = append(allErrs, field.Invalid(
				autoscalingPath.Child("maxReplicas"),
				h.Spec.Autoscaling.MaxReplicas,
				fmt.Sprintf("maxReplicas must be >= spec.deployment.replicas (%d) when minReplicas is not set, because minReplicas defaults to spec.deployment.replicas", h.Spec.Deployment.Replicas),
			))
		}
		// Defense-in-depth lower bound for utilization targets alongside the
		// +kubebuilder:validation:Minimum=1 markers. There is no upper bound,
		// as in autoscaling/v2: a target the API pod can never reach is
		// rejected below.
		if h.Spec.Autoscaling.TargetCPUUtilization != nil && *h.Spec.Autoscaling.TargetCPUUtilization < 1 {
			allErrs = append(allErrs, field.Invalid(
				autoscalingPath.Child("targetCPUUtilization"),
				*h.Spec.Autoscaling.TargetCPUUtilization,
				"targetCPUUtilization must be at least 1",
			))
		}
		if h.Spec.Autoscaling.TargetMemoryUtilization != nil && *h.Spec.Autoscaling.TargetMemoryUtilization < 1 {
			allErrs = append(allErrs, field.Invalid(
				autoscalingPath.Child("targetMemoryUtilization"),
				*h.Spec.Autoscaling.TargetMemoryUtilization,
				"targetMemoryUtilization must be at least 1",
			))
		}
		if h.Spec.Autoscaling.TargetCPUUtilization == nil && h.Spec.Autoscaling.TargetMemoryUtilization == nil {
			allErrs = append(allErrs, field.Required(
				autoscalingPath,
				"at least one of targetCPUUtilization or targetMemoryUtilization must be set",
			))
		}
		allErrs = append(allErrs, validation.AutoscalingBehavior(autoscalingPath.Child("behavior"), h.Spec.Autoscaling.Behavior)...)
	}

	// Defense-in-depth twins of the verticalAutoscaling markers and CEL rules,
	// plus the minAllowed-above-maxAllowed rule CEL cannot express.
	verticalPath := specPath.Child("deployment", "verticalAutoscaling")
	allErrs = append(allErrs, validation.VerticalAutoscaling(verticalPath, h.Spec.Deployment.VerticalAutoscaling)...)
	allErrs = append(allErrs, validation.VerticalAutoscalingBesideAutoscaling(verticalPath, h.Spec.Deployment.VerticalAutoscaling, h.Spec.Autoscaling)...)

	// The budget must set exactly one field (the twin of the CEL rule on the
	// type), with a well-formed value, and must allow one voluntary eviction
	// at the lower replica bound. The last two rules are webhook-only.
	pdbPath := specPath.Child("podDisruptionBudget")
	allErrs = append(allErrs, validation.PodDisruptionBudgetValues(pdbPath, h.Spec.PodDisruptionBudget)...)
	allErrs = append(allErrs, validation.PodDisruptionBudgetEvictable(pdbPath, h.Spec.PodDisruptionBudget,
		commonv1.LowerReplicaBound(h.Spec.Deployment.Replicas, h.Spec.Autoscaling))...)

	// An HPA utilization target is measured against the summed requests of
	// every container in the API pod, so a zero request under a target either
	// fails the metric or inflates it. The render-time default fills a positive
	// request when the block names none.
	allErrs = append(allErrs, validation.AutoscalingTargetRequests(specPath.Child("deployment", "resources"), h.Spec.Deployment.Resources, h.Spec.Autoscaling)...)
	// A target above 100 needs a container of the API pod that may use more
	// than it requests, so a target the containers' limits make unreachable
	// is rejected.
	allErrs = append(allErrs, validation.AutoscalingTargetsReachable(specPath.Child("autoscaling"), h.Spec.Autoscaling, h.Spec.Deployment.Resources)...)

	// Defense-in-depth networkPolicy ingress check alongside the
	// +kubebuilder:validation:XValidation CEL rule on NetworkPolicySpec.
	if h.Spec.NetworkPolicy != nil && len(h.Spec.NetworkPolicy.Ingress) == 0 {
		allErrs = append(allErrs, field.Required(
			specPath.Child("networkPolicy", "ingress"),
			"at least one ingress source must be specified",
		))
	}

	// Defense-in-depth gateway validation alongside the
	// +kubebuilder:validation:MinLength=1 markers on GatewaySpec.Hostname and
	// GatewayParentRefSpec.Name.
	if h.Spec.Gateway != nil {
		gatewayPath := specPath.Child("gateway")
		if h.Spec.Gateway.Hostname == "" {
			allErrs = append(allErrs, field.Required(
				gatewayPath.Child("hostname"),
				"hostname must be set when spec.gateway is configured",
			))
		}
		if h.Spec.Gateway.ParentRef.Name == "" {
			allErrs = append(allErrs, field.Required(
				gatewayPath.Child("parentRef", "name"),
				"parentRef.name must be set when spec.gateway is configured",
			))
		}
	}

	// Validate that resource requests do not exceed limits.
	if h.Spec.Deployment.Resources != nil && h.Spec.Deployment.Resources.Limits != nil {
		for resourceName, request := range h.Spec.Deployment.Resources.Requests {
			if limit, hasLimit := h.Spec.Deployment.Resources.Limits[resourceName]; hasLimit && request.Cmp(limit) > 0 {
				allErrs = append(allErrs, field.Invalid(
					specPath.Child("deployment", "resources", "requests", string(resourceName)),
					request.String(),
					fmt.Sprintf("%s request must not exceed limit (%s)", resourceName, limit.String()),
				))
			}
		}
	}

	// Validate that spec.deployment.priorityClassName references an existing
	// scheduling.k8s.io/v1 PriorityClass (shared validator; catches typos at
	// admission time, skipped when no lookup client is injected).
	if h.Spec.Deployment.PriorityClassName != nil {
		allErrs = append(allErrs, validation.PriorityClassExists(ctx, w.Client,
			specPath.Child("deployment", "priorityClassName"), *h.Spec.Deployment.PriorityClassName)...)
	}

	// Node selector grammar and tolerations of the dashboard Deployment.
	allErrs = append(allErrs, validation.NodePlacement(specPath.Child("deployment"), &h.Spec.Deployment.NodePlacementSpec)...)

	// Validate that custom TopologySpreadConstraints use the correct
	// LabelSelector matching the Deployment's selector labels.
	if h.Spec.Deployment.TopologySpreadConstraints != nil {
		allErrs = append(allErrs, validation.TopologySpreadSelector(
			specPath.Child("deployment", "topologySpreadConstraints"),
			h.Spec.Deployment.TopologySpreadConstraints,
			APIPodSelector(h.Name),
		)...)
	}

	allErrs = append(allErrs, extra...)

	if len(allErrs) > 0 {
		return apierrors.NewInvalid(
			schema.GroupKind{Group: GroupVersion.Group, Kind: "Horizon"},
			h.Name,
			allErrs,
		)
	}
	return nil
}

// validateWebSSO mirrors the WebSSOSpec CEL rules as defense-in-depth and adds
// the two constraints CEL cannot express: duplicate choice ids (CEL has no
// pairwise uniqueness over a list of objects here), and the extraConfig
// collision.
//
// The extraConfig guard fires ONLY when spec.websso is set. extraConfig wins
// the render-time merge, so declaring WEBSSO_* in both places would silently
// drop the typed block; but a CR that uses extraConfig alone keeps working —
// that escape hatch predates the typed field and must stay open.
func validateWebSSO(specPath *field.Path, h *Horizon) field.ErrorList {
	var errs field.ErrorList
	websso := h.Spec.WebSSO
	if websso == nil {
		return errs
	}
	fldPath := specPath.Child("websso")

	if websso.Enabled && len(websso.Choices) == 0 {
		errs = append(errs, field.Required(
			fldPath.Child("choices"),
			"at least one choice must be declared when websso.enabled is true",
		))
	}

	ids := make(map[string]struct{}, len(websso.Choices))
	for i, c := range websso.Choices {
		if _, dup := ids[c.ID]; dup {
			errs = append(errs, field.Duplicate(fldPath.Child("choices").Index(i).Child("id"), c.ID))
			continue
		}
		ids[c.ID] = struct{}{}
	}

	if websso.InitialChoice != "" {
		if _, ok := ids[websso.InitialChoice]; !ok {
			errs = append(errs, field.Invalid(
				fldPath.Child("initialChoice"),
				websso.InitialChoice,
				"must match the id of one of websso.choices",
			))
		}
	}

	for key := range websso.IDPMapping {
		if _, ok := ids[key]; !ok {
			errs = append(errs, field.Invalid(
				fldPath.Child("idpMapping").Key(key),
				key,
				"must match the id of one of websso.choices",
			))
		}
	}

	// Defense-in-depth URL check alongside the Pattern=^https?:// marker: the
	// value is handed to the browser as a redirect base, so a value that
	// parses to no host would only fail once a user clicks the SSO button.
	if websso.KeystoneURL != "" {
		u, err := url.Parse(websso.KeystoneURL)
		switch {
		case err != nil:
			errs = append(errs, field.Invalid(fldPath.Child("keystoneURL"), websso.KeystoneURL, fmt.Sprintf("must be a valid URL: %v", err)))
		case u.Scheme != "http" && u.Scheme != "https":
			errs = append(errs, field.Invalid(fldPath.Child("keystoneURL"), websso.KeystoneURL, "scheme must be http or https"))
		case u.Host == "":
			errs = append(errs, field.Invalid(fldPath.Child("keystoneURL"), websso.KeystoneURL, "URL must include a host"))
		}
	}

	errs = append(errs, validateExtraConfigCollision(specPath.Child("extraConfig"), h.Spec.ExtraConfig,
		WebSSOSettingNames, "spec.websso")...)
	return errs
}

// validateMultiDomain runs ValidateMultiDomain on spec.multiDomain and guards
// the same extraConfig collision validateWebSSO does.
func validateMultiDomain(specPath *field.Path, h *Horizon) field.ErrorList {
	if h.Spec.MultiDomain == nil {
		return nil
	}
	errs := ValidateMultiDomain(specPath.Child("multiDomain"), h.Spec.MultiDomain)
	errs = append(errs, validateExtraConfigCollision(specPath.Child("extraConfig"), h.Spec.ExtraConfig,
		MultiDomainSettingNames, "spec.multiDomain")...)
	return errs
}

// ValidateMultiDomain mirrors the two MultiDomainSpec CEL rules as defense in
// depth behind the CRD layer and additionally rejects duplicate domain names,
// the one check with no schema counterpart. It is nil-safe: an unset block
// carries nothing to validate.
//
// It is exported for the ControlPlane webhook, which carries this very type on
// services.horizon.multiDomain and must admit exactly what the Horizon CRD
// admits: a hand-kept mirror there would let the two drift, and the
// ControlPlane would start admitting values its projected Horizon child then
// rejects. The caller supplies its own field path, so the errors name the CR
// under admission.
func ValidateMultiDomain(fldPath *field.Path, md *MultiDomainSpec) field.ErrorList {
	if md == nil {
		return nil
	}

	var errs field.ErrorList
	if md.DomainDropdown && !md.Enabled {
		errs = append(errs, field.Forbidden(
			fldPath.Child("domainDropdown"),
			"domainDropdown requires multiDomain.enabled",
		))
	}
	if md.DomainDropdown && len(md.DomainChoices) == 0 {
		errs = append(errs, field.Required(
			fldPath.Child("domainChoices"),
			"at least one domain choice must be declared when multiDomain.domainDropdown is true",
		))
	}

	names := make(map[string]struct{}, len(md.DomainChoices))
	for i, c := range md.DomainChoices {
		if _, dup := names[c.Name]; dup {
			errs = append(errs, field.Duplicate(fldPath.Child("domainChoices").Index(i).Child("name"), c.Name))
			continue
		}
		names[c.Name] = struct{}{}
	}
	return errs
}

// ValidateSession checks a session block against the extraConfig and the cache
// backend it depends on. It is nil-safe: an unset block keeps signed-cookie
// sessions, and an extraConfig SESSION_ENGINE beside it stays admitted, so no
// stored CR and no existing manifest is rejected. Every violation is
// accumulated:
//
//   - a backend outside SignedCookies and Cache, the twin of the Enum marker;
//   - an extraConfig SESSION_ENGINE with either backend, and an extraConfig
//     SESSION_CACHE_ALIAS with Cache: extraConfig wins the render-time merge,
//     so either override would silently drop the typed block;
//   - an extraConfig CACHES with Cache: it replaces the operator's CACHES
//     whole and drops the "sessions" alias, and Django then raises on every
//     request;
//   - Cache on a cache backend other than PyMemcacheCache (an empty value
//     resolves to it), the one shared backend the shipped images can import:
//     a per-process cache holds a session for one uWSGI process only.
//
// It is exported for the ControlPlane webhook, which carries this type on
// services.horizon.session and must admit exactly what the Horizon CRD
// admits, and for the renderer's backstop against a CR that bypassed this
// webhook. The caller supplies both field paths, so the errors name the CR
// under admission.
func ValidateSession(sessionPath, extraConfigPath *field.Path, session *SessionSpec,
	cacheBackend string, extraConfig map[string]apiextensionsv1.JSON,
) field.ErrorList {
	if session == nil {
		return nil
	}

	var errs field.ErrorList
	switch session.Backend {
	case SessionBackendSignedCookies, SessionBackendCache:
	default:
		errs = append(errs, field.NotSupported(sessionPath.Child("backend"), string(session.Backend),
			[]SessionBackend{SessionBackendSignedCookies, SessionBackendCache}))
	}

	owned := []string{SettingSessionEngine}
	if session.Backend == SessionBackendCache {
		owned = append(owned, SettingSessionCacheAlias)
	}
	errs = append(errs, validateExtraConfigCollision(extraConfigPath, extraConfig, owned, sessionPath.String())...)
	if session.Backend != SessionBackendCache {
		return errs
	}

	if _, ok := extraConfig[SettingCaches]; ok {
		errs = append(errs, field.Forbidden(
			extraConfigPath.Key(SettingCaches),
			fmt.Sprintf("CACHES must not be set in extraConfig while %s.backend is Cache "+
				"(the override would drop the %q cache alias that holds the sessions)", sessionPath, SessionCacheAlias),
		))
	}
	if cacheBackend != "" && cacheBackend != DefaultCacheBackend {
		errs = append(errs, field.Invalid(
			sessionPath.Child("backend"),
			string(session.Backend),
			fmt.Sprintf("requires the cache backend %s, got %q "+
				"(a per-process cache cannot hold a session across uWSGI processes and replicas)",
				DefaultCacheBackend, cacheBackend),
		))
	}
	return errs
}

// validateExtraConfigCollision rejects an extraConfig entry that names a Django
// setting the given typed block already owns. extraConfig wins the render-time
// merge, so the override would silently take effect and the typed block would
// be dropped from the rendered local_settings.py without any signal.
func validateExtraConfigCollision(extraConfigPath *field.Path, extraConfig map[string]apiextensionsv1.JSON,
	owned []string, blockPath string,
) field.ErrorList {
	var errs field.ErrorList
	for _, name := range owned {
		if _, ok := extraConfig[name]; ok {
			errs = append(errs, field.Forbidden(
				extraConfigPath.Key(name),
				fmt.Sprintf("%s is managed via %s and must not also be set in extraConfig "+
					"(extraConfig wins the merge, which would silently drop the typed block)", name, blockPath),
			))
		}
	}
	return errs
}

// validateUWSGI rejects a negative process or thread count in spec.uwsgi. A
// nil block and a zero count are unset and resolve to the defaults at render
// time.
func validateUWSGI(fldPath *field.Path, u *UWSGISpec) field.ErrorList {
	if u == nil {
		return nil
	}
	var errs field.ErrorList
	if u.Processes < 0 {
		errs = append(errs, field.Invalid(fldPath.Child("processes"), u.Processes,
			"processes must be at least 1 when set"))
	}
	if u.Threads < 0 {
		errs = append(errs, field.Invalid(fldPath.Child("threads"), u.Threads,
			"threads must be at least 1 when set"))
	}
	return errs
}

// validateKeystoneEndpoint checks that the keystoneEndpoint URL is non-empty,
// parses cleanly, uses an http(s) scheme, and carries a host.
func validateKeystoneEndpoint(fldPath *field.Path, endpoint string) field.ErrorList {
	if endpoint == "" {
		return field.ErrorList{field.Required(fldPath, "keystoneEndpoint must be set (the Keystone public endpoint URL)")}
	}
	return validation.EndpointURL(fldPath, endpoint)
}

// APIPodSelector returns the pod selector of the dashboard Deployment of the
// Horizon named name, which the labelSelector of every custom topology spread
// constraint must equal. The ControlPlane reads it to complete the spread
// constraints it projects.
func APIPodSelector(name string) map[string]string {
	return naming.SelectorLabels(AppName, name)
}
