import { Button, Input, SearchSelect, toast } from "@braedonsaunders/appkit-ui";
import { useState, type FormEvent } from "react";
import { t } from "../i18n";
import type { PluginDetail } from "../pages/plugins/types";
import { api, apiFetch, ApiError } from "../lib/api";
import { useAsync } from "../lib/hooks";
import type { EtherConfig, ProxyRule, ProxyRuleEdit } from "../lib/types";
import { SettingsRow } from "./SettingsRow";

const rulePath = (host: string) => `outbound.rules.${host}`;

export function proxyAddress(proxy: string) {
  if (proxy === "direct" || !proxy) return t("Direct");
  return proxy.replace(/(:\/\/)[^/]*@/, "$1");
}

function ruleError(error: unknown) {
  const field = error instanceof ApiError ? error.fields?.[0]?.field : "";
  if (field === "host") {
    return error instanceof ApiError &&
      error.fields?.[0]?.message === "a rule already exists for this host"
      ? t("A rule already exists for this host.")
      : t("Enter a hostname or a domain starting with a dot.");
  }
  if (field === "proxy")
    return t("Enter direct or an http://, https://, or socks5:// proxy with a host and port.");
  if (field?.startsWith("outbound.rules.")) return t("This proxy rule is locked.");
  return t("Could not save the proxy rule.");
}

export function ProxyRules({
  rules,
  locked,
  environment,
  onSaved,
}: {
  rules: ProxyRule[];
  locked: string[];
  environment: Record<string, string>;
  onSaved: (config: EtherConfig) => void;
}) {
  const [editing, setEditing] = useState<ProxyRule | null>(null);
  const [host, setHost] = useState("");
  const [proxy, setProxy] = useState("");
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  const open = (rule: ProxyRule) => {
    setEditing(rule);
    setHost(rule.host);
    setProxy(rule.proxy);
    setError("");
  };
  const save = async (edit: ProxyRuleEdit) => {
    setSaving(true);
    setError("");
    try {
      onSaved(await api.saveProxyRule(edit));
      setEditing(null);
      toast.success(t("Saved"));
    } catch (e) {
      setError(ruleError(e));
    } finally {
      setSaving(false);
    }
  };
  return (
    <div className="space-y-3 border-t border-border p-4" data-setting="proxy-rules">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 className="text-sm font-medium">{t("Proxy rules")}</h3>
          <p className="text-xs text-fg-muted">
            {t(
              "Choose a connection for a host. Start a domain with a dot to include its subdomains.",
            )}
          </p>
        </div>
        <Button
          size="sm"
          variant="outline"
          disabled={saving || !!editing}
          onClick={() => open({ host: "", proxy: "" })}
        >
          {t("Add rule")}
        </Button>
      </div>
      {rules.length > 0 && (
        <ul className="divide-y divide-border rounded-lg border border-border">
          {rules.map((rule) => {
            const path = rulePath(rule.host);
            const isLocked = locked.includes(path);
            return (
              <li
                key={rule.host}
                className="flex flex-wrap items-center justify-between gap-2 px-3 py-2"
              >
                <div className="min-w-0 break-all">
                  <div className="text-sm font-medium">{rule.host}</div>
                  <div className="text-xs text-fg-muted">
                    {proxyAddress(rule.proxy)}
                    {rule.proxy.includes("://xxxxx:xxxxx@") ? " · ••••" : ""}
                  </div>
                </div>
                {isLocked ? (
                  <span className="text-xs text-fg-muted">
                    {environment[path]
                      ? t("Set by the environment")
                      : t("Fixed by operator policy")}
                  </span>
                ) : (
                  <div className="flex gap-2">
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={saving || !!editing}
                      onClick={() => open(rule)}
                    >
                      {t("Edit")}
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={saving || !!editing}
                      onClick={() => void save({ host: rule.host, remove: true })}
                    >
                      {t("Remove")}
                    </Button>
                  </div>
                )}
              </li>
            );
          })}
        </ul>
      )}
      {editing && (
        <form
          className="flex flex-wrap items-end gap-2"
          onSubmit={(e) => {
            e.preventDefault();
            void save({ host, proxy, previousHost: editing.host });
          }}
        >
          <label className="min-w-40 flex-1 text-sm">
            {t("Host")}
            <Input
              className="mt-1"
              value={host}
              placeholder="torrentio.strem.fun"
              spellCheck={false}
              onChange={(e) => setHost(e.target.value)}
            />
          </label>
          <label className="min-w-48 flex-1 text-sm">
            {t("Proxy URL or direct")}
            <Input
              type="password"
              autoComplete="new-password"
              className="mt-1"
              value={proxy}
              placeholder="http://broker:8888"
              onChange={(e) => setProxy(e.target.value)}
            />
          </label>
          <Button size="sm" type="submit" disabled={saving}>
            {t("Save rule")}
          </Button>
          <Button
            size="sm"
            type="button"
            variant="ghost"
            disabled={saving}
            onClick={() => {
              setEditing(null);
              setError("");
            }}
          >
            {t("Cancel")}
          </Button>
        </form>
      )}
      {error && (
        <p role="alert" className="text-sm text-danger">
          {error}
        </p>
      )}
    </div>
  );
}

const routeLabel = (route: string) => {
  switch (route) {
    case "indexers":
      return t("Indexers");
    case "remoteStremio":
    case "stremio":
      return t("Stremio");
    case "debrid":
      return t("Debrid");
    case "usenet":
      return t("Usenet");
    case "liveTV":
      return t("Live TV");
    case "metadata":
      return t("Metadata");
    default:
      return t("Plugins");
  }
};

/** Receive source URLs locally and send only the hostname, scheme and port. */
function sourceTarget(address?: string) {
  let target: URL;
  try {
    if (!address) return null;
    const raw = address.replace(/^stremio:\/\//i, "https://");
    target = new URL(raw.includes("://") ? raw : `https://${raw}`);
  } catch {
    return null;
  }
  if (!["http:", "https:", "nntp:", "nntps:"].includes(target.protocol)) return null;
  if (!target.hostname) return null;
  const host = target.hostname.replace(/^\[|\]$/g, "").replace(/\.$/, "");
  const scheme = target.protocol.slice(0, -1);
  return { host, scheme, port: target.port };
}

export const sourceHost = (address?: string) => sourceTarget(address)?.host;

export function SourceConnection({ address, route }: { address?: string; route: string }) {
  const target = sourceTarget(address);
  return (
    target && (
      <Connection
        key={`${route}/${target.scheme}/${target.host}/${target.port}`}
        {...target}
        route={route}
      />
    )
  );
}

export function PluginConnections({
  pluginId,
  detail,
}: {
  pluginId: string;
  detail?: PluginDetail;
}) {
  const info = useAsync(
    (signal) =>
      detail
        ? Promise.resolve(detail)
        : apiFetch<PluginDetail>(`/plugins/${encodeURIComponent(pluginId)}`, { signal }),
    [pluginId, detail],
  );
  const plugin = detail ?? info.data;
  if (!plugin) return null;
  const endpoint = plugin.connectionEndpoint || (plugin.stremioOnly ? plugin.host : "");
  const hosts = new Set([
    ...(plugin.privacy?.declaredHosts ?? []),
    ...Object.keys(plugin.privacy?.observedHosts ?? {}),
  ]);
  return (
    <>
      {endpoint && (
        <SourceConnection
          address={endpoint}
          route={plugin.stremioOnly ? "remoteStremio" : "remotePlugin"}
        />
      )}
      {[...hosts]
        .filter((host) => !host.includes("*") && sourceHost(host) !== sourceHost(endpoint))
        .map((host) => (
          <SourceConnection key={host} address={host} route="plugins" />
        ))}
    </>
  );
}

function Connection(target: { host: string; route: string; scheme: string; port: string }) {
  const info = useAsync(async (signal) => {
    const [connection, config] = await Promise.all([
      api.outboundConnection(target, signal),
      api.getSection<EtherConfig["outbound"]>("outbound"),
    ]);
    return { connection, outbound: config.value };
  }, []);
  const [custom, setCustom] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const save = async (edit: Omit<ProxyRuleEdit, "host">) => {
    setSaving(true);
    setError("");
    try {
      await api.saveProxyRule({ host: target.host, previousHost: target.host, ...edit });
      await info.reload();
      setCustom(null);
      toast.success(t("Saved"));
    } catch (e) {
      setError(ruleError(e));
    } finally {
      setSaving(false);
    }
  };

  if (info.error)
    return (
      <SettingsRow title={t("Connection")} description={t("Could not load the connection.")} />
    );
  if (!info.data) return <SettingsRow title={t("Connection")} description={t("Loading…")} />;
  const { connection, outbound } = info.data;
  const reason = connection.rule
    ? t("Rule: {host}", { host: connection.rule })
    : t("Route: {route}", { route: routeLabel(target.route) });
  const status = connection.unavailable ? t("Proxy unavailable") : proxyAddress(connection.proxy);
  const options = [
    { value: "default", label: t("Default") },
    { value: "direct", label: t("Direct") },
    ...(outbound?.url
      ? [
          {
            value: "route",
            label: t("Route proxy · {proxy}", { proxy: proxyAddress(outbound.url) }),
          },
        ]
      : []),
    ...(outbound?.rules ?? []).flatMap((rule) =>
      rule.proxy !== "direct" && rule.host !== target.host
        ? [{ value: `rule:${rule.host}`, label: `${proxyAddress(rule.proxy)} · ${rule.host}` }]
        : [],
    ),
    { value: "new", label: t("New proxy URL…") },
  ];
  const saveCustom = (e: FormEvent) => {
    e.preventDefault();
    if (custom !== null) void save({ proxy: custom });
  };
  return (
    <div>
      <SettingsRow
        title={t("Connection")}
        description={`${target.host} · ${status} · ${reason}`}
        control={
          connection.locked ? (
            <span className="text-xs text-fg-muted">
              {connection.locked === "policy"
                ? t("Fixed by operator policy")
                : t("Set by the environment")}
            </span>
          ) : custom !== null ? (
            <form className="flex flex-wrap items-center justify-end gap-2" onSubmit={saveCustom}>
              <Input
                type="password"
                autoComplete="new-password"
                aria-label={t("Proxy URL")}
                value={custom}
                onChange={(e) => setCustom(e.target.value)}
              />
              <Button size="sm" type="submit" disabled={saving}>
                {t("Save")}
              </Button>
              <Button
                size="sm"
                type="button"
                variant="ghost"
                onClick={() => {
                  setCustom(null);
                  setError("");
                }}
              >
                {t("Cancel")}
              </Button>
            </form>
          ) : (
            <SearchSelect
              ariaLabel={t("Connection")}
              value=""
              placeholder={t("Change connection")}
              searchable={false}
              options={options}
              disabled={saving}
              onChange={(value) => {
                if (value === "new") setCustom("");
                else if (value === "default") void save({ remove: true });
                else if (value === "direct") void save({ proxy: "direct" });
                else if (value === "route") void save({ fromRoute: true });
                else if (value.startsWith("rule:")) void save({ fromRule: value.slice(5) });
              }}
            />
          )
        }
      />
      {error && (
        <p role="alert" className="px-4 pb-2 text-sm text-danger">
          {error}
        </p>
      )}
    </div>
  );
}
