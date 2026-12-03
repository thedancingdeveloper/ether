package app

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/stats"
	"github.com/braedonsaunders/ether/internal/store"
)

// The console buffer always enables Debug, so the real logger stack reports
// Debug as enabled at Info level; the store gate must follow the sink level.
func TestStoreDebugTimingFollowsConfiguredLevelWithRealLogStack(t *testing.T) {
	prev := slog.Default()
	defer slog.SetDefault(prev)
	defer store.SetDebugGate(nil)

	for _, tc := range []struct {
		level slog.Level
		want  bool
	}{{slog.LevelInfo, false}, {slog.LevelDebug, true}} {
		var out bytes.Buffer
		base := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: tc.level}))
		stack := newLogStack(base, admin.NewLogBuffer(100), stats.NewSessionLogSink())
		slog.SetDefault(stack)
		store.SetDebugGate(func(ctx context.Context) bool { return base.Handler().Enabled(ctx, slog.LevelDebug) })

		if !stack.Enabled(context.Background(), slog.LevelDebug) {
			t.Fatal("precondition: the stack's buffer should enable Debug at any level")
		}
		if got := store.DebugTimingEnabled(context.Background()); got != tc.want {
			t.Fatalf("level %v: DebugTimingEnabled = %v, want %v", tc.level, got, tc.want)
		}
	}
}
