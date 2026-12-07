import { DashboardPanel } from "@braedonsaunders/appkit-dashboard/primitives";
import { Badge, Button, EmptyState, toast } from "@braedonsaunders/appkit-ui";
import {
  Activity as ActivityIcon,
  AlertTriangle,
  Clock,
  Gauge,
  ListChecks,
  Loader2,
  RefreshCw,
  RotateCcw,
  ShieldAlert,
  Ban,
} from "lucide-react";
import { useState } from "react";
import { Link } from "react-router-dom";
import { Meter } from "../../components/charts";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Segmented } from "../../components/fields";
import { Kpi, KpiRow } from "../../components/Kpi";
import { LevelBadge } from "../../components/status";
import { t, tn } from "../../i18n";
import { api, errorMessage } from "../../lib/api";
import { formatBytes, formatNumber, formatPercent, relativeTime } from "../../lib/format";
import type { HealthLevel } from "../../lib/health";
import { useAsync, useInterval } from "../../lib/hooks";
import type {
  LibraryBudgetStatus,
  LibraryQueueItem,
  LibraryValidatedRelease,
} from "../../lib/types";

const LIBRARY_POLL_MS = 15_000;

/** Queue state filter rendered in the Activity tab toolbar. */
export function LibraryQueueFilter({
  value,
  onChange,
}: {
  value: string;
  onChange: (next: string) => void;
}) {
  return (
    <Segmented
      ariaLabel={t("Queue state")}
      value={value}
      onChange={onChange}
      options={[
        { value: "", label: t("All") },
        { value: "queued", label: t("Queued") },
        { value: "running", label: t("Running") },
        { value: "failed", label: t("Failed") },
        { value: "done", label: t("Done") },
      ]}
    />
  );
}

function formatTarget(
  catalogKey: number,
  season: number,
  episode: number,
  title?: string,
  year?: number,
): string {
  const cleanTitle = title?.trim();
  const base = cleanTitle
    ? year && year > 0
      ? `${cleanTitle} (${year})`
      : cleanTitle
    : `#${catalogKey}`;
  if (season > 0 || episode > 0) {
    const code = `S${String(season).padStart(2, "0")}E${String(episode).padStart(2, "0")}`;
    return `${base} · ${code}`;
  }
  return base;
}

/**
 * Library monitor URL for a queue or release row. Queue rows carry no media
 * type, so a season > 0 targets Shows and everything else uses the combined
 * view; the monitor list opens the title's drawer from `?key=`.
 */
export function libraryMonitorHref(catalogKey: number, season: number, episode: number): string {
  const params = new URLSearchParams({ key: String(catalogKey) });
  if (season > 0 || episode > 0) {
    params.set("season", String(season));
    if (episode > 0) params.set("episode", String(episode));
  }
  return `/libraries/${season > 0 ? "shows" : "all"}?${params.toString()}`;
}

const TARGET_LINK_CLASS =
  "rounded-sm hover:underline focus-visible:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50";

function TargetLink({
  catalogKey,
  season,
  episode,
  title,
  year,
  className,
}: {
  catalogKey: number;
  season: number;
  episode: number;
  title?: string;
  year?: number;
  className?: string;
}) {
  const label = formatTarget(catalogKey, season, episode, title, year);
  return (
    <Link
      to={libraryMonitorHref(catalogKey, season, episode)}
      aria-label={t("Open {target} in Library", { target: label })}
      className={`${className ?? ""} ${TARGET_LINK_CLASS}`.trim()}
    >
      {label}
    </Link>
  );
}

function unixTime(seconds: number): Date | null {
  if (!Number.isFinite(seconds) || seconds <= 0) return null;
  return new Date(seconds * 1000);
}

function reasonLabel(reason: string): string {
  switch (reason) {
    case "initial":
      return t("Initial");
    case "aired":
      return t("Newly aired");
    case "manual":
      return t("Manual");
    case "recheck":
      return t("Re-check");
    case "decay_replace":
      return t("Decay replacement");
    default:
      return reason;
  }
}

function QueueStateBadge({ state }: { state: string }) {
  switch (state) {
    case "running":
      return (
        <Badge variant="info">
          <Loader2 size={12} className="animate-spin motion-reduce:animate-none" aria-hidden />{" "}
          {t("Running")}
        </Badge>
      );
    case "queued":
      return <Badge variant="secondary">{t("Queued")}</Badge>;
    case "failed":
      return <LevelBadge level="error" label={t("Failed")} />;
    case "done":
      return <LevelBadge level="ok" label={t("Done")} />;
    default:
      return <Badge variant="outline">{state}</Badge>;
  }
}

function budgetHealth(b: LibraryBudgetStatus): {
  level: HealthLevel;
  meterTone: "primary" | "warning" | "danger";
  label: string;
} {
  const totalUsed = b.background_calls + b.interactive_calls;
  const ratio = b.daily_cap > 0 ? totalUsed / b.daily_cap : 0;
  if (b.daily_cap > 0 && (b.background_remaining <= 0 || ratio >= 0.95)) {
    return { level: "error", meterTone: "danger", label: t("Cap reached") };
  }
  if (
    ratio >= 0.75 ||
    (b.background_limit > 0 && b.background_remaining / b.background_limit <= 0.2)
  ) {
    return { level: "warn", meterTone: "warning", label: t("Low budget") };
  }
  return { level: "ok", meterTone: "primary", label: t("Healthy") };
}

function QueueRow({ item }: { item: LibraryQueueItem }) {
  const updated = unixTime(item.updated_at);
  return (
    <li className="flex flex-col gap-1.5 py-3 first:pt-0 last:pb-0">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <TargetLink
            catalogKey={item.catalog_key}
            season={item.season}
            episode={item.episode}
            title={item.title}
            year={item.year}
            className={
              item.title?.trim()
                ? "text-sm font-medium text-fg"
                : "font-mono text-sm font-medium text-fg"
            }
          />
          <QueueStateBadge state={item.state} />
          <Badge variant="outline">{reasonLabel(item.reason)}</Badge>
        </div>
        <div className="flex shrink-0 flex-wrap items-center gap-3 text-xs text-fg-muted">
          <span className="tabular-nums">
            {tn(item.attempts, "{count} attempt", "{count} attempts")}
          </span>
          {updated ? <span>{relativeTime(updated)}</span> : null}
        </div>
      </div>
      {item.last_error ? (
        <p role="status" className="text-xs text-danger">
          {item.last_error}
        </p>
      ) : null}
    </li>
  );
}

function BudgetCard({ budget }: { budget: LibraryBudgetStatus }) {
  const totalUsed = budget.background_calls + budget.interactive_calls;
  const fraction = budget.daily_cap > 0 ? Math.min(1, totalUsed / budget.daily_cap) : 0;
  const reserveCalls = Math.max(0, budget.daily_cap - budget.background_limit);
  const status = budgetHealth(budget);

  return (
    <div className="space-y-2.5 rounded-lg border border-border-subtle bg-bg-subtle/50 p-3.5">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0">
          <div className="truncate text-sm font-medium text-fg">{budget.indexer}</div>
          <div className="text-xs text-fg-subtle">{budget.day_utc}</div>
        </div>
        <LevelBadge level={status.level} label={status.label} />
      </div>
      <Meter
        value={fraction}
        tone={status.meterTone}
        label={t("Daily API budget")}
        valueLabel={t("{used} / {cap} calls", {
          used: formatNumber(totalUsed, 0),
          cap: formatNumber(budget.daily_cap, 0),
        })}
      />
      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-1 text-xs text-fg-muted">
        <span className="tabular-nums">
          {t("Background: {used} / {limit} ({remaining} left)", {
            used: formatNumber(budget.background_calls, 0),
            limit: formatNumber(budget.background_limit, 0),
            remaining: formatNumber(budget.background_remaining, 0),
          })}
        </span>
        <span className="tabular-nums">
          {t("Interactive: {used} · Reserve: {reserve} ({calls} calls)", {
            used: formatNumber(budget.interactive_calls, 0),
            reserve: formatPercent(budget.interactive_reserve),
            calls: formatNumber(reserveCalls, 0),
          })}
        </span>
      </div>
    </div>
  );
}

function ReleaseAttentionRow({
  release,
  busy,
  onReverify,
  onBlocklist,
}: {
  release: LibraryValidatedRelease;
  busy: boolean;
  onReverify: () => void;
  onBlocklist: () => void;
}) {
  const checked = unixTime(release.checked_at);
  const isFailed = release.status === "failed";
  return (
    <li className="flex flex-col gap-2 py-3 first:pt-0 last:pb-0 sm:flex-row sm:items-start sm:justify-between">
      <div className="min-w-0 space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <span className="truncate text-sm font-medium text-fg">{release.release_title}</span>
          <LevelBadge
            level={isFailed ? "error" : "warn"}
            label={isFailed ? t("Failed") : t("Decayed")}
          />
          {release.par2_repairable ? <Badge variant="secondary">PAR2</Badge> : null}
        </div>
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-fg-muted">
          <TargetLink
            catalogKey={release.catalog_key}
            season={release.season}
            episode={release.episode}
            title={release.title}
            year={release.year}
            className={release.title?.trim() ? undefined : "font-mono"}
          />
          {release.indexer ? <span>{release.indexer}</span> : null}
          {release.quality_profile ? <span>{release.quality_profile}</span> : null}
          {release.size_bytes > 0 ? <span>{formatBytes(release.size_bytes)}</span> : null}
          {checked ? <span>{t("Checked {when}", { when: relativeTime(checked) })}</span> : null}
        </div>
      </div>
      <div className="flex shrink-0 flex-wrap items-center gap-2">
        <Button variant="outline" size="sm" disabled={busy} onClick={onReverify}>
          <RefreshCw size={13} aria-hidden /> {t("Re-verify")}
        </Button>
        <Button variant="outline" size="sm" disabled={busy} onClick={onBlocklist}>
          <Ban size={13} aria-hidden /> {t("Replace")}
        </Button>
      </div>
    </li>
  );
}

/**
 * Activity › Library: live validation queue, per-indexer daily API budget
 * meters (including interactive reserve), and decayed/failed releases needing
 * owner attention.
 */
export function LibraryActivity({ stateFilter }: { stateFilter: string }) {
  const [offset, setOffset] = useState(0);
  const [prevFilter, setPrevFilter] = useState(stateFilter);
  if (prevFilter !== stateFilter) {
    setPrevFilter(stateFilter);
    setOffset(0);
  }
  const activity = useAsync(
    (signal) => api.libraryActivity(stateFilter || undefined, signal, offset),
    [stateFilter, offset],
  );
  useInterval(() => void activity.reload(), LIBRARY_POLL_MS);

  const [busyReleaseId, setBusyReleaseId] = useState<string | null>(null);
  const [requeueing, setRequeueing] = useState(false);

  if (activity.error && !activity.data) {
    return <ErrorPanel error={activity.error} onRetry={() => void activity.reload()} />;
  }
  if (!activity.data) {
    return <LoadingRows rows={4} />;
  }

  const data = activity.data;
  const counts = data.queue_counts ?? {};
  const queued = counts.queued ?? 0;
  const running = counts.running ?? 0;
  const failedJobs = counts.failed ?? data.failed_jobs?.length ?? 0;
  const done = counts.done ?? 0;
  const deferredJobs = data.queue_deferred ?? 0;
  const retryable = failedJobs + deferredJobs;
  const queue = data.queue ?? [];
  const queueTotal = data.queue_total ?? queue.length;
  const pageStart = data.queue_offset ?? offset;
  const pageSize = data.queue_limit ?? 100;
  const hasMore = data.queue_has_more ?? false;
  const budgets = data.budgets ?? [];
  const decayed = data.decayed ?? [];
  const failedReleases = data.failed ?? [];
  const attentionReleases = [...decayed, ...failedReleases];

  const handleReverify = async (rel: LibraryValidatedRelease) => {
    setBusyReleaseId(rel.release_id);
    try {
      const res = await api.reverifyLibraryRelease(rel.catalog_key, {
        season: rel.season,
        episode: rel.episode,
        quality_profile: rel.quality_profile,
        release_id: rel.release_id,
      });
      toast.success(
        res.playable
          ? t("Release verified as playable")
          : t("Release still decayed and needs replacement"),
      );
      await activity.reload();
    } catch (err) {
      toast.error(t("Couldn't re-verify release"), { description: errorMessage(err) });
    } finally {
      setBusyReleaseId(null);
    }
  };

  const handleRequeue = async () => {
    setRequeueing(true);
    try {
      const res = await api.requeueLibraryQueue("all");
      toast.success(tn(res.requeued, "{count} job requeued", "{count} jobs requeued"));
      await activity.reload();
    } catch (err) {
      toast.error(t("Couldn't requeue jobs"), { description: errorMessage(err) });
    } finally {
      setRequeueing(false);
    }
  };

  const handleBlocklist = async (rel: LibraryValidatedRelease) => {
    setBusyReleaseId(rel.release_id);
    try {
      await api.blocklistLibraryRelease(rel.catalog_key, {
        season: rel.season,
        episode: rel.episode,
        quality_profile: rel.quality_profile,
        release_id: rel.release_id,
      });
      toast.success(t("Release blocklisted and replacement queued"));
      await activity.reload();
    } catch (err) {
      toast.error(t("Couldn't replace release"), { description: errorMessage(err) });
    } finally {
      setBusyReleaseId(null);
    }
  };

  return (
    <div className="space-y-6">
      {activity.error ? (
        <p role="alert" className="text-sm text-danger">
          {t("Library activity could not be refreshed. Showing the previous snapshot.")}
        </p>
      ) : null}

      <KpiRow>
        <Kpi
          label={t("Queued")}
          value={formatNumber(queued, 0)}
          detail={t("Waiting for validation")}
          icon={<Clock size={18} />}
          tone="info"
        />
        <Kpi
          label={t("Running")}
          value={formatNumber(running, 0)}
          detail={t("{count} completed", { count: formatNumber(done, 0) })}
          icon={<ActivityIcon size={18} />}
          tone="primary"
        />
        <Kpi
          label={t("Failed jobs")}
          value={formatNumber(failedJobs, 0)}
          detail={failedJobs > 0 ? t("Needs review") : t("No queue errors")}
          icon={<AlertTriangle size={18} />}
          tone={failedJobs > 0 ? "danger" : "success"}
        />
        <Kpi
          label={t("Decayed releases")}
          value={formatNumber(decayed.length, 0)}
          detail={
            failedReleases.length > 0
              ? tn(failedReleases.length, "{count} failed release", "{count} failed releases")
              : t("Releases needing attention")
          }
          icon={<ShieldAlert size={18} />}
          tone={attentionReleases.length > 0 ? "warning" : "success"}
        />
      </KpiRow>

      <div className="grid gap-6 lg:grid-cols-2">
        <DashboardPanel
          title={t("Validation queue")}
          icon={<ListChecks size={16} />}
          actions={
            <span className="flex gap-2">
              <Button
                variant="outline"
                size="sm"
                disabled={retryable === 0 || requeueing}
                title={t("Requeue failed jobs and release deferred jobs now")}
                onClick={() => void handleRequeue()}
              >
                <RotateCcw size={14} aria-hidden /> {t("Retry failed")}
              </Button>
              <Button
                variant="outline"
                size="sm"
                disabled={activity.loading}
                onClick={() => void activity.reload()}
              >
                <RefreshCw size={14} aria-hidden /> {t("Refresh")}
              </Button>
            </span>
          }
        >
          {queue.length === 0 ? (
            <EmptyState
              title={t("No validation jobs")}
              description={t(
                "Background search and validation jobs appear here as monitored titles are checked.",
              )}
            />
          ) : (
            <ul className="divide-y divide-border-subtle">
              {queue.map((item) => (
                <QueueRow key={item.id} item={item} />
              ))}
            </ul>
          )}
          {queueTotal > 0 ? (
            <div className="mt-3 flex items-center justify-between gap-2 text-sm text-fg-muted">
              <span>
                {t("Showing {shown} of {total}", {
                  shown: formatNumber(queue.length, 0),
                  total: formatNumber(queueTotal, 0),
                })}
              </span>
              {pageStart > 0 || hasMore ? (
                <span className="flex gap-2">
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={pageStart === 0}
                    onClick={() => setOffset(Math.max(0, pageStart - pageSize))}
                  >
                    {t("Previous")}
                  </Button>
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={!hasMore}
                    onClick={() => setOffset(pageStart + pageSize)}
                  >
                    {t("Next")}
                  </Button>
                </span>
              ) : null}
            </div>
          ) : null}
        </DashboardPanel>

        <DashboardPanel title={t("Indexer daily budgets")} icon={<Gauge size={16} />}>
          {budgets.length === 0 ? (
            <EmptyState
              title={t("No indexer budgets yet")}
              description={t(
                "Daily API call usage and interactive reserves appear here once indexers handle library checks.",
              )}
            />
          ) : (
            <div className="space-y-3">
              {budgets.map((budget) => (
                <BudgetCard key={`${budget.indexer}-${budget.day_utc}`} budget={budget} />
              ))}
            </div>
          )}
        </DashboardPanel>
      </div>

      <DashboardPanel title={t("Releases needing attention")} icon={<ShieldAlert size={16} />}>
        {attentionReleases.length === 0 ? (
          <EmptyState
            title={t("All validated releases are healthy")}
            description={t(
              "Decayed or failed releases that need re-verification or replacement appear here.",
            )}
          />
        ) : (
          <ul className="divide-y divide-border-subtle">
            {attentionReleases.map((rel) => (
              <ReleaseAttentionRow
                key={rel.id}
                release={rel}
                busy={busyReleaseId === rel.release_id}
                onReverify={() => void handleReverify(rel)}
                onBlocklist={() => void handleBlocklist(rel)}
              />
            ))}
          </ul>
        )}
      </DashboardPanel>
    </div>
  );
}
