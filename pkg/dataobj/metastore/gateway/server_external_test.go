package gateway_test

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/grafana/dskit/metrics"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	promtest "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/dataobj/objtest"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/memory"
	utiltest "github.com/grafana/loki/v3/pkg/util/test"
)

// testNow is the reference time of the test data. The log lines that generateFixtures writes are one
// hour before it.
var testNow = time.Date(2025, 1, 1, 15, 0, 0, 0, time.UTC)

func TestServer_SectionsFromIndexRuns(t *testing.T) {
	request := metastore.SectionsRequest{
		Start:    testNow.Add(-3 * time.Hour),
		End:      testNow.Add(time.Hour),
		Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "foo")},
	}

	// generateFixtures returns a metastore with indexObjects index objects, and the runs that read
	// them, one run for each index object. Each index object covers one logs object. Its logs section
	// holds the streams app="foo" with env "prod" and "dev", and the stream app="bar" with env
	// "prod".
	//
	// The sections resolver cache has the default settings of its flags, so it is on, as in a
	// gateway. The metastore registers its metrics in metastoreReg, which may be nil.
	generateFixtures := func(t *testing.T, indexObjects int, metastoreReg prometheus.Registerer) (*metastore.ObjectMetastore, []metastore.IndexRun) {
		t.Helper()

		// One logs object for each index, so each index object is a run of its own.
		builder := objtest.NewBuilder(t, objtest.WithObjectsPerIndex(1))
		ctx := user.InjectOrgID(t.Context(), objtest.Tenant)
		for i := range indexObjects {
			metadata := logproto.FromLabelsToLabelAdapters(labels.FromStrings("trace_id", fmt.Sprintf("trace-%d", i)))
			entries := []logproto.Entry{{Timestamp: testNow.Add(-time.Hour), Line: "line", StructuredMetadata: metadata}}
			builder.Append(ctx,
				logproto.Stream{Labels: `{app="foo", env="prod"}`, Entries: entries},
				logproto.Stream{Labels: `{app="foo", env="dev"}`, Entries: entries},
				logproto.Stream{Labels: `{app="bar", env="prod"}`, Entries: entries},
			)
			builder.Flush(ctx)
		}
		builder.Close()

		var cfg metastore.Config
		cfg.SectionsResolverCache.RegisterFlagsWithPrefix("", flag.NewFlagSet("", flag.PanicOnError))
		store := metastore.NewObjectMetastore(builder.Location().Bucket, cfg, nil, metastoreReg)
		indexes, err := store.GetIndexes(ctx, metastore.GetIndexesRequest{Start: request.Start, End: request.End})
		require.NoError(t, err)
		require.Len(t, indexes.Indexes, indexObjects)

		var runs []metastore.IndexRun
		for _, entry := range indexes.Indexes {
			runs = append(runs, []metastore.IndexEntry{entry})
		}
		slices.SortFunc(runs, func(a, b metastore.IndexRun) int { return strings.Compare(a[0].Path, b[0].Path) })
		return store, runs
	}

	t.Run("returns for each run the sections that the metastore lists for it, records the request, and reports what the call read in the trailer", func(t *testing.T) {
		store, indexRuns := generateFixtures(t, 3, nil)
		reg := prometheus.NewRegistry()
		client := startServer(t, gateway.NewServer(store, reg))
		compactedRun := twoObjectRun(indexRuns[1][0], indexRuns[2][0])
		runs := []metastore.IndexRun{indexRuns[0], indexRuns[1], compactedRun}

		answers, stats, err := callSectionsFromIndexRuns(t, client, runs, request)

		require.NoError(t, err)
		require.Len(t, answers, len(runs))
		var responseBytes int
		for i, run := range runs {
			want, err := store.SectionsFromIndexRun(user.InjectOrgID(t.Context(), objtest.Tenant), request, run)
			require.NoError(t, err)
			require.NotEmpty(t, want, "run %d", i)
			requireSameSections(t, want, answers[i].sections)
			responseBytes += answers[i].bytes
		}
		require.NoError(t, promtest.GatherAndCompare(reg, strings.NewReader(`
			# HELP loki_dataobj_metastore_gateway_requests_total Number of requests that the dataobj metastore gateway served, by gRPC code.
			# TYPE loki_dataobj_metastore_gateway_requests_total counter
			loki_dataobj_metastore_gateway_requests_total{code="OK"} 1
		`), "loki_dataobj_metastore_gateway_requests_total"))
		require.NoError(t, promtest.GatherAndCompare(reg, strings.NewReader(fmt.Sprintf(`
			# HELP loki_dataobj_metastore_gateway_response_bytes_total Size of the response messages that the dataobj metastore gateway sent, in bytes.
			# TYPE loki_dataobj_metastore_gateway_response_bytes_total counter
			loki_dataobj_metastore_gateway_response_bytes_total %d
		`, responseBytes)), "loki_dataobj_metastore_gateway_response_bytes_total"), "the bytes that the client received")
		families, err := metrics.NewMetricFamilyMapFromGatherer(reg)
		require.NoError(t, err)
		duration, err := metrics.FindHistogramWithNameAndLabels(families, "loki_dataobj_metastore_gateway_request_duration_seconds")
		require.NoError(t, err)
		require.Equal(t, uint64(1), duration.GetSampleCount())
		require.Equal(t, int64(4), stats.ObjectsOpenedCompacted+stats.ObjectsOpenedUncompacted, "one open for each index object of the runs")
		require.Zero(t, stats.IndexObjectsResolvedFromCache)
		require.Positive(t, stats.ObjectBytesDownloaded)
		require.Positive(t, stats.ObjectRequestsGetRange)
	})

	t.Run("answers a run that holds no matching section with one message without sections", func(t *testing.T) {
		store, runs := generateFixtures(t, 2, nil)
		client := startServer(t, gateway.NewServer(store, prometheus.NewRegistry()))
		req := request
		req.Matchers = []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "app", "missing")}

		answers, _, err := callSectionsFromIndexRuns(t, client, runs, req)

		require.NoError(t, err)
		require.Len(t, answers, 2)
		for _, answer := range answers {
			require.Equal(t, 1, answer.messages)
			require.Empty(t, answer.sections)
		}
	})

	t.Run("applies the time window, the hash range and the predicates of the request", func(t *testing.T) {
		store, runs := generateFixtures(t, 1, nil)
		client := startServer(t, gateway.NewServer(store, prometheus.NewRegistry()))

		layout := streams.DefaultShardLayout()
		prodBucket := layout.BucketFromLabels(labels.FromStrings("app", "foo", "env", "prod"))
		devBucket := layout.BucketFromLabels(labels.FromStrings("app", "foo", "env", "dev"))
		otherBucket := uint32(0)
		for slices.Contains([]uint32{prodBucket, devBucket}, otherBucket) {
			otherBucket++
		}

		for _, test := range []struct {
			name         string
			change       func(*metastore.SectionsRequest)
			wantSections bool
		}{
			{
				name: "drops the sections of streams that have no row in the time window",
				change: func(r *metastore.SectionsRequest) {
					r.Start, r.End = testNow.Add(-3*time.Hour), testNow.Add(-2*time.Hour)
				},
			},
			{
				name: "keeps the sections of streams that have a row in the time window",
				change: func(r *metastore.SectionsRequest) {
					r.Start, r.End = testNow.Add(-90*time.Minute), testNow.Add(-30*time.Minute)
				},
				wantSections: true,
			},
			{
				name:   "drops the sections of streams whose hash is outside the hash range",
				change: func(r *metastore.SectionsRequest) { r.StreamHashRange = hashRangeOfBucket(layout, otherBucket) },
			},
			{
				name:         "keeps the sections of streams whose hash is inside the hash range",
				change:       func(r *metastore.SectionsRequest) { r.StreamHashRange = hashRangeOfBucket(layout, prodBucket) },
				wantSections: true,
			},
			{
				name: "drops the sections whose bloom does not hold the value of an equality predicate",
				change: func(r *metastore.SectionsRequest) {
					r.Predicates = []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "missing")}
				},
			},
			{
				name: "keeps the sections whose bloom holds the value of an equality predicate",
				change: func(r *metastore.SectionsRequest) {
					r.Predicates = []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "trace-0")}
				},
				wantSections: true,
			},
		} {
			t.Run(test.name, func(t *testing.T) {
				req := request
				test.change(&req)

				answers, _, err := callSectionsFromIndexRuns(t, client, runs, req)

				require.NoError(t, err)
				require.Equal(t, test.wantSections, len(answers[0].sections) > 0)
			})
		}
	})

	t.Run("reports the checked, pruned and ambiguous sections in the trailer, the counters and the histogram", func(t *testing.T) {
		for _, test := range []struct {
			name           string
			predicates     []*labels.Matcher
			wantStats      [3]int64
			wantOutcomes   map[string]float64
			wantObserved   uint64
			wantRatioTotal float64
		}{
			{
				name:           "counts the sections that a bloom filter removes as pruned",
				predicates:     []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "trace_id", "trace-0")},
				wantStats:      [3]int64{3, 2, 0},
				wantOutcomes:   map[string]float64{"pruned": 2, "passed_by_ambiguity": 0, "passed_by_bloom": 1},
				wantObserved:   1,
				wantRatioTotal: 2.0 / 3.0,
			},
			{
				name:         "counts the sections that have an ambiguous predicate",
				predicates:   []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "env", "prod")},
				wantStats:    [3]int64{3, 0, 3},
				wantOutcomes: map[string]float64{"pruned": 0, "passed_by_ambiguity": 3, "passed_by_bloom": 0},
				wantObserved: 1,
			},
			{
				name:         "reports no section for a request without an equality predicate",
				wantOutcomes: map[string]float64{"pruned": 0, "passed_by_ambiguity": 0, "passed_by_bloom": 0},
			},
		} {
			t.Run(test.name, func(t *testing.T) {
				store, runs := generateFixtures(t, 3, nil)
				reg := prometheus.NewRegistry()
				client := startServer(t, gateway.NewServer(store, reg))
				req := request
				req.Predicates = test.predicates

				_, stats, err := callSectionsFromIndexRuns(t, client, runs, req)

				require.NoError(t, err)
				require.Equal(t, test.wantStats, [3]int64{stats.BloomSectionsChecked, stats.BloomSectionsPruned, stats.BloomSectionsAmbiguous})
				outcomes := bloomOutcomesOf(t, reg)
				require.Equal(t, test.wantOutcomes, outcomes)
				var outcomesTotal float64
				for _, count := range outcomes {
					outcomesTotal += count
				}
				require.Equal(t, float64(stats.BloomSectionsChecked), outcomesTotal, "the outcomes add up to the checked sections")
				families, err := metrics.NewMetricFamilyMapFromGatherer(reg)
				require.NoError(t, err)
				ratio, err := metrics.FindHistogramWithNameAndLabels(families, "loki_dataobj_metastore_gateway_bloom_pruning_ratio")
				require.NoError(t, err)
				require.Equal(t, test.wantObserved, ratio.GetSampleCount())
				require.InDelta(t, test.wantRatioTotal, ratio.GetSampleSum(), 1e-9)
			})
		}
	})

	t.Run("serves a repeated request from the sections resolver cache, and reports its index objects as resolved from the cache", func(t *testing.T) {
		metastoreReg := prometheus.NewRegistry()
		store, indexRuns := generateFixtures(t, 3, metastoreReg)
		client := startServer(t, gateway.NewServer(store, prometheus.NewRegistry()))
		runs := []metastore.IndexRun{indexRuns[0], twoObjectRun(indexRuns[1][0], indexRuns[2][0])}

		first, firstStats, err := callSectionsFromIndexRuns(t, client, runs, request)
		require.NoError(t, err)
		require.Zero(t, firstStats.IndexObjectsResolvedFromCache)
		require.Equal(t, int64(3), firstStats.ObjectsOpenedCompacted+firstStats.ObjectsOpenedUncompacted, "one open for each index object of the two runs")
		require.NoError(t, promtest.GatherAndCompare(metastoreReg, strings.NewReader(`
			# HELP loki_metastore_sections_resolver_cache_lookups_total Lookups in the sections resolver cache, by kind of value and result. A miss waits for a load. Lookups that wait for the same value share one load.
			# TYPE loki_metastore_sections_resolver_cache_lookups_total counter
			loki_metastore_sections_resolver_cache_lookups_total{kind="matches",result="miss"} 2
		`), "loki_metastore_sections_resolver_cache_lookups_total"), "a request on a cold cache loads every run")

		second, secondStats, err := callSectionsFromIndexRuns(t, client, runs, request)

		require.NoError(t, err)
		for i := range runs {
			requireSameSections(t, first[i].sections, second[i].sections)
		}
		require.Equal(t, int64(3), secondStats.IndexObjectsResolvedFromCache, "each index object of the two runs")
		require.Zero(t, secondStats.ObjectsOpenedCompacted+secondStats.ObjectsOpenedUncompacted)
		require.Zero(t, secondStats.ObjectBytesDownloaded)
		require.Zero(t, secondStats.ObjectRequestsGetRange)
		require.NoError(t, promtest.GatherAndCompare(metastoreReg, strings.NewReader(`
			# HELP loki_metastore_sections_resolver_cache_lookups_total Lookups in the sections resolver cache, by kind of value and result. A miss waits for a load. Lookups that wait for the same value share one load.
			# TYPE loki_metastore_sections_resolver_cache_lookups_total counter
			loki_metastore_sections_resolver_cache_lookups_total{kind="matches",result="hit"} 2
			loki_metastore_sections_resolver_cache_lookups_total{kind="matches",result="miss"} 2
		`), "loki_metastore_sections_resolver_cache_lookups_total"), "the repeated request loads nothing")
	})

	t.Run("answers a request that differs only in the time window and the hash range from the cache", func(t *testing.T) {
		metastoreReg := prometheus.NewRegistry()
		store, runs := generateFixtures(t, 2, metastoreReg)
		client := startServer(t, gateway.NewServer(store, prometheus.NewRegistry()))
		_, _, err := callSectionsFromIndexRuns(t, client, runs, request)
		require.NoError(t, err)

		req := request
		req.Start, req.End = testNow.Add(-90*time.Minute), testNow.Add(-30*time.Minute)
		req.StreamHashRange = hashRangeOfBucket(streams.DefaultShardLayout(), streams.DefaultShardLayout().BucketFromLabels(labels.FromStrings("app", "foo", "env", "prod")))
		answers, _, err := callSectionsFromIndexRuns(t, client, runs, req)

		require.NoError(t, err)
		require.NoError(t, promtest.GatherAndCompare(metastoreReg, strings.NewReader(`
			# HELP loki_metastore_sections_resolver_cache_lookups_total Lookups in the sections resolver cache, by kind of value and result. A miss waits for a load. Lookups that wait for the same value share one load.
			# TYPE loki_metastore_sections_resolver_cache_lookups_total counter
			loki_metastore_sections_resolver_cache_lookups_total{kind="matches",result="hit"} 2
			loki_metastore_sections_resolver_cache_lookups_total{kind="matches",result="miss"} 2
		`), "loki_metastore_sections_resolver_cache_lookups_total"), "the request loads nothing")
		for i, run := range runs {
			want, err := store.SectionsFromIndexRun(user.InjectOrgID(t.Context(), objtest.Tenant), req, run)
			require.NoError(t, err)
			require.NotEmpty(t, want, "run %d", i)
			requireSameSections(t, want, answers[i].sections)
		}
	})

	for _, test := range []struct {
		name   string
		change func(*gatewaypb.SectionsFromIndexRunsRequest)
	}{
		{
			name:   "rejects a request of a newer protocol version, and sets the protocol mismatch trailer",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) { r.ProtocolVersion++ },
		},
		{
			name:   "rejects a request of an older protocol version, and sets the protocol mismatch trailer",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) { r.ProtocolVersion-- },
		},
		{
			name: "rejects a request of another protocol version before it reads the other fields, and sets the protocol mismatch trailer",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) {
				r.ProtocolVersion++
				r.Matchers = []*gatewaypb.Matcher{{Type: 99, Name: "app", Value: "foo"}}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, runs := generateFixtures(t, 1, nil)
			reg := prometheus.NewRegistry()
			client := startServer(t, gateway.NewServer(store, reg))
			req, err := gateway.EncodeSectionsFromIndexRunsRequest(request, runs)
			require.NoError(t, err)
			gatewayVersion := req.ProtocolVersion
			test.change(req)

			stream, err := client.SectionsFromIndexRuns(user.InjectOrgID(t.Context(), objtest.Tenant), req)
			require.NoError(t, err)
			_, err = stream.Recv()

			require.Equal(t, codes.FailedPrecondition, status.Code(err), "error: %v", err)
			require.Equal(t, []string{strconv.FormatUint(uint64(gatewayVersion), 10)}, stream.Trailer().Get(gateway.ProtocolMismatchTrailer))
			require.NoError(t, promtest.GatherAndCompare(reg, strings.NewReader(`
				# HELP loki_dataobj_metastore_gateway_requests_total Number of requests that the dataobj metastore gateway served, by gRPC code.
				# TYPE loki_dataobj_metastore_gateway_requests_total counter
				loki_dataobj_metastore_gateway_requests_total{code="FailedPrecondition"} 1
			`), "loki_dataobj_metastore_gateway_requests_total"))
		})
	}

	for _, test := range []struct {
		name   string
		change func(*gatewaypb.SectionsFromIndexRunsRequest)
		want   codes.Code
	}{
		{
			name:   "rejects a request without runs",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) { r.IndexRuns = nil },
			want:   codes.InvalidArgument,
		},
		{
			name: "rejects a request with a matcher that does not compile",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) {
				r.Matchers = []*gatewaypb.Matcher{{Type: gatewaypb.MATCH_TYPE_REGEXP, Name: "app", Value: "("}}
			},
			want: codes.InvalidArgument,
		},
		{
			name:   "rejects a request without a stream matcher",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) { r.Matchers = nil },
			want:   codes.InvalidArgument,
		},
		{
			name:   "rejects a run without index objects",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) { r.IndexRuns[0].IndexEntries = nil },
			want:   codes.InvalidArgument,
		},
		{
			name: "rejects a run of several index objects that is not one run",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) {
				r.IndexRuns[0].RunId = 0
				r.IndexRuns[0].IndexEntries = append(r.IndexRuns[0].IndexEntries, &gatewaypb.IndexEntry{Path: "index-other"})
			},
			want: codes.InvalidArgument,
		},
		{
			name: "rejects an inverted hash range",
			change: func(r *gatewaypb.SectionsFromIndexRunsRequest) {
				r.StreamHashRange = &gatewaypb.HashRange{From: 20, To: 10}
			},
			want: codes.InvalidArgument,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, runs := generateFixtures(t, 1, nil)
			reg := prometheus.NewRegistry()
			client := startServer(t, gateway.NewServer(store, reg))
			req, err := gateway.EncodeSectionsFromIndexRunsRequest(request, runs)
			require.NoError(t, err)
			test.change(req)

			err = utiltest.RecvAndDiscardAll(client.SectionsFromIndexRuns(user.InjectOrgID(t.Context(), objtest.Tenant), req))

			require.Equal(t, test.want, status.Code(err), "error: %v", err)
			require.NoError(t, promtest.GatherAndCompare(reg, strings.NewReader(fmt.Sprintf(`
				# HELP loki_dataobj_metastore_gateway_requests_total Number of requests that the dataobj metastore gateway served, by gRPC code.
				# TYPE loki_dataobj_metastore_gateway_requests_total counter
				loki_dataobj_metastore_gateway_requests_total{code=%q} 1
			`, test.want.String())), "loki_dataobj_metastore_gateway_requests_total"))
		})
	}

}

// answer is what the gateway sent for one run.
type answer struct {
	messages int
	bytes    int
	sections []metastore.SectionStreams
}

// callSectionsFromIndexRuns sends the request for runs and returns the answer of each run, by the
// position of the run, and the statistics that the gateway sets in the trailer. It fails the test
// when the trailer has no statistics.
func callSectionsFromIndexRuns(t *testing.T, client gatewaypb.DataObjMetastoreGatewayClient, runs []metastore.IndexRun, req metastore.SectionsRequest) (map[int]*answer, *gatewaypb.SectionsFromIndexRunsStats, error) {
	t.Helper()

	msg, err := gateway.EncodeSectionsFromIndexRunsRequest(req, runs)
	require.NoError(t, err)
	stream, err := client.SectionsFromIndexRuns(user.InjectOrgID(t.Context(), objtest.Tenant), msg)
	require.NoError(t, err)

	// The trailer is valid after Recv returned an error.
	statsOf := func() *gatewaypb.SectionsFromIndexRunsStats {
		values := stream.Trailer().Get(gateway.StatsTrailer)
		require.Len(t, values, 1, "the trailer %s", gateway.StatsTrailer)
		stats := &gatewaypb.SectionsFromIndexRunsStats{}
		require.NoError(t, stats.Unmarshal([]byte(values[0])))
		return stats
	}

	answers := map[int]*answer{}
	for {
		response, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return answers, statsOf(), nil
		}
		if err != nil {
			return nil, statsOf(), err
		}

		a, ok := answers[int(response.IndexRunPosition)]
		if !ok {
			a = &answer{}
			answers[int(response.IndexRunPosition)] = a
		}
		a.messages++
		a.bytes += response.Size()
		sections, err := gateway.DecodeSectionsFromIndexRunsResponse(response)
		require.NoError(t, err)
		a.sections = append(a.sections, sections...)
	}
}

// bloomOutcomesOf returns the value of each outcome of the bloom sections counter in reg. It returns
// nil when reg lacks the counter.
func bloomOutcomesOf(t *testing.T, reg prometheus.Gatherer) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	var outcomes map[string]float64
	for _, family := range families {
		if family.GetName() != "loki_dataobj_metastore_gateway_bloom_sections_total" {
			continue
		}
		outcomes = map[string]float64{}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "outcome" {
					outcomes[label.GetValue()] = metric.GetCounter().GetValue()
				}
			}
		}
	}
	return outcomes
}

// twoObjectRun returns a and b as one run, with the same table of contents path and run ID.
func twoObjectRun(a, b metastore.IndexEntry) metastore.IndexRun {
	a.TableOfContentsPath, a.RunID = "toc", 1
	b.TableOfContentsPath, b.RunID = "toc", 1
	return []metastore.IndexEntry{a, b}
}

// hashRangeOfBucket returns the stream hashes of the shard bucket of layout.
func hashRangeOfBucket(layout streams.ShardLayout, bucket uint32) *streams.HashRange {
	shift := 64 - layout.Bits()
	from := uint64(bucket) << shift
	return &streams.HashRange{From: from, To: from | (uint64(1)<<shift - 1)}
}

// startServer serves server on a free local port and returns a client of it.
func startServer(t *testing.T, server gatewaypb.DataObjMetastoreGatewayServer) gatewaypb.DataObjMetastoreGatewayClient {
	t.Helper()

	address := utiltest.StartGRPCServer(t, func(s *grpc.Server) { gatewaypb.RegisterDataObjMetastoreGatewayServer(s, server) })
	return gatewaypb.NewDataObjMetastoreGatewayClient(utiltest.DialGRPC(t, address))
}

// requireSameSections fails the test when got differs from want in a section reference, a stream or
// a time range.
func requireSameSections(t *testing.T, want, got []metastore.SectionStreams) {
	t.Helper()

	require.Len(t, got, len(want))
	for i := range want {
		require.Equal(t, want[i].Section, got[i].Section, "section %d", i)
		require.Equal(t, idsOf(&want[i].StreamBitmap), idsOf(&got[i].StreamBitmap), "streams of section %d", i)
		require.Equal(t, want[i].MinTimestamp, got[i].MinTimestamp, "minimum timestamp of section %d", i)
		require.Equal(t, want[i].MaxTimestamp, got[i].MaxTimestamp, "maximum timestamp of section %d", i)
	}
}

// idsOf returns the positions of the bits that are set in bitmap.
func idsOf(bitmap *memory.Bitmap) []int {
	return slices.Collect(bitmap.IterValues(true))
}
