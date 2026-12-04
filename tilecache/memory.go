// Package tilecache implements DBTileServe's tile cache: a byte-bounded
// in-memory LRU (L1), an optional shared Redis cache (L2), data versions for
// invalidation, and single-flight tile generation with bounded concurrency.
package tilecache

import (
	"container/list"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"
)

const memoryShards = 16

// Memory is a sharded, byte-bounded LRU cache with per-entry TTL. Sharding
// keeps lock contention low under concurrent tile traffic; each shard holds
// at most maxBytes/16 bytes of payload (keys and bookkeeping included).
type Memory struct {
	shards [memoryShards]*memShard
	ttl    time.Duration
	now    func() time.Time

	// Cumulative counters (never reset; see MemoryCounters).
	evictions atomic.Uint64 // removed to make room (LRU, byte budget)
	expired   atomic.Uint64 // found expired on lookup and removed
	rejected  atomic.Uint64 // larger than a whole shard, never stored
	stores    atomic.Uint64 // entries written
	clears    atomic.Uint64 // Clear() calls (global purge)
}

// MemoryCounters are cumulative L1 counters.
type MemoryCounters struct {
	Evictions uint64 `json:"evictions"`
	Expired   uint64 `json:"expired"`
	Rejected  uint64 `json:"rejected_oversize"`
	Stores    uint64 `json:"stores"`
	Clears    uint64 `json:"clears"`
}

// Counters returns the cumulative eviction / expiry / store counters.
func (m *Memory) Counters() MemoryCounters {
	return MemoryCounters{
		Evictions: m.evictions.Load(),
		Expired:   m.expired.Load(),
		Rejected:  m.rejected.Load(),
		Stores:    m.stores.Load(),
		Clears:    m.clears.Load(),
	}
}

type memShard struct {
	mu       sync.Mutex
	ll       *list.List
	items    map[string]*list.Element
	bytes    int64
	maxBytes int64
}

type memItem struct {
	key     string
	entry   *Entry
	size    int64
	expires time.Time
}

// entryOverhead approximates per-entry bookkeeping memory (list element,
// map slot, Entry struct, ETag string) so many tiny tiles can't exceed the
// budget unnoticed.
const entryOverhead = 160

// NewMemory creates a cache holding at most maxBytes, with entries expiring
// after ttl (ttl <= 0 means no expiry).
func NewMemory(maxBytes int64, ttl time.Duration) *Memory {
	m := &Memory{ttl: ttl, now: time.Now}
	per := maxBytes / memoryShards
	if per < 1 {
		per = 1
	}
	for i := range m.shards {
		m.shards[i] = &memShard{ll: list.New(), items: make(map[string]*list.Element), maxBytes: per}
	}
	return m
}

func (m *Memory) shard(key string) *memShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return m.shards[h.Sum32()%memoryShards]
}

// Get returns the entry for key, marking it most recently used.
func (m *Memory) Get(key string) (*Entry, bool) {
	s := m.shard(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.items[key]
	if !ok {
		return nil, false
	}
	it := el.Value.(*memItem)
	if !it.expires.IsZero() && m.now().After(it.expires) {
		s.remove(el)
		m.expired.Add(1)
		return nil, false
	}
	s.ll.MoveToFront(el)
	return it.entry, true
}

// Set stores entry under key, evicting least recently used entries until the
// shard fits its byte budget. Entries larger than a whole shard are not cached.
func (m *Memory) Set(key string, e *Entry) {
	size := int64(len(key)+len(e.Body)+len(e.ETag)) + entryOverhead
	s := m.shard(key)
	if size > s.maxBytes {
		m.rejected.Add(1)
		return
	}
	var expires time.Time
	if m.ttl > 0 {
		expires = m.now().Add(m.ttl)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.items[key]; ok {
		s.remove(el)
	}
	el := s.ll.PushFront(&memItem{key: key, entry: e, size: size, expires: expires})
	s.items[key] = el
	s.bytes += size
	m.stores.Add(1)
	for s.bytes > s.maxBytes {
		oldest := s.ll.Back()
		if oldest == nil {
			break
		}
		s.remove(oldest)
		m.evictions.Add(1)
	}
}

func (s *memShard) remove(el *list.Element) {
	it := el.Value.(*memItem)
	s.ll.Remove(el)
	delete(s.items, it.key)
	s.bytes -= it.size
}

// Clear drops every entry.
func (m *Memory) Clear() {
	m.clears.Add(1)
	for _, s := range m.shards {
		s.mu.Lock()
		s.ll.Init()
		s.items = make(map[string]*list.Element)
		s.bytes = 0
		s.mu.Unlock()
	}
}

// Stats returns the number of entries and bytes currently held.
func (m *Memory) Stats() (entries int, bytes int64) {
	for _, s := range m.shards {
		s.mu.Lock()
		entries += len(s.items)
		bytes += s.bytes
		s.mu.Unlock()
	}
	return entries, bytes
}
