// agy (Antigravity CLI) quota helpers. Pure: no runtime imports, so
// agyQuota.test.ts runs under plain `node --test`.
import type { UsageWindow } from "./api.ts";

// agy (Antigravity CLI) quota as foxy stores it: two model groups, each with a
// 5h and a weekly window. Google reports REMAINING fractions, not usage.
export interface AgyQuotaWindow {
  remaining_fraction: number; // 0–1
  // RFC3339; absent when the window has not been used yet.
  resets_at?: string;
  // The server says this window does not currently apply (e.g. Gemini's 5h
  // window once the weekly limit is hit). Neither 0% nor 100% — render as N/A.
  disabled?: boolean;
}

export interface AgyQuotaGroup {
  name: string;
  five_hour?: AgyQuotaWindow;
  weekly?: AgyQuotaWindow;
}

export interface AgyQuota {
  gemini?: AgyQuotaGroup;
  third_party?: AgyQuotaGroup;
}

export interface AgyUsageBar {
  key: string;
  label: string;
  // Utilization view (100 − remaining) so it renders like every other bar.
  // undefined = no data for this window.
  win: UsageWindow | undefined;
  // The window is reported but does not currently apply.
  disabled: boolean;
  // Only the Gemini group drives switching; its windows are what the
  // five_hour / seven_day thresholds act on.
  threshold_slot?: "five_hour" | "seven_day";
}

// agyWindowToUsage converts one remaining-fraction window into the shared
// utilization shape. An unused window (no resets_at) still has a meaningful
// fill — 0% used — it just has no reset countdown.
export function agyWindowToUsage(w: AgyQuotaWindow): UsageWindow {
  const used = (1 - Math.max(0, Math.min(1, w.remaining_fraction))) * 100;
  return { utilization: Math.round(used * 1e6) / 1e6, resets_at: w.resets_at ?? "" };
}

// agyUsageBars flattens an agy account's quota into four bars: Gemini 5h /
// weekly, then Claude/GPT 5h / weekly. Both groups are always listed so the
// card shape stays stable; a group the server didn't return shows "no data".
export function agyUsageBars(
  account: { agy_quota?: AgyQuota },
  translate: (key: string) => string,
): AgyUsageBar[] {
  const groups: Array<{
    id: "gemini" | "third_party";
    labelKey: string;
    group: AgyQuotaGroup | undefined;
    slots: boolean;
  }> = [
    { id: "gemini", labelKey: "accounts.agy.group.gemini", group: account.agy_quota?.gemini, slots: true },
    { id: "third_party", labelKey: "accounts.agy.group.third_party", group: account.agy_quota?.third_party, slots: false },
  ];
  return groups.flatMap(({ id, labelKey, group, slots }) => {
    const name = translate(labelKey);
    return ([
      ["five_hour", "5h", group?.five_hour],
      ["weekly", "7d", group?.weekly],
    ] as const).map(([slot, dur, w]) => ({
      key: `agy:${id}:${slot}`,
      label: `${name} · ${dur}`,
      win: w && !w.disabled ? agyWindowToUsage(w) : undefined,
      disabled: !!w?.disabled,
      threshold_slot: slots ? (slot === "five_hour" ? "five_hour" : "seven_day") : undefined,
    }));
  });
}
