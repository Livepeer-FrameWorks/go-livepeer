package discovery

import (
	"context"
	"math/big"
	"net/url"
	"testing"
	"time"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/livepeer/go-livepeer/common"
	"github.com/livepeer/go-livepeer/core"
	"github.com/livepeer/go-livepeer/eth"
	"github.com/livepeer/go-livepeer/monitor/frameworks"
	"github.com/livepeer/go-livepeer/net"
	"github.com/livepeer/go-livepeer/pm"
	"github.com/livepeer/go-livepeer/server"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	fwpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/telemetryspool"
)

var (
	testNodeWallet     = ethcommon.HexToAddress("0x00000000000000000000000000000000000000a1")
	testRegisteredOrch = ethcommon.HexToAddress("0x00000000000000000000000000000000000000b1")
)

func splitWalletInfo(nodeWallet ethcommon.Address, uri string) *net.OrchestratorInfo {
	return &net.OrchestratorInfo{
		Transcoder:   uri,
		Address:      nodeWallet.Bytes(),
		TicketParams: &net.TicketParams{Recipient: testRegisteredOrch.Bytes()},
	}
}

func TestDiscoveryReportsTheRegisteredOrchestrator(t *testing.T) {
	want := hexutil.Encode(testRegisteredOrch.Bytes())
	for name, nodeWallet := range map[string]ethcommon.Address{"separate": testNodeWallet, "same": testRegisteredOrch} {
		t.Run(name, func(t *testing.T) {
			u, err := url.Parse("https://" + name + "-identity.test:8935")
			require.NoError(t, err)
			info := splitWalletInfo(nodeWallet, u.String())
			fresh := common.OrchestratorDescriptor{LocalInfo: &common.OrchestratorLocalInfo{URL: u}}

			require.Equal(t, want, knownOrchAddr(common.OrchestratorDescriptor{RemoteInfo: info}, nil), "cached response")
			require.Equal(t, want, discoveryOrchAddr(fresh, info), "answered call")
			require.Equal(t, want, discoveryOrchAddr(fresh, nil), "later failed call")
		})
	}
}

// A blocklist entry names an orchestrator by its registered address or by the
// wallet one of its nodes runs with; either keeps the node out.
func TestBlocklistMatchesRegisteredAddressAndNodeWallet(t *testing.T) {
	other := ethcommon.HexToAddress("0x00000000000000000000000000000000000000c1")
	for _, tc := range []struct {
		name    string
		listed  ethcommon.Address
		blocked bool
	}{
		{"registered address", testRegisteredOrch, true},
		{"node wallet", testNodeWallet, true},
		{"another orchestrator", other, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uris := stringsToURIs([]string{"https://blocklist-identity.test:8935"})
			pool := NewOrchestratorPool(&stubBroadcaster{}, uris, common.Score_Trusted, []string{hexutil.Encode(tc.listed.Bytes())}, 50*time.Millisecond)
			pool.getOrchInfo = func(context.Context, common.Broadcaster, *url.URL, server.GetOrchestratorInfoParams) (*net.OrchestratorInfo, error) {
				return splitWalletInfo(testNodeWallet, uris[0].String()), nil
			}
			infos, err := pool.GetOrchestrators(context.Background(), 1, newStubSuspender(), newStubCapabilities(), common.ScoreAtLeast(0))
			require.NoError(t, err)
			if tc.blocked {
				require.Empty(t, infos)
			} else {
				require.Len(t, infos, 1)
			}
		})
	}
}

func TestFilterDecisionNamesTheRegisteredOrchestrator(t *testing.T) {
	spoolDir := t.TempDir()
	t.Setenv("FRAMEWORKS_DECKLOG_GRPC_ADDR", "127.0.0.1:1")
	t.Setenv("FRAMEWORKS_DECKLOG_TLS_MODE", "insecure")
	t.Setenv("FRAMEWORKS_GATEWAY_ID", "identity-test")
	t.Setenv("FRAMEWORKS_CLUSTER_ID", "test-cluster")
	t.Setenv("FRAMEWORKS_CLUSTER_OWNER_TENANT_ID", "11111111-1111-4111-8111-111111111111")
	t.Setenv("FRAMEWORKS_TELEMETRY_SPOOL_DIR", spoolDir)
	t.Setenv("FRAMEWORKS_NETWORK_OBSERVER_URL", "")
	telemetryCtx, cancel := context.WithCancel(context.Background())
	require.NoError(t, frameworks.Init(telemetryCtx))
	t.Cleanup(func() {
		cancel()
		t.Setenv("FRAMEWORKS_DECKLOG_GRPC_ADDR", "")
		require.NoError(t, frameworks.Init(context.Background()))
	})

	dbh, dbraw, err := common.TempDB(t)
	require.NoError(t, err)
	defer dbh.Close()
	defer dbraw.Close()
	for _, o := range sampleDBOrchs() {
		require.NoError(t, dbh.UpdateOrch(o))
	}
	sender := &pm.MockSender{}
	sender.On("ValidateTicketParams", mock.Anything).Return(nil)
	node := &core.LivepeerNode{Database: dbh, Eth: &eth.StubClient{TotalStake: big.NewInt(0)}, Sender: sender}
	dbo := &DBOrchestratorPoolCache{
		store:                 dbh,
		rm:                    &stubRoundsManager{},
		node:                  node,
		bcast:                 core.NewBroadcaster(node),
		ticketParamsValidator: sender,
		discoveryTimeout:      time.Second,
	}
	oldGet := serverGetOrchInfo
	defer func() { serverGetOrchInfo = oldGet }()
	// The response quotes no price, so local policy rejects it.
	serverGetOrchInfo = func(_ context.Context, _ common.Broadcaster, uri *url.URL, _ server.GetOrchestratorInfoParams) (*net.OrchestratorInfo, error) {
		return splitWalletInfo(testNodeWallet, uri.String()), nil
	}
	_, err = dbo.GetOrchestrators(context.Background(), 1, newStubSuspender(), newStubCapabilities(), common.ScoreAtLeast(0))
	require.NoError(t, err)

	reader, err := telemetryspool.Open(telemetryspool.Config{Directory: spoolDir})
	require.NoError(t, err)
	reported := map[string]string{}
	require.Eventually(t, func() bool {
		rows, err := reader.Pending(100)
		if err != nil {
			return false
		}
		for _, row := range rows {
			var event fwpb.GatewayTelemetryEvent
			if proto.Unmarshal(row.Payload, &event) != nil {
				continue
			}
			if d := event.GetDecision(); d != nil {
				reported[d.Stage] = d.OrchAddr
			}
		}
		return len(reported) == 2
	}, 5*time.Second, 10*time.Millisecond, "decisions reported: %v", reported)
	require.Equal(t, map[string]string{
		"local_policy": testRegisteredOrch.Hex(),
		"admission":    hexutil.Encode(testRegisteredOrch.Bytes()),
	}, reported)
}
