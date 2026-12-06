import { Badge, Button, Input, SearchSelect, Switch, toast } from "@braedonsaunders/appkit-ui";
import { ArrowLeft, ArrowUpRight, CheckCircle2, Plus, Search, Star } from "lucide-react";
import { useEffect, useId, useMemo, useState } from "react";
import { Artwork } from "../../../components/Artwork";
import { Drawer } from "../../../components/Drawer";
import { ErrorPanel } from "../../../components/feedback";
import { Field, Segmented } from "../../../components/fields";
import { titleSubtitle } from "../../../components/Poster";
import { SettingsRow } from "../../../components/SettingsRow";
import { t } from "../../../i18n";
import { useLocale } from "../../../i18n/react";
import { api, errorMessage, isAbort } from "../../../lib/api";
import type { TitleCard, TitleDetail } from "../../../lib/contract";
import { fixed } from "../../../lib/format";
import { useAsync, useDebouncedValue } from "../../../lib/hooks";
import {
  DEFAULT_MOVIE_MONITOR_MODE,
  DEFAULT_SHOW_MONITOR_MODE,
  SHOW_MONITOR_MODES,
  inferTmdbId,
  libraryMonitorsApi,
  monitorModeLabel,
  parseCatalogKey,
  type LibraryMonitor,
  type LibraryMonitorMode,
} from "../libraryMonitorsApi";

export type DiscoverMediaFilter = "" | "movie" | "show";

export interface AddToLibraryDrawerProps {
  open: boolean;
  /** Preselected title; when omitted, starts in TMDB Discover search mode. */
  initialTitle?: TitleCard | TitleDetail | null;
  /** Initial media-type filter in Discover search mode. */
  mediaType?: DiscoverMediaFilter;
  /** Known monitored titles keyed by catalog key string. */
  monitors?: ReadonlyMap<string, LibraryMonitor>;
  /** Optional preloaded quality profile names (otherwise read from /config). */
  qualityProfiles?: string[];
  /** Optional preloaded default quality profile name. */
  defaultQualityProfile?: string;
  onClose: () => void;
  /** Called after POST /api/library/monitors succeeds. */
  onAdded?: (monitor: LibraryMonitor, title: TitleCard) => void;
  /** Called when the user follows an "In Library" / "View details" action. */
  onOpenDetail?: (titleKey: string, title?: TitleCard) => void;
}

/**
 * Discover -> Add to Library drawer backed by POST /api/library/monitors.
 * Supports searching TMDB for movies/shows and configuring Sonarr/Radarr-style
 * monitoring options before adding.
 */
export function AddToLibraryDrawer({
  open,
  initialTitle = null,
  mediaType = "",
  monitors,
  qualityProfiles,
  defaultQualityProfile,
  onClose,
  onAdded,
  onOpenDetail,
}: AddToLibraryDrawerProps) {
  const { locale } = useLocale();
  const monitorScopeId = useId();
  const qualityProfileId = useId();

  // Load quality profiles from server config when the caller didn't pass them.
  const configState = useAsync(
    () => (open && qualityProfiles === undefined ? api.getConfig() : Promise.resolve(null)),
    [open, qualityProfiles === undefined],
  );

  const profiles = useMemo(() => {
    if (qualityProfiles !== undefined) return qualityProfiles;
    const raw = configState.data?.quality?.profiles ?? [];
    return raw.map((p) => p.name).filter(Boolean);
  }, [qualityProfiles, configState.data]); // i18n: memo holds no copy

  const resolvedDefaultProfile = useMemo(() => {
    if (defaultQualityProfile !== undefined) return defaultQualityProfile;
    const configured = configState.data?.quality?.default ?? "";
    if (configured && profiles.includes(configured)) return configured;
    return "";
  }, [defaultQualityProfile, configState.data, profiles]); // i18n: memo holds no copy

  const [selected, setSelected] = useState<TitleCard | TitleDetail | null>(initialTitle);
  const [filterType, setFilterType] = useState<DiscoverMediaFilter>(mediaType);
  const [query, setQuery] = useState("");
  const debouncedQuery = useDebouncedValue(query, 250);
  const [results, setResults] = useState<TitleCard[]>([]);
  const [searching, setSearching] = useState(false);
  const [searchError, setSearchError] = useState<string | null>(null);

  const [monitorMode, setMonitorMode] = useState<LibraryMonitorMode>(DEFAULT_SHOW_MONITOR_MODE);
  const [movieMonitored, setMovieMonitored] = useState(true);
  const [monitorSpecials, setMonitorSpecials] = useState(false);
  const [qualityProfile, setQualityProfile] = useState<string>(resolvedDefaultProfile);
  const [qualityTouched, setQualityTouched] = useState(false);
  const [searchNow, setSearchNow] = useState(true);
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState<unknown>(null);

  // Sync drawer state when opened or when the preselected title changes.
  useEffect(() => {
    if (!open) return;
    setSelected(initialTitle);
    setFilterType(mediaType);
    setSubmitError(null);
    if (!initialTitle) {
      setQuery("");
      setResults([]);
      setSearchError(null);
    }
  }, [open, initialTitle, mediaType]);

  // Reset form defaults whenever the target title changes.
  useEffect(() => {
    if (!selected) return;
    setMonitorMode(
      selected.type === "show" ? DEFAULT_SHOW_MONITOR_MODE : DEFAULT_MOVIE_MONITOR_MODE,
    );
    setMovieMonitored(true);
    setMonitorSpecials(false);
    setSearchNow(true);
    setQualityTouched(false);
    setQualityProfile(resolvedDefaultProfile);
    setSubmitError(null);
  }, [selected?.key, selected?.type]);

  // Apply asynchronously loaded default profile unless the user already picked one.
  useEffect(() => {
    if (!qualityTouched) {
      setQualityProfile(resolvedDefaultProfile);
    }
  }, [resolvedDefaultProfile, qualityTouched]);

  // TMDB Discover search while no title is selected yet.
  useEffect(() => {
    if (!open || selected) return;
    const needle = debouncedQuery.trim();
    if (needle.length < 2) {
      setResults([]);
      setSearchError(null);
      return;
    }
    const ctl = new AbortController();
    setSearching(true);
    setSearchError(null);
    api
      .searchCatalog(needle, filterType || undefined, 16, ctl.signal, true)
      .then((items) => {
        setResults(items.filter((item) => item.type === "movie" || item.type === "show"));
      })
      .catch((err) => {
        if (!isAbort(err)) setSearchError(errorMessage(err));
      })
      .finally(() => {
        if (!ctl.signal.aborted) setSearching(false);
      });
    return () => ctl.abort();
  }, [open, selected, debouncedQuery, filterType]);

  const isShow = selected?.type === "show";
  const existingMonitor = selected ? monitors?.get(selected.key) : undefined;

  const showModeOptions = useMemo(
    () =>
      SHOW_MONITOR_MODES.map((m) => ({
        value: m.value,
        label: m.label,
        hint: m.hint,
      })),
    [locale],
  );

  const qualityOptions = useMemo(() => {
    const opts = [{ value: "", label: t("Server default") }];
    for (const name of profiles) {
      opts.push({ value: name, label: name });
    }
    if (qualityProfile && !opts.some((o) => o.value === qualityProfile)) {
      opts.push({ value: qualityProfile, label: qualityProfile });
    }
    return opts;
  }, [profiles, qualityProfile, locale]);

  const handleSubmit = async () => {
    if (!selected || (selected.type !== "movie" && selected.type !== "show")) return;
    const catalogKey = parseCatalogKey(selected.key);
    const explicitTmdb = "tmdbId" in selected ? selected.tmdbId : undefined;
    const tmdbId = inferTmdbId(catalogKey, explicitTmdb);
    const effectiveMode: LibraryMonitorMode =
      selected.type === "show" ? monitorMode : movieMonitored ? "all" : "none";

    setSubmitting(true);
    setSubmitError(null);
    try {
      const res = await libraryMonitorsApi.create({
        catalog_key: catalogKey,
        media_type: selected.type,
        tmdb_id: tmdbId,
        monitor_mode: effectiveMode,
        monitor_specials: selected.type === "show" ? monitorSpecials : false,
        quality_profile: qualityProfile,
        search_now: searchNow,
      });
      toast.success(
        searchNow
          ? t("Added “{title}” to Library and queued validation.", { title: selected.title })
          : t("Added “{title}” to Library.", { title: selected.title }),
      );
      onAdded?.(res.monitor, selected);
      onClose();
    } catch (err) {
      setSubmitError(err);
    } finally {
      setSubmitting(false);
    }
  };

  const footer = selected ? (
    <div className="flex w-full items-center justify-end gap-2">
      <Button type="button" variant="outline" onClick={onClose} disabled={submitting}>
        {t("Cancel")}
      </Button>
      {existingMonitor ? (
        onOpenDetail ? (
          <Button
            type="button"
            onClick={() => {
              onClose();
              onOpenDetail(selected.key, selected);
            }}
          >
            {t("View details")}
            <ArrowUpRight size={14} aria-hidden />
          </Button>
        ) : null
      ) : (
        <Button type="button" onClick={() => void handleSubmit()} disabled={submitting}>
          <Plus size={14} aria-hidden />
          {submitting ? t("Adding…") : t("Add to Library")}
        </Button>
      )}
    </div>
  ) : undefined;

  return (
    <Drawer
      open={open}
      onClose={onClose}
      title={t("Add to Library")}
      documentTitle={t("Add to Library")}
      size="md"
      footer={footer}
    >
      {!selected ? (
        <div className="space-y-4">
          <p className="text-sm text-fg-muted">
            {t("Search TMDB to discover movies and TV shows and add them to your Library.")}
          </p>
          <Segmented<DiscoverMediaFilter>
            ariaLabel={t("Media type")}
            size="sm"
            value={filterType}
            onChange={setFilterType}
            options={[
              { value: "", label: t("All") },
              { value: "movie", label: t("Movies") },
              { value: "show", label: t("TV shows") },
            ]}
          />
          <div className="relative">
            <Search
              size={14}
              className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
              aria-hidden
            />
            <Input
              className="pl-8"
              value={query}
              onChange={(e) => setQuery(e.currentTarget.value)}
              placeholder={t("Search movies and shows…")}
              aria-label={t("Search TMDB")}
              autoFocus
            />
          </div>
          {searching ? <p className="text-xs text-fg-muted">{t("Searching…")}</p> : null}
          {searchError ? (
            <p className="text-xs text-danger" role="alert">
              {searchError}
            </p>
          ) : null}
          {!searching &&
          !searchError &&
          debouncedQuery.trim().length >= 2 &&
          results.length === 0 ? (
            <p className="text-xs text-fg-muted">
              {t("No titles match “{query}”.", { query: debouncedQuery })}
            </p>
          ) : null}
          {results.length > 0 ? (
            <ul className="space-y-1.5" aria-label={t("Discover results")}>
              {results.map((item) => {
                const inLibrary = monitors?.has(item.key) ?? false;
                return (
                  <li
                    key={item.key}
                    className="flex items-center gap-3 rounded-lg border border-border bg-surface p-2 transition-colors hover:border-border-strong"
                  >
                    <Artwork
                      src={item.poster}
                      alt=""
                      title={item.title}
                      className="h-14 w-9 shrink-0 rounded"
                    />
                    <div className="min-w-0 flex-1">
                      <p className="truncate text-sm font-medium text-fg">{item.title}</p>
                      <p className="truncate text-xs text-fg-muted">
                        {[titleSubtitle(item), item.rating ? `★ ${fixed(item.rating, 1)}` : null]
                          .filter(Boolean)
                          .join(" · ")}
                      </p>
                    </div>
                    {inLibrary ? (
                      <div className="flex shrink-0 items-center gap-1.5">
                        <Badge variant="success" className="gap-1">
                          <CheckCircle2 size={12} aria-hidden />
                          {t("In Library")}
                        </Badge>
                        {onOpenDetail ? (
                          <Button
                            type="button"
                            size="sm"
                            variant="ghost"
                            onClick={() => {
                              onClose();
                              onOpenDetail(item.key, item);
                            }}
                          >
                            {t("View details")}
                            <ArrowUpRight size={13} aria-hidden />
                          </Button>
                        ) : null}
                      </div>
                    ) : (
                      <Button
                        type="button"
                        size="sm"
                        variant="outline"
                        className="shrink-0"
                        onClick={() => setSelected(item)}
                      >
                        <Plus size={13} aria-hidden />
                        {t("Add to Library")}
                      </Button>
                    )}
                  </li>
                );
              })}
            </ul>
          ) : null}
        </div>
      ) : (
        <div className="space-y-5">
          {!initialTitle ? (
            <Button
              type="button"
              size="sm"
              variant="ghost"
              className="-ml-2"
              onClick={() => {
                setSelected(null);
                setSubmitError(null);
              }}
            >
              <ArrowLeft size={14} aria-hidden />
              {t("Back")}
            </Button>
          ) : null}

          <div className="flex items-start gap-3.5 rounded-lg border border-border bg-surface p-3.5">
            <Artwork
              src={selected.poster}
              alt={t("{title} poster", { title: selected.title })}
              title={selected.title}
              className="aspect-[2/3] w-16 shrink-0 rounded-md"
            />
            <div className="min-w-0 flex-1 space-y-1">
              <div className="flex flex-wrap items-center gap-2">
                <span className="text-[11px] font-semibold uppercase tracking-wider text-fg-muted">
                  {isShow ? t("TV show") : t("Movie")}
                </span>
                {existingMonitor ? (
                  <Badge variant="success" className="gap-1">
                    <CheckCircle2 size={12} aria-hidden />
                    {t("In Library")}
                  </Badge>
                ) : null}
              </div>
              <h3 className="text-base font-semibold leading-snug text-fg">{selected.title}</h3>
              <p className="flex flex-wrap items-center gap-2 text-xs text-fg-muted">
                {selected.year ? <span>{selected.year}</span> : null}
                {selected.rating ? (
                  <span className="inline-flex items-center gap-1">
                    <Star size={12} aria-hidden />
                    {fixed(selected.rating, 1)}
                  </span>
                ) : null}
              </p>
              {selected.summary ? (
                <p className="line-clamp-2 pt-0.5 text-xs text-fg-muted">{selected.summary}</p>
              ) : null}
            </div>
          </div>

          {existingMonitor ? (
            <div className="rounded-lg border border-border bg-bg-subtle p-3.5 text-sm text-fg-muted space-y-1.5">
              <p className="font-medium text-fg">{t("This title is already in your Library.")}</p>
              <p className="text-xs">
                {t("Monitor scope")}:{" "}
                <span className="text-fg">{monitorModeLabel(existingMonitor.monitor_mode)}</span>
                {existingMonitor.quality_profile ? (
                  <>
                    {" · "}
                    {t("Quality profile")}:{" "}
                    <span className="text-fg">{existingMonitor.quality_profile}</span>
                  </>
                ) : null}
              </p>
            </div>
          ) : (
            <div className="space-y-4">
              {isShow ? (
                <>
                  <Field
                    label={t("Monitor scope")}
                    htmlFor={monitorScopeId}
                    hint={t("Choose which episodes Ether monitors and validates for this show.")}
                  >
                    <SearchSelect
                      id={monitorScopeId}
                      ariaLabel={t("Monitor scope")}
                      value={monitorMode}
                      onChange={(next) => setMonitorMode(next as LibraryMonitorMode)}
                      options={showModeOptions}
                      searchable={false}
                      selectLabel={t("Select")}
                      closeLabel={t("Close")}
                      noMatchesLabel={t("No matches")}
                    />
                  </Field>
                  <SettingsRow
                    title={t("Monitor specials")}
                    description={t("Also monitor Season 0 specials alongside the selected scope.")}
                    control={
                      <Switch
                        aria-label={t("Monitor specials")}
                        checked={monitorSpecials}
                        onChange={(e) => setMonitorSpecials(e.currentTarget.checked)}
                      />
                    }
                  />
                </>
              ) : (
                <SettingsRow
                  title={t("Monitor movie")}
                  description={t("Track and validate releases for this movie automatically.")}
                  control={
                    <Switch
                      aria-label={t("Monitor movie")}
                      checked={movieMonitored}
                      onChange={(e) => setMovieMonitored(e.currentTarget.checked)}
                    />
                  }
                />
              )}

              <Field
                label={t("Quality profile")}
                htmlFor={qualityProfileId}
                hint={t("Releases validated for this title will match the chosen quality profile.")}
              >
                <SearchSelect
                  id={qualityProfileId}
                  ariaLabel={t("Quality profile")}
                  value={qualityProfile}
                  onChange={(next) => {
                    setQualityTouched(true);
                    setQualityProfile(next);
                  }}
                  options={qualityOptions}
                  searchable={profiles.length > 7}
                  selectLabel={t("Select")}
                  closeLabel={t("Close")}
                  noMatchesLabel={t("No matches")}
                />
              </Field>

              <SettingsRow
                title={t("Search & validate now")}
                description={t(
                  "Queue an immediate indexer search and full Usenet validation after adding.",
                )}
                control={
                  <Switch
                    aria-label={t("Search & validate now")}
                    checked={searchNow}
                    onChange={(e) => setSearchNow(e.currentTarget.checked)}
                  />
                }
              />
            </div>
          )}

          {submitError ? (
            <ErrorPanel error={submitError} onRetry={() => setSubmitError(null)} />
          ) : null}
        </div>
      )}
    </Drawer>
  );
}
