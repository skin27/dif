package channels

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

// HistoryConfig turns on the message history: a log of the state transitions
// of the messages, kept in the history directory under Directory. Its presence
// is what turns history on; every field has a default. The log itself is
// internal/history; the configuration lives here because it is part of the
// channels block and shares its directory and its lock.
type HistoryConfig struct {
	// Record is "all" (default): every flow is recorded unless it says
	// history: false; or "marked": only flows that say history: true.
	Record string `json:"record,omitempty"`
	// MaxBytes bounds the size of the history; the oldest segments are
	// dropped. Default 1 GiB, at least 8 MiB.
	MaxBytes int64 `json:"maxBytes,omitempty"`
	// RetentionMS drops segments older than this many milliseconds; 0 keeps
	// them until MaxBytes is reached.
	RetentionMS int64 `json:"retention,omitempty"`
	// SnapshotEvery is how many transitions a whole copy of the message is
	// written at least once. Default 32, between 1 and 1024.
	SnapshotEvery int `json:"snapshotEvery,omitempty"`
	// MaxValueBytes is the largest body or header that is stored; a larger
	// one is recorded as omitted, with its size. Default 1 MiB, at most 64 MiB.
	MaxValueBytes int `json:"maxValueBytes,omitempty"`
	// Sync is "interval" (default): fsync about once a second; or "exchange":
	// fsync when an exchange ends.
	Sync string `json:"sync,omitempty"`
}

// History modes and sync policies.
const (
	HistoryRecordAll    = "all"
	HistoryRecordMarked = "marked"
	HistorySyncInterval = "interval"
	HistorySyncExchange = "exchange"

	// HistoryDirectory is the name of the history directory inside Directory.
	HistoryDirectory = "history"
)

// configureHistory validates the history block and fills in its defaults.
func (r *Runtime) configureHistory() error {
	if r.config.History == nil {
		return nil
	}
	c := *r.config.History // callers may reuse or modify their Config after Open
	if r.config.Directory == "" {
		return errors.New("history: requires a directory (channels.directory)")
	}
	switch c.Record {
	case "":
		c.Record = HistoryRecordAll
	case HistoryRecordAll, HistoryRecordMarked:
	default:
		return errors.New(`history: record must be "all" or "marked"`)
	}
	switch c.Sync {
	case "":
		c.Sync = HistorySyncInterval
	case HistorySyncInterval, HistorySyncExchange:
	default:
		return errors.New(`history: sync must be "interval" or "exchange"`)
	}
	if c.MaxBytes == 0 {
		c.MaxBytes = 1 << 30
	}
	if c.MaxBytes < 8<<20 {
		return errors.New("history: maxBytes must be at least 8388608 (8 MiB)")
	}
	if c.RetentionMS < 0 || c.RetentionMS > int64((1<<63-1)/time.Millisecond) {
		return errors.New("history: retention must be a number of milliseconds, 0 or more")
	}
	if c.SnapshotEvery == 0 {
		c.SnapshotEvery = 32
	}
	if c.SnapshotEvery < 1 || c.SnapshotEvery > 1024 {
		return errors.New("history: snapshotEvery must be between 1 and 1024")
	}
	if c.MaxValueBytes == 0 {
		c.MaxValueBytes = 1 << 20
	}
	if c.MaxValueBytes < 1 || c.MaxValueBytes > 64<<20 {
		return fmt.Errorf("history: maxValueBytes must be between 1 and %d (64 MiB)", 64<<20)
	}
	r.config.History = &c
	return nil
}

// History returns the history configuration with its defaults filled in, and
// the directory of the history; false when history is not configured.
func (r *Runtime) History() (HistoryConfig, string, bool) {
	if r.config.History == nil {
		return HistoryConfig{}, "", false
	}
	return *r.config.History, filepath.Join(r.config.Directory, HistoryDirectory), true
}
