package clientlaunch

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"unicode"
)

var launchMemberExtension = regexp.MustCompile(`^[a-z0-9]{1,10}$`)
var launchInfoHash = regexp.MustCompile(`^(?:[a-fA-F0-9]{40}|[a-fA-F0-9]{64})$`)

// ReleaseSpec identifies one exact payload file or archive member. Indexer
// references are opaque, and the client never receives this declaration.
type ReleaseSpec struct {
	NZBRef             string `json:"nzbRef,omitempty"`
	TorrentRef         string `json:"torrentRef,omitempty"`
	InfoHash           string `json:"infoHash,omitempty"`
	File               string `json:"file"`
	Member             string `json:"member,omitempty"`
	FileCount          int    `json:"fileCount,omitempty"`
	MaxBytes           int64  `json:"maxBytes"`
	ZIPMemberExtension string `json:"zipMemberExtension,omitempty"`
}

func (s ReleaseSpec) Valid() bool {
	if s.MaxBytes <= 0 || s.FileCount < 0 || s.FileCount > 65535 ||
		!validReleasePath(s.File) || s.Member != "" && !validReleasePath(s.Member) {
		return false
	}
	if s.ZIPMemberExtension != "" && (s.Member != "" || s.NZBRef != "" ||
		!strings.HasSuffix(strings.ToLower(s.File), ".zip") || !launchMemberExtension.MatchString(s.ZIPMemberExtension)) {
		return false
	}
	if s.NZBRef != "" {
		return s.TorrentRef == "" && s.InfoHash == "" && validReleaseRef(s.NZBRef)
	}
	if s.InfoHash != "" && !launchInfoHash.MatchString(s.InfoHash) {
		return false
	}
	return s.TorrentRef != "" && validReleaseRef(s.TorrentRef) || s.TorrentRef == "" && s.InfoHash != ""
}

func validReleaseRef(value string) bool {
	return len(value) <= 384 && !strings.Contains(value, "://") &&
		strings.IndexFunc(value, func(r rune) bool { return !unicode.IsPrint(r) || unicode.IsSpace(r) }) < 0
}

func validReleasePath(value string) bool {
	if value == "" || len(value) > 1024 || strings.IndexFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return false
	}
	for _, part := range strings.FieldsFunc(value, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return false
		}
	}
	return true
}

type ResourceProblem struct {
	Status  int
	Code    string
	Message string
}

func (p *ResourceProblem) Error() string { return p.Code }

func writeResourceProblem(w http.ResponseWriter, r *http.Request, err error) {
	var p *ResourceProblem
	if !errors.As(err, &p) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if p.Status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "3")
	}
	w.WriteHeader(p.Status)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": p.Code, "message": p.Message}})
	}
}
