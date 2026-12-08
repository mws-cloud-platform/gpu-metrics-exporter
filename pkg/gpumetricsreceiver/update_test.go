package gpumetricsreceiver

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mws.cloud/gpu-metrics-exporter/pkg/exporterupdate"
	"go.mws.cloud/gpu-metrics-exporter/pkg/gpumetrics"
	"go.uber.org/zap"
)

func receiverTestPackage(t *testing.T) *exporterupdate.Package {
	t.Helper()
	path := filepath.Join(t.TempDir(), "exporter.deb")
	if err := os.WriteFile(path, bytes.Repeat([]byte("deb"), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	pkg, err := exporterupdate.OpenPackage(path, "2026.11.24-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pkg.Close() })
	return pkg
}

func TestServeFramesUpdateRequest(t *testing.T) {
	sender, receiverConn := socketpairConns(t)
	r := &GpuMetricsReceiver{
		log:          zap.NewNop(),
		readTimeout:  2 * time.Second,
		writeTimeout: 2 * time.Second,
		updateServer: &exporterupdate.Server{Package: receiverTestPackage(t)},
	}
	done := make(chan struct{})
	go func() {
		r.serveFrames(receiverConn, 7)
		close(done)
	}()
	if err := exporterupdate.WriteRequest(sender, exporterupdate.Request{Command: exporterupdate.CommandGetVersion}); err != nil {
		t.Fatal(err)
	}
	resp, err := exporterupdate.ReadResponse(sender)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != exporterupdate.StatusOK || !bytes.Contains(resp.Payload, []byte("2026.11.24-1")) {
		t.Fatalf("metadata response status=%v payload=%q", resp.Status, resp.Payload)
	}
	_ = sender.SendData(nil)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("update dispatch did not finish")
	}
}

func TestServeFramesRateLimitsUpdatesAcrossReconnects(t *testing.T) {
	now := time.Unix(100, 0)
	limiter := newCIDRateLimiter(1)
	limiter.now = func() time.Time { return now }
	r := &GpuMetricsReceiver{
		log:           zap.NewNop(),
		readTimeout:   2 * time.Second,
		writeTimeout:  2 * time.Second,
		updateServer:  &exporterupdate.Server{Package: receiverTestPackage(t)},
		updateLimiter: limiter,
	}

	request := func(cid uint32) exporterupdate.Response {
		sender, receiverConn := socketpairConns(t)
		done := make(chan struct{})
		go func() {
			r.serveFrames(receiverConn, cid)
			close(done)
		}()
		if err := exporterupdate.WriteRequest(sender, exporterupdate.Request{Command: exporterupdate.CommandGetVersion}); err != nil {
			t.Fatal(err)
		}
		resp, err := exporterupdate.ReadResponse(sender)
		if err != nil {
			t.Fatal(err)
		}
		_ = sender.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("update dispatch did not finish")
		}
		return resp
	}

	if resp := request(7); resp.Status != exporterupdate.StatusOK {
		t.Fatalf("first update response status = %v, want OK", resp.Status)
	}
	if resp := request(7); resp.Status != exporterupdate.StatusUnavailable || !bytes.Contains(resp.Payload, []byte("rate limit")) {
		t.Fatalf("rate-limited reconnect response: %+v %q", resp, resp.Payload)
	}
	if resp := request(8); resp.Status != exporterupdate.StatusOK {
		t.Fatalf("another CID's update response status = %v, want OK", resp.Status)
	}
}

func TestServeFramesRejectsLowCIDUpdate(t *testing.T) {
	sender, receiverConn := socketpairConns(t)
	r := &GpuMetricsReceiver{log: zap.NewNop(), updateServer: &exporterupdate.Server{Package: receiverTestPackage(t)}}
	done := make(chan struct{})
	go func() {
		r.serveFrames(receiverConn, 2)
		close(done)
	}()
	if err := exporterupdate.WriteRequest(sender, exporterupdate.Request{Command: exporterupdate.CommandGetVersion}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("low-CID update request was not rejected")
	}
}

func TestServeFramesUpdateUnavailable(t *testing.T) {
	sender, receiverConn := socketpairConns(t)
	r := &GpuMetricsReceiver{log: zap.NewNop(), readTimeout: 2 * time.Second, writeTimeout: 2 * time.Second}
	done := make(chan struct{})
	go func() {
		r.serveFrames(receiverConn, 7)
		close(done)
	}()
	if err := exporterupdate.WriteRequest(sender, exporterupdate.Request{Command: exporterupdate.CommandGetVersion}); err != nil {
		t.Fatal(err)
	}
	resp, err := exporterupdate.ReadResponse(sender)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != exporterupdate.StatusUnavailable {
		t.Fatalf("status %v, want unavailable", resp.Status)
	}
	_ = sender.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("unavailable update dispatch did not finish")
	}
}

func TestServeFramesKeepsMetricsPath(t *testing.T) {
	sender, receiverConn := socketpairConns(t)
	consumer := &recordingConsumer{}
	r := &GpuMetricsReceiver{log: zap.NewNop(), metricsConsumer: consumer, updateServer: &exporterupdate.Server{}}
	done := make(chan struct{})
	go func() {
		r.serveFrames(receiverConn, 7)
		close(done)
	}()
	m := gpumetrics.NewGpuMetrics()
	m.Source.InstanceID = "metrics-not-update"
	data, err := m.ToBytes()
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.SendData(data); err != nil {
		t.Fatal(err)
	}
	if err := sender.SendData(nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("metrics dispatch did not finish")
	}
	if consumer.count() != 1 || consumer.received[0].Source.InstanceID != "metrics-not-update" {
		t.Fatalf("metrics consumer got %+v", consumer.received)
	}
}

func TestRunRejectsIncompleteUpdateConfigBeforeListen(t *testing.T) {
	for _, config := range []GpuMetricsReceiverConfig{
		{ExporterDebPath: "/tmp/exporter.deb"},
		{ExporterVersion: "2026.11.24-1"},
	} {
		r := &GpuMetricsReceiver{log: zap.NewNop(), config: config}
		if err := r.Run(context.Background()); err == nil {
			t.Fatalf("Run accepted incomplete config %+v", config)
		}
	}
}

// updateTestDeb writes a distinct regular file so a swap test can tell the
// packages apart by announced version alone.
func updateTestDeb(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, bytes.Repeat([]byte(name), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// updateRequest runs one GetVersion request against serveFrames over a fresh
// socketpair and returns the response.
func updateRequest(t *testing.T, r *GpuMetricsReceiver, cid uint32) exporterupdate.Response {
	t.Helper()
	sender, receiverConn := socketpairConns(t)
	done := make(chan struct{})
	go func() {
		r.serveFrames(receiverConn, cid)
		close(done)
	}()
	if err := exporterupdate.WriteRequest(sender, exporterupdate.Request{Command: exporterupdate.CommandGetVersion}); err != nil {
		t.Fatal(err)
	}
	resp, err := exporterupdate.ReadResponse(sender)
	if err != nil {
		t.Fatal(err)
	}
	_ = sender.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("update dispatch did not finish")
	}
	return resp
}

func TestSetUpdatePackageSwapsServedPackage(t *testing.T) {
	r := &GpuMetricsReceiver{log: zap.NewNop(), readTimeout: 2 * time.Second, writeTimeout: 2 * time.Second}

	if resp := updateRequest(t, r, 7); resp.Status != exporterupdate.StatusUnavailable {
		t.Fatalf("before SetUpdatePackage: status %v, want unavailable", resp.Status)
	}
	if err := r.SetUpdatePackage(updateTestDeb(t, "one.deb"), "2026.12.08-1"); err != nil {
		t.Fatal(err)
	}
	resp := updateRequest(t, r, 7)
	if resp.Status != exporterupdate.StatusOK || !bytes.Contains(resp.Payload, []byte("2026.12.08-1")) {
		t.Fatalf("after first SetUpdatePackage: status=%v payload=%q", resp.Status, resp.Payload)
	}
	if err := r.SetUpdatePackage(updateTestDeb(t, "two.deb"), "2026.12.09-1"); err != nil {
		t.Fatal(err)
	}
	resp = updateRequest(t, r, 7)
	if resp.Status != exporterupdate.StatusOK || !bytes.Contains(resp.Payload, []byte("2026.12.09-1")) {
		t.Fatalf("after swap: status=%v payload=%q", resp.Status, resp.Payload)
	}
	if err := r.SetUpdatePackage("", ""); err != nil {
		t.Fatal(err)
	}
	if resp := updateRequest(t, r, 7); resp.Status != exporterupdate.StatusUnavailable {
		t.Fatalf("after disable: status %v, want unavailable", resp.Status)
	}
}

func TestSetUpdatePackageKeepsServingOnError(t *testing.T) {
	r := &GpuMetricsReceiver{log: zap.NewNop(), readTimeout: 2 * time.Second, writeTimeout: 2 * time.Second}
	if err := r.SetUpdatePackage(updateTestDeb(t, "one.deb"), "2026.12.08-1"); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][2]string{
		{"/no/such/exporter.deb", "2026.12.09-1"},
		{"", "2026.12.09-1"},
		{updateTestDeb(t, "two.deb"), ""},
	} {
		if err := r.SetUpdatePackage(args[0], args[1]); err == nil {
			t.Fatalf("SetUpdatePackage(%q, %q) accepted a broken configuration", args[0], args[1])
		}
		resp := updateRequest(t, r, 7)
		if resp.Status != exporterupdate.StatusOK || !bytes.Contains(resp.Payload, []byte("2026.12.08-1")) {
			t.Fatalf("after broken SetUpdatePackage(%q, %q): status=%v payload=%q",
				args[0], args[1], resp.Status, resp.Payload)
		}
	}
}

// A connection snapshots the update server from its first frame, so a swap
// mid-connection must not change what that connection serves; the next
// connection sees the new package. Run with -race: serveFrames reads
// updateServer concurrently with SetUpdatePackage writing it.
func TestUpdateConnectionKeepsSnapshotAcrossSwap(t *testing.T) {
	r := &GpuMetricsReceiver{log: zap.NewNop(), readTimeout: 2 * time.Second, writeTimeout: 2 * time.Second}
	if err := r.SetUpdatePackage(updateTestDeb(t, "one.deb"), "2026.12.08-1"); err != nil {
		t.Fatal(err)
	}

	sender, receiverConn := socketpairConns(t)
	done := make(chan struct{})
	go func() {
		r.serveFrames(receiverConn, 7)
		close(done)
	}()
	getVersion := func(want string) {
		t.Helper()
		if err := exporterupdate.WriteRequest(sender, exporterupdate.Request{Command: exporterupdate.CommandGetVersion}); err != nil {
			t.Fatal(err)
		}
		resp, err := exporterupdate.ReadResponse(sender)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Status != exporterupdate.StatusOK || !bytes.Contains(resp.Payload, []byte(want)) {
			t.Fatalf("in-flight connection: status=%v payload=%q, want version %q", resp.Status, resp.Payload, want)
		}
	}
	getVersion("2026.12.08-1")

	if err := r.SetUpdatePackage(updateTestDeb(t, "two.deb"), "2026.12.09-1"); err != nil {
		t.Fatal(err)
	}
	// Same connection: still the snapshot it started with.
	getVersion("2026.12.08-1")
	_ = sender.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("update dispatch did not finish")
	}

	// A new connection picks up the swap.
	resp := updateRequest(t, r, 7)
	if resp.Status != exporterupdate.StatusOK || !bytes.Contains(resp.Payload, []byte("2026.12.09-1")) {
		t.Fatalf("new connection: status=%v payload=%q", resp.Status, resp.Payload)
	}
}
