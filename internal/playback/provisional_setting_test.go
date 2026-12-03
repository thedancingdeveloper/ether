package playback

import (
	"context"
	"testing"
	"time"
)

// Off, a direct range's context is left as it is.
func TestArticlePrefixMarksRangesOnlyWhenOn(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 1<<20, time.Minute)}, []string{"A"})
	ctx := context.Background()
	cfg := h.m.config()
	h.m.SetConfig(cfg)
	if got := h.m.withArticlePrefix(ctx, nil); got != ctx {
		t.Fatal("setting off, yet the range was marked")
	}
	cfg.Usenet.ServeArticlePrefix = true
	h.m.SetConfig(cfg)
	if got := h.m.withArticlePrefix(ctx, nil); got.Value(provisionalKey{}) == nil {
		t.Fatal("setting on, range not marked")
	}
}

// Cancelling the response while it waits for a confirmation ends it.
func TestCopyFromCancelWhileConfirming(t *testing.T) {
	src := &provisionalSource{early: 100, release: make(chan struct{})}
	ctx, cancel := context.WithCancel(withProvisionalFirstRead(context.Background(), nil))
	_, _, w, done := startProvisionalCopy(t, src, ctx, 64<<10, false)
	waitWritten(t, w, 100)
	cancel()
	select {
	case r := <-done:
		if r.n != 100 || r.rerr == nil {
			t.Fatalf("%+v", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled response kept waiting")
	}
}

// Only a direct response's first foreground read may be early: loopback,
// background and unmarked reads never ask for it.
func TestCopyFromProvisionalOnlyForMarkedForegroundReads(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		background bool
	}{
		{"unmarked", context.Background(), false},
		{"background", withProvisionalFirstRead(context.Background(), nil), true},
	} {
		src := &provisionalSource{early: 100, release: make(chan struct{})}
		_, _, _, done := startProvisionalCopy(t, src, tc.ctx, 64<<10, tc.background)
		r := <-done
		if r.rerr != nil || r.werr != nil || r.n != 64<<10 || src.calls.Load() != 0 {
			t.Fatalf("%s: %+v, %d early reads", tc.name, r, src.calls.Load())
		}
	}
}
