package node

import (
	"encoding/hex"
	"log/slog"
	"sync"
	"time"

	meshcore "github.com/OwlShack/meshcore-go"
)

type Modem interface {
	SendData(data []byte) error
	SetDataHandler(func(data []byte, snr float32, rssi int8, hasSignalInfo bool))
	AddOutboundHandler(h func([]byte))
}

// DeadNotifier is implemented by a Modem whose link can die and needs reconnecting by the caller.
type DeadNotifier interface {
	Dead() <-chan struct{}
}

// PacketFilter decides whether a virtual radio wants to handle a packet.
type PacketFilter func(pkt *meshcore.Packet) bool

// MuxRadio extends Radio with packet filtering for use with RadioMux.
type MuxRadio interface {
	TxRadio
	SetPacketFilter(f PacketFilter)
}

type virtualRadio struct {
	mux       *RadioMux
	siblings  bool       // set before the radio is attached
	deliverMu sync.Mutex // keeps sibling and received packets from reaching a radio at once; used only when siblings is set
	filter    PacketFilter
	dataH     func(*meshcore.Packet)
	rawDataH  func([]byte, float32, int8, bool)
	outboundH []func([]byte)
	mu        sync.RWMutex
}

func (v *virtualRadio) SendData(data []byte) error {
	if !v.Enqueue(data, PrioritySend, 0) {
		return ErrTxQueueFull
	}
	return nil
}

func (v *virtualRadio) Enqueue(data []byte, priority uint8, delay time.Duration) bool {
	v.mu.RLock()
	handlers := v.outboundH
	v.mu.RUnlock()
	for _, h := range handlers {
		h(data)
	}
	return v.mux.enqueue(v, data, priority, delay)
}

// EstAirtime returns the mux's airtime estimate, or 0 when it has none.
func (v *virtualRadio) EstAirtime(packetLen int) uint32 {
	if v.mux.est == nil {
		return 0
	}
	return v.mux.est(packetLen)
}

func (v *virtualRadio) TxQueueLen() int {
	return v.mux.TxQueueLen()
}

func (v *virtualRadio) AddOutboundHandler(h func([]byte)) {
	v.mu.Lock()
	v.outboundH = append(v.outboundH, h)
	v.mu.Unlock()
}

func (v *virtualRadio) SetDataHandler(h func(*meshcore.Packet)) {
	v.mu.Lock()
	v.dataH = h
	v.mu.Unlock()
}

func (v *virtualRadio) SetRawDataHandler(h func([]byte, float32, int8, bool)) {
	v.mu.Lock()
	v.rawDataH = h
	v.mu.Unlock()
}

func (v *virtualRadio) SetPacketFilter(f PacketFilter) {
	v.mu.Lock()
	v.filter = f
	v.mu.Unlock()
}

func (v *virtualRadio) Close() error {
	v.mux.remove(v)
	return nil
}

func (v *virtualRadio) wants(pkt *meshcore.Packet) bool {
	v.mu.RLock()
	f := v.filter
	v.mu.RUnlock()
	if f == nil {
		return true
	}
	return f(pkt)
}

func (v *virtualRadio) deliver(pkt *meshcore.Packet, raw []byte, snr float32, rssi int8, hasSignalInfo bool) {
	if v.siblings {
		v.deliverMu.Lock()
		defer v.deliverMu.Unlock()
	}
	v.mu.RLock()
	h := v.dataH
	rh := v.rawDataH
	v.mu.RUnlock()
	if h != nil {
		h(pkt)
	}
	if rh != nil {
		rh(raw, snr, rssi, hasSignalInfo)
	}
}

// deliverLocal hands the radio a sibling's packet; it was not received, so the raw handler does not see it.
func (v *virtualRadio) deliverLocal(pkt *meshcore.Packet) {
	v.deliverMu.Lock()
	defer v.deliverMu.Unlock()
	v.mu.RLock()
	h := v.dataH
	v.mu.RUnlock()
	if h != nil {
		h(pkt)
	}
}

// RadioMux shares a single Modem across multiple virtual radios, delivering each
// incoming packet to every virtual radio whose PacketFilter accepts it.
type RadioMux struct {
	modem  Modem
	est    AirtimeEstimator
	log    *slog.Logger
	errH   func(error)
	mu     sync.RWMutex
	radios []*virtualRadio
	sent   meshcore.DedupCache

	tx       *txEngine
	done     chan struct{}
	stopOnce sync.Once

	siblingOnce sync.Once
	siblingQ    chan sentPacket
}

// sentPacket is a transmitted packet waiting to be handed to its sender's siblings.
type sentPacket struct {
	from *virtualRadio
	data []byte
}

const siblingQueueSize = 64

type muxConfig struct {
	log              *slog.Logger
	errH             func(error)
	txOpts           []txEngineOption
	airtimeEstimator AirtimeEstimator
	airtimeFactor    float64
	dutyCycleWindow  time.Duration
}

type MuxOption func(*muxConfig)

func WithMuxLogger(l *slog.Logger) MuxOption {
	return func(c *muxConfig) {
		c.log = l
		c.txOpts = append(c.txOpts, withTxLogger(l))
	}
}

func WithMuxErrorHandler(h func(error)) MuxOption {
	return func(c *muxConfig) {
		c.errH = h
		c.txOpts = append(c.txOpts, withTxErrorHandler(h))
	}
}

func WithMuxMaxTxQueue(size int) MuxOption {
	return func(c *muxConfig) {
		c.txOpts = append(c.txOpts, withTxMaxQueue(size))
	}
}

// WithMuxAirtimeEstimator overrides the modem's own EstAirtime for TX budgeting and its radios.
func WithMuxAirtimeEstimator(est AirtimeEstimator) MuxOption {
	return func(c *muxConfig) {
		c.airtimeEstimator = est
	}
}

func WithMuxAirtimeFactor(f float64) MuxOption {
	return func(c *muxConfig) {
		c.airtimeFactor = f
	}
}

func WithMuxDutyCycleWindow(d time.Duration) MuxOption {
	return func(c *muxConfig) {
		c.dutyCycleWindow = d
	}
}

func WithMuxRetryable(fn func(error) bool) MuxOption {
	return func(c *muxConfig) {
		c.txOpts = append(c.txOpts, withTxRetryable(fn))
	}
}

// WithMuxTxResult reports each packet's transmit outcome, the firmware's logTx and logTxFail.
func WithMuxTxResult(f TxResultFunc) MuxOption {
	return func(c *muxConfig) {
		c.txOpts = append(c.txOpts, withTxResult(f))
	}
}

func NewRadioMux(modem Modem, opts ...MuxOption) *RadioMux {
	cfg := muxConfig{
		airtimeFactor:   DefaultAirtimeFactor,
		dutyCycleWindow: DefaultDutyCycleWindow,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if src, ok := modem.(AirtimeSource); ok && cfg.airtimeEstimator == nil {
		cfg.airtimeEstimator = src.EstAirtime
	}
	if cfg.airtimeEstimator != nil {
		cfg.txOpts = append(cfg.txOpts, withTxAirtimeBudget(newAirtimeBudget(cfg.airtimeFactor, cfg.dutyCycleWindow, cfg.airtimeEstimator)))
	}
	if cfg.log == nil {
		cfg.log = slog.Default()
	}
	m := &RadioMux{
		est:   cfg.airtimeEstimator,
		modem: modem,
		log:   cfg.log,
		errH:  cfg.errH,
		done:  make(chan struct{}),

		siblingQ: make(chan sentPacket, siblingQueueSize),
	}
	m.tx = newTxEngine(modem.SendData, m.done, cfg.txOpts...)
	modem.SetDataHandler(m.onData)
	return m
}

func (m *RadioMux) enqueue(from *virtualRadio, data []byte, priority uint8, delay time.Duration) bool {
	if pkt, err := meshcore.PacketFromBytes(data); err == nil {
		m.sent.MarkSeen(pkt)
	}
	return m.tx.enqueueNotify(data, priority, delay, func() { m.notifySiblings(from, data) })
}

// SetAirtimeFactor changes the TX airtime budget factor of a running mux.
func (m *RadioMux) SetAirtimeFactor(factor float64) {
	if m.tx.budget != nil {
		m.tx.budget.setFactor(factor)
	}
}

// TxQueueLen returns how many packets wait to transmit, the firmware's getOutboundTotal.
func (m *RadioMux) TxQueueLen() int {
	return m.tx.queueLen()
}

func (m *RadioMux) TxStats() TxStats {
	return m.tx.stats()
}

// Stop shuts down the transmit engine and detaches from the modem; Node.Stop does not call it.
func (m *RadioMux) Stop() {
	m.stopOnce.Do(func() {
		close(m.done)
		m.modem.SetDataHandler(nil)
	})
}

// RadioOption configures one virtual radio.
type RadioOption func(*virtualRadio)

// WithSiblingPackets also gives this radio the packets the mux's other radios transmit, which the modem cannot hear itself.
// Each arrives once the modem has sent it, as a copy marked local and do-not-retransmit with no signal info; the raw data
// handler does not see it. A repeater among the siblings therefore never relays a direct packet that names it as first hop.
func WithSiblingPackets() RadioOption {
	return func(v *virtualRadio) { v.siblings = true }
}

func (m *RadioMux) NewRadio(opts ...RadioOption) MuxRadio {
	v := &virtualRadio{
		mux: m,
	}
	for _, opt := range opts {
		opt(v)
	}
	if v.siblings {
		m.siblingOnce.Do(func() { go m.siblingLoop() })
	}
	m.mu.Lock()
	m.radios = append(m.radios, v)
	m.mu.Unlock()
	return v
}

// siblingRadios returns the radios that want packets sent by from.
func (m *RadioMux) siblingRadios(from *virtualRadio) []*virtualRadio {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*virtualRadio
	for _, v := range m.radios {
		if v.siblings && v != from {
			out = append(out, v)
		}
	}
	return out
}

// notifySiblings runs on the TX goroutine, so it must not block on a handler.
func (m *RadioMux) notifySiblings(from *virtualRadio, data []byte) {
	if len(m.siblingRadios(from)) == 0 {
		return
	}
	select {
	case m.siblingQ <- sentPacket{from, data}:
	default:
		m.log.Warn("sibling queue full, dropping local copy", "data_len", len(data))
	}
}

func (m *RadioMux) siblingLoop() {
	for {
		select {
		case <-m.done:
			return
		case s := <-m.siblingQ:
			m.deliverSiblings(s)
		}
	}
}

func (m *RadioMux) deliverSiblings(s sentPacket) {
	pkt, err := meshcore.PacketFromBytes(s.data)
	if err != nil {
		return
	}
	pkt.MarkLocal()
	pkt.MarkDoNotRetransmit()
	for _, v := range m.siblingRadios(s.from) {
		select {
		case <-m.done:
			return
		default:
		}
		if v.wants(pkt) {
			v.deliverLocal(pkt.Clone())
		}
	}
}

func (m *RadioMux) remove(v *virtualRadio) {
	m.mu.Lock()
	for i, r := range m.radios {
		if r == v {
			m.radios = append(m.radios[:i], m.radios[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
}

func (m *RadioMux) onData(data []byte, snr float32, rssi int8, hasSignalInfo bool) {
	pkt, err := meshcore.PacketFromBytes(data)
	if err != nil {
		m.log.Debug("failed to parse packet", "error", err, "data_len", len(data), "hex", hex.EncodeToString(data))
		if m.errH != nil {
			m.errH(err)
		}
		return
	}
	pkt.SNR = snr
	pkt.RSSI = rssi
	pkt.HasSignalInfo = hasSignalInfo
	if m.sent.Contains(pkt) {
		pkt.MarkDoNotRetransmit()
	}

	m.mu.RLock()
	radios := make([]*virtualRadio, len(m.radios))
	copy(radios, m.radios)
	m.mu.RUnlock()

	for _, v := range radios {
		if v.wants(pkt) {
			rawCopy := make([]byte, len(data))
			copy(rawCopy, data)
			v.deliver(pkt.Clone(), rawCopy, snr, rssi, hasSignalInfo)
		}
	}
}

var _ MuxRadio = (*virtualRadio)(nil)
