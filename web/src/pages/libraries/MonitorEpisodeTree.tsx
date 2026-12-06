import {
  Badge,
  Button,
  Checkbox,
  Switch,
  cn,
  confirmDialog,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import {
  ChevronDown,
  ChevronRight,
  Eye,
  EyeOff,
  HardDrive,
  RefreshCw,
  Search,
  ShieldAlert,
  Sparkles,
} from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { ActionMenu } from "../../components/ActionMenu";
import { BulkBar } from "../../components/BulkBar";
import { t, tn } from "../../i18n";
import { errorMessage } from "../../lib/api";
import { formatBytes } from "../../lib/format";
import { localToday } from "../calendar/model";
import { shortDate, titleScheduleApi, type ScheduleEpisode } from "./browser/titleSchedule";
import {
  libraryMonitorsApi,
  type InteractiveSearchTarget,
  type LibraryDisplayStatus,
  type LibraryEpisodeMonitor,
  type LibraryMonitor,
  type LibraryQueueItem,
  type LibraryValidatedRelease,
} from "./libraryMonitorsApi";
import {
  MonitorStatusBadge,
  episodeDisplayStatus,
  formatAirDateUnix,
  formatUnixDateTime,
  formatUnixRelative,
  releaseQualityTag,
} from "./monitorStatus";

export interface MonitorEpisodeTreeProps {
  monitor: LibraryMonitor;
  titleName?: string;
  episodes: LibraryEpisodeMonitor[];
  releases: LibraryValidatedRelease[];
  queue: LibraryQueueItem[];
  /** Season to expand in addition to the latest one (e.g., from a `?season=` deep link). */
  focusSeason?: number | null;
  /** Called after episode monitors or release actions mutate server state. */
  onChanged: () => Promise<void> | void;
  /** Optional hook/slot for WI-5038 Interactive Search & Manual Grab drawer. */
  onInteractiveSearch?: (target: InteractiveSearchTarget) => void;
}

function pad2(n: number): string {
  return String(n).padStart(2, "0");
}

function episodeCode(season: number, episode: number): string {
  if (season === 0) return t("Special {number}", { number: episode });
  return `S${pad2(season)}E${pad2(episode)}`;
}

function seasonLabel(season: number): string {
  return season === 0 ? t("Specials") : t("Season {number}", { number: season });
}

interface SeasonGroup {
  season: number;
  episodes: LibraryEpisodeMonitor[];
  monitoredCount: number;
  readyCount: number;
  decayedCount: number;
  validatingCount: number;
  allMonitored: boolean;
  status: LibraryDisplayStatus;
}

/**
 * Collapsible Season/Episode monitoring tree with per-season and per-episode
 * monitor toggles (PATCH /api/library/monitors/{key}/episodes), stored release
 * health metadata, bulk episode monitoring via BulkBar, and per-season/episode actions.
 */
export function MonitorEpisodeTree({
  monitor,
  titleName,
  episodes,
  releases,
  queue,
  focusSeason = null,
  onChanged,
  onInteractiveSearch,
}: MonitorEpisodeTreeProps) {
  const catalogKey = monitor.catalog_key;
  const today = localToday();
  const nowSec = Math.floor(Date.now() / 1000);

  const releaseByEp = useMemo(() => {
    const map = new Map<string, LibraryValidatedRelease>();
    for (const r of releases) {
      const k = `${r.season}:${r.episode}`;
      const prev = map.get(k);
      if (!prev || (prev.status !== "ready" && r.status === "ready")) {
        map.set(k, r);
      }
    }
    return map;
  }, [releases]); // i18n: memo holds no copy

  const queueByEp = useMemo(() => {
    const map = new Map<string, LibraryQueueItem>();
    for (const q of queue) {
      const k = `${q.season}:${q.episode}`;
      const prev = map.get(k);
      const isPending = q.state === "queued" || q.state === "running";
      const prevPending = prev && (prev.state === "queued" || prev.state === "running");
      if (!prev || (isPending && !prevPending)) {
        map.set(k, q);
      }
    }
    return map;
  }, [queue]); // i18n: memo holds no copy

  const groups = useMemo<SeasonGroup[]>(() => {
    const bySeason = new Map<number, LibraryEpisodeMonitor[]>();
    for (const ep of episodes) {
      const list = bySeason.get(ep.season) ?? [];
      list.push(ep);
      bySeason.set(ep.season, list);
    }
    const seasons = [...bySeason.keys()].sort((a, b) => (a === 0 ? 1 : b === 0 ? -1 : b - a));
    return seasons.map((season) => {
      const list = [...(bySeason.get(season) ?? [])].sort((a, b) => a.episode - b.episode);
      let monitoredCount = 0;
      let readyCount = 0;
      let decayedCount = 0;
      let validatingCount = 0;
      let failedCount = 0;
      let unreleasedMonitored = 0;

      for (const ep of list) {
        const k = `${ep.season}:${ep.episode}`;
        const st = episodeDisplayStatus(ep, releaseByEp.get(k), queueByEp.get(k), nowSec);
        if (ep.monitored) monitoredCount++;
        if (st === "ready") readyCount++;
        else if (st === "decayed") decayedCount++;
        else if (st === "validating") validatingCount++;
        else if (st === "failed") failedCount++;
        else if (st === "unreleased") unreleasedMonitored++;
      }

      let status: LibraryDisplayStatus = "missing";
      if (monitoredCount > 0 && readyCount >= monitoredCount) status = "ready";
      else if (monitoredCount === 0 && readyCount > 0) status = "ready";
      else if (decayedCount > 0) status = "decayed";
      else if (validatingCount > 0) status = "validating";
      else if (monitoredCount > 0 && readyCount > 0) status = "partial";
      else if (failedCount > 0) status = "failed";
      else if (monitoredCount === 0) status = "unmonitored";
      else if (unreleasedMonitored === monitoredCount) status = "unreleased";

      return {
        season,
        episodes: list,
        monitoredCount,
        readyCount,
        decayedCount,
        validatingCount,
        allMonitored: list.length > 0 && monitoredCount === list.length,
        status,
      };
    });
  }, [episodes, releaseByEp, queueByEp, nowSec]);

  const [expanded, setExpanded] = useState<Set<number>>(() => {
    const first = groups[0]?.season;
    return first !== undefined ? new Set([first]) : new Set();
  });

  // Ensure the latest season opens when episodes first arrive asynchronously.
  useEffect(() => {
    if (expanded.size === 0 && groups.length > 0) {
      setExpanded(new Set([groups[0]!.season]));
    }
  }, [groups.length]);

  // Deep links (`?season=`) expand the requested season once its episodes are loaded.
  const hasFocusSeason = focusSeason !== null && groups.some((g) => g.season === focusSeason);
  useEffect(() => {
    if (focusSeason === null || !hasFocusSeason) return;
    setExpanded((prev) => (prev.has(focusSeason) ? prev : new Set(prev).add(focusSeason)));
  }, [focusSeason, hasFocusSeason]);

  const [busyKey, setBusyKey] = useState<string | null>(null);
  const [selectedEps, setSelectedEps] = useState<Set<string>>(new Set());
  const [epMeta, setEpMeta] = useState<Record<number, Map<number, ScheduleEpisode>>>({});

  // Best-effort episode titles from catalog schedule for expanded seasons.
  useEffect(() => {
    const missingSeasons = [...expanded].filter((s) => !epMeta[s]);
    if (missingSeasons.length === 0) return;
    const ctl = new AbortController();
    for (const s of missingSeasons) {
      titleScheduleApi
        .season(String(catalogKey), s, ctl.signal)
        .then((items) => {
          if (ctl.signal.aborted) return;
          const map = new Map<number, ScheduleEpisode>();
          for (const it of items) map.set(it.episode, it);
          setEpMeta((prev) => ({ ...prev, [s]: map }));
        })
        .catch(() => {
          // Catalog season metadata is optional; episode numbers still render cleanly.
        });
    }
    return () => ctl.abort();
  }, [catalogKey, expanded]);

  const toggleExpanded = (season: number) => {
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(season)) next.delete(season);
      else next.add(season);
      return next;
    });
  };

  const toggleSeasonMonitor = async (season: number, monitored: boolean) => {
    setBusyKey(`season:${season}`);
    try {
      await libraryMonitorsApi.patchEpisodes(catalogKey, { season, monitored });
      toast.success(
        monitored
          ? t("Monitoring {season}.", { season: seasonLabel(season) })
          : t("Unmonitored {season}.", { season: seasonLabel(season) }),
      );
      await onChanged();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  const toggleEpisodeMonitor = async (ep: LibraryEpisodeMonitor, monitored: boolean) => {
    const key = `ep:${ep.season}:${ep.episode}`;
    setBusyKey(key);
    try {
      await libraryMonitorsApi.patchEpisodes(catalogKey, {
        season: ep.season,
        episode: ep.episode,
        monitored,
      });
      toast.success(
        monitored
          ? t("Monitoring {code}.", { code: episodeCode(ep.season, ep.episode) })
          : t("Unmonitored {code}.", { code: episodeCode(ep.season, ep.episode) }),
      );
      await onChanged();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  const applyBulkMonitor = async (monitored: boolean) => {
    const updates = [...selectedEps]
      .map((k) => {
        const [s, e] = k.split(":").map(Number);
        return { season: s ?? 0, episode: e ?? 0, monitored };
      })
      .filter((u) => u.episode > 0);
    if (updates.length === 0) return;
    setBusyKey("bulk");
    try {
      await libraryMonitorsApi.patchEpisodes(catalogKey, { episodes: updates });
      toast.success(
        monitored
          ? tn(updates.length, "Monitoring {count} episode.", "Monitoring {count} episodes.")
          : tn(updates.length, "Unmonitored {count} episode.", "Unmonitored {count} episodes."),
      );
      setSelectedEps(new Set());
      await onChanged();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  const triggerSearch = async (season?: number, episode?: number) => {
    const key = `search:${season ?? "all"}:${episode ?? "all"}`;
    setBusyKey(key);
    try {
      const res = await libraryMonitorsApi.search(catalogKey, {
        ...(season !== undefined ? { season } : {}),
        ...(episode !== undefined ? { episode } : {}),
      });
      toast.success(
        res.created > 0
          ? tn(
              res.created,
              "Queued validation search for {count} item.",
              "Queued validation search for {count} items.",
            )
          : t("Search is already queued."),
      );
      await onChanged();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  const triggerReverify = async (season: number, episode: number) => {
    setBusyKey(`reverify:${season}:${episode}`);
    try {
      const res = await libraryMonitorsApi.reverify(catalogKey, { season, episode });
      if (res.playable) {
        toast.success(t("{code} verified healthy.", { code: episodeCode(season, episode) }));
      } else {
        toast.error(
          t("{code} failed verification and was marked decayed.", {
            code: episodeCode(season, episode),
          }),
          { description: res.verdict.reason },
        );
      }
      await onChanged();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  const triggerBlocklist = async (season: number, episode: number) => {
    const code = episodeCode(season, episode);
    const ok = await confirmDialog({
      title: t("Blocklist & replace {code}?", { code }),
      message: t("The stored release will be blocklisted and Ether will search for a replacement."),
      confirmLabel: t("Blocklist & replace"),
      tone: "danger",
    });
    if (!ok) return;
    setBusyKey(`blocklist:${season}:${episode}`);
    try {
      await libraryMonitorsApi.blocklist(catalogKey, { season, episode });
      toast.success(t("Blocklisted {code} and queued a replacement.", { code }));
      await onChanged();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyKey(null);
    }
  };

  if (groups.length === 0) {
    return (
      <div className="rounded-lg border border-border bg-bg-subtle px-4 py-5 text-sm text-fg-muted">
        {t("No episodes are tracked for this show yet.")}
      </div>
    );
  }

  return (
    <div className="space-y-3" aria-label={t("Seasons and episodes")}>
      {groups.map((group) => {
        const isOpen = expanded.has(group.season);
        const sLabel = seasonLabel(group.season);
        const seasonBusy = busyKey === `season:${group.season}` || busyKey === "bulk";
        const seasonMenuItems: ContextMenuEntry[] = [
          {
            key: "search-season",
            label: t("Auto-search"),
            icon: Search,
            disabled: busyKey !== null,
            onSelect: () => void triggerSearch(group.season),
          },
          ...(onInteractiveSearch
            ? ([
                {
                  key: "interactive-season",
                  label: t("Interactive search"),
                  icon: Sparkles,
                  disabled: busyKey !== null,
                  onSelect: () =>
                    onInteractiveSearch({
                      catalogKey,
                      mediaType: "show",
                      title: titleName,
                      season: group.season,
                      qualityProfile: monitor.quality_profile,
                    }),
                },
              ] satisfies ContextMenuEntry[])
            : []),
        ];

        return (
          <section
            key={group.season}
            aria-label={sLabel}
            className="overflow-hidden rounded-xl border border-border bg-surface"
          >
            <div className="flex flex-wrap items-center gap-2 border-b border-border bg-bg-subtle px-3 py-2.5">
              <button
                type="button"
                aria-expanded={isOpen}
                onClick={() => toggleExpanded(group.season)}
                className="flex min-w-0 flex-1 items-center gap-2 rounded-md text-left focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
              >
                {isOpen ? (
                  <ChevronDown size={15} className="shrink-0 text-fg-subtle" aria-hidden />
                ) : (
                  <ChevronRight size={15} className="shrink-0 text-fg-subtle" aria-hidden />
                )}
                <span className="truncate text-sm font-semibold text-fg">{sLabel}</span>
                <span className="shrink-0 text-xs tabular-nums text-fg-muted">
                  {t("{ready} / {monitored} ready", {
                    ready: group.readyCount,
                    monitored: group.monitoredCount,
                  })}
                </span>
                <span className="hidden shrink-0 text-xs text-fg-subtle sm:inline">
                  {tn(group.episodes.length, "{count} episode", "{count} episodes")}
                </span>
              </button>
              <MonitorStatusBadge status={group.status} />
              <label className="inline-flex items-center gap-1.5 text-xs text-fg-muted">
                <Switch
                  checked={group.allMonitored}
                  disabled={seasonBusy}
                  aria-label={t("Monitor {season}", { season: sLabel })}
                  onChange={(e) => void toggleSeasonMonitor(group.season, e.target.checked)}
                />
                <span className="sr-only sm:not-sr-only">
                  {group.allMonitored ? t("Monitored") : t("Unmonitored")}
                </span>
              </label>
              <ActionMenu
                label={t("More actions for {name}", { name: sLabel })}
                items={seasonMenuItems}
              />
            </div>

            {isOpen ? (
              <ul className="divide-y divide-border-subtle">
                {group.episodes.map((ep) => {
                  const epKey = `${ep.season}:${ep.episode}`;
                  const rel = releaseByEp.get(epKey);
                  const qItem = queueByEp.get(epKey);
                  const status = episodeDisplayStatus(ep, rel, qItem, nowSec);
                  const code = episodeCode(ep.season, ep.episode);
                  const meta = epMeta[ep.season]?.get(ep.episode);
                  const epTitle = meta?.title || t("Episode {number}", { number: ep.episode });
                  const airIso = ep.air_date > 0 ? formatAirDateUnix(ep.air_date) : meta?.airDate;
                  const epBusy = busyKey === `ep:${epKey}` || busyKey === "bulk";
                  const checked = selectedEps.has(epKey);

                  const epMenuItems: ContextMenuEntry[] = [
                    {
                      key: "auto-search",
                      label: t("Auto-search"),
                      icon: Search,
                      disabled: busyKey !== null,
                      onSelect: () => void triggerSearch(ep.season, ep.episode),
                    },
                    ...(onInteractiveSearch
                      ? ([
                          {
                            key: "interactive-search",
                            label: t("Interactive search"),
                            icon: Sparkles,
                            disabled: busyKey !== null,
                            onSelect: () =>
                              onInteractiveSearch({
                                catalogKey,
                                mediaType: "show",
                                title: titleName,
                                season: ep.season,
                                episode: ep.episode,
                                qualityProfile: monitor.quality_profile,
                              }),
                          },
                        ] satisfies ContextMenuEntry[])
                      : []),
                    ...(rel
                      ? ([
                          {
                            key: "reverify",
                            label: t("Re-verify now"),
                            icon: RefreshCw,
                            disabled: busyKey !== null,
                            onSelect: () => void triggerReverify(ep.season, ep.episode),
                          },
                          {
                            key: "blocklist",
                            label: t("Blocklist & replace"),
                            icon: ShieldAlert,
                            danger: true,
                            disabled: busyKey !== null,
                            onSelect: () => void triggerBlocklist(ep.season, ep.episode),
                          },
                        ] satisfies ContextMenuEntry[])
                      : []),
                  ];

                  return (
                    <li
                      key={epKey}
                      className={cn(
                        "flex flex-wrap items-start gap-2.5 px-3 py-2.5 transition-colors hover:bg-surface-hover/50",
                        !ep.monitored && "opacity-75",
                      )}
                    >
                      <div className="pt-0.5">
                        <Checkbox
                          checked={checked}
                          aria-label={t("Select {code}", { code })}
                          onChange={() =>
                            setSelectedEps((prev) => {
                              const next = new Set(prev);
                              if (next.has(epKey)) next.delete(epKey);
                              else next.add(epKey);
                              return next;
                            })
                          }
                        />
                      </div>
                      <div className="min-w-0 flex-1 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="font-mono text-xs font-semibold tabular-nums text-fg-muted">
                            {code}
                          </span>
                          <span className="truncate text-sm font-medium text-fg">{epTitle}</span>
                          <MonitorStatusBadge status={status} />
                          {rel?.par2_repairable ? (
                            <Badge variant="outline" className="text-[11px]">
                              {t("PAR2 repairable")}
                            </Badge>
                          ) : null}
                        </div>
                        <div className="flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-fg-muted">
                          <span>{airIso ? shortDate(airIso, today) : t("Not announced")}</span>
                          {rel ? (
                            <>
                              <span className="inline-flex items-center gap-1">
                                <HardDrive size={11} aria-hidden />
                                {releaseQualityTag(rel, monitor.quality_profile)}
                                {rel.size_bytes > 0 ? ` · ${formatBytes(rel.size_bytes)}` : ""}
                              </span>
                              <span title={formatUnixDateTime(rel.checked_at)}>
                                {t("Verified {when}", {
                                  when: formatUnixRelative(rel.checked_at),
                                })}
                              </span>
                              {rel.indexer ? <span>{rel.indexer}</span> : null}
                            </>
                          ) : qItem?.last_error ? (
                            <span className="text-danger">{qItem.last_error}</span>
                          ) : null}
                        </div>
                        {rel?.release_title ? (
                          <p
                            className="truncate font-mono text-[11px] text-fg-subtle"
                            title={rel.release_title}
                          >
                            {rel.release_title}
                          </p>
                        ) : null}
                      </div>
                      <div className="flex shrink-0 items-center gap-1.5">
                        <Switch
                          checked={ep.monitored}
                          disabled={epBusy}
                          aria-label={t("Monitor {code}", { code })}
                          onChange={(e) => void toggleEpisodeMonitor(ep, e.target.checked)}
                        />
                        <ActionMenu
                          label={t("More actions for {name}", { name: code })}
                          items={epMenuItems}
                        />
                      </div>
                    </li>
                  );
                })}
              </ul>
            ) : null}
          </section>
        );
      })}

      {selectedEps.size > 0 ? (
        <BulkBar
          count={selectedEps.size}
          busy={busyKey === "bulk"}
          floating={false}
          label={t("Episode monitor bulk actions")}
          onClear={() => setSelectedEps(new Set())}
        >
          <Button
            size="sm"
            variant="outline"
            disabled={busyKey !== null}
            onClick={() => void applyBulkMonitor(true)}
          >
            <Eye size={14} aria-hidden />
            {t("Monitor selected")}
          </Button>
          <Button
            size="sm"
            variant="outline"
            disabled={busyKey !== null}
            onClick={() => void applyBulkMonitor(false)}
          >
            <EyeOff size={14} aria-hidden />
            {t("Unmonitor selected")}
          </Button>
        </BulkBar>
      ) : null}
    </div>
  );
}
