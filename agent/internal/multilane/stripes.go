package multilane

import "time"

// BulkStripe is one bulk-capable WebRTC DataChannel (either the primary bulk
// lane or an auxiliary bulk-only PeerConnection stripe).
type BulkStripe interface {
	StripeID() int
	SendBinary([]byte) error
	BufferedAmount() uint64
	SetBufferedAmountLowThreshold(uint64)
	OnBufferedAmountLow(func())
	SetOnMessage(func([]byte))
	IsOpen() bool
}

// DirectStripeHost is optionally implemented by direct-mode ChannelSets (e.g.
// *peer.Peer) to support multi-PeerConnection bulk striping and adaptive UDP
// pacing. Relay ChannelSets do not implement it.
type DirectStripeHost interface {
	PrimaryBulkStripe() BulkStripe
	OpenAuxStripes(
		count int,
		rtt time.Duration,
		onOffer func(stripeID int, sdp string),
		onICE func(stripeID int, candidateJSON []byte),
		onStripeOpen func(BulkStripe),
		onStripeClose func(stripeID int),
	)
	HandleStripeAnswer(stripeID int, sdp string) error
	HandleStripeICE(stripeID int, candidateJSON []byte) error
	ActivatePacer(rtt time.Duration)
	OnPacerAck(uniqueBytes int64, now time.Time)
	DeactivatePacer()
	CloseAuxStripes()
}
