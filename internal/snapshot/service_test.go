// SPDX-FileCopyrightText: 2026 Deutsche Telekom AG
//
// SPDX-License-Identifier: Apache-2.0

//go:build testing

package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Shopify/zk"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/telekom/quasar/internal/metrics"
	"github.com/telekom/quasar/internal/snapshot/mongo"
	"github.com/telekom/quasar/internal/snapshot/state"
	"github.com/telekom/quasar/internal/snapshot/zoo"
	"github.com/telekom/quasar/internal/test"
	"go.mongodb.org/mongo-driver/bson"
	mongodriver "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	testDatabase  = "quasar_snapshot_service_test"
	testSourceCol = "source"
	testTargetCol = "target"
	waitTimeout   = 30 * time.Second
	waitTick      = 50 * time.Millisecond
)

func TestService_PublishPreparedIncludesPreflightDuration(t *testing.T) {
	const metric = "stage_duration_seconds_sum"
	before := snapshotMetric(t, metrics.ScrapeForTesting(t), metric, "prepared", "failure")
	synctest.Test(t, func(t *testing.T) {
		// An out-of-range timestamp fails JSON encoding before any ZooKeeper write.
		head := &state.Head{HistoryEntry: state.HistoryEntry{Created: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}}
		started := time.Now()
		time.Sleep(100 * time.Millisecond)
		require.Error(t, (&Service{}).publishPrepared(head, started, 2*time.Second))
	})
	after := snapshotMetric(t, metrics.ScrapeForTesting(t), metric, "prepared", "failure")
	assert.InDelta(t, 2.1, after-before, 1e-9)
}

func TestService_UpdateHead(t *testing.T) {
	entry := func(id string) state.HistoryEntry {
		return state.HistoryEntry{ID: id, DocumentCount: 1, Created: time.Unix(0, 0)}
	}

	tests := []struct {
		name            string
		history         []state.HistoryEntry
		expectedHistory []string
	}{
		{
			name:            "AppendsPreviousHeadToHistory",
			history:         []state.HistoryEntry{},
			expectedHistory: []string{"current"},
		},
		{
			name:            "DropsOldestEntryBeyondThree",
			history:         []state.HistoryEntry{entry("h1"), entry("h2"), entry("h3")},
			expectedHistory: []string{"h2", "h3", "current"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			head := &state.Head{HistoryEntry: entry("current"), History: tt.history}
			token := &state.ResumeToken{Value: "token"}
			before := time.Now()

			(&Service{}).updateHead(head, state.HistoryEntry{ID: "next", DocumentCount: 42, Created: before}, token)

			assert.Equal(t, "next", head.ID)
			assert.EqualValues(t, 42, head.DocumentCount)
			assert.Same(t, token, head.ResumeToken)
			assert.Equal(t, before, head.Created)

			var historyIds []string
			for _, h := range head.History {
				historyIds = append(historyIds, h.ID)
			}
			assert.Equal(t, tt.expectedHistory, historyIds)
		})
	}
}

func TestService_ChangesPresent(t *testing.T) {
	tests := []struct {
		name            string
		headToken       *state.ResumeToken
		lastResumeToken *state.ResumeToken
		expected        bool
	}{
		{name: "NoEventReceived", headToken: &state.ResumeToken{Value: "a"}, expected: false},
		{name: "HeadWithoutToken", lastResumeToken: &state.ResumeToken{Value: "a"}, expected: false},
		{name: "SameToken", headToken: &state.ResumeToken{Value: "a"}, lastResumeToken: &state.ResumeToken{Value: "a"}, expected: false},
		{name: "DifferentToken", headToken: &state.ResumeToken{Value: "a"}, lastResumeToken: &state.ResumeToken{Value: "b"}, expected: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Service{head: &state.Head{ResumeToken: tt.headToken}, lastResumeToken: tt.lastResumeToken}
			assert.Equal(t, tt.expected, s.changesPresent())
		})
	}
}

// TestService_Integration shares one MongoDB replicaset and one ZooKeeper ensemble across all sub-tests.
// Sub-tests run sequentially and reset the znodes they depend on.
func TestService_Integration(t *testing.T) {
	mongoUri := test.SetupMongoReplicaSet(t)
	ensemble := test.SetupZooKeeper(t)

	zooClient, err := zoo.NewClient(ensemble.Addresses, 10*time.Second)
	require.NoError(t, err)
	t.Cleanup(zooClient.Disconnect)

	// The zoo client has no delete, so znodes are reset through a raw connection.
	zkConn, _, err := zk.Connect(ensemble.Addresses, 10*time.Second)
	require.NoError(t, err)
	t.Cleanup(zkConn.Close)

	resetZNodes := func(t *testing.T) {
		t.Helper()
		for _, path := range []string{zoo.ZNodePrepared, zoo.ZNodeActivated} {
			if err := zkConn.Delete(t.Context(), path, -1); !errors.Is(err, zk.ErrNoNode) {
				require.NoError(t, err)
			}
		}
	}

	rawMongo, err := mongodriver.Connect(t.Context(), options.Client().ApplyURI(mongoUri))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawMongo.Disconnect(context.Background()) })
	sourceCol := rawMongo.Database(testDatabase).Collection(testSourceCol)
	targetCol := rawMongo.Database(testDatabase).Collection(testTargetCol)

	countSnapshot := func(t *testing.T, snapshotId string) int64 {
		t.Helper()
		count, err := targetCol.CountDocuments(t.Context(), bson.M{"snapshotId": snapshotId})
		require.NoError(t, err)
		return count
	}

	readHead := func(t *testing.T, path string) state.Head {
		t.Helper()
		bytes, err := zooClient.Read(path)
		require.NoError(t, err)
		var head state.Head
		require.NoError(t, json.Unmarshal(bytes, &head))
		return head
	}

	activatedMatchesPrepared := func() bool {
		prepared, err := zooClient.Read(zoo.ZNodePrepared)
		if err != nil {
			return false
		}
		activated, err := zooClient.Read(zoo.ZNodeActivated)
		return err == nil && string(prepared) == string(activated)
	}

	newMongoClient := func(t *testing.T) *mongo.Client {
		t.Helper()
		client, err := mongo.NewClient(mongoUri, testDatabase, testSourceCol, testTargetCol, time.Second)
		require.NoError(t, err)
		t.Cleanup(client.Close)
		return client
	}

	t.Run("IsActivationPending", func(t *testing.T) {
		tests := []struct {
			name      string
			prepared  string
			activated string
			expected  bool
			expectErr bool
		}{
			{name: "PreparedMissing", expectErr: true},
			{name: "ActivatedMissing", prepared: "a", expected: true},
			{name: "HeadsEqual", prepared: "a", activated: "a", expected: false},
			{name: "HeadsDiffer", prepared: "b", activated: "a", expected: true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				resetZNodes(t)
				if tt.prepared != "" {
					require.NoError(t, zooClient.Write(zoo.ZNodePrepared, []byte(tt.prepared)))
				}
				if tt.activated != "" {
					require.NoError(t, zooClient.Write(zoo.ZNodeActivated, []byte(tt.activated)))
				}

				pending, err := (&Service{zoo: zooClient}).isActivationPending()
				assert.Equal(t, tt.expectErr, err != nil, "error: %v", err)
				assert.Equal(t, tt.expected, pending)
			})
		}
	})

	t.Run("ActivatePrepared", func(t *testing.T) {
		t.Run("CopiesPreparedToActivated", func(t *testing.T) {
			resetZNodes(t)
			prepared := `{"snapshotId":"snapshot-123","documentCount":1,"created":"2026-01-01T12:00:00Z"}`
			require.NoError(t, zooClient.Write(zoo.ZNodePrepared, []byte(prepared)))
			s := &Service{zoo: zooClient, activationPending: true}

			var logs bytes.Buffer
			previousLog := log
			log = zerolog.New(&logs).Level(zerolog.InfoLevel)
			t.Cleanup(func() { log = previousLog })
			const delay = 200 * time.Millisecond
			beforeMetrics := metrics.ScrapeForTesting(t)
			before := time.Now()
			s.activatePrepared(delay)
			elapsed := time.Since(before)
			afterMetrics := metrics.ScrapeForTesting(t)

			duration := snapshotMetric(t, afterMetrics, "stage_duration_seconds_sum", "activated", "success") -
				snapshotMetric(t, beforeMetrics, "stage_duration_seconds_sum", "activated", "success")
			assert.Positive(t, duration)
			// Compare with elapsed time so slow ZooKeeper requests do not look like a counted sleep.
			assert.GreaterOrEqual(t, elapsed.Seconds()-duration, (delay / 2).Seconds(), "the histogram must exclude the activation delay")

			activated, err := zooClient.Read(zoo.ZNodeActivated)
			require.NoError(t, err)
			assert.Equal(t, prepared, string(activated))
			assert.False(t, s.activationPending)
			var event struct {
				Level      string    `json:"level"`
				Stage      string    `json:"stage"`
				SnapshotID string    `json:"snapshotId"`
				PhaseAt    time.Time `json:"phaseAt"`
			}
			require.NoError(t, json.Unmarshal(logs.Bytes(), &event))
			assert.Equal(t, "info", event.Level)
			assert.Equal(t, "activated", event.Stage)
			assert.Equal(t, "snapshot-123", event.SnapshotID)
			assert.WithinRange(t, event.PhaseAt, before, time.Now())
		})

		t.Run("PendingAgeRequiresKnownHeads", func(t *testing.T) {
			resetZNodes(t)
			require.NoError(t, zooClient.Write(zoo.ZNodePrepared,
				[]byte(`{"snapshotId":"next","created":"2026-01-01T12:00:00Z"}`)))
			svc := &Service{zoo: zooClient}
			created := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
			assert.Equal(t, created, svc.pendingSince(t.Context()), "missing ACTIVATED is normal before the first activation")

			require.NoError(t, zooClient.Write(zoo.ZNodeActivated, []byte(`{"snapshotId":"previous"}`)))
			assert.Equal(t, created, svc.pendingSince(t.Context()))

			offline, err := zoo.NewClient(ensemble.Addresses, 10*time.Second)
			require.NoError(t, err)
			offline.Disconnect()
			assert.True(t, (&Service{zoo: offline}).pendingSince(t.Context()).IsZero(), "disconnected ZooKeeper makes pending unknown")

			_, err = zkConn.SetACL(t.Context(), zoo.ZNodeActivated, zk.WorldACL(zk.PermWrite|zk.PermAdmin), -1)
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := zkConn.SetACL(context.Background(), zoo.ZNodeActivated, zk.WorldACL(zk.PermAll), -1)
				require.NoError(t, err)
			})
			assert.True(t, svc.pendingSince(t.Context()).IsZero(), "cannot claim pending if ACTIVATED is unreadable")

			_, err = zkConn.SetACL(t.Context(), zoo.ZNodeActivated, zk.WorldACL(zk.PermAll), -1)
			require.NoError(t, err)
			assert.Equal(t, created, svc.pendingSince(t.Context()), "recovery does not reset the pending timestamp")

			require.NoError(t, zooClient.Write(zoo.ZNodeActivated, []byte(`{"snapshotId":"next"}`)))
			assert.True(t, svc.pendingSince(t.Context()).IsZero(), "the same ID is already active")

			require.NoError(t, zooClient.Write(zoo.ZNodeActivated, []byte(`{}`)))
			assert.True(t, svc.pendingSince(t.Context()).IsZero(), "invalid ACTIVATED makes pending unknown")
		})

		t.Run("KeepsPendingWhenPreparedMissing", func(t *testing.T) {
			resetZNodes(t)
			s := &Service{zoo: zooClient, activationPending: true}

			s.activatePrepared(0)

			ok, err := zooClient.Exists(zoo.ZNodeActivated)
			require.NoError(t, err)
			assert.False(t, ok)
			assert.True(t, s.activationPending)
		})
	})

	t.Run("StartFailsOnCorruptPreparedHead", func(t *testing.T) {
		resetZNodes(t)
		require.NoError(t, zooClient.Write(zoo.ZNodePrepared, []byte("not-json")))

		assert.Error(t, NewService(nil, zooClient, time.Second, 0, time.Second).Start())
	})

	t.Run("Cleanup", func(t *testing.T) {
		const active = "000000000000000000000002"
		const stale = "000000000000000000000001"

		setup := func(t *testing.T, staleCount int) *Service {
			t.Helper()
			resetZNodes(t)
			require.NoError(t, sourceCol.Drop(t.Context()))
			require.NoError(t, targetCol.Drop(t.Context()))
			client := newMongoClient(t)
			_, err := sourceCol.InsertOne(t.Context(), bson.M{"_id": "sub-1"})
			require.NoError(t, err)
			docs := []any{bson.M{"snapshotId": active, "subscriptionId": "active"}}
			for i := range staleCount {
				docs = append(docs, bson.M{"snapshotId": stale, "subscriptionId": i})
			}
			_, err = targetCol.InsertMany(t.Context(), docs)
			require.NoError(t, err)

			svc := NewService(client, zooClient, time.Hour, 0, time.Hour)
			t.Cleanup(svc.Stop)
			svc.head = &state.Head{HistoryEntry: state.HistoryEntry{ID: active, DocumentCount: 1}}
			svc.lastResumeToken = &state.ResumeToken{Value: "next"}
			head, err := json.Marshal(svc.head)
			require.NoError(t, err)
			require.NoError(t, zooClient.Write(zoo.ZNodePrepared, head))
			require.NoError(t, zooClient.Write(zoo.ZNodeActivated, head))
			return svc
		}

		t.Run("CommitBeforePrepared", func(t *testing.T) {
			svc := setup(t, 1)
			waitForCommit, releaseCommit := pauseMongo(t, rawMongo, "waitAfterCommandFinishesExecution",
				bson.M{"commands": bson.A{"commitTransaction"}})
			rebuilt := make(chan bool, 1)
			svc.svcWg.Go(func() { rebuilt <- svc.rebuildSnapshot() })
			waitForCommit()

			unpublished, err := svc.mongo.FindStaleSnapshotIds(t.Context(), []string{active, stale})
			require.NoError(t, err)
			require.Len(t, unpublished, 1, "the fresh commit must be visible to cleanup")
			require.Equal(t, active, readHead(t, zoo.ZNodePrepared).ID)
			if svc.headMu.TryLock() {
				svc.headMu.Unlock()
				t.Error("cleanup selection must be locked out until PREPARED is published")
			}

			cleaned := make(chan struct{})
			svc.svcWg.Go(func() {
				defer close(cleaned)
				svc.cleanupSnapshots()
			})
			releaseCommit()
			require.True(t, <-rebuilt)
			<-cleaned
			prepared := readHead(t, zoo.ZNodePrepared)
			require.Equal(t, unpublished[0], prepared.ID)
			assert.Equal(t, prepared.DocumentCount, countSnapshot(t, prepared.ID))
			assert.EqualValues(t, 0, countSnapshot(t, stale))
		})

		t.Run("CommitDuringDelete", func(t *testing.T) {
			svc := setup(t, 2048)
			staleIds := svc.collectStaleSnapshotIds()
			require.Equal(t, []string{stale}, staleIds)
			waitForDelete, releaseDelete := pauseMongo(t, rawMongo, "setYieldAllLocksHang",
				bson.M{"namespace": testDatabase + "." + testTargetCol})
			deleted := make(chan error, 1)
			svc.svcWg.Go(func() {
				_, err := svc.mongo.DeleteSnapshots(t.Context(), staleIds)
				deleted <- err
			})
			waitForDelete()

			id, inserted, err := svc.mongo.CreateSnapshot()
			require.NoError(t, err)
			require.Positive(t, inserted)
			releaseDelete()
			require.NoError(t, <-deleted)
			assert.Equal(t, inserted, countSnapshot(t, id))
			assert.EqualValues(t, 0, countSnapshot(t, stale))
			assert.EqualValues(t, 1, countSnapshot(t, active))
		})

		t.Run("ProtectsPreparedAndActivatedHistory", func(t *testing.T) {
			svc := setup(t, 1)
			require.NoError(t, zooClient.Write(zoo.ZNodePrepared,
				[]byte(`{"snapshotId":"prepared","history":[{"snapshotId":"prepared-history"}]}`)))
			require.NoError(t, zooClient.Write(zoo.ZNodeActivated,
				[]byte(`{"snapshotId":"activated","history":[{"snapshotId":"activated-history"}]}`)))
			protected := []string{"prepared", "prepared-history", "activated", "activated-history"}
			for _, id := range protected {
				_, err := targetCol.InsertOne(t.Context(), bson.M{"snapshotId": id})
				require.NoError(t, err)
			}
			svc.cleanupSnapshots()
			for _, id := range append(protected, active) {
				assert.EqualValues(t, 1, countSnapshot(t, id), "retained snapshot %s", id)
			}
			assert.EqualValues(t, 0, countSnapshot(t, stale))
		})

		t.Run("SkipsCleanupWithoutValidPreparedHead", func(t *testing.T) {
			svc := setup(t, 1)
			require.NoError(t, zooClient.Write(zoo.ZNodePrepared, []byte(`{}`)))
			svc.cleanupSnapshots()
			assert.EqualValues(t, 1, countSnapshot(t, stale))
		})

		t.Run("SkipsCleanupUntilPreparedWriteSucceeds", func(t *testing.T) {
			svc := setup(t, 1)
			_, err := zkConn.SetACL(t.Context(), zoo.ZNodePrepared, zk.WorldACL(zk.PermRead|zk.PermAdmin), -1)
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := zkConn.SetACL(context.Background(), zoo.ZNodePrepared, zk.WorldACL(zk.PermAll), -1)
				require.NoError(t, err)
			})
			require.False(t, svc.rebuildSnapshot())
			assert.True(t, svc.pendingSince(t.Context()).IsZero(), "a failed PREPARED publication does not create a pending sample")
			svc.cleanupSnapshots()
			assert.EqualValues(t, 1, countSnapshot(t, stale))

			_, err = zkConn.SetACL(t.Context(), zoo.ZNodePrepared, zk.WorldACL(zk.PermAll), -1)
			require.NoError(t, err)
			require.True(t, svc.rebuildSnapshot())
			svc.cleanupSnapshots()
			assert.EqualValues(t, 0, countSnapshot(t, stale))
		})
	})

	t.Run("Lifecycle", func(t *testing.T) {
		resetZNodes(t)
		require.NoError(t, sourceCol.Drop(t.Context()))
		require.NoError(t, targetCol.Drop(t.Context()))
		_, err := sourceCol.InsertMany(t.Context(), []any{bson.M{"_id": "sub-1"}, bson.M{"_id": "sub-2"}})
		require.NoError(t, err)

		svc := NewService(newMongoClient(t), zooClient, 100*time.Millisecond, 0, 100*time.Millisecond)
		require.NoError(t, svc.Start())
		t.Cleanup(svc.Stop)

		initial := readHead(t, zoo.ZNodePrepared)

		t.Run("InitializesHeadOnFreshStart", func(t *testing.T) {
			assert.Contains(t, metrics.ScrapeForTesting(t), "\nquasar_snapshot_zookeeper_connected 1\n")
			assert.NotEmpty(t, initial.ID)
			assert.EqualValues(t, 2, initial.DocumentCount)
			assert.Empty(t, initial.History)
			require.NotNil(t, initial.ResumeToken)
			assert.NotEmpty(t, initial.ResumeToken.Value)
			assert.EqualValues(t, 2, countSnapshot(t, initial.ID))
		})

		t.Run("ActivatesInitialHead", func(t *testing.T) {
			require.Eventually(t, activatedMatchesPrepared, waitTimeout, waitTick)
		})

		t.Run("CreatesSnapshotOnChange", func(t *testing.T) {
			_, err := sourceCol.InsertOne(t.Context(), bson.M{"_id": "sub-3"})
			require.NoError(t, err)

			require.Eventually(t, func() bool { return readHead(t, zoo.ZNodePrepared).ID != initial.ID }, waitTimeout, waitTick)

			next := readHead(t, zoo.ZNodePrepared)
			assert.EqualValues(t, 3, next.DocumentCount)
			assert.NotEqual(t, initial.ResumeToken.Value, next.ResumeToken.Value)
			require.Len(t, next.History, 1)
			assert.Equal(t, initial.ID, next.History[0].ID)
			assert.EqualValues(t, 3, countSnapshot(t, next.ID))

			require.Eventually(t, activatedMatchesPrepared, waitTimeout, waitTick)
		})

		t.Run("CleansUpStaleSnapshots", func(t *testing.T) {
			_, err := targetCol.InsertOne(t.Context(), bson.M{"snapshotId": "stale"})
			require.NoError(t, err)

			require.Eventually(t, func() bool { return countSnapshot(t, "stale") == 0 }, waitTimeout, waitTick)
			assert.EqualValues(t, 2, countSnapshot(t, initial.ID), "snapshots in the history must be retained")
		})

		t.Run("RestartResumesExistingHead", func(t *testing.T) {
			svc.Stop()
			prepared := readHead(t, zoo.ZNodePrepared)
			// Diverging heads simulate a crash between preparation and activation.
			require.NoError(t, zooClient.Write(zoo.ZNodeActivated, []byte(`{"snapshotId":"previous"}`)))

			_, err := zkConn.SetACL(t.Context(), zoo.ZNodeActivated, zk.WorldACL(zk.PermRead|zk.PermAdmin), -1)
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := zkConn.SetACL(context.Background(), zoo.ZNodeActivated, zk.WorldACL(zk.PermAll), -1)
				require.NoError(t, err)
			})

			beforeMetrics := metrics.ScrapeForTesting(t)
			beforeFailure := snapshotMetric(t, beforeMetrics, "stage_attempts_total", "activated", "failure")
			beforeSuccess := snapshotMetric(t, beforeMetrics, "stage_attempts_total", "activated", "success")
			restarted := NewService(newMongoClient(t), zooClient, 100*time.Millisecond, 0, time.Hour)
			require.NoError(t, restarted.Start())
			t.Cleanup(restarted.Stop)

			restarted.headMu.Lock()
			assert.Equal(t, prepared.ID, restarted.head.ID)
			assert.Equal(t, prepared.ResumeToken.Value, restarted.head.ResumeToken.Value)
			restarted.headMu.Unlock()

			assert.Equal(t, prepared.Created, restarted.pendingSince(t.Context()), "restart preserves the pending timestamp")
			restarted.activatePrepared(0)
			restarted.activationPendingMu.Lock()
			assert.True(t, restarted.activationPending)
			restarted.activationPendingMu.Unlock()
			assert.Equal(t, prepared.Created, restarted.pendingSince(t.Context()), "failed activation does not reset the age")
			afterFailure := metrics.ScrapeForTesting(t)
			assert.Greater(t, snapshotMetric(t, afterFailure, "stage_attempts_total", "activated", "failure"), beforeFailure)
			assert.Equal(t, beforeSuccess, snapshotMetric(t, afterFailure, "stage_attempts_total", "activated", "success"))

			_, err = zkConn.SetACL(t.Context(), zoo.ZNodeActivated, zk.WorldACL(zk.PermAll), -1)
			require.NoError(t, err)
			require.Eventually(t, activatedMatchesPrepared, waitTimeout, waitTick)
			restarted.Stop()
			afterRetry := metrics.ScrapeForTesting(t)
			assert.NotContains(t, afterRetry, "quasar_snapshot_zookeeper_connected")
			assert.Equal(t, beforeSuccess+1, snapshotMetric(t, afterRetry, "stage_attempts_total", "activated", "success"))
			assert.True(t, restarted.pendingSince(t.Context()).IsZero(), "successful retry removes the pending sample")
			assert.Equal(t, prepared.ID, readHead(t, zoo.ZNodePrepared).ID, "no snapshot without changes")
		})
	})
}

func snapshotMetric(t *testing.T, body, name, stage, outcome string) float64 {
	t.Helper()
	_, sample, found := strings.Cut(body, "\nquasar_snapshot_"+name+`{outcome="`+outcome+`",stage="`+stage+`"} `)
	if !found {
		return 0
	}
	value, _, _ := strings.Cut(sample, "\n")
	result, err := strconv.ParseFloat(value, 64)
	require.NoError(t, err)
	return result
}

func pauseMongo(t *testing.T, client *mongodriver.Client, name string, data bson.M) (func(), func()) {
	t.Helper()
	admin := client.Database("admin")
	var baseline struct{ Count int64 }
	require.NoError(t, admin.RunCommand(t.Context(), bson.D{
		{Key: "configureFailPoint", Value: name}, {Key: "mode", Value: "alwaysOn"}, {Key: "data", Value: data},
	}).Decode(&baseline))
	release := sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, admin.RunCommand(ctx, bson.D{
			{Key: "configureFailPoint", Value: name}, {Key: "mode", Value: "off"},
		}).Err())
	})
	t.Cleanup(release)
	return func() {
		require.NoError(t, admin.RunCommand(t.Context(), bson.D{
			{Key: "waitForFailPoint", Value: name},
			{Key: "timesEntered", Value: baseline.Count + 1},
			{Key: "maxTimeMS", Value: 10000},
		}).Err())
	}, release
}
