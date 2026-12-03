package grpccodec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/grafana/dskit/httpgrpc"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.uber.org/atomic"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/grafana/loki/pkg/push"
)

// initCodec returns the codec this package's init wrapped: pdata's wrapper
// around grpc's default codec, as Loki used before. Package-level vars are
// initialized before init runs, so this can't be a var.
func initCodec() encoding.CodecV2 {
	return encoding.GetCodecV2(proto.Name).(*codec).fallback
}

func newTestCodec(fallback encoding.CodecV2, pool mem.BufferPool) *codec {
	return &codec{fallback: fallback, pool: pool}
}

func httpResponse(bodySize int) *httpgrpc.HTTPResponse {
	resp := &httpgrpc.HTTPResponse{Code: 200, Body: bytes.Repeat([]byte("x"), bodySize)}
	for i := range 6 {
		resp.Headers = append(resp.Headers, &httpgrpc.Header{
			Key:    fmt.Sprintf("X-Header-%d", i),
			Values: []string{"value-" + strings.Repeat("v", 16)},
		})
	}
	return resp
}

func pushRequest(entries, lineSize int) *push.PushRequest {
	ts := time.Unix(0, 1700000000000000000).UTC()
	stream := push.Stream{Labels: `{app="foo", env="test", namespace="bar"}`}
	for i := range entries {
		stream.Entries = append(stream.Entries, push.Entry{
			Timestamp: ts.Add(time.Duration(i)),
			Line:      strings.Repeat("l", lineSize),
		})
	}
	return &push.PushRequest{Streams: []push.Stream{stream}}
}

// split mimics the transport, which delivers messages in 16 KiB frames.
func split(b []byte, chunk int) mem.BufferSlice {
	var s mem.BufferSlice
	for len(b) > 0 {
		n := min(chunk, len(b))
		s = append(s, mem.SliceBuffer(b[:n]))
		b = b[n:]
	}
	return s
}

// recordingCodec counts calls that reach the fallback.
type recordingCodec struct {
	encoding.CodecV2
	marshals, unmarshals int
}

func (r *recordingCodec) Marshal(v any) (mem.BufferSlice, error) {
	r.marshals++
	return r.CodecV2.Marshal(v)
}

func (r *recordingCodec) Unmarshal(data mem.BufferSlice, v any) error {
	r.unmarshals++
	return r.CodecV2.Unmarshal(data, v)
}

// countingPool tracks buffers that are out of the pool.
type countingPool struct {
	mem.BufferPool
	outstanding atomic.Int64
}

func (p *countingPool) Get(n int) *[]byte {
	p.outstanding.Inc()
	return p.BufferPool.Get(n)
}

func (p *countingPool) Put(b *[]byte) {
	p.outstanding.Dec()
	p.BufferPool.Put(b)
}

func TestCodec_GogoRoundTrip(t *testing.T) {
	for name, msg := range map[string]interface {
		gogoMessage
		Marshal() ([]byte, error)
	}{
		"empty":                                 &httpgrpc.HTTPResponse{},
		"below pooling threshold":               httpResponse(100),
		"16 KiB httpgrpc response":              httpResponse(16 << 10),
		"push request":                          pushRequest(200, 512),
		"8 MiB, above grpc's largest pool tier": httpResponse(8 << 20),
	} {
		t.Run(name, func(t *testing.T) {
			fallback := &recordingCodec{CodecV2: initCodec()}
			pool := &countingPool{BufferPool: newPool()}
			c := newTestCodec(fallback, pool)

			want, err := msg.Marshal()
			require.NoError(t, err)

			data, err := c.Marshal(msg)
			require.NoError(t, err)
			require.True(t, bytes.Equal(want, data.Materialize()))

			// Unmarshal from 16 KiB frames into a fresh message of the same type.
			out := newOf(msg)
			require.NoError(t, c.Unmarshal(split(data.Materialize(), 16<<10), out))
			data.Free()

			outBytes, err := out.(interface{ Marshal() ([]byte, error) }).Marshal()
			require.NoError(t, err)
			require.True(t, bytes.Equal(want, outBytes))

			require.Zero(t, fallback.marshals)
			require.Zero(t, fallback.unmarshals)
			require.Zero(t, pool.outstanding.Load(), "pooled buffers not returned")
		})
	}
}

func newOf(m any) gogoMessage {
	switch m.(type) {
	case *httpgrpc.HTTPResponse:
		return &httpgrpc.HTTPResponse{}
	case *push.PushRequest:
		return &push.PushRequest{}
	}
	panic(fmt.Sprintf("unexpected type %T", m))
}

func TestCodec_UnmarshalResets(t *testing.T) {
	c := newTestCodec(initCodec(), newPool())
	data, err := c.Marshal(&httpgrpc.HTTPResponse{Code: 404})
	require.NoError(t, err)

	out := httpResponse(10)
	require.NoError(t, c.Unmarshal(data, out))
	require.Equal(t, &httpgrpc.HTTPResponse{Code: 404}, out)
}

func TestCodec_NonGogoDelegates(t *testing.T) {
	fallback := &recordingCodec{CodecV2: initCodec()}
	c := newTestCodec(fallback, newPool())

	data, err := c.Marshal(wrapperspb.String("hello"))
	require.NoError(t, err)
	out := &wrapperspb.StringValue{}
	require.NoError(t, c.Unmarshal(data, out))
	require.Equal(t, "hello", out.GetValue())
	require.Equal(t, 1, fallback.marshals)
	require.Equal(t, 1, fallback.unmarshals)

	_, err = c.Marshal("not a message")
	require.Error(t, err)
	require.Equal(t, 2, fallback.marshals)
}

// badSize reports a Size larger than what it marshals.
type badSize struct{ httpgrpc.HTTPResponse }

func (m *badSize) Size() int { return m.HTTPResponse.Size() + 1 }

// failingMarshal returns an error from MarshalToSizedBuffer.
type failingMarshal struct{ httpgrpc.HTTPResponse }

func (m *failingMarshal) MarshalToSizedBuffer([]byte) (int, error) {
	return 0, errors.New("boom")
}

func TestCodec_MarshalErrorsReturnBuffers(t *testing.T) {
	for name, msg := range map[string]gogoMessage{
		"size mismatch, unpooled": &badSize{*httpResponse(10)},
		"size mismatch, pooled":   &badSize{*httpResponse(64 << 10)},
		"marshal error, pooled":   &failingMarshal{*httpResponse(64 << 10)},
	} {
		t.Run(name, func(t *testing.T) {
			pool := &countingPool{BufferPool: newPool()}
			c := newTestCodec(initCodec(), pool)
			_, err := c.Marshal(msg)
			require.Error(t, err)
			require.Zero(t, pool.outstanding.Load())
		})
	}
}

func TestRegistration(t *testing.T) {
	// pdata is a dependency of this test, so its init ran first and this
	// package's init wrapped it.
	c, ok := encoding.GetCodecV2(proto.Name).(*codec)
	require.True(t, ok)
	require.Equal(t, "*otelgrpc.codecV2", fmt.Sprintf("%T", c.fallback))

	// Registering again does not nest.
	before := c.fallback
	register()
	c, ok = encoding.GetCodecV2(proto.Name).(*codec)
	require.True(t, ok)
	require.Same(t, before, c.fallback)

	// End to end: gogo messages use this codec, OTLP messages reach pdata's.
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	httpgrpc.RegisterHTTPServer(srv, echoHTTP{})
	plogotlp.RegisterGRPCServer(srv, &countLogs{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	body := bytes.Repeat([]byte("b"), 2<<20)
	resp, err := httpgrpc.NewHTTPClient(conn).Handle(context.Background(), &httpgrpc.HTTPRequest{Method: "GET", Body: body})
	require.NoError(t, err)
	require.Equal(t, body, resp.Body)

	logs := plog.NewLogs()
	for range 3 {
		logs.ResourceLogs().AppendEmpty().ScopeLogs().AppendEmpty().LogRecords().AppendEmpty().Body().SetStr("hello")
	}
	otlpResp, err := plogotlp.NewGRPCClient(conn).Export(context.Background(), plogotlp.NewExportRequestFromLogs(logs))
	require.NoError(t, err)
	require.Equal(t, int64(3), otlpResp.PartialSuccess().RejectedLogRecords())
}

type echoHTTP struct{}

func (echoHTTP) Handle(_ context.Context, req *httpgrpc.HTTPRequest) (*httpgrpc.HTTPResponse, error) {
	return &httpgrpc.HTTPResponse{Code: 200, Body: req.Body}, nil
}

// countLogs reports the number of received records as rejected, so the
// client can check what arrived.
type countLogs struct {
	plogotlp.UnimplementedGRPCServer
}

func (*countLogs) Export(_ context.Context, req plogotlp.ExportRequest) (plogotlp.ExportResponse, error) {
	resp := plogotlp.NewExportResponse()
	resp.PartialSuccess().SetRejectedLogRecords(int64(req.Logs().LogRecordCount()))
	return resp, nil
}

func BenchmarkCodec(b *testing.B) {
	for name, msg := range map[string]gogoMessage{
		"HTTPResponse_16KiB": httpResponse(16 << 10),
		"PushRequest_110KiB": pushRequest(200, 512),
	} {
		raw, err := msg.(interface{ Marshal() ([]byte, error) }).Marshal()
		require.NoError(b, err)

		for codecName, c := range map[string]encoding.CodecV2{
			"default": initCodec(),
			"gogo":    newTestCodec(initCodec(), defaultPool),
		} {
			b.Run(fmt.Sprintf("msg=%s/codec=%s/op=Marshal", name, codecName), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					data, err := c.Marshal(msg)
					if err != nil {
						b.Fatal(err)
					}
					data.Free()
				}
			})
			b.Run(fmt.Sprintf("msg=%s/codec=%s/op=Unmarshal", name, codecName), func(b *testing.B) {
				in := split(raw, 16<<10)
				b.ReportAllocs()
				for b.Loop() {
					if err := c.Unmarshal(in, newOf(msg)); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
