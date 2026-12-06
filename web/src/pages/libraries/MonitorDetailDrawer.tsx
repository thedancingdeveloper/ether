import {
  Badge,
  Button,
  SearchSelect,
  Spinner,
  Switch,
  confirmDialog,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import {
  Clock,
  Film,
  HardDrive,
  RefreshCw,
  Search,
  ShieldAlert,
  Sparkles,
  Trash2,
  Tv,
} from "lucide-react";
import { useEffect, useId, useMemo, useState, type ReactNode } from "react";
import { ActionMenu } from "../../components/ActionMenu";
import { Artwork } from "../../components/Artwork";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { Field } from "../../components/fields";
import { Section } from "../../components/layout";
import { SettingsRow } from "../../components/SettingsRow";
import { t, tn } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { api, errorMessage } from "../../lib/api";
import type { TitleDetail } from "../../lib/contract";
import { formatBytes } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import {
  SHOW_MONITOR_MODES,
  libraryMonitorsApi,
  monitorModeLabel,
  type InteractiveSearchTarget,
  type LibraryMonitor,
  type LibraryMonitorDetailResponse,
  type LibraryMonitorMode,
  type LibraryValidatedRelease,
} from "./libraryMonitorsApi";
import { InteractiveSearchDrawer } from "./InteractiveSearchDrawer";
import { MonitorEpisodeTree } from "./MonitorEpisodeTree";
import {
  MonitorStatusBadge,
  effectiveMonitorStatus,
  formatUnixDateTime,
  formatUnixRelative,
  releaseQualityTag,
  summarizeReleases,
} from "./monitorStatus";

export interface MonitorActionCallbacks {
  monitor: LibraryMonitor;
  titleName: string;
  hasRelease: boolean;
  busy: boolean;
  onAutoSearch: () => void;
  onReverify: () => void;
  onBlocklist: () => void;
  onRemove: () => void;
  /** Optional WI-5038 Interactive Search & Manual Grab drawer hook. */
  onInteractiveSearch?: (target: InteractiveSearchTarget) => void;
}

/** Shared ActionMenu entries for a monitored Movie or Show. */
export function buildMonitorMenuItems({
  monitor,
  titleName,
  hasRelease,
  busy,
  onAutoSearch,
  onReverify,
  onBlocklist,
  onRemove,
  onInteractiveSearch,
}: MonitorActionCallbacks): ContextMenuEntry[] {
  return [
    {
      key: "auto-search",
      label: t("Auto-search"),
      icon: Search,
      disabled: busy,
      onSelect: onAutoSearch,
    },
    ...(onInteractiveSearch
      ? ([
          {
            key: "interactive-search",
            label: t("Interactive search"),
            icon: Sparkles,
            disabled: busy,
            onSelect: () =>
              onInteractiveSearch({
                catalogKey: monitor.catalog_key,
                mediaType: monitor.media_type,
                title: titleName,
                qualityProfile: monitor.quality_profile,
              }),
          },
        ] satisfies ContextMenuEntry[])
      : []),
    {
      key: "reverify",
      label: t("Re-verify now"),
      icon: RefreshCw,
      disabled: busy || !hasRelease,
      onSelect: onReverify,
    },
    {
      key: "blocklist",
      label: t("Blocklist & replace"),
      icon: ShieldAlert,
      danger: true,
      disabled: busy || !hasRelease,
      onSelect: onBlocklist,
    },
    { key: "sep-remove", separator: true },
    {
      key: "remove",
      label: t("Remove from Library"),
      icon: Trash2,
      danger: true,
      disabled: busy,
      onSelect: onRemove,
    },
  ];
}

export interface MonitorDetailDrawerProps {
  catalogKey: number | null;
  /** Optional preloaded title metadata to avoid a duplicate catalog fetch. */
  initialTitle?: TitleDetail | null;
  /** Optional preloaded quality profile names (otherwise loaded from /config). */
  qualityProfiles?: string[];
  /** Season to expand in the episode tree (e.g., from a `?season=` deep link). */
  focusSeason?: number | null;
  onClose: () => void;
  /** Called whenever a monitor mutation succeeds (refresh parent list). */
  onChanged?: () => void;
  /** Called after the monitor is removed via DELETE /api/library/monitors/{key}. */
  onRemoved?: (catalogKey: number) => void;
  /** Optional WI-5038 callback when the user triggers Interactive search. */
  onInteractiveSearch?: (target: InteractiveSearchTarget) => void;
  /** Optional WI-5038 drawer slot rendered inside the detail view. */
  renderInteractiveSearch?: (
    target: InteractiveSearchTarget | null,
    onClose: () => void,
  ) => ReactNode;
}

/**
 * Movie & Show monitor detail view:
 * - Stored release health, quality, size, and last-verified metadata
 * - Show season/episode monitor tree with per-season and per-episode toggles
 * - ActionMenu for Auto-search, Re-verify now, Blocklist & replace, Remove from Library
 * - Clean extension hook/slot for WI-5038 Interactive Search drawer
 */
export function MonitorDetailDrawer({
  catalogKey,
  initialTitle = null,
  qualityProfiles,
  focusSeason = null,
  onClose,
  onChanged,
  onRemoved,
  onInteractiveSearch,
  renderInteractiveSearch,
}: MonitorDetailDrawerProps) {
  const { locale } = useLocale();
  const profileId = useId();
  const modeId = useId();
  const open = catalogKey !== null;

  const detail = useAsync<LibraryMonitorDetailResponse | null>(
    (signal) =>
      catalogKey !== null ? libraryMonitorsApi.get(catalogKey, signal) : Promise.resolve(null),
    [catalogKey],
  );

  const fetchedTitle = useAsync<TitleDetail | null>(
    () =>
      catalogKey !== null && !initialTitle
        ? api.title(String(catalogKey)).catch(() => null)
        : Promise.resolve(null),
    [catalogKey, initialTitle?.key],
  );

  const configState = useAsync(
    () =>
      open && qualityProfiles === undefined
        ? api.getConfig().catch(() => null)
        : Promise.resolve(null),
    [open, qualityProfiles === undefined],
  );

  const [busy, setBusy] = useState(false);
  const [actionError, setActionError] = useState<unknown>(null);
  const [interactiveTarget, setInteractiveTarget] = useState<InteractiveSearchTarget | null>(null);

  useEffect(() => {
    setActionError(null);
    setInteractiveTarget(null);
  }, [catalogKey]);

  const title = initialTitle ?? fetchedTitle.data ?? null;
  const data = detail.data;
  const monitor = data?.monitor ?? null;
  const episodes = data?.episodes ?? [];
  const releases = data?.releases ?? [];
  const queue = data?.queue ?? [];

  const titleName =
    title?.title ||
    (monitor
      ? monitor.tmdb_id > 0
        ? t("TMDB #{id}", { id: monitor.tmdb_id })
        : String(monitor.catalog_key)
      : t("Library title"));

  const profiles = useMemo(() => {
    if (qualityProfiles !== undefined) return qualityProfiles;
    return (configState.data?.quality?.profiles ?? []).map((p) => p.name).filter(Boolean);
  }, [qualityProfiles, configState.data]); // i18n: memo holds no copy

  const qualityOptions = useMemo(() => {
    const opts = [{ value: "", label: t("Server default") }];
    for (const name of profiles) {
      opts.push({ value: name, label: name });
    }
    if (monitor?.quality_profile && !opts.some((o) => o.value === monitor.quality_profile)) {
      opts.push({ value: monitor.quality_profile, label: monitor.quality_profile });
    }
    return opts;
  }, [profiles, monitor?.quality_profile, locale]);

  const showModeOptions = useMemo(
    () => SHOW_MONITOR_MODES.map((m) => ({ value: m.value, label: m.label, hint: m.hint })),
    [locale],
  );

  const summary = useMemo(
    () => summarizeReleases(releases, monitor?.quality_profile),
    [releases, monitor?.quality_profile, locale],
  );

  const displayStatus = monitor ? effectiveMonitorStatus(monitor, title, episodes) : null;
  const hasRelease =
    releases.length > 0 ||
    (monitor !== null &&
      (monitor.releases_ready > 0 || monitor.releases_decayed > 0 || monitor.releases_failed > 0));

  const triggerInteractive = (target: InteractiveSearchTarget) => {
    onInteractiveSearch?.(target);
    setInteractiveTarget(target);
  };

  const reloadAll = async () => {
    await detail.reload();
    onChanged?.();
  };

  const handleAutoSearch = async () => {
    if (!monitor) return;
    setBusy(true);
    setActionError(null);
    try {
      const res = await libraryMonitorsApi.search(monitor.catalog_key);
      toast.success(
        res.created > 0
          ? tn(
              res.created,
              "Queued validation search for {count} item.",
              "Queued validation search for {count} items.",
            )
          : t("Search is already queued."),
      );
      await reloadAll();
    } catch (err) {
      setActionError(err);
      toast.error(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  const handleReverify = async (release?: LibraryValidatedRelease) => {
    if (!monitor) return;
    setBusy(true);
    setActionError(null);
    try {
      const res = await libraryMonitorsApi.reverify(
        monitor.catalog_key,
        release
          ? {
              season: release.season,
              episode: release.episode,
              quality_profile: release.quality_profile,
              release_id: release.release_id,
            }
          : {},
      );
      if (res.playable) {
        toast.success(t("Release verified healthy."));
      } else {
        toast.error(t("Release failed verification and was marked decayed."), {
          description: res.verdict.reason,
        });
      }
      await reloadAll();
    } catch (err) {
      setActionError(err);
      toast.error(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  const handleBlocklist = async (release?: LibraryValidatedRelease) => {
    if (!monitor) return;
    const ok = await confirmDialog({
      title: t("Blocklist & replace “{title}”?", { title: titleName }),
      message: t(
        "The current validated release will be blocklisted and Ether will search for a replacement.",
      ),
      confirmLabel: t("Blocklist & replace"),
      tone: "danger",
    });
    if (!ok) return;
    setBusy(true);
    setActionError(null);
    try {
      await libraryMonitorsApi.blocklist(
        monitor.catalog_key,
        release
          ? {
              season: release.season,
              episode: release.episode,
              quality_profile: release.quality_profile,
              release_id: release.release_id,
            }
          : {},
      );
      toast.success(t("Blocklisted release and queued a replacement."));
      await reloadAll();
    } catch (err) {
      setActionError(err);
      toast.error(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  const handleRemove = async () => {
    if (!monitor) return;
    const ok = await confirmDialog({
      title: t("Remove “{title}” from Library?", { title: titleName }),
      message: t(
        "Monitoring and stored validated releases for this title will be removed. Watch history is kept.",
      ),
      confirmLabel: t("Remove from Library"),
      tone: "danger",
    });
    if (!ok) return;
    setBusy(true);
    setActionError(null);
    try {
      await libraryMonitorsApi.remove(monitor.catalog_key);
      toast.success(t("Removed “{title}” from Library.", { title: titleName }));
      onRemoved?.(monitor.catalog_key);
      onChanged?.();
      onClose();
    } catch (err) {
      setActionError(err);
      toast.error(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  const handlePatchMonitor = async (patch: {
    monitor_mode?: LibraryMonitorMode;
    monitor_specials?: boolean;
    quality_profile?: string;
    reapply_mode?: boolean;
  }) => {
    if (!monitor) return;
    setBusy(true);
    setActionError(null);
    try {
      await libraryMonitorsApi.update(monitor.catalog_key, patch);
      toast.success(t("Monitor settings updated."));
      await reloadAll();
    } catch (err) {
      setActionError(err);
      toast.error(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  const menuItems = monitor
    ? buildMonitorMenuItems({
        monitor,
        titleName,
        hasRelease,
        busy,
        onAutoSearch: () => void handleAutoSearch(),
        onReverify: () => void handleReverify(),
        onBlocklist: () => void handleBlocklist(),
        onRemove: () => void handleRemove(),
        onInteractiveSearch: triggerInteractive,
      })
    : [];

  return (
    <>
      <Drawer
        open={open}
        onClose={onClose}
        title={titleName}
        size="lg"
        headerActions={
          monitor ? (
            <ActionMenu
              label={t("Library actions for {title}", { title: titleName })}
              items={menuItems}
              variant="outline"
              size="sm"
            >
              {t("Actions")}
            </ActionMenu>
          ) : null
        }
      >
        {detail.error ? (
          <ErrorPanel error={detail.error} onRetry={() => void detail.reload()} />
        ) : detail.loading && !monitor ? (
          <div className="grid min-h-48 place-items-center">
            <Spinner label={t("Loading library details")} />
          </div>
        ) : !monitor ? (
          <div className="rounded-lg border border-border bg-bg-subtle p-4 text-sm text-fg-muted">
            {t("This title is not currently monitored in your Library.")}
          </div>
        ) : (
          <div className="space-y-5">
            {actionError ? (
              <ErrorPanel error={actionError} onRetry={() => setActionError(null)} />
            ) : null}

            {/* Title header & status overview */}
            <div className="flex flex-wrap items-start gap-4 rounded-xl border border-border bg-surface p-4">
              <Artwork
                src={title?.poster}
                alt={t("{title} poster", { title: titleName })}
                icon={monitor.media_type === "show" ? <Tv size={20} /> : <Film size={20} />}
                className="aspect-[2/3] w-20 shrink-0 rounded-lg"
                eager
              />
              <div className="min-w-0 flex-1 space-y-2">
                <div className="flex flex-wrap items-center gap-2">
                  {displayStatus ? <MonitorStatusBadge status={displayStatus} /> : null}
                  <Badge variant="secondary">
                    {monitor.media_type === "show" ? t("TV show") : t("Movie")}
                  </Badge>
                  {monitor.quality_profile ? (
                    <Badge variant="outline">{monitor.quality_profile}</Badge>
                  ) : null}
                  {title?.collection?.name ? (
                    <Badge variant="outline">{title.collection.name}</Badge>
                  ) : null}
                </div>
                <div>
                  <h2 className="text-base font-semibold text-fg">{titleName}</h2>
                  <p className="text-xs text-fg-muted">
                    {[
                      title?.year,
                      monitor.media_type === "show"
                        ? monitorModeLabel(monitor.monitor_mode)
                        : monitor.monitor_mode === "none"
                          ? t("Unmonitored")
                          : t("Monitored"),
                      monitor.media_type === "show" && monitor.episodes_total > 0
                        ? t("{ready} / {monitored} ready", {
                            ready: monitor.releases_ready,
                            monitored: monitor.episodes_monitored,
                          })
                        : null,
                    ]
                      .filter(Boolean)
                      .join(" · ")}
                  </p>
                </div>
                {monitor.tags.length > 0 ? (
                  <div className="flex flex-wrap gap-1.5">
                    {monitor.tags.map((tag) => (
                      <Badge key={tag} variant="outline" className="text-[11px]">
                        {tag}
                      </Badge>
                    ))}
                  </div>
                ) : null}
                <div className="flex flex-wrap items-center gap-2 pt-1">
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={busy}
                    onClick={() => void handleAutoSearch()}
                  >
                    <Search size={14} aria-hidden />
                    {t("Auto-search")}
                  </Button>
                  {triggerInteractive ? (
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={busy}
                      onClick={() =>
                        triggerInteractive({
                          catalogKey: monitor.catalog_key,
                          mediaType: monitor.media_type,
                          title: titleName,
                          qualityProfile: monitor.quality_profile,
                        })
                      }
                    >
                      <Sparkles size={14} aria-hidden />
                      {t("Interactive search")}
                    </Button>
                  ) : null}
                  {hasRelease ? (
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={busy}
                      onClick={() => void handleReverify()}
                    >
                      <RefreshCw size={14} aria-hidden />
                      {t("Re-verify now")}
                    </Button>
                  ) : null}
                </div>
              </div>
            </div>

            {/* Stored release metadata strip */}
            <dl className="grid grid-cols-2 gap-3 rounded-xl border border-border bg-bg-subtle p-3.5 text-sm sm:grid-cols-4">
              <div>
                <dt className="text-xs text-fg-muted">{t("Quality")}</dt>
                <dd className="mt-0.5 font-medium text-fg">{summary.qualityLabel}</dd>
              </div>
              <div>
                <dt className="text-xs text-fg-muted">{t("Stored size")}</dt>
                <dd className="mt-0.5 font-medium tabular-nums text-fg">
                  {summary.totalBytes > 0 ? formatBytes(summary.totalBytes) : "—"}
                </dd>
              </div>
              <div>
                <dt className="text-xs text-fg-muted">{t("Last verified")}</dt>
                <dd
                  className="mt-0.5 font-medium text-fg"
                  title={formatUnixDateTime(summary.lastCheckedAt)}
                >
                  {formatUnixRelative(summary.lastCheckedAt)}
                </dd>
              </div>
              <div>
                <dt className="text-xs text-fg-muted">
                  {monitor.media_type === "show" ? t("Episodes monitored") : t("Releases ready")}
                </dt>
                <dd className="mt-0.5 font-medium tabular-nums text-fg">
                  {monitor.media_type === "show"
                    ? `${monitor.episodes_monitored} / ${monitor.episodes_total}`
                    : monitor.releases_ready}
                </dd>
              </div>
            </dl>

            {/* Monitoring settings */}
            <Section title={t("Monitoring")}>
              <div className="grid gap-3 sm:grid-cols-2">
                {monitor.media_type === "show" ? (
                  <Field label={t("Monitor scope")} htmlFor={modeId}>
                    <SearchSelect
                      id={modeId}
                      aria-label={t("Monitor scope")}
                      value={monitor.monitor_mode}
                      options={showModeOptions}
                      disabled={busy}
                      onChange={(value) =>
                        void handlePatchMonitor({
                          monitor_mode: value as LibraryMonitorMode,
                          reapply_mode: true,
                        })
                      }
                    />
                  </Field>
                ) : (
                  <SettingsRow
                    title={t("Monitor movie")}
                    description={t("Keep a validated release ready for playback")}
                    control={
                      <Switch
                        aria-label={t("Monitor movie")}
                        checked={monitor.monitor_mode !== "none"}
                        disabled={busy}
                        onChange={(e) =>
                          void handlePatchMonitor({
                            monitor_mode: e.target.checked ? "all" : "none",
                          })
                        }
                      />
                    }
                  />
                )}

                <Field label={t("Quality profile")} htmlFor={profileId}>
                  <SearchSelect
                    id={profileId}
                    aria-label={t("Quality profile")}
                    value={monitor.quality_profile}
                    options={qualityOptions}
                    disabled={busy}
                    onChange={(value) => void handlePatchMonitor({ quality_profile: value })}
                  />
                </Field>
              </div>

              {monitor.media_type === "show" ? (
                <SettingsRow
                  title={t("Monitor specials")}
                  description={t("Include Season 0 specials when applying monitor rules")}
                  control={
                    <Switch
                      aria-label={t("Monitor specials")}
                      checked={monitor.monitor_specials}
                      disabled={busy}
                      onChange={(e) =>
                        void handlePatchMonitor({
                          monitor_specials: e.target.checked,
                          reapply_mode: true,
                        })
                      }
                    />
                  }
                />
              ) : null}
            </Section>

            {/* Show Season / Episode tree */}
            {monitor.media_type === "show" ? (
              <Section
                title={t("Seasons & episodes")}
                description={t(
                  "Toggle monitoring per season or per episode, or inspect each episode's validated release.",
                )}
              >
                <MonitorEpisodeTree
                  monitor={monitor}
                  titleName={titleName}
                  episodes={episodes}
                  releases={releases}
                  queue={queue}
                  focusSeason={focusSeason}
                  onChanged={reloadAll}
                  onInteractiveSearch={triggerInteractive}
                />
              </Section>
            ) : (
              /* Movie stored release details */
              <Section title={t("Stored releases")}>
                {releases.length === 0 ? (
                  <p className="text-sm text-fg-muted">
                    {t("No validated release stored yet. Run Auto-search to find and verify one.")}
                  </p>
                ) : (
                  <ul className="divide-y divide-border rounded-lg border border-border">
                    {releases.map((rel) => (
                      <li key={rel.id} className="space-y-2 p-3">
                        <div className="flex flex-wrap items-start justify-between gap-2">
                          <div className="min-w-0 flex-1 space-y-1">
                            <p className="break-all font-mono text-xs text-fg">
                              {rel.release_title || rel.release_id}
                            </p>
                            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-fg-muted">
                              <MonitorStatusBadge
                                status={
                                  rel.status === "ready"
                                    ? "ready"
                                    : rel.status === "decayed"
                                      ? "decayed"
                                      : "failed"
                                }
                              />
                              <span className="inline-flex items-center gap-1">
                                <HardDrive size={12} aria-hidden />
                                {releaseQualityTag(rel, monitor.quality_profile)}
                                {rel.size_bytes > 0 ? ` · ${formatBytes(rel.size_bytes)}` : ""}
                              </span>
                              {rel.indexer ? <span>{rel.indexer}</span> : null}
                              <span
                                className="inline-flex items-center gap-1"
                                title={formatUnixDateTime(rel.checked_at)}
                              >
                                <Clock size={12} aria-hidden />
                                {t("Verified {when}", {
                                  when: formatUnixRelative(rel.checked_at),
                                })}
                              </span>
                              {rel.par2_repairable ? (
                                <Badge variant="outline" className="text-[11px]">
                                  {t("PAR2 repairable")}
                                </Badge>
                              ) : null}
                            </div>
                          </div>
                          <div className="flex shrink-0 items-center gap-1">
                            <Button
                              size="sm"
                              variant="ghost"
                              disabled={busy}
                              onClick={() => void handleReverify(rel)}
                            >
                              <RefreshCw size={13} aria-hidden />
                              {t("Re-verify now")}
                            </Button>
                            <Button
                              size="sm"
                              variant="ghost"
                              disabled={busy}
                              onClick={() => void handleBlocklist(rel)}
                            >
                              <ShieldAlert size={13} aria-hidden />
                              {t("Blocklist & replace")}
                            </Button>
                          </div>
                        </div>
                      </li>
                    ))}
                  </ul>
                )}
              </Section>
            )}

            {/* Active / recent validation queue items for this title */}
            {queue.length > 0 ? (
              <Section title={t("Validation queue")}>
                <ul className="divide-y divide-border rounded-lg border border-border text-xs">
                  {queue.map((job) => (
                    <li
                      key={job.id}
                      className="flex flex-wrap items-center justify-between gap-2 px-3 py-2"
                    >
                      <div className="min-w-0 flex-1 space-y-0.5">
                        <span className="font-medium text-fg">
                          {job.season > 0 || job.episode > 0
                            ? `S${String(job.season).padStart(2, "0")}E${String(job.episode).padStart(2, "0")}`
                            : titleName}
                        </span>
                        <span className="ml-2 text-fg-muted">{job.reason}</span>
                        {job.last_error ? <p className="text-danger">{job.last_error}</p> : null}
                      </div>
                      <MonitorStatusBadge
                        status={
                          job.state === "done"
                            ? "ready"
                            : job.state === "failed"
                              ? "failed"
                              : "validating"
                        }
                      />
                    </li>
                  ))}
                </ul>
              </Section>
            ) : null}
          </div>
        )}
      </Drawer>
      {renderInteractiveSearch ? (
        renderInteractiveSearch(interactiveTarget, () => setInteractiveTarget(null))
      ) : (
        <InteractiveSearchDrawer
          target={interactiveTarget}
          qualityProfiles={profiles}
          episodes={monitor?.media_type === "show" ? episodes : undefined}
          stacked={open}
          onClose={() => setInteractiveTarget(null)}
          onGrabbed={() => {
            void reloadAll();
          }}
        />
      )}
    </>
  );
}
