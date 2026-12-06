package plex

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// validatedProbe returns cached container probe metadata (codecs, audio tracks,
// subtitles, duration, bitrate) for a title backed by a ready validated release
// in the AIO library, without hitting indexers or NNTP.
func (s *Server) validatedProbe(ctx context.Context, pr *Request, t *frontend.Title) (frontend.MediaInfo, string, bool) {
	if s == nil || t == nil || t.Key == 0 || !isPlayable(t.Type) || t.Key.IsPluginKey() {
		return frontend.MediaInfo{}, "", false
	}
	var (
		user *frontend.User
		caps frontend.ClientCaps
	)
	if pr != nil {
		user = pr.User
		caps = s.clientCapsForKey(pr, t.Key)
	}
	if user != nil && !s.playableTitle(ctx, user, t) {
		return frontend.MediaInfo{}, "", false
	}
	var src frontend.ValidatedProbeSource
	if hostSrc := s.getHost().ValidatedProbes; hostSrc != nil {
		src = hostSrc
	} else if pb, ok := s.playback().(frontend.ValidatedProbeSource); ok {
		src = pb
	}
	if src == nil {
		return frontend.MediaInfo{}, "", false
	}
	info, releaseID, ok := src.ValidatedProbeInfo(ctx, user, t, caps)
	if !ok || info.Estimated || !info.HasPlayableMedia() || len(info.Streams) == 0 {
		return frontend.MediaInfo{}, "", false
	}
	return info, releaseID, true
}

func (s *Server) validatedProbeByKey(ctx context.Context, pr *Request, key frontend.RatingKey) (frontend.MediaInfo, string, bool) {
	if key == 0 || key.IsPluginKey() {
		return frontend.MediaInfo{}, "", false
	}
	var t frontend.Title
	t.Key = key
	switch key.Kind() {
	case frontend.KindMovie:
		t.Type = frontend.TypeMovie
	case frontend.KindEpisode:
		t.Type = frontend.TypeEpisode
		t.Season = key.Season()
		t.Episode = key.Episode()
	default:
		return frontend.MediaInfo{}, "", false
	}
	return s.validatedProbe(ctx, pr, &t)
}
