package vela

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
)

func serverTiming(name string, elapsed time.Duration) string {
	return fmt.Sprintf("%s;dur=%.2f", name, float64(elapsed)/float64(time.Millisecond))
}

type liveGuideTimingWriter struct {
	http.ResponseWriter
	ctx    context.Context
	dbTime func() time.Duration
	start  time.Time
	wrote  bool
}

func timeLiveGuide(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, *http.Request) {
	ctx := r.Context()
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	ctx, dbTime := frontend.WithDatabaseTiming(frontend.WithSearchTiming(ctx))
	return &liveGuideTimingWriter{ResponseWriter: w, ctx: ctx, dbTime: dbTime, start: time.Now()}, r.WithContext(ctx)
}

func (w *liveGuideTimingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *liveGuideTimingWriter) WriteHeader(code int) {
	if !w.wrote {
		w.wrote = true
		spans := frontend.SearchTimings(w.ctx)
		epg, measured := spans["epg"]
		if !measured {
			epg = spans["guide_reader"]
		}
		// DB time includes queries within the EPG and artwork phases.
		w.Header().Set("Server-Timing", strings.Join([]string{
			serverTiming("db", w.dbTime()),
			serverTiming("epg", epg),
			serverTiming("artwork", spans["artwork"]),
			serverTiming("encode", spans["encode"]),
			serverTiming("total", time.Since(w.start)),
		}, ", "))
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *liveGuideTimingWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}
