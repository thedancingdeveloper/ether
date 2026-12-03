import { Badge, Button, Input, toast } from "@braedonsaunders/appkit-ui";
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
import { useAsync } from "../../lib/hooks";

type ArrKind = "radarr" | "sonarr";
interface Connection {
  id: string;
  kind: ArrKind;
  name: string;
  url: string;
  apiKey: string;
  readOnly?: boolean;
  disabled?: boolean;
}

const endpoint = "/arr-integrations";
const brands = { radarr: "Radarr", sonarr: "Sonarr" } as const;

export function useArrIntegrations() {
  const connections = useAsync((signal) => apiFetch<Connection[]>(endpoint, { signal }), []);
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
  const [draft, setDraft] = useState(() => ({
    id: connection?.id ?? "",
    kind,
    name: connection?.name ?? brands[kind],
    url: connection?.url ?? "",
    apiKey: connection?.apiKey ?? "",
  }));
  const [test, setTest] = useState<TestState>({ status: "idle" });
  const [busy, setBusy] = useState(false);
  const [removing, setRemoving] = useState(false);
  const [error, setError] = useState<unknown>();
  const fieldId = useId();
  const brand = brands[kind];
  const ready = Boolean(draft.name.trim() && draft.url.trim() && draft.apiKey.trim());
  const locked = busy || test.status === "running";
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
    <div className="space-y-4">
      {connection?.readOnly ? (
        <Badge variant="secondary">{t("From the server configuration")}</Badge>
      ) : null}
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
      <TestButton
        state={test}
        disabled={!ready || busy || removing}
        onTest={() => void runTest()}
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
