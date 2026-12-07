// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Package gateway provides the Gateway API HTTPRoute scaffolding shared by
// the service operators: the CRD-availability probe (IsGVKAvailable), the
// route builder over the shared commonv1.GatewaySpec (BuildHTTPRoute), the
// parent-acceptance check (IsHTTPRouteAccepted), and the SSA ensure / delete
// helpers. The three-path reconcile flow (enabled / disabled / API-absent)
// and its condition vocabulary stay per-operator glue over these primitives.
package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/c5c3/cobaltcore/internal/common/apply"
	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// defaultHTTPRoutePath is the URL path prefix applied when spec.gateway.path
// is empty.
const defaultHTTPRoutePath = "/"

// httpRouteGVK identifies the kind the route flow probes for on the cluster
// the children are written to.
var httpRouteGVK = schema.GroupVersionKind{
	Group:   gatewayv1.GroupVersion.Group,
	Version: gatewayv1.GroupVersion.Version,
	Kind:    "HTTPRoute",
}

// probeAttempts is how many times IsGVKAvailable asks the RESTMapper before it
// gives up on an error that is not a no-match. The reconciler reference pages
// under docs/reference/*/ quote this count ("after three attempts"); change
// them with it.
const probeAttempts = 3

// probeBackoff is the pause between attempts. It is a var so tests can zero it
// and run the retry path without real sleeps.
var probeBackoff = 500 * time.Millisecond

// IsGVKAvailable probes the given RESTMapper for the GVK and gives one of three
// answers. A mapping means the cluster serves the kind: (true, nil). A no-match
// (meta.IsNoMatchError: the CRD is not installed) means it does not: (false,
// nil). That is the one answer on which a caller skips an optional watch. Any
// other error means the API server did not answer (a timeout, a refused
// connection, a 5xx, a 403). The probe then asks again, up to probeAttempts
// times with probeBackoff between attempts, logs each attempt it retries, and
// returns the last error wrapped with the GVK. A nil mapper is an error as
// well. A caller at setup treats an error as fatal, so the operator restarts
// and probes again instead of running without the watch for a kind its cluster
// serves.
func IsGVKAvailable(mapper meta.RESTMapper, gvk schema.GroupVersionKind) (bool, error) {
	if mapper == nil {
		return false, fmt.Errorf("no RESTMapper to probe for %s/%s", gvk.GroupKind(), gvk.Version)
	}
	for attempt := 1; ; attempt++ {
		_, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err == nil {
			return true, nil
		}
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		if attempt >= probeAttempts {
			return false, fmt.Errorf("probing the RESTMapper for %s/%s: %w", gvk.GroupKind(), gvk.Version, err)
		}
		log.Log.WithName("gvk-probe").Error(err, "probing the RESTMapper failed; retrying",
			"gvk", gvk, "attempt", attempt, "attempts", probeAttempts)
		time.Sleep(probeBackoff)
	}
}

// RouteParams carries the per-operator inputs of BuildHTTPRoute: the route's
// identity (Name/Namespace/Labels, from the shared naming convention) and the
// backend Service the route forwards to.
type RouteParams struct {
	Name           string
	Namespace      string
	Labels         map[string]string
	BackendService string
	BackendPort    int32

	// RequestTimeout is the per-request route timeout. When nil, no timeouts
	// stanza is rendered and the gateway implementation's default applies. A
	// data plane whose legitimate requests outlive that default raises it here.
	// "0s" carries the Gateway API "timeout disabled" semantics; since the rule
	// this lands on matches a bare path prefix, that removes the last
	// request-duration cap in front of the whole backend, so callers should
	// raise the bound rather than remove it.
	RequestTimeout *gatewayv1.Duration
}

// BuildHTTPRoute constructs the desired HTTPRoute for a service API. It
// attaches to the Gateway referenced by spec.parentRef, matches the
// configured hostname with a PathPrefix match on spec.path (or "/" when
// empty), and forwards to the backend Service/port from params. It spells out
// the group, kind and weight the CRD defaults: they sit in atomic lists, so
// without them the stored route never matches the rendered one and
// EnsureHTTPRoute would apply it on every pass.
func BuildHTTPRoute(gw *commonv1.GatewaySpec, p RouteParams) *gatewayv1.HTTPRoute {
	parentRef := gatewayv1.ParentReference{
		Group: ptr.To(gatewayv1.Group(gatewayv1.GroupName)),
		Kind:  ptr.To(gatewayv1.Kind("Gateway")),
		Name:  gatewayv1.ObjectName(gw.ParentRef.Name),
	}
	if gw.ParentRef.Namespace != "" {
		parentRef.Namespace = ptr.To(gatewayv1.Namespace(gw.ParentRef.Namespace))
	}
	if gw.ParentRef.SectionName != "" {
		parentRef.SectionName = ptr.To(gatewayv1.SectionName(gw.ParentRef.SectionName))
	}

	// Normalize spec.gateway.path to a valid HTTPPathMatch.Value: empty falls
	// back to "/", missing leading slashes are prepended so values like
	// "identity" behave as intended ("/identity") instead of producing an
	// HTTPRoute that Gateway controllers reject.
	path := gw.Path
	if path == "" {
		path = defaultHTTPRoutePath
	} else if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      p.Name,
			Namespace: p.Namespace,
			Labels:    p.Labels,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{parentRef},
			},
			Hostnames: []gatewayv1.Hostname{gatewayv1.Hostname(gw.Hostname)},
			Rules: []gatewayv1.HTTPRouteRule{
				{
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  ptr.To(gatewayv1.PathMatchPathPrefix),
								Value: &path,
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Group: ptr.To(gatewayv1.Group("")),
									Kind:  ptr.To(gatewayv1.Kind("Service")),
									Name:  gatewayv1.ObjectName(p.BackendService),
									Port:  ptr.To(gatewayv1.PortNumber(p.BackendPort)),
								},
								Weight: ptr.To(int32(1)),
							},
						},
					},
				},
			},
		},
	}

	if p.RequestTimeout != nil {
		route.Spec.Rules[0].Timeouts = &gatewayv1.HTTPRouteTimeouts{Request: p.RequestTimeout}
	}

	if len(gw.Annotations) > 0 {
		route.Annotations = make(map[string]string, len(gw.Annotations))
		for k, v := range gw.Annotations {
			route.Annotations[k] = v
		}
	}

	return route
}

// IsHTTPRouteAccepted returns true when at least one RouteParentStatus
// reports the Accepted condition with status True. Gateway controllers that
// have not observed the route yet leave Parents empty, so an empty slice is
// treated as "not yet accepted".
func IsHTTPRouteAccepted(route *gatewayv1.HTTPRoute) bool {
	for _, parent := range route.Status.Parents {
		for _, cond := range parent.Conditions {
			if cond.Type == string(gatewayv1.RouteConditionAccepted) && cond.Status == metav1.ConditionTrue {
				return true
			}
		}
	}
	return false
}

// EnsureHTTPRoute creates or updates the HTTPRoute via Server-Side Apply
// under the shared field manager and sets the owner CR as its controller
// owner so it is garbage-collected with the CR. The server response is
// decoded back into route, so its parent status — written by the Gateway
// controller — is already populated without a second Get (issue #361).
//
// Merge strategy: the field manager owns exactly the fields the builder sets
// (the whole Spec and the annotations/labels derived from spec.gateway).
// Annotations or labels that disappear from spec.gateway between reconciles
// are relinquished and removed by the API server — no sentinel bookkeeping is
// needed — while keys owned by other managers are preserved. A converged
// HTTPRoute is not sent at all, and route is then decoded from the read.
func EnsureHTTPRoute(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, route *gatewayv1.HTTPRoute) error {
	return apply.EnsureObjectIfChanged(ctx, c, scheme, owner, route, apply.FieldManager)
}

// DeleteHTTPRoute deletes the HTTPRoute identified by namespace and name.
// It is a no-op if the HTTPRoute does not exist.
func DeleteHTTPRoute(ctx context.Context, c client.Client, namespace, name string) error {
	route := &gatewayv1.HTTPRoute{}
	route.SetName(name)
	route.SetNamespace(namespace)
	if err := multicluster.DeleteIfPresent(ctx, c, route); err != nil {
		return fmt.Errorf("deleting HTTPRoute %s/%s: %w", namespace, name, err)
	}
	return nil
}
