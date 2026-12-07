package aiolib

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// Validation-queue telemetry. Spans: aiolib.job > aiolib.search (one per
// indexer) and aiolib.candidate > aiolib.validate.primary (in validator.go)
// > usenet.stat.pool (in the usenet package). There are no per-article spans
// or labels. Every entry point is gated on telemetry.Enabled, so with
// ETHER_OTEL unset a job pays a few boolean checks.

// Values of the stage label on the candidate duration histogram.
const (
	stageFetch    = "fetch"     // NZB download from the indexer
	stageSlotWait = "slot_wait" // waiting for a validation slot
	stageValidate = "validate"  // Usenet STAT validation
	stageProbe    = "probe"     // container head/tail probe
)

// Values of the outcome label on the candidate duration histogram.
const (
	candOK        = "ok"
	candBad       = "bad"
	candTransient = "transient"
	candCanceled  = "canceled"
	candBudget    = "budget"
	candNotFound  = "not_found"
)

var candidateBuckets = []float64{0.05, 0.25, 1, 2.5, 5, 10, 20, 40, 80, 160, 320}

type aiolibInstruments struct {
	jobs     metric.Int64Counter
	duration metric.Float64Histogram
}

var instr = telemetry.NewInstruments(func(m metric.Meter) *aiolibInstruments {
	i := &aiolibInstruments{}
	i.jobs, _ = m.Int64Counter("ether.aiolib.jobs",
		metric.WithDescription("Validation queue jobs finished by this worker, by outcome and cause."),
	)
	i.duration, _ = m.Float64Histogram("ether.aiolib.candidate.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of one stage of one candidate: NZB fetch, validation slot wait, validate, probe."),
		metric.WithExplicitBucketBoundaries(candidateBuckets...),
	)
	return i
})

// startJobSpan opens the aiolib.job span. Each job is its own trace, linked
// to whatever started the worker.
func startJobSpan(ctx context.Context, job QueueItem) (context.Context, trace.Span) {
	if !telemetry.Enabled() {
		return ctx, trace.SpanFromContext(context.Background())
	}
	return telemetry.Start(ctx, telemetry.Background, "aiolib.job",
		attribute.Int64("aiolib.job_id", job.ID),
		attribute.Int64("aiolib.catalog_key", job.CatalogKey),
		attribute.String("aiolib.job_reason", jobReasonLabel(job.Reason)),
	)
}

// finishJobSpan records the job's result on span, ends it and counts the job.
func finishJobSpan(span trace.Span, res JobResult, err error) {
	if !telemetry.Enabled() {
		return
	}
	outcome := string(res.Outcome)
	if outcome == "" {
		outcome = "canceled"
		if err != nil && !isCancel(err) {
			outcome = "error"
		}
	}
	reason := jobCauseLabel(outcome, res.Reason)
	span.SetAttributes(
		attribute.String("aiolib.outcome", outcome),
		attribute.String("aiolib.reason", reason),
		attribute.Int("aiolib.candidates_tried", res.CandidatesTried),
		attribute.Int("aiolib.candidates_skipped_blocked", res.CandidatesSkippedBlocked),
	)
	if outcome == string(OutcomeFailed) || outcome == "error" {
		span.SetStatus(codes.Error, reason)
	}
	span.End()
	instr.Get().jobs.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("outcome", outcome),
		attribute.String("reason", reason),
	))
}

func isCancel(err error) bool {
	return err == context.Canceled || err == context.DeadlineExceeded
}

// jobReasonLabel bounds a queue reason to its known values.
func jobReasonLabel(r string) string {
	switch r {
	case ReasonManual, ReasonDecayReplace, ReasonAired, ReasonInitial, ReasonRecheck:
		return r
	}
	return "other"
}

// jobCauseLabel maps a job's outcome reason text, which can carry free-form
// error detail, to a small fixed set.
func jobCauseLabel(outcome, reason string) string {
	if outcome == string(OutcomeValidated) {
		return "validated"
	}
	r := strings.ToLower(reason)
	switch {
	case r == "":
		return "none"
	case strings.Contains(r, "no indexers configured"):
		return "no_indexers"
	case strings.Contains(r, "host busy") || strings.Contains(r, "host limit"):
		return "host_busy"
	case strings.Contains(r, "budget"):
		return "budget"
	case strings.Contains(r, "no releases found"):
		return "no_releases"
	case strings.Contains(r, "no eligible candidates"):
		return "no_candidates"
	case strings.Contains(r, "blocklisted"):
		return "all_blocklisted"
	case strings.Contains(r, "candidates exhausted"):
		return "candidates_exhausted"
	case strings.Contains(r, "timed out") || strings.Contains(r, "deadline"):
		return "timeout"
	case strings.Contains(r, "indexer search failed"):
		return "search_failed"
	case strings.Contains(r, "rank candidates"):
		return "rank_failed"
	case strings.Contains(r, "store nzb") || strings.Contains(r, "upsert validated") || strings.Contains(r, "blocklist lookup"):
		return "store_error"
	}
	return "other"
}

// startSearchSpan opens aiolib.search for one indexer.
func startSearchSpan(ctx context.Context, indexer string) (context.Context, trace.Span) {
	if !telemetry.Enabled() {
		return ctx, trace.SpanFromContext(context.Background())
	}
	return telemetry.Start(ctx, telemetry.Interactive, "aiolib.search",
		attribute.String("aiolib.indexer", indexer),
	)
}

// finishSearchSpan ends the aiolib.search span with the outcome of out.
func finishSearchSpan(span trace.Span, out indexerSearchOutcome) {
	if !telemetry.Enabled() {
		return
	}
	state := "ok"
	switch {
	case out.reserveErr != nil:
		state = "reserve_error"
	case out.budgetSource != "":
		state = "budget"
	case out.err != nil:
		state = "error"
		span.SetStatus(codes.Error, "search failed")
	}
	span.SetAttributes(
		attribute.String("aiolib.search_outcome", state),
		attribute.Int("aiolib.results", len(out.releases)),
	)
	span.End()
}

// candidateSpan is the aiolib.candidate span. Nil when telemetry is off; its
// methods accept a nil receiver.
type candidateSpan struct {
	span trace.Span
}

func startCandidateSpan(ctx context.Context, indexer string, rank int) (context.Context, *candidateSpan) {
	if !telemetry.Enabled() {
		return ctx, nil
	}
	ctx, span := telemetry.Start(ctx, telemetry.Interactive, "aiolib.candidate",
		attribute.String("aiolib.indexer", indexer),
		attribute.Int("aiolib.rank", rank),
	)
	return ctx, &candidateSpan{span: span}
}

// end records the candidate's outcome ("passed" or a candidate outcome) and
// ends the span.
func (c *candidateSpan) end(outcome string) {
	if c == nil {
		return
	}
	c.span.SetAttributes(attribute.String("aiolib.candidate_outcome", outcome))
	c.span.End()
}

// recordCandidateStage records one stage's duration and outcome.
func recordCandidateStage(stage, outcome string, d time.Duration) {
	if !telemetry.Enabled() {
		return
	}
	instr.Get().duration.Record(context.Background(), d.Seconds(), metric.WithAttributes(
		attribute.String("stage", stage),
		attribute.String("outcome", outcome),
	))
}

func fetchOutcomeLabel(o fetchOutcome) string {
	switch o {
	case fetchOK:
		return candOK
	case fetchBudgetExhausted:
		return candBudget
	case fetchNotFound:
		return candNotFound
	case fetchCanceled:
		return candCanceled
	}
	return candTransient
}

func candidateOutcomeLabel(o candidateOutcome) string {
	switch o {
	case candidatePassed:
		return candOK
	case candidateBad:
		return candBad
	case candidateCanceled:
		return candCanceled
	}
	return candTransient
}

// validateOutcomeLabel classifies a Validate call the way validateCandidate
// treats it: canceled, timeout (counted as transient), bad or ok.
func validateOutcomeLabel(ctx, candCtx context.Context, v Verdict, err error) string {
	switch {
	case ctx.Err() != nil:
		return candCanceled
	case candCtx.Err() != nil:
		return "timeout"
	case err != nil && errors.Is(err, nzb.ErrInvalid):
		return candBad
	case err != nil:
		return candTransient
	case !v.Playable():
		return candBad
	}
	return candOK
}

// probeOutcomeLabel classifies a Probe call.
func probeOutcomeLabel(ctx, candCtx context.Context, err error) string {
	switch {
	case ctx.Err() != nil:
		return candCanceled
	case candCtx.Err() != nil:
		return "timeout"
	case err == nil:
		return candOK
	case errors.Is(err, ErrProbeRejected) || IsProbeRejection(err):
		return candBad
	}
	return candTransient
}

// queueStates are the validation_queue states reported on the depth gauge.
// Listing them keeps a drained state at zero instead of absent.
var queueStates = []string{QueueQueued, QueueRunning, QueueFailed, QueueDone}

// registerGauges registers the queue depth and stage in-flight gauges against
// the global meter provider and returns the func that unregisters them. It
// does nothing, and returns a no-op, with telemetry off.
func (w *QueueWorker) registerGauges() (unregister func()) {
	if !telemetry.Enabled() {
		return func() {}
	}
	m := telemetry.Meter("ether")
	depth, err1 := m.Int64ObservableGauge("ether.aiolib.queue.depth",
		metric.WithDescription("validation_queue rows by state."),
	)
	inflight, err2 := m.Int64ObservableGauge("ether.aiolib.stage.inflight",
		metric.WithDescription("Jobs in each pipeline stage: searching, awaiting_validation, validating."),
	)
	if err1 != nil || err2 != nil {
		return func() {}
	}
	reg, err := m.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		st := w.StageStats()
		o.ObserveInt64(inflight, int64(st.Searching), metric.WithAttributes(attribute.String("stage", "searching")))
		o.ObserveInt64(inflight, int64(st.AwaitingValidation), metric.WithAttributes(attribute.String("stage", "awaiting_validation")))
		o.ObserveInt64(inflight, int64(st.Validating), metric.WithAttributes(attribute.String("stage", "validating")))
		qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		counts, err := w.store.QueueStateCounts(qctx)
		if err != nil {
			return nil // skip the depth series this cycle; never fail the collection
		}
		for _, s := range queueStates {
			o.ObserveInt64(depth, int64(counts[s]), metric.WithAttributes(attribute.String("state", s)))
		}
		return nil
	}, depth, inflight)
	if err != nil {
		return func() {}
	}
	return func() { _ = reg.Unregister() }
}

// validatePrimarySpan is the aiolib.validate.primary span: the STAT pass over
// the sampled payload articles. Nil when telemetry is off; its methods accept
// a nil receiver.
type validatePrimarySpan struct {
	span trace.Span
}

func startValidatePrimarySpan(ctx context.Context, ids int) (context.Context, *validatePrimarySpan) {
	if !telemetry.Enabled() {
		return ctx, nil
	}
	ctx, span := telemetry.Start(ctx, telemetry.Interactive, "aiolib.validate.primary",
		attribute.Int("aiolib.ids", ids),
	)
	return ctx, &validatePrimarySpan{span: span}
}

// end records how many articles were answered and missing, and why the pass
// stopped early, if it did.
func (s *validatePrimarySpan) end(answered int, present map[string]bool, earlyStop string, err error) {
	if s == nil {
		return
	}
	missing := 0
	for _, ok := range present {
		if !ok {
			missing++
		}
	}
	s.span.SetAttributes(
		attribute.Int("aiolib.answered", answered),
		attribute.Int("aiolib.missing", missing),
		attribute.String("aiolib.early_stop_reason", earlyStop),
	)
	if err != nil {
		s.span.SetStatus(codes.Error, "stat failed")
	}
	s.span.End()
}
