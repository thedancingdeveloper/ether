package adapters

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A kind whose manifest starts it unpublished (an adult catalogue) stays out
// of an app's unscoped search until the owner publishes it to that app; then
// its allowed viewers find it like any other library.
func TestLibraryOptInFollowsTheOwnersPublishSwitch(t *testing.T) {
	off := false
	manifest := core.Presentations{
		MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "movies", Default: &off},
		Plex:         &core.PlexPresentation{Base: "movie", Default: &off},
	}
	// The resolver's effective presentation: published to Jellyfin/Emby only,
	// default hints dropped.
	effective := core.Presentations{MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "movies"}}

	for _, tc := range []struct {
		name      string
		effective core.Presentations
		protocol  core.Protocol
		want      bool
	}{
		{"published to jellyfin", effective, "jellyfin", false},
		{"published to emby", effective, "emby", false},
		{"not published to plex", effective, "plex", true},
		{"not published to vela", effective, "vela", true},
		{"no effective row yet, manifest default off", core.Presentations{}, "jellyfin", true},
		{"no effective row yet, app without a hint", core.Presentations{}, "silo", false},
	} {
		if got := libraryOptIn(tc.effective, manifest, tc.protocol); got != tc.want {
			t.Errorf("%s: libraryOptIn = %v, want %v", tc.name, got, tc.want)
		}
	}
}
