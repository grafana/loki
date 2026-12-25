package parquet

import (
	"math"
	"slices"

	ethrift "github.com/parquet-go/parquet-go/encoding/thrift"
	"github.com/parquet-go/parquet-go/format"
	geom "github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/wkb"
)

// geospatialBBoxAccumulator accumulates a bounding box across all non-null WKB
// values written to a GEOMETRY or GEOGRAPHY column within one row group.
type geospatialBBoxAccumulator struct {
	hasX         bool // true once a non-NaN X coordinate is seen
	hasY         bool // true once a non-NaN Y coordinate is seen
	hasGeomTypes bool // true once any non-null geometry (including empty) is seen
	parseError   bool // true if any WKB value failed to parse; suppresses stats output
	xMin, xMax   float64
	yMin, yMax   float64
	hasZ         bool
	zMin, zMax   float64
	hasM         bool
	mMin, mMax   float64
	geomTypeSet  map[int32]struct{}
}

func newGeospatialBBoxAccumulator() *geospatialBBoxAccumulator {
	a := &geospatialBBoxAccumulator{}
	a.reset()
	return a
}

func (a *geospatialBBoxAccumulator) reset() {
	a.hasX = false
	a.hasY = false
	a.hasGeomTypes = false
	a.parseError = false
	a.xMin, a.xMax = math.Inf(1), math.Inf(-1)
	a.yMin, a.yMax = math.Inf(1), math.Inf(-1)
	a.hasZ = false
	a.zMin, a.zMax = math.Inf(1), math.Inf(-1)
	a.hasM = false
	a.mMin, a.mMax = math.Inf(1), math.Inf(-1)
	a.geomTypeSet = make(map[int32]struct{})
}

func (a *geospatialBBoxAccumulator) updateFromGeom(g geom.T) {
	if g == nil {
		return
	}

	// Always record the type code: empty geometries are still non-null values
	// with a defined WKB type and must appear in GeoSpatialTypes.
	if code := wkbGeomTypeCode(g); code != 0 {
		a.geomTypeSet[code] = struct{}{}
		a.hasGeomTypes = true
	}

	a.accumulateCoords(g)
}

func (a *geospatialBBoxAccumulator) accumulateCoords(g geom.T) {
	if g == nil {
		return
	}
	if gc, ok := g.(*geom.GeometryCollection); ok {
		for _, child := range gc.Geoms() {
			a.accumulateCoords(child)
		}
		return
	}

	layout := g.Layout()
	stride := layout.Stride()
	if stride < 2 {
		return
	}
	zIdx := layout.ZIndex()
	mIdx := layout.MIndex()
	coords := g.FlatCoords()

	for i := 0; i+stride <= len(coords); i += stride {
		x := coords[i]
		if !math.IsNaN(x) {
			if !a.hasX || x < a.xMin {
				a.xMin = x
			}
			if !a.hasX || x > a.xMax {
				a.xMax = x
			}
			a.hasX = true
		}

		y := coords[i+1]
		if !math.IsNaN(y) {
			if !a.hasY || y < a.yMin {
				a.yMin = y
			}
			if !a.hasY || y > a.yMax {
				a.yMax = y
			}
			a.hasY = true
		}

		if zIdx >= 0 {
			z := coords[i+zIdx]
			if !math.IsNaN(z) {
				if !a.hasZ || z < a.zMin {
					a.zMin = z
				}
				if !a.hasZ || z > a.zMax {
					a.zMax = z
				}
				a.hasZ = true
			}
		}

		if mIdx >= 0 {
			m := coords[i+mIdx]
			if !math.IsNaN(m) {
				if !a.hasM || m < a.mMin {
					a.mMin = m
				}
				if !a.hasM || m > a.mMax {
					a.mMax = m
				}
				a.hasM = true
			}
		}
	}
}

func (a *geospatialBBoxAccumulator) accumulatePage(page Page) {
	reader := page.Values()
	var buf [64]Value
	for {
		n, err := reader.ReadValues(buf[:])
		for _, v := range buf[:n] {
			if v.IsNull() {
				continue
			}
			g, parseErr := wkb.Unmarshal(v.ByteArray())
			if parseErr != nil {
				// A non-null value that cannot be parsed makes the stats
				// unreliable for this chunk; suppress them entirely.
				a.parseError = true
				return
			}
			a.updateFromGeom(g)
		}
		if err != nil {
			break
		}
	}
}

func (a *geospatialBBoxAccumulator) toGeospatialStatistics() format.GeospatialStatistics {
	// Suppress stats entirely if a WKB parse error occurred: the accumulated
	// data would describe only a subset of the column chunk values.
	if a.parseError || !a.hasGeomTypes {
		return format.GeospatialStatistics{}
	}

	geomTypes := make([]int32, 0, len(a.geomTypeSet))
	for t := range a.geomTypeSet {
		geomTypes = append(geomTypes, t)
	}
	slices.Sort(geomTypes)

	stats := format.GeospatialStatistics{
		GeoSpatialTypes: geomTypes,
	}

	// BBox is only meaningful when both X and Y have at least one non-NaN coordinate.
	if a.hasX && a.hasY {
		bbox := format.BoundingBox{
			XMin: a.xMin,
			XMax: a.xMax,
			YMin: a.yMin,
			YMax: a.yMax,
		}
		if a.hasZ {
			bbox.ZMin = ethrift.New(a.zMin)
			bbox.ZMax = ethrift.New(a.zMax)
		}
		if a.hasM {
			bbox.MMin = ethrift.New(a.mMin)
			bbox.MMax = ethrift.New(a.mMax)
		}
		stats.BBox = bbox
	}

	return stats
}

// wkbGeomTypeCode returns the OGC WKB geometry type code for g.
// Base codes: 1=Point, 2=LineString, 3=Polygon, 4=MultiPoint,
// 5=MultiLineString, 6=MultiPolygon, 7=GeometryCollection.
// Z variants add 1000, M variants add 2000, ZM variants add 3000.
func wkbGeomTypeCode(g geom.T) int32 {
	var base int32
	switch g.(type) {
	case *geom.Point:
		base = 1
	case *geom.LineString:
		base = 2
	case *geom.Polygon:
		base = 3
	case *geom.MultiPoint:
		base = 4
	case *geom.MultiLineString:
		base = 5
	case *geom.MultiPolygon:
		base = 6
	case *geom.GeometryCollection:
		base = 7
	default:
		return 0
	}
	switch g.Layout() {
	case geom.XYZ:
		return base + 1000
	case geom.XYM:
		return base + 2000
	case geom.XYZM:
		return base + 3000
	}
	return base
}
