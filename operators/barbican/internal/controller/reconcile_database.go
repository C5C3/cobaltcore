// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strconv"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/job"
	"github.com/c5c3/cobaltcore/internal/common/release"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
)

// barbicanMaxUserConnections sizes the SQL user's max_user_connections cap for
// the CR's own topology. Every uWSGI worker holds at least one pooled
// connection once its app has loaded (each worker syncs the secret-store table
// at start-up and the pool keeps that connection open), so the floor is pods ×
// processes × threads — pods being the autoscaling ceiling when an HPA owns the
// replica count. On top of the floor: two extra pods, because the rollout
// strategy (maxSurge=1, maxUnavailable=0) runs a full surge pod's workers
// alongside the fleet during an update, and the old pod the surge replaces is
// Terminating and keeps its connections at least through its preStop sleep
// while the next surge pod starts; and two transient job connections (a
// migration Job, db-sync or db-index, which run one after the other, and
// db-clean). Left unsized, the mariadb-operator CRD default of 10
// applies, which a raised spec.apiServer.uwsgi.processes exceeds before a
// single request is served: 3 replicas × 4 processes are 12 pooled
// connections, the last workers fail their start-up store sync with MySQL
// error 1226, and --need-app crash-loops their pod indefinitely. The default
// topology (3 replicas × 2 processes × 4 threads) sizes to (3+2)×2×4+2 = 42.
func barbicanMaxUserConnections(barbican *barbicanv1alpha1.Barbican) int32 {
	var uwsgi *barbicanv1alpha1.UWSGISpec
	if barbican.Spec.APIServer != nil {
		uwsgi = barbican.Spec.APIServer.UWSGI
	}
	processes, threads := deployment.EffectiveUWSGIConcurrency(uwsgi, barbicanv1alpha1.DefaultUWSGIThreads)
	return (deployment.EffectiveMaxReplicas(&barbican.Spec.Deployment, barbican.Spec.Autoscaling)+deployment.RollingUpdateReserve)*processes*threads + 2
}

// barbicanConnectionCapSizing is the sizing string the API Deployment carries
// in deployment.SQLConnectionCapAnnotation: the cap the spec sizes, in decimal.
func barbicanConnectionCapSizing(barbican *barbicanv1alpha1.Barbican) string {
	return strconv.Itoa(int(barbicanMaxUserConnections(barbican)))
}

// conditionReasonImageReleaseMismatch flags the operator error where the
// tag-pinned spec.image names a different OpenStack release than
// spec.openStackRelease. Release tracking keys on spec.openStackRelease while
// the migration Job and the Deployment run spec.image; the reconcile refuses to
// advance until the two agree rather than promoting an installed-release marker
// for a release the image is not. The steady-state and release-gate reasons come
// from the shared vocabulary in internal/common/database (database.Reason*).
const conditionReasonImageReleaseMismatch = "ImageReleaseMismatch"

// barbicanDBSyncCommand is the schema migration the db-sync Job runs: one
// alembic upgrade to head, which applies every pending revision in a single
// pass.
//
// No --config-file is passed. barbican-manage builds its oslo.config from the
// "barbican" project name, so it resolves barbican.conf through oslo.config's
// fixed search path — and barbicanConfigDir, where the Job mounts the rendered
// config Secret, is on it. That is the same resolution the API pods rely on, so
// the Job and the pods read the identical file.
var barbicanDBSyncCommand = []string{"barbican-manage", "db", "upgrade"}

// reconcileDatabase provisions and migrates the Barbican database schema and
// tracks the installed OpenStack release. It runs the shared provisioning flow
// (MariaDB cluster gate plus Database/User/Grant in managed mode, no-op in
// brownfield), gates the requested release against the installed one, and hands
// the migration to the shared single-pass sync flow, which promotes
// status.installedRelease and sets DatabaseReady on the Job's outcome.
//
// Once db-sync has completed and the release is promoted, the same flow runs
// the {name}-db-index Job (dbIndexJob), which builds the list-query indexes
// outside Alembic. While it runs DatabaseReady is False/DBIndexInProgress and
// the step requeues after RequeueDBIndexWait; a Job that exhausted its backoff
// limit sets False/DBIndexFailed with a Warning event and returns an error.
//
// Barbican runs no expand-migrate-contract phase machine: its migrations are a
// single barbican-manage db upgrade pass and the CR carries no upgradePhase
// field. The release rules the phased flow enforces on its way in — no
// downgrades, no multi-release jumps — are enforced by gateReleaseTransition
// instead, so an unsupported transition is rejected before any Job runs.
//
// That single pass has a consequence the phased flow does not have. This step
// runs BEFORE the Deployment step and requeues while the sync Job runs, so the
// schema reaches release N before a single pod of release N exists: from Job
// completion until the last old pod terminates, release N-1 code serves traffic
// against a release N schema. Operators with the expand/contract split keep that
// window compatible by construction; here it is a property of whichever alembic
// revisions the target release happens to carry. A release containing a
// non-additive revision (a dropped or renamed column) therefore requires the API
// to be drained before the upgrade — DatabaseReady goes True the moment both
// Jobs complete and reports nothing about the rollout that follows.
//
// configSecretName names the rendered config Secret the migration Job mounts.
func (r *BarbicanReconciler) reconcileDatabase(ctx context.Context, children client.Client, barbican *barbicanv1alpha1.Barbican, configSecretName string) (ctrl.Result, error) {
	// A lower cap reaches the SQL user only once the API Deployment runs the
	// fleet it was sized for; until then the flow keeps the higher live value.
	settled, err := deployment.FleetSettled(ctx, children, barbican.Namespace, barbicanConnectionCapSizing(barbican),
		[]deployment.FleetMember{{Name: subResourceName(barbican), Pods: deployment.EffectiveMaxReplicas(&barbican.Spec.Deployment, barbican.Spec.Autoscaling)}})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("checking the fleet before sizing the connection cap: %w", err)
	}

	// Managed/brownfield provisioning: MariaDB cluster gate, Database/User/Grant
	// ensure, Dynamic-credentials skip of the User/Grant. A non-zero result means
	// the flow set a not-ready condition and we must return it unchanged.
	res, err := database.ReconcileProvision(ctx, database.ProvisionFlowParams{
		Client:              children,
		Scheme:              r.Scheme,
		Owner:               barbican,
		InstanceName:        barbican.Name,
		Namespace:           barbican.Namespace,
		Database:            &barbican.Spec.Database,
		Conditions:          &barbican.Status.Conditions,
		Generation:          barbican.Generation,
		ConditionType:       "DatabaseReady",
		RequeueAfter:        RequeueDatabaseWait,
		MaxUserConnections:  barbicanMaxUserConnections(barbican),
		HoldUserConnections: !settled,
	})
	if err != nil || !res.IsZero() {
		return res, err
	}

	// No config yet means no credential-ready default secret store has produced a
	// barbican.conf to migrate against. The migration Job mounts that Secret as
	// its whole /etc/barbican, so an empty name would render a volume the API
	// server rejects outright and every pass would fail on the Job create. Waiting
	// here also short-circuits the tail of the pipeline, keeping the db-clean
	// CronJob — which mounts the same Secret — from being built against nothing.
	// On a running Barbican the name is never empty: the config step recovers the
	// last-good one off the live Deployment.
	if configSecretName == "" {
		conditions.SetCondition(&barbican.Status.Conditions, metav1.Condition{
			Type:               "DatabaseReady",
			Status:             metav1.ConditionFalse,
			ObservedGeneration: barbican.Generation,
			Reason:             conditionReasonWaitingForSecretStores,
			Message:            "Waiting for a credential-ready default secret store before provisioning the database schema",
		})
		return ctrl.Result{RequeueAfter: RequeueDatabaseWait}, nil
	}

	// Enforce the decoupled-field contract before release tracking advances (see
	// checkImageReleaseMismatch).
	if res, blocked := checkImageReleaseMismatch(barbican); blocked {
		return res, nil
	}

	jobs := barbicanJobSetParams(barbican, configSecretName)
	if err := r.gateReleaseTransition(ctx, children, barbican, client.ObjectKeyFromObject(database.SyncJob(jobs))); err != nil {
		return ctrl.Result{}, err
	}

	// Steady-state db-sync. barbican-manage db upgrade applies every pending
	// revision in one pass, so there is no schema-check step (SchemaCheckCommand
	// nil). InstalledRelease is promoted to spec.openStackRelease on Job success,
	// before the db-index Job runs.
	res, err = database.ReconcileSyncJobs(ctx, database.SyncFlowParams{
		Client:   children,
		Scheme:   r.Scheme,
		Recorder: r.Recorder,
		Owner:    barbican,
		Jobs:     jobs,
		RecordTerminal: func(jobSuffix string, observed *batchv1.Job) {
			r.recordDBJobTerminalState(ctx, barbican, jobSuffix, observed)
		},
		Conditions:       &barbican.Status.Conditions,
		Generation:       barbican.Generation,
		ConditionType:    "DatabaseReady",
		RequeueAfter:     RequeueDatabaseWait,
		InstalledRelease: &barbican.Status.InstalledRelease,
		// The release the marker is promoted to on success. It is
		// spec.openStackRelease rather than spec.image.tag so a digest-pinned
		// image still tracks the release the operator was told to converge to.
		ImageTag: barbican.Spec.OpenStackRelease,
		PostSyncJobs: []database.PostSyncJob{{
			Job:              dbIndexJob(jobs),
			InProgressReason: conditionReasonDBIndexInProgress,
			FailedReason:     conditionReasonDBIndexFailed,
			RequeueAfter:     RequeueDBIndexWait,
		}},
	})

	// status.targetRelease only describes a bump in flight. Once the sync flow
	// has promoted the installed release to the requested one, the CR is at its
	// target and the field is cleared; a failed or still-running Job leaves it
	// stamped so `kubectl get barbican` shows where the CR is heading.
	if barbican.Status.InstalledRelease == barbican.Spec.OpenStackRelease {
		barbican.Status.TargetRelease = ""
		// Record which image the installed schema was migrated by, so the release
		// gate can tell a real release bump (a new image) from a spec-only edit
		// that would migrate nothing. Only once the sync flow has settled: a
		// requeue or an error means the db-sync or the db-index Job has not
		// finished.
		if err == nil && res.IsZero() {
			barbican.Status.InstalledImage = barbican.Spec.Image.Reference()
		}
	}
	return res, err
}

// gateReleaseTransition validates a change of spec.openStackRelease against
// status.installedRelease before any migration Job runs. A fresh install (no
// installed release) and a patch bump pass straight through to the sync path. A
// downgrade, a jump of more than one release, and an unparseable release on
// either side are rejected: DatabaseReady=False with the shared reason, a
// Warning event, and a returned error so the controller backs off instead of
// migrating a schema the image cannot serve. An accepted bump stamps
// status.targetRelease, which the caller clears once the sync flow has promoted
// status.installedRelease.
//
// This is barbican's replacement for the guard rails the shared
// expand-migrate-contract flow applies in InitiateUpgrade. The reason vocabulary
// is the shared one (database.Reason*), so the conditions read the same as on
// the operators that do run the phase machine.
//
// syncJobKey names the db-sync Job the sync flow runs. status.installedImage
// lags a promoted status.installedRelease while the db-index Job runs or has
// failed, so the completed db-sync Job is then the record of the image that
// migrated the schema, and the gate compares spec.image with it too. A bump the
// gate accepted on an earlier pass (status.targetRelease equals the request)
// skips that read: the completed Job is then the bump's own migration.
func (r *BarbicanReconciler) gateReleaseTransition(ctx context.Context, children client.Client, barbican *barbicanv1alpha1.Barbican, syncJobKey client.ObjectKey) error {
	installed := barbican.Status.InstalledRelease
	requested := barbican.Spec.OpenStackRelease
	if installed == "" {
		// Fresh install: no transition to validate, and nothing to downgrade from.
		return nil
	}

	from, err := release.ParseRelease(installed)
	if err != nil {
		return r.rejectReleaseTransition(barbican, database.ReasonVersionParseError,
			fmt.Errorf("parsing installed release %q: %w", installed, err))
	}
	to, err := release.ParseRelease(requested)
	if err != nil {
		return r.rejectReleaseTransition(barbican, database.ReasonVersionParseError,
			fmt.Errorf("parsing requested release %q: %w", requested, err))
	}

	// Same release, or the same release rebuilt as a patch: the schema belongs to
	// the installed release either way, so the plain sync path applies.
	if release.IsPatchOnly(from, to) {
		return nil
	}
	if release.IsDowngrade(from, to) {
		return r.rejectReleaseTransition(barbican, database.ReasonDowngradeNotSupported,
			fmt.Errorf("downgrade from %s to %s is not supported", from.Raw, to.Raw))
	}
	if !release.IsSequentialUpgrade(from, to) {
		return r.rejectReleaseTransition(barbican, database.ReasonUpgradePathInvalid,
			fmt.Errorf("upgrade from %s to %s is not sequential; upgrade one release at a time", from.Raw, to.Raw))
	}

	// A release bump that leaves spec.image untouched migrates nothing: the
	// db-sync Job's pod template is identical (same image, same config Secret), so
	// the shared flow short-circuits on the already-completed Job and would
	// promote status.installedRelease off a run of the previous release's binary.
	// Refuse it, so the sequential-upgrade check above keeps chaining off markers
	// an actual migration produced rather than off a marker that only moved
	// because the field did. This is the digest-pinned counterpart of
	// checkImageReleaseMismatch, which can only compare a tag.
	//
	// The other way into this state is the reverse edit order: bumping
	// spec.image.digest first and spec.openStackRelease afterwards. A digest
	// carries no release, so the operator cannot tell that image apart from a
	// patch rebuild of the installed release — the two states are identical in
	// status — and the earlier pass therefore ran the migration and credited the
	// new image to the old release. The message names both readings, because only
	// the operator knows which one applies, and the recovery differs.
	specImage := barbican.Spec.Image.Reference()
	unchanged := barbican.Status.InstalledImage != "" && barbican.Status.InstalledImage == specImage
	if !unchanged && barbican.Status.TargetRelease != requested {
		synced, err := completedJobImage(ctx, children, syncJobKey)
		if err != nil {
			return fmt.Errorf("reading the db-sync Job for the release gate: %w", err)
		}
		unchanged = synced != "" && synced == specImage
	}
	if unchanged {
		return r.rejectReleaseTransition(barbican, conditionReasonImageReleaseMismatch,
			fmt.Errorf("upgrade from %s to %s leaves spec.image unchanged (%s), so no migration would run: "+
				"either bump spec.image in lockstep with spec.openStackRelease, or — if that image already migrated the "+
				"schema on an earlier pass, because its digest was bumped before spec.openStackRelease was — patch "+
				"status.installedRelease to %s to record the migration that has already run",
				from.Raw, to.Raw, specImage, to.Raw))
	}

	barbican.Status.TargetRelease = requested
	return nil
}

// completedJobImage returns the image of the Job at key once it has completed,
// and "" when the Job does not exist, has not completed, or has no container.
func completedJobImage(ctx context.Context, c client.Client, key client.ObjectKey) (string, error) {
	var j batchv1.Job
	if err := c.Get(ctx, key, &j); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("getting Job %s: %w", key, err)
	}
	if job.TerminalCondition(&j) != batchv1.JobComplete || len(j.Spec.Template.Spec.Containers) == 0 {
		return "", nil
	}
	return j.Spec.Template.Spec.Containers[0].Image, nil
}

// rejectReleaseTransition reports a refused release transition on the
// DatabaseReady condition, records a Warning event, and returns err unchanged so
// the caller surfaces it as a reconcile error.
func (r *BarbicanReconciler) rejectReleaseTransition(barbican *barbicanv1alpha1.Barbican, reason string, err error) error {
	conditions.SetCondition(&barbican.Status.Conditions, metav1.Condition{
		Type:               "DatabaseReady",
		Status:             metav1.ConditionFalse,
		ObservedGeneration: barbican.Generation,
		Reason:             reason,
		Message:            err.Error(),
	})
	if r.Recorder != nil {
		r.Recorder.Event(barbican, corev1.EventTypeWarning, reason, err.Error())
	}
	return err
}

// checkImageReleaseMismatch enforces the decoupled-field contract between
// spec.openStackRelease and spec.image. spec.openStackRelease drives release
// tracking and the release gate, but the migration Job and the Deployment run
// spec.image — the two fields are deliberately separate (digest pinning) and
// nothing else enforces they agree. A tag-pinned image whose tag names a
// different OpenStack release would run the wrong barbican-manage binary against
// the schema: the sync Job exits 0 as a no-op while the flow promotes
// status.installedRelease to a release the pods neither run nor migrated to.
//
// When the two disagree it sets DatabaseReady=False/ImageReleaseMismatch and
// returns (requeue, true) so the caller refuses to advance until the image is
// bumped in lockstep. A digest-pinned image (Tag == "") or a tag that does not
// parse as a release carries no comparable release string and is left to the
// operator's explicit spec.openStackRelease declaration, matching the
// digest-disables-tracking contract; the patch suffix is ignored so a patched
// image build (e.g. tag 2026.1-p1) still matches release 2026.1.
func checkImageReleaseMismatch(barbican *barbicanv1alpha1.Barbican) (ctrl.Result, bool) {
	msg, mismatch := release.ImageTagMismatch(barbican.Spec.Image.Tag, barbican.Spec.OpenStackRelease)
	if !mismatch {
		return ctrl.Result{}, false
	}
	conditions.SetCondition(&barbican.Status.Conditions, metav1.Condition{
		Type:               "DatabaseReady",
		Status:             metav1.ConditionFalse,
		ObservedGeneration: barbican.Generation,
		Reason:             conditionReasonImageReleaseMismatch,
		Message:            msg,
	})
	return ctrl.Result{RequeueAfter: RequeueDatabaseWait}, true
}

// barbicanJobPod resolves the pod settings of the db-sync and db-index Jobs and
// the db-clean CronJob: spec.jobs, with spec.deployment as the fallback.
func barbicanJobPod(barbican *barbicanv1alpha1.Barbican) job.PodSettings {
	return job.ResolvePodSettings(barbican.Spec.Jobs, &barbican.Spec.Deployment)
}

// barbicanJobSetParams derives the shared migration-Job inputs from the Barbican
// CR: the config mount, the db-tls keypair, the [database] connection override,
// the Job pod settings, and the db-sync command. reconcileDatabase builds the
// db-sync Job and dbIndexJob from this one source, and so do the unit tests, so
// a seeded Job carries the same pod spec as the desired one.
//
// The config travels as a Secret rather than a ConfigMap: the rendered
// barbican.conf carries the vault plugin's approle_role_id, so the whole
// document is credential-bearing.
func barbicanJobSetParams(barbican *barbicanv1alpha1.Barbican, configSecretName string) database.JobSetParams {
	// Project the db-tls client keypair into the db-sync and db-index Jobs when
	// database TLS is enabled; the gate is centralised in barbicanDBTLSEnabled so
	// the Jobs and the deployment builders decide identically. The DSN in the
	// derived <name>-db-connection Secret carries ssl_ca/ssl_cert/ssl_key paths
	// under dbTLSMountPath, so without the mount neither barbican-manage nor the
	// index script can open them and every run fails.
	var extraVolumes []corev1.Volume
	var extraMounts []corev1.VolumeMount
	if barbicanDBTLSEnabled(barbican) {
		tlsVol, tlsMount := barbicanDBTLSVolumeAndMount(barbican)
		extraVolumes = append(extraVolumes, tlsVol)
		extraMounts = append(extraMounts, tlsMount)
	}
	return database.JobSetParams{
		InstanceName:     barbican.Name,
		Namespace:        barbican.Namespace,
		Image:            barbican.Spec.Image.Reference(),
		ImagePullPolicy:  barbican.Spec.Image.EffectivePullPolicy(),
		ConfigSecretName: configSecretName,
		// The Secret is mounted as a whole directory, at the same mount point the
		// API pods use, so oslo.config resolves the same barbican.conf in both.
		ConfigMountPath: barbicanConfigMountPath,
		// Override [database] connection via the oslo.config env var so the Job
		// reads the DB URL from the derived Secret instead of the placeholder in
		// the rendered config.
		Env:               []corev1.EnvVar{database.ConnectionEnvVar(barbican.Name)},
		ExtraVolumes:      extraVolumes,
		ExtraVolumeMounts: extraMounts,
		Pod:               barbicanJobPod(barbican),
		SyncCommand:       barbicanDBSyncCommand,
		// No schema-check: barbican-manage db upgrade is an idempotent alembic
		// upgrade to head, so a second read-only Job would assert nothing the sync
		// itself has not already established.
		SchemaCheckCommand: nil,
	}
}
