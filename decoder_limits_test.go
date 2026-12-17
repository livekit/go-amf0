package amf0

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func nestedObjects(depth int) []byte {
	var b []byte
	for i := 0; i < depth; i++ {
		b = append(b, byte(MarkerObject), 0x00, 0x01, 'a')
	}
	b = append(b, byte(MarkerNull))
	for i := 0; i < depth; i++ {
		b = append(b, 0x00, 0x00, byte(MarkerObjectEnd))
	}
	return b
}

func nestedECMAArrays(depth int) []byte {
	var b []byte
	for i := 0; i < depth; i++ {
		b = append(b, byte(MarkerEcmaArray), 0x00, 0x00, 0x00, 0x01, 0x00, 0x01, 'a')
	}
	b = append(b, byte(MarkerNull))
	for i := 0; i < depth; i++ {
		b = append(b, 0x00, 0x00, byte(MarkerObjectEnd))
	}
	return b
}

func nestedStrictArrays(depth int) []byte {
	var b []byte
	for i := 0; i < depth; i++ {
		b = append(b, byte(MarkerStrictArray), 0x00, 0x00, 0x00, 0x01)
	}
	return append(b, byte(MarkerNull))
}

func TestDecodeNestingDepth(t *testing.T) {
	for name, build := range map[string]func(int) []byte{
		"object":       nestedObjects,
		"ecma array":   nestedECMAArrays,
		"strict array": nestedStrictArrays,
	} {
		t.Run(name, func(t *testing.T) {
			var atLimit interface{}
			r := bytes.NewReader(build(MaxNestingDepth))
			require.NoError(t, NewDecoder(r).Decode(&atLimit))
			require.Equal(t, 0, r.Len())

			var tooDeep interface{}
			dec := NewDecoder(bytes.NewReader(build(MaxNestingDepth + 1)))
			err := dec.Decode(&tooDeep)
			require.True(t, errors.Is(err, ErrNestingTooDeep), "got %v", err)

			var afterError interface{}
			dec.Reset(bytes.NewReader(build(MaxNestingDepth)))
			require.NoError(t, dec.Decode(&afterError), "depth must unwind after an error")
		})
	}
}

func oversizedStrictArray(declared uint32) []byte {
	bin := []byte{byte(MarkerStrictArray), 0, 0, 0, 0, byte(MarkerNull)}
	binary.BigEndian.PutUint32(bin[1:], declared)
	return bin
}

func TestDecodeStrictArrayLengthExceedsRemaining(t *testing.T) {
	bin := oversizedStrictArray(2)
	for name, r := range map[string]io.Reader{
		"bytes.Reader":   bytes.NewReader(bin),
		"bytes.Buffer":   bytes.NewBuffer(bin),
		"strings.Reader": strings.NewReader(string(bin)),
	} {
		t.Run(name, func(t *testing.T) {
			var v interface{}
			err := NewDecoder(r).Decode(&v)
			var decErr *DecodeError
			require.True(t, errors.As(err, &decErr), "got %v", err)
			require.Contains(t, decErr.Message, "exceeds remaining bytes")
		})
	}
}

// lenReader has a Len method that does not report unread bytes.
type lenReader struct {
	io.Reader
}

func (lenReader) Len() int { return 0 }

func TestDecodeStrictArrayIgnoresOtherLen(t *testing.T) {
	bin := []byte{byte(MarkerStrictArray), 0, 0, 0, 1, byte(MarkerNull)}

	var v interface{}
	require.NoError(t, NewDecoder(lenReader{bytes.NewReader(bin)}).Decode(&v))
	require.Equal(t, []interface{}{nil}, v)
}

func TestDecodeStrictArrayLengthNotPreallocated(t *testing.T) {
	const declared = 1 << 24
	bin := oversizedStrictArray(declared)

	for name, v := range map[string]interface{}{
		"interface": new(interface{}),
		"slice":     new([]interface{}),
	} {
		t.Run(name, func(t *testing.T) {
			r := struct{ io.Reader }{bytes.NewReader(bin)}

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			err := NewDecoder(r).Decode(v)
			runtime.ReadMemStats(&after)

			require.Error(t, err)
			allocated := after.TotalAlloc - before.TotalAlloc
			require.True(t, allocated < 1<<20, "allocated %d bytes for a one-element array declaring %d", allocated, declared)
		})
	}
}

func TestDecodeStrictArrayKnownLengthAllocatesOnce(t *testing.T) {
	const length = 1 << 16
	bin := make([]byte, 5+length)
	bin[0] = byte(MarkerStrictArray)
	binary.BigEndian.PutUint32(bin[1:], length)
	for i := 5; i < len(bin); i++ {
		bin[i] = byte(MarkerNull)
	}

	dec := NewDecoder(nil)
	allocated := func(v interface{}) uint64 {
		dec.Reset(bytes.NewReader(bin))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		err := dec.Decode(v)
		runtime.ReadMemStats(&after)
		require.NoError(t, err)
		return after.TotalAlloc - before.TotalAlloc
	}

	// A slice of the right length is decoded in place, so this measures only per-element overhead.
	sized := make([]interface{}, length)
	elements := allocated(&sized)

	// Decoding twice with one decoder checks that each decode still preallocates in full.
	var first, v interface{}
	allocated(&first)
	total := allocated(&v)
	require.Len(t, v, length)

	sliceBytes := uint64(length) * 16
	require.True(t, total-elements < sliceBytes*3/2, "allocated %d bytes for a %d-byte slice", total-elements, sliceBytes)
}

func TestDecodeNestedStrictArraysNotPreallocated(t *testing.T) {
	const payload = 1 << 16
	bin := make([]byte, MaxNestingDepth*5+payload)
	for i := 0; i < MaxNestingDepth; i++ {
		bin[i*5] = byte(MarkerStrictArray)
		binary.BigEndian.PutUint32(bin[i*5+1:], uint32(len(bin)-(i+1)*5))
	}
	for i := MaxNestingDepth * 5; i < len(bin); i++ {
		bin[i] = byte(MarkerNull)
	}

	var v interface{}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := NewDecoder(bytes.NewReader(bin)).Decode(&v)
	runtime.ReadMemStats(&after)

	require.Error(t, err)
	sliceBytes := uint64(len(bin)) * 16
	allocated := after.TotalAlloc - before.TotalAlloc
	require.True(t, allocated < sliceBytes*16, "allocated %d bytes for %d nested arrays over %d bytes of input", allocated, MaxNestingDepth, len(bin))
}

func TestDecodeStrictArrayLongerThanPrealloc(t *testing.T) {
	const n = 3000
	bin := []byte{byte(MarkerStrictArray), 0, 0, 0, 0}
	binary.BigEndian.PutUint32(bin[1:], n)
	want := make([]interface{}, n)
	for i := 0; i < n; i++ {
		bin = append(bin, byte(MarkerNumber), 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(bin[len(bin)-8:], math.Float64bits(float64(i)))
		want[i] = float64(i)
	}

	t.Run("interface", func(t *testing.T) {
		var v interface{}
		require.NoError(t, NewDecoder(bytes.NewReader(bin)).Decode(&v))
		require.Equal(t, want, v)
	})

	t.Run("typed slice", func(t *testing.T) {
		var v []float64
		require.NoError(t, NewDecoder(bytes.NewReader(bin)).Decode(&v))
		require.Len(t, v, n)
		for i := range v {
			require.Equal(t, float64(i), v[i])
		}
	})
}
