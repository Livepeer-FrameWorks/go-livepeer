package net

import (
	"bytes"
	"testing"
)

func TestRegisteredAddress(t *testing.T) {
	node, registered, zero := bytes.Repeat([]byte{0xa1}, 20), bytes.Repeat([]byte{0xb1}, 20), make([]byte, 20)
	for _, tc := range []struct {
		name string
		info *OrchestratorInfo
		want []byte
	}{
		{"separate node wallet", &OrchestratorInfo{Address: node, TicketParams: &TicketParams{Recipient: registered}}, registered},
		{"node wallet is registered", &OrchestratorInfo{Address: registered, TicketParams: &TicketParams{Recipient: registered}}, registered},
		{"zero recipient", &OrchestratorInfo{Address: node, TicketParams: &TicketParams{Recipient: zero}}, node},
		{"empty recipient", &OrchestratorInfo{Address: node, TicketParams: &TicketParams{}}, node},
		{"no ticket params", &OrchestratorInfo{Address: node}, node},
		{"recipient only", &OrchestratorInfo{TicketParams: &TicketParams{Recipient: registered}}, registered},
		{"no identity", &OrchestratorInfo{}, nil},
		{"no response", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.info.RegisteredAddress(); !bytes.Equal(got, tc.want) {
				t.Fatalf("registered address %x, want %x", got, tc.want)
			}
		})
	}
}
