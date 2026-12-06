// The right panel's own state and the values its parts share (P3.8).
//
//   panel                  {detailsOpen, focused}. detailsOpen: the details
//                          overlay (SIDE-003), kept while the panel shows, as the
//                          terminal keeps detailsOpen (keypress.go:588-591), drawn only
//                          while the panel is hidden. focused: focus is in the panel
//   toggleDetails(), closeDetails()
//   meterNow(now)          meterModel for the shown chat (SIDE-007, SIDE-014, SIDE-019 to SIDE-024)
//   modelNow(now)          modelInfo for the details overlay's header
//   sectionRows({max})     the FILES, LSP, MCP and SKILLS rows (SIDE-008 to SIDE-011)
//   setPanelBody(el), panelBody()   the panel's scrolling body, for the panel keys (SIDE-012)
//   viewing                {fit, state, name, size}: what the picture viewer shows (4.5),
//                          kept by ImageViewer for the probe; state "idle", "loading",
//                          "shown" or "failed"
//   customizing            {cursor, picked}: the open Customize Composer form's rows
//   helpNow()              the help sheet's state for panel/help.js (SIDE-029, SIDE-035, TYPE-039)
//   toField(from)          focus back to the typing box (SIDE-012 Tab, SIDE-002)
//
// Everything is read from the stores' state (design 1.5.3); nothing here asks
// the engine for anything. panel.needsInit is the answer HelpSheet asks for
// when help opens with no chat shown.
import { cliState } from "../../lib/accounts/state.svelte.js";
import { compactionLimit } from "../../lib/compaction.js";
import { fallback } from "../../lib/fallback/store.svelte.js";
import { cliKind, footerItems, limitKind, limitWindows, meterModel, modelInfo } from "../../lib/footer.js";
import { fileRows, modifiedFiles } from "../../lib/modified.js";
import { accountMeters, modelTotalWindows } from "../../lib/stores/accountmeters.svelte.js";
import { composer, focusField, hasChips } from "../../lib/stores/composer.svelte.js";
import { conn } from "../../lib/stores/connection.svelte.js";
import { limits, limitsKey } from "../../lib/stores/limits.svelte.js";
import { queue } from "../../lib/stores/queue.svelte.js";
import { busy, sessions } from "../../lib/stores/sessions.svelte.js";
import { todos } from "../../lib/stores/todos.svelte.js";
import { setFocus, ui } from "../../lib/stores/ui.svelte.js";
import { ws } from "../../lib/stores/workspace.svelte.js";
import { agentNow } from "../../lib/live/helpers.svelte.js";
import { lspRows, mcpRows, skillRows } from "./rows.js";

export const panel = $state({ detailsOpen: false, focused: false, needsInit: false });

// The panel width, in picture px, its meters' words need to show whole
// (Meters.svelte measures it; App.svelte keeps the panel at least this wide).
export const meterRoom = $state({ width: 0 });
// The same for the chat list's New chat and New terminal (ChatList.svelte).
export const listRoom = $state({ width: 0 });

export const customizing = $state({ cursor: 0, picked: [] });

export const viewing = $state({ fit: true, state: "idle", name: "", size: "", pen: false, lines: 0 });

export function toggleDetails() {
  panel.detailsOpen = !panel.detailsOpen;
}

export function closeDetails() {
  panel.detailsOpen = false;
}

const shownSession = () => (sessions.currentId ? (sessions.byId[sessions.currentId] ?? null) : null);

export { agentNow };

// The reading of the account the agent runs on, or null.
function readingNow() {
  const agent = agentNow();
  const kind = limitKind(agent, ws.providers);
  return kind ? (limits.byKind[limitsKey(kind, agent?.model_cfg?.account ?? "")] ?? null) : null;
}

// The agent CLI's windows for the model: null while checking, [] for none.
// When top-right totals mode is on, combines all signed-in accounts of that
// provider for the active chat's model instead of one account.
function windowsNow(now, { totals = false } = {}) {
  const agent = agentNow();
  const kind = limitKind(agent, ws.providers);
  if (!kind) return [];
  const model = agent?.model_cfg?.model ?? "";
  if (totals) {
    return modelTotalWindows({
      kind,
      model,
      accounts: fallback.accounts,
      byKind: limits.byKind,
      fallbackOrder: fallback.order,
      stopRules: fallback.stopRules,
      providers: ws.providers,
      cliSignedIn: cliState.loaded ? cliState.providers : null,
      now,
    });
  }
  return limitWindows(readingNow(), model, now);
}

// The account the agent runs on, with its free refills (Codex), for the
// meters' "Use one" button.
export function refillNow() {
  const reading = readingNow();
  return {
    kind: reading?.kind ?? "",
    account: reading?.account ?? "",
    count: Number(reading?.refills) || 0,
    expiresAt: reading?.refill_expires_at ?? "",
  };
}

const creditFormat = new Intl.NumberFormat("en-US", { maximumFractionDigits: 0 });

export function creditsNow() {
  const reading = readingNow();
  if (reading?.kind !== "codex-cli") return "";
  if (reading.unlimited_credits) return "Unlimited";
  const balance = reading.credit_balance?.trim();
  return balance ? `${creditFormat.format(balance)} left` : "";
}

export function meterNow(now = Date.now()) {
  const agent = agentNow();
  const session = shownSession();
  const limit = compactionLimit({ agent, session, providers: ws.providers, options: ws.config?.options });
  const totals = Boolean(accountMeters.hideTopLimits) && Boolean(limitKind(agent, ws.providers));
  return meterModel({ items: footerItems(ws.config), session, limit, limits: windowsNow(now, { totals }), api: Boolean(agent?.model_cfg?.provider) && !cliKind(agent, ws.providers), refills: refillNow().count, totals });
}

export function modelNow(now = Date.now()) {
  return modelInfo({ agent: agentNow(), providers: ws.providers, session: shownSession(), limits: windowsNow(now) ?? [] });
}

// Each list as {rows, more}; files' more is its "…and N more" text, the
// others' a count (rows.js).
export function sectionRows({ max = Infinity } = {}) {
  const sid = sessions.currentId;
  return {
    files: fileRows(modifiedFiles(sid ? ws.files[sid] : []), { cwd: conn.project.path || conn.project.cwd, max }),
    lsp: lspRows(ws.lsps, { max }),
    mcp: mcpRows(ws.mcps, ws.config?.mcp, { max }),
    skills: skillRows(ws.skills, ws.config?.options?.disabled_skills, { max }),
  };
}

let body = null;

export function setPanelBody(element) {
  body = element;
}

export function panelBody() {
  return body;
}

export function helpNow() {
  const sid = sessions.currentId;
  const queued = sid ? (queue.bySession[sid]?.count ?? 0) : 0;
  const unfinished = (sessions.byId[sid]?.todos ?? []).some((t) => t?.status !== "completed");
  const slot = ui.slot ? { entries: ui.slot.props?.help ?? [], collapsedHelp: ui.slot.props?.collapsedHelp ?? "" } : null;
  return {
    screen: sid ? "chat" : panel.needsInit ? "init" : "landing",
    focus: ui.focus,
    busy: sid ? busy(sid) : false,
    queued,
    hasSession: Boolean(sid),
    typed: Boolean(composer.drafts[sid ?? ""]?.text),
    focusOnly: ws.config?.options?.tui?.composer_focus_only === true,
    images: agentNow()?.model?.supports_attachments === true,
    chips: hasChips(),
    backgroundable: false, // phase 6 brings background commands (help.go:44-46)
    pills: todos.open && unfinished && queued > 0,
    slot,
  };
}

// The composer's own focusField (P3.7) first; while that leaves focus where
// it was (in `from`, or nowhere), the conversation's typing field itself.
export function toField(from = null, doc = globalThis.document) {
  focusField();
  const active = doc?.activeElement;
  if (doc && (!active || active === doc.body || from?.contains(active))) {
    doc.querySelector("main.conversation textarea, main.conversation [contenteditable='true']")?.focus({ preventScroll: true });
  }
  if (ui.focus === "panel") setFocus(ui.slot ? "slot" : "composer");
}
