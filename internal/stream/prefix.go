package stream

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// Serving the decoded prefix of the article a live read waits on.
//
// A live read normally waits until its article has arrived and passed its
// CRC. A prefix fetch lets the head article of a live read hand out bytes as
// they are decoded (core.ArticleProgress), under three rules: the yEnc header
// alone must prove where the article sits before any byte is published; only
// the copy that proved it publishes; and the caller confirms afterwards that
// every byte it handed out equals the verified article, ending its response
// otherwise. The hot buffer, the disk cache and repair still see only the
// flight's verified result.

// articlePrefix receives one live flight's decoded prefix.
type articlePrefix struct {
	pf   *postedFile
	slot int

	mu      sync.Mutex
	data    []byte // published bytes of the copy that proved its place
	begin   int64  // file offset of data[0]
	size    int64  // the article's announced length
	refused bool   // a report did not prove its place: publish nothing
	wake    chan struct{}
}

func newArticlePrefix(pf *postedFile, slot int) *articlePrefix {
	return &articlePrefix{pf: pf, slot: slot, wake: make(chan struct{})}
}

func (a *articlePrefix) progress() *core.ArticleProgress {
	return &core.ArticleProgress{Prefix: a.observe}
}

// observe is the flight's core.ArticleProgress.Prefix.
func (a *articlePrefix) observe(part core.ArticlePart, data []byte) {
	if len(data) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.refused:
		return
	case a.data == nil:
		if !a.pf.provesPlace(a.slot, part) {
			a.refused = true
			return
		}
		a.begin, a.size = part.Begin-1, part.End-part.Begin+1
	case &data[0] != &a.data[0]:
		// Another copy (a retry or another provider). The caller compares
		// what it handed out with the verified article instead.
		return
	}
	a.data = data[:min(int64(len(data)), a.size)]
	close(a.wake)
	a.wake = make(chan struct{})
}

// at returns the published bytes from file offset off on, and a channel
// closed by the next publication.
func (a *articlePrefix) at(off int64) ([]byte, <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if off >= a.begin && off < a.begin+int64(len(a.data)) {
		return a.data[off-a.begin:], a.wake
	}
	return nil, a.wake
}

// provesPlace reports whether an article header alone fixes where slot i's
// bytes go: it names this part of a file whose size is known, with the
// range the index holds for the slot (the conditions normalize marks
// rangeExact), under the name the index holds for the file. Wrappers,
// archive chunks and distrusted posts never qualify.
func (pf *postedFile) provesPlace(i int, part core.ArticlePart) bool {
	listed := pf.file.SegmentCount()
	begin, end, _ := pf.rangeOf(i)
	return pf.SizeKnown() && !pf.untrustedMeta() && pf.numSlots() == listed &&
		part.Part == i+1 && part.Total == listed && part.FileSize == pf.Size() &&
		part.Begin == begin+1 && part.End == end && part.End >= part.Begin &&
		part.Name != "" && part.Name == pf.Name()
}

// prefixFetch is a live fetch of one slot that may hand out its decoded
// prefix before the article completes.
type prefixFetch struct {
	prefix *articlePrefix
	done   chan struct{}
	seg    *segData
	err    error

	sent   []byte // bytes take handed out (a view of the published copy)
	sentAt int64  // file offset of sent[0]
}

// startPrefixFetch fetches slot i at live priority. Only a flight this
// fetch starts reports its prefix; joined work is waited on as usual.
func (e *Engine) startPrefixFetch(ctx context.Context, rel *release, pf *postedFile, i int, fo fetchOpts) *prefixFetch {
	f := &prefixFetch{prefix: newArticlePrefix(pf, i), done: make(chan struct{})}
	fo.prefix = f.prefix
	go func() {
		defer close(f.done)
		f.seg, f.err = e.segmentRaw(ctx, rel, pf, i, core.PriorityLive, fo)
	}()
	return f
}

// take copies published bytes at file offset off into p as soon as there
// are any. It returns 0 and no error when the fetch ended first; the caller
// then reads the verified article as usual. Call it once per fetch.
func (f *prefixFetch) take(ctx context.Context, p []byte, off int64) (int, error) {
	for {
		select {
		case <-f.done:
			return 0, nil
		default:
		}
		data, wake := f.prefix.at(off)
		if len(data) > 0 {
			n := copy(p, data)
			f.sent, f.sentAt = data[:n], off
			return n, nil
		}
		select {
		case <-wake:
		case <-f.done:
			return 0, nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}

// confirm waits for the verified article and checks that the bytes take
// handed out are exactly its bytes. Anything else is an error: those bytes
// have left and cannot be replaced.
func (f *prefixFetch) confirm(ctx context.Context) error {
	select {
	case <-f.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if len(f.sent) == 0 {
		return nil
	}
	a := f.prefix
	if f.err != nil {
		return fmt.Errorf("stream: %s part %d failed after its first bytes were sent: %w", a.pf.Name(), a.slot+1, f.err)
	}
	lo, n := f.sentAt-f.seg.begin, int64(len(f.sent))
	if lo < 0 || lo+n > int64(len(f.seg.data)) || !bytes.Equal(f.seg.data[lo:lo+n], f.sent) {
		return fmt.Errorf("stream: %s part %d: verified article differs from bytes already sent: %w", a.pf.Name(), a.slot+1, ErrCorrupt)
	}
	if !f.seg.crcChecked {
		// The copy that won was accepted without a CRC that applies to
		// it: fine for an ordinary read, not to vouch for bytes that left
		// before the trailer.
		return fmt.Errorf("stream: %s part %d: no checked CRC for bytes already sent: %w", a.pf.Name(), a.slot+1, ErrCorrupt)
	}
	return nil
}
