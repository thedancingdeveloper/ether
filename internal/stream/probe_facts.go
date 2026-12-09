package stream

import (
	"errors"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Plan kinds reported by ProbeFacts and ClassifyProbeError.
const (
	ProbeKindDirect     = "direct"
	ProbeKindRARStore   = "rar_store"
	ProbeKindNested     = "nested"
	ProbeKindISO        = "iso"
	ProbeKindEncrypted  = "encrypted"
	ProbeKindUnplayable = "unplayable"
)

// PlanFacts describes the plan behind a source opened by Open or
// OpenForProbe: the name and byte size the engine streams, and how the
// release is laid out. Size is the plan's size, so it equals Size() of the
// source Engine.Open returns for the same NZB.
type PlanFacts struct {
	Kind      string
	Name      string
	Container string
	Size      int64
	Video     bool
	// Encrypted is set for a playable plan whose bytes are decrypted with
	// the NZB's password.
	Encrypted bool
}

// ProbeFacts returns the plan facts of a source from this engine, or false
// when src is not one (for example a raw archive volume source).
func ProbeFacts(src core.MediaSource) (PlanFacts, bool) {
	var s *source
	switch v := src.(type) {
	case *probeSource:
		s = v.source
	case *source:
		s = v
	default:
		return PlanFacts{}, false
	}
	p := s.plan
	f := PlanFacts{
		Name:      p.name,
		Container: strings.TrimPrefix(strings.ToLower(path.Ext(p.name)), "."),
		Size:      p.size,
		Video:     !p.rawNonVideo,
		Encrypted: p.encrypted != nil || len(p.sub) > 0,
	}
	switch {
	case p.rawNonVideo || p.kind == kindArchiveRaw:
		f.Kind, f.Video = ProbeKindUnplayable, false
	case p.disc != nil:
		f.Kind = ProbeKindISO
	case p.nested:
		f.Kind = ProbeKindNested
	case p.kind == kindPlain || p.kind == kindSplit:
		f.Kind = ProbeKindDirect
	default:
		f.Kind = ProbeKindRARStore
	}
	return f, true
}

// ClassifyProbeError maps an Open or OpenForProbe error that is a fact about
// the release (it can never be streamed) to a plan kind. It returns "" for
// errors a caller should retry: network, timeout, cancellation and missing
// articles.
func ClassifyProbeError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrEncrypted):
		return ProbeKindEncrypted
	case errors.Is(err, core.ErrNotAvailable):
		// OpenForProbe refuses raw archive volume plans (non-video sets).
		return ProbeKindUnplayable
	case isMissing(err):
		return ""
	case IsRejection(err):
		return ProbeKindUnplayable
	}
	return ""
}
