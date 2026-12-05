import { PluginFailureDetails, pluginFailureSentence } from "../../components/PluginFailure";
import { LibrarySourceIcon, sourceLabel } from "./CatalogueSources";
import {
  Badge,
  Button,
  EmptyState,
  Switch,
  confirmDialog,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import {
  ArrowLeft,
  ArrowRight,
  Clapperboard,
  EyeOff,
  Film,
  Pencil,
  Plus,
  RefreshCw,
  Search,
  Trash2,
  Tv,
} from "lucide-react";
import { useEffect, useMemo, useState, type ReactNode } from "react";
import { Link, Navigate, Route, Routes, useNavigate } from "react-router-dom";
import { useApp } from "../../app-context";
import { ActionMenu } from "../../components/ActionMenu";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows, SectionHeading } from "../../components/feedback";
import { DomainPage, type PageTab } from "../../components/layout";
import { DragHandle, SortableList, arrayMove } from "../../components/Sortable";
import { LevelBadge } from "../../components/status";
import { localized, t, tn, tx } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatNumber } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import { librariesApi, publishedTo, type Library, type LibrarySync } from "./api";
import { AddToLibraryDrawer } from "./browser/AddToLibraryDrawer";
import { libraryMonitorsApi } from "./libraryMonitorsApi";
import { NewLibraryDrawer } from "./LibraryEditor";
import { LibraryMonitorList } from "./LibraryMonitorList";
import { LibraryPage } from "./LibraryPage";
import { LibraryVisibilityWarning } from "./LibraryVisibilityWarning";
import {
  formatDeleteGuardSummary,
  formatItemStorageSummary,
  resolveDeleteGuard,
} from "./syncStatus";
import "./libraries.css";

const LIBRARY_ROOT_TABS: readonly PageTab[] = localized(() => [
  { key: "overview", label: t("Overview") },
  { key: "all", label: t("All") },
  { key: "movies", label: t("Movies") },
  { key: "shows", label: t("Shows") },
]);

function libraryRootTabHref(key: string): string {
  return key === "overview" ? "/libraries" : `/libraries/${key}`;
}

export default function Libraries() {
  return (
    <Routes>
      <Route index element={<LibrariesList />} />
      <Route path="all" element={<MonitoredLibraryPage />} />
      <Route path="movies" element={<MonitoredLibraryPage mediaType="movie" />} />
      <Route path="shows" element={<MonitoredLibraryPage mediaType="show" />} />
      <Route path=":id/:tab?" element={<LibraryPage />} />
      <Route path="*" element={<Navigate to="/libraries" replace />} />
    </Routes>
  );
}

function MonitoredLibraryPage({ mediaType }: { mediaType?: "movie" | "show" }) {
  return (
    <DomainPage
      title={t("Libraries")}
      description={
        mediaType === "show"
          ? t("Monitored TV shows, season and episode health, and validated releases.")
          : mediaType === "movie"
            ? t("Monitored movies, release health, and validation status.")
            : t("Monitored library titles")
      }
      base="/libraries"
      tabs={LIBRARY_ROOT_TABS}
      active={mediaType === "show" ? "shows" : mediaType === "movie" ? "movies" : "all"}
      tabHref={libraryRootTabHref}
    >
      <LibraryMonitorList mediaType={mediaType} />
    </DomainPage>
  );
}

function sourceBadge(lib: Library): string {
  if (lib.source === "builtin") return lib.mediaType === "show" ? t("TV shows") : t("Movies");
  if (lib.source === "catalogue") return t("Catalogue sources");
  if (lib.source === "collection") return t("Collection");
  return lib.pluginName || lib.pluginId || t("Plugin");
}

function protocolLabel(key: string): string {
  switch (key) {
    case "vela":
      return "Vela";
    case "plex":
      return "Plex";
    case "mediaBrowser":
      return t("Jellyfin & Emby");
    case "stremio":
      return "Stremio";
    case "xtream":
      return "Xtream";
    case "silo":
      return "Silo";
    default:
      return t("Its own app");
  }
}

export function isDisabledPluginError(raw?: string): boolean {
  if (!raw) return false;
  return raw.toLowerCase().includes("plugin is disabled");
}

export function formatLibrarySyncError(raw: string, sync?: LibrarySync | null): ReactNode {
  const guard = resolveDeleteGuard(sync ?? (raw ? ({ lastError: raw } as LibrarySync) : undefined));
  if (guard) {
    return formatDeleteGuardSummary(guard);
  }
  if (sync?.failure) return pluginFailureSentence(sync.failure);
  const lower = raw.trim().toLowerCase();
  if (lower.includes("plugin is disabled")) {
    return tx("Its plugin is turned off. Turn it on in {link}.", {
      link: (
        <Link to="/plugins/installed" className="font-medium underline hover:text-fg">
          {t("Plugins")}
        </Link>
      ),
    });
  }
  if (lower === "plugins: not found") {
    return tx("Its plugin is not installed. Check {link}.", {
      link: (
        <Link to="/plugins/installed" className="font-medium underline hover:text-fg">
          {t("Plugins")}
        </Link>
      ),
    });
  }
  if (lower === "plugins: plugin was revoked") {
    return t("Its plugin was disabled for safety.");
  }
  if (lower === "plugins: no runtime registered for this plugin") {
    return t("Its plugin runtime is unavailable right now.");
  }
  if (lower === "plugins: host service unavailable") {
    return t("A service this plugin needs is unavailable right now.");
  }
  if (lower === "plugins: storage quota exceeded") {
    return t("Its plugin ran out of storage space.");
  }
  if (lower === "plugins: permission denied") {
    return t("Its plugin is missing a required permission.");
  }
  return raw.replace(/^plugins:\s*/i, "");
}

function LibrariesList() {
  const navigate = useNavigate();
  const { health } = useApp();
  const list = useAsync((signal) => librariesApi.list(signal), []);
  const registry = useAsync((signal) => librariesApi.catalogueSources(signal), []);
  const monitors = useAsync((signal) => libraryMonitorsApi.listSafe({}, signal), []);
  const arrSync = useAsync((signal) => libraryMonitorsApi.arrSyncSafe(signal), []);
  const monitorsByKey = useMemo(
    () => new Map((monitors.data ?? []).map((m) => [String(m.catalog_key), m])),
    [monitors.data],
  ); // i18n: memo holds no copy
  const monitoredCounts = useMemo(() => {
    const items = monitors.data ?? [];
    const tally = (mediaType: "movie" | "show") => {
      let total = 0;
      let ready = 0;
      let missing = 0;
      for (const m of items) {
        if (m.media_type !== mediaType) continue;
        total += 1;
        if (m.status === "ready") ready += 1;
        else if (m.status === "missing" || m.status === "decayed" || m.status === "failed") {
          missing += 1;
        }
      }
      return { total, ready, missing };
    };
    return { movie: tally("movie"), show: tally("show") };
  }, [monitors.data]); // i18n: memo holds no copy
  const arrSources = arrSync.data?.sources ?? [];
  const arrStatus = arrSync.data?.status ?? {};
  const [creating, setCreating] = useState(false);
  const [discoverOpen, setDiscoverOpen] = useState(false);
  const [renaming, setRenaming] = useState<Library | null>(null);
  const [nameDraft, setNameDraft] = useState("");
  const [busy, setBusy] = useState(false);
  const catalogHealth = health.find((h) => h.id === "catalog");
  const libs = list.data ?? [];
  const needsRefresh = libs.some((l) => l.sync?.running || l.visibilityPending);

  useEffect(() => {
    if (!needsRefresh) return;
    const timer = window.setInterval(() => {
      void list.reload();
    }, 2500);
    return () => window.clearInterval(timer);
  }, [needsRefresh, list.reload]);

  const act = async (run: () => Promise<unknown>, done?: string, failure?: string) => {
    setBusy(true);
    try {
      await run();
      await list.reload();
      if (done) toast.success(done);
    } catch (e) {
      toast.error(failure ?? errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const applyOrder = (next: Library[]) => {
    const rawSlots = libs.map((l) => l.sort).sort((a, b) => a - b);
    const hasDuplicates = rawSlots.some((s, idx) => idx > 0 && s === rawSlots[idx - 1]);
    const targetSort = (idx: number) => (hasDuplicates ? idx + 1 : (rawSlots[idx] ?? idx + 1));
    void act(async () => {
      for (let idx = 0; idx < next.length; idx++) {
        const lib = next[idx]!;
        const want = targetSort(idx);
        if (lib.sort !== want) {
          await librariesApi.patch(lib.id, { sort: want });
        }
      }
    });
  };

  const move = (index: number, dir: -1 | 1) => {
    const to = index + dir;
    if (to < 0 || to >= libs.length) return;
    applyOrder(arrayMove(libs, index, to));
  };

  const confirmDelete = async (lib: Library) => {
    const ok = await confirmDialog({
      title: t("Delete {name}?", { name: lib.name }),
      message: t("Delete the library “{name}”? Media and watch history are kept.", {
        name: lib.name,
      }),
      confirmLabel: t("Delete"),
      tone: "danger",
    });
    if (ok) void act(() => librariesApi.remove(lib.id), t("Library deleted"));
  };

  return (
    <DomainPage
      title={t("Libraries")}
      description={t("Everything your viewers can open, in one place.")}
      base="/libraries"
      tabs={LIBRARY_ROOT_TABS}
      active="overview"
      tabHref={libraryRootTabHref}
      actions={
        <div className="flex items-center gap-2">
          <Button size="sm" variant="outline" onClick={() => setDiscoverOpen(true)}>
            <Search size={14} /> {t("Add to Library")}
          </Button>
          <Button size="sm" onClick={() => setCreating(true)}>
            <Plus size={14} /> {t("New library")}
          </Button>
        </div>
      }
    >
      {list.error ? <ErrorPanel error={list.error} onRetry={() => void list.reload()} /> : null}
      {list.loading && !list.data ? <LoadingRows /> : null}
      {!list.loading && libs.length === 0 && arrSources.length === 0 && !list.error ? (
        <EmptyState
          icon={<Clapperboard size={22} aria-hidden />}
          title={t("No libraries yet")}
          description={t("Your movies and TV shows appear here once the catalog is ready.")}
        />
      ) : libs.length > 0 ? (
        <SortableList
          items={libs}
          getId={(lib) => String(lib.id)}
          strategy="grid"
          className="libraries-grid"
          onReorder={(next) => applyOrder(next)}
          renderItem={(lib, handle, i) => {
            const shown = publishedTo(lib);
            const sources =
              lib.source === "collection"
                ? t("Collection")
                : registry.data
                    ?.filter(
                      (source) =>
                        lib.sources?.includes(source.id) ||
                        source.libraries.some((item) => item.id === lib.id),
                    )
                    .map(sourceLabel)
                    .join(", ");
            const syncBad = lib.sync?.lastError;
            const syncGuard = lib.sync?.running ? null : resolveDeleteGuard(lib.sync);
            const pluginDisabled = isDisabledPluginError(syncBad);
            const removable =
              lib.source === "catalogue" || lib.source === "collection" || lib.source === "plugin";
            const readOnly = Boolean(lib.readOnly);
            const menuItems: ContextMenuEntry[] = [
              ...(readOnly
                ? []
                : ([
                    {
                      key: "rename",
                      label: t("Rename"),
                      icon: Pencil,
                      disabled: busy,
                      onSelect: () => {
                        setRenaming(lib);
                        setNameDraft(lib.name);
                      },
                    },
                  ] satisfies ContextMenuEntry[])),
              ...(libs.length > 1
                ? ([
                    {
                      key: "move-left",
                      label: t("Move left"),
                      icon: ArrowLeft,
                      disabled: busy || i === 0,
                      onSelect: () => move(i, -1),
                    },
                    {
                      key: "move-right",
                      label: t("Move right"),
                      icon: ArrowRight,
                      disabled: busy || i === libs.length - 1,
                      onSelect: () => move(i, 1),
                    },
                  ] satisfies ContextMenuEntry[])
                : []),
              ...(removable && !readOnly
                ? ([
                    { key: "sep-delete", separator: true },
                    {
                      key: "delete",
                      label: t("Delete"),
                      icon: Trash2,
                      danger: true,
                      disabled: busy,
                      onSelect: () => void confirmDelete(lib),
                    },
                  ] satisfies ContextMenuEntry[])
                : []),
            ];
            return (
              <section className="library-card" aria-label={lib.name}>
                <div className="library-card-head">
                  <span className="library-card-icon">
                    <LibrarySourceIcon library={lib} />
                  </span>
                  <div className="min-w-0 flex-1">
                    <Link to={`/libraries/${lib.id}`} className="library-card-name">
                      {lib.name}
                    </Link>
                    <p className="library-card-meta">
                      {sources || sourceBadge(lib)}
                      {sources && lib.source === "catalogue" && Boolean(lib.rules?.length)
                        ? ` · ${t("Rules")}`
                        : ""}
                      {lib.source === "plugin" &&
                      typeof (lib.storedItems ?? lib.itemCount) === "number"
                        ? ` · ${formatItemStorageSummary(lib)}`
                        : typeof lib.itemCount === "number"
                          ? ` · ${tn(lib.itemCount, "{count} item", "{count} items", {
                              count: formatNumber(lib.itemCount, 0),
                            })}`
                          : ""}
                    </p>
                  </div>
                  {readOnly ? (
                    <Badge
                      variant="secondary"
                      title={
                        lib.managedBy
                          ? t("Managed by {plugin}. Read-only.", { plugin: lib.managedBy })
                          : t("Managed by a plugin. Read-only.")
                      }
                    >
                      {lib.managedBy
                        ? t("Read-only · {plugin}", { plugin: lib.managedBy })
                        : t("Read-only")}
                    </Badge>
                  ) : null}
                  {lib.source === "builtin" && catalogHealth ? (
                    <LevelBadge
                      level={catalogHealth.level}
                      label={catalogHealth.level === "ok" ? t("Healthy") : t("Needs attention")}
                    />
                  ) : lib.source === "plugin" && lib.sync?.running ? (
                    <Badge variant="secondary" className="gap-1">
                      <RefreshCw size={11} className="animate-spin" aria-hidden />
                      {lib.sync.phase === "reindexing" ? t("Reindexing") : t("Syncing")}
                    </Badge>
                  ) : syncGuard ? (
                    <LevelBadge level="warn" label={t("Needs review")} />
                  ) : syncBad ? (
                    <LevelBadge
                      level={pluginDisabled ? "warn" : "error"}
                      label={pluginDisabled ? t("Plugin off") : t("Sync failed")}
                    />
                  ) : lib.source === "plugin" && lib.sync?.lastOk ? (
                    <LevelBadge level="ok" label={t("Healthy")} />
                  ) : null}
                </div>
                <p className="library-card-apps">
                  {lib.hidden ? (
                    <>
                      <EyeOff size={13} aria-hidden /> {t("Hidden from apps")}
                    </>
                  ) : shown.length ? (
                    t("In apps: {apps}", { apps: shown.map(protocolLabel).join(", ") })
                  ) : (
                    t("Not shown in any app yet")
                  )}
                </p>
                <LibraryVisibilityWarning
                  library={lib}
                  disabled={busy}
                  onShowUnmatched={() =>
                    void act(
                      () => librariesApi.patch(lib.id, { visibilityDefault: "show" }),
                      t("Settings saved"),
                      t("Could not save visibility rules"),
                    )
                  }
                />
                {syncBad ||
                syncGuard ||
                (lib.source === "builtin" && catalogHealth && catalogHealth.level !== "ok") ? (
                  <p className="library-card-error" role="alert">
                    {syncBad || syncGuard
                      ? formatLibrarySyncError(syncBad ?? "", lib.sync)
                      : catalogHealth?.summary}
                  </p>
                ) : null}
                {lib.sync?.failure && !syncGuard ? (
                  <PluginFailureDetails failure={lib.sync.failure} />
                ) : null}
                <div className="library-card-actions">
                  <Button size="sm" onClick={() => navigate(`/libraries/${lib.id}`)}>
                    {t("Open")}
                  </Button>
                  <label className="library-card-hide">
                    <Switch
                      aria-label={t("Hide {name} from apps", { name: lib.name })}
                      checked={lib.hidden}
                      disabled={busy}
                      onChange={(e) =>
                        void act(() => librariesApi.patch(lib.id, { hidden: e.target.checked }))
                      }
                    />
                    <span>{t("Hidden")}</span>
                  </label>
                  <span className="flex-1" />
                  {libs.length > 1 ? (
                    <DragHandle handle={handle} label={t("Reorder {name}", { name: lib.name })} />
                  ) : null}
                  <ActionMenu
                    label={t("More actions for {name}", { name: lib.name })}
                    items={menuItems}
                  />
                </div>
              </section>
            );
          }}
        />
      ) : null}
      {arrSources.length > 0 ? (
        <div className="mt-6">
          <SectionHeading
            title={t("Synced Radarr & Sonarr libraries")}
            description={t("Monitored collections synced from Radarr and Sonarr.")}
          />
          <div className="libraries-grid mt-3">
            {arrSources.map((src, idx) => {
              const isSonarr = src.type.toLowerCase() === "sonarr";
              const mediaType: "movie" | "show" = isSonarr ? "show" : "movie";
              const targetPath = isSonarr ? "/libraries/shows" : "/libraries/movies";
              const sourceKey = src.id || `${src.type.toLowerCase()}-${src.url}`;
              const displayName = src.name?.trim() || (isSonarr ? "Sonarr" : "Radarr");
              const st = arrStatus[sourceKey] ?? arrStatus[src.id ?? ""];
              const counts = monitoredCounts[mediaType];
              const itemCount = counts.total > 0 ? counts.total : (st?.last_imported ?? 0);
              const mediaLabel = isSonarr ? t("TV shows") : t("Movies");
              const sourceTypeLabel = isSonarr ? "Sonarr" : "Radarr";
              return (
                <section key={sourceKey || idx} className="library-card" aria-label={displayName}>
                  <div className="library-card-head">
                    <span className="library-card-icon">
                      {isSonarr ? <Tv size={18} aria-hidden /> : <Film size={18} aria-hidden />}
                    </span>
                    <div className="min-w-0 flex-1">
                      <Link to={targetPath} className="library-card-name">
                        {displayName}
                      </Link>
                      <p className="library-card-meta">
                        {`${sourceTypeLabel} · ${mediaLabel}`}
                        {` · ${tn(itemCount, "{count} monitored", "{count} monitored", {
                          count: formatNumber(itemCount, 0),
                        })}`}
                      </p>
                    </div>
                    {!src.enabled ? (
                      <Badge variant="secondary">{t("Paused")}</Badge>
                    ) : st?.last_error ? (
                      <LevelBadge level="error" label={t("Sync failed")} />
                    ) : st?.last_success_at ? (
                      <LevelBadge level="ok" label={t("Synced")} />
                    ) : (
                      <Badge variant="secondary">{t("Pending")}</Badge>
                    )}
                  </div>
                  <p className="library-card-apps">
                    {counts.total > 0
                      ? t("{ready} ready · {missing} missing", {
                          ready: formatNumber(counts.ready, 0),
                          missing: formatNumber(counts.missing, 0),
                        })
                      : src.qualityProfile
                        ? t("Profile: {profile}", { profile: src.qualityProfile })
                        : t("Waiting for first sync")}
                  </p>
                  {st?.last_error ? (
                    <p className="library-card-error" role="alert">
                      {st.last_error}
                    </p>
                  ) : null}
                  <div className="library-card-actions">
                    <Button size="sm" onClick={() => navigate(targetPath)}>
                      {isSonarr ? t("View shows") : t("View movies")}
                    </Button>
                    {src.qualityProfile ? (
                      <Badge variant="secondary">{src.qualityProfile}</Badge>
                    ) : null}
                  </div>
                </section>
              );
            })}
          </div>
        </div>
      ) : null}
      <AddToLibraryDrawer
        open={discoverOpen}
        monitors={monitorsByKey}
        onClose={() => setDiscoverOpen(false)}
        onAdded={() => {
          void monitors.reload();
          void list.reload();
        }}
        onOpenDetail={(key, title) => {
          setDiscoverOpen(false);
          const wantedType = title?.type === "show" ? "show" : "movie";
          const targetLib =
            libs.find((l) => l.source === "builtin" && l.mediaType === wantedType) ??
            libs.find((l) => l.mediaType === wantedType);
          const targetId = targetLib?.id ?? (wantedType === "show" ? 2 : 1);
          navigate(`/libraries/${targetId}?title=${encodeURIComponent(key)}`);
        }}
      />
      {creating ? (
        <NewLibraryDrawer
          onClose={() => setCreating(false)}
          onCreated={(lib) => {
            setCreating(false);
            void list.reload();
            navigate(`/libraries/${lib.id}`);
          }}
          onPluginOpened={(libId) => {
            setCreating(false);
            void list.reload();
            if (libId) navigate(`/libraries/${libId}`);
          }}
        />
      ) : null}
      <Drawer
        open={renaming !== null}
        onClose={() => setRenaming(null)}
        title={t("Rename library")}
        footer={
          <div className="flex justify-end gap-2">
            <Button variant="ghost" onClick={() => setRenaming(null)}>
              {t("Cancel")}
            </Button>
            <Button
              disabled={busy || !nameDraft.trim()}
              onClick={() => {
                if (!renaming) return;
                void act(async () => {
                  await librariesApi.patch(renaming.id, { name: nameDraft.trim() });
                  setRenaming(null);
                }, t("Library renamed"));
              }}
            >
              {t("Save")}
            </Button>
          </div>
        }
      >
        <label className="library-field">
          <span>{t("Library name")}</span>
          <input
            value={nameDraft}
            onChange={(e) => setNameDraft(e.target.value)}
            aria-label={t("Library name")}
          />
        </label>
        <p className="text-sm text-fg-muted">
          {t("This is the name viewers see in their apps. You can change it any time.")}
        </p>
      </Drawer>
    </DomainPage>
  );
}
