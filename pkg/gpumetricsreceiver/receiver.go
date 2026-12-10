package gpumetricsreceiver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.mws.cloud/gpu-metrics-exporter/pkg/exporterupdate"
	"go.mws.cloud/gpu-metrics-exporter/pkg/gpumetrics"
	"go.mws.cloud/gpu-metrics-exporter/pkg/vsock/common"
	"go.mws.cloud/gpu-metrics-exporter/pkg/vsock/server"
	"go.uber.org/zap"
)

type ConnectionChannel string

const (
	ConnectionChannelUnknown ConnectionChannel = "unknown"
	ConnectionChannelMetrics ConnectionChannel = "metrics"
	ConnectionChannelUpdate  ConnectionChannel = "update"
)

// ConnectionEvent describes an accepted connection or one inbound payload.
// DataSize is zero for open/close events. TotalBytes is the sum of inbound
// payload sizes received on this connection, including the current data event.
type ConnectionEvent struct {
	CID        uint32
	Channel    ConnectionChannel
	DataSize   int
	TotalBytes int64
}

// GpuMetricsReceiverConfig configures the receiver: the vsock port to listen
// on, a logger, the consumer that receives each decoded metrics payload, and
// resource limits bounding untrusted guest connections.
//
// MaxConnections bounds the total number of simultaneously-served guest
// connections. MaxConnectionsPerCID bounds concurrent connections per guest VM
// (by peer CID). ReadTimeout bounds how long a single framed read may block
// before the connection is dropped, so a guest that opens a connection and then
// stalls cannot pin a goroutine and fd. WriteTimeout does the same for update
// responses to a guest that stops reading. MetricsPerSecond and
// UpdateRequestsPerSecond bound each CID across reconnections, with a
// one-second token-bucket burst.
//
// For all six, a zero value means "use the default" — NewGpuMetricsReceiver
// substitutes one, so an under-specified config is still bounded against
// untrusted guests. Pass a negative value to disable a limit outright; that is
// the only way to opt out, and it should be a deliberate choice.
type GpuMetricsReceiverConfig struct {
	ListenPort              int
	Log                     *zap.Logger
	MetricsConsumer         GpuMetricsConsumer
	MaxConnections          int
	MaxConnectionsPerCID    int
	ReadTimeout             time.Duration
	WriteTimeout            time.Duration
	MetricsPerSecond        int
	UpdateRequestsPerSecond int
	// Connection callbacks are optional and run synchronously on the goroutine
	// serving that connection. Different connections invoke them concurrently.
	OnConnectionOpen  func(*GpuMetricsReceiver, ConnectionEvent)
	OnConnectionData  func(*GpuMetricsReceiver, ConnectionEvent)
	OnConnectionClose func(*GpuMetricsReceiver, ConnectionEvent)
	// ExporterDebPath enables host-side package updates. Its version is read
	// from the package control file. Empty serves metrics only.
	ExporterDebPath string
}

// GpuMetricsReceiver accepts exporter connections over vsock, decodes each
// framed GpuMetrics payload, and hands it to the configured consumer. Shutdown
// is coordinated through context cancellation plus Close.
type GpuMetricsReceiver struct {
	config               GpuMetricsReceiverConfig
	log                  *zap.Logger
	metricsConsumer      GpuMetricsConsumer
	stopping             atomic.Int32
	wg                   sync.WaitGroup
	listener             *server.VsockListener
	connections          map[*common.VsockConn]struct{}
	cidCounts            map[uint32]int
	connectionsMu        sync.Mutex
	maxConnections       int
	maxConnectionsPerCID int
	readTimeout          time.Duration
	writeTimeout         time.Duration
	// updateMu guards the update-package state below. serveFrames snapshots
	// the current package per update connection, so a SetUpdatePackage swap
	// reaches only connections that have not classified their first frame yet.
	updateMu sync.Mutex
	// updateCurrent is the package new update connections serve; nil when
	// update serving is disabled.
	updateCurrent *updatePackageEntry
	// updatePackages holds every open .deb: the current one plus replaced ones
	// still pinned by an in-flight download.
	updatePackages []*updatePackageEntry
	// updateServing is true while Run serves connections; updateRanOnce
	// records that it has served at least once. Together they let
	// SetUpdatePackage refuse a swap on a receiver that has served and
	// stopped: the swap could not take effect (Run resets the served package
	// to the config baseline on start) and its freshly opened package would
	// stay open with nothing left to close it.
	updateServing  bool
	updateRanOnce  bool
	metricsLimiter *cidRateLimiter
	updateLimiter  *cidRateLimiter
}

// NewGpuMetricsReceiver constructs a receiver from config. Zero-valued
// resource limits are replaced with defaults so a misconfigured receiver still
// bounds untrusted guest connections; a negative value disables its limit.
func NewGpuMetricsReceiver(config GpuMetricsReceiverConfig) *GpuMetricsReceiver {
	log := config.Log.With(zap.String("component", "gpu-metrics-receiver"))
	if config.MaxConnections == 0 {
		config.MaxConnections = defaultMaxConnections
	}
	if config.MaxConnectionsPerCID == 0 {
		config.MaxConnectionsPerCID = defaultMaxConnectionsPerCID
	}
	if config.ReadTimeout == 0 {
		config.ReadTimeout = defaultReadTimeout
	}
	if config.WriteTimeout == 0 {
		config.WriteTimeout = defaultWriteTimeout
	}
	if config.MetricsPerSecond == 0 {
		config.MetricsPerSecond = defaultMetricsPerSecond
	}
	if config.UpdateRequestsPerSecond == 0 {
		config.UpdateRequestsPerSecond = defaultUpdateRequestsPerSecond
	}
	r := &GpuMetricsReceiver{
		log:                  log,
		config:               config,
		metricsConsumer:      config.MetricsConsumer,
		connections:          make(map[*common.VsockConn]struct{}),
		cidCounts:            make(map[uint32]int),
		maxConnections:       config.MaxConnections,
		maxConnectionsPerCID: config.MaxConnectionsPerCID,
		readTimeout:          config.ReadTimeout,
		writeTimeout:         config.WriteTimeout,
		metricsLimiter:       newCIDRateLimiter(config.MetricsPerSecond),
		updateLimiter:        newCIDRateLimiter(config.UpdateRequestsPerSecond),
	}
	r.stopping.Store(0)
	return r
}

// Resource-limit defaults applied by NewGpuMetricsReceiver when the config
// leaves them at zero. They are conservative: one VM should not need dozens of
// simultaneous exporter connections, and a frame must arrive well within a
// minute. WriteTimeout likewise stops a guest that no longer reads an update
// response from pinning a serving goroutine. Normal metrics ticks need far less
// than four frames a second; 64 update requests a second still download a
// maximum-size package in about 17 seconds.
const (
	defaultMaxConnections          = 64
	defaultMaxConnectionsPerCID    = 4
	defaultReadTimeout             = 60 * time.Second
	defaultWriteTimeout            = 60 * time.Second
	defaultMetricsPerSecond        = 4
	defaultUpdateRequestsPerSecond = 64
)

func (r *GpuMetricsReceiver) shutdown() {
	if !r.stopping.CompareAndSwap(0, 1) {
		return
	}

	r.connectionsMu.Lock()
	r.log.Info("closing listen fd")
	if r.listener != nil {
		_ = r.listener.Close()
		r.listener = nil
	}

	r.log.Info("closing connections")
	connections := make([]*common.VsockConn, 0, len(r.connections))
	for conn := range r.connections {
		connections = append(connections, conn)
		delete(r.connections, conn)
	}
	// Clear the per-CID counts alongside the connection set. handleConnection's
	// teardown only decrements when it still finds the conn in r.connections,
	// so draining that map above means those decrements never happen. Run()
	// resets `stopping` and rebuilds the listener, i.e. the receiver is meant
	// to be re-runnable; leaving stale counts here would have every CID that
	// was live at shutdown start the next Run already partway to its per-CID
	// cap — or over it, and rejected outright.
	clear(r.cidCounts)
	r.connectionsMu.Unlock()

	for _, conn := range connections {
		_ = conn.Close()
	}

	r.log.Info("closed fd")
}

func (r *GpuMetricsReceiver) waitStopped() {
	r.log.Info("waiting wg")
	r.wg.Wait()
	r.log.Info("stopped")
}

func (r *GpuMetricsReceiver) shutdownOnContextDone(ctx context.Context) func() {
	stop := make(chan struct{})
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)

		select {
		case <-ctx.Done():
			r.log.Info("context done, stopping receiver")
			r.shutdown()
		case <-stop:
		}
	}()

	return func() {
		close(stop)
		<-stopped
	}
}

func (r *GpuMetricsReceiver) setListener(l *server.VsockListener) {
	r.connectionsMu.Lock()
	r.listener = l
	r.connectionsMu.Unlock()
}

// handleConnection serves one exporter connection. The first frame selects the
// protocol for the connection's lifetime: update magic enters the bounded
// request/response update server, while every other frame follows the existing
// gzip metrics path. Both paths use the same peer-CID and connection accounting.
func (r *GpuMetricsReceiver) handleConnection(conn *common.VsockConn) {
	defer r.wg.Done()

	// Resolve the peer CID once, before the teardown defer closes over it: it's
	// the VM identity check (CID >= 3), the value stamped onto
	// metrics.Source.VsockClientID for downstream CID→VMID mapping, and the key
	// the connection is counted under. Reading it once keeps that identity
	// stable instead of re-querying the kernel per frame and again at teardown,
	// where getpeername can fail and yield a different (zero) answer.
	cid := conn.RemoteAddr().CID

	defer func() {
		r.connectionsMu.Lock()
		_, ok := r.connections[conn]
		if ok {
			delete(r.connections, conn)
			// Release the per-CID slot under the same key serveConnection
			// counted it under. That increment is unconditional, so this
			// decrement must be too: gating it on a re-read of the peer CID
			// would skip the release exactly when the read fails, and the VM
			// would lose a slot permanently. shutdown() clears the whole map
			// for the case where it drained r.connections first.
			if r.cidCounts != nil && r.cidCounts[cid] > 0 {
				r.cidCounts[cid]--
				if r.cidCounts[cid] == 0 {
					delete(r.cidCounts, cid)
				}
			}
		}
		r.connectionsMu.Unlock()

		if ok {
			_ = conn.Close()
		}
	}()
	r.serveFrames(conn, cid)
}

// serveFrames is separated from peer-address lookup and teardown so tests can
// exercise both protocol paths with a real CID over an AF_UNIX socketpair.
func (r *GpuMetricsReceiver) serveFrames(conn *common.VsockConn, cid uint32) {
	channel := ConnectionChannelUnknown
	var totalBytes int64
	event := func(dataSize int) ConnectionEvent {
		return ConnectionEvent{CID: cid, Channel: channel, DataSize: dataSize, TotalBytes: totalBytes}
	}
	if callback := r.config.OnConnectionOpen; callback != nil {
		callback(r, event(0))
	}
	defer func() {
		if callback := r.config.OnConnectionClose; callback != nil {
			callback(r, event(0))
		}
	}()
	onData := func(size int) {
		totalBytes += int64(size)
		if callback := r.config.OnConnectionData; callback != nil {
			callback(r, event(size))
		}
	}

	r.log.Info("exporter connected", zap.Any("remote", conn.RemoteAddr()))

	firstFrame := true
	for r.stopping.Load() == 0 {
		// Reset the per-frame read deadline so a guest that stalls mid-stream
		// (or after sending just a header) is dropped instead of pinning this
		// goroutine and its fd until process shutdown.
		if r.readTimeout > 0 {
			_ = conn.SetReadDeadline(time.Now().Add(r.readTimeout))
		}

		data, err := conn.RecvData()
		if err != nil {
			// other side want stop
			if err == common.ErrNoData {
				break
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				r.log.Warn("read timeout, closing connection", zap.Any("remote", conn.RemoteAddr()))
				break
			}

			r.log.Error("RecvData", zap.Error(err))
			break
		}

		if firstFrame && exporterupdate.IsRequestFrame(data) {
			channel = ConnectionChannelUpdate
			if cid < 3 {
				onData(len(data))
				r.log.Error("unexpected update clientID", zap.Uint32("clientID", cid))
				break
			}
			server, entry := r.snapshotUpdateServer()
			server.OnData = onData
			if r.updateLimiter != nil {
				server.AllowRequest = func() bool { return r.updateLimiter.allow(cid) }
			}
			err := server.Serve(conn, data, r.readTimeout, r.writeTimeout)
			r.releaseUpdatePackage(entry)
			if err != nil {
				if errors.Is(err, os.ErrDeadlineExceeded) {
					r.log.Warn("update connection timeout", zap.Uint32("clientID", cid), zap.Error(err))
				} else {
					r.log.Warn("update connection", zap.Uint32("clientID", cid), zap.Error(err))
				}
			}
			break
		}
		firstFrame = false
		channel = ConnectionChannelMetrics
		onData(len(data))

		if !r.processFrame(cid, data) {
			break
		}
	}

	r.log.Info("served connection")
}

// processFrame decodes one received frame and dispatches it to the consumer.
// Returns false when the connection loop should terminate (bad frame, rejected
// peer, rate limit, or a nil payload). Extracted from handleConnection so the
// decode→stamp→dispatch path is unit-testable without a real AF_VSOCK socket.
func (r *GpuMetricsReceiver) processFrame(cid uint32, data []byte) bool {
	if len(data) == 0 {
		r.log.Error("received nothing")
		return false
	}

	if cid < 3 {
		r.log.Error("unexpected clientID", zap.Uint32("clientID", cid))
		return false
	}
	if r.metricsLimiter != nil && !r.metricsLimiter.allow(cid) {
		return false
	}

	metrics, err := gpumetrics.NewGpuMetricsFromBytes(data)
	if err != nil {
		r.log.Error("gpumetrics.NewGpuMetricsFromBytes", zap.Error(err))
		return false
	}
	r.log.Debug("received metrics", zap.Any("metrics", metrics))
	metrics.Source.VsockClientID = cid
	if err := r.metricsConsumer.OnGpuMetricsReceived(metrics); err != nil {
		r.log.Error("metrics consumer", zap.Error(err))
	}
	return true
}

func (r *GpuMetricsReceiver) serveConnection(conn *common.VsockConn) {
	cid := conn.RemoteAddr().CID

	r.connectionsMu.Lock()
	if r.stopping.Load() != 0 {
		r.connectionsMu.Unlock()
		r.log.Info("already stopping -> close accepted connection")
		_ = conn.Close()
		return
	}
	// Bound untrusted guest connections: a misbehaving VM must not be able to
	// exhaust host fds/goroutines by opening many connections (overall cap) or
	// flooding from a single CID (per-CID cap). 0 means no cap.
	if r.maxConnections > 0 && len(r.connections) >= r.maxConnections {
		r.connectionsMu.Unlock()
		r.log.Warn("max connections reached, rejecting connection",
			zap.Int("current", len(r.connections)), zap.Int("max", r.maxConnections),
			zap.Uint32("clientID", cid))
		_ = conn.Close()
		return
	}
	if r.maxConnectionsPerCID > 0 && r.cidCounts != nil && r.cidCounts[cid] >= r.maxConnectionsPerCID {
		r.connectionsMu.Unlock()
		r.log.Warn("max per-CID connections reached, rejecting connection",
			zap.Uint32("clientID", cid), zap.Int("current", r.cidCounts[cid]),
			zap.Int("max", r.maxConnectionsPerCID))
		_ = conn.Close()
		return
	}
	r.connections[conn] = struct{}{}
	if r.cidCounts != nil {
		r.cidCounts[cid]++
	}
	r.connectionsMu.Unlock()

	r.wg.Add(1)
	go r.handleConnection(conn)
}

func (r *GpuMetricsReceiver) acceptLoop(ctx context.Context, l *server.VsockListener) {
	for r.stopping.Load() == 0 {
		r.log.Info("accept pending")
		conn, err := l.Accept(ctx)
		r.log.Info("accept done")
		if err != nil {
			if r.stopping.Load() != 0 || ctx.Err() != nil {
				r.log.Info("accept stopped", zap.Error(err))
				return
			}
			r.log.Warn("accept failure", zap.Error(err))
			continue
		}

		r.serveConnection(conn)
	}
}

// updatePackageEntry is one open .deb plus the bookkeeping to close it as
// soon as it is both retired (replaced, disabled, or the receiver stopped
// serving) and no longer referenced by an in-flight update connection.
type updatePackageEntry struct {
	pkg     *exporterupdate.Package
	refs    int  // update connections currently serving a snapshot of this package
	retired bool // close once refs reaches zero
}

// SetUpdatePackage swaps the .deb served to update clients without restarting
// the receiver or closing the listener. It announces the version from the
// package control file. An empty debPath disables updates, and update clients
// receive the explicit "not configured" response again. If the package cannot
// be opened, the previous configuration keeps serving.
//
// The swap reaches update connections that classify their first frame after
// it: each connection snapshots the package once, so a download already in
// flight finishes on the package it started with. The replaced package is
// retired at once and closed as soon as its last in-flight connection ends,
// so toggling updates on and off cannot pile up open packages.
//
// Once the receiver has served and stopped, SetUpdatePackage refuses until
// the next Run: the swap could not take effect — every Run resets the served
// package to the config baseline — and its freshly opened package would stay
// open with nothing left to close it. Before the first Run it is legal, and
// discarded when Run applies the config baseline.
func (r *GpuMetricsReceiver) SetUpdatePackage(debPath string) error {
	if debPath == "" {
		r.updateMu.Lock()
		defer r.updateMu.Unlock()
		if err := r.checkUpdateSwappableLocked(); err != nil {
			return err
		}
		r.retireUpdatePackagesLocked()
		r.log.Info("exporter update package disabled")
		return nil
	}
	pkg, err := exporterupdate.OpenPackage(debPath)
	if err != nil {
		return err
	}
	r.updateMu.Lock()
	defer r.updateMu.Unlock()
	// The receiver may have stopped serving while the package was being
	// opened (hashing a maximum-size .deb takes a while), so re-check under
	// the lock and close the package here rather than leaking it.
	if err := r.checkUpdateSwappableLocked(); err != nil {
		_ = pkg.Close()
		return err
	}
	r.retireUpdatePackagesLocked()
	entry := &updatePackageEntry{pkg: pkg}
	r.updatePackages = append(r.updatePackages, entry)
	r.updateCurrent = entry
	meta := pkg.Metadata()
	r.log.Info("serving exporter update package",
		zap.String("version", meta.Version), zap.Int64("size", meta.Size))
	return nil
}

// checkUpdateSwappableLocked refuses a swap on a receiver that has served and
// stopped. While Run serves, a swap takes effect at once; before the first
// Run it is legal but discarded when Run applies the config baseline. After a
// Run it could never take effect, and the freshly opened package would stay
// open with nothing left to close it — including a swap that lands while
// Run's cleanup is already closing packages.
func (r *GpuMetricsReceiver) checkUpdateSwappableLocked() error {
	if r.updateRanOnce && !r.updateServing {
		return fmt.Errorf("receiver is not serving; swap the update package while it runs")
	}
	return nil
}

// snapshotUpdateServer returns the update server a new update connection
// serves for its whole lifetime, pinning the current package (if any) until
// the connection releases it, so a swap or disable mid-download cannot pull
// the file out from under it.
func (r *GpuMetricsReceiver) snapshotUpdateServer() (*exporterupdate.Server, *updatePackageEntry) {
	server := &exporterupdate.Server{}
	r.updateMu.Lock()
	defer r.updateMu.Unlock()
	if r.updateCurrent != nil {
		server.Package = r.updateCurrent.pkg
		r.updateCurrent.refs++
		return server, r.updateCurrent
	}
	return server, nil
}

// releaseUpdatePackage drops a connection's reference to its snapshot
// package, closing the package if it was retired and this was the last
// connection serving it.
func (r *GpuMetricsReceiver) releaseUpdatePackage(entry *updatePackageEntry) {
	if entry == nil {
		return
	}
	r.updateMu.Lock()
	defer r.updateMu.Unlock()
	entry.refs--
	if entry.retired && entry.refs == 0 {
		r.closeUpdatePackageLocked(entry)
	}
}

// retireUpdatePackagesLocked marks every open package retired and closes the
// ones no connection is serving. Called on swap and disable: the replaced
// package stays open only while an in-flight download still reads it.
func (r *GpuMetricsReceiver) retireUpdatePackagesLocked() {
	kept := r.updatePackages[:0]
	for _, entry := range r.updatePackages {
		entry.retired = true
		if entry.refs == 0 {
			_ = entry.pkg.Close()
			continue
		}
		kept = append(kept, entry)
	}
	r.updatePackages = kept
	r.updateCurrent = nil
}

// applyConfigUpdatePackage resets the served package to the config baseline:
// the configured .deb, or none. It retires whatever SetUpdatePackage installed
// earlier, so a re-run receiver starts from its config. Between Runs there are
// no connections (Run's defer waits for them), so the retired packages can be
// closed right away.
func (r *GpuMetricsReceiver) applyConfigUpdatePackage() error {
	r.updateMu.Lock()
	defer r.updateMu.Unlock()
	r.closeUpdatePackagesLocked()
	if r.config.ExporterDebPath == "" {
		// Metrics-only receiver; update requests receive StatusUnavailable.
		// updateCurrent is already nil, including on the error path below:
		// serving the just-closed previous package would answer metadata from
		// memory and fail only on reads.
		return nil
	}
	pkg, err := exporterupdate.OpenPackage(r.config.ExporterDebPath)
	if err != nil {
		return err
	}
	entry := &updatePackageEntry{pkg: pkg}
	r.updatePackages = append(r.updatePackages, entry)
	r.updateCurrent = entry
	meta := pkg.Metadata()
	r.log.Info("serving exporter update package",
		zap.String("version", meta.Version), zap.Int64("size", meta.Size))
	return nil
}

// closeUpdatePackages closes every open .deb and disables update serving.
// Callers must stop serving connections first: an in-flight update download
// reads its snapshot package to the end.
func (r *GpuMetricsReceiver) closeUpdatePackages() {
	r.updateMu.Lock()
	defer r.updateMu.Unlock()
	r.closeUpdatePackagesLocked()
}

func (r *GpuMetricsReceiver) closeUpdatePackagesLocked() {
	for _, entry := range r.updatePackages {
		_ = entry.pkg.Close()
	}
	r.updatePackages = nil
	r.updateCurrent = nil
}

func (r *GpuMetricsReceiver) closeUpdatePackageLocked(entry *updatePackageEntry) {
	_ = entry.pkg.Close()
	for i, e := range r.updatePackages {
		if e == entry {
			r.updatePackages = append(r.updatePackages[:i], r.updatePackages[i+1:]...)
			return
		}
	}
}

// startServingUpdates marks the receiver as serving update connections. Run
// calls it once the listener is up, before accepting connections.
func (r *GpuMetricsReceiver) startServingUpdates() {
	r.updateMu.Lock()
	defer r.updateMu.Unlock()
	r.updateRanOnce = true
	r.updateServing = true
}

// stopServingUpdates marks the receiver as no longer serving and closes every
// open update package. Run's defer calls it after all connection goroutines
// have stopped, so no in-flight download is reading a package; after it,
// SetUpdatePackage is refused until the next Run.
func (r *GpuMetricsReceiver) stopServingUpdates() {
	r.updateMu.Lock()
	defer r.updateMu.Unlock()
	r.updateServing = false
	r.closeUpdatePackagesLocked()
}

// Run starts the receiver: opens a vsock listener and runs the accept loop
// until ctx is cancelled or the receiver is stopped. It blocks until all
// in-flight connections have been served and the listener is closed.
func (r *GpuMetricsReceiver) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	if err := r.applyConfigUpdatePackage(); err != nil {
		return err
	}

	l, err := server.NewVsockListener(r.log, r.config.ListenPort)
	if err != nil {
		r.log.Error("NewVsockListener", zap.Error(err))
		r.closeUpdatePackages()
		return err
	}

	r.stopping.Store(0)
	r.setListener(l)
	r.startServingUpdates()

	stopContextShutdown := r.shutdownOnContextDone(ctx)
	defer func() {
		stopContextShutdown()
		r.shutdown()
		r.waitStopped()
		// After waitStopped no connection reads a package, so every open .deb
		// — the config one and ones left over by SetUpdatePackage swaps — can
		// be closed, and a later SetUpdatePackage is refused until the next
		// Run resets the served package to the config baseline.
		r.stopServingUpdates()
	}()

	r.acceptLoop(ctx, l)
	return nil
}
