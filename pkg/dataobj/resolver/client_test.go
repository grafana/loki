package resolver

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/resolver/resolverpb"
)

// idleTimeout is the idle timeout of the clients that a test makes slow on purpose. It stays well
// above the time that a healthy test server needs for a message, even with the race detector.
const idleTimeout = 600 * time.Millisecond

func TestClient(t *testing.T) {
	fixture := newTestFixture(t, 3)
	serverCfg := ServerConfig{CacheMaxBytes: 64 << 20}

	// realServer serves runs with the run resolver of the fixture.
	realServer := func(t *testing.T) *scriptedServer {
		service := fixture.newService(t, serverCfg)
		return &scriptedServer{handle: service.ResolveRuns}
	}
	failing := func(code codes.Code) *scriptedServer {
		return &scriptedServer{handle: func(*resolverpb.ResolveRunsRequest, resolverpb.DataObjResolver_ResolveRunsServer) error {
			return status.Error(code, "scripted failure")
		}}
	}
	twoOwners := func(first, second string) *staticRing {
		return &staticRing{
			all:    []string{first, second},
			owners: func(uint32) []string { return []string{first, second} },
		}
	}

	// expectedSections is what the run resolver answers for each run without a network.
	expectedSections := map[int][]metastore.SectionStreams{}
	runResolver := metastore.NewRunResolver(fixture.metaback, serverCfg.RunResolverConfig(), log.NewNopLogger(), prometheus.NewRegistry())
	for i, run := range fixture.runs {
		resolution, err := runResolver.ResolveRun(fixture.ctx, fixture.request, run)
		require.NoError(t, err)
		expectedSections[i] = resolution.Sections
	}
	requireResolved := func(t *testing.T, results map[int]metastore.RemoteRunResult) {
		t.Helper()

		require.Len(t, results, len(fixture.runs))
		for i, result := range results {
			require.False(t, result.Fallback, "run %d", i)
			require.Equal(t, expectedSections[i], result.Sections, "run %d", i)
			require.Equal(t, 2, result.ReadRows, "run %d lists the two streams of app=foo", i)
		}
	}
	requireFallback := func(t *testing.T, results map[int]metastore.RemoteRunResult) {
		t.Helper()

		require.Len(t, results, len(fixture.runs))
		for i, result := range results {
			require.True(t, result.Fallback, "run %d", i)
		}
	}

	t.Run("sends the runs to their first owners and returns every run once", func(t *testing.T) {
		first, second := realServer(t), realServer(t)
		firstAddr, secondAddr := startScripted(t, first), startScripted(t, second)
		client := newTestClient(t, ClientConfig{}, &staticRing{
			all: []string{firstAddr, secondAddr},
			owners: func(key uint32) []string {
				if key%2 == 0 {
					return []string{firstAddr, secondAddr}
				}
				return []string{secondAddr, firstAddr}
			},
		})

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireResolved(t, results)
		require.LessOrEqual(t, first.calls.Load(), int32(1), "one call for all the runs of an owner")
		require.LessOrEqual(t, second.calls.Load(), int32(1))
		require.Positive(t, first.calls.Load()+second.calls.Load())
		require.EqualValues(t, first.calls.Load()+second.calls.Load(), testutil.ToFloat64(client.metrics.requests.WithLabelValues("success")))
		require.EqualValues(t, 3, countedRuns(client))
	})

	t.Run("tries the second owner of the runs when the first fails, and never calls the second owner first", func(t *testing.T) {
		broken, healthy := failing(codes.Unavailable), realServer(t)
		brokenAddr, healthyAddr := startScripted(t, broken), startScripted(t, healthy)
		client := newTestClient(t, ClientConfig{}, twoOwners(brokenAddr, healthyAddr))

		for range 2 {
			results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
			require.NoError(t, err)
			requireResolved(t, results)
		}
		require.EqualValues(t, 2, broken.calls.Load(), "the first owner gets each request first")
		require.EqualValues(t, 2, healthy.calls.Load())
	})

	t.Run("tries the second owner when the first owner ends the call with a deadline while the request is alive", func(t *testing.T) {
		slow, healthy := failing(codes.DeadlineExceeded), realServer(t)
		slowAddr, healthyAddr := startScripted(t, slow), startScripted(t, healthy)
		client := newTestClient(t, ClientConfig{}, twoOwners(slowAddr, healthyAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)
		requireResolved(t, results)
	})

	t.Run("retries on the next owner only the runs that the first owner did not complete", func(t *testing.T) {
		service := fixture.newService(t, serverCfg)
		partial := &scriptedServer{handle: func(req *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			firstTwo := *req
			firstTwo.Runs = req.Runs[:2]
			if err := service.ResolveRuns(&firstTwo, stream); err != nil {
				return err
			}
			return status.Error(codes.Unavailable, "the instance stopped after the second run")
		}}
		var retried atomic.Int32
		healthyService := fixture.newService(t, serverCfg)
		healthy := &scriptedServer{handle: func(req *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			retried.Store(int32(len(req.Runs)))
			return healthyService.ResolveRuns(req, stream)
		}}
		partialAddr, healthyAddr := startScripted(t, partial), startScripted(t, healthy)
		client := newTestClient(t, ClientConfig{}, twoOwners(partialAddr, healthyAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireResolved(t, results)
		require.EqualValues(t, 2, retried.Load(), "run 0 is complete, run 1 ended with the call, and run 2 never came")
	})

	t.Run("merges the messages of one run", func(t *testing.T) {
		splitting := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			return sendAll(stream,
				message(0, 5, section(0, 1), section(1, 2)),
				message(0, 0, section(2, 3)),
				message(1, 7, section(0, 4)),
				message(1, 0, section(1, 5)),
			)
		}}
		addr := startScripted(t, splitting)
		client := newTestClient(t, ClientConfig{}, &staticRing{all: []string{addr}, owners: func(uint32) []string { return []string{addr} }})

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs[:2])
		require.NoError(t, err)

		require.Len(t, results, 2)
		require.Equal(t, 5, results[0].ReadRows, "only the first message of a run carries the rows")
		require.Len(t, results[0].Sections, 3)
		require.Equal(t, 7, results[1].ReadRows)
		require.Len(t, results[1].Sections, 2)
	})

	t.Run("drops the run that the call left unfinished and retries it on the next owner", func(t *testing.T) {
		unfinished := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			if err := sendAll(stream, message(0, 5, section(0, 1)), message(1, 7, section(0, 4))); err != nil {
				return err
			}
			return status.Error(codes.Unavailable, "the instance stopped inside run 1")
		}}
		var retried atomic.Int32
		healthyService := fixture.newService(t, serverCfg)
		healthy := &scriptedServer{handle: func(req *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			retried.Store(int32(len(req.Runs)))
			return healthyService.ResolveRuns(req, stream)
		}}
		unfinishedAddr, healthyAddr := startScripted(t, unfinished), startScripted(t, healthy)
		client := newTestClient(t, ClientConfig{}, twoOwners(unfinishedAddr, healthyAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs[:2])
		require.NoError(t, err)

		require.EqualValues(t, 1, retried.Load(), "run 1 never finished")
		require.EqualValues(t, 2, countedRuns(client), "the dropped run counts once, after its retry")
		require.Equal(t, 5, results[0].ReadRows)
		require.Equal(t, expectedSections[1], results[1].Sections, "the partial run 1 leaves no section behind")
	})

	t.Run("asks the metastore to read the runs when every owner fails", func(t *testing.T) {
		first, second := failing(codes.Unavailable), failing(codes.ResourceExhausted)
		firstAddr, secondAddr := startScripted(t, first), startScripted(t, second)
		client := newTestClient(t, ClientConfig{}, twoOwners(firstAddr, secondAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireFallback(t, results)
		require.EqualValues(t, 3, testutil.ToFloat64(client.metrics.fallbackRuns.WithLabelValues(fallbackOwnersFailed)))
	})

	t.Run("asks the metastore to read the runs without trying another owner when the service rejects the protocol version", func(t *testing.T) {
		old := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			stream.SetTrailer(metadata.Pairs(protocolMismatchTrailer, "1"))
			return status.Error(codes.FailedPrecondition, "another protocol version")
		}}
		second := realServer(t)
		oldAddr, secondAddr := startScripted(t, old), startScripted(t, second)
		client := newTestClient(t, ClientConfig{}, twoOwners(oldAddr, secondAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireFallback(t, results)
		require.Zero(t, second.calls.Load())
		require.EqualValues(t, 3, testutil.ToFloat64(client.metrics.fallbackRuns.WithLabelValues(fallbackVersionMismatch)))
	})

	t.Run("tries the next owner when a failed precondition does not come from the protocol version", func(t *testing.T) {
		rejecting, healthy := failing(codes.FailedPrecondition), realServer(t)
		rejectingAddr, healthyAddr := startScripted(t, rejecting), startScripted(t, healthy)
		client := newTestClient(t, ClientConfig{}, twoOwners(rejectingAddr, healthyAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireResolved(t, results)
		require.Zero(t, testutil.ToFloat64(client.metrics.fallbackRuns.WithLabelValues(fallbackVersionMismatch)))
	})

	t.Run("asks the metastore to read the runs when an instance rejects the request, without trying another owner", func(t *testing.T) {
		rejecting, second := failing(codes.InvalidArgument), realServer(t)
		rejectingAddr, secondAddr := startScripted(t, rejecting), startScripted(t, second)
		client := newTestClient(t, ClientConfig{}, twoOwners(rejectingAddr, secondAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireFallback(t, results)
		require.Zero(t, second.calls.Load())
		require.EqualValues(t, 3, testutil.ToFloat64(client.metrics.fallbackRuns.WithLabelValues(fallbackRejected)))
	})

	t.Run("asks the metastore to read the runs when an instance finds a corrupt index, without trying another owner", func(t *testing.T) {
		corrupt, second := failing(codes.DataLoss), realServer(t)
		corruptAddr, secondAddr := startScripted(t, corrupt), startScripted(t, second)
		client := newTestClient(t, ClientConfig{BreakerFailures: 1, BreakerOpenFor: time.Hour}, twoOwners(corruptAddr, secondAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireFallback(t, results)
		require.Zero(t, second.calls.Load())
		require.EqualValues(t, 3, testutil.ToFloat64(client.metrics.fallbackRuns.WithLabelValues(fallbackDataError)))
		require.True(t, client.breakers.allow(corruptAddr), "a corrupt index does not show a broken instance")
	})

	t.Run("asks the metastore to read the runs when the client cannot build the request, without a call", func(t *testing.T) {
		owner := realServer(t)
		addr := startScripted(t, owner)
		client := newTestClient(t, ClientConfig{}, &staticRing{all: []string{addr}, owners: func(uint32) []string { return []string{addr} }})
		request := fixture.request
		request.Matchers = []*labels.Matcher{{Type: labels.MatchType(42), Name: "app", Value: "foo"}}

		results, err := collect(fixture.ctx, client, request, fixture.runs)
		require.NoError(t, err)

		requireFallback(t, results)
		require.Zero(t, owner.calls.Load())
		require.EqualValues(t, 3, testutil.ToFloat64(client.metrics.fallbackRuns.WithLabelValues(fallbackBuildFailed)))
		require.Zero(t, testutil.ToFloat64(client.metrics.fallbackRuns.WithLabelValues(fallbackRejected)))
	})

	t.Run("stops the call of an instance that answers for a run that the request does not have before it tries the next owner", func(t *testing.T) {
		stopped := make(chan struct{})
		confused := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			if err := stream.Send(&resolverpb.ResolveRunsResponse{RunIndex: 99}); err != nil {
				return err
			}
			<-stream.Context().Done()
			close(stopped)
			return stream.Context().Err()
		}}
		healthyService := fixture.newService(t, serverCfg)
		healthy := &scriptedServer{handle: func(req *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				return status.Error(codes.Internal, "the client left the call of the confused instance open")
			}
			return healthyService.ResolveRuns(req, stream)
		}}
		confusedAddr, healthyAddr := startScripted(t, confused), startScripted(t, healthy)
		client := newTestClient(t, ClientConfig{}, twoOwners(confusedAddr, healthyAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireResolved(t, results)
	})

	t.Run("tries every owner in order when the earlier owners fail", func(t *testing.T) {
		first, second, third := failing(codes.Unavailable), failing(codes.Unavailable), realServer(t)
		firstAddr, secondAddr, thirdAddr := startScripted(t, first), startScripted(t, second), startScripted(t, third)
		client := newTestClient(t, ClientConfig{}, &staticRing{
			all:    []string{firstAddr, secondAddr, thirdAddr},
			owners: func(uint32) []string { return []string{firstAddr, secondAddr, thirdAddr} },
		})

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireResolved(t, results)
		require.EqualValues(t, 1, first.calls.Load())
		require.EqualValues(t, 1, second.calls.Load())
		require.EqualValues(t, 1, third.calls.Load())
	})

	t.Run("asks the metastore to read the runs when all three owners fail", func(t *testing.T) {
		first, second, third := failing(codes.Unavailable), failing(codes.Unavailable), failing(codes.ResourceExhausted)
		firstAddr, secondAddr, thirdAddr := startScripted(t, first), startScripted(t, second), startScripted(t, third)
		client := newTestClient(t, ClientConfig{}, &staticRing{
			all:    []string{firstAddr, secondAddr, thirdAddr},
			owners: func(uint32) []string { return []string{firstAddr, secondAddr, thirdAddr} },
		})

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireFallback(t, results)
		require.EqualValues(t, 1, first.calls.Load())
		require.EqualValues(t, 1, second.calls.Load())
		require.EqualValues(t, 1, third.calls.Load())
	})

	t.Run("tries the next owner when a call sends no message for longer than the idle timeout", func(t *testing.T) {
		slow := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			<-stream.Context().Done()
			return stream.Context().Err()
		}}
		healthy := realServer(t)
		slowAddr, healthyAddr := startScripted(t, slow), startScripted(t, healthy)
		client := newTestClient(t, ClientConfig{CallIdleTimeout: idleTimeout}, twoOwners(slowAddr, healthyAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireResolved(t, results)
		require.EqualValues(t, 1, slow.calls.Load())
	})

	t.Run("counts a call that goes idle as a failure of the instance", func(t *testing.T) {
		slow := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			<-stream.Context().Done()
			return stream.Context().Err()
		}}
		addr := startScripted(t, slow)
		client := newTestClient(t, ClientConfig{CallIdleTimeout: idleTimeout, BreakerFailures: 1, BreakerOpenFor: time.Hour},
			&staticRing{all: []string{addr}, owners: func(uint32) []string { return []string{addr} }})

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireFallback(t, results)
		require.False(t, client.breakers.allow(addr))
	})

	t.Run("does not time out a call that keeps sending messages for longer than the idle timeout", func(t *testing.T) {
		gap := idleTimeout / 3
		steady := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			for run := range uint32(3) {
				select {
				case <-time.After(gap):
				case <-stream.Context().Done():
					return stream.Context().Err()
				}
				if err := stream.Send(message(run, 1, section(0, 1))); err != nil {
					return err
				}
			}
			return nil
		}}
		addr := startScripted(t, steady)
		client := newTestClient(t, ClientConfig{CallIdleTimeout: idleTimeout}, &staticRing{all: []string{addr}, owners: func(uint32) []string { return []string{addr} }})

		start := time.Now()
		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		require.Len(t, results, len(fixture.runs))
		for i, result := range results {
			require.False(t, result.Fallback, "run %d", i)
		}
		require.Greater(t, time.Since(start), idleTimeout, "the call ran longer than the idle timeout")
		require.EqualValues(t, 1, steady.calls.Load())
	})

	t.Run("tells which runs the cache of the instance answered", func(t *testing.T) {
		withCache := func(run uint32, result resolverpb.CacheResult) *resolverpb.ResolveRunsResponse {
			response := message(run, 1, section(0, 1))
			response.CacheResult = result
			return response
		}
		owner := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			return sendAll(stream, withCache(0, resolverpb.CACHE_RESULT_HIT), withCache(1, resolverpb.CACHE_RESULT_UNCACHED))
		}}
		addr := startScripted(t, owner)
		client := newTestClient(t, ClientConfig{}, &staticRing{all: []string{addr}, owners: func(uint32) []string { return []string{addr} }})

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs[:2])
		require.NoError(t, err)

		require.True(t, results[0].FromCache)
		require.False(t, results[1].FromCache)
	})

	t.Run("treats a cache result that the client does not know as a read without the cache", func(t *testing.T) {
		withCache := func(run uint32, result resolverpb.CacheResult) *resolverpb.ResolveRunsResponse {
			response := message(run, 1, section(0, 1))
			response.CacheResult = result
			return response
		}
		owner := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			return sendAll(stream, withCache(0, resolverpb.CACHE_RESULT_MISS_JOINED), withCache(1, resolverpb.CACHE_RESULT_MISS_FILLED), withCache(2, resolverpb.CacheResult(42)))
		}}
		addr := startScripted(t, owner)
		client := newTestClient(t, ClientConfig{}, &staticRing{all: []string{addr}, owners: func(uint32) []string { return []string{addr} }})

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		require.True(t, results[0].FromCache)
		require.True(t, results[1].FromCache)
		require.False(t, results[2].FromCache)
	})

	t.Run("ends the call of an instance when the caller stops reading the results", func(t *testing.T) {
		stopped := make(chan struct{})
		owner := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			if err := sendAll(stream, message(0, 1, section(0, 1)), message(1, 1, section(0, 1))); err != nil {
				return err
			}
			<-stream.Context().Done()
			close(stopped)
			return stream.Context().Err()
		}}
		addr := startScripted(t, owner)
		client := newTestClient(t, ClientConfig{}, &staticRing{all: []string{addr}, owners: func(uint32) []string { return []string{addr} }})

		for result, err := range client.ResolveRuns(fixture.ctx, fixture.request, fixture.runs[:2]) {
			require.NoError(t, err)
			require.False(t, result.Fallback)
			break
		}

		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("the client left the call open after the caller stopped reading")
		}
	})

	t.Run("turns a panic of the ring into an error", func(t *testing.T) {
		client := newTestClient(t, ClientConfig{}, &staticRing{owners: func(uint32) []string { panic("boom") }})

		_, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.EqualError(t, err, "calling the resolver: boom")
	})

	t.Run("asks the metastore to read a run that is too large for one request", func(t *testing.T) {
		original := maxRequestEntries
		maxRequestEntries = 0
		t.Cleanup(func() { maxRequestEntries = original })

		owner := realServer(t)
		addr := startScripted(t, owner)
		client := newTestClient(t, ClientConfig{}, &staticRing{all: []string{addr}, owners: func(uint32) []string { return []string{addr} }})

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireFallback(t, results)
		require.Zero(t, owner.calls.Load())
		require.EqualValues(t, 3, testutil.ToFloat64(client.metrics.fallbackRuns.WithLabelValues(fallbackTooLarge)))
	})

	t.Run("counts a stream that ends without an answer for every run as a failure of the instance", func(t *testing.T) {
		incomplete := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			return sendAll(stream, message(0, 2, section(0, 1)))
		}}
		healthy := realServer(t)
		incompleteAddr, healthyAddr := startScripted(t, incomplete), startScripted(t, healthy)
		client := newTestClient(t, ClientConfig{BreakerFailures: 1, BreakerOpenFor: time.Hour}, twoOwners(incompleteAddr, healthyAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		require.Len(t, results, 3)
		require.False(t, client.breakers.allow(incompleteAddr))
	})

	t.Run("splits the runs of a large request over several calls to one owner", func(t *testing.T) {
		original := maxRequestEntries
		maxRequestEntries = 1
		t.Cleanup(func() { maxRequestEntries = original })

		owner := realServer(t)
		addr := startScripted(t, owner)
		client := newTestClient(t, ClientConfig{}, &staticRing{all: []string{addr}, owners: func(uint32) []string { return []string{addr} }})

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireResolved(t, results)
		require.EqualValues(t, len(fixture.runs), owner.calls.Load(), "one call for each index object")
	})

	t.Run("retries on the next owner the runs of the calls that did not run after one call failed", func(t *testing.T) {
		original := maxRequestEntries
		maxRequestEntries = 1
		t.Cleanup(func() { maxRequestEntries = original })

		firstService := fixture.newService(t, serverCfg)
		var firstCalls atomic.Int32
		flaky := &scriptedServer{handle: func(req *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			if firstCalls.Inc() == 1 {
				return firstService.ResolveRuns(req, stream)
			}
			return status.Error(codes.Unavailable, "the instance failed after the first call")
		}}
		var retried atomic.Int32
		healthyService := fixture.newService(t, serverCfg)
		healthy := &scriptedServer{handle: func(req *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			retried.Add(int32(len(req.Runs)))
			return healthyService.ResolveRuns(req, stream)
		}}
		flakyAddr, healthyAddr := startScripted(t, flaky), startScripted(t, healthy)
		client := newTestClient(t, ClientConfig{}, twoOwners(flakyAddr, healthyAddr))

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireResolved(t, results)
		require.EqualValues(t, 2, flaky.calls.Load(), "the first call worked and the second failed, so the third did not run")
		require.EqualValues(t, 2, retried.Load())
	})

	t.Run("asks the metastore to read the runs when the ring fails to find owners", func(t *testing.T) {
		client := newTestClient(t, ClientConfig{}, &staticRing{err: ring.ErrEmptyRing})

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireFallback(t, results)
		require.EqualValues(t, 3, testutil.ToFloat64(client.metrics.fallbackRuns.WithLabelValues(fallbackRingError)))
	})

	t.Run("asks the metastore to read the runs that the ring has no owner for", func(t *testing.T) {
		client := newTestClient(t, ClientConfig{}, &staticRing{owners: func(uint32) []string { return nil }})

		results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
		require.NoError(t, err)

		requireFallback(t, results)
		require.EqualValues(t, 3, testutil.ToFloat64(client.metrics.fallbackRuns.WithLabelValues(fallbackNoOwner)))
	})

	t.Run("skips an instance after it failed several calls in a row, until the breaker closes", func(t *testing.T) {
		broken, healthy := failing(codes.Unavailable), realServer(t)
		brokenAddr, healthyAddr := startScripted(t, broken), startScripted(t, healthy)
		client := newTestClient(t, ClientConfig{BreakerFailures: 2, BreakerOpenFor: time.Hour}, twoOwners(brokenAddr, healthyAddr))

		for range 4 {
			results, err := collect(fixture.ctx, client, fixture.request, fixture.runs)
			require.NoError(t, err)
			require.Len(t, results, 3)
		}
		require.EqualValues(t, 2, broken.calls.Load(), "the breaker opened after the second failure")
		require.EqualValues(t, 4, healthy.calls.Load())
	})

	t.Run("does not count the calls that the caller ends as failures of the instance", func(t *testing.T) {
		entered := make(chan struct{}, 8)
		slow := &scriptedServer{handle: func(_ *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
			entered <- struct{}{}
			<-stream.Context().Done()
			return stream.Context().Err()
		}}
		addr := startScripted(t, slow)
		client := newTestClient(t, ClientConfig{BreakerFailures: 2, BreakerOpenFor: time.Hour}, &staticRing{all: []string{addr}, owners: func(uint32) []string { return []string{addr} }})

		for range 4 {
			ctx, cancel := context.WithCancel(fixture.ctx)
			go func() {
				<-entered
				cancel()
			}()
			_, err := collect(ctx, client, fixture.request, fixture.runs)
			require.ErrorIs(t, err, context.Canceled)
		}

		require.True(t, client.breakers.allow(addr))
		require.EqualValues(t, 4, slow.calls.Load())
	})

	t.Run("ends with the error of the context when the caller gave up", func(t *testing.T) {
		healthy := realServer(t)
		addr := startScripted(t, healthy)
		client := newTestClient(t, ClientConfig{}, &staticRing{all: []string{addr}, owners: func(uint32) []string { return []string{addr} }})

		canceled, cancel := context.WithCancel(fixture.ctx)
		cancel()

		_, err := collect(canceled, client, fixture.request, fixture.runs)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("fails a request without a tenant", func(t *testing.T) {
		client := newTestClient(t, ClientConfig{}, &staticRing{owners: func(uint32) []string { return nil }})

		_, err := collect(t.Context(), client, fixture.request, fixture.runs)
		require.Error(t, err)
	})
}

func TestChunksOf(t *testing.T) {
	runs := [][]metastore.IndexEntry{make([]metastore.IndexEntry, 2), make([]metastore.IndexEntry, 2), make([]metastore.IndexEntry, 5)}

	t.Run("keeps runs together while they fit the limit", func(t *testing.T) {
		require.Equal(t, [][]int{{0, 1}, {2}}, chunksOf(runs, []int{0, 1, 2}, 4))
	})

	t.Run("splits when the next run would exceed the limit", func(t *testing.T) {
		require.Equal(t, [][]int{{0}, {1}, {2}}, chunksOf(runs, []int{0, 1, 2}, 3))
	})

	t.Run("gives a run that exceeds the limit a chunk of its own", func(t *testing.T) {
		require.Equal(t, [][]int{{2}, {0, 1}}, chunksOf(runs, []int{2, 0, 1}, 4))
	})

	t.Run("returns no chunk for no run", func(t *testing.T) {
		require.Empty(t, chunksOf(runs, nil, 4))
	})
}

func TestBreakerSet(t *testing.T) {
	now := time.Unix(1000, 0)
	newBreaker := func() *breakerSet {
		return newBreakerSet(2, time.Minute, func() time.Time { return now })
	}

	t.Run("opens after the consecutive failures and closes after the open time", func(t *testing.T) {
		breaker := newBreaker()
		breaker.recordFailure("a")
		require.True(t, breaker.allow("a"))
		breaker.recordFailure("a")
		require.False(t, breaker.allow("a"))
		require.True(t, breaker.allow("b"), "another instance stays open")

		now = now.Add(time.Minute)
		require.True(t, breaker.allow("a"))
	})

	t.Run("counts only failures in a row", func(t *testing.T) {
		breaker := newBreaker()
		breaker.recordFailure("a")
		breaker.recordSuccess("a")
		breaker.recordFailure("a")
		require.True(t, breaker.allow("a"))
	})

	t.Run("never opens when it has no failure threshold", func(t *testing.T) {
		breaker := newBreakerSet(0, time.Minute, time.Now)
		for range 10 {
			breaker.recordFailure("a")
		}
		require.True(t, breaker.allow("a"))
	})

	t.Run("counts a call that fails for a reason of the instance", func(t *testing.T) {
		breaker := newBreaker()
		for range 2 {
			require.Equal(t, "error", breaker.record(t.Context(), "a", status.Error(codes.Unavailable, "down")))
		}
		require.False(t, breaker.allow("a"))
	})

	t.Run("does not count a call that the caller ended", func(t *testing.T) {
		breaker := newBreaker()
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		for range 5 {
			require.Equal(t, "canceled", breaker.record(canceled, "a", status.Error(codes.Canceled, "canceled")))
		}
		require.True(t, breaker.allow("a"))
	})

	t.Run("treats a request that the instance rejects as a sign that the instance works", func(t *testing.T) {
		breaker := newBreaker()
		breaker.recordFailure("a")
		breaker.record(t.Context(), "a", status.Error(codes.InvalidArgument, "bad matcher"))
		breaker.recordFailure("a")
		require.True(t, breaker.allow("a"), "the rejected request reset the count")
	})

	t.Run("treats a corrupt index as a sign that the instance works", func(t *testing.T) {
		breaker := newBreaker()
		breaker.recordFailure("a")
		breaker.record(t.Context(), "a", status.Error(codes.DataLoss, "corrupt index"))
		breaker.recordFailure("a")
		require.True(t, breaker.allow("a"), "the corrupt index reset the count")
	})

	t.Run("counts a failed precondition that does not come from the protocol version", func(t *testing.T) {
		breaker := newBreaker()
		for range 2 {
			require.Equal(t, "error", breaker.record(t.Context(), "a", status.Error(codes.FailedPrecondition, "cluster mismatch")))
		}
		require.False(t, breaker.allow("a"))
	})

	t.Run("treats a protocol version mismatch as a sign that the instance works", func(t *testing.T) {
		breaker := newBreaker()
		breaker.recordFailure("a")
		breaker.record(t.Context(), "a", fmt.Errorf("%w: %w", errProtocolMismatch, status.Error(codes.FailedPrecondition, "version")))
		breaker.recordFailure("a")
		require.True(t, breaker.allow("a"), "the mismatch reset the count")
	})

	t.Run("clears the earlier failures after the first success", func(t *testing.T) {
		breaker := newBreaker()
		breaker.recordFailure("a")
		breaker.recordFailure("a")
		now = now.Add(time.Minute)
		require.Equal(t, "success", breaker.record(t.Context(), "a", nil))
		breaker.recordFailure("a")
		require.True(t, breaker.allow("a"))
	})
}

// scriptedServer is a resolver server that answers as its function says. It counts its calls.
type scriptedServer struct {
	resolverpb.UnimplementedDataObjResolverServer

	calls  atomic.Int32
	handle func(*resolverpb.ResolveRunsRequest, resolverpb.DataObjResolver_ResolveRunsServer) error
}

func (s *scriptedServer) ResolveRuns(req *resolverpb.ResolveRunsRequest, stream resolverpb.DataObjResolver_ResolveRunsServer) error {
	s.calls.Add(1)
	return s.handle(req, stream)
}

func startScripted(t *testing.T, server *scriptedServer) string {
	t.Helper()
	return startServer(t, server, grpcAuth())
}

// section returns a section of the data object "data" with the given stream ID deltas.
func section(index int64, deltas ...uint64) *resolverpb.SectionStreams {
	return &resolverpb.SectionStreams{LogsSectionIndex: index, StreamIdDeltas: deltas}
}

// message returns a response message of a run. readRows is set on the first message of a run only.
func message(run uint32, readRows uint64, sections ...*resolverpb.SectionStreams) *resolverpb.ResolveRunsResponse {
	return &resolverpb.ResolveRunsResponse{RunIndex: run, DataObjectPaths: []string{"data"}, Sections: sections, ReadRows: readRows}
}

func sendAll(stream resolverpb.DataObjResolver_ResolveRunsServer, messages ...*resolverpb.ResolveRunsResponse) error {
	for _, m := range messages {
		if err := stream.Send(m); err != nil {
			return err
		}
	}
	return nil
}

// newTestClient starts a client that finds its owners in r. It takes the gRPC settings from the flag
// defaults.
func newTestClient(t *testing.T, cfg ClientConfig, r ring.ReadRing) *Client {
	t.Helper()

	defaults := ClientConfig{}
	defaults.RegisterFlagsWithPrefix("test.", flag.NewFlagSet("test", flag.ContinueOnError))
	cfg.GRPCClientConfig = defaults.GRPCClientConfig

	client, err := NewClient(cfg, r, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(t.Context(), client))
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), client)) })
	return client
}

// collect runs a request and returns the results by the index of the run.
func collect(ctx context.Context, client *Client, req metastore.SectionsRequest, runs [][]metastore.IndexEntry) (map[int]metastore.RemoteRunResult, error) {
	results := map[int]metastore.RemoteRunResult{}
	for result, err := range client.ResolveRuns(ctx, req, runs) {
		if err != nil {
			return nil, err
		}
		if _, repeated := results[result.RunIndex]; repeated {
			return nil, errors.New("a run answered twice")
		}
		results[result.RunIndex] = result
	}
	return results, nil
}

// countedRuns returns the runs that the client counted, whatever their cache result.
func countedRuns(client *Client) float64 {
	var total float64
	for _, label := range []string{
		metastore.CacheResultHit.String(),
		metastore.CacheResultMissJoined.String(),
		metastore.CacheResultMissFilled.String(),
		metastore.CacheResultUncached.String(),
		"unknown",
	} {
		total += testutil.ToFloat64(client.metrics.runs.WithLabelValues(label))
	}
	return total
}
