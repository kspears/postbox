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
  import { mediumDate } from './listFormat';
  import { strings } from './strings';

  interface Props {
    /** Opened by a link to this section, so it is brought into view. */
    focus: boolean;
    /** Asks for the password again, then runs then. */
    confirmFirst: (then: () => Promise<void>) => void;
    /** The form confirmFirst shows, while it asks. */
    confirmForm: Snippet;
    /** Reloads the page when error says the session ended. */
    reloadIfSignedOut: (error: ErrorCode) => boolean;
  }
  const { focus, confirmFirst, confirmForm, reloadIfSignedOut }: Props = $props();

  const t = strings.triage;

  // hidden: not offered here, or not known yet.
  let phase = $state<'hidden' | 'ready' | 'unavailable'>('hidden');
  let status = $state<Triage | null>(null);
  let text = $state('');
  let problem = $state('');
  let done = $state('');
  // The saved text, shown after a save was refused because it changed.
  let conflict = $state<string | null>(null);
  let working = $state(false);
  let heading = $state<HTMLElement>();

  // Takes the server's state. The box keeps what was typed when keepText is set.
  async function load(keepText = false): Promise<void> {
    const result = await fetchTriage();
    if (!result.ok) {
      if (reloadIfSignedOut(result.error)) return;
      if (result.error !== 'not_found') phase = 'unavailable';
      return;
    }
    status = result.value;
    if (!keepText) text = status.text || t.starterText;
    phase = 'ready';
  }

  $effect(() => {
    void load();
  });
  $effect(() => {
    if (focus && phase !== 'hidden') heading?.scrollIntoView();
  });

  function failed(error: ErrorCode): void {
    if (reloadIfSignedOut(error)) return;
    problem = error === 'limit_reached' ? t.limitReached : error === 'text_too_long' ? t.tooLong : error === 'throttled' ? strings.errors.throttled : t.unavailable;
  }

  // Runs one change, then shows the state it left. keepText keeps unsaved text in the box.
  async function change(run: () => ReturnType<typeof setTriage>, message: string, keepText: boolean): Promise<void> {
    if (working) return;
    working = true;
    problem = done = '';
    conflict = null;
    try {
      const result = await run();
      if (result.ok) {
        await load(keepText);
        done = message;
      } else if (result.error === 'changed') {
        await load(true);
        conflict = status?.text ?? '';
      } else failed(result.error);
    } finally {
      working = false;
    }
  }

  const version = (): number => status?.version ?? 0;
  const unsaved = $derived(status !== null && text.trim() !== status.text && text !== t.starterText);

  function save(event: SubmitEvent): void {
    event.preventDefault();
    void change(() => saveInstructions(text, version()), t.saved, false);
  }

  function accept(): void {
    const suggested = status?.suggestion?.text;
    if (suggested !== undefined) void change(() => saveInstructions(suggested, version()), t.accepted, unsaved);
  }

  async function turnOn(): Promise<void> {
    const result = await setTriage(true);
    if (result.ok) await load(true);
    else if (result.error === 'confirm_needed') confirmFirst(turnOn);
    else failed(result.error);
  }

  // The lines of text, marking those that other does not have.
  function marked(text: string, other: string): { line: string; changed: boolean }[] {
    if (!text) return [];
    const kept = new Set(other.split('\n').map((line) => line.trim()));
    return text.split('\n').map((line) => ({ line, changed: line.trim() !== '' && !kept.has(line.trim()) }));
  }

  const runProblem = (code: string): string => t.problems[code] ?? t.problem;
</script>

{#if phase !== 'hidden'}
  <section aria-labelledby="triage-heading">
    <h3 id="triage-heading" bind:this={heading}>{t.heading}</h3>
    <p class="note">{t.intro}</p>
    {#if phase === 'unavailable'}
      <p class="error-banner" role="alert">{t.unavailable}</p>
    {:else if status}
      {#if status.suggestion}
        <div class="box" role="group" aria-labelledby="suggestion-heading">
          <h4 id="suggestion-heading">{t.suggestionHeading}</h4>
          <p class="note">{t.suggestionNote}</p>
          <div class="compare">
            <div>
              <h5>{t.inUse}</h5>
              <pre>{#each marked(status.text, status.suggestion.text) as l, i (i)}{#if l.changed}<del>{l.line + '\n'}</del>{:else}{l.line + '\n'}{/if}{:else}{t.nothingSaved}{/each}</pre>
            </div>
            <div>
              <h5>{t.suggested}</h5>
              <pre>{#each marked(status.suggestion.text, status.text) as l, i (i)}{#if l.changed}<ins>{l.line + '\n'}</ins>{:else}{l.line + '\n'}{/if}{:else}{t.nothingSaved}{/each}</pre>
            </div>
          </div>
          <div class="buttons">
            <button type="button" class="primary" disabled={working} onclick={accept}>{t.accept}</button>
            <button type="button" disabled={working} onclick={() => change(() => discardSuggestion(version()), t.discarded, true)}>{t.discard}</button>
          </div>
        </div>
      {/if}

      <form onsubmit={save}>
        <label for="triage-text">{t.instructions}</label>
        <textarea id="triage-text" rows="8" maxlength="5000" bind:value={text}></textarea>
        <p class="note">
          {#if !status.changed}{t.starter}{:else if status.changedBy}{t.changedBy(status.changedBy, mediumDate(status.changed))}{:else}{t.changedByYou(
              mediumDate(status.changed),
            )}{/if}
          {t.folderHint}
        </p>
        {#if conflict !== null}
          <div role="alert">
            <p class="error-banner">{t.changedMeanwhile}</p>
            <pre>{conflict || t.nothingSaved}</pre>
          </div>
        {/if}
        <div class="buttons"><button type="submit" class="primary" disabled={working}>{t.save}</button></div>
      </form>
      {#if problem}<p class="error-banner" role="alert">{problem}</p>{/if}
      {#if done}<p class="note" role="status">{done}</p>{/if}

      <div class="switch">
        <span>
          {status.on ? t.on : t.off}
          {#if status.lastRun}
            {t.lastRun(mediumDate(status.lastRun.time), status.lastRun.moved, status.lastRun.kept)}
            {#if status.lastRun.problem}{runProblem(status.lastRun.problem)}{/if}
          {:else if status.on}{t.noRun}{/if}
        </span>
        {#if status.on}
          <button type="button" disabled={working} onclick={() => change(() => setTriage(false), t.turnedOffNote, true)}>{t.turnOff}</button>
        {:else}
          <button type="button" disabled={working || !status.text} onclick={turnOn}>{t.turnOn}</button>
        {/if}
      </div>
      {#if !status.on && !status.text}<p class="note">{t.saveFirst}</p>{/if}
      {@render confirmForm()}
    {/if}
  </section>
{/if}

<style>
  h3 {
    margin: 1rem 0 0.5rem;
    font-size: 1rem;
  }

  h4,
  h5 {
    margin: 0;
    font-size: 0.95rem;
  }

  h5 {
    font-size: 0.85rem;
    color: var(--text-muted);
  }

  .note {
    margin: 0.25rem 0 0.5rem;
    font-size: 0.85rem;
    color: var(--text-muted);
  }

  .box {
    margin: 0.75rem 0;
    padding: 0.75rem;
    border: 1px solid var(--accent);
    border-radius: 0.6rem;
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
    font-size: 0.9rem;
    color: var(--text-muted);
  }

  textarea {
    box-sizing: border-box;
    width: 100%;
    margin-top: 0.25rem;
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
    margin-top: 0.75rem;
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
