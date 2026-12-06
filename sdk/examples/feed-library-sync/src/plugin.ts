// Feed Library Sync: keeps Ether libraries filled from MDBList, Trakt and
// TMDB Discover feeds.
//
// Each run fetches every enabled feed (errors stay inside the feed), makes
// sure the target library exists (libraries.ensure), skips titles Ether
// already monitors for that library (one aiolib.monitors.list per run) and
// upserts the rest (aiolib.monitors.upsert). It is additive only: it never
// deletes a monitor or a library member, and it never talks to Sonarr or
// Radarr. The last run's per-feed summary is kept in plugin KV.

declare const ether: any;

type MediaType = "movie" | "show";
type Source = "mdblist" | "trakt" | "tmdb_discover";

interface Feed {
  name: string;
  enabled: boolean;
  source: Source;
  url: string;
  media_type: MediaType;
  target_library: string;
  target_library_id: number;
  quality_profile: string;
  monitor_mode: string;
  tags: string[];
  origin_countries: string;
  language: string;
  min_rating: number;
  min_votes: number;
  released_within_days: number;
  aired_within_days: number;
  year_from: number;
  year_to: number;
  sort_by: string;
  exclude_genres: string;
  max_items: number;
}

interface Item {
  tmdb: number;
  tvdb: number;
  title: string;
  year: number;
}

interface FeedSummary {
  feed: string;
  library: string;
  fetched: number;
  added: number;
  attached: number;
  skipped: number;
  deferred: number;
  errors: string[];
}

interface Summary {
  at: string;
  trigger: string;
  feeds: FeedSummary[];
  error?: string;
}

interface Monitor {
  tags: string[];
}

export const KV_LAST_RUN = "state:last_run_at";
export const KV_SUMMARY = "state:last_summary";

const DEFAULT_INTERVAL_HOURS = 12;
const DEFAULT_MAX_ITEMS = 50;
const HARD_MAX_ITEMS = 2000;
const MAX_FEEDS = 50;
const MAX_UPSERTS_PER_RUN = 2500;

const ALLOWED_TMDB_SORTS = new Set([
  "popularity.desc",
  "vote_count.desc",
  "vote_average.desc",
  "primary_release_date.desc",
  "first_air_date.desc",
  "revenue.desc",
]);
const MAX_ERRORS_PER_FEED = 10;
const ITEM_ERROR_ABORT = 5;
const TIMEOUT_MS = 25000;

// ---- small helpers -------------------------------------------------------

function ok(body: unknown) {
  return { status: 200, body };
}

function fail(status: number, code: string, message: string) {
  return { status, body: { error: { code, message } } };
}

function parseBody(body: unknown): Record<string, any> {
  if (body && typeof body === "object") return body as Record<string, any>;
  if (typeof body === "string" && body.trim()) {
    try {
      const v = JSON.parse(body);
      if (v && typeof v === "object") return v;
    } catch (_) {
      /* fall through */
    }
  }
  return {};
}

function errMsg(err: unknown): string {
  const m = err instanceof Error ? err.message : String(err);
  return m.length > 240 ? m.slice(0, 240) : m;
}

function errCode(err: unknown): string {
  return String((err as any)?.code || "");
}

function isFatal(err: unknown): boolean {
  const c = errCode(err);
  return c === "permission_denied" || c === "unavailable" || c === "aborted";
}

function num(v: unknown, fallback: number): number {
  const n = typeof v === "number" ? v : parseFloat(String(v ?? ""));
  return isFinite(n) ? n : fallback;
}

function str(v: unknown): string {
  return typeof v === "string" ? v.trim() : v == null ? "" : String(v).trim();
}

function q(v: string | number): string {
  return encodeURIComponent(String(v));
}

function slug(s: string): string {
  return s
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 40);
}

function normTag(t: string): string {
  return t.trim().toLowerCase();
}

function secret(name: string): string {
  try {
    return str(ether.secret.get(name));
  } catch (_) {
    return "";
  }
}

// URLs in messages never carry the query string, which can hold an API key.
function safeURL(url: string): string {
  return url.split("?")[0];
}

function listOf(v: unknown): string[] {
  if (Array.isArray(v)) return v.map(str).filter(Boolean);
  const s = str(v);
  return s ? s.split(/[,|]/).map((x) => x.trim()).filter(Boolean) : [];
}

// ---- feed configuration --------------------------------------------------

export function parseFeedEntry(raw: unknown, index: number): { feed?: Feed; error?: string } {
  const label = `feed ${index + 1}`;
  let o: any = raw;
  if (typeof raw === "string") {
    const s = raw.trim();
    if (!s) return {};
    try {
      o = JSON.parse(s);
    } catch (_) {
      return { error: `${label}: not valid JSON` };
    }
  }
  if (!o || typeof o !== "object" || Array.isArray(o)) {
    return { error: `${label}: must be a JSON object` };
  }
  const source = str(o.source) as Source;
  if (source !== "mdblist" && source !== "trakt" && source !== "tmdb_discover") {
    return { error: `${label}: source must be mdblist, trakt or tmdb_discover` };
  }
  const media = str(o.media_type || "movie").toLowerCase();
  if (media !== "movie" && media !== "show") {
    return { error: `${label}: media_type must be movie or show` };
  }
  const library = str(o.target_library);
  const libraryID = Math.floor(num(o.target_library_id, 0));
  if (!library && libraryID <= 0) {
    return { error: `${label}: target_library is required` };
  }
  if (library.length > 200) return { error: `${label}: target_library is too long` };
  const url = str(o.url);
  if (source !== "tmdb_discover" && !url) {
    return { error: `${label}: url is required for ${source}` };
  }
  const name = str(o.name) || `${source} ${index + 1}`;
  const feed: Feed = {
    name: name.slice(0, 80),
    enabled: o.enabled !== false,
    source,
    url,
    media_type: media as MediaType,
    target_library: library,
    target_library_id: libraryID > 0 ? libraryID : 0,
    quality_profile: str(o.quality_profile),
    monitor_mode: str(o.monitor_mode),
    tags: listOf(o.tags).map(normTag),
    origin_countries: listOf(o.origin_countries).map((c) => c.toUpperCase()).join("|"),
    language: str(o.language).toLowerCase(),
    min_rating: num(o.min_rating, 0),
    min_votes: Math.floor(num(o.min_votes, 0)),
    released_within_days: Math.floor(num(o.released_within_days, 0)),
    aired_within_days: Math.floor(num(o.aired_within_days, 0)),
    year_from: Math.floor(num(o.year_from, 0)),
    year_to: Math.floor(num(o.year_to, 0)),
    sort_by: ALLOWED_TMDB_SORTS.has(str(o.sort_by)) ? str(o.sort_by) : "popularity.desc",
    exclude_genres: listOf(o.exclude_genres).join(","),
    max_items: Math.max(1, Math.min(HARD_MAX_ITEMS, Math.floor(num(o.max_items, DEFAULT_MAX_ITEMS)))),
  };
  return { feed };
}

function splitFeedText(text: string): unknown[] {
  const trimmed = text.trim();
  if (!trimmed) return [];
  if (trimmed.startsWith("[")) {
    try {
      const arr = JSON.parse(trimmed);
      if (Array.isArray(arr)) return arr;
    } catch (_) {
      // fall through to object scanner so the user gets a clear error
    }
  }
  // Scan balanced JSON objects so NDJSON, pretty-printed JSON, and
  // single-line space-separated "{...} {...}" pastes all parse cleanly.
  const out: unknown[] = [];
  let i = 0;
  while (i < trimmed.length) {
    while (i < trimmed.length && /\s/.test(trimmed[i])) i++;
    if (i >= trimmed.length) break;
    if (trimmed[i] !== "{") {
      const nl = trimmed.indexOf("\n", i);
      const end = nl === -1 ? trimmed.length : nl;
      out.push(trimmed.slice(i, end));
      i = end + 1;
      continue;
    }
    let depth = 0;
    let inStr = false;
    let esc = false;
    let j = i;
    for (; j < trimmed.length; j++) {
      const ch = trimmed[j];
      if (inStr) {
        if (esc) esc = false;
        else if (ch === "\\") esc = true;
        else if (ch === "\"") inStr = false;
      } else {
        if (ch === "\"") inStr = true;
        else if (ch === "{") depth++;
        else if (ch === "}") {
          depth--;
          if (depth === 0) {
            j++;
            break;
          }
        }
      }
    }
    out.push(trimmed.slice(i, j));
    i = j;
  }
  return out;
}

export function parseFeeds(settings: Record<string, any>): { feeds: Feed[]; errors: string[] } {
  const raw = settings.feeds;
  const entries: unknown[] = Array.isArray(raw) ? raw : typeof raw === "string" ? splitFeedText(raw) : [];
  const feeds: Feed[] = [];
  const errors: string[] = [];
  entries.forEach((e, i) => {
    const r = parseFeedEntry(e, i);
    if (r.error) errors.push(r.error);
    else if (r.feed) feeds.push(r.feed);
  });
  if (feeds.length > MAX_FEEDS) {
    errors.push(`at most ${MAX_FEEDS} feeds are supported`);
    feeds.length = MAX_FEEDS;
  }
  return { feeds, errors };
}

// ---- HTTP ----------------------------------------------------------------

function getJSON(url: string, headers: Record<string, string>): any {
  const resp = ether.http.fetch({
    url,
    method: "GET",
    headers: Object.assign({ Accept: "application/json" }, headers),
    timeoutMs: TIMEOUT_MS,
  });
  if (resp.status !== 200) {
    throw new Error(`HTTP ${resp.status} from ${safeURL(url)}`);
  }
  const body = resp.body;
  if (typeof body === "string") {
    try {
      return JSON.parse(body);
    } catch (_) {
      throw new Error(`invalid JSON from ${safeURL(url)}`);
    }
  }
  return body;
}

function pushItem(out: Item[], seen: Set<number>, tmdb: unknown, tvdb: unknown, title: unknown, year: unknown, cap: number) {
  const id = Math.floor(num(tmdb, 0));
  if (id <= 0 || seen.has(id) || out.length >= cap) return;
  seen.add(id);
  out.push({
    tmdb: id,
    tvdb: Math.max(0, Math.floor(num(tvdb, 0))),
    title: str(title).slice(0, 500),
    year: Math.max(0, Math.floor(num(year, 0))),
  });
}

// ---- sources -------------------------------------------------------------

function fetchMDBList(feed: Feed): Item[] {
  const key = secret("mdblist_api_key");
  let url = feed.url;
  const out: Item[] = [];
  const seen = new Set<number>();
  const apiHost = /^https?:\/\/api\.mdblist\.com\//i.test(url);
  if (!apiHost && !/\/json\/?(\?|$)/i.test(url)) {
    url = url.replace(/\/+$/, "").split("?")[0] + "/json";
  }
  const page = 100;
  for (let offset = 0; out.length < feed.max_items; offset += page) {
    const params: string[] = [];
    const base = url.split("?")[0];
    if (key) params.push("apikey=" + q(key));
    if (apiHost) {
      params.push("limit=" + page, "offset=" + offset);
    }
    const doc = getJSON(base + (params.length ? "?" + params.join("&") : ""), {});
    let rows: any[] = [];
    if (Array.isArray(doc)) rows = doc;
    else if (doc && typeof doc === "object") {
      rows = (feed.media_type === "movie" ? doc.movies : doc.shows) || doc.items || [];
    }
    for (const it of rows) {
      const mt = str(it.mediatype || it.media_type).toLowerCase();
      if (mt && mt !== feed.media_type && !(mt === "tv" && feed.media_type === "show")) continue;
      pushItem(out, seen, it.tmdb_id ?? it.ids?.tmdb ?? it.id, it.tvdb_id ?? it.ids?.tvdb, it.title, it.release_year ?? it.year, feed.max_items);
    }
    // The public /json export returns the whole list at once.
    if (!apiHost || rows.length < page) break;
  }
  return out;
}

export function traktPath(feed: Feed): string {
  const kind = feed.media_type === "movie" ? "movies" : "shows";
  let p = feed.url
    .replace(/^https?:\/\/(api\.)?trakt\.tv\//i, "")
    .split("?")[0]
    .replace(/^\/+|\/+$/g, "");
  if (/^(trending|popular|anticipated|watched|collected|played)$/i.test(p)) {
    return `/${kind}/${p.toLowerCase()}`;
  }
  const m = p.match(/^users\/([^/]+)\/lists\/([^/]+)/i);
  if (m) return `/users/${q(m[1])}/lists/${q(m[2])}/items/${kind}`;
  const short = p.match(/^([^/]+)\/([^/]+)$/);
  if (short) return `/users/${q(short[1])}/lists/${q(short[2])}/items/${kind}`;
  const lists = p.match(/^lists\/([^/]+)/i);
  if (lists) return `/lists/${q(lists[1])}/items/${kind}`;
  throw new Error("unrecognised Trakt list: " + p.slice(0, 80));
}

function fetchTrakt(feed: Feed): Item[] {
  const clientID = secret("trakt_client_id");
  if (!clientID) throw new Error("Trakt client ID is not set");
  const path = traktPath(feed);
  const headers = { "trakt-api-version": "2", "trakt-api-key": clientID };
  const out: Item[] = [];
  const seen = new Set<number>();
  const limit = Math.min(100, feed.max_items);
  for (let pg = 1; out.length < feed.max_items && pg <= 20; pg++) {
    const rows = getJSON(`https://api.trakt.tv${path}?page=${pg}&limit=${limit}`, headers);
    if (!Array.isArray(rows) || rows.length === 0) break;
    for (const r of rows) {
      const m = r.movie || r.show || r;
      pushItem(out, seen, m?.ids?.tmdb, m?.ids?.tvdb, m?.title, m?.year, feed.max_items);
    }
    if (rows.length < limit) break;
  }
  return out;
}

function isoDay(ms: number): string {
  return new Date(ms).toISOString().slice(0, 10);
}

export function tmdbQuery(feed: Feed, page: number, now: number): string {
  const movie = feed.media_type === "movie";
  const sortBy = ALLOWED_TMDB_SORTS.has(feed.sort_by) ? feed.sort_by : "popularity.desc";
  const p: string[] = ["include_adult=false", "sort_by=" + q(sortBy), "page=" + page];
  if (feed.origin_countries) p.push("with_origin_country=" + q(feed.origin_countries));
  if (feed.language) p.push("with_original_language=" + q(feed.language));
  if (feed.min_rating > 0) p.push("vote_average.gte=" + feed.min_rating);
  if (feed.min_votes > 0) p.push("vote_count.gte=" + feed.min_votes);
  if (feed.exclude_genres) p.push("without_genres=" + q(feed.exclude_genres));
  const field = movie ? "primary_release_date" : "first_air_date";
  if (feed.released_within_days > 0) {
    p.push(`${field}.gte=${isoDay(now - feed.released_within_days * 86400000)}`);
    p.push(`${field}.lte=${isoDay(now)}`);
  } else {
    if (feed.year_from >= 1880 && feed.year_from <= 2200) {
      p.push(`${field}.gte=${feed.year_from}-01-01`);
    }
    if (feed.year_to >= 1880 && feed.year_to <= 2200) {
      p.push(`${field}.lte=${feed.year_to}-12-31`);
    }
  }
  if (!movie && feed.aired_within_days > 0) {
    p.push(`air_date.gte=${isoDay(now - feed.aired_within_days * 86400000)}`);
    p.push(`air_date.lte=${isoDay(now)}`);
  }
  return p.join("&");
}

function fetchTMDBDiscover(feed: Feed): Item[] {
  const key = secret("tmdb_api_key");
  if (!key) throw new Error("TMDB API key is not set");
  // A v4 read token is a long JWT; a v3 key is a 32-character hex string.
  const bearer = key.length > 40;
  const out: Item[] = [];
  const seen = new Set<number>();
  const kind = feed.media_type === "movie" ? "movie" : "tv";
  const now = Date.now();
  const pages = Math.min(100, Math.ceil(feed.max_items / 20));
  for (let pg = 1; pg <= pages && out.length < feed.max_items; pg++) {
    const auth = bearer ? "" : "&api_key=" + q(key);
    const doc = getJSON(
      `https://api.themoviedb.org/3/discover/${kind}?${tmdbQuery(feed, pg, now)}${auth}`,
      bearer ? { Authorization: "Bearer " + key } : {},
    );
    const rows: any[] = Array.isArray(doc?.results) ? doc.results : [];
    for (const r of rows) {
      const date = str(r.release_date || r.first_air_date);
      pushItem(out, seen, r.id, 0, r.title || r.name, date ? date.slice(0, 4) : 0, feed.max_items);
    }
    if (rows.length === 0 || pg >= num(doc?.total_pages, 1)) break;
  }
  return out;
}

function fetchFeed(feed: Feed): Item[] {
  switch (feed.source) {
    case "mdblist":
      return fetchMDBList(feed);
    case "trakt":
      return fetchTrakt(feed);
    default:
      return fetchTMDBDiscover(feed);
  }
}

// ---- sync ----------------------------------------------------------------

interface Ensured {
  library_id: number;
  name: string;
}

function readMonitors(): Map<string, Set<string>> {
  const out = new Map<string, Set<string>>();
  for (const m of ether.aiolib.monitors.list() || []) {
    const tags = new Set<string>((m.tags || []).map((t: string) => normTag(String(t))));
    out.set(`${m.media_type}:${m.tmdb_id}`, tags);
  }
  return out;
}

export function runSync(force: boolean, trigger: string): Summary {
  const settings = (ether.settings.get() || {}) as Record<string, any>;
  const intervalH = Math.max(1, num(settings.sync_interval_hours, DEFAULT_INTERVAL_HOURS));
  const nowMs = Date.now();
  if (!force) {
    const last = Date.parse(str(ether.kv.get(KV_LAST_RUN)));
    if (isFinite(last) && nowMs - last < intervalH * 3600000 - 60000) {
      return { at: new Date(nowMs).toISOString(), trigger: "not_due", feeds: [] };
    }
  }
  const summary: Summary = { at: new Date(nowMs).toISOString(), trigger, feeds: [] };
  const { feeds, errors } = parseFeeds(settings);
  for (const e of errors) summary.feeds.push({ feed: "settings", library: "", fetched: 0, added: 0, attached: 0, skipped: 0, deferred: 0, errors: [e] });
  const enabled = feeds.filter((f) => f.enabled);
  if (enabled.length > 0) {
    try {
      runFeeds(enabled, summary);
    } catch (err) {
      summary.error = errMsg(err);
    }
  }
  if (enabled.length > 0) ether.kv.put(KV_LAST_RUN, summary.at);
  ether.kv.put(KV_SUMMARY, JSON.stringify(summary));
  return summary;
}

function runFeeds(feeds: Feed[], summary: Summary) {
  // One monitors read per run; every dedupe decision uses this map.
  const monitors = readMonitors();
  const libraries = new Map<string, Ensured>();
  let upserts = 0;

  for (const feed of feeds) {
    const fs: FeedSummary = { feed: feed.name, library: feed.target_library, fetched: 0, added: 0, attached: 0, skipped: 0, deferred: 0, errors: [] };
    summary.feeds.push(fs);
    try {
      const items = fetchFeed(feed);
      fs.fetched = items.length;

      const libKey = feed.target_library_id > 0 ? `id:${feed.target_library_id}` : `${feed.media_type}|${feed.target_library.toLowerCase()}`;
      let lib = libraries.get(libKey);
      if (!lib) {
        const res = ether.libraries.ensure(
          feed.target_library_id > 0
            ? { library_id: feed.target_library_id }
            : { name: feed.target_library, media_type: feed.media_type },
        );
        lib = { library_id: res.library_id, name: res.name || feed.target_library };
        libraries.set(libKey, lib);
      }
      fs.library = lib.name;
      // Membership marker: a monitor carrying it was already attached to
      // this library by a sync, so it costs no upsert.
      const libTag = ("feedsync-" + slug(lib.name)).slice(0, 60);
      const wantTags = Array.from(new Set(feed.tags.concat([libTag])));

      let consecutive = 0;
      for (const it of items) {
        const mk = `${feed.media_type}:${it.tmdb}`;
        const have = monitors.get(mk);
        if (have && wantTags.every((t) => have.has(t))) {
          fs.skipped++;
          continue;
        }
        if (upserts >= MAX_UPSERTS_PER_RUN) {
          fs.deferred++;
          continue;
        }
        const req: Record<string, unknown> = {
          media_type: feed.media_type,
          tmdb_id: it.tmdb,
          title: it.title,
          tags: wantTags,
          library_id: lib.library_id,
          enqueue: true,
        };
        if (it.tvdb > 0) req.tvdb_id = it.tvdb;
        if (it.year > 0) req.year = it.year;
        // Existing monitors keep their own profile and mode.
        if (!have) {
          if (feed.quality_profile) req.quality_profile = feed.quality_profile;
          if (feed.monitor_mode) req.monitor_mode = feed.monitor_mode;
        }
        try {
          upserts++;
          const res = ether.aiolib.monitors.upsert(req);
          consecutive = 0;
          if (res && res.created) fs.added++;
          else fs.attached++;
          monitors.set(mk, new Set<string>((have ? Array.from(have) : []).concat(wantTags)));
        } catch (err) {
          if (isFatal(err)) throw err;
          consecutive++;
          if (fs.errors.length < MAX_ERRORS_PER_FEED) fs.errors.push(`${it.title || it.tmdb}: ${errMsg(err)}`);
          if (consecutive >= ITEM_ERROR_ABORT) {
            fs.errors.push("stopped after repeated errors");
            break;
          }
        }
      }
    } catch (err) {
      if (isFatal(err)) {
        fs.errors.push(errMsg(err));
        throw err;
      }
      fs.errors.push(errMsg(err));
    }
  }
}

function describe(s: Summary): string {
  if (s.trigger === "not_due") return "Not due yet.";
  if (s.error) return "Sync stopped: " + s.error;
  let added = 0;
  let attached = 0;
  let errors = 0;
  for (const f of s.feeds) {
    added += f.added;
    attached += f.attached;
    errors += f.errors.length;
  }
  return `Synced ${s.feeds.length} feed(s): ${added} added, ${attached} attached${errors ? `, ${errors} error(s)` : ""}.`;
}

// ---- routes --------------------------------------------------------------

export function handle(req: { path?: string; body?: unknown }) {
  const path = (req.path || "").split("?")[0];
  try {
    switch (path) {
      case "/ether/health":
        return ok({ status: "ok" });
      case "/ether/configure": {
        const { errors } = parseFeeds(parseBody(req.body));
        if (errors.length === 0) {
          try { ether.kv.delete(KV_LAST_RUN); } catch (_) { try { ether.kv.put(KV_LAST_RUN, ""); } catch (_) {} }
        }
        return ok({ errors: errors.length ? { feeds: errors.join("; ") } : {} });
      }
      case "/ether/test": {
        const body = parseBody(req.body);
        const cfg = body && Object.keys(body).length > 0 && body.feeds !== undefined ? body : ((ether.settings.get() || {}) as Record<string, any>);
        const { feeds, errors } = parseFeeds(cfg);
        if (errors.length > 0) {
          return ok({ ok: false, message: errors.join("; ") });
        }
        const enabled = feeds.filter((f) => f.enabled);
        const details: string[] = [];
        let needTMDB = false;
        let needTrakt = false;
        for (const f of enabled) {
          if (f.source === "tmdb_discover") needTMDB = true;
          if (f.source === "trakt") needTrakt = true;
        }
        if (needTMDB) {
          const key = secret("tmdb_api_key");
          if (!key) {
            return ok({ ok: false, message: "tmdb_api_key is required for tmdb_discover feeds" });
          }
          const isV4 = key.includes(".");
          const headers: Record<string, string> = isV4 ? { Authorization: `Bearer ${key}` } : {};
          const url = isV4
            ? "https://api.themoviedb.org/3/configuration"
            : `https://api.themoviedb.org/3/configuration?api_key=${q(key)}`;
          getJSON(url, headers);
          details.push("TMDB API credentials verified.");
        }
        if (needTrakt) {
          const cid = secret("trakt_client_id");
          if (!cid) {
            return ok({ ok: false, message: "trakt_client_id is required for trakt feeds" });
          }
          details.push("Trakt client ID configured.");
        }
        details.push(`${enabled.length} enabled feed(s) parsed cleanly.`);
        return ok({
          ok: true,
          message: enabled.length > 0
            ? `Verified ${enabled.length} feed(s).`
            : "Plugin ready (no feeds configured yet).",
          details,
        });
      }
      case "/ether/job/sync": {
        const s = runSync(parseBody(req.body).force === true, "schedule");
        return ok({ done: true, summary: s });
      }
      case "/ether/action/syncNow": {
        const s = runSync(true, "manual");
        return ok({ toast: describe(s), refresh: true });
      }
    }
  } catch (err) {
    return fail(500, errCode(err) || "sync_failed", errMsg(err));
  }
  return fail(404, "not_found", "Route not found.");
}

(globalThis as unknown as { handle?: typeof handle }).handle = handle;
