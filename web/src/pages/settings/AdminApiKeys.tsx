import { Badge, Button, Input, toast } from "@braedonsaunders/appkit-ui";
import { useId, useState } from "react";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { Field } from "../../components/fields";
import { Section } from "../../components/layout";
import { t } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";

export type AdminTokenInfo = {
  id: number;
  name: string;
  prefix: string;
  scope: "admin" | "read" | string;
  createdAt: string;
  lastUsed?: string;
  expiresAt?: string;
};

type CreateAdminTokenResponse = {
  token: string;
  tokenInfo: AdminTokenInfo;
};

function formatDate(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleDateString();
}

/** Generate, copy once, list, and revoke scoped admin API keys. */
export function AdminApiKeys() {
  const id = useId();
  const tokens = useAsync((signal) => apiFetch<AdminTokenInfo[]>("/admin/tokens", { signal }), []);
  const [name, setName] = useState("");
  const [scope, setScope] = useState<"admin" | "read">("admin");
  const [expiresInDays, setExpiresInDays] = useState<number>(0);
  const [busy, setBusy] = useState(false);
  const [revokingId, setRevokingId] = useState<number | null>(null);
  const [createdToken, setCreatedToken] = useState<string | null>(null);
  const [error, setError] = useState("");

  const create = async () => {
    const trimmed = name.trim();
    if (!trimmed) return;
    setBusy(true);
    setError("");
    try {
      const payload: { name: string; scope: "admin" | "read"; expiresInDays?: number } = {
        name: trimmed,
        scope,
      };
      if (expiresInDays > 0) {
        payload.expiresInDays = expiresInDays;
      }
      const res = await apiFetch<CreateAdminTokenResponse>("/admin/tokens", {
        method: "POST",
        body: JSON.stringify(payload),
      });
      setCreatedToken(res.token);
      setName("");
      toast.success(t("Admin API key created"));
      await tokens.reload();
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const revoke = async (tokenId: number) => {
    setRevokingId(tokenId);
    setError("");
    try {
      await apiFetch(`/admin/tokens/${tokenId}`, { method: "DELETE" });
      toast.success(t("Admin API key revoked"));
      await tokens.reload();
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setRevokingId(null);
    }
  };

  const copyToken = async () => {
    if (!createdToken) return;
    try {
      await navigator.clipboard.writeText(createdToken);
      toast.success(t("API key copied"));
    } catch {
      toast.error(t("Could not copy API key"));
    }
  };

  return (
    <Section
      title={t("Admin API keys")}
      description={t(
        "Create bearer tokens for automation and scripts to access the Ether admin API.",
      )}
    >
      <div className="space-y-4">
        {createdToken ? (
          <div
            role="status"
            className="space-y-2 rounded-md border border-border bg-surface p-3 text-sm"
          >
            <p className="font-medium text-fg">
              {t("Copy this key now. You will not be able to see it again.")}
            </p>
            <div className="flex flex-wrap items-center gap-2">
              <code className="break-all rounded bg-canvas px-2 py-1 font-mono text-xs text-fg">
                {createdToken}
              </code>
              <Button size="sm" variant="outline" onClick={() => void copyToken()}>
                {t("Copy")}
              </Button>
              <Button size="sm" variant="ghost" onClick={() => setCreatedToken(null)}>
                {t("Dismiss")}
              </Button>
            </div>
          </div>
        ) : null}

        <div className="grid gap-3 sm:grid-cols-3">
          <Field label={t("Key name")} htmlFor={`${id}-name`}>
            <Input
              id={`${id}-name`}
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder={t("For example, CI or backup script")}
            />
          </Field>
          <Field label={t("Scope")} htmlFor={`${id}-scope`}>
            <select
              id={`${id}-scope`}
              value={scope}
              onChange={(e) => setScope(e.target.value === "read" ? "read" : "admin")}
              className="h-9 w-full rounded-md border border-border bg-surface px-3 text-sm text-fg"
            >
              <option value="admin">{t("Full admin")}</option>
              <option value="read">{t("Read-only")}</option>
            </select>
          </Field>
          <Field label={t("Expiration")} htmlFor={`${id}-expires`}>
            <select
              id={`${id}-expires`}
              value={String(expiresInDays)}
              onChange={(e) => setExpiresInDays(Number(e.target.value))}
              className="h-9 w-full rounded-md border border-border bg-surface px-3 text-sm text-fg"
            >
              <option value="0">{t("No expiration")}</option>
              <option value="30">{t("30 days")}</option>
              <option value="90">{t("90 days")}</option>
              <option value="365">{t("1 year")}</option>
            </select>
          </Field>
        </div>

        <div>
          <Button disabled={busy || !name.trim()} onClick={() => void create()}>
            {t("Generate key")}
          </Button>
        </div>

        {error ? (
          <p role="alert" className="text-sm text-danger">
            {error}
          </p>
        ) : null}

        {tokens.error && !tokens.data ? (
          <ErrorPanel error={tokens.error} onRetry={() => void tokens.reload()} />
        ) : !tokens.data ? (
          <LoadingRows rows={2} />
        ) : tokens.data.length === 0 ? (
          <p className="text-sm text-fg-muted">{t("No admin API keys yet.")}</p>
        ) : (
          <ul className="divide-y divide-border rounded-md border border-border">
            {tokens.data.map((item) => (
              <li
                key={item.id}
                className="flex flex-wrap items-center justify-between gap-3 px-3 py-2.5 text-sm"
              >
                <div className="space-y-0.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-medium text-fg">{item.name}</span>
                    <code className="text-xs text-fg-muted">{item.prefix}…</code>
                    <Badge variant={item.scope === "read" ? "secondary" : "default"}>
                      {item.scope === "read" ? t("Read-only") : t("Full admin")}
                    </Badge>
                  </div>
                  <p className="text-xs text-fg-muted">
                    {item.lastUsed
                      ? t("Last used {date}", { date: formatDate(item.lastUsed) })
                      : t("Never used")}
                    {" · "}
                    {item.expiresAt
                      ? t("Expires {date}", { date: formatDate(item.expiresAt) })
                      : t("No expiration")}
                  </p>
                </div>
                <Button
                  size="sm"
                  variant="outline"
                  disabled={revokingId === item.id}
                  onClick={() => void revoke(item.id)}
                >
                  {t("Revoke")}
                </Button>
              </li>
            ))}
          </ul>
        )}
      </div>
    </Section>
  );
}
