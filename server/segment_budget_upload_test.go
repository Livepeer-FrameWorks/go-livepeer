package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/livepeer/go-livepeer/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// throttledReader hands out data at an even rate so that all of it takes
// total, like an edge uploading a segment over a slow link. After the data it
// blocks until stall closes when stall is set.
type throttledReader struct {
	data   []byte
	total  time.Duration
	stall  <-chan struct{}
	served int
}

func newThrottledReader(data []byte, total time.Duration) *throttledReader {
	return &throttledReader{data: data, total: total}
}

func (r *throttledReader) Read(p []byte) (int, error) {
	if r.served >= len(r.data) {
		if r.stall != nil {
			<-r.stall
		}
		return 0, io.EOF
	}
	n := len(r.data) - r.served
	if max := len(r.data)/20 + 1; n > max {
		n = max
	}
	if n > len(p) {
		n = len(p)
	}
	time.Sleep(time.Duration(int64(r.total) * int64(n) / int64(len(r.data))))
	copy(p, r.data[r.served:r.served+n])
	r.served += n
	return n, nil
}

// warmSessionStream returns a gateway whose stream "mani" has one warm
// orchestrator session that answers every segment after transcode.
func warmSessionStream(t *testing.T, transcode time.Duration) (*LivepeerServer, *atomic.Int32) {
	s, cancel := setupServerWithCancel()
	t.Cleanup(func() {
		serverCleanup(s)
		cancel()
	})
	var calls atomic.Int32
	cxn, sess := singleOrchConnection(t, coldOrchHandler(t, []time.Duration{transcode}, &calls), true)
	sess.Params.ManifestID = "mani"
	cxn.mid = "mani"
	cxn.params.ManifestID = "mani"
	slowRenditionDownload(t, 0)
	s.connectionLock.Lock()
	s.rtmpConnections["mani"] = cxn
	s.connectionLock.Unlock()
	return s, &calls
}

// postThroughServer posts body to the gateway's push handler over a real HTTP
// connection and returns the status and how long the push took.
func postThroughServer(t *testing.T, s *LivepeerServer, path string, body io.Reader, size int, clientTimeout time.Duration) (int, time.Duration, error) {
	srv := httptest.NewServer(http.HandlerFunc(s.HandlePush))
	t.Cleanup(srv.Close)
	req, err := http.NewRequest(http.MethodPost, srv.URL+path, body)
	require.NoError(t, err)
	req.ContentLength = int64(size)
	req.Header.Set("Content-Duration", "2000")
	req.Header.Set(LIVERPEER_TRANSCODE_CONFIG_HEADER, `{"workload":"live","deadlineMs":3000}`)
	client := &http.Client{Timeout: clientTimeout}
	start := time.Now()
	resp, err := client.Do(req)
	took := time.Since(start)
	if err != nil {
		return 0, took, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, took, nil
}

// A 2 s live segment uploaded over 1.8 s, which an orchestrator transcodes in
// 1.4 s, fits its 3 s budget: the budget counts from the end of the upload,
// so the transcode gets the whole budget and the push answers 200 instead of
// 503 at 2.5 s after the upload started.
func TestPush_SlowUploadDoesNotSpendTheSegmentBudget(t *testing.T) {
	s, calls := warmSessionStream(t, 1400*time.Millisecond)
	data := validPushSegment(t)

	code, took, err := postThroughServer(t, s, "/live/mani/5.ts", newThrottledReader(data, 1800*time.Millisecond), len(data), 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code, "took=%s", took)
	assert.EqualValues(t, 1, calls.Load())
	assert.Less(t, took, 1800*time.Millisecond+3*time.Second, "the answer comes within upload + budget")
}

// A vod stream's deadlineMs does not end a segment that its minSpeed still gives
// time: 2 s at minSpeed 1 may take 3 s, so an orchestrator that needs 1.5 s
// answers in time although the stream's deadlineMs is 1 s.
func TestPush_VODSegmentGetsTheTimeItsMinSpeedAllows(t *testing.T) {
	s, calls := warmSessionStream(t, 1500*time.Millisecond)
	params := s.rtmpConnections["mani"].params
	params.Workload, params.DeadlineMs, params.MinSpeed = core.WorkloadVOD, 1000, 1
	data := validPushSegment(t)

	code, took, err := postThroughServer(t, s, "/live/mani/5.ts", bytes.NewReader(data), len(data), 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code, "took=%s", took)
	assert.EqualValues(t, 1, calls.Load())
}

// An upload that stalls is bounded by the body read deadline, apart from the
// segment budget: the push fails with 408 instead of holding the request
// open for as long as the edge keeps the connection. The request's 3 s
// deadlineMs is longer than the 300 ms read timeout, so it sets the limit.
func TestPush_StalledUploadFailsAtTheBodyReadDeadline(t *testing.T) {
	old := pushBodyReadTimeout
	pushBodyReadTimeout = 300 * time.Millisecond
	t.Cleanup(func() { pushBodyReadTimeout = old })
	s, calls := warmSessionStream(t, 100*time.Millisecond)
	data := validPushSegment(t)
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })
	body := newThrottledReader(data[:len(data)/2], 50*time.Millisecond)
	body.stall = stall

	code, took, err := postThroughServer(t, s, "/live/mani/5.ts", body, len(data), 5*time.Second)
	require.NoError(t, err, "the gateway answers a stalled upload; took=%s", took)
	assert.Equal(t, http.StatusRequestTimeout, code)
	assert.GreaterOrEqual(t, took, 3*time.Second)
	assert.Less(t, took, 4*time.Second)
	assert.Zero(t, calls.Load(), "a partial segment is never transcoded")
}

// The body read deadline ends with the body: a push whose transcode runs
// past it still answers 200, so the expired deadline never cancels the
// request while the segment is processed.
func TestPush_BodyReadDeadlineDoesNotCancelProcessing(t *testing.T) {
	old := pushBodyReadTimeout
	pushBodyReadTimeout = 300 * time.Millisecond
	t.Cleanup(func() { pushBodyReadTimeout = old })
	s, calls := warmSessionStream(t, 1200*time.Millisecond)
	data := validPushSegment(t)

	code, took, err := postThroughServer(t, s, "/live/mani/5.ts", bytes.NewReader(data), len(data), 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code, "took=%s", took)
	assert.EqualValues(t, 1, calls.Load())
}
