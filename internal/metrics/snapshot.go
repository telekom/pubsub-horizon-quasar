// SPDX-FileCopyrightText: 2026 Deutsche Telekom AG
//
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/telekom/quasar/internal/config"
)

const (
	snapshotSubsystem  = "snapshot"
	snapshotStageLabel = "stage"

	SnapshotStageCreated   = "created"
	SnapshotStagePrepared  = "prepared"
	SnapshotStageActivated = "activated"

	snapshotSuccess = "success"
	snapshotFailure = "failure"
)

var (
	snapshotStageTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: namespace,
		Subsystem: snapshotSubsystem,
		Name:      "stage_timestamp_seconds",
		Help:      "Unix timestamp of the last successful local snapshot stage attempt.",
	}, []string{snapshotStageLabel})
	snapshotStageAttempts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Subsystem: snapshotSubsystem,
		Name:      "stage_attempts_total",
		Help:      "Number of local snapshot stage attempts by outcome.",
	}, []string{snapshotStageLabel, "outcome"})
	snapshotStageDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace,
		Subsystem: snapshotSubsystem,
		Name:      "stage_duration_seconds",
		Help:      "Duration of a local snapshot stage attempt, excluding the activation delay.",
		Buckets:   prometheus.ExponentialBuckets(0.005, 2, 16),
	}, []string{snapshotStageLabel, "outcome"})
	snapshotPendingAgeDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, snapshotSubsystem, "pending_age_seconds"),
		"Age of the current prepared snapshot that has not been activated.", nil, nil,
	)
	snapshotZookeeperConnectedDesc = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, snapshotSubsystem, "zookeeper_connected"),
		"Whether the snapshot ZooKeeper client holds an active session (1 = connected, 0 = disconnected).", nil, nil,
	)
)

func init() {
	registry.MustRegister(snapshotStageTimestamp, snapshotStageAttempts, snapshotStageDuration)
}

// RecordSnapshotAttempt records a phase attempt and updates its timestamp only on success.
func RecordSnapshotAttempt(stage string, finished time.Time, duration time.Duration, success bool) {
	outcome := snapshotFailure
	if success {
		outcome = snapshotSuccess
		snapshotStageTimestamp.WithLabelValues(stage).Set(float64(finished.UnixNano()) / float64(time.Second))
	}
	snapshotStageAttempts.WithLabelValues(stage, outcome).Inc()
	snapshotStageDuration.WithLabelValues(stage, outcome).Observe(duration.Seconds())
}

type snapshotCollector struct {
	since              func(context.Context) time.Time
	zookeeperConnected func() bool
}

func (c snapshotCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- snapshotPendingAgeDesc
	ch <- snapshotZookeeperConnectedDesc
}

func (c snapshotCollector) Collect(ch chan<- prometheus.Metric) {
	var connected float64
	if c.zookeeperConnected != nil && c.zookeeperConnected() {
		connected = 1
	}
	ch <- prometheus.MustNewConstMetric(snapshotZookeeperConnectedDesc, prometheus.GaugeValue, connected)

	if connected == 0 && c.zookeeperConnected != nil {
		return
	}

	timeout := time.Second
	if config.Current.Metrics.Timeout > 0 {
		timeout = min(timeout, config.Current.Metrics.Timeout/2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if c.since != nil {
		if since := c.since(ctx); !since.IsZero() {
			age := max(0, time.Since(since).Seconds())
			ch <- prometheus.MustNewConstMetric(snapshotPendingAgeDesc, prometheus.GaugeValue, age)
		}
	}
}

// RegisterSnapshotMetrics registers the active publisher's scrape-time collectors and initializes attempt series.
func RegisterSnapshotMetrics(since func(context.Context) time.Time, zookeeperConnected func() bool) (func(), error) {
	collector := &snapshotCollector{since: since, zookeeperConnected: zookeeperConnected}
	if err := registry.Register(collector); err != nil {
		return nil, err
	}
	// Export zeroes before the first failure so increase() has a baseline.
	for _, stage := range [...]string{SnapshotStageCreated, SnapshotStagePrepared, SnapshotStageActivated} {
		for _, outcome := range [...]string{snapshotSuccess, snapshotFailure} {
			snapshotStageAttempts.WithLabelValues(stage, outcome)
			snapshotStageDuration.WithLabelValues(stage, outcome)
		}
	}
	return func() { registry.Unregister(collector) }, nil
}
