package gpumetricsexporter

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"go.mws.cloud/gpu-metrics-exporter/internal/updatemetrics"
	"go.mws.cloud/gpu-metrics-exporter/pkg/gpumetrics"
	"go.uber.org/zap"
)

// TestInitNVMLForTick covers the per-tick NVML lifecycle: init is attempted
// on every tick (a transient init failure must not pin the exporter to empty
// metrics permanently), and a successful tick is paired with a shutdown that
// releases open GPU device handles. Both are guarded on nvmlInitialized:
// shutdown after a failed init must be a no-op (the real nvml.Shutdown would
// be a cgo abort no recover() can contain), and a second init must not bump
// NVML's refcount past what the paired shutdown releases.
func TestInitNVMLForTick(t *testing.T) {
	newExporter := func() *GpuMetricsExporter {
		return NewGpuMetricsExporter(GpuMetricsExporterConfig{
			ServerPort: 9999,
			Log:        zap.NewNop(),
			TickPeriod: 60 * time.Second,
		})
	}

	t.Run("init failure retried on every tick, recovers on its own", func(t *testing.T) {
		e := newExporter()
		initErr := errors.New("transient init failure")
		inits, shutdowns := 0, 0
		e.initNVMLFn = func() error {
			inits++
			if inits < 3 {
				return initErr
			}
			return nil
		}
		e.shutdownNVMLFn = func() { shutdowns++ }

		// Tick 1 and 2: init fails, error recorded, nvmlInitialized false.
		// shutdownNVML no-ops on these ticks — which is what makes the
		// unconditional `defer e.shutdownNVML()` in queryMetrics safe.
		e.initNVMLForTick()
		if e.nvmlInitialized {
			t.Fatal("nvmlInitialized set despite init failure")
		}
		if want := "e.initNVML error: " + initErr.Error(); e.initNVMLError != want {
			t.Fatalf("initNVMLError = %q, want %q", e.initNVMLError, want)
		}
		e.shutdownNVML()
		e.initNVMLForTick()
		if e.nvmlInitialized {
			t.Fatal("nvmlInitialized set despite init failure")
		}
		e.shutdownNVML()

		// Tick 3: init succeeds, error cleared, shutdown pairs with it.
		e.initNVMLForTick()
		if !e.nvmlInitialized {
			t.Fatal("nvmlInitialized not set after init succeeded")
		}
		if e.initNVMLError != "" {
			t.Fatalf("initNVMLError = %q after recovery, want empty", e.initNVMLError)
		}
		e.shutdownNVML()
		if e.nvmlInitialized {
			t.Fatal("nvmlInitialized still set after shutdown")
		}
		if inits != 3 {
			t.Fatalf("init called %d times, want 3", inits)
		}
		if shutdowns != 1 {
			t.Fatalf("shutdown called %d times, want 1 (only after successful init)", shutdowns)
		}
	})

	t.Run("second init while initialized is a no-op", func(t *testing.T) {
		// A second Init would bump NVML's refcount, and the single paired
		// Shutdown would leave the library open past the tick — losing the
		// dlclose-per-tick property.
		e := newExporter()
		inits, shutdowns := 0, 0
		e.initNVMLFn = func() error { inits++; return nil }
		e.shutdownNVMLFn = func() { shutdowns++ }

		e.initNVMLForTick()
		e.initNVMLForTick()
		if inits != 1 {
			t.Fatalf("init called %d times, want 1", inits)
		}
		e.shutdownNVML()
		if shutdowns != 1 {
			t.Fatalf("shutdown called %d times, want 1", shutdowns)
		}
	})
}

// TestVersionMismatchRestartsOnlyWhenThatHelps pins the decision on a
// driver/library version mismatch: exit for a restart when a new process would
// load another libnvidia-ml, and otherwise carry on. The second is a driver
// upgrade with the reboot still pending, where the exporter used to exit on
// every first tick and ship nothing at all until the reboot.
func TestVersionMismatchRestartsOnlyWhenThatHelps(t *testing.T) {
	newExporter := func(p *fakeProcess) (*GpuMetricsExporter, *[]string) {
		var exits []string
		e := NewGpuMetricsExporter(GpuMetricsExporterConfig{
			Log:            zap.NewNop(),
			TickPeriod:     time.Hour,
			InstanceIDPath: filepath.Join(p.root, "instance-id"),
		})
		e.nvmlLib = p.inspector()
		e.onVersionMismatch = func(_ nvml.Return, staleLibrary string) { exits = append(exits, staleLibrary) }
		return e, &exits
	}

	t.Run("reboot pending: no restart, the payload ships", func(t *testing.T) {
		p := newFakeProcess(t)
		p.linkSoname(p.nvml)
		e, exits := newExporter(p)
		e.initNVMLFn = func() error { return e.versionMismatch(nvml.ERROR_LIB_RM_VERSION_MISMATCH) }
		e.nvidiaDriverVersionPath = filepath.Join(p.root, "version")
		p.write(e.nvidiaDriverVersionPath, "NVRM version: NVIDIA UNIX x86_64 Kernel Module  550.40.07  Tue Jan  9 10:00:00 UTC 2024\n", 0o644)

		m, err := e.queryMetrics()
		if err != nil {
			t.Fatalf("queryMetrics: %v", err)
		}
		if len(*exits) != 0 {
			t.Fatalf("exited for a restart (%q) that would load the same library", *exits)
		}
		if !strings.Contains(m.ExporterInfo.InitNVMLError, "ERROR_LIB_RM_VERSION_MISMATCH") ||
			!strings.Contains(m.ExporterInfo.InitNVMLError, "not restarting") {
			t.Errorf("init_nvml_error = %q, want the mismatch and that the exporter stays up", m.ExporterInfo.InitNVMLError)
		}
		// Both versions reach the host: the module's, and the library's.
		if m.NvidiaDriverVersion != "550.40.07" || m.NVMLLibrary.Path != p.nvml {
			t.Errorf("nvidia_driver_version %q, nvml_library.path %q", m.NvidiaDriverVersion, m.NVMLLibrary.Path)
		}
	})

	t.Run("library replaced on disk: restart", func(t *testing.T) {
		p := newFakeProcess(t)
		p.linkSoname(p.nvml)
		p.remapNVML(p.nvml + deletedSuffix)
		e, exits := newExporter(p)

		if err := e.versionMismatch(nvml.ERROR_LIB_RM_VERSION_MISMATCH); err == nil {
			t.Error("no error for the tick")
		}
		if len(*exits) != 1 || !strings.Contains((*exits)[0], p.nvml) {
			t.Errorf("exits = %q, want one naming the replaced library", *exits)
		}
	})

	t.Run("nothing to inspect: restart, as before", func(t *testing.T) {
		p := newFakeProcess(t)
		e, exits := newExporter(p)
		e.nvmlLib = nil

		_ = e.versionMismatch(nvml.ERROR_LIB_RM_VERSION_MISMATCH)
		if len(*exits) != 1 {
			t.Errorf("exited %d times, want 1", len(*exits))
		}
	})
}

// TestSendMetricsLastErrorClearsOnSuccess covers the error-message lifecycle
// of the send path: a failure records the message, a confirmed delivery
// clears it, and the counter stays cumulative throughout. Without the clear,
// a message from before a receiver restart rode on every payload forever —
// the field read as an ongoing problem while sends were succeeding.
func TestSendMetricsLastErrorClearsOnSuccess(t *testing.T) {
	e := newXIDTestExporter()

	// Failure path: counter bumps, message recorded.
	e.recordSendMetricsError("client.NewClientConnection error: connection reset by peer")
	if e.sendMetricsErrorCount != 1 {
		t.Fatalf("sendMetricsErrorCount = %d, want 1", e.sendMetricsErrorCount)
	}
	if e.sendMetricsLastError == "" {
		t.Fatal("sendMetricsLastError empty after a recorded failure")
	}

	// Success path (the clear sendMetrics performs after a confirmed
	// delivery): message cleared, counter untouched.
	e.lastMetricsMu.Lock()
	e.clearSendMetricsLastError()
	e.lastMetricsMu.Unlock()
	if e.sendMetricsLastError != "" {
		t.Fatalf("sendMetricsLastError = %q after successful send, want empty", e.sendMetricsLastError)
	}
	if e.sendMetricsErrorCount != 1 {
		t.Fatalf("sendMetricsErrorCount = %d after successful send, want 1 (cumulative)", e.sendMetricsErrorCount)
	}

	// A later failure records again.
	e.recordSendMetricsError("c.SendData error: frame too large")
	if e.sendMetricsErrorCount != 2 {
		t.Fatalf("sendMetricsErrorCount = %d, want 2", e.sendMetricsErrorCount)
	}
	if e.sendMetricsLastError != "c.SendData error: frame too large" {
		t.Fatalf("sendMetricsLastError = %q, want the new failure message", e.sendMetricsLastError)
	}
}

// TestRemoveStrings covers the helper that drains the XID buffer on a
// successful send: only the lines a payload actually carried are retired, the
// rest stay pending for the next tick, and order is preserved.
func TestRemoveStrings(t *testing.T) {
	tests := []struct {
		name string
		dst  []string
		drop []string
		want []string
	}{
		{
			name: "drains delivered subset, keeps pending",
			dst:  []string{"Xid 79 on GPU 0", "SXid 13", "Xid 119"},
			drop: []string{"Xid 79 on GPU 0", "SXid 13"},
			want: []string{"Xid 119"},
		},
		{name: "drop nothing", dst: []string{"a", "b"}, drop: nil, want: []string{"a", "b"}},
		{name: "drop everything", dst: []string{"a", "b"}, drop: []string{"a", "b"}, want: []string{}},
		{name: "drop not present", dst: []string{"a"}, drop: []string{"z"}, want: []string{"a"}},
		{name: "empty dst", dst: nil, drop: []string{"a"}, want: nil},
		{name: "duplicate in dst preserved once removed", dst: []string{"a", "a", "b"}, drop: []string{"a"}, want: []string{"b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := removeStrings(tc.dst, tc.drop)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("removeStrings(%v, %v) = %v, want %v", tc.dst, tc.drop, got, tc.want)
			}
		})
	}
}

func TestGetValueDelta(t *testing.T) {
	tests := []struct {
		name   string
		newVal uint64
		oldVal uint64
		want   int64
	}{
		{name: "increase", newVal: 10, oldVal: 4, want: 6},
		{name: "equal", newVal: 7, oldVal: 7, want: 0},
		{name: "decrease resets to zero", newVal: 3, oldVal: 9, want: 0}, // counter reset/reboot
		{name: "both zero", newVal: 0, oldVal: 0, want: 0},
		{name: "from zero", newVal: 5, oldVal: 0, want: 5},
		{name: "to zero from value", newVal: 0, oldVal: 5, want: 0},
		{name: "max uint64 increase", newVal: ^uint64(0), oldVal: ^uint64(0) - 1, want: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := getValueDelta(tc.newVal, tc.oldVal)
			if got != tc.want {
				t.Fatalf("getValueDelta(%d, %d) = %d, want %d", tc.newVal, tc.oldVal, got, tc.want)
			}
		})
	}
}

func TestGetComputeModeString(t *testing.T) {
	tests := []struct {
		mode nvml.ComputeMode
		want string
	}{
		{nvml.COMPUTEMODE_DEFAULT, "Default"},
		{nvml.COMPUTEMODE_EXCLUSIVE_THREAD, "Exclusive Thread"},
		{nvml.COMPUTEMODE_PROHIBITED, "Prohibited"},
		{nvml.COMPUTEMODE_EXCLUSIVE_PROCESS, "Exclusive Process"},
		{nvml.ComputeMode(99999), "Unknown (99999)"}, // unknown -> formatted
	}
	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			if got := getComputeModeString(tc.mode); got != tc.want {
				t.Fatalf("getComputeModeString(%v) = %q, want %q", tc.mode, got, tc.want)
			}
		})
	}
}

func TestParseThrottleReasons(t *testing.T) {
	tests := []struct {
		name   string
		reason uint64
		want   string
	}{
		{"none", 0, "None"},
		{"gpu idle", nvml.ClocksThrottleReasonGpuIdle, "GPU Idle"},
		{"apps clocks", nvml.ClocksThrottleReasonApplicationsClocksSetting, "Applications Clocks Setting"},
		{"sw power cap", nvml.ClocksThrottleReasonSwPowerCap, "SW Power Cap"},
		{"hw slowdown", nvml.ClocksThrottleReasonHwSlowdown, "HW Slowdown"},
		{"sync boost", nvml.ClocksThrottleReasonSyncBoost, "Sync Boost"},
		{"sw thermal", nvml.ClocksThrottleReasonSwThermalSlowdown, "SW Thermal Slowdown"},
		{"hw thermal", nvml.ClocksThrottleReasonHwThermalSlowdown, "HW Thermal Slowdown"},
		{"hw power brake", nvml.ClocksThrottleReasonHwPowerBrakeSlowdown, "HW Power Brake Slowdown"},
		{"display clock", nvml.ClocksThrottleReasonDisplayClockSetting, "Display Clock Setting"},
		{
			"combination preserves fixed order",
			nvml.ClocksThrottleReasonSwPowerCap | nvml.ClocksThrottleReasonGpuIdle,
			"GPU Idle, SW Power Cap",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseThrottleReasons(tc.reason); got != tc.want {
				t.Fatalf("parseThrottleReasons(%d) = %q, want %q", tc.reason, got, tc.want)
			}
		})
	}
}

func TestParseEventReasons(t *testing.T) {
	tests := []struct {
		name   string
		events uint64
		want   string
	}{
		{"none", 0, "None"},
		{"gpu idle", nvml.ClocksEventReasonGpuIdle, "GPU Idle"},
		{"apps clocks", nvml.ClocksEventReasonApplicationsClocksSetting, "Applications Clocks Setting"},
		{"sw power cap", nvml.ClocksEventReasonSwPowerCap, "SW Power Cap"},
		{"sync boost", nvml.ClocksEventReasonSyncBoost, "Sync Boost"},
		{"sw thermal", nvml.ClocksEventReasonSwThermalSlowdown, "SW Thermal Slowdown"},
		{"display clock", nvml.ClocksEventReasonDisplayClockSetting, "Display Clock Setting"},
		{
			"combination",
			nvml.ClocksEventReasonSwPowerCap | nvml.ClocksEventReasonGpuIdle,
			"GPU Idle, SW Power Cap",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseEventReasons(tc.events); got != tc.want {
				t.Fatalf("parseEventReasons(%d) = %q, want %q", tc.events, got, tc.want)
			}
		})
	}
}

func TestQueryMetricsReportsUptimeAndUpdateInfo(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "update-metrics.json")
	store := updatemetrics.New(path)
	if err := store.Add(gpumetrics.UpdateInfo{
		VersionCheckAttempts: 7,
		UpdateAttempts:       5,
		LastHostVersion:      "2026.12.10-2",
		LastUpdateVersion:    "2026.12.10-1",
	}); err != nil {
		t.Fatal(err)
	}
	e := NewGpuMetricsExporter(GpuMetricsExporterConfig{
		Log:               zap.NewNop(),
		TickPeriod:        time.Hour,
		InstanceIDPath:    filepath.Join(dir, "instance-id"),
		UpdateMetricsPath: path,
	})
	e.initNVMLFn = func() error { return errors.New("no NVML here") }
	e.startTime = time.Now().UTC().Add(-125 * time.Second).Unix()
	m, err := e.queryMetrics()
	if err != nil {
		t.Fatal(err)
	}
	if m.ExporterInfo.UptimeSeconds < 120 || m.ExporterInfo.UptimeSeconds > 130 {
		t.Fatalf("uptime = %d, want about 125", m.ExporterInfo.UptimeSeconds)
	}
	if m.UpdateInfo.VersionCheckAttempts != 7 || m.UpdateInfo.UpdateAttempts != 5 ||
		m.UpdateInfo.LastHostVersion != "2026.12.10-2" || m.UpdateInfo.LastUpdateVersion != "2026.12.10-1" {
		t.Fatalf("update_info = %+v", m.UpdateInfo)
	}
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err = e.queryMetrics()
	if err != nil {
		t.Fatal(err)
	}
	if m.UpdateInfo.ReadError == "" {
		t.Fatal("update state read error is not reported")
	}
}
