package exporterupdate

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func TestWireHeaderSizes(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  int
		want int
	}{
		{"request", binary.Size(requestHeader{}), requestHeaderSize},
		{"response", binary.Size(responseHeader{}), responseHeaderSize},
		{"metadata", binary.Size(metadataHeader{}), metadataHeaderSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Fatalf("binary.Size = %d, want %d", tc.got, tc.want)
			}
		})
	}
}

func TestWireFormatCompatibility(t *testing.T) {
	sender, receiver := updateSocketpair(t)
	defer func() { _ = sender.Close() }()
	defer func() { _ = receiver.Close() }()

	req := Request{Command: CommandRead, Offset: 0x0102030405060708, Length: 0x11121314}
	if err := WriteRequest(sender, req); err != nil {
		t.Fatal(err)
	}
	gotRequest, err := receiver.RecvData()
	if err != nil {
		t.Fatal(err)
	}
	wantRequest := wireBytes(t,
		"474d4555"+"0001"+"0002"+
			"0102030405060708"+"11121314"+"00000000",
	)
	if !bytes.Equal(gotRequest, wantRequest) {
		t.Fatalf("request bytes = %x, want %x", gotRequest, wantRequest)
	}

	resp := Response{
		Command: CommandRead,
		Status:  StatusOK,
		Offset:  0x0102030405060708,
		EOF:     true,
		Payload: []byte{0xaa, 0xbb, 0xcc},
	}
	if err := WriteResponse(sender, resp); err != nil {
		t.Fatal(err)
	}
	gotResponse, err := receiver.RecvData()
	if err != nil {
		t.Fatal(err)
	}
	wantResponse := wireBytes(t,
		"474d4552"+"0001"+"0000"+"0002"+"0001"+
			"0102030405060708"+"00000003"+"00000000"+"aabbcc",
	)
	if !bytes.Equal(gotResponse, wantResponse) {
		t.Fatalf("response bytes = %x, want %x", gotResponse, wantResponse)
	}

	meta := Metadata{Size: 0x01020304, Version: "v1"}
	for i := range meta.SHA256 {
		meta.SHA256[i] = byte(i)
	}
	gotMetadata, err := encodeMetadata(meta)
	if err != nil {
		t.Fatal(err)
	}
	wantMetadata := []byte{0, 0, 0, 0, 1, 2, 3, 4}
	for i := 0; i < 32; i++ {
		wantMetadata = append(wantMetadata, byte(i))
	}
	wantMetadata = append(wantMetadata, 0, 2, 0, 0, 'v', '1')
	if !bytes.Equal(gotMetadata, wantMetadata) {
		t.Fatalf("metadata bytes = %x, want %x", gotMetadata, wantMetadata)
	}
}

func wireBytes(t *testing.T, value string) []byte {
	t.Helper()
	data, err := hex.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
