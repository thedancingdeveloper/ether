// nzbvault lists: Ether list sources for the movies and shows that have an
// available release in nzbvault.
//
// The plugin reads nzbvault's paged available-titles endpoint
//   GET <baseUrl>/api/v1/titles/available?type=movie|tv&limit=500&cursor=<c>
//   -> {items: [{tmdb_id, imdb_id, tvdb_id, type, first_seen, last_verified}], next_cursor}
// and serves the result as two Stremio-style catalogs (movie/movies and
// series/shows) that Ether pages with skip. A read at skip 0 starts a
// sync: it walks the nzbvault cursor up to MAX_ITEMS titles and caches the
// list in KV. Later skip pages are served from that cache, so one Ether
// sync costs at most MAX_ITEMS / UPSTREAM_LIMIT nzbvault requests.

export const DEFAULT_BASE_URL = "http://nzbvault-catalog.nzbvault.svc:8080";
export const MAX_ITEMS = 2000;
export const UPSTREAM_LIMIT = 500;
export const PAGE_SIZE = 500;
// A skip-0 read within this window reuses the cache instead of syncing
// again, so previews and back-to-back reads don't hammer nzbvault.
export const FRESH_MS = 5 * 60 * 1000;

type ListKey = "movies" | "shows";

interface ListDef {
  key: ListKey;
  catalogType: "movie" | "series";
  upstreamType: "movie" | "tv";
}

const LISTS: Record<ListKey, ListDef> = {
  movies: { key: "movies", catalogType: "movie", upstreamType: "movie" },
  shows: { key: "shows", catalogType: "series", upstreamType: "tv" },
};

// One cached title: the external ids only.
interface Title {
  tmdb?: number;
  imdb?: string;
  tvdb?: number;
}

interface CachedList {
  at: number;
  etag?: string;
  items: Title[];
  truncated: boolean;
}

interface FetchResponse {
  status: number;
  headers?: Record<string, string>;
  body?: string;
}

declare const ether: {
  kv: {
    get(key: string): string | null;
    put(key: string, value: string): void;
  };
  settings: { get(): Record<string, unknown> };
  secret: { get(name: string): string | null };
  http: {
    fetch(req: {
      url: string;
      method?: string;
      headers?: Record<string, string>;
      timeoutMs?: number;
    }): FetchResponse;
  };
};

class ProviderError extends Error {
  status: number;
  provider = true;
  constructor(status: number, message: string) {
    super(message);
    this.message = message;
    this.status = status;
  }
}

function ok(body: unknown) {
  return { status: 200, body };
}

function errorResponse(status: number, code: string, message: string) {
  return { status, body: { error: { code, message } } };
}

function apiKey(): string {
  try {
    return String(ether.secret.get("apiKey") || "").trim();
  } catch {
    return "";
  }
}

export function baseUrl(settings: Record<string, unknown>): string {
  const raw = String(settings?.baseUrl ?? "").trim() || DEFAULT_BASE_URL;
  return raw.replace(/\/+$/, "");
}

function header(h: Record<string, string> | undefined, name: string): string {
  if (!h) return "";
  const want = name.toLowerCase();
  for (const k of Object.keys(h)) {
    if (k.toLowerCase() === want) return String(h[k] ?? "");
  }
  return "";
}

function positiveInt(v: unknown): number | undefined {
  const n = typeof v === "string" ? Number(v.trim()) : Number(v);
  return Number.isInteger(n) && n > 0 ? n : undefined;
}

function imdbId(v: unknown): string | undefined {
  const s = typeof v === "string" ? v.trim() : "";
  return /^tt\d+$/.test(s) ? s : undefined;
}

// parseTitle keeps an item's external ids, or returns null when it has none.
export function parseTitle(raw: unknown): Title | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  const t: Title = {};
  const tmdb = positiveInt(r.tmdb_id);
  const imdb = imdbId(r.imdb_id);
  const tvdb = positiveInt(r.tvdb_id);
  if (tmdb) t.tmdb = tmdb;
  if (imdb) t.imdb = imdb;
  if (tvdb) t.tvdb = tvdb;
  return tmdb || imdb || tvdb ? t : null;
}

function titleId(t: Title): string {
  if (t.tmdb) return "tmdb:" + t.tmdb;
  if (t.imdb) return t.imdb;
  return "tvdb:" + t.tvdb;
}

function upstreamError(status: number): ProviderError {
  if (status === 401 || status === 403) {
    return new ProviderError(401, "nzbvault refused the API key (HTTP " + status + ").");
  }
  if (status === 429) {
    return new ProviderError(429, "nzbvault is rate limiting requests (HTTP 429).");
  }
  return new ProviderError(502, "nzbvault returned HTTP " + status + ".");
}

function cacheKey(list: ListKey): string {
  return "list:" + list;
}

function readCache(list: ListKey): CachedList | null {
  const raw = ether.kv.get(cacheKey(list));
  if (!raw) return null;
  try {
    const v = JSON.parse(raw) as CachedList;
    return Array.isArray(v?.items) ? v : null;
  } catch {
    return null;
  }
}

// sync walks the nzbvault cursor for one list, up to MAX_ITEMS titles.
// The first request carries If-None-Match with the cached ETag; a 304
// keeps the cached list.
export function sync(list: ListKey, now: number): CachedList {
  const key = apiKey();
  if (!key) throw new ProviderError(401, "Add the nzbvault API key in Setup.");
  const def = LISTS[list];
  const base = baseUrl(ether.settings.get() || {});
  const cached = readCache(list);

  const items: Title[] = [];
  const seen: Record<string, true> = {};
  let cursor = "";
  let etag: string | undefined;
  let truncated = false;
  for (let page = 0; ; page++) {
    let url =
      base + "/api/v1/titles/available?type=" + def.upstreamType + "&limit=" + UPSTREAM_LIMIT;
    if (cursor) url += "&cursor=" + encodeURIComponent(cursor);
    const headers: Record<string, string> = {
      Authorization: "Bearer " + key,
      Accept: "application/json",
    };
    if (page === 0 && cached?.etag) headers["If-None-Match"] = cached.etag;
    let res: FetchResponse;
    try {
      res = ether.http.fetch({ url, headers, timeoutMs: 30000 });
    } catch (e) {
      throw new ProviderError(502, "nzbvault could not be reached: " + String((e as Error)?.message ?? e));
    }
    if (page === 0 && res.status === 304 && cached) {
      const kept: CachedList = { ...cached, at: now };
      ether.kv.put(cacheKey(list), JSON.stringify(kept));
      return kept;
    }
    if (res.status !== 200) throw upstreamError(res.status);
    if (page === 0) etag = header(res.headers, "ETag") || undefined;

    let doc: { items?: unknown; next_cursor?: unknown };
    try {
      doc = typeof res.body === "string" ? JSON.parse(res.body) : (res.body as typeof doc);
    } catch {
      throw new ProviderError(502, "nzbvault returned invalid JSON.");
    }
    // A Go server encodes an empty slice as null; treat that as no items.
    if (doc && typeof doc === "object" && doc.items === null) doc.items = [];
    if (!doc || typeof doc !== "object" || !Array.isArray(doc.items)) {
      throw new ProviderError(502, "nzbvault returned a response without an items list.");
    }
    for (const raw of doc.items) {
      const t = parseTitle(raw);
      if (!t) continue;
      const id = titleId(t);
      if (seen[id]) continue;
      if (items.length >= MAX_ITEMS) {
        truncated = true;
        break;
      }
      seen[id] = true;
      items.push(t);
    }
    const next = typeof doc.next_cursor === "string" ? doc.next_cursor : "";
    if (truncated || !next) break;
    if (items.length >= MAX_ITEMS) {
      truncated = true;
      break;
    }
    if (next === cursor || doc.items.length === 0) break;
    cursor = next;
  }
  const out: CachedList = { at: now, items, truncated };
  if (etag) out.etag = etag;
  ether.kv.put(cacheKey(list), JSON.stringify(out));
  return out;
}

export function parseCatalogRoute(
  path: string,
  query?: Record<string, string | string[]>,
): { list: ListKey; skip: number } | null {
  const clean = path.split("?")[0];
  if (!clean.startsWith("/catalog/") || !clean.endsWith(".json")) return null;
  const parts = clean.slice("/catalog/".length, -".json".length).split("/");
  if (parts.length < 2 || parts.length > 3) return null;
  let type: string, id: string;
  try {
    type = decodeURIComponent(parts[0]).toLowerCase();
    id = decodeURIComponent(parts[1]).toLowerCase();
  } catch {
    return null;
  }
  const def = LISTS[id as ListKey];
  if (!def || def.catalogType !== type) return null;
  let skip = 0;
  if (parts.length === 3) {
    for (const kv of parts[2].split("&")) {
      const [k, v] = kv.split("=");
      if (k === "skip") skip = Number(decodeURIComponent(v ?? "")) || 0;
    }
  }
  const q = query?.skip;
  if (q !== undefined) skip = Number(Array.isArray(q) ? q[0] : q) || 0;
  return { list: def.key, skip: Math.max(0, Math.floor(skip)) };
}

function catalog(list: ListKey, skip: number) {
  const now = Date.now();
  let cached = readCache(list);
  if (skip === 0 || !cached) {
    if (!cached || now - cached.at >= FRESH_MS) cached = sync(list, now);
  }
  const def = LISTS[list];
  const page = cached.items.slice(skip, skip + PAGE_SIZE);
  const metas = page.map((t) => {
    const id = titleId(t);
    const m: Record<string, unknown> = { id, type: def.catalogType, name: id };
    if (t.tmdb) m.tmdb_id = t.tmdb;
    if (t.imdb) m.imdb_id = t.imdb;
    if (t.tvdb) m.tvdb_id = t.tvdb;
    return m;
  });
  return ok({ metas, hasMore: skip + page.length < cached.items.length });
}

function testConnection() {
  const res = sync("movies", Date.now());
  return {
    ok: true,
    message: "nzbvault connected: " + res.items.length + " movies available.",
  };
}

export function handle(req: {
  method?: string;
  path: string;
  query?: Record<string, string | string[]>;
  body?: any;
}) {
  try {
    if (req.path === "/ether/configure") {
      const raw = String(req.body?.baseUrl ?? "").trim();
      if (raw && !/^https?:\/\/[^/\s]+/i.test(raw)) {
        return ok({ errors: { baseUrl: "Enter an http or https URL." } });
      }
      return ok({ errors: {} });
    }
    if (req.path === "/ether/health") {
      return ok(apiKey() ? { status: "ok" } : { status: "attention", reason: "Add the nzbvault API key in Setup." });
    }
    if (req.path === "/ether/test") return ok(testConnection());
    if (req.path.startsWith("/catalog/")) {
      const r = parseCatalogRoute(req.path, req.query);
      if (!r) return errorResponse(404, "not_found", "Catalog not found.");
      return catalog(r.list, r.skip);
    }
    return errorResponse(404, "not_found", "Route not found.");
  } catch (e) {
    // Check the fields rather than instanceof: Error subclasses don't
    // survive every transpile target.
    const pe = e as { provider?: boolean; status?: number; message?: string };
    const status = pe?.provider && pe.status ? pe.status : 502;
    const message = pe?.provider ? String(pe.message) : "nzbvault lists failed: " + String(pe?.message ?? e);
    if (req.path === "/ether/test") return ok({ ok: false, message });
    return errorResponse(status, "provider_error", message);
  }
}

(globalThis as any).handle = handle;
