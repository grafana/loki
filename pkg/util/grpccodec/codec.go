// Package grpccodec registers a gRPC "proto" codec that marshals gogo/protobuf
// messages with their generated Marshal method.
//
// grpc's default codec handles gogo messages through protobuf-go's legacy
// wrapper, which ignores their Size method, so proto.Size does a full Marshal
// before the real one. Unmarshal and other messages go to the "proto" codec
// registered before this one.
//
// Importing this package registers the codec; pkg/logproto imports it.
package grpccodec

import (
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/protoadapt"
)

type codec struct {
	encoding.CodecV2 // the previously registered "proto" codec
}

func init() {
	delegate := encoding.GetCodecV2(proto.Name)
	if delegate == nil {
		panic("grpccodec: no CodecV2 registered for " + proto.Name)
	}
	encoding.RegisterCodecV2(codec{delegate})
}

func (c codec) Marshal(v any) (mem.BufferSlice, error) {
	m, ok := v.(interface{ Marshal() ([]byte, error) })
	if !ok || !isProtoMessage(v) {
		return c.CodecV2.Marshal(v)
	}
	b, err := m.Marshal()
	if err != nil {
		return nil, err
	}
	return mem.BufferSlice{mem.SliceBuffer(b)}, nil
}

// isProtoMessage reports whether v is a protobuf message, using the same test
// as grpc's default codec (and Mimir's): it must implement either the legacy
// (protoadapt.MessageV1) or the protobuf-go (protoadapt.MessageV2) interface.
// Having a Marshal method alone isn't enough, so anything else is left to the
// delegate, which returns the appropriate error.
func isProtoMessage(v any) bool {
	switch v.(type) {
	case protoadapt.MessageV1, protoadapt.MessageV2:
		return true
	}
	return false
}
