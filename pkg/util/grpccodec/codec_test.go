package grpccodec

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/grafana/dskit/httpgrpc"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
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
// around grpc's default codec. Package-level vars are initialized before init
// runs, so this can't be a var.
func initCodec() encoding.CodecV2 {
	return encoding.GetCodecV2(proto.Name).(codec).CodecV2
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

// recordingCodec counts calls that reach the fallback.
type recordingCodec struct {
	encoding.CodecV2
	marshals int
}

func (r *recordingCodec) Marshal(v any) (mem.BufferSlice, error) {
	r.marshals++
	return r.CodecV2.Marshal(v)
}

func TestCodec_Gogo(t *testing.T) {
	fallback := &recordingCodec{CodecV2: initCodec()}
	c := codec{fallback}

	msg := pushRequest(200, 512)
	want, err := msg.Marshal()
	require.NoError(t, err)

	data, err := c.Marshal(msg)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, data.Materialize()))
	require.Zero(t, fallback.marshals)

	out := &push.PushRequest{}
	require.NoError(t, c.Unmarshal(data, out))
	require.Equal(t, msg, out)
}

func TestCodec_NonGogoDelegates(t *testing.T) {
	fallback := &recordingCodec{CodecV2: initCodec()}
	c := codec{fallback}

	data, err := c.Marshal(wrapperspb.String("hello"))
	require.NoError(t, err)
	require.Equal(t, 1, fallback.marshals)

	out := &wrapperspb.StringValue{}
	require.NoError(t, c.Unmarshal(data, out))
	require.Equal(t, "hello", out.GetValue())
}

// marshalOnly has a Marshal method but isn't a protobuf message.
type marshalOnly struct{ marshals int }

func (m *marshalOnly) Marshal() ([]byte, error) {
	m.marshals++
	return []byte("x"), nil
}

func TestCodec_MarshalerThatIsNotAMessageDelegates(t *testing.T) {
	fallback := &recordingCodec{CodecV2: initCodec()}
	c := codec{fallback}

	m := &marshalOnly{}
	_, err := c.Marshal(m)
	require.Error(t, err)
	require.Equal(t, 1, fallback.marshals)
	require.Zero(t, m.marshals)
}

func TestRegistration(t *testing.T) {
	// pdata is a dependency of this test, so its init ran first and this
	// package's init wrapped it.
	c, ok := encoding.GetCodecV2(proto.Name).(codec)
	require.True(t, ok)
	require.Equal(t, "*otelgrpc.codecV2", fmt.Sprintf("%T", c.CodecV2))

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
	for name, msg := range map[string]any{
		"HTTPResponse_16KiB": httpResponse(16 << 10),
		"PushRequest_110KiB": pushRequest(200, 512),
	} {
		for codecName, c := range map[string]encoding.CodecV2{
			"default": initCodec(),
			"gogo":    codec{initCodec()},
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
		}
	}
}
