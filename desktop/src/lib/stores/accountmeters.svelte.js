// Every sign-in's usage in the right panel (owner, 2026-10-21): a switch in
// Settings > Appearance, off by default, kept in this window's local storage.
// Every tool that reports usage is listed (owner, 2026-10-25): each Claude
// Code, Codex and Grok login, signed in or not, and Antigravity and OpenCode,
// which have no sign-in list, once they have given a reading. While the
// switch is on and the window is connected, those tools are read again on a
// timer: Codex every minute, the others every 10 minutes, since Anthropic's
// usage address refuses frequent reads and a refusal would also hide the main
// meters. The engine's refresh route reads every account of a tool
// (internal/backend/live_limits.go); the readings come back as limits events
// into limits.svelte.js. The timers ask only for what is due (owner,
// 2026-11-12: a working sign-in's meter was behind): the engine first takes
// any newer reading another engine saved, often a turn's own from moments
// ago, and asks the tool only when its reading is old. The sign-in the shown
// chat uses is asked that way every minute, so its meter follows its turns
// in any folder without asking Anthropic more often.
import { cliState, loadCLIState } from "../accounts/state.svelte.js";
import { api } from "../engine/api.js";
import { AGY, CLAUDE, CODEX } from "../fallback/blocks.js";
import { fallback, loadFallback, stopRuleKey } from "../fallback/store.svelte.js";
import { USAGE_SPANS, coversScope, describedLimitWindows, goTime, meterLevel, nameWords, reportedSpan, usableUsage, usageScope, usageWindows, windowRemaining } from "../footer.js";
import { limits, limitsKey, readTime } from "./limits.svelte.js";

const KEY = "crush-desktop.account-meters";
const TOTALS_KEY = "crush-desktop.provider-totals";
const HIDE_TOP_LIMITS_KEY = "crush-desktop.totals-hide-top-limits";
const ACCOUNTS_COLLAPSED_KEY = "crush-desktop.account-meters-collapsed";

function readFlag(key) {
  try {
    return globalThis.localStorage?.getItem(key) === "on";
  } catch {
    return false;
  }
}

export const accountMeters = $state({
  on: readFlag(KEY),
  totalsOn: readFlag(TOTALS_KEY),
  hideTopLimits: readFlag(HIDE_TOP_LIMITS_KEY),
  collapsed: readFlag(ACCOUNTS_COLLAPSED_KEY),
});

const metersActive = () => accountMeters.on || accountMeters.totalsOn || accountMeters.hideTopLimits;

// The tools with sign-ins (config.AccountKinds), then those without.
const GROK = "grok-cli";
const SIGN_IN_KINDS = [CLAUDE, CODEX, GROK, AGY];
const LOGINLESS_KINDS = ["opencode-cli", "commandcode-cli"];
const LIST_KINDS = [...SIGN_IN_KINDS, ...LOGINLESS_KINDS];

const TEN_MINUTES = 10 * 60_000;
// The engine asks a tool again no sooner than this after a reading
// (cliagent limitRefresh): a timer that runs more often forces its asks.
const ENGINE_FLOOR_MS = 3 * 60_000;
const IN_USE_EVERY_MS = 60_000;
export const READ_EVERY_MS = Object.fromEntries(LIST_KINDS.map((kind) => [kind, kind === CODEX ? 60_000 : TEN_MINUTES]));

// A tool with an account still checking is asked again this often: Codex
// within a minute, Claude at the terminal's 3-minute floor, since its usage
// address refuses frequent reads. A reading that arrives stops the retries.
// Any other tool waits its normal interval.
export const MISSING_EVERY_MS = { ...READ_EVERY_MS, [CODEX]: 60_000, [CLAUDE]: 3 * 60_000 };

// A row's name (owner, 2026-10-25): the tool's name, and from a tool's second
// sign-in on, a number after it (Claude, Claude 2, Claude 3).
const TOOL_NAMES = {
  [CLAUDE]: "Claude",
  [CODEX]: "Codex",
  [GROK]: "Grok",
  "agy-cli": "Agy",
  "opencode-cli": "Opencode Go",
  "commandcode-cli": "Command Code",
};

// The columns every tool shares (owner, 2026-10-25), and the window each
// reads. A window of any other length is not shown.
export const SPANS = ["5h", "Week", "Month"];

export function setAccountMeters(on) {
  accountMeters.on = Boolean(on);
  try {
    globalThis.localStorage?.setItem(KEY, on ? "on" : "off");
  } catch {
    // Not kept past this run; the switch still works.
  }
  restart();
}

export function setAccountsCollapsed(collapsed) {
  accountMeters.collapsed = Boolean(collapsed);
  try {
    globalThis.localStorage?.setItem(ACCOUNTS_COLLAPSED_KEY, collapsed ? "on" : "off");
  } catch {
    // Not kept past this run; the toggle still works.
  }
}

export function setProviderTotals(on) {
  accountMeters.totalsOn = Boolean(on);
  try {
    globalThis.localStorage?.setItem(TOTALS_KEY, on ? "on" : "off");
  } catch {
    // Not kept past this run; the switch still works.
  }
  restart();
}

export function setTotalsHideTopLimits(hide) {
  accountMeters.hideTopLimits = Boolean(hide);
  try {
    globalThis.localStorage?.setItem(HIDE_TOP_LIMITS_KEY, hide ? "on" : "off");
  } catch {
    // Not kept past this run; the switch still works.
  }
  restart();
}

// The listed tools, in LIST_KINDS order: those with a signed-in account, and
// those without an account list that are signed in and have a reading.
export function listedKinds(accounts, byKind = {}, { cliSignedIn = null } = {}) {
  return LIST_KINDS.filter((kind) => {
    if (SIGN_IN_KINDS.includes(kind)) {
      const known = (accounts ?? []).filter((a) => a.kind === kind);
      if (known.length > 0) return known.some((a) => a.signed_in);
      return kind === AGY && Boolean(readTime(byKind[kind]?.read_at));
    }
    if (LOGINLESS_KINDS.includes(kind) && cliSignedIn && cliSignedIn[kind] === false) return false;
    return Boolean(readTime(byKind[kind]?.read_at));
  });
}

// The listed tools with a signed-in account that has no reading yet: their
// row says "checking…". A tool whose accounts all have a reading is left to
// its normal interval.
export function checkingKinds(accounts = [], byKind = {}) {
  return listedKinds(accounts, byKind).filter((kind) =>
    (accounts ?? []).some((a) => a.kind === kind && a.signed_in && !readTime(byKind[limitsKey(kind, a.id)]?.read_at)),
  );
}

// Antigravity counts its model groups apart: the Agy row is its Gemini
// ones (owner, 2026-10-25), and each other group gets a line of its own
// under it (owner, 2026-11-14, pick A: Claude's 0% was hidden).
function windowsOf(kind, reading) {
  const windows = reading?.windows ?? [];
  if (kind !== "agy-cli") return windows;
  const gemini = windows.filter((w) => /gemini/i.test(w.model ?? ""));
  return gemini.length > 0 ? gemini : windows;
}

// Antigravity's groups besides Gemini, one line each: [{name, windows}].
// A group's families (Claude Opus 5.5, Claude Sonnet 5.5, GPT-OSS 120B)
// share its windows and reset times, so families with the same windows
// are one group, named by its first family's first word ("Claude").
function otherGroups(kind, reading) {
  if (kind !== "agy-cli") return [];
  const others = (reading?.windows ?? []).filter((w) => !/gemini/i.test(w.model ?? ""));
  if (others.length === (reading?.windows ?? []).length) return [];
  const byFamily = new Map();
  for (const w of others) byFamily.set(w.model ?? "", [...(byFamily.get(w.model ?? "") ?? []), w]);
  const groups = new Map();
  for (const [family, windows] of byFamily) {
    const key = windows.map((w) => `${w.name}|${w.used}|${w.resets_at ?? ""}`).sort().join(";");
    if (!groups.has(key)) groups.set(key, { name: family.split(/[\s-]+/u)[0] || family, windows: [...windows] });
    else groups.get(key).windows.push(...windows);
  }
  return [...groups.values()];
}

// A reading's windows as the list shows them (owner, 2026-11-12): the row's
// own, and under it one line per model family with a limit of its own (Fable
// under Claude, Argon under Agy). A family has a limit of its own
// when the reading also holds a wider one that covers it: the whole
// account's windows, or a family named by only some of its words (Gemini
// for Gemini 4 Argon).
function splitWindows(kind, reading) {
  const windows = windowsOf(kind, reading);
  const words = new Map(windows.map((w) => [usageScope(w), nameWords(usageScope(w))]));
  const namedOnly = new Set(windows.filter((w) => !w.model).map(usageScope));
  const covers = (wide, family) => words.get(wide).length < words.get(family).length && words.get(wide).every((word) => words.get(family).includes(word));
  const apart = [...words.keys()].filter((family) => family && (namedOnly.has(family) || [...words.keys()].some((wide) => covers(wide, family))));
  // A line's name is what tells the family from the row it sits under
  // (owner, 2026-11-12: "Argon", not "Gemini 4 Argon"): its name without the
  // wider family's words and without bare version numbers.
  const name = (family) => {
    const wide = [...words.keys()].filter((w) => covers(w, family)).flatMap((w) => words.get(w));
    const kept = family.split(/[^\p{L}\p{N}.]+/u).filter((word) => word && !wide.includes(word.toLowerCase()) && !/^[\d.]+$/u.test(word));
    return kept.length > 0 ? kept.join(" ") : family;
  };
  return {
    own: windows.filter((w) => !apart.includes(usageScope(w))),
    families: [
      ...apart.map((family) => ({ name: name(family), windows: windows.filter((w) => usageScope(w) === family) })),
      ...otherGroups(kind, reading),
    ],
  };
}

// One span's part left: the window for the whole account, else the lowest
// of the per-model ones. A family's own window carries the family's name
// after the span's ("Weekly Fable").
function partOf(windows, name, reading, now) {
  const named = windows.filter((w) => reportedSpan(w) === name);
  const whole = named.filter((w) => !usageScope(w));
  const pick = whole.length > 0 ? whole : named;
  if (pick.length === 0) return null;
  const measured = pick.map((window) => usableUsage(window, reading, now));
  const raw = Math.min(...measured.map((part) => part.rawLeft ?? part.left));
  const left = Math.min(...measured.map((part) => part.left));
  const estimated = measured.every((part) => part.left !== left || part.estimated);
  return { left: Math.round(raw), allowance: left < raw ? { left, estimated } : null };
}

function rowParts(windows, reading, now) {
  return USAGE_SPANS.map((name) => {
    const part = partOf(windows, name, reading, now);
    if (!part) return null;
    const left = Math.round(part.allowance?.left ?? part.left);
    return { left, level: meterLevel(left), ...(part.allowance?.estimated ? { estimated: true } : {}) };
  });
}

// The panel's groups: [{kind, rows: [{id, name, accountName, email, inUse, state,
// parts, families}]}]. name is the row's label, email the email it signed in with, or
// "" when none is known. accountName is the name shown in Settings.
// parts line up with SPANS, each {left, level} or null.
// families are the lines under the row, [{name, parts}], one per model
// family with a limit of its own. state is "ready", "checking" (no reading yet), "error" (the first
// read failed), "idle" (the last read failed, so the numbers are old: an
// unused Claude login expires until Claude Code runs on it again) or
// "signed-out".
export function accountGroups({ accounts = [], byKind = {}, inUse = { kind: "", account: "" }, now = Date.now(), cliSignedIn = null } = {}) {
  return listedKinds(accounts, byKind, { cliSignedIn }).map((kind) => {
    const known = accounts.filter((a) => a.kind === kind);
    const logins = known.length ? known.filter((a) => a.signed_in) : [{ id: "", kind, name: TOOL_NAMES[kind], signed_in: true }];
    const tool = TOOL_NAMES[kind] ?? kind;
    return {
      kind,
      rows: logins.map((a, at) => {
        const reading = byKind[limitsKey(kind, a.id)] ?? null;
        const read = Boolean(readTime(reading?.read_at));
        const split = splitWindows(kind, reading);
        let state = "ready";
        if (!a.signed_in) state = "signed-out";
        else if (!read) state = reading?.state === "error" ? "error" : "checking";
        else if (reading.error) state = "idle";
        return {
          id: a.id,
          name: at === 0 ? tool : `${tool} ${at + 1}`,
          accountName: a.name || tool,
          email: a.email || ([a.name, a.label].find((n) => String(n ?? "").includes("@")) ?? ""),
          inUse: inUse.kind === kind && (inUse.account ?? "") === a.id,
          state,
          parts: read ? rowParts(split.own, reading, now) : USAGE_SPANS.map(() => null),
          families: read && a.signed_in ? split.families.map((f) => ({ name: f.name, parts: rowParts(f.windows, reading, now) })) : [],
        };
      }),
    };
  });
}

function blockToolKind(block, providers) {
  if (block?.type !== "use") return "";
  if (block.keep_model) return block.kind ?? "";
  const id = block.provider ?? "";
  if (!id) return "";
  if (providers instanceof Map) return providers.get(id)?.type || id;
  if (Array.isArray(providers)) return providers.find((p) => p?.id === id)?.type || id;
  return id;
}

// Smallest fallback hold-back percent (100 - move_at_percent) for one account
// row across all active fallback lists: 0 when fallback is off, no block names
// this account/group, or any matching block lets it run all the way to zero.
function accountReserve({ fallbackOrder, providers, kind, accountId, windows, subFamily = false }) {
  if (!fallbackOrder?.on) return 0;
  const blocks = [
    ...(Array.isArray(fallbackOrder.blocks) ? fallbackOrder.blocks : []),
    ...(Array.isArray(fallbackOrder.lists) ? fallbackOrder.lists.flatMap((l) => (Array.isArray(l?.blocks) ? l.blocks : [])) : []),
  ];
  const reserves = [];
  for (const block of blocks) {
    if (block?.type !== "use") continue;
    if (blockToolKind(block, providers) !== kind || (block.account ?? "") !== (accountId ?? "")) continue;
    if (!block.keep_model && block.model) {
      const matched = usageWindows(windows, block.model).length > 0;
      const legacyAgyGemini =
        !matched &&
        !subFamily &&
        kind === AGY &&
        windows.length > 0 &&
        windows.every((w) => /gemini/i.test(w.model ?? "")) &&
        /gemini/i.test(block.model);
      if (!matched && !legacyAgyGemini) continue;
    }
    const moveAt = Number(block.move_at_percent) || 0;
    reserves.push(moveAt > 0 ? Math.max(0, Math.min(100, 100 - moveAt)) : 0);
  }
  return reserves.length > 0 ? Math.min(...reserves) : 0;
}

const SPAN_RULE_FIELD = {
  "5h": "five_hour",
  Weekly: "weekly",
  Monthly: "monthly",
};

// Keep exact decimal stop-rule floors so boundary checks match Go's
// evaluateAccountStopRule (left <= floor) without rounding early.
function parseStopRule(rule) {
  if (!rule || typeof rule !== "object") return null;
  const clean = {};
  for (const field of Object.values(SPAN_RULE_FIELD)) {
    const val = Number(rule[field]);
    if (Number.isFinite(val) && val > 0) clean[field] = Math.min(100, val);
  }
  if (Object.keys(clean).length === 0) return null;
  clean.mode = rule.mode === "all" ? "all" : "any";
  return clean;
}

// Duration in minutes for known span names (matching cliagent windowName:
// Weekly, Monthly, Nd, Nh, Nm), or null for unknown spans like "Limit".
function spanMinutes(spanName) {
  const name = String(spanName ?? "").trim();
  if (name === "Weekly") return 7 * 24 * 60;
  if (name === "Monthly") return 30 * 24 * 60;
  const match = /^(\d+)([mhd])$/iu.exec(name);
  if (!match) return null;
  const count = Number(match[1]);
  if (!Number.isFinite(count) || count <= 0) return null;
  const unit = match[2].toLowerCase();
  return unit === "d" ? count * 24 * 60 : unit === "h" ? count * 60 : count;
}

function isLongerSpan(longerSpan, targetSpan) {
  const longerMin = spanMinutes(longerSpan);
  const targetMin = spanMinutes(targetSpan);
  return longerMin !== null && targetMin !== null && longerMin > targetMin;
}

// All windows in readingWindows that share or cover targetWindow's scope (plus
// activeScopes for a shown chat's model, matching usableUsage). Evaluated per
// window so unrelated model families sharing a row never combine under All mode.
function applicableWindowSet(targetWindow, readingWindows, activeScopes = null) {
  const targetScope = usageScope(targetWindow);
  const seen = new Set([targetWindow]);
  const out = [targetWindow];
  for (const w of readingWindows ?? []) {
    if (seen.has(w)) continue;
    const wScope = usageScope(w);
    const bothActive = activeScopes?.has(targetScope) && activeScopes.has(wScope);
    if (bothActive || coversScope(wScope, targetScope)) {
      seen.add(w);
      out.push(w);
    }
  }
  return out;
}

// Unrounded lowest remaining percent for spanName across windows, preferring
// account-wide windows over model-scoped ones to match Go's spanLowestLeft.
function ruleSpanLeft(windows, spanName, at) {
  const matched = windows.filter((w) => reportedSpan(w) === spanName);
  if (matched.length === 0) return null;
  const whole = matched.filter((w) => !usageScope(w));
  const pick = whole.length > 0 ? whole : matched;
  return Math.min(...pick.map((w) => windowRemaining(w, at).left));
}

// Stop-rule hold-back percent for one account's span: under "any" every
// configured span holds back its own floor; under "all" a span holds back
// its floor once every other configured span is already at or below its floor.
function stopRuleReserveAt({ cleanRule, spanName, applicableWindows, at }) {
  if (!cleanRule) return 0;
  const field = SPAN_RULE_FIELD[spanName];
  const floor = field ? cleanRule[field] || 0 : 0;
  if (floor <= 0) return 0;
  if (cleanRule.mode === "all") {
    for (const [otherSpan, otherField] of Object.entries(SPAN_RULE_FIELD)) {
      if (otherSpan === spanName || !cleanRule[otherField]) continue;
      const otherLeft = ruleSpanLeft(applicableWindows, otherSpan, at);
      if (otherLeft === null || otherLeft > cleanRule[otherField]) return 0;
    }
  }
  return floor;
}

// True when a covering longer window has hit raw 0% left or the active
// fallback reserve (left <= fallbackReserve), blocking shorter spans.
function isBlockedByLongerWindow({ targetWindow, readingWindows, activeScopes, spanName, threshold = 0, at }) {
  if (spanMinutes(spanName) === null) return false;
  const scope = usageScope(targetWindow);
  for (const longer of readingWindows ?? []) {
    const longerSpan = reportedSpan(longer) ?? String(longer.name ?? "");
    if (!isLongerSpan(longerSpan, spanName)) continue;
    const longerScope = usageScope(longer);
    const bothActive = activeScopes?.has(scope) && activeScopes.has(longerScope);
    if (!bothActive && !coversScope(longerScope, scope)) continue;
    if (windowRemaining(longer, at).left <= threshold) return true;
  }
  return false;
}

// True when an account's stop rule is already tripped by a longer span,
// making shorter spans unusable until that longer block clears.
function isBlockedByLongerStopRule({ cleanRule, spanName, applicableWindows, at }) {
  if (!cleanRule || spanMinutes(spanName) === null) return false;
  const configured = USAGE_SPANS.filter((span) => cleanRule[SPAN_RULE_FIELD[span]] > 0);
  if (cleanRule.mode === "all") {
    if (!configured.some((span) => isLongerSpan(span, spanName))) return false;
    return configured.every((span) => {
      const left = ruleSpanLeft(applicableWindows, span, at);
      return left !== null && left <= cleanRule[SPAN_RULE_FIELD[span]];
    });
  }
  return configured.some((span) => {
    if (!isLongerSpan(span, spanName)) return false;
    const left = ruleSpanLeft(applicableWindows, span, at);
    return left !== null && left <= cleanRule[SPAN_RULE_FIELD[span]];
  });
}

// Shared unrounded Totals calculation for one account group's span at time `at`.
// Evaluates each window in pick against its own covering scopes so unrelated
// families never combine under All mode, and keeps reserve separate from
// longer-window blocks so sumMax stays steady.
function measureAccountSpan({ groupWindows, readingWindows, activeScopes = null, spanName, cleanRule, fallbackReserve = 0, at }) {
  const named = groupWindows.filter((w) => (reportedSpan(w) ?? String(w.name ?? "")) === spanName);
  if (named.length === 0) return null;
  const whole = named.filter((w) => !usageScope(w));
  const pick = whole.length > 0 ? whole : named;

  let bottleneck = null;
  const allApplicable = new Set();
  for (const w of pick) {
    const rawLeft = windowRemaining(w, at).left;
    const applicable = applicableWindowSet(w, readingWindows, activeScopes);
    for (const aw of applicable) allApplicable.add(aw);
    const stopRes = stopRuleReserveAt({ cleanRule, spanName, applicableWindows: applicable, at });
    const reserve = Math.max(fallbackReserve, stopRes);
    const blocked =
      isBlockedByLongerWindow({ targetWindow: w, readingWindows, activeScopes, spanName, threshold: fallbackReserve, at }) ||
      isBlockedByLongerStopRule({ cleanRule, spanName, applicableWindows: applicable, at });
    const usable = blocked ? 0 : Math.max(0, rawLeft - reserve);
    if (
      !bottleneck ||
      usable < bottleneck.usable ||
      (usable === bottleneck.usable && (reserve > bottleneck.reserve || (reserve === bottleneck.reserve && rawLeft < bottleneck.left)))
    ) {
      bottleneck = { left: rawLeft, reserve, usable };
    }
  }
  return { ...bottleneck, applicable: [...allApplicable] };
}

// Earliest future reset (ms from now) at which this account's usable quota for
// spanName strictly increases, or null when no known reset adds usable quota.
function nextUsableIncreaseIn({ groupWindows, readingWindows, activeScopes = null, spanName, cleanRule, fallbackReserve = 0, base, now }) {
  const futureTimes = new Set();
  for (const w of base.applicable) {
    const t = goTime(w.resets_at);
    if (t !== null && t > now) futureTimes.add(t);
  }
  if (futureTimes.size === 0) return null;
  const sorted = [...futureTimes].sort((a, b) => a - b);
  for (const at of sorted) {
    const next = measureAccountSpan({ groupWindows, readingWindows, activeScopes, spanName, cleanRule, fallbackReserve, at });
    if (next && next.usable > base.usable) return at - now;
  }
  return null;
}

function combineParts(entries) {
  if (entries.length === 0) return null;
  let sumLeft = 0;
  let sumMax = 0;
  for (const { usable, reserve } of entries) {
    sumLeft += usable;
    sumMax += Math.max(0, 100 - reserve);
  }
  // The row shows the raw sum of what is left across accounts (may pass
  // 100 %); the bar shows how much of everything available that is, while the
  // warning level follows the displayed percent left.
  const shownLeft = Math.round(sumLeft);
  const bar = sumMax > 0 ? Math.max(0, Math.min(100, Math.round((sumLeft / sumMax) * 100))) : 0;
  return { left: shownLeft, bar, level: meterLevel(shownLeft) };
}

// Summed usage remaining per provider (the raw percent left added across
// signed-in accounts, so a full pool of accounts reads over 100 %),
// deducting the larger of each account's active fallback hold-back
// and its stop-rule floor from each span, zeroing shorter spans when a longer
// window blocks the account, and totaling model sub-groups under their provider.
export function providerTotals({ accounts = [], byKind = {}, inUse = { kind: "", account: "" }, fallbackOrder = null, stopRules = null, providers = null, now = Date.now(), cliSignedIn = null } = {}) {
  return listedKinds(accounts, byKind, { cliSignedIn }).map((kind) => {
    const known = accounts.filter((a) => a.kind === kind);
    const logins = known.length ? known.filter((a) => a.signed_in) : [{ id: "", kind, name: TOOL_NAMES[kind], signed_in: true }];
    const tool = TOOL_NAMES[kind] ?? kind;
    const readAccounts = [];
    let hasChecking = false;
    let hasError = false;
    for (const a of logins) {
      const reading = byKind[limitsKey(kind, a.id)] ?? null;
      const read = Boolean(readTime(reading?.read_at));
      if (!read) {
        if (reading?.state === "error") hasError = true;
        else hasChecking = true;
        continue;
      }
      const cleanRule = parseStopRule(stopRules?.[stopRuleKey(kind, a.id)] ?? a.stop_rule ?? null);
      const split = splitWindows(kind, reading);
      readAccounts.push({
        id: a.id,
        idle: Boolean(reading.error),
        cleanRule,
        readingWindows: reading.windows ?? [],
        own: {
          windows: split.own,
          fallbackReserve: accountReserve({ fallbackOrder, providers, kind, accountId: a.id, windows: split.own, subFamily: false }),
        },
        families: split.families.map((family) => ({
          ...family,
          fallbackReserve: accountReserve({ fallbackOrder, providers, kind, accountId: a.id, windows: family.windows, subFamily: true }),
        })),
      });
    }
    if (readAccounts.length === 0) {
      return {
        kind,
        name: tool,
        inUse: inUse.kind === kind,
        state: hasChecking ? "checking" : hasError ? "error" : "checking",
        parts: USAGE_SPANS.map(() => null),
        families: [],
      };
    }
    const ownEntries = USAGE_SPANS.map((spanName) => {
      const list = [];
      for (const acct of readAccounts) {
        const entry = measureAccountSpan({
          groupWindows: acct.own.windows,
          readingWindows: acct.readingWindows,
          spanName,
          cleanRule: acct.cleanRule,
          fallbackReserve: acct.own.fallbackReserve,
          at: now,
        });
        if (entry) list.push(entry);
      }
      return combineParts(list);
    });
    const familyOrder = [];
    const familyByKey = new Map();
    for (const acct of readAccounts) {
      for (const fam of acct.families) {
        const key = fam.name.toLowerCase();
        if (!familyByKey.has(key)) {
          familyByKey.set(key, { name: fam.name, items: [] });
          familyOrder.push(key);
        }
        familyByKey.get(key).items.push({
          cleanRule: acct.cleanRule,
          readingWindows: acct.readingWindows,
          windows: fam.windows,
          fallbackReserve: fam.fallbackReserve,
        });
      }
    }
    const families = familyOrder.map((key) => {
      const entry = familyByKey.get(key);
      return {
        name: entry.name,
        parts: USAGE_SPANS.map((spanName) => {
          const list = [];
          for (const item of entry.items) {
            const measured = measureAccountSpan({
              groupWindows: item.windows,
              readingWindows: item.readingWindows,
              spanName,
              cleanRule: item.cleanRule,
              fallbackReserve: item.fallbackReserve,
              at: now,
            });
            if (measured) list.push(measured);
          }
          return combineParts(list);
        }),
      };
    });
    return {
      kind,
      name: tool,
      inUse: inUse.kind === kind,
      state: readAccounts.every((a) => a.idle) ? "idle" : "ready",
      parts: ownEntries,
      families,
    };
  });
}

// Summed usage windows for the shown chat's provider and model (owner,
// 2026-12-06): the same math as providerTotals (raw percent left added across
// signed-in accounts, less each account's fallback hold-back and stop-rule
// floor, zeroing shorter spans when a longer window blocks the account),
// recording each window's soonest future reset that actually adds usable quota
// ("more in").
export function modelTotalWindows({
  kind = "",
  model = "",
  accounts = [],
  byKind = {},
  fallbackOrder = null,
  stopRules = null,
  providers = null,
  now = Date.now(),
  cliSignedIn = null,
} = {}) {
  if (!kind) return [];
  if (LOGINLESS_KINDS.includes(kind) && cliSignedIn && cliSignedIn[kind] === false) return [];
  const known = (accounts ?? []).filter((a) => a.kind === kind);
  let logins;
  if (known.length > 0) {
    logins = known.filter((a) => a.signed_in);
  } else {
    const seenIds = new Set();
    logins = [];
    for (const r of Object.values(byKind ?? {})) {
      if (r?.kind !== kind) continue;
      const id = r.account ?? "";
      if (seenIds.has(id)) continue;
      seenIds.add(id);
      logins.push({ id, kind, name: TOOL_NAMES[kind], signed_in: true });
    }
    if (logins.length === 0) logins = [{ id: "", kind, name: TOOL_NAMES[kind], signed_in: true }];
  }
  if (logins.length === 0) return [];

  const readAccounts = [];
  let hasChecking = false;
  for (const a of logins) {
    const reading = byKind[limitsKey(kind, a.id)] ?? null;
    if (!readTime(reading?.read_at)) {
      if (reading?.state !== "error") hasChecking = true;
      continue;
    }
    const described = describedLimitWindows(reading, model);
    if (described === null) {
      if (reading?.state !== "error") hasChecking = true;
      continue;
    }
    const cleanRule = parseStopRule(stopRules?.[stopRuleKey(kind, a.id)] ?? a.stop_rule ?? null);
    readAccounts.push({
      id: a.id,
      cleanRule,
      readingWindows: reading?.windows ?? [],
      activeScopes: described.activeScopes,
      items: described.items,
    });
  }
  if (readAccounts.length === 0) return hasChecking ? null : [];

  const bucketOrder = [];
  const buckets = new Map();
  for (const acct of readAccounts) {
    const byGroup = new Map();
    for (const item of acct.items) {
      const span = item.span ?? item.name;
      const family = item.family ?? "";
      const famKey = family.toLowerCase();
      const key = `${famKey}\0${span}`;
      if (!buckets.has(key)) {
        buckets.set(key, { name: item.name, span, family, entries: [], soonestReset: null });
        bucketOrder.push(key);
      }
      let group = byGroup.get(famKey);
      if (!group) {
        group = { windows: [], spans: new Set() };
        byGroup.set(famKey, group);
      }
      group.windows.push(item.window);
      group.spans.add(span);
    }

    for (const [famKey, group] of byGroup) {
      const isSubFamily = Boolean(famKey);
      const fallbackReserve = accountReserve({
        fallbackOrder,
        providers,
        kind,
        accountId: acct.id,
        windows: group.windows,
        subFamily: isSubFamily,
      });
      for (const span of group.spans) {
        const key = `${famKey}\0${span}`;
        const bucket = buckets.get(key);
        const entry = measureAccountSpan({
          groupWindows: group.windows,
          readingWindows: acct.readingWindows,
          activeScopes: acct.activeScopes,
          spanName: span,
          cleanRule: acct.cleanRule,
          fallbackReserve,
          at: now,
        });
        if (!entry) continue;
        bucket.entries.push(entry);
        const nextIn = nextUsableIncreaseIn({
          groupWindows: group.windows,
          readingWindows: acct.readingWindows,
          activeScopes: acct.activeScopes,
          spanName: span,
          cleanRule: acct.cleanRule,
          fallbackReserve,
          base: entry,
          now,
        });
        if (nextIn !== null) {
          bucket.soonestReset = bucket.soonestReset === null ? nextIn : Math.min(bucket.soonestReset, nextIn);
        }
      }
    }
  }

  const out = [];
  for (const key of bucketOrder) {
    const bucket = buckets.get(key);
    const combined = combineParts(bucket.entries);
    if (!combined) continue;
    out.push({
      name: bucket.name,
      left: combined.left,
      bar: combined.bar,
      resetsIn: bucket.soonestReset,
      total: true,
      ...(bucket.family ? { family: bucket.family } : {}),
      ...(bucket.span !== bucket.name ? { span: bucket.span } : {}),
    });
  }
  return out;
}

// Column indices to draw: Month (index 2) hides in both views whenever no
// listed provider reports a monthly limit.
export function visibleSpanIndices(groups = [], totals = []) {
  const hasMonth =
    groups.some((g) => g.rows.some((r) => r.parts?.[2] != null || r.families.some((f) => f.parts?.[2] != null))) ||
    totals.some((t) => t.parts?.[2] != null || t.families.some((f) => f.parts?.[2] != null));
  return hasMonth ? [0, 1, 2] : [0, 1];
}

// -- The timer --

let connected = false;
let timers = [];
const askedAt = new Map(); // kind → when this window last asked (ms)
let inUse = { kind: "", account: "" }; // the sign-in the shown chat uses

// AccountMeters.svelte says which sign-in the shown chat uses.
export function setInUse(kind, account = "") {
  inUse = { kind: kind ?? "", account: account ?? "" };
}

// connection.svelte.js says when the window joins or leaves its engine.
export function accountPollConnected(on) {
  connected = Boolean(on);
  restart();
}

function readKind(kind) {
  if (globalThis.document?.visibilityState === "hidden") return;
  const cliSignedIn = cliState.loaded ? cliState.providers : null;
  if (LOGINLESS_KINDS.includes(kind) && cliSignedIn?.[kind] === false) return;
  // A tool without sign-ins is read even before it is listed: its first
  // reading is what lists it.
  if (SIGN_IN_KINDS.includes(kind) && !listedKinds(fallback.accounts, limits.byKind, { cliSignedIn }).includes(kind)) return;
  askedAt.set(kind, Date.now());
  api.refreshLimits(kind, { due: READ_EVERY_MS[kind] >= ENGINE_FLOOR_MS }).catch((error) => console.error("account limits refresh failed", error));
}

// The shown chat's sign-in, when it is due: a newer reading any engine has
// saved shows within a minute.
function readInUse() {
  const { kind, account } = inUse;
  if (!LIST_KINDS.includes(kind) || globalThis.document?.visibilityState === "hidden") return;
  api.refreshLimits(kind, { due: true, account }).catch((error) => console.error("account limits refresh failed", error));
}

// Ask again for the tools with an account still checking, no more often than
// its safe interval. A reading that arrives removes the tool from this list.
function readMissing() {
  if (!connected || !metersActive()) return;
  if (globalThis.document?.visibilityState === "hidden") return;
  const now = Date.now();
  // Tools without sign-ins have no account to wait on: one still without a
  // reading (its first read skipped while the window was hidden) is missing.
  const unread = LOGINLESS_KINDS.filter((kind) => !readTime(limits.byKind[kind]?.read_at));
  for (const kind of new Set([...checkingKinds(fallback.accounts, limits.byKind), ...unread])) {
    if (now - (askedAt.get(kind) ?? 0) < MISSING_EVERY_MS[kind]) continue;
    readKind(kind);
  }
}

function restart() {
  for (const timer of timers) clearInterval(timer);
  timers = [];
  if (!connected || !metersActive()) return;
  const first =
    fallback.loaded && cliState.loaded
      ? Promise.resolve()
      : Promise.all([
          fallback.loaded ? Promise.resolve() : loadFallback(),
          cliState.loaded ? Promise.resolve() : loadCLIState(),
        ]);
  first.then(() => {
    if (!connected || !metersActive()) return;
    for (const kind of LIST_KINDS) readKind(kind);
    readMissing();
  });
  for (const kind of LIST_KINDS) timers.push(setInterval(() => readKind(kind), READ_EVERY_MS[kind]));
  timers.push(setInterval(readMissing, 60_000));
  timers.push(setInterval(readInUse, IN_USE_EVERY_MS));
}

// A window that was hidden while the first read was due takes one as soon as
// it is shown again, instead of waiting for the next timer.
globalThis.document?.addEventListener?.("visibilitychange", () => {
  if (globalThis.document?.visibilityState !== "hidden") readMissing();
});
