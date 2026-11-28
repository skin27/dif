package service

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"
)

// stamp is what the watcher knows of one file without reading it.
type stamp struct {
	path    string
	size    int64
	mtime   int64  // nanoseconds
	target  string // of a symlink: the file it leads to
	missing bool
}

// stamps are the fingerprint of the inputs of a watching service: the visible
// flow files of its directories, its explicit files and the documents the
// running program was built from, sorted by path.
type stamps []stamp

// scanInputs looks at the files a watching service is built from: the visible
// flow files of its directories, its explicit files and extra, the local
// documents of the running program (its imports too). A file that is gone has
// a stable stamp. ok is false when a directory or a file cannot be looked at:
// such a scan says nothing about a change.
func scanInputs(o Options, extra []string) (stamps, bool) {
	seen := map[string]bool{}
	var out stamps
	add := func(path string) bool {
		if seen[path] {
			return true
		}
		seen[path] = true
		st := stamp{path: path}
		info, err := os.Lstat(path)
		if err == nil && info.Mode()&fs.ModeSymlink != 0 {
			// A ConfigMap changes by pointing its symlinks at new files.
			st.target, _ = filepath.EvalSymlinks(path)
			info, err = os.Stat(path)
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
			st.missing = true
		case err != nil:
			return false
		case info.Mode().IsRegular():
			st.size, st.mtime = info.Size(), info.ModTime().UnixNano()
		default:
			st.size = -1 // not a file: it is never loaded
		}
		out = append(out, st)
		return true
	}
	for _, dir := range o.Dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, false
		}
		for _, e := range entries {
			if visibleFlowFile(e.Name()) && !add(filepath.Join(dir, e.Name())) {
				return nil, false
			}
		}
	}
	for _, path := range o.Files {
		if filepath.Ext(path) == "" {
			path += ".json" // as resolveInputs names it
		}
		if !add(path) {
			return nil, false
		}
	}
	for _, path := range extra {
		if !add(path) {
			return nil, false
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out, true
}

// retryScans is how many unchanged scans pass before a rejected program is
// tried again: a document it would import, outside the watched files, may
// have been fixed.
const retryScans = 10

// watcher looks at the inputs of a service at an interval and signals on
// changes when they differ from what the last reload attempt saw. It signals
// only what two scans in a row saw, so that a file that is being written is
// not loaded half.
type watcher struct {
	options  Options
	interval time.Duration
	logger   *slog.Logger
	changes  chan struct{}
	scan     func(Options, []string) (stamps, bool)

	// Of the scanning goroutine (or the test that calls tick).
	prev       stamps
	prevOK     bool
	prevEpoch  int
	unreadable bool

	mu        sync.Mutex
	extra     []string // the local documents of the running program
	epoch     int      // counts the changes of extra
	attempted stamps   // what the last reload attempt saw
	known     bool     // attempted is set
	rejected  bool     // the last attempt was rejected: it is tried again now and then
	unchanged int      // stable scans equal to attempted since the last attempt
	pending   stamps   // the stable scan that was signalled
}

func newWatcher(o Options, logger *slog.Logger) *watcher {
	return &watcher{options: o, interval: duration(o.WatchInterval), logger: logger, changes: make(chan struct{}, 1), scan: scanInputs}
}

// run scans until ctx is done.
func (w *watcher) run(ctx context.Context) {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.tick()
		}
	}
}

// tick scans once.
func (w *watcher) tick() {
	w.mu.Lock()
	extra, epoch := w.extra, w.epoch
	w.mu.Unlock()
	cur, ok := w.scan(w.options, extra)
	if !ok {
		// Not a change and not a failure of a program: wait until it reads again.
		if !w.unreadable {
			w.unreadable = true
			w.logger.Warn("watch unreadable")
		}
		w.prevOK = false
		return
	}
	w.unreadable = false
	stable := w.prevOK && w.prevEpoch == epoch && slices.Equal(cur, w.prev)
	w.prev, w.prevOK, w.prevEpoch = cur, true, epoch
	if !stable {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if epoch != w.epoch {
		return // a reload changed the documents meanwhile: this scan is of the old ones
	}
	if w.known && slices.Equal(cur, w.attempted) {
		if !w.rejected {
			return
		}
		if w.unchanged++; w.unchanged < retryScans {
			return
		}
	}
	w.pending = cur
	select {
	case w.changes <- struct{}{}:
	default:
	}
}

// begin starts a reload attempt after a signal on changes: it returns the
// fingerprint to load. again is true when it is the one that was rejected
// before, tried again; ok is false when the signal is out of date.
func (w *watcher) begin() (fp stamps, again, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.known && slices.Equal(w.pending, w.attempted) {
		if !w.rejected || w.unchanged < retryScans {
			return nil, false, false
		}
		again = true
	}
	w.attempted, w.known, w.unchanged = w.pending, true, 0
	return w.pending, again, true
}

// documents returns the local documents of the running program.
func (w *watcher) documents() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.extra
}

// retry forgets the last attempt, so that the next stable scan is signalled
// whatever it is.
func (w *watcher) retry() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.known, w.rejected = false, false
}

// reject records that the last attempt was rejected; with again it is tried
// again after retryScans unchanged scans.
func (w *watcher) reject(again bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rejected, w.unchanged = again, 0
}

// loaded records the program that runs now: its local documents and what a
// scan of the inputs with them saw when it was loaded (known false: unknown,
// so that the next stable scan is loaded).
func (w *watcher) loaded(documents []string, base stamps, known bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.extra, w.attempted, w.known, w.rejected, w.unchanged = documents, base, known, false, 0
	w.epoch++
}
