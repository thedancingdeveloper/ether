import { localized, t } from "../../i18n";
import { ApiError, apiFetch } from "../../lib/api";
import type { ReleaseInfo } from "../../lib/releases";

/** Sonarr-style show/movie monitor modes supported by /api/library/monitors. */
export type LibraryMonitorMode =
  | "latest_season"
  | "all"
  | "future"
  | "missing"
  | "existing"
  | "recent"
  | "first_season"
  | "pilot"
  | "none";

export type LibraryMonitorStatus =
  "ready" | "partial" | "decayed" | "failed" | "queued" | "missing" | "unmonitored";

/** User-facing status filter options shown in the Library status toolbar. */
export type LibraryStatusFilter =
  "" | "ready" | "validating" | "missing" | "decayed" | "unreleased" | "unmonitored";

/** Display status for a monitored movie, show, or episode. */
export type LibraryDisplayStatus =
  | "ready"
  | "validating"
  | "partial"
  | "missing"
  | "decayed"
  | "failed"
  | "unreleased"
  | "unmonitored";

/** Map a UI status filter to the query parameter accepted by GET /api/library/monitors. */
export function statusFilterToApiParam(filter: LibraryStatusFilter): string | undefined {
  switch (filter) {
    case "ready":
      return "ready";
    case "validating":
      return "queued";
    case "missing":
      return "missing";
    case "decayed":
      return "decayed";
    case "unmonitored":
      return "unmonitored";
    case "unreleased":
    case "":
    default:
      return undefined;
  }
}

export const DEFAULT_SHOW_MONITOR_MODE: LibraryMonitorMode = "latest_season";
export const DEFAULT_MOVIE_MONITOR_MODE: LibraryMonitorMode = "all";

export interface MonitorModeOption {
  value: LibraryMonitorMode;
  label: string;
  hint: string;
}

/** Full Sonarr-style monitor scope list, with Latest season first as default. */
export const SHOW_MONITOR_MODES: readonly MonitorModeOption[] = localized(() => [
  {
    value: "latest_season",
    label: t("Latest season"),
    hint: t("Monitor episodes in the latest season"),
  },
  {
    value: "all",
    label: t("All episodes"),
    hint: t("Monitor every episode across all seasons"),
  },
  {
    value: "future",
    label: t("Future episodes"),
    hint: t("Monitor episodes that have not aired yet"),
  },
  {
    value: "missing",
    label: t("Missing episodes"),
    hint: t("Monitor aired episodes without a validated release"),
  },
  {
    value: "existing",
    label: t("Existing episodes"),
    hint: t("Monitor episodes that already have a release"),
  },
  {
    value: "recent",
    label: t("Recent episodes"),
    hint: t("Monitor episodes aired in the last 90 days and future episodes"),
  },
  {
    value: "first_season",
    label: t("First season"),
    hint: t("Monitor episodes in the first season only"),
  },
  {
    value: "pilot",
    label: t("Pilot episode"),
    hint: t("Monitor the first episode of the first season only"),
  },
  {
    value: "none",
    label: t("None"),
    hint: t("Add without monitoring any episodes"),
  },
]);

export function monitorModeLabel(mode: string): string {
  const found = SHOW_MONITOR_MODES.find((m) => m.value === mode);
  return found ? found.label : mode;
}

export interface LibraryMonitor {
  catalog_key: number;
  media_type: "movie" | "show";
  tmdb_id: number;
  tvdb_id: number;
  title?: string;
  year?: number;
  poster?: string;
  collection_name?: string;
  release_date?: string;
  title_status?: string;
  monitor_mode: LibraryMonitorMode;
  monitor_specials: boolean;
  quality_profile: string;
  status: LibraryMonitorStatus;
  tags: string[];
  episodes_monitored: number;
  episodes_total: number;
  has_aired_episode?: boolean;
  releases_ready: number;
  releases_decayed: number;
  releases_failed: number;
  primary_release_title?: string;
  primary_quality_label?: string;
  total_bytes?: number;
  last_checked_at?: number;
  queue_pending: number;
  added_at: number;
  updated_at: number;
}

export interface LibraryEpisodeMonitor {
  catalog_key: number;
  season: number;
  episode: number;
  monitored: boolean;
  air_date: number;
}

export interface LibraryQueueItem {
  id: number;
  catalog_key: number;
  season: number;
  episode: number;
  reason: string;
  state: string;
  attempts: number;
  last_error?: string;
  not_before: number;
  created_at: number;
  updated_at: number;
}

export interface CreateLibraryMonitorRequest {
  catalog_key: number;
  media_type: "movie" | "show";
  tmdb_id?: number;
  tvdb_id?: number;
  monitor_mode: LibraryMonitorMode;
  monitor_specials: boolean;
  quality_profile: string;
  search_now: boolean;
}

export interface CreateLibraryMonitorResponse {
  monitor: LibraryMonitor;
  episodes: LibraryEpisodeMonitor[];
  queued: LibraryQueueItem[];
}

export interface LibraryMonitorListResponse {
  items: LibraryMonitor[];
  total: number;
}

export interface LibraryValidatedRelease {
  id: number;
  catalog_key: number;
  season: number;
  episode: number;
  release_id: string;
  release_title: string;
  indexer: string;
  quality_profile: string;
  size_bytes: number;
  nzb_blob_key: string;
  status: "ready" | "decayed" | "failed" | string;
  par2_repairable: boolean;
  probe_json?: string;
  head_blob_key?: string;
  tail_blob_key?: string;
  checked_at: number;
  next_check_at: number;
  check_stage: number;
}

export interface LibraryVerdict {
  status: string;
  playable: boolean;
  total_articles: number;
  checked_articles: number;
  missing_articles: number;
  missing_blocks: number;
  recovery_blocks: number;
  checked_ms: number;
  reason?: string;
}

export interface LibraryMonitorDetailResponse {
  monitor: LibraryMonitor;
  episodes: LibraryEpisodeMonitor[];
  releases: LibraryValidatedRelease[];
  queue: LibraryQueueItem[];
}

export interface UpdateLibraryMonitorRequest {
  monitor_mode?: LibraryMonitorMode;
  monitor_specials?: boolean;
  quality_profile?: string;
  tvdb_id?: number;
  reapply_mode?: boolean;
}

export interface UpdateLibraryMonitorResponse {
  monitor: LibraryMonitor;
  episodes: LibraryEpisodeMonitor[];
}

export interface PatchEpisodesRequest {
  season?: number;
  episode?: number;
  monitored?: boolean;
  air_date?: number;
  seasons?: { season: number; monitored: boolean }[];
  episodes?: { season: number; episode: number; monitored: boolean; air_date?: number }[];
}

export interface PatchEpisodesResponse {
  episodes: LibraryEpisodeMonitor[];
  updated: number;
}

export interface SearchMonitorRequest {
  season?: number;
  episode?: number;
  reason?: string;
}

export interface SearchMonitorResponse {
  queued: LibraryQueueItem[];
  created: number;
}

export interface ReverifyMonitorRequest {
  season?: number;
  episode?: number;
  quality_profile?: string;
  release_id?: string;
  replace?: boolean;
}

export interface ReverifyMonitorResponse {
  playable: boolean;
  release: LibraryValidatedRelease;
  verdict: LibraryVerdict;
  queued?: LibraryQueueItem;
}

export interface BlocklistMonitorRequest {
  season?: number;
  episode?: number;
  quality_profile?: string;
  release_id?: string;
  reason?: string;
}

export interface BlocklistMonitorResponse {
  blocklisted_release_id: string;
  reason: string;
  release: LibraryValidatedRelease;
  queued: LibraryQueueItem;
  created: boolean;
}

export interface LibraryCandidate {
  release_id: string;
  guid?: string;
  title: string;
  indexer: string;
  size_bytes: number;
  age_hours: number;
  pub_date?: string;
  score: number;
  grabs?: number;
  bad: boolean;
  password?: boolean;
  info?: ReleaseInfo;
}

export interface ListCandidatesParams {
  season?: number;
  episode?: number;
  profile?: string;
}

export interface ListCandidatesResponse {
  catalog_key: number;
  season: number;
  episode: number;
  quality_profile: string;
  candidates: LibraryCandidate[];
  errors?: string[];
}

export interface GrabCandidateRequest {
  release_id: string;
  season?: number;
  episode?: number;
  quality_profile?: string;
}

export interface ArrSyncSource {
  id?: string;
  type: "sonarr" | "radarr" | string;
  name?: string;
  url: string;
  enabled: boolean;
  intervalMinutes?: number;
  qualityProfile?: string;
  queueSearch?: boolean;
}

export interface ArrSyncSourceStatus {
  id: string;
  type: string;
  last_sync_at?: string;
  last_success_at?: string;
  last_error?: string;
  last_fetched?: number;
  last_imported?: number;
  last_created?: number;
  last_updated?: number;
  last_queued?: number;
}

export interface ArrSyncResponse {
  sources: ArrSyncSource[];
  status: Record<string, ArrSyncSourceStatus>;
}

export interface GrabCandidateResponse {
  release: LibraryValidatedRelease;
  verdict: LibraryVerdict;
}

/**
 * Target passed to the WI-5038 Interactive Search & Manual Grab drawer slot.
 * Keeps WI-5037 cleanly decoupled while giving WI-5038 a single integration point.
 */
export interface InteractiveSearchTarget {
  catalogKey: number;
  mediaType: "movie" | "show";
  title?: string;
  season?: number;
  episode?: number;
  qualityProfile?: string;
}

const KEY_BASE = 1_000_000_000_000_000;
const ALLOCATED_TITLE_BASE = 900_000_000_000_000;

/** Parse an Ether catalog rating key string into a safe positive integer, or 0. */
export function parseCatalogKey(key: string): number {
  const parsed = Number(key);
  if (!Number.isSafeInteger(parsed) || parsed <= 0) return 0;
  return parsed;
}

/** Extract TMDB ID from explicit metadata or a standard movie/show catalog key. */
export function inferTmdbId(catalogKey: number, explicit?: number): number {
  if (typeof explicit === "number" && Number.isSafeInteger(explicit) && explicit > 0) {
    return explicit;
  }
  const kind = Math.floor(catalogKey / KEY_BASE);
  if (kind === 1 || kind === 2) {
    const payload = catalogKey - kind * KEY_BASE;
    if (payload > 0 && payload < ALLOCATED_TITLE_BASE) return payload;
  }
  return 0;
}

function queryString(params: Record<string, string | undefined>): string {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v) q.set(k, v);
  }
  const encoded = q.toString();
  return encoded ? `?${encoded}` : "";
}

export const libraryMonitorsApi = {
  list: async (
    params: {
      media_type?: "movie" | "show";
      status?: string;
      quality_profile?: string;
      tag?: string;
    } = {},
    signal?: AbortSignal,
  ): Promise<LibraryMonitor[]> => {
    const res = await apiFetch<LibraryMonitorListResponse>(
      `/library/monitors${queryString(params)}`,
      { signal },
    );
    return res.items ?? [];
  },

  /** Returns monitored titles, or an empty list when AIO Library is unavailable. */
  listSafe: async (
    params: {
      media_type?: "movie" | "show";
      status?: string;
      quality_profile?: string;
      tag?: string;
    } = {},
    signal?: AbortSignal,
  ): Promise<LibraryMonitor[]> => {
    try {
      return await libraryMonitorsApi.list(params, signal);
    } catch (err) {
      if (err instanceof ApiError && (err.status === 404 || err.status === 503)) {
        return [];
      }
      throw err;
    }
  },

  /** Load a single monitor by catalog key; returns null when not monitored or unavailable. */
  get: async (
    catalogKey: string | number,
    signal?: AbortSignal,
  ): Promise<LibraryMonitorDetailResponse | null> => {
    try {
      return await apiFetch<LibraryMonitorDetailResponse>(
        `/library/monitors/${encodeURIComponent(String(catalogKey))}`,
        { signal },
      );
    } catch (err) {
      if (err instanceof ApiError && (err.status === 404 || err.status === 503)) {
        return null;
      }
      throw err;
    }
  },

  create: (body: CreateLibraryMonitorRequest): Promise<CreateLibraryMonitorResponse> =>
    apiFetch<CreateLibraryMonitorResponse>("/library/monitors", {
      method: "POST",
      body: JSON.stringify(body),
    }),

  update: (
    catalogKey: string | number,
    body: UpdateLibraryMonitorRequest,
  ): Promise<UpdateLibraryMonitorResponse> =>
    apiFetch<UpdateLibraryMonitorResponse>(
      `/library/monitors/${encodeURIComponent(String(catalogKey))}`,
      {
        method: "PATCH",
        body: JSON.stringify(body),
      },
    ),

  remove: (catalogKey: string | number): Promise<null> =>
    apiFetch<null>(`/library/monitors/${encodeURIComponent(String(catalogKey))}`, {
      method: "DELETE",
    }),

  patchEpisodes: (
    catalogKey: string | number,
    body: PatchEpisodesRequest,
  ): Promise<PatchEpisodesResponse> =>
    apiFetch<PatchEpisodesResponse>(
      `/library/monitors/${encodeURIComponent(String(catalogKey))}/episodes`,
      {
        method: "PATCH",
        body: JSON.stringify(body),
      },
    ),

  search: (
    catalogKey: string | number,
    body: SearchMonitorRequest = {},
  ): Promise<SearchMonitorResponse> =>
    apiFetch<SearchMonitorResponse>(
      `/library/monitors/${encodeURIComponent(String(catalogKey))}/search`,
      {
        method: "POST",
        body: JSON.stringify(body),
      },
    ),

  reverify: (
    catalogKey: string | number,
    body: ReverifyMonitorRequest = {},
  ): Promise<ReverifyMonitorResponse> =>
    apiFetch<ReverifyMonitorResponse>(
      `/library/monitors/${encodeURIComponent(String(catalogKey))}/reverify`,
      {
        method: "POST",
        body: JSON.stringify(body),
      },
    ),

  blocklist: (
    catalogKey: string | number,
    body: BlocklistMonitorRequest = {},
  ): Promise<BlocklistMonitorResponse> =>
    apiFetch<BlocklistMonitorResponse>(
      `/library/monitors/${encodeURIComponent(String(catalogKey))}/blocklist`,
      {
        method: "POST",
        body: JSON.stringify(body),
      },
    ),

  candidates: (
    catalogKey: string | number,
    params: ListCandidatesParams = {},
    signal?: AbortSignal,
  ): Promise<ListCandidatesResponse> => {
    const q = new URLSearchParams();
    if (params.season !== undefined) q.set("season", String(params.season));
    if (params.episode !== undefined) q.set("episode", String(params.episode));
    if (params.profile) q.set("profile", params.profile);
    const qs = q.toString();
    return apiFetch<ListCandidatesResponse>(
      `/library/monitors/${encodeURIComponent(String(catalogKey))}/candidates${qs ? `?${qs}` : ""}`,
      { signal },
    );
  },

  grab: (catalogKey: string | number, body: GrabCandidateRequest): Promise<GrabCandidateResponse> =>
    apiFetch<GrabCandidateResponse>(
      `/library/monitors/${encodeURIComponent(String(catalogKey))}/grab`,
      {
        method: "POST",
        body: JSON.stringify(body),
      },
    ),

  arrSyncSafe: async (signal?: AbortSignal): Promise<ArrSyncResponse> => {
    try {
      const res = await apiFetch<ArrSyncResponse>("/library/arr/sync", { signal });
      return {
        sources: Array.isArray(res?.sources) ? res.sources : [],
        status: res?.status && typeof res.status === "object" ? res.status : {},
      };
    } catch (e) {
      if (e instanceof DOMException && e.name === "AbortError") throw e;
      if (e instanceof ApiError && (e.status === 404 || e.status === 501 || e.status === 503)) {
        return { sources: [], status: {} };
      }
      return { sources: [], status: {} };
    }
  },
};
