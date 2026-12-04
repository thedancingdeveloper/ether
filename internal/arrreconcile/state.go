package arrreconcile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// SlotKey identifies an AIO Library slot. Movies use season 0, episode 0.
type SlotKey struct {
	CatalogKey int64 `json:"catalog_key"`
	Season     int   `json:"season"`
	Episode    int   `json:"episode"`
}

func (s SlotKey) String() string {
	return fmt.Sprintf("%d/%d/%d", s.CatalogKey, s.Season, s.Episode)
}

// Record phases.
const (
	// PhasePending: retirement started; the PMS scan, unmonitor or delete
	// may not have completed. The next pass resumes it.
	PhasePending = "pending"
	// PhaseRetired: unmonitored and disk file deleted; Ether streams it.
	PhaseRetired = "retired"
	// PhaseRestoring: the stream decayed with no replacement; the item was
	// re-monitored and searched. Cleared once the Arr app has a file again.
	PhaseRestoring = "restoring"
)

// Record is the persisted state of one slot the reconciler touched.
type Record struct {
	Slot      SlotKey `json:"slot"`
	App       string  `json:"app"`
	ArrID     int64   `json:"arr_id"`
	SeriesID  int64   `json:"series_id,omitempty"`
	FileID    int64   `json:"file_id,omitempty"`
	Phase     string  `json:"phase"`
	Day       string  `json:"day"` // UTC day retirement started, for the cap
	UpdatedAt int64   `json:"updated_at"`
}

// StateStore persists Records across restarts.
type StateStore interface {
	Get(SlotKey) (Record, bool, error)
	Put(Record) error
	Delete(SlotKey) error
	List() ([]Record, error)
	// RetiredOn counts retirements started on a UTC day (YYYY-MM-DD).
	RetiredOn(day string) (int, error)
}

// MemoryState is an in-memory StateStore, for tests and dry runs.
type MemoryState struct {
	mu   sync.Mutex
	recs map[SlotKey]Record
}

func NewMemoryState() *MemoryState { return &MemoryState{recs: map[SlotKey]Record{}} }

func (m *MemoryState) Get(k SlotKey) (Record, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.recs[k]
	return r, ok, nil
}

func (m *MemoryState) Put(r Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs[r.Slot] = r
	return nil
}

func (m *MemoryState) Delete(k SlotKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.recs, k)
	return nil
}

func (m *MemoryState) List() ([]Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Record, 0, len(m.recs))
	for _, r := range m.recs {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Slot, out[j].Slot
		if a.CatalogKey != b.CatalogKey {
			return a.CatalogKey < b.CatalogKey
		}
		if a.Season != b.Season {
			return a.Season < b.Season
		}
		return a.Episode < b.Episode
	})
	return out, nil
}

func (m *MemoryState) RetiredOn(day string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.recs {
		if r.Day == day {
			n++
		}
	}
	return n, nil
}

// FileState is a StateStore kept in a JSON file, rewritten atomically
// (temp file + rename) on every change.
type FileState struct {
	path string
	mem  *MemoryState
	mu   sync.Mutex
}

// OpenFileState loads path, or starts empty when it does not exist.
func OpenFileState(path string) (*FileState, error) {
	f := &FileState{path: path, mem: NewMemoryState()}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	var recs []Record
	if err := json.Unmarshal(data, &recs); err != nil {
		return nil, fmt.Errorf("arrreconcile: state %s: %w", path, err)
	}
	for _, r := range recs {
		f.mem.recs[r.Slot] = r
	}
	return f, nil
}

func (f *FileState) Get(k SlotKey) (Record, bool, error) { return f.mem.Get(k) }
func (f *FileState) List() ([]Record, error)             { return f.mem.List() }
func (f *FileState) RetiredOn(d string) (int, error)     { return f.mem.RetiredOn(d) }

func (f *FileState) Put(r Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = f.mem.Put(r)
	return f.flush()
}

func (f *FileState) Delete(k SlotKey) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = f.mem.Delete(k)
	return f.flush()
}

func (f *FileState) flush() error {
	recs, _ := f.mem.List()
	data, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), ".arrreconcile-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	return os.Rename(name, f.path)
}
