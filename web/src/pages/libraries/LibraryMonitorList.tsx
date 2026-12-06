import {
  Badge,
  Button,
  Checkbox,
  EmptyState,
  Input,
  cn,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import {
  Clock,
  Film,
  HardDrive,
  LayoutGrid,
  List,
  Plus,
  RefreshCw,
  Search,
  Tag,
  Trash2,
  Tv,
  X,
} from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useInRouterContext, useSearchParams } from "react-router-dom";
import { ActionMenu } from "../../components/ActionMenu";
import { Artwork } from "../../components/Artwork";
import { BulkBar } from "../../components/BulkBar";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { PosterCard } from "../../components/Poster";
import { StatusDot } from "../../components/status";
import { ToolbarPicker, type ToolbarOption } from "../../components/ToolbarPicker";
import { t, tn } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { api, errorMessage, isAbort } from "../../lib/api";
import type { TitleCard, TitleDetail } from "../../lib/contract";
import { formatBytes } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import { AddToLibraryDrawer } from "./browser/AddToLibraryDrawer";
import { InteractiveSearchDrawer } from "./InteractiveSearchDrawer";
import {
  libraryMonitorsApi,
  monitorModeLabel,
  statusFilterToApiParam,
  type InteractiveSearchTarget,
  type LibraryMonitor,
  type LibraryMonitorDetailResponse,
  type LibraryStatusFilter,
} from "./libraryMonitorsApi";
import { MonitorDetailDrawer, buildMonitorMenuItems } from "./MonitorDetailDrawer";
import {
  MONITOR_STATUS_FILTERS,
  MonitorStatusBadge,
  displayStatusLevel,
  effectiveMonitorStatus,
  formatUnixDateTime,
  formatUnixRelative,
  summarizeReleases,
} from "./monitorStatus";

export interface LibraryMonitorListProps {
  /** Scope to Movies or Shows; omit to allow switching between both. */
  mediaType?: "movie" | "show";
  /** Optional preloaded quality profiles (otherwise loaded from /config). */
  qualityProfiles?: string[];
  /** Optional preloaded title details keyed by catalog_key string (useful in tests/preloads). */
  initialTitles?: ReadonlyMap<string, TitleDetail>;
  /** Optional preloaded monitor details keyed by catalog_key string. */
  initialDetails?: ReadonlyMap<string, LibraryMonitorDetailResponse>;
  /** Initial catalog key to open in the detail drawer (e.g., from URL search param). */
  initialSelectedKey?: number | null;
  /** Season to expand when the detail drawer opens (e.g., from a `?season=` deep link). */
  initialFocusSeason?: number | null;
  /** Deep link (from `?key=&season=&episode=`) to open in the detail drawer. */
  deepLink?: LibraryDeepLink | null;
  /** Called once a deep link's drawer is closed so the caller can drop the URL state. */
  onDeepLinkClosed?: () => void;
  /** Optional WI-5038 Interactive Search callback. */
  onInteractiveSearch?: (target: InteractiveSearchTarget) => void;
  /** Optional WI-5038 Interactive Search drawer slot. */
  renderInteractiveSearch?: (
    target: InteractiveSearchTarget | null,
    onClose: () => void,
  ) => ReactNode;
}

/** A title (and optional season/episode) to open from the URL. */
export interface LibraryDeepLink {
  key: number;
  season: number | null;
  episode: number | null;
}

const ENRICH_CONCURRENCY = 6;

function parseNonNegativeInt(raw: string | null): number | null {
  if (raw === null || !/^[0-9]+$/.test(raw)) return null;
  const n = Number(raw);
  return Number.isSafeInteger(n) ? n : null;
}

/** Reads `?key=<catalog_key>&season=<S>&episode=<E>` into a deep link, or null. */
export function parseLibraryDeepLink(params: URLSearchParams): LibraryDeepLink | null {
  const key = parseNonNegativeInt(params.get("key"));
  if (key === null || key <= 0) return null;
  return {
    key,
    season: parseNonNegativeInt(params.get("season")),
    episode: parseNonNegativeInt(params.get("episode")),
  };
}

/**
 * Movies & Shows Library status view. Inside a router it opens the detail
 * drawer for a `?key=<catalog_key>` URL (optional `season` and `episode`) and
 * drops those params again once the drawer closes.
 */
export function LibraryMonitorList(props: LibraryMonitorListProps) {
  const inRouter = useInRouterContext();
  return inRouter ? <RoutedLibraryMonitorList {...props} /> : <MonitorList {...props} />;
}

function RoutedLibraryMonitorList(props: LibraryMonitorListProps) {
  const [params, setParams] = useSearchParams();
  const deepLink = useMemo(() => parseLibraryDeepLink(params), [params]);
  const onDeepLinkClosed = useCallback(() => {
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev);
        next.delete("key");
        next.delete("season");
        next.delete("episode");
        return next;
      },
      { replace: true },
    );
  }, [setParams]);
  return <MonitorList {...props} deepLink={deepLink} onDeepLinkClosed={onDeepLinkClosed} />;
}

/**
 * Movies & Shows Library status view backed by GET /api/library/monitors.
 * Supports filtering by status, quality profile, and collections/tags; displays
 * semantic health badges and stored release quality/size/last-verified metadata;
 * opens MonitorDetailDrawer for episode monitoring and manual release actions.
 */
function MonitorList({
  mediaType,
  qualityProfiles,
  initialTitles,
  initialDetails,
  initialSelectedKey = null,
  initialFocusSeason = null,
  deepLink = null,
  onDeepLinkClosed,
  onInteractiveSearch,
  renderInteractiveSearch,
}: LibraryMonitorListProps) {
  const { locale } = useLocale();
  const [statusFilter, setStatusFilter] = useState<LibraryStatusFilter>("");
  const [profileFilter, setProfileFilter] = useState("");
  const [tagOrCollection, setTagOrCollection] = useState("");
  const [searchQuery, setSearchQuery] = useState("");
  const [viewMode, setViewMode] = useState<"list" | "grid">("list");
  const [selectedKey, setSelectedKey] = useState<number | null>(initialSelectedKey);
  const [focusSeason, setFocusSeason] = useState<number | null>(initialFocusSeason);
  const [addOpen, setAddOpen] = useState(false);
  const [selectedIds, setSelectedIds] = useState<Set<number>>(new Set());
  const [busyKey, setBusyKey] = useState<number | "bulk" | null>(null);
  const [interactiveTarget, setInteractiveTarget] = useState<InteractiveSearchTarget | null>(null);

  // Known tags & profiles accumulated across unfiltered loads so pickers stay populated when filtered.
  const [knownTags, setKnownTags] = useState<string[]>([]);
  const [knownProfiles, setKnownProfiles] = useState<string[]>([]);

  // Per-title catalog & release detail cache.
  const [titlesByKey, setTitlesByKey] = useState<Record<string, TitleDetail>>(() =>
    initialTitles ? Object.fromEntries(initialTitles.entries()) : {},
  );
  const [detailsByKey, setDetailsByKey] = useState<Record<string, LibraryMonitorDetailResponse>>(
    () => (initialDetails ? Object.fromEntries(initialDetails.entries()) : {}),
  );
  const enrichedRef = useRef<Set<string>>(
    new Set([...(initialTitles?.keys() ?? []), ...(initialDetails?.keys() ?? [])]),
  );

  // Open the drawer for a deep link on mount and whenever the URL targets a new title.
  const deepKey = deepLink?.key ?? null;
  const deepSeason = deepLink?.season ?? null;
  const deepEpisode = deepLink?.episode ?? null;
  useEffect(() => {
    if (deepKey === null) return;
    setSelectedKey(deepKey);
    setFocusSeason(deepSeason);
  }, [deepKey, deepSeason, deepEpisode]);

  const closeDetail = useCallback(() => {
    setSelectedKey(null);
    setFocusSeason(null);
    if (deepKey !== null) onDeepLinkClosed?.();
  }, [deepKey, onDeepLinkClosed]);

  const selectedTag = tagOrCollection.startsWith("tag:") ? tagOrCollection.slice(4) : "";
  const selectedCollection = tagOrCollection.startsWith("collection:")
    ? tagOrCollection.slice(11)
    : "";

  const apiStatus = statusFilterToApiParam(statusFilter);

  const monitorsState = useAsync(
    (signal) =>
      libraryMonitorsApi.list(
        {
          media_type: mediaType,
          status: apiStatus,
          quality_profile: profileFilter || undefined,
          tag: selectedTag || undefined,
        },
        signal,
      ),
    [mediaType, apiStatus, profileFilter, selectedTag],
  );

  const configState = useAsync(
    () =>
      qualityProfiles === undefined ? api.getConfig().catch(() => null) : Promise.resolve(null),
    [qualityProfiles === undefined],
  );

  const monitors = monitorsState.data ?? [];

  // Record observed tags & quality profiles for filter menus.
  useEffect(() => {
    if (!monitors.length) return;
    setKnownTags((prev) => {
      const next = new Set(prev);
      for (const m of monitors) {
        for (const tag of m.tags ?? []) {
          if (tag.trim()) next.add(tag.trim());
        }
      }
      return next.size === prev.length ? prev : [...next].sort((a, b) => a.localeCompare(b));
    });
    setKnownProfiles((prev) => {
      const next = new Set(prev);
      for (const m of monitors) {
        if (m.quality_profile?.trim()) next.add(m.quality_profile.trim());
      }
      return next.size === prev.length ? prev : [...next].sort((a, b) => a.localeCompare(b));
    });
  }, [monitors]);

  // Lazily enrich visible monitors with catalog title metadata + stored release detail.
  useEffect(() => {
    const pending = monitors.filter((m) => !enrichedRef.current.has(String(m.catalog_key)));
    if (pending.length === 0) return;

    const ctl = new AbortController();
    let idx = 0;

    const worker = async () => {
      while (!ctl.signal.aborted && idx < pending.length) {
        const m = pending[idx++]!;
        const keyStr = String(m.catalog_key);
        enrichedRef.current.add(keyStr);
        try {
          const [titleRes, detailRes] = await Promise.all([
            api.title(keyStr).catch(() => null),
            libraryMonitorsApi.get(m.catalog_key, ctl.signal).catch(() => null),
          ]);
          if (ctl.signal.aborted) return;
          if (titleRes) {
            setTitlesByKey((prev) => ({ ...prev, [keyStr]: titleRes }));
          }
          if (detailRes) {
            setDetailsByKey((prev) => ({ ...prev, [keyStr]: detailRes }));
          }
        } catch (err) {
          if (isAbort(err)) return;
        }
      }
    };

    const workers = Array.from({ length: Math.min(ENRICH_CONCURRENCY, pending.length) }, () =>
      worker(),
    );
    void Promise.all(workers);
    return () => ctl.abort();
  }, [monitors]);

  const invalidateKey = useCallback((catalogKey?: number) => {
    if (catalogKey !== undefined) {
      enrichedRef.current.delete(String(catalogKey));
    } else {
      enrichedRef.current.clear();
    }
  }, []);

  const refreshAll = useCallback(
    async (catalogKey?: number) => {
      invalidateKey(catalogKey);
      await monitorsState.reload();
    },
    [invalidateKey, monitorsState.reload],
  );

  const profileOptions = useMemo<ToolbarOption<string>[]>(() => {
    const set = new Set<string>(qualityProfiles ?? []);
    for (const p of configState.data?.quality?.profiles ?? []) {
      if (p.name) set.add(p.name);
    }
    for (const p of knownProfiles) set.add(p);
    if (profileFilter) set.add(profileFilter);
    return [
      { value: "", label: t("All profiles") },
      ...[...set].sort((a, b) => a.localeCompare(b)).map((p) => ({ value: p, label: p })),
    ];
  }, [qualityProfiles, configState.data, knownProfiles, profileFilter, locale]);

  const knownCollections = useMemo(() => {
    const set = new Set<string>();
    for (const detail of Object.values(titlesByKey)) {
      if (detail.collection?.name) set.add(detail.collection.name);
    }
    return [...set].sort((a, b) => a.localeCompare(b));
  }, [titlesByKey]); // i18n: memo holds no copy

  const tagCollectionOptions = useMemo<ToolbarOption<string>[]>(() => {
    const opts: ToolbarOption<string>[] = [{ value: "", label: t("All collections & tags") }];
    for (const col of knownCollections) {
      opts.push({
        value: `collection:${col}`,
        label: col,
        group: t("Collections"),
      });
    }
    for (const tag of knownTags) {
      opts.push({
        value: `tag:${tag}`,
        label: tag,
        group: t("Tags"),
      });
    }
    return opts;
  }, [knownCollections, knownTags, locale]);

  const statusOptions = useMemo<ToolbarOption<LibraryStatusFilter>[]>(
    () =>
      MONITOR_STATUS_FILTERS.map((opt) => ({
        value: opt.value,
        label: opt.label,
        icon: opt.value ? (
          <StatusDot
            level={displayStatusLevel(opt.value === "validating" ? "validating" : opt.value)}
          />
        ) : undefined,
      })),
    [locale],
  );

  // Enriched rows + client-side filtering for Unreleased, Collections, and Search query.
  const rows = useMemo(() => {
    const needle = searchQuery.trim().toLowerCase();
    return monitors
      .map((monitor) => {
        const keyStr = String(monitor.catalog_key);
        const title = titlesByKey[keyStr] ?? null;
        const detail = detailsByKey[keyStr] ?? null;
        const displayStatus = effectiveMonitorStatus(monitor, title, detail?.episodes);
        const summary = summarizeReleases(detail?.releases, monitor.quality_profile);
        const titleName =
          title?.title ||
          (monitor.tmdb_id > 0
            ? t("TMDB #{id}", { id: monitor.tmdb_id })
            : String(monitor.catalog_key));
        return { monitor, title, detail, displayStatus, summary, titleName };
      })
      .filter((row) => {
        if (statusFilter === "unreleased" && row.displayStatus !== "unreleased") return false;
        if (statusFilter === "missing" && row.displayStatus === "unreleased") return false;
        if (selectedCollection && row.title?.collection?.name !== selectedCollection) return false;
        if (needle) {
          const hay = [
            row.titleName,
            row.monitor.quality_profile,
            row.summary.primary?.release_title ?? "",
            ...(row.monitor.tags ?? []),
            row.title?.collection?.name ?? "",
          ]
            .join(" ")
            .toLowerCase();
          if (!hay.includes(needle)) return false;
        }
        return true;
      });
  }, [monitors, titlesByKey, detailsByKey, statusFilter, selectedCollection, searchQuery, locale]);

  const hasActiveFilters = Boolean(
    statusFilter || profileFilter || tagOrCollection || searchQuery.trim(),
  );

  const monitorsMap = useMemo(
    () => new Map(monitors.map((m) => [String(m.catalog_key), m])),
    [monitors],
  ); // i18n: memo holds no copy

  const triggerInteractive = (target: InteractiveSearchTarget) => {
    onInteractiveSearch?.(target);
    setInteractiveTarget(target);
  };

  const runAutoSearch = async (m: LibraryMonitor) => {
    setBusyKey(m.catalog_key);
    try {
      const res = await libraryMonitorsApi.search(m.catalog_key);
      toast.success(
        res.created > 0
          ? tn(
              res.created,
              "Queued validation search for {count} item.",
              "Queued validation search for {count} items.",
            )
          : t("Search is already queued."),
      );
      await refreshAll(m.catalog_key);
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  const runReverify = async (m: LibraryMonitor) => {
    setBusyKey(m.catalog_key);
    try {
      const res = await libraryMonitorsApi.reverify(m.catalog_key);
      if (res.playable) {
        toast.success(t("Release verified healthy."));
      } else {
        toast.error(t("Release failed verification and was marked decayed."), {
          description: res.verdict.reason,
        });
      }
      await refreshAll(m.catalog_key);
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  const runBlocklist = async (m: LibraryMonitor, titleName: string) => {
    const ok = await confirmDialog({
      title: t("Blocklist & replace “{title}”?", { title: titleName }),
      message: t(
        "The current validated release will be blocklisted and Ether will search for a replacement.",
      ),
      confirmLabel: t("Blocklist & replace"),
      tone: "danger",
    });
    if (!ok) return;
    setBusyKey(m.catalog_key);
    try {
      await libraryMonitorsApi.blocklist(m.catalog_key);
      toast.success(t("Blocklisted release and queued a replacement."));
      await refreshAll(m.catalog_key);
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  const runRemove = async (m: LibraryMonitor, titleName: string) => {
    const ok = await confirmDialog({
      title: t("Remove “{title}” from Library?", { title: titleName }),
      message: t(
        "Monitoring and stored validated releases for this title will be removed. Watch history is kept.",
      ),
      confirmLabel: t("Remove from Library"),
      tone: "danger",
    });
    if (!ok) return;
    setBusyKey(m.catalog_key);
    try {
      await libraryMonitorsApi.remove(m.catalog_key);
      toast.success(t("Removed “{title}” from Library.", { title: titleName }));
      setSelectedIds((prev) => {
        const next = new Set(prev);
        next.delete(m.catalog_key);
        return next;
      });
      await refreshAll(m.catalog_key);
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  const runBulkSearch = async () => {
    const keys = [...selectedIds];
    if (keys.length === 0) return;
    setBusyKey("bulk");
    try {
      let createdTotal = 0;
      for (const k of keys) {
        const res = await libraryMonitorsApi.search(k);
        createdTotal += res.created;
      }
      toast.success(
        createdTotal > 0
          ? tn(
              createdTotal,
              "Queued validation search for {count} item.",
              "Queued validation search for {count} items.",
            )
          : t("Search is already queued."),
      );
      setSelectedIds(new Set());
      await refreshAll();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  const runBulkRemove = async () => {
    const keys = [...selectedIds];
    if (keys.length === 0) return;
    const ok = await confirmDialog({
      title: tn(
        keys.length,
        "Remove {count} title from Library?",
        "Remove {count} titles from Library?",
      ),
      message: t(
        "Monitoring and stored validated releases for the selected titles will be removed. Watch history is kept.",
      ),
      confirmLabel: t("Remove from Library"),
      tone: "danger",
    });
    if (!ok) return;
    setBusyKey("bulk");
    try {
      for (const k of keys) {
        await libraryMonitorsApi.remove(k);
      }
      toast.success(
        tn(
          keys.length,
          "Removed {count} title from Library.",
          "Removed {count} titles from Library.",
        ),
      );
      setSelectedIds(new Set());
      await refreshAll();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  const toggleSelect = (key: number) => {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  };

  const clearFilters = () => {
    setStatusFilter("");
    setProfileFilter("");
    setTagOrCollection("");
    setSearchQuery("");
  };

  return (
    <div className="space-y-4">
      {/* Filter & action toolbar */}
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative min-w-48 flex-1 sm:max-w-72">
          <Search
            size={14}
            className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-subtle"
            aria-hidden
          />
          <Input
            value={searchQuery}
            onChange={(e) => setSearchQuery(e.currentTarget.value)}
            placeholder={
              mediaType === "show"
                ? t("Filter monitored shows…")
                : mediaType === "movie"
                  ? t("Filter monitored movies…")
                  : t("Filter monitored titles…")
            }
            aria-label={t("Filter monitored titles")}
            className="h-8 pl-8 text-sm"
          />
        </div>

        <ToolbarPicker<LibraryStatusFilter>
          ariaLabel={t("Filter by status")}
          value={statusFilter}
          options={statusOptions}
          onChange={setStatusFilter}
        />

        <ToolbarPicker<string>
          ariaLabel={t("Filter by quality profile")}
          value={profileFilter}
          options={profileOptions}
          onChange={setProfileFilter}
        />

        <ToolbarPicker<string>
          ariaLabel={t("Filter by collection or tag")}
          value={tagOrCollection}
          options={tagCollectionOptions}
          onChange={setTagOrCollection}
          trigger={
            <span className="inline-flex min-w-0 items-center gap-1.5">
              <Tag size={13} className="shrink-0 text-fg-muted" aria-hidden />
              <span className="truncate">
                {selectedTag || selectedCollection || t("Collections & tags")}
              </span>
            </span>
          }
        />

        {hasActiveFilters ? (
          <Button size="sm" variant="ghost" onClick={clearFilters}>
            <X size={13} aria-hidden />
            {t("Clear filters")}
          </Button>
        ) : null}

        <div className="ml-auto flex items-center gap-1.5">
          <Button
            size="sm"
            variant="ghost"
            aria-label={t("Refresh")}
            onClick={() => void refreshAll()}
          >
            <RefreshCw size={14} className={monitorsState.loading ? "animate-spin" : undefined} />
          </Button>
          <div className="inline-flex rounded-lg border border-border bg-surface p-0.5">
            <Button
              size="icon"
              variant={viewMode === "list" ? "secondary" : "ghost"}
              className="size-7"
              aria-label={t("List view")}
              aria-pressed={viewMode === "list"}
              onClick={() => setViewMode("list")}
            >
              <List size={14} />
            </Button>
            <Button
              size="icon"
              variant={viewMode === "grid" ? "secondary" : "ghost"}
              className="size-7"
              aria-label={t("Grid view")}
              aria-pressed={viewMode === "grid"}
              onClick={() => setViewMode("grid")}
            >
              <LayoutGrid size={14} />
            </Button>
          </div>
          <Button size="sm" onClick={() => setAddOpen(true)}>
            <Plus size={14} aria-hidden />
            {t("Add to Library")}
          </Button>
        </div>
      </div>

      {/* Results count */}
      {!monitorsState.loading || monitorsState.data ? (
        <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-fg-muted">
          <span role="status">
            {hasActiveFilters
              ? tn(rows.length, "{count} matching title", "{count} matching titles")
              : tn(rows.length, "{count} monitored title", "{count} monitored titles")}
          </span>
        </div>
      ) : null}

      {/* Main list / grid / empty / error states */}
      {monitorsState.error ? (
        <ErrorPanel error={monitorsState.error} onRetry={() => void monitorsState.reload()} />
      ) : monitorsState.loading && !monitorsState.data ? (
        <LoadingRows rows={5} />
      ) : rows.length === 0 ? (
        <EmptyState
          icon={mediaType === "show" ? <Tv size={24} /> : <Film size={24} />}
          title={
            hasActiveFilters
              ? t("No matching titles")
              : mediaType === "show"
                ? t("No monitored shows yet")
                : mediaType === "movie"
                  ? t("No monitored movies yet")
                  : t("No monitored titles yet")
          }
          description={
            hasActiveFilters
              ? t("Try adjusting or clearing your status, profile, or tag filters.")
              : t(
                  "Add movies or TV shows from TMDB Discover to pre-validate and monitor their releases.",
                )
          }
          action={
            hasActiveFilters ? (
              <Button variant="outline" onClick={clearFilters}>
                {t("Clear filters")}
              </Button>
            ) : (
              <Button onClick={() => setAddOpen(true)}>
                <Plus size={14} aria-hidden />
                {t("Add to Library")}
              </Button>
            )
          }
        />
      ) : viewMode === "grid" ? (
        <div
          className="grid grid-cols-[repeat(auto-fill,minmax(9.5rem,1fr))] gap-4"
          role="list"
          aria-label={t("Monitored library titles")}
        >
          {rows.map(({ monitor, title, displayStatus, summary, titleName }) => {
            const card: TitleCard = title ?? {
              key: String(monitor.catalog_key),
              type: monitor.media_type,
              title: titleName,
            };
            const subtitle = [
              summary.qualityLabel,
              summary.totalBytes > 0 ? formatBytes(summary.totalBytes) : null,
            ]
              .filter(Boolean)
              .join(" · ");
            return (
              <div key={monitor.catalog_key} role="listitem" className="space-y-1">
                <PosterCard
                  item={card}
                  badge={<MonitorStatusBadge status={displayStatus} />}
                  reason={subtitle}
                  onClick={() => setSelectedKey(monitor.catalog_key)}
                />
                <p
                  className="truncate px-0.5 text-[11px] text-fg-subtle"
                  title={formatUnixDateTime(summary.lastCheckedAt)}
                >
                  {formatUnixRelative(summary.lastCheckedAt)}
                </p>
              </div>
            );
          })}
        </div>
      ) : (
        <div
          className="overflow-hidden rounded-xl border border-border bg-surface"
          role="region"
          aria-label={t("Monitored library titles")}
        >
          <ul className="divide-y divide-border-subtle">
            {rows.map(({ monitor, title, detail, displayStatus, summary, titleName }) => {
              const checked = selectedIds.has(monitor.catalog_key);
              const rowBusy = busyKey === monitor.catalog_key || busyKey === "bulk";
              const hasRelease =
                (detail?.releases?.length ?? 0) > 0 ||
                monitor.releases_ready > 0 ||
                monitor.releases_decayed > 0 ||
                monitor.releases_failed > 0;
              const menuItems = buildMonitorMenuItems({
                monitor,
                titleName,
                hasRelease,
                busy: rowBusy,
                onAutoSearch: () => void runAutoSearch(monitor),
                onReverify: () => void runReverify(monitor),
                onBlocklist: () => void runBlocklist(monitor, titleName),
                onRemove: () => void runRemove(monitor, titleName),
                onInteractiveSearch: triggerInteractive,
              });

              return (
                <li
                  key={monitor.catalog_key}
                  className={cn(
                    "flex flex-wrap items-center gap-3 px-3.5 py-3 transition-colors hover:bg-surface-hover/50",
                    checked && "bg-primary-subtle/30",
                  )}
                >
                  <Checkbox
                    checked={checked}
                    aria-label={t("Select {title}", { title: titleName })}
                    onChange={() => toggleSelect(monitor.catalog_key)}
                  />
                  <button
                    type="button"
                    onClick={() => setSelectedKey(monitor.catalog_key)}
                    className="flex min-w-0 flex-1 items-center gap-3 rounded-md text-left focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
                  >
                    <Artwork
                      src={title?.poster}
                      alt=""
                      icon={monitor.media_type === "show" ? <Tv size={16} /> : <Film size={16} />}
                      className="aspect-[2/3] w-10 shrink-0 rounded-md"
                    />
                    <div className="min-w-0 flex-1 space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="truncate text-sm font-semibold text-fg">{titleName}</span>
                        {title?.year ? (
                          <span className="text-xs tabular-nums text-fg-subtle">{title.year}</span>
                        ) : null}
                        <MonitorStatusBadge status={displayStatus} />
                      </div>
                      <div className="flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-fg-muted">
                        <span className="inline-flex items-center gap-1">
                          <HardDrive size={12} aria-hidden />
                          {summary.qualityLabel}
                          {summary.totalBytes > 0 ? ` · ${formatBytes(summary.totalBytes)}` : ""}
                        </span>
                        <span
                          className="inline-flex items-center gap-1"
                          title={formatUnixDateTime(summary.lastCheckedAt)}
                        >
                          <Clock size={12} aria-hidden />
                          {formatUnixRelative(summary.lastCheckedAt)}
                        </span>
                        {monitor.media_type === "show" ? (
                          <span>
                            {monitorModeLabel(monitor.monitor_mode)}
                            {monitor.episodes_total > 0
                              ? ` · ${t("{ready} / {monitored} ready", {
                                  ready: monitor.releases_ready,
                                  monitored: monitor.episodes_monitored,
                                })}`
                              : ""}
                          </span>
                        ) : null}
                      </div>
                      {monitor.tags.length > 0 || title?.collection?.name ? (
                        <div className="flex flex-wrap items-center gap-1 pt-0.5">
                          {title?.collection?.name ? (
                            <Badge variant="outline" className="text-[11px]">
                              {title.collection.name}
                            </Badge>
                          ) : null}
                          {monitor.tags.map((tag) => (
                            <Badge key={tag} variant="secondary" className="text-[11px]">
                              {tag}
                            </Badge>
                          ))}
                        </div>
                      ) : null}
                    </div>
                  </button>
                  <ActionMenu
                    label={t("More actions for {name}", { name: titleName })}
                    items={menuItems}
                  />
                </li>
              );
            })}
          </ul>
        </div>
      )}

      {selectedIds.size > 0 ? (
        <BulkBar
          count={selectedIds.size}
          busy={busyKey === "bulk"}
          label={t("Library bulk actions")}
          onClear={() => setSelectedIds(new Set())}
        >
          <Button
            size="sm"
            variant="outline"
            disabled={busyKey !== null}
            onClick={() => void runBulkSearch()}
          >
            <Search size={14} aria-hidden />
            {t("Auto-search")}
          </Button>
          <Button
            size="sm"
            variant="outline"
            disabled={busyKey !== null}
            onClick={() => void runBulkRemove()}
          >
            <Trash2 size={14} aria-hidden />
            {t("Remove from Library")}
          </Button>
        </BulkBar>
      ) : null}

      <AddToLibraryDrawer
        open={addOpen}
        mediaType={mediaType ?? ""}
        monitors={monitorsMap}
        qualityProfiles={qualityProfiles}
        onClose={() => setAddOpen(false)}
        onAdded={() => {
          void refreshAll();
        }}
        onOpenDetail={(key) => {
          setAddOpen(false);
          const num = Number(key);
          if (Number.isSafeInteger(num) && num > 0) setSelectedKey(num);
        }}
      />

      <MonitorDetailDrawer
        catalogKey={selectedKey}
        initialTitle={selectedKey !== null ? (titlesByKey[String(selectedKey)] ?? null) : null}
        qualityProfiles={qualityProfiles}
        focusSeason={focusSeason}
        onClose={closeDetail}
        onChanged={() => {
          void refreshAll(selectedKey ?? undefined);
        }}
        onRemoved={(key) => {
          closeDetail();
          void refreshAll(key);
        }}
        onInteractiveSearch={onInteractiveSearch}
        renderInteractiveSearch={renderInteractiveSearch}
      />

      {!selectedKey ? (
        renderInteractiveSearch ? (
          renderInteractiveSearch(interactiveTarget, () => setInteractiveTarget(null))
        ) : (
          <InteractiveSearchDrawer
            target={interactiveTarget}
            qualityProfiles={qualityProfiles}
            episodes={
              interactiveTarget && interactiveTarget.mediaType === "show"
                ? detailsByKey[String(interactiveTarget.catalogKey)]?.episodes
                : undefined
            }
            onClose={() => setInteractiveTarget(null)}
            onGrabbed={() => {
              void refreshAll(interactiveTarget?.catalogKey);
            }}
          />
        )
      ) : null}
    </div>
  );
}
