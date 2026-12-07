package aiolib

import (
	"context"
	"errors"
	"math"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/par2"
)

const (
	// DefaultStatBatchSize is the number of articles pipelined per STAT batch.
	DefaultStatBatchSize = 512

	// DefaultMaxSampleArticles is the recommended payload segment sample cap
	// for background library validation. Releases with more payload segments
	// than this cap are verified via a deterministic boundary + strided sample
	// (one batch of 64) instead of STATing tens of thousands of segments.
	DefaultMaxSampleArticles = 64

	// defaultMaxPar2IndexBytes caps bytes read for PAR2 index metadata.
	defaultMaxPar2IndexBytes = 8 << 20

	// defaultMaxPar2SliceSize caps the slice size accepted from a PAR2 Main packet.
	defaultMaxPar2SliceSize = 16 << 20

	// defaultMaxPar2ScanBytes caps total PAR2 volume bytes scanned for recovery
	// packets during one validation.
	defaultMaxPar2ScanBytes = 32 << 20

	// yencHeaderOverhead approximates per-segment =ybegin/=ypart/=yend overhead
	// when estimating decoded segment offsets from NZB-listed encoded sizes.
	yencHeaderOverhead = 120
)

// ValidationStatus classifies the outcome of a full-NZB release validation.
type ValidationStatus string

const (
	StatusComplete     ValidationStatus = "complete"
	StatusRepairable   ValidationStatus = "repairable"
	StatusUnrepairable ValidationStatus = "unrepairable"
)

// Verdict is the structured result of a full-NZB STAT and PAR2 check.
type Verdict struct {
	Status          ValidationStatus
	TotalArticles   int           // total article slots across the NZB
	CheckedArticles int           // unique articles checked via STAT
	MissingArticles int           // missing non-PAR2 payload articles
	MissingBlocks   int           // PAR2 input slices damaged by missing articles
	RecoveryBlocks  int           // unique verified PAR2 recovery blocks available
	CheckedDuration time.Duration // wall-clock duration of validation
	Reason          string        // short diagnostic detail when unrepairable
	Err             error         // non-nil on parse, transport/provider, or context error
}

// Playable reports whether the release passed validation (complete or
// repairable via PAR2).
func (v Verdict) Playable() bool {
	return v.Err == nil && (v.Status == StatusComplete || v.Status == StatusRepairable)
}

// ArticleFetcher is the NNTP surface Validator uses. *usenet.Fetcher satisfies
// both ArticleFetcher and BatchStatter directly.
type ArticleFetcher interface {
	Body(ctx context.Context, messageID string, groups []string, prio core.Priority) ([]byte, error)
	Stat(ctx context.Context, messageID string) (bool, error)
}

// BatchStatter is the pipelined STAT extension implemented by *usenet.Fetcher.
// When fetcher implements BatchStatter, Validator pipelines STAT in batches of
// ValidatorOptions.BatchSize instead of issuing single-article Stat calls.
type BatchStatter interface {
	StatMany(ctx context.Context, messageIDs []string) (map[string]bool, error)
}

// StreamStatter is the streaming STAT extension implemented by
// *usenet.Fetcher. StatStream reports each article to fn as its fate is
// decided and cancels all outstanding work as soon as fn returns false, so a
// caller can stop once a release is provably dead instead of waiting for
// every STAT. fn is called from one goroutine at a time.
type StreamStatter interface {
	StatStream(ctx context.Context, messageIDs []string, fn func(id string, present bool) bool) error
}

// ConnectionCapacityProvider reports the total available NNTP connections
// across configured Usenet servers. *usenet.Fetcher satisfies this directly.
type ConnectionCapacityProvider interface {
	MaxConnections() int
}

// PrefetchCapacityProvider reports the effective NNTP connection budget
// available for background validation/prefetch on the primary provider tier.
// *usenet.Fetcher satisfies this directly.
type PrefetchCapacityProvider interface {
	PrefetchConnections() int
}

// ValidationCapacityProvider reports the NNTP connection budget background
// validation can keep busy across every primary tier, read at the idle
// prefetch ceiling rather than the momentary playback pare-back (the Usenet
// semaphores enforce that per request). *usenet.Fetcher satisfies this.
type ValidationCapacityProvider interface {
	ValidationConnections() int
}

// ValidatorOptions configures a Validator. Zero fields take defaults.
type ValidatorOptions struct {
	// BatchSize is how many message-IDs are pipelined per STAT batch.
	// Defaults to DefaultStatBatchSize (512), or 64 * PrefetchConnections()
	// when larger so all available prefetch connections stream full 64-deep
	// STAT bursts.
	BatchSize int
	// MaxPar2IndexBytes caps bytes fetched for a PAR2 index file (default 8 MiB).
	MaxPar2IndexBytes int64
	// MaxPar2SliceSize caps the slice size accepted from a PAR2 Main packet (default 16 MiB).
	MaxPar2SliceSize int64
	// MaxPar2ScanBytes caps total PAR2 recovery volume bytes downloaded while
	// counting verified recovery blocks (default 32 MiB).
	MaxPar2ScanBytes int64
	// MaxSampleArticles caps the number of payload segments checked via STAT
	// per validation when > 0. Releases with more payload segments than this
	// cap are verified with a deterministic sample covering file boundaries
	// (head/tail) plus evenly strided interior segments. Zero checks all
	// payload segments.
	MaxSampleArticles int
	// Now overrides the clock used for CheckedDuration. Nil uses time.Now.
	Now func() time.Time
}

// Validator performs full-NZB pipelined STAT and PAR2 repairability checks
// completely off the playback path (background/prefetch priority).
type Validator struct {
	fetcher       ArticleFetcher
	opts          ValidatorOptions
	autoBatchSize bool
}

// MaxSampleArticles reports the configured payload sampling cap (0 = no cap).
func (v *Validator) MaxSampleArticles() int { return v.opts.MaxSampleArticles }

// NewValidator returns a Validator backed by fetcher.
func NewValidator(fetcher ArticleFetcher, opts ValidatorOptions) (*Validator, error) {
	if fetcher == nil {
		return nil, errors.New("aiolib: article fetcher required")
	}
	autoBatchSize := opts.BatchSize <= 0
	if autoBatchSize {
		opts.BatchSize = DefaultStatBatchSize
	}
	if opts.MaxPar2IndexBytes <= 0 {
		opts.MaxPar2IndexBytes = defaultMaxPar2IndexBytes
	}
	if opts.MaxPar2SliceSize <= 0 {
		opts.MaxPar2SliceSize = defaultMaxPar2SliceSize
	}
	if opts.MaxPar2ScanBytes <= 0 {
		opts.MaxPar2ScanBytes = defaultMaxPar2ScanBytes
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Validator{fetcher: fetcher, opts: opts, autoBatchSize: autoBatchSize}, nil
}

// MaxConnections returns the underlying fetcher's configured NNTP connection
// capacity when it implements ConnectionCapacityProvider, or 0 otherwise.
func (v *Validator) MaxConnections() int {
	if cp, ok := v.fetcher.(ConnectionCapacityProvider); ok {
		return cp.MaxConnections()
	}
	return 0
}

// PrefetchConnections returns the underlying fetcher's primary-tier prefetch
// connection budget when it implements PrefetchCapacityProvider, or 0 otherwise.
func (v *Validator) PrefetchConnections() int {
	if pp, ok := v.fetcher.(PrefetchCapacityProvider); ok {
		return pp.PrefetchConnections()
	}
	return 0
}

// ValidationConnections returns the underlying fetcher's cross-tier
// validation budget when it implements ValidationCapacityProvider, or 0.
func (v *Validator) ValidationConnections() int {
	if vp, ok := v.fetcher.(ValidationCapacityProvider); ok {
		return vp.ValidationConnections()
	}
	return 0
}

func (v *Validator) hasValidationCapacity() bool {
	_, ok := v.fetcher.(ValidationCapacityProvider)
	return ok
}

func (v *Validator) hasPrefetchCapacity() bool {
	_, ok := v.fetcher.(PrefetchCapacityProvider)
	return ok
}

// Validate parses nzbData via internal/nzb and runs full-article STAT plus
// PAR2 repairability evaluation when articles are missing.
func (v *Validator) Validate(ctx context.Context, nzbData []byte) (Verdict, error) {
	started := v.opts.Now()
	if err := ctx.Err(); err != nil {
		return v.finish(started, Verdict{Err: err})
	}
	doc, err := nzb.Parse(nzbData)
	if err != nil {
		return v.finish(started, Verdict{Err: err})
	}
	return v.validateNZB(ctx, doc, started)
}

// ValidateNZB validates an already-parsed NZB document.
func (v *Validator) ValidateNZB(ctx context.Context, doc *nzb.NZB) (Verdict, error) {
	return v.validateNZB(ctx, doc, v.opts.Now())
}

func (v *Validator) finish(started time.Time, verdict Verdict) (Verdict, error) {
	if d := v.opts.Now().Sub(started); d > 0 {
		verdict.CheckedDuration = d
	}
	return verdict, verdict.Err
}

func (v *Validator) validateNZB(ctx context.Context, doc *nzb.NZB, started time.Time) (Verdict, error) {
	if err := ctx.Err(); err != nil {
		return v.finish(started, Verdict{Err: err})
	}
	if doc == nil || len(doc.Files) == 0 {
		return v.finish(started, Verdict{Err: nzb.ErrInvalid})
	}
	// Demote all NNTP work to background/prefetch priority so validation never
	// competes with live playback connections, and attach a per-validation
	// ProviderMissHint if the caller did not supply one.
	if !core.IsBackgroundCheck(ctx) {
		ctx = core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
	}
	if core.ProviderMissHintFrom(ctx) == nil {
		ctx = core.WithProviderMissHint(ctx, &core.ProviderMissHint{})
	}

	var (
		totalArticles int
		payloadFiles  []*nzb.File
		par2Files     []*nzb.File
	)
	for _, f := range doc.Files {
		totalArticles += f.SegmentCount()
		if f.Info.Kind == nzb.KindPar2 {
			par2Files = append(par2Files, f)
		} else {
			payloadFiles = append(payloadFiles, f)
		}
	}
	if len(payloadFiles) == 0 {
		return v.finish(started, Verdict{
			Status:        StatusUnrepairable,
			TotalArticles: totalArticles,
			Reason:        "no payload files",
		})
	}

	selectedByFile, primaryIDs, seenID := selectPayloadSegments(payloadFiles, v.opts.MaxSampleArticles)

	var present map[string]bool
	var checked int
	var err error
	statCtx, pspan := startValidatePrimarySpan(ctx, len(primaryIDs))
	if streamer, ok := v.fetcher.(StreamStatter); ok {
		var stop *earlyStop
		present, checked, stop, err = v.statPrimaryStream(statCtx, streamer, payloadFiles, par2Files, selectedByFile, primaryIDs)
		stopReason := ""
		if stop != nil {
			stopReason = stop.reason
		}
		pspan.end(checked, present, stopReason, err)
		if err == nil && stop != nil {
			return v.finish(started, Verdict{
				Status:          StatusUnrepairable,
				TotalArticles:   totalArticles,
				CheckedArticles: checked,
				MissingArticles: stop.missingSegs,
				Reason:          stop.reason,
			})
		}
	} else {
		present, checked, err = v.statBatches(statCtx, primaryIDs)
		pspan.end(checked, present, "", err)
	}
	if err != nil {
		return v.finish(started, Verdict{
			TotalArticles:   totalArticles,
			CheckedArticles: checked,
			Err:             err,
		})
	}

	// If any checked payload segment's primary article is missing, pipeline-STAT
	// its repost alternates before declaring the segment missing.
	var altIDs []string
	for _, f := range payloadFiles {
		for _, seg := range selectedByFile[f] {
			if present[seg.MessageID] || len(seg.Alternates) == 0 {
				continue
			}
			for _, alt := range seg.Alternates {
				if _, ok := seenID[alt]; !ok {
					seenID[alt] = struct{}{}
					altIDs = append(altIDs, alt)
				}
			}
		}
	}
	if len(altIDs) > 0 {
		altPresent, altChecked, altErr := v.statBatches(ctx, altIDs)
		checked += altChecked
		if altErr != nil {
			return v.finish(started, Verdict{
				TotalArticles:   totalArticles,
				CheckedArticles: checked,
				Err:             altErr,
			})
		}
		for id, ok := range altPresent {
			present[id] = ok
		}
	}

	missingByFile := make(map[*nzb.File][]int)
	missingArticles := 0
	for _, f := range payloadFiles {
		var missing []int
		if xmlMiss := f.Missing(); len(xmlMiss) > 0 {
			missing = append(missing, xmlMiss...)
		}
		for _, seg := range selectedByFile[f] {
			if !segmentPresent(seg, present) {
				missing = append(missing, seg.Number)
			}
		}
		if len(missing) > 0 {
			sort.Ints(missing)
			missingByFile[f] = missing
			missingArticles += len(missing)
		}
	}

	if missingArticles == 0 {
		return v.finish(started, Verdict{
			Status:          StatusComplete,
			TotalArticles:   totalArticles,
			CheckedArticles: checked,
		})
	}

	// Skip the PAR2 STATs when the damage already exceeds what any PAR2 set in
	// this NZB could repair.
	if len(par2Files) > 0 && par2CannotRepair(payloadFiles, par2Files, selectedByFile, missingByFile) {
		return v.finish(started, Verdict{
			Status:          StatusUnrepairable,
			TotalArticles:   totalArticles,
			CheckedArticles: checked,
			MissingArticles: missingArticles,
			Reason:          par2FastFailReason,
		})
	}

	// Only STAT PAR2 files when payload articles are actually missing.
	if len(par2Files) > 0 {
		var par2IDs []string
		for _, f := range par2Files {
			for _, seg := range f.Segments {
				if _, ok := seenID[seg.MessageID]; !ok {
					seenID[seg.MessageID] = struct{}{}
					par2IDs = append(par2IDs, seg.MessageID)
				}
			}
		}
		if len(par2IDs) > 0 {
			par2Present, par2Checked, par2Err := v.statBatches(ctx, par2IDs)
			checked += par2Checked
			if par2Err != nil {
				return v.finish(started, Verdict{
					TotalArticles:   totalArticles,
					CheckedArticles: checked,
					Err:             par2Err,
				})
			}
			for id, ok := range par2Present {
				present[id] = ok
			}
		}
		var par2AltIDs []string
		for _, f := range par2Files {
			for _, seg := range f.Segments {
				if present[seg.MessageID] || len(seg.Alternates) == 0 {
					continue
				}
				for _, alt := range seg.Alternates {
					if _, ok := seenID[alt]; !ok {
						seenID[alt] = struct{}{}
						par2AltIDs = append(par2AltIDs, alt)
					}
				}
			}
		}
		if len(par2AltIDs) > 0 {
			altPresent, altChecked, altErr := v.statBatches(ctx, par2AltIDs)
			checked += altChecked
			if altErr != nil {
				return v.finish(started, Verdict{
					TotalArticles:   totalArticles,
					CheckedArticles: checked,
					Err:             altErr,
				})
			}
			for id, ok := range altPresent {
				present[id] = ok
			}
		}
	}

	verdict := Verdict{
		TotalArticles:   totalArticles,
		CheckedArticles: checked,
		MissingArticles: missingArticles,
	}
	v.evaluatePAR2(ctx, doc, present, missingByFile, &verdict)
	return v.finish(started, verdict)
}

// par2CannotRepair reports whether the missing payload clearly exceeds the
// total size of the NZB's PAR2 files, so no recovery could cover it. Recovery
// data can never exceed the PAR2 bytes, so the confirmed check is exact. When
// only a sample of payload segments was checked, the missing share of the
// sample is extrapolated, and only a majority-missing sample whose estimate
// exceeds twice the PAR2 bytes counts, so boundary-only damage is never
// misjudged.
func par2CannotRepair(payloadFiles, par2Files []*nzb.File, selectedByFile map[*nzb.File][]nzb.Segment, missingByFile map[*nzb.File][]int) bool {
	var par2Bytes int64
	for _, f := range par2Files {
		for _, seg := range f.Segments {
			par2Bytes += seg.Bytes
		}
	}
	if par2Bytes <= 0 {
		return false
	}
	var totalBytes, checkedBytes, missingBytes int64
	var totalSegs, checkedSegs, missingSegs int
	for _, f := range payloadFiles {
		bytesByNum := make(map[int]int64, len(f.Segments))
		for _, seg := range f.Segments {
			totalBytes += seg.Bytes
			bytesByNum[seg.Number] = seg.Bytes
		}
		totalSegs += len(f.Segments)
		for _, seg := range selectedByFile[f] {
			checkedBytes += seg.Bytes
		}
		checkedSegs += len(selectedByFile[f])
		for _, n := range missingByFile[f] {
			missingBytes += bytesByNum[n]
			missingSegs++
		}
	}
	if missingBytes > par2Bytes {
		return true
	}
	if checkedSegs >= totalSegs || checkedBytes <= 0 || missingSegs*2 <= checkedSegs {
		return false
	}
	estimated := float64(missingBytes) / float64(checkedBytes) * float64(totalBytes)
	return estimated > 2*float64(par2Bytes)
}

type payloadSegRef struct {
	file *nzb.File
	seg  nzb.Segment
}

// selectPayloadSegments chooses which payload segments to STAT. When maxSample
// <= 0 or the total payload segment count is within maxSample, every payload
// segment is selected. Otherwise it deterministically picks file boundary
// segments (head/tail) and fills the remaining budget with evenly strided
// interior segments across all payload files.
func selectPayloadSegments(payloadFiles []*nzb.File, maxSample int) (map[*nzb.File][]nzb.Segment, []string, map[string]struct{}) {
	totalSegs := 0
	for _, f := range payloadFiles {
		totalSegs += len(f.Segments)
	}
	selected := make(map[*nzb.File][]nzb.Segment, len(payloadFiles))
	seenID := make(map[string]struct{})
	if maxSample <= 0 || totalSegs <= maxSample {
		primaryIDs := make([]string, 0, totalSegs)
		for _, f := range payloadFiles {
			selected[f] = f.Segments
			for _, seg := range f.Segments {
				if _, ok := seenID[seg.MessageID]; !ok {
					seenID[seg.MessageID] = struct{}{}
					primaryIDs = append(primaryIDs, seg.MessageID)
				}
			}
		}
		return selected, primaryIDs, seenID
	}

	flat := make([]payloadSegRef, 0, totalSegs)
	fileRanges := make([][2]int, 0, len(payloadFiles))
	for _, f := range payloadFiles {
		start := len(flat)
		for _, seg := range f.Segments {
			flat = append(flat, payloadSegRef{file: f, seg: seg})
		}
		if len(flat) > start {
			fileRanges = append(fileRanges, [2]int{start, len(flat) - 1})
		}
	}

	picked := make([]bool, len(flat))
	pickedCount := 0
	pick := func(idx int) {
		if idx >= 0 && idx < len(flat) && !picked[idx] && pickedCount < maxSample {
			picked[idx] = true
			pickedCount++
		}
	}

	// 1. Always cover release head and tail.
	if len(flat) > 0 {
		pick(0)
		pick(len(flat) - 1)
	}

	// 2. Cover per-file boundaries (head + tail when budget allows, else head).
	switch {
	case 2*len(fileRanges) <= maxSample:
		for _, r := range fileRanges {
			pick(r[0])
			pick(r[1])
		}
	case len(fileRanges) <= maxSample:
		for _, r := range fileRanges {
			pick(r[0])
		}
	default:
		// More files than sample budget: stride evenly across files.
		for i := 0; i < maxSample && pickedCount < maxSample; i++ {
			fi := i * (len(fileRanges) - 1) / max(1, maxSample-1)
			pick(fileRanges[fi][0])
		}
	}

	// 3. Fill remaining budget with evenly strided interior segments.
	if rem := maxSample - pickedCount; rem > 0 {
		step := float64(len(flat)-1) / float64(rem+1)
		for i := 1; i <= rem && pickedCount < maxSample; i++ {
			target := int(math.Round(float64(i) * step))
			if target < 0 {
				target = 0
			} else if target >= len(flat) {
				target = len(flat) - 1
			}
			if !picked[target] {
				pick(target)
				continue
			}
			// Find nearest unpicked index if target collided with a boundary.
			for d := 1; d < len(flat); d++ {
				if target+d < len(flat) && !picked[target+d] {
					pick(target + d)
					break
				}
				if target-d >= 0 && !picked[target-d] {
					pick(target - d)
					break
				}
			}
		}
	}

	primaryIDs := make([]string, 0, pickedCount)
	for i, ok := range picked {
		if !ok {
			continue
		}
		ref := flat[i]
		selected[ref.file] = append(selected[ref.file], ref.seg)
		if _, seen := seenID[ref.seg.MessageID]; !seen {
			seenID[ref.seg.MessageID] = struct{}{}
			primaryIDs = append(primaryIDs, ref.seg.MessageID)
		}
	}
	return selected, primaryIDs, seenID
}

func (v *Validator) effectiveBatchSize() int {
	if v.autoBatchSize {
		if conns := v.PrefetchConnections(); conns > 0 {
			return max(DefaultStatBatchSize, 64*conns)
		}
	}
	return v.opts.BatchSize
}

func (v *Validator) statBatches(ctx context.Context, ids []string) (map[string]bool, int, error) {
	results := make(map[string]bool, len(ids))
	checked := 0
	if len(ids) == 0 {
		return results, 0, nil
	}
	statter, hasBatch := v.fetcher.(BatchStatter)
	for start := 0; start < len(ids); {
		if err := ctx.Err(); err != nil {
			return results, checked, err
		}
		batchSize := max(1, v.effectiveBatchSize())
		end := min(start+batchSize, len(ids))
		batch := ids[start:end]
		start = end
		if hasBatch {
			res, err := statter.StatMany(ctx, batch)
			if err != nil {
				return results, checked, err
			}
			for _, id := range batch {
				results[id] = res[id]
				checked++
			}
			continue
		}
		for _, id := range batch {
			if err := ctx.Err(); err != nil {
				return results, checked, err
			}
			ok, err := v.fetcher.Stat(ctx, id)
			if err != nil {
				return results, checked, err
			}
			results[id] = ok
			checked++
		}
	}
	return results, checked, nil
}

// earlyStop describes a release proven unrepairable before every sampled
// payload STAT finished.
type earlyStop struct {
	reason      string
	missingSegs int
}

const (
	par2FastFailReason = "missing payload exceeds par2 recovery capacity"
	// minEarlyStopSample is how many sampled primary articles must be
	// answered before the extrapolated fast-fail may fire.
	minEarlyStopSample = 32
	// statProbeSize is the first-stage STAT batch. It is sent through every
	// pool on its own so a dead release is rejected after about this many
	// STATs instead of after the whole sample.
	statProbeSize = minEarlyStopSample
)

// splitStatProbe picks a strided probe of about n ids spread evenly across
// ids (which are in release order, so the probe covers every payload file)
// and returns it with the remaining ids in their original order.
func splitStatProbe(ids []string, n int) (probe, rest []string) {
	if n < minEarlyStopSample {
		n = minEarlyStopSample
	}
	if len(ids) <= n {
		return ids, nil
	}
	picked := make([]bool, len(ids))
	probe = make([]string, 0, n)
	for i := 0; i < n; i++ {
		idx := i * len(ids) / n
		picked[idx] = true
		probe = append(probe, ids[idx])
	}
	rest = make([]string, 0, len(ids)-n)
	for i, id := range ids {
		if !picked[i] {
			rest = append(rest, id)
		}
	}
	return probe, rest
}

// statPrimaryStream STATs the primary payload articles through StatStream and
// stops as soon as the release is provably unrepairable: there is no PAR2 at
// all, the confirmed-missing bytes exceed the PAR2 bytes, or a sufficiently
// large sample is overwhelmingly missing. Only articles without repost
// alternates count as missing, since an alternate may still exist.
func (v *Validator) statPrimaryStream(ctx context.Context, st StreamStatter, payloadFiles, par2Files []*nzb.File, selectedByFile map[*nzb.File][]nzb.Segment, ids []string) (map[string]bool, int, *earlyStop, error) {
	results := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return results, 0, nil, nil
	}
	type idInfo struct {
		bytes int64
		noAlt bool
	}
	info := make(map[string]idInfo, len(ids))
	for _, f := range payloadFiles {
		for _, seg := range selectedByFile[f] {
			cur, ok := info[seg.MessageID]
			if !ok {
				info[seg.MessageID] = idInfo{bytes: seg.Bytes, noAlt: len(seg.Alternates) == 0}
				continue
			}
			cur.noAlt = cur.noAlt && len(seg.Alternates) == 0
			info[seg.MessageID] = cur
		}
	}
	var par2Bytes, totalPayloadBytes int64
	for _, f := range par2Files {
		for _, seg := range f.Segments {
			par2Bytes += seg.Bytes
		}
	}
	totalPayloadSegs := 0
	for _, f := range payloadFiles {
		totalPayloadSegs += len(f.Segments)
		for _, seg := range f.Segments {
			totalPayloadBytes += seg.Bytes
		}
	}
	sampled := len(ids) < totalPayloadSegs

	var (
		answered, found, missingNoAltSegs int
		answeredBytes, missingNoAltBytes  int64
		stop                              *earlyStop
	)
	fn := func(id string, ok bool) bool {
		results[id] = ok
		in := info[id]
		answered++
		answeredBytes += in.bytes
		if ok {
			found++
		}
		if ok || !in.noAlt {
			return true
		}
		missingNoAltSegs++
		missingNoAltBytes += in.bytes
		reason := ""
		switch {
		case len(par2Files) == 0:
			reason = "no par2 files"
		case par2Bytes > 0 && missingNoAltBytes > par2Bytes:
			reason = par2FastFailReason
		case sampled && par2Bytes > 0 && answered >= minEarlyStopSample &&
			missingNoAltSegs*4 >= answered*3 && answeredBytes > 0 &&
			float64(missingNoAltBytes)/float64(answeredBytes)*float64(totalPayloadBytes) > 2*float64(par2Bytes):
			reason = par2FastFailReason
		}
		if reason == "" {
			return true
		}
		stop = &earlyStop{reason: reason, missingSegs: missingNoAltSegs}
		return false
	}

	// Stage 1: a small strided probe through all pools. A dead release trips
	// the early stop here. Stage 2 STATs the rest in batches.
	probe, rest := splitStatProbe(ids, statProbeSize)
	stages := [][]string{probe}
	if len(rest) > 0 {
		stages = append(stages, rest)
	}
	for si, stage := range stages {
		for start := 0; start < len(stage); {
			if err := ctx.Err(); err != nil {
				return results, answered, nil, err
			}
			end := len(stage)
			if si > 0 {
				end = min(start+max(1, v.effectiveBatchSize()), len(stage))
			}
			batch := stage[start:end]
			start = end
			if err := st.StatStream(ctx, batch, fn); err != nil {
				if stop == nil && ctx.Err() == nil && found == 0 && missingNoAltSegs >= minEarlyStopSample &&
					missingNoAltSegs == answered && par2Bytes > 0 {
					// Every provider that answered says missing and the rest
					// only timed out: reject instead of retrying forever.
					return results, answered, &earlyStop{reason: par2FastFailReason, missingSegs: missingNoAltSegs}, nil
				}
				return results, answered, nil, err
			}
			if stop != nil {
				return results, answered, stop, nil
			}
		}
	}
	return results, answered, nil, nil
}

func segmentPresent(seg nzb.Segment, present map[string]bool) bool {
	if present[seg.MessageID] {
		return true
	}
	for _, alt := range seg.Alternates {
		if present[alt] {
			return true
		}
	}
	return false
}

func presentSegmentID(seg nzb.Segment, present map[string]bool) (string, bool) {
	if present[seg.MessageID] {
		return seg.MessageID, true
	}
	for _, alt := range seg.Alternates {
		if present[alt] {
			return alt, true
		}
	}
	return "", false
}

func (v *Validator) evaluatePAR2(ctx context.Context, doc *nzb.NZB, present map[string]bool, missingByFile map[*nzb.File][]int, verdict *Verdict) {
	var par2Files []*nzb.File
	for _, f := range doc.Files {
		if f.Info.Kind == nzb.KindPar2 {
			par2Files = append(par2Files, f)
		}
	}
	if len(par2Files) == 0 {
		verdict.Status = StatusUnrepairable
		verdict.Reason = "no par2 files"
		return
	}

	set, err := v.loadPar2Set(ctx, doc, par2Files, present)
	if err != nil {
		verdict.Err = err
		return
	}
	if set == nil {
		verdict.Status = StatusUnrepairable
		verdict.Reason = "par2 metadata unavailable"
		return
	}

	layouts := make(map[par2.ID]*par2.Layout, len(set.Main))
	fileBlockStart := make(map[par2.ID]map[par2.ID]int, len(set.Main))
	for setID := range set.Main {
		l, lerr := set.RecoveryLayout(setID, v.opts.MaxPar2SliceSize)
		if lerr != nil {
			continue
		}
		layouts[setID] = l
		starts := make(map[par2.ID]int)
		for idx, b := range l.Blocks {
			if _, seen := starts[b.File.ID]; !seen {
				starts[b.File.ID] = idx
			}
		}
		fileBlockStart[setID] = starts
	}
	if len(layouts) == 0 {
		verdict.Status = StatusUnrepairable
		verdict.Reason = "invalid par2 recovery layout"
		return
	}

	// Deterministic order over damaged files.
	damagedFiles := make([]*nzb.File, 0, len(missingByFile))
	for _, f := range doc.Files {
		if len(missingByFile[f]) > 0 {
			damagedFiles = append(damagedFiles, f)
		}
	}

	damagedBySet := make(map[par2.ID]map[int]bool)
	usedPar2Files := make(map[par2.ID]map[par2.ID]bool)
	unprotected := false
	for _, f := range damagedFiles {
		pf, merr := v.matchPar2File(ctx, f, set, layouts, present, usedPar2Files)
		if merr != nil {
			verdict.Err = merr
			return
		}
		if pf == nil {
			unprotected = true
			continue
		}
		if usedPar2Files[pf.SetID] == nil {
			usedPar2Files[pf.SetID] = make(map[par2.ID]bool)
		}
		usedPar2Files[pf.SetID][pf.ID] = true

		layout := layouts[pf.SetID]
		baseIdx := fileBlockStart[pf.SetID][pf.ID]
		slices := damagedSliceIndices(f, pf.Length, layout.SliceSize, missingByFile[f])
		if damagedBySet[pf.SetID] == nil {
			damagedBySet[pf.SetID] = make(map[int]bool)
		}
		for _, sIdx := range slices {
			damagedBySet[pf.SetID][baseIdx+sIdx] = true
		}
	}

	totalMissingBlocks := 0
	for _, dm := range damagedBySet {
		totalMissingBlocks += len(dm)
	}
	verdict.MissingBlocks = totalMissingBlocks

	if unprotected {
		verdict.Status = StatusUnrepairable
		verdict.Reason = "unprotected file missing articles"
		return
	}
	if totalMissingBlocks == 0 {
		verdict.Status = StatusUnrepairable
		verdict.Reason = "could not map missing articles to par2 blocks"
		return
	}

	// Sort PAR2 files smallest first so small recovery volumes are scanned first.
	sortedPar2 := append([]*nzb.File(nil), par2Files...)
	sort.SliceStable(sortedPar2, func(i, j int) bool {
		return sortedPar2[i].Bytes() < sortedPar2[j].Bytes()
	})

	// Count verified unique recovery blocks per damaged recovery set.
	allRepairable := true
	totalRecovery := 0
	for setID, dm := range damagedBySet {
		need := len(dm)
		if need == 0 {
			continue
		}
		layout := layouts[setID]
		avail, serr := v.countRecoveryBlocks(ctx, layout, sortedPar2, present)
		if serr != nil {
			verdict.Err = serr
			return
		}
		totalRecovery += avail
		if avail < need {
			allRepairable = false
		}
	}

	verdict.RecoveryBlocks = totalRecovery
	if allRepairable {
		verdict.Status = StatusRepairable
		return
	}
	verdict.Status = StatusUnrepairable
	verdict.Reason = "insufficient par2 recovery blocks"
}

// loadPar2Set fetches and parses PAR2 index metadata. It prefers non-volume
// index files, falling back to the smallest recovery volume if the index is
// absent or damaged. A non-nil error indicates a transport/context failure;
// (nil, nil) means no usable PAR2 metadata exists.
func (v *Validator) loadPar2Set(ctx context.Context, doc *nzb.NZB, par2Files []*nzb.File, present map[string]bool) (*par2.Set, error) {
	var indexFiles, volumeFiles []*nzb.File
	primary := nzb.Par2Index(doc.Files)
	if primary != nil {
		indexFiles = append(indexFiles, primary)
	}
	for _, f := range par2Files {
		if f == primary {
			continue
		}
		if nzb.IsPar2Volume(f.Name) {
			volumeFiles = append(volumeFiles, f)
		} else {
			indexFiles = append(indexFiles, f)
		}
	}
	sort.SliceStable(volumeFiles, func(i, j int) bool { return volumeFiles[i].Bytes() < volumeFiles[j].Bytes() })

	var data []byte
	for _, f := range indexFiles {
		if int64(len(data)) >= v.opts.MaxPar2IndexBytes {
			break
		}
		b, err := v.fetchPresentSegments(ctx, f, present, v.opts.MaxPar2IndexBytes-int64(len(data)))
		if err != nil {
			return nil, err
		}
		data = append(data, b...)
	}
	if len(data) > 0 {
		if set, err := par2.Parse(data); err == nil {
			return set, nil
		}
	}

	// Fallback: PAR2 recovery volumes repeat Main/FileDesc/IFSC packets.
	for _, f := range volumeFiles {
		b, err := v.fetchPresentSegments(ctx, f, present, v.opts.MaxPar2IndexBytes)
		if err != nil {
			return nil, err
		}
		if len(b) == 0 {
			continue
		}
		if set, err := par2.Parse(b); err == nil {
			return set, nil
		}
	}
	return nil, nil
}

func (v *Validator) fetchPresentSegments(ctx context.Context, f *nzb.File, present map[string]bool, maxBytes int64) ([]byte, error) {
	var out []byte
	for _, seg := range f.Segments {
		if maxBytes > 0 && int64(len(out)) >= maxBytes {
			break
		}
		id, ok := presentSegmentID(seg, present)
		if !ok {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := v.fetcher.Body(ctx, id, f.Groups, core.PriorityPrefetch)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, core.ErrArticleMissing) {
				continue
			}
			return nil, err
		}
		if maxBytes > 0 && int64(len(out))+int64(len(data)) > maxBytes {
			out = append(out, data[:maxBytes-int64(len(out))]...)
			break
		}
		out = append(out, data...)
	}
	return out, nil
}

func (v *Validator) matchPar2File(ctx context.Context, f *nzb.File, set *par2.Set, layouts map[par2.ID]*par2.Layout, present map[string]bool, used map[par2.ID]map[par2.ID]bool) (*par2.File, error) {
	inValidLayout := func(pf *par2.File) bool {
		if pf == nil || layouts[pf.SetID] == nil {
			return false
		}
		if used[pf.SetID][pf.ID] {
			return false
		}
		for _, b := range layouts[pf.SetID].Blocks {
			if b.File.ID == pf.ID {
				return true
			}
		}
		return false
	}

	// 1. Match by filename (active name, stable name, original subject name).
	names := []string{f.Name, f.StableName(), f.OriginalName()}
	for _, name := range names {
		if name == "" {
			continue
		}
		base := path.Base(strings.ReplaceAll(name, `\`, "/"))
		var matches []*par2.File
		for _, c := range set.Named(base) {
			if inValidLayout(c) {
				matches = append(matches, c)
			}
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
	}

	// 2. Fallback for obfuscated filenames: identify by first-16k MD5 if segment 1 is present.
	if len(f.Segments) > 0 && f.Segments[0].Number == 1 {
		if id, ok := presentSegmentID(f.Segments[0], present); ok {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			head, err := v.fetcher.Body(ctx, id, f.Groups, core.PriorityPrefetch)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if !errors.Is(err, core.ErrArticleMissing) {
					return nil, err
				}
			} else if len(head) > 0 {
				if cand, _ := set.Identify(head, 0); inValidLayout(cand) {
					return cand, nil
				}
				// Files smaller than 16 KiB: compare Hash16k against each protected file.
				var hits []*par2.File
				for _, pf := range set.Files {
					if !inValidLayout(pf) {
						continue
					}
					if sum, ok := par2.Hash16k(head, pf.Length); ok && sum == pf.MD5_16k {
						hits = append(hits, pf)
					}
				}
				if len(hits) == 1 {
					return hits[0], nil
				}
			}
		}
	}

	return nil, nil
}

// countRecoveryBlocks scans available (STAT-present) PAR2 file segments via
// par2.RecoveryScanner and returns the number of unique, MD5-verified recovery
// blocks belonging to layout. Missing segments reset the scanner so packets
// crossing a gap are discarded while intact packets on either side still count.
func (v *Validator) countRecoveryBlocks(ctx context.Context, layout *par2.Layout, par2Files []*nzb.File, present map[string]bool) (int, error) {
	seen := make(map[uint32]bool)
	minPktSize := int64(par2.HeaderSize + 4 + layout.SliceSize)
	scan := par2.RecoveryScanner{ID: layout.ID, SliceSize: layout.SliceSize}
	var scannedBytes int64

	for _, pf := range par2Files {
		if scannedBytes >= v.opts.MaxPar2ScanBytes {
			break
		}
		if pf.Bytes() > 0 && pf.Bytes() < minPktSize {
			continue
		}
		scan.Reset()
		prevNum := 0
		for _, seg := range pf.Segments {
			if scannedBytes >= v.opts.MaxPar2ScanBytes {
				break
			}
			id, ok := presentSegmentID(seg, present)
			if !ok {
				scan.Reset()
				prevNum = seg.Number
				continue
			}
			if prevNum > 0 && seg.Number != prevNum+1 {
				scan.Reset()
			}
			prevNum = seg.Number

			if err := ctx.Err(); err != nil {
				return len(seen), err
			}
			data, err := v.fetcher.Body(ctx, id, pf.Groups, core.PriorityPrefetch)
			if err != nil {
				if ctx.Err() != nil {
					return len(seen), ctx.Err()
				}
				if errors.Is(err, core.ErrArticleMissing) {
					scan.Reset()
					continue
				}
				return len(seen), err
			}
			scannedBytes += int64(len(data))
			for buf := data; ; buf = nil {
				pkts := scan.Push(buf, 64)
				if len(pkts) == 0 {
					break
				}
				for _, pkt := range pkts {
					seen[pkt.Exponent%65535] = true
				}
			}
		}
	}
	return len(seen), nil
}

// damagedSliceIndices maps 1-based missing segment numbers of f onto 0-based
// PAR2 slice indices for a file of fileLen bytes with sliceSize-byte slices.
func damagedSliceIndices(f *nzb.File, fileLen, sliceSize int64, missingNums []int) []int {
	if fileLen <= 0 || sliceSize <= 0 || len(missingNums) == 0 {
		return nil
	}
	numSlices := int((fileLen + sliceSize - 1) / sliceSize)
	segCount := f.SegmentCount()
	if segCount <= 1 {
		out := make([]int, numSlices)
		for i := range out {
			out[i] = i
		}
		return out
	}

	bounds := estimateSegmentBounds(f, fileLen, segCount)
	damaged := make(map[int]bool)
	for _, num := range missingNums {
		if num < 1 || num > segCount {
			continue
		}
		lo := max(int64(0), min(bounds[num-1][0], fileLen-1))
		hi := max(lo+1, min(bounds[num-1][1], fileLen))
		first := int(lo / sliceSize)
		last := min(int((hi-1)/sliceSize), numSlices-1)
		for s := first; s <= last; s++ {
			damaged[s] = true
		}
	}
	out := make([]int, 0, len(damaged))
	for s := range damaged {
		out = append(out, s)
	}
	sort.Ints(out)
	return out
}

// estimateSegmentBounds returns the estimated [lo, hi) decoded byte span for
// every 1-based segment slot 1..segCount of f.
func estimateSegmentBounds(f *nzb.File, fileLen int64, segCount int) [][2]int64 {
	bounds := make([][2]int64, segCount)
	listed := make(map[int]int64, len(f.Segments))
	var nonLastAdj []int64
	for _, seg := range f.Segments {
		if seg.Bytes > 0 {
			adj := seg.Bytes
			if adj > yencHeaderOverhead+20 {
				adj -= yencHeaderOverhead
			}
			listed[seg.Number] = adj
			if seg.Number < segCount {
				nonLastAdj = append(nonLastAdj, adj)
			}
		}
	}

	// No listed byte sizes at all: divide evenly.
	if len(listed) == 0 {
		for i := 0; i < segCount; i++ {
			lo := (int64(i) * fileLen) / int64(segCount)
			hi := (int64(i+1) * fileLen) / int64(segCount)
			if i == segCount-1 {
				hi = fileLen
			}
			bounds[i] = [2]int64{lo, max(hi, lo+1)}
		}
		return bounds
	}

	// Check whether non-last segments have a uniform part size (standard Usenet
	// posting), avoiding per-segment yEnc escaping jitter across boundaries.
	if len(nonLastAdj) > 0 {
		sort.Slice(nonLastAdj, func(i, j int) bool { return nonLastAdj[i] < nonLastAdj[j] })
		med := nonLastAdj[len(nonLastAdj)/2]
		minV, maxV := nonLastAdj[0], nonLastAdj[len(nonLastAdj)-1]
		if med > 0 && (maxV-minV)*10 <= med {
			lastAdj := listed[segCount]
			if lastAdj <= 0 {
				lastAdj = med
			}
			var partSize int64
			if fileLen%int64(segCount) == 0 && abs64(lastAdj-med)*10 <= med {
				partSize = fileLen / int64(segCount)
			} else {
				totalAdj := float64(segCount-1)*float64(med) + float64(lastAdj)
				partSize = int64(math.Round(float64(fileLen) * float64(med) / totalAdj))
				minPart := (fileLen + int64(segCount) - 1) / int64(segCount)
				maxPart := (fileLen - 1) / int64(segCount-1)
				if maxPart < minPart {
					maxPart = minPart
				}
				partSize = max(minPart, min(partSize, maxPart))
			}
			for i := 0; i < segCount-1; i++ {
				bounds[i] = [2]int64{int64(i) * partSize, int64(i+1) * partSize}
			}
			bounds[segCount-1] = [2]int64{int64(segCount-1) * partSize, fileLen}
			return bounds
		}
	}

	// Non-uniform segments: scale proportionally by adjusted encoded size.
	fallbackAdj := int64(1)
	if len(nonLastAdj) > 0 {
		fallbackAdj = nonLastAdj[len(nonLastAdj)/2]
	} else if b := listed[segCount]; b > 0 {
		fallbackAdj = b
	}
	var totalAdj int64
	adjs := make([]int64, segCount)
	for i := 0; i < segCount; i++ {
		a := listed[i+1]
		if a <= 0 {
			a = fallbackAdj
		}
		adjs[i] = a
		totalAdj += a
	}
	var cum int64
	for i := 0; i < segCount; i++ {
		lo := (cum * fileLen) / totalAdj
		cum += adjs[i]
		hi := (cum * fileLen) / totalAdj
		if i == segCount-1 {
			hi = fileLen
		}
		bounds[i] = [2]int64{lo, max(hi, lo+1)}
	}
	return bounds
}

func abs64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
