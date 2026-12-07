package test

import (
	"errors"
	"io"
	"net"
	"testing"

	"github.com/grafana/dskit/middleware"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// StartGRPCServer serves a gRPC service on a free local port and returns the address of the server.
// The server stops when the test ends.
//
// register registers the service on the server. serverOptions apply to the server.
//
// The server puts the tenant of a call in the context of the handler, as a Loki server with
// authentication does. [DialGRPC] returns a connection that sends the tenant.
func StartGRPCServer(t testing.TB, register func(*grpc.Server), serverOptions ...grpc.ServerOption) (address string) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := grpc.NewServer(append([]grpc.ServerOption{
		grpc.ChainUnaryInterceptor(middleware.ServerUserHeaderInterceptor),
		grpc.ChainStreamInterceptor(middleware.StreamServerUserHeaderInterceptor),
	}, serverOptions...)...)
	register(server)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	return listener.Addr().String()
}

// DialGRPC returns a connection to the gRPC server at address. The connection closes when the test
// ends.
//
// The connection sends the tenant of the context of a call, which a server that [StartGRPCServer]
// started reads.
func DialGRPC(t testing.TB, address string) *grpc.ClientConn {
	t.Helper()

	conn, err := grpc.NewClient(address,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(middleware.ClientUserHeaderInterceptor),
		grpc.WithChainStreamInterceptor(middleware.StreamClientUserHeaderInterceptor),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// RecvAll reads the stream until it ends, and returns the error that ended it. It returns nil when
// the stream ends with [io.EOF].
//
// It takes the results of the call that opens the stream, so a test can write
// RecvAll(client.Method(ctx, req)). It returns err, when the call failed to open the stream.
func RecvAll[M any](stream interface{ Recv() (M, error) }, err error) error {
	if err != nil {
		return err
	}
	for {
		if _, err := stream.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
