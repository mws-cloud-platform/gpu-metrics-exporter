package gpumetricsexporter

import (
	"reflect"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"go.mws.cloud/gpu-metrics-exporter/pkg/gpumetrics"
	"go.uber.org/zap"
)

func pciInfoDevice(pciInfo nvml.PciInfo) *mock.Device {
	return &mock.Device{
		GetPciInfoFunc: func() (nvml.PciInfo, nvml.Return) { return pciInfo, nvml.SUCCESS },
		GetCurrPcieLinkGenerationFunc: func() (int, nvml.Return) {
			return 0, nvml.ERROR_NOT_SUPPORTED
		},
		GetCurrPcieLinkWidthFunc: func() (int, nvml.Return) {
			return 0, nvml.ERROR_NOT_SUPPORTED
		},
		GetGpuMaxPcieLinkGenerationFunc: func() (int, nvml.Return) {
			return 0, nvml.ERROR_NOT_SUPPORTED
		},
		GetMaxPcieLinkWidthFunc: func() (int, nvml.Return) {
			return 0, nvml.ERROR_NOT_SUPPORTED
		},
		GetPcieThroughputFunc: func(nvml.PcieUtilCounter) (uint32, nvml.Return) {
			return 0, nvml.ERROR_NOT_SUPPORTED
		},
	}
}

func TestCollectPCIInfoFunction(t *testing.T) {
	tests := []struct {
		name         string
		busID        string
		legacyBusID  string
		wantBusID    string
		wantFunction uint
	}{
		{name: "current bus ID", busID: "000000AB:CD:1E.7", wantBusID: "00ab:cd:1e.7", wantFunction: 7},
		{name: "legacy bus ID", legacyBusID: "000000AB:CD:1E.5", wantBusID: "00ab:cd:1e.5", wantFunction: 5},
		{name: "legacy fallback", busID: "invalid", legacyBusID: "000000AB:CD:1E.3", wantBusID: "00ab:cd:1e.3", wantFunction: 3},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pciInfo := nvml.PciInfo{Domain: 0xab, Bus: 0xcd, Device: 0x1e}
			copy(pciInfo.BusId[:], tc.busID)
			copy(pciInfo.BusIdLegacy[:], tc.legacyBusID)
			e := &GpuMetricsExporter{log: zap.NewNop()}
			var info gpumetrics.GPUInfo

			e.collectPCIInfo(pciInfoDevice(pciInfo), &info)

			want := gpumetrics.PCIInfo{
				BusID: tc.wantBusID, Domain: 0xab, Bus: 0xcd, Device: 0x1e, Function: tc.wantFunction,
			}
			if !reflect.DeepEqual(info.PCI, want) {
				t.Fatalf("PCI = %+v, want %+v", info.PCI, want)
			}
		})
	}
}

func TestCollectPCIInfoRejectsInvalidFunction(t *testing.T) {
	for _, busID := range []string{"", "000000AB:CD:1E", "000000AB:CD:1E.8", "000000AB:CD:1E.x"} {
		t.Run(busID, func(t *testing.T) {
			pciInfo := nvml.PciInfo{Domain: 0xab, Bus: 0xcd, Device: 0x1e}
			copy(pciInfo.BusId[:], busID)
			e := &GpuMetricsExporter{log: zap.NewNop()}
			var info gpumetrics.GPUInfo

			e.collectPCIInfo(pciInfoDevice(pciInfo), &info)

			if !reflect.DeepEqual(info.PCI, gpumetrics.PCIInfo{}) {
				t.Fatalf("PCI = %+v for invalid bus ID %q, want zero value", info.PCI, busID)
			}
		})
	}
}
