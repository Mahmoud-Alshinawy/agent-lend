package protocol

// Changes to an existing pairing, sent by an authenticated borrower. Lenders
// that predate them answer with an "unsupported_message" error.
const (
	// MsgPeerUnpair tells the lender this borrower removed it, so the lender
	// drops its own record of the borrower too.
	MsgPeerUnpair         MessageType = "peer.unpair"
	MsgPeerUnpairResponse MessageType = "peer.unpair.response"
	// MsgPairReverse hands the lender a ReverseInvite after pairing, to
	// finish a pairing that only worked in one direction.
	MsgPairReverse         MessageType = "pair.reverse"
	MsgPairReverseResponse MessageType = "pair.reverse.response"
)

// AuthCodeUnpaired is AuthResponse.Code when the lender has no active record
// of the borrower: the pairing is over and its token will never work again.
const AuthCodeUnpaired = "unpaired"

// PeerUnpairRequest is the (empty) payload of MsgPeerUnpair.
type PeerUnpairRequest struct{}

// PeerUnpairResponse confirms the lender forgot the borrower.
type PeerUnpairResponse struct {
	Removed bool `json:"removed"`
}

// PairReverseResponse reports whether the lender redeemed the invite.
type PairReverseResponse struct {
	Paired bool   `json:"paired"`
	Error  string `json:"error,omitempty"`
}
