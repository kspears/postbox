<script lang="ts">
  import { tick } from 'svelte';
  import {
    appPasswords as fetchAppPasswords,
    cancelled,
    changePassword,
    confirmPassword,
    createAppPassword,
    createPasskey,
    deleteIdentity,
    passkeysSupported,
    removePasskey,
    revokeAppPassword,
    saveIdentity,
    savePasskey,
    savePreferences,
    passkeys as fetchPasskeys,
    sessionConfirmed,
    setRequirePasskey,
    unlockNewPasskey,
    type AppPassword,
    type ErrorCode,
    type Identity,
    type NewPasskey,
    type Passkey,
    type Preferences,
  } from './api';
  import Dialog from './Dialog.svelte';
  import { mediumDate } from './listFormat';
  import type RichEditor from './RichEditor.svelte';
  import { strings } from './strings';
  import TriageSettings from './TriageSettings.svelte';

  interface Props {
    account: string;
    preferences: Preferences;
    identities: Identity[];
    accountAPI: boolean;
    /** Opened by a link to "Daily triage". */
    showTriage: boolean;
    onPreferences: (p: Preferences) => void;
    onIdentities: (list: Identity[]) => void;
    onClose: () => void;
  }
  const { account, preferences, identities, accountAPI, showTriage, onPreferences, onIdentities, onClose }: Props = $props();

  let dialog = $state<HTMLDialogElement>();
  $effect(() => {
    dialog?.showModal();
    return () => dialog?.close();
  });

  let problem = $state('');

  async function choose(p: Preferences): Promise<void> {
    onPreferences(p);
    const result = await savePreferences(p);
    problem = result.ok ? '' : strings.settings.saveFailed;
  }

  // The identity being edited: an existing one by id, or a new one (id 0).
  let editing = $state<Identity | null>(null);
  let editor = $state<ReturnType<typeof RichEditor>>();
  const richReady = import('./RichEditor.svelte').then((m) => m.default);
  let invalid = $state(false);

  function edit(i: Identity): void {
    editing = { ...i };
    invalid = false;
  }

  async function save(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    if (!editing) return;
    const result = await saveIdentity({ ...editing, signature: editor?.html() ?? '' });
    if (!result.ok) {
      invalid = true;
      problem = strings.settings.identityFailed;
      return;
    }
    problem = '';
    const saved = result.value;
    onIdentities(identities.some((i) => i.id === saved.id) ? identities.map((i) => (i.id === saved.id ? saved : i)) : [...identities, saved]);
    editing = null;
  }

  async function remove(i: Identity): Promise<void> {
    const result = await deleteIdentity(i.id);
    if (!result.ok) {
      problem = strings.settings.identityFailed;
      return;
    }
    onIdentities(identities.filter((x) => x.id !== i.id));
  }

  // --- passkeys ---
  // Loaded fresh each time Settings opens.
  let passkeys = $state<Passkey[]>([]);
  let required = $state(false);
  $effect(() => {
    void fetchPasskeys().then((result) => {
      if (!result.ok) return;
      passkeys = result.value.passkeys;
      required = result.value.requirePasskey;
    });
  });

  const addedOn = (p: Passkey): string => mediumDate(p.added);

  // A passkey created whose PRF output still has to be asked for, in a second prompt.
  let unfinished = $state<NewPasskey | null>(null);
  let passkeyProblem = $state('');
  let working = $state(false);

  async function addPasskey(): Promise<void> {
    passkeyProblem = '';
    working = true;
    try {
      const created = await createPasskey().catch(() => null);
      if (created === null) {
        passkeyProblem = strings.settings.passkeyFailed;
        return;
      }
      if (created === cancelled) return;
      if (!created.ok) {
        // Not run again by itself: some browsers allow a passkey prompt only straight after a click.
        if (created.error === 'confirm_needed') confirmFirst(null);
        else passkeyProblem = strings.settings.passkeyFailed;
        return;
      }
      // A provider with PRF that gave no output yet is asked once more, in a second prompt.
      if (created.value.prfEnabled && !created.value.prf) unfinished = created.value;
      else await keep(created.value);
    } finally {
      working = false;
    }
  }

  async function finishPasskey(): Promise<void> {
    const pending = unfinished;
    if (!pending) return;
    working = true;
    try {
      const used = await unlockNewPasskey(pending).catch(() => null);
      // Dismissed while the prompt was open (a second Escape can still close it): stays unsaved.
      if (used === cancelled || unfinished !== pending) return;
      unfinished = null;
      if (used === null) {
        passkeyProblem = strings.settings.passkeyFailed;
        return;
      }
      // Some providers say they have PRF and then give no usable output (1Password's extension,
      // FS-5593). Saved without it, the server's key locks the password instead.
      await keep(used);
      // The dialog closed while "Add a passkey" was disabled, so the focus went nowhere.
      working = false;
      await tick();
      addButton?.focus();
    } finally {
      working = false;
    }
  }

  async function keep(p: NewPasskey): Promise<void> {
    const saved = await savePasskey(p);
    if (saved.ok) passkeys = [...passkeys, saved.value];
    else passkeyProblem = saved.error === 'passkey_unsupported' ? strings.settings.passkeyUnsupported : strings.settings.passkeyFailed;
  }

  async function forget(p: Passkey): Promise<void> {
    const result = await removePasskey(p.id);
    if (!result.ok) {
      if (result.error === 'confirm_needed') confirmFirst(() => forget(p));
      else problem = strings.settings.saveFailed;
      return;
    }
    passkeys = passkeys.filter((x) => x.id !== p.id);
    required = result.value.requirePasskey;
  }

  async function require(on: boolean): Promise<void> {
    required = on;
    const result = await setRequirePasskey(on);
    if (result.ok) return;
    required = !on;
    if (result.error === 'confirm_needed') confirmFirst(() => require(on));
    else problem = strings.settings.saveFailed;
  }

  // --- the password again ---
  // Changing passkeys needs the password entered recently; the change waits here until it is.
  // null while asking: nothing to run after (adding a passkey is started again by its button).
  let waiting = $state<{ then: (() => Promise<void>) | null; where: 'passkeys' | 'apps' | 'triage' } | null>(null);
  let confirmText = $state('');
  let confirmProblem = $state('');
  let confirmWorking = $state(false);
  let addButton = $state<HTMLButtonElement>();

  function confirmFirst(then: (() => Promise<void>) | null, where: 'passkeys' | 'apps' | 'triage' = 'passkeys'): void {
    waiting = { then, where };
    confirmText = '';
    confirmProblem = '';
  }

  // The session ended meanwhile: the reload shows the sign-in screen.
  function reloadIfSignedOut(error: ErrorCode): boolean {
    if (error !== 'signed_out' && error !== 'password_changed') return false;
    location.reload();
    return true;
  }

  async function confirm(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    if (confirmWorking) return;
    confirmWorking = true;
    const result = await confirmPassword(confirmText).finally(() => (confirmWorking = false));
    if (!result.ok) {
      if (reloadIfSignedOut(result.error)) return;
      confirmText = '';
      confirmProblem =
        result.error === 'wrong_credentials'
          ? strings.settings.wrongPassword
          : (strings.errors[result.error as keyof typeof strings.errors] ?? strings.errors.internal);
      return;
    }
    const then = waiting?.then;
    waiting = null;
    if (then) await then();
    else addButton?.focus();
  }

  // --- app passwords ---
  let appList = $state<AppPassword[]>([]);
  // loading until the list arrives; the others replace the section's list and button.
  let appState = $state<'loading' | 'ready' | 'throttled' | 'unavailable'>('loading');
  let creating = $state(false);
  let newName = $state('');
  let newCanSend = $state(false);
  let newCanDelete = $state(false);
  let createProblem = $state('');
  let createWorking = $state(false);
  // The password just made. Held only here, only until "Done"; never stored anywhere else.
  let shown = $state<{ name: string; secret: string } | null>(null);
  let copied = $state<'copied' | 'failed' | null>(null);
  let revoking = $state<AppPassword | null>(null);

  // Every failure of an app-password call that is not the caller's own to explain.
  function appFailed(error: ErrorCode): void {
    if (!reloadIfSignedOut(error)) appState = error === 'throttled' ? 'throttled' : 'unavailable';
  }

  async function loadAppPasswords(): Promise<void> {
    const result = await fetchAppPasswords();
    if (!result.ok) {
      appFailed(result.error);
      return;
    }
    appList = result.value;
    appState = 'ready';
  }

  $effect(() => {
    if (accountAPI) void loadAppPasswords();
  });

  function openCreate(): void {
    creating = true;
    newName = '';
    newCanSend = false;
    newCanDelete = false;
    createProblem = '';
  }

  async function startCreate(): Promise<void> {
    const result = await sessionConfirmed();
    if (result.ok) openCreate();
    else if (result.error === 'confirm_needed') confirmFirst(async () => openCreate(), 'apps');
    else appFailed(result.error);
  }

  async function submitCreate(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    if (createWorking) return;
    const name = newName;
    createProblem = '';
    createWorking = true;
    const result = await createAppPassword(name, newCanSend, newCanDelete).finally(() => (createWorking = false));
    if (result.ok) {
      appList = [result.value.appPassword, ...appList];
      shown = { name: result.value.appPassword.name, secret: result.value.secret };
      copied = null;
      creating = false;
      return;
    }
    switch (result.error) {
      case 'confirm_needed':
        confirmFirst(() => submitCreate(event), 'apps');
        return;
      case 'invalid_name':
        createProblem = strings.settings.invalidName;
        return;
      case 'name_taken':
        createProblem = strings.settings.nameTaken(name);
        return;
      case 'limit_reached':
        createProblem = strings.settings.limitReached;
        return;
      default:
        creating = false;
        appFailed(result.error);
    }
  }

  async function copySecret(): Promise<void> {
    if (!shown) return;
    try {
      // navigator.clipboard is missing outside a secure context, such as plain-http development.
      await navigator.clipboard.writeText(shown.secret);
      copied = 'copied';
    } catch {
      copied = 'failed';
    }
  }

  async function revokeConfirmed(): Promise<void> {
    const target = revoking;
    revoking = null;
    if (!target) return;
    const result = await revokeAppPassword(target.id);
    if (result.ok) appList = appList.filter((a) => a.id !== target.id);
    else if (result.error === 'not_found') await loadAppPasswords();
    else appFailed(result.error);
  }

  const access = (a: AppPassword): string =>
    a.canSend && a.canDelete
      ? strings.settings.accessBoth
      : a.canSend
        ? strings.settings.accessSend
        : a.canDelete
          ? strings.settings.accessDelete
          : strings.settings.accessNone;

  // --- change password ---
  let currentPw = $state('');
  let newPw = $state('');
  let repeatPw = $state('');
  let alsoRevoke = $state(false);
  let pwWorking = $state(false);
  let pwProblem = $state('');
  let pwDone = $state(false);

  const passwordErrors: Partial<Record<ErrorCode, string>> = {
    wrong_credentials: strings.settings.wrongPassword,
    password_too_short: strings.settings.passwordTooShort,
    password_too_long: strings.settings.passwordTooLong,
    password_not_allowed: strings.settings.passwordNotAllowed,
    throttled: strings.errors.throttled,
  };

  async function submitPassword(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    if (pwWorking) return;
    pwDone = false;
    if (newPw !== repeatPw) {
      pwProblem = strings.settings.passwordsDiffer;
      return;
    }
    pwProblem = '';
    pwWorking = true;
    const revokeAll = alsoRevoke;
    const result = await changePassword(currentPw, newPw, revokeAll).finally(() => (pwWorking = false));
    if (!result.ok) {
      if (reloadIfSignedOut(result.error)) return;
      pwProblem = passwordErrors[result.error] ?? strings.settings.passwordUnavailable;
      return;
    }
    currentPw = newPw = repeatPw = '';
    alsoRevoke = false;
    pwDone = true;
    if (revokeAll && appState === 'ready') appList = [];
  }

  const appearances = [
    { value: 'system', label: strings.settings.system },
    { value: 'light', label: strings.settings.light },
    { value: 'dark', label: strings.settings.dark },
  ] as const;
  const modes = [
    { value: 'rich', label: strings.settings.rich },
    { value: 'plain', label: strings.settings.plain },
  ] as const;
</script>

{#snippet askPassword()}
  {#if waiting}
    {const text = $derived({ passkeys: strings.settings.confirm, apps: strings.settings.confirmAppPassword, triage: strings.settings.confirmTriage }[waiting.where])}
    <form class="identity" onsubmit={confirm} aria-label={text}>
      <p class="note">{text}</p>
      <label>
        {strings.settings.confirmPassword}
        <!-- svelte-ignore a11y_autofocus -->
        <input type="password" autocomplete="current-password" required autofocus bind:value={confirmText} />
      </label>
      {#if confirmProblem}<p class="error-banner" role="alert">{confirmProblem}</p>{/if}
      <div class="buttons">
        <button type="submit" class="primary" disabled={confirmWorking}>{strings.settings.confirmContinue}</button>
        <button type="button" onclick={() => (waiting = null)}>{strings.settings.cancel}</button>
      </div>
    </form>
  {/if}
{/snippet}

<dialog bind:this={dialog} aria-label={strings.settings.heading} onclose={onClose}>
  <header>
    <h2>{strings.settings.heading}</h2>
    <button type="button" class="icon" aria-label={strings.compose.close} onclick={() => dialog?.close()}>×</button>
  </header>

  {#if problem}<p class="error-banner" role="alert">{problem}</p>{/if}

  <fieldset>
    <legend>{strings.settings.appearance}</legend>
    {#each appearances as a (a.value)}
      <label>
        <input type="radio" name="appearance" checked={preferences.appearance === a.value} onchange={() => choose({ ...preferences, appearance: a.value })} />
        {a.label}
      </label>
    {/each}
  </fieldset>

  <fieldset>
    <legend>{strings.settings.newMessages}</legend>
    {#each modes as m (m.value)}
      <label>
        <input type="radio" name="composer" checked={preferences.composer === m.value} onchange={() => choose({ ...preferences, composer: m.value })} />
        {m.label}
      </label>
    {/each}
  </fieldset>

  <section aria-labelledby="identities-heading">
    <h3 id="identities-heading">{strings.settings.identities}</h3>
    <ul class="identities">
      {#each identities as i (i.id)}
        <li>
          <span class="who">{i.name ? `${i.name} <${i.email}>` : i.email}</span>
          <button type="button" onclick={() => edit(i)} aria-label={strings.settings.edit(i.email)}>{strings.settings.editShort}</button>
          {#if i.email.toLowerCase() !== account.toLowerCase()}
            <button type="button" onclick={() => remove(i)} aria-label={strings.settings.remove(i.email)}>{strings.settings.removeShort}</button>
          {/if}
        </li>
      {/each}
    </ul>
    {#if !editing}
      <button type="button" class="add" onclick={() => edit({ id: 0, name: '', email: '', signature: '' })}>{strings.settings.addIdentity}</button>
    {/if}
  </section>

  {#if passkeysSupported}
    <section aria-labelledby="passkeys-heading">
      <h3 id="passkeys-heading">{strings.settings.passkeys}</h3>
      <ul class="identities">
        {#each passkeys as p (p.id)}
          <li>
            <span class="who"
              >{strings.settings.passkeyAdded(addedOn(p))}{#if p.lock === 'server'}<span class="lock"
                  >{strings.settings.passkeyServerLock}</span
                >{/if}</span
            >
            <button type="button" onclick={() => forget(p)} aria-label={strings.settings.removePasskey(addedOn(p))}>
              {strings.settings.removeShort}
            </button>
          </li>
        {/each}
      </ul>
      {#if passkeyProblem}<p class="error-banner" role="alert">{passkeyProblem}</p>{/if}
      {#if waiting?.where === 'passkeys'}{@render askPassword()}{/if}
      <button type="button" class="add" disabled={working} onclick={addPasskey} bind:this={addButton}>{strings.settings.addPasskey}</button>
      <label class="require">
        <input
          type="checkbox"
          role="switch"
          checked={required}
          disabled={passkeys.length === 0}
          onchange={(e) => require(e.currentTarget.checked)}
        />
        {strings.settings.requirePasskey}
      </label>
      <p class="note">{strings.settings.requireNote}</p>
    </section>
  {/if}

  {#if accountAPI}
    <TriageSettings focus={showTriage} confirmFirst={(then) => confirmFirst(then, 'triage')} {reloadIfSignedOut}>
      {#snippet confirmForm()}{#if waiting?.where === 'triage'}{@render askPassword()}{/if}{/snippet}
    </TriageSettings>

    <section aria-labelledby="apps-heading">
      <h3 id="apps-heading">{strings.settings.appPasswords}</h3>
      <p class="note">{strings.settings.appPasswordsIntro}</p>
      {#if appState === 'throttled'}
        <p class="error-banner" role="alert">{strings.errors.throttled}</p>
      {:else if appState === 'unavailable'}
        <p class="error-banner" role="alert">{strings.settings.appPasswordsUnavailable}</p>
      {:else if appState === 'ready'}
        {#if appList.length === 0}
          <p class="note">{strings.settings.noAppPasswords}</p>
        {:else}
          <table class="apps">
            <thead>
              <tr>
                <th scope="col">{strings.settings.name}</th>
                <th scope="col">{strings.settings.colAccess}</th>
                <th scope="col">{strings.settings.colCreated}</th>
                <td></td>
              </tr>
            </thead>
            <tbody>
              {#each appList as a (a.id)}
                <tr>
                  <td class="app-name">{a.name}</td>
                  <td>{access(a)}</td>
                  <td>{mediumDate(a.created)}</td>
                  <td>
                    <button type="button" aria-label={strings.settings.revokeLabel(a.name)} onclick={() => (revoking = a)}>
                      {strings.settings.revoke}
                    </button>
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        {/if}
        {#if waiting?.where === 'apps'}{@render askPassword()}{/if}
        {#if shown}
          <div class="secret-box">
            <code class="secret" aria-label={strings.settings.appPasswordSecret}>{shown.secret}</code>
            <p class="note">{strings.settings.copyNow}</p>
            {#if copied}
              <p class="note" role="status">
                {copied === 'copied' ? strings.settings.copied : strings.settings.copyFailed}
              </p>
            {/if}
            <div class="buttons">
              <button type="button" onclick={copySecret}>{strings.settings.copy}</button>
              <button type="button" class="primary" onclick={() => (shown = null)}>{strings.settings.done}</button>
            </div>
          </div>
        {:else if creating}
          <form class="identity" onsubmit={submitCreate} aria-label={strings.settings.createAppPassword}>
            <label>
              {strings.settings.name}
              <input required maxlength="64" autocomplete="off" bind:value={newName} aria-invalid={createProblem !== ''} />
            </label>
            <label class="check">
              <input type="checkbox" bind:checked={newCanSend} />
              {strings.settings.canSend}
            </label>
            <label class="check">
              <input type="checkbox" bind:checked={newCanDelete} />
              {strings.settings.canDelete}
            </label>
            <p class="note">{strings.settings.canDeleteHint}</p>
            {#if createProblem}<p class="error-banner" role="alert">{createProblem}</p>{/if}
            <div class="buttons">
              <button type="submit" class="primary" disabled={createWorking}>{strings.settings.create}</button>
              <button type="button" onclick={() => (creating = false)}>{strings.settings.cancel}</button>
            </div>
          </form>
        {:else if !waiting}
          <button type="button" class="add" onclick={startCreate}>{strings.settings.createAppPassword}</button>
        {/if}
      {/if}
    </section>

    <section aria-labelledby="password-heading">
      <h3 id="password-heading">{strings.settings.changePassword}</h3>
      <form class="identity" onsubmit={submitPassword}>
        <label>
          {strings.settings.currentPassword}
          <input type="password" autocomplete="current-password" required bind:value={currentPw} />
        </label>
        <label>
          {strings.settings.newPassword}
          <input type="password" autocomplete="new-password" required bind:value={newPw} />
        </label>
        <label>
          {strings.settings.confirmNewPassword}
          <input type="password" autocomplete="new-password" required bind:value={repeatPw} />
        </label>
        <label class="check">
          <input type="checkbox" bind:checked={alsoRevoke} />
          {strings.settings.alsoRevoke}
        </label>
        {#if pwProblem}<p class="error-banner" role="alert">{pwProblem}</p>{/if}
        {#if pwDone}<p class="note" role="status">{strings.settings.passwordChanged}</p>{/if}
        <div class="buttons">
          <button type="submit" class="primary" disabled={pwWorking}>{strings.settings.changePassword}</button>
        </div>
      </form>
    </section>
  {/if}

  {#if editing}
    <form class="identity" onsubmit={save} aria-label={editing.id ? strings.settings.edit(editing.email) : strings.settings.addIdentity}>
      <label>
        {strings.settings.name}
        <input bind:value={editing.name} />
      </label>
      <label>
        {strings.settings.email}
        <input
          type="email"
          required
          bind:value={editing.email}
          readonly={editing.id !== 0 && editing.email.toLowerCase() === account.toLowerCase()}
          aria-invalid={invalid}
        />
      </label>
      <div class="signature">
        <span class="label">{strings.settings.signature}</span>
        {#await richReady then Editor}
          {#key editing.id}
            <Editor
            bind:this={editor}
            content={editing.signature}
            label={strings.settings.signature}
            images={new Map()}
            onChange={() => {}}
            onImages={async () => []}
              onFiles={() => {}}
            />
          {/key}
        {/await}
      </div>
      <div class="buttons">
        <button type="submit" class="primary">{strings.settings.save}</button>
        <button type="button" onclick={() => (editing = null)}>{strings.settings.cancel}</button>
      </div>
    </form>
  {/if}
</dialog>

{#if unfinished}
  <Dialog label={strings.settings.finishHeading} busy={working} onClose={() => (unfinished = null)}>
    <h2 class="dialog-title">{strings.settings.finishHeading}</h2>
    <p>{strings.settings.finishPasskey}</p>
    <div class="buttons">
      <button type="button" class="primary" disabled={working} onclick={finishPasskey}>{strings.settings.usePasskey}</button>
      <button type="button" disabled={working} onclick={() => (unfinished = null)}>{strings.settings.cancel}</button>
    </div>
  </Dialog>
{/if}

{#if revoking}
  <Dialog label={strings.settings.revokeLabel(revoking.name)} onClose={() => (revoking = null)}>
    <p>{strings.settings.revokeQuestion(revoking.name)}</p>
    <div class="buttons">
      <button type="button" class="primary" onclick={revokeConfirmed}>{strings.settings.revoke}</button>
      <button type="button" onclick={() => (revoking = null)}>{strings.settings.cancel}</button>
    </div>
  </Dialog>
{/if}

<style>
  .require {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    margin-top: 0.75rem;
  }

  .note {
    margin: 0.25rem 0 0.5rem;
    font-size: 0.85rem;
    color: var(--text-muted);
  }

  dialog {
    width: min(36rem, calc(100vw - 2rem));
    max-height: calc(100dvh - 2rem);
    padding: 1rem 1.25rem 1.25rem;
    border: none;
    border-radius: 0.9rem;
    background: var(--surface);
    color: var(--text);
    box-shadow: var(--shadow);
  }

  @media (max-width: 767px) {
    dialog {
      width: 100vw;
      max-width: 100vw;
      height: 100dvh;
      max-height: 100dvh;
      margin: 0;
      border-radius: 0;
    }
  }

  dialog::backdrop {
    background: light-dark(#0003, #0008);
  }

  header {
    display: flex;
    align-items: center;
  }

  header h2 {
    flex: 1;
    margin: 0;
    font-size: 1.15rem;
  }

  h3 {
    margin: 1rem 0 0.5rem;
    font-size: 1rem;
  }

  fieldset {
    display: flex;
    flex-wrap: wrap;
    gap: 1rem;
    margin: 1rem 0 0;
    padding: 0;
    border: none;
  }

  legend {
    width: 100%;
    margin-bottom: 0.4rem;
    font-weight: 600;
  }

  .identities {
    list-style: none;
    margin: 0;
    padding: 0;
  }

  .identities li {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    padding: 0.4rem 0;
    border-bottom: 1px solid var(--border);
  }

  .who {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .lock {
    display: block;
    font-size: 0.85rem;
    color: var(--text-muted);
  }

  .identity {
    display: flex;
    flex-direction: column;
    gap: 0.6rem;
    margin-top: 1rem;
    padding: 0.75rem;
    border: 1px solid var(--border);
    border-radius: 0.6rem;
  }

  .identity label {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
    font-size: 0.9rem;
    color: var(--text-muted);
  }

  .identity input {
    padding: 0.45rem 0.55rem;
    border: 1px solid var(--border);
    border-radius: 0.4rem;
    background: var(--surface);
    color: var(--text);
  }

  .identity label.check {
    flex-direction: row;
    align-items: center;
    gap: 0.5rem;
  }

  .identity label.check input {
    padding: 0;
  }

  .apps {
    width: 100%;
    border-collapse: collapse;
    font-size: 0.9rem;
  }

  .apps th {
    text-align: left;
    font-weight: 600;
    color: var(--text-muted);
  }

  .apps th,
  .apps td {
    padding: 0.4rem 0.4rem 0.4rem 0;
    border-bottom: 1px solid var(--border);
  }

  .app-name {
    overflow-wrap: anywhere;
  }

  .secret-box {
    margin-top: 0.75rem;
    padding: 0.75rem;
    border: 1px solid var(--border);
    border-radius: 0.6rem;
  }

  .secret {
    display: block;
    padding: 0.5rem;
    border-radius: 0.4rem;
    background: var(--bg);
    font-family: ui-monospace, monospace;
    overflow-wrap: anywhere;
    user-select: all;
  }

  .signature {
    display: flex;
    flex-direction: column;
    min-height: 10rem;
    font-size: 0.9rem;
  }

  .signature .label {
    color: var(--text-muted);
  }

  button {
    border: 1px solid var(--border);
    border-radius: 0.5rem;
    padding: 0.35rem 0.8rem;
    background: var(--surface);
    color: var(--text);
    cursor: pointer;
  }

  .icon {
    border: none;
    font-size: 1.2rem;
    color: var(--text-muted);
  }

  .add {
    margin-top: 0.6rem;
  }

  .buttons {
    display: flex;
    gap: 0.5rem;
  }

  .primary {
    border-color: var(--accent);
    background: var(--accent);
    color: var(--on-accent);
    font-weight: 600;
  }

  .error-banner {
    margin-top: 0.75rem;
  }
</style>
