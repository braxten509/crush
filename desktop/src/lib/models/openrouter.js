// OpenRouter's "+" in the model menu (owner, 2026-10-22, pick B): its
// catalog is large, so only the models saved under the provider show in the
// menu; "+ Add model" under them opens a sheet that searches the account's
// catalog (GET …/providers/{id}/catalog, the account's preferences applied).
// OrcaRouter works the same way (owner, 2026-10-27).
import { flatModel, isCommandCode, isObscurify, isOrcaRouter, isTrustedRouter } from "./providers.js";

// OpenRouter: type "openrouter" from an engine before v0.100.0. Catwalk v3
// gives it the endpoint type "completions", so from v0.100.0 on it is known
// by its id, as the engine knows it (catwalk.InferenceProviderOpenRouter,
// internal/agent/coordinator.go buildProvider).
const isOpenRouter = (id, p) => p?.type === "openrouter" || id === "openrouter";

// The configured catalog providers that take saved
// models: [{id, name}].
export function addableProviders(cfg) {
  const out = [];
  for (const [id, p] of cfg?.providers ?? []) if ((isOpenRouter(id, p) || isTrustedRouter(id, p) || isOrcaRouter(id, p) || isObscurify(id, p)) && !p.disable) out.push({ id, name: p.name || id });
  return out;
}

// Whether the provider takes OpenRouter's host switches (Cheapest, FP8
// floor): OpenRouter only, OrcaRouter has no such setting.
export function hostSwitches(cfg, id) {
  for (const [pid, p] of cfg?.providers ?? []) if (pid === id) return isOpenRouter(pid, p);
  return false;
}

// Whether an OpenRouter provider asks for the cheapest host first (its
// cheapest_host, on unless turned off; owner, 2026-10-22).
export function cheapestHostOn(cfg, id) {
  for (const [pid, p] of cfg?.providers ?? []) if (pid === id) return p?.cheapest_host !== false;
  return true;
}

// Whether an OpenRouter provider refuses hosts compressed below FP8 (its
// quality_floor, on unless turned off; owner, 2026-10-22).
export function qualityFloorOn(cfg, id) {
  for (const [pid, p] of cfg?.providers ?? []) if (pid === id) return p?.quality_floor !== false;
  return true;
}

// Whether the provider has Command Code's Zero Data Retention switch.
export function zdrSwitch(cfg, id) {
  for (const [pid, p] of cfg?.providers ?? []) if (pid === id) return isCommandCode(pid, p);
  return false;
}

// Whether a Command Code provider asks for Zero Data Retention hosts
// (x-cmd-zdr: 1), off unless turned on.
export function zeroDataRetentionOn(cfg, id) {
  for (const [pid, p] of cfg?.providers ?? []) if (pid === id) return p?.zero_data_retention === true;
  return false;
}

const squash = (text) => String(text ?? "").replace(/\s+/g, "").toLowerCase();

// The catalog models whose name or id hold the words, spaces and case ignored.
export function catalogRows(catalog, query) {
  const words = squash(query);
  if (!words) return catalog;
  return catalog.filter((m) => squash(`${m.name}${m.id}`).includes(words));
}

const dollars = (n) => `$${Number(n.toFixed(2))}`;

// "$0.6 / $2.5" per million tokens in and out, or "free". The catalog comes
// as the engine sends it (its entries are saved as they are), so the price is
// read from either shape: catwalk v3's pricing or the older flat costs
// (flatModel).
export function priceText(model) {
  const flat = flatModel(model);
  const into = Number(flat?.cost_per_1m_in ?? 0);
  const out = Number(flat?.cost_per_1m_out ?? 0);
  if (into <= 0 && out <= 0) return "free";
  return `${dollars(into)} / ${dollars(out)}`;
}

// "262K", "1M": the context size in thousands or millions of tokens.
export function contextText(tokens) {
  const n = Number(tokens ?? 0);
  if (n <= 0) return "";
  if (n >= 1_000_000) return `${Number((n / 1_000_000).toFixed(1))}M`;
  return `${Math.round(n / 1000)}K`;
}

// The saved list with the picked models added after it, each once.
export function savedWith(saved, picked) {
  const out = [...(saved ?? [])];
  const have = new Set(out.map((m) => m.id));
  for (const m of picked) {
    if (have.has(m.id)) continue;
    have.add(m.id);
    out.push(m);
  }
  return out;
}

export const savedWithout = (saved, id) => (saved ?? []).filter((m) => m.id !== id);
