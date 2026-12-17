// SPDX-FileCopyrightText: 2026 Deutsche Telekom AG
//
// SPDX-License-Identifier: Apache-2.0

//go:build testing

package metrics

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotMetricsEndpoint(t *testing.T) {
	t.Cleanup(snapshotStageTimestamp.Reset)
	t.Cleanup(snapshotStageAttempts.Reset)
	t.Cleanup(snapshotStageDuration.Reset)

	RecordSnapshotAttempt(SnapshotStageCreated, time.Unix(10_000, 0), 250*time.Millisecond, true)
	RecordSnapshotAttempt(SnapshotStageCreated, time.Unix(20_000, 0), 500*time.Millisecond, false)
	RecordSnapshotAttempt(SnapshotStagePrepared, time.Unix(30_000, 0), time.Second, false)

	assert.NotContains(t, ScrapeForTesting(t), "quasar_snapshot_zookeeper_connected")

	since := time.Now().Add(-5 * time.Minute)
	connected := true
	slowRead := false
	sinceCalls := 0
	unregister, err := RegisterSnapshotMetrics(func(ctx context.Context) time.Time {
		sinceCalls++
		if slowRead {
			if _, ok := ctx.Deadline(); ok {
				<-ctx.Done()
				return time.Time{}
			}
		}
		return since
	}, func() bool {
		return connected
	})
	require.NoError(t, err)
	t.Cleanup(unregister)

	body := ScrapeForTesting(t)
	assert.Contains(t, body, "\nquasar_snapshot_zookeeper_connected 1\n")
	assert.Contains(t, body, `quasar_snapshot_stage_timestamp_seconds{stage="created"} 10000`)
	assert.NotContains(t, body, `quasar_snapshot_stage_timestamp_seconds{stage="prepared"}`)
	assert.Contains(t, body, `quasar_snapshot_stage_attempts_total{outcome="success",stage="created"} 1`)
	assert.Contains(t, body, `quasar_snapshot_stage_attempts_total{outcome="failure",stage="created"} 1`)
	assert.Contains(t, body, `quasar_snapshot_stage_attempts_total{outcome="failure",stage="activated"} 0`)
	assert.Contains(t, body, `quasar_snapshot_stage_duration_seconds_sum{outcome="failure",stage="created"} 0.5`)
	assert.Contains(t, body, `quasar_snapshot_stage_duration_seconds_count{outcome="success",stage="created"} 1`)
	assert.NotContains(t, body, "snapshot_id")

	_, sample, ok := strings.Cut(body, "\nquasar_snapshot_pending_age_seconds ")
	require.True(t, ok)
	firstLine, _, _ := strings.Cut(sample, "\n")
	age, err := strconv.ParseFloat(firstLine, 64)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, age, 300.0)
	assert.LessOrEqual(t, age, time.Since(since).Seconds())

	slowRead = true
	body = ScrapeForTesting(t)
	assert.Contains(t, body, "\nquasar_snapshot_zookeeper_connected 1\n")
	assert.NotContains(t, body, "quasar_snapshot_pending_age_seconds", "timed-out read must omit the pending sample")
	assert.Contains(t, body, `quasar_snapshot_stage_attempts_total{outcome="success",stage="created"} 1`)

	connected = false
	callsBeforeDisconnectedScrape := sinceCalls
	body = ScrapeForTesting(t)
	assert.Contains(t, body, "\nquasar_snapshot_zookeeper_connected 0\n")
	assert.NotContains(t, body, "quasar_snapshot_pending_age_seconds", "disconnected state must skip ZooKeeper head reads")
	assert.Equal(t, callsBeforeDisconnectedScrape, sinceCalls, "disconnected scrape must not invoke pending-age RPC")

	connected = true
	slowRead = false
	since = time.Time{}
	assert.NotContains(t, ScrapeForTesting(t), "quasar_snapshot_pending_age_seconds")

	unregister()
	assert.NotContains(t, ScrapeForTesting(t), "quasar_snapshot_zookeeper_connected")
}
