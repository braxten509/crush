// The terminal's composer footer and model info as words for the right
// panel (SIDE-006, SIDE-014, SIDE-019 to SIDE-024): ports of
// internal/ui/model/composer_footer.go:99-139,250-349, sidebar.go:25-160 and
// internal/ui/common/elements.go:43-149. Pure: the panel gives it the
// stores' values, and limit windows already measured by limitWindows
// ({name, left, resetsIn}: resetsIn the milliseconds to the reset, or null).
//
//   FOOTER_CHOICES, DEFAULT_FOOTER_ITEMS, footerItems(config)   the Customize rows and the chosen ids
//   footerAnswer(picked)                                          what Customize saves
//   cliKind(agent, providers), limitWindows(reading, model, now)  the agent CLI's windows from limits.byKind
//   footerFields({...}) → [{id, text}], footerText(fields)        renderFooterItems, joined with " · "
//   meterModel({...}) → {meters, lines, tokens}                   the panel's meters, detail lines and strip count
//   modelInfo({...})                                              the details overlay's model block
//   goFixed, footerTokenCount, shortDuration, formatReasoningEffort
import { CLI_KINDS, providerKind } from "./compaction.js";

export const FOOTER = {
  model: "model",
  settings: "settings",
  tokens: "tokens",
  context: "context",
  limit5h: "limit_5h",
  limitWeekly: "limit_weekly",
  limitOther: "limit_other",
  resets: "resets",
  none: "none", // a footer left empty on purpose: no list at all means the defaults
};

// The Customize Composer rows (composer_footer.go:116-125).
export const FOOTER_CHOICES = [
  { id: FOOTER.model, label: "Model name" },
  { id: FOOTER.settings, label: "Reasoning, fast and Ultracode" },
  { id: FOOTER.tokens, label: "Tokens used" },
  { id: FOOTER.context, label: "Context left" },
  { id: FOOTER.limit5h, label: "5-hour usage left" },
  { id: FOOTER.limitWeekly, label: "Weekly usage left" },
  { id: FOOTER.limitOther, label: "Other usage limits" },
  { id: FOOTER.resets, label: "When usage limits reset" },
];

// Every stat except reset times.
export const DEFAULT_FOOTER_ITEMS = [
  FOOTER.model,
  FOOTER.settings,
  FOOTER.tokens,
  FOOTER.context,
  FOOTER.limit5h,
  FOOTER.limitWeekly,
  FOOTER.limitOther,
];

// options.tui.composer_footer, else the defaults. A saved empty list shows
// nothing, as a saved ["none"] does.
export function footerItems(config) {
  const list = config?.options?.tui?.composer_footer;
  return Array.isArray(list) ? list : DEFAULT_FOOTER_ITEMS;
}

// The ids a Customize answer saves: the picked ones in the rows' order, or
// ["none"] when nothing is picked (composer_footer.go:162-170).
export function footerAnswer(picked) {
  const items = FOOTER_CHOICES.filter((c) => picked.includes(c.id)).map((c) => c.id);
  return items.length > 0 ? items : [FOOTER.none];
}

// Go's strconv 'f' formatting: correctly rounded, and a value exactly half
// way rounds to even (JavaScript's toFixed rounds it up).
export function goFixed(value, digits = 0) {
  const x = Number(value) || 0;
  const sign = x < 0 ? "-" : "";
  const abs = Math.abs(x);
  // Exactly half way at `digits` decimals means abs * 2^(digits+1) is an odd integer.
  const halves = abs * 2 ** (digits + 1);
  if (Number.isInteger(halves) && halves % 2 === 1) {
    const scaled = Math.floor(abs * 10 ** digits);
    const even = scaled % 2 === 0 ? scaled : scaled + 1;
    return sign + (even / 10 ** digits).toFixed(digits);
  }
  const text = abs.toFixed(digits);
  return /[1-9]/.test(text) ? sign + text : text;
}

// "12.3k", "1.5m", "999" (composer_footer.go:338-349).
export function footerTokenCount(tokens) {
  const n = Math.trunc(Number(tokens) || 0);
  let divisor;
  let suffix;
  if (n >= 1_000_000) [divisor, suffix] = [1_000_000, "m"];
  else if (n >= 1_000) [divisor, suffix] = [1_000, "k"];
  else return String(n);
  return goFixed(n / divisor, 2).replace(/0+$/u, "").replace(/\.+$/u, "") + suffix;
}

// A token count's figures without decimals ("290.51k" → "291k"), for the
// CONTEXT meter's line (owner, 2026-10-25).
function wholeTokens(text) {
  return text.replace(/(\d+(?:\.\d+)?)([km])/gu, (_, n, unit) => `${Math.round(Number(n))}${unit}`);
}

// The two largest units of a time span: "2h41m", "3d4h", "7m" (at least
// "1m"); minutes rounded half away from zero (sidebar.go:149-159).
export function shortDuration(ms) {
  const m = Math.floor((Math.max(0, Number(ms) || 0) + 30_000) / 60_000);
  if (m >= 24 * 60) return `${Math.floor(m / (24 * 60))}d${Math.floor((m % (24 * 60)) / 60)}h`;
  if (m >= 60) return `${Math.floor(m / 60)}h${m % 60}m`;
  return `${Math.max(m, 1)}m`;
}

// "X-High", else the effort in title case (elements.go:43-48).
export function formatReasoningEffort(effort) {
  if (effort === "xhigh") return "X-High";
  return String(effort ?? "")
    .toLowerCase()
    .replace(/(^|[^\p{L}\p{N}'])(\p{L})/gu, (_, before, letter) => before + letter.toUpperCase());
}

// The span a window covers ("5h", "Weekly"): its name, or the name without
// the model family it carries after the span ("Weekly Fable").
function windowSpan(window) {
  return String(window.span ?? window.name ?? "");
}

export const USAGE_SPANS = ["5h", "Weekly", "Monthly"];
const SPANS = new Set(USAGE_SPANS);

// A window's name with its family, for telling two windows of one span
// apart ("Weekly Fable", "Weekly Argon"); else its own name.
function windowName(window) {
  const name = String(window.name ?? "");
  const family = String(window.family ?? "");
  return family && SPANS.has(windowSpan(window)) && !name.toLowerCase().endsWith(family.toLowerCase()) ? `${name} ${family}` : name;
}

// A window's id among the footer's stats. A model family's own limit goes
// with its span's switch (owner, 2026-11-12: the Fable limit belongs with
// 5-HOUR and WEEK): it is the chat's own limit, not one of the "other" ones.
function windowId(window) {
  const span = windowSpan(window);
  if (span === "5h") return FOOTER.limit5h;
  if (span === "Weekly" || span === "Monthly") return FOOTER.limitWeekly;
  return FOOTER.limitOther;
}

// A meter's label: "5-HOUR", "WEEK", else the window's name; combined totals
// shorten "5-HOUR" to "5H" and "MONTHLY" to "MONTH" so "(TOTAL)" fits beside
// it on one line (owner, 2026-12-06). A family's own limit beside a wider one
// leads with the family ("FABLE WEEK", "ARGON WEEK").
function windowLabel(window) {
  const span = windowSpan(window);
  let label;
  if (window.total) {
    label = span === "5h" ? "5H" : span === "Weekly" ? "WEEK" : span === "Monthly" ? "MONTH" : span.toUpperCase();
  } else {
    label = span === "5h" ? "5-HOUR" : span === "Weekly" ? "WEEK" : span.toUpperCase();
  }
  return window.family && SPANS.has(span) ? `${String(window.family).toUpperCase()} ${label}` : label;
}

// The tokens and context words of a chat (composer_footer.go:289-317).
function tokenWords(session, limit) {
  const used = Math.max(0, (Number(session.prompt_tokens) || 0) + (Number(session.completion_tokens) || 0));
  let prefix = session.estimated_usage ? "~" : "";
  const budget = session.context_budget ?? {};
  const estimatedLimit = budget.estimated === true && Number(budget.tokens) === limit;
  let tokens = prefix + footerTokenCount(used);
  if (limit > 0) tokens += "/" + (estimatedLimit ? "~" : "") + footerTokenCount(limit);
  tokens += " tokens";
  let context = "Context unknown";
  let left = null;
  if (limit > 0) {
    if (estimatedLimit) prefix = "~";
    left = Math.max(0, Math.min(100, 100 - (used * 100) / limit));
    context = `Context ${prefix}${goFixed(left, 0)}% left`;
  }
  return { used, tokens, context, left };
}

// A limit window's words: "5h 14% left", and "resets 2h41m" (or "more in
// 2h41m" for combined provider totals) when asked for and the reset is still
// ahead (composer_footer.go:318-334).
function windowPercent(window) {
  return `${window.estimated ? "~" : ""}${goFixed(window.left, 0)}%`;
}

function windowWords(window, showResets) {
  const name = window.total ? `${windowName(window)} (total)` : windowName(window);
  const text = `${name} ${windowPercent(window)} left`;
  const prefix = window.total ? "more in" : "resets";
  const resets = showResets && window.resetsIn != null && window.resetsIn > 0 ? `${prefix} ${shortDuration(window.resetsIn)}` : "";
  return { text, resets };
}

// renderFooterItems: the chosen stats in the footer's fixed order. agent is
// AgentInfo (model and model_cfg), session the shown chat or null, limit
// compactionLimit's tokens, windows the agent CLI's limit windows.
export function footerFields({ items = DEFAULT_FOOTER_ITEMS, agent = null, session = null, limit = 0, windows = [] } = {}) {
  const show = (id) => items.includes(id);
  const fields = [];
  if (agent?.model_cfg) {
    const name = agent.model?.name || agent.model_cfg.model || "";
    let field = name && show(FOOTER.model) ? name : "";
    if (show(FOOTER.settings)) {
      const settings = [];
      const effort = agent.model_cfg.reasoning_effort || agent.model?.default_reasoning_effort || "";
      if (effort) settings.push(effort.toLowerCase());
      else if (agent.model_cfg.think) settings.push("thinking");
      if (agent.model_cfg.service_tier === "fast") settings.push("fast");
      if (agent.model_cfg.ultracode) settings.push("ultracode");
      if (settings.length > 0) field += (field ? " " : "") + settings.join(" ");
    }
    if (field) fields.push({ id: FOOTER.model, text: field });
  }
  if (session) {
    const words = tokenWords(session, limit);
    if (show(FOOTER.tokens)) fields.push({ id: FOOTER.tokens, text: words.tokens });
    if (show(FOOTER.context)) fields.push({ id: FOOTER.context, text: words.context });
  }
  for (const window of windows) {
    const id = windowId(window);
    if (!show(id)) continue;
    const words = windowWords(window, show(FOOTER.resets));
    fields.push({ id, name: window.name, text: words.resets ? `${words.text} ${words.resets}` : words.text });
  }
  return fields;
}

export function footerText(fields) {
  return fields.map((f) => f.text).join(" · ");
}

function displayedLeft(left) {
  if (left === null || left === undefined || !Number.isFinite(Number(left))) return null;
  return Number(goFixed(left, 0));
}

// How low a meter is (owner, 2026-10-20): "" above 30 % left, "low" under 30
// (amber), "out" under 10 (rose). It colors the bar and the number in place of
// the old warning triangle.
export function meterLevel(left) {
  if (left === null || left === undefined || !Number.isFinite(Number(left))) return "";
  if (left < 10) return "out";
  if (left < 30) return "low";
  return "";
}

// The panel's meters (SIDE-007, SIDE-014, SIDE-019 to SIDE-024):
//   meters  in the footer's order, CONTEXT then one per limit window:
//           {id, label, used (0-100, the bar), text (the value shown), warn, level, resets}
//   lines   the detail popover's lines: "Context 38% left · ~124k/200k tokens",
//           "5h 14% left · resets 2h41m", …
//   tokens  the token count for the strip ("" when not chosen or no chat)
// limits are the CLI's windows for the model ({name, left, resetsIn}); null
// while the CLI's first reading is on its way ("checking…"), [] when the
// model's CLI reports none (an API model). Without a chat the context is
// unknown ("–"). The shown value is the used part, 100 minus the rounded
// left part, so the two always add up to 100.
export function meterModel({ items = DEFAULT_FOOTER_ITEMS, session = null, limit = 0, limits = [], api = false, refills = 0, totals = false } = {}) {
  const show = (id) => items.includes(id);
  const meters = [];
  const lines = [];
  const words = session ? tokenWords(session, limit) : null;
  const contextLine = [];
  if (show(FOOTER.context)) {
    const left = words?.left ?? null;
    meters.push({
      id: FOOTER.context,
      label: "CONTEXT",
      // The owner's call (2026-10-19): the meters show what is left.
      left: left === null ? 0 : left,
      text: left === null ? "–" : `${goFixed(left, 0)}% left`,
      // As the sidebar's context line (elements.go:144): over 80 % used.
      warn: left !== null && left < 20,
      level: meterLevel(displayedLeft(left)),
      // Under it, the tokens used and the limit (owner, 2026-10-25); the
      // word " tokens" is a tail the panel drops when it is narrow.
      resets: words ? wholeTokens(words.tokens).replace("/", " / ").replace(/ tokens$/u, "") : "",
      resetsTail: words ? " tokens" : "",
    });
    contextLine.push(words ? words.context : "Context unknown");
  }
  const tokens = show(FOOTER.tokens) && words ? words.tokens : "";
  if (tokens) contextLine.push(tokens);
  if (contextLine.length > 0) lines.push(contextLine.join(" · "));
  if (limits === null) {
    for (const [id, label, name] of [
      [FOOTER.limit5h, totals ? "5H" : "5-HOUR", totals ? "5h (total)" : "5h"],
      [FOOTER.limitWeekly, "WEEK", totals ? "Weekly (total)" : "Weekly"],
    ]) {
      if (!show(id)) continue;
      meters.push({ id, label, ...(totals ? { labelNote: "(TOTAL)" } : {}), left: 0, text: "checking…", warn: false, level: "", resets: "" });
      lines.push(`${name} checking…`);
    }
    return { meters, lines, tokens };
  }
  const seen = new Set();
  const ids = new Set();
  for (const window of limits) {
    const id = windowId(window);
    if (!show(id)) continue;
    // A provider can report a weekly and a monthly window under the same
    // footer id (OpenCode Go): the second keeps its name in the id so the
    // panel's keyed list stays unique (owner, 2026-10-24).
    let meterID = id === FOOTER.limitOther || seen.has(id) ? `${id}:${windowName(window)}` : id;
    seen.add(id);
    // Never two meters under one id, whatever the provider names its windows.
    for (let n = 2; ids.has(meterID); n++) meterID = `${id}:${windowName(window)}:${n}`;
    ids.add(meterID);
    const limitWords = windowWords(window, show(FOOTER.resets));
    // Combined totals can read over 100% left: the number keeps the sum, the
    // bar keeps to the share of everything available (bar, 0-100).
    const fill = Math.max(0, Math.min(100, window.bar ?? window.left));
    meters.push({
      id: meterID,
      label: windowLabel(window),
      ...(window.total ? { labelNote: "(TOTAL)" } : {}),
      left: fill,
      text: `${windowPercent(window)} left`,
      // Under 20 % left (sidebar.go:136-139); color and warn follow the
      // displayed percent left rather than the summed bar share.
      warn: window.left < 20,
      level: meterLevel(displayedLeft(window.left)),
      resets: limitWords.resets,
    });
    lines.push(limitWords.resets ? `${limitWords.text} · ${limitWords.resets}` : limitWords.text);
  }
  // Free refills (Codex's rate-limit reset credits), whenever the account
  // has any (owner, 2026-10-21); the meter carries a "Use one" button.
  if (refills > 0) {
    meters.push({ id: "refills", label: "REFILLS", left: 0, text: String(refills), warn: false, level: "", resets: "", bar: false, refill: true });
    lines.push(`${refills} free ${refills === 1 ? "refill" : "refills"}`);
  }
  // An API model (no agent CLI, so no usage windows) shows what the chat has
  // cost instead (owner, 2026-10-19: "usage and context (or price)").
  if (api && limits.length === 0 && session) {
    const cost = `$${goFixed(Number(session.cost) || 0, 2)}`;
    meters.push({ id: "cost", label: "COST", left: 0, text: cost, warn: false, level: "", resets: "", bar: false });
    lines.push(`Cost ${cost}`);
  }
  return { meters, lines, tokens };
}

// The kind whose limits apply: the agent's provider type when it is an
// agent CLI (sidebar.go:88-99), else "".
export function cliKind(agent, providers) {
  const provider = agent?.model_cfg?.provider;
  if (!provider) return "";
  const kind = providerKind(provider, providers);
  return CLI_KINDS.has(kind) ? kind : "";
}

// limitKind is the kind whose usage windows apply, or "": only the agent
// CLIs report usage windows.
export function limitKind(agent, providers) {
  const provider = agent?.model_cfg?.provider;
  if (!provider) return "";
  if (CLI_KINDS.has(provider)) return provider;
  const kind = providerKind(provider, providers);
  return CLI_KINDS.has(kind) ? kind : "";
}

// Go's RFC 3339 time (up to nine fraction digits) in ms, or null for none or
// Go's zero time.
const RFC3339 = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})$/iu;
function goTime(value) {
  const m = typeof value === "string" ? RFC3339.exec(value.trim()) : null;
  if (!m || m[1].startsWith("0001-01-01")) return null;
  const ms = Date.parse(m[1] + (m[3].toUpperCase() === "Z" ? "Z" : m[3]));
  return Number.isFinite(ms) ? ms + Math.floor(Number((m[2] ?? "").padEnd(9, "0")) / 1e6) : null;
}

const USAGE_SAMPLE_MS = 5 * 60 * 60_000;

export function reportedSpan(window) {
  return USAGE_SPANS.find((span) => window.name === span || window.name?.startsWith(`${span} `));
}

// Some older readings name the scope in the window alone ("Weekly Opus").
export function usageScope(window) {
  const span = reportedSpan(window);
  return window.model || (span && window.name.slice(span.length).trim()) || "";
}

function usagePairKey(shorter, longer) {
  return JSON.stringify([shorter.name, longer.name, usageScope(shorter)]);
}

function measureUsagePair(shorter, longer, at, previous) {
  const shortReset = goTime(shorter.resets_at);
  const longReset = goTime(longer.resets_at);
  if (shortReset === null || shortReset <= at || longReset === null || longReset <= at ||
      !Number.isFinite(shorter.used) || !Number.isFinite(longer.used)) return undefined;

  const baseline = previous?.baseline;
  const current = { shortReset, longReset, shortUsed: shorter.used, longUsed: longer.used };
  const sameLongWindow = baseline?.longReset === longReset && current.longUsed >= baseline.longUsed;
  const sample = sameLongWindow ? previous.sample : null;
  if (!sameLongWindow || baseline.shortReset !== shortReset) return { baseline: current, sample };
  if (current.shortUsed < baseline.shortUsed) return { baseline: current, sample: null };

  const shortChange = current.shortUsed - baseline.shortUsed;
  const longChange = current.longUsed - baseline.longUsed;
  // Rounded or partial readings can move the two meters on different polls.
  if (shortChange <= 0 || longChange <= 0) return previous;
  // At 100%, a provider may omit part of the usage since the baseline.
  if (current.shortUsed >= 100 || current.longUsed >= 100) return { baseline: current, sample };
  return { baseline: current, sample: { rate: longChange / shortChange, expires: at + USAGE_SAMPLE_MS } };
}

// Sample only windows of the same model scope. A broad limit could change
// from work outside a narrower limit, so their deltas cannot be compared.
export function measureUsage(reading, previous) {
  if (reading.error) return previous;
  const at = goTime(reading.read_at);
  if (at === null) return previous;
  const windows = reading.windows ?? [];
  const measured = {};
  for (const shorter of windows) {
    const span = reportedSpan(shorter);
    if (!span) continue;
    for (const longer of windows) {
      if (!isLonger(longer, span) || usageScope(shorter) !== usageScope(longer)) continue;
      const key = usagePairKey(shorter, longer);
      const pair = measureUsagePair(shorter, longer, at, previous?.[key]);
      if (pair) measured[key] = pair;
    }
  }
  return Object.keys(measured).length > 0 ? measured : undefined;
}

function isLonger(window, span) {
  return USAGE_SPANS.indexOf(reportedSpan(window)) > USAGE_SPANS.indexOf(span);
}

function windowRemaining(window, now) {
  const reset = goTime(window.resets_at);
  return {
    left: reset !== null && now >= reset ? 100 : Math.max(0, 100 - (Number(window.used) || 0)),
    resetsIn: reset === null ? null : reset - now,
  };
}

function coversScope(wider, narrower) {
  const words = nameWords(narrower);
  return nameWords(wider).every((word) => words.includes(word));
}

// A longer window can block only its own scope or a scope it covers. When
// rendering a chat, include its narrower limits on the shared meters too.
export function usableUsage(window, reading, now, activeScopes = null) {
  const raw = windowRemaining(window, now);
  const span = reportedSpan(window);
  if (!span) return raw;
  let available = raw;
  const scope = usageScope(window);
  for (const longer of reading.windows ?? []) {
    if (!isLonger(longer, span)) continue;
    const longerScope = usageScope(longer);
    const bothActive = activeScopes?.has(scope) && activeScopes.has(longerScope);
    if (!bothActive && !coversScope(longerScope, scope)) continue;

    const remaining = windowRemaining(longer, now);
    if (remaining.left === 0) {
      const resetsIn = available.left > 0 ? remaining.resetsIn : laterReset(available.resetsIn, remaining.resetsIn);
      available = { left: 0, resetsIn };
      continue;
    }
    if (longerScope !== scope || !(remaining.resetsIn > 0)) continue;
    const pair = reading.measuredUsage?.[usagePairKey(window, longer)];
    if (!pair?.sample || now >= pair.sample.expires || remaining.resetsIn !== pair.baseline.longReset - now) continue;
    const left = remaining.left / pair.sample.rate;
    if (left < available.left) available = { left, resetsIn: remaining.resetsIn, estimated: true };
    else if (left === available.left) available = { ...available, resetsIn: laterReset(available.resetsIn, remaining.resetsIn) };
  }
  return available === raw ? raw : { ...available, rawLeft: raw.left };
}

function laterReset(first, second) {
  return first === null || second === null ? null : Math.max(first, second);
}

// The windows of a kind's reading (limits.byKind[kind], CLILimits) that
// apply to the model, measured at now: those for every model and those for
// this one (cliagent.Limits, internal/agent/cliagent/limits.go:145-157); a
// window past its reset is whole again (Limit.Left, limits.go:30-36). null
// while the kind is checking (a reading without read_at); [] when the kind
// reports no limits at all.
const EFFORT_WORDS = ["minimal", "low", "medium", "high", "xhigh", "max"];

// A model name's words in lower case (cliagent.nameWords):
// "gemini-4-argon-high" and "Gemini 4 Argon" share gemini, 4 and argon. A
// version stays whole (3.8 is no 3), and one written with a dash is the same
// version: claude-opus-5-5-high is Antigravity's "Claude Opus 5.5". Only
// short numbers on both sides, so a date (4-20250514) stays apart.
const DASHED_VERSION = /(^|[^\p{L}\p{N}.])(\d{1,2})-(\d{1,2})($|[^\p{L}\p{N}.])/gu;
export function nameWords(name) {
  return String(name ?? "")
    .replace(DASHED_VERSION, "$1$2.$3$4")
    .toLowerCase()
    .split(/[^\p{L}\p{N}.]+/u)
    .map((word) => word.replace(/^\.+|\.+$/gu, ""))
    .filter(Boolean);
}

// The per-model names a model's usage is stored under: its own, else its
// name without the effort word, else that name's effort-tiered entry
// (gemini-3.8-flash-high read gemini-3.8-flash-tiered; owner, 2026-10-22),
// else every model family it belongs to: a limit named after a family
// ("Fable", "Gemini 4 Argon") applies to the models whose name has all its
// words. An Argon chat shows Agy's general Gemini limits beside Argon's own
// (owner, 2026-11-12, later the same day: all of an account's limits for
// the model, not only the closest family's). The engine's own usageModel
// (the terminal, the phone) still takes the closest family only.
function usageModels(windows, model, includeNarrower = true) {
  const scopes = [...new Set(windows.map(usageScope))];
  const has = (name) => Boolean(name) && scopes.includes(name);
  const names = new Set();
  // The model's own entry, then every family that covers it as well: an
  // entry named exactly after the model does not hide a wider limit.
  if (has(model)) names.add(model);
  else {
    own: for (const word of EFFORT_WORDS) {
      if (!String(model ?? "").endsWith(`-${word}`)) continue;
      const base = model.slice(0, -word.length - 1);
      for (const name of [base, `${base}-tiered`]) {
        if (!has(name)) continue;
        names.add(name);
        break own;
      }
    }
  }
  const words = nameWords(model);
  for (const scope of scopes) {
    const family = nameWords(scope);
    if (family.length > 0 && family.every((word) => words.includes(word))) names.add(scope);
  }
  if (!includeNarrower) return [...names];
  // A brand's limit that applies (the account-wide one, or one named by a
  // single word: "Gemini") brings every narrower limit under that brand,
  // used or not (owner, 2026-11-15): every Claude chat shows Fable's beside
  // the account's own, every Agy Gemini chat Argon's beside Gemini's. A
  // model's own entry ("gemini-3.5-flash") is no brand: its siblings
  // ("gemini-3.5-flash-lite") stay off its chats.
  const wide = [...names].map(nameWords).filter((outer) => outer.length === 1);
  if (scopes.includes("")) wide.push([]);
  for (const scope of scopes) {
    const family = nameWords(scope);
    if (family.length > 0 && wide.some((outer) => outer.length < family.length && outer.every((word) => family.includes(word)))) names.add(scope);
  }
  return [...names];
}

// The windows that apply to a model: those for every model and those for
// this one, found by its per-model names (usageModels). AGY lists each
// model's quota under one entry, so the sheet and the meters read the same
// windows.
export function usageWindows(windows, model) {
  const list = windows ?? [];
  const named = usageModels(list, model);
  return list.filter((w) => !usageScope(w) || named.includes(usageScope(w)));
}

// The windows as the meters read them: {name, left, resetsIn}, the widest
// first (the whole account's, then each narrower family's). A family's own
// limit beside a wider one also has
//   family  what tells it from the wider one: its name without the wider
//           family's words and bare version numbers ("Fable", "Argon")
//   span    its span, when its name carries the family after it
//           ("Weekly Fable" is "Weekly")
export function limitWindows(reading, model, now = Date.now()) {
  if (!reading) return [];
  if (goTime(reading.read_at) === null) return null;
  const windows = usageWindows(reading.windows ?? [], model);
  const activeScopes = new Set(["", ...usageModels(windows, model, false)]);
  const words = new Map(windows.map((w) => [usageScope(w), nameWords(usageScope(w))]));
  const covers = (wide, family) => words.get(wide).length < words.get(family).length && words.get(wide).every((word) => words.get(family).includes(word));
  // Two families that both apply and neither covers the other (rare) keep
  // their whole names, so their windows of one span can be told apart.
  const beside = (family) => [...words.keys()].some((scope) => scope && scope !== family && !covers(scope, family) && !covers(family, scope));
  const shortName = (family) => {
    const wide = [...words.keys()].filter((w) => covers(w, family));
    if (wide.length === 0) return beside(family) ? String(family) : "";
    const theirs = wide.flatMap((w) => words.get(w));
    const kept = String(family).split(/[^\p{L}\p{N}.]+/u).filter((word) => word && !theirs.includes(word.toLowerCase()) && !/^[\d.]+$/u.test(word));
    return kept.length > 0 ? kept.join(" ") : String(family);
  };
  return windows
    .map((w, at) => ({ w, at, width: words.get(usageScope(w)).length }))
    .sort((a, b) => a.width - b.width || a.at - b.at)
    .map(({ w }) => {
      const name = String(w.name ?? "");
      const scope = usageScope(w);
      const family = scope ? shortName(scope) || (w.model ? "" : scope) : "";
      const span = reportedSpan(w) ?? name;
      const part = usableUsage(w, reading, now, activeScopes);
      return { name, ...part, ...(family ? { family } : {}), ...(span !== name ? { span } : {}) };
    });
}

const ABACUS = "abacus";

// config.AbacusAPIFormat from the model id (the window's AgentInfo has no
// provider options).
function abacusFormat(id) {
  if (id.startsWith("claude-")) return "anthropic";
  if (/^(gpt-5|gpt-6|o3|o4)/u.test(id)) return "responses";
  return "openai";
}

// config.SupportsThinkingToggle. Catwalk v3 (engine v0.100.0 on) names how a
// model thinks: only "toggleable" turns off ("always" cannot), as the
// engine's reasoningOptions (internal/agent/agent_dispatch_model.go). A model
// from an older engine has no such word and keeps the switch.
function supportsThinkingToggle(provider, model) {
  if (!model.can_reason || (model.reasoning_levels ?? []).length > 0) return false;
  const thinking = model.reasoning?.thinking;
  if (typeof thinking === "string" && thinking !== "toggleable") return false;
  if (provider.id !== ABACUS) return true;
  const id = String(model.id ?? "").toLowerCase();
  return abacusFormat(id) === "anthropic" || id.includes("deepseek") || id.startsWith("zai-org/") || id.includes("minimax");
}

function supportsFastMode(provider, model) {
  if (provider.type === "claude-code" || provider.type === "codex-cli") return true;
  const id = String(model.id ?? "");
  return provider.id === ABACUS && abacusFormat(id) === "responses" && !id.includes("nano") && !id.endsWith("-pro") && /^(gpt-|o3|o4)/u.test(id);
}

function supportsUltracode(provider, model) {
  return provider.type === "claude-code" && (model.reasoning_levels ?? []).length > 0;
}

// "(124K)": one decimal, ".0" dropped (elements.go:110-128).
function shortTokens(tokens) {
  let text;
  if (tokens >= 1_000_000) text = `${goFixed(tokens / 1_000_000, 1)}M`;
  else if (tokens >= 1_000) text = `${goFixed(tokens / 1_000, 1)}K`;
  else text = String(tokens);
  return text.replace(/\.0([KM])$/u, "$1");
}

// The details overlay's model block (sidebar.go:25-86, elements.go:58-149):
//   {name, via ("via Claude Code" or ""), reasoning ("Reasoning Max · FAST"),
//    usage: {percent: "62%", tokens: "(124K)", cost: "$0.00", warn, level} or null,
//    limits: [{name, left: " 14%", warn, level, resets}]}
// The provider comes from GET providers; one that list lacks keeps its id
// as its type and shows no "via" name.
export function modelInfo({ agent = null, providers = [], session = null, limits = [] } = {}) {
  const model = agent?.model_cfg ? agent : null;
  if (!model) return { name: "", via: "", reasoning: "", usage: null, limits: [] };
  const cfg = model.model_cfg;
  const catwalk = model.model ?? {};
  const found = (Array.isArray(providers) ? providers : []).find((p) => p?.id === cfg.provider);
  const provider = found ?? { id: cfg.provider, type: cfg.provider, name: "" };
  const parts = [];
  if (catwalk.can_reason) {
    if ((catwalk.reasoning_levels ?? []).length === 0) {
      if (!supportsThinkingToggle(provider, catwalk)) parts.push("Thinking");
      else parts.push(cfg.think ? "Thinking On" : "Thinking Off");
    } else {
      parts.push(`Reasoning ${formatReasoningEffort(cfg.reasoning_effort || catwalk.default_reasoning_effort || "")}`);
    }
  }
  if (supportsFastMode(provider, catwalk) && cfg.service_tier === "fast") parts.push("FAST");
  if (supportsUltracode(provider, catwalk) && cfg.ultracode) parts.push("Ultracode");
  let usage = null;
  if (session) {
    const tokens = (Number(session.completion_tokens) || 0) + (Number(session.prompt_tokens) || 0);
    const window = Number(catwalk.context_window) || 0;
    const percentage = window > 0 ? (tokens / window) * 100 : 0;
    usage = {
      percent: `${session.estimated_usage ? "~" : ""}${Math.trunc(percentage)}%`,
      tokens: `(${shortTokens(tokens)})`,
      cost: `$${goFixed(Number(session.cost) || 0, 2)}`,
      warn: percentage > 80,
      level: window > 0 ? meterLevel(100 - percentage) : "",
    };
  }
  return {
    name: catwalk.name ?? "",
    via: provider.name ? `via ${provider.name}` : "",
    reasoning: parts.join(" · "),
    usage,
    limits: limits.map((w) => ({
      name: w.name,
      left: windowPercent(w),
      warn: w.left < 20,
      level: meterLevel(w.left),
      resets: w.resetsIn != null && w.resetsIn > 0 ? `resets ${shortDuration(w.resetsIn)}` : "",
    })),
  };
}
