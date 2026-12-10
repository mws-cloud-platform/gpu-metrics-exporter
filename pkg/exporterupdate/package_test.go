package exporterupdate

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mws.cloud/gpu-metrics-exporter/internal/testutil"
)

func TestOpenPackageValidation(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.deb")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large.deb")
	if err := os.WriteFile(large, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(large, MaxPackageSize+1); err != nil {
		t.Fatal(err)
	}
	invalid := filepath.Join(dir, "invalid.deb")
	if err := os.WriteFile(invalid, []byte("deb"), 0o600); err != nil {
		t.Fatal(err)
	}
	longVersion := filepath.Join(dir, "long-version.deb")
	if err := os.WriteFile(longVersion, testutil.Deb(t, "gpu-metrics-exporter", "1"+strings.Repeat("a", MaxVersionSize), "amd64", nil), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		path string
	}{
		{"no path", ""},
		{"long version", longVersion},
		{"directory", dir},
		{"empty", empty},
		{"invalid deb", invalid},
		{"too large", large},
		{"missing", filepath.Join(dir, "missing")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := OpenPackage(tc.path); err == nil {
				t.Fatal("OpenPackage accepted invalid input")
			}
		})
	}
}

func TestOpenPackageReadsVersionAndKeepsSnapshotAcrossPathReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "exporter.deb")
	oldPackage := testutil.Deb(t, "gpu-metrics-exporter", "2026.11.24-1", "amd64", []byte("old package"))
	if err := os.WriteFile(path, oldPackage, 0o600); err != nil {
		t.Fatal(err)
	}
	pkg, err := OpenPackage(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pkg.Close() }()
	if got := pkg.Metadata().Version; got != "2026.11.24-1" {
		t.Fatalf("package version %q, want 2026.11.24-1", got)
	}
	replacement := filepath.Join(dir, "replacement.deb")
	newPackage := testutil.Deb(t, "gpu-metrics-exporter", "2026.11.24-2", "amd64", []byte("new package"))
	if err := os.WriteFile(replacement, newPackage, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, pkg.Metadata().Size)
	if _, err := pkg.file.ReadAt(got, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, oldPackage) {
		t.Fatal("open snapshot changed after path replacement")
	}
}

func TestClientReportsUnavailableHost(t *testing.T) {
	c := testClient(t, &Server{})
	_, err := c.GetMetadata(t.Context())
	var remote *RemoteError
	if !errors.As(err, &remote) || remote.Status != StatusUnavailable {
		t.Fatalf("GetMetadata error %v, want unavailable RemoteError", err)
	}
}
