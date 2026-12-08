// The accounts and the fallback order as the engine holds them (GET
// fallback, internal/backend/fallback.go), read when Settings shows them and
// again on config_changed, so a change made elsewhere shows here too. Every
// change is saved at once; the engine's answer, when there is one, replaces
// what is shown.
import { api, SCOPE } from "../engine/api.js";
import { onEvent } from "../engine/events.js";
import { forgetLimits } from "../stores/limits.svelte.js";
import { notify } from "../stores/ui.svelte.js";
import { sign_in_run } from "../engine/commands.js";
import { kindsToRefresh } from "./blocks.js";

export const fallback = $state({
  loaded: false,
  accounts: [], // proto.AccountInfo[]: each tool's own login (id "") first
  order: { on: false, use_credits: true, blocks: [], lists: [] }, // lists: each picked model's own blocks
  stopRules: {}, // key ("kind" or "kind/id") → { five_hour?, weekly?, monthly?, mode? }
  error: "",
});

export function stopRuleKey(kind, id = "") {
  return id ? `${kind}/${id}` : String(kind ?? "");
}

export function normalizeStopRule(rule) {
  if (!rule || typeof rule !== "object") return null;
  const clean = {};
  for (const field of ["five_hour", "weekly", "monthly"]) {
    const val = Number(rule[field]);
    if (Number.isFinite(val) && val > 0) clean[field] = Math.min(100, Math.round(val));
  }
  if (Object.keys(clean).length === 0) return null;
  clean.mode = rule.mode === "all" ? "all" : "any";
  return clean;
}

export function accountStopRule(kind, id = "") {
  const key = stopRuleKey(kind, id);
  return normalizeStopRule(fallback.stopRules?.[key]);
}

export function formatStopRule(rule) {
  const clean = normalizeStopRule(rule);
  if (!clean) return "";
  const parts = [];
  if (clean.five_hour) parts.push(`${clean.five_hour}% 5h`);
  if (clean.weekly) parts.push(`${clean.weekly}% Wk`);
  if (clean.monthly) parts.push(`${clean.monthly}% Mo`);
  const sep = clean.mode === "all" && parts.length > 1 ? " & " : " · ";
  return `Stop ≤ ${parts.join(sep)}`;
}

function take(settings) {
  if (!settings || typeof settings !== "object") return;
  const accounts = Array.isArray(settings.accounts) ? settings.accounts : [];
  const refresh = kindsToRefresh(fallback.accounts, accounts);
  fallback.accounts = accounts;
  const stopRules = {};
  if (settings.stop_rules && typeof settings.stop_rules === "object") {
    for (const [key, rule] of Object.entries(settings.stop_rules)) {
      const clean = normalizeStopRule(rule);
      if (clean) stopRules[key] = clean;
    }
  }
  for (const a of accounts) {
    const clean = normalizeStopRule(a.stop_rule);
    if (clean) stopRules[stopRuleKey(a.kind, a.id)] = clean;
  }
  fallback.stopRules = stopRules;
  const order = settings.order ?? {};
  fallback.order = {
    on: Boolean(order.on),
    accounts_first: Boolean(order.accounts_first),
    use_credits: order.use_credits !== false,
    blocks: Array.isArray(order.blocks) ? order.blocks : [],
    lists: (Array.isArray(order.lists) ? order.lists : []).map((l) => ({ ...l, blocks: Array.isArray(l?.blocks) ? l.blocks : [] })),
  };
  fallback.loaded = true;
  for (const kind of refresh) api.refreshLimits(kind).catch((error) => console.error("account limits refresh failed", error));
}

const errorText = (error) => error?.message ?? String(error ?? "");

// Saves started, and saves not answered yet: an answer that is not the
// newest one never replaces a newer edit shown meanwhile.
let saves = 0;
let pending = 0;

export async function loadFallback() {
  const at = saves;
  try {
    const settings = await api.fallback();
    // A read started before a save, or landing while one waits, is older
    // than what is shown.
    if (at === saves && pending === 0) take(settings);
    fallback.error = "";
  } catch (error) {
    fallback.error = errorText(error);
  }
}

onEvent("config_changed", () => {
  if (fallback.loaded) loadFallback();
});

let saving = Promise.resolve();

// Saves the order; shown at once, the engine's answer replaces it. A refused
// order goes back to the saved one, with the reason above the list.
export function saveOrder(order) {
  const mine = ++saves;
  pending += 1;
  fallback.order = order;
  saving = saving.then(async () => {
    let answer;
    let failure = null;
    try {
      answer = await api.setFallbackOrder(order);
    } catch (error) {
      failure = error;
    }
    pending -= 1;
    if (failure) {
      notify("error", `Couldn't save the fallback order: ${errorText(failure)}`);
      // Show what is really saved, not the refused order (a newer save's
      // answer shows it otherwise).
      if (mine === saves) {
        await loadFallback();
        fallback.error = errorText(failure);
      }
      return;
    }
    if (mine === saves) take(answer);
    fallback.error = "";
  });
  return saving;
}

// Runs the sign-in command with no terminal: the tool opens the default
// browser, and the list shows the account signed in once it finishes.
async function signIn(login, openSignInTerminal) {
  if (!login?.login_argv?.length) return;
  const name = login.account?.name ?? "the account";
  if (login.account?.kind === "agy-cli") {
    await openSignInTerminal(login.login_argv, name);
    await loadFallback();
    // The tab closes when AGY ends, so say how it went.
    const id = login.account?.id;
    if (fallback.accounts.find((a) => a.kind === "agy-cli" && a.id === id)?.signed_in) notify("info", `Signed in to ${name}.`);
    else notify("error", `Signing in to ${name} didn't finish.`);
    return;
  }
  notify("info", `Finish signing in to ${name} in your browser.`, 0);
  let signedIn = false;
  try {
    signedIn = await sign_in_run(login.login_argv);
  } finally {
    await loadFallback();
  }
  if (signedIn) {
    notify("info", `Signed in to ${name}.`);
    const kind = login.account?.kind;
    if (kind) api.refreshLimits(kind).catch((error) => console.error("account limits refresh failed", error));
  } else {
    notify("error", `Signing in to ${name} didn't finish.`);
  }
}

export async function addAccount(kind, openSignInTerminal) {
  try {
    const login = await api.addAccount(kind);
    await loadFallback();
    await signIn(login, openSignInTerminal);
  } catch (error) {
    notify("error", `Couldn't add the account: ${errorText(error)}`);
  }
}

export async function signInAccount(id, openSignInTerminal) {
  try {
    await signIn(await api.signInAccount(id), openSignInTerminal);
  } catch (error) {
    notify("error", `Couldn't start the sign-in: ${errorText(error)}`);
  }
}

export async function renameAccount(id, name) {
  try {
    take(await api.renameAccount(id, name));
  } catch (error) {
    notify("error", `Couldn't rename the account: ${errorText(error)}`);
  }
}

// Puts one tool's accounts in a new order (ids, "" for the tool's own
// login), dragged in Settings. Shown at once; saved in the global config
// (options.account_order), which the engine lists accounts by everywhere.
export function saveAccountOrder(kind, ids) {
  const mine = fallback.accounts.filter((a) => a.kind === kind);
  const moved = ids.map((id) => mine.find((a) => a.id === id)).filter(Boolean);
  if (moved.length !== mine.length) return saving;
  let at = 0;
  fallback.accounts = fallback.accounts.map((a) => (a.kind === kind ? moved[at++] : a));
  const order = {};
  for (const a of fallback.accounts) (order[a.kind] ??= []).push(a.id);
  const ticket = ++saves;
  pending += 1;
  saving = saving.then(async () => {
    try {
      await api.setConfig(SCOPE.global, "options.account_order", order);
      pending -= 1;
    } catch (error) {
      pending -= 1;
      notify("error", `Couldn't save the account order: ${errorText(error)}`);
      if (ticket === saves) await loadFallback();
    }
  });
  return saving;
}

export function saveAccountStopRule(kind, id, rule) {
  const key = stopRuleKey(kind, id);
  const clean = normalizeStopRule(rule);
  const next = { ...fallback.stopRules };
  if (clean) next[key] = clean;
  else delete next[key];
  fallback.stopRules = next;
  fallback.accounts = fallback.accounts.map((a) => (a.kind === kind && (a.id ?? "") === (id ?? "") ? { ...a, stop_rule: clean ?? undefined } : a));
  const ticket = ++saves;
  pending += 1;
  saving = saving.then(async () => {
    try {
      if (Object.keys(next).length === 0) await api.removeConfig(SCOPE.global, "options.account_stop_rules");
      else await api.setConfig(SCOPE.global, "options.account_stop_rules", next);
      pending -= 1;
    } catch (error) {
      pending -= 1;
      notify("error", `Couldn't save the stop rule: ${errorText(error)}`);
      if (ticket === saves) await loadFallback();
    }
  });
  return saving;
}

export async function removeAccount(id) {
  const removed = fallback.accounts.find((a) => a.id === id);
  try {
    take(await api.removeAccount(id));
    if (removed?.kind) forgetLimits(removed.kind, id);
  } catch (error) {
    notify("error", `Couldn't remove the account: ${errorText(error)}`);
  }
}

// Spends one of a Codex account's free refills; the new limits arrive as a
// limits event.
export async function useRefill(kind, account) {
  try {
    const result = await api.useRefill(kind, account ?? "");
    const outcome = result?.outcome ?? "";
    if (outcome === "reset" || outcome === "alreadyRedeemed") notify("info", "Usage refilled.");
    else if (outcome === "nothingToReset") notify("info", "Nothing to refill yet: the usage isn't used up.");
    else if (outcome === "noCredit") notify("info", "No free refills are left.");
  } catch (error) {
    notify("error", `Couldn't use a refill: ${errorText(error)}`);
  }
}
