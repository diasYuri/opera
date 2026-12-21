// Package records contains I/O-independent durable record values shared by
// application contracts and persistence adapters.
package records

import (
	"encoding/json"
	"errors"
)

var (
	ErrConflict       = errors.New("opera record version conflict")
	ErrNotFound       = errors.New("opera record not found")
	ErrDigestMismatch = errors.New("opera record digest mismatch")
	ErrCacheMiss      = errors.New("opera cache miss")
	ErrCacheCorrupt   = errors.New("opera cache corrupt")
)

type Document struct {
	Key     string          `json:"key"`
	Version uint64          `json:"version"`
	Data    json.RawMessage `json:"data"`
}

type CASWrite struct {
	Bucket  string
	Key     string
	Version uint64
	Value   any
}
