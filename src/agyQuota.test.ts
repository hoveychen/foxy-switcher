// Run: node --test src/agyQuota.test.ts
import { test } from "node:test";
import assert from "node:assert/strict";
import { agyUsageBars, agyWindowToUsage } from "./agyQuota.ts";

const tr = (k: string) => k;

test("remaining fraction becomes utilization", () => {
  assert.equal(agyWindowToUsage({ remaining_fraction: 0.95216346 }).utilization, 4.783654);
  assert.equal(agyWindowToUsage({ remaining_fraction: 0, resets_at: "x" }).utilization, 100);
  assert.equal(agyWindowToUsage({ remaining_fraction: 1 }).resets_at, "");
});

// Shape from server/agy/testdata/quota_summary.json: Gemini weekly exhausted,
// so Gemini 5h is disabled with remaining 1; Claude/GPT 5h unused.
test("both groups render; disabled window is neither 0% nor 100%", () => {
  const bars = agyUsageBars(
    {
      agy_quota: {
        gemini: {
          name: "Gemini Models",
          five_hour: { remaining_fraction: 1, resets_at: "2026-12-04T16:45:28Z", disabled: true },
          weekly: { remaining_fraction: 0, resets_at: "2026-12-08T06:16:37Z" },
        },
        third_party: {
          name: "Claude and GPT models",
          five_hour: { remaining_fraction: 1 },
          weekly: { remaining_fraction: 0.95216346, resets_at: "2026-12-09T05:08:27Z" },
        },
      },
    },
    tr,
  );
  assert.deepEqual(
    bars.map((b) => b.key),
    ["agy:gemini:five_hour", "agy:gemini:weekly", "agy:third_party:five_hour", "agy:third_party:weekly"],
  );
  assert.equal(bars[0].disabled, true);
  assert.equal(bars[0].win, undefined);
  assert.equal(bars[1].win?.utilization, 100);
  assert.equal(bars[2].win?.utilization, 0);
  assert.equal(bars[2].win?.resets_at, "");
  // Only Gemini windows carry switching thresholds.
  assert.deepEqual(bars.map((b) => b.threshold_slot), ["five_hour", "seven_day", undefined, undefined]);
  assert.equal(bars[0].label, "accounts.agy.group.gemini · 5h");
});

test("no quota yet still lists four empty bars", () => {
  const bars = agyUsageBars({}, tr);
  assert.equal(bars.length, 4);
  assert.ok(bars.every((b) => b.win === undefined && !b.disabled));
});
