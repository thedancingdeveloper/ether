package webdav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/libpath"
	"github.com/braedonsaunders/ether/internal/logredact"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ReadyPrefix is the scoped root, below /webdav, that lists only
// pre-validated ready releases. It is meant for `rclone mount :webdav:`
// feeding a media server's library scanner.
const ReadyPrefix = "/ready"

// maxCachedRange bounds the bytes one ranged GET may serve from the local
// head/tail probe cache. Probe windows are a few MiB; larger ranges are
// streamed through the normal playback path.
const maxCachedRange = 32 << 20

// ReadyEntry is one ready file with exact, stable metadata.
type ReadyEntry struct {
	// Key is the catalogue rating key of the movie, or of the show for an
	// episode.
	Key       frontend.RatingKey
	Show      bool
	Title     string
	Year      int
	Season    int
	Episode   int
	ReleaseID string
	Size      int64
	CheckedAt time.Time
}

// ReadyLibrary is the optional source for the /ready tree. It lists only
// ready, pre-validated slots (never an unbounded catalogue) and opens their
// cached head/tail probe bytes. A nil ReadyLibrary leaves /ready unmounted.
type ReadyLibrary interface {
	ReadyEntries(ctx context.Context) ([]ReadyEntry, error)
	core.HeadTailCache
}

// ReadyGroup is one Ether library exposed as /ready/<Name>/. Keys is the set
// of catalogue keys that belong to the library's backing collection or
// sources; the tree shows only ready entries whose key is a member.
type ReadyGroup struct {
	// ID is the stable library identity, used to order and disambiguate
	// folders deterministically.
	ID   int64
	Name string
	// Show pins the layout: true lists shows as Show/Season XX/Episode.mkv,
	// false lists movie folders, and nil (mixed) uses Movies/ and TV/
	// subfolders.
	Show *bool
	Keys map[frontend.RatingKey]struct{}
}

// ReadyGroupSource is implemented by a ReadyLibrary that can also list the
// owner's Ether libraries. It is optional: a ReadyLibrary without it serves
// only the built-in Movies and TV roots.
type ReadyGroupSource interface {
	ReadyGroups(ctx context.Context) ([]ReadyGroup, error)
}

type readyNode struct {
	name     string
	dir      bool
	entry    *ReadyEntry
	children []*readyNode
}

func (n *readyNode) child(name string) *readyNode {
	for _, c := range n.children {
		if c.name == name {
			return c
		}
	}
	return nil
}

func movieDirName(e ReadyEntry) string {
	return libpath.MovieName(core.Title{Title: e.Title, Year: e.Year})
}

// buildReadyTree lays the entries out as Plex-style paths:
// /Movies/<Title (Year)>/<Title (Year)>.mkv and
// /TV/<Show>/Season XX/<Show> - SXXEXX.mkv. Sibling name collisions use the
// shared libpath policy so paths are deterministic.
func buildReadyTree(entries []ReadyEntry, groups ...ReadyGroup) *readyNode {
	root := &readyNode{dir: true}
	movies := &readyNode{name: "Movies", dir: true}
	tv := &readyNode{name: "TV", dir: true}
	fillReadyLayout(movies, tv, entries)
	root.children = []*readyNode{movies, tv}
	for _, g := range readyGroupNames(groups) {
		root.children = append(root.children, buildGroupNode(g.name, g.group, entries))
	}
	sortReady(root)
	return root
}

type namedGroup struct {
	name  string
	group ReadyGroup
}

// readyGroupNames sanitises library names into sibling folder names that
// never clobber the built-in Movies and TV roots or each other. Names that
// collide case-insensitively (after sanitising) acquire their library ID, so
// the result does not depend on listing order.
func readyGroupNames(groups []ReadyGroup) []namedGroup {
	sorted := append([]ReadyGroup(nil), groups...)
	sort.SliceStable(sorted, func(a, b int) bool { return sorted[a].ID < sorted[b].ID })
	counts := map[string]int{"movies": 1, "tv": 1}
	for _, g := range sorted {
		counts[strings.ToLower(libpath.Safe(g.Name))]++
	}
	used := map[string]bool{"movies": true, "tv": true}
	var out []namedGroup
	var deferred []ReadyGroup
	for _, g := range sorted {
		name := libpath.Safe(g.Name)
		if counts[strings.ToLower(name)] == 1 {
			used[strings.ToLower(name)] = true
			out = append(out, namedGroup{name, g})
			continue
		}
		deferred = append(deferred, g)
	}
	for _, g := range deferred {
		name := libpath.Safe(g.Name)
		for {
			name += fmt.Sprintf(" [%d]", g.ID)
			if !used[strings.ToLower(name)] {
				break
			}
		}
		used[strings.ToLower(name)] = true
		out = append(out, namedGroup{name, g})
	}
	return out
}

// buildGroupNode lists the ready entries that belong to one library, with
// the same inner layout as the built-in roots.
func buildGroupNode(name string, g ReadyGroup, all []ReadyEntry) *readyNode {
	node := &readyNode{name: name, dir: true}
	var member []ReadyEntry
	for _, e := range all {
		if _, ok := g.Keys[e.Key]; !ok {
			continue
		}
		if g.Show != nil && *g.Show != e.Show {
			continue
		}
		member = append(member, e)
	}
	m := &readyNode{name: "Movies", dir: true}
	t := &readyNode{name: "TV", dir: true}
	fillReadyLayout(m, t, member)
	switch {
	case g.Show == nil:
		node.children = []*readyNode{m, t}
	case *g.Show:
		node.children = t.children
	default:
		node.children = m.children
	}
	return node
}

// fillReadyLayout lays entries into the movies and tv roots.
func fillReadyLayout(movies, tv *readyNode, entries []ReadyEntry) {
	var movieKeys, showKeys []libpath.NamedKey
	movieByKey := map[frontend.RatingKey]ReadyEntry{}
	showEps := map[frontend.RatingKey][]ReadyEntry{}
	for _, e := range entries {
		if e.Title == "" || e.Size <= 0 || e.ReleaseID == "" {
			continue
		}
		if e.Show {
			if e.Episode <= 0 || e.Season < 0 {
				continue
			}
			if _, ok := showEps[e.Key]; !ok {
				showKeys = append(showKeys, libpath.NamedKey{Name: libpath.Safe(e.Title), Key: e.Key})
			}
			showEps[e.Key] = append(showEps[e.Key], e)
			continue
		}
		if _, ok := movieByKey[e.Key]; ok {
			continue
		}
		movieByKey[e.Key] = e
		movieKeys = append(movieKeys, libpath.NamedKey{Name: movieDirName(e), Key: e.Key})
	}
	for key, name := range libpath.Disambiguate(movieKeys) {
		if name == "" {
			continue
		}
		e := movieByKey[key]
		movies.children = append(movies.children, &readyNode{name: name, dir: true, children: []*readyNode{{name: name + ".mkv", entry: &e}}})
	}
	for key, show := range libpath.Disambiguate(showKeys) {
		if show == "" {
			continue
		}
		sn := &readyNode{name: show, dir: true}
		seasons := map[int]*readyNode{}
		for _, e := range showEps[key] {
			season := seasons[e.Season]
			if season == nil {
				season = &readyNode{name: fmt.Sprintf("Season %02d", e.Season), dir: true}
				seasons[e.Season] = season
				sn.children = append(sn.children, season)
			}
			name := fmt.Sprintf("%s - S%02dE%02d.mkv", show, e.Season, e.Episode)
			if season.child(name) != nil {
				continue
			}
			e := e
			season.children = append(season.children, &readyNode{name: name, entry: &e})
		}
		tv.children = append(tv.children, sn)
	}
}

// DefaultReadyCacheTTL is how long a built /ready tree is reused. A
// scanner walking the tree issues one PROPFIND per directory; without the
// cache each one re-queries every ready release and rebuilds the tree.
const DefaultReadyCacheTTL = 15 * time.Second

// readyCache holds the last built /ready tree. The tree is immutable once
// built, so requests share it without copying. Refreshes are serialised
// under mu, so concurrent requests on a cold or expired cache wait for one
// ReadyEntries call instead of each issuing their own. Errors are never
// cached.
type readyCache struct {
	ttl time.Duration
	now func() time.Time

	mu   sync.Mutex
	tree *readyNode
	at   time.Time
}

func newReadyCache(ttl time.Duration, now func() time.Time) *readyCache {
	if ttl == 0 {
		ttl = DefaultReadyCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	return &readyCache{ttl: ttl, now: now}
}

// buildFrom queries the library and, when it lists Ether libraries, their
// membership. Any failure is returned and never cached.
func buildFrom(ctx context.Context, lib ReadyLibrary) (*readyNode, error) {
	entries, err := lib.ReadyEntries(ctx)
	if err != nil {
		return nil, err
	}
	var groups []ReadyGroup
	if gs, ok := lib.(ReadyGroupSource); ok {
		if groups, err = gs.ReadyGroups(ctx); err != nil {
			return nil, err
		}
	}
	return buildReadyTree(entries, groups...), nil
}

func (c *readyCache) get(ctx context.Context, lib ReadyLibrary) (*readyNode, error) {
	if c == nil || c.ttl < 0 {
		return buildFrom(ctx, lib)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tree != nil && c.now().Sub(c.at) < c.ttl {
		return c.tree, nil
	}
	tree, err := buildFrom(ctx, lib)
	if err != nil {
		return nil, err
	}
	c.tree, c.at = tree, c.now()
	return c.tree, nil
}

func sortReady(n *readyNode) {
	sort.Slice(n.children, func(a, b int) bool { return n.children[a].name < n.children[b].name })
	for _, c := range n.children {
		sortReady(c)
	}
}

func readyETag(e *ReadyEntry) string {
	id := strings.Map(func(r rune) rune {
		if r == '"' || r < 0x21 || r == 0x7f {
			return '_'
		}
		return r
	}, e.ReleaseID)
	return `"` + id + "-" + strconv.FormatInt(e.Size, 10) + `"`
}

// readyGraceWindow is how long a file that was just served from /ready keeps
// resolving after the tree stops listing it. The tree drops a release as soon
// as it is decayed (validation or playback-miss feedback), even while a
// viewer is mid-play; the open range requests would then 404 and the stream
// would die. The window matches the lazy session lifetime, and every
// successful serve renews it.
const readyGraceWindow = 2 * time.Minute

// readyGraceMax bounds the number of remembered files.
const readyGraceMax = 256

// readyGraceKey identifies one viewer's use of one /ready path. The credential
// is digested so the map never holds an app password.
type readyGraceKey struct {
	viewer     int64
	credential [sha256.Size]byte
	path       string
}

type readyGraceEntry struct {
	entry      ReadyEntry
	lastServed time.Time
}

// readyGrace remembers the last tree entry served for each viewer/credential
// and path, so a recently served file still resolves once the tree drops it.
// It is in-memory only and bounded by readyGraceMax; expired entries are
// pruned on insert.
type readyGrace struct {
	now func() time.Time

	mu    sync.Mutex
	files map[readyGraceKey]readyGraceEntry
}

func newReadyGrace(now func() time.Time) *readyGrace {
	if now == nil {
		now = time.Now
	}
	return &readyGrace{now: now, files: map[readyGraceKey]readyGraceEntry{}}
}

func graceKeyFor(viewer *frontend.Viewer, credential, rel string) readyGraceKey {
	var id int64
	if viewer != nil {
		id = viewer.ID
	}
	return readyGraceKey{viewer: id, credential: sha256.Sum256([]byte(credential)), path: strings.Trim(rel, "/")}
}

// remember records e as served now under k.
func (g *readyGrace) remember(k readyGraceKey, e *ReadyEntry) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if _, ok := g.files[k]; !ok && len(g.files) >= readyGraceMax {
		g.prune(now)
		if len(g.files) >= readyGraceMax {
			var oldest readyGraceKey
			first := true
			for key, v := range g.files {
				if first || v.lastServed.Before(g.files[oldest].lastServed) {
					oldest, first = key, false
				}
			}
			delete(g.files, oldest)
		}
	}
	g.files[k] = readyGraceEntry{entry: *e, lastServed: now}
}

// recall returns the entry served under k within readyGraceWindow.
func (g *readyGrace) recall(k readyGraceKey) (*ReadyEntry, bool) {
	if g == nil {
		return nil, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.files[k]
	if !ok {
		return nil, false
	}
	if g.now().Sub(v.lastServed) >= readyGraceWindow {
		delete(g.files, k)
		return nil, false
	}
	e := v.entry
	return &e, true
}

// prune drops every expired entry. Callers hold g.mu.
func (g *readyGrace) prune(now time.Time) {
	for k, v := range g.files {
		if now.Sub(v.lastServed) >= readyGraceWindow {
			delete(g.files, k)
		}
	}
}

// lookupReady resolves a /ready path, below the scoped prefix, to its tree
// node. A path outside the tree is errNotFound; a failed tree build is
// returned unchanged.
func (i *instance) lookupReady(ctx context.Context, rel string) (*readyNode, error) {
	ctx, span := startWebDAVSpan(ctx, "webdav.ready.lookup", attribute.String("webdav.lookup", "tree"))
	defer span.End()
	node, err := i.readyTree.get(ctx, i.ready)
	if err != nil {
		markWebDAVErr(span, err)
		return nil, err
	}
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) == 1 && parts[0] == "" {
		parts = nil
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || !node.dir {
			return nil, errNotFound
		}
		next := node.child(part)
		if next == nil {
			return nil, errNotFound
		}
		node = next
	}
	return node, nil
}

func (i *instance) serveReady(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, device frontend.Device, credential string) {
	ctx, span := startWebDAVSpan(r.Context(), "webdav.ready.route", attribute.String("http.request.method", r.Method))
	defer span.End()
	r = r.WithContext(ctx)
	branch := func(name string) { span.SetAttributes(attribute.String("webdav.ready.branch", name)) }
	rel := strings.TrimPrefix(r.URL.Path, ReadyPrefix)
	key := graceKeyFor(viewer, credential, rel)
	node, err := i.lookupReady(ctx, rel)
	if errors.Is(err, errNotFound) && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if e, ok := i.readyGrace.recall(key); ok {
			// The tree dropped a file this viewer was served moments ago
			// (decayed mid-play). Keep serving the remembered release.
			branch("grace")
			if i.host.Log != nil {
				i.host.Log.Debug("WebDAV served a recently listed /ready file after the tree dropped it", "release_ref", logredact.Fingerprint(e.ReleaseID))
			}
			i.readyFile(w, r, viewer, device, credential, key, e)
			return
		}
	}
	if errors.Is(err, errNotFound) {
		branch("not_found")
		http.NotFound(w, r)
		return
	}
	if err != nil {
		branch("tree_unavailable")
		markWebDAVErr(span, err)
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	if node.dir && node.name == "" {
		node = &readyNode{name: "ready", dir: true, children: node.children}
	}
	switch r.Method {
	case "PROPFIND":
		branch("propfind")
		i.readyPropfind(w, r, node)
		return
	case http.MethodGet, http.MethodHead:
	default:
		branch("method_not_allowed")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if node.dir {
		branch("dir")
		http.Error(w, "Not a file", http.StatusMethodNotAllowed)
		return
	}
	branch("file")
	i.readyFile(w, r, viewer, device, credential, key, node.entry)
}

func readyProp(href string, n *readyNode) davResponse {
	u := url.URL{Path: href}
	if n.dir && !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	props := davProp{Display: n.name}
	if n.dir {
		props.Resource.Collection = &struct{}{}
	} else {
		size := n.entry.Size
		props.Size = &size
		props.ContentType = "application/octet-stream"
		props.ETag = readyETag(n.entry)
		props.LastModified = n.entry.CheckedAt.UTC().Format(http.TimeFormat)
	}
	return davResponse{Href: u.EscapedPath(), Propstat: davPropstat{Prop: props, Status: "HTTP/1.1 200 OK"}}
}

func (i *instance) readyPropfind(w http.ResponseWriter, r *http.Request, node *readyNode) {
	depth := r.Header.Get("Depth")
	if depth != "0" && depth != "1" {
		http.Error(w, "Depth not supported", http.StatusForbidden)
		return
	}
	fwdPrefix := ""
	if origin, ok := i.host.Origin(r); ok {
		fwdPrefix = origin.Prefix
	}
	href := clientnet.JoinPrefix(fwdPrefix, "/webdav") + r.URL.Path
	result := davMulti{XMLNS: "DAV:", Responses: []davResponse{readyProp(href, node)}}
	if depth == "1" && node.dir {
		base := strings.TrimRight(href, "/")
		for _, c := range node.children {
			result.Responses = append(result.Responses, readyProp(base+"/"+c.name, c))
		}
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write([]byte(xml.Header))
	_ = xml.NewEncoder(w).Encode(result)
}

// etagListMatch reports whether an If-None-Match / If-Match list matches
// etag. weak selects the weak comparison (If-None-Match).
func etagListMatch(list, etag string, weak bool) bool {
	for _, raw := range strings.Split(list, ",") {
		tag := strings.TrimSpace(raw)
		if tag == "*" {
			return true
		}
		if weak {
			tag = strings.TrimPrefix(tag, "W/")
		} else if strings.HasPrefix(tag, "W/") {
			continue
		}
		if tag == etag {
			return true
		}
	}
	return false
}

type byteRange struct{ start, end int64 } // inclusive

var errUnsatisfiable = errors.New("range not satisfiable")

// parseRange parses a single "bytes=" range. ok is false when the header
// should be ignored (absent, malformed, other unit or several ranges).
func parseRange(header string, size int64) (byteRange, bool, error) {
	spec, found := strings.CutPrefix(header, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return byteRange{}, false, nil
	}
	first, last, found := strings.Cut(strings.TrimSpace(spec), "-")
	if !found {
		return byteRange{}, false, nil
	}
	if first == "" {
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n < 0 {
			return byteRange{}, false, nil
		}
		if n == 0 || size == 0 {
			return byteRange{}, true, errUnsatisfiable
		}
		n = min(n, size)
		return byteRange{start: size - n, end: size - 1}, true, nil
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 {
		return byteRange{}, false, nil
	}
	end := size - 1
	if last != "" {
		e, err := strconv.ParseInt(last, 10, 64)
		if err != nil || e < start {
			return byteRange{}, false, nil
		}
		end = min(e, size-1)
	}
	if start >= size {
		return byteRange{}, true, errUnsatisfiable
	}
	return byteRange{start: start, end: end}, true, nil
}

func (i *instance) readyFile(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, device frontend.Device, credential string, key readyGraceKey, e *ReadyEntry) {
	etag := readyETag(e)
	modified := e.CheckedAt.UTC().Truncate(time.Second)
	lastModified := modified.Format(http.TimeFormat)
	validators := func() {
		h := w.Header()
		h.Set("Accept-Ranges", "bytes")
		h.Set("ETag", etag)
		h.Set("Last-Modified", lastModified)
		h.Set("Content-Type", "application/octet-stream")
	}

	// RFC 9110 §13.2.2 precondition order.
	if im := r.Header.Get("If-Match"); im != "" {
		if !etagListMatch(im, etag, false) {
			validators()
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
	} else if ius := r.Header.Get("If-Unmodified-Since"); ius != "" {
		if t, err := http.ParseTime(ius); err == nil && modified.After(t) {
			validators()
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
	}
	if inm := r.Header.Get("If-None-Match"); inm != "" {
		if etagListMatch(inm, etag, true) {
			validators()
			w.WriteHeader(http.StatusNotModified)
			return
		}
	} else if ims := r.Header.Get("If-Modified-Since"); ims != "" {
		if t, err := http.ParseTime(ims); err == nil && !modified.After(t) {
			validators()
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	rng, ranged, rerr := parseRange(r.Header.Get("Range"), e.Size)
	if ranged {
		if ir := r.Header.Get("If-Range"); ir != "" {
			if strings.HasPrefix(ir, `"`) || strings.HasPrefix(ir, "W/") {
				ranged = ir == etag // strong comparison only
			} else if t, err := http.ParseTime(ir); err != nil || !t.Equal(modified) {
				ranged = false
			}
		}
	}
	if ranged && rerr != nil {
		validators()
		w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(e.Size, 10))
		http.Error(w, "Range Not Satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	// The file is being served: remember it for the grace window.
	i.readyGrace.remember(key, e)

	if r.Method == http.MethodHead {
		validators()
		if ranged {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rng.start, rng.end, e.Size))
			w.Header().Set("Content-Length", strconv.FormatInt(rng.end-rng.start+1, 10))
			w.WriteHeader(http.StatusPartialContent)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(e.Size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}

	if ranged && rng.end-rng.start+1 <= maxCachedRange {
		if buf, ok := i.readyCached(r.Context(), e, rng); ok {
			trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("webdav.ready.file", "probe_cache"))
			validators()
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rng.start, rng.end, e.Size))
			w.Header().Set("Content-Length", strconv.Itoa(len(buf)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(buf)
			return
		}
	}
	trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("webdav.ready.file", "stream"))
	i.readyStream(w, r, viewer, device, credential, e)
}

// readyCached serves rng entirely from the ProbeBlobs head/tail windows. It
// never fetches upstream: ok is false when any byte is outside the cache.
func (i *instance) readyCached(ctx context.Context, e *ReadyEntry, rng byteRange) ([]byte, bool) {
	win, err := i.ready.OpenHeadTail(ctx, e.ReleaseID, e.Size)
	if err != nil || win == nil {
		return nil, false
	}
	defer win.Close()
	buf := make([]byte, rng.end-rng.start+1)
	n, cacheOnly, err := win.ReadThrough(ctx, buf, rng.start, nil)
	if err != nil || !cacheOnly || n != len(buf) {
		return nil, false
	}
	return buf, true
}

// readyStream hands bytes outside the probe cache to the lazy playback path
// for the entry's catalogue item, pinned to the exact validated release whose
// size and ETag the tree advertised: no fresh search, and never a release of
// another size (which would make the client's ranges unsatisfiable).
func (i *instance) readyStream(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, device frontend.Device, credential string, e *ReadyEntry) {
	ctx, span := startWebDAVSpan(r.Context(), "webdav.ready.stream", attribute.Bool("webdav.show", e.Show))
	defer span.End()
	r = r.WithContext(ctx)
	key := e.Key
	if e.Show {
		k, err := i.episodeKey(ctx, viewer, device, e)
		if err != nil {
			markWebDAVErr(span, err)
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
			return
		}
		key = k
	}
	i.streamItem(w, r, viewer, readyDevice(device, e), credential, key, e.ReleaseID)
}

// readyDevice scopes the playback device to one ready file. Every request in
// a mount shares one app password, so the connection-level device ID would
// be the same for every file, and the broker keeps one playback session per
// device: two concurrent files would evict each other. Range requests for
// the same file keep the same ID and reuse the warm session. The caller's
// device is a value, so other /webdav paths are unaffected.
func readyDevice(device frontend.Device, e *ReadyEntry) frontend.Device {
	id := e.ReleaseID
	if id == "" {
		id = fmt.Sprintf("%d-s%de%d", e.Key, e.Season, e.Episode)
	}
	sum := sha256.Sum256([]byte(id))
	device.ID += "-" + hex.EncodeToString(sum[:6])
	return device
}

// episodeKey maps a ready episode to its catalogue key by walking the show's
// seasons with Experience.Children. It is the episode lookup's span.
func (i *instance) episodeKey(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, e *ReadyEntry) (frontend.RatingKey, error) {
	ctx, span := startWebDAVSpan(ctx, "webdav.ready.lookup", attribute.String("webdav.lookup", "episode"))
	defer span.End()
	key, err := i.findEpisodeKey(ctx, viewer, device, e)
	markWebDAVErr(span, err)
	return key, err
}

func (i *instance) findEpisodeKey(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, e *ReadyEntry) (frontend.RatingKey, error) {
	if i.host.Experience == nil {
		return 0, errNotFound
	}
	list := func(key frontend.RatingKey) ([]frontend.Title, error) {
		var out []frontend.Title
		for offset := 0; offset < 100000; {
			page, err := i.host.Experience.Children(ctx, viewer, device, key, frontend.ItemQuery{Offset: offset, Limit: 500})
			if err != nil {
				return nil, err
			}
			out = append(out, page.Items...)
			offset += len(page.Items)
			if offset >= page.Total || len(page.Items) == 0 {
				break
			}
		}
		return out, nil
	}
	seasons, err := list(e.Key)
	if err != nil {
		return 0, err
	}
	for _, s := range seasons {
		if string(s.Type) == "episode" && s.Season == e.Season && s.Episode == e.Episode {
			return s.Key, nil
		}
		if string(s.Type) != "season" || s.Season != e.Season {
			continue
		}
		eps, err := list(s.Key)
		if err != nil {
			return 0, err
		}
		for _, ep := range eps {
			if string(ep.Type) == "episode" && ep.Episode == e.Episode {
				return ep.Key, nil
			}
		}
	}
	return 0, errNotFound
}

// readyAllowed reports whether viewer may use the /ready tree: only the
// owner/admin acting as themselves, never a delegated or regular viewer.
func readyAllowed(viewer *frontend.Viewer) bool {
	return viewer != nil && viewer.IsOwner && !viewer.Delegated
}

// isReadyPath reports whether p (already stripped of /webdav) is in the
// /ready tree.
func isReadyPath(p string) bool {
	return p == ReadyPrefix || strings.HasPrefix(p, ReadyPrefix+"/")
}
