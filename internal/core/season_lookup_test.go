package core

import (
	"context"
	"errors"
	"testing"
)

func TestSeasonLookupAnswerKeepsFailuresAndRetriesAbandonedFetches(t *testing.T) {
	l := SeasonLookupFrom(WithSeasonLookup(t.Context()))
	fetches := 0
	timedOut := func() (any, error) { fetches++; return nil, context.DeadlineExceeded }
	for range 2 {
		if _, err := l.Answer(t.Context(), "a", timedOut); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
	}
	if fetches != 1 {
		t.Fatalf("a timed-out fetch ran %d times, want once for everyone", fetches)
	}

	// The first caller left before its answer came: the next one asks again.
	gone, cancel := context.WithCancel(t.Context())
	fetches = 0
	if _, err := l.Answer(gone, "b", func() (any, error) { fetches++; cancel(); return nil, context.Canceled }); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	v, err := l.Answer(t.Context(), "b", func() (any, error) { fetches++; return "ok", nil })
	if err != nil || v != "ok" || fetches != 2 {
		t.Fatalf("after an abandoned fetch: %v %v, %d fetches", v, err, fetches)
	}
	if l.ID() == SeasonLookupFrom(WithSeasonLookup(t.Context())).ID() {
		t.Fatal("two season lookups share an id")
	}
}
