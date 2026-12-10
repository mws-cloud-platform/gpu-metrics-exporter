package updatemetrics

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"go.mws.cloud/gpu-metrics-exporter/pkg/gpumetrics"
)

func TestStoreAccumulates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "metrics.json")
	store := New(path)
	const goroutines = 8
	const updates = 10
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < updates; j++ {
				if err := store.Add(gpumetrics.UpdateInfo{
					VersionCheckAttempts: 1,
					LastHostVersion:      "2026.12.10-2",
				}); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	got, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if got.VersionCheckAttempts != goroutines*updates {
		t.Fatalf("attempts = %d, want %d", got.VersionCheckAttempts, goroutines*updates)
	}
	if got.LastHostVersion != "2026.12.10-2" {
		t.Fatalf("last host version = %q", got.LastHostVersion)
	}
	persisted, err := New(path).Read()
	if err != nil {
		t.Fatal(err)
	}
	if persisted != got {
		t.Fatalf("new snapshot reader got %+v, want %+v", persisted, got)
	}
}

func TestStoreReadEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.json")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(path).Read()
	if err != nil || got != (gpumetrics.UpdateInfo{}) {
		t.Fatalf("empty installer snapshot = %+v, %v", got, err)
	}
}

func TestStoreReadMalformed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.json")
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(path).Read(); err == nil {
		t.Fatal("malformed state was accepted")
	}
}
