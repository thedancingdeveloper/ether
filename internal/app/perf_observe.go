package app

import (
	"context"
	"encoding/json"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/telemetry"
)

// PerfTraceEnv names a file that receives one JSON line per HTTP request
// (surface, path, status, duration and its database work). cmd/etherperf
// sets it; production leaves it unset.
const PerfTraceEnv = "ETHER_PERF_TRACE"

// PerfAllocEnv enables process-wide allocation sampling for tagged traces.
// ReadMemStats stops the runtime briefly, so ordinary traces and the scale
// gate leave it off; etherperf enables it for its isolated measurements.
const PerfAllocEnv = "ETHER_PERF_ALLOC"

// PerfTraceDepthEnv sets how many callers each traced statement's site
// records (default 1).
const PerfTraceDepthEnv = "ETHER_PERF_TRACE_DEPTH"

// PerfTagHeader is copied into the trace record of the request carrying it.
const PerfTagHeader = "X-Ether-Perf-Tag"

// Request budgets. A request over either database bound, or a non-streaming
// request over the wall-clock bound, is logged with its most expensive
// statements so a hot path that has started to scale with the library is
// visible in the owner's logs, not only on a device that hangs.
const (
	perfSlowRequest   = 2 * time.Second
	perfSlowDBTime    = 500 * time.Millisecond
	perfChattyQueries = 300
	perfWarnInterval  = time.Minute
	// requestProviderWait is the most one request waits on TMDB in all.
	requestProviderWait = 1500 * time.Millisecond
)

// perfObserver gives every request a store.QueryStats.
type perfObserver struct {
	log *slog.Logger

	mu       sync.Mutex
	lastWarn map[string]time.Time
	trace    *os.File
	encoder  *json.Encoder
	alloc    bool
	// settleTrace is set only by the performance gate, under mu. A blocking
	// hydration can retain request statistics after its handler stops waiting.
	// Settle that work before freezing a tagged trace; production leaves nil.
	settleTrace func(context.Context)
	// asyncTrace is gate-only: settlement must not hold the HTTP response.
	asyncTrace bool
	pending    sync.WaitGroup
}

func newPerfObserver(log *slog.Logger) *perfObserver {
	p := &perfObserver{log: log, lastWarn: make(map[string]time.Time), alloc: os.Getenv(PerfAllocEnv) == "1"}
	if path := strings.TrimSpace(os.Getenv(PerfTraceEnv)); path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			log.Warn("performance trace unavailable", "err", err)
		} else {
			p.trace, p.encoder = f, json.NewEncoder(f)
			store.CaptureCallSites(true)
			if depth, err := strconv.Atoi(os.Getenv(PerfTraceDepthEnv)); err == nil {
				store.SetCallSiteDepth(depth)
			}
		}
	}
	return p
}

func (p *perfObserver) waitTraces() { p.pending.Wait() }

func (p *perfObserver) close() {
	p.waitTraces()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.trace != nil {
		_ = p.trace.Close()
		p.trace, p.encoder = nil, nil
	}
}

// PerfTraceRecord is one line of the ETHER_PERF_TRACE file.
type PerfTraceRecord struct {
	// Tag echoes the X-Ether-Perf-Tag request header, so the harness can
	// join a trace line to the step that sent it.
	Work       string                `json:"work,omitempty"`
	ParentTag  string                `json:"parentTag,omitempty"`
	MaxRows    int64                 `json:"maxRows,omitempty"`
	Tag        string                `json:"tag,omitempty"`
	Surface    string                `json:"surface"`
	Method     string                `json:"method"`
	Path       string                `json:"path"`
	Status     int                   `json:"status"`
	Bytes      int                   `json:"bytes"`
	Start      time.Time             `json:"start"`
	Duration   time.Duration         `json:"duration"`
	Queries    int64                 `json:"queries"`
	Writes     int64                 `json:"writes"`
	Rows       int64                 `json:"rows"`
	DBTime     time.Duration         `json:"dbTime"`
	LockWait   time.Duration         `json:"lockWait"`
	AllocBytes uint64                `json:"allocBytes,omitempty"`
	Allocs     uint64                `json:"allocs,omitempty"`
	Statements []store.StatementStat `json:"statements,omitempty"`
}

// perfTestRequest, set only by the performance gate's own test, runs inside
// a measured request before its handler (to prove the gate catches work a
// path should not do).
var perfTestRequest func(context.Context, *http.Request)

type perfRequestTag struct{}

// wrap measures next as surface. Without a trace file or a recording span
// the response writer is passed through untouched.
func (p *perfObserver) wrap(surface string, next http.Handler) http.Handler {
	if p == nil || next == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// With telemetry off there is no span: skip the trace setup entirely.
		spanCtx, span := r.Context(), trace.SpanFromContext(context.Background())
		observed := telemetry.Enabled()
		if observed {
			// Continue the caller's trace when it sent a W3C traceparent header.
			parent := propagation.TraceContext{}.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
			spanCtx, span = telemetry.Tracer("ether").Start(parent, "http "+r.Method+" "+surface, trace.WithSpanKind(trace.SpanKindServer))
		}
		ctx, stats := store.WithQueryStats(spanCtx)
		if tag := r.Header.Get(PerfTagHeader); tag != "" {
			ctx = context.WithValue(ctx, perfRequestTag{}, tag)
		}
		ctx = catalog.WithReadWaitBudget(ctx, requestProviderWait)
		if perfTestRequest != nil {
			perfTestRequest(ctx, r)
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			ctx = reqmemo.With(ctx)
		}
		start := time.Now()
		var recorder middleware.WrapResponseWriter
		p.mu.Lock()
		tracing := p.encoder != nil
		settleTrace := p.settleTrace
		asyncTrace := p.asyncTrace
		p.mu.Unlock()
		if tracing || observed {
			recorder = middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			w = recorder
		}
		var before runtime.MemStats
		if tracing && p.alloc && r.Header.Get(PerfTagHeader) != "" {
			runtime.ReadMemStats(&before)
		}
		deferred := tracing && settleTrace != nil && asyncTrace && r.Header.Get(PerfTagHeader) != ""
		transferred := false
		if deferred {
			// Register before the handler can flush a complete response. The
			// next sequential request may start before ServeHTTP returns.
			p.pending.Add(1)
			defer func() {
				if !transferred {
					p.pending.Done()
				}
			}()
		}
		next.ServeHTTP(w, r.WithContext(ctx))
		elapsed := time.Since(start)
		if observed {
			finishServerSpan(ctx, span, surface, r, responseStatus(recorder), stats, elapsed)
		}
		contentType := w.Header().Get("Content-Type")
		finish := func() {
			if tracing && settleTrace != nil && r.Header.Get(PerfTagHeader) != "" {
				settleTrace(context.WithoutCancel(ctx))
			}
			if tracing {
				var after runtime.MemStats
				if p.alloc && r.Header.Get(PerfTagHeader) != "" {
					runtime.ReadMemStats(&after)
				}
				p.writeTrace(PerfTraceRecord{
					Tag: r.Header.Get(PerfTagHeader), Surface: surface, Method: r.Method, Path: r.URL.Path, Status: responseStatus(recorder), Bytes: recorder.BytesWritten(),
					Start: start, Duration: elapsed, Queries: stats.Queries(), Writes: stats.Writes(), Rows: stats.Rows(), MaxRows: stats.MaxRows(), DBTime: stats.DBTime(), LockWait: stats.LockWait(),
					Statements: stats.Statements(),
					AllocBytes: after.TotalAlloc - before.TotalAlloc, Allocs: after.Mallocs - before.Mallocs,
				})
			}
			p.budget(surface, r, contentType, elapsed, stats)
		}
		if deferred {
			// The sequential gate joins this trace before
			// its next request and before closing the App. Retain every query,
			// but let net/http finish the response at the handler boundary.
			transferred = true
			go func() { defer p.pending.Done(); finish() }()
		} else {
			finish()
		}
	})
}

// responseStatus is the status sent, or 200 when a handler returned without
// writing a body or an explicit status (net/http sends 200 then too).
func responseStatus(recorder middleware.WrapResponseWriter) int {
	if status := recorder.Status(); status != 0 {
		return status
	}
	return http.StatusOK
}

// perfServerDuration is ether.http.server.duration. It is created on first
// use, after Init has installed the meter provider.
var (
	perfServerDurationOnce sync.Once
	perfServerDuration     metric.Float64Histogram
)

// finishServerSpan ends the request's server span with its attributes and
// records the duration histogram. Only called when the request is observed.
func finishServerSpan(ctx context.Context, span trace.Span, surface string, r *http.Request, status int, stats *store.QueryStats, elapsed time.Duration) {
	route := routeShape(r.URL.Path)
	if span.IsRecording() {
		span.SetAttributes(
			attribute.String("ether.surface", surface),
			attribute.String("http.request.method", r.Method),
			attribute.String("http.route", route),
			attribute.Int("http.response.status_code", status),
			attribute.Int64("ether.db.queries", stats.Queries()),
			attribute.Int64("ether.db.time_ms", stats.DBTime().Milliseconds()),
		)
		if status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, http.StatusText(status))
		}
	}
	span.End()
	if !telemetry.Enabled() {
		return
	}
	perfServerDurationOnce.Do(func() {
		h, err := telemetry.Meter("ether").Float64Histogram("ether.http.server.duration",
			metric.WithUnit("s"), metric.WithDescription("Server-side duration of an HTTP request."))
		if err == nil {
			perfServerDuration = h
		}
	})
	if perfServerDuration != nil {
		perfServerDuration.Record(ctx, elapsed.Seconds(), metric.WithAttributes(
			attribute.String("ether.surface", surface),
			attribute.String("http.route", route),
			attribute.String("http.response.status_class", statusClass(status)),
		))
	}
}

func statusClass(status int) string {
	switch {
	case status >= http.StatusInternalServerError:
		return "5xx"
	case status >= http.StatusBadRequest:
		return "4xx"
	case status >= http.StatusMultipleChoices:
		return "3xx"
	default:
		return "2xx"
	}
}

func (p *perfObserver) observeLineupBuild(ctx context.Context, build func(context.Context) error) error {
	if p == nil {
		return build(ctx)
	}
	p.mu.Lock()
	tracing := p.encoder != nil
	p.mu.Unlock()
	if !tracing {
		return build(ctx)
	}
	parent, _ := ctx.Value(perfRequestTag{}).(string)
	ctx, stats := store.WithQueryStats(ctx)
	start := time.Now()
	err := build(ctx)
	status := http.StatusOK
	if err != nil {
		status = http.StatusServiceUnavailable
	}
	p.writeTrace(PerfTraceRecord{
		Work: "background build", ParentTag: parent, Surface: "xtream", Method: http.MethodGet, Path: "/xtream/get.php",
		Status: status, Start: start, Duration: time.Since(start), Queries: stats.Queries(), Rows: stats.Rows(),
		Writes: stats.Writes(), MaxRows: stats.MaxRows(), DBTime: stats.DBTime(), Statements: stats.Statements(),
	})
	return err
}

func (p *perfObserver) writeTrace(rec PerfTraceRecord) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.encoder != nil {
		_ = p.encoder.Encode(rec)
	}
}

// budget logs a request over budget, at most once a minute per route shape.
func (p *perfObserver) budget(surface string, r *http.Request, contentType string, elapsed time.Duration, stats *store.QueryStats) {
	slowDB := stats.DBTime() > perfSlowDBTime || stats.Queries() > perfChattyQueries
	slowWall := elapsed > perfSlowRequest && !streamingResponse(contentType, r)
	if !slowDB && !slowWall {
		return
	}
	shape := surface + " " + r.Method + " " + routeShape(r.URL.Path)
	now := time.Now()
	p.mu.Lock()
	if last, ok := p.lastWarn[shape]; ok && now.Sub(last) < perfWarnInterval {
		p.mu.Unlock()
		return
	}
	if len(p.lastWarn) > 1024 {
		clear(p.lastWarn)
	}
	p.lastWarn[shape] = now
	p.mu.Unlock()
	attrs := []any{"surface", surface, "method", r.Method, "route", routeShape(r.URL.Path), "duration", elapsed.Round(time.Millisecond),
		"queries", stats.Queries(), "writes", stats.Writes(), "rows", stats.Rows(), "db_time", stats.DBTime().Round(time.Millisecond), "lock_wait", stats.LockWait().Round(time.Millisecond)}
	if q := diagnostics.SafeQuery(r.URL.Query()); q != "" {
		attrs = append(attrs, "query", q)
	}
	for i, st := range stats.Statements() {
		if i == 3 {
			break
		}
		attrs = append(attrs, "top"+string(rune('1'+i)), summarizeStatement(st))
	}
	p.log.Warn("request over performance budget", attrs...)
}

// streamingResponse reports media, event and socket responses whose
// duration is the client's viewing time, not server work.
func streamingResponse(contentType string, r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return true
	}
	ct := strings.ToLower(contentType)
	for _, prefix := range []string{"video/", "audio/", "image/", "text/event-stream", "text/x-ssa", "application/octet-stream", "application/vnd.apple.mpegurl", "application/x-mpegurl", "application/dash+xml"} {
		if strings.HasPrefix(ct, prefix) {
			return true
		}
	}
	// Live soft-subtitle streams (/subtitles/:/transcode/universal/start and
	// /video/:/transcode/universal/subtitles) may stream SRT/VTT incrementally
	// for the viewer's playback duration.
	if (strings.HasPrefix(ct, "application/x-subrip") || strings.HasPrefix(ct, "text/vtt")) &&
		(r.URL.Path == "/subtitles/:/transcode/universal/start" || r.URL.Path == "/video/:/transcode/universal/subtitles") {
		return true
	}
	return false
}

// routeShapeMounts are the shared-listener path prefixes frontends mount
// under. The observer sees the path before the frontend strips its prefix,
// so routeShape shapes the remainder and puts the prefix back.
var routeShapeMounts = map[string]bool{
	"xtream": true, "m3u": true, "dlna": true, "webdav": true, "stremio": true,
	"silo": true, "vela": true, "emby": true, "jellyfin": true,
}

// routeShape reduces a request path to a bounded, credential-free shape
// for span attributes, metric labels and log lines. The query string is
// never part of the shape. Surfaces whose paths carry credentials or free
// text collapse to fixed shapes: Xtream stream URLs put the viewer's
// username and password in the path, image and theme URLs carry a signed
// secret, Stremio URLs carry the addon token, and WebDAV paths carry titles
// and file names. Other paths keep at most routeShapeMaxSegments segments,
// with identifiers and opaque tokens replaced by :id.
func routeShape(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 1 && parts[0] == "" {
		return "/"
	}
	mount := ""
	if routeShapeMounts[parts[0]] {
		mount = "/" + parts[0]
		switch parts[0] {
		case "webdav":
			if len(parts) > 2 {
				return "/webdav/" + shapeSegment(parts[1]) + "/:path"
			}
		case "stremio":
			if len(parts) > 2 && parts[1] != "image" {
				return strings.TrimSuffix("/stremio/:token/"+shapeTail(parts[2:]), "/")
			}
		}
		parts = parts[1:]
		if len(parts) == 0 {
			return mount
		}
	}
	return mount + shapeParts(parts)
}

func shapeParts(parts []string) string {
	switch parts[0] {
	case "live", "movie", "series":
		if len(parts) >= 3 {
			return "/" + parts[0] + "/:user/:secret/:id"
		}
	case "timeshift":
		if len(parts) >= 3 {
			return "/timeshift/:user/:secret/:rest"
		}
	case "image", "images":
		return "/" + parts[0] + "/:secret"
	case "themes":
		if len(parts) >= 2 {
			return strings.TrimSuffix("/themes/:secret/"+shapeTail(parts[2:]), "/")
		}
	case "Auth", "auth":
		if len(parts) >= 3 && strings.EqualFold(parts[1], "Keys") {
			return strings.TrimSuffix("/"+parts[0]+"/"+parts[1]+"/:key/"+shapeTail(parts[3:]), "/")
		}
	}
	return "/" + shapeTail(parts)
}

// shapeTail shapes path segments with no leading slash, keeping at most
// routeShapeMaxSegments of them.
func shapeTail(parts []string) string {
	rest := false
	if len(parts) > routeShapeMaxSegments {
		parts = parts[:routeShapeMaxSegments]
		rest = true
	}
	out := make([]string, len(parts))
	for i, part := range parts {
		out[i] = shapeSegment(part)
	}
	shape := strings.Join(out, "/")
	if rest {
		shape += "/:rest"
	}
	return strings.TrimSuffix(shape, "/")
}

// routeShapeMaxSegments bounds how much of an unrecognised path is kept.
const routeShapeMaxSegments = 4

func shapeSegment(s string) string {
	if s != "" && opaqueSegment(s) {
		return ":id"
	}
	return s
}

func opaqueSegment(s string) bool {
	digits, letters := 0, 0
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
			letters++
		}
	}
	if digits > 0 && letters == 0 {
		return true
	}
	return len(s) >= 16 && digits > 0
}

func summarizeStatement(st store.StatementStat) string {
	sql := strings.Join(strings.Fields(st.SQL), " ")
	if len(sql) > 160 {
		sql = sql[:160] + "…"
	}
	return sql + " ×" + strconv.FormatInt(st.Count, 10) + " rows=" + strconv.FormatInt(st.Rows, 10) + " " + st.Time.Round(time.Millisecond).String()
}
