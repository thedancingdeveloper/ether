package aiolib

import (
	"context"
	"slices"
	"testing"
)

func TestMonitorTagsMergeAndDelete(t *testing.T) {
	st, _ := newTestStore(t)
	ctx := context.Background()

	got, err := st.MergeMonitorTags(ctx, 11, []string{" Feed-B ", "feed-a", "FEED-A", ""})
	if err != nil || !slices.Equal(got, []string{"feed-a", "feed-b"}) {
		t.Fatalf("first merge = %v, %v", got, err)
	}
	// Merging never removes existing tags, and re-merging is a no-op.
	got, err = st.MergeMonitorTags(ctx, 11, []string{"feed-c", "feed-a"})
	if err != nil || !slices.Equal(got, []string{"feed-a", "feed-b", "feed-c"}) {
		t.Fatalf("second merge = %v, %v", got, err)
	}
	if got, err = st.MergeMonitorTags(ctx, 11, nil); err != nil || len(got) != 3 {
		t.Fatalf("empty merge = %v, %v", got, err)
	}
	if got, err = st.MonitorTags(ctx, 99); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("untagged monitor = %#v, %v", got, err)
	}
	if _, err := st.MergeMonitorTags(ctx, 12, []string{"x"}); err != nil {
		t.Fatal(err)
	}
	all, err := st.ListMonitorTags(ctx)
	if err != nil || len(all) != 2 || len(all[11]) != 3 || !slices.Equal(all[12], []string{"x"}) {
		t.Fatalf("list = %v, %v", all, err)
	}

	// Deleting a monitor drops its tags.
	if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: 11, MediaType: MediaMovie, TMDBID: 1}); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.DeleteMonitor(ctx, 11); err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	if got, _ = st.MonitorTags(ctx, 11); len(got) != 0 {
		t.Fatalf("tags survived monitor delete: %v", got)
	}
}
