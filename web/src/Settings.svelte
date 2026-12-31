<script lang="ts">
  import { tick, untrack } from 'svelte';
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
  import type { SettingsSection } from './route.svelte';
  import { strings } from './strings';
  import TriageSettings from './TriageSettings.svelte';

  interface Props {
    account: string;
    /** Whether preferences, identities and accountAPI are loaded. */
    status: 'loading' | 'ready' | 'failed';
    /** The section asked for; 'index' is the list of them. */
    section: SettingsSection | 'index';
    preferences: Preferences;
    identities: Identity[];
    accountAPI: boolean;
    onPreferences: (p: Preferences) => void;
    onIdentities: (list: Identity[]) => void;
    onSection: (section?: SettingsSection) => void;
    onClose: () => void;
  }
  const { account, status, section, preferences, identities, accountAPI, onPreferences, onIdentities, onSection, onClose }: Props = $props();

  // --- sections ---
  // One shows at a time. All stay mounted, so going to another drops nothing typed in this one.

  // undefined until the server has said whether it offers daily triage.
  let triageOffered = $state<boolean>();
  const available = $derived<{ id: SettingsSection; label: string }[]>([
    { id: 'general', label: strings.settings.general },
    { id: 'identities', label: strings.settings.identities },
    ...(accountAPI && triageOffered ? [{ id: 'triage' as const, label: strings.triage.heading }] : []),
    ...(passkeysSupported || accountAPI ? [{ id: 'sign-in' as const, label: strings.settings.signIn }] : []),
    ...(accountAPI ? [{ id: 'app-passwords' as const, label: strings.settings.appPasswords }] : []),
  ]);
  // A link can ask for daily triage before it is known to be offered.
  const waitingForTriage = $derived(section === 'triage' && accountAPI && triageOffered === undefined);
  const current = $derived<SettingsSection>(available.find((s) => s.id === section)?.id ?? 'general');

  let nav = $state<HTMLElement>();
  let content = $state<HTMLElement>();
  // On opening Settings and on every change of section, from the back button too. The control that
  // had the focus may be gone: at phone width the list and a section replace each other.
  $effect(() => {
    const target = section === 'index' ? nav : content;
    untrack(() => {
      waiting = null; // asked in the section just left
    });
    if (content) content.scrollTop = 0;
    target?.focus();
  });

  // Why the last change in a section failed, shown in that section: the answer can come late.
  let problem = $state<{ in: SettingsSection; text: string } | null>(null);

  async function choose(p: Preferences): Promise<void> {
    onPreferences(p);
    const result = await savePreferences(p);
    problem = result.ok ? null : { in: 'general', text: strings.settings.saveFailed };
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
      problem = { in: 'identities', text: strings.settings.identityFailed };
      return;
    }
    problem = null;
    const saved = result.value;
    onIdentities(identities.some((i) => i.id === saved.id) ? identities.map((i) => (i.id === saved.id ? saved : i)) : [...identities, saved]);
    editing = null;
  }

  async function remove(i: Identity): Promise<void> {
    const result = await deleteIdentity(i.id);
    if (!result.ok) {
      problem = { in: 'identities', text: strings.settings.identityFailed };
      return;
    }
    problem = null;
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
      else problem = { in: 'sign-in', text: strings.settings.saveFailed };
      return;
    }
    problem = null;
    passkeys = passkeys.filter((x) => x.id !== p.id);
    required = result.value.requirePasskey;
  }

  async function require(on: boolean): Promise<void> {
    required = on;
    const result = await setRequirePasskey(on);
    if (result.ok) {
      problem = null;
      return;
    }
    required = !on;
    if (result.error === 'confirm_needed') confirmFirst(() => require(on));
    else problem = { in: 'sign-in', text: strings.settings.saveFailed };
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
    <form class="fields inset" onsubmit={confirm} aria-label={text}>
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

{#snippet chevron()}
  <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
    <path d="M10 3.5 5.5 8l4.5 4.5" />
  </svg>
{/snippet}

<section class="settings" data-view={section === 'index' ? 'index' : 'section'} aria-label={strings.settings.heading}>
  <nav bind:this={nav} tabindex="-1" aria-label={strings.settings.heading}>
    <button type="button" class="back" onclick={onClose}>{@render chevron()}{strings.settings.back}</button>
    <h1>{strings.settings.heading}</h1>
    {#if status === 'ready'}
      <ul>
        {#each available as s (s.id)}
          <li><button type="button" aria-current={s.id === current ? 'page' : undefined} onclick={() => onSection(s.id)}>{s.label}</button></li>
        {/each}
      </ul>
    {:else}
      <p class="phone-only status">{status === 'loading' ? strings.settings.loading : strings.settings.loadFailed}</p>
    {/if}
  </nav>

  <div class="content" bind:this={content} tabindex="-1">
    <div class="column">
      <button type="button" class="back phone-only" onclick={() => onSection()}>{@render chevron()}{strings.settings.heading}</button>

      {#if status === 'failed'}
        <p class="error-banner" role="alert">{strings.settings.loadFailed}</p>
      {:else if status === 'loading' || waitingForTriage}
        <p class="status">{strings.settings.loading}</p>
      {/if}
      {#if problem?.in === current}<p class="error-banner" role="alert">{problem.text}</p>{/if}

      {#if status === 'ready'}
        <div hidden={current !== 'general' || waitingForTriage}>
          <h2>{strings.settings.general}</h2>
          <fieldset class="settings-card">
            <legend><h3>{strings.settings.appearance}</h3></legend>
            {#each appearances as a (a.value)}
              <label>
                <input type="radio" name="appearance" checked={preferences.appearance === a.value} onchange={() => choose({ ...preferences, appearance: a.value })} />
                {a.label}
              </label>
            {/each}
          </fieldset>

          <fieldset class="settings-card">
            <legend><h3>{strings.settings.newMessages}</h3></legend>
            {#each modes as m (m.value)}
              <label>
                <input type="radio" name="composer" checked={preferences.composer === m.value} onchange={() => choose({ ...preferences, composer: m.value })} />
                {m.label}
              </label>
            {/each}
          </fieldset>
        </div>

        <section aria-labelledby="identities-heading" hidden={current !== 'identities'}>
          <h2 id="identities-heading">{strings.settings.identities}</h2>
          <p class="note intro">{strings.settings.identitiesIntro}</p>
          <div class="settings-card">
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
            {#if editing}
              <form class="fields inset" onsubmit={save} aria-label={editing.id ? strings.settings.edit(editing.email) : strings.settings.addIdentity}>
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
            {:else}
              <button type="button" class="add" onclick={() => edit({ id: 0, name: '', email: '', signature: '' })}>{strings.settings.addIdentity}</button>
            {/if}
          </div>
        </section>

        {#if passkeysSupported || accountAPI}
          <div hidden={current !== 'sign-in'}>
            <h2>{strings.settings.signIn}</h2>
            {#if passkeysSupported}
              <section class="settings-card" aria-labelledby="passkeys-heading">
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
                <div class="more">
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
                </div>
              </section>
            {/if}

            {#if accountAPI}
              <section class="settings-card" aria-labelledby="password-heading">
                <h3 id="password-heading">{strings.settings.changePassword}</h3>
                <form class="fields" onsubmit={submitPassword}>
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
          </div>
        {/if}

        {#if accountAPI}
          <div hidden={current !== 'triage'}>
            <TriageSettings onOffered={(offered) => (triageOffered = offered)} confirmFirst={(then) => confirmFirst(then, 'triage')} {reloadIfSignedOut}>
              {#snippet confirmForm()}{#if waiting?.where === 'triage'}{@render askPassword()}{/if}{/snippet}
            </TriageSettings>
          </div>

          <section aria-labelledby="apps-heading" hidden={current !== 'app-passwords'}>
            <h2 id="apps-heading">{strings.settings.appPasswords}</h2>
            <p class="note intro">{strings.settings.appPasswordsIntro}</p>
            {#if appState !== 'loading'}
              <div class="settings-card">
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
                    <div class="secret-box inset">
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
                    <form class="fields inset" onsubmit={submitCreate} aria-label={strings.settings.createAppPassword}>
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
                  {:else if waiting?.where !== 'apps'}
                    <button type="button" class="add" onclick={startCreate}>{strings.settings.createAppPassword}</button>
                  {/if}
                {/if}
              </div>
            {/if}
          </section>
        {/if}
      {/if}
    </div>
  </div>
</section>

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
  }

  .note {
    margin: 0.25rem 0 0;
    padding: 0;
    font-size: 0.85rem;
    line-height: 1.45;
    color: var(--text-muted);
  }

  .intro {
    margin-bottom: 1rem;
  }

  .settings {
    flex: 1;
    min-height: 0;
    display: grid;
    grid-template-columns: clamp(10rem, 17vw, 14rem) minmax(0, 1fr);
    background: var(--bg);
  }

  [hidden] {
    display: none;
  }

  nav {
    padding: 0.75rem 0.5rem;
    border-right: 1px solid var(--border);
    background: var(--rail);
    overflow-y: auto;
  }

  nav:focus,
  .content:focus {
    outline: none;
  }

  nav ul {
    list-style: none;
    margin: 0;
    padding: 0;
  }

  nav li button,
  .back {
    border: none;
    background: transparent;
  }

  nav li button {
    width: 100%;
    padding: 0.5rem 0.75rem;
    text-align: left;
  }

  nav li button:hover,
  .back:hover {
    background: var(--hover);
  }

  .back {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    padding: 0.35rem 0.6rem 0.35rem 0.4rem;
    color: var(--accent);
  }

  .back svg {
    width: 1rem;
    height: 1rem;
    flex: none;
  }

  h1 {
    margin: 0.75rem 0.75rem 0.6rem;
    font-size: 1.25rem;
    font-weight: 650;
    letter-spacing: -0.02em;
  }

  .content {
    overflow-y: auto;
  }

  .column {
    max-width: 42rem;
    padding: 1.5rem 2rem 3rem;
  }

  .status {
    margin: 0;
    color: var(--text-muted);
  }

  .phone-only {
    display: none;
  }

  @media (min-width: 768px) {
    nav [aria-current] {
      background: var(--selected);
      color: var(--accent);
      font-weight: 600;
    }
  }

  /* Phone width: the list of sections, or one section. */
  @media (max-width: 767px) {
    .settings {
      grid-template-columns: minmax(0, 1fr);
    }

    [data-view='index'] > .content,
    [data-view='section'] > nav {
      display: none;
    }

    nav {
      border: none;
      background: var(--bg);
    }

    nav li {
      border-bottom: 1px solid var(--border);
    }

    nav li button {
      padding-block: 0.85rem;
      border-radius: 0;
    }

    .column {
      padding: 0.75rem 1rem 2rem;
    }

    .back.phone-only {
      display: inline-flex;
      margin: 0 0 0.5rem -0.4rem;
    }

    .status.phone-only {
      display: block;
      margin: 0.75rem;
    }
  }

  h2 {
    margin: 0 0 1rem;
    font-size: 1.25rem;
    font-weight: 650;
    letter-spacing: -0.02em;
  }

  fieldset {
    display: flex;
    flex-wrap: wrap;
    gap: 1rem;
  }

  legend {
    float: left; /* inside the card's border, not on it */
    width: 100%;
    padding: 0;
  }

  legend h3 {
    margin: 0;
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

  .fields {
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
  }

  /* What a button in the card opened, or a setting of its own under a list. */
  .inset,
  .more {
    margin-top: 1rem;
    padding-top: 1rem;
    border-top: 1px solid var(--border);
  }

  .fields label {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
    font-size: 0.9rem;
    color: var(--text-muted);
  }

  .fields input {
    padding: 0.45rem 0.55rem;
    border: 1px solid var(--border);
    border-radius: 0.4rem;
    background: var(--surface);
    color: var(--text);
  }

  .fields label.check {
    flex-direction: row;
    align-items: center;
    gap: 0.5rem;
  }

  .fields label.check input {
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

  .apps td:last-child {
    padding-right: 0;
    text-align: right;
  }

  .identities li:last-child,
  .apps tbody tr:last-child td {
    border-bottom: none;
  }

  .app-name {
    overflow-wrap: anywhere;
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
