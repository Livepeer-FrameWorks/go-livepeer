package server

import (
	"bytes"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"testing"

	"github.com/golang/protobuf/proto"
	"github.com/livepeer/go-livepeer/core"
	"github.com/livepeer/go-livepeer/net"
	"github.com/livepeer/lpms/ffmpeg"
	"github.com/stretchr/testify/require"
)

// largeTSSegment returns a valid MPEG-TS segment of at least size bytes: a
// real segment followed by null packets, which probing skips.
func largeTSSegment(t *testing.T, size int) []byte {
	t.Helper()
	head, err := os.ReadFile("../core/test.ts")
	require.NoError(t, err)
	null := make([]byte, 188)
	null[0], null[1], null[2], null[3] = 0x47, 0x1f, 0xff, 0x10
	buf := bytes.NewBuffer(make([]byte, 0, size+188))
	buf.Write(head)
	for buf.Len() < size {
		buf.Write(null)
	}
	return buf.Bytes()
}

func liveHeapBytes() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// storedBytes sums what the gateway still serves from its memory storage for
// the given rendition of seqs 1..n of stream mid.
func storedBytes(t *testing.T, s *LivepeerServer, mid, rendition, ext string, n int) (total int, kept []int) {
	t.Helper()
	segHandler := getHLSSegmentHandler(s)
	for seq := 1; seq <= n; seq++ {
		u, err := url.Parse(fmt.Sprintf("/stream/%s/%s/%d%s", mid, rendition, seq, ext))
		require.NoError(t, err)
		data, err := segHandler(u)
		if err == nil && len(data) > 0 {
			total += len(data)
			kept = append(kept, seq)
		}
	}
	return total, kept
}

// A gateway whose pushes find no orchestrator (as when no compatible
// orchestrator is admitted) still stores each pushed source segment in its
// memory storage. With 20 s 2160p segments of about 72 MB, keeping the last
// twelve of them per stream fills a 1 GB gateway; what one stream keeps must
// be bounded in bytes, while the newest segment stays served.
func TestPush_LargeSegmentsWithoutOrchestratorsKeepBoundedMemory(t *testing.T) {
	require.True(t, pushResetWg.wait(), "timed out waiting for earlier tests")
	s, cancel := setupServerWithCancel()
	defer serverCleanup(s)
	defer cancel()

	const segSize = 16 << 20
	const pushes = 14
	seg := largeTSSegment(t, segSize)
	base := liveHeapBytes()
	for seq := 1; seq <= pushes; seq++ {
		for attempt := 0; attempt < 2; attempt++ { // the edge retries a failed push
			w := httptest.NewRecorder()
			s.HandlePush(w, httptest.NewRequest("POST", fmt.Sprintf("/live/bigseg/%d.ts", seq), bytes.NewReader(seg)))
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
		}
	}
	grown := liveHeapBytes() - base

	total, kept := storedBytes(t, s, "bigseg", "source", ".ts", pushes)
	require.Contains(t, kept, pushes, "the newest segment stays served")
	t.Logf("stream keeps %d MiB of source segments %v; live heap grew by %d MiB", total>>20, kept, grown>>20)
	limit := core.SegmentStoreMaxBytes + segSize
	require.LessOrEqualf(t, total, limit, "stream keeps %d MiB of source segments %v", total>>20, kept)
	require.LessOrEqualf(t, grown, int64(limit+segSize), "live heap grew by %d MiB after %d pushes of %d MiB", grown>>20, pushes, segSize>>20)
}

// With an orchestrator, every rendition of every segment is stored as well.
// The response still carries the renditions of the segment it answers, while
// older segments' source and renditions stop being kept once the stream holds
// more than its bound.
func TestPush_LargeRenditionsKeepBoundedMemoryAndStillAnswerWithData(t *testing.T) {
	oldProfs := BroadcastJobVideoProfiles
	defer func() { BroadcastJobVideoProfiles = oldProfs }()
	BroadcastJobVideoProfiles = []ffmpeg.VideoProfile{ffmpeg.P720p25fps16x9}

	require.True(t, pushResetWg.wait(), "timed out waiting for earlier tests")
	s, cancel := setupServerWithCancel()
	defer serverCleanup(s)
	defer cancel()
	ts, mux := stubNonLoopbackTLSServer(t)
	defer ts.Close()
	sd := &stubDiscovery{}
	sd.infos = []*net.OrchestratorInfo{{Transcoder: ts.URL, AuthToken: stubAuthToken}}
	s.LivepeerNode.OrchestratorPool = sd

	const segSize = 8 << 20
	const renditionSize = 8 << 20
	rendition := bytes.Repeat([]byte{0x47}, renditionSize)
	res, err := proto.Marshal(&net.TranscodeResult{Result: &net.TranscodeResult_Data{Data: &net.TranscodeData{
		Segments: []*net.TranscodedSegmentData{{Url: ts.URL + "/rendition", Pixels: 100}},
	}}})
	require.NoError(t, err)
	mux.HandleFunc("/segment", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(res)
	})
	mux.HandleFunc("/rendition", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rendition)
	})

	const pushes = 14
	seg := largeTSSegment(t, segSize)
	for seq := 1; seq <= pushes; seq++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", fmt.Sprintf("/live/bigrend/%d.ts", seq), bytes.NewReader(seg))
		req.Header.Set("Accept", "multipart/mixed")
		// The bound is what this test measures; a deadline well past an 8 MiB upload and download
		// keeps the segment budget out of it, also under the race detector.
		req.Header.Set(LIVERPEER_TRANSCODE_CONFIG_HEADER, `{"workload":"live","deadlineMs":30000}`)
		s.HandlePush(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		_, params, err := mime.ParseMediaType(w.Header().Get("Content-Type"))
		require.NoError(t, err)
		part, err := multipart.NewReader(w.Body, params["boundary"]).NextPart()
		require.NoError(t, err)
		body, err := io.ReadAll(part)
		require.NoError(t, err)
		require.Equalf(t, renditionSize, len(body), "push %d is answered with its rendition's data", seq)
	}

	src, keptSrc := storedBytes(t, s, "bigrend", "source", ".ts", pushes)
	rend, keptRend := storedBytes(t, s, "bigrend", ffmpeg.P720p25fps16x9.Name, ".ts", pushes)
	require.Contains(t, keptSrc, pushes)
	require.Contains(t, keptRend, pushes)
	limit := core.SegmentStoreMaxBytes + segSize + renditionSize
	require.LessOrEqualf(t, src+rend, limit, "stream keeps %d MiB: sources %v renditions %v", (src+rend)>>20, keptSrc, keptRend)
}

// Segments of a normal live stream stay well inside the bound, so the memory
// storage keeps serving its last twelve segments as before, also after the
// stream has pushed more than the bound in total.
func TestPush_SmallSegmentsKeepTheirPlaybackWindow(t *testing.T) {
	require.True(t, pushResetWg.wait(), "timed out waiting for earlier tests")
	s, cancel := setupServerWithCancel()
	defer serverCleanup(s)
	defer cancel()

	const pushes = 80
	seg := largeTSSegment(t, 1<<20)
	for seq := 1; seq <= pushes; seq++ {
		w := httptest.NewRecorder()
		s.HandlePush(w, httptest.NewRequest("POST", fmt.Sprintf("/live/smallseg/%d.ts", seq), bytes.NewReader(seg)))
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
	}
	_, kept := storedBytes(t, s, "smallseg", "source", ".ts", pushes)
	require.Equal(t, []int{69, 70, 71, 72, 73, 74, 75, 76, 77, 78, 79, 80}, kept)
}
