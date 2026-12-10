package updatemetrics

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.mws.cloud/gpu-metrics-exporter/pkg/gpumetrics"
	"golang.org/x/sys/unix"
)

const DefaultPath = "/var/lib/gpu-metrics-exporter/update-metrics.json"

type Store struct {
	path string
}

func New(path string) Store {
	return Store{path: path}
}

func Merge(metrics *gpumetrics.UpdateInfo, delta gpumetrics.UpdateInfo) {
	metrics.VersionCheckAttempts += delta.VersionCheckAttempts
	metrics.VersionCheckErrors += delta.VersionCheckErrors
	metrics.UpdateAttempts += delta.UpdateAttempts
	metrics.UpdateErrors += delta.UpdateErrors
	metrics.DownloadAttempts += delta.DownloadAttempts
	metrics.DownloadErrors += delta.DownloadErrors
	metrics.InstallAttempts += delta.InstallAttempts
	metrics.InstallErrors += delta.InstallErrors
	if delta.LastAttemptTime != 0 {
		metrics.LastAttemptTime = delta.LastAttemptTime
	}
	if delta.LastUpdateTime != 0 {
		metrics.LastUpdateTime = delta.LastUpdateTime
	}
	if delta.LastHostVersion != "" {
		metrics.LastHostVersion = delta.LastHostVersion
	}
	if delta.LastUpdateVersion != "" {
		metrics.LastUpdateVersion = delta.LastUpdateVersion
	}
	metrics.LastError = delta.LastError
}

func (s Store) Read() (gpumetrics.UpdateInfo, error) {
	return read(s.path)
}

func (s Store) Add(delta gpumetrics.UpdateInfo) error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(int(lock.Fd()), unix.LOCK_UN) }()

	metrics, err := read(s.path)
	if err != nil {
		return err
	}
	Merge(&metrics, delta)
	data, err := json.Marshal(metrics)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".update-metrics-")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("replace update metrics: %w", err)
	}
	return nil
}

func read(path string) (gpumetrics.UpdateInfo, error) {
	var metrics gpumetrics.UpdateInfo
	if path == "" {
		return metrics, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return metrics, nil
	}
	if err != nil {
		return metrics, err
	}
	if len(data) == 0 {
		return metrics, nil
	}
	if err := json.Unmarshal(data, &metrics); err != nil {
		return metrics, fmt.Errorf("decode %s: %w", path, err)
	}
	return metrics, nil
}
