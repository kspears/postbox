<script lang="ts">
  import {
    discardDraft,
    findDraft,
    partURL,
    saveDraft,
    send,
    sendStatus,
    signedInAs,
    type ComposerView,
    type Draft,
    type DraftAttachment,
    type ErrorCode,
    type Identity,
    type LocateDraft,
    type Person,
    type Preferences,
    type SavedDraft,
    type SendStatus,
  } from './api';
  import { untrack } from 'svelte';
  import { SvelteMap, SvelteSet } from 'svelte/reactivity';
  import { formatAddresses, parseAddresses } from './addresses';
  import RecipientInput from './RecipientInput.svelte';
  import type RichEditor from './RichEditor.svelte';
  import { htmlToText, plainSignature, richSignature, textToHtml } from './rich';
  import { fileSize, strings } from './strings';

  interface Props {
    view: ComposerView;
    // Whose message it is. Another tab may sign in to another account meanwhile.
    account: string;
    preferences: Preferences;
    // Why the last attempt to send this message failed.
    problem?: string;
    // inWindow: its undo window may still be open.
    onSent: (id: string, inWindow: boolean) => void;
    onClose: () => void;
    onError: (error: ErrorCode) => void;
    // Another composer takes this one's place, or it was closed. What is unsaved is still being
    // saved until finished.
    onLeave: (locate: LocateDraft, finished: Promise<void>) => void;
    // The draft was saved after that, without a recipient that is not an address.
    onLeftOut: (recipient: string) => void;
  }
  const { view, account: signedIn, preferences, problem: sendProblem, onSent, onClose, onError, onLeave, onLeftOut }: Props = $props();

  // Kept, as a request can still be open once the page has signed out and has no account.
  // svelte-ignore state_referenced_locally
  const account = signedIn;

  // The fields the person edits. Addresses are text until sent or saved.
  // svelte-ignore state_referenced_locally
  const start = view.draft;
  // svelte-ignore state_referenced_locally
  const identities = view.identities;
  let to = $state(formatAddresses(start.to));
  let cc = $state(formatAddresses(start.cc));
  let bcc = $state(formatAddresses(start.bcc));
  let subject = $state(start.subject);
  // Each file is one object for as long as the composer is open, changed in place, so a save
  // finds the files it carried again, and contents its images.
  let attachments = $state(start.attachments.map((a) => ({ ...a })));
  let showCopies = $state(start.cc.length + start.bcc.length > 0);
  let fromId = $state((identities.find((i) => i.email.toLowerCase() === start.from.email.toLowerCase()) ?? identities[0])?.id);
  const identity = (idNumber: number | undefined): Identity | undefined => identities.find((i) => i.id === idNumber);
  // Where the draft is now; each save replaces the previous copy.
  let uid = $state(start.uid);

  // A reopened draft keeps its mode and has its signature already; a new message, reply or
  // forward starts in the chosen mode with the sender's signature.
  const fresh = !start.uid;
  // svelte-ignore state_referenced_locally
  let mode = $state<'rich' | 'plain'>(fresh ? preferences.composer : start.html ? 'rich' : 'plain');
  const startMode = untrack(() => mode);
  const signature = identity(untrack(() => fromId))?.signature ?? '';
  let text = $state(fresh && startMode === 'plain' ? plainSignature(signature) + start.text : start.text);
  let richStart = $state(fresh ? withSignature(start.html ?? '', signature) : start.html || textToHtml(start.text));
  let editor = $state<ReturnType<typeof RichEditor>>();

  function withSignature(html: string, sig: string): string {
    const rest = html.startsWith('<p></p>') ? html.slice('<p></p>'.length) : html;
    return `<p></p>${richSignature(sig)}${rest}`;
  }

  // A message names its own parts' types; only the bitmap kinds the server renders are passed on.
  const bitmapTypes = ['image/png', 'image/gif', 'image/jpeg', 'image/jpg', 'image/webp', 'image/bmp'];
  const bitmapType = (type: string): string => (bitmapTypes.includes(type) ? type : 'application/octet-stream');

  // Where each inline image shows from, by Content-ID; images added here are local files.
  const images = new SvelteMap<string, string>();
  // What those images hold, by file, as two may share a Content-ID.
  const contents = new WeakMap<DraftAttachment, Blob>();
  // Images that did not load. The body shows them empty and nothing here could bring them back,
  // so they are listed with the files, and only taking them off that list removes them.
  const unloaded = new SvelteSet<DraftAttachment>();
  // The Content-IDs of those taken off: the body may still have the empty image, or undo bring
  // it back.
  const gone: string[] = [];
  // Images already in a reopened draft are fetched before the editor shows them.
  const imagesReady = Promise.all(
    untrack(() => attachments)
      .filter((a) => a.inline && a.contentId && a.folder && a.uid && a.part)
      .map(async (a) => {
        try {
          const response = await fetch(partURL(a.folder!, a.uid!, a.part!), { credentials: 'same-origin' });
          if (!response.ok) throw new Error(String(response.status));
          const content = new Blob([await response.blob()], { type: bitmapType(a.type) });
          contents.set(a, content);
          images.set(a.contentId!, URL.createObjectURL(content));
        } catch {
          unloaded.add(a);
          if (!images.has(a.contentId!)) images.set(a.contentId!, '');
        }
      }),
  );
  $effect(() => () => images.forEach((url) => URL.revokeObjectURL(url)));
  // The editor is loaded with the first composer, not with the page.
  const richReady = Promise.all([import('./RichEditor.svelte'), imagesReady]).then(([m]) => m.default);

  // Ties each label to its field; unique, as two composers could share the page.
  const id = `composer-${crypto.randomUUID()}`;

  let problem = $state('');
  // Why files the person just added were refused; kept until they add more.
  let refused = $state('');
  let saving = $state(false);
  let saved = $state(false);
  // While a message is being discarded or sent, or it is not known whether it was, it cannot be
  // changed: it may be on its way as it is.
  let busy = $state(false);
  let checking = $state(false);
  let dragging = $state(false);
  let picker = $state<HTMLInputElement>();

  /** A message, which later changes do not touch, and the files it carries: what
   * draft.attachments are copies of, in the same order. */
  interface Snapshot {
    draft: Draft;
    files: DraftAttachment[];
  }

  interface Body {
    html: string;
    // The Content-IDs of the images it shows, if that is known.
    shown: string[] | undefined;
  }

  /** The rich-text body as it is now. Until the editor has loaded, it is still what it started
   * as. */
  function body(): Body {
    return editor ? { html: editor.html(gone), shown: editor.shownImages() } : { html: richStart, shown: undefined };
  }

  // The body as it was when another composer took this one's place, and the editor went.
  let left: Body | undefined;

  /** The message as it is now. */
  function current(): Snapshot | null {
    const people: Person[][] = [];
    for (const field of [to, cc, bcc]) {
      const l = parseAddresses(field);
      // Once another composer has taken this one's place nobody can correct it: what there is
      // is saved without it.
      if (!l.ok) {
        if (!closed) {
          problem = strings.compose.badAddress(l.bad);
          return null;
        }
        leftOut = l.bad;
      }
      people.push(l.people);
    }
    problem = '';
    const [t = [], c = [], b = []] = people;
    const { html, shown } = mode === 'rich' ? (left ?? body()) : { html: '', shown: undefined };
    // Images taken out of the body are not sent; one that did not load goes as a file.
    const removed = (a: DraftAttachment) => !!(shown && a.inline && a.contentId && !shown.includes(a.contentId));
    const files = attachments.filter((a) => !removed(a) || unloaded.has(a));
    const from = identity(fromId);
    const draft: Draft = {
      ...start,
      account,
      uid,
      from: from ? { name: from.name, email: from.email } : start.from,
      to: t,
      cc: c,
      bcc: b,
      subject,
      text: mode === 'plain' ? text : '',
      html,
      attachments: files.map((a) => ({ ...a, inline: a.inline && !removed(a) })),
    };
    return { draft, files };
  }

  // The uids the draft has had. A list of Drafts may still show an earlier one.
  const had: number[] = start.uid ? [start.uid] : [];

  /** See LocateDraft. */
  export async function locate(n: number): Promise<number | null | undefined> {
    if (!busy) {
      let lost: ErrorCode | undefined;
      running = running.then(async () => void (lost = await settle()));
      await running;
      if (lost) return null;
    }
    if (!had.includes(n)) return undefined;
    if (!closed) return uid;
    return !busy && (await persist()) ? uid : null;
  }

  // Saves the draft a little after typing stops, and whenever asked. One save at a time; a change
  // made while one runs is saved after it.
  let timer: ReturnType<typeof setTimeout> | undefined;
  let dirty = false;
  let running: Promise<void> = Promise.resolve();
  let closed = false;
  let retries = 0;
  let leftOut = '';

  function changed(): void {
    dirty = true;
    saved = false;
    clearTimeout(timer);
    // While sending, a save would race the send's own; a failed send saves what changed.
    if (!busy) timer = setTimeout(() => void persist(), 2000);
  }

  /** Holds the images that a message with these files leaves out: taken out of the body, they are
   * only in the copy on the server it replaces, and undo or "Plain text" can bring them back.
   * Reports whether it could. */
  async function holdRemoved(files: DraftAttachment[]): Promise<boolean> {
    try {
      for (const a of attachments) {
        const content = contents.get(a);
        if (content && a.data === undefined && !files.includes(a)) a.data = await read(content);
      }
      return true;
    } catch {
      return false;
    }
  }

  // The save or send that failed last, until it is known whether it stored the draft: it may have
  // failed after that, or only its answer was lost.
  let unsettled: { draft: Draft; files: DraftAttachment[]; save: string } | undefined;

  /** The draft is in a new copy, and so are its files; the one they pointed into is gone. Any
   * added or removed meanwhile keep their place. */
  function moved(to: SavedDraft, files: DraftAttachment[]): void {
    uid = to.uid;
    had.push(to.uid);
    to.attachments.forEach(({ folder, uid, part, size }, i) => {
      const a = files[i];
      if (a) Object.assign(a, { folder, uid, part, size, data: undefined });
    });
  }

  /** Finds out where the draft is, if a save or send left that open. Returns why it could not. */
  async function settle(): Promise<ErrorCode | undefined> {
    const last = unsettled;
    if (!last) return undefined;
    const found = await findDraft(last.draft, last.save);
    if (!found.ok) return found.error;
    if (found.value.uid) moved(found.value, last.files);
    unsettled = undefined;
    return undefined;
  }

  /** Says why the draft was not saved. Once another composer has taken this one's place nobody
   * can save it by hand, so it is tried again until that works or cannot; but not while a send
   * or discard is under way, which does so itself if it fails. */
  function notSaved(error: ErrorCode): void {
    const again = closed && (error === 'internal' || error === 'unreachable');
    if (!again || retries === 0) onError(error);
    if (!closed || busy) return;
    if (again) timer = setTimeout(() => void persist(), Math.min(5000 * 2 ** retries++, 300_000));
    else done();
  }

  // Saves what changed, if anything, and reports whether the draft on the server is now current.
  function persist(): Promise<boolean> {
    clearTimeout(timer);
    const result = running.then(async () => {
      if (!dirty) {
        if (closed) done();
        return true;
      }
      const lost = await settle();
      if (lost) {
        notSaved(lost);
        return false;
      }
      const now = current();
      if (!now) return false;
      dirty = false;
      saving = true;
      const save = crypto.randomUUID();
      const held = await holdRemoved(now.files);
      const result = held ? await saveDraft(now.draft, save) : ({ ok: false, error: 'internal' } as const);
      saving = false;
      if (!result.ok) {
        dirty = true;
        if (held) unsettled = { ...now, save };
        notSaved(result.error);
        return false;
      }
      moved(result.value, now.files);
      saved = true;
      if (closed && !dirty) {
        done();
        if (leftOut) onLeftOut(leftOut);
      }
      return true;
    });
    running = result.then(() => undefined);
    return result;
  }

  // Leaving the page with unsaved changes asks first; closing the composer some other way (a new
  // one opening in its place) saves them.
  function warn(event: BeforeUnloadEvent): void {
    if (dirty || closed) event.preventDefault();
  }
  let finish = (): void => {};
  const finished = new Promise<void>((resolve) => (finish = resolve));
  /** Nothing is left to save, or nothing more can be done about it. */
  function done(): void {
    removeEventListener('beforeunload', warn);
    finish();
  }
  // Before the editor's own effects, so that the body can still be read when they end.
  $effect.pre(() => {
    addEventListener('beforeunload', warn);
    return () => {
      left = untrack(body);
      closed = true;
      clearTimeout(timer);
      // Being sent or discarded, it is done after that.
      if (!busy) void persist();
      onLeave(locate, finished);
    };
  });

  // Closes once the draft is safe in Drafts; otherwise the composer stays open, saying why.
  async function close(): Promise<void> {
    if (await persist()) {
      onClose();
      return;
    }
    if (!problem) problem = strings.compose.unsaved;
  }

  async function discard(): Promise<void> {
    clearTimeout(timer);
    dirty = false;
    busy = true;
    await running;
    // A save that failed meanwhile is not to be tried again, but the copy it stored is to go.
    const lost = await settle();
    if (lost) {
      busy = false;
      changed();
      onError(lost);
      return;
    }
    dirty = false;
    if (uid) await discardDraft(uid, account);
    done();
    onClose();
  }

  /** What has become of the message sent under save, if the request that failed queued it. Asks
   * until Postbox answers. */
  async function queued(save: string): Promise<SendStatus | null> {
    for (;;) {
      const status = await sendStatus(save);
      if (status.ok) return status.value;
      // Signed out, the person has to start from Drafts.
      if (['signed_out', 'password_changed'].includes(status.error)) return null;
      // Unless the browser is signed in to another account by now, which knows nothing of it.
      if (status.error === 'not_found' && (await signedInAs(account))) return null;
      checking = true;
      await new Promise((resolve) => setTimeout(resolve, 2000));
    }
  }

  async function submit(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    clearTimeout(timer);
    const checked = current();
    if (!checked || checked.draft.to.length + checked.draft.cc.length + checked.draft.bcc.length === 0) {
      if (checked) problem = strings.compose.noRecipients;
      return;
    }
    busy = true;
    // A save in flight changes where the draft is, and one that failed may have; send from there.
    await running;
    const lost = await settle();
    // Only where it is has changed since it was checked: nothing can be edited meanwhile.
    const now = lost ? null : current();
    if (!now) {
      busy = false;
      if (lost) onError(lost);
      changed();
      return;
    }
    dirty = false;
    const save = crypto.randomUUID();
    const result = await send(now.draft, save);
    let id: string = save;
    let inWindow = true;
    if (result.ok) {
      id = result.value.id;
    } else {
      dirty = true;
      // It may have replaced the draft and failed after that.
      await holdRemoved(now.files);
      unsettled = { ...now, save };
      const status = await queued(save);
      checking = false;
      if (!status) {
        busy = false;
        changed();
        onError(result.error);
        return;
      }
      inWindow = status.state === 'waiting';
    }
    dirty = false;
    done();
    onSent(id, inWindow);
  }

  // Changing From swaps the signature for the new identity's.
  function fromChanged(previous: number | undefined): void {
    const before = identity(previous)?.signature ?? '';
    const after = identity(fromId)?.signature ?? '';
    if (mode === 'rich') {
      editor?.setSignature(after);
    } else {
      const old = plainSignature(before);
      if (old && text.includes(old)) text = text.replace(old, plainSignature(after));
      else text = withPlainSignature(text, plainSignature(after));
    }
    changed();
  }

  // Adds a signature below the person's own words: above a quoted original, else at the end.
  function withPlainSignature(body: string, sig: string): string {
    if (!sig) return body;
    const lines = body.split('\n');
    const quote = lines.findIndex((l) => l.startsWith('>'));
    if (quote < 0) return `${body.trimEnd()}\n${sig}`;
    // The line before a quote says who wrote it.
    const at = Math.max(0, quote - 1);
    return [lines.slice(0, at).join('\n').trimEnd(), sig, '', ...lines.slice(at)].join('\n');
  }

  // A file the body does not show once it has loaded is listed: it was not taken out by the person.
  function listHidden(shown: string[]): void {
    for (const a of attachments) if (a.inline && !(a.contentId && shown.includes(a.contentId))) a.inline = false;
  }

  function switchMode(): void {
    if (mode === 'rich') {
      // Until the editor has loaded, the body is still what it started as.
      text = htmlToText(editor ? editor.html() : richStart);
      // Plain text cannot show images; they stay with the message as attachments.
      for (const a of attachments) if (a.inline) a.inline = false;
      mode = 'plain';
    } else {
      richStart = textToHtml(text);
      mode = 'rich';
    }
    changed();
  }

  // --- files ---

  function removeFile(file: DraftAttachment): void {
    attachments = attachments.filter((a) => a !== file);
    if (unloaded.has(file) && !attachments.some((a) => a.contentId === file.contentId)) gone.push(file.contentId!);
    changed();
  }

  // About how large the message will be once sent: attachments grow by a third in base64.
  function encodedSize(): number {
    const files = attachments.reduce((sum, a) => sum + a.size, 0);
    return Math.ceil((files * 4) / 3) + text.length + (editor?.html().length ?? 0);
  }

  function read(file: Blob): Promise<string> {
    return new Promise((resolve, reject) => {
      const r = new FileReader();
      r.onload = () => resolve(String(r.result).replace(/^data:[^,]*,/, ''));
      r.onerror = () => reject(r.error ?? new Error('read failed'));
      r.readAsDataURL(file);
    });
  }

  /** Attaches files, refusing any that would take the message past the server's limit. Inline
   * ones are images for the body; the answer says where each accepted one shows from. */
  async function attach(files: File[], inline = false): Promise<{ contentId: string; url: string }[]> {
    const placed: { contentId: string; url: string }[] = [];
    if (busy) return placed;
    refused = '';
    for (const file of files) {
      if (view.sizeLimit > 0 && encodedSize() + Math.ceil((file.size * 4) / 3) > view.sizeLimit) {
        refused = strings.compose.tooLarge(fileSize(view.sizeLimit));
        continue;
      }
      let content: Blob;
      let data: string;
      try {
        // An image may be needed again after the file itself has changed or gone.
        content = inline ? new Blob([await file.arrayBuffer()]) : file;
        data = await read(content);
      } catch {
        continue;
      }
      const a: DraftAttachment = { name: file.name || 'image', type: file.type || 'application/octet-stream', size: file.size };
      if (inline) {
        a.inline = true;
        a.contentId = `${crypto.randomUUID()}@postbox`;
        const url = URL.createObjectURL(file);
        images.set(a.contentId, url);
        placed.push({ contentId: a.contentId, url });
      }
      attachments = [...attachments, a];
      const added = attachments[attachments.length - 1]!;
      // Set on the state, not on a, which would keep it after the save has cleared it.
      added.data = data;
      if (inline) contents.set(added, content);
      changed();
    }
    return placed;
  }

  function dropped(event: DragEvent): void {
    dragging = false;
    // The editor takes drops into the body itself.
    if (event.defaultPrevented) return;
    const files = Array.from(event.dataTransfer?.files ?? []);
    if (files.length === 0) return;
    event.preventDefault();
    void attach(files);
  }

  function dragover(event: DragEvent): void {
    if (!event.dataTransfer?.types.includes('Files')) return;
    event.preventDefault();
    dragging = true;
  }

  // Images in the body show there; the list holds the rest.
  const shown = $derived(attachments.filter((a) => !(mode === 'rich' && a.inline) || unloaded.has(a)));
</script>

<section
  class={['composer', { dragging }]}
  aria-label={subject || strings.compose.newMessage}
  ondragover={dragover}
  ondragleave={(event) => {
    if (event.currentTarget === event.target) dragging = false;
  }}
  ondrop={dropped}
>
  <header>
    <h2>{subject || strings.compose.newMessage}</h2>
    <span class="state" aria-live="polite">{saving ? strings.compose.saving : saved ? strings.compose.saved : ''}</span>
    <button type="button" class="icon" aria-label={strings.compose.close} disabled={busy} onclick={close}>×</button>
  </header>

  <form onsubmit={submit} oninput={changed}>
    {#if sendProblem}
      <p class="error-banner" role="alert">{sendProblem}</p>
    {/if}
    <div class="field">
      <label class="label" for="{id}-from">{strings.compose.from}</label>
      {#if identities.length > 1}
        <select
          id="{id}-from"
          value={fromId}
          disabled={busy}
          onchange={(event) => {
            const previous = fromId;
            fromId = Number(event.currentTarget.value);
            fromChanged(previous);
          }}
        >
          {#each identities as i (i.id)}
            <option value={i.id}>{i.name ? `${i.name} <${i.email}>` : i.email}</option>
          {/each}
        </select>
      {:else}
        <output id="{id}-from" class="from">{identities[0]?.email}</output>
      {/if}
    </div>
    <div class="field">
      <label class="label" for="{id}-to">{strings.compose.to}</label>
      <RecipientInput id="{id}-to" bind:value={to} readonly={busy} />
      {#if !showCopies}
        <button type="button" class="link" onclick={() => (showCopies = true)}>{strings.compose.showCcBcc}</button>
      {/if}
    </div>
    {#if showCopies}
      <div class="field">
        <label class="label" for="{id}-cc">{strings.compose.cc}</label>
        <RecipientInput id="{id}-cc" bind:value={cc} readonly={busy} />
      </div>
      <div class="field">
        <label class="label" for="{id}-bcc">{strings.compose.bcc}</label>
        <RecipientInput id="{id}-bcc" bind:value={bcc} readonly={busy} />
      </div>
    {/if}
    <div class="field">
      <label class="label" for="{id}-subject">{strings.compose.subject}</label>
      <input id="{id}-subject" bind:value={subject} readonly={busy} />
    </div>
    {#if mode === 'rich'}
      {#await richReady then Editor}
        {#key richStart}
          <Editor
            bind:this={editor}
            content={richStart}
            label={strings.compose.body}
            readonly={busy}
            {images}
            onReady={listHidden}
            onChange={changed}
            onImages={(files) => attach(files, true)}
            onFiles={(files) => void attach(files)}
          />
        {/key}
      {/await}
    {:else}
      <textarea aria-label={strings.compose.body} bind:value={text} readonly={busy}></textarea>
    {/if}

    {#if shown.length > 0}
      <ul class="attachments" aria-label={strings.reading.attachments}>
        {#each shown as a (a)}
          <li>
            <span>{a.name}</span>
            <span class="size">{fileSize(a.size)}</span>
            <button
              type="button"
              class="icon"
              aria-label={strings.compose.removeAttachment(a.name)}
              disabled={busy}
              onclick={() => removeFile(a)}>×</button
            >
          </li>
        {/each}
      </ul>
    {/if}

    {#if checking}<p class="error-banner" role="status">{strings.compose.checking}</p>{/if}
    {#if problem}<p class="error-banner" role="alert">{problem}</p>{/if}
    {#if refused}<p class="error-banner" role="alert">{refused}</p>{/if}

    <div class="buttons">
      <button type="submit" class="send" disabled={busy}>{strings.compose.send}</button>
      <button type="button" disabled={busy} onclick={() => picker?.click()}>{strings.compose.attach}</button>
      <input
        bind:this={picker}
        type="file"
        multiple
        hidden
        onchange={(event) => {
          const files = Array.from(event.currentTarget.files ?? []);
          event.currentTarget.value = '';
          void attach(files);
        }}
      />
      <button type="button" class="mode" disabled={busy} onclick={switchMode}>{mode === 'rich' ? strings.compose.toPlain : strings.compose.toRich}</button>
      <button type="button" disabled={busy} onclick={discard}>{strings.compose.discard}</button>
    </div>
  </form>
</section>

<style>
  .composer {
    position: fixed;
    right: 1.25rem;
    bottom: 0;
    z-index: 15;
    width: min(38rem, calc(100vw - 2.5rem));
    height: min(36rem, calc(100dvh - 4rem));
    display: grid;
    grid-template-rows: auto 1fr;
    border-radius: 0.9rem 0.9rem 0 0;
    background: var(--surface);
    box-shadow: var(--shadow), 0 0 0 1px var(--border);
  }

  @media (max-width: 767px) {
    .composer {
      inset: 0;
      width: auto;
      height: auto;
      border-radius: 0;
    }
  }

  header {
    display: flex;
    align-items: center;
    gap: 0.75rem;
    padding: 0.6rem 0.75rem 0.6rem 1rem;
    border-bottom: 1px solid var(--border);
  }

  h2 {
    flex: 1;
    margin: 0;
    font-size: 1rem;
    font-weight: 650;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .state {
    font-size: 0.8rem;
    color: var(--text-muted);
  }

  form {
    min-height: 0;
    display: flex;
    flex-direction: column;
    padding: 0 1rem 0.75rem;
  }

  .field {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    border-bottom: 1px solid var(--border);
  }

  .label {
    width: 3.75rem;
    flex: none;
    font-size: 0.9rem;
    color: var(--text-muted);
  }

  .from {
    padding: 0.55rem 0;
  }

  .field input {
    flex: 1;
    min-width: 0;
    border: none;
    background: transparent;
    color: var(--text);
    padding: 0.55rem 0;
  }

  .field input:focus-visible,
  textarea:focus-visible {
    outline: none;
  }

  textarea {
    flex: 1;
    min-height: 8rem;
    margin-top: 0.5rem;
    border: none;
    resize: none;
    background: transparent;
    color: var(--text);
    font: inherit;
    line-height: 1.5;
  }

  .attachments {
    list-style: none;
    display: flex;
    flex-wrap: wrap;
    gap: 0.4rem;
    margin: 0.5rem 0 0;
    padding: 0;
  }

  .attachments li {
    display: flex;
    align-items: center;
    gap: 0.4rem;
    padding: 0.2rem 0.3rem 0.2rem 0.65rem;
    border: 1px solid var(--border);
    border-radius: 0.5rem;
    font-size: 0.9rem;
  }

  .size {
    color: var(--text-muted);
    font-size: 0.8rem;
  }

  .error-banner {
    margin: 0.5rem 0 0;
  }

  .buttons {
    display: flex;
    gap: 0.5rem;
    margin-top: 0.75rem;
  }

  .buttons .mode {
    margin-left: auto;
  }

  .composer.dragging {
    box-shadow: var(--shadow), 0 0 0 2px var(--accent);
  }

  select {
    flex: 1;
    min-width: 0;
    border: none;
    background: transparent;
    color: var(--text);
    padding: 0.55rem 0;
    font: inherit;
  }

  .buttons button {
    border: 1px solid var(--border);
    border-radius: 0.5rem;
    padding: 0.5rem 1rem;
    background: var(--surface);
    color: var(--text);
    cursor: pointer;
  }

  .buttons .send {
    border-color: var(--accent);
    background: var(--accent);
    color: var(--on-accent);
    font-weight: 600;
  }

  .icon,
  .link {
    border: none;
    background: transparent;
    color: var(--text-muted);
    cursor: pointer;
  }

  .icon {
    font-size: 1.2rem;
    line-height: 1;
    padding: 0.2rem 0.4rem;
  }

  .link {
    color: var(--accent);
    font-size: 0.85rem;
    white-space: nowrap;
  }

  .composer :global(button:disabled) {
    opacity: 0.6;
    cursor: default;
  }
</style>
