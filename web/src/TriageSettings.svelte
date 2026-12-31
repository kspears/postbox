<script lang="ts">
  import type { Snippet } from 'svelte';
  import {
    discardSuggestion,
    saveInstructions,
    setTriage,
    triage as fetchTriage,
    type ErrorCode,
    type Triage,
  } from './api';
  import { lineDiff } from './lineDiff';
  import { mediumDate } from './listFormat';
  import { strings } from './strings';

  interface Props {
    /** Told whether daily triage is offered here, once that is known. */
    onOffered: (offered: boolean) => void;
    /** Asks for the password again, then runs then. */
    confirmFirst: (then: () => Promise<void>) => void;
    /** The form confirmFirst shows, while it asks. */
    confirmForm: Snippet;
    /** Reloads the page when error says the session ended. */
    reloadIfSignedOut: (error: ErrorCode) => boolean;
  }
  const { onOffered, confirmFirst, confirmForm, reloadIfSignedOut }: Props = $props();

  const t = strings.triage;

  // hidden: not offered here, or not known yet.
  let phase = $state<'hidden' | 'ready' | 'unavailable'>('hidden');
  let status = $state<Triage | null>(null);
  let text = $state('');
  // What the box held when it was last filled, and the version that was: a save is based on it, not on
  // a newer version that a later look at the server found.
  let filled = $state('');
  let base = 0;
  let baseText = ''; // the saved text of that version
  // Where problem and done show: beside what was changed.
  let spot = $state<'suggestion' | 'switch' | 'text'>('text');
  let problem = $state('');
  let done = $state('');
  // The saved text, shown after a save was refused because it changed.
  let conflict = $state<string | null>(null);
  let working = $state(false);

  // Takes the server's state. With keepText the box keeps what was typed in it.
  // Reports whether the state was read.
  async function load(keepText = false): Promise<boolean> {
    const result = await fetchTriage();
    if (!result.ok) {
      if (reloadIfSignedOut(result.error)) return false;
      if (status) problem = t.unavailable; // the box, and what was typed in it, stays
      else {
        if (result.error !== 'not_found') phase = 'unavailable';
        onOffered(result.error !== 'not_found');
      }
      return false;
    }
    status = result.value;
    if (!keepText || text === filled) {
      // An emptied text is shown as empty: the starter would look as if it were in force.
      text = filled = status.changed ? status.text : t.starterText;
      rebase(status);
    } else if (status.text === baseText) rebase(status);
    phase = 'ready';
    onOffered(true);
    return true;
  }

  function rebase(on: Triage): void {
    base = on.version;
    baseText = on.text;
  }

  $effect(() => {
    void load();
  });

  function failed(error: ErrorCode): void {
    if (reloadIfSignedOut(error)) return;
    problem = error === 'limit_reached' ? t.limitReached : error === 'text_too_long' ? t.tooLong : error === 'throttled' ? strings.errors.throttled : t.unavailable;
  }

  // Runs one change, then shows the state it left. keepText keeps unsaved text in the box.
  async function change(run: () => ReturnType<typeof setTriage>, message: string, keepText: boolean, where: typeof spot): Promise<void> {
    if (working) return;
    spot = where;
    working = true;
    problem = done = '';
    conflict = null;
    try {
      const result = await run();
      if (result.ok) {
        await load(keepText);
        done = message;
      } else if (result.error === 'changed') {
        if ((await load(true)) && status) {
          // Shown below the box, so the next save may replace it.
          rebase(status);
          conflict = status.text;
        } else problem = t.changedUnread;
      } else failed(result.error);
    } finally {
      working = false;
    }
  }

  const version = (): number => status?.version ?? 0;
  const unsaved = $derived(text !== filled);

  function save(event: SubmitEvent): void {
    event.preventDefault();
    if ([...text.trim()].length > 5000) {
      spot = 'text';
      problem = t.tooLong;
      done = '';
      return;
    }
    void change(() => saveInstructions(text, base), t.saved, false, 'text');
  }

  function accept(): void {
    const suggested = status?.suggestion?.text;
    if (suggested !== undefined) void change(() => saveInstructions(suggested, version()), t.accepted, unsaved, 'suggestion');
  }

  async function turnOn(): Promise<void> {
    if (working) return;
    spot = 'switch';
    working = true;
    problem = done = '';
    conflict = null;
    try {
      const result = await setTriage(true);
      if (result.ok) await load(true);
      else if (result.error === 'confirm_needed') confirmFirst(turnOn);
      else failed(result.error);
    } finally {
      working = false;
    }
  }

  const diff = $derived(status?.suggestion ? lineDiff(status.text, status.suggestion.text) : null);

  const runProblem = (code: string): string => t.problems[code] ?? t.problem;
</script>

{#snippet outcome()}
  {#if problem}<p class="error-banner" role="alert">{problem}</p>{/if}
  {#if done}<p class="note" role="status">{done}</p>{/if}
{/snippet}

{#if phase !== 'hidden'}
  <section aria-labelledby="triage-heading">
    <h2 id="triage-heading">{t.heading}</h2>
    {#if phase === 'unavailable'}
      <p class="error-banner" role="alert">{t.unavailable}</p>
    {:else if status}
      {#if status.suggestion}
        <div class="settings-card box" role="group" aria-labelledby="suggestion-heading">
          <h3 id="suggestion-heading">{t.suggestionHeading}</h3>
          <p class="note">{t.suggestionNote}</p>
          <div class="compare">
            <div>
              <h4>{t.inUse}</h4>
              <pre>{#each diff?.before ?? [] as l, i (i)}{#if l.changed}<del>{l.line + '\n'}</del>{:else}{l.line + '\n'}{/if}{:else}{t.nothingSaved}{/each}</pre>
            </div>
            <div>
              <h4>{t.suggested}</h4>
              <pre>{#each diff?.after ?? [] as l, i (i)}{#if l.changed}<ins>{l.line + '\n'}</ins>{:else}{l.line + '\n'}{/if}{:else}{t.nothingSaved}{/each}</pre>
            </div>
          </div>
          <div class="buttons">
            <button type="button" class="primary" disabled={working} onclick={accept}>{t.accept}</button>
            <button type="button" disabled={working} onclick={() => change(() => discardSuggestion(version()), t.discarded, true, 'suggestion')}>{t.discard}</button>
          </div>
          {#if spot === 'suggestion'}{@render outcome()}{/if}
        </div>
      {/if}

      <div class="settings-card">
        <div class="switch">
          <span>
            <strong>{status.on ? t.on : t.off}</strong>
            {#if status.lastRun}
              {t.lastRun(mediumDate(status.lastRun.time), status.lastRun.moved, status.lastRun.kept)}
              {#if status.lastRun.problem}{runProblem(status.lastRun.problem)}{/if}
            {:else if status.on}{t.noRun}{/if}
          </span>
          {#if status.on}
            <button type="button" disabled={working} onclick={() => change(() => setTriage(false), t.turnedOffNote, true, 'switch')}>{t.turnOff}</button>
          {:else}
            <button type="button" disabled={working || !status.text} onclick={turnOn}>{t.turnOn}</button>
          {/if}
        </div>
        <p class="note">{t.intro}</p>
        {#if !status.text}<p class="note">{status.on ? t.nothingToFollow : t.saveFirst}</p>{/if}
        {#if spot === 'switch'}{@render outcome()}{/if}
        {@render confirmForm()}
      </div>

      <div class="settings-card">
        <form onsubmit={save}>
          <label for="triage-text">{t.instructions}</label>
          <textarea id="triage-text" rows="8" readonly={working} bind:value={text}></textarea>
          <p class="note">
            {#if !status.changed}{t.starter}{:else if status.copied}{t.copied(mediumDate(status.changed))}{:else if status.changedBy}{t.changedBy(status.changedBy, mediumDate(status.changed))}{:else}{t.changedByYou(
                mediumDate(status.changed),
              )}{/if}
            {t.folderHint}
          </p>
          {#if conflict !== null}
            <!-- Accept and Discard are cards above, so what refused them may be off screen. -->
            <div role="alert" {@attach (e: HTMLElement) => e.scrollIntoView({ block: 'nearest' })}>
              <p class="error-banner">{t.changedMeanwhile}</p>
              <pre>{conflict || t.nothingSaved}</pre>
            </div>
          {/if}
          <div class="buttons"><button type="submit" class="primary" disabled={working}>{t.save}</button></div>
        </form>
        {#if spot === 'text' || (spot === 'suggestion' && !status.suggestion)}{@render outcome()}{/if}
      </div>
    {/if}
  </section>
{/if}

<style>
  h2 {
    margin: 0 0 1rem;
    font-size: 1.25rem;
    font-weight: 650;
    letter-spacing: -0.02em;
  }

  h4 {
    margin: 0;
    font-size: 0.85rem;
    color: var(--text-muted);
  }

  .note {
    margin: 0.25rem 0 0.5rem;
    padding: 0;
    font-size: 0.85rem;
    line-height: 1.45;
    color: var(--text-muted);
  }

  .note:last-child {
    margin-bottom: 0;
  }

  .error-banner {
    margin-top: 0.75rem;
  }

  .box {
    border-color: var(--accent);
  }

  .compare {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(13rem, 1fr));
    gap: 0.75rem;
  }

  pre {
    margin: 0.25rem 0 0.75rem;
    padding: 0.5rem;
    border-radius: 0.4rem;
    background: var(--bg);
    font: inherit;
    font-size: 0.9rem;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }

  ins {
    background: color-mix(in srgb, var(--accent) 18%, transparent);
    text-decoration: none;
  }

  del {
    color: var(--text-muted);
  }

  label {
    font-weight: 600;
  }

  textarea {
    box-sizing: border-box;
    width: 100%;
    margin-top: 0.6rem;
    padding: 0.45rem 0.55rem;
    border: 1px solid var(--border);
    border-radius: 0.4rem;
    background: var(--surface);
    color: var(--text);
    font: inherit;
    resize: vertical;
  }

  .switch {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    margin-bottom: 0.5rem;
  }

  .switch button {
    flex: none;
  }

  .buttons {
    display: flex;
    gap: 0.5rem;
  }

  button {
    border: 1px solid var(--border);
    border-radius: 0.5rem;
    padding: 0.35rem 0.8rem;
    background: var(--surface);
    color: var(--text);
    cursor: pointer;
  }

  .primary {
    border-color: var(--accent);
    background: var(--accent);
    color: var(--on-accent);
    font-weight: 600;
  }
</style>
