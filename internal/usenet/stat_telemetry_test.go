package usenet

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/telemetry/telemetrytest"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

func TestStatTelemetrySpanAndMetrics(t *testing.T) {
	h := telemetrytest.Install(t)
	s := nntptest.Start(t, nntptest.Options{})
	ids := []string{"st-a@x", "st-b@x", "st-c@x"}
	addSeg(t, s, ids[0], []byte("a"))
	addSeg(t, s, ids[1], []byte("b"))
	// ids[2] is not on the server: a 430.
	f := newFetcher(t, []config.UsenetProvider{s.Provider("stat-prov", 2)}, Options{})

	ctx := core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error { return nil })
	got, err := f.StatMany(ctx, ids)
	if err != nil {
		t.Fatalf("StatMany: %v", err)
	}
	if !got[ids[0]] || !got[ids[1]] || got[ids[2]] {
		t.Fatalf("StatMany = %v", got)
	}

	spans := h.Ended("usenet.stat.pool")
	if len(spans) != 1 {
		t.Fatalf("usenet.stat.pool spans = %d, want 1 (one per pool)", len(spans))
	}
	a := telemetrytest.Attrs(spans[0])
	if got := a["usenet.provider"].AsString(); got != telemetryProvider(f.pools[0]) {
		t.Errorf("usenet.provider = %q", got)
	}
	for _, k := range []string{"usenet.workers", "usenet.pipe_limit", "usenet.chunk_size"} {
		if a[k].AsInt64() < 1 {
			t.Errorf("%s = %d, want >= 1", k, a[k].AsInt64())
		}
	}
	if a["usenet.answered"].AsInt64() != 3 || a["usenet.missing"].AsInt64() != 1 {
		t.Errorf("answered/missing = %d/%d, want 3/1", a["usenet.answered"].AsInt64(), a["usenet.missing"].AsInt64())
	}
	for _, sp := range h.Spans.Ended() {
		for k := range telemetrytest.Attrs(sp) {
			if k == "usenet.message_id" {
				t.Fatalf("span %s carries a per-article attribute", sp.Name())
			}
		}
	}

	if p, ok := h.Find("ether.usenet.stat.articles", map[string]string{"provider": telemetryProvider(f.pools[0]), "result": "present"}); !ok || p.Value != 2 {
		t.Errorf("present articles = %+v ok=%v, want 2", p, ok)
	}
	if p, ok := h.Find("ether.usenet.stat.articles", map[string]string{"provider": telemetryProvider(f.pools[0]), "result": "missing"}); !ok || p.Value != 1 {
		t.Errorf("missing articles = %+v ok=%v, want 1", p, ok)
	}
	if p, ok := h.Find("ether.usenet.stat.chunk.duration", map[string]string{"provider": telemetryProvider(f.pools[0]), "mode": "pipelined"}); !ok || p.Value < 1 {
		t.Errorf("pipelined chunk histogram = %+v ok=%v", p, ok)
	}
}

func TestStatTelemetrySequentialMode(t *testing.T) {
	h := telemetrytest.Install(t)
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "seq-a@x", []byte("a"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("seq-prov", 1)}, Options{})
	f.pools[0].statLimiter.learned = 1

	if _, err := f.StatMany(context.Background(), []string{"seq-a@x"}); err != nil {
		t.Fatalf("StatMany: %v", err)
	}
	if p, ok := h.Find("ether.usenet.stat.chunk.duration", map[string]string{"provider": telemetryProvider(f.pools[0]), "mode": "sequential"}); !ok || p.Value < 1 {
		t.Errorf("sequential chunk histogram = %+v ok=%v", p, ok)
	}
}

func TestStatTelemetryStepdownAndLimitGauge(t *testing.T) {
	h := telemetrytest.Install(t)
	s := nntptest.Start(t, nntptest.Options{})
	const n = 80
	ids := make([]string, n)
	for i := range n {
		ids[i] = fmt.Sprintf("tstep-%03d@x", i)
		addSeg(t, s, ids[i], []byte("ok"))
	}
	var drop1, drop2 atomic.Bool
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" && arg == "tstep-019@x" && drop1.CompareAndSwap(false, true) {
			return nntptest.Fault{Drop: true}
		}
		if cmd == "STAT" && arg == "tstep-025@x" && drop2.CompareAndSwap(false, true) {
			return nntptest.Fault{Drop: true}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("step-prov", 1)}, Options{
		CommandTimeout: 2 * time.Second,
		FailThreshold:  1,
		Retries:        0,
	})
	if _, err := f.StatMany(context.Background(), ids); err != nil {
		t.Fatalf("StatMany: %v", err)
	}
	if p, ok := h.Find("ether.usenet.stat.stepdown", map[string]string{"provider": telemetryProvider(f.pools[0]), "outcome": "stepped_down"}); !ok || p.Value != 1 {
		t.Errorf("stepdown counter = %+v ok=%v, want 1", p, ok)
	}
	want := float64(f.pools[0].statLimiter.limit())
	if p, ok := h.Find("ether.usenet.stat.pipeline_limit", map[string]string{"provider": telemetryProvider(f.pools[0])}); !ok || p.Value != want {
		t.Errorf("pipeline_limit gauge = %+v ok=%v, want %v", p, ok, want)
	}
}

func TestPoolWaitMetricCarriesPriority(t *testing.T) {
	h := telemetrytest.Install(t)
	srv := nntptest.Start(t, nntptest.Options{})
	const msgID = "prio-wait-1@example"
	if _, err := srv.AddYenc(msgID, []byte("prio"), yenc.EncodeOptions{Name: "p.bin"}); err != nil {
		t.Fatalf("AddYenc: %v", err)
	}
	f := New([]config.UsenetProvider{srv.Provider("prio-prov", 2)}, Options{MinIdle: -1, KeepAlive: -1})
	defer f.Close()
	if _, err := f.Body(context.Background(), msgID, nil, core.PriorityLive); err != nil {
		t.Fatalf("Body: %v", err)
	}
	p, ok := h.Find("ether.usenet.pool.wait", map[string]string{"provider": telemetryProvider(f.pools[0]), "priority": "live"})
	if !ok || p.Value < 1 {
		t.Fatalf("pool wait histogram lacks priority=live: %+v ok=%v (points %+v)", p, ok, h.Points("ether.usenet.pool.wait"))
	}
	if p.Attrs["prio"] != "0" {
		t.Errorf("numeric prio label = %q, want 0", p.Attrs["prio"])
	}
}

// Dashboards query the STAT series by name and label; renaming either breaks
// them. Each metric must carry exactly its documented label set.
func TestStatTelemetryMetricNamesAndLabels(t *testing.T) {
	h := telemetrytest.Install(t)
	s := nntptest.Start(t, nntptest.Options{})
	addSeg(t, s, "lbl-a@x", []byte("a"))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("lbl-prov", 2)}, Options{})
	if _, err := f.StatMany(context.Background(), []string{"lbl-a@x", "lbl-b@x"}); err != nil {
		t.Fatalf("StatMany: %v", err)
	}
	want := map[string][]string{
		"ether.usenet.stat.articles":       {"provider", "result"},
		"ether.usenet.stat.chunk.duration": {"mode", "provider"},
		"ether.usenet.stat.pipeline_limit": {"provider"},
	}
	for name, labels := range want {
		pts := h.Points(name)
		if len(pts) == 0 {
			t.Errorf("%s recorded nothing", name)
			continue
		}
		for _, p := range pts {
			got := make([]string, 0, len(p.Attrs))
			for k := range p.Attrs {
				got = append(got, k)
			}
			slices.Sort(got)
			if !slices.Equal(got, labels) {
				t.Errorf("%s labels = %v, want %v", name, got, labels)
			}
		}
	}
}
