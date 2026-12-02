package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

// configSections maps URL section identities to JSON field names on Config.
// Account section names below select persisted fields, not frontend behavior.
var configSections = map[string]string{
	"vela":         "vela",
	"posters":      "posters",
	"plexservers":  "plexServers",
	"availability": "availability",
	"downloads":    "downloads",
	"extras":       "extras",
	"personalize":  "personalize",
	"markers":      "markers", "server": "server", "plex": "plex", "usenet": "usenet", "indexers": "indexers",
	"cache": "cache", "catalog": "catalog", "resolver": "resolver", "quality": "quality",
	"transcode": "transcode", "trakt": "trakt", "simkl": "simkl", "opensubtitles": "openSubtitles",
	"openSubtitles": "openSubtitles", "subdl": "subdl", "subsource": "subsource", "llm": "llm", "updates": "updates", "spike": "spike",
	"debrid": "debrid", "indexerSites": "indexerSites", "outbound": "outbound", "clients": "clients",
	"clientIdentity": "clientIdentity", "livetv": "liveTV", "mdblist": "mdblist",
}

func (h *Handler) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"config": effectiveRedacted(h.deps.Config.Get()),
	})
}

var errConfigValidation = errors.New("invalid configuration")

// saveConfig builds and validates the candidate against the same snapshot it
// replaces. Cluster conflict retries call prepare again with the latest state.
func (h *Handler) saveConfig(prepare func(config.Config) (config.Config, []FieldError, error), plexFields map[string]json.RawMessage, requestPlex *config.Plex, bumpPosters func(config.Config, config.Config) bool) ([]FieldError, error) {
	var errs []FieldError
	var prevCatalog, nextCatalog config.Catalog
	var indexersChanged bool
	err := h.persistConfig(func(c *config.Config) error {
		prev := *c
		next, prepareErrs, err := prepare(prev)
		if err != nil {
			return err
		}
		errs = prepareErrs
		if len(errs) == 0 {
			errs = validateEnvironmentLocks(next, prev)
		}
		if len(errs) == 0 {
			config.AssignRuleIDs(&next.Quality)
			errs = ValidateConfig(next)
			if h.deps.ValidateExtra != nil {
				errs = append(errs, h.deps.ValidateExtra(next)...)
			}
		}
		if len(errs) > 0 {
			return errConfigValidation
		}
		rollPosters := bumpPosters(next, prev)
		keepMachine, keepClient := c.Server.MachineIdentifier, c.Plex.ClientIdentifier
		livePlex := c.Plex
		oldPlex := livePlex
		if requestPlex != nil {
			oldPlex = *requestPlex
		}
		// An omitted field or a redacted token represents no identity edit.
		// Unchanged snapshot values also must not undo a concurrent claim.
		_, claimProvided := plexFields["claimed"]
		if !claimProvided {
			next.Plex.Claimed = livePlex.Claimed
		}
		// Older unclaimed documents contain empty identity values. Treat those
		// as stale when they omit claimed and a claim now exists; explicit
		// unclaim or a new nonempty account value remains an owner edit.
		staleEmptyIdentity := !claimProvided && livePlex.Claimed && next.Plex.Token == ""
		if raw, ok := plexFields["token"]; !ok || isRedactedJSON(raw) || staleEmptyIdentity || next.Plex.Token == oldPlex.Token {
			next.Plex.Token = livePlex.Token
		}
		if _, ok := plexFields["ownerplexid"]; !ok || (staleEmptyIdentity && next.Plex.OwnerPlexID == 0) || next.Plex.OwnerPlexID == oldPlex.OwnerPlexID {
			next.Plex.OwnerPlexID = livePlex.OwnerPlexID
		}
		if _, ok := plexFields["ownerusername"]; !ok || (staleEmptyIdentity && next.Plex.OwnerUsername == "") || next.Plex.OwnerUsername == oldPlex.OwnerUsername {
			next.Plex.OwnerUsername = livePlex.OwnerUsername
		}
		// The database is node-local and chosen at startup (config file or
		// ETHER_DATABASE_URL); the admin API shows it redacted, never edits it.
		keepDatabase := c.Database
		next.Server.PortExplicit = c.Server.PortExplicit || next.Server.Port != c.Server.Port
		// Setup completion gates tokenless local-network access
		// (requireAuth) and changes only through /api/setup/complete: a
		// config document loaded before setup finished must not clear it.
		keepSetup := c.SetupComplete
		keepExtrasMigrated := c.Extras.DefaultOnMigrated
		keepMigratedRules := c.Quality.MigratedRules
		keepPosterGen := c.Posters.Generation
		preserveQualityMigration(&next.Quality, c.Quality)
		*c = next
		c.Database = keepDatabase
		c.SetupComplete = keepSetup
		c.Extras.DefaultOnMigrated = keepExtrasMigrated || c.Extras.DefaultOnMigrated
		if keepMigratedRules > c.Quality.MigratedRules {
			c.Quality.MigratedRules = keepMigratedRules
		}
		if rollPosters {
			c.Posters.Generation = keepPosterGen + 1
		} else {
			c.Posters.Generation = keepPosterGen
		}
		if keepMachine != "" {
			c.Server.MachineIdentifier = keepMachine
		}
		if keepClient != "" {
			c.Plex.ClientIdentifier = keepClient
		}
		prevCatalog, nextCatalog = prev.Catalog, next.Catalog
		indexersChanged = !reflect.DeepEqual(prev.Indexers, next.Indexers) || !reflect.DeepEqual(prev.Prowlarr, next.Prowlarr)
		return nil
	})
	if errors.Is(err, errConfigValidation) {
		return errs, nil
	}
	if err != nil {
		return nil, err
	}
	if h.deps.CatalogBarsChanged != nil &&
		(prevCatalog.MinPopularity != nextCatalog.MinPopularity || prevCatalog.MinVotes != nextCatalog.MinVotes) {
		h.deps.CatalogBarsChanged(prevCatalog, nextCatalog)
	}
	if indexersChanged && h.deps.AIOLibrary != nil && h.deps.AIOLibrary.Store != nil {
		if n, rerr := h.deps.AIOLibrary.Store.ReleaseBudgetDeferred(context.Background()); rerr != nil {
			h.log.Warn("admin: release budget-deferred jobs on config update", "err", rerr)
		} else if n > 0 {
			h.aiolibWakeWorker()
		}
	}
	return nil, nil
}

func validateEnvironmentLocks(next, prev config.Config) []FieldError {
	var errs []FieldError
	if tmdb.EnvKey() != "" && next.Catalog.TMDBKey != prev.Catalog.TMDBKey {
		errs = append(errs, FieldError{"catalog.tmdbKey", "set by environment (" + tmdb.APIKeyEnv + ")"})
	}
	if tvdb.EnvKey() != "" && next.Catalog.TVDBKey != prev.Catalog.TVDBKey {
		errs = append(errs, FieldError{"catalog.tvdbKey", "set by environment (" + tvdb.APIKeyEnv + ")"})
	}
	if env, _ := config.EnvTrustedProxies(); env != nil && !slices.Equal(next.Server.TrustedProxyCIDRs, prev.Server.TrustedProxyCIDRs) {
		errs = append(errs, FieldError{"server.trustedProxyCIDRs", "set by environment (" + config.TrustedProxiesEnv + ")"})
	}
	return errs
}

func (h *Handler) persistConfig(edit func(*config.Config) error) error {
	if err := h.deps.Config.Update(edit); err != nil {
		return err
	}
	h.log.Info("admin: config updated")
	return nil
}

// Provenance and the notice timestamp belong to the migration. Only the
// dismissal can be changed by a config write.
func preserveQualityMigration(next *config.Quality, current config.Quality) {
	origins := make(map[string]*config.QualityRuleOrigin)
	for _, rule := range current.Rules {
		if rule.From != nil {
			origins[rule.ID] = rule.From
		}
	}
	for i := range next.Rules {
		next.Rules[i].From = origins[next.Rules[i].ID]
	}
	requested := next.MigrationNote
	next.MigrationNote = nil
	if current.MigrationNote != nil {
		note := *current.MigrationNote
		if requested != nil && requested.At.Equal(note.At) && requested.Dismissed {
			note.Dismissed = true
		}
		next.MigrationNote = &note
		next.RulesMigrationNote = !note.Dismissed
	}
}

func postersEqual(a, b config.Posters) bool {
	if (a.OwnerEnabled == nil) != (b.OwnerEnabled == nil) {
		return false
	}
	if a.OwnerEnabled != nil && *a.OwnerEnabled != *b.OwnerEnabled {
		return false
	}
	a.OwnerEnabled, b.OwnerEnabled = nil, nil
	a.Generation, b.Generation = 0, 0
	return a == b
}

func (h *Handler) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	// Distinguish explicit identity edits from values echoed by a request
	// that was already in flight when another operation claimed the server.
	requestPlex := h.deps.Config.Read().Plex
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes || len(body) == 0 {
		writeError(w, http.StatusBadRequest, "bad_json", "could not read request body")
		return
	}
	var submitted config.Config
	document := body
	if err := strictDecode(body, &submitted); err != nil {
		// Accept the {"config": {...}} envelope the GET returns.
		var env struct {
			Config config.Config `json:"config"`
		}
		if err2 := strictDecode(body, &env); err2 != nil {
			writeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		document = nil
	}
	// A full document may come from an older client that does not know the
	// claim field. Only an explicit false is an instruction to unclaim.
	if err := rejectDuplicateKeys(body, "config", "plex"); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(body, &fields)
	for key, envelope := range fields {
		if strings.EqualFold(key, "config") {
			if err := rejectDuplicateKeys(envelope, "plex"); err != nil {
				writeError(w, http.StatusBadRequest, "bad_json", err.Error())
				return
			}
			document = envelope
			fields = nil
			_ = json.Unmarshal(envelope, &fields)
			break
		}
	}
	var plexRaw json.RawMessage
	hasPlex := false
	for key, value := range fields {
		if strings.EqualFold(key, "plex") {
			if hasPlex {
				writeError(w, http.StatusBadRequest, "bad_json", "duplicate plex field")
				return
			}
			plexRaw, hasPlex = value, true
		}
	}
	present := false
	if hasPlex {
		var err error
		present, err = validatePlexClaimInput(plexRaw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
	}
	hasCache, hasPlexServers := false, false
	for field := range fields {
		hasCache = hasCache || strings.EqualFold(field, "cache")
		hasPlexServers = hasPlexServers || strings.EqualFold(field, "plexServers")
	}
	errs, err := h.saveConfig(func(prev config.Config) (config.Config, []FieldError, error) {
		var candidate config.Config
		if len(document) != 0 {
			if err := json.Unmarshal(document, &candidate); err != nil {
				return config.Config{}, nil, err
			}
		}
		if !hasPlexServers {
			candidate.PlexServers = prev.PlexServers
		}
		if !present {
			candidate.Plex.Claimed = prev.Plex.Claimed
		}
		candidate, errs := UnredactConfig(candidate, prev)
		candidate.Availability.ApplyMode()
		// GET returns effective cache settings. An omitted cache policy
		// preserves the node-local and shared policies at commit time.
		if hasCache {
			candidate.SetCachePolicy(candidate.Cache)
		} else {
			candidate.Cache, candidate.SharedCache = prev.Cache, prev.SharedCache
		}
		return candidate, errs, nil
	}, identityFields(plexRaw), &requestPlex, func(next, prev config.Config) bool {
		return !postersEqual(next.Posters, prev.Posters)
	})
	switch {
	case err != nil:
		h.log.Error("admin: save config", "err", err)
		writeError(w, http.StatusInternalServerError, "save_failed", "could not save configuration")
	case len(errs) > 0:
		writeValidationError(w, errs)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"config": effectiveRedacted(h.deps.Config.Get())})
	}
}

// strictDecode decodes one JSON document rejecting unknown fields.
func strictDecode(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errBadJSON
	}
	return nil
}

func (h *Handler) handleGetSection(w http.ResponseWriter, r *http.Request) {
	field, ok := configSections[r.PathValue("section")]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_section", "no such config section")
		return
	}
	raw, err := json.Marshal(effectiveRedacted(h.deps.Config.Get()))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not encode config")
		return
	}
	var all map[string]json.RawMessage
	_ = json.Unmarshal(raw, &all)
	out := map[string]any{"section": field, "value": json.RawMessage(all[field])}
	if field == "clientIdentity" {
		out["defaultUserAgent"] = config.DefaultUserAgent()
	}
	writeJSON(w, http.StatusOK, out)
}

// handlePutSection replaces (PUT) or patches (PATCH) one section. Both
// verbs decode the body onto the current section value, so omitted fields
// keep their stored values — a full replace is achieved by sending every
// field, a patch by sending only the changed ones.
func (h *Handler) handlePutSection(w http.ResponseWriter, r *http.Request) {
	field, ok := configSections[r.PathValue("section")]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_section", "no such config section")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes {
		writeError(w, http.StatusBadRequest, "bad_json", "could not read request body")
		return
	}
	// Reject ambiguous envelope keys before decoding into a map.
	if err := rejectDuplicateKeys(body, "value"); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	// Accept {"value": {...}} envelope too.
	var probe map[string]json.RawMessage
	if json.Unmarshal(body, &probe) == nil {
		if v, has := probe["value"]; has && len(probe) == 1 {
			body = v
		}
	}
	if field == "plex" {
		if _, err := validatePlexClaimInput(body); err != nil {
			writeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
	}
	var identity map[string]json.RawMessage
	if field == "plex" {
		identity = identityFields(body)
	}
	var badSection *configSectionInputError
	errs, err := h.saveConfig(func(prev config.Config) (config.Config, []FieldError, error) {
		next, fieldErrors, err := mergeConfigSection(prev, field, body)
		badSection = nil
		errors.As(err, &badSection)
		return next, fieldErrors, err
	}, identity, nil, func(_, _ config.Config) bool { return field == "posters" })
	switch {
	case badSection != nil:
		writeError(w, http.StatusBadRequest, "bad_json", badSection.Error())
	case err != nil:
		h.log.Error("admin: save config section", "section", field, "err", err)
		writeError(w, http.StatusInternalServerError, "save_failed", "could not save configuration")
	case len(errs) > 0:
		writeValidationError(w, errs)
	default:
		raw, _ := json.Marshal(effectiveRedacted(h.deps.Config.Get()))
		var out map[string]json.RawMessage
		_ = json.Unmarshal(raw, &out)
		writeJSON(w, http.StatusOK, map[string]any{"section": field, "value": json.RawMessage(out[field])})
	}
}

type configSectionInputError struct{ error }

func mergeConfigSection(prev config.Config, field string, body []byte) (config.Config, []FieldError, error) {
	// Merge onto the redacted config: a stored secret the patch leaves out
	// then comes back as a placeholder and is restored only if still bound
	// to its destination (UnredactConfig), so a patch that repoints an
	// endpoint cannot carry the old secret along by omitting it.
	prevRaw, err := json.Marshal(effectiveRedacted(prev))
	if err != nil {
		return config.Config{}, nil, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(prevRaw, &all); err != nil {
		return config.Config{}, nil, err
	}
	merged, err := mergeSection(all[field], body)
	if err != nil {
		return config.Config{}, nil, &configSectionInputError{err}
	}
	if field == "quality" {
		merged = mergeQualitySync(all[field], merged)
	}
	all[field] = merged
	mergedAll, _ := json.Marshal(all)
	var next config.Config
	if err := json.Unmarshal(mergedAll, &next); err != nil {
		return config.Config{}, nil, &configSectionInputError{fmt.Errorf("section value does not match the config schema: %w", err)}
	}
	if field == "catalog" {
		var edit struct {
			Key      string `json:"tmdbKey"`
			Disabled *bool  `json:"tmdbDisabled"`
		}
		// A newly submitted key enables TMDB unless the same edit turns it off.
		if tmdb.EnvKey() == "" && json.Unmarshal(body, &edit) == nil && edit.Disabled == nil && strings.TrimSpace(edit.Key) != "" && !isRedacted(edit.Key) {
			next.Catalog.TMDBDisabled = false
		}
	}
	next, perrs := UnredactConfig(next, prev)
	if len(perrs) > 0 {
		return config.Config{}, perrs, nil
	}
	if field == "availability" {
		next.Availability.ApplyMode()
	}
	if field == "cache" {
		next.SetCachePolicy(next.Cache)
	} else {
		next.Cache, next.SharedCache = prev.Cache, prev.SharedCache
	}
	return next, nil, nil
}

// Reject null and duplicate spellings: JSON null decoded into a bool would
// otherwise silently become false and release the device.
func validatePlexClaimInput(raw json.RawMessage) (bool, error) {
	if err := rejectDuplicateKeys(raw, "claimed"); err != nil {
		return false, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return false, errors.New("plex configuration must be an object")
	}
	seen := false
	for key, value := range fields {
		if !strings.EqualFold(key, "claimed") {
			continue
		}
		if key != "claimed" {
			return false, errors.New("plex claimed field must use canonical spelling")
		}
		if seen {
			return false, errors.New("duplicate plex claimed field")
		}
		seen = true
		if string(bytes.TrimSpace(value)) != "true" && string(bytes.TrimSpace(value)) != "false" {
			return false, errors.New("plex claimed must be a boolean")
		}
	}
	return seen, nil
}

// rejectDuplicateKeys inspects object members before map decoding loses duplicates.
func rejectDuplicateKeys(raw []byte, keys ...string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil
	} // schema validation handles non-objects
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := t.(string)
		if !ok {
			return errBadJSON
		}
		for _, target := range keys {
			if strings.EqualFold(key, target) {
				if seen[target] {
					return errors.New("duplicate " + target + " field")
				}
				seen[target] = true
			}
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

func identityFields(raw []byte) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	out := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		out[strings.ToLower(k)] = v
	}
	return out
}

func isRedactedJSON(raw json.RawMessage) bool {
	var value string
	return json.Unmarshal(raw, &value) == nil && isRedacted(value)
}

// mergeSection overlays patch onto current: for objects the patch keys win
// with unspecified keys preserved; arrays/scalars are replaced wholesale.
func mergeSection(current, patch json.RawMessage) (json.RawMessage, error) {
	var curObj, patchObj map[string]json.RawMessage
	if json.Unmarshal(patch, &patchObj) != nil || json.Unmarshal(current, &curObj) != nil {
		// Not both objects: replace (validates on decode into Config).
		var probe any
		if err := json.Unmarshal(patch, &probe); err != nil {
			return nil, err
		}
		return patch, nil
	}
	for k, v := range patchObj {
		curObj[k] = v
	}
	return json.Marshal(curObj)
}

// mergeQualitySync keeps server-owned run state when a settings form patches
// only enabled/interval. mergeSection is shallow, so without this a sync
// form save would erase lastRun/lastError and make the next check due.
func mergeQualitySync(current, merged json.RawMessage) json.RawMessage {
	var cur, next map[string]json.RawMessage
	if json.Unmarshal(current, &cur) != nil || json.Unmarshal(merged, &next) != nil {
		return merged
	}
	curSync, curOK := cur["sync"]
	nextSync, nextOK := next["sync"]
	if !curOK || !nextOK {
		return merged
	}
	var cs, ns map[string]json.RawMessage
	if json.Unmarshal(curSync, &cs) != nil || json.Unmarshal(nextSync, &ns) != nil {
		return merged
	}
	// Run state belongs to the server even when a stale form sends it back.
	for _, k := range []string{"lastRun", "lastError"} {
		if v, ok := cs[k]; ok {
			ns[k] = v
		} else {
			delete(ns, k)
		}
	}
	for k, v := range cs {
		if _, ok := ns[k]; !ok {
			ns[k] = v
		}
	}
	if b, err := json.Marshal(ns); err == nil {
		next["sync"] = b
	}
	if b, err := json.Marshal(next); err == nil {
		return b
	}
	return merged
}

func effectiveRedacted(c config.Config) config.Config {
	c.Cache = c.EffectiveCache()
	return RedactConfig(c)
}
