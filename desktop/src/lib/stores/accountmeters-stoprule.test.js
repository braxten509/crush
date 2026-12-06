import { describe, expect, it } from "vitest";
import { providerTotals } from "./accountmeters.svelte.js";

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
    // 5h: (60 - 20) / (100 - 20) = 40 / 80 = 50%
    // Weekly: (50 - 10) / (100 - 10) = 40 / 90 = 44%
    expect(withStopOnly[0].parts[0].left).toBe(50);
    expect(withStopOnly[0].parts[1].left).toBe(44);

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
    // 5h: (60 - 25) / (100 - 25) = 35 / 75 = 47%
    // Weekly: (50 - 25) / (100 - 25) = 25 / 75 = 33%
    expect(withFallback[0].parts[0].left).toBe(47);
    expect(withFallback[0].parts[1].left).toBe(33);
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
});
