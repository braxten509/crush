<script>
  // The Settings page (desktop-design-5-6 2.13, look 5.13; SET-003 to
  // SET-037; owner 2026-10-19: a full page, not a sheet). It takes the middle
  // column's place (lib/mainview.js, kind "settings") while SettingsNav
  // lists the sections in the left column; this page shows the chosen
  // section's rows and slides them in when the section changes. Every other
  // option stays a crush.json or crushrc setting the engine honors. Each row
  // shows the effective value from the config (re-read on config_changed, so
  // the terminal's changes show too); the small sheets of 2.12 open over the
  // page from their rows. Esc goes back to the chats.
  import { onMount } from "svelte";
  import { openDialog } from "../../lib/dialogs.js";
  import { bindKey } from "../../lib/keys.js";
  import { slidePage } from "../../lib/motion.js";
  import { closeSettings, settingsPage, settingsSections } from "../../lib/settings/page.svelte.js";
  import { runAction } from "../../lib/actions.js";
  import { api } from "../../lib/engine/api.js";
  import { crushDirs, open_link, remotePasswordExists } from "../../lib/engine/commands.js";
  import { refreshModels } from "../../lib/models/store.svelte.js";
  import {
    DEFAULT_AUTOCOMPACT,
    autoBackgroundSeconds,
    DEFAULT_CHECK_IN,
    DEFAULT_INTERRUPT_AFTER_TOOL_CALLS,
    DEFAULT_STALL_RETRY,
    NOTIFICATION_STYLES,
    notificationStyle,
    options,
    setAgentCpus,
    setCheckInMinutes,
    setInterruptAfterToolCalls,
    toggleInterruptSubAgents,
    setStallRetrySeconds,
    setLaunchTarget,
    setSidebarShown,
    toggleAgentCpus,
    toggleAutoEmbedChats,
    toggleComposerFocusOnly,
    toggleCodexAPICompactBeforePriceStep,
    toggleThoughtLine,
    toggleZenFreeDeepSeekFullContext,
    tui,
  } from "../../lib/settings/store.svelte.js";
  import { chooseAppearance, chosenTheme, theme } from "../../lib/themes/current.svelte.js";
  import { notify, panelSetting } from "../../lib/stores/ui.svelte.js";
  import { seamless, setSeamless } from "../../lib/stores/seamless.svelte.js";
  import { accountMeters, setAccountMeters, setProviderTotals, setTotalsHideTopLimits } from "../../lib/stores/accountmeters.svelte.js";
  import CompactionModel from "./CompactionModel.svelte";
  import FallbackOrder from "./FallbackOrder.svelte";
  import ProviderAccounts from "./ProviderAccounts.svelte";

  let checkIn = $state(String(options().check_in_minutes ?? DEFAULT_CHECK_IN));
  let interruptAfterToolCalls = $state(String(options().interrupt_after_tool_calls ?? DEFAULT_INTERRUPT_AFTER_TOOL_CALLS));
  let stallRetry = $state(String(options().stall_retry_seconds ?? DEFAULT_STALL_RETRY));
  let cpus = $state(String(options().agent_cpus ?? ""));
  let hasPassword = $state(false);
  let chatSearch = $state(null);
  let editing = $state(""); // the focused field: check-in, tool limit, stuck-reply wait, CPUs, or ""
  let atFocus = ""; // its text when it took the focus
  let saving = $state({}); // key → true while its save is in flight

  async function runSave(key, fn) {
    if (saving[key]) return false;
    saving = { ...saving, [key]: true };
    try {
      return await fn();
    } finally {
      const next = { ...saving };
      delete next[key];
      saving = next;
    }
  }

  // A field not being typed in follows the config, so leaving it untouched
  // never writes an old value over a change made elsewhere.
  $effect(() => {
    const minutes = String(options().check_in_minutes ?? DEFAULT_CHECK_IN);
    const toolCalls = String(options().interrupt_after_tool_calls ?? DEFAULT_INTERRUPT_AFTER_TOOL_CALLS);
    const stall = String(options().stall_retry_seconds ?? DEFAULT_STALL_RETRY);
    const set = String(options().agent_cpus ?? "");
    if (editing !== "check_in") checkIn = minutes;
    if (editing !== "interrupt_after_tool_calls") interruptAfterToolCalls = toolCalls;
    if (editing !== "stall_retry") stallRetry = stall;
    if (editing !== "cpus") cpus = set;
  });

  const section = $derived(settingsPage.section);
  // The slide's side: a later section comes in from the right.
  let dir = $state(1);
  let last = settingsPage.section;
  $effect(() => {
    const next = settingsPage.section;
    const order = settingsSections().map((s) => s.id);
    dir = order.indexOf(next) >= order.indexOf(last) ? 1 : -1;
    last = next;
  });

  const memoryText = $derived(Number(options().memory_limit_gb) > 0 ? `${options().memory_limit_gb} GB` : "No limit");
  const styleLabel = $derived(NOTIFICATION_STYLES.find((s) => s.id === notificationStyle())?.label ?? "Auto");
  const chatSearchSub = $derived.by(() => {
    const base = "Uses Tinfoil (nomic-embed-text) when a chat closes and updates if you add more later";
    if (!chatSearch) return base;
    if (chatSearch.running) {
      const done = Number(chatSearch.done ?? 0) + Number(chatSearch.skipped ?? 0);
      const total = Number(chatSearch.total ?? 0);
      return total > 0 ? `Indexing older chats… ${done}/${total}` : "Indexing older chats…";
    }
    if (chatSearch.last_error) return `${base} · Last error: ${chatSearch.last_error}`;
    const n = Number(chatSearch.indexed_chats ?? 0);
    return n > 0 ? `${base} · ${n.toLocaleString("en-US")} chats indexed` : base;
  });

  $effect(() => {
    if (section !== "work") return;
    let alive = true;
    const poll = () => {
      api
        .chatSearchStatus()
        .then((st) => {
          if (alive) chatSearch = st;
        })
        .catch(() => {});
    };
    poll();
    const id = setInterval(poll, 3000);
    return () => {
      alive = false;
      clearInterval(id);
    };
  });

  // A field saves on Enter and when it loses the focus.
  async function saveCheckIn() {
    editing = "";
    if (checkIn === atFocus) return; // focused but not changed: nothing to save
    if (String(options().check_in_minutes ?? DEFAULT_CHECK_IN) === checkIn.trim()) return;
    if (!(await runSave("check_in", () => setCheckInMinutes(checkIn)))) checkIn = String(options().check_in_minutes ?? DEFAULT_CHECK_IN);
  }

  async function saveInterruptAfterToolCalls() {
    editing = "";
    if (interruptAfterToolCalls === atFocus) return;
    if (String(options().interrupt_after_tool_calls ?? DEFAULT_INTERRUPT_AFTER_TOOL_CALLS) === interruptAfterToolCalls.trim()) return;
    if (!(await runSave("interrupt_after_tool_calls", () => setInterruptAfterToolCalls(interruptAfterToolCalls)))) {
      interruptAfterToolCalls = String(options().interrupt_after_tool_calls ?? DEFAULT_INTERRUPT_AFTER_TOOL_CALLS);
    }
  }

  async function saveStallRetry() {
    editing = "";
    if (stallRetry === atFocus) return;
    if (String(options().stall_retry_seconds ?? DEFAULT_STALL_RETRY) === stallRetry.trim()) return;
    if (!(await runSave("stall_retry", () => setStallRetrySeconds(stallRetry)))) stallRetry = String(options().stall_retry_seconds ?? DEFAULT_STALL_RETRY);
  }

  async function saveCpus() {
    editing = "";
    if (cpus === atFocus) return;
    if (String(options().agent_cpus ?? "") === cpus.trim()) return;
    await runSave("cpus", () => setAgentCpus(cpus));
  }

  // Enter in a field saves it (the field's blur saves).
  function fieldKey(event) {
    if (event.key === "Enter") {
      event.preventDefault();
      event.currentTarget.blur();
    }
  }

  let configDirs = $state([]);

  onMount(() => {
    const unbind = bindKey("main", "Escape", () => {
      if (document.activeElement?.tagName === "INPUT") return false;
      closeSettings();
      return true;
    });
    refreshModels();
    remotePasswordExists()
      .then((exists) => (hasPassword = exists))
      .catch(() => {});
    // The config folders, as About shows them (2.13, 2.28).
    crushDirs()
      .then((dirs) => (configDirs = (dirs?.lines ?? []).slice(0, 2)))
      .catch(() => {});
    return unbind;
  });
</script>

<div class="settings-page" data-probe="settings-page">
  {#key section}
    <div class="page" in:slidePage={{ dir }}>
      <h2 class="title">{settingsSections().find((s) => s.id === section)?.label ?? section}</h2>
      <div class="rows" class:wide={section === "accounts"} data-settings-rows>
  {#if section === "appearance"}
    <div class="row">
      <span class="name">Theme</span>
      <span class="value">{chosenTheme()}{theme.name !== chosenTheme() ? ` (showing ${theme.name})` : ""}</span>
      <button type="button" class="act" onclick={() => openDialog("theme")}>Change…</button>
    </div>
    <div class="row">
      <span class="name">Mode</span>
      <span class="choices" role="radiogroup" aria-label="Mode">
        {#each [["light", "Light"], ["dark", "Dark"], ["system", "Same as system"]] as [id, label] (id)}
          <button type="button" class="choice" role="radio" aria-checked={theme.appearance === id} onclick={() => chooseAppearance(id)}>{label}</button>
        {/each}
      </span>
    </div>
    <div class="row">
      <span class="name">Show the right panel</span>
      <button type="button" class="switch" role="switch" aria-checked={!panelSetting.off} aria-label="Show the right panel" onclick={() => setSidebarShown(panelSetting.off)}></button>
    </div>
    <div class="row">
      <span class="name">Show every account's usage</span>
      <button type="button" class="switch" role="switch" aria-checked={accountMeters.on} aria-label="Show every account's usage" onclick={() => setAccountMeters(!accountMeters.on)}></button>
    </div>
    <div class="row">
      <span class="name">Show combined usage by provider</span>
      <button type="button" class="switch" role="switch" aria-checked={accountMeters.totalsOn} aria-label="Show combined usage by provider" onclick={() => setProviderTotals(!accountMeters.totalsOn)}></button>
    </div>
    <div class="row">
      <div class="label-col">
        <span class="name">Show combined totals in the top-right meters</span>
        <span class="sub">Shows total usage left and soonest refill across accounts</span>
      </div>
      <button type="button" class="switch" role="switch" aria-checked={accountMeters.hideTopLimits} aria-label="Show combined totals in the top-right meters" onclick={() => setTotalsHideTopLimits(!accountMeters.hideTopLimits)}></button>
    </div>
  {/if}
  {#if section === "typing"}
    <div class="row" class:saving={Boolean(saving.composer_focus_only)}>
      <span class="name">Keep focus on the typing box</span>
      {#if saving.composer_focus_only}<span class="saving-text">Saving…</span>{/if}
      <button type="button" class="switch" role="switch" disabled={Boolean(saving.composer_focus_only)} aria-checked={tui().composer_focus_only === true} aria-label="Keep focus on the typing box" onclick={() => runSave("composer_focus_only", toggleComposerFocusOnly)}></button>
    </div>
    <div class="row" class:saving={Boolean(saving.thought_line)}>
      <span class="name">Show the model's newest thought while busy</span>
      {#if saving.thought_line}<span class="saving-text">Saving…</span>{/if}
      <button type="button" class="switch" role="switch" disabled={Boolean(saving.thought_line)} aria-checked={tui().thought_line !== false} aria-label="Show the model's newest thought while busy" onclick={() => runSave("thought_line", toggleThoughtLine)}></button>
    </div>
    <div class="row">
      <span class="name">Composer footer</span>
      <button
        type="button"
        class="act"
        onclick={() => {
          closeSettings();
          runAction("composer.customize");
        }}>Customize…</button
      >
    </div>
  {/if}
  {#if section === "work"}
    <CompactionModel />
    <div class="row">
      <span class="name">Compaction limit for API chats</span>
      <span class="value">{(Number(options().auto_compact_token_limit) || DEFAULT_AUTOCOMPACT).toLocaleString("en-US")} tokens</span>
      <button type="button" class="act" onclick={() => openDialog("autocompact")}>Change…</button>
    </div>
    <div class="row">
      <span class="name">Move commands to the background after</span>
      <span class="value">{autoBackgroundSeconds(options())} seconds</span>
      <button type="button" class="act" onclick={() => openDialog("auto_background")}>Change…</button>
    </div>
    <div class="row" class:saving={Boolean(saving.codex_compact)}>
      <div class="label-col">
        <span class="name">Codex API compacts before the price goes up</span>
        <span class="sub">At 240,000 tokens</span>
      </div>
      {#if saving.codex_compact}<span class="saving-text">Saving…</span>{/if}
      <button
        type="button"
        class="switch"
        role="switch"
        disabled={Boolean(saving.codex_compact)}
        aria-checked={options().codex_api_compact_before_price_step !== false}
        aria-label="Codex API compacts before the price goes up"
        onclick={() => runSave("codex_compact", toggleCodexAPICompactBeforePriceStep)}></button>
    </div>
    <div class="row" class:saving={Boolean(saving.zen_full)}>
      <span class="name">Free DeepSeek keeps its whole 1,000,000 tokens</span>
      {#if saving.zen_full}<span class="saving-text">Saving…</span>{/if}
      <button
        type="button"
        class="switch"
        role="switch"
        disabled={Boolean(saving.zen_full)}
        aria-checked={options().opencode_zen_free_deepseek_full_context === true}
        aria-label="Free DeepSeek keeps its whole 1,000,000 tokens"
        onclick={() => runSave("zen_full", toggleZenFreeDeepSeekFullContext)}></button>
    </div>
    <div class="row" class:saving={Boolean(saving.check_in)}>
      <div class="label-col">
        <span class="name">Check-in messages every</span>
        <span class="sub">0 turns check-ins off</span>
      </div>
      {#if saving.check_in}<span class="saving-text">Saving…</span>{/if}
      <span class="field"><input type="text" inputmode="numeric" disabled={Boolean(saving.check_in)} bind:value={checkIn} onfocus={() => ((editing = "check_in"), (atFocus = checkIn))} onblur={saveCheckIn} onkeydown={fieldKey} aria-label="Check-in minutes" /><span class="unit">minutes</span></span>
    </div>
    <div class="row" class:saving={Boolean(saving.interrupt_after_tool_calls)}>
      <div class="label-col">
        <span class="name">Interrupt after</span>
        <span class="sub">Consecutive tool calls without an update (0 disables)</span>
      </div>
      {#if saving.interrupt_after_tool_calls}<span class="saving-text">Saving…</span>{/if}
      <span class="field"><input type="text" inputmode="numeric" disabled={Boolean(saving.interrupt_after_tool_calls)} bind:value={interruptAfterToolCalls} onfocus={() => ((editing = "interrupt_after_tool_calls"), (atFocus = interruptAfterToolCalls))} onblur={saveInterruptAfterToolCalls} onkeydown={fieldKey} aria-label="Tool calls without an update" /><span class="unit">calls</span></span>
    </div>
    <div class="row" class:saving={Boolean(saving.interrupt_sub_agents)}>
      <span class="name">Interrupt sub-agents too</span>
      {#if saving.interrupt_sub_agents}<span class="saving-text">Saving…</span>{/if}
      <button
        type="button"
        class="switch"
        role="switch"
        disabled={Boolean(saving.interrupt_sub_agents)}
        aria-checked={options().interrupt_sub_agents !== false}
        aria-label="Interrupt sub-agents too"
        onclick={() => runSave("interrupt_sub_agents", toggleInterruptSubAgents)}></button>
    </div>
    <div class="row" class:saving={Boolean(saving.stall_retry)}>
      <div class="label-col">
        <span class="name">Ask again when a reply is stuck</span>
        <span class="sub">Codex and Claude · 0 keeps each tool's own limit</span>
      </div>
      {#if saving.stall_retry}<span class="saving-text">Saving…</span>{/if}
      <span class="field"><input type="text" inputmode="numeric" disabled={Boolean(saving.stall_retry)} bind:value={stallRetry} onfocus={() => ((editing = "stall_retry"), (atFocus = stallRetry))} onblur={saveStallRetry} onkeydown={fieldKey} aria-label="Seconds before a stuck reply is asked again" /><span class="unit">seconds</span></span>
    </div>
    <div class="row" class:saving={Boolean(saving.auto_embed_chats)}>
      <div class="label-col">
        <span class="name">Auto-index closed chats for search</span>
        <span class="sub">{chatSearchSub}</span>
      </div>
      {#if saving.auto_embed_chats}<span class="saving-text">Saving…</span>{/if}
      <button
        type="button"
        class="switch"
        role="switch"
        disabled={Boolean(saving.auto_embed_chats)}
        aria-checked={options().auto_embed_chats === true}
        aria-label="Auto-index closed chats for search"
        onclick={() =>
          runSave("auto_embed_chats", async () => {
            await toggleAutoEmbedChats();
            api
              .chatSearchStatus()
              .then((st) => (chatSearch = st))
              .catch(() => {});
          })}></button>
    </div>
    <div class="row">
      <span class="name">Sub-agent instructions</span>
      <button type="button" class="act" onclick={() => openDialog("subagent_instructions")}>Edit…</button>
    </div>
    <!-- The shared memory list every agent gets each turn, which links to all
         the other memory notes (internal/agent/memory.go), in the desktop's
         editor for .md files (owner, 2026-11-03). -->
    <div class="row">
      <span class="name">Main memory file</span>
      <span class="value">MEMORY.md</span>
      <button type="button" class="act" onclick={() => open_link("~/.local/share/agent-memory/MEMORY.md", "~").catch((error) => notify("error", error?.message ?? String(error)))}>Open…</button>
    </div>
  {/if}
  {#if section === "system"}
      <div class="row">
        <span class="name">Memory limit</span>
        <span class="value">{memoryText}</span>
        <button type="button" class="act" onclick={() => openDialog("memory_limit")}>Change…</button>
      </div>
      <div class="row" class:saving={Boolean(saving.agent_cpus_enabled)}>
        <span class="name">Run AI work on part of the CPU</span>
        {#if saving.agent_cpus_enabled}<span class="saving-text">Saving…</span>{/if}
        <button type="button" class="switch" role="switch" disabled={Boolean(saving.agent_cpus_enabled)} aria-checked={options().agent_cpus_enabled === true} aria-label="Run AI work on part of the CPU" onclick={() => runSave("agent_cpus_enabled", toggleAgentCpus)}></button>
      </div>
      <div class="row" class:saving={Boolean(saving.cpus)}>
        <div class="label-col">
          <span class="name">CPUs for AI work</span>
          <span class="sub">Leave empty to pick automatically</span>
        </div>
        {#if saving.cpus}<span class="saving-text">Saving…</span>{/if}
        <span class="field"><input class="wide-input" type="text" disabled={Boolean(saving.cpus)} bind:value={cpus} onfocus={() => ((editing = "cpus"), (atFocus = cpus))} onblur={saveCpus} onkeydown={fieldKey} placeholder="detect" aria-label="CPUs for AI work" /></span>
      </div>
  {/if}
  {#if section === "notifications"}
    <div class="row">
      <span class="name">Notification style</span>
      <span class="value">{styleLabel}</span>
      <button type="button" class="act" onclick={() => openDialog("notifications")}>Change…</button>
    </div>
  {/if}
  {#if section === "accounts"}
    <ProviderAccounts />
  {/if}
  {#if section === "fallback"}
    <div class="row">
      <div class="label-col">
        <span class="name">Seamless model switching</span>
        <span class="sub">Hide switch lines, errors and the automatic "continue" when a chat moves to another model</span>
      </div>
      <button type="button" class="switch" role="switch" aria-checked={seamless.on} aria-label="Seamless model switching" onclick={() => setSeamless(!seamless.on)}></button>
    </div>
    <FallbackOrder />
  {/if}
  {#if section === "phone"}
    <div class="row" class:saving={Boolean(saving.launch_target)}>
      <span class="name">Phone opens new chats in</span>
      {#if saving.launch_target}<span class="saving-text">Saving…</span>{/if}
      <span class="choices" role="radiogroup" aria-label="Phone opens new chats in">
        {#each [["terminal", "Terminal"], ["desktop", "Desktop"]] as [id, label] (id)}
          <button type="button" class="choice" role="radio" disabled={Boolean(saving.launch_target)} aria-checked={(options().remote_launch_target || "terminal") === id} onclick={() => runSave("launch_target", () => setLaunchTarget(id))}>{label}</button>
        {/each}
      </span>
    </div>
    <div class="row">
      <span class="name">Launcher password</span>
      <span class="value">{hasPassword ? "Set" : "Not set"}</span>
      <button type="button" class="act" onclick={() => openDialog("launcher_password")}>Set password…</button>
    </div>
  {/if}
  {#if section === "providers"}
    <div class="row" class:saving={Boolean(saving.providers_refresh)}>
      <span class="name">Provider list</span>
      {#if saving.providers_refresh}<span class="saving-text">Saving…</span>{/if}
      <button type="button" class="act" disabled={Boolean(saving.providers_refresh)} onclick={() => runSave("providers_refresh", () => runAction("providers.refresh"))}>Refresh</button>
    </div>
  {/if}
      </div>
      
    </div>
  {/key}
  <p class="quiet">Other settings are read from crush.json and crushrc{configDirs.length ? ` in ${configDirs.join(" and ")}` : ""}.</p>
</div>

<style>
  .settings-page {
    position: relative;
    display: flex;
    flex-direction: column;
    min-width: 0;
    min-height: 0;
    overflow-y: auto;
    padding: calc(28 * var(--px)) calc(40 * var(--px)) calc(30 * var(--px));
  }
  .title {
    margin: 0 0 calc(18 * var(--px));
    font: var(--t-title);
    letter-spacing: -0.01em;
    color: var(--ink);
  }
  /* Rows stop at a reading width (owner, 2026-10-20), so each switch sits
     near its name; names start on the title's edge. */
  .rows {
    max-width: calc(840 * var(--px));
    border-top: 1px solid var(--rule-control);
  }
  .rows.wide {
    max-width: none;
  }
  .rows .row {
    min-height: calc(56 * var(--px));
    padding: calc(6 * var(--px)) 0;
    border-bottom: 1px solid var(--rule-control);
  }

  .row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: calc(8 * var(--px)) calc(16 * var(--px));
    min-height: calc(48 * var(--px));
  }
  .row.saving {
    opacity: 0.65;
  }
  .saving-text {
    flex: none;
    font: var(--t-small);
    font-style: italic;
    color: var(--slate);
  }
  .label-col {
    flex: 1 1 calc(220 * var(--px));
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: calc(2 * var(--px));
  }
  .name {
    flex: 1;
    min-width: 0;
    font: var(--t-item);
    color: var(--ink);
  }
  .label-col .name {
    flex: none;
  }
  .sub {
    font: var(--t-small);
    color: var(--slate);
  }
  .value {
    font: var(--t-small);
    color: var(--slate);
  }
  .act,
  .choice {
    height: calc(36 * var(--px));
    padding: 0 calc(16 * var(--px));
    border: 1px solid var(--rule-control);
    border-radius: 0;
    background: var(--control-rest);
    font: var(--t-button);
    color: var(--ink);
    cursor: pointer;
  }
  .act:disabled,
  .choice:disabled,
  .switch:disabled {
    cursor: default;
  }
  .act:hover,
  .choice:hover {
    background: var(--control-hover);
  }
  .choice[aria-checked="true"] {
    background: var(--band);
    border-color: var(--ink);
  }
  .choices {
    display: flex;
    gap: calc(8 * var(--px));
  }
  .switch {
    position: relative;
    flex: none;
    width: calc(44 * var(--px));
    height: calc(24 * var(--px));
    border: 1px solid var(--rule-control);
    border-radius: 0;
    background: var(--control-rest);
    cursor: pointer;
  }
  .switch::after {
    content: "";
    position: absolute;
    top: calc(3 * var(--px));
    left: calc(3 * var(--px));
    width: calc(16 * var(--px));
    height: calc(16 * var(--px));
    background: var(--rule-control);
  }
  .switch[aria-checked="true"] {
    border-color: var(--ink);
  }
  .switch[aria-checked="true"]::after {
    left: calc(23 * var(--px));
    background: var(--choice);
  }
  .field {
    flex: none;
    display: flex;
    align-items: center;
    gap: calc(8 * var(--px));
    max-width: 100%;
    font: var(--t-small);
    color: var(--slate);
  }
  .field input {
    box-sizing: border-box;
    width: calc(100 * var(--px));
    max-width: 100%;
    height: calc(36 * var(--px));
    padding: 0 calc(10 * var(--px));
    border: 1px solid var(--rule-control);
    background: var(--paper);
    font: var(--t-field);
    color: var(--ink);
  }
  .field input.wide-input {
    width: calc(172 * var(--px));
  }
  .unit {
    flex: none;
    min-width: calc(64 * var(--px));
  }
  .act:focus-visible,
  .choice:focus-visible,
  .switch:focus-visible,
  .field input:focus-visible {
    outline: 1px solid var(--vermilion);
    outline-offset: calc(2 * var(--px));
  }
  .quiet {
    margin: calc(20 * var(--px)) 0 0;
    font: var(--t-small);
    color: var(--slate);
  }
</style>
