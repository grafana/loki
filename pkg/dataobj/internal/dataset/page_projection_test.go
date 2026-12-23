package dataset

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/dataobj/internal/format"
	"github.com/grafana/loki/v3/pkg/dataobj/internal/metadata/datasetmd"
	"github.com/grafana/loki/v3/pkg/memory"
)

func Test_pageReader_readProjection(t *testing.T) {
	for _, e := range messageEncodings {
		opts := BuilderOptions{
			PageSizeHint: 1 << 20,
			Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "message"},
			Compression:  datasetmd.COMPRESSION_TYPE_NONE,
			Encoding:     e.encoding,
		}

		t.Run(e.encoding.String()+" projects sparse and dense rows from a nonzero cursor", func(t *testing.T) {
			var rows []*string
			for range 20 {
				rows = append(rows, nullableStrings("prefix", "", nil, "hello 世界", "\x00\xff", "suffix")...)
			}
			page := &countingPage{MemPage: buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, rows)}
			reader := newPageReader(page, opts.Type.Physical, opts.Compression)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			var scratch, output memory.Allocator
			defer scratch.Free()
			defer output.Free()
			for _, stride := range []int{17, 2, 1} {
				_, err := reader.Seek(7, io.SeekStart)
				require.NoError(t, err)
				selected := newSelection(&scratch, len(rows), false)
				var want []*string
				for i := 7; i < len(rows); i += stride {
					selected.set(i)
					want = append(want, rows[i])
				}
				projection := &pageProjection{selected: selected.slice(7, len(rows)), output: &output}
				arr, err := reader.read(t.Context(), &scratch, projection.selected.n, projection)
				require.NoError(t, err)
				require.Equal(t, int64(len(rows)), reader.nextRow)
				scratch.Reclaim()
				require.Equal(t, want, readNullableStrings(arr))
				output.Reclaim()
			}
			require.Equal(t, 1, page.loads)
		})

		t.Run(e.encoding.String()+" distinguishes present empty messages from nulls on a page with no payload", func(t *testing.T) {
			rows := nullableStrings("", nil, "", nil, "")
			page := buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, rows)
			reader := newPageReader(page, opts.Type.Physical, opts.Compression)
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			var scratch, output memory.Allocator
			defer scratch.Free()
			defer output.Free()
			projection := &pageProjection{selected: selectionOf(&scratch, len(rows), 0, 1, 3, 4), output: &output}
			arr, err := reader.read(t.Context(), &scratch, len(rows), projection)
			require.NoError(t, err)
			require.Equal(t, nullableStrings("", nil, nil, ""), readNullableStrings(arr))
		})

		messages := []string{"hello world", "another log line", "last line"}
		rows := nullableStrings(messages[0], nil, messages[1], messages[2])
		for name, values := range e.malformedPages(t) {
			t.Run(e.encoding.String()+" returns an error for a selected row of a page with "+name+" and the right rows after a retry", func(t *testing.T) {
				page := buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, rows)
				body := bytes.Clone(pageBody(page))
				presenceSize, n := binary.Uvarint(body)
				require.Positive(t, n)
				valuesStart := n + int(presenceSize)
				require.LessOrEqual(t, valuesStart, len(body))
				require.Equal(t, e.encode(t, messages), body[valuesStart:])
				setPageBody(page, append(bytes.Clone(body[:valuesStart]), values...))

				reader := newPageReader(page, opts.Type.Physical, opts.Compression)
				t.Cleanup(func() { require.NoError(t, reader.Close()) })
				var scratch, output memory.Allocator
				defer scratch.Free()
				defer output.Free()
				projection := &pageProjection{selected: selectionOf(&scratch, len(rows), 0, 1, 3), output: &output}
				arr, err := reader.read(t.Context(), &scratch, len(rows), projection)
				require.Error(t, err)
				require.NotErrorIs(t, err, io.EOF)
				require.Nil(t, arr)
				require.Zero(t, reader.nextRow)

				setPageBody(page, body)
				arr, err = reader.read(t.Context(), &scratch, len(rows), projection)
				require.NoError(t, err)
				require.Equal(t, nullableStrings(messages[0], nil, messages[2]), readNullableStrings(arr))
				require.Equal(t, int64(len(rows)), reader.nextRow)
			})
		}
	}

	dictionaryOpts := BuilderOptions{
		PageSizeHint: 1024,
		Type:         ColumnType{Physical: datasetmd.PHYSICAL_TYPE_BINARY, Logical: "label"},
		Compression:  datasetmd.COMPRESSION_TYPE_NONE,
		Encoding:     datasetmd.ENCODING_TYPE_DICTIONARY,
	}

	t.Run("dictionary projects sparse rows across byte boundaries with nulls and empty values", func(t *testing.T) {
		opts := dictionaryOpts
		opts.Compression = datasetmd.COMPRESSION_TYPE_ZSTD
		var rows []*string
		for range 12 {
			rows = append(rows, nullableStrings("alpha", nil, "", "alpha", "beta", nil, "beta", "alpha", "beta")...)
		}
		reader := newPageReader(buildNullablePage(t, format.ColumnarVersionPageChecksum, opts, rows), opts.Type.Physical, opts.Compression)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		var scratch, output memory.Allocator
		defer scratch.Free()
		defer output.Free()

		selected := newSelection(&scratch, len(rows)+3, false)
		for _, i := range []int{0, 1, 2, 9, 17, 64, 65, 107} {
			require.Less(t, i, len(rows))
			selected.set(i + 3)
		}
		projection := &pageProjection{selected: selected.slice(3, selected.n), output: &output}
		arr, err := reader.read(t.Context(), &scratch, len(rows), projection)
		require.NoError(t, err)
		require.Equal(t, nullableStrings("alpha", nil, "", "alpha", "beta", nil, "", "beta"), readNullableStrings(arr))
	})

	t.Run("dictionary skips invalid indices outside the projection and retries at a selected invalid index", func(t *testing.T) {
		page := buildNullablePage(t, format.ColumnarVersionPageChecksum, dictionaryOpts, nullableStrings("a", "b", "a", "b"))
		body := bytes.Clone(pageBody(page))
		corrupt := withDictionaryIndex(t, withDictionaryIndex(t, body, 4, 0, 99), 4, 3, 99)
		setPageBody(page, corrupt)
		reader := newPageReader(page, dictionaryOpts.Type.Physical, dictionaryOpts.Compression)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		var scratch, output memory.Allocator
		defer scratch.Free()
		defer output.Free()

		project := &pageProjection{selected: selectionOf(&scratch, 2, 1), output: &output}
		arr, err := reader.read(t.Context(), &scratch, 2, project)
		require.NoError(t, err)
		require.Equal(t, nullableStrings("b"), readNullableStrings(arr))
		_, err = reader.read(t.Context(), &scratch, 2, project)
		require.ErrorContains(t, err, "index 99")
		require.Equal(t, int64(2), reader.nextRow)

		setPageBody(page, body)
		arr, err = reader.read(t.Context(), &scratch, 2, project)
		require.NoError(t, err)
		require.Equal(t, nullableStrings("b"), readNullableStrings(arr))
		require.Equal(t, int64(4), reader.nextRow)
	})
}
