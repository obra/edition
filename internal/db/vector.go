package db

import (
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/pgvector/pgvector-go"
)

// Vector is an embedding usable as a query argument or scan destination on
// both backends. Postgres stores it as a pgvector vector; SQLite stores it as
// a little-endian float32 BLOB.
type Vector struct {
	vec []float32
}

// NewVector wraps vec. The slice is not copied.
func NewVector(vec []float32) Vector {
	return Vector{vec: vec}
}

// Slice returns the vector's components.
func (v Vector) Slice() []float32 {
	return v.vec
}

// Value encodes the vector in pgvector's text format for Postgres. The SQLite
// adapter encodes Vector arguments itself (see encodeVectorBlob).
func (v Vector) Value() (driver.Value, error) {
	return pgvector.NewVector(v.vec).Value()
}

// Scan decodes a pgvector text value from Postgres. NULL scans as an empty
// vector, matching the SQLite adapter.
func (v *Vector) Scan(src any) error {
	if src == nil {
		v.vec = nil
		return nil
	}
	var pv pgvector.Vector
	if err := pv.Scan(src); err != nil {
		return err
	}
	v.vec = pv.Slice()
	return nil
}

func encodeVectorBlob(vec []float32) []byte {
	buf := make([]byte, 4*len(vec))
	for i, f := range vec {
		binary.LittleEndian.PutUint32(buf[4*i:], math.Float32bits(f))
	}
	return buf
}

func decodeVectorBlob(buf []byte) ([]float32, error) {
	if len(buf)%4 != 0 {
		return nil, fmt.Errorf("vector blob length %d is not a multiple of 4", len(buf))
	}
	vec := make([]float32, len(buf)/4)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[4*i:]))
	}
	return vec, nil
}

// cosineDistance matches pgvector's <=> operator: 1 - cosine similarity, and
// NaN when either vector has zero magnitude.
func cosineDistance(a, b []float32) (float64, error) {
	if len(a) != len(b) {
		return 0, fmt.Errorf("different vector dimensions %d and %d", len(a), len(b))
	}
	var dot, normA, normB float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot += x * y
		normA += x * x
		normB += y * y
	}
	if normA == 0 || normB == 0 {
		return math.NaN(), nil
	}
	return 1 - dot/math.Sqrt(normA*normB), nil
}
