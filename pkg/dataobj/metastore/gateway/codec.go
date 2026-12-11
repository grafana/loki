package gateway

import (
	"errors"
	"fmt"
	"math"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/dataobj/metastore"
	"github.com/grafana/loki/v3/pkg/dataobj/metastore/gateway/gatewaypb"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/indexpointers"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/postings"
	"github.com/grafana/loki/v3/pkg/dataobj/sections/streams"
	"github.com/grafana/loki/v3/pkg/memory"
	"github.com/grafana/loki/v3/pkg/util"
)

const (
	// protocolVersion is the version of the matching rules of the gateway. The gateway rejects a
	// request of another version.
	protocolVersion = 1

	// ProtocolMismatchTrailer is the trailer key that the gateway sets when it rejects a request of
	// another protocol version. The value is the protocol version of the gateway. The trailer tells
	// this rejection from other FAILED_PRECONDITION errors, such as the cluster validation of a gRPC
	// middleware.
	ProtocolMismatchTrailer = "x-dataobj-metastore-gateway-protocol-mismatch"

	// StatsTrailer is the trailer key that the gateway sets when a call that passed the validation of
	// the request ends. The value is the binary form of a [gatewaypb.SectionsFromIndexRunsStats] message with the
	// statistics of the reads of the call.
	StatsTrailer = "x-dataobj-metastore-gateway-stats-bin"

	// maxStreamID is the largest stream ID that the decoder accepts. It bounds the bitmap that the
	// decoder allocates for one section. The length of the bitmap, maxStreamID plus one, must fit in
	// an int on a 32-bit platform.
	maxStreamID = math.MaxInt32 - 1
)

// EncodeSectionsFromIndexRunsRequest returns the request that asks the gateway for the logs sections
// of runs. The request has the protocol version of this package. The function returns an error for a
// matcher of a type that the protocol does not know, for a run without an index object, and for a
// run whose index objects are not in the same run.
func EncodeSectionsFromIndexRunsRequest(req metastore.SectionsRequest, runs []metastore.IndexRun) (*gatewaypb.SectionsFromIndexRunsRequest, error) {
	matchers, err := toProtoMatchers(req.Matchers)
	if err != nil {
		return nil, err
	}
	predicates, err := toProtoMatchers(req.Predicates)
	if err != nil {
		return nil, err
	}

	out := &gatewaypb.SectionsFromIndexRunsRequest{
		ProtocolVersion: protocolVersion,
		StartUnixNanos:  util.TimeToNanos(req.Start),
		EndUnixNanos:    util.TimeToNanos(req.End),
		Matchers:        matchers,
		Predicates:      predicates,
		IndexRuns:       make([]*gatewaypb.IndexRun, 0, len(runs)),
	}
	if req.StreamHashRange != nil {
		out.StreamHashRange = &gatewaypb.HashRange{From: req.StreamHashRange.From, To: req.StreamHashRange.To}
	}
	for i, run := range runs {
		indexRun, err := toProtoIndexRun(run)
		if err != nil {
			return nil, fmt.Errorf("index run %d: %w", i, err)
		}
		out.IndexRuns = append(out.IndexRuns, indexRun)
	}
	return out, nil
}

// toProtoIndexRun returns the message of a run. The index objects of a run share the table of contents
// and the run ID, so the message carries them once. The message cannot hold index objects of
// different runs, so the function returns an error for them.
func toProtoIndexRun(run metastore.IndexRun) (*gatewaypb.IndexRun, error) {
	if len(run) == 0 {
		return nil, errors.New("at least one index object is required")
	}

	out := &gatewaypb.IndexRun{
		TableOfContentsPath: run[0].TableOfContentsPath,
		RunId:               int64(run[0].RunID),
		IndexEntries:        make([]*gatewaypb.IndexEntry, 0, len(run)),
	}
	for _, entry := range run {
		if entry.TableOfContentsPath != run[0].TableOfContentsPath || entry.RunID != run[0].RunID {
			return nil, fmt.Errorf("index objects %q and %q are not in the same run", run[0].Path, entry.Path)
		}
		out.IndexEntries = append(out.IndexEntries, &gatewaypb.IndexEntry{
			Path:         entry.Path,
			ShardBuckets: shardBucketCount(entry.ShardBuckets),
		})
	}
	return out, nil
}

// fromProtoSectionsFromIndexRunsRequest returns the metastore request of a message, and the runs that
// the message names. It does not check that the request is valid for the metastore.
func fromProtoSectionsFromIndexRunsRequest(req *gatewaypb.SectionsFromIndexRunsRequest) (metastore.SectionsRequest, []metastore.IndexRun, error) {
	matchers, err := fromProtoMatchers(req.Matchers)
	if err != nil {
		return metastore.SectionsRequest{}, nil, err
	}
	predicates, err := fromProtoMatchers(req.Predicates)
	if err != nil {
		return metastore.SectionsRequest{}, nil, err
	}

	out := metastore.SectionsRequest{
		Start:      util.TimeFromNanos(req.StartUnixNanos),
		End:        util.TimeFromNanos(req.EndUnixNanos),
		Matchers:   matchers,
		Predicates: predicates,
	}
	if req.StreamHashRange != nil {
		out.StreamHashRange = &streams.HashRange{From: req.StreamHashRange.From, To: req.StreamHashRange.To}
	}

	runs := make([]metastore.IndexRun, len(req.IndexRuns))
	for i, run := range req.IndexRuns {
		if run == nil {
			return metastore.SectionsRequest{}, nil, fmt.Errorf("index run %d is empty", i)
		}
		if run.RunId < 0 {
			return metastore.SectionsRequest{}, nil, fmt.Errorf("index run %d has the negative run ID %d", i, run.RunId)
		}

		runs[i] = make(metastore.IndexRun, 0, len(run.IndexEntries))
		for _, entry := range run.IndexEntries {
			if entry == nil {
				return metastore.SectionsRequest{}, nil, fmt.Errorf("index run %d has an empty index entry", i)
			}

			indexEntry := metastore.IndexEntry{
				Path:                entry.Path,
				TableOfContentsPath: run.TableOfContentsPath,
				RunID:               indexpointers.RunID(run.RunId),
			}
			if entry.ShardBuckets != 0 {
				buckets, err := indexpointers.ShardBucketsFromCount(int64(entry.ShardBuckets))
				if err != nil {
					return metastore.SectionsRequest{}, nil, fmt.Errorf("index object %q: %w", entry.Path, err)
				}
				indexEntry.ShardBuckets = buckets
			}
			runs[i] = append(runs[i], indexEntry)
		}
	}
	return out, runs, nil
}

// shardBucketCount returns the number of shard buckets that the table of contents records for an
// index object. It returns zero when the table of contents records no layout.
func shardBucketCount(buckets indexpointers.ShardBuckets) uint32 {
	layout, ok := buckets.Layout()
	if !ok {
		return 0
	}
	return layout.Buckets()
}

func toProtoMatchers(matchers []*labels.Matcher) ([]*gatewaypb.Matcher, error) {
	out := make([]*gatewaypb.Matcher, 0, len(matchers))
	for _, m := range matchers {
		if m == nil {
			continue
		}

		var matchType gatewaypb.MatchType
		switch m.Type {
		case labels.MatchEqual:
			matchType = gatewaypb.MATCH_TYPE_EQUAL
		case labels.MatchNotEqual:
			matchType = gatewaypb.MATCH_TYPE_NOT_EQUAL
		case labels.MatchRegexp:
			matchType = gatewaypb.MATCH_TYPE_REGEXP
		case labels.MatchNotRegexp:
			matchType = gatewaypb.MATCH_TYPE_NOT_REGEXP
		default:
			return nil, fmt.Errorf("match type %d has no protobuf equivalent", m.Type)
		}
		out = append(out, &gatewaypb.Matcher{Type: matchType, Name: m.Name, Value: m.Value})
	}
	return out, nil
}

func fromProtoMatchers(matchers []*gatewaypb.Matcher) ([]*labels.Matcher, error) {
	out := make([]*labels.Matcher, 0, len(matchers))
	for _, m := range matchers {
		if m == nil {
			return nil, errors.New("empty matcher")
		}

		var matchType labels.MatchType
		switch m.Type {
		case gatewaypb.MATCH_TYPE_EQUAL:
			matchType = labels.MatchEqual
		case gatewaypb.MATCH_TYPE_NOT_EQUAL:
			matchType = labels.MatchNotEqual
		case gatewaypb.MATCH_TYPE_REGEXP:
			matchType = labels.MatchRegexp
		case gatewaypb.MATCH_TYPE_NOT_REGEXP:
			matchType = labels.MatchNotRegexp
		default:
			return nil, fmt.Errorf("matcher on %q has the unknown match type %d", m.Name, m.Type)
		}

		matcher, err := labels.NewMatcher(matchType, m.Name, m.Value)
		if err != nil {
			return nil, fmt.Errorf("matcher %s%s%q: %w", m.Name, matchType, m.Value, err)
		}
		out = append(out, matcher)
	}
	return out, nil
}

// toProtoSectionsResponses returns the messages that carry the sections of the run at
// position indexRun of the request.
//
// A message takes sections until its size reaches maxMessageBytes, so it can exceed the limit by one
// section. A run without a section still gets one message.
func toProtoSectionsResponses(indexRun int, sections []metastore.SectionStreams, maxMessageBytes int) []*gatewaypb.SectionsFromIndexRunsResponse {
	var (
		responses []*gatewaypb.SectionsFromIndexRunsResponse
		current   *gatewaypb.SectionsFromIndexRunsResponse
		size      int
	)
	start := func() {
		current = &gatewaypb.SectionsFromIndexRunsResponse{IndexRunPosition: uint32(indexRun)}
		responses = append(responses, current)
		size = 0
	}
	start()

	for i := range sections {
		section := &sections[i]
		if size >= maxMessageBytes {
			start()
		}

		encoded := &gatewaypb.SectionStreams{
			DataObjectPath:   section.Section.ObjectPath,
			LogsSectionIndex: section.Section.SectionIndex,
			StreamIds:        toProtoStreamIDs(&section.StreamBitmap),
			MinUnixNanos:     section.MinTimestamp,
			MaxUnixNanos:     section.MaxTimestamp,
		}
		current.Sections = append(current.Sections, encoded)
		size += encoded.Size()
	}
	return responses
}

// DecodeSectionsFromIndexRunsResponse returns the sections that a response message holds. It
// returns an error for a nil section, for a section without a data object path or without a stream
// ID, for a negative section index, for a stream ID that is out of range, and for stream IDs that do
// not strictly ascend.
func DecodeSectionsFromIndexRunsResponse(resp *gatewaypb.SectionsFromIndexRunsResponse) ([]metastore.SectionStreams, error) {
	sections := make([]metastore.SectionStreams, 0, len(resp.Sections))
	for _, section := range resp.Sections {
		if section == nil {
			return nil, errors.New("empty section")
		}
		if section.DataObjectPath == "" {
			return nil, errors.New("section without a data object path")
		}
		if section.LogsSectionIndex < 0 {
			return nil, fmt.Errorf("section of %q has the negative index %d", section.DataObjectPath, section.LogsSectionIndex)
		}
		if len(section.StreamIds) == 0 {
			return nil, fmt.Errorf("section %d of %q lists no stream", section.LogsSectionIndex, section.DataObjectPath)
		}

		bitmap, err := fromProtoStreamIDs(section.StreamIds)
		if err != nil {
			return nil, err
		}
		sections = append(sections, metastore.SectionStreams{
			Section:      postings.SectionRef{ObjectPath: section.DataObjectPath, SectionIndex: section.LogsSectionIndex},
			StreamBitmap: bitmap,
			MinTimestamp: section.MinUnixNanos,
			MaxTimestamp: section.MaxUnixNanos,
		})
	}
	return sections, nil
}

// toProtoStreamIDs returns the IDs of the streams in bitmap, in ascending order.
func toProtoStreamIDs(bitmap *memory.Bitmap) []uint64 {
	ids := make([]uint64, 0, bitmap.SetCount())
	for id := range bitmap.IterValues(true) {
		ids = append(ids, uint64(id))
	}
	return ids
}

// fromProtoStreamIDs is the inverse of toProtoStreamIDs. The IDs must strictly ascend. It returns an
// error for a list in another order, and for an ID above maxStreamID, which bounds the bitmap that
// the function allocates.
func fromProtoStreamIDs(ids []uint64) (memory.Bitmap, error) {
	var bitmap memory.Bitmap
	if len(ids) == 0 {
		return bitmap, nil
	}

	// The IDs ascend, so the last one is the highest.
	highest := ids[len(ids)-1]
	if highest > maxStreamID {
		return memory.Bitmap{}, fmt.Errorf("stream ID %d is out of range", highest)
	}
	bitmap.AppendCount(false, int(highest)+1)
	for i, id := range ids {
		// The last ID bounds the bitmap. An ID above it, or not above the ID before it, shows that the
		// list does not strictly ascend.
		if id > highest || (i > 0 && id <= ids[i-1]) {
			return memory.Bitmap{}, fmt.Errorf("stream IDs are not in ascending order at position %d", i)
		}
		bitmap.Set(int(id), true)
	}
	return bitmap, nil
}
