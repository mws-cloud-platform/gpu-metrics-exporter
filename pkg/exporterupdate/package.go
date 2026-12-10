package exporterupdate

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"

	"pault.ag/go/debian/deb"
)

// Package is an open snapshot of the exporter .deb served to guests. Replacing
// its path does not change the open file. ReadAt does not change shared file
// offset and is safe concurrently.
type Package struct {
	file     *os.File
	metadata Metadata
}

func OpenPackage(path string) (*Package, error) {
	if path == "" {
		return nil, fmt.Errorf("exporter package path is required")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open exporter package: %w", err)
	}
	closeOnError := func(err error) (*Package, error) {
		_ = f.Close()
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		return closeOnError(fmt.Errorf("stat exporter package: %w", err))
	}
	if !fi.Mode().IsRegular() {
		return closeOnError(fmt.Errorf("exporter package %s is not a regular file", path))
	}
	if fi.Size() <= 0 || fi.Size() > MaxPackageSize {
		return closeOnError(fmt.Errorf("invalid package size %d", fi.Size()))
	}
	archive, err := deb.Load(f, path)
	if err != nil {
		return closeOnError(fmt.Errorf("read exporter package: %w", err))
	}
	version := archive.Control.Version.String()
	if err := archive.Close(); err != nil {
		return closeOnError(fmt.Errorf("close exporter package control archive: %w", err))
	}
	meta := Metadata{Version: version, Size: fi.Size()}
	if err := validateMetadata(meta); err != nil {
		return closeOnError(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return closeOnError(fmt.Errorf("rewind exporter package: %w", err))
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return closeOnError(fmt.Errorf("hash exporter package: %w", err))
	}
	if n != meta.Size {
		return closeOnError(fmt.Errorf("exporter package changed while hashing: read %d bytes, initially %d", n, meta.Size))
	}
	copy(meta.SHA256[:], h.Sum(nil))
	return &Package{file: f, metadata: meta}, nil
}

func (p *Package) Metadata() Metadata {
	return p.metadata
}

func (p *Package) Close() error {
	return p.file.Close()
}
