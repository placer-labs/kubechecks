package events

import "github.com/prometheus/client_golang/prometheus"

// checksSupersededAtPublish counts checks that posted no results because the
// PR had a newer commit by the time they finished, such as one handled by
// another replica. A high rate means replicas often check overlapping pushes.
var checksSupersededAtPublish = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: "kubechecks",
	Subsystem: "checks",
	Name:      "superseded_at_publish_total",
	Help:      "Checks that posted no results because the PR had a newer commit when they finished",
})

func init() {
	prometheus.DefaultRegisterer.MustRegister(checksSupersededAtPublish)
}
