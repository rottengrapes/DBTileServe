package main

import (
	"net/http/httptest"
	"testing"
)

// The tile cache key is connection + layer + z/x/y + tileParamsHash(request)
// (+ data versions). These tests cover the request-dependent part: filters
// and other query parameters must produce independent keys, parameter order
// must not, and request headers (e.g. the benchmark's run id) must not.
func TestTileParamsHashCacheKeyIsolation(t *testing.T) {
	h := func(query string) string {
		return tileParamsHash(httptest.NewRequest("GET", "/tiles/bench_pg/public.bench_points/10/723/458.pbf"+query, nil))
	}

	base := h("")
	if base == "" || base != h("") {
		t.Fatal("hash must be deterministic for identical requests")
	}

	distinct := map[string]string{
		"no filter":         base,
		"attribute filter":  h("?category=a"),
		"other value":       h("?category=b"),
		"cql filter":        h("?cql_filter=value%20%3E%2010"),
		"other cql":         h("?cql_filter=value%20%3E%2011"),
		"properties subset": h("?properties=name"),
		"limit":             h("?limit=10"),
	}
	seen := map[string]string{}
	for name, v := range distinct {
		if prev, dup := seen[v]; dup {
			t.Fatalf("%q and %q share a cache key: filters would leak between requests", prev, name)
		}
		seen[v] = name
	}

	if h("?a=1&b=2") != h("?b=2&a=1") {
		t.Fatal("parameter order must not change the cache key")
	}
	if h("?a=1&a=2") != h("?a=2&a=1") {
		t.Fatal("repeated parameter order must not change the cache key")
	}

	r := httptest.NewRequest("GET", "/tiles/bench_pg/public.bench_points/10/723/458.pbf", nil)
	r.Header.Set("X-Benchmark-Run-Id", "resource-postgres-light-1")
	r.Header.Set("X-Request-Id", "req-1")
	if tileParamsHash(r) != base {
		t.Fatal("request headers must not change the cache key")
	}
}
