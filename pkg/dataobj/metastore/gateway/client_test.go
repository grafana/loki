package gateway

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/dataobj/objtest"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/util/httpreq"
	serverutil "github.com/grafana/loki/v3/pkg/util/server"
	utiltest "github.com/grafana/loki/v3/pkg/util/test"
)

// waitTimeout bounds a wait for the client to react, so a regression fails the test and does not
// hang it.
const waitTimeout = 10 * time.Second

var testSectionsRequest = metastore.SectionsRequest{
	Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
}

func TestClient_SectionsFromIndexRuns(t *testing.T) {
	t.Run("returns the sections of each run from its first owner", func(t *testing.T) {
		addrA, pathsA := serveRecordingGateway(t)
		addrB, pathsB := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrB)
		r.setOwners("index-1", addrB, addrA)
		r.setOwners("index-2", addrA)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0", "index-1", "index-2")))

		require.NoError(t, err)
		require.Len(t, answers, 3)
		for _, path := range []string{"index-0", "index-1", "index-2"} {
			requireSameDescriptors(t, []metastore.SectionStreams{sectionOf("section-of-" + path)}, answers[path])
		}
		require.ElementsMatch(t, []string{"index-0", "index-2"}, pathsA())
		require.ElementsMatch(t, []string{"index-1"}, pathsB())
	})

	t.Run("sends the query tags of the request to the gateway", func(t *testing.T) {
		tags := make(chan string, 1)
		resolver := resolverFunc(func(ctx context.Context, _ metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
			tags <- httpreq.ExtractQueryTagsFromContext(ctx)
			return []metastore.SectionStreams{sectionOf("section-of-" + run[0].Path)}, 1, nil
		})
		addr := utiltest.StartGRPCServer(t, func(s *grpc.Server) {
			gatewaypb.RegisterDataObjMetastoreGatewayServer(s, NewServer(resolver, prometheus.NewRegistry()))
		}, grpc.ChainStreamInterceptor(serverutil.StreamServerQueryTagsInterceptor))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addr)
		client := newTestClient(t, r)

		_, err := collect(t, client.SectionsFromIndexRuns(httpreq.InjectQueryTags(tenantContext(t), "source=test,bloom-mode=lazy"), testSectionsRequest, runsOf("index-0")))

		require.NoError(t, err)
		require.Equal(t, "source=test,bloom-mode=lazy", <-tags)
	})

	t.Run("sends no query tags to the gateway for a request without tags", func(t *testing.T) {
		tags := make(chan string, 1)
		resolver := resolverFunc(func(ctx context.Context, _ metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
			tags <- httpreq.ExtractQueryTagsFromContext(ctx)
			return []metastore.SectionStreams{sectionOf("section-of-" + run[0].Path)}, 1, nil
		})
		addr := utiltest.StartGRPCServer(t, func(s *grpc.Server) {
			gatewaypb.RegisterDataObjMetastoreGatewayServer(s, NewServer(resolver, prometheus.NewRegistry()))
		}, grpc.ChainStreamInterceptor(serverutil.StreamServerQueryTagsInterceptor))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addr)
		client := newTestClient(t, r)

		_, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.NoError(t, err)
		require.Empty(t, <-tags)
	})

	t.Run("returns the sections of a run that takes several messages in the order of the messages", func(t *testing.T) {
		sections := wideSections("obj-wide", 3)
		addr := serveGateway(t, NewServer(resolverFunc(func(context.Context, metastore.SectionsRequest, metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
			return sections, 1, nil
		}), prometheus.NewRegistry()))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addr)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.NoError(t, err)
		require.Len(t, answers, 1)
		requireSameDescriptors(t, sections, answers["index-0"])
	})

	t.Run("sends the next owner the runs that the first owner does not answer, and keeps the runs that it answered", func(t *testing.T) {
		addrA := serveGateway(t, fakeGateway(func(req *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
			for position, run := range req.IndexRuns {
				response := toProtoSectionsResponses(position, []metastore.SectionStreams{sectionOf("section-of-" + run.IndexEntries[0].Path)}, maxResponseMessageBytes)[0]
				if err := stream.Send(response); err != nil {
					return err
				}
				if position == 1 {
					break
				}
			}
			return status.Error(codes.Unavailable, "the gateway fails inside its second run")
		}))
		addrB, pathsB := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrB)
		r.setOwners("index-1", addrA, addrB)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0", "index-1")))

		require.NoError(t, err)
		require.Len(t, answers, 2)
		for name, sections := range answers {
			require.Len(t, sections, 1, "run %s", name)
		}
		require.Equal(t, []string{"index-1"}, pathsB(), "the second owner got only the run that the first one did not answer")
		require.Equal(t, 1.0, testutil.ToFloat64(client.requests.WithLabelValues("error")))
		require.Equal(t, 1.0, testutil.ToFloat64(client.requests.WithLabelValues("success")))
	})

	t.Run("drops the part of a run that arrived before the call failed", func(t *testing.T) {
		addrA := serveGateway(t, fakeGateway(func(_ *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
			for _, response := range toProtoSectionsResponses(0, []metastore.SectionStreams{sectionOf("partial-1"), sectionOf("partial-2")}, 1) {
				if err := stream.Send(response); err != nil {
					return err
				}
			}
			return status.Error(codes.Unavailable, "the gateway fails inside the run")
		}))
		addrB, _ := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrB)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.NoError(t, err)
		require.Len(t, answers, 1)
		requireSameDescriptors(t, []metastore.SectionStreams{sectionOf("section-of-index-0")}, answers["index-0"])
	})

	t.Run("returns an error that names the run when every owner fails", func(t *testing.T) {
		var addrs []string
		for range 3 {
			addrs = append(addrs, serveGateway(t, NewServer(failingResolver(errors.New("boom")), prometheus.NewRegistry())))
		}
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrs...)
		client := newTestClient(t, r)
		ctx, cancel := context.WithTimeout(tenantContext(t), waitTimeout)
		defer cancel()

		answers, err := collect(t, client.SectionsFromIndexRuns(ctx, testSectionsRequest, runsOf("index-0")))

		require.ErrorContains(t, err, "none of the 3 metastore gateways of the index run index-0 is left, and the last one at "+addrs[2]+" failed")
		require.ErrorContains(t, err, "boom")
		require.Empty(t, answers)
		require.Equal(t, 3.0, testutil.ToFloat64(client.requests.WithLabelValues("error")))
	})

	t.Run("returns an error without calling the next owner when a gateway rejects the request", func(t *testing.T) {
		addrA := serveGateway(t, NewServer(failingResolver(fmt.Errorf("%w: no matcher", metastore.ErrInvalidRequest)), prometheus.NewRegistry()))
		addrB, pathsB := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrB)
		client := newTestClient(t, r)

		_, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.ErrorContains(t, err, "the metastore gateway at "+addrA+" cannot answer the request, and the next owner would fail the same way")
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.Equal(t, 1.0, testutil.ToFloat64(client.requests.WithLabelValues("error")))
		require.Empty(t, pathsB())
	})

	t.Run("returns an error without calling the next owner when a gateway finds a corrupt index", func(t *testing.T) {
		addrA := serveGateway(t, NewServer(failingResolver(fmt.Errorf("resolving run: %w", metastore.ErrCorruptIndex)), prometheus.NewRegistry()))
		addrB, pathsB := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrB)
		client := newTestClient(t, r)

		_, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.ErrorContains(t, err, "the metastore gateway at "+addrA+" cannot answer the request, and the next owner would fail the same way")
		require.Equal(t, codes.DataLoss, status.Code(err))
		require.Empty(t, pathsB())
	})

	t.Run("returns an error without calling the next owner when a gateway speaks another protocol version", func(t *testing.T) {
		addrA := serveGateway(t, fakeGateway(func(_ *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
			stream.SetTrailer(metadata.Pairs(ProtocolMismatchTrailer, "2"))
			return status.Error(codes.FailedPrecondition, "another protocol version")
		}))
		addrB, pathsB := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrB)
		client := newTestClient(t, r)

		_, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.ErrorIs(t, err, errProtocolMismatch)
		require.Empty(t, pathsB())
	})

	t.Run("sends a run to the next owner when a gateway fails the precondition without the protocol mismatch trailer", func(t *testing.T) {
		addrA := serveGateway(t, fakeGateway(func(*gatewaypb.SectionsFromIndexRunsRequest, gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
			return status.Error(codes.FailedPrecondition, "the cluster validation failed")
		}))
		addrB, _ := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrB)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.NoError(t, err)
		require.Len(t, answers["index-0"], 1)
	})

	t.Run("returns an error when the gateway answers with a run position that the call lacks", func(t *testing.T) {
		addr := serveGateway(t, fakeGateway(func(_ *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
			return stream.Send(toProtoSectionsResponses(7, []metastore.SectionStreams{sectionOf("section")}, maxResponseMessageBytes)[0])
		}))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addr)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.ErrorContains(t, err, "the metastore gateway answered for the index run at position 7, which is out of bounds for a call of 1 index runs")
		require.Empty(t, answers)
	})

	t.Run("returns the finished runs and then an error when the gateway answers a finished run again", func(t *testing.T) {
		addr := serveGateway(t, fakeGateway(func(_ *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
			for _, position := range []int{0, 1, 0} {
				if err := stream.Send(toProtoSectionsResponses(position, []metastore.SectionStreams{sectionOf("section")}, maxResponseMessageBytes)[0]); err != nil {
					return err
				}
			}
			return nil
		}))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addr)
		r.setOwners("index-1", addr)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0", "index-1")))

		require.ErrorContains(t, err, "the metastore gateway answered the index run at position 0 twice")
		require.Len(t, answers, 1)
		require.Len(t, answers["index-0"], 1)
	})

	t.Run("returns an error when the gateway ends the response without an answer for the run", func(t *testing.T) {
		addr := serveGateway(t, fakeGateway(func(*gatewaypb.SectionsFromIndexRunsRequest, gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
			return nil
		}))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addr)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.ErrorContains(t, err, "the metastore gateway ended the call without an answer for the index run at position 0")
		require.Empty(t, answers)
		require.Equal(t, 1.0, testutil.ToFloat64(client.requests.WithLabelValues("error")))
		require.Zero(t, testutil.ToFloat64(client.requests.WithLabelValues("success")))
	})

	t.Run("returns nothing for a run in which the gateway finds no section", func(t *testing.T) {
		addr := serveGateway(t, NewServer(resolverFunc(func(_ context.Context, _ metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
			if run[0].Path == "index-0" {
				return nil, 0, nil
			}
			return []metastore.SectionStreams{sectionOf("section-of-" + run[0].Path)}, 1, nil
		}), prometheus.NewRegistry()))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addr)
		r.setOwners("index-1", addr)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0", "index-1")))

		require.NoError(t, err)
		require.Len(t, answers, 1)
		require.Len(t, answers["index-1"], 1)
		require.Equal(t, 1.0, testutil.ToFloat64(client.requests.WithLabelValues("success")))
	})

	t.Run("sends a run to the next owner when the first owner answers with a section that does not decode", func(t *testing.T) {
		addrA := serveGateway(t, fakeGateway(func(_ *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
			return stream.Send(&gatewaypb.SectionsFromIndexRunsResponse{
				IndexRunPosition: 0,
				Sections:         []*gatewaypb.SectionStreams{{DataObjectPath: "obj", LogsSectionIndex: 1, StreamIds: []uint64{3, 2}}},
			})
		}))
		addrB, _ := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrB)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.NoError(t, err)
		require.Len(t, answers, 1)
		requireSameDescriptors(t, []metastore.SectionStreams{sectionOf("section-of-index-0")}, answers["index-0"])
	})

	t.Run("does not use again a gateway that failed for another run", func(t *testing.T) {
		var callsToA atomic.Int32
		failingGateway := func(counter *atomic.Int32) string {
			return serveGateway(t, fakeGateway(func(*gatewaypb.SectionsFromIndexRunsRequest, gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
				if counter != nil {
					counter.Inc()
				}
				return status.Error(codes.Unavailable, "the gateway is down")
			}))
		}
		addrA := failingGateway(&callsToA)
		addrB := failingGateway(nil)
		addrC, pathsC := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrC)
		r.setOwners("index-1", addrB, addrA, addrC)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0", "index-1")))

		require.NoError(t, err)
		require.Len(t, answers, 2)
		require.Equal(t, int32(1), callsToA.Load(), "the second owner of the second run failed for the first run")
		require.ElementsMatch(t, []string{"index-0", "index-1"}, pathsC())
	})

	t.Run("uses again a gateway that failed in an earlier resolution", func(t *testing.T) {
		var callsToA atomic.Int32
		addrA := serveGateway(t, fakeGateway(func(_ *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
			if callsToA.Inc() == 1 {
				return status.Error(codes.Unavailable, "the gateway is restarting")
			}
			return stream.Send(toProtoSectionsResponses(0, []metastore.SectionStreams{sectionOf("section-of-index-0")}, maxResponseMessageBytes)[0])
		}))
		addrB, pathsB := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrB)
		client := newTestClient(t, r)

		for range 2 {
			answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))
			require.NoError(t, err)
			require.Len(t, answers, 1)
		}

		require.Equal(t, int32(2), callsToA.Load(), "the second resolution sent its run to the first owner again")
		require.Equal(t, []string{"index-0"}, pathsB(), "only the first resolution used the second owner")
	})

	t.Run("returns an error when the rounds do not end", func(t *testing.T) {
		client := newTestClient(t, &changingRing{})
		ctx, cancel := context.WithTimeout(tenantContext(t), waitTimeout)
		defer cancel()

		answers, err := collect(t, client.SectionsFromIndexRuns(ctx, testSectionsRequest, runsOf("index-0")))

		require.EqualError(t, err, fmt.Sprintf("the resolution did not end after %d rounds, and 1 index runs have no answer", maxRounds))
		require.Empty(t, answers)
	})

	t.Run("looks the owners up in the ring again for each round", func(t *testing.T) {
		r := &stubRing{owners: map[uint32][]string{}}
		addrB, pathsB := serveRecordingGateway(t)
		addrC, pathsC := serveRecordingGateway(t)
		var addrA string
		addrA = serveGateway(t, fakeGateway(func(*gatewaypb.SectionsFromIndexRunsRequest, gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
			r.setOwners("index-0", addrA, addrC)
			return status.Error(codes.Unavailable, "the gateway is down")
		}))
		r.setOwners("index-0", addrA, addrB)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.NoError(t, err)
		require.Len(t, answers, 1)
		require.Equal(t, []string{"index-0"}, pathsC())
		require.Empty(t, pathsB())
	})

	t.Run("sends a run to the next owner when the first owner is not reachable", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		unreachable := listener.Addr().String()
		require.NoError(t, listener.Close())
		addrB, pathsB := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", unreachable, addrB)
		client := newTestClient(t, r)
		ctx, cancel := context.WithTimeout(tenantContext(t), waitTimeout)
		defer cancel()

		answers, err := collect(t, client.SectionsFromIndexRuns(ctx, testSectionsRequest, runsOf("index-0")))

		require.NoError(t, err)
		require.Len(t, answers, 1)
		require.Equal(t, []string{"index-0"}, pathsB())
	})

	t.Run("sends each run to its next owner, round after round, until an owner answers it", func(t *testing.T) {
		addrA := serveGateway(t, NewServer(failingResolver(errors.New("boom")), prometheus.NewRegistry()))
		addrB := serveGateway(t, NewServer(failingResolver(errors.New("boom")), prometheus.NewRegistry()))
		addrC, pathsC := serveRecordingGateway(t)
		addrD, pathsD := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrB, addrC)
		r.setOwners("index-1", addrA, addrD)
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0", "index-1")))

		require.NoError(t, err)
		require.Len(t, answers, 2)
		require.Equal(t, []string{"index-0"}, pathsC())
		require.Equal(t, []string{"index-1"}, pathsD())
	})

	t.Run("returns an error that names the run when one run has no owner left and another run still has one", func(t *testing.T) {
		addrA := serveGateway(t, NewServer(failingResolver(errors.New("boom")), prometheus.NewRegistry()))
		addrB, _ := serveRecordingGateway(t)
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrA, addrB)
		r.setOwners("index-1", addrA)
		client := newTestClient(t, r)

		_, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0", "index-1")))

		require.ErrorContains(t, err, "none of the 1 metastore gateways of the index run index-1 is left")
	})

	t.Run("returns an error when the ring has no owner for a run", func(t *testing.T) {
		client := newTestClient(t, &stubRing{owners: map[uint32][]string{}})

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.EqualError(t, err, "the ring has no metastore gateway for the index run index-0")
		require.Empty(t, answers)
	})

	t.Run("returns an error when the ring fails", func(t *testing.T) {
		client := newTestClient(t, &stubRing{err: ring.ErrEmptyRing})

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0", "index-1")))

		require.ErrorIs(t, err, ring.ErrEmptyRing)
		require.ErrorContains(t, err, "find the metastore gateways of the index run index-0 in the ring")
		require.Empty(t, answers)
	})

	t.Run("returns an error without calling the gateway when the request cannot be built", func(t *testing.T) {
		addr, paths := serveRecordingGateway(t)
		mixedRun := []metastore.IndexEntry{
			{Path: "index-0", TableOfContentsPath: "toc", RunID: 1},
			{Path: "index-1", TableOfContentsPath: "toc", RunID: 2},
		}
		r := &stubRing{owners: map[uint32][]string{indexRunRingKey(objtest.Tenant, mixedRun[0]): {addr}}}
		client := newTestClient(t, r)

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, []metastore.IndexRun{mixedRun}))

		require.ErrorIs(t, err, errBuildRequest)
		require.ErrorContains(t, err, "cannot answer the request, and the next owner would fail the same way")
		require.Empty(t, answers)
		require.Empty(t, paths(), "the client made no call")
	})

	t.Run("returns no answer for no runs", func(t *testing.T) {
		client := newTestClient(t, &stubRing{})

		answers, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, nil))

		require.NoError(t, err)
		require.Empty(t, answers)
	})

	t.Run("yields the error of the context when the caller cancels while a gateway answers", func(t *testing.T) {
		running := make(chan struct{})
		addr := serveGateway(t, NewServer(resolverFunc(func(ctx context.Context, _ metastore.SectionsRequest, _ metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
			close(running)
			<-ctx.Done()
			return nil, 0, ctx.Err()
		}), prometheus.NewRegistry()))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addr)
		client := newTestClient(t, r)
		ctx, cancel := context.WithCancel(tenantContext(t))

		go func() {
			<-running
			cancel()
		}()
		answers, err := collect(t, client.SectionsFromIndexRuns(ctx, testSectionsRequest, runsOf("index-0")))

		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, answers)
		require.Equal(t, 1.0, testutil.ToFloat64(client.requests.WithLabelValues("canceled")))
	})

	for _, test := range []struct {
		name  string
		cause error
	}{
		{name: "yields an error that wraps the error of the context and its cause when the cause is another error", cause: errors.New("query timeout reached")},
		{name: "yields an error that wraps the cause when the cause wraps the error of the context", cause: fmt.Errorf("the caller left: %w", context.Canceled)},
	} {
		t.Run(test.name, func(t *testing.T) {
			running := make(chan struct{})
			addr := serveGateway(t, NewServer(resolverFunc(func(ctx context.Context, _ metastore.SectionsRequest, _ metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
				close(running)
				<-ctx.Done()
				return nil, 0, ctx.Err()
			}), prometheus.NewRegistry()))
			r := &stubRing{owners: map[uint32][]string{}}
			r.setOwners("index-0", addr)
			client := newTestClient(t, r)
			ctx, cancel := context.WithCancelCause(tenantContext(t))

			go func() {
				<-running
				cancel(test.cause)
			}()
			_, err := collect(t, client.SectionsFromIndexRuns(ctx, testSectionsRequest, runsOf("index-0")))

			require.ErrorIs(t, err, context.Canceled)
			require.ErrorIs(t, err, test.cause)
		})
	}

	t.Run("stops the calls when the caller leaves the loop after the first answer", func(t *testing.T) {
		slowRunning := make(chan struct{})
		stopped := make(chan struct{})
		addrFast := serveGateway(t, NewServer(resolverFunc(func(ctx context.Context, _ metastore.SectionsRequest, _ metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
			select {
			case <-slowRunning:
			case <-ctx.Done():
			}
			return []metastore.SectionStreams{sectionOf("section-of-index-0")}, 1, nil
		}), prometheus.NewRegistry()))
		addrSlow := serveGateway(t, NewServer(resolverFunc(func(ctx context.Context, _ metastore.SectionsRequest, _ metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
			close(slowRunning)
			<-ctx.Done()
			close(stopped)
			return nil, 0, ctx.Err()
		}), prometheus.NewRegistry()))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addrFast)
		r.setOwners("index-1", addrSlow)
		client := newTestClient(t, r)

		left := make(chan struct{})
		go func() {
			defer close(left)
			for range client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0", "index-1")) {
				break
			}
		}()

		select {
		case <-left:
		case <-time.After(waitTimeout):
			t.Fatal("the sequence did not return after the caller left the loop")
		}
		require.Equal(t, 1.0, testutil.ToFloat64(client.requests.WithLabelValues("canceled")), "the sequence waited for the call to end")
		require.Equal(t, 1.0, testutil.ToFloat64(client.requests.WithLabelValues("success")))
		select {
		case <-stopped:
		case <-time.After(waitTimeout):
			t.Fatal("the call to the slow gateway did not stop")
		}
	})

	t.Run("stops the calls that still run when a run fails", func(t *testing.T) {
		slowRunning := make(chan struct{})
		stopped := make(chan struct{})
		rejecting := serveGateway(t, NewServer(resolverFunc(func(ctx context.Context, _ metastore.SectionsRequest, _ metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
			select {
			case <-slowRunning:
			case <-ctx.Done():
			}
			return nil, 0, fmt.Errorf("%w: no matcher", metastore.ErrInvalidRequest)
		}), prometheus.NewRegistry()))
		slow := serveGateway(t, NewServer(resolverFunc(func(ctx context.Context, _ metastore.SectionsRequest, _ metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
			close(slowRunning)
			<-ctx.Done()
			close(stopped)
			return nil, 0, ctx.Err()
		}), prometheus.NewRegistry()))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", rejecting)
		r.setOwners("index-1", slow)
		client := newTestClient(t, r)

		_, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0", "index-1")))

		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.Equal(t, 1.0, testutil.ToFloat64(client.requests.WithLabelValues("canceled")), "the sequence waited for the call to end")
		select {
		case <-stopped:
		case <-time.After(waitTimeout):
			t.Fatal("the call to the slow gateway did not stop")
		}
	})

	t.Run("yields an error when the context carries no tenant", func(t *testing.T) {
		client := newTestClient(t, &stubRing{})

		answers, err := collect(t, client.SectionsFromIndexRuns(t.Context(), testSectionsRequest, runsOf("index-0")))

		require.ErrorContains(t, err, "extract the org ID")
		require.Empty(t, answers)
	})

	t.Run("sends the request of the caller to the gateway", func(t *testing.T) {
		received := make(chan metastore.SectionsRequest, 1)
		addr := serveGateway(t, NewServer(resolverFunc(func(_ context.Context, req metastore.SectionsRequest, _ metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
			received <- req
			return []metastore.SectionStreams{sectionOf("section")}, 1, nil
		}), prometheus.NewRegistry()))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addr)
		client := newTestClient(t, r)
		req := metastore.SectionsRequest{
			Start: time.Unix(100, 0),
			End:   time.Unix(200, 0),
			Matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "app", "foo"),
				labels.MustNewMatcher(labels.MatchRegexp, "env", "prod.*"),
			},
			Predicates:      []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "abc")},
			StreamHashRange: &streams.HashRange{From: 10, To: 20},
		}

		_, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), req, runsOf("index-0")))

		require.NoError(t, err)
		got := <-received
		require.True(t, req.Start.Equal(got.Start))
		require.True(t, req.End.Equal(got.End))
		require.Equal(t, matcherStrings(req.Matchers), matcherStrings(got.Matchers))
		require.Equal(t, matcherStrings(req.Predicates), matcherStrings(got.Predicates))
		require.Equal(t, req.StreamHashRange, got.StreamHashRange)
	})

	t.Run("calls the gateway with the tenant of the context", func(t *testing.T) {
		var tenant atomic.String
		addr := serveGateway(t, fakeGateway(func(_ *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
			id, err := user.ExtractOrgID(stream.Context())
			if err != nil {
				return err
			}
			tenant.Store(id)
			return stream.Send(toProtoSectionsResponses(0, []metastore.SectionStreams{sectionOf("section")}, maxResponseMessageBytes)[0])
		}))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addr)
		client := newTestClient(t, r)

		_, err := collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.NoError(t, err)
		require.Equal(t, objtest.Tenant, tenant.Load())
	})
}

func TestNewClient(t *testing.T) {
	t.Run("returns an error when the ring config is not valid for a client", func(t *testing.T) {
		cfg := newDefaultConfig()
		cfg.Ring.HeartbeatTimeout = 0

		_, err := NewClient(cfg.Ring, defaultRemoteSectionsResolverConfig(), log.NewNopLogger(), prometheus.NewRegistry())

		require.EqualError(t, err, "create the metastore gateway ring client: "+flagPrefix+"heartbeat-timeout must be greater than 0")
	})

	t.Run("returns an error when the gRPC client config is not valid", func(t *testing.T) {
		resolverCfg := defaultRemoteSectionsResolverConfig()
		resolverCfg.GRPCClientConfig.GRPCCompression = "bogus"

		_, err := NewClient(newDefaultConfig().Ring, resolverCfg, log.NewNopLogger(), prometheus.NewRegistry())

		require.EqualError(t, err, `unsupported compression type: "bogus"`)
	})

	t.Run("applies the gRPC client config to the connections to the gateways", func(t *testing.T) {
		addr := serveGateway(t, NewServer(resolverFunc(func(context.Context, metastore.SectionsRequest, metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
			return wideSections("obj-wide", 1), 1, nil
		}), prometheus.NewRegistry()))
		r := &stubRing{owners: map[uint32][]string{}}
		r.setOwners("index-0", addr)
		cfg := defaultRemoteSectionsResolverConfig()
		cfg.GRPCClientConfig.MaxRecvMsgSize = 1024
		client, err := newClient(cfg, r, log.NewNopLogger(), prometheus.NewRegistry())
		require.NoError(t, err)

		_, err = collect(t, client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")))

		require.ErrorContains(t, err, "received message larger than max")
	})

	t.Run("resolves the sections of a run in the gateway that the ring names", func(t *testing.T) {
		addr, paths := serveRecordingGateway(t)
		_, port, err := net.SplitHostPort(addr)
		require.NoError(t, err)
		portNumber, err := strconv.Atoi(port)
		require.NoError(t, err)

		cfg := newTestConfig(newTestKVStore(t), "gateway-0")
		cfg.Ring.InstancePort = portNumber
		startService(t, newTestGateway(t, cfg, prometheus.NewRegistry()))
		client, err := NewClient(cfg.Ring, defaultRemoteSectionsResolverConfig(), log.NewNopLogger(), prometheus.NewRegistry())
		require.NoError(t, err)
		startService(t, client)

		require.Eventually(t, func() bool {
			for sections, err := range client.SectionsFromIndexRuns(tenantContext(t), testSectionsRequest, runsOf("index-0")) {
				return err == nil && len(sections) == 1
			}
			return false
		}, waitTimeout, 50*time.Millisecond)
		require.Contains(t, paths(), "index-0")
	})

	t.Run("fails when a subservice fails while the client runs", func(t *testing.T) {
		fail := make(chan struct{})
		subservice := services.NewBasicService(nil, func(ctx context.Context) error {
			select {
			case <-fail:
				return errors.New("the ring client failed")
			case <-ctx.Done():
				return nil
			}
		}, nil)
		client, err := newClient(defaultRemoteSectionsResolverConfig(), &stubRing{}, log.NewNopLogger(), prometheus.NewRegistry(), subservice)
		require.NoError(t, err)
		require.NoError(t, services.StartAndAwaitRunning(t.Context(), client))

		close(fail)

		require.Eventually(t, func() bool { return client.State() == services.Failed }, waitTimeout, 10*time.Millisecond)
		require.ErrorContains(t, client.FailureCase(), "the ring client failed")
	})

	t.Run("runs the ring client and the pool until it stops", func(t *testing.T) {
		cfg := newDefaultConfig()
		cfg.Ring.KVStore.Store = "inmemory"

		client, err := NewClient(cfg.Ring, defaultRemoteSectionsResolverConfig(), log.NewNopLogger(), prometheus.NewRegistry())
		require.NoError(t, err)

		require.NoError(t, services.StartAndAwaitRunning(t.Context(), client))
		require.NoError(t, services.StopAndAwaitTerminated(t.Context(), client))
	})
}

// stubRing is a ring that gives each run the owners that a test sets. The client calls only Get and
// GetAllHealthy, so the other methods of the embedded ring panic.
type stubRing struct {
	ring.ReadRing

	// mu guards owners, which a test can change while the client runs.
	mu      sync.Mutex
	owners  map[uint32][]string
	healthy []string
	err     error
}

// setOwners makes addrs the owners of the run that holds the index object at path, in this order.
func (r *stubRing) setOwners(path string, addrs ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.owners[indexRunRingKey(objtest.Tenant, metastore.IndexEntry{Path: path})] = addrs
}

func (r *stubRing) Get(key uint32, _ ring.Operation, _ []ring.InstanceDesc, _, _ []string) (ring.ReplicationSet, error) {
	if r.err != nil {
		return ring.ReplicationSet{}, r.err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	var set ring.ReplicationSet
	for _, addr := range r.owners[key] {
		set.Instances = append(set.Instances, ring.InstanceDesc{Addr: addr})
	}
	return set, nil
}

func (r *stubRing) GetAllHealthy(ring.Operation) (ring.ReplicationSet, error) {
	var set ring.ReplicationSet
	for _, addr := range r.healthy {
		set.Instances = append(set.Instances, ring.InstanceDesc{Addr: addr})
	}
	return set, nil
}

// changingRing is a ring that gives every lookup a new owner that nobody listens on. No round of a
// resolution can answer a run, and no owner is ever left.
type changingRing struct {
	ring.ReadRing

	lookups atomic.Int32
}

func (r *changingRing) Get(uint32, ring.Operation, []ring.InstanceDesc, []string, []string) (ring.ReplicationSet, error) {
	port := r.lookups.Inc()
	return ring.ReplicationSet{Instances: []ring.InstanceDesc{{Addr: fmt.Sprintf("127.0.0.1:%d", port)}}}, nil
}

func (r *changingRing) GetAllHealthy(ring.Operation) (ring.ReplicationSet, error) {
	return ring.ReplicationSet{}, nil
}

// fakeGateway is a gateway server that runs a function for each request.
type fakeGateway func(req *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error

func (f fakeGateway) SectionsFromIndexRuns(req *gatewaypb.SectionsFromIndexRunsRequest, stream gatewaypb.DataObjMetastoreGateway_SectionsFromIndexRunsServer) error {
	return f(req, stream)
}

// newTestClient returns a client that finds owners in r, with the default config of its flags.
func newTestClient(t *testing.T, r ring.ReadRing) *Client {
	t.Helper()

	client, err := newClient(defaultRemoteSectionsResolverConfig(), r, log.NewNopLogger(), prometheus.NewRegistry())
	require.NoError(t, err)
	return client
}

// defaultRemoteSectionsResolverConfig returns the config that the flags default to.
func defaultRemoteSectionsResolverConfig() metastore.RemoteSectionsResolverConfig {
	var cfg metastore.Config
	flagext.DefaultValues(&cfg)
	return cfg.RemoteSectionsResolver
}

// serveGateway serves server on a free local port and returns its address.
func serveGateway(t *testing.T, server gatewaypb.DataObjMetastoreGatewayServer) string {
	t.Helper()

	return utiltest.StartGRPCServer(t, func(s *grpc.Server) { gatewaypb.RegisterDataObjMetastoreGatewayServer(s, server) })
}

// serveRecordingGateway serves a gateway that answers each run with one section named after the
// first index object of the run. paths returns the first index object of each run that the gateway
// served.
func serveRecordingGateway(t *testing.T) (address string, paths func() []string) {
	t.Helper()

	var (
		mu     sync.Mutex
		served []string
	)
	server := NewServer(resolverFunc(func(_ context.Context, _ metastore.SectionsRequest, run metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
		mu.Lock()
		defer mu.Unlock()
		served = append(served, run[0].Path)
		return []metastore.SectionStreams{sectionOf("section-of-" + run[0].Path)}, 1, nil
	}), prometheus.NewRegistry())
	return serveGateway(t, server), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(served)
	}
}

// failingResolver returns a resolver that fails every run with err.
func failingResolver(err error) resolverFunc {
	return func(context.Context, metastore.SectionsRequest, metastore.IndexRun) ([]metastore.SectionStreams, int, error) {
		return nil, 0, err
	}
}

// sectionOf returns a section of the data object at path, with some streams.
func sectionOf(path string) metastore.SectionStreams {
	return metastore.SectionStreams{
		Section:      postings.SectionRef{ObjectPath: path, SectionIndex: 1},
		StreamBitmap: bitmapOf(1, 2, 3),
		MinTimestamp: 10,
		MaxTimestamp: 20,
	}
}

// runsOf returns a run for each path. Each run holds the index object at the path.
func runsOf(paths ...string) []metastore.IndexRun {
	runs := make([]metastore.IndexRun, len(paths))
	for i, path := range paths {
		runs[i] = []metastore.IndexEntry{{Path: path}}
	}
	return runs
}

// tenantContext returns a context that carries the test tenant.
func tenantContext(t *testing.T) context.Context {
	t.Helper()

	return user.InjectOrgID(t.Context(), objtest.Tenant)
}

// collect ranges over seq to its end. It returns the sections of each run by the name of the run,
// and the error that ended seq. It fails the test when seq yields an answer with no section, the
// sections of two runs together, a run twice, or a value after an error.
func collect(t *testing.T, seq iter.Seq2[[]metastore.DataobjSectionDescriptorWithIndex, error]) (map[string][]metastore.DataobjSectionDescriptorWithIndex, error) {
	t.Helper()

	var (
		answers = make(map[string][]metastore.DataobjSectionDescriptorWithIndex)
		failure error
	)
	for sections, err := range seq {
		require.NoError(t, failure, "the sequence yielded after an error")
		if err != nil {
			failure = err
			continue
		}
		require.NotEmpty(t, sections, "the sequence yielded an answer with no section")
		name := sections[0].IndexRun
		for _, section := range sections {
			require.Equal(t, name, section.IndexRun, "the sequence yielded the sections of two runs together")
		}
		require.NotContains(t, answers, name, "the sequence yielded a run twice")
		answers[name] = sections
	}
	return answers, failure
}

// requireSameDescriptors fails the test when got differs from want in a section reference, a stream
// or a time range.
func requireSameDescriptors(t *testing.T, want []metastore.SectionStreams, got []metastore.DataobjSectionDescriptorWithIndex) {
	t.Helper()

	require.Len(t, got, len(want))
	for i := range want {
		require.Equal(t, metastore.SectionKey{ObjectPath: want[i].Section.ObjectPath, SectionIdx: want[i].Section.SectionIndex}, got[i].SectionKey, "section %d", i)
		wantIDs := make([]int64, 0, want[i].StreamBitmap.SetCount())
		for _, id := range idsOf(&want[i].StreamBitmap) {
			wantIDs = append(wantIDs, int64(id))
		}
		require.Equal(t, wantIDs, got[i].StreamIDs, "streams of section %d", i)
		require.Equal(t, want[i].MinTimestamp, got[i].Start.UnixNano(), "start of section %d", i)
		require.Equal(t, want[i].MaxTimestamp, got[i].End.UnixNano(), "end of section %d", i)
	}
}
