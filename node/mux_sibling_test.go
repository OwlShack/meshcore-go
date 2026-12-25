package node

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	meshcore "github.com/OwlShack/meshcore-go"
)

// scriptedModem fails sends while err returns one, and records each send.
type scriptedModem struct {
	mockModem
	err func() error
}

func (m *scriptedModem) SendData(data []byte) error {
	if m.err != nil {
		if err := m.err(); err != nil {
			return err
		}
	}
	return m.mockModem.SendData(data)
}

func recvPkt(t *testing.T, ch <-chan *meshcore.Packet) *meshcore.Packet {
	t.Helper()
	select {
	case p := <-ch:
		return p
	case <-time.After(2 * time.Second):
		t.Fatal("no packet delivered")
		return nil
	}
}

func collect(r Radio) chan *meshcore.Packet {
	ch := make(chan *meshcore.Packet, 64)
	r.SetDataHandler(func(p *meshcore.Packet) { ch <- p })
	return ch
}

func TestMux_SiblingPackets(t *testing.T) {
	modem := &mockModem{}
	mux := NewRadioMux(modem)
	defer mux.Stop()
	sender, sibling, observer := mux.NewRadio(WithSiblingPackets()), mux.NewRadio(WithSiblingPackets()), mux.NewRadio()
	own, got, seen := collect(sender), collect(sibling), collect(observer)
	var raw atomic.Int32
	sibling.(*virtualRadio).SetRawDataHandler(func([]byte, float32, int8, bool) { raw.Add(1) })

	for i := range 5 {
		if err := sender.SendData(muxFloodPacket(meshcore.PayloadTypeGrpTxt, []byte{byte(i), 2, 3})); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		p := recvPkt(t, got)
		if p.Payload[0] != byte(i) {
			t.Fatalf("packet %d carries %d: out of transmit order", i, p.Payload[0])
		}
		if !p.IsLocal() || !p.IsMarkedDoNotRetransmit() || p.HasSignalInfo {
			t.Fatalf("local=%v noRetransmit=%v signal=%v", p.IsLocal(), p.IsMarkedDoNotRetransmit(), p.HasSignalInfo)
		}
	}
	if len(own) != 0 || len(seen) != 0 || raw.Load() != 0 {
		t.Errorf("sender got %d, opted-out radio %d, raw handler %d; want 0 each", len(own), len(seen), raw.Load())
	}

	modem.inject(muxFloodPacket(meshcore.PayloadTypeGrpTxt, []byte{9, 9, 9}))
	if p := recvPkt(t, got); p.IsLocal() {
		t.Error("a received packet was marked local")
	}
	if raw.Load() != 1 {
		t.Errorf("raw handler ran %d times for a received packet, want 1", raw.Load())
	}
}

func TestMux_SiblingPacketsHonourTheFilter(t *testing.T) {
	mux := NewRadioMux(&mockModem{})
	defer mux.Stop()
	sender, sibling := mux.NewRadio(), mux.NewRadio(WithSiblingPackets())
	got := collect(sibling)
	sibling.SetPacketFilter(func(p *meshcore.Packet) bool { return p.PayloadType() == meshcore.PayloadTypeAdvert })
	_ = sender.SendData(muxFloodPacket(meshcore.PayloadTypeGrpTxt, []byte{1, 2, 3}))
	_ = sender.SendData(muxFloodPacket(meshcore.PayloadTypeAdvert, []byte{1, 2, 3}))
	if p := recvPkt(t, got); p.PayloadType() != meshcore.PayloadTypeAdvert {
		t.Fatalf("filtered packet type %s was delivered", p.PayloadTypeString())
	}
}

func TestMux_SiblingsNeverSeeAPacketThatWasNotSent(t *testing.T) {
	busy := errors.New("busy")
	var calls atomic.Int32
	modem := &scriptedModem{err: func() error {
		switch calls.Add(1) {
		case 1:
			return errors.New("failed")
		case 2:
			return busy
		}
		return nil
	}}
	mux := NewRadioMux(modem, WithMuxRetryable(func(err error) bool { return errors.Is(err, busy) }))
	defer mux.Stop()
	sender, sibling := mux.NewRadio(), mux.NewRadio(WithSiblingPackets())
	got := collect(sibling)

	_ = sender.SendData(muxFloodPacket(meshcore.PayloadTypeGrpTxt, []byte{1, 0, 0}))
	_ = sender.SendData(muxFloodPacket(meshcore.PayloadTypeGrpTxt, []byte{2, 0, 0}))
	if p := recvPkt(t, got); p.Payload[0] != 2 {
		t.Fatalf("sibling got packet %d, want only 2, the one retried and sent", p.Payload[0])
	}
	time.Sleep(3 * queuedRadioTickInterval)
	if len(got) != 0 {
		t.Errorf("%d extra packets delivered", len(got))
	}
}

func TestMux_SiblingHandlerCanReplyAndNeverOverlapsReception(t *testing.T) {
	modem := &mockModem{}
	mux := NewRadioMux(modem)
	defer mux.Stop()
	a, b := mux.NewRadio(WithSiblingPackets()), mux.NewRadio(WithSiblingPackets())
	replies := collect(a)
	var running, overlaps atomic.Int32
	b.SetDataHandler(func(p *meshcore.Packet) {
		if running.Add(1) > 1 {
			overlaps.Add(1)
		}
		time.Sleep(time.Millisecond)
		if p.IsLocal() {
			_ = b.SendData(muxFloodPacket(meshcore.PayloadTypeGrpTxt, []byte{0xEE, p.Payload[0], 0}))
		}
		running.Add(-1)
	})

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			modem.inject(muxFloodPacket(meshcore.PayloadTypeGrpTxt, []byte{7, 7, 7}))
		}
	})
	for i := range 10 {
		_ = a.SendData(muxFloodPacket(meshcore.PayloadTypeGrpTxt, []byte{byte(i), 1, 1}))
	}
	local := 0
	for local < 10 {
		if recvPktLocal(t, replies) {
			local++
		}
	}
	wg.Wait()
	if overlaps.Load() != 0 {
		t.Errorf("handler overlapped itself %d times", overlaps.Load())
	}
}

func recvPktLocal(t *testing.T, ch <-chan *meshcore.Packet) bool {
	t.Helper()
	return recvPkt(t, ch).IsLocal()
}

func TestMux_SiblingClosedOrStoppedGetsNothing(t *testing.T) {
	mux := NewRadioMux(&mockModem{})
	sender, closed, open := mux.NewRadio(), mux.NewRadio(WithSiblingPackets()), mux.NewRadio(WithSiblingPackets())
	gone, got := collect(closed), collect(open)
	_ = closed.(*virtualRadio).Close()
	_ = sender.SendData(muxFloodPacket(meshcore.PayloadTypeGrpTxt, []byte{1, 1, 1}))
	recvPkt(t, got)
	mux.Stop()
	mux.deliverSiblings(sentPacket{data: muxFloodPacket(meshcore.PayloadTypeGrpTxt, []byte{2, 2, 2})})
	if len(gone) != 0 || len(got) != 0 {
		t.Errorf("closed radio got %d, stopped mux delivered %d; want 0", len(gone), len(got))
	}
}

// Two nodes on one modem: a DM between them is delivered once, uncounted as reception, and never relayed.
func TestNode_SiblingPacketIsNotAReception(t *testing.T) {
	modem := &mockModem{}
	mux := NewRadioMux(modem, WithMuxAirtimeEstimator(func(int) uint32 { return 1 }))
	defer mux.Stop()
	sender := mux.NewRadio()
	n := New(seedIdentity(7), mux.NewRadio(WithSiblingPackets()),
		WithRxHold(func(*meshcore.Packet, int, uint32) time.Duration { return time.Hour }))
	n.SetAllowForwardHandler(func(*meshcore.Packet) bool { return true })
	got := make(chan *meshcore.Packet, 4)
	n.OnPacket(meshcore.PayloadTypeGrpTxt, func(p *meshcore.Packet) { got <- p })
	defer n.Stop()

	data := muxFloodPacket(meshcore.PayloadTypeGrpTxt, []byte{1, 2, 3, 4})
	_ = sender.SendData(data)
	recvPkt(t, got)
	if s := n.RouteStats(); s.FloodReceived != 0 || s.RxAirtimeMs != 0 || s.FloodRelays != 0 {
		t.Errorf("stats after a sibling's packet = %+v, want nothing received or relayed", s)
	}

	echo, _ := meshcore.PacketFromBytes(data)
	echo.AppendPathHash([]byte{0xBC})
	if !n.router.dedup.Contains(echo) {
		t.Error("a repeater's copy of the packet would not be treated as a duplicate")
	}
}
