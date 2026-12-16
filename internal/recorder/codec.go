package recorder

import (
	"bufio"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"io"
	"math"
)

// Codec names are stored next to every archive blob so the encoding can change
// later without touching what is already written.
const (
	// CodecSamples: per hour and metric, the sample rows as zigzag-varint
	// timestamp deltas and the float64 bits XOR the previous value's (8 bytes,
	// big endian), deflated.
	CodecSamples = "xor-flate-v1"
	// CodecRaw: per hour and block name, varint timestamp deltas and
	// length-prefixed blobs, deflated.
	CodecRaw = "raw-flate-v1"
)

const (
	hourMs = int64(3600_000)
	// maxDecoded bounds what a damaged blob can make the decoder allocate.
	maxDecoded = 1 << 24
	// maxHourRows is the most rows one hour blob may claim: 1 Hz, with a
	// thousandfold margin for a faster future source.
	maxHourRows = 3600 * 1000
)

// Sample is one stored value.
type Sample struct {
	TS    int64 // unix ms
	Value float64
}

// RawSample is one stored raw block.
type RawSample struct {
	TS   int64 // unix ms
	Data []byte
}

func deflate(raw []byte) ([]byte, error) {
	var out bytes.Buffer
	w, err := flate.NewWriter(&out, flate.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(raw); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// EncodeSamples encodes rows (ascending by TS) that belong to the hour
// starting at hourStartMs. Non-finite values are refused: the recorder never
// stores them, so one here means a bug, not data.
func EncodeSamples(hourStartMs int64, rows []Sample) ([]byte, error) {
	var raw []byte
	raw = binary.AppendUvarint(raw, uint64(len(rows)))
	prevTS, prevBits := hourStartMs, uint64(0)
	for _, r := range rows {
		if math.IsNaN(r.Value) || math.IsInf(r.Value, 0) {
			return nil, fmt.Errorf("sample at %d: value %v is not finite", r.TS, r.Value)
		}
		raw = binary.AppendVarint(raw, r.TS-prevTS)
		bits := math.Float64bits(r.Value)
		raw = binary.BigEndian.AppendUint64(raw, bits^prevBits)
		prevTS, prevBits = r.TS, bits
	}
	return deflate(raw)
}

// DecodeSamples reverses EncodeSamples for the named codec.
func DecodeSamples(codec string, hourStartMs int64, data []byte) ([]Sample, error) {
	if codec != CodecSamples {
		return nil, fmt.Errorf("unknown sample codec %q", codec)
	}
	fr := flate.NewReader(bytes.NewReader(data))
	defer func() { _ = fr.Close() }()
	r := bufio.NewReader(fr)
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("decode samples: %w", err)
	}
	if n > maxHourRows {
		return nil, fmt.Errorf("decode samples: %d rows is not plausible", n)
	}
	out := make([]Sample, 0, min(n, 8192))
	prevTS, prevBits := hourStartMs, uint64(0)
	var word [8]byte
	for i := uint64(0); i < n; i++ {
		d, err := binary.ReadVarint(r)
		if err != nil {
			return nil, fmt.Errorf("decode samples: row %d: %w", i, err)
		}
		if _, err := io.ReadFull(r, word[:]); err != nil {
			return nil, fmt.Errorf("decode samples: row %d: %w", i, err)
		}
		bits := binary.BigEndian.Uint64(word[:]) ^ prevBits
		prevTS += d
		prevBits = bits
		out = append(out, Sample{TS: prevTS, Value: math.Float64frombits(bits)})
	}
	return out, nil
}

// EncodeRaw encodes raw blocks (ascending by TS) of the hour at hourStartMs.
func EncodeRaw(hourStartMs int64, rows []RawSample) ([]byte, error) {
	var raw []byte
	raw = binary.AppendUvarint(raw, uint64(len(rows)))
	prevTS := hourStartMs
	for _, r := range rows {
		raw = binary.AppendVarint(raw, r.TS-prevTS)
		raw = binary.AppendUvarint(raw, uint64(len(r.Data)))
		raw = append(raw, r.Data...)
		prevTS = r.TS
	}
	return deflate(raw)
}

// DecodeRaw reverses EncodeRaw for the named codec.
func DecodeRaw(codec string, hourStartMs int64, data []byte) ([]RawSample, error) {
	if codec != CodecRaw {
		return nil, fmt.Errorf("unknown raw codec %q", codec)
	}
	fr := flate.NewReader(bytes.NewReader(data))
	defer func() { _ = fr.Close() }()
	r := bufio.NewReader(fr)
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("decode raw: %w", err)
	}
	if n > maxHourRows {
		return nil, fmt.Errorf("decode raw: %d rows is not plausible", n)
	}
	out := make([]RawSample, 0, min(n, 4096))
	prevTS := hourStartMs
	for i := uint64(0); i < n; i++ {
		d, err := binary.ReadVarint(r)
		if err != nil {
			return nil, fmt.Errorf("decode raw: row %d: %w", i, err)
		}
		l, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, fmt.Errorf("decode raw: row %d: %w", i, err)
		}
		if l > maxDecoded {
			return nil, fmt.Errorf("decode raw: row %d: %d bytes is not plausible", i, l)
		}
		buf := make([]byte, l)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, fmt.Errorf("decode raw: row %d: %w", i, err)
		}
		prevTS += d
		out = append(out, RawSample{TS: prevTS, Data: buf})
	}
	return out, nil
}
