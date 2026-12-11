// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// The projected Horizon CR is named "{controlplane.Name}-horizon" — the same
// deterministic, collision-free naming convention as the Keystone child (see
// keystoneNameSuffix) — and lives in cp.HorizonNamespace(): the ControlPlane's
// own namespace by default, or the one services.horizon.namespace assigns.
const horizonNameSuffix = "-horizon"

// defaultHorizonRepository is the canonical dashboard image repository; the
// tag is derived from spec.openStackRelease unless
// spec.services.horizon.image overrides the whole image reference.
const defaultHorizonRepository = "ghcr.io/c5c3/horizon"

// defaultHorizonSecretKeyName / defaultHorizonSecretKeyKey identify the
// Django SECRET_KEY Secret the projection defaults to when
// spec.services.horizon.secretKeyRef is nil. The default is the
// kind-infrastructure shim (deploy/overlays/kind/infrastructure/
// horizon-secret-key-externalsecret.yaml), which is pinned to the default
// ControlPlane identity — multi-ControlPlane deployments must set
// secretKeyRef explicitly (documented on ServiceHorizonSpec).
//
// The reference is resolved NAMESPACE-LOCALLY by the horizon-operator, i.e. in
// cp.HorizonNamespace(). A dashboard placed in a namespace of its own therefore
// needs its SECRET_KEY material provisioned THERE — the shim Secret in the
// ControlPlane's namespace is not visible to it.
const (
	defaultHorizonSecretKeyName = "horizon-secret-key"
	defaultHorizonSecretKeyKey  = "secret-key"
)

// horizonDeletionAllowedAnnotation, when set to a truthy value on a
// ControlPlane, opts that ControlPlane in to tearing down a
// previously-projected Horizon child when spec.services.horizon is unset.
// Unlike the Keystone child, the dashboard is stateless (signed-cookie
// sessions, no database) so deletion loses no data — the preserve-by-default
// posture mirrors the Keystone annotation purely for a consistent operator
// UX: an accidental block drop never silently removes a running service.
// Deleting a dashboard with cache sessions (services.horizon.session) leaves
// its sessions in Memcached unused, where they expire.
const horizonDeletionAllowedAnnotation = "c5c3.io/allow-horizon-deletion"

// horizonName returns the deterministic name of the Horizon CR projected from
// the given ControlPlane (see horizonNameSuffix).
func horizonName(cp *c5c3v1alpha1.ControlPlane) string {
	return cp.Name + horizonNameSuffix
}

// horizonDeletionAllowed reports whether cp opts in to deleting its projected
// Horizon child when spec.services.horizon is unset, via a truthy
// horizonDeletionAllowedAnnotation. A missing, malformed, or non-truthy value
// means "preserve".
func horizonDeletionAllowed(cp *c5c3v1alpha1.ControlPlane) bool {
	allowed, err := strconv.ParseBool(cp.Annotations[horizonDeletionAllowedAnnotation])
	return err == nil && allowed
}

// reconcileHorizon projects spec.services.horizon into an owned Horizon CR
// and drives the HorizonReady condition.
//
// The sub-reconciler is GATED on KeystoneReady: the dashboard authenticates
// every login against the ControlPlane's Keystone child, so no Horizon CR is
// created until that child is ready. Once gated through, it create-or-updates
// the Horizon CR — cache DeepCopied from the shared infrastructure, the
// Keystone endpoint derived top-down (horizonKeystoneEndpoint) — and mirrors
// the child's Ready condition back into HorizonReady.
func (r *ControlPlaneReconciler) reconcileHorizon(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// spec.services.horizon is optional. When unset, this ControlPlane manages
	// no dashboard and reports HorizonReady as not-managed so the aggregate
	// Ready condition is not blocked (staged adoption). A previously-projected
	// child is preserved unless the ControlPlane opts in to deletion —
	// consistent with the Keystone annotation UX, though the dashboard itself
	// is stateless and deletion would lose no data.
	if cp.Spec.Services.Horizon == nil {
		message := "spec.services.horizon is unset; no Horizon dashboard is managed by this ControlPlane"
		if horizonDeletionAllowed(cp) {
			if err := r.deleteOrphanedHorizon(ctx, cp); err != nil {
				return ctrl.Result{}, err
			}
		} else {
			message += fmt.Sprintf("; any previously-projected Horizon child is preserved "+
				"(set annotation %s=true to allow deletion)", horizonDeletionAllowedAnnotation)
		}
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeHorizonReady,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: cp.Generation,
			Reason:             "HorizonNotManaged",
			Message:            message,
		})
		return ctrl.Result{}, nil
	}

	// Resolve the cache the dashboard actually talks to: its own dedicated instance
	// when it opted into one, the ControlPlane-wide shared one otherwise.
	//
	// Nil-safety fail-safe. The dashboard projection DeepCopies that cache, so an
	// unresolvable instance has nothing to project and the deref below would panic.
	// The validating webhook forbids services.horizon in External mode (the
	// dashboard needs its own External-mode design) and requires spec.infrastructure
	// otherwise, so an External-mode CR always returns at the HorizonNotManaged
	// early-exit above and this guard only fires for a webhook-bypassed CR.
	cache := effectiveHorizonCache(cp)
	if cache == nil {
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, nil
	}

	// Gate on KeystoneReady.
	if res, wait := deferUntilPrerequisitesReady(ctx, cp, conditionTypeHorizonReady, conditionTypeKeystoneReady); wait {
		return res, nil
	}

	// Resolve the Horizon image. spec.services.horizon.image overrides the
	// release-derived default when set.
	image := commonv1.ImageSpec{
		Repository: defaultHorizonRepository,
		Tag:        cp.Spec.OpenStackRelease,
	}
	if override := cp.Spec.Services.Horizon.Image; override != nil {
		image = *override
	}
	image = withControlPlanePullPolicy(cp, image)

	// Resolve the SECRET_KEY reference. spec.services.horizon.secretKeyRef
	// overrides the default-identity shim Secret when set.
	secretKeyRef := commonv1.SecretRefSpec{
		Name: defaultHorizonSecretKeyName,
		Key:  defaultHorizonSecretKeyKey,
	}
	if override := cp.Spec.Services.Horizon.SecretKeyRef; override != nil {
		secretKeyRef = *override
	}

	// Resolve the identity backends attached to the Keystone child. Their Ready
	// subset drives the login page's SSO choices and domain dropdown. A List
	// failure must stop the chain rather than silently project an empty
	// websso block, which would remove a working SSO button from the login page.
	backends, err := r.listIdentityBackends(ctx, cp)
	if err != nil {
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeHorizonReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: cp.Generation,
			Reason:             "IdentityBackendsUnavailable",
			Message:            fmt.Sprintf("listing identity backends for the Horizon projection: %v", err),
		})
		return ctrl.Result{}, err
	}

	// Place the child in the namespace assigned to the dashboard (the
	// ControlPlane's own unless services.horizon.namespace says otherwise). See
	// reconcileKeystone: a child outside the ControlPlane's namespace carries the
	// ownership labels instead of an owner reference.
	horizon := &horizonv1alpha1.Horizon{
		ObjectMeta: metav1.ObjectMeta{
			Name:      horizonName(cp),
			Namespace: cp.HorizonNamespace(),
		},
	}

	sizing, err := r.effectiveSizing(ctx, cp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolving sizing: %w", err)
	}
	var hzAPI *c5c3v1alpha1.HorizonAPISizingSpec
	if sizing.Horizon != nil {
		hzAPI = sizing.Horizon.API
	}

	// This projection is deliberately read-modify-write (controllerutil.
	// CreateOrUpdate) rather than the shared Server-Side Apply ProjectChild: the
	// mutate closure READS the fetched child's spec.websso/spec.multiDomain and
	// passes them to projectWebSSO/projectMultiDomain, which decide on them
	// while identity backends are attached but unhealthy: projectWebSSO retains
	// the current block, and projectMultiDomain keeps the LDAP-derived block
	// when the child carries an enabled one. That decision cannot be expressed
	// as a pure projection of cp.Spec, so this site keeps the read-modify-write
	// client path.
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, horizon, func() error {
		horizon.Spec.Image = image

		// Thread the service's target cluster onto the child verbatim (see the
		// Keystone projection). Assigning it inside the read-modify-write closure is
		// safe for the same reason it is safe under Server-Side Apply: both sides
		// freeze the value, so the update never carries a changed ref into the
		// child's CEL transition rule.
		horizon.Spec.TargetClusterRef = cp.Spec.Services.Horizon.TargetClusterRef.DeepCopy()

		// Point the dashboard at the SAME Memcached the ControlPlane provisioned for
		// it — its dedicated instance when it opted into one, the shared one
		// otherwise. DeepCopy (over a plain struct copy) is required because
		// CacheSpec carries a pointer ClusterRef and a Servers slice — a
		// shallow copy would alias cp.Spec (same rationale as the Keystone
		// projection).
		horizon.Spec.Cache = *cache.DeepCopy()

		// The shared CacheSpec.Backend is overloaded: infrastructure.cache.backend
		// carries the oslo.cache dogpile path Keystone consumes
		// (dogpile.cache.pymemcache), but the dashboard renders spec.cache.backend
		// verbatim as the Django CACHES backend, which must resolve to an
		// importable Django class. Projecting the dogpile path unchanged makes
		// Django raise InvalidCacheBackendError on the first cache access (the
		// login page the readiness/startup probes hit), so the pods never go
		// Ready. Override it to the Horizon Django default — the endpoint-bearing
		// fields (clusterRef/servers/replicas) DeepCopied above are the only parts
		// of the shared cache the dashboard actually needs. Assigning the
		// webhook-defaulted value (rather than clearing it) keeps the projection
		// idempotent so CreateOrUpdate does not churn each reconcile.
		horizon.Spec.Cache.Backend = horizonv1alpha1.DefaultCacheBackend

		// The Keystone endpoint is derived top-down from the ControlPlane
		// rather than read from the Keystone child's status — no machine
		// consumer reads status endpoints per the settled convention
		// (docs/contributing/adding-a-new-operator.md).
		horizon.Spec.KeystoneEndpoint = horizonKeystoneEndpoint(cp)

		horizon.Spec.SecretKeyRef = secretKeyRef

		// Project the ControlPlane's RESOLVED store selection onto the Horizon
		// child: the ControlPlane's explicit spec.secretStoreRef when set,
		// otherwise the operator-provisioned per-tenant store the child shares the
		// namespace with. The projected ref is always concrete, so the child never
		// falls back to its own shared-cluster-store default — the ControlPlane's
		// selection is authoritative.
		horizon.Spec.SecretStoreRef = effectiveControlPlaneStoreRefPtr(cp)

		// DeepCopy for the same aliasing reason as Cache above; a nil source
		// yields nil, clearing any previously-projected gateway so removal
		// tears the HTTPRoute down.
		horizon.Spec.Gateway = cp.Spec.Services.Horizon.Gateway.DeepCopy()

		// Project the resolved spec.sizing.horizon.api onto the dashboard
		// Deployment, the uWSGI counts and the autoscaling and
		// podDisruptionBudget blocks. Every field is assigned on the fetched
		// child whether set or not, so clearing a value on the ControlPlane
		// reverts the child instead of leaving the previously projected value
		// pinned (a lost update). The replica fallback, commonv1.DefaultReplicas,
		// is the constant the Horizon defaulting webhook applies, so no reconcile
		// churn results. spec.uwsgi always carries the thread count, the
		// sizing's or the Horizon default (horizonUWSGI). What stays unprojected
		// is the child's own: network policy, logging, the graceful-termination
		// timings, the rollout strategy and affinity.
		var deployment *c5c3v1alpha1.DeploymentSizingSpec
		var processes c5c3v1alpha1.ProcessSizingSpec
		var autoscaling *commonv1.AutoscalingSpec
		var budget *commonv1.PodDisruptionBudgetSpec
		if hzAPI != nil {
			deployment = &hzAPI.DeploymentSizingSpec
			processes = hzAPI.ProcessSizingSpec
			autoscaling = hzAPI.Autoscaling
			budget = hzAPI.PodDisruptionBudget
		}
		projectDeployment(&horizon.Spec.Deployment, sizing.PodPlacementSpec, deployment,
			commonv1.DefaultReplicas, horizonv1alpha1.APIPodSelector(horizon.Name))
		horizon.Spec.UWSGI = horizonUWSGI(processes)
		horizon.Spec.Autoscaling = autoscaling.DeepCopy()
		horizon.Spec.PodDisruptionBudget = budget.DeepCopy()

		// Project the dashboard's extraConfig verbatim. Horizon is flat Django
		// settings, not INI, so the global INI block never applies — only the
		// per-service block is projected, deep-copied so the child never aliases
		// cp.Spec. Assigned unconditionally, following the revert-on-clear
		// convention: a nil/empty source clears the child's block rather than
		// pinning the last projected value.
		horizon.Spec.ExtraConfig = deepCopyHorizonExtraConfig(cp.Spec.Services.Horizon.ExtraConfig)

		// Project the session block as written, deep-copied for the same
		// aliasing reason. Assigned unconditionally like extraConfig: removing
		// the block from the ControlPlane clears the child's, and a block set
		// by hand on the child is overwritten on the next pass.
		horizon.Spec.Session = cp.Spec.Services.Horizon.Session.DeepCopy()

		// Project the federated-login surface from the Ready backends.
		// Detaching the last backend clears the block so the login page reverts
		// to local credentials rather than keeping a dead SSO button pinned on
		// the child; a backend that is merely unhealthy retains it (see
		// projectWebSSO / projectMultiDomain). An enabled
		// services.horizon.multiDomain is projected first and replaces the
		// LDAP-derived multiDomain block.
		horizon.Spec.WebSSO = projectWebSSO(ctx, cp, backends, horizon.Spec.WebSSO)
		horizon.Spec.MultiDomain = projectMultiDomain(ctx, cp, backends, horizon.Spec.MultiDomain)

		return claimChildOwnership(r.Client, cp, horizon, r.Scheme)
	}); err != nil {
		reason := "HorizonError"
		message := fmt.Sprintf("create-or-update Horizon: %v", err)
		// An Invalid (HTTP 422) rejection from the Horizon API server means
		// the projected spec violates a CRD/webhook rule — surface a
		// distinct, actionable reason so the wedge is diagnosable from the
		// condition instead of being buried under a generic HorizonError.
		if apierrors.IsInvalid(err) {
			reason = "HorizonProjectionRejected"
			message = fmt.Sprintf("Horizon API server rejected the projected spec; "+
				"reconcile the ControlPlane spec to a valid projection to recover: %v", err)
		}
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeHorizonReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: cp.Generation,
			Reason:             reason,
			Message:            message,
		})
		return ctrl.Result{}, err
	}

	// Mirror the child's Ready condition into HorizonReady. CreateOrUpdate leaves
	// the generation this projection produced in horizon, and only a Ready
	// reported for it counts.
	if !conditions.IsReadyAt(horizon.Status.Conditions, horizon.Generation) {
		logger.Info("Horizon CR not ready, requeuing", "horizon", horizon.Name)
		conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               conditionTypeHorizonReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: cp.Generation,
			Reason:             "WaitingForHorizon",
			Message:            horizonWaitingMessage(horizon),
		})
		return ctrl.Result{RequeueAfter: infraRequeueAfter}, nil
	}

	// A dropdown that omits the domain of a Ready LDAP backend locks that
	// backend's users out of a dashboard that is otherwise Ready. HorizonReady
	// stays True and names the domains, and a Warning event is emitted only when
	// that message is new: a repeat on every pass would spend the ControlPlane's
	// Warning event budget that the other Warnings on it share.
	reason, message := "HorizonReady", "Projected Horizon CR is ready"
	if unlisted := unlistedLDAPDomains(horizon.Spec.MultiDomain, backends); len(unlisted) > 0 {
		reason = "HorizonDomainNotListed"
		message = fmt.Sprintf("Projected Horizon CR is ready, but the services.horizon.multiDomain dropdown "+
			"omits the domain(s) %s of Ready LDAP identity backends; their users cannot log in to the dashboard",
			strings.Join(unlisted, ", "))
		if prev := conditions.GetCondition(cp.Status.Conditions, conditionTypeHorizonReady); prev == nil || prev.Message != message {
			r.Recorder.Event(cp, "Warning", reason, message)
		}
	}
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type:               conditionTypeHorizonReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: cp.Generation,
		Reason:             reason,
		Message:            message,
	})
	return ctrl.Result{}, nil
}

// horizonWaitingMessage is the HorizonReady message while the projected child
// is not Ready for its current generation, naming a Ready left from an earlier
// one and a child suspended by hand, which holds the change until resumed.
func horizonWaitingMessage(horizon *horizonv1alpha1.Horizon) string {
	if conditions.Observe(horizon.Status.Conditions, conditionTypeReady, horizon.Generation) != conditions.ObservationStale {
		return fmt.Sprintf("Horizon %q is not ready", horizon.Name)
	}
	message := fmt.Sprintf("Horizon %q has not reported Ready for generation %d yet", horizon.Name, horizon.Generation)
	if conditions.IsTrueAt(horizon.Status.Conditions, commonreconcile.ConditionTypeSuspended, horizon.Generation) {
		message += "; the child is suspended by spec.suspend"
	}
	return message
}

// projectWebSSO decides what to write onto the Horizon child's spec.websso.
// current is the block already carried by the fetched child.
//
// Ready OIDC backends produce the block. When none is Ready the block is
// cleared — UNLESS backends are still attached, in which case current is
// retained: an unhealthy backend has not un-provisioned Keystone's federation
// objects, so the SSO button still completes, and clearing the block would roll
// the dashboard twice (once on the demotion, once on recovery) for nothing.
// Only a genuine detach, or a ControlPlane spec that no longer carries the
// browser-facing endpoints the hand-off needs, clears it. The endpoints are
// checked first, so no retention outlives them.
//
// An OIDC backend whose Ready predates its current spec retains current too,
// whatever its peers report: rebuilding before it confirms the edit would roll
// the dashboard twice for choices Keystone may not carry yet.
func projectWebSSO(
	ctx context.Context,
	cp *c5c3v1alpha1.ControlPlane,
	backends []keystonev1alpha1.KeystoneIdentityBackend,
	current *horizonv1alpha1.WebSSOSpec,
) *horizonv1alpha1.WebSSOSpec {
	keystoneURL := webSSOKeystoneURL(ctx, cp, backends)
	if keystoneURL == "" {
		return nil
	}
	if backendsPendingReady(backends, keystonev1alpha1.IdentityBackendTypeOIDC) {
		log.FromContext(ctx).Info("an OIDC identity backend has not reported Ready for its current generation yet; "+
			"retaining the dashboard's websso block until it does",
			"retained", current != nil)
		return current
	}
	if websso := horizonWebSSO(ctx, keystoneURL, backends); websso != nil {
		return websso
	}
	if backendsAwaitingReady(backends, keystonev1alpha1.IdentityBackendTypeOIDC) {
		log.FromContext(ctx).Info("OIDC identity backends are attached but none is Ready; "+
			"retaining the dashboard's websso block rather than rolling the Horizon Deployment",
			"retained", current != nil)
		return current
	}
	return nil
}

// projectMultiDomain decides what to write onto the Horizon child's
// spec.multiDomain. current is the block already carried by the fetched child.
//
// An enabled services.horizon.multiDomain wins and is projected as written
// (controlPlaneMultiDomain), even as a dropdown that omits the domain of a
// Ready LDAP backend; reconcileHorizon reports such domains on HorizonReady
// (unlistedLDAPDomains). Otherwise
// Ready LDAP backends produce the derived block (horizonMultiDomain). While
// LDAP backends are attached but none is Ready, the derived block is kept when
// the child carries an enabled block (same reasoning as projectWebSSO), and nil
// is projected otherwise.
//
// The kept block is the derived one, never current verbatim: current may be a
// ControlPlane block the user has just removed, and retaining it would pin its
// dropdown and choices on the child for as long as the LDAP backend stays
// unhealthy.
func projectMultiDomain(
	ctx context.Context,
	cp *c5c3v1alpha1.ControlPlane,
	backends []keystonev1alpha1.KeystoneIdentityBackend,
	current *horizonv1alpha1.MultiDomainSpec,
) *horizonv1alpha1.MultiDomainSpec {
	if md := controlPlaneMultiDomain(cp); md != nil {
		return md
	}
	if md := horizonMultiDomain(backends); md != nil {
		return md
	}
	if backendsAwaitingReady(backends, keystonev1alpha1.IdentityBackendTypeLDAP) {
		keepDerived := current != nil && current.Enabled
		log.FromContext(ctx).Info("LDAP identity backends are attached but none is Ready; "+
			"keeping the LDAP-derived multiDomain block while the child carries an enabled one",
			"keptDerivedBlock", keepDerived)
		if keepDerived {
			return ldapDerivedMultiDomain()
		}
	}
	return nil
}

// unlistedLDAPDomains returns the domains of the Ready LDAP backends that the
// projected block's dropdown does not list, sorted and without duplicates. It
// returns nil when md is nil or has no dropdown. The dropdown replaces the
// LDAP-derived free-text field, and Django rejects a domain outside
// OPENSTACK_KEYSTONE_DOMAIN_CHOICES, so the users of such a backend cannot log
// in to the dashboard. The validating webhook cannot catch this: backends
// attach after the ControlPlane is admitted.
func unlistedLDAPDomains(
	md *horizonv1alpha1.MultiDomainSpec,
	backends []keystonev1alpha1.KeystoneIdentityBackend,
) []string {
	if md == nil || !md.DomainDropdown {
		return nil
	}
	var unlisted []string
	for i := range backends {
		b := &backends[i]
		if b.Spec.Type != keystonev1alpha1.IdentityBackendTypeLDAP || !conditions.IsReadyAt(b.Status.Conditions, b.Generation) {
			continue
		}
		listed := slices.ContainsFunc(md.DomainChoices, func(c horizonv1alpha1.DomainChoice) bool {
			return c.Name == b.Spec.Domain.Name
		})
		if !listed {
			unlisted = append(unlisted, b.Spec.Domain.Name)
		}
	}
	slices.Sort(unlisted)
	return slices.Compact(unlisted)
}

// controlPlaneMultiDomain returns the ControlPlane's own
// services.horizon.multiDomain block when it is enabled, and nil when it is
// absent or disabled: a disabled block equals no block and leaves the LDAP
// derivation in place.
//
// The block is deep-copied so the child never aliases cp.Spec. An empty
// defaultDomain is resolved by the Horizon defaulter's own
// DefaultMultiDomain, so CreateOrUpdate does not rewrite the child on every
// pass.
func controlPlaneMultiDomain(cp *c5c3v1alpha1.ControlPlane) *horizonv1alpha1.MultiDomainSpec {
	hz := cp.Spec.Services.Horizon
	if hz == nil || hz.MultiDomain == nil || !hz.MultiDomain.Enabled {
		return nil
	}
	md := hz.MultiDomain.DeepCopy()
	horizonv1alpha1.DefaultMultiDomain(md)
	return md
}

// maxProjectedFederationChoices bounds the federated entries the projection
// emits. The Horizon CRD caps websso.choices at 17 items — 16 federated plus
// the leading local-credentials fallback — and websso.idpMapping at 16
// properties. Nothing bounds how many KeystoneIdentityBackend CRs attach to
// one Keystone, so without this cap the 17th Ready OIDC backend would make the
// API server reject the projected child and wedge every later Horizon change
// (image bump, replica count, secret rotation) behind a failing CreateOrUpdate.
// Dropping the excess keeps the projection converging; the dropped backends are
// logged rather than silently discarded.
const maxProjectedFederationChoices = 16

// horizonWebSSO builds the Horizon child's spec.websso from the Ready OIDC
// backends attached to the Keystone child. It returns nil when none are Ready,
// so the dashboard renders no WEBSSO_* settings at all and the login page shows
// the plain credentials form.
//
// keystoneURL is the one webSSOKeystoneURL resolved: projectWebSSO projects no
// block at all when the ControlPlane cannot complete a WebSSO hand-off,
// even though backends are Ready. The hand-off needs two endpoints the backends
// know nothing about: a trusted dashboard origin (trustedDashboards), without
// which Keystone bounces the browser with "… is not a trusted dashboard host"
// only AFTER the user has entered their corporate credentials; and a
// browser-facing Keystone URL (keystonePublicEndpoint), without which the SSO
// redirect targets a cluster-local DNS name the browser cannot resolve. A
// button that can never complete is worse than no button, so both are
// prerequisites for offering one.
//
// The credentials fallback leads the choice list — the same entry the Horizon
// defaulting webhook would prepend — so enabling SSO never locks out local or
// LDAP-domain accounts, and so the login page opens on the local form.
//
// KeystoneURL is the BROWSER-facing endpoint (keystonePublicEndpoint), not the
// cluster-local one the dashboard's own Django backend talks to: the SSO
// redirect is followed by the user's browser.
func horizonWebSSO(ctx context.Context, keystoneURL string, backends []keystonev1alpha1.KeystoneIdentityBackend) *horizonv1alpha1.WebSSOSpec {
	federated := readyFederationBackends(backends)
	if len(federated) == 0 {
		return nil
	}

	if len(federated) > maxProjectedFederationChoices {
		dropped := make([]string, 0, len(federated)-maxProjectedFederationChoices)
		for i := maxProjectedFederationChoices; i < len(federated); i++ {
			dropped = append(dropped, federated[i].Name)
		}
		log.FromContext(ctx).Info("More Ready OIDC identity backends than the Horizon websso block can carry; dropping the excess",
			"max", maxProjectedFederationChoices, "dropped", dropped)
		federated = federated[:maxProjectedFederationChoices]
	}

	choices := []horizonv1alpha1.WebSSOChoice{{
		ID:    horizonv1alpha1.DefaultWebSSOLocalChoiceID,
		Label: horizonv1alpha1.DefaultWebSSOLocalChoiceLabel,
	}}
	mapping := make(map[string]horizonv1alpha1.WebSSOIDPTarget, len(federated))
	for i := range federated {
		b := &federated[i]
		id := webSSOChoiceID(b)
		choices = append(choices, horizonv1alpha1.WebSSOChoice{
			ID:    id,
			Label: b.EffectiveIdentityProviderName(),
		})
		mapping[id] = horizonv1alpha1.WebSSOIDPTarget{
			IdentityProvider: b.EffectiveIdentityProviderName(),
			Protocol:         b.EffectiveProtocolID(),
		}
	}

	return &horizonv1alpha1.WebSSOSpec{
		Enabled:       true,
		Choices:       choices,
		IDPMapping:    mapping,
		InitialChoice: horizonv1alpha1.DefaultWebSSOLocalChoiceID,
		KeystoneURL:   keystoneURL,
	}
}

// webSSOKeystoneURL returns the browser-facing Keystone URL the WebSSO hand-off
// redirects to, or "" when cp lacks either endpoint the hand-off needs (see
// horizonWebSSO). It logs the gap while OIDC backends are attached, whose SSO
// choices the missing endpoints withhold.
func webSSOKeystoneURL(ctx context.Context, cp *c5c3v1alpha1.ControlPlane, backends []keystonev1alpha1.KeystoneIdentityBackend) string {
	keystoneURL := keystonePublicEndpoint(cp.Spec.Services.Keystone)
	if len(trustedDashboards(cp)) > 0 && keystoneURL != "" {
		return keystoneURL
	}
	if slices.ContainsFunc(backends, func(b keystonev1alpha1.KeystoneIdentityBackend) bool {
		return b.Spec.Type == keystonev1alpha1.IdentityBackendTypeOIDC
	}) {
		log.FromContext(ctx).Info("OIDC identity backends are attached, but the WebSSO hand-off has no browser-facing endpoints; "+
			"omitting the login page's SSO choices",
			"readyBackends", len(readyFederationBackends(backends)),
			"trustedDashboardOrigin", cp.Spec.Services.Horizon.DerivedPublicEndpoint(),
			"keystoneURL", keystoneURL)
	}
	return ""
}

// horizonMultiDomain builds the Horizon child's spec.multiDomain once any LDAP
// backend is Ready. It returns nil while none are: without a domain-backed
// identity source there is no second domain to name, and the login form
// authenticates against the default domain.
//
// It deliberately does NOT populate domainChoices / domainDropdown. Upstream
// openstack_auth swaps the login form's free-text domain field for a select
// bounded by OPENSTACK_KEYSTONE_DOMAIN_CHOICES, and Django then rejects every
// domain outside that list. The operator only ever sees the LDAP-backed
// domains, so a dropdown built from them would lock out every user of a domain
// it cannot enumerate — a SQL-backed domain populated out-of-band, or the
// domain an OIDC backend targets. Attaching one LDAP backend must not take
// those users' logins away, so the form keeps its free-text domain field. An
// operator who has enumerated every domain declares a dropdown on
// services.horizon.multiDomain instead.
func horizonMultiDomain(backends []keystonev1alpha1.KeystoneIdentityBackend) *horizonv1alpha1.MultiDomainSpec {
	if !hasReadyDomainBackend(backends) {
		return nil
	}
	return ldapDerivedMultiDomain()
}

// ldapDerivedMultiDomain is the block the LDAP derivation projects: the free-text
// domain field, defaulting to the domain "Default".
func ldapDerivedMultiDomain() *horizonv1alpha1.MultiDomainSpec {
	return &horizonv1alpha1.MultiDomainSpec{
		Enabled:       true,
		DefaultDomain: horizonv1alpha1.DefaultMultiDomainDefaultDomain,
	}
}

// horizonKeystoneEndpoint returns the Keystone endpoint URL projected into
// the Horizon child's spec.keystoneEndpoint. OPENSTACK_KEYSTONE_URL is consumed
// server-side by the dashboard's Django backend, not by the browser, so what
// the dashboard pods can reach decides it — which is the cluster the dashboard
// is placed on against the one Keystone runs on, the rule keystoneEndpointFor
// holds for every service. Getting it wrong here breaks every login with
// "Unable to establish connection to keystone endpoint".
func horizonKeystoneEndpoint(cp *c5c3v1alpha1.ControlPlane) string {
	return keystoneEndpointFor(cp, cp.HorizonTargetClusterRef())
}

// deepCopyHorizonExtraConfig returns an independent copy of the dashboard's
// flat Django extraConfig block so the projected child never aliases cp.Spec: a
// shared map (or a shared JSON value's Raw bytes) would let a later mutation of
// the child leak back into the ControlPlane spec. A nil or empty source yields
// nil, so an absent block projects an absent field rather than an empty map.
func deepCopyHorizonExtraConfig(src map[string]apiextensionsv1.JSON) map[string]apiextensionsv1.JSON {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]apiextensionsv1.JSON, len(src))
	for k, v := range src {
		out[k] = *v.DeepCopy()
	}
	return out
}

// deleteOrphanedHorizon removes a previously-projected Horizon child when
// spec.services.horizon is unset AND the ControlPlane has opted in to
// deletion via horizonDeletionAllowedAnnotation (the caller gates this). It is
// only deleted when this ControlPlane still owns it — by owner reference in its
// own namespace, by the ownership labels in a service namespace, where no owner
// reference is possible; DeletePropagationBackground lets
// Kubernetes garbage-collect the dashboard's own children (Deployment,
// Service, ConfigMaps) behind it. Not-found and an externally-owned collision
// are both treated as nothing to do.
func (r *ControlPlaneReconciler) deleteOrphanedHorizon(ctx context.Context, cp *c5c3v1alpha1.ControlPlane) error {
	child := &horizonv1alpha1.Horizon{
		ObjectMeta: metav1.ObjectMeta{Name: horizonName(cp), Namespace: cp.HorizonNamespace()},
	}
	return commonreconcile.DeleteOrphanedChildFunc(ctx, r.Client, child, func(live client.Object) bool {
		return isControlPlaneChild(live, cp)
	})
}
