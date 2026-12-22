// Package zstdpool recycles zstd stream encoders and decoders.
//
// Artifact transfers use zstd, and a new encoder or decoder allocates
// multi-MiB window buffers. The pool avoids that allocation for each of the
// thousands of requests that a worker serves in a build.
//
// The coders have concurrency 1, so they hold no goroutines and are safe to
// keep in a sync.Pool. Parallelism comes from concurrent requests.
package zstdpool

import (
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
)

var encoders = sync.Pool{
	New: func() any {
		// NewWriter(nil) cannot fail; errors only arise from invalid options.
		enc, _ := zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.SpeedDefault),
			zstd.WithEncoderConcurrency(1))
		return enc
	},
}

var decoders = sync.Pool{
	New: func() any {
		dec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxMemory(uint64(artifactio.MaxSize)))
		return dec
	},
}

// GetEncoder returns an encoder that writes to w. Release it with PutEncoder;
// do not call Close.
func GetEncoder(w io.Writer) *zstd.Encoder {
	enc := encoders.Get().(*zstd.Encoder)
	enc.Reset(w)
	return enc
}

// PutEncoder flushes the final frame and recycles enc. Returns the flush
// error; enc must not be used afterwards.
func PutEncoder(enc *zstd.Encoder) error {
	err := enc.Close()
	enc.Reset(nil) // drop the destination, so that the pool does not keep it alive
	encoders.Put(enc)
	return err
}

// GetDecoder returns a decoder that reads from r. Release it with PutDecoder;
// do not call Close, after which a decoder cannot be reused.
func GetDecoder(r io.Reader) (*zstd.Decoder, error) {
	dec := decoders.Get().(*zstd.Decoder)
	if err := dec.Reset(r); err != nil {
		decoders.Put(dec)
		return nil, err
	}
	return dec, nil
}

// PutDecoder recycles dec; dec must not be used afterwards.
func PutDecoder(dec *zstd.Decoder) {
	_ = dec.Reset(nil) // drop the source, so that the pool does not keep it alive
	decoders.Put(dec)
}
