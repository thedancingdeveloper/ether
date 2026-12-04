import { Badge, Button, Input, Select, Switch, toast } from "@braedonsaunders/appkit-ui";
import { Plus } from "lucide-react";
import { useId, useState } from "react";
import { useNavigate, useSearchParams } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, MutationError } from "../../components/feedback";
import { Field, TestButton, type TestState } from "../../components/fields";
import { IntegrationTab } from "../../components/IntegrationTab";
import { IntegrationGroup } from "../../components/IntegrationGroup";
import { IntegrationAppCard } from "../../components/IntegrationAppCard";
import { IntegrationSetupFooter } from "../../components/IntegrationSetupFooter";
import { t, tn } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { useAsync, useInterval } from "../../lib/hooks";

type ArrKind = "radarr" | "sonarr";
interface DownloadClientSettings {
  etherUrl: string;
  completedPath: string;
  remotePath: string;
}
interface Connection {
  id: string;
  kind: ArrKind;
  name: string;
  url: string;
  apiKey: string;
  mode?: "readonly" | "full";
  webhookBaseUrl?: string;
  arrPath?: string;
  etherPath?: string;
  arrMountPath?: string;
  etherMountPath?: string;
  realFiles?: {
    reachable: number;
    unreachable: number;
    examplePath?: string;
    symlinkTarget?: boolean;
  };
  rootFolder?: string;
  qualityProfileId?: number;
  tagIds?: number[];
  monitor?: string;
  seasonFolder?: boolean;
  live?: boolean;
  lastEvent?: number;
  liveError?: string;
  readOnly?: boolean;
  disabled?: boolean;
  handleDownloads?: boolean;
  downloadClient?: Partial<DownloadClientSettings>;
  downloadStatus?: {
    registered: boolean;
    lastGrab?: number;
    lastError?: string;
    etherUrl?: string;
    folderPath?: string;
    folderState?: "visible" | "missing";
  };
  defaultCompletedFolder?: string;
  managedBy?: string;
}

type ArrDraft = Omit<
  Connection,
  | "live"
  | "lastEvent"
  | "liveError"
  | "realFiles"
  | "readOnly"
  | "downloadStatus"
  | "downloadClient"
  | "managedBy"
  | "defaultCompletedFolder"
> & { downloadClient: DownloadClientSettings };

const endpoint = "/arr-integrations";
const brands = { radarr: "Radarr", sonarr: "Sonarr" } as const;

export function useArrIntegrations() {
  const connections = useAsync((signal) => apiFetch<Connection[]>(endpoint, { signal }), []);
  useInterval(
    () => void connections.reload(),
    connections.data?.some(
      (row) =>
        row.mode === "full" ||
        row.arrPath ||
        row.downloadStatus?.registered ||
        row.downloadStatus?.lastError,
    )
      ? 30000
      : null,
  );
  return {
    connections,
    enabled: {
      radarr: connections.data?.some((row) => row.kind === "radarr" && !row.disabled),
      sonarr: connections.data?.some((row) => row.kind === "sonarr" && !row.disabled),
    },
  };
}

export function ArrIntegrations({
  tab,
  connections,
  enabled,
}: ReturnType<typeof useArrIntegrations> & { tab: ArrKind | "overview" }) {
  const navigate = useNavigate();
  const [query, setQuery] = useSearchParams();
  const [adding, setAdding] = useState<ArrKind | null>(null);
  const [busy, setBusy] = useState(false);
  const rowsOf = (kind: ArrKind) => connections.data?.filter((row) => row.kind === kind) ?? [];
  const isLocked = (kind: ArrKind) => rowsOf(kind).some((row) => row.readOnly);
  const selected =
    tab === "overview" ? undefined : rowsOf(tab).find((row) => row.id === query.get("arr"));
  const select = (id?: string) => {
    const next = new URLSearchParams(query);
    if (id) next.set("arr", id);
    else next.delete("arr");
    setQuery(next, { replace: true });
  };
  const close = () => {
    setAdding(null);
    if (query.has("arr")) select();
  };
  const changed = async () => {
    await connections.reload();
    close();
  };
  async function toggle(kind: ArrKind, next: boolean) {
    if (!connections.data || isLocked(kind)) return;
    if (next && rowsOf(kind).length === 0) {
      setAdding(kind);
      return;
    }
    setBusy(true);
    try {
      connections.setData(
        await apiFetch<Connection[]>(`${endpoint}/kind/${kind}`, {
          method: "PUT",
          body: JSON.stringify({ enabled: next }),
        }),
      );
      if (!next && tab === kind) navigate("/services/overview");
    } catch (error) {
      toast.error(t("Couldn't save the change"), { description: errorMessage(error) });
    } finally {
      setBusy(false);
    }
  }
  const editor =
    selected || adding ? (
      <ArrConnectionEditor
        key={selected?.id ?? adding}
        kind={selected?.kind ?? adding!}
        connection={selected}
        initialSetup={tab === "overview"}
        onClose={close}
        onChanged={changed}
      />
    ) : null;
  if (tab === "overview") {
    return (
      <>
        <IntegrationGroup
          title={t("Library sources")}
          footer={
            connections.error ? (
              <ErrorPanel error={connections.error} onRetry={() => void connections.reload()} />
            ) : null
          }
        >
          {(["radarr", "sonarr"] as const).map((kind) => (
            <IntegrationAppCard
              key={kind}
              identity={{ id: kind, name: brands[kind] }}
              description={t("Use {app} as a library source.", { app: brands[kind] })}
              enabled={enabled[kind]}
              busy={busy || connections.loading}
              disabled={isLocked(kind) || !!connections.error}
              configureDisabled={isLocked(kind) || !!connections.error}
              status={
                <Badge variant={enabled[kind] ? "success" : "secondary"}>
                  {enabled[kind] ? t("On") : t("Off")}
                </Badge>
              }
              details={isLocked(kind) ? <p>{t("From the server configuration")}</p> : undefined}
              onToggle={(next) => void toggle(kind, next)}
              configureHref={enabled[kind] ? `/services/${kind}` : undefined}
              onConfigure={() => void toggle(kind, true)}
              configureLabel={t(enabled[kind] ? "Manage {app}" : "Set up {app}", {
                app: brands[kind],
              })}
            />
          ))}
        </IntegrationGroup>
        {editor}
      </>
    );
  }
  return (
    <IntegrationTab
      id={tab}
      name={brands[tab]}
      enabled={!!enabled[tab]}
      onToggle={(next) => void toggle(tab, next)}
      disabled={busy || isLocked(tab)}
      toggleHelp={isLocked(tab) ? t("From the server configuration") : undefined}
    >
      <ul className="divide-y divide-border rounded-lg border border-border">
        {rowsOf(tab).map((row) => (
          <li key={row.id} className="flex flex-wrap items-center justify-between gap-3 p-4">
            <div className="min-w-0">
              <p className="font-medium [overflow-wrap:anywhere]">{row.name}</p>
              <p className="text-sm text-fg-muted [overflow-wrap:anywhere]">{row.url}</p>
              {row.mode === "full" && !row.disabled ? (
                <p className="text-sm text-fg-muted">
                  {row.liveError || (row.live ? t("Live updates: on") : t("Live updates: off"))}
                  {row.lastEvent
                    ? ` · ${t("Last event {time}", { time: new Date(row.lastEvent * 1000).toLocaleString() })}`
                    : ""}
                </p>
              ) : null}
              {row.arrPath ? (
                <p className="text-sm text-fg-muted [overflow-wrap:anywhere]">
                  {row.realFiles
                    ? t("Real files: {reachable} reachable / {unreachable} not reachable", {
                        reachable: row.realFiles.reachable,
                        unreachable: row.realFiles.unreachable,
                      })
                    : t("Real files: no files checked yet")}
                  {row.realFiles?.examplePath ? (
                    <>
                      {" "}
                      ·{" "}
                      {row.realFiles.symlinkTarget
                        ? t("Symlink target {path} is unreachable", {
                            path: row.realFiles.examplePath,
                          })
                        : t("Could not open {path}", { path: row.realFiles.examplePath })}
                    </>
                  ) : null}
                </p>
              ) : null}
            </div>
            <Button
              size="sm"
              variant="outline"
              aria-label={t("Manage {app}", { app: row.name })}
              onClick={() => {
                setAdding(null);
                select(row.id);
              }}
            >
              {row.readOnly ? t("View") : t("Manage")}
            </Button>
          </li>
        ))}
      </ul>
      {editor ?? (
        <Button size="sm" variant="outline" onClick={() => setAdding(tab)}>
          <Plus size={14} /> {t("Add {name}", { name: brands[tab] })}
        </Button>
      )}
    </IntegrationTab>
  );
}

function ArrConnectionEditor({
  kind,
  connection,
  initialSetup,
  onClose,
  onChanged,
}: {
  kind: ArrKind;
  connection?: Connection;
  initialSetup: boolean;
  onClose: () => void;
  onChanged: () => Promise<void>;
}) {
  const [draft, setDraft] = useState<ArrDraft>(() => ({
    id: connection?.id ?? "",
    kind,
    name: connection?.name ?? brands[kind],
    url: connection?.url ?? "",
    apiKey: connection?.apiKey ?? "",
    mode: connection?.mode ?? "readonly",
    handleDownloads: connection?.handleDownloads ?? true,
    downloadClient: {
      etherUrl: connection?.downloadClient?.etherUrl ?? "",
      completedPath: connection?.downloadClient?.completedPath ?? "",
      remotePath: connection?.downloadClient?.remotePath ?? "",
    },
    webhookBaseUrl: connection?.webhookBaseUrl,
    arrPath: connection?.arrPath,
    etherPath: connection?.etherPath,
    arrMountPath: connection?.arrMountPath,
    etherMountPath: connection?.etherMountPath,
    rootFolder: connection?.rootFolder,
    qualityProfileId: connection?.qualityProfileId,
    tagIds: connection?.tagIds,
    monitor: connection?.monitor,
    seasonFolder: connection?.seasonFolder,
  }));
  const [test, setTest] = useState<TestState>({ status: "idle" });
  const [busy, setBusy] = useState(false);
  const [removing, setRemoving] = useState(false);
  const [error, setError] = useState<unknown>();
  const fieldId = useId();
  const brand = brands[kind];
  const ready = Boolean(draft.name.trim() && draft.url.trim() && draft.apiKey.trim());
  const locked = busy || test.status === "running";
  const update = (fields: Partial<ArrDraft>) => setDraft((prev) => ({ ...prev, ...fields }));
  const edit = (field: "name" | "url" | "apiKey", value: string) => {
    setDraft((prev) => ({ ...prev, [field]: value }));
    setTest({ status: "idle" });
    setError(undefined);
  };
  const runTest = async () => {
    setTest({ status: "running" });
    try {
      const { count } = await apiFetch<{ count: number }>(`${endpoint}/test`, {
        method: "POST",
        body: JSON.stringify(draft),
      });
      setTest({
        status: "ok",
        message:
          kind === "radarr"
            ? tn(count, "{count} movie", "{count} movies")
            : tn(count, "{count} show", "{count} shows"),
      });
    } catch (e) {
      setTest({ status: "fail", message: errorMessage(e) });
    }
  };
  const save = async (remove = false) => {
    setBusy(true);
    setError(undefined);
    try {
      const path = connection ? `${endpoint}/${encodeURIComponent(connection.id)}` : endpoint;
      if (remove) {
        await apiFetch(path, { method: "DELETE" });
        await onChanged();
      } else {
        await apiFetch<Connection>(path, {
          method: connection ? "PUT" : "POST",
          body: JSON.stringify(draft),
        });
        await onChanged();
      }
      toast.success(
        remove
          ? t("Removed {name}", { name: draft.name })
          : t("Saved {name}", { name: draft.name }),
      );
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  };
  const title = connection ? `${brand} — ${connection.name}` : t("Add {name}", { name: brand });
  const footer = connection?.readOnly ? (
    <div className="flex justify-end">
      <Button variant="ghost" onClick={onClose}>
        {t("Close")}
      </Button>
    </div>
  ) : (
    <IntegrationSetupFooter
      onCancel={onClose}
      onSave={() => void save()}
      disabled={locked || removing}
      saveDisabled={!ready}
      saveLabel={initialSetup ? undefined : t("Save")}
    />
  );
  const fields = (
    <div className="space-y-3">
      {connection?.readOnly ? (
        <Badge variant="secondary">{t("From the server configuration")}</Badge>
      ) : null}
      <Field label={t("Connection mode")} htmlFor={`${fieldId}-mode`}>
        <ArrPicker
          id={`${fieldId}-mode`}
          value={draft.mode ?? "readonly"}
          options={[
            { value: "readonly", label: t("Read only") },
            { value: "full", label: t("Full integration") },
          ]}
          disabled={connection?.readOnly || locked}
          onChange={(mode) => update({ mode: mode === "full" ? "full" : "readonly" })}
        />
      </Field>
      <div className="grid gap-3 sm:grid-cols-3">
        <Field label={t("Name")} htmlFor={`${fieldId}-name`}>
          <Input
            id={`${fieldId}-name`}
            value={draft.name}
            disabled={connection?.readOnly || locked}
            onChange={(e) => edit("name", e.target.value)}
          />
        </Field>
        <Field label={t("Server URL")} htmlFor={`${fieldId}-url`}>
          <Input
            id={`${fieldId}-url`}
            type="url"
            value={draft.url}
            disabled={connection?.readOnly || locked}
            onChange={(e) => edit("url", e.target.value)}
          />
        </Field>
        <Field label={t("API key")} htmlFor={`${fieldId}-key`}>
          <Input
            id={`${fieldId}-key`}
            type="password"
            autoComplete="new-password"
            value={draft.apiKey}
            disabled={connection?.readOnly || locked}
            onChange={(e) => edit("apiKey", e.target.value)}
          />
        </Field>
      </div>
      {draft.mode === "full" ? (
        <DownloadClientFields
          id={fieldId}
          kind={kind}
          enabled={draft.handleDownloads ?? true}
          settings={draft.downloadClient}
          connection={connection}
          disabled={locked || Boolean(connection?.readOnly)}
          onToggle={(handleDownloads) => setDraft((prev) => ({ ...prev, handleDownloads }))}
          onChange={(key, value) =>
            setDraft((prev) => ({
              ...prev,
              downloadClient: { ...prev.downloadClient, [key]: value },
            }))
          }
        />
      ) : connection?.downloadStatus?.registered || connection?.downloadStatus?.lastError ? (
        <DownloadClientStatus status={connection.downloadStatus} />
      ) : null}
      <TestButton
        state={test}
        disabled={!ready || busy || removing}
        onTest={() => void runTest()}
      />
      <ArrSyncSettings
        draft={draft}
        update={update}
        disabled={locked || !!connection?.readOnly}
        ready={ready}
      />
      {error ? <MutationError error={error} /> : null}
      {connection && !connection.readOnly ? (
        <div className="border-t border-border pt-4">
          {removing ? (
            <div className="space-y-2">
              <p className="text-sm text-fg-muted">
                {t("Libraries using this connection will stop syncing.")}
              </p>
              <div className="flex gap-2">
                <Button
                  size="sm"
                  variant="ghost"
                  disabled={busy}
                  onClick={() => setRemoving(false)}
                >
                  {t("Cancel")}
                </Button>
                <Button
                  size="sm"
                  variant="destructive"
                  disabled={busy}
                  onClick={() => void save(true)}
                >
                  {t("Remove connection")}
                </Button>
              </div>
            </div>
          ) : (
            <Button size="sm" variant="outline" disabled={locked} onClick={() => setRemoving(true)}>
              {t("Remove connection")}
            </Button>
          )}
        </div>
      ) : null}
    </div>
  );
  return initialSetup ? (
    <Drawer open title={t("Set up {app}", { app: brand })} onClose={onClose} footer={footer}>
      {fields}
    </Drawer>
  ) : (
    <div className="space-y-4 rounded-lg border border-border p-4">
      <h3 className="font-semibold">{title}</h3>
      {fields}
      {footer}
    </div>
  );
}

interface ArrOption {
  id: number;
  name?: string;
  path?: string;
  label?: string;
}

function ArrSyncSettings({
  draft,
  update,
  disabled,
  ready,
}: {
  draft: ArrDraft;
  update: (fields: Partial<ArrDraft>) => void;
  disabled: boolean;
  ready: boolean;
}) {
  const fieldId = useId();
  const [options, setOptions] = useState<{
    roots: ArrOption[];
    profiles: ArrOption[];
    tags: ArrOption[];
  }>();
  const [optionsError, setOptionsError] = useState<unknown>();
  const [loading, setLoading] = useState(false);
  const optionKey = JSON.stringify([draft.url, draft.apiKey]);
  const [loadedKey, setLoadedKey] = useState("");
  const loaded = optionKey === loadedKey ? options : undefined;
  async function load() {
    setLoading(true);
    setOptionsError(undefined);
    try {
      const data = await apiFetch<NonNullable<typeof options>>(`${endpoint}/options`, {
        method: "POST",
        body: JSON.stringify(draft),
      });
      setOptions(data);
      setLoadedKey(optionKey);
    } catch (error) {
      setOptionsError(error);
    } finally {
      setLoading(false);
    }
  }
  const monitors = [
    { value: "all", label: t("All episodes") },
    { value: "future", label: t("Future episodes") },
    { value: "missing", label: t("Missing episodes") },
    { value: "existing", label: t("Existing episodes") },
    { value: "firstSeason", label: t("First season") },
    { value: "latestSeason", label: t("Latest season") },
    { value: "none", label: t("None") },
  ];
  return (
    <>
      <div className="grid gap-3 sm:grid-cols-2">
        <Field label={t("Path in {app}", { app: brands[draft.kind] })} htmlFor={`${fieldId}-arr`}>
          <Input
            id={`${fieldId}-arr`}
            value={draft.arrPath ?? ""}
            disabled={disabled}
            onChange={(e) => update({ arrPath: e.target.value })}
          />
        </Field>
        <Field label={t("Path in Ether")} htmlFor={`${fieldId}-ether`}>
          <Input
            id={`${fieldId}-ether`}
            value={draft.etherPath ?? ""}
            disabled={disabled}
            onChange={(e) => update({ etherPath: e.target.value })}
          />
        </Field>
      </div>
      {draft.arrPath || draft.etherPath || draft.arrMountPath || draft.etherMountPath ? (
        <div className="grid gap-3 sm:grid-cols-2">
          <Field
            label={t("Mount path in {app}", { app: brands[draft.kind] })}
            htmlFor={`${fieldId}-arr-mount`}
          >
            <Input
              id={`${fieldId}-arr-mount`}
              value={draft.arrMountPath ?? ""}
              disabled={disabled}
              onChange={(e) => update({ arrMountPath: e.target.value })}
              placeholder="/mnt/zurg"
            />
          </Field>
          <Field label={t("Mount path in Ether")} htmlFor={`${fieldId}-ether-mount`}>
            <Input
              id={`${fieldId}-ether-mount`}
              value={draft.etherMountPath ?? ""}
              disabled={disabled}
              onChange={(e) => update({ etherMountPath: e.target.value })}
              placeholder="/mnt/zurg"
            />
          </Field>
        </div>
      ) : null}
      {draft.mode === "full" ? (
        <>
          <Field label={t("Ether URL for live updates")} htmlFor={`${fieldId}-webhook`}>
            <Input
              id={`${fieldId}-webhook`}
              type="url"
              value={draft.webhookBaseUrl ?? ""}
              disabled={disabled}
              onChange={(e) => update({ webhookBaseUrl: e.target.value })}
            />
          </Field>
          <div className="space-y-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h4 className="text-sm font-medium">{t("Defaults for new titles")}</h4>
              <Button
                size="sm"
                variant="outline"
                disabled={!ready || loading}
                onClick={() => void load()}
              >
                {loading ? t("Loading…") : t("Load options")}
              </Button>
            </div>
            {optionsError ? <MutationError error={optionsError} /> : null}
            <div className="grid gap-3 sm:grid-cols-2">
              <Field label={t("Root folder")} htmlFor={`${fieldId}-root`}>
                <ArrPicker
                  id={`${fieldId}-root`}
                  value={draft.rootFolder ?? ""}
                  disabled={disabled || !loaded}
                  options={[
                    {
                      value: draft.rootFolder ?? "",
                      label: draft.rootFolder || t("Choose a folder"),
                    },
                    ...(loaded?.roots ?? [])
                      .filter((option) => option.path && option.path !== draft.rootFolder)
                      .map((option) => ({ value: option.path!, label: option.path! })),
                  ]}
                  onChange={(rootFolder) => update({ rootFolder })}
                />
              </Field>
              <Field label={t("Quality profile")} htmlFor={`${fieldId}-quality`}>
                <ArrPicker
                  id={`${fieldId}-quality`}
                  value={String(draft.qualityProfileId ?? 0)}
                  disabled={disabled || !loaded}
                  options={[
                    { value: "0", label: t("Choose a profile") },
                    ...(loaded?.profiles ?? []).map((option) => ({
                      value: String(option.id),
                      label: option.name ?? String(option.id),
                    })),
                    ...(!loaded && draft.qualityProfileId
                      ? [
                          {
                            value: String(draft.qualityProfileId),
                            label: String(draft.qualityProfileId),
                          },
                        ]
                      : []),
                  ]}
                  onChange={(value) => update({ qualityProfileId: Number(value) })}
                />
              </Field>
            </div>
            {loaded?.tags?.length ? (
              <fieldset className="flex flex-wrap gap-3" disabled={disabled}>
                <legend className="mb-1 text-sm font-medium">{t("Tags")}</legend>
                {loaded.tags
                  .filter((tag) => tag.label !== "ether")
                  .map((tag) => (
                    <label className="flex items-center gap-1.5 text-sm" key={tag.id}>
                      <input
                        type="checkbox"
                        checked={draft.tagIds?.includes(tag.id) ?? false}
                        onChange={(event) =>
                          update({
                            tagIds: event.target.checked
                              ? [...(draft.tagIds ?? []), tag.id]
                              : draft.tagIds?.filter((id) => id !== tag.id),
                          })
                        }
                      />
                      {tag.label}
                    </label>
                  ))}
              </fieldset>
            ) : null}
            {draft.kind === "sonarr" ? (
              <div className="grid gap-3 sm:grid-cols-2">
                <Field label={t("Monitor")} htmlFor={`${fieldId}-monitor`}>
                  <ArrPicker
                    id={`${fieldId}-monitor`}
                    value={draft.monitor ?? "all"}
                    disabled={disabled}
                    options={monitors}
                    onChange={(monitor) => update({ monitor })}
                  />
                </Field>
                <label className="flex items-center gap-2 self-end py-2 text-sm">
                  <input
                    type="checkbox"
                    checked={!!draft.seasonFolder}
                    disabled={disabled}
                    onChange={(event) => update({ seasonFolder: event.target.checked })}
                  />
                  {t("Use season folders")}
                </label>
              </div>
            ) : null}
          </div>
        </>
      ) : null}
    </>
  );
}

function ArrPicker({
  id,
  value,
  disabled,
  options,
  onChange,
}: {
  id: string;
  value: string;
  disabled: boolean;
  options: { value: string; label: string }[];
  onChange: (value: string) => void;
}) {
  return (
    <Select
      id={id}
      value={value}
      disabled={disabled}
      onChange={(event) => onChange(event.currentTarget.value)}
    >
      {options.map((option) => (
        <option key={option.value} value={option.value}>
          {option.label}
        </option>
      ))}
    </Select>
  );
}

function DownloadClientFields({
  id,
  kind,
  enabled,
  settings,
  connection,
  disabled,
  onToggle,
  onChange,
}: {
  id: string;
  kind: ArrKind;
  enabled: boolean;
  settings: DownloadClientSettings;
  connection?: Connection;
  disabled: boolean;
  onToggle: (enabled: boolean) => void;
  onChange: (key: keyof DownloadClientSettings, value: string) => void;
}) {
  const status = connection?.downloadStatus;
  const [changingAddress, setChangingAddress] = useState(false);
  const brand = brands[kind];
  const address = settings.etherUrl || status?.etherUrl;
  return (
    <div className="space-y-3 border-t border-border pt-4">
      <div className="flex items-start justify-between gap-4">
        <div>
          <label htmlFor={`${id}-download-client`} className="font-medium">
            {t("Ether handles downloads")}
          </label>
          <p className="text-sm text-fg-muted">
            {t("{app} chooses releases and Ether supplies stream links for it to import.", {
              app: brand,
            })}
          </p>
          {connection?.readOnly ? (
            <p className="text-sm text-fg-muted">
              {connection.managedBy === "ETHER_ARR_INTEGRATIONS"
                ? t("Set by the {variable} environment variable.", {
                    variable: connection.managedBy,
                  })
                : t("Set by the sources file")}
            </p>
          ) : null}
        </div>
        <Switch
          id={`${id}-download-client`}
          checked={enabled}
          disabled={disabled}
          onChange={(e) => onToggle(e.currentTarget.checked)}
        />
      </div>
      {connection ? <DownloadClientStatus status={status} /> : null}
      {enabled ? (
        <>
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
            <p className="break-all text-fg-muted">
              {address
                ? t("Ether address {address}", { address })
                : t("Ether will find its address when you save.")}
            </p>
            {!connection?.readOnly ? (
              <Button
                size="sm"
                variant="ghost"
                disabled={disabled}
                onClick={() => setChangingAddress((open) => !open)}
              >
                {changingAddress ? t("Done") : t("Change")}
              </Button>
            ) : null}
          </div>
          {changingAddress ? (
            <Field label={t("Ether address for the download client")} htmlFor={`${id}-etherUrl`}>
              <Input
                id={`${id}-etherUrl`}
                type="url"
                value={settings.etherUrl}
                placeholder={status?.etherUrl}
                disabled={disabled}
                onChange={(e) => onChange("etherUrl", e.currentTarget.value)}
              />
            </Field>
          ) : null}
          {status?.folderState === "visible" && status.folderPath ? (
            <p className="break-all text-sm text-fg-muted">
              {t("{app} sees this folder as {path}", { app: brand, path: status.folderPath })}{" "}
              <span className="text-success" aria-hidden="true">
                ✓
              </span>
            </p>
          ) : null}
          {status?.folderState === "missing" ? (
            <div className="space-y-2">
              <p className="text-sm text-fg-muted">
                {t(
                  "Share Ether’s completed folder with {app}, then enter the folder path it sees.",
                  { app: brand },
                )}
              </p>
              <Field
                label={t("Completed folder as {app} sees it", { app: brand })}
                htmlFor={`${id}-remotePath`}
              >
                <Input
                  id={`${id}-remotePath`}
                  value={settings.remotePath}
                  disabled={disabled}
                  onChange={(e) => onChange("remotePath", e.currentTarget.value)}
                />
              </Field>
            </div>
          ) : null}
          <details className="text-sm">
            <summary className="cursor-pointer text-fg-muted">{t("Advanced")}</summary>
            <div className="mt-3 space-y-3">
              <Field label={t("Completed folder in Ether")} htmlFor={`${id}-completedPath`}>
                <Input
                  id={`${id}-completedPath`}
                  value={settings.completedPath}
                  placeholder={connection?.defaultCompletedFolder}
                  disabled={disabled}
                  onChange={(e) => onChange("completedPath", e.currentTarget.value)}
                />
              </Field>
              {status?.folderState !== "missing" && settings.remotePath ? (
                <Field
                  label={t("Completed folder as {app} sees it", { app: brand })}
                  htmlFor={`${id}-remotePath`}
                >
                  <Input
                    id={`${id}-remotePath`}
                    value={settings.remotePath}
                    disabled={disabled}
                    onChange={(e) => onChange("remotePath", e.currentTarget.value)}
                  />
                </Field>
              ) : null}
            </div>
          </details>
        </>
      ) : null}
    </div>
  );
}

function DownloadClientStatus({ status }: { status: Connection["downloadStatus"] }) {
  return (
    <p className="text-sm text-fg-muted" role="status">
      {status?.registered ? t("Download client registered") : t("Download client not registered")}
      {status?.lastGrab
        ? ` · ${t("Last grab {time}", { time: new Date(status.lastGrab * 1000).toLocaleString() })}`
        : null}
      {status?.lastError ? ` · ${t("Last error")} — ${status.lastError}` : null}
    </p>
  );
}
