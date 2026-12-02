package resolver

import (
	"context"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// RankCandidates filters and ranks releases for an AIO Library target using
// Ether's quality profile, release policy, custom formats, and title matching.
// Only non-password Usenet releases are considered. When target.QualityProfile
// is empty or no longer configured, ranking falls back to the server's default
// profile for title.
func (s *Service) RankCandidates(ctx context.Context, title *core.Title, target aiolib.SearchTarget, releases []core.Release) ([]core.Release, error) {
	if s == nil {
		return aiolib.DefaultRankCandidates(ctx, target, releases)
	}
	usenet := make([]core.Release, 0, len(releases))
	for _, r := range releases {
		if r.Protocol != "" && r.Protocol != core.ProtocolUsenet {
			continue
		}
		if r.Password {
			continue
		}
		if r.Info.Height == 0 && r.Info.Source == "" && r.Info.Title == "" && r.Name != "" {
			r.Info = releaseparse.Parse(r.Name)
		}
		usenet = append(usenet, r)
	}
	if len(usenet) == 0 {
		return nil, nil
	}

	t := aiolibTitleForRanking(title, target.Request)
	profileName := strings.TrimSpace(target.QualityProfile)
	profile, caps, err := s.consoleProfile(ctx, profileName, t)
	if errors.Is(err, ErrUnknownProfile) && profileName != "" {
		profile, caps, err = s.consoleProfile(ctx, "", t)
	}
	if err != nil {
		return nil, err
	}

	cands, _, err := s.rankCandidatesLocal(ctx, core.ResolveRequest{Title: t, Client: caps}, target.Request, profile, usenet, nil, "", false)
	if err != nil {
		return nil, err
	}

	out := make([]core.Release, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.rel)
		for _, fb := range c.fallbacks {
			out = append(out, fb.rel)
		}
	}
	return out, nil
}

func aiolibTitleForRanking(title *core.Title, req core.SearchRequest) *core.Title {
	isEpisode := req.Type == core.TypeEpisode || req.Season > 0 || req.Episode > 0
	if title == nil {
		t := &core.Title{
			Type:          req.Type,
			Title:         req.Title,
			OriginalTitle: req.OriginalTitle,
			EnglishTitle:  req.EnglishTitle,
			Year:          req.Year,
			Season:        req.Season,
			Episode:       req.Episode,
			IDs:           req.IDs,
		}
		if isEpisode {
			t.Type = core.TypeEpisode
			t.ShowTitle = req.Title
			t.ShowOriginalTitle = req.OriginalTitle
			t.ShowEnglishTitle = req.EnglishTitle
			t.ShowYear = req.Year
			t.ShowIDs = req.IDs
			if req.IDs.TMDB > 0 {
				t.ShowKey = core.ShowKey(req.IDs.TMDB)
				t.Key = core.EpisodeKey(req.IDs.TMDB, req.Season, req.Episode)
			}
		} else {
			t.Type = core.TypeMovie
			if req.IDs.TMDB > 0 {
				t.Key = core.MovieKey(req.IDs.TMDB)
			}
		}
		return t
	}

	if isEpisode && title.Type == core.TypeShow {
		ep := &core.Title{
			Type:                  core.TypeEpisode,
			ShowKey:               title.Key,
			ShowIDs:               title.IDs,
			ShowTitle:             title.Title,
			ShowOriginalTitle:     title.OriginalTitle,
			ShowEnglishTitle:      title.EnglishTitle,
			ShowYear:              title.Year,
			ShowAlternativeTitles: title.AlternativeTitles,
			Season:                req.Season,
			Episode:               req.Episode,
			IDs:                   title.IDs,
			Title:                 title.Title,
			OriginalTitle:         title.OriginalTitle,
			EnglishTitle:          title.EnglishTitle,
			Year:                  title.Year,
			Language:              title.Language,
			Genres:                title.Genres,
			Countries:             title.Countries,
			Keywords:              title.Keywords,
			AlternativeTitles:     title.AlternativeTitles,
		}
		if title.IDs.TMDB > 0 {
			ep.Key = core.EpisodeKey(title.IDs.TMDB, req.Season, req.Episode)
		}
		return ep
	}
	return title
}
