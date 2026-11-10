package tsdb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log/level"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/grafana/loki/v3/pkg/logproto"
	"github.com/grafana/loki/v3/pkg/storage/chunk"
	"github.com/grafana/loki/v3/pkg/storage/stores/index/seriesvolume"
	shipperindex "github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/index"
	"github.com/grafana/loki/v3/pkg/storage/stores/shipper/indexshipper/tsdb/sharding"
	"github.com/grafana/loki/v3/pkg/util"
	util_log "github.com/grafana/loki/v3/pkg/util/log"
)

var ErrAlreadyOnDesiredVersion = errors.New("tsdb file already on desired version")

// GetRawFileReaderFunc returns an io.ReadSeekCloser for reading raw tsdb file from disk.
// The caller owns the returned reader and must Close it.
type GetRawFileReaderFunc func() (io.ReadSeekCloser, error)

func OpenShippableTSDB(p string, opts index.ReaderOptions) (shipperindex.Index, error) {
	id, err := identifierFromPath(p)
	if err != nil {
		return nil, err
	}

	return NewShippableTSDBFile(id, opts)
}

func RebuildWithVersion(ctx context.Context, path string, desiredVer int) (shipperindex.Index, error) {
	indexFile, err := OpenShippableTSDB(path, index.MmapOptions{})
	if err != nil {
		return nil, err
	}

	defer func() {
		if err := indexFile.Close(); err != nil {
			level.Error(util_log.Logger).Log("msg", "failed to close index file", "err", err)
		}
	}()

	currVer := indexFile.(*TSDBFile).fileReader.Version()
	if currVer == desiredVer {
		return nil, ErrAlreadyOnDesiredVersion
	}

	builder := NewBuilder(desiredVer)
	err = indexFile.(*TSDBFile).ForSeries(ctx, "", nil, 0, math.MaxInt64, func(lbls labels.Labels, fp model.Fingerprint, chks []index.ChunkMeta) (stop bool) {
		builder.AddSeries(lbls, fp, chks)
		return false
	}, labels.MustNewMatcher(labels.MatchEqual, "", ""))
	if err != nil {
		return nil, err
	}

	parentDir := filepath.Dir(path)

	id, err := builder.Build(ctx, parentDir, func(from, through model.Time, checksum uint32) Identifier {
		id := SingleTenantTSDBIdentifier{
			TS:       time.Now(),
			From:     from,
			Through:  through,
			Checksum: checksum,
		}
		return NewPrefixedIdentifier(id, parentDir, "")
	})

	if err != nil {
		return nil, err
	}
	return NewShippableTSDBFile(id, index.MmapOptions{})
}

// nolint
// TSDBFile is backed by an actual file and implements the indexshipper/index.Index interface
type TSDBFile struct {
	// reuse Identifier for resolving locations
	Identifier

	// Every shipped file contains an immutable TSDB index. Keep the on-disk
	// reader contract, which includes ordered scans, separate from head readers.
	*TSDBIndex
	fileReader index.Reader

	// shard is the fingerprint range of the file when its name says it is one
	// of several shards of its table (see SingleTenantTSDBIdentifier.Shard).
	shard index.ShardAnnotation

	// Close stops new cursors from opening. If any cursors are still open,
	// the last one to close releases the reader.
	leaseMu sync.Mutex
	leases  int
	closed  bool
}

// FingerprintBounds returns the [from, through) fingerprint range the file
// holds. An unsharded file holds every fingerprint.
func (f *TSDBFile) FingerprintBounds() (model.Fingerprint, model.Fingerprint) {
	if f.shard.IsSharded() {
		return f.shard.GetFromThrough()
	}
	return 0, model.Fingerprint(math.MaxUint64)
}

func shardOfIdentifier(id Identifier) index.ShardAnnotation {
	parsed, _ := ParseSingleTenantTSDBPath(filepath.Base(id.Name()))
	return parsed.Shard
}

func NewShippableTSDBFile(id Identifier, opts index.ReaderOptions) (*TSDBFile, error) {
	return newShippableTSDBFile(id, opts, nil, "")
}

func postingsObjectIdentity(indexCacheLocation, filePath, storagePrefix string) (string, bool) {
	relative, err := filepath.Rel(indexCacheLocation, filePath)
	if err != nil || !filepath.IsLocal(relative) {
		return "", false
	}
	dir, filename := filepath.Split(relative)
	dir, tenant := filepath.Split(filepath.Clean(dir))
	if tenant == "." || filename == "" {
		return "", false
	}
	if dir == "" {
		// Common files live directly under the table directory. Tenant isolation
		// comes from the matcher injected by MultiTenantIndex, not the file path.
		return objectIdentity(storagePrefix, tenant, "", filename), true
	}
	parent, table := filepath.Split(filepath.Clean(dir))
	if parent != "" || table == "." {
		return "", false
	}
	return objectIdentity(storagePrefix, table, tenant, filename), true
}

func openShippableTSDBWithPostingsCache(p string, opts index.ReaderOptions, postingsCache *postingsCache, storagePrefix, indexCacheLocation string) (shipperindex.Index, error) {
	id, err := identifierFromPath(p)
	if err != nil {
		return nil, err
	}
	identity, ok := postingsObjectIdentity(indexCacheLocation, p, storagePrefix)
	if !ok {
		postingsCache = nil
	}
	return newShippableTSDBFile(id, opts, postingsCache, identity)
}

func newShippableTSDBFile(id Identifier, opts index.ReaderOptions, postingsCache *postingsCache, identity string) (*TSDBFile, error) {
	reader, err := opts.OpenReader(id.Path())
	if err != nil {
		return nil, err
	}
	idx := NewTSDBIndex(reader)
	idx.setPostingsCache(postingsCache, identity)

	file := &TSDBFile{
		Identifier: id,
		TSDBIndex:  idx,
		fileReader: reader,
	}
	file.shard = shardOfIdentifier(id)
	return file, err
}

func (f *TSDBFile) Close() error {
	f.leaseMu.Lock()
	if f.closed {
		f.leaseMu.Unlock()
		return nil
	}
	f.closed = true
	closeReader := f.leases == 0
	f.leaseMu.Unlock()
	if !closeReader {
		return nil
	}
	return f.TSDBIndex.Close()
}

func (f *TSDBFile) releaseCursor() {
	f.leaseMu.Lock()
	f.leases--
	closeReader := f.closed && f.leases == 0
	f.leaseMu.Unlock()
	if closeReader {
		// The file owner already requested closure. Report a shutdown error
		// here since that Close call has returned.
		if err := f.TSDBIndex.Close(); err != nil {
			level.Error(util_log.Logger).Log("msg", "failed to close retired TSDB index reader", "err", err)
		}
	}
}

func (f *TSDBFile) Reader() (io.ReadSeekCloser, error) {
	return f.fileReader.RawFileReader()
}

// nolint
// TSDBIndex is backed by an IndexReader
// and translates the IndexReader to an Index implementation
// It loads the file into memory and doesn't keep a file descriptor open
type TSDBIndex struct {
	reader        IndexReader
	chunkFilterMu sync.Mutex
	chunkFilter   chunk.RequestChunkFilterer
	postingsCache *postingsCache
	postingsID    string
}

func (i *TSDBIndex) setPostingsCache(c *postingsCache, identity string) {
	i.postingsCache = c
	i.postingsID = identity
}

// Return the index as well as the underlying raw file reader which isn't exposed as an index
// method but is helpful for building an io.reader for the index shipper
func NewTSDBIndexFromFile(location string, opts index.ReaderOptions) (*TSDBIndex, GetRawFileReaderFunc, error) {
	reader, err := opts.OpenReader(location)
	if err != nil {
		return nil, nil, err
	}

	return NewTSDBIndex(reader), func() (io.ReadSeekCloser, error) {
		return reader.RawFileReader()
	}, nil
}

func NewTSDBIndex(reader IndexReader) *TSDBIndex {
	return &TSDBIndex{
		reader: reader,
	}
}

func (i *TSDBIndex) Close() error {
	return i.reader.Close()
}

func (i *TSDBIndex) Bounds() (model.Time, model.Time) {
	from, through := i.reader.Bounds()
	return model.Time(from), model.Time(through)
}

func (i *TSDBIndex) SetChunkFilterer(chunkFilter chunk.RequestChunkFilterer) {
	i.chunkFilterMu.Lock()
	i.chunkFilter = chunkFilter
	i.chunkFilterMu.Unlock()
}

func (i *TSDBIndex) getChunkFilter() chunk.RequestChunkFilterer {
	i.chunkFilterMu.Lock()
	f := i.chunkFilter
	i.chunkFilterMu.Unlock()
	return f
}

// fn must NOT capture the chunks. They're reused across series iterations and returned to
// a pool after completion. The labels may be retained, even after the index is closed (see
// index.SeriesScan.Series); the compactor relies on this to avoid copying them.
// Iteration will stop if the callback returns true.
// Accepts a userID argument in order to implement `Index` interface, but since this is a single tenant index,
// it is ignored (it's enforced elsewhere in index selection)
func (i *TSDBIndex) ForSeries(ctx context.Context, _ string, fpFilter index.FingerprintFilter, from model.Time, through model.Time, fn func(labels.Labels, model.Fingerprint, []index.ChunkMeta) (stop bool), matchers ...*labels.Matcher) error {
	var shouldFilter func(labels.Labels) bool
	if f := i.getChunkFilter(); f != nil {
		if filterer := f.ForRequest(ctx); filterer != nil {
			shouldFilter = filterer.ShouldFilter
		}
	}
	return i.forSeriesAndLabels(ctx, fpFilter, shouldFilter, from, through, fn, matchers...)
}

// forSeriesAndLabels calls fn for each matching series. It skips the series for which
// shouldFilter, if not nil, returns true.
func (i *TSDBIndex) forSeriesAndLabels(ctx context.Context, fpFilter index.FingerprintFilter, shouldFilter func(labels.Labels) bool, from model.Time, through model.Time, fn func(labels.Labels, model.Fingerprint, []index.ChunkMeta) (stop bool), matchers ...*labels.Matcher) error {
	// TODO(owen-d): use pool

	var ls labels.Labels
	chks := ChunkMetasPool.Get()
	defer func() { ChunkMetasPool.Put(chks) }()

	return i.forPostings(ctx, fpFilter, from, through, matchers, func(p index.Postings) error {
		scan := i.reader.NewSeriesScan()
		defer scan.Close()

		for p.Next() {
			hash, err := scan.Series(p.At(), int64(from), int64(through), &ls, &chks, nil)
			if err != nil {
				return err
			}

			// skip series that belong to different shards
			if fpFilter != nil && !fpFilter.Match(model.Fingerprint(hash)) {
				continue
			}

			if shouldFilter != nil && shouldFilter(ls) {
				continue
			}

			if stop := fn(ls, model.Fingerprint(hash), chks); stop {
				break
			}
		}
		return p.Err()
	})

}

// Same as ForSeries, but the callback fn does not take a Labels parameter.
// If filterer is non-nil, it is applied to each series, only decoding the labels needed by the filterer.
func (i *TSDBIndex) forSeriesNoLabels(ctx context.Context, fpFilter index.FingerprintFilter, filterer chunk.Filterer, from model.Time, through model.Time, fn func(model.Fingerprint, []index.ChunkMeta) (stop bool), matchers ...*labels.Matcher) error {
	chks := ChunkMetasPool.Get()
	defer func() { ChunkMetasPool.Put(chks) }()

	// Only decode labels needed by the filterer.
	var (
		lbls *labels.Labels
		by   map[string]struct{}
	)
	if filterer != nil {
		lbls = new(labels.Labels)
		names := filterer.RequiredLabelNames()
		by = make(map[string]struct{}, len(names))
		for _, n := range names {
			by[n] = struct{}{}
		}
	}

	return i.forPostings(ctx, fpFilter, from, through, matchers, func(p index.Postings) error {
		scan := i.reader.NewSeriesScan()
		defer scan.Close()

		for p.Next() {
			hash, err := scan.Series(p.At(), int64(from), int64(through), lbls, &chks, by)
			if err != nil {
				return err
			}

			// skip series that belong to different shards
			if fpFilter != nil && !fpFilter.Match(model.Fingerprint(hash)) {
				continue
			}

			if filterer != nil && filterer.ShouldFilter(*lbls) {
				continue
			}

			if stop := fn(model.Fingerprint(hash), chks); stop {
				break
			}
		}
		return p.Err()
	})
}

// forPostings calls fn with the postings matching matchers.
// fn must not keep the postings as they are closed when fn returns.
func (i *TSDBIndex) forPostings(
	ctx context.Context,
	fpFilter index.FingerprintFilter,
	_, _ model.Time,
	matchers []*labels.Matcher,
	fn func(index.Postings) error,
) error {
	p, err := i.postings(ctx, fpFilter, matchers)
	if err != nil {
		return err
	}
	defer p.Close()
	return fn(p)
}

func (i *TSDBIndex) postings(ctx context.Context, fpFilter index.FingerprintFilter, matchers []*labels.Matcher) (index.Postings, error) {
	var p index.Postings
	var err error
	postingsCache, postingsID := i.postingsCache, i.postingsID
	if postingsCache != nil {
		p, err = postingsCache.cachedPostings(ctx, postingsKey(postingsID, matchers), func() (index.Postings, error) {
			return PostingsForMatchers(i.reader, nil, matchers...)
		})
		if err == nil {
			p = i.reader.ShardPostings(p, fpFilter)
		}
	} else {
		p, err = PostingsForMatchers(i.reader, fpFilter, matchers...)
	}
	return p, err
}

func (i *TSDBIndex) GetChunkRefs(ctx context.Context, userID string, from, through model.Time, res []logproto.ChunkRefWithSizingInfo, fpFilter index.FingerprintFilter, matchers ...*labels.Matcher) ([]logproto.ChunkRefWithSizingInfo, error) {
	if res == nil {
		res = ChunkRefsPool.Get()
	}
	res = res[:0]

	addChunksToResult := func(fp model.Fingerprint, chks []index.ChunkMeta) (stop bool) {
		for _, chk := range chks {
			res = append(res, logproto.ChunkRefWithSizingInfo{
				ChunkRef: logproto.ChunkRef{
					UserID:      userID, // assumed to be the same, will be enforced by caller.
					Fingerprint: uint64(fp),
					From:        chk.From(),
					Through:     chk.Through(),
					Checksum:    chk.Checksum,
				},
				KB:      chk.KB,
				Entries: chk.Entries,
			})
		}
		return false
	}

	var filterer chunk.Filterer
	if f := i.getChunkFilter(); f != nil {
		filterer = f.ForRequest(ctx)
	}
	err := i.forSeriesNoLabels(ctx, fpFilter, filterer, from, through, addChunksToResult, matchers...)
	return res, err
}

func (i *TSDBIndex) Series(ctx context.Context, _ string, from, through model.Time, res []Series, fpFilter index.FingerprintFilter, matchers ...*labels.Matcher) ([]Series, error) {
	if res == nil {
		res = SeriesPool.Get()
	}
	res = res[:0]

	if err := i.ForSeries(ctx, "", fpFilter, from, through, func(ls labels.Labels, fp model.Fingerprint, chks []index.ChunkMeta) (stop bool) {
		if len(chks) == 0 {
			return
		}
		res = append(res, Series{
			Labels:      ls.Copy(),
			Fingerprint: fp,
		})
		return false
	}, matchers...); err != nil {
		return nil, err
	}

	return res, nil
}

func (i *TSDBIndex) LabelNames(_ context.Context, _ string, _, _ model.Time, matchers ...*labels.Matcher) ([]string, error) {
	if len(matchers) == 0 {
		return i.reader.LabelNames()
	}

	return labelNamesWithMatchers(i.reader, matchers...)
}

func (i *TSDBIndex) LabelValues(_ context.Context, _ string, _, _ model.Time, name string, matchers ...*labels.Matcher) ([]string, error) {
	if len(matchers) != 0 {
		return labelValuesWithMatchers(i.reader, name, matchers...)
	}

	labelValues, err := i.reader.LabelValues(name)
	if err != nil {
		return nil, err
	}

	// cloning the string
	return cloneStringList(labelValues), nil
}

func (i *TSDBIndex) Checksum() uint32 {
	return i.reader.Checksum()
}

func (i *TSDBIndex) Identifier(string) SingleTenantTSDBIdentifier {
	lower, upper := i.Bounds()
	return SingleTenantTSDBIdentifier{
		TS:       time.Now(),
		From:     lower,
		Through:  upper,
		Checksum: i.Checksum(),
	}
}

// Stats adds the stats of the series matching matchers to acc. If timeFilter is
// not nil, only the chunks it includes are counted, so a series whose chunks
// are all excluded does not count as a stream.
func (i *TSDBIndex) Stats(ctx context.Context, _ string, from, through model.Time, acc IndexStatsAccumulator, fpFilter index.FingerprintFilter, timeFilter index.ChunkFilter, matchers ...*labels.Matcher) error {
	return i.forPostings(ctx, fpFilter, from, through, matchers, func(p index.Postings) error {
		// TODO(owen-d): use pool
		var ls labels.Labels
		var filterer chunk.Filterer
		by := make(map[string]struct{})
		if f := i.getChunkFilter(); f != nil {
			filterer = f.ForRequest(ctx)
			if filterer != nil {
				for _, k := range filterer.RequiredLabelNames() {
					by[k] = struct{}{}
				}
			}
		}

		scan := i.reader.NewSeriesScan()
		defer scan.Close()

		for p.Next() {
			fp, stats, err := scan.ChunkStats(p.At(), int64(from), int64(through), &ls, by, timeFilter)
			if err != nil {
				return err
			}

			// skip series that belong to different shards
			if fpFilter != nil && !fpFilter.Match(model.Fingerprint(fp)) {
				continue
			}

			if filterer != nil && filterer.ShouldFilter(ls) {
				continue
			}

			if stats.Entries > 0 {
				// need to add stream
				acc.AddStream(model.Fingerprint(fp))
				acc.AddChunkStats(stats)
			}
		}
		return p.Err()
	})
}

// Volume returns the volumes of the series described by the passed
// matchers by the names of the passed matchers. All non-requested labels are
// aggregated into the requested series.
//
// ex: Imagine we have two labels: 'foo' and 'fizz' each with two values 'a'
// and 'b'. Called with the matcher `{foo="a"}`, Volume returns the
// aggregated size of the series `{foo="a"}`. If Volume with
// `{foo=~".+", fizz=~".+"}, it returns the volumes aggregated as follows:
//
// {foo="a", fizz="a"}
// {foo="a", fizz="b"}
// {foo="b", fizz="a"}
// {foo="b", fizz="b"}
//
// Volume optionally accepts a slice of target labels. If provided, volumes are aggregated
// into those labels only. For example, given the matcher {fizz=~".+"} and target labels of []string{"foo"},
// volumes would be aggregated as follows:
//
// {foo="a"} which would be the sum of {foo="a", fizz="a"} and {foo="a", fizz="b"}
// {foo="b"} which would be the sum of {foo="b", fizz="a"} and {foo="b", fizz="b"}
func (i *TSDBIndex) Volume(
	ctx context.Context,
	_ string,
	from, through model.Time,
	acc VolumeAccumulator,
	fpFilter index.FingerprintFilter,
	_ index.ChunkFilter,
	targetLabels []string,
	aggregateBy string,
	matchers ...*labels.Matcher,
) error {
	ctx, sp := tracer.Start(ctx, "Index.Volume")
	defer sp.End()

	labelsToMatch, matchers, includeAll := util.PrepareLabelsAndMatchers(targetLabels, matchers, TenantLabel)

	seriesNames := make(map[uint64]string)
	seriesLabelsBuilder := labels.NewScratchBuilder(len(labelsToMatch))

	aggregateBySeries := seriesvolume.AggregateBySeries(aggregateBy) || aggregateBy == ""
	var by map[string]struct{}
	var filterer chunk.Filterer
	if f := i.getChunkFilter(); f != nil {
		filterer = f.ForRequest(ctx)
	}
	if !includeAll && (aggregateBySeries || len(targetLabels) > 0) {
		by = make(map[string]struct{}, len(labelsToMatch))
		for k := range labelsToMatch {
			by[k] = struct{}{}
		}

		// If we are aggregating by series, we need to include all labels in the series required for filtering chunks.
		if filterer != nil {
			for _, k := range filterer.RequiredLabelNames() {
				by[k] = struct{}{}
			}
		}
	}

	return i.forPostings(ctx, fpFilter, from, through, matchers, func(p index.Postings) error {
		var ls labels.Labels
		scan := i.reader.NewSeriesScan()
		defer scan.Close()

		for p.Next() {
			fp, stats, err := scan.ChunkStats(p.At(), int64(from), int64(through), &ls, by, nil)
			if err != nil {
				return fmt.Errorf("series volume: %w", err)
			}

			// skip series that belong to different shards
			if fpFilter != nil && !fpFilter.Match(model.Fingerprint(fp)) {
				continue
			}

			if filterer != nil && filterer.ShouldFilter(ls) {
				continue
			}

			if stats.Entries > 0 {
				var labelVolumes map[string]uint64

				if aggregateBySeries {
					seriesLabelsBuilder.Reset()
					ls.Range(func(l labels.Label) {
						if _, ok := labelsToMatch[l.Name]; l.Name != TenantLabel && includeAll || ok {
							seriesLabelsBuilder.Add(l.Name, l.Value)
						}
					})
				} else {
					// when aggregating by labels, capture sizes for target labels if provided,
					// otherwise for all intersecting labels
					labelVolumes = make(map[string]uint64, ls.Len())
					ls.Range(func(l labels.Label) {
						if len(targetLabels) > 0 {
							if _, ok := labelsToMatch[l.Name]; l.Name != TenantLabel && includeAll || ok {
								labelVolumes[l.Name] += stats.KB << 10
							}
						} else {
							if l.Name != TenantLabel {
								labelVolumes[l.Name] += stats.KB << 10
							}
						}
					})
				}

				seriesLabelsBuilder.Sort()
				seriesLabels := seriesLabelsBuilder.Labels()

				// If the labels are < 1k, this does not alloc
				// https://github.com/prometheus/prometheus/pull/8025
				hash := labels.StableHash(seriesLabels)
				if _, ok := seriesNames[hash]; !ok {
					seriesNames[hash] = seriesLabels.String()
				}

				if aggregateBySeries {
					if err = acc.AddVolume(seriesNames[hash], stats.KB<<10); err != nil {
						return err
					}
				} else {
					for label, volume := range labelVolumes {
						if err = acc.AddVolume(label, volume); err != nil {
							return err
						}
					}
				}
			}
		}
		return p.Err()
	})
}

func cloneStringList(strs []string) []string {
	res := make([]string, 0, len(strs))
	for _, str := range strs {
		res = append(res, strings.Clone(str))
	}
	return res
}

func (*TSDBIndex) openChunkCursors(context.Context, string, model.Time, model.Time, index.FingerprintFilter, ...*labels.Matcher) ([]sharding.ChunkCursor, error) {
	// A bare TSDBIndex can wrap a mutable head and has no file lease. Only
	// TSDBFile exposes ordered cursors with the required lifetime guarantees.
	return nil, errors.New("ordered chunk cursors require a TSDBFile")
}
