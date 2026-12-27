package net

// RegisteredAddress returns the on-chain address the orchestrator answers for:
// the ticket recipient, which holds the stake and is paid, or the node's own
// account when no recipient is named. The two differ when a node runs with a
// wallet of its own (-ethOrchAddr). Both are the remote's own claim. The
// result is empty when the response names neither.
func (o *OrchestratorInfo) RegisteredAddress() []byte {
	recipient := o.GetTicketParams().GetRecipient()
	for _, b := range recipient {
		if b != 0 {
			return recipient
		}
	}
	return o.GetAddress()
}
