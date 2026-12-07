// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package controller implements the Horizon reconciler.
//
// Horizon is the deliberately thin operator profile: a stateless Django/WSGI
// dashboard with no database, message bus, fernet, bootstrap, or upgrade
// machinery. A CR that keeps its children on the management cluster carries no
// finalizer either: every owned resource is namespace-scoped and
// garbage-collected via ownerReferences when the CR is deleted. Only a CR that
// projects onto a target cluster is finalized, because no garbage collection
// cascade crosses a cluster boundary and the operator has to delete those
// children itself.
package controller

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	"github.com/c5c3/cobaltcore/internal/common/bootstrap"
	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/gateway"
	"github.com/c5c3/cobaltcore/internal/common/healthcheck"
	"github.com/c5c3/cobaltcore/internal/common/lifecycle"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	"github.com/c5c3/cobaltcore/internal/common/watch"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
)

// HorizonSecretNameIndexKey is the field-indexer key under which Horizon CRs
// are indexed by their referenced Secret name (spec.secretKeyRef.name). Used
// by SetupWithManager to register the indexer and by secretToHorizonMapper to
// perform an O(1) reverse lookup instead of an unfiltered List of all Horizon
// CRs in the namespace.
// #nosec G101 -- field-indexer key (a JSONPath-like field selector), not a credential.
const HorizonSecretNameIndexKey = "spec.secretRefs.name"

// horizonSecretNameExtractor is the controller-runtime IndexerFunc registered
// under HorizonSecretNameIndexKey. It returns the non-empty Secret name
// referenced by a Horizon CR — currently only spec.secretKeyRef.name — so the
// field indexer can resolve a Secret event to the referencing CR(s).
func horizonSecretNameExtractor(obj client.Object) []string {
	h, ok := obj.(*horizonv1alpha1.Horizon)
	if !ok {
		// controller-runtime should never call us with the wrong type; a nil
		// return is safer than a panic if it ever does.
		return nil
	}
	if name := h.Spec.SecretKeyRef.Name; name != "" {
		return []string{name}
	}
	return nil
}

// registerSecretNameIndex registers the Horizon field indexer under
// HorizonSecretNameIndexKey with the given FieldIndexer.
func registerSecretNameIndex(ctx context.Context, indexer client.FieldIndexer) error {
	return watch.RegisterSecretNameIndex(ctx, indexer, &horizonv1alpha1.Horizon{}, HorizonSecretNameIndexKey, horizonSecretNameExtractor)
}

// subConditionTypes lists the condition types set by individual sub-reconcilers.
// The Ready condition is True only when all of these are True.
var subConditionTypes = []string{
	"SecretsReady",
	conditionTypeConfigReady,
	"DeploymentReady",
	conditionTypeHTTPRouteReady,
	conditionTypeHorizonAPIReady,
	"HPAReady",
	"VPAReady",
	conditionTypeNetworkPolicyReady,
}

// HorizonReconciler reconciles a Horizon object.
type HorizonReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	HTTPClient HTTPDoer

	// Recorder emits Kubernetes events for the Horizon CR (the extraConfig
	// ownership guard's Warning event). Wired from
	// mgr.GetEventRecorderFor in main.go; tests use record.NewFakeRecorder.
	Recorder record.EventRecorder

	// Resolver resolves the target cluster a Horizon CR names in
	// spec.targetClusterRef into the client its children are read and written
	// with. Nil means always-local: every CR keeps its children on the
	// management cluster, which is what single-cluster tests and deployments
	// want.
	Resolver commonmulticluster.ClusterResolver

	// OperatorNamespace is the Namespace the operator Pod runs in (resolved at
	// startup by bootstrap.DetectOperatorNamespace). reconcileNetworkPolicy
	// appends an ingress peer for this Namespace so the operator's own health
	// check can reach the dashboard on TCP 8080. Empty when the namespace
	// could not be determined, in which case no operator-namespace peer is
	// added.
	OperatorNamespace string

	// NamespaceScoped is true when the operator runs with --namespace. A Role
	// cannot grant the cluster-scoped ClusterSecretStore, so its watch leg is
	// then not registered and reconcileSecrets refuses a CR whose effective
	// store is cluster-scoped with ClusterSecretStoreUnsupported instead of
	// reading it. The zero value is the cluster-wide operator.
	NamespaceScoped bool

	// apiReader is set during SetupWithManager from mgr.GetAPIReader(): a
	// direct, uncached reader. reconcileDeployment latches the two-phase
	// narrowing of the dashboard Service selector on the live Service, and the
	// informer cache can still hold the pre-narrowing state right after the
	// narrowing write — a latch decided from it could widen the selector back.
	// Nil in unit tests that construct the reconciler without a manager; those
	// fall back to the (read-your-writes) fake client.
	apiReader client.Reader

	// gatewayAPIAvailable is set during SetupWithManager from the
	// management cluster's RESTMapper and indicates whether the
	// gateway.networking.k8s.io/v1 HTTPRoute CRD is installed there. Two
	// consumers read it: the local HTTPRoute watch leg, which
	// SetupWithManager skips when false so the controller does not crash on
	// a missing kind, and commonmulticluster.ChildrenServeKind, which
	// answers with it for local children while probing the target cluster's
	// RESTMapper for remote ones. reconcileHTTPRoute takes that verdict and
	// surfaces a clear HTTPRouteReady=False condition if the user
	// nonetheless sets spec.gateway.
	gatewayAPIAvailable bool

	// vpaAvailable is set during SetupWithManager from the management
	// cluster's RESTMapper and reports whether it serves the
	// autoscaling.k8s.io/v1 VerticalPodAutoscaler kind. It gates the local VPA
	// watch leg and answers commonmulticluster.ChildrenServeKind for local
	// children, so reconcileVPA reports VPAReady=False/VPANotInstalled for an
	// opt-in on a cluster without the VPA.
	vpaAvailable bool

	// memcachedAvailable is set during SetupWithManager from the management
	// cluster's RESTMapper and reports whether it serves the
	// memcached.c5c3.io/v1beta1 Memcached kind. It gates the Memcached watch,
	// which re-renders local_settings.py when status.serverList changes.
	// Without the kind no leg is registered, and a managed cache renders the
	// Service name until a Memcached publishes a list.
	memcachedAvailable bool

	// MaxConcurrentReconciles bounds how many Horizon CRs reconcile
	// concurrently. It is threaded from the --max-concurrent-reconciles flag
	// (see internal/common/bootstrap) and applied to the controller's
	// controller.Options in SetupWithManager. A value <= 0 falls back to
	// bootstrap.DefaultMaxConcurrentReconciles inside
	// bootstrap.ControllerOptions.
	MaxConcurrentReconciles int

	// healthProbeCache memoizes the last successful login-page probe per CR
	// (shared TTL probe cache) so a steady-state reconcile does not fire a
	// synchronous HTTP GET on every pass. A cache hit re-upserts
	// HorizonAPIReady=True without probing; any probe error or non-2xx evicts
	// the entry.
	healthProbeCache healthcheck.ProbeCache
}

// httpRouteGVK identifies the HTTPRoute kind the operator would watch when
// Gateway API is installed. Availability is probed at setup time via the
// shared gateway.IsGVKAvailable RESTMapper probe.
var httpRouteGVK = schema.GroupVersionKind{
	Group:   gatewayv1.GroupVersion.Group,
	Version: gatewayv1.GroupVersion.Version,
	Kind:    "HTTPRoute",
}

// HorizonRemoteChildKinds are the kinds a Horizon CR projects into the namespace
// of the target cluster it names, and the kinds reconcileDeleteRemoteChildren
// sweeps by ownership label when that CR is deleted. Nothing on the target
// cluster collects them, so a kind missing from this list is a kind that keeps
// running after its CR is gone.
//
// The list is cross-checked against the create verbs of the kubebuilder RBAC
// markers on this controller below: the operator can only leave behind what it
// is allowed to create. It is the shortest of the operators' lists, because
// horizon composes no Secret, Job, CronJob, or MariaDB CR — it reads the
// SECRET_KEY Secret that ESO materializes rather than writing one.
var HorizonRemoteChildKinds = []schema.GroupVersionKind{
	appsv1.SchemeGroupVersion.WithKind("Deployment"),
	corev1.SchemeGroupVersion.WithKind("Service"),
	corev1.SchemeGroupVersion.WithKind("ConfigMap"),
	policyv1.SchemeGroupVersion.WithKind("PodDisruptionBudget"),
	autoscalingv2.SchemeGroupVersion.WithKind("HorizontalPodAutoscaler"),
	deployment.VPAGVK,
	networkingv1.SchemeGroupVersion.WithKind("NetworkPolicy"),
	httpRouteGVK,
}

// Unexercised by the e2e suites; used by internal/common/reconcile/finalizer.go:27 (EnsureFinalizer) to update horizons.
// +kubebuilder:rbac:groups=horizon.openstack.c5c3.io,resources=horizons,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=horizon.openstack.c5c3.io,resources=horizons/status,verbs=get;update
// Unexercised by the e2e suites; used by internal/common/apply/apply.go:86 (ensureObject) to update horizons/finalizers.
// +kubebuilder:rbac:groups=horizon.openstack.c5c3.io,resources=horizons/finalizers,verbs=update
// Unexercised by the e2e suites; used by internal/common/deployment/deployment.go:54 (EnsureDeployment) to delete deployments.
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;patch;delete
// Unexercised by the e2e suites; used by operators/horizon/internal/controller/reconcile_deployment.go:126 (reconcileDeployment) to delete services.
// +kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;create;delete
// The Django SECRET_KEY Secret is ESO-managed; the operator only reads it to
// gate readiness and digest the key material for the rollout annotation.
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch
// Required to read status.serverList of the Memcached spec.cache.clusterRef
// names (an uncached Get) and to re-render local_settings.py when the list
// changes.
// +kubebuilder:rbac:groups=memcached.c5c3.io,resources=memcacheds,verbs=get;list;watch
// Unexercised by the e2e suites; used by internal/common/config/ownership.go:154 (RecordExtraConfigHealth) to patch events.
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
// Unexercised by the e2e suites; used by operators/horizon/internal/controller/reconcile_deployment.go:132 (reconcileDeployment) to delete poddisruptionbudgets.
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;patch;delete
// Unexercised by the e2e suites; used by internal/common/deployment/vpa_flow.go:190 (ReconcileVPAs) to create and patch verticalpodautoscalers.
// Unexercised by the e2e suites; used by internal/common/deployment/vpa_flow.go:213 (ReconcileVPAs) to delete verticalpodautoscalers.
// Unexercised by the e2e suites; used by operators/horizon/internal/controller/horizon_controller.go:551 (SetupWithManager) to list and watch verticalpodautoscalers.
// +kubebuilder:rbac:groups=autoscaling.k8s.io,resources=verticalpodautoscalers,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;patch;delete
// Required to create, patch and delete HTTPRoutes that expose the dashboard externally.
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;patch;delete
// Required so the operator can observe the Accepted condition set by the
// upstream Gateway controller and reflect it in HTTPRouteReady.
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes/status,verbs=get
// The SECRET_KEY ExternalSecret is user/infrastructure-provided; the operator
// only consults it to attribute a not-synced Secret in SecretsReady messages.
// Unexercised by the e2e suites; used by internal/common/secrets/secrets.go:68 (WaitForExternalSecret) to list and watch externalsecrets.
// +kubebuilder:rbac:groups=external-secrets.io,resources=externalsecrets,verbs=get;list;watch
// Required so the operator can observe the selected store's Ready condition
// and reflect upstream secret-backend (OpenBao) outages in SecretsReady. A
// Horizon selects either the shared cluster-scoped ClusterSecretStore
// (default) or a namespaced SecretStore via spec.secretStoreRef, so both kinds
// must be watchable.
// +kubebuilder:rbac:groups=external-secrets.io,resources=clustersecretstores;secretstores,verbs=get;list;watch
// Required for the webhook to validate that spec.priorityClassName references
// an existing PriorityClass at admission time.
// Unexercised by the e2e suites; used by internal/common/validation/validation.go:312 (PriorityClassExists) to get priorityclasses.
// +kubebuilder:rbac:groups=scheduling.k8s.io,resources=priorityclasses,verbs=get

// Reconcile runs the shared service lifecycle around the Horizon pipeline.
// r.Client reads the Horizon CR on the management cluster; the hooks receive
// the target cluster's client for a placed CR, or r.Client for a local one.
//
// Horizon installs no finalizer of its own. A CR that keeps its children on
// the management cluster carries none at all and leaves etcd on the Delete,
// so the pass that finds it gone is the only one that sees the deletion: that
// pass drops its health-probe cache entry. A placed CR carries the
// remote-children finalizer, which the sweep releases once the projection is
// deleted.
func (r *HorizonReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	driver := lifecycle.Service[*horizonv1alpha1.Horizon, horizonv1alpha1.HorizonStatus]{
		Client:          r.Client,
		Resolver:        r.Resolver,
		Recorder:        r.Recorder,
		Skeleton:        horizonSkeleton,
		TargetCondition: "SecretsReady",
		Fields: func(h *horizonv1alpha1.Horizon) lifecycle.Fields[horizonv1alpha1.HorizonStatus] {
			return lifecycle.Fields[horizonv1alpha1.HorizonStatus]{
				Target:             h.Spec.TargetClusterRef,
				Suspended:          h.Spec.Suspend,
				Status:             &h.Status,
				CopyStatus:         h.Status.DeepCopy,
				ObservedGeneration: &h.Status.ObservedGeneration,
			}
		},
		Sync:  r.reconcileService,
		Sweep: r.reconcileDeleteRemoteChildren,
		OnNotFound: func(req ctrl.Request) {
			r.evictHealthProbe(req.NamespacedName)
		},
	}
	return driver.Reconcile(ctx, req, &horizonv1alpha1.Horizon{})
}

// reconcileService runs the sub-reconciler pipeline. Steps are attempted in
// dependency order; the first to return a non-zero result or an error
// short-circuits the chain, and the lifecycle persists the conditions and the
// requeue/error on every exit path.
func (r *HorizonReconciler) reconcileService(ctx context.Context, children client.Client, horizon *horizonv1alpha1.Horizon) (ctrl.Result, error) {
	var configMapName string
	// secretKeyHash is the SHA-256 digest of the Django SECRET_KEY material
	// produced by reconcileSecrets; it is threaded to reconcileDeployment as a
	// pod-template annotation so a rotated key rolls the Deployment (the key
	// is env-var-consumed, not volume-mounted, so it only takes effect on a
	// Pod restart).
	var secretKeyHash string
	pipeline := []commonreconcile.Step{
		// reconcileNetworkPolicy builds the policy from the spec alone, so it runs
		// first: the dashboard pods it selects always start under the policy the
		// current spec requests, even while a rollout is in flight.
		{Name: "NetworkPolicy", Fn: func(ctx context.Context) (ctrl.Result, error) {
			return r.reconcileNetworkPolicy(ctx, children, horizon)
		}},
		{Name: "Secrets", Fn: func(ctx context.Context) (ctrl.Result, error) {
			var (
				res ctrl.Result
				err error
			)
			res, secretKeyHash, err = r.reconcileSecrets(ctx, children, horizon)
			return res, err
		}},
		// reconcileConfig must run before Deployment, which mounts the
		// rendered local_settings.py ConfigMap. It returns (string, error)
		// rather than the standard (ctrl.Result, error): the wrapper captures
		// the ConfigMap name via closure and, on failure, flips
		// ConfigReady=False via markConfigFailed so the aggregate Ready cannot
		// stay stale-True at the new generation. A failure writes no ConfigMap
		// and never reaches Deployment, so the running pods keep the last
		// configuration that rendered.
		{Name: "Config", Fn: func(ctx context.Context) (ctrl.Result, error) {
			var err error
			configMapName, err = r.reconcileConfig(ctx, children, horizon)
			if err != nil {
				markConfigFailed(horizon, err)
			}
			return ctrl.Result{}, err
		}},
		// reconcileDeployment requeues until every replica runs the current pod
		// template, so nothing below runs during a rollout.
		{Name: "Deployment", Fn: func(ctx context.Context) (ctrl.Result, error) {
			return r.reconcileDeployment(ctx, children, horizon, configMapName, secretKeyHash)
		}},
		// Prune stale immutable ConfigMaps once the rollout has converged, so no
		// pod still mounts one of them. Uninstrumented (no sub_reconciler name);
		// a prune failure is a config-concern failure, so it flips
		// ConfigReady=False via markConfigFailed rather than leaving the
		// aggregate Ready stale-True.
		{Fn: func(ctx context.Context) (ctrl.Result, error) {
			if err := r.pruneStaleConfigMaps(ctx, children, horizon, configMapName); err != nil {
				markConfigFailed(horizon, err)
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}},
		// Once the Deployment/Service outputs are in place, HTTPRoute,
		// HealthCheck, HPA, and VPA have no inter-dependency: HTTPRoute needs the
		// backend Service, HealthCheck needs Status.Endpoint (both set by
		// reconcileDeployment above), and HPA and VPA target the Deployment.
		// Each member sets exactly one condition type, so they merge back
		// independently. The group self-instruments its members, so this
		// step carries no sub_reconciler name.
		{Fn: func(ctx context.Context) (ctrl.Result, error) {
			return r.reconcileParallelGroup(ctx, horizon, []commonreconcile.ParallelStep[*horizonv1alpha1.Horizon]{
				{
					Name:          "HTTPRoute",
					ConditionType: conditionTypeHTTPRouteReady,
					Fn: func(ctx context.Context, h *horizonv1alpha1.Horizon) (ctrl.Result, error) {
						return r.reconcileHTTPRoute(ctx, children, h)
					},
				},
				{
					Name:          "HealthCheck",
					ConditionType: conditionTypeHorizonAPIReady,
					Fn: func(ctx context.Context, h *horizonv1alpha1.Horizon) (ctrl.Result, error) {
						return r.reconcileHealthCheck(ctx, h)
					},
				},
				{
					Name:          "HPA",
					ConditionType: "HPAReady",
					Fn: func(ctx context.Context, h *horizonv1alpha1.Horizon) (ctrl.Result, error) {
						return r.reconcileHPA(ctx, children, h)
					},
				},
				{
					Name:          "VPA",
					ConditionType: "VPAReady",
					Fn: func(ctx context.Context, h *horizonv1alpha1.Horizon) (ctrl.Result, error) {
						return r.reconcileVPA(ctx, children, h)
					},
				},
			})
		}},
	}

	// A fully-successful chain is requeued for the probe-cache expiry, so the
	// next pass probes the API again.
	result, err := commonreconcile.RunPipeline(ctx, instrumenter.Instrument, pipeline)
	result = healthcheck.ScheduleReprobe(result, err, &r.healthProbeCache,
		client.ObjectKeyFromObject(horizon))
	return result, err
}

// reconcileDeleteRemoteChildren deletes everything this Horizon projected onto
// the target cluster it names, selected on the ownership labels Claim stamped on
// those objects, and releases the remote-children finalizer that held the CR in
// etcd for it, as commonreconcile.SweepRemoteChildren documents. A completed
// sweep also drops the CR's health-probe cache entry.
func (r *HorizonReconciler) reconcileDeleteRemoteChildren(ctx context.Context, children client.Client, horizon *horizonv1alpha1.Horizon) (ctrl.Result, error) {
	result, err := commonreconcile.SweepRemoteChildren(ctx, r.Client, r.Resolver, r.Recorder, r.Scheme,
		horizon, horizon.Spec.TargetClusterRef, children, HorizonRemoteChildKinds)
	if err == nil && result.IsZero() {
		r.evictHealthProbe(client.ObjectKeyFromObject(horizon))
	}
	return result, err
}

// horizonSkeleton bundles the shared controller-skeleton glue (Ready
// aggregation, no-op-skipping status writes, config-failure marking, and
// parallel-group execution) with horizon's sub-condition vocabulary and status
// accessor. Ready requires every sub-condition to be observed at the current
// generation, so a condition left over from an earlier spec cannot vouch for
// the new one. The wrapper methods below delegate to it.
var horizonSkeleton = commonreconcile.Skeleton[*horizonv1alpha1.Horizon, horizonv1alpha1.HorizonStatus]{
	RequireCurrentGeneration: true,
	SubConditionTypes:        subConditionTypes,
	Conditions:               func(h *horizonv1alpha1.Horizon) *[]metav1.Condition { return &h.Status.Conditions },
}

// markConfigFailed flips ConfigReady to False so a reconcileConfig or config
// prune failure cannot leave the aggregate Ready condition stale-True at the
// new ObservedGeneration.
func markConfigFailed(horizon *horizonv1alpha1.Horizon, err error) {
	horizonSkeleton.MarkFailed(horizon, conditionTypeConfigReady, conditionReasonConfigError, err)
}

// reconcileParallelGroup runs the given sub-reconcilers concurrently,
// delegating to commonreconcile.RunParallelGroup: each member operates on its
// own DeepCopy of the Horizon CR, conditions from every member — including
// those that succeeded before a peer failed — are merged back into the
// primary horizon, and on success the shortest non-zero RequeueAfter is
// returned. Members instrument individually via instrumenter.Instrument.
func (r *HorizonReconciler) reconcileParallelGroup(
	ctx context.Context,
	horizon *horizonv1alpha1.Horizon,
	subs []commonreconcile.ParallelStep[*horizonv1alpha1.Horizon],
) (ctrl.Result, error) {
	return horizonSkeleton.RunParallelGroup(ctx, horizon, instrumenter.Instrument, subs)
}

// SetupWithManager registers the HorizonReconciler with the controller manager.
func (r *HorizonReconciler) SetupWithManager(mgr mcmanager.Manager) error {
	local := mgr.GetLocalManager()

	// Detect whether the Gateway API CRD is installed. spec.gateway is
	// optional, so the operator must run on clusters without Gateway API.
	// Adding Owns(HTTPRoute) unconditionally would cause the controller to
	// fail at Start with "no matches for kind HTTPRoute" when the CRD is
	// missing, preventing every Horizon CR from being reconciled.
	var err error
	r.gatewayAPIAvailable, err = gateway.IsGVKAvailable(local.GetRESTMapper(), httpRouteGVK)
	if err != nil {
		return err
	}
	r.apiReader = local.GetAPIReader()
	setupLog := ctrl.Log.WithName("horizon-setup")
	if r.gatewayAPIAvailable {
		setupLog.Info("Gateway API detected; enabling HTTPRoute watch and reconciliation")
	} else {
		setupLog.Info("Gateway API not installed; HTTPRoute watch disabled, spec.gateway will be rejected via HTTPRouteReady condition")
	}

	// Detect the VerticalPodAutoscaler CRD: verticalAutoscaling is an opt-in,
	// so the operator must run on clusters without the VPA, where an
	// unconditional Owns would fail the controller at Start.
	r.vpaAvailable, err = gateway.IsGVKAvailable(local.GetRESTMapper(), deployment.VPAGVK)
	if err != nil {
		return err
	}
	if r.vpaAvailable {
		setupLog.Info("VerticalPodAutoscaler CRD detected; enabling VPA watch and reconciliation")
	} else {
		setupLog.Info("VerticalPodAutoscaler CRD not installed; VPA watch disabled, verticalAutoscaling will be reported through VPAReady")
	}

	// Detect the Memcached CRD: memcached-operator is optional, so the
	// operator must run on clusters without it, where an unconditional watch
	// would fail the controller at Start.
	r.memcachedAvailable, err = gateway.IsGVKAvailable(local.GetRESTMapper(), cache.MemcachedGVK)
	if err != nil {
		return err
	}
	if r.memcachedAvailable {
		setupLog.Info("Memcached CRD detected; enabling the Memcached watch")
	} else {
		setupLog.Info("Memcached CRD not installed; Memcached watch disabled, managed caches render the Service name")
	}

	// Register the Horizon field indexer before Watches so
	// secretToHorizonMapper can rely on it for its MatchingFields lookup. The
	// index goes on the LOCAL field indexer, not mgr's: with a provider
	// configured, the multicluster manager's field indexer registers against
	// the provider clusters, which hold no Horizon CR. Registration stays
	// local by contract: the indexes are on CR kinds, which exist on the
	// management cluster alone, and every request the watches emit is
	// pinned to that cluster (LocalRequests / RemoteRequests,
	// internal/common/multicluster/watch.go), so a remote event resolves to
	// its CR through the local cache. Registering on the fleet would fail
	// the engagement of every target cluster, because the kubeconfig
	// provider applies its stored indexes while engaging one.
	if err := registerSecretNameIndex(context.Background(), local.GetFieldIndexer()); err != nil {
		return err
	}

	// Every leg watching the management cluster carries both engage options
	// below; see their definition for why an unpinned leg would stop watching
	// it once a provider is configured.
	engageLocal := commonmulticluster.EngageLocalCluster
	engageNoProviders := commonmulticluster.EngageNoProviderClusters

	// Every leg watching a target cluster is engaged on all of them, not on the
	// ones some CR names, so it has to drop the events belonging to a CR that
	// projects somewhere else (see commonmulticluster.RemoteRequests).
	targets := commonmulticluster.TargetClusterOf(local.GetClient(),
		func(horizon *horizonv1alpha1.Horizon) *commonv1.TargetClusterRefSpec {
			return horizon.Spec.TargetClusterRef
		})

	b := mcbuilder.ControllerManagedBy(mgr).
		// Shared controller options: MaxConcurrentReconciles lets independent
		// CRs reconcile in parallel, and the tuned RateLimiter caps per-item
		// failure backoff at 30s (see bootstrap.TypedControllerOptions).
		WithOptions(bootstrap.TypedControllerOptions[mcreconcile.Request](r.MaxConcurrentReconciles)).
		// Filter the CR's own status-only updates so Status().Update does not
		// re-wake the controller (see watch.CRUpdatePredicate).
		For(&horizonv1alpha1.Horizon{}, mcbuilder.WithPredicates(watch.CRUpdatePredicate()), engageLocal, engageNoProviders).
		Owns(&appsv1.Deployment{}, engageLocal, engageNoProviders).
		Owns(&corev1.Service{}, engageLocal, engageNoProviders).
		Owns(&corev1.ConfigMap{}, engageLocal, engageNoProviders).
		Owns(&policyv1.PodDisruptionBudget{}, engageLocal, engageNoProviders).
		Owns(&autoscalingv2.HorizontalPodAutoscaler{}, engageLocal, engageNoProviders).
		Owns(&networkingv1.NetworkPolicy{}, engageLocal, engageNoProviders)

	if r.gatewayAPIAvailable {
		b = b.Owns(&gatewayv1.HTTPRoute{}, engageLocal, engageNoProviders)
	}

	// The recommender rewrites status.recommendation about once a minute; only
	// a spec change (drift from the applied VPA) wakes the CR.
	if r.vpaAvailable {
		b = b.Owns(&vpav1.VerticalPodAutoscaler{}, mcbuilder.WithPredicates(predicate.GenerationChangedPredicate{}),
			engageLocal, engageNoProviders)
	}

	// The same children, once more, on the clusters a CR can project onto. Owns
	// cannot see them: an owner reference does not cross a cluster boundary, so
	// the ownership labels are what maps a child back to its CR. The VPA leg
	// carries the same predicate as its local Owns; no other leg carries one,
	// mirroring what Owns admits locally.
	b, err = commonmulticluster.AddRemoteChildWatches(b, local.GetScheme(), &horizonv1alpha1.Horizon{},
		targets, HorizonRemoteChildKinds, map[schema.GroupVersionKind][]mcbuilder.WatchesOption{
			deployment.VPAGVK: {mcbuilder.WithPredicates(predicate.GenerationChangedPredicate{})},
		})
	if err != nil {
		return err
	}

	// Watch Secrets and map to the Horizon CRs that reference them.
	// The ESO-managed SECRET_KEY Secret is owned by the ExternalSecret
	// controller, not by the Horizon CR, so EnqueueRequestForOwner would
	// never match it. This MapFunc performs an indexed reverse lookup.
	b, err = commonmulticluster.AddInputWatch(b, local.GetScheme(), targets, &corev1.Secret{},
		secretToHorizonMapper(local.GetClient()))
	if err != nil {
		return err
	}

	// Watch the Memcached referenced by spec.cache.clusterRef so a changed
	// status.serverList re-renders local_settings.py at watch latency. No
	// predicate: the list lives in status, which a generation predicate drops.
	if r.memcachedAvailable {
		b, err = commonmulticluster.AddInputWatch(b, local.GetScheme(), targets, cache.NewMemcached(),
			memcachedToHorizonMapper(local.GetClient()))
		if err != nil {
			return err
		}
	}

	// Watch both the cluster-scoped ClusterSecretStore and the namespaced
	// SecretStore a Horizon can select via spec.secretStoreRef, so the
	// operator reflects upstream secret-backend outages in SecretsReady as
	// soon as ESO flips the selected store's Ready condition, rather than
	// waiting for the next periodic requeue. Each mapper enqueues only the
	// Horizons whose effective store ref matches the changed store.
	// Under --namespace the ClusterSecretStore leg is not registered: a Role
	// cannot grant the cluster-scoped kind, so its informer would never sync
	// and the manager would fail its cache sync at startup.
	b, err = secrets.AddStoreWatches(b, local.GetScheme(), targets, r.NamespaceScoped,
		local.GetClient(), storeToHorizonMapper)
	if err != nil {
		return err
	}

	return b.
		// The default wrapper turns an error matching
		// multicluster.ErrClusterNotFound into a successful reconcile. This
		// operator instead surfaces an unresolvable cluster as a
		// TargetClusterUnavailable condition and requeues, so the wrapper stays
		// off and the error semantics remain byte-identical to the classic
		// builder's.
		WithClusterNotFoundWrapper(false).
		Complete(commonmulticluster.LocalReconciler(r))
}
