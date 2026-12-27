package server

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/livepeer/go-livepeer/common"
	"github.com/livepeer/lpms/stream"
	"github.com/stretchr/testify/require"
	wireproto "google.golang.org/protobuf/proto"

	pb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

var (
	testNodeWallet          = ethcommon.HexToAddress("0x00000000000000000000000000000000000000a1")
	testRegisteredOrch      = ethcommon.HexToAddress("0x00000000000000000000000000000000000000b1")
	testOtherRegisteredOrch = ethcommon.HexToAddress("0x00000000000000000000000000000000000000b2")
)

func identitySession(url string, nodeWallet, recipient ethcommon.Address) *BroadcastSession {
	sess := StubBroadcastSession(url)
	sess.OrchestratorInfo.Address = nodeWallet.Bytes()
	sess.OrchestratorInfo.TicketParams.Recipient = recipient.Bytes()
	return sess
}

// identityCases covers an orchestrator that signs with a separate node wallet
// and one whose node wallet is its registered address.
var identityCases = []struct {
	name       string
	nodeWallet ethcommon.Address
}{
	{"separate node wallet", testNodeWallet},
	{"node wallet is the registered address", testRegisteredOrch},
}

// stakeCapture records the stakes selection weighs its candidates with.
type stakeCapture struct {
	addrs  []ethcommon.Address
	stakes map[ethcommon.Address]int64
}

func (c *stakeCapture) Select(_ context.Context, addrs []ethcommon.Address, stakes map[ethcommon.Address]int64, _ *big.Rat, _ map[ethcommon.Address]*big.Rat, _ map[ethcommon.Address]float64) ethcommon.Address {
	c.addrs, c.stakes = addrs, stakes
	return addrs[0]
}

func TestSelectionWeighsTheStakeOfTheRegisteredOrchestrator(t *testing.T) {
	for _, tc := range identityCases {
		t.Run(tc.name, func(t *testing.T) {
			capture := &stakeCapture{}
			store := &stubOrchestratorStore{orchs: []*common.DBOrch{{EthereumAddr: testRegisteredOrch.Hex(), Stake: 77}}}
			sel := &Selector{stakeRdr: &storeStakeReader{store: store}, selectionAlgorithm: capture}
			sel.sessions = []*BroadcastSession{identitySession("https://one.example:8935", tc.nodeWallet, testRegisteredOrch)}

			require.NotNil(t, sel.selectUnknownSession(context.Background()))
			require.Len(t, capture.addrs, 1)
			require.Equal(t, int64(77), capture.stakes[capture.addrs[0]], "candidate %s has no stake", capture.addrs[0])
		})
	}
}

// Two registered orchestrators hold separate stake even when one wallet runs
// the nodes of both.
func TestSelectionSeparatesRegisteredOrchestratorsSharingANodeWallet(t *testing.T) {
	capture := &stakeCapture{}
	sel := &Selector{stakeRdr: newStubStakeReader(), selectionAlgorithm: capture}
	sel.sessions = []*BroadcastSession{
		identitySession("https://one.example:8935", testNodeWallet, testRegisteredOrch),
		identitySession("https://two.example:8935", testNodeWallet, testOtherRegisteredOrch),
	}
	require.NotNil(t, sel.selectUnknownSession(context.Background()))
	require.Equal(t, []ethcommon.Address{testRegisteredOrch, testOtherRegisteredOrch}, capture.addrs)
}

func TestOutcomeTelemetryNamesTheRegisteredOrchestrator(t *testing.T) {
	want := strings.ToLower(testRegisteredOrch.Hex())
	for _, tc := range identityCases {
		t.Run(tc.name, func(t *testing.T) {
			queue := frameworksTestSpool(t)
			sess := identitySession("https://one.example:8935", tc.nodeWallet, testRegisteredOrch)
			sess.Params.TenantID = "22222222-2222-4222-8222-222222222222"
			seg := &stream.HLSSegment{Duration: 2, SeqNo: 1}
			emitFrameworksTranscodeOutcome(context.Background(), sess, seg, time.Now(), 0, 0, 0, nil, &ReceivedTranscodeResult{}, nil)
			emitFrameworksAIOutcome(context.Background(), sess, "pipeline", "model", true, nil, 0)

			records, err := queue.Pending(10)
			require.NoError(t, err)
			require.Len(t, records, 2)
			reported := map[string]string{}
			for _, record := range records {
				var event pb.GatewayTelemetryEvent
				require.NoError(t, wireproto.Unmarshal(record.Payload, &event))
				if event.GetTranscode() != nil {
					reported["transcode"] = event.GetTranscode().OrchAddr
				}
				if event.GetAi() != nil {
					reported["ai"] = event.GetAi().OrchAddr
				}
			}
			// The accepted-segment result and the filter decisions take the
			// address from the session.
			reported["session"] = sess.Address()
			require.Equal(t, map[string]string{"transcode": want, "ai": want, "session": want}, reported)
		})
	}
}

func TestPerfMetadataNamesTheRegisteredOrchestrator(t *testing.T) {
	store := newTestPerfStore(t)
	sharedOrchHealthStore()
	previous := globalOrchHealth
	globalOrchHealth = store
	t.Cleanup(func() { globalOrchHealth = previous })

	endpoint := "https://one.example:8935"
	sess := identitySession(endpoint, testNodeWallet, testRegisteredOrch)
	recordOrchPerf(sess, &stream.HLSSegment{Duration: 2}, time.Second, time.Second, &ReceivedTranscodeResult{}, nil)
	require.NotNil(t, store.perfQueue)
	t.Cleanup(func() { close(store.perfQueue) }) // ends the store's workers

	var serviceAddr string
	require.Eventually(t, func() bool {
		keys, err := store.rdb.Keys(context.Background(), "orchperf:*:"+endpoint).Result()
		if err != nil || len(keys) != 1 {
			return false
		}
		serviceAddr, err = store.rdb.HGet(context.Background(), keys[0], "service_addr").Result()
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "performance stays keyed by the endpoint")
	require.Equal(t, testRegisteredOrch.Hex(), serviceAddr)
}
