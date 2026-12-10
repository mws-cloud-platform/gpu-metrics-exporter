package testutil

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"testing"
)

// Deb builds a Debian binary package with payload stored in data.tar.
func Deb(t testing.TB, packageName, version, architecture string, payload []byte) []byte {
	t.Helper()
	control := []byte(fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: Test <test@example.com>\nDescription: test package\n", packageName, version, architecture))
	controlTar := tarArchive(t, "control", control, true)
	dataTar := tarArchive(t, "payload", payload, false)

	var out bytes.Buffer
	writeMember := func(name string, data []byte) {
		t.Helper()
		if len(name) > 16 {
			t.Fatalf("ar member name %q is too long", name)
		}
		header := fmt.Sprintf("%-16s%-12d%-6d%-6d%-8s%-10d`\n", name, 0, 0, 0, "100644", len(data))
		if _, err := out.WriteString(header); err != nil {
			t.Fatal(err)
		}
		if _, err := out.Write(data); err != nil {
			t.Fatal(err)
		}
		if len(data)%2 != 0 {
			if err := out.WriteByte('\n'); err != nil {
				t.Fatal(err)
			}
		}
	}
	out.WriteString("!<arch>\n")
	writeMember("debian-binary", []byte("2.0\n"))
	writeMember("control.tar.gz", controlTar)
	writeMember("data.tar", dataTar)
	return out.Bytes()
}

func tarArchive(t testing.TB, name string, data []byte, compressed bool) []byte {
	t.Helper()
	var out bytes.Buffer
	var writer io.Writer = &out
	var gz *gzip.Writer
	if compressed {
		gz = gzip.NewWriter(&out)
		writer = gz
	}
	tw := tar.NewWriter(writer)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if gz != nil {
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out.Bytes()
}
