package node

import (
	"encoding/binary"
	"time"

	meshcore "github.com/OwlShack/meshcore-go"
)

// Bounds taken from firmware Dispatcher::checkRecv.
const (
	minRxDelay = 50 * time.Millisecond
	maxRxDelay = 32 * time.Second

	inboundQueueSize = 64
)

// onData runs inline on the radio's read goroutine unless a receive delay or hold is set,
// which routes every packet through the inbound goroutine to preserve arrival order.
func (n *Node) onData(pkt *meshcore.Packet) {
	if !pkt.IsLocal() {
		n.router.stats.rxAirtimeMs.Add(uint64(n.estAirtime(rawLen(pkt))))
	}
	if n.inbound == nil {
		n.processPacket(pkt)
		return
	}
	if d := n.inboundDelay(pkt); d > 0 {
		time.AfterFunc(d, func() { n.queueInbound(pkt) })
		return
	}
	n.queueInbound(pkt)
}

// rawLen is the serialised length of pkt.
func rawLen(pkt *meshcore.Packet) int {
	l := 2 + len(pkt.Path) + len(pkt.Payload)
	if pkt.IsTransport() {
		l += 4
	}
	return l
}

func (n *Node) inboundDelay(pkt *meshcore.Packet) time.Duration {
	if !pkt.IsRouteFlood() || pkt.IsLocal() {
		return 0
	}
	data, err := pkt.ToBytes()
	if err != nil {
		return 0
	}
	air := n.estAirtime(len(data))
	var d time.Duration
	if n.rxDelay != nil {
		if d = n.rxDelay(pkt, len(data), air); d < minRxDelay {
			d = 0
		}
		d = min(d, maxRxDelay)
	}
	if n.rxHold != nil {
		d += max(n.rxHold(pkt, len(data), air), 0)
	}
	return d
}

func (n *Node) queueInbound(pkt *meshcore.Packet) {
	select {
	case <-n.done:
		return
	default:
	}
	select {
	case n.inbound <- pkt:
	default:
		n.log.Warn("inbound queue full, dropping packet", "type", pkt.PayloadTypeString())
	}
}

// runInbound drains held packets one at a time so handlers never run concurrently.
func (n *Node) runInbound() {
	for {
		select {
		case <-n.done:
			return
		case pkt := <-n.inbound:
			n.processPacket(pkt)
		}
	}
}

func (n *Node) processPacket(pkt *meshcore.Packet) {
	select {
	case <-n.done:
		return
	default:
	}

	if n.retries.handlePacket(pkt) {
		return
	}

	// Catches ACKs passing through us as a relay, which routing would not deliver locally.
	if pkt.IsRouteDirect() && pkt.PayloadType() == meshcore.PayloadTypeAck && pkt.PathHashCount() > 0 {
		n.acks.handleACK(pkt)
	}

	if n.router.route(pkt) != RouteActionDeliver {
		return
	}

	if pkt.PayloadType() == meshcore.PayloadTypeAdvert {
		n.handleAdvert(pkt)
	}

	if pkt.PayloadType() == meshcore.PayloadTypeAck {
		n.acks.handleACK(pkt)
	}

	if pkt.PayloadType() == meshcore.PayloadTypeMultiPart {
		n.handleMultiPartACK(pkt)
	}

	n.receiveDatagram(pkt)
	n.dispatchPacket(pkt)
	n.router.relayFlood(pkt)
}

// handleMultiPartACK delivers the ACK carried by a multipart packet addressed to us.
func (n *Node) handleMultiPartACK(pkt *meshcore.Packet) {
	inner, _, ok := unwrapMultiAck(pkt)
	if !ok || n.router.dedup.HasSeen(inner) {
		return
	}
	if n.acks.handleACK(inner) {
		pkt.MarkDoNotRetransmit()
	}
}

func (n *Node) handleAdvert(pkt *meshcore.Packet) {
	adv, err := meshcore.AdvertFromBytes(pkt.Payload)
	if err != nil {
		n.log.Debug("failed to parse advert", "error", err)
		n.dispatchError(err)
		return
	}

	if n.Identity().Matches(adv.PublicKey) {
		return
	}

	if !adv.Verify() || adv.AppData().Name == "" {
		return
	}

	n.peers.UpdateWithHashSize(adv, pkt.SNR, pkt.RSSI, pkt.HasSignalInfo, pkt.Path, pkt.PathHashSize())
}

// receiveDatagram decrypts a flood or zero-hop datagram addressed to us, marking it do-not-retransmit on success.
func (n *Node) receiveDatagram(pkt *meshcore.Packet) {
	if !pkt.IsRouteFlood() && pkt.PathHashCount() > 0 {
		return
	}
	p := pkt.Payload
	switch pkt.PayloadType() {
	case meshcore.PayloadTypeTxtMsg, meshcore.PayloadTypeReq, meshcore.PayloadTypeResponse, meshcore.PayloadTypePath:
		if !n.Identity().IsHashMatch(p[:1]) {
			return
		}
		for _, peer := range n.peers.LookupByHash(p[1:2]) {
			secret, err := n.secrets.get(peer.Identity)
			if err != nil {
				continue
			}
			plain, err := meshcore.MACThenDecrypt(secret, p[2:])
			if err != nil {
				continue
			}
			if pkt.PayloadType() == meshcore.PayloadTypePath && !n.handlePeerPath(pkt, peer, secret, plain) {
				return
			}
			pkt.MarkDoNotRetransmit()
			return
		}
	case meshcore.PayloadTypeAnonReq:
		if !n.Identity().IsHashMatch(p[:1]) {
			return
		}
		sender, err := meshcore.NewIdentityFromBytes(p[1 : 1+meshcore.PubKeySize])
		if err != nil {
			return
		}
		secret, err := n.secrets.get(sender)
		if err != nil {
			return
		}
		if _, err := meshcore.MACThenDecrypt(secret, p[1+meshcore.PubKeySize:]); err == nil {
			pkt.MarkDoNotRetransmit()
		}
	}
}

// handlePeerPath learns a peer's out path from a decrypted PATH, returning false for a bad encoding.
func (n *Node) handlePeerPath(pkt *meshcore.Packet, peer *Peer, secret, plain []byte) bool {
	pp, err := meshcore.ParsePathPayload(plain)
	if err != nil {
		return false
	}
	n.peers.SetOutPath(peer.Identity.PublicKey(), pp.Path, pp.PathHashSize())
	if pp.ExtraType == meshcore.PayloadTypeAck && len(pp.Extra) >= 4 {
		n.acks.notifyCRC(binary.LittleEndian.Uint32(pp.Extra))
	}
	if pkt.IsRouteFlood() && !n.noReciprocalPath {
		if err := n.sendPathReturn(peer.Identity, secret, pkt, pp.Path, pp.PathHashSize(), reciprocalPathDelay); err != nil {
			n.dispatchError(err)
		}
	}
	return true
}

// reciprocalPathDelay is how long a reciprocal path return waits before it is sent.
const reciprocalPathDelay = 500 * time.Millisecond

// SendReciprocalPath tells peer the route flood took to reach us, sent direct along outPath (hashSize-byte hops) after
// delay, as Mesh.cpp does for a flood PATH; firmware chat nodes also resend it after 3 s to a peer still flooding.
func (n *Node) SendReciprocalPath(peer meshcore.Identity, flood *meshcore.Packet, outPath []byte, hashSize uint8, delay time.Duration) error {
	secret, err := n.secrets.get(peer)
	if err != nil {
		return err
	}
	return n.sendPathReturn(peer, secret, flood, outPath, hashSize, delay)
}

func (n *Node) sendPathReturn(peer meshcore.Identity, secret []byte, flood *meshcore.Packet, outPath []byte, hashSize uint8, delay time.Duration) error {
	body, err := (&meshcore.PathPayload{PathLength: flood.PathLength, Path: flood.Path}).ToBytes()
	if err != nil {
		return err
	}
	ret, err := meshcore.NewPath(n.Identity(), peer, body, secret)
	if err != nil {
		return err
	}
	payload, err := ret.ToBytes()
	if err != nil {
		return err
	}
	out := &meshcore.Packet{Header: meshcore.MakeHeader(meshcore.RouteTypeDirect, meshcore.PayloadTypePath, 0), Payload: payload}
	return n.SendDirect(out, outPath, hashSize, delay)
}

func (n *Node) dispatchPacket(pkt *meshcore.Packet) {
	n.router.stats.delivered.Add(1)
	n.handlerMu.RLock()
	handlers := n.handlers[pkt.PayloadType()]
	n.handlerMu.RUnlock()

	for _, h := range handlers {
		h(pkt)
	}
}

func (n *Node) dispatchError(err error) {
	n.cbMu.RLock()
	h := n.errH
	n.cbMu.RUnlock()
	if h != nil {
		h(err)
	}
}
