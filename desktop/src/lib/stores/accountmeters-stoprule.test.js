import { describe, expect, it } from "vitest";
import { accountGroups, modelTotalWindows, providerTotals } from "./accountmeters.svelte.js";

describe("providerTotals with account stop rules", () => {
  const now = Date.parse("2026-12-05T23:00:00Z");
  const resets = "2026-12-06T03:00:00Z";
  const accounts = [{ kind: "claude-code", id: "", name: "Claude 1", signed_in: true }];
  const byKind = {
    "claude-code": {
      read_at: "2026-12-05T22:59:00Z",
      windows: [
        { name: "5h", used: 40, resets_at: resets }, // 60% left
        { name: "Weekly", used: 50, resets_at: resets }, // 50% left
      ],
    },
  };

  it("deducts the stop-rule floor without double-deducting past fallback", () => {
    const withStopOnly = providerTotals({
      accounts,
      byKind,
      stopRules: { "claude-code": { five_hour: 20, weekly: 10, mode: "any" } },
      now,
    });
    // Single account, so the raw sums equal the usable parts.
    // 5h: 60 - 20 = 40
    // Weekly: 50 - 10 = 40
    expect(withStopOnly[0].parts[0].left).toBe(40);
    expect(withStopOnly[0].parts[1].left).toBe(40);

    // Fallback holds back 25% (move_at_percent = 75). Larger than stop rule (20% / 10%),
    // so effective hold-back stays 25% rather than 25% + 20%.
    const withFallback = providerTotals({
      accounts,
      byKind,
      fallbackOrder: {
        on: true,
        blocks: [{ type: "use", keep_model: true, kind: "claude-code", account: "", move_at_percent: 75 }],
      },
      stopRules: { "claude-code": { five_hour: 20, weekly: 10, mode: "any" } },
      now,
    });
    // 5h: 60 - 25 = 35
    // Weekly: 50 - 25 = 25
    expect(withFallback[0].parts[0].left).toBe(35);
    expect(withFallback[0].parts[1].left).toBe(25);
  });

  it("only deducts under All mode once the other configured limits are at or below their floor", () => {
    const notYet = providerTotals({
      accounts,
      byKind,
      stopRules: { "claude-code": { five_hour: 20, weekly: 10, mode: "all" } },
      now,
    });
    expect(notYet[0].parts[0].left).toBe(60);
    expect(notYet[0].parts[1].left).toBe(50);
  });

  it("zeroes shorter spans in Totals when a weekly stop rule blocks an account without changing Accounts or lowering weekly", () => {
    const fourAccounts = [
      { kind: "claude-code", id: "", name: "Claude 1", signed_in: true },
      { kind: "claude-code", id: "c2", name: "Claude 2", signed_in: true },
      { kind: "claude-code", id: "c3", name: "Claude 3", signed_in: true },
      { kind: "claude-code", id: "c4", name: "Claude 4", signed_in: true },
    ];
    const readings = {
      "claude-code": {
        kind: "claude-code",
        account: "",
        read_at: "2026-12-05T22:59:00Z",
        windows: [
          { name: "5h", used: 100, resets_at: "2026-12-06T00:22:00Z" },
          { name: "Weekly", used: 32, resets_at: "2026-12-10T00:00:00Z" },
        ],
      },
      "claude-code#c2": {
        kind: "claude-code",
        account: "c2",
        read_at: "2026-12-05T22:59:00Z",
        windows: [
          { name: "5h", used: 100, resets_at: "2026-12-06T01:00:00Z" },
          { name: "Weekly", used: 100, resets_at: "2026-12-06T02:22:00Z" },
        ],
      },
      "claude-code#c3": {
        kind: "claude-code",
        account: "c3",
        read_at: "2026-12-05T22:59:00Z",
        windows: [
          { name: "5h", used: 36, resets_at: "2026-12-06T00:00:00Z" }, // 64% raw left
          { name: "Weekly", used: 85, resets_at: "2026-12-06T02:22:00Z" }, // 15% raw left -> blocked
        ],
      },
      "claude-code#c4": {
        kind: "claude-code",
        account: "c4",
        read_at: "2026-12-05T22:59:00Z",
        windows: [
          { name: "5h", used: 100, resets_at: "2026-12-06T02:00:00Z" },
          { name: "Weekly", used: 17, resets_at: "2026-12-11T00:00:00Z" },
        ],
      },
    };
    const stopRules = { "claude-code/c3": { weekly: 15, five_hour: 20, mode: "any" } };

    const [claudeTotal] = providerTotals({ accounts: fourAccounts, byKind: readings, stopRules, now });
    expect(claudeTotal.parts[0].left).toBe(0);
    expect(claudeTotal.parts[0].bar).toBe(0);
    expect(claudeTotal.parts[1].left).toBe(151);

    const topWindows = modelTotalWindows({ kind: "claude-code", model: "opus", accounts: fourAccounts, byKind: readings, stopRules, now });
    expect(topWindows.find((w) => w.name === "5h")?.left).toBe(0);
    expect(topWindows.find((w) => w.name === "5h")?.resetsIn).toBe(82 * 60_000); // Claude 1's 1h22m reset, not Claude 3's 1h reset
    expect(topWindows.find((w) => w.name === "Weekly")?.left).toBe(151);

    // Individual Accounts rows stay raw and unaffected by stop rules.
    const [claudeGroup] = accountGroups({ accounts: fourAccounts, byKind: readings, now });
    const c3Row = claudeGroup.rows.find((r) => r.id === "c3");
    expect(c3Row.parts[0].left).toBe(64);
    expect(c3Row.parts[1].left).toBe(15);

    // A 5-hour stop rule hitting alone never zeroes Weekly, and a blocked account keeps its capacity in the bar denominator.
    const fiveHourHit = providerTotals({
      accounts: [
        { kind: "claude-code", id: "", name: "Claude 1", signed_in: true },
        { kind: "claude-code", id: "c3", name: "Claude 3", signed_in: true },
      ],
      byKind: {
        "claude-code": {
          read_at: "2026-12-05T22:59:00Z",
          windows: [
            { name: "5h", used: 50, resets_at: resets },
            { name: "Weekly", used: 30, resets_at: resets },
          ],
        },
        "claude-code#c3": readings["claude-code#c3"],
      },
      stopRules: {
        "claude-code": { five_hour: 50, mode: "any" },
        "claude-code/c3": { weekly: 15, mode: "any" },
      },
      now,
    });
    // Claude 1: 5h 50<=50 -> 0 usable, Weekly stays 70; Claude 3: blocked by weekly -> 0 5h, 0 weekly.
    expect(fiveHourHit[0].parts[0].left).toBe(0);
    expect(fiveHourHit[0].parts[1].left).toBe(70);

    // With Claude 1 at 50% 5h left and Claude 3 blocked by weekly (0 usable 5h out of 100),
    // the total 5h bar stays 50 / 200 = 25% rather than inflating to 50 / 100 = 50%.
    const barSteady = providerTotals({
      accounts: [
        { kind: "claude-code", id: "", name: "Claude 1", signed_in: true },
        { kind: "claude-code", id: "c3", name: "Claude 3", signed_in: true },
      ],
      byKind: {
        "claude-code": {
          read_at: "2026-12-05T22:59:00Z",
          windows: [
            { name: "5h", used: 50, resets_at: resets },
            { name: "Weekly", used: 30, resets_at: resets },
          ],
        },
        "claude-code#c3": readings["claude-code#c3"],
      },
      stopRules: { "claude-code/c3": { weekly: 15, mode: "any" } },
      now,
    });
    expect(barSteady[0].parts[0].left).toBe(50);
    expect(barSteady[0].parts[0].bar).toBe(25);
  });

  it("finds the earliest reset that actually adds usable quota across Any and All stop rules", () => {
    const oneHour = 60 * 60_000;
    const twoHours = 2 * oneHour;
    const threeHours = 3 * oneHour;
    const iso = (ms) => new Date(now + ms).toISOString();

    // 5h is already at 100% left (resets in 1h) but blocked by Weekly at 15% (resets in 3h):
    // usable 5h stays 0 at 1h and unblocks at 3h.
    const blockedFull5h = modelTotalWindows({
      kind: "claude-code",
      model: "opus",
      accounts,
      byKind: {
        "claude-code": {
          kind: "claude-code",
          read_at: "2026-12-05T22:59:00Z",
          windows: [
            { name: "5h", used: 0, resets_at: iso(oneHour) },
            { name: "Weekly", used: 85, resets_at: iso(threeHours) },
          ],
        },
      },
      stopRules: { "claude-code": { weekly: 15, mode: "any" } },
      now,
    });
    expect(blockedFull5h.find((w) => w.name === "5h")?.left).toBe(0);
    expect(blockedFull5h.find((w) => w.name === "5h")?.resetsIn).toBe(threeHours);

    // Under All mode with Weekly and Monthly configured, 5h (unconfigured) drops to 0 when both hit
    // and unblocks as soon as the earliest blocking window (Weekly at 2h) resets.
    const allModeBlocked = modelTotalWindows({
      kind: "opencode-cli",
      model: "opencode-go/deepseek-v4.1-flash",
      accounts: [{ kind: "opencode-cli", id: "", name: "OpenCode", signed_in: true }],
      byKind: {
        "opencode-cli": {
          kind: "opencode-cli",
          read_at: "2026-12-05T22:59:00Z",
          windows: [
            { name: "5h", used: 20, resets_at: iso(30 * 60_000) },
            { name: "Weekly", used: 85, resets_at: iso(twoHours) },
            { name: "Monthly", used: 90, resets_at: iso(10 * 24 * oneHour) },
          ],
        },
      },
      stopRules: { "opencode-cli": { weekly: 15, monthly: 10, mode: "all" } },
      now,
    });
    expect(allModeBlocked.find((w) => w.name === "5h")?.left).toBe(0);
    expect(allModeBlocked.find((w) => w.name === "5h")?.resetsIn).toBe(twoHours);

    // Unknown reset on the blocking Weekly window must not advertise the 5h reset time.
    const unknownBlockerReset = modelTotalWindows({
      kind: "claude-code",
      model: "opus",
      accounts,
      byKind: {
        "claude-code": {
          kind: "claude-code",
          read_at: "2026-12-05T22:59:00Z",
          windows: [
            { name: "5h", used: 40, resets_at: iso(oneHour) },
            { name: "Weekly", used: 85 },
          ],
        },
      },
      stopRules: { "claude-code": { weekly: 15, mode: "any" } },
      now,
    });
    expect(unknownBlockerReset.find((w) => w.name === "5h")?.left).toBe(0);
    expect(unknownBlockerReset.find((w) => w.name === "5h")?.resetsIn).toBeNull();
  });

  it("propagates weekly fallback switch limits to 5h in Totals and keeps decimal precision before rounding", () => {
    const oneHour = 60 * 60_000;
    const threeHours = 3 * oneHour;
    const iso = (ms) => new Date(now + ms).toISOString();

    const fallbackOrder = {
      on: true,
      blocks: [{ type: "use", keep_model: true, kind: "claude-code", account: "", move_at_percent: 80 }],
    };
    const fallbackReadings = {
      "claude-code": {
        kind: "claude-code",
        read_at: "2026-12-05T22:59:00Z",
        windows: [
          { name: "5h", used: 36, resets_at: iso(oneHour) }, // 64% raw left
          { name: "Weekly", used: 85, resets_at: iso(threeHours) }, // 15% raw left <= 20% fallback reserve
        ],
      },
    };
    const [fbTotal] = providerTotals({ accounts, byKind: fallbackReadings, fallbackOrder, now });
    expect(fbTotal.parts[0].left).toBe(0);
    expect(fbTotal.parts[1].left).toBe(0);

    const fbTop = modelTotalWindows({ kind: "claude-code", model: "opus", accounts, byKind: fallbackReadings, fallbackOrder, now });
    expect(fbTop.find((w) => w.name === "5h")?.left).toBe(0);
    expect(fbTop.find((w) => w.name === "5h")?.resetsIn).toBe(threeHours);

    // 15.4% left is strictly above a 15% stop floor (matching Go's left > floor) and must not trip early.
    const decimalReadings = {
      "claude-code": {
        kind: "claude-code",
        read_at: "2026-12-05T22:59:00Z",
        windows: [
          { name: "5h", used: 36, resets_at: iso(oneHour) },
          { name: "Weekly", used: 84.6, resets_at: iso(threeHours) },
        ],
      },
    };
    const [notBlocked] = providerTotals({
      accounts,
      byKind: decimalReadings,
      stopRules: { "claude-code": { weekly: 15, mode: "any" } },
      now,
    });
    expect(notBlocked.parts[0].left).toBe(64);
    expect(notBlocked.parts[1].left).toBe(0);
  });
});
