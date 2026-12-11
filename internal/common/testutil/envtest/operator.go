// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Operator is the envtest layout of one operator module. Its methods are the
// setups every operator's internal/testutil package re-exports under its own
// names, so the CRD and webhook paths, the scheme composition and the call into
// the shared envtest skeleton live in one place.
//
// Every setup builds its scheme fresh per call, so tests never share scheme
// state and SharedScheme stays unmodified. Callers pass their own API group's
// AddToScheme to each setup, which keeps the operator's testutil package free of
// an import of its v1alpha1 package and so free of an import cycle.
type Operator struct {
	// Name labels the environment in fatal and error messages, e.g. "Nova".
	Name string
	// Dir is the absolute path of the operator module. Its CRDs are read from
	// config/crd/bases and its webhook configurations from config/webhook
	// below it. CallerModuleDir resolves it for the calling package.
	Dir string
	// SiblingCRDs names the sibling operator modules, by directory name next to
	// Dir, whose CRDs SetupWithController installs beside this operator's own.
	// They hold kinds the reconciler resolves, watches or owns.
	SiblingCRDs []string
	// ControllerSchemes are the AddToScheme functions for the external API
	// groups the reconciler registers. SetupWithController adds them before
	// the operator's own group.
	ControllerSchemes []func(*k8sruntime.Scheme) error
}

// CallerModuleDir returns the root of the Go module that holds the calling
// source file: the nearest directory above that file containing a go.mod. An
// operator's testutil package passes it as Operator.Dir, so its CRD and webhook
// paths do not depend on the process working directory.
func CallerModuleDir() string {
	_, file, _, ok := runtime.Caller(1)
	if !ok {
		panic("envtest: runtime.Caller failed to determine source file path")
	}
	for dir := filepath.Dir(file); ; {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil { //nolint:gosec // G703: path from runtime.Caller, not user input
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			panic("envtest: no go.mod above " + file)
		}
		dir = parent
	}
}

// CRDDir returns the operator's own CRD directory.
func (o Operator) CRDDir() string {
	return filepath.Join(o.Dir, "config", "crd", "bases")
}

// WebhookDir returns the directory of the operator's webhook configurations,
// which envtest patches with the local serving host, port and certificate.
func (o Operator) WebhookDir() string {
	return filepath.Join(o.Dir, "config", "webhook")
}

// CRDDirs returns the operator's own CRD directory followed by the CRD
// directory of every sibling in SiblingCRDs.
func (o Operator) CRDDirs() []string {
	dirs := []string{o.CRDDir()}
	for _, sibling := range o.SiblingCRDs {
		dirs = append(dirs, filepath.Join(o.Dir, "..", sibling, "config", "crd", "bases"))
	}
	return dirs
}

// ControllerCRDDirs returns CRDDirs followed by every shared fake CRD directory
// (MariaDB, ESO, Gateway API, ...), so the external kinds the reconciler
// registers resolve in the API server's RESTMapper.
func (o Operator) ControllerCRDDirs() []string {
	return append(o.CRDDirs(), CommonFakeCRDDirs()...)
}

// ControllerScheme returns a fresh scheme with the core client-go and
// apiextensions types, ControllerSchemes, and addToScheme last.
func (o Operator) ControllerScheme(addToScheme func(*k8sruntime.Scheme) error) *k8sruntime.Scheme {
	return BuildScheme(append(slices.Clone(o.ControllerSchemes), addToScheme)...)
}

// Setup starts an envtest API server with only the operator's CRDs and its
// webhook configurations, and a manager serving the webhooks registerWebhooks
// sets up. It returns a direct (non-caching) client, a context, and its cancel
// function; t.Cleanup tears the environment down.
//
// The installed webhook configurations carry failurePolicy=Fail, so
// registerWebhooks has to serve every handler they name, or admission of that
// kind fails.
func (o Operator) Setup(
	t testing.TB,
	addToScheme func(*k8sruntime.Scheme) error,
	registerWebhooks func(ctrl.Manager) error,
) (client.Client, context.Context, context.CancelFunc) {
	t.Helper()
	return StartManagedEnvTest(t, ManagedEnvTestConfig{
		Name:              o.Name,
		Scheme:            BuildScheme(addToScheme),
		CRDDirectoryPaths: []string{o.CRDDir()},
		WebhookDir:        o.WebhookDir(),
		RegisterWebhooks:  registerWebhooks,
	})
}

// SetupNoWebhook starts an envtest API server with only the operator's own CRDs:
// no webhook configurations, no webhooks, no manager. It returns a direct client
// so a test can submit CRs and observe the schema-layer validation the API
// server enforces (kubebuilder markers and x-kubernetes-validations CEL rules)
// alone.
//
// Use it for tests that must attribute a rejection to the CRD. Most rules are
// enforced twice, by the schema and by the validating webhook. A Setup-based
// test would keep passing if a CEL rule were dropped, because the webhook still
// rejects the CR. t.Cleanup tears the environment down.
func (o Operator) SetupNoWebhook(
	t testing.TB,
	addToScheme func(*k8sruntime.Scheme) error,
) (client.Client, context.Context, context.CancelFunc) {
	t.Helper()
	return SetupEnvTestWithCRDs(t, BuildScheme(addToScheme), []string{o.CRDDir()})
}

// ControllerConfig returns the configuration SetupWithController starts. An
// operator that needs one more manager option adjusts the result and passes it
// to StartManagedEnvTest itself.
func (o Operator) ControllerConfig(
	addToScheme func(*k8sruntime.Scheme) error,
	registerWebhooks func(ctrl.Manager) error,
	registerController func(ctrl.Manager) error,
) ManagedEnvTestConfig {
	return ManagedEnvTestConfig{
		Name:               o.Name,
		Scheme:             o.ControllerScheme(addToScheme),
		CRDDirectoryPaths:  o.ControllerCRDDirs(),
		WebhookDir:         o.WebhookDir(),
		RegisterWebhooks:   registerWebhooks,
		RegisterController: registerController,
	}
}

// SetupWithController starts an envtest API server with ControllerCRDDirs and
// the operator's webhook configurations, and a manager hosting the webhooks
// registerWebhooks sets up and the reconciler registerController wires. It
// returns a direct (non-caching) client, a context, and its cancel function;
// t.Cleanup tears the environment down.
//
// Every test in a package starts its own manager, and controller-runtime rejects
// a second controller of the same name within one process. registerController
// therefore sets SkipNameValidation in the controller options it passes.
func (o Operator) SetupWithController(
	t testing.TB,
	addToScheme func(*k8sruntime.Scheme) error,
	registerWebhooks func(ctrl.Manager) error,
	registerController func(ctrl.Manager) error,
) (client.Client, context.Context, context.CancelFunc) {
	t.Helper()
	return StartManagedEnvTest(t, o.ControllerConfig(addToScheme, registerWebhooks, registerController))
}

// SetupMinimal starts an envtest API server with only the operator's own CRDs
// and returns a manager on that server without starting it, so a test can call
// pre-Start APIs such as GetFieldIndexer. No webhooks are installed and the
// metrics and health-probe servers are off. t.Cleanup tears the environment
// down.
func (o Operator) SetupMinimal(
	t testing.TB,
	addToScheme func(*k8sruntime.Scheme) error,
) (ctrl.Manager, context.Context, context.CancelFunc) {
	t.Helper()
	return SetupUnstartedManager(t, UnstartedManagerConfig{
		Scheme:            BuildScheme(addToScheme),
		CRDDirectoryPaths: []string{o.CRDDir()},
	})
}
