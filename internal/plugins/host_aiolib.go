package plugins

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

// Permission lines shown on the install sheet and in permission diffs.
const (
	AIOLibReadPermissionLine  = "Lists your libraries and AIO Library monitors"
	AIOLibWritePermissionLine = "Creates libraries and manages AIO Library monitors"
)

// Bounds for the libraries.* and aiolib.monitors.* host calls.
const (
	AIOLibMediaMovie = "movie"
	AIOLibMediaShow  = "show"

	MaxAIOLibNameLen    = 200
	MaxAIOLibTitleLen   = 500
	MaxAIOLibTags       = 32
	MaxAIOLibTagLen     = 64
	MaxAIOLibProfileLen = 100
)

// AIOLibLibrary is one Ether library as libraries.list returns it.
type AIOLibLibrary struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	MediaType    string `json:"media_type"`
	CollectionID int64  `json:"collection_id"`
}

// AIOLibEnsureRequest is the libraries.ensure argument. LibraryID, when set,
// looks the library up by id; otherwise Name and MediaType identify it.
type AIOLibEnsureRequest struct {
	LibraryID int64  `json:"library_id,omitempty"`
	Name      string `json:"name,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	// PluginID and PluginName identify the calling plugin. The host fills them
	// in; they are never read from the plugin's arguments.
	PluginID   string `json:"-"`
	PluginName string `json:"-"`
}

// AIOLibEnsureResult is the libraries.ensure result.
type AIOLibEnsureResult struct {
	LibraryID    int64  `json:"library_id"`
	CollectionID int64  `json:"collection_id"`
	Name         string `json:"name"`
	MediaType    string `json:"media_type"`
	Created      bool   `json:"created"`
}

// AIOLibMonitor is one AIO Library monitor as aiolib.monitors.list returns it.
type AIOLibMonitor struct {
	CatalogKey     int64    `json:"catalog_key"`
	MediaType      string   `json:"media_type"`
	TMDBID         int64    `json:"tmdb_id"`
	TVDBID         int64    `json:"tvdb_id,omitempty"`
	Title          string   `json:"title,omitempty"`
	Year           int      `json:"year,omitempty"`
	QualityProfile string   `json:"quality_profile,omitempty"`
	MonitorMode    string   `json:"monitor_mode"`
	Tags           []string `json:"tags"`
}

// AIOLibMonitorUpsertRequest is the aiolib.monitors.upsert argument. Enqueue
// is a pointer so an omitted value defaults to true.
type AIOLibMonitorUpsertRequest struct {
	MediaType      string   `json:"media_type"`
	TMDBID         int64    `json:"tmdb_id"`
	TVDBID         int64    `json:"tvdb_id,omitempty"`
	Title          string   `json:"title,omitempty"`
	Year           int      `json:"year,omitempty"`
	QualityProfile string   `json:"quality_profile,omitempty"`
	MonitorMode    string   `json:"monitor_mode,omitempty"`
	Tags           []string `json:"tags,omitempty"`
	LibraryID      int64    `json:"library_id,omitempty"`
	CollectionID   int64    `json:"collection_id,omitempty"`
	Enqueue        *bool    `json:"enqueue,omitempty"`
}

// AIOLibMonitorUpsertResult is the aiolib.monitors.upsert result.
type AIOLibMonitorUpsertResult struct {
	Monitor      AIOLibMonitor `json:"monitor"`
	Created      bool          `json:"created"`
	LibraryID    int64         `json:"library_id,omitempty"`
	CollectionID int64         `json:"collection_id,omitempty"`
	// Attached reports whether the title is a member of the target collection
	// after the call (false when no library or collection was requested).
	Attached bool `json:"attached"`
	// Enqueued counts validation queue entries newly created by this call.
	Enqueued int `json:"enqueued"`
}

// AIOLibBackend is what the application supplies for the host calls. The
// request values are already validated and normalised by the host.
type AIOLibBackend interface {
	ListLibraries(ctx context.Context) ([]AIOLibLibrary, error)
	EnsureLibrary(ctx context.Context, req AIOLibEnsureRequest) (AIOLibEnsureResult, error)
	ListMonitors(ctx context.Context) ([]AIOLibMonitor, error)
	UpsertMonitor(ctx context.Context, req AIOLibMonitorUpsertRequest) (AIOLibMonitorUpsertResult, error)
}

// SetAIOLibBackend wires the AIO Library host services. Called once at startup
// by app wiring or in tests.
func (m *Manager) SetAIOLibBackend(b AIOLibBackend) {
	m.mu.Lock()
	m.deps.Backends.AIOLib = b
	m.mu.Unlock()
}

// AIOLibPermissionAllowsRead reports whether a normalized permissions.aiolib
// level permits the list calls.
func AIOLibPermissionAllowsRead(level string) bool {
	l := normLevel(level)
	return l == "read" || l == "write"
}

// AIOLibPermissionAllowsWrite reports whether a normalized permissions.aiolib
// level permits libraries.ensure and aiolib.monitors.upsert.
func AIOLibPermissionAllowsWrite(level string) bool {
	return normLevel(level) == "write"
}

func invalidAIOLib(format string, args ...any) error {
	return &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: fmt.Sprintf(format, args...)}
}

// aiolibGate checks the permission, the route and the backend for one call.
func (h *host) aiolibGate(ctx context.Context, write bool) (Record, AIOLibBackend, error) {
	if write {
		if err := h.requireWritableToolContext(ctx); err != nil {
			return Record{}, nil, err
		}
	}
	r, g, err := h.record(ctx)
	if err != nil {
		return Record{}, nil, err
	}
	var level string
	if r.Manifest.Ether != nil {
		level = normLevel(r.Manifest.Ether.Permissions.AIOLib)
	}
	allowed := AIOLibPermissionAllowsRead
	if write {
		allowed = AIOLibPermissionAllowsWrite
	}
	if err := h.deny(r, g, "aiolib", level, allowed); err != nil {
		return Record{}, nil, err
	}
	if path := callPathFromContext(ctx); path != "" {
		if !MediaProbeAllowedPath(r.Manifest, path, isBackgroundCall(ctx)) {
			h.noteDenied("aiolib_client_path")
			return Record{}, nil, fmt.Errorf("%w: aiolib calls cannot run on viewer or client request path %s", ErrPermissionDenied, path)
		}
	}
	h.m.mu.Lock()
	backend := h.m.deps.Backends.AIOLib
	h.m.mu.Unlock()
	if backend == nil {
		return Record{}, nil, ErrUnavailable
	}
	return r, backend, nil
}

func validAIOLibMedia(v string) bool { return v == AIOLibMediaMovie || v == AIOLibMediaShow }

// LibrariesList needs permissions.aiolib read or write.
func (h *host) LibrariesList(ctx context.Context) ([]AIOLibLibrary, error) {
	_, b, err := h.aiolibGate(ctx, false)
	if err != nil {
		return nil, err
	}
	out, err := b.ListLibraries(ctx)
	if out == nil {
		out = []AIOLibLibrary{}
	}
	return out, err
}

// LibrariesEnsure needs permissions.aiolib write. It is idempotent: an existing
// library matching the id or the name and media type is returned unchanged.
func (h *host) LibrariesEnsure(ctx context.Context, req AIOLibEnsureRequest) (AIOLibEnsureResult, error) {
	r, b, err := h.aiolibGate(ctx, true)
	if err != nil {
		return AIOLibEnsureResult{}, err
	}
	req.Name = strings.TrimSpace(req.Name)
	req.MediaType = strings.ToLower(strings.TrimSpace(req.MediaType))
	switch {
	case req.LibraryID < 0:
		return AIOLibEnsureResult{}, invalidAIOLib("libraries.ensure: library_id must be positive")
	case req.LibraryID == 0 && req.Name == "":
		return AIOLibEnsureResult{}, invalidAIOLib("libraries.ensure: name or library_id is required")
	case utf8.RuneCountInString(req.Name) > MaxAIOLibNameLen:
		return AIOLibEnsureResult{}, invalidAIOLib("libraries.ensure: name is longer than %d characters", MaxAIOLibNameLen)
	case req.MediaType != "" && !validAIOLibMedia(req.MediaType):
		return AIOLibEnsureResult{}, invalidAIOLib("libraries.ensure: media_type must be movie or show")
	case req.LibraryID == 0 && req.MediaType == "":
		return AIOLibEnsureResult{}, invalidAIOLib("libraries.ensure: media_type is required when creating by name")
	}
	if r.Shadow {
		// Recorded without applying: report what the call would have needed.
		if err := h.journal(ctx, r, "libraries.ensure", req.Name, struct{}{}); err != nil {
			return AIOLibEnsureResult{}, err
		}
		return AIOLibEnsureResult{Name: req.Name, MediaType: req.MediaType}, nil
	}
	req.PluginID, req.PluginName = r.ID, r.Name
	res, err := b.EnsureLibrary(ctx, req)
	if err != nil {
		return AIOLibEnsureResult{}, err
	}
	if res.Created {
		if jerr := h.journal(ctx, r, "libraries.ensure", res.Name, struct{}{}); jerr != nil {
			return res, jerr
		}
	}
	return res, nil
}

// AIOLibMonitorsList needs permissions.aiolib read or write.
func (h *host) AIOLibMonitorsList(ctx context.Context) ([]AIOLibMonitor, error) {
	_, b, err := h.aiolibGate(ctx, false)
	if err != nil {
		return nil, err
	}
	out, err := b.ListMonitors(ctx)
	if out == nil {
		out = []AIOLibMonitor{}
	}
	return out, err
}

// NormalizeAIOLibTags trims, lowercases, deduplicates and sorts tags.
func NormalizeAIOLibTags(tags []string) ([]string, error) {
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" {
			continue
		}
		if utf8.RuneCountInString(t) > MaxAIOLibTagLen {
			return nil, invalidAIOLib("aiolib.monitors.upsert: a tag is longer than %d characters", MaxAIOLibTagLen)
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	if len(out) > MaxAIOLibTags {
		return nil, invalidAIOLib("aiolib.monitors.upsert: more than %d tags", MaxAIOLibTags)
	}
	sort.Strings(out)
	return out, nil
}

// AIOLibMonitorsUpsert needs permissions.aiolib write. Tags merge into the
// monitor's existing tags, the title joins the target library's backing
// collection when requested, and validation is queued unless enqueue is false.
// It never deletes media or touches Sonarr or Radarr.
func (h *host) AIOLibMonitorsUpsert(ctx context.Context, req AIOLibMonitorUpsertRequest) (AIOLibMonitorUpsertResult, error) {
	r, b, err := h.aiolibGate(ctx, true)
	if err != nil {
		return AIOLibMonitorUpsertResult{}, err
	}
	req.MediaType = strings.ToLower(strings.TrimSpace(req.MediaType))
	req.Title = strings.TrimSpace(req.Title)
	req.QualityProfile = strings.TrimSpace(req.QualityProfile)
	req.MonitorMode = strings.TrimSpace(req.MonitorMode)
	switch {
	case !validAIOLibMedia(req.MediaType):
		return AIOLibMonitorUpsertResult{}, invalidAIOLib("aiolib.monitors.upsert: media_type must be movie or show")
	case req.TMDBID <= 0:
		return AIOLibMonitorUpsertResult{}, invalidAIOLib("aiolib.monitors.upsert: tmdb_id must be positive")
	case req.TVDBID < 0, req.Year < 0, req.LibraryID < 0, req.CollectionID < 0:
		return AIOLibMonitorUpsertResult{}, invalidAIOLib("aiolib.monitors.upsert: tvdb_id, year, library_id and collection_id must not be negative")
	case utf8.RuneCountInString(req.Title) > MaxAIOLibTitleLen:
		return AIOLibMonitorUpsertResult{}, invalidAIOLib("aiolib.monitors.upsert: title is longer than %d characters", MaxAIOLibTitleLen)
	case utf8.RuneCountInString(req.QualityProfile) > MaxAIOLibProfileLen:
		return AIOLibMonitorUpsertResult{}, invalidAIOLib("aiolib.monitors.upsert: quality_profile is longer than %d characters", MaxAIOLibProfileLen)
	}
	if req.Tags, err = NormalizeAIOLibTags(req.Tags); err != nil {
		return AIOLibMonitorUpsertResult{}, err
	}
	if r.Shadow {
		if err := h.journal(ctx, r, "aiolib.monitors.upsert", req.Title, struct{}{}); err != nil {
			return AIOLibMonitorUpsertResult{}, err
		}
		return AIOLibMonitorUpsertResult{Monitor: AIOLibMonitor{
			MediaType: req.MediaType, TMDBID: req.TMDBID, TVDBID: req.TVDBID, Title: req.Title,
			Year: req.Year, QualityProfile: req.QualityProfile, MonitorMode: req.MonitorMode, Tags: req.Tags,
		}}, nil
	}
	res, err := b.UpsertMonitor(ctx, req)
	if err != nil {
		return AIOLibMonitorUpsertResult{}, err
	}
	if jerr := h.journal(ctx, r, "aiolib.monitors.upsert", res.Monitor.Title, struct{}{}); jerr != nil {
		return res, jerr
	}
	return res, nil
}
