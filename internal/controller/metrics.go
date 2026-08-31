package controller

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	migrainev1alpha1 "github.com/thegorangers/migraine-operator/api/v1alpha1"
)

// recoveryCounter increments when the reconciler re-creates a Job
// whose recorded JobName/UID no longer matches a live Job (deleted
// externally, or replaced via name-collision race). Exposed via the
// controller-runtime metrics endpoint as
// migraine_release_recovery_total{namespace, name}.
var recoveryCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "migraine_release_recovery_total",
		Help: "Total times the controller re-created a missing/replaced migration Job",
	},
	[]string{labelNamespace, labelName},
)

// Labels are (namespace, name): one series per MigraineRelease. Series keyed
// by an object outlive it unless something removes them, so the reconciler
// drops a release's series when its finalizer is released — otherwise an alert
// keeps firing for a release nobody can find.
var (
	// phaseGauge reports the current phase as a number, because an alert rule
	// cannot read a Condition. Exactly one phase is 1 per release at a time;
	// recordPhase clears the others.
	phaseGauge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "migraine_release_phase",
			Help: "Current phase of a MigraineRelease (1 for the active phase, 0 otherwise)",
		},
		[]string{labelNamespace, labelName, "phase"},
	)

	// runningSecondsGauge is how long the in-flight migration has been going.
	// It is what makes "this migration has been running for 40 minutes"
	// expressible as a query. Reset to 0 the moment the Job reaches a terminal
	// state — a gauge left at its last value keeps an alert firing forever.
	runningSecondsGauge = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "migraine_release_migration_running_seconds",
			Help: "Seconds the current migration Job has been running (0 when none is running)",
		},
		[]string{labelNamespace, labelName},
	)

	// migrationTotal counts migrations that reached a terminal state, split by
	// result so a failure rate is a rate() away.
	migrationTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "migraine_release_migration_total",
			Help: "Migrations that reached a terminal state, by result",
		},
		[]string{labelNamespace, labelName, "result"},
	)

	// migrationDuration records how long finished migrations took. Buckets
	// span seconds to an hour: the interesting question is not the median but
	// whether anything crossed into the tail.
	migrationDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "migraine_release_migration_duration_seconds",
			Help:    "Duration of migrations that reached a terminal state",
			Buckets: []float64{1, 5, 15, 30, 60, 300, 900, 1800, 3600},
		},
		[]string{labelNamespace, labelName, "result"},
	)
)

// Label names shared by every metric here, so a rename cannot drift between
// the declaration and the delete-on-removal call.
const (
	labelNamespace = "namespace"
	labelName      = "name"
)

const (
	resultSucceeded = "succeeded"
	resultFailed    = "failed"
)

func init() {
	metrics.Registry.MustRegister(
		recoveryCounter,
		phaseGauge,
		runningSecondsGauge,
		migrationTotal,
		migrationDuration,
	)
}

// recordPhase sets the given phase to 1 and every other phase to 0. Writing
// only the active phase would leave the previous one at 1, so a rule like
// "Failed for 15m" would fire on a release that has since recovered.
func recordPhase(namespace, name string, phase migrainev1alpha1.MigraineReleasePhase) {
	for _, p := range allPhases {
		value := 0.0
		if p == phase {
			value = 1.0
		}
		phaseGauge.WithLabelValues(namespace, name, string(p)).Set(value)
	}
}

var allPhases = []migrainev1alpha1.MigraineReleasePhase{
	migrainev1alpha1.PhasePending,
	migrainev1alpha1.PhaseRunning,
	migrainev1alpha1.PhaseApplied,
	migrainev1alpha1.PhaseFailed,
}

// recordMigrationRunning publishes how long the in-flight migration has been
// going. A Job with no StartTime has not been admitted yet, so there is
// nothing honest to report.
func recordMigrationRunning(namespace, name string, job *batchv1.Job) {
	if job == nil || job.Status.StartTime == nil {
		return
	}
	runningSecondsGauge.WithLabelValues(namespace, name).
		Set(time.Since(job.Status.StartTime.Time).Seconds())
}

// recordMigrationFinished closes out a migration: stop reporting elapsed time,
// count the outcome, and record how long it took.
func recordMigrationFinished(namespace, name, result string, job *batchv1.Job) {
	runningSecondsGauge.WithLabelValues(namespace, name).Set(0)
	migrationTotal.WithLabelValues(namespace, name, result).Inc()

	if job != nil && job.Status.StartTime != nil {
		end := time.Now()
		if job.Status.CompletionTime != nil {
			end = job.Status.CompletionTime.Time
		}
		migrationDuration.WithLabelValues(namespace, name, result).
			Observe(end.Sub(job.Status.StartTime.Time).Seconds())
	}
}

// forgetRelease drops every series for a release that is going away. Called
// from the deletion path, which the finalizer guarantees we reach.
func forgetRelease(namespace, name string) {
	labels := prometheus.Labels{labelNamespace: namespace, labelName: name}
	phaseGauge.DeletePartialMatch(labels)
	runningSecondsGauge.DeletePartialMatch(labels)
	migrationTotal.DeletePartialMatch(labels)
	migrationDuration.DeletePartialMatch(labels)
	recoveryCounter.DeletePartialMatch(labels)
}
