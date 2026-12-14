// ==============================================================================
// MasterDnsVPN
// Author: MasterkinG32
// Github: https://github.com/masterking32
// Year: 2026
// ==============================================================================
// Package client provides the core logic and initialization for the MasterDnsVPN client.
// This file (client.go) defines the main Client struct and bootstrapping process.
// ==============================================================================
package client

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"masterdnsvpn-go/internal/arq"
	"masterdnsvpn-go/internal/config"
	dnsCache "masterdnsvpn-go/internal/dnscache"
	Enums "masterdnsvpn-go/internal/enums"
	fragmentStore "masterdnsvpn-go/internal/fragmentstore"
	"masterdnsvpn-go/internal/logger"
	"masterdnsvpn-go/internal/mlq"
	"masterdnsvpn-go/internal/security"
	VpnProto "masterdnsvpn-go/internal/vpnproto"
)

const (
	EDnsSafeUDPSize = 4096
)

type Client struct {
	cfg      config.ClientConfig
	log      *logger.Logger
	codec    *security.Codec
	balancer *Balancer

	// Optional hook: when set, DNS queries arriving via the local SOCKS5 UDP
	// associate are resolved by this function (e.g. directly through Yandex DNS
	// over a VPN-protected socket) instead of being tunneled. Returns the raw
	// DNS response and true on success; false falls back to the DNS tunnel.
	// Set once before Run(); read-only afterwards.
	directDNSResolver func(query []byte) ([]byte, bool)

	// Optional hook: when set, every resolver probe packet (MTU/health probe)
	// waits on this gate before being sent. Used by the scanner to pace packets
	// (max packets per second, spread across the second). nil = unrestricted.
	// Stored atomically because ProbeResolvers installs/removes it while MTU
	// probe goroutines may read it concurrently.
	probeGate atomic.Pointer[func(ctx context.Context) error]

	// readyCh is closed once the local proxy listener is accepting connections,
	// so callers (e.g. the Android tun2socks bridge) can wait before forwarding
	// traffic instead of sending it into a listener that is not up yet.
	readyCh   chan struct{}
	readyOnce sync.Once

	// Download pump diagnostics (5s rolling counters).
	pumpRequests      atomic.Int64
	pumpResponses     atomic.Int64
	pumpDataResponses atomic.Int64
	pumpSmallResponse atomic.Int64
	pumpDataBytes     atomic.Int64

	// downlinkPump is the async poll engine that pulls queued download packets
	// on the downlink resolver partition. It is lock-free to read from the hot
	// RX path (noteResponse) and replaced on each runtime start.
	downlinkPump atomic.Pointer[downlinkPump]

	successMTUChecks  bool
	udpBufferPool     sync.Pool
	resolverConnsMu   sync.Mutex
	resolverConns     map[string]chan pooledUDPConn
	resolverAddrMu    sync.RWMutex
	resolverAddrCache map[string]*net.UDPAddr
	nowFn             func() time.Time

	// MTU States. mtuStateMu guards the MTU-derived values below
	// (syncedUploadMTU, syncedDownloadMTU, syncedUploadChars, safeUploadMTU,
	// maxPackedBlocks and the negotiated compression types): background MTU
	// discovery hot-applies them while the packet paths read them, so every
	// access goes through this lock (see the *MTUBytes/currentMaxPackedBlocks
	// accessors).
	mtuStateMu                            sync.RWMutex
	syncedUploadMTU                       int
	syncedDownloadMTU                     int
	syncedUploadChars                     int
	safeUploadMTU                         int
	maxPackedBlocks                       int
	uploadCompression                     uint8
	downloadCompression                   uint8
	mtuCryptoOverhead                     int
	mtuProbeCounter                       atomic.Uint32
	mtuTestRetries                        int
	mtuTestTimeout                        time.Duration
	mtuSearchTolerance                    int
	mtuBackgroundDiscovery                bool
	mtuCache                              *mtuCache
	mtuSaveToFile                         bool
	mtuServersFileName                    string
	mtuServersFileFormat                  string
	mtuSuccessOutputPath                  string
	mtuOutputMu                           sync.Mutex
	mtuUsageSeparatorWritten              bool
	mtuUsingSeparatorText                 string
	mtuRemovedServerLogFormat             string
	mtuAddedServerLogFormat               string
	mtuReactiveAddedServerLogFormat       string
	streamResolverFailoverResendThreshold int
	streamResolverFailoverCooldown        time.Duration

	// Session States
	sessionID             uint8
	sessionCookie         uint8
	responseMode          uint8
	sessionReady          bool
	initStateMu           sync.Mutex
	sessionInitReady      bool
	sessionInitBase64     bool
	sessionInitPayload    []byte
	sessionInitVerify     [4]byte
	sessionInitCursor     int
	sessionInitBusyUnix   atomic.Int64
	sessionResetPending   atomic.Bool
	runtimeResetPending   atomic.Bool
	resolverHealthStarted atomic.Bool
	sessionResetSignal    chan struct{}
	rxDroppedPackets      atomic.Uint64
	lastRXDropLogUnix     atomic.Int64
	lastInboundNano       atomic.Int64

	// Async Runtime Workers & Channels
	asyncWG              sync.WaitGroup
	asyncCancel          context.CancelFunc
	tunnelConns          []*net.UDPConn
	plannerQueue         chan plannerTask
	encodedTXChannel     chan writerTask
	rxChannel            chan asyncReadPacket
	tunnelRX_TX_Workers  int
	tunnelProcessWorkers int
	tunnelPacketTimeout  time.Duration
	sessionIdleRestart   time.Duration

	// Local Proxy Daemons
	tcpListener *TCPListener
	dnsListener *DNSListener

	// Stream Management
	streamsMu             sync.RWMutex
	active_streams        map[uint16]*Stream_client
	last_stream_id        uint16
	streamSetVersion      atomic.Uint64
	orphanQueue           *mlq.MultiLevelQueue[VpnProto.Packet]
	recentlyClosedMu      sync.Mutex
	recentlyClosedStreams map[uint16]time.Time
	recentlyClosedHeap    recentlyClosedHeap

	// Signals to wake up dispatcher and downstream stages.
	dispatchSignal          chan struct{}
	plannerQueueSpaceSignal chan struct{}
	writerQueueSpaceSignal  chan struct{}

	// Autonomous Ping Manager
	pingManager *PingManager

	// DNS Management
	localDNSCache          *dnsCache.Store
	dnsResponses           *fragmentStore.Store[dnsFragmentKey]
	localDNSCachePersist   bool
	localDNSCachePath      string
	localDNSCacheFlushTick time.Duration
	localDNSCacheLoadOnce  sync.Once
	localDNSCacheFlushOnce sync.Once

	// SOCKS5 brute-force rate limiter
	socksRateLimit *socksRateLimiter
}

// clientStreamTXPacket represents a queued packet pending transmission or retransmission.
type clientStreamTXPacket struct {
	PacketType       uint8
	SequenceNum      uint16
	FragmentID       uint8
	TotalFragments   uint8
	CompressionType  uint8
	Payload          []byte
	CreatedAt        time.Time
	TTL              time.Duration
	LastSentAt       time.Time
	RetryDelay       time.Duration
	RetryAt          time.Time
	RetryCount       int
	Scheduled        bool
	isControlCounted atomic.Bool
}

type recentlyClosedEntry struct {
	streamID uint16
	expires  time.Time
}

type recentlyClosedHeap []recentlyClosedEntry

func (h recentlyClosedHeap) Len() int { return len(h) }

func (h recentlyClosedHeap) Less(i, j int) bool {
	return h[i].expires.Before(h[j].expires)
}

func (h recentlyClosedHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

func (h *recentlyClosedHeap) Push(x any) {
	*h = append(*h, x.(recentlyClosedEntry))
}

func (h *recentlyClosedHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// plannerTask is the handoff between dispatcher and the planner/encoder stage.
// The dispatcher only decides fairness/dequeue/packing. Resolver selection and
// fan-out happen later in the encode stage.
type plannerTask struct {
	opts      VpnProto.BuildOptions
	dupCount  int
	wasPacked bool
	item      *clientStreamTXPacket
	selected  *Stream_client
}

type encodedOutboundDatagram struct {
	addr      *net.UDPAddr
	serverKey string
	packet    []byte
}

type writerTask struct {
	wasPacked bool
	item      *clientStreamTXPacket
	selected  *Stream_client
	frames    []encodedOutboundDatagram
}

// Bootstrap initializes a new Client by loading configuration, setting up logging,
// and preparing the connection map.
func Bootstrap(configPath string, logPath string, overrides config.ClientConfigOverrides) (*Client, error) {
	cfg, err := config.LoadClientConfigWithOverrides(configPath, overrides)
	if err != nil {
		return nil, err
	}
	return BootstrapLoadedConfig(cfg, logPath)
}

func BootstrapLoadedConfig(cfg config.ClientConfig, logPath string) (*Client, error) {
	var log *logger.Logger
	if logPath != "" {
		log = logger.NewWithFile("MasterDnsVPN Client", cfg.LogLevel, logPath)
	} else {
		log = logger.New("MasterDnsVPN Client", cfg.LogLevel)
	}

	codec, err := security.NewCodec(cfg.DataEncryptionMethod, cfg.EncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("client codec setup failed: %w", err)
	}

	c := New(cfg, log, codec)
	if err := c.BuildConnectionMap(); err != nil {
		if c.log != nil {
			c.log.Errorf("<red>%v</red>", err)
		}
		return nil, err
	}
	return c, nil
}

func New(cfg config.ClientConfig, log *logger.Logger, codec *security.Codec) *Client {
	var responseMode uint8
	if cfg.BaseEncodeData {
		responseMode = mtuProbeBase64Reply
	}

	c := &Client{
		cfg:                 cfg,
		log:                 log,
		codec:               codec,
		balancer:            NewBalancer(cfg.ResolverBalancingStrategy, log),
		uploadCompression:   uint8(cfg.UploadCompressionType),
		downloadCompression: uint8(cfg.DownloadCompressionType),
		mtuCryptoOverhead:   mtuCryptoOverhead(cfg.DataEncryptionMethod),
		maxPackedBlocks:     1,
		responseMode:        responseMode,
		udpBufferPool: sync.Pool{
			New: func() any {
				return make([]byte, RuntimeUDPReadBufferSize)
			},
		},
		resolverConns:                         make(map[string]chan pooledUDPConn),
		resolverAddrCache:                     make(map[string]*net.UDPAddr),
		mtuTestRetries:                        cfg.MTUTestRetries,
		mtuTestTimeout:                        time.Duration(cfg.MTUTestTimeout * float64(time.Second)),
		mtuSearchTolerance:                    cfg.MTUSearchTolerance,
		mtuBackgroundDiscovery:                cfg.MTUBackgroundDiscovery,
		mtuCache:                              loadMTUCache(cfg.MTUCachePath(), cfg.MTUCacheTTL()),
		mtuSaveToFile:                         cfg.SaveMTUServersToFile,
		mtuServersFileName:                    cfg.MTUServersFileName,
		mtuServersFileFormat:                  cfg.MTUServersFileFormat,
		mtuUsingSeparatorText:                 cfg.MTUUsingSeparatorText,
		mtuRemovedServerLogFormat:             cfg.MTURemovedServerLogFormat,
		mtuAddedServerLogFormat:               cfg.MTUAddedServerLogFormat,
		mtuReactiveAddedServerLogFormat:       cfg.MTUReactiveAddedServerLogFormat,
		streamResolverFailoverResendThreshold: cfg.StreamResolverFailoverResendThreshold,
		streamResolverFailoverCooldown:        time.Duration(cfg.StreamResolverFailoverCooldownSec * float64(time.Second)),

		// Workers config
		tunnelRX_TX_Workers:     cfg.RX_TX_Workers,
		tunnelProcessWorkers:    cfg.TunnelProcessWorkers,
		tunnelPacketTimeout:     time.Duration(cfg.TunnelPacketTimeoutSec * float64(time.Second)),
		sessionIdleRestart:      cfg.SessionIdleRestart(),
		plannerQueue:            make(chan plannerTask, max(24, cfg.RX_TX_Workers*24)),
		encodedTXChannel:        make(chan writerTask, max(24, cfg.RX_TX_Workers*24)),
		rxChannel:               make(chan asyncReadPacket, cfg.EffectiveRXChannelSize()),
		active_streams:          make(map[uint16]*Stream_client),
		recentlyClosedStreams:   make(map[uint16]time.Time),
		recentlyClosedHeap:      make(recentlyClosedHeap, 0, 128),
		dispatchSignal:          make(chan struct{}, 1),
		plannerQueueSpaceSignal: make(chan struct{}, 1),
		writerQueueSpaceSignal:  make(chan struct{}, 1),

		// DNS Management
		localDNSCache: dnsCache.New(
			cfg.LocalDNSCacheMaxRecords,
			time.Duration(cfg.LocalDNSCacheTTLSeconds)*time.Second,
			time.Duration(cfg.LocalDNSPendingTimeoutSec)*time.Second,
		),
		dnsResponses:           fragmentStore.New[dnsFragmentKey](cfg.EffectiveDNSResponseFragmentStoreCap()),
		localDNSCachePersist:   cfg.LocalDNSCachePersist,
		localDNSCachePath:      cfg.LocalDNSCachePath(),
		localDNSCacheFlushTick: time.Duration(cfg.LocalDNSCacheFlushSec) * time.Second,
		orphanQueue:            mlq.New[VpnProto.Packet](cfg.EffectiveOrphanQueueInitialCapacity()),
		sessionResetSignal:     make(chan struct{}, 1),
		socksRateLimit:         newSocksRateLimiter(),
		readyCh:                make(chan struct{}),
	}

	if c.streamResolverFailoverResendThreshold < 1 {
		c.streamResolverFailoverResendThreshold = 1
	}

	if c.streamResolverFailoverCooldown <= 0 {
		c.streamResolverFailoverCooldown = time.Second
	}

	c.balancer.SetStreamFailoverConfig(c.streamResolverFailoverResendThreshold, c.streamResolverFailoverCooldown)
	c.balancer.SetAutoDisableConfig(
		cfg.AutoDisableTimeoutServers,
		time.Duration(cfg.AutoDisableTimeoutWindowSeconds*float64(time.Second)),
	)
	c.balancer.SetDownlinkPercent(cfg.DownlinkResolversPercent)

	c.balancer.SetResolverDisabledHandler(func(conn *Connection, cause string) {
		c.appendMTURemovedServerLine(conn, cause)
	})

	c.balancer.SetResolverDownConfirmHandler(func(conn *Connection, window time.Duration) bool {
		return c.confirmResolverDown(conn, window)
	})

	c.pingManager = newPingManager(c)
	return c
}

func (c *Client) nextSessionInitRetryDelay(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}

	delay := c.cfg.SessionInitRetryBase()
	if failures > c.cfg.SessionInitRetryLinearAfter {
		delay += time.Duration(failures-c.cfg.SessionInitRetryLinearAfter) * c.cfg.SessionInitRetryStep()
	}

	if delay > c.cfg.SessionInitRetryMax() {
		return c.cfg.SessionInitRetryMax()
	}

	return delay
}

// SetDirectDNSResolver installs an optional resolver used for DNS queries that
// arrive through the local SOCKS5 UDP associate. When set, queries are resolved
// by resolve() instead of being sent through the DNS tunnel. Call before Run().
func (c *Client) SetDirectDNSResolver(resolve func(query []byte) ([]byte, bool)) {
	c.directDNSResolver = resolve
}

// waitProbeGate waits on the optional probe pacing gate before a resolver probe
// packet is sent. A nil gate means no pacing.
func (c *Client) waitProbeGate(ctx context.Context) error {
	if c == nil {
		return nil
	}
	gate := c.probeGate.Load()
	if gate == nil || *gate == nil {
		return nil
	}
	return (*gate)(ctx)
}

// syncedUploadMTUBytes returns the current session upload MTU under the MTU
// state lock. The value is hot-applied by background discovery.
func (c *Client) syncedUploadMTUBytes() int {
	if c == nil {
		return 0
	}
	c.mtuStateMu.RLock()
	defer c.mtuStateMu.RUnlock()
	return c.syncedUploadMTU
}

// syncedDownloadMTUBytes returns the current session download MTU.
func (c *Client) syncedDownloadMTUBytes() int {
	if c == nil {
		return 0
	}
	c.mtuStateMu.RLock()
	defer c.mtuStateMu.RUnlock()
	return c.syncedDownloadMTU
}

// uploadCompressionType returns the negotiated upload compression type.
func (c *Client) uploadCompressionType() uint8 {
	if c == nil {
		return 0
	}
	c.mtuStateMu.RLock()
	defer c.mtuStateMu.RUnlock()
	return c.uploadCompression
}

// downloadCompressionType returns the negotiated download compression type.
func (c *Client) downloadCompressionType() uint8 {
	if c == nil {
		return 0
	}
	c.mtuStateMu.RLock()
	defer c.mtuStateMu.RUnlock()
	return c.downloadCompression
}

// currentMaxPackedBlocks returns how many control blocks may be packed into one
// packet at the current MTU.
func (c *Client) currentMaxPackedBlocks() int {
	if c == nil {
		return 1
	}
	c.mtuStateMu.RLock()
	defer c.mtuStateMu.RUnlock()
	if c.maxPackedBlocks < 1 {
		return 1
	}
	return c.maxPackedBlocks
}

// ConcurrencyInfo returns the effective worker / download-pump / MTU-probe
// concurrency from the loaded config. Diagnostic only (the Android status line
// used to report the requested formula instead of the applied values).
func (c *Client) ConcurrencyInfo() (int, int, int) {
	if c == nil {
		return 0, 0, 0
	}
	return c.cfg.RX_TX_Workers, c.cfg.DownloadPumpConcurrency, c.cfg.MTUTestParallelism
}

// MTUBytes returns the currently applied session upload/download MTU. Used by
// the Android layer to log what discovery actually negotiated.
func (c *Client) MTUBytes() (int, int) {
	if c == nil {
		return 0, 0
	}
	c.mtuStateMu.RLock()
	defer c.mtuStateMu.RUnlock()
	return c.syncedUploadMTU, c.syncedDownloadMTU
}

// Ready returns a channel that is closed once the local proxy listener is up.
func (c *Client) Ready() <-chan struct{} {
	if c == nil || c.readyCh == nil {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return c.readyCh
}

// WaitReady blocks until the local proxy listener is accepting connections or
// ctx is done (cancelled/timed out).
func (c *Client) WaitReady(ctx context.Context) error {
	if c == nil {
		return nil
	}
	select {
	case <-c.Ready():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) signalReady() {
	if c == nil {
		return
	}
	c.readyOnce.Do(func() {
		if c.readyCh != nil {
			close(c.readyCh)
		}
	})
}

// shutdown tears a running client down at the end of Run. The local proxy
// listeners are closed first so the SOCKS/DNS ports are released immediately:
// the final session-close burst below can take up to a second, and a fast
// Stop -> Start from the Android UI must be able to rebind the same port while
// that burst is still in flight.
func (c *Client) shutdown() {
	if c == nil {
		return
	}
	if c.tcpListener != nil {
		c.tcpListener.Stop()
	}
	if c.dnsListener != nil {
		c.dnsListener.Stop()
	}
	c.notifySessionCloseBurst(time.Second)
	c.StopAsyncRuntime()
}

// Run starts the main execution loop of the client.
func (c *Client) Run(ctx context.Context) error {
	c.successMTUChecks = false
	c.log.Infof("\U0001F504 <cyan>Starting main runtime loop...</cyan>")
	sessionInitRetryDelay := time.Duration(0)
	sessionInitRetryFailures := 0

	// Ensure local DNS cache is loaded from file if persistence is enabled
	c.ensureLocalDNSCacheLoaded()

	for {
		select {
		case <-ctx.Done():
			c.shutdown()
			return nil
		default:
			if !c.successMTUChecks {
				// Fast start: if background discovery is enabled, seed MTU
				// values from cache (or conservative defaults) so the session
				// can come up immediately, then refresh MTU in the background
				// and hot-apply the result.
				if c.mtuBackgroundDiscovery && (c.seedMTUFromCache() || c.seedSafeMTUDefaults()) {
					c.successMTUChecks = true
					if c.resolverHealthStarted.CompareAndSwap(false, true) {
						go c.runResolverHealthLoop(ctx)
					}
					c.ShortPrintBanner()
					go c.runBackgroundMTUDiscovery(ctx)
				} else {
					if err := c.RunInitialMTUTests(ctx); err != nil {
						c.log.Errorf("<red>MTU tests failed: %v</red>", err)
						c.successMTUChecks = false
						// Wait a bit before retrying or exiting if critical
						select {
						case <-ctx.Done():
							c.shutdown()
							return nil
						case <-time.After(5 * time.Second):
						}
						continue
					}

					uploadMTU, downloadMTU := c.syncedUploadMTUBytes(), c.syncedDownloadMTUBytes()
					if uploadMTU <= 0 || downloadMTU <= 0 {
						c.successMTUChecks = false
						c.log.Errorf("<red>❌ MTU tests failed: Upload MTU: %d, Download MTU: %d</red>", uploadMTU, downloadMTU)
						select {
						case <-ctx.Done():
							c.shutdown()
							return nil
						case <-time.After(5 * time.Second):
						}
						continue
					}

					c.successMTUChecks = true
					if c.resolverHealthStarted.CompareAndSwap(false, true) {
						go c.runResolverHealthLoop(ctx)
					}
					c.ShortPrintBanner()
				}
			}

			if !c.sessionReady {
				retries := c.cfg.MTUTestRetries
				if retries < 1 {
					retries = 3
				}

				if err := c.InitializeSession(retries); err != nil {
					sessionInitRetryFailures++
					sessionInitRetryDelay = c.nextSessionInitRetryDelay(sessionInitRetryFailures)
					c.log.Errorf("<red>❌ Session initialization failed: %v</red>", err)
					c.log.Warnf("<yellow>Session init retry backoff: %s</yellow>", sessionInitRetryDelay)
					select {
					case <-ctx.Done():
						c.shutdown()
						return nil
					case <-time.After(sessionInitRetryDelay):
					}
					continue
				}
				c.log.Infof("<green>✅ Session Initialized Successfully (ID: <cyan>%d</cyan>)</green>", c.sessionID)

				sessionInitRetryFailures = 0
				sessionInitRetryDelay = 0

				// InitializeSession uses its own context, so it can still
				// succeed after the app asked us to stop. Do not bind the
				// proxy listeners in that case.
				if err := ctx.Err(); err != nil {
					c.shutdown()
					return nil
				}

				if err := c.StartAsyncRuntime(ctx); err != nil {
					c.log.Errorf("<red>❌ Async Runtime failed to launch: %v</red>", err)
					return err
				}

				c.InitVirtualStream0()

				if c.pingManager != nil {
					c.pingManager.Start(ctx)
				}

				c.ensureLocalDNSCachePersistence(ctx)
			}

			// Self-healing: if the ready session gets no inbound traffic for
			// longer than the idle window, rebuild it. This is what recovers
			// the tunnel after Doze/network-loss silently kills the path while
			// the process and tun2socks engine stay up.
			if c.sessionInactive(time.Now()) {
				c.requestSessionRestart("session idle timeout")
			}

			select {
			case <-ctx.Done():
				c.shutdown()
				return nil
			case <-c.sessionResetSignal:
				c.StopAsyncRuntime()
				c.resetSessionState(true)
				c.clearRuntimeResetRequest()
				sessionInitRetryFailures++
				sessionInitRetryDelay = c.nextSessionInitRetryDelay(sessionInitRetryFailures)
				c.log.Warnf("<yellow>Session reset requested, retrying in %s</yellow>", sessionInitRetryDelay)
				select {
				case <-ctx.Done():
					c.shutdown()
					return nil
				case <-time.After(sessionInitRetryDelay):
				}
				continue
			case <-time.After(1 * time.Second):
			}
		}
	}
}

func (c *Client) HandleStreamPacket(packet VpnProto.Packet) error {
	if !packet.HasStreamID {
		return nil
	}

	c.streamsMu.RLock()
	s, ok := c.active_streams[packet.StreamID]
	c.streamsMu.RUnlock()

	if !ok || s == nil {
		return nil
	}

	arqObj, ok := s.Stream.(*arq.ARQ)
	if !ok {
		if (packet.PacketType == Enums.PACKET_STREAM_DATA ||
			packet.PacketType == Enums.PACKET_STREAM_RESEND ||
			packet.PacketType == Enums.PACKET_STREAM_DATA_NACK) && !c.isRecentlyClosedStream(packet.StreamID, c.now()) {
			c.enqueueOrphanReset(Enums.PACKET_STREAM_RST, packet.StreamID, 0)
		}
		return nil
	}

	switch packet.PacketType {
	case Enums.PACKET_STREAM_DATA, Enums.PACKET_STREAM_RESEND:
		if arqObj.IsClosed() {
			c.enqueueOrphanReset(Enums.PACKET_STREAM_RST, packet.StreamID, 0)
			return nil
		}

		if !s.TerminalSince().IsZero() {
			c.enqueueOrphanReset(Enums.PACKET_STREAM_RST, packet.StreamID, 0)
			return nil
		}

		if !arqObj.ReceiveData(packet.SequenceNum, packet.Payload) {
			return nil
		}

	case Enums.PACKET_STREAM_DATA_NACK:
		if arqObj.IsClosed() || !s.TerminalSince().IsZero() {
			return nil
		}

		if arqObj.HandleDataNack(packet.SequenceNum) {
			c.balancer.NoteStreamProgress(packet.StreamID)
		}
	case Enums.PACKET_STREAM_CONNECTED:
		return c.handleStreamConnected(packet, s, arqObj)
	case Enums.PACKET_STREAM_CONNECT_FAIL:
		return c.handleStreamConnectFail(packet, s, arqObj)
	case Enums.PACKET_STREAM_CLOSE_READ:
		arqObj.MarkCloseReadReceived()
	case Enums.PACKET_STREAM_CLOSE_WRITE:
		arqObj.MarkCloseWriteReceived()
	case Enums.PACKET_STREAM_RST:
		arqObj.MarkRstReceived()
		arqObj.Close("peer reset received", arq.CloseOptions{Force: true})
		s.MarkTerminal(time.Now())
		if s.StatusValue() != streamStatusCancelled {
			s.SetStatus(streamStatusTimeWait)
		}
	default:
		handledAck := arqObj.HandleAckPacket(packet.PacketType, packet.SequenceNum, packet.FragmentID)
		if handledAck {
			c.balancer.NoteStreamProgress(packet.StreamID)
		}
		if _, ok := Enums.GetPacketCloseStream(packet.PacketType); handledAck && ok {
			if s.StatusValue() == streamStatusCancelled || arqObj.IsClosed() {
				s.MarkTerminal(time.Now())
				if s.StatusValue() != streamStatusCancelled {
					s.SetStatus(streamStatusTimeWait)
				}
			}
		}
	}

	return nil
}

func (c *Client) HandleSessionReject(packet VpnProto.Packet) error {
	c.requestSessionRestart("session reject received")
	return nil
}

func (c *Client) HandleSessionBusy() error {
	c.requestSessionRestart("session busy received")
	return nil
}

func (c *Client) HandleErrorDrop(packet VpnProto.Packet) error {
	c.requestSessionRestart("error drop received")
	return nil
}

func (c *Client) HandleMTUResponse(packet VpnProto.Packet) error {
	return nil
}
