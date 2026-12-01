package stream

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"time"

	"github.com/braedonsaunders/ether/internal/archive"
)

// A non-video open (an album track, say) rewrites the NZB with its member
// hint, so every member of one archive is a different release digest and a
// different release ID: the plan, the hot segments and the disk cache all
// start empty. The expensive part, reading the headers of every volume of a
// multi-volume RAR, depends only on the posted volumes, so the parsed headers
// are kept here, keyed by the volumes' message IDs.
const (
	archiveScanCacheMax  = 32
	archiveScanCacheTTL  = 15 * time.Minute
	archiveScanMaxVols   = 1024
	archiveScanMaxFiles  = 16384 // file headers per entry, all volumes
	archiveScanKeyDomain = "rar-scan-v1"
)

type archiveScanEntry struct {
	vols      []*archive.RARVolume
	sizes     []int64 // exact decoded size of each volume, as posted
	expiresAt time.Time
	lastUsed  time.Time
}

// archiveScanKey identifies a posted volume set and the password its headers
// were parsed with. It returns "" when the set cannot be keyed.
func archiveScanKey(vols []*postedFile, password string) string {
	if len(vols) == 0 || len(vols) > archiveScanMaxVols {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(archiveScanKeyDomain))
	var buf [8]byte
	put := func(s string) {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	put(password)
	for _, pf := range vols {
		n := pf.file.SegmentCount()
		if n <= 0 {
			return ""
		}
		binary.LittleEndian.PutUint64(buf[:], uint64(n))
		h.Write(buf[:])
		// Every listed article identifies the volume's content, not only the
		// first: two postings may share a first article.
		for i := range n {
			id := pf.msgID(i)
			if id == "" {
				return ""
			}
			put(id)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func cloneRARVolumes(in []*archive.RARVolume) []*archive.RARVolume {
	out := make([]*archive.RARVolume, len(in))
	for i, v := range in {
		if v == nil {
			return nil
		}
		c := *v
		c.Files = append([]archive.RARFile(nil), v.Files...)
		out[i] = &c
	}
	return out
}

// cacheableRARScan reports whether parsed headers may be shared between
// releases: no encryption state (derived keys) and bounded in size.
func cacheableRARScan(parsed []*archive.RARVolume) bool {
	files := 0
	for _, v := range parsed {
		if v == nil {
			return false
		}
		files += len(v.Files)
		if files > archiveScanMaxFiles {
			return false
		}
		for _, f := range v.Files {
			if f.Encrypted || f.Encryption != nil {
				return false
			}
		}
	}
	return true
}

// lookupArchiveScan returns private copies of the parsed volumes for key.
func (e *Engine) lookupArchiveScan(key string, n int) ([]*archive.RARVolume, []int64, bool) {
	if key == "" {
		return nil, nil, false
	}
	e.archiveScanMu.Lock()
	defer e.archiveScanMu.Unlock()
	ent := e.archiveScan[key]
	if ent == nil {
		return nil, nil, false
	}
	now := time.Now()
	if !ent.expiresAt.After(now) || len(ent.vols) != n {
		delete(e.archiveScan, key)
		return nil, nil, false
	}
	ent.lastUsed = now
	return cloneRARVolumes(ent.vols), append([]int64(nil), ent.sizes...), true
}

func (e *Engine) storeArchiveScan(key string, parsed []*archive.RARVolume, sizes []int64) {
	if key == "" || e.ctx.Err() != nil || len(parsed) != len(sizes) || !cacheableRARScan(parsed) {
		return
	}
	cp := cloneRARVolumes(parsed)
	if cp == nil {
		return
	}
	e.archiveScanMu.Lock()
	defer e.archiveScanMu.Unlock()
	if e.archiveScan == nil {
		e.archiveScan = map[string]*archiveScanEntry{}
	}
	now := time.Now()
	for k, ent := range e.archiveScan {
		if !ent.expiresAt.After(now) {
			delete(e.archiveScan, k)
		}
	}
	for len(e.archiveScan) >= archiveScanCacheMax {
		var oldestKey string
		var oldest *archiveScanEntry
		for k, ent := range e.archiveScan {
			if oldest == nil || ent.lastUsed.Before(oldest.lastUsed) {
				oldestKey, oldest = k, ent
			}
		}
		if oldest == nil {
			break
		}
		delete(e.archiveScan, oldestKey)
	}
	e.archiveScan[key] = &archiveScanEntry{
		vols:      cp,
		sizes:     append([]int64(nil), sizes...),
		expiresAt: now.Add(archiveScanCacheTTL),
		lastUsed:  now,
	}
}
