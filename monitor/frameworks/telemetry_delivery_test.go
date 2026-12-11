package frameworks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/telemetryspool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// decklogSendLatency is how long Decklog takes to answer one
// SendGatewayTelemetry in production: it answers after its Kafka publish
// (decklog_event_processing_duration_seconds averaged 51 ms per gateway event
// on regional-eu-1, 2026-12-11).
const decklogSendLatency = 50 * time.Millisecond

// A busy EU gateway emits about 56 telemetry events/s, mostly discovery
// observations and candidate decisions. Delivered one at a time at 50 ms
// each, the spool drains about 20/s, stays at its record bound and drops the
// rest. Delivery has to keep up with that rate: 300 records at 50 ms each are
// delivered well within the 15 s one-at-a-time delivery takes.
func TestDeliveryKeepsUpWithDecklogLatency(t *testing.T) {
	q, err := telemetryspool.Open(telemetryspool.Config{Directory: t.TempDir()})
	require.NoError(t, err)
	const records = 300
	for i := 0; i < records; i++ {
		require.NoError(t, q.Enqueue(fmt.Sprintf("event-%d", i), []byte(fmt.Sprintf("payload-%d", i))))
	}
	var delivered atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		startDelivery(ctx, q, nil, func(ctx context.Context, raw []byte) error {
			select {
			case <-time.After(decklogSendLatency):
			case <-ctx.Done():
				return ctx.Err()
			}
			delivered.Add(1)
			return nil
		}, func(error) {})
	}()
	t.Cleanup(func() { cancel(); <-done })

	start := time.Now()
	require.Eventually(t, func() bool {
		count, _, _ := q.Stats()
		return count == 0
	}, 5*time.Second, 20*time.Millisecond, "the spool is not drained")
	t.Logf("delivered %d records in %s", delivered.Load(), time.Since(start))
	assert.EqualValues(t, records, delivered.Load())
}

// A record Decklog refuses stays in the spool for the next attempt; the
// records delivered beside it are acknowledged.
func TestDeliveryKeepsFailedRecords(t *testing.T) {
	q, err := telemetryspool.Open(telemetryspool.Config{Directory: t.TempDir()})
	require.NoError(t, err)
	for i := 0; i < 10; i++ {
		require.NoError(t, q.Enqueue(fmt.Sprintf("event-%d", i), []byte(fmt.Sprintf("payload-%d", i))))
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var errs atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		startDelivery(ctx, q, nil, func(ctx context.Context, raw []byte) error {
			if string(raw) == "payload-3" {
				return errors.New("decklog unavailable")
			}
			return nil
		}, func(error) { errs.Add(1) })
	}()
	t.Cleanup(func() { cancel(); <-done })

	require.Eventually(t, func() bool {
		count, _, _ := q.Stats()
		return count == 1 && errs.Load() > 0
	}, 5*time.Second, 10*time.Millisecond)
	rows, err := q.Pending(10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "payload-3", string(rows[0].Payload))
}

// captureWarnings records the warnings the telemetry writer logs for the rest
// of the test.
func captureWarnings(t *testing.T) func() []string {
	var lock sync.Mutex
	var lines []string
	old := warnf
	warnf = func(format string, args ...interface{}) {
		lock.Lock()
		defer lock.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { warnf = old })
	return func() []string {
		lock.Lock()
		defer lock.Unlock()
		return append([]string(nil), lines...)
	}
}

// A full spool refuses every event. Each refusal is counted, not logged: the
// EU gateways logged about 36 such lines per second. The drops are reported
// as one summary per interval, which then starts counting again.
func TestFullSpoolDropsAreSummarisedNotLoggedPerEvent(t *testing.T) {
	warnings := captureWarnings(t)
	q, err := telemetryspool.Open(telemetryspool.Config{Directory: t.TempDir(), MaxRecords: 1})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w := startSpoolWriter(ctx, q.Enqueue)

	const events = 500
	for i := 0; i < events; i++ {
		w.write(spoolEvent{id: fmt.Sprintf("event-%d", i), raw: []byte("payload")})
	}
	assert.Empty(t, warnings(), "no line per dropped event")

	w.logDropSummary()
	lines := warnings()
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], fmt.Sprintf("dropped %d events", events-1))
	assert.Contains(t, lines[0], "spool full")

	w.logDropSummary()
	assert.Len(t, warnings(), 1, "an interval without drops logs nothing")

	w.write(spoolEvent{id: "late", raw: []byte("payload")})
	w.logDropSummary()
	lines = warnings()
	require.Len(t, lines, 2)
	assert.True(t, strings.Contains(lines[1], "dropped 1 events"), lines[1])
}
