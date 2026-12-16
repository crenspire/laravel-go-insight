package insight

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/str"
)

const (
	// staleAfter is how long a batch that never finished (such as a job on
	// the sync connection, which dispatches no JobProcessed) stays open
	// before the flush tick writes what it recorded.
	staleAfter = time.Minute
	// maxReady caps the entries waiting to be written, so a database that
	// is down can't fill memory. The oldest are dropped first.
	maxReady = 10000
	// insertChunk is how many rows one insert writes: 7 columns each keeps
	// a statement far below every database's limit on bound parameters.
	insertChunk = 200
)

// batch collects the entries of one request, job, command, or task.
type batch struct {
	id string
	// key names the work for batches the log handler opens, such as
	// job:<id>, and is empty for requests.
	key  string
	skip bool

	mu      sync.Mutex
	entries []pending
	last    time.Time
	dropped int
	user    string
}

// recorder keeps the open batches and the entries waiting to be written.
type recorder struct {
	insight *Insight

	// insert writes rows; tests replace it.
	insert func(ctx context.Context, rows []db.Values) error

	mu    sync.Mutex
	open  map[string]*batch
	ready []pending
}

func newRecorder(i *Insight) *recorder {
	return &recorder{insight: i, open: map[string]*batch{}, insert: insertRows}
}

// insertRows inserts rows into the entries table.
func insertRows(ctx context.Context, rows []db.Values) error {
	return db.Table(Table).Insert(ctx, rows...)
}

// newBatch returns a batch for a request: recorded, or skipped when the
// sample leaves it out.
func (r *recorder) newBatch() *batch {
	if !r.insight.sampled() {
		return &batch{skip: true}
	}

	return &batch{id: str.UUID7(), last: time.Now()}
}

// opened returns the open batch of key, opening it if needed.
func (r *recorder) opened(key string) *batch {
	r.mu.Lock()
	defer r.mu.Unlock()

	if b, ok := r.open[key]; ok {
		return b
	}
	b := r.newBatch()
	b.key = key
	r.open[key] = b

	return b
}

// finish closes the open batch of key, if there is one, and moves its
// entries to the ready list.
func (r *recorder) finish(key string) {
	r.mu.Lock()
	b, ok := r.open[key]
	delete(r.open, key)
	r.mu.Unlock()
	if ok {
		r.complete(b)
	}
}

// record adds an entry to b.
func (r *recorder) record(b *batch, at time.Time, typ string, content map[string]any, tags []string, family string) {
	if b == nil || b.skip {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	b.last = time.Now()
	if len(b.entries) >= r.insight.cfg.MaxEntriesPerBatch {
		b.dropped++
		return
	}
	b.entries = append(b.entries, pending{
		uuid:       str.UUID7(),
		batchID:    b.id,
		typ:        typ,
		familyHash: family,
		content:    content,
		tags:       tags,
		at:         at,
	})
}

// complete marks b's repeated selects, then moves its entries to the ready
// list.
func (r *recorder) complete(b *batch) {
	if b == nil || b.skip {
		return
	}
	b.mu.Lock()
	entries := b.entries
	b.entries = nil
	dropped := b.dropped
	user := b.user
	b.mu.Unlock()
	if len(entries) == 0 {
		return
	}

	r.markRepeated(entries)
	for n := range entries {
		if user != "" && entries[n].typ == TypeRequest {
			entries[n].content["user_id"] = user
			entries[n].tags = append(entries[n].tags, "user:"+user)
		}
	}
	if dropped > 0 {
		last := &entries[len(entries)-1]
		entries = append(entries, pending{
			uuid:    str.UUID7(),
			batchID: b.id,
			typ:     TypeLog,
			content: map[string]any{"level": "warning", "message": "Insight stopped recording this batch after its entry limit.", "context": map[string]any{"dropped": dropped}},
			at:      last.at,
		})
	}

	r.mu.Lock()
	r.ready = append(r.ready, entries...)
	if over := len(r.ready) - maxReady; over > 0 {
		r.ready = r.ready[over:]
	}
	r.mu.Unlock()
}

// markRepeated tags selects that ran at least NPlusOneThreshold times in the
// batch as likely N+1 queries.
func (r *recorder) markRepeated(entries []pending) {
	threshold := r.insight.cfg.NPlusOneThreshold
	if threshold == 0 {
		return
	}
	counts := map[string]int{}
	for _, e := range entries {
		if e.typ == TypeQuery && isSelect(e.content) {
			counts[e.familyHash]++
		}
	}
	for n, e := range entries {
		if e.typ != TypeQuery || counts[e.familyHash] < threshold || !isSelect(e.content) {
			continue
		}
		entries[n].content["n_plus_one"] = true
		entries[n].content["repeated"] = counts[e.familyHash]
		entries[n].tags = append(entries[n].tags, "n+1")
	}
}

// takeStale closes the open batches that recorded nothing for staleAfter.
func (r *recorder) takeStale(now time.Time) []*batch {
	r.mu.Lock()
	defer r.mu.Unlock()

	var stale []*batch
	for key, b := range r.open {
		b.mu.Lock()
		idle := now.Sub(b.last) >= staleAfter
		b.mu.Unlock()
		if idle {
			stale = append(stale, b)
			delete(r.open, key)
		}
	}

	return stale
}

// write inserts the ready entries.
func (r *recorder) write(ctx context.Context) error {
	r.mu.Lock()
	ready := r.ready
	r.ready = nil
	r.mu.Unlock()
	if len(ready) == 0 {
		return nil
	}

	ctx = WithoutRecording(ctx)
	var errs []error
	for start := 0; start < len(ready); start += insertChunk {
		rows := make([]db.Values, 0, insertChunk)
		for _, e := range ready[start:min(start+insertChunk, len(ready))] {
			rows = append(rows, e.values())
		}
		if err := r.insert(ctx, rows); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// isSelect reports whether a query entry reads rows.
func isSelect(content map[string]any) bool {
	sql, _ := content["sql"].(string)
	sql = strings.TrimSpace(strings.ToLower(sql))

	return strings.HasPrefix(sql, "select") || strings.HasPrefix(sql, "with")
}

// family returns the family hash of the parts.
func family(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))

	return hex.EncodeToString(sum[:16])
}

type (
	batchKey struct{}
	offKey   struct{}
)

// withBatch returns a copy of ctx whose entries go into b.
func withBatch(ctx context.Context, b *batch) context.Context {
	return context.WithValue(ctx, batchKey{}, b)
}

// batchOf returns the batch of ctx's request, or nil.
func batchOf(ctx context.Context) *batch {
	b, _ := ctx.Value(batchKey{}).(*batch)

	return b
}

// WithoutRecording returns a copy of ctx whose queries, log lines, and other
// entries Insight doesn't record. Insight writes its own entries and serves
// its dashboard with such a context.
func WithoutRecording(ctx context.Context) context.Context {
	return context.WithValue(ctx, offKey{}, true)
}

// recording reports whether ctx's entries may be recorded.
func recording(ctx context.Context) bool {
	if ctx.Value(offKey{}) != nil {
		return false
	}
	if b := batchOf(ctx); b != nil && b.skip {
		return false
	}

	return true
}
