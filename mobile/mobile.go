// ==============================================================================
// MasterDnsVPN - Android mobile binding
//
// This package is compiled into an Android library (mobile.aar) with gomobile.
// It exposes a tiny, gomobile-friendly API (only int/string/bool/error types)
// that the Android VpnService uses to:
//
//  1. Start the MasterDnsVPN client, which exposes a local SOCKS5 proxy on
//     127.0.0.1:<socksPort>.
//  2. Start an embedded tun2socks engine that reads the VpnService TUN file
//     descriptor and forwards every packet through that local SOCKS5 proxy.
//
// The result is a system-wide VPN on Android that carries all traffic through
// the DNS tunnel.
// ==============================================================================

package mobile

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"masterdnsvpn-go/internal/client"
	"masterdnsvpn-go/internal/config"

	"github.com/xjasonlyu/tun2socks/v2/engine"
	socks5proxy "github.com/xjasonlyu/tun2socks/v2/proxy/socks5"
	"github.com/xjasonlyu/tun2socks/v2/tunnel"
)

var (
	mu      sync.Mutex
	running atomic.Bool
	// Fields below are guarded by mu. starting is true for the whole duration of
	// a Start call (including config bootstrap and the readiness wait) so Stop
	// can record stopRequested and Start can observe it before starting the
	// tun2socks engine.
	starting      bool
	stopRequested bool
	cancelFn      context.CancelFunc
	tunEngine     bool // whether the tun2socks engine has been started
	currentApp    *client.Client
	// startGen is bumped by every Start and every Stop. A Start that is still
	// finishing records its generation and aborts (instead of reporting
	// success) if a Stop advanced it in the meantime.
	startGen uint64
	// lastRunDone is closed when the most recent app.Run goroutine returns. A
	// new Start waits for it so the previous client has released the local
	// SOCKS listener before the new one binds the same port.
	lastRunDone chan struct{}
	// lastUnexpectedStop is set when the client runtime (app.Run) exits without
	// Stop() being requested: the tunnel is dead but tun2socks/Java would
	// otherwise keep reporting "running" forever.
	lastUnexpectedStop atomic.Value // string
)

// previousRunWait bounds how long Start waits for a previous client to exit
// before trying to bind the local proxy port anyway.
const previousRunWait = 10 * time.Second

// readyTimeout bounds how long Start waits for the client's local proxy listener
// to come up before giving up.
const readyTimeout = 120 * time.Second

// effectiveWorkers scales packet-processing concurrency with the CPUs the
// process is actually allowed to use. Four workers per core measured best on an
// 8-core phone (32); 64 workers regressed badly (CPU contention + resolver
// rate limits), so 32 is the cap and 8 the floor for weak devices.
func effectiveWorkers() int {
	cores := runtime.NumCPU()
	if cores < 1 {
		cores = 1
	}
	workers := cores * 4
	if workers < 8 {
		workers = 8
	}
	if workers > 32 {
		workers = 32
	}
	return workers
}

// effectiveMTUParallelism bounds how many resolvers are MTU-probed at once.
// Startup-only, but a 2-core device should not run 32 concurrent probes.
func effectiveMTUParallelism() int {
	parallelism := runtime.NumCPU() * 4
	if parallelism < 8 {
		parallelism = 8
	}
	if parallelism > 32 {
		parallelism = 32
	}
	return parallelism
}

// effectivePumpConcurrency is the per-resolver in-flight poll target for the
// download pump. Two per core (16 on the test phone); the pump itself caps at
// 32 per resolver.
func effectivePumpConcurrency() int {
	concurrency := runtime.NumCPU() * 2
	if concurrency < 8 {
		concurrency = 8
	}
	if concurrency > 32 {
		concurrency = 32
	}
	return concurrency
}

// mobileSpeedOverrides returns client config values tuned for throughput on a
// phone. These do not change the wire protocol; they only adjust how the client
// uses it (fewer duplicate packets, larger per-packet payloads, more in flight).
func mobileSpeedOverrides() map[string]any {
	return map[string]any{
		// Do not send every packet twice: with one copy each packet is spread
		// across the resolver pool (multipath), which is the main throughput win.
		"PacketDuplicationCount": 1,
		// Allow more data per tunnel packet. Discovery still finds the largest
		// size the resolvers/server actually accept; these are upper bounds.
		// Upload payloads travel in the DNS QNAME, which is capped at 253 bytes
		// (domain + labels + base64 expansion), so ~150-180 bytes is the real
		// ceiling: a larger MaxUploadMTU only makes discovery probe dead sizes.
		"MaxUploadMTU":   256,
		"MaxDownloadMTU": 4096,
		// Reject resolvers that truncate large DNS answers. The session's
		// download MTU is the MINIMUM across active resolvers, so a single
		// low-MTU resolver otherwise drags the whole tunnel down to its size
		// (observed: 3603 found but only 653 selected). Raise/lower these if
		// the tunnel cannot find enough valid resolvers.
		// Keep the permissive floors; a raised floor rejected too much of the
		// pool (observed: upload throughput collapsed with 120/1200). The right
		// lever for the session-wide minimum is capping the resolver pool, which
		// keeps the best-MTU resolvers instead of excluding by threshold.
		"MinUploadMTU":   64,
		"MinDownloadMTU": 1024,
		// Finer MTU search: finds a few more payload bytes per packet, at the
		// cost of a little extra startup probing.
		"MTUSearchTolerance": 8,
		// More queries in flight = more aggregate throughput on a high-RTT,
		// UDP request/response tunnel. Server caps are 255 workers / 20 batch /
		// 8000 ARQ window, so over-asking is clamped safely.
		"RX_TX_Workers":        effectiveWorkers(),
		"TunnelProcessWorkers": effectiveWorkers(),
		"MaxPacketsPerBatch":   20,
		"ARQWindowSize":        8000,
		"ARQDataNackMaxGap":    255,
		// Raw binary payloads; base64 would inflate every packet by ~33%.
		"BaseEncodeData": false,
		// Discover resolvers on more parallel probes (faster startup only).
		"MTUTestParallelism": effectiveMTUParallelism(),
		// Bound the MTU scan of a huge list to a spread sample; the health loop
		// validates the rest against the session MTU.
		"MTUTestMaxResolvers": 512,
		// Drop low-MTU outliers so one weak resolver cannot cap the tunnel.
		"MTUOptimizerAggressive": true,
		// Resolver selection: the built-in default is plain round robin (2),
		// which spends upload/control packets on slow or lossy resolvers and
		// only learns about the bad ones through timeouts. 5 is the hybrid
		// score (loss penalty*8 + latency), which keeps the tunnel on the
		// resolvers that actually answer.
		"ResolverBalancingStrategy": 5,
		// Dedicated download pullers: keep extra empty poll requests in flight
		// on a dedicated share of the resolver pool so the server returns more
		// download fragments per RTT than the ACK-clocked flow alone. The pool
		// is split by direction: 25% of resolvers are reserved for download
		// pulling (downlink) and 75% carry upload/control traffic (uplink). The
		// two sets are disjoint. Set DOWNLINK to 0 to disable the split.
		"UplinkResolversPercent":   75,
		"DownlinkResolversPercent": 25,
		"DownloadPumpConcurrency":  effectivePumpConcurrency(),
	}
}

// Protector is implemented on the Android side by the VpnService. Protect makes
// the socket with the given fd bypass the VPN tunnel (VpnService.protect), so
// direct DNS queries do not loop back into tun2socks. Returns true on success.
type Protector interface {
	Protect(fd int) bool
}

// makeDirectDNSResolver returns a resolver that forwards raw DNS queries to the
// given upstream servers (e.g. Yandex DNS) over a VPN-protected UDP socket,
// bypassing the tunnel. Servers are tried in order; the first answer wins.
func makeDirectDNSResolver(servers []string, protector Protector) func([]byte) ([]byte, bool) {
	dialer := &net.Dialer{
		Timeout: 4 * time.Second,
		Control: func(network, address string, c syscall.RawConn) error {
			if protector == nil {
				return nil
			}
			return c.Control(func(fd uintptr) {
				protector.Protect(int(fd))
			})
		},
	}

	return func(query []byte) ([]byte, bool) {
		for _, srv := range servers {
			conn, err := dialer.Dial("udp", srv)
			if err != nil {
				continue
			}
			_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
			if _, err := conn.Write(query); err != nil {
				_ = conn.Close()
				continue
			}
			buf := make([]byte, 65535)
			n, err := conn.Read(buf)
			_ = conn.Close()
			if err != nil || n == 0 {
				continue
			}
			return buf[:n], true
		}
		return nil, false
	}
}

// parseDNSServers splits a comma/space/newline separated list into host:port
// entries, defaulting the port to 53.
func parseDNSServers(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(f); err != nil {
			f = net.JoinHostPort(f, "53")
		}
		out = append(out, f)
	}
	return out
}

// Start brings the tunnel up.
//
//	tunFd         : the file descriptor returned by VpnService.Builder.establish()
//	mtu           : MTU configured on the VpnService interface (e.g. 1500)
//	socksPort     : local port for the SOCKS5 proxy (e.g. 18000)
//	configB64     : the client configuration as a base64-encoded JSON string
//	                (the same value the desktop client accepts via -json_base64)
//	resolversText : the contents of client_resolvers.txt (resolver list)
//	directDNS     : optional comma/newline list of DNS servers (e.g.
//	                "77.88.8.8,77.88.8.1"). When non-empty, name resolution is
//	                done directly through these servers over a VPN-protected
//	                socket instead of through the DNS tunnel. Leave empty to
//	                resolve through the tunnel.
//	uplinkPercent : share (0..100) of active resolvers reserved for upload and
//	                control traffic. Negative means "use the config/default".
//	downlinkPercent: share (0..100) of active resolvers reserved for download
//	                pulling. Negative means "use the config/default". The two
//	                pools are disjoint (a resolver is never in both).
//	resolverPoolSize: maximum number of resolvers kept active, chosen by best
//	                MTU and live loss/latency. Negative means "use the
//	                config/default"; 0 means no cap.
//	filesDir      : a writable directory (Context.getFilesDir().getAbsolutePath())
//	protector     : Android VpnService protector (may be nil); required for
//	                directDNS so the queries bypass the tunnel.
//
// It returns nil on success. On failure everything is torn down and a non-nil
// error is returned.
func Start(tunFd int, mtu int, socksPort int, configB64 string, resolversText string, directDNS string, uplinkPercent int, downlinkPercent int, resolverPoolSize int, filesDir string, protector Protector) (err error) {
	mu.Lock()
	if running.Load() || starting {
		mu.Unlock()
		return fmt.Errorf("already running")
	}
	starting = true
	stopRequested = false
	lastUnexpectedStop.Store("")
	startGen++
	myGen := startGen
	prevRunDone := lastRunDone
	mu.Unlock()

	// Do not hold mu across the (potentially long) readiness wait below, so
	// IsRunning() stays non-blocking and Stop() can cancel an in-progress start.
	defer func() {
		if r := recover(); r != nil {
			// Never let a panic cross the JNI boundary: an unrecovered Go panic
			// aborts the whole Android process. A panic may have happened while
			// mu was held, so the teardown below runs on its own goroutine with
			// a bounded wait instead of deadlocking on the lock.
			running.Store(false)
			resetAfterStartPanic()
			err = fmt.Errorf("tunnel start panicked: %v", r)
			return
		}

		mu.Lock()
		starting = false
		mu.Unlock()
	}()

	// stopped reports whether Stop() was requested while we were starting.
	stopped := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return stopRequested
	}

	if tunFd <= 0 {
		return fmt.Errorf("invalid tun fd: %d", tunFd)
	}
	if socksPort <= 0 || socksPort > 65535 {
		return fmt.Errorf("invalid socks port: %d", socksPort)
	}
	if mtu <= 0 {
		mtu = 1500
	}

	// tun2socks reports engine failures through log.Fatalf (os.Exit), so make
	// sure the fd we are about to hand it is actually a live character device.
	if err := validateTunFD(tunFd); err != nil {
		return err
	}

	// A previous client may still be winding down (its listener closes before
	// its final session-close burst finishes). Wait for it so binding the local
	// SOCKS port below cannot collide with the old listener.
	if prevRunDone != nil {
		select {
		case <-prevRunDone:
		case <-time.After(previousRunWait):
		}
	}

	// Persist the resolver list to a file the client can read.
	resolversPath := filepath.Join(filesDir, "client_resolvers.txt")
	if err := os.WriteFile(resolversPath, []byte(resolversText), 0o600); err != nil {
		return fmt.Errorf("write resolvers file: %w", err)
	}

	// Force the client into a local SOCKS5 proxy on loopback, regardless of
	// whatever the shared config file happens to contain.
	overrides := config.ClientConfigOverrides{
		ResolversFilePath: &resolversPath,
		Values: map[string]any{
			"ProtocolType":    "SOCKS5",
			"ListenIP":        "127.0.0.1",
			"ListenPort":      socksPort,
			"LocalDNSEnabled": false,
		},
	}
	for key, value := range mobileSpeedOverrides() {
		overrides.Values[key] = value
	}

	// The UI-provided split overrides the built-in defaults when present.
	if uplinkPercent >= 0 && downlinkPercent >= 0 {
		overrides.Values["UplinkResolversPercent"] = uplinkPercent
		overrides.Values["DownlinkResolversPercent"] = downlinkPercent
	}
	if resolverPoolSize >= 0 {
		overrides.Values["ResolverPoolSize"] = resolverPoolSize
	}

	cfg, err := config.LoadClientConfigFromJSONBase64WithOverrides(configB64, overrides)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	app, err := client.BootstrapLoadedConfig(cfg, "")
	if err != nil {
		return fmt.Errorf("bootstrap client: %w", err)
	}

	// Direct-DNS mode: resolve names straight through the given servers over a
	// VPN-protected socket, bypassing the DNS tunnel.
	dnsServers := parseDNSServers(directDNS)
	if len(dnsServers) > 0 {
		app.SetDirectDNSResolver(makeDirectDNSResolver(dnsServers, protector))
	}

	// Stop() may have been requested during the (uncancellable) bootstrap above.
	if stopped() || myGen != currentStartGen() {
		return fmt.Errorf("start cancelled")
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	runDone := make(chan struct{})
	mu.Lock()
	if stopRequested || myGen != startGen {
		mu.Unlock()
		cancel()
		return fmt.Errorf("start cancelled")
	}
	cancelFn = cancel
	currentApp = app
	lastRunDone = runDone
	mu.Unlock()

	// Run the DNS-tunnel client (owns the local SOCKS5 listener) in the
	// background. Run blocks until ctx is cancelled.
	go func() {
		err := app.Run(ctx)
		runErrCh <- err
		close(runDone)
	}()

	// Do NOT start tun2socks until the client's local SOCKS5 listener is actually
	// accepting connections. With a large (or slow) resolver list the client
	// spends a long time MTU-testing before it opens the listener; forwarding
	// traffic during that window makes every TCP flow reset. Waiting here makes
	// the window invisible to apps.
	readyTimer := time.NewTimer(readyTimeout)
	defer readyTimer.Stop()

	ready := false
	select {
	case <-app.Ready():
		ready = true
	case <-runDone:
		// The client exited before it ever became ready (bad config, port in
		// use, MTU failure, ...). Fall through and report the error.
	case <-ctx.Done():
	case <-readyTimer.C:
	}

	if !ready {
		cancel()
		mu.Lock()
		cancelFn = nil
		currentApp = nil
		mu.Unlock()
		if err := drainRunError(runErrCh); err != nil {
			return fmt.Errorf("tunnel failed: %w", err)
		}
		if ctx.Err() != nil {
			return fmt.Errorf("start cancelled")
		}
		return fmt.Errorf("tunnel did not become ready")
	}

	// Start the tun2socks engine: read packets from the VpnService tun fd and
	// forward them to the local SOCKS5 proxy.
	key := &engine.Key{
		Device:                   fmt.Sprintf("fd://%d", tunFd),
		Proxy:                    fmt.Sprintf("socks5://127.0.0.1:%d", socksPort),
		MTU:                      mtu,
		LogLevel:                 "info",
		TCPModerateReceiveBuffer: true,
		TCPSendBufferSize:        "4m",
		TCPReceiveBufferSize:     "4m",
	}
	engine.Insert(key)
	engine.Start()

	// Stop() may have raced with us between the readiness check and the engine
	// start (tunEngine was still false then, so Stop could not have stopped the
	// engine itself). If so, tear the engine back down instead of leaving it
	// running against a cancelled client.
	mu.Lock()
	cancelled := stopRequested || cancelFn == nil || ctx.Err() != nil || myGen != startGen
	if !cancelled {
		tunEngine = true
		running.Store(true)
	}
	mu.Unlock()

	if cancelled {
		stopTunEngine()
		return fmt.Errorf("start cancelled")
	}

	// Override the tun2socks proxy so UDP :53 is resolved directly (see
	// dnsproxy.go) while TCP keeps going through the SOCKS5 proxy. This sidesteps
	// devices where the SOCKS5 UDP ASSOCIATE handshake fails. Must be set AFTER
	// engine.Start(), because Start() installs the key's proxy again.
	if len(dnsServers) > 0 {
		if base, err := socks5proxy.New(fmt.Sprintf("127.0.0.1:%d", socksPort), "", ""); err == nil {
			tunnel.T().SetProxy(&dnsProxy{
				base:    base,
				resolve: makeDirectDNSResolver(dnsServers, protector),
			})
		}
	}

	// Last check before reporting success: a Stop() that ran after the block
	// above must make Start fail rather than return nil for a tunnel that is
	// already torn down.
	mu.Lock()
	stoppedAfterEngineStart := stopRequested || cancelFn == nil || myGen != startGen
	engineStillRunning := tunEngine
	if stoppedAfterEngineStart {
		tunEngine = false
		running.Store(false)
	}
	mu.Unlock()
	if stoppedAfterEngineStart {
		if engineStillRunning {
			stopTunEngine()
		}
		return fmt.Errorf("start cancelled")
	}

	// From here on the tunnel is up. Watch the client runtime so an unexpected
	// exit (fatal session/listener failure) clears "running" and tears the
	// engine down instead of silently black-holing traffic behind a dead proxy.
	go watchRunExit(myGen, runDone, runErrCh)

	return nil
}

// watchRunExit runs until the client's Run goroutine finishes. It only acts
// when the exit was not requested through Stop()/a newer Start: in that case it
// records a diagnostic error, drops the running flag and stops the tun2socks
// engine so the Java layer can detect the failure and react.
func watchRunExit(gen uint64, runDone <-chan struct{}, runErrCh <-chan error) {
	<-runDone

	mu.Lock()
	unexpected := gen == startGen && cancelFn != nil
	var cancel context.CancelFunc
	var engineOn bool
	if unexpected {
		cancel = cancelFn
		cancelFn = nil
		engineOn = tunEngine
		tunEngine = false
		running.Store(false)
	}
	mu.Unlock()

	if !unexpected {
		return
	}

	message := "tunnel stopped unexpectedly"
	if err := drainRunError(runErrCh); err != nil {
		message = fmt.Sprintf("tunnel stopped: %v", err)
	}
	lastUnexpectedStop.Store(message)
	if engineOn {
		stopTunEngine()
	}
	if cancel != nil {
		cancel()
	}
}

// Status returns a small JSON snapshot for the Android service's diagnostics:
// whether the tunnel is up and the session MTUs discovery negotiated.
func Status() string {
	mu.Lock()
	app := currentApp
	up := running.Load()
	mu.Unlock()

	uploadMTU, downloadMTU := 0, 0
	workers, pumpConcurrency, mtuParallelism := effectiveWorkers(), effectivePumpConcurrency(), effectiveMTUParallelism()
	if app != nil {
		uploadMTU, downloadMTU = app.MTUBytes()
		if w, p, m := app.ConcurrencyInfo(); w > 0 {
			workers, pumpConcurrency, mtuParallelism = w, p, m
		}
	}
	return fmt.Sprintf(
		`{"running":%t,"uploadMtu":%d,"downloadMtu":%d,"cores":%d,"workers":%d,"pumpConcurrency":%d,"mtuParallelism":%d}`,
		up, uploadMTU, downloadMTU, runtime.NumCPU(), workers, pumpConcurrency, mtuParallelism,
	)
}

// LastError reports the most recent unexpected tunnel stop (empty when the
// last stop was requested by the app). The Android service uses it to explain
// why the tunnel went away.
func LastError() string {
	if v := lastUnexpectedStop.Load(); v != nil {
		return v.(string)
	}
	return ""
}

// resetAfterStartPanic tears down a partially started tunnel without assuming
// the package mutex is free (a panic can unwind while a locked section holds
// it). The cleanup runs in its own goroutine and is abandoned after a short
// timeout rather than wedging the caller.
func resetAfterStartPanic() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		Stop()
		mu.Lock()
		starting = false
		mu.Unlock()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

// stopTunEngine stops the embedded tun2socks engine without letting a panic
// escape: Stop() calls it while holding the package mutex, so a panic there
// must not leave the lock held.
func stopTunEngine() {
	defer func() { _ = recover() }()
	engine.Stop()
}

// drainRunError returns the client's Run error if the goroutine has already
// finished, without blocking.
func drainRunError(ch <-chan error) error {
	select {
	case err := <-ch:
		return err
	default:
		return nil
	}
}

// Stop tears the tunnel down. Safe to call when not running (including while a
// Start is still waiting, in which case it cancels that start).
func Stop() {
	defer func() {
		if r := recover(); r != nil {
			// A panic must not cross the JNI boundary; the process would abort.
			// Only touch atomics here: a panic may have unwound while mu was
			// held, so re-locking could deadlock.
			running.Store(false)
		}
	}()

	mu.Lock()
	// Invalidate any Start that is still finishing so it reports failure
	// instead of returning success after this teardown.
	startGen++
	cancel := cancelFn
	cancelFn = nil
	engineOn := tunEngine
	tunEngine = false
	currentApp = nil
	// Record the stop so a Start that is still in its bootstrap/readiness phase
	// aborts instead of bringing the tunnel up after this call returns.
	if starting {
		stopRequested = true
	}
	wasActive := starting || engineOn || cancel != nil || running.Load()
	running.Store(false)
	// Stop the engine while still holding mu: a concurrent Start must not get
	// past its entry check and call engine.Start() before this teardown is done,
	// or this Stop would tear down the new instance.
	if engineOn {
		stopTunEngine()
	}
	mu.Unlock()

	if !wasActive {
		return
	}
	if cancel != nil {
		cancel()
	}
}

// IsRunning reports whether the tunnel is currently up. Lock-free so it is safe
// to call from the Android main thread while Start() is still working.
func IsRunning() bool {
	return running.Load()
}

// currentStartGen returns the current start generation (see startGen).
func currentStartGen() uint64 {
	mu.Lock()
	defer mu.Unlock()
	return startGen
}

// NotifyNetworkChanged tells the running client to rebuild its session, e.g.
// after the Android default network appears or changes. Safe to call when the
// tunnel is not running (it is then a no-op).
func NotifyNetworkChanged() {
	mu.Lock()
	app := currentApp
	mu.Unlock()
	if app != nil {
		app.NotifyNetworkChanged()
	}
}
