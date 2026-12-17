package logproto

import (
	// Registers the gRPC codec for gogo messages wherever Loki's protos are used.
	_ "github.com/grafana/loki/v3/pkg/util/grpccodec"
)
