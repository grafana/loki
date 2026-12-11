package logqltest

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/kv/consul"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/thanos-io/objstore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/dataobj/objtest"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/logql"
	utiltest "github.com/grafana/loki/v3/pkg/util/test"
)

// newTestingDataObjectsWithStreams builds data objects from streams. It returns the bucket that
// holds them.
//
// streams must not be empty, because objtest.Builder.Close fails on a builder with no logs.
func newTestingDataObjectsWithStreams(t *testing.T, streams []logproto.Stream) objstore.Bucket {
	t.Helper()

	builder := objtest.NewBuilder(t)
	builder.Append(user.InjectOrgID(t.Context(), tenant), streams...)
	builder.Close()

	return builder.Location().Bucket
}

// testingMetastoreGateway is a dataobj-metastore-gateway over gRPC, and the client that a querier
// uses to resolve the sections of index runs via it. The gateway joins its own ring in a private
// in-memory key-value store, so scripts that run in parallel do not share a ring.
type testingMetastoreGateway struct {
	client *gateway.Client

	mu    sync.RWMutex
	store *metastore.ObjectMetastore
}

// newTestingMetastoreGateway starts a gateway that serves no data objects yet, and a client for it.
// serve makes the gateway serve data objects. The gateway and the client stop with t.
func newTestingMetastoreGateway(t *testing.T) *testingMetastoreGateway {
	t.Helper()

	g := &testingMetastoreGateway{}
	logger := log.NewNopLogger()

	address := utiltest.StartGRPCServer(t, func(s *grpc.Server) {
		gatewaypb.RegisterDataObjMetastoreGatewayServer(s, gateway.NewServer(g, nil))
		grpc_health_v1.RegisterHealthServer(s, servingHealthServer{})
	})
	host, portText, err := net.SplitHostPort(address)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)

	kvClient, kvCloser := consul.NewInMemoryClient(ring.GetCodec(), logger, nil)
	t.Cleanup(func() { require.NoError(t, kvCloser.Close()) })

	var gatewayCfg gateway.Config
	flagext.DefaultValues(&gatewayCfg)
	gatewayCfg.Ring.KVStore.Mock = kvClient
	gatewayCfg.Ring.InstanceID = "gateway-0"
	gatewayCfg.Ring.InstanceAddr = host
	gatewayCfg.Ring.InstancePort = port

	reg := prometheus.NewRegistry()

	// The gateway is running when its instance is ACTIVE in the ring. The client reads the ring when
	// it starts, so start the gateway first. Then the client finds the gateway on its first call.
	gw, err := gateway.New(gatewayCfg, logger, reg)
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(t.Context(), gw))
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), gw)) })

	var metastoreCfg metastore.Config
	flagext.DefaultValues(&metastoreCfg)
	g.client, err = gateway.NewClient(gatewayCfg.Ring, metastoreCfg.RemoteSectionsResolver, logger, reg)
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(t.Context(), g.client))
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), g.client)) })

	return g
}

// SectionsFromIndexRun lists the logs sections of run in the data objects that the gateway serves.
func (g *testingMetastoreGateway) SectionsFromIndexRun(ctx context.Context, req metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
	g.mu.RLock()
	store := g.store
	g.mu.RUnlock()

	return store.SectionsFromIndexRun(ctx, req, run)
}

// serve makes the gateway serve the data objects in bucket. A nil bucket means no data objects.
func (g *testingMetastoreGateway) serve(bucket objstore.Bucket) {
	var store *metastore.ObjectMetastore
	if bucket != nil {
		store = metastore.NewObjectMetastore(bucket, metastore.Config{}, nil, nil)
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	g.store = store
}

// newQuerierFunc returns a newScriptQuerierFunc whose querier reads the streams of stream-first
// requests from data objects, from dataObjQueryStart on. The querier reads no index object itself.
// It resolves the sections of the index runs via the gateway, which serves the data objects of the
// stores of the querier.
func (g *testingMetastoreGateway) newQuerierFunc(dataObjQueryStart time.Time) newScriptQuerierFunc {
	newQuerier := newDataObjQuerierFunc(dataObjQueryStart, withMetastoreOptions(metastore.WithRemoteSectionsResolver(g.client)))

	return func(t *testing.T, stores *scriptStores) logql.Querier {
		g.serve(stores.dataObjBucket)
		return newQuerier(t, stores)
	}
}

// servingHealthServer reports the gateway as healthy. The client pool checks the health of a gateway
// from time to time and drops the connection to a gateway that fails the check.
type servingHealthServer struct {
	grpc_health_v1.UnimplementedHealthServer
}

func (servingHealthServer) Check(context.Context, *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	return &grpc_health_v1.HealthCheckResponse{Status: grpc_health_v1.HealthCheckResponse_SERVING}, nil
}
