package monitor

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	lpnet "github.com/livepeer/go-livepeer/net"
	"go.opencensus.io/tag"
)

func TestOrchestratorTagsNameTheRegisteredOrchestrator(t *testing.T) {
	// InitCensus registers process-wide views and can run only once per test binary.
	census.kOrchestratorURI = tag.MustNewKey("orchestrator_uri")
	census.kOrchestratorAddress = tag.MustNewKey("orchestrator_address")

	registered := common.HexToAddress("0x00000000000000000000000000000000000000b1")
	for _, nodeWallet := range []common.Address{common.HexToAddress("0x00000000000000000000000000000000000000a1"), registered} {
		ctx, err := tag.New(context.Background(), orchInfoTags(&lpnet.OrchestratorInfo{
			Address:      nodeWallet.Bytes(),
			TicketParams: &lpnet.TicketParams{Recipient: registered.Bytes()},
		})...)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := tag.FromContext(ctx).Value(census.kOrchestratorAddress); got != registered.String() {
			t.Fatalf("node wallet %s: orchestrator_address=%q, want %q", nodeWallet, got, registered)
		}
	}
}
