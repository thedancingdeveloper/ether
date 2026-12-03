package clusterplayback

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Every response this node serves to another node (prepared bytes,
// delivery and Plex delivery hops) reaches its client through that node,
// so playback sees it marked as relayed and sends only checked bytes.
func TestPeerRequestsAreRelayedResponses(t *testing.T) {
	r := &Runtime{mux: http.NewServeMux()}
	seen := map[string]bool{}
	for _, path := range []string{PreparedBytesPath, DeliveryPath, PlexDeliveryPath} {
		r.mux.HandleFunc(path, func(w http.ResponseWriter, q *http.Request) {
			seen[path] = core.RelayedResponse(q.Context())
		})
		r.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
		if !seen[path] {
			t.Errorf("%s: the request reached its handler without the relayed mark", path)
		}
	}
}
