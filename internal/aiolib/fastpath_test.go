package aiolib

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/logredact"
)

func TestDecayByReleaseIDMarksDecayedAndEnqueues(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)
	row, err := s.UpsertValidatedRelease(ctx, ValidatedRelease{CatalogKey: 5, Season: 2, Episode: 3, ReleaseID: "rel", NZBBlobKey: "k", QualityProfile: "1080p"})
	if err != nil {
		t.Fatal(err)
	}
	lib := &Library{Store: s}

	changed, err := lib.DecayRelease(ctx, "rel", "test", "unit")
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if _, err := lib.ReadyRelease(ctx, 5, 2, 3, "1080p"); err != ErrNotFound {
		t.Fatalf("decayed release still ready: %v", err)
	}
	got, _ := s.GetValidatedRelease(ctx, 5, 2, 3, "1080p")
	if got.ID != row.ID || got.Status != ReleaseDecayed {
		t.Fatalf("row %+v", got)
	}
	q, err := s.ListQueue(ctx, QueueQueued)
	if err != nil || len(q) != 1 || q[0].Reason != ReasonDecayReplace || q[0].CatalogKey != 5 || q[0].Season != 2 || q[0].Episode != 3 {
		t.Fatalf("queue %+v err=%v", q, err)
	}

	// Second report and unknown ids are no-ops.
	for _, id := range []string{"rel", "other", ""} {
		if changed, err := lib.DecayRelease(ctx, id, "test", "unit"); err != nil || changed {
			t.Fatalf("id %q changed=%v err=%v", id, changed, err)
		}
	}
	if q, _ := s.ListQueue(ctx, QueueQueued); len(q) != 1 {
		t.Fatalf("queue grew: %+v", q)
	}
}

func TestDecayLogsCallerAndReason(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)
	if _, err := s.UpsertValidatedRelease(ctx, ValidatedRelease{CatalogKey: 5, Season: 2, Episode: 3, ReleaseID: "rel", NZBBlobKey: "k", QualityProfile: "1080p"}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	if _, err := (&Library{Store: s}).DecayRelease(ctx, "rel", "markbad", "provider lost original file"); err != nil {
		t.Fatal(err)
	}
	line := out.String()
	for _, want := range []string{
		`msg="aiolib: validated release decayed"`,
		"component=aiolib",
		"release_ref=" + logredact.Fingerprint("rel"),
		"catalog_key=5",
		`reason="provider lost original file"`,
		"caller=markbad",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("decay log missing %q: %s", want, line)
		}
	}
	if strings.Contains(line, "release_ref=rel ") || strings.Contains(line, "release_ref=rel\n") {
		t.Fatalf("decay log carries the raw release id: %s", line)
	}
}

func TestLogDecayedNamesRecheckCaller(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))
	logDecayed(log, "rel", 9, "decayed: unrepairable", "recheck_verdict")
	line := out.String()
	for _, want := range []string{"component=aiolib", "catalog_key=9", "caller=recheck_verdict", `reason="decayed: unrepairable"`} {
		if !strings.Contains(line, want) {
			t.Fatalf("recheck decay log missing %q: %s", want, line)
		}
	}
}
