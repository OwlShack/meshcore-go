package node

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	meshcore "github.com/OwlShack/meshcore-go"
)

const DefaultAdvertInterval = 60 * time.Minute

var ErrTxQueueFull = errors.New("transmit queue full")

// ErrInvalidPacket is returned for a packet that cannot be sent as given.
var ErrInvalidPacket = errors.New("invalid packet")

// ErrTextTooLong is returned for DM text over meshcore.MaxTextLen, or over meshcore.MaxRetryTextLen on an attempt above 3.
var ErrTextTooLong = errors.New("text too long")

type PacketHandler func(pkt *meshcore.Packet)

// RetransmitDelayFunc returns the relay delay from packetLen, the packet's path bytes plus payload plus 2, and that length's estimated airtime.
//
// Deprecated: use RelayDelayFunc, which receives the packet.
type RetransmitDelayFunc func(packetLen int, estAirtimeMs uint32) time.Duration

func (f RetransmitDelayFunc) relayDelay() RelayDelayFunc {
	if f == nil {
		return nil
	}
	return func(pkt *meshcore.Packet, estAirtimeMs uint32) time.Duration { return f(relayLen(pkt), estAirtimeMs) }
}

// RelayDelayFunc returns the delay before relaying pkt, given the estimated airtime of its path bytes plus payload plus 2.
type RelayDelayFunc func(pkt *meshcore.Packet, estAirtimeMs uint32) time.Duration

// relayLen is the path bytes plus payload plus 2 that relays are timed by.
func relayLen(pkt *meshcore.Packet) int {
	return 2 + len(pkt.Path) + len(pkt.Payload)
}

// RxDelayFunc returns how long to hold a received flood packet before routing it.
type RxDelayFunc func(pkt *meshcore.Packet, packetLen int, estAirtimeMs uint32) time.Duration

// RxDelayForScore is the firmware's Dispatcher::calcRxDelay, where a higher score waits less.
func RxDelayForScore(score float64, estAirtimeMs uint32) time.Duration {
	return time.Duration((math.Pow(10, 0.85-score)-1)*float64(estAirtimeMs)) * time.Millisecond
}

// Transmit priority levels matching MeshCore C++. Lower = higher priority.
const (
	PriorityDirectRelay uint8 = 0
	PriorityFloodRelay  uint8 = 1
	PrioritySend        uint8 = 4
)

// Transmit priorities of the node's own direct and flood sends.
const (
	priorityDirect      uint8 = 0
	priorityDirectPath  uint8 = 1
	priorityFlood       uint8 = 1
	priorityFloodPath   uint8 = 2
	priorityFloodAdvert uint8 = 3
)

type Node struct {
	identityMu sync.RWMutex
	identity   meshcore.LocalIdentity
	radio      Radio
	txRadio    TxRadio
	router     router
	peers      *PeerTable
	secrets    *secretCache
	acks       *ackTracker
	retries    *retryTracker
	channels   *channelTable
	regions    *RegionMap
	log        *slog.Logger
	txCfg      nodeTxConfig
	budget     *airtimeBudget

	floodDelay  RelayDelayFunc
	directDelay RelayDelayFunc
	rxDelay     RxDelayFunc
	rxHold      RxDelayFunc
	inbound     chan *meshcore.Packet
	extraAcks   func() uint8

	advertData     *meshcore.AdvertAppData
	advertInterval time.Duration
	advertHashSize uint8

	noReciprocalPath bool
	noRegionGate     bool
	noAirtimeWarned  atomic.Bool

	clock   UniqueClock
	stampMu sync.Mutex

	cbMu         sync.RWMutex
	errH         func(error)
	allowForward func(*meshcore.Packet) bool
	allowPacket  func(*meshcore.Packet) bool
	floodFilter  func(*meshcore.Packet) bool

	handlerMu sync.RWMutex
	handlers  map[byte][]PacketHandler

	stopOnce sync.Once
	done     chan struct{}
}

type nodeConfig struct {
	errH             func(error)
	log              *slog.Logger
	allowForward     func(*meshcore.Packet) bool
	allowPacket      func(*meshcore.Packet) bool
	floodFilter      func(*meshcore.Packet) bool
	noReciprocalPath bool
	noRegionGate     bool
	maxPeers         int
	learnedPathsOnly bool
	advertData       *meshcore.AdvertAppData
	advertInterval   time.Duration
	advertHashSize   uint8
	channels         []*meshcore.ChannelEntry
	maxChannels      int
	regions          []*meshcore.Region
	defaultRegion    string
	tx               nodeTxConfig
	floodDelay       RelayDelayFunc
	directDelay      RelayDelayFunc
	rxDelay          RxDelayFunc
	rxHold           RxDelayFunc
	extraAcks        func() uint8
}

// Option configures a Node.
type Option func(*nodeConfig)

type nodeTxConfig struct {
	airtimeFactor    float64
	dutyCycleWindow  time.Duration
	airtimeEstimator AirtimeEstimator
	maxTxQueue       int
	result           TxResultFunc
}

func WithErrorHandler(h func(error)) Option {
	return func(c *nodeConfig) {
		c.errH = h
	}
}

func WithLogger(l *slog.Logger) Option {
	return func(c *nodeConfig) {
		c.log = l
	}
}

// WithAllowForwardHandler decides whether a packet may be relayed; floods are also scoped by region unless WithoutFloodRegionGate is set.
func WithAllowForwardHandler(f func(*meshcore.Packet) bool) Option {
	return func(c *nodeConfig) {
		c.allowForward = f
	}
}

func WithAllowPacketHandler(f func(*meshcore.Packet) bool) Option {
	return func(c *nodeConfig) {
		c.allowPacket = f
	}
}

// WithFloodFilterHandler sets a filter that drops a received flood packet before any handling when it returns true.
func WithFloodFilterHandler(f func(*meshcore.Packet) bool) Option {
	return func(c *nodeConfig) {
		c.floodFilter = f
	}
}

// WithoutReciprocalPath stops the node answering a flood PATH from a known peer with its own path return.
func WithoutReciprocalPath() Option {
	return func(c *nodeConfig) {
		c.noReciprocalPath = true
	}
}

// WithoutFloodRegionGate relays floods without checking Regions().FindFloodMatch first.
func WithoutFloodRegionGate() Option {
	return func(c *nodeConfig) {
		c.noRegionGate = true
	}
}

func WithMaxPeers(maxPeers int) Option {
	return func(c *nodeConfig) {
		c.maxPeers = maxPeers
	}
}

// WithLearnedPathsOnly stops adverts from setting OutPath; unset, adverts set it.
func WithLearnedPathsOnly() Option {
	return func(c *nodeConfig) {
		c.learnedPathsOnly = true
	}
}

func WithAdvertData(data meshcore.AdvertAppData) Option {
	return func(c *nodeConfig) {
		c.advertData = &data
	}
}

func WithAdvertInterval(d time.Duration) Option {
	return func(c *nodeConfig) {
		c.advertInterval = d
	}
}

// WithAdvertPathHashSize floods self-adverts with size-byte path hashes (1 to 3), the firmware's path_hash_mode + 1.
func WithAdvertPathHashSize(size uint8) Option {
	return func(c *nodeConfig) {
		c.advertHashSize = size
	}
}

// WithChannels pre-populates channels from index 0, ignoring entries beyond the configured max.
func WithChannels(chs ...*meshcore.ChannelEntry) Option {
	return func(c *nodeConfig) {
		c.channels = chs
	}
}

func WithRegions(regions ...*meshcore.Region) Option {
	return func(c *nodeConfig) {
		c.regions = append(c.regions, regions...)
	}
}

// WithDefaultRegion scopes the node's own floods, including its first advert, to the named region.
func WithDefaultRegion(name string) Option {
	return func(c *nodeConfig) {
		c.defaultRegion = name
	}
}

// WithAirtimeEstimator overrides the radio's own EstAirtime for relay and receive timing.
func WithAirtimeEstimator(est AirtimeEstimator) Option {
	return func(c *nodeConfig) {
		c.tx.airtimeEstimator = est
	}
}

func WithAirtimeFactor(factor float64) Option {
	return func(c *nodeConfig) {
		c.tx.airtimeFactor = factor
	}
}

func WithDutyCycleWindow(d time.Duration) Option {
	return func(c *nodeConfig) {
		c.tx.dutyCycleWindow = d
	}
}

func WithMaxTxQueue(size int) Option {
	return func(c *nodeConfig) {
		c.tx.maxTxQueue = size
	}
}

// WithTxResult reports each packet's transmit outcome when the Node queues for its radio; a TxRadio such as a RadioMux radio takes its own option.
func WithTxResult(f TxResultFunc) Option {
	return func(c *nodeConfig) {
		c.tx.result = f
	}
}

// WithFloodRetransmitDelay overrides the flood relay delay.
//
// Deprecated: use WithFloodRelayDelay, which receives the packet.
func WithFloodRetransmitDelay(f RetransmitDelayFunc) Option {
	return WithFloodRelayDelay(f.relayDelay())
}

// WithDirectRetransmitDelay overrides the direct relay delay.
//
// Deprecated: use WithDirectRelayDelay, which receives the packet.
func WithDirectRetransmitDelay(f RetransmitDelayFunc) Option {
	return WithDirectRelayDelay(f.relayDelay())
}

// WithFloodRelayDelay overrides the flood relay delay, given the packet with our hash appended.
func WithFloodRelayDelay(f RelayDelayFunc) Option {
	return func(c *nodeConfig) {
		c.floodDelay = f
	}
}

// WithDirectRelayDelay overrides the direct relay delay, given the packet with our hash still first in its path.
func WithDirectRelayDelay(f RelayDelayFunc) Option {
	return func(c *nodeConfig) {
		c.directDelay = f
	}
}

// WithRxDelay sets how long a received flood packet is held before it is routed,
// ignored below 50ms and capped at 32s; unset, no packet is ever held.
func WithRxDelay(f RxDelayFunc) Option {
	return func(c *nodeConfig) {
		c.rxDelay = f
	}
}

// WithRxHold adds an app hold to a received flood after the WithRxDelay bounds are applied;
// it is not floored or capped, so a hold longer than the dedup cache remembers can let a duplicate through.
func WithRxHold(f RxDelayFunc) Option {
	return func(c *nodeConfig) {
		c.rxHold = f
	}
}

// WithExtraAckTransmitCount sets how many multipart copies of a relayed direct ACK
// precede the plain one; unset, only the plain ACK is relayed.
func WithExtraAckTransmitCount(f func() uint8) Option {
	return func(c *nodeConfig) {
		c.extraAcks = f
	}
}

func WithMaxChannels(maxChannels int) Option {
	return func(c *nodeConfig) {
		c.maxChannels = maxChannels
	}
}

func New(identity meshcore.LocalIdentity, radio Radio, opts ...Option) *Node {
	cfg := nodeConfig{
		maxPeers:       DefaultMaxPeers,
		maxChannels:    DefaultMaxChannels,
		advertInterval: DefaultAdvertInterval,
		tx: nodeTxConfig{
			airtimeFactor:   DefaultAirtimeFactor,
			dutyCycleWindow: DefaultDutyCycleWindow,
			maxTxQueue:      DefaultMaxTxQueue,
		},
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.log == nil {
		cfg.log = slog.Default()
	}
	if src, ok := radio.(AirtimeSource); ok && cfg.tx.airtimeEstimator == nil {
		cfg.tx.airtimeEstimator = src.EstAirtime
	}
	if cfg.directDelay == nil {
		cfg.directDelay = func(*meshcore.Packet, uint32) time.Duration { return 0 }
	}

	n := &Node{
		identity:         identity,
		radio:            radio,
		peers:            NewPeerTable(cfg.maxPeers),
		secrets:          newSecretCache(identity),
		channels:         newChannelTable(cfg.maxChannels),
		regions:          NewRegionMap(),
		log:              cfg.log,
		txCfg:            cfg.tx,
		advertData:       cfg.advertData,
		advertInterval:   cfg.advertInterval,
		advertHashSize:   cfg.advertHashSize,
		errH:             cfg.errH,
		floodDelay:       cfg.floodDelay,
		directDelay:      cfg.directDelay,
		rxDelay:          cfg.rxDelay,
		rxHold:           cfg.rxHold,
		extraAcks:        cfg.extraAcks,
		allowForward:     cfg.allowForward,
		allowPacket:      cfg.allowPacket,
		floodFilter:      cfg.floodFilter,
		noReciprocalPath: cfg.noReciprocalPath,
		noRegionGate:     cfg.noRegionGate,
		handlers:         make(map[byte][]PacketHandler),
		done:             make(chan struct{}),
	}
	n.peers.learnedPathsOnly = cfg.learnedPathsOnly
	for i, ch := range cfg.channels {
		if !n.channels.set(i, ch) {
			break
		}
	}
	for _, r := range cfg.regions {
		n.regions.Add(r)
	}
	n.regions.SetDefault(cfg.defaultRegion)
	n.router.node = n

	txRadio, ok := radio.(TxRadio)
	if !ok {
		queuedOpts := []QueuedRadioOption{
			WithQueuedRadioLogger(n.log),
			WithQueuedRadioErrorHandler(n.dispatchError),
			WithQueuedRadioMaxQueue(n.txCfg.maxTxQueue),
			WithQueuedRadioTxResult(n.txCfg.result),
		}
		if n.txCfg.airtimeEstimator != nil {
			n.budget = newAirtimeBudget(n.txCfg.airtimeFactor, n.txCfg.dutyCycleWindow, n.txCfg.airtimeEstimator)
			queuedOpts = append(queuedOpts, WithQueuedRadioAirtimeBudget(n.budget))
		}
		txRadio = NewQueuedRadio(radio, n.done, queuedOpts...)
		n.radio = txRadio
	}
	n.txRadio = txRadio

	n.router.send = func(data []byte, priority uint8, delay time.Duration) error {
		if !n.txRadio.Enqueue(data, priority, delay) {
			return ErrTxQueueFull
		}
		return nil
	}
	n.router.floodDelay = func(p *meshcore.Packet) time.Duration {
		if n.floodDelay == nil {
			return FloodRetransmitDelay(n.estAirtime(rawLen(p)))
		}
		return n.floodDelay(p, n.estAirtime(relayLen(p)))
	}
	n.router.directDelay = func(p *meshcore.Packet) time.Duration { return n.directDelay(p, n.estAirtime(relayLen(p))) }

	if n.rxDelay != nil || n.rxHold != nil {
		n.inbound = make(chan *meshcore.Packet, inboundQueueSize)
		go n.runInbound()
	}

	n.acks = newACKTracker(n.done)
	n.retries = newRetryTracker(func(pkt *meshcore.Packet) error {
		return n.enqueue(pkt, floodPriority(pkt.PayloadType()), 0, false)
	}, n.done)
	n.radio.SetDataHandler(n.onData)

	if n.advertData != nil {
		go n.selfAdvert()
	}

	return n
}

func (n *Node) estAirtime(packetLen int) uint32 {
	var ms uint32
	if n.txCfg.airtimeEstimator != nil {
		ms = n.txCfg.airtimeEstimator(packetLen)
	}
	if ms == 0 && n.noAirtimeWarned.CompareAndSwap(false, true) {
		n.log.Warn("node: radio gives no airtime estimate, so relay and receive delays are 0; set its radio config or pass WithAirtimeEstimator")
	}
	return ms
}

// UniqueTimestamp returns a timestamp later than any before; concurrent senders must enqueue in stamp order, as firmware drops an older request.
func (n *Node) UniqueTimestamp() uint32 { return n.clock.Next() }

func (n *Node) Identity() meshcore.LocalIdentity {
	n.identityMu.RLock()
	id := n.identity
	n.identityMu.RUnlock()
	return id
}

func (n *Node) SetIdentity(id meshcore.LocalIdentity) {
	n.identityMu.Lock()
	n.identity = id
	n.secrets.reset(id)
	n.identityMu.Unlock()
}

func (n *Node) Radio() Radio {
	return n.radio
}

func (n *Node) Peers() *PeerTable {
	return n.peers
}

func (n *Node) SharedSecret(peer meshcore.Identity) ([]byte, error) {
	return n.secrets.get(peer)
}

func (n *Node) ExpectACK(crc uint32, timeout time.Duration, onACK func(time.Duration), onTimeout func()) {
	n.acks.expect(crc, timeout, onACK, onTimeout)
}

func (n *Node) CancelACK(crc uint32) {
	n.acks.cancel(crc)
}

// NotifyACK feeds an ACK CRC into the tracker as if it were received over the air.
func (n *Node) NotifyACK(crc uint32) {
	n.acks.notifyCRC(crc)
}

func (n *Node) SetChannel(idx int, ch *meshcore.ChannelEntry) bool {
	return n.channels.set(idx, ch)
}

func (n *Node) RemoveChannel(idx int) bool {
	return n.channels.remove(idx)
}

func (n *Node) Channel(idx int) *meshcore.ChannelEntry {
	return n.channels.get(idx)
}

func (n *Node) ChannelsByHash(hash byte) []*meshcore.ChannelEntry {
	return n.channels.findByHash(hash)
}

func (n *Node) Channels() []*meshcore.ChannelEntry {
	return n.channels.all()
}

func (n *Node) DecryptGroupText(pkt *meshcore.Packet) (*meshcore.GroupTextPayload, *meshcore.ChannelEntry, error) {
	return n.channels.decryptGroupText(pkt)
}

func (n *Node) DecryptGroupData(pkt *meshcore.Packet) ([]byte, *meshcore.ChannelEntry, error) {
	return n.channels.decryptGroupData(pkt)
}

// SetAirtimeFactor changes the airtime budget factor of a running Node; a RadioMux radio has its own.
func (n *Node) SetAirtimeFactor(factor float64) {
	if n.budget != nil {
		n.budget.setFactor(factor)
	}
}

func (n *Node) Regions() *RegionMap {
	return n.regions
}

func (n *Node) AddRegion(r *meshcore.Region) bool {
	return n.regions.Add(r)
}

func (n *Node) RemoveRegion(name string) bool {
	return n.regions.Remove(name)
}

func (n *Node) Region(name string) *meshcore.Region {
	return n.regions.Get(name)
}

func (n *Node) SetErrorHandler(h func(error)) {
	n.cbMu.Lock()
	n.errH = h
	n.cbMu.Unlock()
}

// SetAllowForwardHandler sets what decides whether a packet may be relayed; floods are also scoped by region unless WithoutFloodRegionGate is set.
func (n *Node) SetAllowForwardHandler(f func(*meshcore.Packet) bool) {
	n.cbMu.Lock()
	n.allowForward = f
	n.cbMu.Unlock()
}

func (n *Node) SetAllowPacketHandler(f func(*meshcore.Packet) bool) {
	n.cbMu.Lock()
	n.allowPacket = f
	n.cbMu.Unlock()
}

func (n *Node) SetFloodFilterHandler(f func(*meshcore.Packet) bool) {
	n.cbMu.Lock()
	n.floodFilter = f
	n.cbMu.Unlock()
}

func (n *Node) filterFlood(pkt *meshcore.Packet) bool {
	n.cbMu.RLock()
	f := n.floodFilter
	n.cbMu.RUnlock()
	return f != nil && f(pkt)
}

func (n *Node) canAcceptPacket(pkt *meshcore.Packet) bool {
	n.cbMu.RLock()
	f := n.allowPacket
	n.cbMu.RUnlock()
	return f != nil && f(pkt)
}

// OnPacket registers a handler for received packets of the given payload type;
// handlers run in registration order on the dispatch goroutine and must not block.
func (n *Node) OnPacket(payloadType byte, h PacketHandler) {
	n.handlerMu.Lock()
	n.handlers[payloadType] = append(n.handlers[payloadType], h)
	n.handlerMu.Unlock()
}

func (n *Node) SendPacket(pkt *meshcore.Packet) error {
	return n.SendPacketDelayed(pkt, PrioritySend, 0)
}

// SendPacketDelayed enqueues a packet with explicit priority and delay.
func (n *Node) SendPacketDelayed(pkt *meshcore.Packet, priority uint8, delay time.Duration) error {
	return n.enqueue(pkt, priority, delay, true)
}

// SendFlood floods pkt with pathHashSize-byte hops (0 means 1), scoped to scope or unscoped when nil.
func (n *Node) SendFlood(pkt *meshcore.Packet, scope *meshcore.Region, pathHashSize uint8, delay time.Duration) error {
	if pkt.PayloadType() == meshcore.PayloadTypeTrace {
		return fmt.Errorf("%w: TRACE cannot be flooded", ErrInvalidPacket)
	}
	pathHashSize, err := checkPathHashSize(pathHashSize)
	if err != nil {
		return err
	}
	pkt.Header = meshcore.MakeHeader(meshcore.RouteTypeFlood, pkt.PayloadType(), pkt.PayloadVer())
	pkt.PathLength = meshcore.MakePathLen(pathHashSize, 0)
	pkt.Path = []byte{}
	pkt.SetScope(scope)
	return n.SendPacketDelayed(pkt, floodPriority(pkt.PayloadType()), delay)
}

// SendDirect sends pkt along path of pathHashSize-byte hops (0 means 1); a TRACE carries the path in its payload.
func (n *Node) SendDirect(pkt *meshcore.Packet, path []byte, pathHashSize uint8, delay time.Duration) error {
	pathHashSize, err := checkPathHashSize(pathHashSize)
	if err != nil {
		return err
	}
	pkt.Header = meshcore.MakeHeader(meshcore.RouteTypeDirect, pkt.PayloadType(), pkt.PayloadVer())
	priority := priorityDirect
	switch pkt.PayloadType() {
	case meshcore.PayloadTypeTrace:
		pkt.Payload = append(pkt.Payload[:len(pkt.Payload):len(pkt.Payload)], path...)
		pkt.PathLength, pkt.Path = 0, []byte{}
		priority = TracePriority
	default:
		pkt.PathLength = meshcore.MakePathLen(pathHashSize, uint8(len(path)/int(pathHashSize)))
		if _, count := meshcore.PathLenFields(pkt.PathLength); int(count)*int(pathHashSize) != len(path) {
			return fmt.Errorf("%w: %d path bytes do not fit %d-byte hops", ErrInvalidPacket, len(path), pathHashSize)
		}
		pkt.Path = path
		if pkt.PayloadType() == meshcore.PayloadTypePath {
			priority = priorityDirectPath
		}
	}
	return n.SendPacketDelayed(pkt, priority, delay)
}

// SendZeroHop sends pkt to immediate neighbours only, scoped to scope or unscoped when nil.
func (n *Node) SendZeroHop(pkt *meshcore.Packet, scope *meshcore.Region, delay time.Duration) error {
	pkt.Header = meshcore.MakeHeader(meshcore.RouteTypeDirect, pkt.PayloadType(), pkt.PayloadVer())
	pkt.PathLength, pkt.Path = 0, []byte{}
	pkt.TransportCode1, pkt.TransportCode2 = 0, 0
	if scope != nil && !scope.Key.IsZero() {
		pkt.Header = meshcore.MakeHeader(meshcore.RouteTypeTransportDirect, pkt.PayloadType(), pkt.PayloadVer())
		pkt.TransportCode1 = scope.CalcTransportCode(pkt)
	}
	return n.SendPacketDelayed(pkt, priorityDirect, delay)
}

func checkPathHashSize(size uint8) (uint8, error) {
	if size == 0 {
		return 1, nil
	}
	if size > 3 {
		return 0, fmt.Errorf("%w: path hash size %d", ErrInvalidPacket, size)
	}
	return size, nil
}

// floodPriority is the transmit priority of the node's own flood of payloadType.
func floodPriority(payloadType byte) uint8 {
	switch payloadType {
	case meshcore.PayloadTypePath:
		return priorityFloodPath
	case meshcore.PayloadTypeAdvert:
		return priorityFloodAdvert
	}
	return priorityFlood
}

// enqueue queues a valid pkt for transmit, first recording it as seen when markSeen is set.
func (n *Node) enqueue(pkt *meshcore.Packet, priority uint8, delay time.Duration, markSeen bool) error {
	if err := pkt.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidPacket, err)
	}
	data, err := pkt.ToBytes()
	if err != nil {
		return err
	}
	if markSeen {
		n.router.dedup.MarkSeen(pkt)
	}
	if !n.txRadio.Enqueue(data, priority, delay) {
		return ErrTxQueueFull
	}
	return nil
}

type GroupSendResult struct {
	Confirmed bool
}

type DMSendResult struct {
	Confirmed bool
	RoundTrip time.Duration
}

// SendGroupText floods a channel message scoped to the node's default region.
func (n *Node) SendGroupText(
	ch *meshcore.ChannelEntry,
	payload *meshcore.GroupTextPayload,
	pathHashSize uint8,
	retryTimeout time.Duration,
	maxRetries int,
	onResult func(GroupSendResult),
) error {
	return n.SendGroupTextScoped(ch, n.regions.Default(), payload, pathHashSize, retryTimeout, maxRetries, onResult)
}

// SendGroupTextScoped floods a channel message scoped to scope (nil unscoped) and resends it until a repeat is heard,
// a convenience policy that firmware leaves to the app.
func (n *Node) SendGroupTextScoped(
	ch *meshcore.ChannelEntry,
	scope *meshcore.Region,
	payload *meshcore.GroupTextPayload,
	pathHashSize uint8,
	retryTimeout time.Duration,
	maxRetries int,
	onResult func(GroupSendResult),
) error {
	grp, err := payload.Encrypt(ch.Hash, ch.PSK[:])
	if err != nil {
		return err
	}
	grpBytes, err := grp.ToBytes()
	if err != nil {
		return err
	}

	pkt := &meshcore.Packet{
		Header:  meshcore.MakeHeader(meshcore.RouteTypeFlood, meshcore.PayloadTypeGrpTxt, 0),
		Payload: grpBytes,
	}
	if err := n.SendFlood(pkt, scope, pathHashSize, 0); err != nil {
		return err
	}

	n.retries.track(pkt, maxRetries, retryTimeout,
		func() {
			if onResult != nil {
				onResult(GroupSendResult{Confirmed: true})
			}
		},
		func() {
			if onResult != nil {
				onResult(GroupSendResult{Confirmed: false})
			}
		},
	)

	return nil
}

// SendTextMessage sends a DM whose flood attempts are scoped to the node's default region.
func (n *Node) SendTextMessage(
	peer meshcore.Identity,
	text []byte,
	flags byte,
	timestamp time.Time,
	path []byte,
	pathHashSize uint8,
	timeout time.Duration,
	onResult func(DMSendResult),
) error {
	return n.SendTextMessageScoped(peer, n.regions.Default(), text, flags, timestamp, path, pathHashSize, timeout, onResult)
}

// SendTextMessageScoped is a convenience retry policy over SendTextAttempt, which firmware leaves to the app: attempts
// 0 to 2 go along path and the rest flood (all three flood when path is nil), scoped to scope, and timeout 0 waits each
// attempt's estimated ACK time. A CLI command is sent once and onResult is not called, since firmware does not ACK it.
func (n *Node) SendTextMessageScoped(
	peer meshcore.Identity,
	scope *meshcore.Region,
	text []byte,
	flags byte,
	timestamp time.Time,
	path []byte,
	pathHashSize uint8,
	timeout time.Duration,
	onResult func(DMSendResult),
) error {
	a := TextAttempt{
		Peer: peer, Scope: scope, Text: text, Flags: flags, Timestamp: uint32(timestamp.Unix()),
		Path: path, PathHashSize: pathHashSize,
	}
	// A non-nil zero-length path is a 0-hop neighbour and must route direct, so test nil, not length.
	attempts, directAttempts := 3, 0
	if path != nil {
		attempts, directAttempts = 5, 3
	}

	var send func(attempt int) error
	send = func(attempt int) error {
		a.Attempt = attempt
		a.Path = nil
		if attempt < directAttempts {
			a.Path = path
		}
		_, err := n.sendTextAttempt(a, timeout, func(r DMSendResult) {
			if r.Confirmed || attempt+1 >= attempts {
				if onResult != nil {
					onResult(r)
				}
				return
			}
			if err := send(attempt + 1); err != nil {
				n.log.Warn("text message retry failed", "attempt", attempt+1, "error", err)
				if onResult != nil {
					onResult(DMSendResult{Confirmed: false})
				}
			}
		})
		return err
	}
	return send(0)
}

// TextAttempt is one send of a DM or CLI command, as firmware's sendMessage and sendCommandData take it.
type TextAttempt struct {
	Peer         meshcore.Identity
	Scope        *meshcore.Region // flood scope; nil floods unscoped
	Text         []byte
	Flags        byte   // meshcore.TextFlags(txtType); the attempt fills the low 2 bits
	Timestamp    uint32 // the same for every attempt of one message; see SendStamped
	Attempt      int
	Path         []byte // direct route, hops of PathHashSize bytes; nil floods
	PathHashSize uint8
}

// TextSent is what firmware's sendMessage returns for one attempt.
type TextSent struct {
	ACK     uint32        // expected ACK CRC; 0 for a CLI command, which is not ACKed
	Timeout time.Duration // estimated ACK time for this attempt, firmware's est_timeout
	Flood   bool
}

// SendTextAttempt sends one attempt of a DM or CLI command; onResult, if set, reports its ACK or timeout once.
func (n *Node) SendTextAttempt(a TextAttempt, onResult func(DMSendResult)) (TextSent, error) {
	return n.sendTextAttempt(a, 0, onResult)
}

func (n *Node) sendTextAttempt(a TextAttempt, timeout time.Duration, onResult func(DMSendResult)) (TextSent, error) {
	if len(a.Text) > meshcore.MaxTextLen {
		return TextSent{}, ErrTextTooLong
	}
	txtType := a.Flags >> 2
	cli := txtType == meshcore.TxtTypeCLIData || txtType == meshcore.TxtTypeCLICommand
	attempt := a.Attempt
	if cli {
		attempt &= 3
	} else if attempt > 3 && len(a.Text) > meshcore.MaxRetryTextLen {
		return TextSent{}, ErrTextTooLong
	}

	self := n.Identity()
	secret, err := n.secrets.get(a.Peer)
	if err != nil {
		return TextSent{}, err
	}
	plaintext := meshcore.BuildTextPlaintextWithAttempt(time.Unix(int64(a.Timestamp), 0), a.Flags, a.Text, attempt)
	if !meshcore.ValidTextPlaintext(plaintext) {
		return TextSent{}, meshcore.ErrInvalidText
	}
	msg, err := meshcore.NewTextMessage(self, a.Peer, plaintext, secret)
	if err != nil {
		return TextSent{}, err
	}
	msgBytes, err := msg.ToBytes()
	if err != nil {
		return TextSent{}, err
	}
	pkt := &meshcore.Packet{
		Header:  meshcore.MakeHeader(meshcore.RouteTypeFlood, meshcore.PayloadTypeTxtMsg, 0),
		Payload: msgBytes,
	}

	sent := TextSent{Flood: a.Path == nil}
	if sent.Flood {
		err = n.SendFlood(pkt, a.Scope, a.PathHashSize, 0)
	} else {
		err = n.SendDirect(pkt, a.Path, a.PathHashSize, 0)
	}
	if err != nil {
		return TextSent{}, err
	}

	airtime := n.estAirtime(rawLen(pkt))
	if sent.Flood {
		sent.Timeout = CalcFloodTimeout(airtime)
	} else {
		_, hops := meshcore.PathLenFields(pkt.PathLength)
		sent.Timeout = CalcDirectTimeout(airtime, hops)
	}
	if cli {
		return sent, nil
	}
	sent.ACK = meshcore.CalcAckHash(textAckHashInput(plaintext, len(a.Text)), self.PublicKeyBytes())
	if timeout <= 0 {
		timeout = sent.Timeout
	}
	n.acks.expect(sent.ACK, timeout,
		func(rt time.Duration) {
			if onResult != nil {
				onResult(DMSendResult{Confirmed: true, RoundTrip: rt})
			}
		},
		func() {
			if onResult != nil {
				onResult(DMSendResult{Confirmed: false})
			}
		},
	)
	return sent, nil
}

// SendStamped calls send with a unique timestamp under the node's send-order lock, so packets join the queue in stamp
// order; send must enqueue before returning and must not call SendStamped. As in firmware, the queue still sends
// direct before flood and retries a busy send later, so a peer can see a newer stamp first across those.
func (n *Node) SendStamped(send func(timestamp uint32) error) error {
	n.stampMu.Lock()
	defer n.stampMu.Unlock()
	return send(n.clock.Next())
}

// textAckHashInput returns the plaintext bytes the ACK hash covers, excluding the attempt tail.
func textAckHashInput(plaintext []byte, textLen int) []byte {
	return plaintext[:5+textLen]
}

func (n *Node) TxQueueLen() int {
	return n.txRadio.TxQueueLen()
}

// TxStats returns runtime counters from the underlying transmit engine, or the
// zero value if the radio exposes none.
func (n *Node) TxStats() TxStats {
	type txStatser interface{ TxStats() TxStats }
	if s, ok := n.txRadio.(txStatser); ok {
		return s.TxStats()
	}
	return TxStats{}
}

// Stop signals shutdown to background goroutines and closes the radio; only the
// first of repeated calls has any effect.
func (n *Node) Stop() {
	n.stopOnce.Do(func() {
		close(n.done)
		if n.radio != nil {
			_ = n.radio.Close()
		}
	})
}

func (n *Node) Stopped() <-chan struct{} {
	return n.done
}
