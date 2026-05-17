package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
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
	[]string{"namespace", "name"},
)

func init() {
	metrics.Registry.MustRegister(recoveryCounter)
}
