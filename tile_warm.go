package main

// Background tile warming: pre-generates tiles for a layer, zoom range and
// bounding box into the tile cache (memory + Redis) without blocking normal
// requests. Warm jobs go through the same pipeline as user requests (same
// cache keys, single-flight, TILE_MAX_CONCURRENCY limit), and each job's own
// concurrency is capped at half of that limit so live traffic keeps slots.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/mux"
	log "github.com/sirupsen/logrus"
)

const maxWarmTiles = 200000

type warmRequest struct {
	Connection  string    `json:"connection"`
	Layer       string    `json:"layer"`
	MinZoom     int       `json:"minzoom"`
	MaxZoom     int       `json:"maxzoom"`
	BBox        []float64 `json:"bbox"` // lon/lat: [minx, miny, maxx, maxy]
	Concurrency int       `json:"concurrency"`
	Query       string    `json:"query,omitempty"` // optional tile query string (filters), as clients send it
}

type warmJob struct {
	ID        string      `json:"id"`
	Request   warmRequest `json:"request"`
	State     string      `json:"state"` // running, done, canceled, failed
	Total     int64       `json:"total"`
	Done      int64       `json:"done"`
	Failed    int64       `json:"failed"`
	Cached    int64       `json:"already_cached"`
	StartedAt time.Time   `json:"started_at"`
	EndedAt   *time.Time  `json:"ended_at,omitempty"`
	LastError string      `json:"last_error,omitempty"`

	cancel context.CancelFunc
	mu     sync.Mutex
}

var (
	warmJobsMu sync.Mutex
	warmJobs   = map[string]*warmJob{}
	warmSeq    atomic.Int64
)

func (j *warmJob) snapshot() warmJob {
	j.mu.Lock()
	defer j.mu.Unlock()
	return warmJob{ID: j.ID, Request: j.Request, State: j.State, Total: atomic.LoadInt64(&j.Total),
		Done: atomic.LoadInt64(&j.Done), Failed: atomic.LoadInt64(&j.Failed), Cached: atomic.LoadInt64(&j.Cached),
		StartedAt: j.StartedAt, EndedAt: j.EndedAt, LastError: j.LastError}
}

// tileRange returns the inclusive x/y tile range covering a lon/lat bbox.
func tileRange(b []float64, z int) (x0, y0, x1, y1 int) {
	n := math.Exp2(float64(z))
	clampLat := func(v float64) float64 { return math.Max(-85.0511287798, math.Min(85.0511287798, v)) }
	tx := func(lon float64) int { return int(math.Min(n-1, math.Max(0, math.Floor((lon+180)/360*n)))) }
	ty := func(lat float64) int {
		r := clampLat(lat) * math.Pi / 180
		return int(math.Min(n-1, math.Max(0, math.Floor((1-math.Asinh(math.Tan(r))/math.Pi)/2*n))))
	}
	return tx(b[0]), ty(b[3]), tx(b[2]), ty(b[1])
}

func countWarmTiles(r warmRequest) int64 {
	var total int64
	for z := r.MinZoom; z <= r.MaxZoom; z++ {
		x0, y0, x1, y1 := tileRange(r.BBox, z)
		total += int64(x1-x0+1) * int64(y1-y0+1)
	}
	return total
}

// POST /api/cache/warm
func handleStartWarm(w http.ResponseWriter, r *http.Request) error {
	if r.Method == http.MethodOptions {
		return nil
	}
	var req warmRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return tileAppError{HTTPCode: http.StatusBadRequest, SrcErr: fmt.Errorf("invalid JSON: %w", err)}
	}
	if req.Connection == "" || req.Layer == "" {
		return tileAppError{HTTPCode: http.StatusBadRequest, SrcErr: errors.New("connection and layer are required")}
	}
	if len(req.BBox) == 0 {
		req.BBox = []float64{-180, -85.0511, 180, 85.0511}
	}
	if len(req.BBox) != 4 || req.BBox[0] >= req.BBox[2] || req.BBox[1] >= req.BBox[3] {
		return tileAppError{HTTPCode: http.StatusBadRequest, SrcErr: errors.New("bbox must be [minlon, minlat, maxlon, maxlat]")}
	}
	if req.MinZoom < 0 || req.MaxZoom > 24 || req.MinZoom > req.MaxZoom {
		return tileAppError{HTTPCode: http.StatusBadRequest, SrcErr: errors.New("invalid zoom range (0..24, minzoom <= maxzoom)")}
	}
	limit := max(1, tileService.Config().MaxConcurrency/2)
	if req.Concurrency <= 0 || req.Concurrency > limit {
		req.Concurrency = min(4, limit)
	}
	if _, err := resolveLayerForCache(req.Connection, req.Layer); err != nil {
		return tileAppError{HTTPCode: http.StatusNotFound, SrcErr: err}
	}
	total := countWarmTiles(req)
	if total > maxWarmTiles {
		return tileAppError{HTTPCode: http.StatusBadRequest,
			SrcErr: fmt.Errorf("%d tiles requested; the limit per job is %d (narrow the bbox or zoom range)", total, maxWarmTiles)}
	}

	ctx, cancel := context.WithCancel(context.Background())
	job := &warmJob{ID: fmt.Sprintf("warm-%d", warmSeq.Add(1)), Request: req, State: "running",
		Total: total, StartedAt: time.Now(), cancel: cancel}
	warmJobsMu.Lock()
	warmJobs[job.ID] = job
	warmJobsMu.Unlock()
	go runWarmJob(ctx, job)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	return json.NewEncoder(w).Encode(job.snapshot())
}

func runWarmJob(ctx context.Context, job *warmJob) {
	req := job.Request
	tiles := make(chan [3]int)
	var wg sync.WaitGroup
	for i := 0; i < req.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range tiles {
				if ctx.Err() != nil {
					return
				}
				source, err := warmOneTile(ctx, req, t[0], t[1], t[2])
				switch {
				case err != nil:
					atomic.AddInt64(&job.Failed, 1)
					job.mu.Lock()
					job.LastError = err.Error()
					job.mu.Unlock()
				case source == "l1" || source == "l2":
					atomic.AddInt64(&job.Cached, 1)
				}
				atomic.AddInt64(&job.Done, 1)
			}
		}()
	}
feed:
	for z := req.MinZoom; z <= req.MaxZoom; z++ {
		x0, y0, x1, y1 := tileRange(req.BBox, z)
		for y := y0; y <= y1; y++ {
			for x := x0; x <= x1; x++ {
				select {
				case tiles <- [3]int{z, x, y}:
				case <-ctx.Done():
					break feed
				}
			}
		}
	}
	close(tiles)
	wg.Wait()

	now := time.Now()
	job.mu.Lock()
	job.EndedAt = &now
	switch {
	case ctx.Err() != nil:
		job.State = "canceled"
	case atomic.LoadInt64(&job.Failed) > 0 && atomic.LoadInt64(&job.Failed) == atomic.LoadInt64(&job.Done):
		job.State = "failed"
	default:
		job.State = "done"
	}
	job.mu.Unlock()
	log.Infof("[warm] %s %s/%s z%d-%d: %d tiles, %d already cached, %d failed in %s",
		job.ID, req.Connection, req.Layer, req.MinZoom, req.MaxZoom, job.Done, job.Cached, job.Failed, now.Sub(job.StartedAt).Round(time.Millisecond))
	job.cancel()
}

// warmOneTile runs one tile through the normal request pipeline, exactly as a
// client request to /tiles/<conn>/<layer>/z/x/y.pbf would.
func warmOneTile(ctx context.Context, req warmRequest, z, x, y int) (string, error) {
	path := fmt.Sprintf("/tiles/%s/%s/%d/%d/%d.pbf", url.PathEscape(req.Connection), url.PathEscape(req.Layer), z, x, y)
	if req.Query != "" {
		path += "?" + req.Query
	}
	r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	r = mux.SetURLVars(r, map[string]string{"db": req.Connection, "table": req.Layer,
		"z": fmt.Sprint(z), "x": fmt.Sprint(x), "y": fmt.Sprint(y), "ext": "pbf"})
	_, source, err := fetchTile(r, req.Connection+"."+req.Layer)
	return source, err
}

// GET /api/cache/warm
func handleListWarm(w http.ResponseWriter, r *http.Request) error {
	warmJobsMu.Lock()
	jobs := make([]warmJob, 0, len(warmJobs))
	for _, j := range warmJobs {
		jobs = append(jobs, j.snapshot())
	}
	warmJobsMu.Unlock()
	sort.Slice(jobs, func(i, k int) bool { return jobs[i].StartedAt.After(jobs[k].StartedAt) })
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(jobs)
}

func lookupWarm(r *http.Request) (*warmJob, error) {
	warmJobsMu.Lock()
	defer warmJobsMu.Unlock()
	j := warmJobs[mux.Vars(r)["id"]]
	if j == nil {
		return nil, tileAppError{HTTPCode: http.StatusNotFound, SrcErr: errors.New("unknown warm job")}
	}
	return j, nil
}

// GET /api/cache/warm/{id}
func handleGetWarm(w http.ResponseWriter, r *http.Request) error {
	j, err := lookupWarm(r)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(j.snapshot())
}

// DELETE /api/cache/warm/{id}
func handleCancelWarm(w http.ResponseWriter, r *http.Request) error {
	j, err := lookupWarm(r)
	if err != nil {
		return err
	}
	j.cancel()
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]string{"id": j.ID, "status": "canceling"})
}
