<script>
  // Every sign-in's usage (owner, 2026-10-21, the compact pick): under the
  // meters, one heading row naming the columns every tool shares (5h, Week,
  // Month; owner, 2026-10-25), then one line per account of every tool that
  // reports usage: its name (Claude, Claude 2, Codex, ...; a dot on the one
  // in use), each span's part left as a small bar and a percent, amber under
  // 30 % and rose under 10 % as the meters above. A model family with a
  // limit of its own gets a line under its account, set in (Fable under
  // Claude, Argon under Agy; owner, 2026-11-12). Shown
  // only while Settings > Appearance > "Show every account's usage" is on;
  // lib/stores/accountmeters.svelte.js reads them.
  import { cliState } from "../../lib/accounts/state.svelte.js";
  import { limitKind } from "../../lib/footer.js";
  import { AGY } from "../../lib/fallback/blocks.js";
  import { fallback } from "../../lib/fallback/store.svelte.js";
  import { modelData } from "../../lib/models/store.svelte.js";
  import { SPANS, accountGroups, accountMeters, providerTotals, setAccountsCollapsed, setInUse, visibleSpanIndices } from "../../lib/stores/accountmeters.svelte.js";
  import { limits } from "../../lib/stores/limits.svelte.js";
  import { ws } from "../../lib/stores/workspace.svelte.js";
  import { agentNow } from "./panel.svelte.js";

  // Keep reset times live so Totals and Accounts flip back to 100% when a
  // window resets, without waiting for a chat switch.
  let now = $state(Date.now());
  $effect(() => {
    const refresh = () => {
      now = Date.now();
    };
    const timer = setInterval(refresh, 30_000);
    const onVisible = () => {
      if (document.visibilityState !== "hidden") refresh();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisible);
    };
  });

  // The shown chat's agent: a sub-agent's chat marks its own account.
  const inUse = $derived({ kind: limitKind(agentNow(), ws.providers) ?? "", account: agentNow()?.model_cfg?.account ?? "" });
  // Its sign-in is read every minute (accountmeters.svelte.js).
  $effect(() => setInUse(inUse.kind, inUse.account));

  const totals = $derived(
    accountMeters.totalsOn
      ? providerTotals({
          accounts: fallback.accounts,
          byKind: limits.byKind,
          inUse,
          fallbackOrder: fallback.order,
          stopRules: fallback.stopRules,
          providers: ws.providers,
          cliSignedIn: cliState.loaded ? cliState.providers : null,
          now,
        })
      : [],
  );

  const groups = $derived(
    accountMeters.on
      ? accountGroups({
          accounts: fallback.accounts,
          byKind: limits.byKind,
          inUse,
          cliSignedIn: cliState.loaded ? cliState.providers : null,
          providers: modelData.cfg?.providers ?? null,
          now,
        })
      : [],
  );

  const spanIds = $derived(visibleSpanIndices(groups, totals));

  const NOTE = { checking: "checking…", "signed-out": "signed out", error: "can't read" };
</script>

{#snippet amount(part, span)}
  <span class="part" data-usage-span={span}>
    {#if part}
      <span class="bar"><span class="fill {part.level}" style:width="{part.left}%"></span></span>
      <span class="pct {part.level}"><span class="room" aria-hidden="true">100%</span><span>{part.estimated ? "~" : ""}{part.left}%</span></span>
    {:else}
      <span class="pct none">–</span>
    {/if}
  </span>
{/snippet}

{#snippet totalCell(part, span)}
  <div class="total-cell" data-usage-span={span}>
    {#if part}
      <span class="bar"><span class="fill {part.level}" style:width="{part.bar ?? part.left}%"></span></span>
      <span class="pct {part.level}"><span class="room" aria-hidden="true">100%</span><span>{part.estimated ? "~" : ""}{part.left}%</span></span>
    {:else}
      <span class="pct none">–</span>
    {/if}
  </div>
{/snippet}

{#if totals.length > 0}
  <section class="panel-section totals-box" data-section="provider-totals" data-spans={spanIds.length} aria-label="Totals" style:--spans={spanIds.length}>
    <h2 class="totals-head">
      <span class="label col">Totals</span>
      {#each spanIds as at (at)}<span class="col" data-span={SPANS[at]}>{SPANS[at]}</span>{/each}
    </h2>
    {#each totals as total (total.kind)}
      <div class="total-group" class:idle={total.state === "idle"} data-provider-total={total.kind}>
        <div class="total-row">
          <span class="total-name">
            <span class="text">{total.name}</span>{#if total.inUse}<span class="dot" aria-label="in use"></span>{/if}
          </span>
          {#if NOTE[total.state]}
            <span class="total-note">{NOTE[total.state]}</span>
          {:else}
            {#each spanIds as at (at)}{@render totalCell(total.parts[at], SPANS[at])}{/each}
          {/if}
        </div>
        {#each total.families as family (family.name)}
          <div class="total-row total-family" data-total-family={family.name}>
            <span class="total-name"><span class="text">{family.name}</span></span>
            {#each spanIds as at (at)}{@render totalCell(family.parts[at], SPANS[at])}{/each}
          </div>
        {/each}
      </div>
    {/each}
  </section>
{/if}

{#if groups.length > 0}
  <section class="panel-section accounts" class:collapsed={accountMeters.collapsed} data-section="accounts" data-spans={spanIds.length} aria-label="Accounts" style:--spans={spanIds.length}>
    <h2 class="head">
      <button
        type="button"
        class="label col accounts-toggle"
        aria-expanded={!accountMeters.collapsed}
        onclick={() => setAccountsCollapsed(!accountMeters.collapsed)}
      >
        <span class="chev" aria-hidden="true">{accountMeters.collapsed ? "▸" : "▾"}</span>
        <span>Accounts</span>
      </button>
      {#if !accountMeters.collapsed}
        {#each spanIds as at (at)}<span class="col" data-span={SPANS[at]}>{SPANS[at]}</span>{/each}
      {/if}
    </h2>
    {#if !accountMeters.collapsed}
      {#each groups as group (group.kind)}
        <div class="group" data-kind={group.kind}>
          {#each group.rows as row (row.id)}
            {@const identity = row.email || (group.kind === AGY ? row.accountName : "")}
            <div class="row" class:idle={row.state === "idle"} data-account={row.id} title={[identity, row.state === "idle" ? "last numbers; this login is idle until it runs again" : ""].filter(Boolean).join(": ") || null}>
              <span class="name">
                <span class="text">{row.name}</span>{#if row.inUse}<span class="dot" aria-label="in use"></span>{/if}{#if row.state === "idle"}<span class="note">idle</span>{/if}
              </span>
              {#if NOTE[row.state]}
                <span class="wide">{NOTE[row.state]}</span>
              {:else}
                {#each spanIds as at (at)}{@render amount(row.parts[at], SPANS[at])}{/each}
              {/if}
            </div>
            {#each row.families as family (family.name)}
              <div class="row family" class:idle={row.state === "idle"} data-family={family.name}>
                <span class="name"><span class="text">{family.name}</span></span>
                {#each spanIds as at (at)}{@render amount(family.parts[at], SPANS[at])}{/each}
              </div>
            {/each}
          {/each}
        </div>
      {/each}
    {/if}
  </section>
{/if}

<style>
  .accounts {
    margin-bottom: calc(22 * var(--px));
    padding-inline-end: calc(6 * var(--px) + 1px);
  }
  /* Share the divider's outer edges, with name on the left and inline
     bar + percent columns to the right (owner, 2026-12-05). */
  .totals-box {
    --total-col: calc(82 * var(--px));
    box-sizing: border-box;
    inline-size: calc(100cqw - var(--usage-edge-offset));
    margin-inline-start: var(--usage-edge-offset);
    padding: calc(10 * var(--px)) calc(12 * var(--px));
    background: var(--band);
    border: 1px solid var(--rule-faint);
  }
  .totals-box[data-spans="2"] {
    --total-col: calc(104 * var(--px));
  }
  .totals-head,
  .total-row {
    display: grid;
    grid-template-columns: minmax(0, 1fr) repeat(var(--spans), var(--total-col));
    column-gap: calc(10 * var(--px));
    align-items: center;
  }
  .totals-head {
    margin: 0 0 calc(6 * var(--px));
  }
  .total-group {
    padding: calc(5 * var(--px)) 0;
    border-top: 1px solid var(--rule-faint);
  }
  .total-group:first-of-type {
    border-top: 0;
    padding-top: 0;
  }
  .total-group:last-of-type {
    padding-bottom: 0;
  }
  .total-row {
    min-height: calc(24 * var(--px));
    font: var(--t-small);
    font-variant-numeric: tabular-nums;
  }
  .total-name {
    display: flex;
    align-items: center;
    gap: calc(6 * var(--px));
    min-width: 0;
    color: var(--ink);
  }
  .total-family .total-name {
    padding-left: calc(8 * var(--px));
    color: var(--slate);
  }
  .total-note {
    grid-column: 2 / -1;
    color: var(--slate);
    white-space: nowrap;
  }
  .total-cell {
    display: flex;
    align-items: center;
    gap: calc(6 * var(--px));
    min-width: 0;
  }
  .totals-box .bar {
    flex: 1;
    height: calc(6 * var(--px));
    background: var(--paper);
  }
  .total-group.idle .pct {
    color: var(--slate);
  }
  .total-group.idle .fill {
    background: var(--rule-control);
  }
  .panel-section {
    --col-w: calc(78 * var(--px));
  }
  .panel-section[data-spans="2"] {
    --col-w: calc(102 * var(--px));
  }
  .head,
  .row {
    display: grid;
    grid-template-columns: minmax(0, 1fr) repeat(var(--spans), var(--col-w));
    column-gap: calc(10 * var(--px));
    align-items: center;
  }
  .head {
    min-height: calc(24 * var(--px));
  }
  .label,
  .col {
    font: var(--t-label);
    letter-spacing: var(--track-label);
    text-transform: uppercase;
  }
  .col {
    color: var(--slate);
  }
  .accounts-toggle {
    display: inline-flex;
    align-items: center;
    gap: calc(5 * var(--px));
    padding: 0;
    border: 0;
    background: none;
    cursor: pointer;
    text-align: left;
  }
  .accounts-toggle:hover {
    color: var(--ink);
  }
  .accounts-toggle:focus-visible {
    outline: 1px solid var(--vermilion);
    outline-offset: calc(2 * var(--px));
  }
  .chev {
    display: inline-block;
    width: calc(10 * var(--px));
    font-size: calc(11 * var(--px));
    line-height: 1;
  }
  /* A row lights up under the pointer, so its numbers are easy to match
     to its name (owner, 2026-10-25). */
  .row {
    margin: 0 calc(-6 * var(--px));
    padding: 0 calc(6 * var(--px));
  }
  .row:hover {
    background: var(--control-hover);
  }
  .row {
    min-height: calc(24 * var(--px));
    font: var(--t-small);
    font-variant-numeric: tabular-nums;
  }
  .name {
    display: flex;
    align-items: center;
    gap: calc(6 * var(--px));
    min-width: 0;
  }
  .text {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  /* A model family's own limit, a line under its account, set in. */
  .family .name {
    padding-left: calc(16 * var(--px));
    color: var(--slate);
  }
  .dot {
    flex: none;
    width: calc(6 * var(--px));
    height: calc(6 * var(--px));
    border-radius: 50%;
    background: var(--vermilion);
  }
  .note,
  .wide {
    color: var(--slate);
    white-space: nowrap;
  }
  .wide {
    grid-column: 2 / -1;
  }
  .part {
    display: flex;
    align-items: center;
    gap: calc(6 * var(--px));
    min-width: 0;
  }
  .bar {
    position: relative;
    flex: 1;
    box-sizing: border-box;
    height: calc(7 * var(--px));
    box-shadow: inset 0 0 0 1px var(--meter-edge);
    background: var(--meter-track);
  }
  .fill {
    position: absolute;
    left: 0;
    top: 0;
    bottom: 0;
    background: var(--meter);
    transition: width 400ms var(--ease-paper);
  }
  .fill.low {
    background: var(--amber);
  }
  .fill.out {
    background: var(--error-ink);
  }
  /* Always as wide as "100%", so every bar is the same width whatever the
     number (owner, 2026-10-25): the hidden "100%" holds the room. */
  .pct {
    flex: none;
    display: inline-grid;
    justify-items: end;
  }
  .pct > * {
    grid-area: 1 / 1;
  }
  .room {
    visibility: hidden;
  }
  .pct.low {
    color: var(--amber-ink);
  }
  .pct.out {
    color: var(--error-ink);
  }
  .pct.none {
    color: var(--slate);
  }
  /* An idle login's numbers are old: drawn quiet. */
  .idle .pct {
    color: var(--slate);
  }
  .idle .fill {
    background: var(--rule-control);
  }
</style>
