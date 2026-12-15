package postings

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/loki/v3/pkg/memory"
)

func TestCompareRows(t *testing.T) {
	tests := []struct {
		name string
		a, b Row
		want int
	}{
		{
			name: "Kind dominates: bloom before label",
			a:    Row{Kind: KindBloom, ColumnName: "z", LabelValue: "z", MinTimestamp: 9, MaxTimestamp: 9, ObjectPath: "/z", SectionIndex: 9},
			b:    Row{Kind: KindLabel, ColumnName: "a", LabelValue: "a", MinTimestamp: 1, MaxTimestamp: 1, ObjectPath: "/a", SectionIndex: 0},
			want: -1,
		},
		{
			name: "ColumnName dominates within equal Kind",
			a:    Row{Kind: KindLabel, ColumnName: "a", LabelValue: "z", MinTimestamp: 9, MaxTimestamp: 9, ObjectPath: "/z", SectionIndex: 9},
			b:    Row{Kind: KindLabel, ColumnName: "b", LabelValue: "a", MinTimestamp: 1, MaxTimestamp: 1, ObjectPath: "/a", SectionIndex: 0},
			want: -1,
		},
		{
			name: "LabelValue dominates within equal Kind and ColumnName",
			a:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "a", MinTimestamp: 9, MaxTimestamp: 9, ObjectPath: "/z", SectionIndex: 9},
			b:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "b", MinTimestamp: 1, MaxTimestamp: 1, ObjectPath: "/a", SectionIndex: 0},
			want: -1,
		},
		{
			name: "MinTimestamp dominates within equal Kind, ColumnName, LabelValue",
			a:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "prod", MinTimestamp: 100, MaxTimestamp: 9, ObjectPath: "/z", SectionIndex: 9},
			b:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "prod", MinTimestamp: 200, MaxTimestamp: 1, ObjectPath: "/a", SectionIndex: 0},
			want: -1,
		},
		{
			name: "MaxTimestamp dominates within equal Kind, ColumnName, LabelValue, MinTimestamp",
			a:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "prod", MinTimestamp: 100, MaxTimestamp: 150, ObjectPath: "/z", SectionIndex: 9},
			b:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "prod", MinTimestamp: 100, MaxTimestamp: 400, ObjectPath: "/a", SectionIndex: 0},
			want: -1,
		},
		{
			name: "ObjectPath dominates SectionIndex",
			a:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "prod", MinTimestamp: 100, MaxTimestamp: 150, ObjectPath: "/a", SectionIndex: 9},
			b:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "prod", MinTimestamp: 100, MaxTimestamp: 150, ObjectPath: "/b", SectionIndex: 0},
			want: -1,
		},
		{
			name: "SectionIndex breaks final ties",
			a:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "prod", MinTimestamp: 100, MaxTimestamp: 150, ObjectPath: "/a", SectionIndex: 0},
			b:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "prod", MinTimestamp: 100, MaxTimestamp: 150, ObjectPath: "/a", SectionIndex: 3},
			want: -1,
		},
		{
			name: "fully equal rows compare equal",
			a:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "prod", MinTimestamp: 100, MaxTimestamp: 150, ObjectPath: "/a", SectionIndex: 0},
			b:    Row{Kind: KindLabel, ColumnName: "env", LabelValue: "prod", MinTimestamp: 100, MaxTimestamp: 150, ObjectPath: "/a", SectionIndex: 0},
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, CompareRows(tt.a, tt.b))
			require.Equal(t, -tt.want, CompareRows(tt.b, tt.a), "comparison must be antisymmetric")
		})
	}
}

func TestRow_LabelRow(t *testing.T) {
	t.Run("converts a label row", func(t *testing.T) {
		row := Row{
			Kind:           KindLabel,
			ObjectPath:     "/obj",
			SectionIndex:   2,
			ColumnName:     "env",
			LabelValue:     "prod",
			StreamIDBitmap: []byte{0b101},
			MinTimestamp:   10,
			MaxTimestamp:   20,
			MinShardBucket: 3,
			MaxShardBucket: 5,
		}

		require.Equal(t, LabelRow{
			Section:        SectionRef{ObjectPath: "/obj", SectionIndex: 2},
			Name:           "env",
			Value:          "prod",
			StreamIDBitmap: memory.BitmapFrom([]byte{0b101}, 8, 0),
			MinNS:          10,
			MaxNS:          20,
			MinShardBucket: 3,
			MaxShardBucket: 5,
		}, row.LabelRow())
	})
}
