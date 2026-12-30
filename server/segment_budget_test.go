package server

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/protobuf/proto"
	"github.com/livepeer/go-livepeer/core"
	"github.com/livepeer/go-livepeer/net"
	"github.com/livepeer/go-tools/drivers"
	"github.com/livepeer/lpms/ffmpeg"
	"github.com/livepeer/lpms/stream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveSegmentBudget(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()
	live := &core.StreamParameters{Workload: core.WorkloadLive}
	vod := &core.StreamParameters{Workload: core.WorkloadVOD}

	assert.Equal(3*time.Second, resolveSegmentBudget(live, 0, 2.0, 0, now).total, "live falls back to segDur + 1s")
	assert.Equal(3*time.Second, resolveSegmentBudget(nil, 0, 2.0, 0, now).total, "no workload is live")
	assert.Equal(30*time.Second, resolveSegmentBudget(vod, 0, 2.0, 0, now).total)
	assert.Equal(2500*time.Millisecond, resolveSegmentBudget(live, 2500, 2.0, 0, now).total, "request deadline wins")
	vod.DeadlineMs = 20000
	assert.Equal(20*time.Second, resolveSegmentBudget(vod, 0, 2.0, 0, now).total, "stream deadline")
	assert.Equal(20*time.Second, resolveSegmentBudget(vod, 45000, 2.0, 0, now).total, "stream deadline caps the request")
	assert.Equal(15*time.Second, resolveSegmentBudget(vod, 15000, 2.0, 0, now).total)

	b := resolveSegmentBudget(live, 0, 2.0, 0, now)
	assert.Equal(now.Add(3*time.Second), b.deadline())
	assert.Equal(now.Add(2500*time.Millisecond), b.respondBy())
	assert.Equal(b.deadline(), b.processingDeadline(), "a steady segment's processing ends with its budget")
}

func TestResolveSessionSetupBudget(t *testing.T) {
	now := time.Now()
	live := &core.StreamParameters{Workload: core.WorkloadLive}
	cases := []struct {
		name              string
		params            *core.StreamParameters
		requestDeadlineMs int
		total, processing time.Duration
	}{
		{"live without a request deadline", live, 0, 5 * time.Second, 5 * time.Second},
		{"edge sends the allowance", live, 5000, 5 * time.Second, 5 * time.Second},
		{"edge sends its steady deadline", live, 3000, 3 * time.Second, 5 * time.Second},
		{"edge asks for more than the allowance", live, 8000, 8 * time.Second, 8 * time.Second},
		{"stream deadline plus the allowance caps the request", &core.StreamParameters{Workload: core.WorkloadLive, DeadlineMs: 3000}, 8000, 5 * time.Second, 5 * time.Second},
		{"vod stream deadline", &core.StreamParameters{Workload: core.WorkloadVOD, DeadlineMs: 30000}, 32000, 32 * time.Second, 32 * time.Second},
		{"vod default", &core.StreamParameters{Workload: core.WorkloadVOD}, 0, 32 * time.Second, 32 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := resolveSessionSetupBudget(c.params, c.requestDeadlineMs, 2.0, 0, now)
			assert.Equal(t, c.total, b.total)
			assert.Equal(t, now.Add(c.total), b.deadline())
			assert.Equal(t, now.Add(c.total-segmentResponseMargin), b.respondBy())
			assert.Equal(t, now.Add(c.processing), b.processingDeadline())
		})
	}
}

// A stream's minSpeed says how long an orchestrator may take over a segment, so
// the stream's deadlineMs never ends a segment sooner than that.
func TestSegmentBudgetCoversTheStreamsMinSpeed(t *testing.T) {
	now := time.Now()
	vod := &core.StreamParameters{Workload: core.WorkloadVOD, DeadlineMs: 30000, MinSpeed: 0.5}
	cases := []struct {
		name              string
		params            *core.StreamParameters
		requestDeadlineMs int
		segDur            float64
		ahead             int
		total, setup      time.Duration
	}{
		{"a short segment keeps the stream deadline", vod, 45000, 2, 0, 30 * time.Second, 32 * time.Second},
		{"a long segment gets its duration at minSpeed plus a second", vod, 81000, 40, 0, 81 * time.Second, 81 * time.Second},
		{"the edge asks for its setup allowance too", vod, 83000, 40, 0, 81 * time.Second, 83 * time.Second},
		{"the edge asks for no deadline", vod, 0, 40, 0, 81 * time.Second, 83 * time.Second},
		{"the edge asks for less", vod, 20000, 40, 0, 20 * time.Second, 20 * time.Second},
		{"segments of the stream still being transcoded come first", vod, 63000, 10, 2, 63 * time.Second, 63 * time.Second},
		{"the edge cannot claim segments ahead that are not there", vod, 63000, 10, 0, 30 * time.Second, 32 * time.Second},
		{"never more than the largest deadlineMs", vod, maxIngestDeadlineMs, 7200, 0, time.Hour, time.Hour},
		{"no minSpeed", &core.StreamParameters{Workload: core.WorkloadVOD, DeadlineMs: 30000}, 81000, 40, 0, 30 * time.Second, 32 * time.Second},
		{"live", &core.StreamParameters{Workload: core.WorkloadLive, DeadlineMs: 3000, MinSpeed: 0.5}, 81000, 40, 0, 3 * time.Second, 5 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.total, resolveSegmentBudget(c.params, c.requestDeadlineMs, c.segDur, c.ahead, now).total)
			assert.Equal(t, c.setup, resolveSessionSetupBudget(c.params, c.requestDeadlineMs, c.segDur, c.ahead, now).total)
		})
	}
}

func TestSegsInWorkBesides(t *testing.T) {
	cxn := &rtmpConnection{}
	assert.Zero(t, cxn.segsInWorkBesides(1))
	cxn.setSegInWork(1, true)
	cxn.setSegInWork(2, true)
	assert.Equal(t, 2, cxn.segsInWorkBesides(3))
	assert.Equal(t, 1, cxn.segsInWorkBesides(2), "a segment sent again does not wait for itself")
	cxn.setSegInWork(1, false)
	assert.Zero(t, cxn.segsInWorkBesides(2))
}

// The stream's next segment pays for a session setup until a session on the
// stream's reuse list has returned a result, and again once that session is
// gone.
func TestSessionSetupPending(t *testing.T) {
	sess := StubBroadcastSession("https://orch")
	bsm := bsmWithSessListExt([]*BroadcastSession{sess}, nil, true)
	assert.True(t, bsm.sessionSetupPending(), "a new stream")

	pool := bsm.trustedPool
	pool.lastSess = []*BroadcastSession{sess}
	assert.True(t, bsm.sessionSetupPending(), "its session has not answered yet")

	sess.markAnswered()
	assert.False(t, bsm.sessionSetupPending(), "its session answered")

	bsm.suspendAndRemoveOrch(context.Background(), sess, errors.New("test"))
	assert.True(t, bsm.sessionSetupPending(), "the session that answered left the pool")

	var nilBSM *BroadcastSessionsManager
	assert.True(t, nilBSM.sessionSetupPending())
}

func TestSegmentBudget_OneHedgePerSegment(t *testing.T) {
	b := resolveSegmentBudget(nil, 0, 2.0, 0, time.Now())
	copyOfB := b
	assert.True(t, b.takeHedge())
	assert.False(t, copyOfB.takeHedge(), "the hedge allowance is shared by every attempt of the segment")
	assert.False(t, segmentBudget{}.takeHedge(), "an unbudgeted segment never hedges")
}

func TestHedgeDelay(t *testing.T) {
	assert := assert.New(t)
	seg := &stream.HLSSegment{Duration: 2.0}
	assert.Equal(1200*time.Millisecond, hedgeDelay(seg, 0, false))
	assert.Equal(800*time.Millisecond, hedgeDelay(seg, 800*time.Millisecond, true))
	assert.Equal(1200*time.Millisecond, hedgeDelay(seg, 3*time.Second, true))
	assert.Equal(minHedgeDelay, hedgeDelay(seg, 10*time.Millisecond, true))
}

// A new stream whose first discovery came back empty waits for discovery
// within the segment budget instead of failing the segment at once.
func TestProcessSegment_WaitsForDiscoveryWithinBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	o := StubBroadcastSession(stubTestTranscoder(ctx, orchResultHandler(t, 0, "", &calls)))
	o.Params.Profiles = []ffmpeg.VideoProfile{ffmpeg.P144p30fps16x9}

	var discoveries atomic.Int32
	create := func() ([]*BroadcastSession, error) {
		// Orchestrators are not ready for the first two discovery rounds.
		if discoveries.Add(1) <= 2 {
			return nil, nil
		}
		return []*BroadcastSession{o}, nil
	}
	pool := NewSessionPool("test", 1, 1, newSuspender(), create, func(string) {}, &LIFOSelector{})
	bsm := &BroadcastSessionsManager{
		trustedPool:   pool,
		untrustedPool: NewSessionPool("test", 0, 0, newSuspender(), create, func(string) {}, &LIFOSelector{}),
	}
	pool.refreshSessions(ctx) // the empty refresh NewSessionManager does at stream start
	cxn := budgetTestConnection(bsm)

	seg := &stream.HLSSegment{Data: []byte("dummy"), Duration: 2.0}
	budget := resolveSegmentBudget(cxn.params, 0, seg.Duration, 0, time.Now())
	pctx, pcancel := context.WithDeadline(ctx, budget.deadline())
	defer pcancel()
	urls, err := processSegment(withSegmentBudget(pctx, budget), cxn, seg, nil)
	require.NoError(t, err)
	assert.Len(t, urls, 1)
	assert.EqualValues(t, 1, calls.Load())
}

// Without any orchestrator the wait ends with the budget, not before it.
func TestProcessSegment_NoOrchestratorWaitsOutBudget(t *testing.T) {
	create := func() ([]*BroadcastSession, error) { return nil, nil }
	pool := NewSessionPool("test", 1, 1, newSuspender(), create, func(string) {}, &LIFOSelector{})
	bsm := &BroadcastSessionsManager{
		trustedPool:   pool,
		untrustedPool: NewSessionPool("test", 0, 0, newSuspender(), create, func(string) {}, &LIFOSelector{}),
	}
	cxn := budgetTestConnection(bsm)
	seg := &stream.HLSSegment{Data: []byte("dummy"), Duration: 0.5}
	start := time.Now()
	budget := resolveSegmentBudget(cxn.params, 0, seg.Duration, 0, start)
	pctx, pcancel := context.WithDeadline(context.Background(), budget.deadline())
	defer pcancel()
	_, err := processSegment(withSegmentBudget(pctx, budget), cxn, seg, nil)
	assert.ErrorIs(t, err, errNoOrchs)
	assert.Equal(t, 503, pushErrorStatus(err))
	assert.GreaterOrEqual(t, time.Since(start), budget.total-50*time.Millisecond)
}

// An offchain gateway has no payment sender; dropping a failed orchestrator
// must not dereference it.
func TestNewSessionManager_OffchainRemoveSessionWithoutSender(t *testing.T) {
	n, _ := core.NewLivepeerNode(nil, "", nil)
	require.Nil(t, n.Sender)
	mid := core.RandomManifestID()
	bsm := NewSessionManager(context.TODO(), n, &core.StreamParameters{ManifestID: mid, OS: drivers.NewMemoryDriver(nil).NewSession(string(mid))})
	sess := StubBroadcastSession("https://orch")
	bsm.trustedPool.sessMap[sess.Transcoder()] = sess
	assert.NotPanics(t, func() { bsm.suspendAndRemoveOrch(context.Background(), sess, errors.New("test")) })
}

// A panic while processing a segment fails that segment instead of the
// gateway process.
func TestProcessSegmentDeduped_RecoversPanic(t *testing.T) {
	cxn := budgetTestConnection(bsmWithSessListExt(nil, nil, true))
	cxn.pl = nil // processSegment dereferences the playlist
	seg := &stream.HLSSegment{Data: []byte("dummy"), SeqNo: 9, Duration: 2.0}
	_, err := cxn.processSegmentDeduped(context.Background(), seg, &core.SegmentParameters{}, resolveSegmentBudget(cxn.params, 0, seg.Duration, 0, time.Now()))
	assert.ErrorIs(t, err, errSegmentPanic)
	assert.Equal(t, 500, pushErrorStatus(err))
}

// A re-POST of a segment joins the transcode started by an earlier request even
// after that request was abandoned, and gets the result.
func TestProcessSegmentDeduped_SurvivesLeaderCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	o := StubBroadcastSession(stubTestTranscoder(ctx, orchResultHandler(t, 400*time.Millisecond, "", &calls)))
	o.Params.Profiles = []ffmpeg.VideoProfile{ffmpeg.P144p30fps16x9}
	cxn := budgetTestConnection(bsmWithSessListExt([]*BroadcastSession{o}, nil, true))
	seg := &stream.HLSSegment{Data: []byte("dummy"), SeqNo: 5, Duration: 2.0}

	leaderCtx, leaderCancel := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := cxn.processSegmentDeduped(leaderCtx, seg, &core.SegmentParameters{}, resolveSegmentBudget(cxn.params, 0, seg.Duration, 0, time.Now()))
		leaderErr <- err
	}()
	time.Sleep(100 * time.Millisecond)
	leaderCancel()
	require.ErrorIs(t, <-leaderErr, context.Canceled)

	// Each push carries its own segment, as HandlePush builds one per request.
	repost := &stream.HLSSegment{Data: []byte("dummy"), SeqNo: 5, Duration: 2.0}
	urls, err := cxn.processSegmentDeduped(context.Background(), repost, &core.SegmentParameters{}, resolveSegmentBudget(cxn.params, 0, repost.Duration, 0, time.Now()))
	require.NoError(t, err)
	assert.Len(t, urls, 1)
	assert.EqualValues(t, 1, calls.Load(), "the re-POST must join, not transcode again")
}

// Without a result by respondBy the caller gets a definitive budget error ahead
// of the edge's deadline.
func TestProcessSegmentDeduped_RespondsBeforeDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	o := StubBroadcastSession(stubTestTranscoder(ctx, orchResultHandler(t, 10*time.Second, "", &calls)))
	o.Params.Profiles = []ffmpeg.VideoProfile{ffmpeg.P144p30fps16x9}
	cxn := budgetTestConnection(bsmWithSessListExt([]*BroadcastSession{o}, nil, true))
	seg := &stream.HLSSegment{Data: []byte("dummy"), SeqNo: 6, Duration: 1.0}

	start := time.Now()
	budget := resolveSegmentBudget(cxn.params, 0, seg.Duration, 0, start)
	_, err := cxn.processSegmentDeduped(context.Background(), seg, &core.SegmentParameters{}, budget)
	took := time.Since(start)
	require.ErrorIs(t, err, errSegmentBudgetExhausted)
	assert.InDelta(t, float64(budget.total-segmentResponseMargin), float64(took), float64(150*time.Millisecond))
}

// coldOrchHandler answers /segment with a successful transcode after the
// delay of its call: delays[i] for the i-th call, the last delay after that.
func coldOrchHandler(t *testing.T, delays []time.Duration, calls *atomic.Int32) http.HandlerFunc {
	tr := &net.TranscodeResult{Result: &net.TranscodeResult_Data{Data: &net.TranscodeData{
		Segments: []*net.TranscodedSegmentData{{Url: "https://orch/rendition.ts", Pixels: 100}},
	}}}
	buf, err := proto.Marshal(tr)
	require.NoError(t, err)
	return func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1)) - 1
		if n >= len(delays) {
			n = len(delays) - 1
		}
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-time.After(delays[n]):
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(buf)
	}
}

// slowRenditionDownload makes fetching a rendition from the orchestrator take
// d for the rest of the test.
func slowRenditionDownload(t *testing.T, d time.Duration) {
	old := downloadSeg
	t.Cleanup(func() { downloadSeg = old })
	downloadSeg = func(ctx context.Context, url string) ([]byte, error) {
		select {
		case <-time.After(d):
			return []byte("rendition"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// A cold session's first segment: the orchestrator answers late because it
// sets the session up first, and fetching the renditions runs past respondBy
// but ends within the budget. The push gets the renditions, not a 503 for a
// result the gateway already holds.
func TestProcessSegmentDeduped_ColdFirstSegmentWaitsForRenditionsInHand(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	o := StubBroadcastSession(stubTestTranscoder(ctx, coldOrchHandler(t, []time.Duration{1200 * time.Millisecond}, &calls)))
	o.Params.Profiles = []ffmpeg.VideoProfile{ffmpeg.P144p30fps16x9}
	o.BroadcasterOS = &stubOSSession{host: "https://gateway-storage"}
	slowRenditionDownload(t, 500*time.Millisecond)
	cxn := budgetTestConnection(bsmWithSessListExt([]*BroadcastSession{o}, nil, true))
	seg := &stream.HLSSegment{Data: []byte("dummy"), SeqNo: 0, Duration: 1.0}

	start := time.Now()
	budget := resolveSegmentBudget(cxn.params, 0, seg.Duration, 0, start)
	urls, err := cxn.processSegmentDeduped(context.Background(), seg, &core.SegmentParameters{}, budget)
	took := time.Since(start)
	require.NoError(t, err, "took=%s respondBy=%s", took, budget.respondBy().Sub(start))
	assert.Len(t, urls, 1)
	assert.Greater(t, took, budget.respondBy().Sub(start), "the renditions arrived after respondBy")
	assert.Less(t, took, budget.total, "the answer still lands within the budget")
	assert.EqualValues(t, 1, calls.Load())
}

// Holding for renditions in hand never outlasts the budget: when fetching
// them runs past the deadline the push gets the budget error at the deadline.
func TestProcessSegmentDeduped_RenditionsInHandHoldEndsAtDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	o := StubBroadcastSession(stubTestTranscoder(ctx, coldOrchHandler(t, []time.Duration{1200 * time.Millisecond}, &calls)))
	o.Params.Profiles = []ffmpeg.VideoProfile{ffmpeg.P144p30fps16x9}
	o.BroadcasterOS = &stubOSSession{host: "https://gateway-storage"}
	slowRenditionDownload(t, 5*time.Second)
	cxn := budgetTestConnection(bsmWithSessListExt([]*BroadcastSession{o}, nil, true))
	seg := &stream.HLSSegment{Data: []byte("dummy"), SeqNo: 0, Duration: 1.0}

	start := time.Now()
	budget := resolveSegmentBudget(cxn.params, 0, seg.Duration, 0, start)
	_, err := cxn.processSegmentDeduped(context.Background(), seg, &core.SegmentParameters{}, budget)
	took := time.Since(start)
	require.ErrorIs(t, err, errSegmentBudgetExhausted)
	assert.InDelta(t, float64(budget.total), float64(took), float64(150*time.Millisecond))
	// Processing ends with its own deadline; let it finish before the test
	// restores the rendition downloader it is still using.
	require.Eventually(t, func() bool {
		cxn.segCacheMu.Lock()
		defer cxn.segCacheMu.Unlock()
		return len(cxn.segFetching) == 0
	}, 2*time.Second, 10*time.Millisecond)
}

// The round trips of segments submitted before a session's first result
// include the orchestrator setting the session up. They must neither suspend
// the orchestrator nor make the session look too slow to reuse, or the
// gateway trades a warmed-up session for another cold one.
func TestProcessSegment_SessionSetupRoundTripIsNotSlowness(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	// Both answers take longer than the 2s segment; the first includes setup.
	o := StubBroadcastSession(stubTestTranscoder(ctx, coldOrchHandler(t, []time.Duration{2200 * time.Millisecond, 2100 * time.Millisecond, 100 * time.Millisecond}, &calls)))
	o.Params.Profiles = []ffmpeg.VideoProfile{ffmpeg.P144p30fps16x9}
	bsm := bsmWithSessListExt([]*BroadcastSession{o}, nil, true)
	cxn := budgetTestConnection(bsm)

	process := func(seq uint64) {
		seg := &stream.HLSSegment{Data: []byte("dummy"), SeqNo: seq, Duration: 2.0}
		budget := resolveSegmentBudget(cxn.params, 0, seg.Duration, 0, time.Now())
		pctx, pcancel := context.WithDeadline(ctx, budget.deadline())
		defer pcancel()
		urls, err := processSegment(withSegmentBudget(pctx, budget), cxn, seg, nil)
		require.NoError(t, err)
		require.Len(t, urls, 1)
	}

	process(0)
	o.lock.RLock()
	score := o.LatencyScore
	o.lock.RUnlock()
	assert.LessOrEqual(t, score, SELECTOR_LATENCY_SCORE_THRESHOLD, "a setup round trip must not mark the session for swapping")
	assert.Same(t, o, selectSession(ctx, []*BroadcastSession{o}, nil, 1, SELECTOR_LATENCY_SCORE_THRESHOLD), "the warmed-up session serves the next segment")

	process(1)
	assert.Contains(t, bsm.trustedPool.sessMap, o.Transcoder(), "one slow segment after setup must not remove the orchestrator")
	assert.Zero(t, bsm.trustedPool.sus.Suspended(o.Transcoder()), "one slow segment after setup must not suspend the orchestrator")
}

// useOrchHealthStore makes store the process-wide health store for the test.
func useOrchHealthStore(t *testing.T, store *orchHealthStore) {
	globalOrchHealthOnce.Do(func() {})
	old := globalOrchHealth
	globalOrchHealth = store
	t.Cleanup(func() { globalOrchHealth = old })
}

// The first result of a session includes the orchestrator setting the session
// up; it must not lower that orchestrator's shared performance score.
func TestSubmitSegment_SessionSetupRoundTripIsNotPerformance(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := newTestPerfStore(t)
	useOrchHealthStore(t, store)
	var calls atomic.Int32
	sess := StubBroadcastSession(stubTestTranscoder(ctx, coldOrchHandler(t, []time.Duration{0}, &calls)))
	sess.Params.Profiles = []ffmpeg.VideoProfile{ffmpeg.P144p30fps16x9}
	sess.Params.Workload = core.WorkloadLive
	key := perfKey("eu", core.WorkloadLive, "P144p30fps16x9", sess.Transcoder())
	samples := func() string {
		v, _ := store.rdb.HGet(context.Background(), key, "samples").Result()
		return v
	}
	seg := &stream.HLSSegment{Data: []byte("dummy"), Duration: 2.0}

	_, err := SubmitSegment(ctx, sess.Clone(), seg, nil, 0, false)
	require.NoError(t, err)
	time.Sleep(300 * time.Millisecond)
	assert.Empty(t, samples(), "the session's first round trip is not a performance sample")

	sess.markAnswered()
	_, err = SubmitSegment(ctx, sess.Clone(), seg, nil, 0, false)
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return samples() == "1" }, 2*time.Second, 20*time.Millisecond)
}

// observeSubmissionFailures records the upload and response-body failures
// and the cut reasons SubmitSegment counts for the rest of the test.
func observeSubmissionFailures(t *testing.T) (uploads, bodies *atomic.Int32, cuts *atomic.Value) {
	uploads, bodies, cuts = &atomic.Int32{}, &atomic.Int32{}, &atomic.Value{}
	cuts.Store("")
	oldUpload, oldBody, oldCut := countSegmentUploadFailed, countSegmentReadBodyFailed, countSubmissionCut
	countSegmentUploadFailed = func(context.Context, uint64, uint64, error, string) { uploads.Add(1) }
	countSegmentReadBodyFailed = func(context.Context, uint64, uint64, error) { bodies.Add(1) }
	countSubmissionCut = func(_ context.Context, reason string) { cuts.Store(cuts.Load().(string) + reason) }
	t.Cleanup(func() {
		countSegmentUploadFailed, countSegmentReadBodyFailed, countSubmissionCut = oldUpload, oldBody, oldCut
	})
	return uploads, bodies, cuts
}

// stalledOrchHandler answers /segment with nothing until the gateway gives up
// on the request: before the response headers, or after them when
// headersFirst is set. arrived receives one value per request.
func stalledOrchHandler(headersFirst bool, arrived chan<- struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if headersFirst {
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		arrived <- struct{}{}
		<-r.Context().Done()
	}
}

// A submission the gateway ends itself, because another orchestrator answered
// the segment or the segment's processing ended, says nothing about its
// orchestrator: it is counted as a cut with its reason, never as an upload or
// response failure.
func TestSubmitSegment_CutSubmissionIsNotAFailure(t *testing.T) {
	cases := []struct {
		name         string
		headersFirst bool
		end          func(cancel context.CancelCauseFunc)
		deadline     time.Duration
		reason       string
	}{
		{name: "hedge lost before response headers", end: func(cancel context.CancelCauseFunc) { cancel(errHedgeLost) }, reason: submissionCutHedgeLost},
		{name: "hedge lost while transcoding", headersFirst: true, end: func(cancel context.CancelCauseFunc) { cancel(errHedgeLost) }, reason: submissionCutHedgeLost},
		{name: "segment processing cancelled", end: func(cancel context.CancelCauseFunc) { cancel(nil) }, reason: submissionCutSegmentEnded},
		{name: "segment budget ended while transcoding", headersFirst: true, deadline: 300 * time.Millisecond, reason: submissionCutSegmentEnded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uploads, bodies, cuts := observeSubmissionFailures(t)
			serverCtx, stopServer := context.WithCancel(context.Background())
			defer stopServer()
			arrived := make(chan struct{}, 1)
			sess := StubBroadcastSession(stubTestTranscoder(serverCtx, stalledOrchHandler(tc.headersFirst, arrived)))
			sess.Params.Profiles = []ffmpeg.VideoProfile{ffmpeg.P144p30fps16x9}
			sess.Params.Workload = core.WorkloadLive

			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			if tc.deadline > 0 {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, tc.deadline)
				defer stop()
				ctx = withSegmentBudget(ctx, resolveSegmentBudget(sess.Params, int(tc.deadline.Milliseconds()), 2.0, 0, time.Now()))
			}
			go func() {
				<-arrived
				if tc.headersFirst {
					// Let the response headers reach the gateway so the cut
					// lands while it waits for the body.
					time.Sleep(100 * time.Millisecond)
				}
				if tc.end != nil {
					tc.end(cancel)
				}
			}()
			_, err := SubmitSegment(ctx, sess.Clone(), &stream.HLSSegment{Data: []byte("dummy"), Duration: 2.0}, nil, 0, false)
			require.Error(t, err)
			assert.Zero(t, uploads.Load(), "a cut submission is not an upload failure")
			assert.Zero(t, bodies.Load(), "a cut submission is not a response failure")
			assert.Equal(t, tc.reason, cuts.Load(), "a cut submission is counted once with its reason")
		})
	}
}

// An orchestrator that cannot be reached while the segment still wants its
// answer is an upload failure.
func TestSubmitSegment_UnreachableOrchestratorIsAnUploadFailure(t *testing.T) {
	uploads, bodies, cuts := observeSubmissionFailures(t)
	ts, _ := stubTLSServer()
	ts.Close()
	sess := StubBroadcastSession(ts.URL)
	sess.Params.Profiles = []ffmpeg.VideoProfile{ffmpeg.P144p30fps16x9}
	_, err := SubmitSegment(context.Background(), sess.Clone(), &stream.HLSSegment{Data: []byte("dummy"), Duration: 2.0}, nil, 0, false)
	require.Error(t, err)
	assert.Equal(t, int32(1), uploads.Load())
	assert.Zero(t, bodies.Load())
	assert.Empty(t, cuts.Load())
}
