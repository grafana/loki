package test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/grafana/dskit/user"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

func TestStartGRPCServer(t *testing.T) {
	t.Run("puts the tenant of a unary call in the context of the handler", func(t *testing.T) {
		service := &tenantRecorder{tenants: make(chan string, 1)}
		client := startHealthService(t, service)

		_, err := client.Check(user.InjectOrgID(t.Context(), "tenant-a"), &healthpb.HealthCheckRequest{})

		require.NoError(t, err)
		require.Equal(t, "tenant-a", <-service.tenants)
	})

	t.Run("puts the tenant of a stream call in the context of the handler", func(t *testing.T) {
		service := &tenantRecorder{tenants: make(chan string, 1)}
		client := startHealthService(t, service)

		require.NoError(t, RecvAndDiscardAll(client.Watch(user.InjectOrgID(t.Context(), "tenant-b"), &healthpb.HealthCheckRequest{})))

		require.Equal(t, "tenant-b", <-service.tenants)
	})

	t.Run("applies the server options", func(t *testing.T) {
		client := startHealthService(t, &tenantRecorder{tenants: make(chan string, 1)}, grpc.MaxRecvMsgSize(16))

		_, err := client.Check(user.InjectOrgID(t.Context(), "tenant-a"), &healthpb.HealthCheckRequest{Service: "a service name that is longer than the message limit of the server"})

		require.ErrorContains(t, err, "received message larger than max")
	})
}

func TestRecvAndDiscardAll(t *testing.T) {
	errBoom := errors.New("boom")

	t.Run("returns nil when the stream ends", func(t *testing.T) {
		require.NoError(t, RecvAndDiscardAll(&fakeStream{messages: 2, end: io.EOF}, nil))
	})

	t.Run("returns the error that ended the stream", func(t *testing.T) {
		require.ErrorIs(t, RecvAndDiscardAll(&fakeStream{messages: 2, end: errBoom}, nil), errBoom)
	})

	t.Run("returns the error of the call that failed to open the stream", func(t *testing.T) {
		require.ErrorIs(t, RecvAndDiscardAll[string](nil, errBoom), errBoom)
	})
}

// tenantRecorder is a health service that records the tenant of the calls that it handles.
type tenantRecorder struct {
	healthpb.UnimplementedHealthServer
	tenants chan string
}

func (s *tenantRecorder) Check(ctx context.Context, _ *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	tenant, err := user.ExtractOrgID(ctx)
	if err != nil {
		return nil, err
	}
	s.tenants <- tenant
	return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}, nil
}

func (s *tenantRecorder) Watch(_ *healthpb.HealthCheckRequest, stream healthpb.Health_WatchServer) error {
	tenant, err := user.ExtractOrgID(stream.Context())
	if err != nil {
		return err
	}
	s.tenants <- tenant
	return nil
}

func startHealthService(t *testing.T, service healthpb.HealthServer, serverOptions ...grpc.ServerOption) healthpb.HealthClient {
	t.Helper()

	address := StartGRPCServer(t, func(server *grpc.Server) { healthpb.RegisterHealthServer(server, service) }, serverOptions...)
	return healthpb.NewHealthClient(DialGRPC(t, address))
}

// fakeStream is a stream of strings that ends with an error.
type fakeStream struct {
	messages int
	end      error
}

func (s *fakeStream) Recv() (string, error) {
	if s.messages == 0 {
		return "", s.end
	}
	s.messages--
	return "message", nil
}
