package aiolib

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// Compile-time checks for RecheckScheduler interfaces and adapters.
var (
	_ NZBLoader  = (*BlobCacheNZBStore)(nil)
	_ NZBLoader  = (*DurableNZBStore)(nil)
	_ QueueWaker = (*QueueWorker)(nil)
)

type memNZBLoader struct {
	mu    sync.Mutex
	blobs map[string][]byte
	errs  map[string]error
}

func newMemNZBLoader() *memNZBLoader {
	return &memNZBLoader{
		blobs: make(map[string][]byte),
		errs:  make(map[string]error),
	}
}

func (m *memNZBLoader) put(key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blobs[key] = append([]byte(nil), data...)
}

func (m *memNZBLoader) GetNZB(ctx context.Context, blobKey string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err, ok := m.errs[blobKey]; ok {
		return nil, err
	}
	data, ok := m.blobs[blobKey]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

type fakeWaker struct {
	count atomic.Int64
}

func (w *fakeWaker) Wake() { w.count.Add(1) }

func TestRecheckIntervalAndScheduleMath(t *testing.T) {
	cases := []struct {
		stage int
		want  time.Duration
	}{
		{-2, 24 * time.Hour},
		{0, 24 * time.Hour},
		{1, 7 * 24 * time.Hour},
		{2, 30 * 24 * time.Hour},
		{3, 30 * 24 * time.Hour},
		{10, 30 * 24 * time.Hour},
	}
	for _, tc := range cases {
		if got := RecheckInterval(tc.stage); got != tc.want {
			t.Fatalf("RecheckInterval(%d) = %v, want %v", tc.stage, got, tc.want)
		}
	}

	base := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	stage, next := NextRecheckSchedule(0, base)
	if stage != 1 || !next.Equal(base.Add(7*24*time.Hour)) {
		t.Fatalf("NextRecheckSchedule(0) = (%d, %v), want (1, +7d)", stage, next)
	}
	stage, next = NextRecheckSchedule(1, base)
	if stage != 2 || !next.Equal(base.Add(30*24*time.Hour)) {
		t.Fatalf("NextRecheckSchedule(1) = (%d, %v), want (2, +30d)", stage, next)
	}
	stage, next = NextRecheckSchedule(2, base)
	if stage != 3 || !next.Equal(base.Add(30*24*time.Hour)) {
		t.Fatalf("NextRecheckSchedule(2) = (%d, %v), want (3, +30d)", stage, next)
	}
}

func TestRecheckCadenceProgression(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)
	loader := newMemNZBLoader()
	loader.put("blob:rel-1", []byte("nzb-payload-1"))

	var status atomic.Value
	status.Store(StatusComplete)
	validator := stubValidator{fn: func(_ context.Context, data []byte) (Verdict, error) {
		if !bytes.Equal(data, []byte("nzb-payload-1")) {
			return Verdict{}, fmt.Errorf("unexpected nzb bytes: %q", data)
		}
		return Verdict{Status: status.Load().(ValidationStatus)}, nil
	}}

	sched, err := NewRecheckScheduler(RecheckDeps{
		Store:     st,
		Validator: validator,
		NZBLoader: loader,
	}, RecheckOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Initially validated at T0 with check_stage=0 and next_check_at = T0 + 1d.
	t0 := clk.now()
	rel, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     101,
		Season:         0,
		Episode:        0,
		ReleaseID:      "rel-cadence-1",
		ReleaseTitle:   "Movie.2026.1080p",
		Indexer:        "nzbgeek",
		QualityProfile: "1080p",
		NZBBlobKey:     "blob:rel-1",
		Status:         ReleaseReady,
		CheckedAt:      t0.Unix(),
		NextCheckAt:    t0.Add(RecheckInterval(0)).Unix(),
		CheckStage:     0,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Before 1 day has elapsed: nothing is due.
	clk.advance(23 * time.Hour)
	sum, err := sched.RunPass(ctx)
	if err != nil || sum.Checked != 0 {
		t.Fatalf("before 1d: sum=%+v err=%v", sum, err)
	}

	// Stage 0 -> passes at +1d -> advances to stage 1, next_check_at = +7d.
	clk.advance(time.Hour)
	t1 := clk.now()
	sum, err = sched.RunPass(ctx)
	if err != nil || sum.Checked != 1 || sum.Passed != 1 || sum.Decayed != 0 {
		t.Fatalf("stage 0 pass: sum=%+v err=%v", sum, err)
	}
	got, err := st.GetValidatedReleaseByID(ctx, rel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ReleaseReady || got.CheckStage != 1 || got.CheckedAt != t1.Unix() || got.NextCheckAt != t1.Add(7*24*time.Hour).Unix() {
		t.Fatalf("after stage 0 pass: %+v", got)
	}

	// Before 7 days have elapsed: nothing is due.
	clk.advance(6 * 24 * time.Hour)
	sum, err = sched.RunPass(ctx)
	if err != nil || sum.Checked != 0 {
		t.Fatalf("before +7d: sum=%+v err=%v", sum, err)
	}

	// Stage 1 -> passes at +7d as PAR2-repairable -> advances to stage 2, next_check_at = +30d, PAR2Repairable=true.
	status.Store(StatusRepairable)
	clk.advance(24 * time.Hour)
	t2 := clk.now()
	sum, err = sched.RunPass(ctx)
	if err != nil || sum.Checked != 1 || sum.Passed != 1 {
		t.Fatalf("stage 1 pass: sum=%+v err=%v", sum, err)
	}
	got, err = st.GetValidatedReleaseByID(ctx, rel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CheckStage != 2 || !got.PAR2Repairable || got.CheckedAt != t2.Unix() || got.NextCheckAt != t2.Add(30*24*time.Hour).Unix() {
		t.Fatalf("after stage 1 pass: %+v", got)
	}

	// Stage 2 -> passes at +30d -> advances to stage 3, next_check_at = +30d.
	clk.advance(30 * 24 * time.Hour)
	t3 := clk.now()
	sum, err = sched.RunPass(ctx)
	if err != nil || sum.Checked != 1 || sum.Passed != 1 {
		t.Fatalf("stage 2 pass: sum=%+v err=%v", sum, err)
	}
	got, err = st.GetValidatedReleaseByID(ctx, rel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CheckStage != 3 || got.CheckedAt != t3.Unix() || got.NextCheckAt != t3.Add(30*24*time.Hour).Unix() {
		t.Fatalf("after stage 2 pass: %+v", got)
	}

	// Stage 3 -> still repeats at 30d cadence.
	clk.advance(30 * 24 * time.Hour)
	t4 := clk.now()
	sum, err = sched.RunPass(ctx)
	if err != nil || sum.Checked != 1 || sum.Passed != 1 {
		t.Fatalf("stage 3 pass: sum=%+v err=%v", sum, err)
	}
	got, err = st.GetValidatedReleaseByID(ctx, rel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CheckStage != 4 || got.CheckedAt != t4.Unix() || got.NextCheckAt != t4.Add(30*24*time.Hour).Unix() {
		t.Fatalf("after stage 3 pass: %+v", got)
	}
}

func TestRecheckDecayBlocklistAndEnqueueRealNNTPAndPAR2(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)
	bl := newFakeBlocklist()
	waker := &fakeWaker{}

	// Post a PAR2-protected release to a real in-process NNTP server and store
	// its .nzb in BlobCacheNZBStore.
	video, index, volume := loadStreamPar2Fixture(t)
	srv := nntptest.Start(t, nntptest.Options{})
	post, err := srv.Post(map[string][]byte{
		"repair.mkv":         video,
		"stream.par2":        index,
		"stream.vol0+4.par2": volume,
	}, 5120, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
	validator, err := NewValidator(fetcher, ValidatorOptions{BatchSize: 8, Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}

	blobStore, _ := newTestBlobNZBStore(t)
	blobKey, err := blobStore.PutNZB(ctx, "rel-par2-decay", post.NZB)
	if err != nil {
		t.Fatal(err)
	}

	t0 := clk.now()
	rel, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     202,
		Season:         2,
		Episode:        5,
		ReleaseID:      "rel-par2-decay",
		ReleaseTitle:   "Show.S02E05.1080p",
		Indexer:        "nzbgeek",
		QualityProfile: "1080p",
		NZBBlobKey:     blobKey,
		Status:         ReleaseReady,
		CheckedAt:      t0.Unix(),
		NextCheckAt:    t0.Add(RecheckInterval(0)).Unix(),
		CheckStage:     0,
	})
	if err != nil {
		t.Fatal(err)
	}

	sched, err := NewRecheckScheduler(RecheckDeps{
		Store:      st,
		Validator:  validator,
		NZBLoader:  blobStore,
		Blocklist:  bl,
		QueueWaker: waker,
	}, RecheckOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Pass 1 (+1d): all articles present -> advances to stage 1 (+7d).
	clk.advance(24 * time.Hour)
	sum, err := sched.RunPass(ctx)
	if err != nil || sum.Passed != 1 || sum.Decayed != 0 {
		t.Fatalf("healthy pass: sum=%+v err=%v", sum, err)
	}
	got, err := st.GetValidatedReleaseByID(ctx, rel.ID)
	if err != nil || got.CheckStage != 1 || got.Status != ReleaseReady {
		t.Fatalf("after healthy pass: %+v err=%v", got, err)
	}

	// Now expire more payload articles than PAR2 recovery blocks can repair.
	vidFile := postedFileByName(t, post, "repair.mkv")
	for _, idx := range []int{0, 4, 7, 10, 14} {
		srv.Remove(vidFile.Segments[idx].MessageID)
	}

	// Pass 2 (+7d): articles missing beyond PAR2 repair -> decayed, blocklisted, decay_replace enqueued.
	clk.advance(7 * 24 * time.Hour)
	decayedAt := clk.now()
	sum, err = sched.RunPass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Checked != 1 || sum.Decayed != 1 || sum.Passed != 0 || len(sum.Results) != 1 {
		t.Fatalf("decay pass: sum=%+v", sum)
	}
	res := sum.Results[0]
	if res.Outcome != RecheckOutcomeDecayed || !res.Blocklisted || !res.ReplacementQueued || res.ReplacementJobID == 0 {
		t.Fatalf("unexpected decay result: %+v", res)
	}

	got, err = st.GetValidatedReleaseByID(ctx, rel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ReleaseDecayed || got.NextCheckAt != 0 || got.CheckedAt != decayedAt.Unix() {
		t.Fatalf("decayed row mismatch: %+v", got)
	}
	if _, err := st.ReadyRelease(ctx, 202, 2, 5, "1080p"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadyRelease after decay = %v, want ErrNotFound", err)
	}

	// Verify resolver_bad blocklist received release_id.
	blocked, err := bl.ReleaseBlocked(ctx, "rel-par2-decay")
	if err != nil || !blocked {
		t.Fatalf("expected rel-par2-decay blocklisted, got blocked=%v err=%v", blocked, err)
	}

	// Verify decay_replace job was enqueued and queue worker was woken.
	queued, err := st.ListQueue(ctx, QueueQueued)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 1 || queued[0].CatalogKey != 202 || queued[0].Season != 2 || queued[0].Episode != 5 || queued[0].Reason != ReasonDecayReplace {
		t.Fatalf("unexpected queue rows after decay: %+v", queued)
	}
	if waker.count.Load() != 1 {
		t.Fatalf("waker count = %d, want 1", waker.count.Load())
	}

	// Subsequent pass does not re-check the decayed release.
	clk.advance(30 * 24 * time.Hour)
	sum, err = sched.RunPass(ctx)
	if err != nil || sum.Checked != 0 {
		t.Fatalf("subsequent pass checked decayed release: sum=%+v err=%v", sum, err)
	}
}

func TestDurableNZBStoreGetNZB(t *testing.T) {
	ctx := context.Background()
	ds, err := blobcache.OpenDurableStore(t.TempDir(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	durable, err := NewDurableNZBStore(ds, "aio_library")
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte("<nzb>durable-test</nzb>")
	ref, err := durable.PutNZB(ctx, "rel-dur-1", payload)
	if err != nil {
		t.Fatal(err)
	}
	got, err := durable.GetNZB(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("GetNZB mismatch: got %q, want %q", got, payload)
	}
	if _, err := durable.GetNZB(ctx, "durable:0000000000000000000000000000000000000000000000000000000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing durable blob err = %v, want ErrNotFound", err)
	}
}

func TestRecheckErrorHandlingMissingBlobCorruptNZBAndTransientError(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)
	bl := newFakeBlocklist()
	loader := newMemNZBLoader()
	loader.put("blob:corrupt", []byte("not-xml"))
	loader.put("blob:transient", []byte("valid-nzb"))

	t0 := clk.now()
	mkRel := func(key int64, relID, blobKey string) ValidatedRelease {
		r, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
			CatalogKey:     key,
			ReleaseID:      relID,
			ReleaseTitle:   relID,
			Indexer:        "idx",
			QualityProfile: "1080p",
			NZBBlobKey:     blobKey,
			Status:         ReleaseReady,
			CheckedAt:      t0.Unix(),
			NextCheckAt:    t0.Unix(),
			CheckStage:     0,
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	relMissing := mkRel(301, "rel-missing-blob", "blob:evicted")
	relCorrupt := mkRel(302, "rel-corrupt-nzb", "blob:corrupt")
	relTransient := mkRel(303, "rel-transient", "blob:transient")

	validator := stubValidator{fn: func(_ context.Context, data []byte) (Verdict, error) {
		if bytes.Equal(data, []byte("not-xml")) {
			return Verdict{Err: nzb.ErrInvalid}, nzb.ErrInvalid
		}
		return Verdict{}, errors.New("nntp provider connection reset")
	}}

	sched, err := NewRecheckScheduler(RecheckDeps{
		Store:     st,
		Validator: validator,
		NZBLoader: loader,
		Blocklist: bl,
	}, RecheckOptions{})
	if err != nil {
		t.Fatal(err)
	}

	sum, err := sched.RunPass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Decayed != 2 || sum.Errors != 1 {
		t.Fatalf("expected 2 decayed + 1 transient error, got sum=%+v", sum)
	}

	// Missing blob -> decayed + replacement queued, NOT blocklisted.
	gotMissing, _ := st.GetValidatedReleaseByID(ctx, relMissing.ID)
	if gotMissing.Status != ReleaseDecayed {
		t.Fatalf("missing blob status = %q, want decayed", gotMissing.Status)
	}
	if blocked, _ := bl.ReleaseBlocked(ctx, "rel-missing-blob"); blocked {
		t.Fatal("missing local blob should not blocklist upstream release_id")
	}

	// Corrupt NZB -> decayed + blocklisted + replacement queued.
	gotCorrupt, _ := st.GetValidatedReleaseByID(ctx, relCorrupt.ID)
	if gotCorrupt.Status != ReleaseDecayed {
		t.Fatalf("corrupt nzb status = %q, want decayed", gotCorrupt.Status)
	}
	if blocked, _ := bl.ReleaseBlocked(ctx, "rel-corrupt-nzb"); !blocked {
		t.Fatal("corrupt nzb should be blocklisted")
	}

	// Transient provider error -> stays ready, unchanged stage/next_check_at, NOT blocklisted, NO replacement.
	gotTransient, _ := st.GetValidatedReleaseByID(ctx, relTransient.ID)
	if gotTransient.Status != ReleaseReady || gotTransient.CheckStage != 0 || gotTransient.NextCheckAt != t0.Unix() {
		t.Fatalf("transient error mutated release: %+v", gotTransient)
	}
	if blocked, _ := bl.ReleaseBlocked(ctx, "rel-transient"); blocked {
		t.Fatal("transient error must not blocklist release")
	}

	queued, err := st.ListQueue(ctx, QueueQueued)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 2 {
		t.Fatalf("expected 2 decay_replace jobs, got %+v", queued)
	}
	for _, q := range queued {
		if q.Reason != ReasonDecayReplace || q.CatalogKey == 303 {
			t.Fatalf("unexpected queued job: %+v", q)
		}
	}
}

func TestRecheckOnDemandQueuedJobsPassDecayAndRetry(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)
	bl := newFakeBlocklist()
	waker := &fakeWaker{}
	loader := newMemNZBLoader()
	loader.put("blob:ok", []byte("ok-nzb"))
	loader.put("blob:bad", []byte("bad-nzb"))
	loader.put("blob:flaky", []byte("flaky-nzb"))

	t0 := clk.now()
	// All three releases have next_check_at far in the future (not periodically due).
	future := t0.Add(20 * 24 * time.Hour).Unix()
	relOK, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey: 401, Season: 1, Episode: 1, ReleaseID: "rel-ok",
		Indexer: "idx", QualityProfile: "1080p", NZBBlobKey: "blob:ok",
		Status: ReleaseReady, CheckedAt: t0.Unix(), NextCheckAt: future, CheckStage: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	relBad, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey: 402, Season: 1, Episode: 2, ReleaseID: "rel-bad",
		Indexer: "idx", QualityProfile: "1080p", NZBBlobKey: "blob:bad",
		Status: ReleaseReady, CheckedAt: t0.Unix(), NextCheckAt: future, CheckStage: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey: 403, Season: 1, Episode: 3, ReleaseID: "rel-flaky",
		Indexer: "idx", QualityProfile: "1080p", NZBBlobKey: "blob:flaky",
		Status: ReleaseReady, CheckedAt: t0.Unix(), NextCheckAt: future, CheckStage: 0,
	})
	if err != nil {
		t.Fatal(err)
	}

	var flakyAttempts atomic.Int32
	validator := stubValidator{fn: func(_ context.Context, data []byte) (Verdict, error) {
		switch string(data) {
		case "ok-nzb":
			return Verdict{Status: StatusComplete}, nil
		case "bad-nzb":
			return Verdict{Status: StatusUnrepairable, Reason: "insufficient par2 recovery blocks"}, nil
		case "flaky-nzb":
			if flakyAttempts.Add(1) == 1 {
				return Verdict{}, errors.New("temporary nntp timeout")
			}
			return Verdict{Status: StatusComplete}, nil
		default:
			return Verdict{}, errors.New("unknown")
		}
	}}

	sched, err := NewRecheckScheduler(RecheckDeps{
		Store:      st,
		Validator:  validator,
		NZBLoader:  loader,
		Blocklist:  bl,
		QueueWaker: waker,
	}, RecheckOptions{
		RetryDelay:  2 * time.Minute,
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Enqueue on-demand recheck jobs (as from playback misses or UI "Re-verify now").
	jOK, created, err := sched.EnqueueRecheck(ctx, 401, 1, 1)
	if err != nil || !created || jOK.Reason != ReasonRecheck {
		t.Fatalf("EnqueueRecheck ok: %+v created=%v err=%v", jOK, created, err)
	}
	jBad, _, err := sched.EnqueueRecheck(ctx, 402, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	jFlaky, _, err := sched.EnqueueRecheck(ctx, 403, 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	// Also enqueue a recheck for a target with no ready release (should cleanly ack).
	jEmpty, _, err := sched.EnqueueRecheck(ctx, 404, 1, 1)
	if err != nil {
		t.Fatal(err)
	}

	sum, err := sched.RunPass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.OnDemandJobs != 4 || sum.Passed != 1 || sum.Decayed != 1 || sum.Errors != 1 {
		t.Fatalf("unexpected on-demand summary: %+v", sum)
	}

	// Verify ok job acked & release advanced.
	gotJOK, _ := st.GetQueueItem(ctx, jOK.ID)
	if gotJOK.State != QueueDone {
		t.Fatalf("ok recheck job state = %q, want done", gotJOK.State)
	}
	gotRelOK, _ := st.GetValidatedReleaseByID(ctx, relOK.ID)
	if gotRelOK.CheckStage != 1 || gotRelOK.NextCheckAt != t0.Add(7*24*time.Hour).Unix() {
		t.Fatalf("ok release not advanced: %+v", gotRelOK)
	}

	// Verify bad job acked AND a distinct decay_replace job was created (not deduped by the recheck row!).
	gotJBad, _ := st.GetQueueItem(ctx, jBad.ID)
	if gotJBad.State != QueueDone {
		t.Fatalf("bad recheck job state = %q, want done", gotJBad.State)
	}
	gotRelBad, _ := st.GetValidatedReleaseByID(ctx, relBad.ID)
	if gotRelBad.Status != ReleaseDecayed || gotRelBad.NextCheckAt != 0 {
		t.Fatalf("bad release not decayed: %+v", gotRelBad)
	}
	if blocked, _ := bl.ReleaseBlocked(ctx, "rel-bad"); !blocked {
		t.Fatal("rel-bad not added to blocklist")
	}

	// Verify empty target job acked.
	gotJEmpty, _ := st.GetQueueItem(ctx, jEmpty.ID)
	if gotJEmpty.State != QueueDone {
		t.Fatalf("empty recheck job state = %q, want done", gotJEmpty.State)
	}

	// Verify decay_replace job exists for (402, 1, 2) and flaky recheck job is requeued for retry.
	queued, err := st.ListQueue(ctx, QueueQueued)
	if err != nil {
		t.Fatal(err)
	}
	var foundReplace, foundFlaky bool
	for _, q := range queued {
		if q.CatalogKey == 402 && q.Season == 1 && q.Episode == 2 && q.Reason == ReasonDecayReplace {
			foundReplace = true
		}
		if q.ID == jFlaky.ID && q.Reason == ReasonRecheck && q.NotBefore == t0.Add(2*time.Minute).Unix() && q.Attempts == 1 {
			foundFlaky = true
		}
	}
	if !foundReplace || !foundFlaky {
		t.Fatalf("expected decay_replace + requeued flaky job, got %+v", queued)
	}
	if waker.count.Load() == 0 {
		t.Fatal("expected queue waker to be notified")
	}

	// Advance past RetryDelay: flaky job succeeds on attempt 2.
	clk.advance(2 * time.Minute)
	sum, err = sched.RunPass(ctx)
	if err != nil || sum.Passed != 1 {
		t.Fatalf("flaky retry pass: sum=%+v err=%v", sum, err)
	}
	gotJFlaky, _ := st.GetQueueItem(ctx, jFlaky.ID)
	if gotJFlaky.State != QueueDone || gotJFlaky.Attempts != 2 {
		t.Fatalf("flaky job after retry: %+v", gotJFlaky)
	}
}

func TestRecheckDirectActionsAndSupersedeGuard(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)
	bl := newFakeBlocklist()
	loader := newMemNZBLoader()
	loader.put("blob:v1", []byte("v1"))
	loader.put("blob:v2", []byte("v2"))

	t0 := clk.now()
	rel1, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey: 501, Season: 0, Episode: 0, ReleaseID: "rel-v1",
		Indexer: "idx", QualityProfile: "1080p", NZBBlobKey: "blob:v1",
		Status: ReleaseReady, CheckedAt: t0.Unix(), NextCheckAt: t0.Add(24 * time.Hour).Unix(), CheckStage: 0,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a concurrent replacement overwriting the slot while v1 is being validated.
	validator := stubValidator{fn: func(ctx context.Context, data []byte) (Verdict, error) {
		if string(data) == "v1" {
			_, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
				CatalogKey: 501, Season: 0, Episode: 0, ReleaseID: "rel-v2",
				Indexer: "idx", QualityProfile: "1080p", NZBBlobKey: "blob:v2",
				Status: ReleaseReady, CheckedAt: t0.Unix(), NextCheckAt: t0.Add(24 * time.Hour).Unix(), CheckStage: 0,
			})
			if err != nil {
				return Verdict{}, err
			}
			return Verdict{Status: StatusUnrepairable, Reason: "expired"}, nil
		}
		return Verdict{Status: StatusComplete}, nil
	}}

	sched, err := NewRecheckScheduler(RecheckDeps{
		Store:     st,
		Validator: validator,
		NZBLoader: loader,
		Blocklist: bl,
	}, RecheckOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Stale check on rel1 must be skipped and must NOT clobber rel-v2 or enqueue replacement.
	res, err := sched.RecheckRelease(ctx, rel1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != RecheckOutcomeSkipped {
		t.Fatalf("expected skipped on superseded release, got %+v", res)
	}
	cur, err := st.GetValidatedRelease(ctx, 501, 0, 0, "1080p")
	if err != nil || cur.ReleaseID != "rel-v2" || cur.Status != ReleaseReady {
		t.Fatalf("newer release clobbered: %+v err=%v", cur, err)
	}
	if queued, _ := st.ListQueue(ctx, QueueQueued); len(queued) != 0 {
		t.Fatalf("unexpected replacement enqueued for superseded release: %+v", queued)
	}

	// Direct RecheckSlot & RecheckTarget verify the active rel-v2 immediately.
	slotRes, err := sched.RecheckSlot(ctx, 501, 0, 0, "1080p")
	if err != nil || slotRes.Outcome != RecheckOutcomePassed || slotRes.CheckStage != 1 {
		t.Fatalf("RecheckSlot failed: %+v err=%v", slotRes, err)
	}
	targetRes, err := sched.RecheckTarget(ctx, 501, 0, 0)
	if err != nil || len(targetRes) != 1 || targetRes[0].Outcome != RecheckOutcomePassed || targetRes[0].CheckStage != 2 {
		t.Fatalf("RecheckTarget failed: %+v err=%v", targetRes, err)
	}
}

func TestRecheckYieldsToActivePlayback(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)
	loader := newMemNZBLoader()
	t0 := clk.now()

	for i := 1; i <= 4; i++ {
		key := fmt.Sprintf("blob:pb-%d", i)
		loader.put(key, []byte(key))
		if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
			CatalogKey: int64(600 + i), ReleaseID: fmt.Sprintf("rel-pb-%d", i),
			Indexer: "idx", QualityProfile: "1080p", NZBBlobKey: key,
			Status: ReleaseReady, CheckedAt: t0.Unix(), NextCheckAt: t0.Unix(), CheckStage: 0,
		}); err != nil {
			t.Fatal(err)
		}
	}

	var active atomic.Bool
	active.Store(true)
	var calls atomic.Int32

	validator := stubValidator{fn: func(ctx context.Context, _ []byte) (Verdict, error) {
		n := calls.Add(1)
		if n == 2 {
			// Playback starts mid-batch; next background spend must yield immediately.
			active.Store(true)
			if err := core.SpendBackground(ctx, "bytes", "usenet", 1024); err != nil {
				return Verdict{}, err
			}
		}
		return Verdict{Status: StatusComplete}, nil
	}}

	sched, err := NewRecheckScheduler(RecheckDeps{
		Store:          st,
		Validator:      validator,
		NZBLoader:      loader,
		PlaybackActive: active.Load,
	}, RecheckOptions{Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Playback active from the start -> yields with zero checks.
	sum, err := sched.RunPass(ctx)
	if err != nil || !sum.Yielded || sum.Checked != 0 || calls.Load() != 0 {
		t.Fatalf("expected immediate yield, got sum=%+v calls=%d err=%v", sum, calls.Load(), err)
	}

	// 2. Playback becomes idle, then resumes during item 2 -> item 1 passes,
	// item 2 yields cleanly via SpendBackground, items 3-4 are untouched.
	active.Store(false)
	sum, err = sched.RunPass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Yielded || sum.Passed != 1 || sum.Decayed != 0 || sum.Errors != 0 {
		t.Fatalf("expected mid-pass yield after 1 pass, got sum=%+v", sum)
	}
	// Release 2 must remain ready and due (not marked decayed or advanced).
	rel2, err := st.GetValidatedRelease(ctx, 602, 0, 0, "1080p")
	if err != nil || rel2.Status != ReleaseReady || rel2.CheckStage != 0 || rel2.NextCheckAt != t0.Unix() {
		t.Fatalf("yielded release mutated: %+v err=%v", rel2, err)
	}

	// 3. Playback finishes -> remaining 3 releases complete cleanly.
	active.Store(false)
	sum, err = sched.RunPass(ctx)
	if err != nil || sum.Yielded || sum.Passed != 3 {
		t.Fatalf("expected remaining 3 releases to pass, got sum=%+v err=%v", sum, err)
	}
}

func TestRecheckQueuedJobYieldsMidCheckWithoutConsumingAttempt(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)
	loader := newMemNZBLoader()
	loader.put("blob:q-yield", []byte("payload"))
	t0 := clk.now()

	if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey: 650, ReleaseID: "rel-q-yield", Indexer: "idx",
		QualityProfile: "1080p", NZBBlobKey: "blob:q-yield",
		Status: ReleaseReady, CheckedAt: t0.Unix(), NextCheckAt: t0.Add(10 * 24 * time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	var active atomic.Bool
	validator := stubValidator{fn: func(ctx context.Context, _ []byte) (Verdict, error) {
		active.Store(true)
		if err := core.SpendBackground(ctx, "bytes", "usenet", 512); err != nil {
			return Verdict{}, err
		}
		return Verdict{Status: StatusComplete}, nil
	}}

	sched, err := NewRecheckScheduler(RecheckDeps{
		Store:          st,
		Validator:      validator,
		NZBLoader:      loader,
		PlaybackActive: active.Load,
	}, RecheckOptions{})
	if err != nil {
		t.Fatal(err)
	}

	job, _, err := sched.EnqueueRecheck(ctx, 650, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	sum, err := sched.RunPass(ctx)
	if err != nil || !sum.Yielded {
		t.Fatalf("expected yield on queued recheck, got sum=%+v err=%v", sum, err)
	}
	gotJob, err := st.GetQueueItem(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotJob.State != QueueQueued || gotJob.Attempts != 0 {
		t.Fatalf("expected deferred job with 0 attempts, got %+v", gotJob)
	}
}

func TestRecheckConcurrencyLimit(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)
	loader := newMemNZBLoader()
	t0 := clk.now()

	const total = 6
	const maxConc = 2
	for i := 1; i <= total; i++ {
		key := fmt.Sprintf("blob:conc-%d", i)
		loader.put(key, []byte(key))
		if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
			CatalogKey: int64(700 + i), ReleaseID: fmt.Sprintf("rel-conc-%d", i),
			Indexer: "idx", QualityProfile: "1080p", NZBBlobKey: key,
			Status: ReleaseReady, CheckedAt: t0.Unix(), NextCheckAt: t0.Unix(), CheckStage: 0,
		}); err != nil {
			t.Fatal(err)
		}
	}

	var (
		inFlight atomic.Int32
		peak     atomic.Int32
		bothUp   = make(chan struct{})
		once     sync.Once
	)
	validator := stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur >= maxConc {
			once.Do(func() { close(bothUp) })
		}
		select {
		case <-bothUp:
		case <-time.After(100 * time.Millisecond):
		}
		return Verdict{Status: StatusComplete}, nil
	}}

	sched, err := NewRecheckScheduler(RecheckDeps{
		Store:     st,
		Validator: validator,
		NZBLoader: loader,
	}, RecheckOptions{Concurrency: maxConc})
	if err != nil {
		t.Fatal(err)
	}

	sum, err := sched.RunPass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Passed != total || sum.Checked != total {
		t.Fatalf("expected %d passed, got sum=%+v", total, sum)
	}
	if got := peak.Load(); got != maxConc {
		t.Fatalf("peak concurrency = %d, want %d", got, maxConc)
	}
}

func TestRecheckRunLoopWakeAndContextCancellation(t *testing.T) {
	st, clk := newTestStore(t)
	loader := newMemNZBLoader()
	loader.put("blob:run-1", []byte("run-1"))
	loader.put("blob:run-2", []byte("run-2"))
	t0 := clk.now()

	if _, err := st.UpsertValidatedRelease(ctxOrBg(), ValidatedRelease{
		CatalogKey: 801, ReleaseID: "rel-run-1", Indexer: "idx",
		QualityProfile: "1080p", NZBBlobKey: "blob:run-1",
		Status: ReleaseReady, CheckedAt: t0.Unix(), NextCheckAt: t0.Add(10 * 24 * time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertValidatedRelease(ctxOrBg(), ValidatedRelease{
		CatalogKey: 802, ReleaseID: "rel-run-2", Indexer: "idx",
		QualityProfile: "1080p", NZBBlobKey: "blob:run-2",
		Status: ReleaseReady, CheckedAt: t0.Unix(), NextCheckAt: t0.Add(10 * 24 * time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	startedSecond := make(chan struct{})
	var firstDone atomic.Bool
	firstDoneCh := make(chan struct{})

	validator := stubValidator{fn: func(ctx context.Context, data []byte) (Verdict, error) {
		if string(data) == "run-1" {
			if firstDone.CompareAndSwap(false, true) {
				close(firstDoneCh)
			}
			return Verdict{Status: StatusComplete}, nil
		}
		// Block on run-2 until context cancellation.
		close(startedSecond)
		<-ctx.Done()
		return Verdict{}, ctx.Err()
	}}

	sched, err := NewRecheckScheduler(RecheckDeps{
		Store:     st,
		Validator: validator,
		NZBLoader: loader,
	}, RecheckOptions{
		PollInterval:    time.Hour,
		PlaybackBackoff: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- sched.Run(runCtx)
	}()

	// Enqueue on-demand recheck for 801 -> Wake() runs it without waiting PollInterval.
	job1, _, err := sched.EnqueueRecheck(context.Background(), 801, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstDoneCh:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for Wake-triggered recheck")
	}

	// Wait until job1 is marked done in the store.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		it, err := st.GetQueueItem(context.Background(), job1.ID)
		if err == nil && it.State == QueueDone {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if it, err := st.GetQueueItem(context.Background(), job1.ID); err != nil || it.State != QueueDone {
		cancel()
		t.Fatalf("job1 not done: %+v err=%v", it, err)
	}

	// Enqueue job2, wait until it enters validator, then cancel runCtx.
	job2, _, err := sched.EnqueueRecheck(context.Background(), 802, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-startedSecond:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for job2 to start")
	}
	cancel()

	select {
	case runErr := <-runErrCh:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("Run returned %v, want context.Canceled", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not exit promptly after context cancellation")
	}

	// Cancelled in-flight job2 must be deferred back to queued with 0 attempts
	// and release 802 must remain untouched.
	gotJob2, err := st.GetQueueItem(context.Background(), job2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotJob2.State != QueueQueued || gotJob2.Attempts != 0 {
		t.Fatalf("cancelled job2 not deferred cleanly: %+v", gotJob2)
	}
	gotRel2, err := st.GetValidatedRelease(context.Background(), 802, 0, 0, "1080p")
	if err != nil || gotRel2.Status != ReleaseReady || gotRel2.CheckStage != 0 {
		t.Fatalf("cancelled release mutated: %+v err=%v", gotRel2, err)
	}
}

func TestNewRecheckSchedulerValidation(t *testing.T) {
	st, _ := newTestStore(t)
	loader := newMemNZBLoader()
	val := stubValidator{fn: func(context.Context, []byte) (Verdict, error) { return Verdict{Status: StatusComplete}, nil }}

	if _, err := NewRecheckScheduler(RecheckDeps{Validator: val, NZBLoader: loader}, RecheckOptions{}); err == nil {
		t.Fatal("expected error without Store")
	}
	if _, err := NewRecheckScheduler(RecheckDeps{Store: st, NZBLoader: loader}, RecheckOptions{}); err == nil {
		t.Fatal("expected error without Validator")
	}
	if _, err := NewRecheckScheduler(RecheckDeps{Store: st, Validator: val}, RecheckOptions{}); err == nil {
		t.Fatal("expected error without NZBLoader")
	}
	if _, err := NewRecheckScheduler(RecheckDeps{Store: st, Validator: val, NZBLoader: loader}, RecheckOptions{
		StageIntervals: []time.Duration{time.Hour, 0},
	}); err == nil {
		t.Fatal("expected error for non-positive StageIntervals entry")
	}
}

func ctxOrBg() context.Context { return context.Background() }
