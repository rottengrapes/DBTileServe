package tilecache

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"sync"
)

// Entry is a cached tile: the MVT body (gzip-compressed when Gzip is true)
// and a validator computed once from the uncompressed bytes.
type Entry struct {
	Body []byte
	Gzip bool
	ETag string // weak validator, W/"<hash>", same for raw and gzipped forms
}

// Empty reports whether the tile has no features (zero-length MVT).
func (e *Entry) Empty() bool { return len(e.Body) == 0 }

// Raw returns the uncompressed MVT bytes.
func (e *Entry) Raw() ([]byte, error) {
	if !e.Gzip || len(e.Body) == 0 {
		return e.Body, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(e.Body))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

var gzPool = sync.Pool{New: func() interface{} {
	w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return w
}}

// NewEntry builds a cache entry from raw MVT bytes, compressing it once with
// gzip (BestSpeed) when compress is true. Empty tiles are stored as-is.
func NewEntry(raw []byte, compress bool) (*Entry, error) {
	e := &Entry{ETag: etag(raw)}
	if !compress || len(raw) == 0 {
		e.Body = raw
		return e, nil
	}
	var buf bytes.Buffer
	buf.Grow(len(raw)/2 + 64)
	zw := gzPool.Get().(*gzip.Writer)
	zw.Reset(&buf)
	_, werr := zw.Write(raw)
	cerr := zw.Close()
	gzPool.Put(zw)
	if werr != nil || cerr != nil {
		return nil, errors.Join(werr, cerr)
	}
	e.Body, e.Gzip = buf.Bytes(), true
	return e, nil
}

func etag(raw []byte) string {
	h := fnv.New64a()
	_, _ = h.Write(raw)
	return fmt.Sprintf(`W/"%016x"`, h.Sum64())
}

// Wire format in Redis: 1 flag byte, then the 8-byte hash, then the body.
// Storing the hash avoids decompressing to recompute the ETag on L2 hits.
const (
	flagGzip   = 1
	headerSize = 9
)

func (e *Entry) marshal() []byte {
	out := make([]byte, headerSize, headerSize+len(e.Body))
	if e.Gzip {
		out[0] = flagGzip
	}
	var sum uint64
	_, _ = fmt.Sscanf(e.ETag, `W/"%016x"`, &sum)
	for i := 0; i < 8; i++ {
		out[1+i] = byte(sum >> (56 - 8*i))
	}
	return append(out, e.Body...)
}

func unmarshalEntry(b []byte) (*Entry, error) {
	if len(b) < headerSize {
		return nil, errors.New("tilecache: short redis value")
	}
	var sum uint64
	for i := 0; i < 8; i++ {
		sum = sum<<8 | uint64(b[1+i])
	}
	body := make([]byte, len(b)-headerSize)
	copy(body, b[headerSize:])
	return &Entry{Body: body, Gzip: b[0]&flagGzip != 0, ETag: fmt.Sprintf(`W/"%016x"`, sum)}, nil
}
