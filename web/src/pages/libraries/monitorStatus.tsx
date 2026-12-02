import { Badge } from "@braedonsaunders/appkit-ui";
import { CalendarClock, LoaderCircle } from "lucide-react";
import { LevelBadge } from "../../components/status";
import { localized, t } from "../../i18n";
import type { TitleDetail } from "../../lib/contract";
import { formatDateTime, relativeTime } from "../../lib/format";
import type { HealthLevel } from "../../lib/health";
import { localToday } from "../calendar/model";
import type {
  LibraryDisplayStatus,
  LibraryEpisodeMonitor,
  LibraryMonitor,
  LibraryQueueItem,
  LibraryStatusFilter,
  LibraryValidatedRelease,
} from "./libraryMonitorsApi";

export interface MonitorStatusOption {
  value: LibraryStatusFilter;
  label: string;
}

export const MONITOR_STATUS_FILTERS: readonly MonitorStatusOption[] = localized(() => [
  { value: "", label: t("All statuses") },
  { value: "ready", label: t("Ready") },
  { value: "validating", label: t("Validating") },
  { value: "missing", label: t("Missing") },
  { value: "decayed", label: t("Decayed") },
  { value: "unreleased", label: t("Unreleased") },
  { value: "unmonitored", label: t("Unmonitored") },
]);

export function displayStatusLabel(status: LibraryDisplayStatus): string {
  switch (status) {
    case "ready":
      return t("Ready");
    case "validating":
      return t("Validating");
    case "partial":
      return t("Partial");
    case "missing":
      return t("Missing");
    case "decayed":
      return t("Decayed");
    case "failed":
      return t("Failed");
    case "unreleased":
      return t("Unreleased");
    case "unmonitored":
      return t("Unmonitored");
  }
}

export function displayStatusLevel(status: LibraryDisplayStatus): HealthLevel {
  switch (status) {
    case "ready":
      return "ok";
    case "validating":
      return "unknown";
    case "partial":
    case "missing":
      return "warn";
    case "decayed":
    case "failed":
      return "error";
    case "unreleased":
    case "unmonitored":
      return "off";
  }
}

/**
 * Semantic status pill backed by Ether's `status.tsx` (`LevelBadge`) and AppKit `Badge`.
 * Works cleanly in both dark and light themes using only semantic tokens.
 */
export function MonitorStatusBadge({
  status,
  label,
}: {
  status: LibraryDisplayStatus;
  label?: string;
}) {
  const text = label ?? displayStatusLabel(status);
  if (status === "validating") {
    return (
      <Badge variant="secondary" className="gap-1">
        <LoaderCircle size={12} className="animate-spin text-primary" aria-hidden />
        {text}
      </Badge>
    );
  }
  if (status === "unreleased") {
    return (
      <Badge variant="outline" className="gap-1 text-fg-muted">
        <CalendarClock size={12} aria-hidden />
        {text}
      </Badge>
    );
  }
  return <LevelBadge level={displayStatusLevel(status)} label={text} />;
}

const UNRELEASED_TMDB_STATUSES = new Set([
  "planned",
  "in production",
  "post production",
  "rumored",
  "rumoured",
]);

/** True when a title has no validated release or active job yet and has not aired/released. */
export function isMonitorUnreleased(
  monitor: LibraryMonitor,
  title?: TitleDetail | null,
  episodes?: LibraryEpisodeMonitor[] | null,
  nowSec: number = Math.floor(Date.now() / 1000),
): boolean {
  if (
    monitor.releases_ready > 0 ||
    monitor.releases_decayed > 0 ||
    monitor.releases_failed > 0 ||
    monitor.queue_pending > 0 ||
    monitor.status === "unmonitored"
  ) {
    return false;
  }
  const today = localToday();
  const titleStatus = title?.status ?? monitor.title_status;
  if (titleStatus && UNRELEASED_TMDB_STATUSES.has(titleStatus.toLowerCase())) {
    return true;
  }
  const releaseDate = title?.releaseDate ?? monitor.release_date;
  if (releaseDate && releaseDate > today) {
    return true;
  }
  if (monitor.media_type === "show") {
    if (episodes && episodes.length > 0) {
      const monitoredEps = episodes.filter((ep) => ep.monitored);
      if (monitoredEps.length > 0) {
        return monitoredEps.every((ep) => ep.air_date === 0 || ep.air_date > nowSec);
      }
    } else if (monitor.has_aired_episode !== undefined) {
      return !monitor.has_aired_episode;
    }
  }
  return false;
}

/** Resolve the user-facing display status for a LibraryMonitor row. */
export function effectiveMonitorStatus(
  monitor: LibraryMonitor,
  title?: TitleDetail | null,
  episodes?: LibraryEpisodeMonitor[] | null,
  nowSec: number = Math.floor(Date.now() / 1000),
): LibraryDisplayStatus {
  if (monitor.status === "queued") return "validating";
  if (monitor.status === "missing" && isMonitorUnreleased(monitor, title, episodes, nowSec)) {
    return "unreleased";
  }
  return monitor.status;
}

/** Resolve the display status for a single show episode row. */
export function episodeDisplayStatus(
  ep: LibraryEpisodeMonitor,
  release?: LibraryValidatedRelease | null,
  queueItem?: LibraryQueueItem | null,
  nowSec: number = Math.floor(Date.now() / 1000),
): LibraryDisplayStatus {
  if (release?.status === "ready") return "ready";
  if (release?.status === "decayed") return "decayed";
  if (queueItem && (queueItem.state === "queued" || queueItem.state === "running")) {
    return "validating";
  }
  if (release?.status === "failed" || queueItem?.state === "failed") {
    return "failed";
  }
  if (!ep.monitored) return "unmonitored";
  if (ep.air_date === 0 || ep.air_date > nowSec) return "unreleased";
  return "missing";
}

export interface ReleaseSummary {
  primary: LibraryValidatedRelease | null;
  totalBytes: number;
  lastCheckedAt: number;
  qualityLabel: string;
  repairableCount: number;
}

/** Extract a concise resolution/codec tag from probe_json or release title, falling back to profile. */
export function releaseQualityTag(
  release?: LibraryValidatedRelease | null,
  fallbackProfile?: string,
): string {
  if (release?.probe_json) {
    try {
      const parsed = JSON.parse(release.probe_json) as {
        resolution?: string;
        height?: number;
        videoCodec?: string;
        video_codec?: string;
      };
      const res =
        parsed.resolution ||
        (parsed.height
          ? parsed.height >= 2000
            ? "2160p"
            : parsed.height >= 1000
              ? "1080p"
              : parsed.height >= 700
                ? "720p"
                : `${parsed.height}p`
          : "");
      const codec = parsed.videoCodec || parsed.video_codec || "";
      const joined = [res, codec].filter(Boolean).join(" ");
      if (joined) return joined;
    } catch {
      /* Ignore malformed probe_json and fall back to title/profile parsing. */
    }
  }
  if (release?.release_title) {
    const match = /\b(2160p|4K|1080p|720p|480p)\b/i.exec(release.release_title);
    if (match) return match[1]!.toUpperCase() === "4K" ? "2160p" : match[1]!;
  }
  if (release?.quality_profile) return release.quality_profile;
  return fallbackProfile || t("Server default");
}

/** Aggregate validated releases for a movie or show into list-row metadata. */
export function summarizeMonitorReleases(
  monitor: LibraryMonitor,
  releases?: LibraryValidatedRelease[] | null,
): ReleaseSummary {
  if (releases && releases.length > 0) {
    return summarizeReleases(releases, monitor.quality_profile);
  }
  if (
    monitor.primary_release_title ||
    monitor.primary_quality_label ||
    (monitor.total_bytes ?? 0) > 0 ||
    (monitor.last_checked_at ?? 0) > 0
  ) {
    return {
      primary: null,
      totalBytes: monitor.total_bytes ?? 0,
      lastCheckedAt: monitor.last_checked_at ?? 0,
      qualityLabel: monitor.primary_quality_label || monitor.quality_profile || t("Server default"),
      repairableCount: 0,
    };
  }
  return summarizeReleases([], monitor.quality_profile);
}

/** Aggregate validated releases for a movie or show into list-row metadata. */
export function summarizeReleases(
  releases: LibraryValidatedRelease[] | null | undefined,
  qualityProfile?: string,
): ReleaseSummary {
  const list = releases ?? [];
  if (list.length === 0) {
    return {
      primary: null,
      totalBytes: 0,
      lastCheckedAt: 0,
      qualityLabel: qualityProfile || t("Server default"),
      repairableCount: 0,
    };
  }
  const rank = (s: string) => (s === "ready" ? 0 : s === "decayed" ? 1 : 2);
  const sorted = [...list].sort((a, b) => {
    const d = rank(a.status) - rank(b.status);
    if (d !== 0) return d;
    return (b.checked_at || 0) - (a.checked_at || 0);
  });
  const primary = sorted[0] ?? null;
  const active = list.filter((r) => r.status === "ready");
  const counted = active.length > 0 ? active : list;
  const totalBytes = counted.reduce((sum, r) => sum + (r.size_bytes > 0 ? r.size_bytes : 0), 0);
  const lastCheckedAt = list.reduce((max, r) => Math.max(max, r.checked_at || 0), 0);
  const repairableCount = list.filter((r) => r.par2_repairable).length;
  return {
    primary,
    totalBytes,
    lastCheckedAt,
    qualityLabel: releaseQualityTag(primary, qualityProfile),
    repairableCount,
  };
}

export function formatUnixRelative(unixSec: number | undefined): string {
  if (!unixSec || unixSec <= 0) return t("Not verified yet");
  return relativeTime(new Date(unixSec * 1000));
}

export function formatUnixDateTime(unixSec: number | undefined): string {
  if (!unixSec || unixSec <= 0) return "—";
  return formatDateTime(new Date(unixSec * 1000));
}

export function formatAirDateUnix(unixSec: number | undefined): string {
  if (!unixSec || unixSec <= 0) return t("Not announced");
  const d = new Date(unixSec * 1000);
  if (Number.isNaN(d.getTime())) return t("Not announced");
  return d.toISOString().slice(0, 10);
}
