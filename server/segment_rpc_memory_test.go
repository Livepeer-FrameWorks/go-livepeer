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
	"github.com/livepeer/go-livepeer/core"
	"github.com/livepeer/go-livepeer/net"
	"github.com/livepeer/go-tools/drivers"
	"github.com/livepeer/lpms/ffmpeg"
	"github.com/livepeer/lpms/stream"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// bigOutputTranscoder answers every segment with one rendition of size bytes
// per requested profile.
type bigOutputTranscoder struct{ size int }

func (b *bigOutputTranscoder) Transcode(_ context.Context, md *core.SegTranscodingMetadata) (*core.TranscodeData, error) {
	td := &core.TranscodeData{}
	for range md.Profiles {
		td.Segments = append(td.Segments, &core.TranscodedSegmentData{Data: bytes.Repeat([]byte{0x47}, b.size), Pixels: 1})
	}
	return td, nil
}

func (b *bigOutputTranscoder) EndTranscodingSession(string) {}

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

// An orchestrator stores the renditions of every segment in its session's
// memory storage until the gateway fetches them. For a 2160p ladder of 20 s
// segments, keeping the last twelve segments per rendition holds gigabytes on
// a CPU orchestrator next to the transcode itself; what one session keeps must
// be bounded in bytes, while the newest segment stays fetchable.
func TestServeSegment_LargeRenditionsKeepBoundedSessionMemory(t *testing.T) {
	oldStorage := drivers.NodeStorage
	memOS := drivers.NewMemoryDriver(nil)
	drivers.NodeStorage = memOS
	t.Cleanup(func() { drivers.NodeStorage = oldStorage })

	oldMaxSessions := core.MaxSessions
	core.MaxSessions = 10
	t.Cleanup(func() { core.MaxSessions = oldMaxSessions })

	node, err := core.NewLivepeerNode(nil, t.TempDir(), nil)
	require.NoError(t, err)
	const renditionSize = 8 << 20
	node.Transcoder = &bigOutputTranscoder{size: renditionSize}

	mo := &mockOrchestrator{}
	orch := &realTranscodeOrchestrator{mockOrchestrator: mo, real: core.NewOrchestrator(node, nil)}
	handler := serveSegmentHandler(orch)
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

	authToken := orch.AuthToken("large-renditions", time.Now().Add(time.Hour).Unix())
	profiles := []ffmpeg.VideoProfile{ffmpeg.P720p60fps16x9, ffmpeg.P240p30fps16x9}
	sess := &BroadcastSession{
		Broadcaster:      stubBroadcaster2(),
		Params:           &core.StreamParameters{ManifestID: core.RandomManifestID(), Profiles: profiles},
		OrchestratorInfo: &net.OrchestratorInfo{AuthToken: authToken},
	}
	const segments = 14
	for seq := 1; seq <= segments; seq++ {
		seg := &stream.HLSSegment{Data: []byte(fmt.Sprintf("segment %d", seq)), SeqNo: uint64(seq), Duration: 20}
		creds, err := genSegCreds(sess, seg, nil)
		require.NoError(t, err)
		resp := httpPostResp(handler, bytes.NewReader(seg.Data), map[string]string{paymentHeader: "", segmentHeader: creds})
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}

	stored := memOS.GetSession(authToken.SessionId)
	require.NotNil(t, stored, "the transcode session is still running")
	total := 0
	var kept []int
	for seq := 1; seq <= segments; seq++ {
		for _, p := range profiles {
			if data := stored.GetData(fmt.Sprintf("%s/%s/%d.ts", authToken.SessionId, p.Name, seq)); len(data) > 0 {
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
