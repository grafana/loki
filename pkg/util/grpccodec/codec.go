// Package grpccodec provides a gRPC "proto" codec for gogo/protobuf messages.
//
// grpc's default codec handles gogo messages through protobuf-go's legacy
// wrapper, which ignores their Size method, so proto.Size does a full Marshal
// before the real one. This codec calls the generated Size and
// MarshalToSizedBuffer methods into a pooled buffer, and the generated
// Unmarshal on receive. Other messages go to the previously registered codec.
//
// Importing this package registers the codec; pkg/logproto imports it. grpc
// prefers a V1 encoding.Codec of the same name, so registering a V1 "proto"
// codec disables this one.
//
// Received buffers are pooled and freed once Unmarshal returns, as with grpc's
// default codec: decoded messages must not keep references to the input bytes.
package grpccodec

import (
	"fmt"

	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/mem"
)

// gogoMessage is implemented by messages generated with gogo's marshaler,
// sizer and unmarshaler plugins.
type gogoMessage interface {
	Reset()
	Size() int
	MarshalToSizedBuffer([]byte) (int, error)
	Unmarshal([]byte) error
}

// defaultPool has a tier per power of two from 256 B to 256 MiB. grpc's
// default pool jumps from 32 KiB to 1 MiB and zeroes the whole buffer on Get.
var defaultPool = newPool()

func newPool() mem.BufferPool {
	exponents := make([]uint8, 0, 21)
	for e := uint8(8); e <= 28; e++ {
		exponents = append(exponents, e)
	}
	p, err := mem.NewBinaryTieredBufferPool(exponents...)
	if err != nil {
		panic(err)
	}
	return p
}

type codec struct {
	fallback encoding.CodecV2
	pool     mem.BufferPool
}

var _ encoding.CodecV2 = (*codec)(nil)

func init() {
	register()
}

// register replaces the "proto" codec with one that handles gogo messages and
// passes all others to the "proto" codec registered before it. Wrappers such as
// pdata's delegate the same way, so either init order is correct.
func register() {
	fallback := encoding.GetCodecV2(proto.Name)
	if c, ok := fallback.(*codec); ok {
		fallback = c.fallback
	}
	encoding.RegisterCodecV2(&codec{fallback: fallback, pool: defaultPool})
}

func (c *codec) Marshal(v any) (mem.BufferSlice, error) {
	m, ok := v.(gogoMessage)
	if !ok {
		return c.fallback.Marshal(v)
	}

	size := m.Size()
	if mem.IsBelowBufferPoolingThreshold(size) {
		buf := make([]byte, size)
		if err := marshalTo(m, buf); err != nil {
			return nil, err
		}
		return mem.BufferSlice{mem.SliceBuffer(buf)}, nil
	}

	buf := c.pool.Get(size)
	if err := marshalTo(m, *buf); err != nil {
		c.pool.Put(buf)
		return nil, err
	}
	return mem.BufferSlice{mem.NewBuffer(buf, c.pool)}, nil
}

// marshalTo fills buf, which must have length m.Size().
func marshalTo(m gogoMessage, buf []byte) error {
	n, err := m.MarshalToSizedBuffer(buf)
	if err != nil {
		return err
	}
	// MarshalToSizedBuffer writes backwards from the end of buf, so a short
	// write would leave stale bytes at the front.
	if n != len(buf) {
		return fmt.Errorf("grpccodec: %T marshaled %d bytes, Size() returned %d", m, n, len(buf))
	}
	return nil
}

func (c *codec) Unmarshal(data mem.BufferSlice, v any) error {
	m, ok := v.(gogoMessage)
	if !ok {
		return c.fallback.Unmarshal(data, v)
	}

	buf := data.MaterializeToBuffer(c.pool)
	defer buf.Free()
	// Match proto.Unmarshal, which resets before decoding.
	m.Reset()
	return m.Unmarshal(buf.ReadOnlyData())
}

func (c *codec) Name() string {
	return proto.Name
}
