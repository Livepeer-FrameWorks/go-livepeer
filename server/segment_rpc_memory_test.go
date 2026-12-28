package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/golang/protobuf/proto"
	"github.com/livepeer/go-livepeer/core"
	"github.com/livepeer/go-livepeer/net"
	"github.com/livepeer/go-tools/drivers"
	"github.com/livepeer/lpms/ffmpeg"
	"github.com/livepeer/lpms/stream"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// sizedOutputTranscoder answers every segment with one rendition per
// requested profile, of size(seq) bytes.
type sizedOutputTranscoder struct{ size func(seq int) int }

func (b *sizedOutputTranscoder) Transcode(_ context.Context, md *core.SegTranscodingMetadata) (*core.TranscodeData, error) {
	td := &core.TranscodeData{}
	for range md.Profiles {
		td.Segments = append(td.Segments, &core.TranscodedSegmentData{Data: bytes.Repeat([]byte{0x47}, b.size(int(md.Seq))), Pixels: 1})
	}
	return td, nil
}

func (b *sizedOutputTranscoder) EndTranscodingSession(string) {}

// realTranscodeOrchestrator answers TranscodeSeg with the node's own transcode
// loop and session storage, as a running orchestrator does.
type realTranscodeOrchestrator struct {
	*mockOrchestrator
	real Orchestrator
}

func (o *realTranscodeOrchestrator) AuthToken(sessionID string, expiration int64) *net.AuthToken {
	return o.real.AuthToken(sessionID, expiration)
}

func (o *realTranscodeOrchestrator) TranscodeSeg(ctx context.Context, md *core.SegTranscodingMetadata, seg *stream.HLSSegment) (*core.TranscodeResult, error) {
	return o.real.TranscodeSeg(ctx, md, seg)
}

// memoryOrchestrator is an orchestrator with memory storage whose transcoder
// answers with renditions of the given sizes, for one gateway session.
type memoryOrchestrator struct {
	t        *testing.T
	memOS    *drivers.MemoryOS
	handler  http.Handler
	sess     *BroadcastSession
	profiles []ffmpeg.VideoProfile
	fetch    func(*url.URL) ([]byte, error)
}

func newMemoryOrchestrator(t *testing.T, sessionID string, profiles []ffmpeg.VideoProfile, size func(seq int) int) *memoryOrchestrator {
	oldStorage := drivers.NodeStorage
	memOS := drivers.NewMemoryDriver(nil)
	drivers.NodeStorage = memOS
	t.Cleanup(func() { drivers.NodeStorage = oldStorage })

	oldMaxSessions := core.MaxSessions
	core.MaxSessions = 10
	t.Cleanup(func() { core.MaxSessions = oldMaxSessions })

	node, err := core.NewLivepeerNode(nil, t.TempDir(), nil)
	require.NoError(t, err)
	node.Transcoder = &sizedOutputTranscoder{size: size}

	mo := &mockOrchestrator{}
	orch := &realTranscodeOrchestrator{mockOrchestrator: mo, real: core.NewOrchestrator(node, nil)}
	serviceURI, _ := url.Parse("https://orch.example")
	mo.On("VerifySig", mock.Anything, mock.Anything, mock.Anything).Return(true)
	mo.On("ServiceURI").Return(serviceURI)
	mo.On("Nodes").Return(nil)
	mo.On("Address").Return(ethcommon.Address{})
	mo.On("PriceInfo", mock.Anything).Return(&net.PriceInfo{}, nil)
	mo.On("TicketParams", mock.Anything, mock.Anything).Return(&net.TicketParams{}, nil)
	mo.On("ProcessPayment", mock.Anything, mock.Anything).Return(nil)
	mo.On("SufficientBalance", mock.Anything, mock.Anything).Return(true)
	mo.On("GetCapabilitiesPrices", mock.Anything).Return([]*net.PriceInfo{}, nil)
	mo.On("DebitFees", mock.Anything, mock.Anything, mock.Anything, mock.Anything)

	authToken := orch.AuthToken(sessionID, time.Now().Add(time.Hour).Unix())
	return &memoryOrchestrator{
		t:       t,
		memOS:   memOS,
		handler: serveSegmentHandler(orch),
		sess: &BroadcastSession{
			Broadcaster:      stubBroadcaster2(),
			Params:           &core.StreamParameters{ManifestID: core.RandomManifestID(), Profiles: profiles},
			OrchestratorInfo: &net.OrchestratorInfo{AuthToken: authToken},
		},
		profiles: profiles,
		// The orchestrator serves its renditions to the gateway through the
		// HLS segment handler, which reads the node's memory storage.
		fetch: getHLSSegmentHandler(nil),
	}
}

// submit sends segment seq and returns the rendition URLs of its answer.
func (o *memoryOrchestrator) submit(seq int) []string {
	t := o.t
	seg := &stream.HLSSegment{Data: []byte(fmt.Sprintf("segment %d", seq)), SeqNo: uint64(seq), Duration: 20}
	creds, err := genSegCreds(o.sess, seg, nil)
	require.NoError(t, err)
	resp := httpPostResp(o.handler, bytes.NewReader(seg.Data), map[string]string{paymentHeader: "", segmentHeader: creds})
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var tr net.TranscodeResult
	require.NoError(t, proto.Unmarshal(body, &tr))
	data := tr.GetData()
	require.NotNilf(t, data, "segment %d is answered with renditions, got %v", seq, tr.Result)
	var urls []string
	for _, s := range data.Segments {
		urls = append(urls, s.Url)
	}
	require.Len(t, urls, len(o.profiles))
	return urls
}

// download fetches a rendition URL as the gateway does after an answer and
// returns its length, or -1 when the orchestrator does not serve it.
func (o *memoryOrchestrator) download(uri string) int {
	u, err := url.Parse(uri)
	require.NoError(o.t, err)
	data, err := o.fetch(u)
	if err != nil {
		return -1
	}
	return len(data)
}

// An orchestrator stores the renditions of every segment in its session's
// memory storage until the gateway fetches them. For a 2160p ladder of 20 s
// segments, keeping the last twelve segments per rendition holds gigabytes on
// a CPU orchestrator next to the transcode itself; what one session keeps must
// be bounded in bytes, while every answered segment stays fetchable.
func TestServeSegment_LargeRenditionsKeepBoundedSessionMemory(t *testing.T) {
	const renditionSize = 8 << 20
	profiles := []ffmpeg.VideoProfile{ffmpeg.P720p60fps16x9, ffmpeg.P240p30fps16x9}
	o := newMemoryOrchestrator(t, "large-renditions", profiles, func(int) int { return renditionSize })
	const segments = 14
	for seq := 1; seq <= segments; seq++ {
		for _, u := range o.submit(seq) {
			require.Equalf(t, renditionSize, o.download(u), "rendition %s of segment %d", u, seq)
		}
	}

	stored := o.memOS.GetSession("large-renditions")
	require.NotNil(t, stored, "the transcode session is still running")
	total := 0
	var kept []int
	for seq := 1; seq <= segments; seq++ {
		for _, p := range profiles {
			if data := stored.GetData(fmt.Sprintf("large-renditions/%s/%d.ts", p.Name, seq)); len(data) > 0 {
				total += len(data)
				if p.Name == profiles[0].Name {
					kept = append(kept, seq)
				}
			}
		}
	}
	require.Contains(t, kept, segments, "the newest segment's renditions stay fetchable")
	limit := core.SegmentStoreMaxBytes + len(profiles)*renditionSize
	require.LessOrEqualf(t, total, limit, "session keeps %d MiB of renditions for segments %v", total>>20, kept)
}

// After many small segments, most of which the memory driver already evicted
// on its own, a large segment pushes the session past its bound. Making room
// must not cost the large segment its own rendition before the gateway
// fetched it.
func TestServeSegment_LargeSegmentAfterManySmallOnesStaysFetchable(t *testing.T) {
	profiles := []ffmpeg.VideoProfile{ffmpeg.P720p60fps16x9}
	o := newMemoryOrchestrator(t, "small-then-large", profiles, func(seq int) int {
		if seq == 33 {
			return 24 << 20
		}
		return 2 << 20
	})
	for seq := 1; seq <= 33; seq++ {
		size := 2 << 20
		if seq == 33 {
			size = 24 << 20
		}
		for _, u := range o.submit(seq) {
			require.Equalf(t, size, o.download(u), "rendition %s of segment %d", u, seq)
		}
	}
}

// Segments can reach the orchestrator out of order. A segment answered after
// a newer one stays fetchable until the gateway downloaded its renditions,
// although it is not the newest segment of the session.
func TestServeSegment_OutOfOrderSegmentStaysFetchableUntilDownloaded(t *testing.T) {
	const renditionSize = 33 << 20
	profiles := []ffmpeg.VideoProfile{ffmpeg.P720p60fps16x9}
	o := newMemoryOrchestrator(t, "out-of-order", profiles, func(int) int { return renditionSize })
	for _, u := range o.submit(2) {
		require.Equal(t, renditionSize, o.download(u))
	}
	for _, u := range o.submit(1) {
		require.Equalf(t, renditionSize, o.download(u), "rendition %s of the older segment answered last", u)
	}
	for _, u := range o.submit(3) {
		require.Equal(t, renditionSize, o.download(u))
	}
}
