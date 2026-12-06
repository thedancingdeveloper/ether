import {
  Alert,
  AlertDescription,
  AlertTitle,
  Badge,
  Button,
  EmptyState,
  PagedTable,
  Select,
  toast,
} from "@braedonsaunders/appkit-ui";
import {
  AlertTriangle,
  Ban,
  CheckCircle2,
  Download,
  LoaderCircle,
  Lock,
  RotateCcw,
  SearchX,
} from "lucide-react";
import { useId, useMemo, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingInline, LoadingRows } from "../../components/feedback";
import { Field } from "../../components/fields";
import { t, tn } from "../../i18n";
import { pagedTableLabels } from "../../i18n/appkit-labels";
import { useLocale } from "../../i18n/react";
import { ApiError, api, errorMessage } from "../../lib/api";
import { formatBytes, formatDateTime } from "../../lib/format";
import { useAsync } from "../../lib/hooks";
import { qualityLabel, rangeLabel } from "../../lib/releases";
import {
  libraryMonitorsApi,
  type GrabCandidateResponse,
  type InteractiveSearchTarget,
  type LibraryCandidate,
  type LibraryEpisodeMonitor,
  type LibraryVerdict,
  type ListCandidatesResponse,
} from "./libraryMonitorsApi";
import { MonitorStatusBadge } from "./monitorStatus";

export interface InteractiveSearchDrawerProps {
  target: InteractiveSearchTarget | null;
  /** Optional preloaded quality profile names (otherwise read from /config). */
  qualityProfiles?: string[];
  /** Optional show episode list so users can switch season/episode in-drawer. */
  episodes?: LibraryEpisodeMonitor[];
  /** Raise above another open drawer when opened as a sibling of a parent drawer. */
  stacked?: boolean;
  onClose: () => void;
  /** Called after POST /api/library/monitors/{key}/grab succeeds so callers refresh Ready state. */
  onGrabbed?: (result: GrabCandidateResponse) => void;
}

interface RankedCandidate extends LibraryCandidate {
  rank: number;
  isBlocklisted: boolean;
  isGrabbed: boolean;
}

function pad2(n: number): string {
  return String(n).padStart(2, "0");
}

function formatEpisodeCode(season: number, episode: number): string {
  if (season === 0) return t("Special {number}", { number: episode });
  return `S${pad2(season)}E${pad2(episode)}`;
}

function formatSeasonName(season: number): string {
  return season === 0 ? t("Specials") : t("Season {number}", { number: season });
}

function formatTargetScope(
  target: InteractiveSearchTarget,
  season: number | undefined,
  episode: number | undefined,
): string {
  const base = target.title || String(target.catalogKey);
  if (target.mediaType !== "show") return base;
  if (season !== undefined && episode !== undefined) {
    return `${base} · ${formatEpisodeCode(season, episode)}`;
  }
  if (season !== undefined) {
    return `${base} · ${formatSeasonName(season)}`;
  }
  return base;
}

export function formatCandidateAge(ageHours: number, pubDate?: string): string {
  const hasTimestamp = Boolean(pubDate && Number.isFinite(new Date(pubDate).getTime()));
  if ((!Number.isFinite(ageHours) || ageHours <= 0) && !hasTimestamp) {
    return "—";
  }
  const safeHours = Math.max(0, Number.isFinite(ageHours) ? ageHours : 0);
  if (safeHours < 1) return t("< 1 hr");
  if (safeHours < 24) {
    const hrs = Math.max(1, Math.round(safeHours));
    return tn(hrs, "{count} hr", "{count} hrs");
  }
  const days = Math.floor(safeHours / 24);
  return tn(days, "{count} day", "{count} days");
}

export function candidateQualityLabel(candidate: LibraryCandidate): string {
  const info = candidate.info;
  if (info && (info.height || info.source || info.videoCodec || info.audioCodec)) {
    return qualityLabel(info);
  }
  const match = /\b(2160p|4K|1080p|720p|480p)\b/i.exec(candidate.title);
  if (match) return match[1]!.toUpperCase() === "4K" ? "4K" : match[1]!;
  return t("Unknown");
}

function formatCandidateScore(score: number): string {
  if (!Number.isFinite(score)) return "—";
  return Number.isInteger(score) ? String(score) : score.toFixed(1);
}

function extractValidationVerdict(err: unknown): LibraryVerdict | null {
  if (!(err instanceof ApiError) || !err.body || typeof err.body !== "object") return null;
  const raw = (err.body as { verdict?: unknown }).verdict;
  if (!raw || typeof raw !== "object") return null;
  const v = raw as Partial<LibraryVerdict>;
  if (typeof v.status !== "string" && typeof v.total_articles !== "number") return null;
  return {
    status: v.status ?? "unplayable",
    playable: Boolean(v.playable),
    total_articles: v.total_articles ?? 0,
    checked_articles: v.checked_articles ?? 0,
    missing_articles: v.missing_articles ?? 0,
    missing_blocks: v.missing_blocks ?? 0,
    recovery_blocks: v.recovery_blocks ?? 0,
    checked_ms: v.checked_ms ?? 0,
    reason: v.reason,
  };
}

function formatVerdictStats(verdict: LibraryVerdict): string | null {
  const parts: string[] = [];
  if (verdict.total_articles > 0) {
    if (verdict.missing_articles > 0) {
      parts.push(
        t("{missing} missing of {total} articles", {
          missing: verdict.missing_articles,
          total: verdict.total_articles,
        }),
      );
    } else {
      parts.push(
        t("{checked} / {total} articles verified", {
          checked: verdict.checked_articles || verdict.total_articles,
          total: verdict.total_articles,
        }),
      );
    }
  }
  if (verdict.missing_blocks > 0 || verdict.recovery_blocks > 0) {
    parts.push(
      t("{missing} missing blocks · {recovery} PAR2 recovery blocks", {
        missing: verdict.missing_blocks,
        recovery: verdict.recovery_blocks,
      }),
    );
  }
  if (verdict.checked_ms > 0) {
    parts.push(t("{ms} ms", { ms: verdict.checked_ms }));
  }
  return parts.length > 0 ? parts.join(" · ") : null;
}

/**
 * Interactive Search & Manual Grab drawer backed by:
 * - GET  /api/library/monitors/{key}/candidates
 * - POST /api/library/monitors/{key}/grab
 *
 * Lets owners inspect ranked indexer candidates (title, indexer, quality, size,
 * age, rank score, and blocklisted status) for any monitored movie, show, season,
 * or episode and manually grab & validate a chosen release.
 */
export function InteractiveSearchDrawer({
  target,
  qualityProfiles,
  episodes,
  stacked,
  onClose,
  onGrabbed,
}: InteractiveSearchDrawerProps) {
  const { locale } = useLocale();
  const id = useId();
  const open = target !== null;

  const targetKey = target
    ? `${target.catalogKey}:${target.mediaType}:${target.season ?? ""}:${target.episode ?? ""}:${target.qualityProfile ?? ""}`
    : "";

  const [prevTargetKey, setPrevTargetKey] = useState(targetKey);
  const [profile, setProfile] = useState(target?.qualityProfile ?? "");
  const [seasonStr, setSeasonStr] = useState(
    target?.mediaType === "show" && target.season !== undefined ? String(target.season) : "",
  );
  const [episodeStr, setEpisodeStr] = useState(
    target?.mediaType === "show" && target.season !== undefined && target.episode !== undefined
      ? String(target.episode)
      : "",
  );
  const [refreshTick, setRefreshTick] = useState(0);
  const [grabbingCandidate, setGrabbingCandidate] = useState<LibraryCandidate | null>(null);
  const [grabSuccess, setGrabSuccess] = useState<GrabCandidateResponse | null>(null);
  const [grabError, setGrabError] = useState<{
    error: unknown;
    verdict: LibraryVerdict | null;
    title: string;
  } | null>(null);
  const [locallyBlocked, setLocallyBlocked] = useState<Set<string>>(() => new Set());

  if (targetKey !== prevTargetKey) {
    setPrevTargetKey(targetKey);
    setProfile(target?.qualityProfile ?? "");
    setSeasonStr(
      target?.mediaType === "show" && target.season !== undefined ? String(target.season) : "",
    );
    setEpisodeStr(
      target?.mediaType === "show" && target.season !== undefined && target.episode !== undefined
        ? String(target.episode)
        : "",
    );
    setRefreshTick(0);
    setGrabbingCandidate(null);
    setGrabSuccess(null);
    setGrabError(null);
    setLocallyBlocked(new Set());
  }

  const activeSeason =
    target?.mediaType === "show" && seasonStr !== "" ? Number(seasonStr) : undefined;
  const activeEpisode =
    target?.mediaType === "show" && activeSeason !== undefined && episodeStr !== ""
      ? Number(episodeStr)
      : undefined;

  const configState = useAsync(
    () =>
      open && qualityProfiles === undefined
        ? api.getConfig().catch(() => null)
        : Promise.resolve(null),
    [open, qualityProfiles === undefined],
  );

  const profileOptions = useMemo(() => {
    const set = new Set<string>(qualityProfiles ?? []);
    for (const p of configState.data?.quality?.profiles ?? []) {
      if (p.name) set.add(p.name);
    }
    if (target?.qualityProfile) set.add(target.qualityProfile);
    if (profile) set.add(profile);
    return [...set].sort((a, b) => a.localeCompare(b));
  }, [qualityProfiles, configState.data, target?.qualityProfile, profile]); // i18n: memo holds no copy

  const showSeasons = useMemo(() => {
    if (target?.mediaType !== "show" || !episodes?.length) return [];
    const unique = new Set<number>();
    for (const ep of episodes) unique.add(ep.season);
    if (activeSeason !== undefined) unique.add(activeSeason);
    return [...unique].sort((a, b) => (a === 0 ? 1 : b === 0 ? -1 : b - a));
  }, [target?.mediaType, episodes, activeSeason]); // i18n: memo holds no copy

  const seasonEpisodes = useMemo(() => {
    if (target?.mediaType !== "show" || activeSeason === undefined || !episodes?.length) return [];
    return episodes
      .filter((ep) => ep.season === activeSeason)
      .sort((a, b) => a.episode - b.episode);
  }, [target?.mediaType, activeSeason, episodes]); // i18n: memo holds no copy

  const candidatesState = useAsync<ListCandidatesResponse | null>(
    (signal) =>
      target
        ? libraryMonitorsApi.candidates(
            target.catalogKey,
            {
              ...(activeSeason !== undefined ? { season: activeSeason } : {}),
              ...(activeEpisode !== undefined ? { episode: activeEpisode } : {}),
              ...(profile ? { profile } : {}),
            },
            signal,
          )
        : Promise.resolve(null),
    [target?.catalogKey, activeSeason, activeEpisode, profile, refreshTick],
  );

  const data = candidatesState.data;
  const rows = useMemo<RankedCandidate[]>(() => {
    const list = data?.candidates ?? [];
    return list.map((candidate, index) => ({
      ...candidate,
      rank: index + 1,
      isBlocklisted: candidate.bad || locallyBlocked.has(candidate.release_id),
      isGrabbed: grabSuccess?.release.release_id === candidate.release_id,
    }));
  }, [data?.candidates, locallyBlocked, grabSuccess?.release.release_id]); // i18n: memo holds no copy

  const scopeLabel = target ? formatTargetScope(target, activeSeason, activeEpisode) : undefined;
  const grabbingId = grabbingCandidate?.release_id ?? null;

  const handleGrab = async (candidate: LibraryCandidate) => {
    if (!target || grabbingId !== null) return;
    setGrabbingCandidate(candidate);
    setGrabError(null);
    setGrabSuccess(null);
    try {
      const result = await libraryMonitorsApi.grab(target.catalogKey, {
        release_id: candidate.release_id,
        ...(activeSeason !== undefined ? { season: activeSeason } : {}),
        ...(activeEpisode !== undefined ? { episode: activeEpisode } : {}),
        ...(profile ? { quality_profile: profile } : {}),
      });
      setGrabSuccess(result);
      toast.success(t("Release validated and marked Ready."));
      onGrabbed?.(result);
    } catch (err) {
      const verdict = extractValidationVerdict(err);
      setGrabError({ error: err, verdict, title: candidate.title });
      if (
        err instanceof ApiError &&
        (err.code === "validation_failed" || err.code === "nzb_unavailable")
      ) {
        setLocallyBlocked((prev) => {
          const next = new Set(prev);
          next.add(candidate.release_id);
          return next;
        });
      }
      toast.error(t("Release validation failed"), { description: errorMessage(err) });
    } finally {
      setGrabbingCandidate(null);
    }
  };

  const columns = useMemo(
    () => [
      {
        key: "release",
        header: t("Release"),
        search: (r: RankedCandidate) =>
          `${r.title} ${r.indexer} ${candidateQualityLabel(r)} ${rangeLabel(r.info)} ${r.info?.edition ?? ""}`,
        sortValue: (r: RankedCandidate) => r.title,
        cell: (r: RankedCandidate) => (
          <div className="min-w-0 space-y-1">
            <span className="block break-all font-mono text-xs text-fg">{r.title}</span>
            <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5 text-xs text-fg-muted">
              <span>{r.indexer}</span>
              <span className="tabular-nums text-fg-subtle">{t("#{rank}", { rank: r.rank })}</span>
              {r.grabs ? (
                <span className="tabular-nums">{tn(r.grabs, "{count} grab", "{count} grabs")}</span>
              ) : null}
            </div>
            {r.isGrabbed || r.isBlocklisted || r.password ? (
              <div className="flex flex-wrap items-center gap-1 pt-0.5">
                {r.isGrabbed ? <MonitorStatusBadge status="ready" /> : null}
                {r.isBlocklisted ? (
                  <Badge variant="destructive" className="gap-1">
                    <Ban size={11} aria-hidden />
                    {t("Blocklisted")}
                  </Badge>
                ) : null}
                {r.password ? (
                  <Badge variant="warning" className="gap-1">
                    <Lock size={11} aria-hidden />
                    {t("Password")}
                  </Badge>
                ) : null}
              </div>
            ) : null}
          </div>
        ),
      },
      {
        key: "quality",
        header: t("Quality"),
        sortValue: (r: RankedCandidate) => r.info?.height ?? 0,
        cell: (r: RankedCandidate) => {
          const range = rangeLabel(r.info);
          return (
            <span className="block text-xs">
              <span className="block text-fg">{candidateQualityLabel(r)}</span>
              {range || r.info?.edition ? (
                <span className="mt-1 flex flex-wrap gap-1">
                  {range ? <Badge variant="outline">{range}</Badge> : null}
                  {r.info?.edition ? <Badge variant="outline">{r.info.edition}</Badge> : null}
                </span>
              ) : null}
            </span>
          );
        },
      },
      {
        key: "size",
        header: t("Size"),
        align: "right" as const,
        sortValue: (r: RankedCandidate) => r.size_bytes,
        cell: (r: RankedCandidate) => (
          <span className="whitespace-nowrap tabular-nums">
            {r.size_bytes > 0 ? formatBytes(r.size_bytes) : "—"}
          </span>
        ),
      },
      {
        key: "age",
        header: t("Age"),
        align: "right" as const,
        sortValue: (r: RankedCandidate) => r.age_hours,
        cell: (r: RankedCandidate) => (
          <span
            className="whitespace-nowrap tabular-nums text-fg-muted"
            title={r.pub_date ? formatDateTime(r.pub_date) : undefined}
          >
            {formatCandidateAge(r.age_hours, r.pub_date)}
          </span>
        ),
      },
      {
        key: "score",
        header: t("Score"),
        align: "right" as const,
        sortValue: (r: RankedCandidate) => r.score,
        cell: (r: RankedCandidate) => (
          <span className="whitespace-nowrap font-medium tabular-nums text-fg">
            {formatCandidateScore(r.score)}
          </span>
        ),
      },
      {
        key: "actions",
        header: <span className="sr-only">{t("Actions")}</span>,
        align: "right" as const,
        cell: (r: RankedCandidate) => {
          const isThisGrabbing = grabbingId === r.release_id;
          return (
            <Button
              size="sm"
              variant={r.isGrabbed ? "secondary" : "outline"}
              disabled={grabbingId !== null || r.isBlocklisted}
              title={r.isBlocklisted ? t("Blocklisted release cannot be grabbed") : undefined}
              aria-label={
                isThisGrabbing
                  ? t("Validating {title}", { title: r.title })
                  : r.isGrabbed
                    ? t("Ready: {title}", { title: r.title })
                    : t("Grab & Validate {title}", { title: r.title })
              }
              onClick={() => void handleGrab(r)}
            >
              {isThisGrabbing ? (
                <>
                  <LoaderCircle size={13} className="animate-spin" aria-hidden />
                  {t("Validating…")}
                </>
              ) : r.isGrabbed ? (
                <>
                  <CheckCircle2 size={13} aria-hidden />
                  {t("Ready")}
                </>
              ) : (
                <>
                  <Download size={13} aria-hidden />
                  {t("Grab & Validate")}
                </>
              )}
            </Button>
          );
        },
      },
    ],
    [grabbingId, locale, target?.catalogKey, activeSeason, activeEpisode, profile],
  );

  const successStats = grabSuccess ? formatVerdictStats(grabSuccess.verdict) : null;
  const errorStats = grabError?.verdict ? formatVerdictStats(grabError.verdict) : null;

  return (
    <Drawer
      open={open}
      onClose={onClose}
      title={t("Interactive search")}
      description={scopeLabel}
      size="xl"
      stacked={stacked}
      headerActions={
        <Button
          size="sm"
          variant="outline"
          disabled={candidatesState.loading || grabbingId !== null}
          onClick={() => {
            setGrabError(null);
            setRefreshTick((n) => n + 1);
          }}
        >
          <RotateCcw
            size={14}
            className={candidatesState.loading ? "animate-spin" : undefined}
            aria-hidden
          />
          {t("Search again")}
        </Button>
      }
    >
      <div className="space-y-4">
        {/* Profile and show season/episode controls */}
        <div className="flex flex-wrap items-end gap-3">
          <Field label={t("Quality profile")} htmlFor={`${id}-profile`} className="min-w-48 flex-1">
            <Select
              id={`${id}-profile`}
              aria-label={t("Quality profile")}
              value={profile}
              disabled={grabbingId !== null}
              onChange={(e) => {
                setProfile(e.target.value);
                setGrabSuccess(null);
                setGrabError(null);
              }}
            >
              <option value="">{t("Server default")}</option>
              {profileOptions.map((p) => (
                <option key={p} value={p}>
                  {p}
                </option>
              ))}
            </Select>
          </Field>

          {target?.mediaType === "show" && showSeasons.length > 0 ? (
            <>
              <Field label={t("Season")} htmlFor={`${id}-season`} className="w-40">
                <Select
                  id={`${id}-season`}
                  aria-label={t("Season")}
                  value={seasonStr}
                  disabled={grabbingId !== null}
                  onChange={(e) => {
                    setSeasonStr(e.target.value);
                    setEpisodeStr("");
                    setGrabSuccess(null);
                    setGrabError(null);
                  }}
                >
                  <option value="">{t("All seasons")}</option>
                  {showSeasons.map((s) => (
                    <option key={s} value={String(s)}>
                      {formatSeasonName(s)}
                    </option>
                  ))}
                </Select>
              </Field>
              {activeSeason !== undefined && seasonEpisodes.length > 0 ? (
                <Field label={t("Episode")} htmlFor={`${id}-episode`} className="w-44">
                  <Select
                    id={`${id}-episode`}
                    aria-label={t("Episode")}
                    value={episodeStr}
                    disabled={grabbingId !== null}
                    onChange={(e) => {
                      setEpisodeStr(e.target.value);
                      setGrabSuccess(null);
                      setGrabError(null);
                    }}
                  >
                    <option value="">{t("Whole season")}</option>
                    {seasonEpisodes.map((ep) => (
                      <option key={ep.episode} value={String(ep.episode)}>
                        {formatEpisodeCode(ep.season, ep.episode)}
                      </option>
                    ))}
                  </Select>
                </Field>
              ) : null}
            </>
          ) : null}
        </div>

        {/* Active grab/validation progress feedback */}
        {grabbingCandidate ? (
          <Alert variant="info" role="status">
            <AlertTitle>
              <LoadingInline label={t("Grabbing and validating release…")} />
            </AlertTitle>
            <AlertDescription>
              <span className="mt-1 block break-all font-mono text-xs text-fg">
                {grabbingCandidate.title}
              </span>
              <span className="mt-1 block text-xs text-fg-muted">
                {t("Fetching NZB and running full Usenet article and PAR2 verification.")}
              </span>
            </AlertDescription>
          </Alert>
        ) : null}

        {/* Grab & validation success feedback */}
        {grabSuccess && !grabbingCandidate ? (
          <Alert variant="success" role="status">
            <AlertTitle className="flex flex-wrap items-center gap-2">
              <CheckCircle2 size={15} aria-hidden />
              <span>{t("Release validated and Ready")}</span>
              <MonitorStatusBadge status="ready" />
              {grabSuccess.release.par2_repairable ? (
                <Badge variant="outline">{t("PAR2 repairable")}</Badge>
              ) : null}
            </AlertTitle>
            <AlertDescription>
              <span className="mt-1 block break-all font-mono text-xs text-fg">
                {grabSuccess.release.release_title || grabSuccess.release.release_id}
              </span>
              {successStats ? (
                <span className="mt-1 block text-xs text-fg-muted">{successStats}</span>
              ) : null}
            </AlertDescription>
          </Alert>
        ) : null}

        {/* Grab & validation failure feedback */}
        {grabError && !grabbingCandidate ? (
          grabError.verdict ? (
            <Alert variant="destructive" role="alert">
              <AlertTitle>{t("Validation failed")}</AlertTitle>
              <AlertDescription>
                <span className="block break-all font-mono text-xs text-fg">{grabError.title}</span>
                <span className="mt-1 block">{errorMessage(grabError.error)}</span>
                {errorStats ? <span className="mt-1 block text-xs">{errorStats}</span> : null}
                <span className="mt-1 block text-xs text-fg-muted">
                  {t("This candidate has been blocklisted. Choose another release below.")}
                </span>
              </AlertDescription>
            </Alert>
          ) : (
            <ErrorPanel error={grabError.error} onRetry={() => setGrabError(null)} />
          )
        ) : null}

        {/* Partial indexer warnings returned alongside candidates */}
        {data?.errors && data.errors.length > 0 ? (
          <Alert variant="warning" role="status">
            <AlertTitle className="flex items-center gap-1.5">
              <AlertTriangle size={14} aria-hidden />
              {t("Some indexers returned errors")}
            </AlertTitle>
            <AlertDescription>
              <ul className="mt-1 list-disc space-y-0.5 pl-4 text-xs">
                {data.errors.map((msg, i) => (
                  <li key={`${i}-${msg}`}>{msg}</li>
                ))}
              </ul>
            </AlertDescription>
          </Alert>
        ) : null}

        {/* Candidate results table */}
        {candidatesState.error ? (
          <ErrorPanel error={candidatesState.error} onRetry={() => void candidatesState.reload()} />
        ) : candidatesState.loading && !data ? (
          <div className="space-y-2">
            <p className="text-xs text-fg-muted">
              {t("Searching configured indexers for ranked candidates…")}
            </p>
            <LoadingRows rows={5} />
          </div>
        ) : (
          <div className="space-y-2">
            <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-fg-muted">
              <span role="status">
                {tn(rows.length, "{count} ranked candidate", "{count} ranked candidates")}
                {data?.quality_profile
                  ? ` · ${t("profile {profile}", { profile: data.quality_profile })}`
                  : ""}
              </span>
              {candidatesState.loading ? <LoadingInline label={t("Searching…")} /> : null}
            </div>

            <PagedTable<RankedCandidate>
              rows={rows}
              rowKey={(r) => r.release_id}
              rowClassName={(r) => (r.isBlocklisted ? "opacity-75" : undefined)}
              searchable
              pageSize={25}
              defaultSort={{ key: "score", dir: "desc" }}
              labels={pagedTableLabels({
                searchLabel: t("Filter candidates"),
                searchPlaceholder: t("Filter by release title, indexer, or quality…"),
              })}
              empty={
                <EmptyState
                  icon={<SearchX size={24} />}
                  title={t("No candidates found")}
                  description={t(
                    "No releases matched from your configured indexers. Try another quality profile or check your indexers.",
                  )}
                />
              }
              columns={columns}
            />
          </div>
        )}
      </div>
    </Drawer>
  );
}
