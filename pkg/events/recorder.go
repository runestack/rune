// Package events provides the persisted, node-local event log that
// powers `rune describe` (Phase 2) and any future telemetry consumer
// (RUNE-0XX) via the cursor view described in RUNE-126 §5.6.
//
// The log is append-only and stored directly on the shared Badger
// instance (no OrderedLog / Raft coupling — events are observability,
// not consensus). Per-key TTL handles GC; an in-memory ring sits in
// front of the store as a read cache + the fold check for repeated
// consecutive events.
//
// Two indexes over one logical record:
//
//	events/<ns>/<kind>/<name>/<seqBE>   → JSON(Event)
//	eventseq/<seqBE>                    → JSON(Event)   (denormalised for cursor reads)
//	eventcursors/<consumerID>           → int64 (last delivered Seq)
//	eventlastseq                        → int64 (highest Seq so far)
//
// Both event indexes carry the same TTL and the same payload; the other
// two are never TTL'd.
package events

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
)

// Default knobs. Override via Options.
const (
	defaultTTL        = time.Hour
	defaultRingPerKey = 50
	cursorKeyPrefix   = "eventcursors/"
	byResourcePrefix  = "events/"
	bySeqPrefix       = "eventseq/"
	lastSeqKey        = "eventlastseq"

	// maxScan is how many events one ListSince reads at most. The caller gets
	// the rest with the next call.
	maxScan = 10000
)

// EventLog is the contract controllers and consumers depend on. It
// matches the surface in RUNE-126 §5.6 verbatim. *Recorder is the
// production implementation; tests may inject fakes.
type EventLog interface {
	Emit(ctx context.Context, e types.Event) error
	ListByResource(ctx context.Context, namespace, kind, name string, limit int) ([]types.Event, error)
	ListLatest(ctx context.Context, namespace string, limit int) (evs []types.Event, last int64, err error)
	ListSince(ctx context.Context, namespace string, cursor int64, limit int) (evs []types.Event, last int64, err error)
	ListInstanceFailures(ctx context.Context, namespace string, after *int64, limit int) (evs []types.Event, last int64, err error)
	LoadCursor(ctx context.Context, consumerID string) (int64, error)
	SaveCursor(ctx context.Context, consumerID string, seq int64) error
}

// Options configures a Recorder.
type Options struct {
	// TTL is the Badger per-entry TTL applied to event records. Zero
	// uses defaultTTL. Cursors are never TTL'd.
	TTL time.Duration
	// RingPerKey bounds the in-memory ring per (namespace, kind, name).
	// Zero uses defaultRingPerKey.
	RingPerKey int
	// CheckWrite, if set, is asked before every write and can refuse it.
	CheckWrite func() error
}

// Recorder is the EventLog implementation. Safe for concurrent use.
type Recorder struct {
	db     *badger.DB
	logger log.Logger
	ttl    time.Duration
	ring   int
	check  func() error

	mu      sync.Mutex
	nextSeq int64
	stored  int64 // the highest Seq that is in the store
	// cache holds the most recent events per (namespace, kind, name).
	// Newest entry is at index len-1. Unbounded number of keys in v1
	// — small per-entry footprint; an LRU eviction is a follow-up if
	// keyspace cardinality ever bites.
	cache map[cacheKey][]types.Event
	// loaded holds the rings that have the stored events of an earlier run.
	// Until then a ring holds only what was emitted since.
	loaded map[cacheKey]bool
	// readStored reads the newest stored events of a resource.
	readStored func(ck cacheKey, limit int) ([]types.Event, error)
}

type cacheKey struct{ ns, kind, name string }

// NewRecorder constructs a Recorder over the given Badger handle and
// restores the node-global Seq counter by scanning the by-seq index.
// Pass BadgerStore.DB() — this package never opens its own DB.
func NewRecorder(db *badger.DB, logger log.Logger, opts Options) (*Recorder, error) {
	if db == nil {
		return nil, errors.New("events: nil badger DB")
	}
	if opts.TTL <= 0 {
		opts.TTL = defaultTTL
	}
	if opts.RingPerKey <= 0 {
		opts.RingPerKey = defaultRingPerKey
	}
	r := &Recorder{
		db:     db,
		logger: logger.WithComponent("events"),
		ttl:    opts.TTL,
		ring:   opts.RingPerKey,
		check:  opts.CheckWrite,
		cache:  make(map[cacheKey][]types.Event),
		loaded: make(map[cacheKey]bool),
	}
	r.readStored = r.storedEvents
	if err := r.restoreNextSeq(); err != nil {
		return nil, fmt.Errorf("restore Seq: %w", err)
	}
	return r, nil
}

// restoreNextSeq continues above every Seq given out before, so that a cursor
// stays valid across restarts. The stored number covers events that have
// expired; the scan covers those of a version that didn't store it.
func (r *Recorder) restoreNextSeq() error {
	var last int64
	err := r.db.View(func(txn *badger.Txn) error {
		stored, err := getSeq(txn, lastSeqKey)
		if err != nil {
			return err
		}
		last = stored
		it := txn.NewIterator(badger.IteratorOptions{
			Prefix:         []byte(bySeqPrefix),
			Reverse:        true,
			PrefetchValues: false,
		})
		defer it.Close()
		// Seek to the largest key under the prefix.
		seekKey := append([]byte(bySeqPrefix), 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
		it.Seek(seekKey)
		if !it.ValidForPrefix([]byte(bySeqPrefix)) {
			return nil
		}
		k := it.Item().Key()
		if len(k) < len(bySeqPrefix)+8 {
			return nil
		}
		last = max(last, keySeq(k))
		return nil
	})
	if err != nil {
		return err
	}
	r.stored, r.nextSeq = last, last+1
	return nil
}

// Emit appends an event to the log, folding into the most recent
// like-for-like event for the same (ns, kind, name) when the dedup
// key matches. A folded event keeps its ID and FirstSeen, gets a new Seq, so
// that someone who follows the log sees the repetition, and takes the rest
// from the repetition.
func (r *Recorder) Emit(ctx context.Context, e types.Event) error {
	if e.Kind == "" || e.Name == "" {
		return errors.New("events: Kind and Name are required")
	}
	now := time.Now().UTC()
	if e.Level == "" {
		e.Level = types.EventLevelInfo
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	ck := cacheKey{e.Namespace, e.Kind, e.Name}
	ring, err := r.ringFor(ck)
	if err != nil {
		// The new event still goes into the ring and the store, and the
		// stored ones join it once a read works. Only a fold into one of
		// them is missed.
		r.logger.Warn("Could not read stored events; emitting without them",
			log.Str("kind", e.Kind), log.Str("name", e.Name), log.Err(err))
	}

	// Fold check: an event identical to the previous one replaces it.
	if n := len(ring); n > 0 && sameFoldKey(ring[n-1], e) {
		old := ring[n-1]
		next := e
		next.ID, next.FirstSeen, next.Count = old.ID, old.FirstSeen, old.Count+1
		next.Seq = r.nextSeq
		r.nextSeq++
		next.LastSeen = now
		if err := r.persist(next, resourceKey(old.Namespace, old.Kind, old.Name, old.Seq), seqKey(old.Seq)); err != nil {
			return err
		}
		ring[n-1] = next
		return nil
	}

	// New event — assign Seq/ID, set bookkeeping fields.
	e.Seq = r.nextSeq
	r.nextSeq++
	e.ID = fmt.Sprintf("%s/%s/%d", e.Kind, e.Name, e.Seq)
	if e.FirstSeen.IsZero() {
		e.FirstSeen = now
	}
	e.LastSeen = now
	if e.Count == 0 {
		e.Count = 1
	}

	// Append to ring, dropping oldest if over the per-key bound.
	ring = append(ring, e)
	if len(ring) > r.ring {
		ring = ring[len(ring)-r.ring:]
	}
	r.cache[ck] = ring
	if err == nil {
		// The ring has what was stored, if anything was.
		r.loaded[ck] = true
	}

	return r.persist(e)
}

// persist writes the event under both indexes with the configured TTL, and
// removes the keys of the one it replaces. Caller must hold r.mu.
func (r *Recorder) persist(e types.Event, replaced ...[]byte) error {
	// A refused event stays in the ring. Returning the error would make every
	// emitter log it.
	if r.check != nil && r.check() != nil {
		return nil
	}
	payload, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}
	resKey := resourceKey(e.Namespace, e.Kind, e.Name, e.Seq)
	seqKey := seqKey(e.Seq)
	err = r.db.Update(func(txn *badger.Txn) error {
		for _, key := range replaced {
			if err := txn.Delete(key); err != nil {
				return err
			}
		}
		if err := txn.Set([]byte(lastSeqKey), encodeSeq(e.Seq)); err != nil {
			return err
		}
		if err := txn.SetEntry(badger.NewEntry(resKey, payload).WithTTL(r.ttl)); err != nil {
			return err
		}
		return txn.SetEntry(badger.NewEntry(seqKey, payload).WithTTL(r.ttl))
	})
	if err == nil {
		r.stored = e.Seq
	}
	return err
}

// ListByResource returns up to limit most-recent events for the
// resource, newest first. limit <= 0 means "all in the ring/store"
// (capped at RingPerKey).
func (r *Recorder) ListByResource(ctx context.Context, ns, kind, name string, limit int) ([]types.Event, error) {
	if limit <= 0 || limit > r.ring {
		limit = r.ring
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ring, err := r.ringFor(cacheKey{ns, kind, name})
	if err != nil {
		// The ring alone would pass for all the events there are.
		return nil, fmt.Errorf("read stored events: %w", err)
	}
	out := make([]types.Event, 0, min(limit, len(ring)))
	// Newest first.
	for i := len(ring) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, ring[i])
	}
	return out, nil
}

// ringFor returns the ring of ck, first adding the events an earlier run
// stored. On an error it returns the ring as it is, and tries again next time.
// Caller must hold r.mu.
func (r *Recorder) ringFor(ck cacheKey) ([]types.Event, error) {
	ring := r.cache[ck]
	if r.loaded[ck] {
		return ring, nil
	}
	stored, err := r.readStored(ck, r.ring)
	if err != nil {
		return ring, err
	}
	if len(stored) == 0 && len(ring) == 0 {
		// Nothing to keep, so a list of a name that has no events leaves
		// nothing behind.
		return nil, nil
	}
	// The ring may hold events emitted since, some of them stored: by Seq,
	// each once.
	seen := make(map[int64]bool, len(ring))
	for _, e := range ring {
		seen[e.Seq] = true
	}
	merged := make([]types.Event, 0, len(stored)+len(ring))
	for _, e := range stored {
		if !seen[e.Seq] {
			merged = append(merged, e)
		}
	}
	merged = append(merged, ring...)
	slices.SortFunc(merged, func(a, b types.Event) int { return cmp.Compare(a.Seq, b.Seq) })
	if len(merged) > r.ring {
		merged = merged[len(merged)-r.ring:]
	}
	r.cache[ck], r.loaded[ck] = merged, true
	return merged, nil
}

// storedEvents reads the limit newest stored events of ck, newest first.
func (r *Recorder) storedEvents(ck cacheKey, limit int) ([]types.Event, error) {
	prefix := []byte(byResourcePrefix + ck.ns + "/" + ck.kind + "/" + ck.name + "/")
	var out []types.Event
	err := r.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{Prefix: prefix, Reverse: true, PrefetchValues: true, PrefetchSize: limit})
		defer it.Close()
		// Reverse iteration needs a seek past the upper bound.
		seekKey := append(append([]byte{}, prefix...), 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
		for it.Seek(seekKey); it.ValidForPrefix(prefix) && len(out) < limit; it.Next() {
			if len(it.Item().Key()) != len(prefix)+8 {
				continue // a longer name that starts with this one and a "/"
			}
			ev, err := decodeEvent(it.Item())
			if err != nil {
				// Failing the read for it would fail it every time.
				r.logger.Warn("Skipping a stored event that does not decode",
					log.Str("kind", ck.kind), log.Str("name", ck.name), log.Err(err))
				continue
			}
			out = append(out, ev)
		}
		return nil
	})
	return out, err
}

// ListLatest returns up to limit events of namespace, or of all when it is
// empty, newest first. last is the cursor for a ListSince that goes on there.
func (r *Recorder) ListLatest(ctx context.Context, namespace string, limit int) (evs []types.Event, last int64, err error) {
	limit = max(limit, 1)
	last = r.lastSeq()
	err = r.db.View(func(txn *badger.Txn) error {
		seqs, err := latestSeqs(txn, namespace, limit)
		if err != nil {
			return err
		}
		for _, seq := range seqs {
			item, err := txn.Get(seqKey(seq))
			if errors.Is(err, badger.ErrKeyNotFound) {
				continue // expired since
			}
			if err != nil {
				return err
			}
			ev, err := decodeEvent(item)
			if err != nil {
				return err
			}
			evs = append(evs, ev)
			last = max(last, ev.Seq)
		}
		return nil
	})
	return evs, last, err
}

// latestSeqs returns the limit highest Seqs of namespace, or of all when it is
// empty, in descending order. It reads keys only, and for one namespace only
// the keys of that one, so it needs no bound that a busy namespace could use up.
func latestSeqs(txn *badger.Txn, namespace string, limit int) ([]int64, error) {
	if namespace == "" {
		prefix := []byte(bySeqPrefix)
		it := txn.NewIterator(badger.IteratorOptions{Prefix: prefix, Reverse: true})
		defer it.Close()
		var seqs []int64
		for it.Seek(seqKey(math.MaxInt64)); it.Valid() && len(seqs) < limit; it.Next() {
			seqs = append(seqs, keySeq(it.Item().Key()))
		}
		return seqs, nil
	}

	it := txn.NewIterator(badger.IteratorOptions{Prefix: []byte(byResourcePrefix + namespace + "/")})
	defer it.Close()
	var seqs []int64
	for it.Rewind(); it.Valid(); it.Next() {
		seqs = append(seqs, keySeq(it.Item().Key()))
	}
	slices.SortFunc(seqs, func(a, b int64) int { return cmp.Compare(b, a) })
	return seqs[:min(limit, len(seqs))], nil
}

// ListSince returns up to limit events of namespace, or of all when it is
// empty, with Seq > cursor, in ascending Seq order. last is how far it has read,
// also past events of other namespaces: the cursor for the next call. There may
// be more events as long as last still moves, also when evs is short or empty.
func (r *Recorder) ListSince(ctx context.Context, namespace string, cursor int64, limit int) (evs []types.Event, last int64, err error) {
	limit = max(limit, 1)
	// Taken before the scan, so that an event emitted meanwhile isn't skipped.
	last = r.lastSeq()
	if cursor > last {
		// The cursor is from another data directory, so nothing here has been
		// read with it.
		cursor = 0
	}
	err = r.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.IteratorOptions{Prefix: []byte(bySeqPrefix), PrefetchValues: true, PrefetchSize: 100})
		defer it.Close()
		scanned := 0
		for it.Seek(seqKey(cursor + 1)); it.Valid(); it.Next() {
			ev, err := decodeEvent(it.Item())
			if err != nil {
				return err
			}
			if namespace == "" || ev.Namespace == namespace {
				evs = append(evs, ev)
			}
			if scanned++; len(evs) >= limit || scanned >= maxScan {
				last = ev.Seq
				return nil
			}
			last = max(last, ev.Seq)
		}
		return nil
	})
	return evs, last, err
}

// ListInstanceFailures returns up to limit events of namespace, or of all when
// it is empty, that say why an instance failed: the newest first, or with after
// those with a higher Seq in ascending order. last is the cursor for the next
// call: the highest Seq in evs, else after, else 0. It isn't the highest of all
// events, as the caller may not be allowed to know about the others.
func (r *Recorder) ListInstanceFailures(ctx context.Context, namespace string, after *int64, limit int) (evs []types.Event, last int64, err error) {
	limit = max(limit, 1)
	err = r.db.View(func(txn *badger.Txn) error {
		seqs := instanceSeqs(txn, namespace)
		if after == nil {
			slices.Reverse(seqs)
			evs, err = failuresOf(txn, seqs, limit)
			return err
		}
		last = *after
		next, known := slices.BinarySearch(seqs, last)
		if known {
			next++
		}
		evs, err = failuresOf(txn, seqs[next:], limit)
		if len(evs) == 0 && !known {
			// Events expire in order, so if there are older ones, after is from
			// another data directory, and nothing here has been read with it.
			evs, err = failuresOf(txn, seqs[:next], limit)
		}
		return err
	})
	if n := len(evs); n > 0 {
		last = max(evs[0].Seq, evs[n-1].Seq)
	}
	return evs, last, err
}

// instanceSeqs returns the Seqs of the events about instances of namespace, or
// of all when it is empty, in ascending order. It reads keys only.
func instanceSeqs(txn *badger.Txn, namespace string) []int64 {
	prefix := byResourcePrefix
	if namespace != "" {
		prefix += namespace + "/Instance/"
	}
	it := txn.NewIterator(badger.IteratorOptions{Prefix: []byte(prefix)})
	defer it.Close()
	var seqs []int64
	for it.Rewind(); it.Valid(); it.Next() {
		key := it.Item().Key()
		_, kindAndName, _ := bytes.Cut(key[len(byResourcePrefix):], []byte("/"))
		if bytes.HasPrefix(kindAndName, []byte("Instance/")) {
			seqs = append(seqs, keySeq(key))
		}
	}
	slices.Sort(seqs)
	return seqs
}

// failuresOf returns the first limit events of seqs that say why an instance
// failed.
func failuresOf(txn *badger.Txn, seqs []int64, limit int) (evs []types.Event, err error) {
	for _, seq := range seqs {
		if len(evs) >= limit {
			break
		}
		item, err := txn.Get(seqKey(seq))
		if errors.Is(err, badger.ErrKeyNotFound) {
			continue // expired since
		}
		if err != nil {
			return nil, err
		}
		ev, err := decodeEvent(item)
		if err != nil {
			return nil, err
		}
		// Servers up to v0.0.1-dev.154 didn't store the service, and nobody can
		// tell without it what such an event belongs to.
		if ev.IsInstanceFailure() && ev.Service != "" {
			evs = append(evs, ev)
		}
	}
	return evs, nil
}

// lastSeq returns the highest stored Seq. One whose write failed doesn't count:
// it isn't known after a restart, and is then given to another event.
func (r *Recorder) lastSeq() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stored
}

// LoadCursor returns the last-delivered Seq for the consumer, or 0 if
// the consumer is unknown.
func (r *Recorder) LoadCursor(ctx context.Context, consumerID string) (int64, error) {
	if consumerID == "" {
		return 0, errors.New("events: consumerID is required")
	}
	var seq int64
	err := r.db.View(func(txn *badger.Txn) error {
		var err error
		seq, err = getSeq(txn, cursorKeyPrefix+consumerID)
		return err
	})
	return seq, err
}

// getSeq returns the Seq stored under key, or 0 if there is none.
func getSeq(txn *badger.Txn, key string) (seq int64, err error) {
	item, err := txn.Get([]byte(key))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	err = item.Value(func(v []byte) error {
		if len(v) != 8 {
			return fmt.Errorf("%s: bad length %d", key, len(v))
		}
		seq = decodeSeq(v)
		return nil
	})
	return seq, err
}

// SaveCursor records the last-delivered Seq for the consumer. Cursors
// are not TTL'd — they persist until rewritten or explicitly removed.
func (r *Recorder) SaveCursor(ctx context.Context, consumerID string, seq int64) error {
	if consumerID == "" {
		return errors.New("events: consumerID is required")
	}
	if seq < 0 {
		return errors.New("events: cursor seq must be >= 0")
	}
	if r.check != nil {
		if err := r.check(); err != nil {
			return err
		}
	}
	return r.db.Update(func(txn *badger.Txn) error {
		return txn.Set([]byte(cursorKeyPrefix+consumerID), encodeSeq(seq))
	})
}

// --- helpers -------------------------------------------------------------

func resourceKey(ns, kind, name string, seq int64) []byte {
	// 8-byte big-endian seq suffix makes per-resource scans Seq-ordered.
	prefix := byResourcePrefix + ns + "/" + kind + "/" + name + "/"
	out := make([]byte, 0, len(prefix)+8)
	out = append(out, prefix...)
	out = append(out, encodeSeq(seq)...)
	return out
}

// keySeq returns the Seq of a key of either index.
func keySeq(key []byte) int64 { return decodeSeq(key[max(0, len(key)-8):]) }

func decodeEvent(item *badger.Item) (ev types.Event, err error) {
	err = item.Value(func(v []byte) error { return json.Unmarshal(v, &ev) })
	return ev, err
}

func seqKey(seq int64) []byte {
	out := make([]byte, 0, len(bySeqPrefix)+8)
	out = append(out, bySeqPrefix...)
	out = append(out, encodeSeq(seq)...)
	return out
}

func encodeSeq(s int64) []byte {
	if s < 0 {
		s = 0
	}
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(s)) //nolint:gosec // bounded non-negative above
	return b
}

func decodeSeq(b []byte) int64 {
	if len(b) < 8 {
		return 0
	}
	u := binary.BigEndian.Uint64(b[:8])
	if u > uint64(1)<<63-1 {
		return 0
	}
	return int64(u) //nolint:gosec // bounded above
}

// sameFoldKey compares the dedup-identity fields. UID is included so
// events from a tombstoned incarnation never fold into a fresh one
// reusing the same name.
func sameFoldKey(a, b types.Event) bool {
	return a.UID == b.UID && a.Reason == b.Reason && a.Message == b.Message && a.Kind == b.Kind && a.Name == b.Name
}
