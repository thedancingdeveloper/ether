import {
  Alert,
  AlertDescription,
  AlertTitle,
  Badge,
  Button,
  Input,
  SearchSelect,
  SettingsSection,
  Switch,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Film, Tv } from "lucide-react";
import { useCallback, useEffect, useState } from "react";
import { t, tn } from "../i18n";
import { searchSelectLabels } from "../i18n/appkit-labels";
import { apiFetch, errorMessage } from "../lib/api";
import { Drawer } from "./Drawer";
import { MutationError, SectionHeading } from "./feedback";
import { PasswordInput } from "./fields";
import { IntegrationAppCard } from "./IntegrationAppCard";
import { SettingsRow } from "./SettingsRow";

export type ArrSourceType = "radarr" | "sonarr";

export interface ArrImportItem {
  catalog_key: number;
  media_type: "movie" | "show";
  title: string;
  year?: number;
  tmdb_id: number;
  tvdb_id?: number;
  created: boolean;
  episodes_total?: number;
  episodes_monitored?: number;
  queued?: number;
}

export interface ArrImportResult {
  type: ArrSourceType;
  dry_run: boolean;
  quality_profile?: string;
  fetched: number;
  imported: number;
  created: number;
  updated: number;
  episodes_imported: number;
  episodes_monitored: number;
  queued: number;
  skipped_unmonitored: number;
  skipped_missing_id: number;
  warnings?: string[];
  items: ArrImportItem[];
}

export interface ArrSyncSource {
  id: string;
  type: ArrSourceType;
  name?: string;
  url: string;
  apiKey?: string;
  envRef?: string;
  enabled: boolean;
  intervalMinutes?: number;
  qualityProfile?: string;
  queueSearch?: boolean;
  envManaged?: boolean;
}

export interface ArrSyncSourceStatus {
  id: string;
  type: ArrSourceType;
  last_sync_at?: string;
  last_success_at?: string;
  last_error?: string;
  last_fetched?: number;
  last_imported?: number;
  last_created?: number;
  last_updated?: number;
  last_episodes_imported?: number;
  last_queued?: number;
}

interface ArrSyncListResponse {
  sources: ArrSyncSource[];
  status: Record<string, ArrSyncSourceStatus>;
}

interface ArrSyncTestResponse {
  ok: boolean;
  id: string;
  type: ArrSourceType;
  fetched: number;
  imported: number;
  episodes_imported: number;
}

interface ArrSyncRunResponse {
  result: ArrImportResult;
  status?: ArrSyncSourceStatus;
}

const MAX_VISIBLE_ITEMS = 25;

const ARR_SOURCES: { value: ArrSourceType; label: string }[] = [
  { value: "radarr", label: "Radarr" },
  { value: "sonarr", label: "Sonarr" },
];

function useArrLibraryImport({
  defaultType = "radarr",
  onImported,
}: {
  defaultType?: ArrSourceType;
  onImported?: (result: ArrImportResult) => void;
}) {
  const [sourceType, setSourceType] = useState<ArrSourceType>(defaultType);
  const [url, setURL] = useState("");
  const [apiKey, setAPIKey] = useState("");
  const [qualityProfile, setQualityProfile] = useState("");
  const [queueSearch, setQueueSearch] = useState(true);
  const [ongoing, setOngoing] = useState(false);
  const [intervalMinutes, setIntervalMinutes] = useState(60);
  const [result, setResult] = useState<ArrImportResult | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);

  function resetCredentials() {
    setAPIKey("");
    setResult(null);
    setError(null);
  }

  function changeSourceType(next: ArrSourceType) {
    setSourceType(next);
    setResult(null);
    setError(null);
  }

  async function run(dryRun: boolean) {
    setBusy(true);
    setError(null);
    try {
      const payload = {
        type: sourceType,
        url: url.trim(),
        api_key: apiKey.trim(),
        quality_profile: qualityProfile.trim(),
        queue_search: queueSearch,
        dry_run: dryRun,
        ...(ongoing ? { ongoing: true, interval_minutes: intervalMinutes } : {}),
      };
      const res = await apiFetch<ArrImportResult>("/library/import/arr", {
        method: "POST",
        body: JSON.stringify(payload),
      });
      setResult(res);
      if (!dryRun) {
        toast.success(
          res.type === "sonarr"
            ? t("Imported monitored shows from Sonarr")
            : t("Imported monitored movies from Radarr"),
        );
        onImported?.(res);
      }
    } catch (err) {
      setError(err);
      toast.error(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }

  const canSubmit = !busy && url.trim().length > 0 && apiKey.trim().length > 0;

  return {
    sourceType,
    changeSourceType,
    url,
    setURL,
    apiKey,
    setAPIKey,
    qualityProfile,
    setQualityProfile,
    queueSearch,
    setQueueSearch,
    ongoing,
    setOngoing,
    intervalMinutes,
    setIntervalMinutes,
    result,
    setResult,
    error,
    setError,
    busy,
    canSubmit,
    run,
    resetCredentials,
  };
}

type ArrImportState = ReturnType<typeof useArrLibraryImport>;

function ArrImportFields({ s }: { s: ArrImportState }) {
  const appName = s.sourceType === "sonarr" ? "Sonarr" : "Radarr";
  return (
    <>
      <MutationError error={s.error} />
      <SettingsSection title={appName}>
        <SettingsRow
          title={t("Source app")}
          description={t("One-way import only. Ether keeps no ongoing link to this app.")}
          control={
            <div className="sm:w-72">
              <SearchSelect
                {...searchSelectLabels()}
                ariaLabel={t("Source app")}
                value={s.sourceType}
                onChange={(next) => {
                  if (next === "radarr" || next === "sonarr") s.changeSourceType(next);
                }}
                options={ARR_SOURCES}
              />
            </div>
          }
        />
        <SettingsRow
          title={t("URL")}
          control={
            <Input
              aria-label={t("Server URL")}
              type="url"
              className="sm:w-72"
              placeholder={
                s.sourceType === "sonarr" ? "http://localhost:8989" : "http://localhost:7878"
              }
              value={s.url}
              onChange={(e) => {
                s.setURL(e.target.value);
                s.setResult(null);
                s.setError(null);
              }}
            />
          }
        />
        <SettingsRow
          title={t("API key")}
          description={
            s.ongoing
              ? t("Saved encrypted to keep ongoing sync running.")
              : t("Used once for this import and never saved.")
          }
          control={
            <PasswordInput
              aria-label={t("API key")}
              autoComplete="off"
              className="sm:w-72"
              value={s.apiKey}
              onChange={(e) => {
                s.setAPIKey(e.target.value);
                s.setResult(null);
                s.setError(null);
              }}
            />
          }
        />
        <SettingsRow
          title={t("Quality profile")}
          description={t("Optional quality profile applied to imported titles.")}
          control={
            <Input
              aria-label={t("Quality profile")}
              className="sm:w-72"
              placeholder={t("Default")}
              value={s.qualityProfile}
              onChange={(e) => {
                s.setQualityProfile(e.target.value);
                s.setResult(null);
              }}
            />
          }
        />
        <SettingsRow
          title={t("Queue validation searches")}
          description={t("Start finding and validating releases right after import.")}
          control={
            <Switch
              aria-label={t("Queue validation searches")}
              checked={s.queueSearch}
              onChange={(e) => {
                s.setQueueSearch(e.currentTarget.checked);
                s.setResult(null);
              }}
            />
          }
        />
        <SettingsRow
          title={t("Ongoing sync")}
          description={t("Keep Ether's library in sync with monitored titles on a schedule.")}
          control={
            <Switch
              aria-label={t("Ongoing sync")}
              checked={s.ongoing}
              onChange={(e) => {
                s.setOngoing(e.currentTarget.checked);
                s.setResult(null);
              }}
            />
          }
        />
        {s.ongoing && (
          <SettingsRow
            title={t("Sync interval (minutes)")}
            description={t("How often to check for newly monitored titles (5 to 1440 minutes).")}
            control={
              <Input
                aria-label={t("Sync interval (minutes)")}
                type="number"
                min={5}
                max={1440}
                className="sm:w-32"
                value={String(s.intervalMinutes)}
                onChange={(e) => {
                  const n = Number.parseInt(e.target.value, 10);
                  if (!Number.isNaN(n)) s.setIntervalMinutes(n);
                }}
              />
            }
          />
        )}
      </SettingsSection>
    </>
  );
}

function ArrImportActionButtons({ s }: { s: ArrImportState }) {
  return (
    <>
      <Button variant="outline" disabled={!s.canSubmit} onClick={() => void s.run(true)}>
        {t("Preview")}
      </Button>
      <Button disabled={!s.canSubmit} onClick={() => void s.run(false)}>
        {t("Import")}
      </Button>
    </>
  );
}

function ArrImportResults({ result }: { result: ArrImportResult | null }) {
  if (!result) return null;
  const visible = result.items.slice(0, MAX_VISIBLE_ITEMS);
  const remaining = result.items.length - visible.length;
  return (
    <div className="space-y-3">
      <div className="rounded-lg border border-border bg-surface p-4 space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <p className="text-sm font-medium text-fg">
            {result.dry_run
              ? tn(
                  result.imported,
                  "{count} monitored title ready to import",
                  "{count} monitored titles ready to import",
                )
              : tn(
                  result.imported,
                  "Imported {count} monitored title",
                  "Imported {count} monitored titles",
                )}
          </p>
          <div className="flex flex-wrap items-center gap-1.5">
            {result.created > 0 ? (
              <Badge variant="outline">{tn(result.created, "{count} new", "{count} new")}</Badge>
            ) : null}
            {result.updated > 0 ? (
              <Badge variant="outline">
                {tn(result.updated, "{count} updated", "{count} updated")}
              </Badge>
            ) : null}
            {result.episodes_imported > 0 ? (
              <Badge variant="outline">
                {tn(
                  result.episodes_monitored,
                  "{count} monitored episode",
                  "{count} monitored episodes",
                )}
              </Badge>
            ) : null}
            {result.queued > 0 ? (
              <Badge variant="outline">
                {tn(result.queued, "{count} queued", "{count} queued")}
              </Badge>
            ) : null}
          </div>
        </div>
        {result.skipped_unmonitored > 0 ? (
          <p className="text-xs text-fg-muted">
            {tn(
              result.skipped_unmonitored,
              "Skipped {count} unmonitored title",
              "Skipped {count} unmonitored titles",
            )}
          </p>
        ) : null}
        {result.skipped_missing_id > 0 ? (
          <p className="text-xs text-fg-muted">
            {tn(
              result.skipped_missing_id,
              "Skipped {count} title without a TMDB ID",
              "Skipped {count} titles without a TMDB ID",
            )}
          </p>
        ) : null}
        {visible.length > 0 ? (
          <ul className="divide-y divide-border rounded-md border border-border bg-bg-subtle">
            {visible.map((item) => (
              <li
                key={item.catalog_key}
                className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-sm text-fg"
              >
                <span className="flex items-center gap-2 min-w-0">
                  <Badge variant="outline">
                    {item.media_type === "show" ? t("TV shows") : t("Movies")}
                  </Badge>
                  <span className="truncate font-medium">
                    {item.year ? `${item.title} (${item.year})` : item.title}
                  </span>
                </span>
                <span className="flex items-center gap-1.5 text-xs text-fg-muted">
                  {item.media_type === "show" && (item.episodes_total ?? 0) > 0 ? (
                    <span>
                      {tn(
                        item.episodes_monitored ?? 0,
                        "{count} monitored episode",
                        "{count} monitored episodes",
                      )}
                    </span>
                  ) : null}
                  {!item.created ? (
                    <Badge variant="outline">{t("Already in library")}</Badge>
                  ) : null}
                </span>
              </li>
            ))}
          </ul>
        ) : null}
        {remaining > 0 ? (
          <p className="text-xs text-fg-muted">
            {tn(remaining, "And {count} more title", "And {count} more titles")}
          </p>
        ) : null}
      </div>
      {result.warnings?.length ? (
        <Alert variant="warning">
          <AlertTitle>{t("Worth knowing")}</AlertTitle>
          <AlertDescription>
            <ul className="mt-1 list-disc space-y-1 pl-5">
              {result.warnings.map((w) => (
                <li key={w}>{w}</li>
              ))}
            </ul>
          </AlertDescription>
        </Alert>
      ) : null}
    </div>
  );
}

/** One-way importer for monitored movies (Radarr) or shows and episodes (Sonarr). */
export function ArrLibraryImport({
  defaultType = "radarr",
  onImported,
}: {
  defaultType?: ArrSourceType;
  onImported?: (result: ArrImportResult) => void;
}) {
  const s = useArrLibraryImport({ defaultType, onImported });
  return (
    <div className="space-y-4">
      <ArrImportFields s={s} />
      <div className="flex flex-wrap gap-2">
        <ArrImportActionButtons s={s} />
      </div>
      <ArrImportResults result={s.result} />
    </div>
  );
}

/** Drawer wrapper for one-way Sonarr/Radarr import with sticky Cancel, Preview, and Import actions. */
export function ArrLibraryImportDrawer({
  open,
  onClose,
  defaultType = "radarr",
  initialSource = null,
  onImported,
}: {
  open: boolean;
  onClose: () => void;
  defaultType?: ArrSourceType;
  initialSource?: ArrSyncSource | null;
  onImported?: (result: ArrImportResult) => void;
}) {
  const s = useArrLibraryImport({ defaultType, onImported });

  useEffect(() => {
    if (open) {
      if (initialSource) {
        s.changeSourceType(initialSource.type);
        s.setURL(initialSource.url);
        s.setQualityProfile(initialSource.qualityProfile ?? "");
        s.setQueueSearch(initialSource.queueSearch ?? true);
        s.setOngoing(true);
        s.setIntervalMinutes(initialSource.intervalMinutes || 60);
      } else {
        s.changeSourceType(defaultType);
      }
    } else {
      s.resetCredentials();
    }
    // Only reset when the drawer opens/closes or target changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, defaultType, initialSource]);

  return (
    <Drawer
      open={open}
      onClose={() => {
        if (!s.busy) onClose();
      }}
      title={t("Import from Sonarr or Radarr")}
      description={t("Copy monitored titles into your library once. Your API key is never stored.")}
      size="lg"
      footer={
        <div className="flex flex-wrap items-center justify-end gap-2">
          <Button variant="ghost" onClick={onClose} disabled={s.busy}>
            {t("Cancel")}
          </Button>
          <ArrImportActionButtons s={s} />
        </div>
      }
    >
      <div className="space-y-4">
        <ArrImportFields s={s} />
        <ArrImportResults result={s.result} />
      </div>
    </Drawer>
  );
}

function formatArrSyncTime(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return d.toLocaleString();
}

function ArrConnectedCardDetails({
  source,
  status,
}: {
  source: ArrSyncSource;
  status?: ArrSyncSourceStatus;
}) {
  const syncTs = status?.last_success_at || status?.last_sync_at;
  const formattedTs = formatArrSyncTime(syncTs);
  const titleCount = status?.last_imported ?? status?.last_fetched ?? 0;
  const episodeCount = status?.last_episodes_imported ?? 0;

  return (
    <div className="space-y-1 text-xs text-fg-muted">
      <p className="truncate font-mono">{source.url}</p>
      {formattedTs ? (
        <p>
          {t("Last synced {time}", { time: formattedTs })}
          {" · "}
          {source.type === "sonarr" ? (
            <>
              {tn(titleCount, "{count} show", "{count} shows")}
              {episodeCount > 0 ? (
                <>
                  {" · "}
                  {tn(episodeCount, "{count} episode", "{count} episodes")}
                </>
              ) : null}
            </>
          ) : (
            tn(titleCount, "{count} movie", "{count} movies")
          )}
        </p>
      ) : (
        <p>{t("Not synced yet")}</p>
      )}
      {status?.last_error ? <p className="text-danger">{status.last_error}</p> : null}
    </div>
  );
}

/** Branded Sonarr and Radarr service cards: renders Connected service cards when configured, or one-way import cards otherwise. */
export function ArrLibraryImportCards({
  onImported,
}: {
  onImported?: (result: ArrImportResult) => void;
}) {
  const [drawerType, setDrawerType] = useState<ArrSourceType | null>(null);
  const [editSource, setEditSource] = useState<ArrSyncSource | null>(null);
  const [sources, setSources] = useState<ArrSyncSource[]>([]);
  const [statusMap, setStatusMap] = useState<Record<string, ArrSyncSourceStatus>>({});
  const [busyId, setBusyId] = useState<string | null>(null);

  const loadSync = useCallback(async () => {
    try {
      const res = await apiFetch<ArrSyncListResponse>("/library/arr/sync");
      setSources(Array.isArray(res.sources) ? res.sources : []);
      setStatusMap(res.status ?? {});
    } catch {
      // If the endpoint is unavailable (e.g. setup without store), fall back to import cards.
      setSources([]);
      setStatusMap({});
    }
  }, []);

  useEffect(() => {
    void loadSync();
  }, [loadSync]);

  async function testSource(source: ArrSyncSource) {
    setBusyId(source.id);
    try {
      const res = await apiFetch<ArrSyncTestResponse>(
        `/library/arr/sync/${encodeURIComponent(source.id)}/test`,
        { method: "POST" },
      );
      toast.success(
        source.type === "sonarr"
          ? tn(res.fetched, "Sonarr connected ({count} show)", "Sonarr connected ({count} shows)")
          : tn(
              res.fetched,
              "Radarr connected ({count} movie)",
              "Radarr connected ({count} movies)",
            ),
      );
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyId(null);
    }
  }

  async function runSync(source: ArrSyncSource) {
    setBusyId(source.id);
    try {
      const res = await apiFetch<ArrSyncRunResponse>(
        `/library/arr/sync/${encodeURIComponent(source.id)}/run`,
        { method: "POST" },
      );
      if (res.status) {
        setStatusMap((prev) => ({ ...prev, [source.id]: res.status! }));
      } else {
        void loadSync();
      }
      toast.success(
        source.type === "sonarr"
          ? tn(
              res.result.imported,
              "Synced {count} show from Sonarr",
              "Synced {count} shows from Sonarr",
            )
          : tn(
              res.result.imported,
              "Synced {count} movie from Radarr",
              "Synced {count} movies from Radarr",
            ),
      );
      onImported?.(res.result);
    } catch (err) {
      toast.error(errorMessage(err));
      void loadSync();
    } finally {
      setBusyId(null);
    }
  }

  async function toggleSource(source: ArrSyncSource, nextEnabled: boolean) {
    if (source.envManaged) return;
    setBusyId(source.id);
    try {
      const guiSources = sources
        .filter((item) => !item.envManaged)
        .map((item) => (item.id === source.id ? { ...item, enabled: nextEnabled } : item));
      await apiFetch("/library/arr/sync", {
        method: "PUT",
        body: JSON.stringify({ sources: guiSources }),
      });
      await loadSync();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusyId(null);
    }
  }

  function renderConnectedCard(source: ArrSyncSource) {
    const isSonarr = source.type === "sonarr";
    const appName = source.name?.trim() || (isSonarr ? "Sonarr" : "Radarr");
    const st = statusMap[source.id];
    const isBusy = busyId === source.id;

    return (
      <IntegrationAppCard
        key={source.id}
        identity={{ id: source.id, name: appName }}
        logo={isSonarr ? <Tv size={22} aria-hidden /> : <Film size={22} aria-hidden />}
        status={
          <>
            {st?.last_error ? (
              <Badge variant="destructive">{t("Sync error")}</Badge>
            ) : source.enabled ? (
              <Badge variant="success">{t("Connected")}</Badge>
            ) : (
              <Badge variant="secondary">{t("Off")}</Badge>
            )}
            {source.envManaged ? (
              <Badge variant="outline">{t("Configured via environment")}</Badge>
            ) : null}
          </>
        }
        description={
          isSonarr
            ? t("Syncs monitored TV shows and episodes from Sonarr into your library.")
            : t("Syncs monitored movies from Radarr into your library.")
        }
        details={<ArrConnectedCardDetails source={source} status={st} />}
        busy={isBusy}
        enabled={!source.envManaged ? source.enabled : undefined}
        onToggle={!source.envManaged ? (next) => void toggleSource(source, next) : undefined}
        configureLabel={!source.envManaged ? t("Edit") : undefined}
        onConfigure={
          !source.envManaged
            ? () => {
                setEditSource(source);
                setDrawerType(source.type);
              }
            : undefined
        }
        action={
          <div className="flex flex-wrap items-center gap-2">
            <Button
              variant="outline"
              size="sm"
              disabled={isBusy}
              onClick={() => void testSource(source)}
            >
              {t("Test")}
            </Button>
            <Button
              variant="outline"
              size="sm"
              disabled={isBusy}
              onClick={() => void runSync(source)}
            >
              {t("Sync now")}
            </Button>
          </div>
        }
      />
    );
  }

  const radarrSources = sources.filter((s) => s.type === "radarr");
  const sonarrSources = sources.filter((s) => s.type === "sonarr");
  const hasConnected = radarrSources.length > 0 || sonarrSources.length > 0;

  return (
    <section className="space-y-3">
      <SectionHeading
        title={t("Sonarr and Radarr")}
        description={
          hasConnected
            ? t("Connected Sonarr and Radarr instances syncing monitored titles into your library.")
            : t(
                "One-way migration for your monitored movies, shows, and episodes. No ongoing connection or API key is stored.",
              )
        }
      />
      <div className="grid gap-4 sm:grid-cols-2">
        {radarrSources.length > 0 ? (
          radarrSources.map(renderConnectedCard)
        ) : (
          <IntegrationAppCard
            identity={{ id: "arr-import-radarr", name: "Radarr" }}
            logo={<Film size={22} aria-hidden />}
            status={<Badge variant="outline">{t("One-way import")}</Badge>}
            description={t("Import monitored movies from a Radarr v3 server into your library.")}
            configureLabel={t("Import movies")}
            onConfigure={() => {
              setEditSource(null);
              setDrawerType("radarr");
            }}
          />
        )}
        {sonarrSources.length > 0 ? (
          sonarrSources.map(renderConnectedCard)
        ) : (
          <IntegrationAppCard
            identity={{ id: "arr-import-sonarr", name: "Sonarr" }}
            logo={<Tv size={22} aria-hidden />}
            status={<Badge variant="outline">{t("One-way import")}</Badge>}
            description={t(
              "Import monitored TV shows and episodes from a Sonarr v3 server into your library.",
            )}
            configureLabel={t("Import shows")}
            onConfigure={() => {
              setEditSource(null);
              setDrawerType("sonarr");
            }}
          />
        )}
      </div>
      <ArrLibraryImportDrawer
        open={drawerType !== null}
        defaultType={drawerType ?? "radarr"}
        initialSource={editSource}
        onClose={() => {
          setDrawerType(null);
          setEditSource(null);
        }}
        onImported={(res) => {
          void loadSync();
          onImported?.(res);
        }}
      />
    </section>
  );
}
