import { t } from "../../i18n";

/** The fields of a Usenet provider that decide its place in the tiers. */
export type Tiered = { id: string; priority: number; backfill: boolean; enabled: boolean };

/**
 * Display and request order: regular accounts before backfill accounts, then by
 * priority. Equal keys keep their saved order, so a shared tier never shuffles.
 */
export function sortTiers<T extends Tiered>(list: T[]): T[] {
  return list
    .map((p, i) => ({ p, i }))
    .sort(
      (a, b) =>
        Number(a.p.backfill) - Number(b.p.backfill) || a.p.priority - b.p.priority || a.i - b.i,
    )
    .map(({ p }) => p);
}

/** True when two or more enabled, non-backfill accounts share this one's priority. */
export function isPooled(p: Tiered, list: Tiered[]): boolean {
  if (p.backfill || !p.enabled) return false;
  return list.filter((o) => o.enabled && !o.backfill && o.priority === p.priority).length >= 2;
}

/** Row label: the account's actual priority, and whether it shares that tier. */
export function tierRole(p: Tiered, list: Tiered[], balanced: boolean): string {
  if (p.backfill) return t("Backfill");
  if (balanced) return t("Shares load");
  return isPooled(p, list)
    ? t("Priority {number} · Pooled", { number: p.priority })
    : t("Priority {number}", { number: p.priority });
}

/**
 * Priorities after `next` (the new row order) replaced `prev`, with `movedId`
 * the row the owner moved. Accounts that were not moved keep their priority, so
 * shared tiers survive a reorder instead of being renumbered 0, 1, 2, ...
 *
 * - When the moved account and everything it passed each hold a priority of
 *   their own (and none is fixed by the sources file), the priorities of that
 *   stretch swap places, like the old one-account-per-priority behaviour.
 * - Otherwise the moved account joins the tier of the account it was dropped
 *   next to (the one it moved onto) and takes its priority.
 */
export function reprioritize<T extends Tiered>(
  prev: T[],
  next: T[],
  movedId: string,
  locked: (id: string) => boolean = () => false,
): T[] {
  const from = prev.findIndex((p) => p.id === movedId);
  const to = next.findIndex((p) => p.id === movedId);
  if (from < 0 || to < 0 || from === to) return next;
  const lo = Math.min(from, to);
  const hi = Math.max(from, to);
  const stretch = prev.slice(lo, hi + 1);
  // Backfill accounts always follow regular ones; a move across that line is a no-op.
  if (stretch.some((p) => p.backfill !== stretch[0]!.backfill)) return prev;
  const alone = (p: T) => prev.filter((o) => o.priority === p.priority).length === 1;
  const swappable = stretch.every((p) => alone(p) && !locked(p.id));
  if (swappable) {
    const slots = stretch.map((p) => p.priority);
    return next.map((p, i) => (i >= lo && i <= hi ? { ...p, priority: slots[i - lo]! } : p));
  }
  // Moving up lands before the target; moving down lands after it.
  const target = next[to < from ? to + 1 : to - 1]!;
  return next.map((p) => (p.id === movedId ? { ...p, priority: target.priority } : p));
}

/** Priority for a new account: after every regular account, as its own tier. */
export function nextPriority(list: Tiered[]): number {
  return list.reduce((max, p) => (p.backfill ? max : Math.max(max, p.priority + 1)), 0);
}
