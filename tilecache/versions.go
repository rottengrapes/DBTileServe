package tilecache

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Data versions make invalidation O(1): every cache key embeds the current
// version of three scopes - global, connection and layer - so bumping a
// version makes all older entries unreachable (they then age out of the LRU
// and expire in Redis via TTL).
//
// With Redis, versions are shared by all workers: each worker re-reads them
// at most once per refresh interval, so an invalidation reaches every worker
// within that interval and immediately on the worker that performed it.

const (
	scopeGlobal = "global"
)

func connScope(conn string) string         { return "conn:" + conn }
func layerScope(conn, layer string) string { return "layer:" + conn + ":" + layer }

type versionSet struct {
	remote  [3]uint64
	fetched time.Time
}

type versions struct {
	mu      sync.Mutex
	redis   *Redis
	refresh time.Duration
	local   map[string]uint64      // bumps made by this worker
	cache   map[string]*versionSet // conn\x00layer -> last remote read
	now     func() time.Time
}

func newVersions(r *Redis, refresh time.Duration) *versions {
	if refresh <= 0 {
		refresh = time.Second
	}
	return &versions{redis: r, refresh: refresh, local: map[string]uint64{}, cache: map[string]*versionSet{}, now: time.Now}
}

// current returns the version tag to embed in keys for (conn, layer).
func (v *versions) current(ctx context.Context, conn, layer string) string {
	scopes := [3]string{scopeGlobal, connScope(conn), layerScope(conn, layer)}
	ck := conn + "\x00" + layer

	v.mu.Lock()
	vs, ok := v.cache[ck]
	stale := !ok || v.now().Sub(vs.fetched) >= v.refresh
	v.mu.Unlock()

	if v.redis != nil && stale {
		if vals, err := v.redis.GetVersions(ctx, scopes[:]...); err == nil {
			v.mu.Lock()
			vs = &versionSet{fetched: v.now()}
			copy(vs.remote[:], vals)
			v.cache[ck] = vs
			v.mu.Unlock()
		}
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	var remote [3]uint64
	if vs := v.cache[ck]; vs != nil {
		remote = vs.remote
	}
	return fmt.Sprintf("%d.%d-%d.%d-%d.%d",
		remote[0], v.local[scopes[0]], remote[1], v.local[scopes[1]], remote[2], v.local[scopes[2]])
}

// bump invalidates a scope on this worker immediately and, with Redis, on all
// workers. It returns an error only if Redis is configured and unreachable
// (this worker is still invalidated).
func (v *versions) bump(ctx context.Context, scope string) error {
	v.mu.Lock()
	v.local[scope]++
	v.cache = map[string]*versionSet{} // force re-read of shared versions
	v.mu.Unlock()
	if v.redis == nil {
		return nil
	}
	_, err := v.redis.IncrVersion(ctx, scope)
	return err
}
