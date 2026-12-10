package gpumetricsreceiver

import (
	"testing"
	"time"

	"go.mws.cloud/gpu-metrics-exporter/pkg/exporterupdate"
	"go.mws.cloud/gpu-metrics-exporter/pkg/gpumetrics"
	"go.uber.org/zap"
)

func connectionEventRecorder(events *[]ConnectionEvent, receivers *[]*GpuMetricsReceiver) GpuMetricsReceiverConfig {
	record := func(receiver *GpuMetricsReceiver, event ConnectionEvent) {
		*receivers = append(*receivers, receiver)
		*events = append(*events, event)
	}
	return GpuMetricsReceiverConfig{
		OnConnectionOpen:  record,
		OnConnectionData:  record,
		OnConnectionClose: record,
	}
}

func checkConnectionEventReceivers(t *testing.T, got []*GpuMetricsReceiver, want *GpuMetricsReceiver) {
	t.Helper()
	if len(got) == 0 {
		t.Fatal("callbacks received no receiver")
	}
	for _, receiver := range got {
		if receiver != want {
			t.Fatalf("callback receiver = %p, want %p", receiver, want)
		}
	}
}

func waitForConnectionEvents(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("connection did not close")
	}
}

func TestConnectionEventsMetrics(t *testing.T) {
	sender, receiverConn := socketpairConns(t)
	var events []ConnectionEvent
	var receivers []*GpuMetricsReceiver
	r := &GpuMetricsReceiver{
		log:             zap.NewNop(),
		metricsConsumer: &recordingConsumer{},
		config:          connectionEventRecorder(&events, &receivers),
	}
	done := make(chan struct{})
	go func() {
		r.serveFrames(receiverConn, 7)
		close(done)
	}()

	m := gpumetrics.NewGpuMetrics()
	m.Source.InstanceID = "connection-events"
	data, err := m.ToBytes()
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.SendData(data); err != nil {
		t.Fatal(err)
	}
	if err := sender.SendData(data); err != nil {
		t.Fatal(err)
	}
	if err := sender.SendData(nil); err != nil {
		t.Fatal(err)
	}
	waitForConnectionEvents(t, done)

	if len(events) != 4 {
		t.Fatalf("got %d events, want open/data/data/close: %+v", len(events), events)
	}
	if events[0] != (ConnectionEvent{CID: 7, Channel: ConnectionChannelUnknown}) {
		t.Fatalf("open event = %+v", events[0])
	}
	for i := 1; i <= 2; i++ {
		wantTotal := int64(i * len(data))
		if events[i] != (ConnectionEvent{CID: 7, Channel: ConnectionChannelMetrics, DataSize: len(data), TotalBytes: wantTotal}) {
			t.Fatalf("data event %d = %+v", i, events[i])
		}
	}
	if events[3] != (ConnectionEvent{CID: 7, Channel: ConnectionChannelMetrics, TotalBytes: int64(2 * len(data))}) {
		t.Fatalf("close event = %+v", events[3])
	}
	checkConnectionEventReceivers(t, receivers, r)
}

func TestConnectionEventsUpdate(t *testing.T) {
	sender, receiverConn := socketpairConns(t)
	var events []ConnectionEvent
	var receivers []*GpuMetricsReceiver
	r := &GpuMetricsReceiver{
		log:           zap.NewNop(),
		readTimeout:   2 * time.Second,
		writeTimeout:  2 * time.Second,
		updateCurrent: &updatePackageEntry{pkg: receiverTestPackage(t)},
		config:        connectionEventRecorder(&events, &receivers),
	}
	done := make(chan struct{})
	go func() {
		r.serveFrames(receiverConn, 7)
		close(done)
	}()

	for i := 0; i < 2; i++ {
		if err := exporterupdate.WriteRequest(sender, exporterupdate.Request{Command: exporterupdate.CommandGetVersion}); err != nil {
			t.Fatal(err)
		}
		resp, err := exporterupdate.ReadResponse(sender)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Status != exporterupdate.StatusOK {
			t.Fatalf("response status = %v", resp.Status)
		}
	}
	if err := sender.SendData(nil); err != nil {
		t.Fatal(err)
	}
	waitForConnectionEvents(t, done)

	if len(events) != 4 {
		t.Fatalf("got %d events, want open/data/data/close: %+v", len(events), events)
	}
	if events[0] != (ConnectionEvent{CID: 7, Channel: ConnectionChannelUnknown}) {
		t.Fatalf("open event = %+v", events[0])
	}
	size := events[1].DataSize
	if size == 0 || events[1].Channel != ConnectionChannelUpdate || events[1].TotalBytes != int64(size) {
		t.Fatalf("first update event = %+v", events[1])
	}
	if events[2] != (ConnectionEvent{CID: 7, Channel: ConnectionChannelUpdate, DataSize: size, TotalBytes: int64(2 * size)}) {
		t.Fatalf("second update event = %+v", events[2])
	}
	if events[3] != (ConnectionEvent{CID: 7, Channel: ConnectionChannelUpdate, TotalBytes: int64(2 * size)}) {
		t.Fatalf("close event = %+v", events[3])
	}
	checkConnectionEventReceivers(t, receivers, r)
}
