import { DashboardPanel } from "@braedonsaunders/appkit-dashboard/primitives";
import { Upload } from "lucide-react";
import { getLocale, t } from "../../i18n";
import { fixed, formatBitrate, formatNumber } from "../../lib/format";
import type { UploadBudgetStatus } from "../../lib/types";

function rate(kbps: number): string {
  return formatBitrate(kbps * 1000);
}

export function configuredUploadBudgetLabel(kbps: number): string {
  return t("Upload budget {rate} (configured)", { rate: rate(kbps) });
}

export function uploadBudgetUsage(status: UploadBudgetStatus): string {
  const sources = status.etherRemoteKbps > 0 ? ["Ether"] : [];
  for (const server of status.otherServers ?? []) {
    if (server.bandwidthKbps > 0 && server.name) sources.push(server.name);
  }
  return sources.length
    ? t("{used} of {total} in use by {sources}", {
        used: rate(status.totalUsedKbps),
        total: rate(status.usableKbps),
        sources: new Intl.ListFormat(getLocale()).format(sources),
      })
    : "";
}

export function UploadBudgetPanel({ status }: { status?: UploadBudgetStatus }) {
  if (!status || !(status.overrideKbps || status.measuredKbps)) return null;
  return (
    <DashboardPanel title={t("Upload budget")} icon={<Upload size={16} />}>
      <div className="space-y-1 text-sm">
        {status.overrideKbps > 0 ? (
          <p className="font-medium">{configuredUploadBudgetLabel(status.overrideKbps)}</p>
        ) : null}
        {status.budgetCappedStreams > 0 ? (
          <p className="font-medium text-info">
            {t("Streams limited by the upload budget")}{" "}
            <span className="tabular-nums">{formatNumber(status.budgetCappedStreams)}</span>
          </p>
        ) : null}
        {status.overrideKbps > 0 && status.totalUsedKbps > 0 ? (
          <p className="break-words text-fg-muted">{uploadBudgetUsage(status)}</p>
        ) : null}
        {status.measuredKbps > 0 ? (
          <p className="text-fg-muted">
            {t("Seen at least {rate} of upload traffic", {
              rate: t("{rate} Mbps", {
                rate: fixed(Math.floor(status.measuredKbps / 100) / 10, 1),
              }),
            })}
          </p>
        ) : null}
      </div>
    </DashboardPanel>
  );
}
