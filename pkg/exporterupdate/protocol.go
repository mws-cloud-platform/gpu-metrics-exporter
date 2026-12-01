package exporterupdate

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"go.mws.cloud/gpu-metrics-exporter/pkg/vsock/common"
)

const (
	protocolVersion = uint16(1)
	requestMagic    = uint32(0x474d4555) // GMEU
	responseMagic   = uint32(0x474d4552) // GMER

	requestHeaderSize  = 24
	responseHeaderSize = 28
	metadataHeaderSize = 44
	maxResponsePayload = 64*1024 - responseHeaderSize

	// MaxChunkSize leaves ample room for the response header inside the common
	// 64 KiB vsock frame while keeping package downloads reasonably efficient.
	MaxChunkSize = 60 * 1024
	// MaxPackageSize is far above the exporter package's normal size of a few MiB.
	MaxPackageSize = int64(64 << 20)
	MaxVersionSize = 256
	maxErrorSize   = 4 * 1024

	responseFlagEOF = uint16(1)
)

// Command identifies one exporter update request.
type Command uint16

const (
	CommandGetVersion Command = 1
	CommandRead       Command = 2
)

// Status is the result of an update request.
type Status uint16

const (
	StatusOK Status = iota
	StatusBadRequest
	StatusUnavailable
	StatusInternal
)

type requestHeader struct {
	Magic    uint32
	Version  uint16
	Command  Command
	Offset   uint64
	Length   uint32
	Reserved uint32
}

type responseHeader struct {
	Magic    uint32
	Version  uint16
	Status   Status
	Command  Command
	Flags    uint16
	Offset   uint64
	Length   uint32
	Reserved uint32
}

type metadataHeader struct {
	Size        uint64
	SHA256      [32]byte
	VersionSize uint16
	Reserved    uint16
}

// Request asks for the served package metadata or a byte range. Length is a
// maximum for Read: the server clamps it to MaxChunkSize and the remaining file.
type Request struct {
	Command Command
	Offset  uint64
	Length  uint32
}

// Response carries either metadata, raw package bytes, or a bounded error.
type Response struct {
	Command Command
	Status  Status
	Offset  uint64
	EOF     bool
	Payload []byte
}

// Metadata describes one immutable package snapshot.
type Metadata struct {
	Version string
	Size    int64
	SHA256  [32]byte
}

// RemoteError is an error response returned by the host.
type RemoteError struct {
	Status  Status
	Message string
}

func (e *RemoteError) Error() string {
	return fmt.Sprintf("host update error (status %d): %s", e.Status, e.Message)
}

// IsRequestFrame distinguishes an update connection from a gzip-compressed
// metrics payload without changing the existing metrics wire format.
func IsRequestFrame(data []byte) bool {
	return len(data) >= 4 && binary.BigEndian.Uint32(data[:4]) == requestMagic
}

func WriteRequest(conn *common.VsockConn, req Request) error {
	var buf bytes.Buffer
	if err := binary.Write(&buf, binary.BigEndian, requestHeader{
		Magic:   requestMagic,
		Version: protocolVersion,
		Command: req.Command,
		Offset:  req.Offset,
		Length:  req.Length,
	}); err != nil {
		return fmt.Errorf("encode update request: %w", err)
	}
	return conn.SendData(buf.Bytes())
}

func ParseRequest(data []byte) (Request, error) {
	if len(data) != requestHeaderSize {
		return Request{}, fmt.Errorf("update request is %d bytes, want %d", len(data), requestHeaderSize)
	}
	var hdr requestHeader
	if err := binary.Read(bytes.NewReader(data), binary.BigEndian, &hdr); err != nil {
		return Request{}, fmt.Errorf("decode update request: %w", err)
	}
	if hdr.Magic != requestMagic {
		return Request{}, fmt.Errorf("invalid update request magic")
	}
	if hdr.Version != protocolVersion {
		return Request{}, fmt.Errorf("unsupported update protocol version %d", hdr.Version)
	}
	if hdr.Reserved != 0 {
		return Request{}, fmt.Errorf("update request reserved field is not zero")
	}
	req := Request{Command: hdr.Command, Offset: hdr.Offset, Length: hdr.Length}
	switch req.Command {
	case CommandGetVersion:
		if req.Offset != 0 || req.Length != 0 {
			return Request{}, fmt.Errorf("get-version request has a range")
		}
	case CommandRead:
		if req.Length == 0 {
			return Request{}, fmt.Errorf("read request has zero length")
		}
	default:
		return Request{}, fmt.Errorf("unknown update command %d", req.Command)
	}
	return req, nil
}

func WriteResponse(conn *common.VsockConn, resp Response) error {
	if len(resp.Payload) > maxResponsePayload {
		return fmt.Errorf("update response payload is too large: %d", len(resp.Payload))
	}
	if resp.Status != StatusOK && len(resp.Payload) > maxErrorSize {
		return fmt.Errorf("update error response is too large: %d", len(resp.Payload))
	}
	var flags uint16
	if resp.EOF {
		flags = responseFlagEOF
	}
	var buf bytes.Buffer
	buf.Grow(responseHeaderSize + len(resp.Payload))
	if err := binary.Write(&buf, binary.BigEndian, responseHeader{
		Magic:   responseMagic,
		Version: protocolVersion,
		Status:  resp.Status,
		Command: resp.Command,
		Flags:   flags,
		Offset:  resp.Offset,
		Length:  uint32(len(resp.Payload)),
	}); err != nil {
		return fmt.Errorf("encode update response: %w", err)
	}
	_, _ = buf.Write(resp.Payload)
	return conn.SendData(buf.Bytes())
}

func ReadResponse(conn *common.VsockConn) (Response, error) {
	data, err := conn.RecvData()
	if err != nil {
		return Response{}, fmt.Errorf("read update response: %w", err)
	}
	if len(data) < responseHeaderSize {
		return Response{}, fmt.Errorf("update response is %d bytes, shorter than its header", len(data))
	}
	var hdr responseHeader
	if err := binary.Read(bytes.NewReader(data), binary.BigEndian, &hdr); err != nil {
		return Response{}, fmt.Errorf("decode update response: %w", err)
	}
	if hdr.Magic != responseMagic {
		return Response{}, fmt.Errorf("invalid update response magic")
	}
	if hdr.Version != protocolVersion {
		return Response{}, fmt.Errorf("unsupported update response protocol %d", hdr.Version)
	}
	if hdr.Flags&^responseFlagEOF != 0 {
		return Response{}, fmt.Errorf("update response has unknown flags %#x", hdr.Flags)
	}
	if hdr.Reserved != 0 {
		return Response{}, fmt.Errorf("update response reserved field is not zero")
	}
	length := int(hdr.Length)
	if length > maxResponsePayload || len(data) != responseHeaderSize+length {
		return Response{}, fmt.Errorf("update response length %d does not match frame size %d", length, len(data))
	}
	resp := Response{
		Status:  hdr.Status,
		Command: hdr.Command,
		EOF:     hdr.Flags&responseFlagEOF != 0,
		Offset:  hdr.Offset,
		Payload: data[responseHeaderSize:],
	}
	switch resp.Status {
	case StatusOK, StatusBadRequest, StatusUnavailable, StatusInternal:
	default:
		return Response{}, fmt.Errorf("unknown update response status %d", resp.Status)
	}
	if resp.Status != StatusOK && len(resp.Payload) > maxErrorSize {
		return Response{}, fmt.Errorf("update error response is too large: %d", len(resp.Payload))
	}
	return resp, nil
}

func encodeMetadata(meta Metadata) ([]byte, error) {
	if err := validateMetadata(meta); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Grow(metadataHeaderSize + len(meta.Version))
	if err := binary.Write(&buf, binary.BigEndian, metadataHeader{
		Size:        uint64(meta.Size),
		SHA256:      meta.SHA256,
		VersionSize: uint16(len(meta.Version)),
	}); err != nil {
		return nil, fmt.Errorf("encode update metadata: %w", err)
	}
	_, _ = buf.WriteString(meta.Version)
	return buf.Bytes(), nil
}

func decodeMetadata(data []byte) (Metadata, error) {
	if len(data) < metadataHeaderSize {
		return Metadata{}, fmt.Errorf("metadata response is too short: %d", len(data))
	}
	var hdr metadataHeader
	if err := binary.Read(bytes.NewReader(data), binary.BigEndian, &hdr); err != nil {
		return Metadata{}, fmt.Errorf("decode update metadata: %w", err)
	}
	if hdr.Reserved != 0 {
		return Metadata{}, fmt.Errorf("metadata reserved field is not zero")
	}
	versionSize := int(hdr.VersionSize)
	if versionSize == 0 || versionSize > MaxVersionSize || len(data) != metadataHeaderSize+versionSize {
		return Metadata{}, fmt.Errorf("invalid metadata version length %d for payload %d", versionSize, len(data))
	}
	if hdr.Size > uint64(MaxPackageSize) {
		return Metadata{}, fmt.Errorf("package size %d exceeds %d", hdr.Size, MaxPackageSize)
	}
	meta := Metadata{Version: string(data[metadataHeaderSize:]), Size: int64(hdr.Size), SHA256: hdr.SHA256}
	if err := validateMetadata(meta); err != nil {
		return Metadata{}, err
	}
	return meta, nil
}

func validateMetadata(meta Metadata) error {
	if meta.Version == "" || len(meta.Version) > MaxVersionSize {
		return fmt.Errorf("invalid package version length %d", len(meta.Version))
	}
	if meta.Size <= 0 || meta.Size > MaxPackageSize {
		return fmt.Errorf("invalid package size %d", meta.Size)
	}
	return nil
}
