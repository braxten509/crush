<script>
  // The model menu (owner, 2026-10-19: picker "B"), opened by the model
  // button and drawn by OverlayHost while ui.menu is {kind: "model", anchor}.
  // It unrolls up from the button: the agents and providers on the left, the
  // chosen one's models on the right with a search line over them, and the
  // coder model's effort levels at the bottom, shown only while the coder
  // model is among the listed rows (owner, 2026-10-22). A click on a model
  // chooses it (lib/models/choose.js) and keeps the menu open, so its effort
  // level can be picked next; a click on a level saves it. Esc, a click
  // outside or the button again close it. While it is open the key router
  // asks only the "menu" scope, so no other shortcut fires.
  // The full sheet (sign-in edits) stays on Ctrl+P.
  // Under the effort, a Claude Code or Codex model with two or more accounts
  // gets an Account drop-down the width of the row (owner, 2026-10-21, pick
  // A as one drop-down); a new model of the same tool keeps the account.
  // Under OpenRouter's saved models, "+ Add model" opens the catalog sheet
  // (OpenRouterAdd.svelte, owner 2026-10-22, pick B); a right-click on a
  // saved one offers Remove, and a "Cheapest" switch beside an "FP8 floor"
  // one over the effort (owner, 2026-10-22; both on by default), the first
  // saving providers.<id>.cheapest_host and the second refusing hosts
  // compressed below FP8 through providers.<id>.quality_floor.
  // A model is chosen with the effort last used
  // with it (lib/models/groups.js selectedModelOf).
  import { onMount, untrack } from "svelte";
  import Icon from "../Icon.svelte";
  import Scrollbar from "../kit/Scrollbar.svelte";
  import { bindKey } from "../../lib/keys.js";
  import { chooseModel } from "../../lib/models/choose.js";
  import { buildGroups, levelTitle, selectedModelOf } from "../../lib/models/groups.js";
  import { effortShown, isCurrent, menuGroups, RECENT, searchRows, startGroup } from "../../lib/models/menu.js";
  import { coderModel, modelData, refreshModels, watchModels } from "../../lib/models/store.svelte.js";
  import { isTrustedRouter } from "../../lib/models/providers.js";
  import { addableProviders, cheapestHostOn, hostSwitches, qualityFloorOn, savedWithout, zdrSwitch, zeroDataRetentionOn } from "../../lib/models/openrouter.js";
  import { openDialog } from "../../lib/dialogs.js";
  import { shortUnavailable, unavailableReason } from "../../lib/availability.js";
  import { availability, loadAvailability } from "../../lib/stores/availability.svelte.js";
  import { sessions } from "../../lib/stores/sessions.svelte.js";
  import { api, SCOPE } from "../../lib/engine/api.js";
  import { setAccount, setEffort } from "../../lib/models/toggles.js";
  import { signedOutCLIs } from "../../lib/accounts/clis.js";
  import { cliState, loadCLIState } from "../../lib/accounts/state.svelte.js";
  import { fallback, loadFallback } from "../../lib/fallback/store.svelte.js";
  import { hasAccounts } from "../../lib/fallback/blocks.js";
  import { unfold } from "../../lib/motion.js";
  import { dialogs } from "../../lib/dialogs.js";
  import { focusField } from "../../lib/stores/composer.svelte.js";
  import { closeMenu, notify } from "../../lib/stores/ui.svelte.js";
  import { ws } from "../../lib/stores/workspace.svelte.js";

  let { menu } = $props();

  const GAP = 6; // picture px between the menu and its button
  const MARGIN = 8; // picture px kept from the window's edges

  let box = $state(null);
  let groupsBox = $state(null);
  let rowsBox = $state(null);
  let search = $state(null);
  let place = $state(null);
  let query = $state("");
  let chosenGroup = $state(untrack(() => menu.group ?? ""));
  let removing = $state(null); // {item, left, top}: the right-click's Remove
  let accountsOpen = $state(false);
  let savingModel = $state("");
  let savingEffort = $state("");
  let savingCheapest = $state(false);
  let savingFloor = $state(false);
  let savingZdr = $state(false);
  let savingAccount = $state(false);
  let savingRemove = $state("");
  let local = $state({ state: "unloaded", model_id: "", error: "" });
  let localAction = $state(false);
  let localError = $state("");
  let pendingLocal = null;
  let localRevision = 0;

  // The memory size slider belongs to the local model in use, like the
  // effort row: far right is "biggest that fits" (saved as 0), worked out by
  // the engine from free graphics plus main memory.
  let dragging = $state(null);
  const tokensLabel = (n) => `${Math.round(n / 1024)}K`;

  async function saveSize(id, value, max) {
    const tokens = value >= max ? 0 : value;
    localRevision += 1;
    try {
      local = await api.sizeLocalModel(id, tokens);
    } catch (error) {
      localError = error?.message ?? String(error);
    } finally { dragging = null; }
  }

  const localLabel = (item) => /^(.*) · ([\d.]+ GiB)$/.exec(item.model.name || "");

  const hasLocal = $derived(rows.some((item) => item.provider.id === "local-gguf"));
  $effect(() => {
    if (!hasLocal) return;
    let alive = true;
    let polling = false;
    async function read() {
      if (polling || localAction) return;
      polling = true;
      const revision = localRevision;
      try {
        const status = await api.localModels();
        if (!alive || !status || revision !== localRevision) return;
        local = status;
        if (pendingLocal && status.model_id === pendingLocal.model.id) {
          if (status.state === "ready") {
            const item = pendingLocal;
            pendingLocal = null;
            await pick(item);
          } else if (status.state === "error") pendingLocal = null;
        }
      } catch (error) {
        if (alive) localError = error?.message ?? String(error);
      } finally { polling = false; }
    }
    read();
    const timer = setInterval(read, 1000);
    return () => { alive = false; clearInterval(timer); };
  });

  async function changeLocal(item) {
    if (localAction) return;
    localAction = true;
    localRevision += 1;
    localError = "";
    try {
      if (local.model_id === item.model.id && ["ready", "loading"].includes(local.state)) {
        pendingLocal = null;
        local = await api.unloadLocalModel();
      } else {
        pendingLocal = item;
        local = await api.loadLocalModel(item.model.id);
      }
    } catch (error) {
      pendingLocal = null;
      localError = error?.message ?? String(error);
    } finally { localAction = false; }
  }

  $effect(() => watchModels());
  $effect(() => {
    const sid = sessions.currentId;
    untrack(() => {
      loadAvailability(sid).catch((error) => console.error("provider availability", error));
    });
  });

  const byProvider = $derived(availability.sessionId === sessions.currentId ? availability.byProvider : {});
  // Bug 8b: rows without a known reason say the folder is still being checked,
  // or could not be checked; they stay pickable (owner's D4a).
  const checkState = $derived(availability.sessionId !== sessions.currentId || availability.state === "loading" ? "checking" : availability.state === "failed" ? "failed" : "");
  const checking = $derived(checkState === "checking" ? "Checking…" : checkState === "failed" ? "Could not check" : "");

  const coder = $derived(coderModel(modelData));
  const barMode = $derived(ws.config?.options?.tui?.scrollbar ?? "default");
  // The chat's model (the picker's chat list), not the helper model.
  const type = "large";
  const current = $derived(coder.selected);
  const hidden = $derived(signedOutCLIs({ accounts: fallback.accounts, accountsLoaded: fallback.loaded, cliSignedIn: cliState.providers, cliLoaded: cliState.loaded, cfg: modelData.cfg }));
  const built = $derived(modelData.cfg ? buildGroups({ catalog: modelData.catalog, cfg: modelData.cfg, type, current, hidden, hideKeyless: true }) : { items: [] });
  // "+ Add model" only for router accounts with a key, as the groups above.
  const addable = $derived(addableProviders(modelData.cfg).filter(({ id }) => {
    const p = modelData.cfg?.providers?.get?.(id);
    return p?.has_api_key || p?.has_oauth;
  }));
  const groups = $derived(menuGroups(built.items, addable));
  const shownGroup = $derived(groups.find((g) => g.name === chosenGroup) ?? groups.find((g) => g.name === startGroup(groups, current)) ?? null);
  const searching = $derived(query.trim() !== "");
  const rows = $derived(searching ? searchRows(built.items, query) : (shownGroup?.items ?? []));
  const levels = $derived(effortShown(rows, current) ? (coder.info?.reasoning_levels ?? []) : []);
  const trustedAccount = $derived(current && isTrustedRouter(current.provider, modelData.cfg?.providers.get(current.provider)) ? current.provider : "");
  const showHosts = $derived(trustedAccount && effortShown(rows, current));
  let hostCatalog = $state.raw(null);
  let hostsOpen = $state(false);
  let hostButton = $state(null);

  // One fresh catalog per menu and account. A late response from another
  // account must never replace the choices for the current one.
  $effect(() => {
    const id = trustedAccount;
    hostCatalog = null;
    if (!id) return;
    let active = true;
    api.providerCatalog(id).then((models) => {
      if (active) hostCatalog = Array.isArray(models) ? models : false;
    }).catch(() => {
      if (active) hostCatalog = false;
    });
    return () => { active = false; };
  });
  // Older saved lists included hosts without tools. Only offer refreshed choices.
  const trustedHosts = $derived(hostCatalog
    ? hostCatalog.find((m) => m.id === current?.model)?.options?.provider_options?.trustedrouter_hosts ?? []
    : []);
  const pinKey = $derived(`${current?.provider}:${current?.model}`);
  const pinnedHost = $derived(modelData.cfg?.trustedrouter_pins?.[pinKey] ?? "");
  const missingHost = $derived(hostCatalog && pinnedHost && !trustedHosts.includes(pinnedHost));
  let savingHost = $state(false);

  $effect(() => {
    if (!showHosts) hostsOpen = false;
  });

  function closeHosts() {
    hostsOpen = false;
    hostButton?.focus();
  }

  async function pickHost(host) {
    closeHosts();
    if (savingHost || host === pinnedHost) return;
    savingHost = true;
    try {
      // Escape dots in model IDs so the config writer treats them as one key.
      const key = pinKey.replaceAll("\\", "\\\\").replaceAll(".", "\\.");
      await api.setConfig(SCOPE.global, `trustedrouter_pins.${key}`, host);
      await refreshModels();
    } catch (error) {
      notify("error", error?.message ?? String(error));
    } finally {
      savingHost = false;
    }
  }

  const sizeModel = $derived(current?.provider === "local-gguf" && effortShown(rows, current) ? current.model : "");
  const size = $derived(sizeModel ? local.sizes?.[sizeModel] : null);
  const sizeValue = $derived(dragging ?? (size?.choice ? Math.min(size.choice, size.max) : size?.max ?? 0));
  const sizeText = $derived(!size ? "" : size.max < 4096 && !size.choice ? "Not enough free memory" : dragging !== null ? (dragging >= size.max ? `${tokensLabel(size.max)} · biggest that fits` : tokensLabel(dragging)) : size.choice > size.max ? `${tokensLabel(size.choice)} · only ${tokensLabel(size.max)} fits now` : size.choice ? tokensLabel(size.choice) : `${tokensLabel(size.max)} · biggest that fits`);
  const sizeStale = $derived(Boolean(size && local.model_id === sizeModel && local.context && dragging === null && (size.choice ? local.context !== Math.min(size.choice, size.max) : local.context < size.max * 0.9)));
  const levelNow = $derived(current?.reasoning_effort || coder.info?.default_reasoning_effort || "");
  const kind = $derived(kindOf(current?.provider));
  const accounts = $derived(hasAccounts(kind) ? fallback.accounts.filter((a) => a.kind === kind) : []);
  const accountNow = $derived(current?.account ?? "");
  const accountShown = $derived(accounts.find((a) => a.id === accountNow) ?? accounts[0] ?? null);
  // The account belongs to the model in use, so it shows only on that
  // model's own provider, not while another one is browsed (owner,
  // 2026-10-21).
  // OpenRouter's host switches; Command Code's zero-data-retention switch.
  const routeTo = $derived(!searching && hostSwitches(modelData.cfg, shownGroup?.addTo) ? shownGroup.addTo : "");
  const cheapestNow = $derived(cheapestHostOn(modelData.cfg, routeTo));
  const floorNow = $derived(qualityFloorOn(modelData.cfg, routeTo));
  const zdrIds = $derived(
    searching || !shownGroup || shownGroup.name === RECENT
      ? []
      : [...new Set((shownGroup.items ?? []).map((item) => item.provider.id).filter((id) => zdrSwitch(modelData.cfg, id)))],
  );
  const zdrNow = $derived(zdrIds.length > 0 && zdrIds.every((id) => zeroDataRetentionOn(modelData.cfg, id)));
  const onCurrentGroup = $derived(!searching && shownGroup?.name === startGroup(groups, current));

  // The tool behind a configured provider id (its type), or "".
  function kindOf(provider) {
    for (const [id, p] of modelData.cfg?.providers ?? []) if (id === provider) return p?.type ?? "";
    return "";
  }

  // The first group: the current model's, once the models are read.
  $effect(() => {
    const start = startGroup(groups, current);
    untrack(() => {
      if (!chosenGroup && start) chosenGroup = start;
    });
  });

  function scale() {
    return (parseFloat(getComputedStyle(document.documentElement).fontSize) || 16) / 16;
  }

  // Above the button, its right edge on the button's; below it when there is
  // no room above.
  function measure() {
    const anchor = menu.anchor;
    if (!anchor?.isConnected || !box) return;
    const unit = scale();
    const a = anchor.getBoundingClientRect();
    const width = box.offsetWidth;
    const height = box.offsetHeight;
    let top = a.top - GAP * unit - height;
    const below = top < MARGIN * unit;
    if (below) top = Math.min(a.bottom + GAP * unit, window.innerHeight - MARGIN * unit - height);
    const left = Math.max(MARGIN * unit, Math.min(a.right - width, window.innerWidth - MARGIN * unit - width));
    // On whole pixels, as the rows' heights (styles below): rows that start
    // between pixels left stray hover lines between them while scrolling.
    place = { left: Math.round(left), top: Math.round(Math.max(MARGIN * unit, top)), from: below ? "top" : "bottom" };
  }

  $effect(() => {
    void rows.length;
    void groups.length;
    measure();
  });

  function close({ refocus = true } = {}) {
    closeMenu();
    if (refocus) focusField();
  }

  // A choice keeps the menu open (owner, 2026-10-22): the effort levels below
  // follow the model that was just chosen, so a model and its effort can be
  // picked in one visit. The button again, Esc or a click outside closes it.
  // A choice that goes to a sign-in sheet hands the window over instead.
  async function pick(item) {
    if (!item || isCurrent(item, current) || savingModel) return;
    const sheetsBefore = dialogs.length;
    const model = selectedModelOf(item, modelData.cfg?.model_efforts);
    if (accountNow && kindOf(item.provider.id) === kind) model.account = accountNow;
    savingModel = item.id;
    try {
      await chooseModel({ provider: item.provider, model, modelType: type });
      if (dialogs.length > sheetsBefore) close({ refocus: false });
    } finally {
      savingModel = "";
    }
  }

  async function pickLevel(next) {
    if (next === levelNow || savingEffort) return;
    savingEffort = next;
    try {
      await setEffort(next);
    } catch (error) {
      notify("error", error?.message ?? String(error));
    } finally {
      savingEffort = "";
    }
  }

  async function flipCheapest() {
    if (savingCheapest) return;
    const next = !cheapestNow;
    savingCheapest = true;
    try {
      await api.setConfig(SCOPE.global, `providers.${routeTo}.cheapest_host`, next);
      await refreshModels();
    } catch (error) {
      notify("error", error?.message ?? String(error));
    } finally {
      savingCheapest = false;
    }
  }

  async function flipFloor() {
    if (savingFloor) return;
    const next = !floorNow;
    savingFloor = true;
    try {
      await api.setConfig(SCOPE.global, `providers.${routeTo}.quality_floor`, next);
      await refreshModels();
    } catch (error) {
      notify("error", error?.message ?? String(error));
    } finally {
      savingFloor = false;
    }
  }

  async function flipZdr() {
    if (savingZdr || zdrIds.length === 0) return;
    const next = !zdrNow;
    savingZdr = true;
    try {
      for (const id of zdrIds) {
        await api.setConfig(SCOPE.global, `providers.${id}.zero_data_retention`, next);
      }
      await refreshModels();
    } catch (error) {
      notify("error", error?.message ?? String(error));
    } finally {
      savingZdr = false;
    }
  }

  async function pickAccount(next) {
    accountsOpen = false;
    if (next.id === accountNow || savingAccount) return;
    savingAccount = true;
    try {
      await setAccount(next.id, next.label || next.name);
    } catch (error) {
      notify("error", error?.message ?? String(error));
    } finally {
      savingAccount = false;
    }
  }

  // "+ Add model": the catalog sheet, which opens this menu again on the
  // group once the picked models are saved.
  function addModels(group) {
    const anchor = menu.anchor;
    close({ refocus: false });
    openDialog("openrouter_add", { providerId: group.addTo, providerName: group.name, anchor });
  }

  function offerRemove(event, item) {
    if (!shownGroup?.addTo || item.provider.id !== shownGroup.addTo || searching) return;
    event.preventDefault();
    const at = box.getBoundingClientRect();
    removing = { item, left: event.clientX - at.left, top: event.clientY - at.top };
  }

  async function remove(item) {
    removing = null;
    if (savingRemove) return;
    if (isCurrent(item, current)) {
      notify("warn", "This model is in use; choose another one first");
      return;
    }
    savingRemove = item.id;
    try {
      // The saved entries as the engine holds them, prices included.
      const raw = await api.config();
      const id = item.provider.id;
      await api.setConfig(SCOPE.global, `providers.${id}.models`, savedWithout(raw?.providers?.[id]?.models, item.model.id));
      await refreshModels();
    } catch (error) {
      notify("error", error?.message ?? String(error));
    } finally {
      savingRemove = "";
    }
  }

  // Arrow keys move between the rows of a column (the groups, the models and
  // the effort levels), ← → between those columns in that order.
  const COLUMNS = ["groups", "models", "effort", "provider"];
  const nextColumn = (from, delta) => COLUMNS[(COLUMNS.indexOf(from) + delta + COLUMNS.length) % COLUMNS.length];
  function columnOf(element) {
    return element?.closest?.("[data-column]")?.dataset.column ?? "";
  }
  function stops(column) {
    return [...(box?.querySelectorAll(`[data-column="${column}"] [data-stop]`) ?? [])];
  }
  function step(delta) {
    const column = columnOf(document.activeElement) || "models";
    const list = stops(column === "search" ? "models" : column);
    if (list.length === 0) return true;
    const at = list.indexOf(document.activeElement);
    const next = at < 0 ? (delta > 0 ? 0 : list.length - 1) : Math.max(0, Math.min(list.length - 1, at + delta));
    list[next].focus();
    return true;
  }
  function across(to) {
    const list = stops(to);
    const target = list.find((el) => el.getAttribute("aria-current") === "true" || el.getAttribute("aria-checked") === "true") ?? list[0];
    target?.focus();
    return true;
  }

  // ← → step to the neighbouring column that has rows, in the columns' order,
  // wrapping at the ends: the effort column shows only with levels.
  function moveAcross(delta) {
    const from = columnOf(document.activeElement) || "models";
    for (let step = 0; step < COLUMNS.length; step += 1) {
      const column = nextColumn(from, delta * (step + 1));
      if (stops(column).length > 0) {
        across(column);
        return true;
      }
    }
    return true;
  }

  onMount(() => {
    measure();
    search?.focus({ preventScroll: true });
    if (!fallback.loaded) loadFallback();
    if (!cliState.loaded) loadCLIState();
    const unbind = [
      bindKey("menu", "Escape", () => (hostsOpen ? closeHosts() : removing ? (removing = null) : close(), true)),
      bindKey("menu", "ArrowDown", () => step(1)),
      bindKey("menu", "ArrowUp", () => step(-1)),
      bindKey("menu", "ArrowLeft", () => (["search", "size"].includes(columnOf(document.activeElement)) ? false : moveAcross(-1))),
      bindKey("menu", "ArrowRight", () => (["search", "size"].includes(columnOf(document.activeElement)) ? false : moveAcross(1))),
      bindKey("menu", "Enter", () => {
        if (columnOf(document.activeElement) === "search") {
          pick(rows[0]);
          return true;
        }
        return false; // a focused button clicks itself
      }),
    ];
    // A press outside closes; the model button's own click toggles it. A click in
    // a sheet over the menu is the sheet's own.
    const down = (event) => {
      if (hostsOpen && !event.target?.closest?.('[data-column="provider"]')) hostsOpen = false;
      if (removing && !event.target?.closest?.(".remove-menu")) removing = null;
      if (box?.contains(event.target) || menu.anchor?.contains(event.target)) return;
      if (dialogs.length > 0) return;
      close({ refocus: false });
    };
    window.addEventListener("pointerdown", down, true);
    window.addEventListener("resize", measure);
    const observer = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure);
    if (box) observer?.observe(box);
    return () => {
      observer?.disconnect();
      for (const off of unbind) off();
      window.removeEventListener("pointerdown", down, true);
      window.removeEventListener("resize", measure);
    };
  });
</script>

<div
  class="model-menu"
  role="dialog"
  aria-label="Choose a model"
  data-menu="model"
  bind:this={box}
  style:left={place ? `${place.left}px` : null}
  style:top={place ? `${place.top}px` : null}
  style:visibility={place ? null : "hidden"}
  transition:unfold|global={{ from: place?.from ?? "bottom" }}
>
  <div class="groups" data-column="groups" role="listbox" aria-label="Agents and providers" bind:this={groupsBox}>
    <h3 class="label">Agent</h3>
    {#each groups as group (group.name)}
      <button
        type="button"
        class="group"
        class:recent={group.name === RECENT}
        role="option"
        data-stop
        aria-selected={!searching && shownGroup?.name === group.name}
        aria-current={group.items.some((item) => isCurrent(item, current)) && group.name !== RECENT ? "true" : undefined}
        onclick={() => {
          chosenGroup = group.name;
          query = "";
        }}
      >
        <span class="name">{group.name}</span>
        <Icon name="disclosure" size={9} />
      </button>
    {/each}
  </div>
  <Scrollbar target={groupsBox} mode={barMode} />

  <div class="models" data-column="models">
    <label class="search" data-column="search">
      <Icon name="search" size={16} />
      <input bind:this={search} bind:value={query} type="text" placeholder="Search models" aria-label="Search models" spellcheck="false" />
    </label>
    <div class="rows" role="listbox" aria-label="Models" bind:this={rowsBox}>
      {#each rows as item (item.id)}
        {@const blocked = unavailableReason(item.provider.id, byProvider)}
        {@const isLocal = item.provider.id === "local-gguf"}
        {@const localHere = isLocal && local.model_id === item.model.id}
        {@const isSavingRow = savingModel === item.id || savingRemove === item.id}
        <div class:local-row={isLocal}>
        <button
          type="button"
          class="model"
          class:blocked={Boolean(blocked)}
          class:saving={isSavingRow}
          role="option"
          data-stop
          data-testid="model-row"
          data-check={!blocked && checkState ? checkState : undefined}
          aria-selected={isCurrent(item, current)}
          aria-disabled={blocked || isSavingRow ? "true" : undefined}
          disabled={Boolean(blocked) || Boolean(savingModel) || Boolean(savingRemove)}
          title={blocked || undefined}
          onclick={() => pick(item)}
          oncontextmenu={(event) => offerRemove(event, item)}
        >
          <span class="name" title={isLocal ? item.model.name : undefined}>{isLocal ? localLabel(item)?.[1] || item.model.name || item.model.id : item.model.name || item.model.id}</span>
          {#if isSavingRow}<span class="saving-text">Saving…</span>{:else if isLocal}<span class="info local-size">{localLabel(item)?.[2] || ""}</span>{:else if blocked}<span class="info">{shortUnavailable(blocked)}</span>{:else if checking}<span class="info">{checking}</span>{:else if searching}<span class="info">{item.group}</span>{/if}
          {#if !isSavingRow && isCurrent(item, current)}<span class="check" aria-hidden="true"><Icon name="check" size={14} /></span>{/if}
        </button>
        {#if isLocal}
          <button
            type="button"
            class="local-action"
            data-stop
            data-testid="local-action"
            aria-label={`${localHere && ["ready", "loading"].includes(local.state) ? "Unload" : "Load"} ${item.model.name || item.model.id}`}
            disabled={localAction || (local.state === "loading" && !localHere)}
            onclick={() => changeLocal(item)}
          >{localHere && ["ready", "loading"].includes(local.state) ? "Unload" : "Load"}</button>
        {/if}
        </div>
      {:else}
        <p class="empty">{searching ? "No models match." : shownGroup?.addTo ? "No models saved yet." : modelData.cfg ? "No models here." : "Reading models…"}</p>
      {/each}
      {#if shownGroup?.addTo && !searching}
        <button type="button" class="model add" data-stop data-testid="add-model" onclick={() => addModels(shownGroup)}>
          <Icon name="plus" size={14} />
          <span class="name">Add model</span>
        </button>
      {/if}
    </div>
    <Scrollbar target={rowsBox} mode={barMode} />
    {#if hasLocal}
      <p class="local-status" class:failed={Boolean(localError || local.error)} role="status" data-testid="local-status">{localError || local.error || (local.state === "loading" ? "Loading model…" : local.state === "ready" ? `Model loaded${local.context ? ` · ${tokensLabel(local.context)}` : ""}` : "")}</p>
    {/if}
    {#if size}
      <div class="size" data-column="size">
        <h3 class="label size-head"><span>Memory size</span><span class="size-value" data-testid="local-size">{sizeText}</span></h3>
        {#if size.max >= 4096}
          <input
            class="slider"
            type="range"
            min="4096"
            max={size.max}
            step="1024"
            value={sizeValue}
            aria-label="Memory size"
            aria-valuetext={sizeText}
            oninput={(event) => (dragging = Number(event.currentTarget.value))}
            onchange={(event) => saveSize(sizeModel, Number(event.currentTarget.value), size.max)}
          />
          <div class="size-ends"><span>4K</span><span>{tokensLabel(size.max)}</span></div>
        {/if}
        {#if sizeStale}<p class="size-note">Unload and load again to use this size.</p>{/if}
      </div>
    {/if}
    {#if routeTo}
      <div class="route" data-column="route">
        <div class="route-item" class:saving={savingCheapest}>
          <span class="route-name">Cheapest</span>
          {#if savingCheapest}<span class="saving-text">Saving…</span>{/if}
          <button type="button" class="switch" role="switch" data-stop disabled={savingCheapest} aria-checked={cheapestNow} aria-label="Cheapest" onclick={flipCheapest}></button>
        </div>
        <div class="route-item" class:saving={savingFloor}>
          <span class="route-name">FP8 floor</span>
          {#if savingFloor}<span class="saving-text">Saving…</span>{/if}
          <button type="button" class="switch" role="switch" data-stop disabled={savingFloor} aria-checked={floorNow} aria-label="FP8 floor" onclick={flipFloor}></button>
        </div>
      </div>
    {/if}
    {#if zdrIds.length > 0}
      <div class="route" data-column="route">
        <div class="route-item" class:saving={savingZdr}>
          <span class="route-name">Zero data retention</span>
          {#if savingZdr}<span class="saving-text">Saving…</span>{/if}
          <button type="button" class="switch" role="switch" data-stop disabled={savingZdr} aria-checked={zdrNow} aria-label="Zero data retention" onclick={flipZdr}></button>
        </div>
      </div>
    {/if}
    {#if levels.length > 0}
      <div class="effort" class:saving={Boolean(savingEffort)} data-column="effort">
        <h3 class="label section-head"><span>Effort</span>{#if savingEffort}<span class="saving-text">Saving…</span>{/if}</h3>
        <div class="levels" role="radiogroup" aria-label="Effort">
          {#each levels as l (l)}
            <button type="button" class="level" role="radio" data-stop disabled={Boolean(savingEffort)} aria-checked={l === levelNow} onclick={() => pickLevel(l)}>{levelTitle(l)}</button>
          {/each}
        </div>
      </div>
    {/if}
    {#if showHosts}
      <div class="effort" class:saving={savingHost} data-column="provider">
        <h3 class="label section-head">
          <span>Provider · E2EE</span>
          {#if savingHost}<span class="saving-text">Saving…</span>
          {:else if hostCatalog === null}<span class="saving-text">Refreshing…</span>
          {:else if hostCatalog === false}<span class="saving-text">Refresh failed</span>
          {:else if !trustedHosts.length}<span class="saving-text">None available</span>{/if}
        </h3>
        <div class="pick">
          {#if hostsOpen}
            <div class="accounts hosts" role="listbox" aria-label="Provider">
              {#each ["", ...trustedHosts] as host (host)}
                <button type="button" class="option" role="option" data-stop aria-selected={host === pinnedHost} onclick={() => pickHost(host)}>
                  <span class="name">{host || "Any verified"}</span>
                  {#if host === pinnedHost}<span class="check" aria-hidden="true"><Icon name="check" size={14} /></span>{/if}
                </button>
              {/each}
            </div>
          {/if}
          <button type="button" class="drop" data-stop bind:this={hostButton} disabled={savingHost} aria-haspopup="listbox" aria-expanded={hostsOpen} onclick={() => (hostsOpen = !hostsOpen)}>
            <span class="name">{pinnedHost || "Any verified"}{missingHost ? " (unavailable)" : ""}</span>
            <Icon name="caret" size={10} />
          </button>
        </div>
      </div>
    {/if}
    {#if removing}
      <div class="remove-menu" role="menu" style:left="{removing.left}px" style:top="{removing.top}px">
        <button type="button" class="option" role="menuitem" onclick={() => remove(removing.item)}>Remove</button>
      </div>
    {/if}
    {#if accounts.length > 1 && onCurrentGroup}
      <div class="account" class:saving={savingAccount} data-column="account">
        <h3 class="label section-head"><span>Account</span>{#if savingAccount}<span class="saving-text">Saving…</span>{/if}</h3>
        <div class="pick">
          {#if accountsOpen}
            <div class="accounts" role="listbox" aria-label="Accounts">
              {#each accounts as a (a.id)}
                <button type="button" class="option" role="option" data-stop disabled={savingAccount} aria-selected={a.id === accountShown?.id} onclick={() => pickAccount(a)}>
                  <span class="name">{a.label || a.name}</span>
                  {#if a.id === accountShown?.id}<span class="check" aria-hidden="true"><Icon name="check" size={14} /></span>{/if}
                </button>
              {/each}
            </div>
          {/if}
          <button type="button" class="drop" data-stop disabled={savingAccount} aria-haspopup="listbox" aria-expanded={accountsOpen} onclick={() => (accountsOpen = !accountsOpen)}>
            <span class="name">{accountShown ? accountShown.label || accountShown.name : ""}</span>
            <Icon name="caret" size={10} />
          </button>
        </div>
      </div>
    {/if}
  </div>
</div>

<style>
  .local-row {
    display: grid;
    grid-template-columns: minmax(0, 1fr) calc(80 * var(--px));
    align-items: center;
  }
  .local-action {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    padding: 0 calc(6 * var(--px));
    height: calc(30 * var(--px));
    border: 1px solid var(--rule-control);
    background: transparent;
    color: var(--ink);
    font: inherit;
    cursor: pointer;
  }
  .local-action:hover:not(:disabled) { background: var(--paper); }
  .local-action:focus-visible { outline: 1px solid var(--vermilion); outline-offset: -2px; }
  .local-action:disabled { opacity: 0.45; cursor: default; }
  .local-size { flex: none; font-variant-numeric: tabular-nums; }
  .local-status { min-height: 1.5em; margin: calc(8 * var(--px)) calc(10 * var(--px)) 0; color: var(--slate); font: var(--t-item); overflow-wrap: anywhere; }
  .local-status.failed { color: var(--vermilion); }
  .size { margin-top: calc(12 * var(--px)); padding-top: calc(12 * var(--px)); border-top: 1px solid var(--rule-control); }
  .size-head { display: flex; justify-content: space-between; gap: calc(8 * var(--px)); }
  .size-value { font: var(--t-small); letter-spacing: 0; text-transform: none; color: var(--ink); font-variant-numeric: tabular-nums; }
  .slider { display: block; box-sizing: border-box; width: calc(100% - 20 * var(--px)); margin: calc(4 * var(--px)) calc(10 * var(--px)); accent-color: var(--vermilion); cursor: pointer; }
  .slider:focus-visible { outline: 1px solid var(--vermilion); outline-offset: calc(2 * var(--px)); }
  .size-ends { display: flex; justify-content: space-between; margin: 0 calc(10 * var(--px)); font: var(--t-small); color: var(--slate); font-variant-numeric: tabular-nums; }
  .size-note { margin: calc(6 * var(--px)) calc(10 * var(--px)) 0; font: var(--t-small); color: var(--slate); }
  /* The paper and hairlines of the app's other popups (Popup.svelte), on the
     menu layer the chat's context menu uses; no shadow, as every other menu. */
  .model-menu {
    position: fixed;
    z-index: 30;
    display: grid;
    grid-template-columns: calc(220 * var(--px)) calc(400 * var(--px));
    max-width: calc(100vw - 16 * var(--px));
    max-height: calc(100vh - 16 * var(--px));
    border: 1px solid var(--rule-control);
    background: var(--paper-raised);
    color: var(--ink);
    font: var(--t-item);
    user-select: none;
  }
  .label {
    margin: 0 0 calc(6 * var(--px));
    padding: 0 calc(10 * var(--px));
    font: var(--t-label);
    letter-spacing: var(--track-label);
    text-transform: uppercase;
    color: var(--slate);
  }
  .groups {
    padding: round(calc(14 * var(--px)), 1px) round(calc(8 * var(--px)), 1px);
    border-right: 1px solid var(--rule-control);
    overflow-y: auto;
    max-height: calc(480 * var(--px));
  }
  .group,
  .model {
    overflow-x: auto;
  }
  .hosts {
    max-height: min(30vh, calc(216 * var(--px)));
    overflow-y: auto;
  }
  .level {
    font: inherit;
    color: inherit;
    background: none;
    border: 0;
    cursor: pointer;
  }
  .group,
  .model {
    display: flex;
    align-items: center;
    gap: calc(8 * var(--px));
    width: 100%;
    /* Whole pixels: at zooms where 38 dots is a fraction of a pixel, scrolling
       the list left thin stray lines between the rows (owner, 2026-11-03). */
    height: round(calc(38 * var(--px)), 1px);
    padding: 0 calc(10 * var(--px));
    text-align: left;
  }
  .group :global(svg) {
    flex: none;
    color: var(--slate);
  }
  .name {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .group.recent .name {
    font-style: italic;
  }
  .group:hover,
  .model:hover {
    background: var(--control-hover);
  }
  /* Keyboard focus: the app's vermilion hairline, drawn inside the row so the
     scrolling list never cuts it off. */
  .group:focus-visible,
  .model:focus-visible,
  .level:focus-visible {
    outline: 1px solid var(--vermilion);
    outline-offset: -1px;
  }
  .group[aria-selected="true"] {
    background: var(--pick);
    box-shadow: inset calc(4 * var(--px)) 0 0 var(--vermilion);
  }
  .models {
    display: flex;
    flex-direction: column;
    min-height: 0;
    padding: calc(10 * var(--px)) calc(8 * var(--px)) calc(12 * var(--px));
  }
  .search {
    display: flex;
    align-items: center;
    gap: calc(8 * var(--px));
    height: calc(40 * var(--px));
    margin: 0 0 calc(6 * var(--px));
    padding: 0 calc(10 * var(--px));
    border: 1px solid var(--rule-control);
    color: var(--slate);
  }
  .search:focus-within {
    outline: 1px solid var(--vermilion);
    outline-offset: calc(2 * var(--px));
  }
  .search input {
    flex: 1;
    min-width: 0;
    border: 0;
    outline: none;
    background: none;
    font: inherit;
    color: var(--ink);
  }
  .rows {
    flex: 1;
    min-height: 0;
    max-height: calc(340 * var(--px));
    overflow-y: auto;
  }
  .info {
    flex: none;
    color: var(--slate);
  }
  .check {
    flex: none;
    color: var(--vermilion);
  }
  .model[aria-selected="true"] {
    background: var(--pick);
  }
  /* A provider that cannot run in this folder: dimmed, with the reason
     beside its name and the engine's whole sentence on hover. */
  .model.blocked {
    opacity: 0.45;
    cursor: not-allowed;
  }
  .model.saving,
  .route-item.saving,
  .effort.saving,
  .account.saving {
    opacity: 0.65;
  }
  .saving-text {
    flex: none;
    font: var(--t-small);
    font-style: italic;
    letter-spacing: 0;
    text-transform: none;
    color: var(--slate);
  }
  .section-head {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: calc(8 * var(--px));
  }
  .model.blocked:hover {
    background: none;
  }
  .model.add {
    color: var(--slate);
  }
  .model.add :global(svg) {
    flex: none;
  }
  .model.add:hover {
    color: var(--ink);
  }
  /* The right-click's Remove, at the pointer, over the rows. */
  .remove-menu {
    position: absolute;
    z-index: 2;
    min-width: calc(140 * var(--px));
    border: 1px solid var(--rule-control);
    background: var(--paper-raised);
  }
  .empty {
    margin: calc(10 * var(--px)) calc(10 * var(--px));
    color: var(--slate);
  }
  .route {
    display: flex;
    align-items: center;
    gap: calc(14 * var(--px));
    margin-top: calc(12 * var(--px));
    padding: calc(12 * var(--px)) calc(10 * var(--px)) 0;
    border-top: 1px solid var(--rule-control);
  }
  .route-item {
    display: flex;
    flex: 1;
    align-items: center;
    justify-content: space-between;
    gap: calc(8 * var(--px));
    min-width: 0;
  }
  .route-name {
    font: var(--t-small);
    color: var(--ink);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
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
  .switch:focus-visible {
    outline: 1px solid var(--vermilion);
    outline-offset: calc(2 * var(--px));
  }
  .effort {
    margin-top: calc(12 * var(--px));
    padding-top: calc(12 * var(--px));
    border-top: 1px solid var(--rule-control);
  }
  .levels {
    display: flex;
    margin: 0 calc(10 * var(--px));
    border: 1px solid var(--rule-control);
  }
  .level {
    flex: 1;
    height: calc(36 * var(--px));
    padding: 0 calc(6 * var(--px));
    font: var(--t-small);
    text-align: center;
    white-space: nowrap;
  }
  .level + .level {
    border-left: 1px solid var(--rule-control);
  }
  .level:hover {
    background: var(--control-hover);
  }
  .account {
    margin-top: calc(12 * var(--px));
  }
  .pick {
    position: relative;
    margin: 0 calc(10 * var(--px));
  }
  .drop,
  .option {
    display: flex;
    align-items: center;
    gap: calc(8 * var(--px));
    box-sizing: border-box;
    width: 100%;
    height: calc(36 * var(--px));
    padding: 0 calc(10 * var(--px));
    border: 0;
    background: none;
    font: var(--t-small);
    color: var(--ink);
    text-align: left;
    cursor: pointer;
  }
  .drop {
    border: 1px solid var(--rule-control);
  }
  .drop :global(svg) {
    flex: none;
    color: var(--slate);
  }
  .drop[aria-expanded="true"] :global(svg) {
    transform: rotate(180deg);
  }
  /* The list opens up over the models, so the menu keeps its size. */
  .accounts {
    position: absolute;
    left: 0;
    right: 0;
    bottom: calc(100% - 1px);
    z-index: 1;
    border: 1px solid var(--rule-control);
    background: var(--paper-raised);
  }
  .drop:hover,
  .option:hover {
    background: var(--control-hover);
  }
  .option[aria-selected="true"] {
    background: var(--pick);
  }
  .drop:focus-visible,
  .option:focus-visible {
    outline: 1px solid var(--vermilion);
    outline-offset: -1px;
  }
  /* The chosen level: the band inside an ink hairline, as a selected button. */
  .level[aria-checked="true"] {
    background: var(--band);
    box-shadow: inset 0 0 0 1px var(--ink);
    color: var(--ink);
  }
</style>
