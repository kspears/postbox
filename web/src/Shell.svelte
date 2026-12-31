<script lang="ts">
  import {
    composer as fetchComposer,
    dismissNotice,
    notices as fetchNotices,
    sendStatus,
    undoSend,
    type ComposeMode,
    type ComposerView,
    type SendStatus,
    conversations as fetchConversations,
    createFolder,
    deleteFolder,
    expunge,
    folders as fetchFolders,
    move,
    renameFolder,
    saveFolderOrder,
    setFlag,
    signOut,
    type Account,
    type Conversation,
    type Destination,
    type ErrorCode,
    type Folder,
    type Identity,
    type LocateDraft,
    type Message,
    type Preferences,
    settings as fetchSettings,
    search as fetchSearch,
    type Found,
  } from './api';
  import { untrack } from 'svelte';
  import { SvelteMap, SvelteSet } from 'svelte/reactivity';
  import ActionBar, { type Action } from './ActionBar.svelte';
  import Brand from './Brand.svelte';
  import Composer from './Composer.svelte';
  import ConversationList from './ConversationList.svelte';
  import ConversationView from './ConversationView.svelte';
  import Dialog from './Dialog.svelte';
  import FolderList from './FolderList.svelte';
  import SearchResults from './SearchResults.svelte';
  import { applyAppearance } from './appearance';
  import Settings from './Settings.svelte';
  import UndoNotice, { type Notice } from './UndoNotice.svelte';
  import { closeConversation, closeSettings, followRename, openFolder, openMessage, openSettings, route } from './route.svelte';
  import { strings } from './strings';

  interface Props {
    account: Account;
    onSignedOut: (reason?: 'password_changed') => void;
  }
  const { account, onSignedOut }: Props = $props();

  let menuOpen = $state(false);
  let signingOut = $state<{ everywhere: boolean } | null>(null);
  let leaving = $state(false);
  let signOutFailed = $state(false);
  // Why the folder list and the conversation list last failed to load, each cleared by its own
  // next success, so one succeeding does not hide the other still failing.
  type Failure = 'unreachable' | 'internal' | null;
  let foldersFailure = $state<Failure>(null);
  let listFailure = $state<Failure>(null);
  // Set by the event stream while Postbox cannot reach the mail server.
  let pushDown = $state(false);
  const failure = $derived<Failure>(pushDown ? 'unreachable' : (foldersFailure ?? listFailure));
  // At phone width only one pane shows; this one is for the folder list.
  let showFolders = $state(false);
  const view = $derived(route.conversation ? 'reading' : showFolders ? 'folders' : 'list');
  let folderMissing = $state(false);

  let folderList = $state<Folder[]>([]);
  let rows = $state<Conversation[]>([]);
  let next = $state<number | undefined>(undefined);
  let loading = $state(false);
  // False until the open folder's first page has arrived, so a failed load never reads as empty.
  let listLoaded = $state(false);
  // Bumped whenever the open folder changes, so answers for the old one are dropped.
  let generation = 0;
  // A refresh asked for while a page was loading: that page may predate the news, so it runs
  // once the page is in.
  let refreshPending = false;

  // --- settings ---
  let preferences = $state<Preferences>({ appearance: 'system', composer: 'rich' });
  let identities = $state<Identity[]>([]);
  let accountAPI = $state(false);
  // Settings waits for this: a choice made over the defaults would save them all.
  let settingsState = $state<'loading' | 'ready' | 'failed'>('loading');

  $effect(() => {
    fetchSettings().then((result) => {
      if (!result.ok) {
        settingsState = 'failed';
        return;
      }
      setPreferences(result.value.preferences);
      identities = result.value.identities;
      accountAPI = result.value.accountAPI;
      settingsState = 'ready';
    });
  });

  // Applied only as loaded or chosen: the default would undo the appearance restored at start.
  function setPreferences(p: Preferences): void {
    preferences = p;
    applyAppearance(p.appearance);
  }

  // --- writing ---
  // problem: why the last attempt to send this message failed.
  let composing = $state<{ view: ComposerView; problem?: string } | null>(null);
  let composer = $state<ReturnType<typeof Composer>>();
  // Outcomes of earlier sends the person has not been told, from before this page loaded.
  let pageNotices = $state<SendStatus[]>([]);

  async function compose(mode: ComposeMode, folder?: string, uid?: number, problem?: string): Promise<void> {
    const result = await fetchComposer(mode, folder, uid);
    if (!result.ok) {
      if (result.error === 'sending') notice = { text: strings.compose.inWindow };
      else if (result.error === 'parts_unclear') notice = { text: mode === 'draft' ? strings.compose.draftUnclear : strings.compose.forwardUnclear };
      else failed(result.error);
      return;
    }
    composing = { view: result.value, problem };
  }

  // Composers that are gone and still saving their draft.
  let unfinished: LocateDraft[] = [];
  let gone = false;
  $effect(() => () => void (gone = true));

  async function composerLeft(locate: LocateDraft, finished: Promise<void>): Promise<void> {
    unfinished = [...unfinished, locate];
    await finished;
    unfinished = unfinished.filter((l) => l !== locate);
    if (!gone && currentFolder?.role === 'drafts') refreshList();
  }

  // Opens the draft that the list shows as uid. A composer may have moved it since, or be about
  // to: the copy to open is the one that leaves, and its own composer stays if it is open.
  async function openDraft(folder: string, uid: number): Promise<void> {
    for (const locate of unfinished) {
      const now = await locate(uid);
      if (now === null) return failed('internal');
      if (now) uid = now;
    }
    const open = await composer?.locate(uid);
    if (open === null) failed('internal');
    else if (open === undefined) await compose('draft', folder, uid);
  }

  // view is the composer's that is done. Another may have taken its place since.
  function takeDown(view: ComposerView): void {
    if (composing?.view === view) composing = null;
  }

  function composerClosed(view: ComposerView): void {
    takeDown(view);
    if (currentFolder?.role === 'drafts') refreshList();
    loadFolders(true);
  }

  // After "Send": "Sending…" with Undo for the window, then what became of it. A failure reopens
  // the composer saying why. The window runs on the server and does not pause, so the Undo goes
  // when it ends even while the pointer rests on the notice. Without inWindow it has ended.
  function sent(view: ComposerView, id: string, inWindow: boolean): void {
    takeDown(view);
    const sending: Notice = {
      text: strings.compose.sending,
      undo: !inWindow ? undefined : async () => {
        const back = await undoSend(id);
        if (back.ok) {
          undone = true;
          if (notice === mine) notice = null;
          void compose('draft', back.value.folder, back.value.uid);
        } else show(back.error === 'too_late' ? { text: strings.compose.sending } : { text: strings.actions.failed });
      },
    };
    // This send's latest notice, as the state holds it (a proxy, not the object assigned); a
    // newer one for something else is left alone.
    let mine: Notice | null = null;
    let undone = false;
    const show = (n: Notice): void => {
      if (undone || (notice !== mine && notice !== null)) return;
      notice = n;
      mine = notice;
    };
    notice = sending;
    mine = notice;
    if (inWindow) setTimeout(() => show({ text: strings.compose.sending }), 9_000);
    void watchSend(id, show, inWindow ? 10_000 : 0);
  }

  // Nothing changes before the ten-second undo window ends, so the first look waits it out.
  async function watchSend(id: string, show: (n: Notice) => void, wait: number): Promise<void> {
    for (let tries = 0; tries < 600; tries++) {
      await new Promise((resolve) => setTimeout(resolve, tries === 0 ? wait : 1000));
      const status = await sendStatus(id);
      if (!status.ok) return; // undone, or told elsewhere
      const s = status.value;
      if (s.state === 'waiting' || s.state === 'submitting') continue;
      if (s.state === 'failed') void compose('draft', s.draftsFolder, s.draftUid, failureText(s, strings.compose.rejected));
      else show({ text: noticeText(s) });
      void dismissNotice(id);
      loadFolders(true);
      if (currentFolder?.role === 'sent' || currentFolder?.role === 'drafts') refreshList();
      return;
    }
  }

  // Why a send failed: the server's words after prefix when it refused the message, else ours.
  function failureText(n: SendStatus, prefix: string): string {
    if (n.reason === 'rejected') return `${prefix} ${n.error ?? ''}`;
    return n.reason ? strings.compose.failure[n.reason] : strings.actions.failed;
  }

  function noticeText(n: SendStatus): string {
    switch (n.state) {
      case 'failed':
        return n.reason === 'rejected' ? failureText(n, strings.compose.failedLater) : `${strings.compose.failedLater} ${failureText(n, '')}`;
      case 'unsent':
        return strings.compose.unsent;
      case 'unknown':
        return strings.compose.maybeSent;
      case 'sent':
        return strings.compose.sent;
      default:
        return strings.compose.sentNoCopy;
    }
  }

  $effect(() => {
    fetchNotices().then((result) => {
      if (result.ok) pageNotices = result.value;
    });
  });

  // Read and flag changes made here, kept until a list refresh that began after the server had
  // them, so an older answer cannot undo them on screen.
  const pendingFlags = new SvelteMap<number, { patch: Partial<Conversation>; done?: number }>();
  // The open conversation's messages, as its view loaded them, with which conversation they are.
  let openLoaded = $state<{ folder: string; id: number; messages: Message[] } | null>(null);
  // Conversations moved away by an action here. They stay hidden even if a refresh that started
  // before the move brings them back.
  const hidden = new SvelteSet<number>();
  const shownRows = $derived(rows.filter((r) => !hidden.has(r.id)));
  // Ticked conversations, for actions and drags.
  let checked = $state<number[]>([]);
  let notice = $state<Notice | null>(null);
  // An action waiting on the person: a folder to move to, or a confirmation.
  let asking = $state<
    | { kind: 'moveTo'; ids: number[] }
    | { kind: 'expunge'; ids: number[]; uids: number[] }
    | { kind: 'deleteFolder'; folder: Folder; text: string }
    | { kind: 'moveFolder'; folder: Folder }
    | null
  >(null);

  // The open conversation's row: when a refresh changes it (a reply arrived, a message
  // went), the conversation is fetched again.
  const openRow = $derived(rows.find((r) => r.id === route.conversation));
  const openRowState = $derived(openRow ? `${openRow.date} ${openRow.count}` : '');
  // What actions on the open conversation act on: its messages in this folder.
  const openConversationRow = $derived.by((): Conversation | undefined => {
    const id = route.conversation;
    // Only messages loaded for this very conversation count: acting on another's would move the
    // wrong mail.
    if (!id || openLoaded?.id !== id || openLoaded.folder !== route.folder) return openRow;
    const mine = openLoaded.messages.filter((m) => m.folder === route.folder);
    if (mine.length === 0) return openRow;
    const latest = mine.at(-1)!;
    return {
      id,
      uids: mine.map((m) => m.uid),
      subject: mine[0]!.subject,
      participants: mine.flatMap((m) => m.from),
      snippet: openRow?.snippet ?? '',
      date: latest.date,
      count: mine.length,
      unread: mine.some((m) => m.unread),
      flagged: mine.some((m) => m.flagged),
      attachments: mine.some((m) => m.attachments.length > 0),
    };
  });
  const currentFolder = $derived(folderList.find((f) => f.name === route.folder));

  // Deals with a failed load and returns what to show for it, if anything.
  function handle(error: ErrorCode): Failure {
    if (error === 'password_changed') onSignedOut('password_changed');
    else if (error === 'signed_out') onSignedOut();
    else if (error === 'no_folder') folderMissing = true;
    else return error === 'unreachable' ? 'unreachable' : 'internal';
    return null;
  }

  // One folder refresh at a time, and none within ten seconds of the last, however often the
  // tab gains focus: each one takes one of the account's two mail-server connections.
  let foldersInFlight = false;
  let foldersAt = 0;

  // A forced refresh asked for while one is in flight runs once that one ends, and every caller
  // asking meanwhile waits for that same one: an answer that left before a change must not
  // stand for the state after it.
  let foldersRunning: Promise<void> = Promise.resolve();
  let foldersNext: Promise<void> | null = null;

  function loadFolders(force = false): Promise<void> {
    if (foldersInFlight) {
      if (!force) return foldersRunning;
      foldersNext ??= foldersRunning.then(() => {
        foldersNext = null;
        return loadFolders(true);
      });
      return foldersNext;
    }
    if (!force && Date.now() - foldersAt < 10_000) return Promise.resolve();
    foldersInFlight = true;
    foldersRunning = (async () => {
      const result = await fetchFolders();
      foldersInFlight = false;
      foldersAt = Date.now();
      foldersFailure = result.ok ? null : handle(result.error);
      if (result.ok) folderList = result.value;
    })();
    return foldersRunning;
  }

  async function loadPage(first: boolean): Promise<void> {
    if (loading || (!first && next === undefined)) return;
    const mine = generation;
    loading = true;
    const result = await fetchConversations(route.folder, first ? undefined : next, rows.length);
    if (mine !== generation) return;
    loading = false;
    listFailure = result.ok ? null : handle(result.error);
    if (!result.ok) return;
    listLoaded = true;
    const seen = new Set(rows.map((r) => r.id));
    const page = result.value.conversations;
    rows = first ? page : [...rows, ...page.filter((c) => !seen.has(c.id))];
    next = result.value.next;
    if (refreshPending) {
      refreshPending = false;
      refreshList();
    }
  }

  // The list's first page again, merged with what is shown: rows that are on the new first
  // page take its version, rows below it stay, and rows that were above its end but are no
  // longer on it (moved, deleted) go.
  async function refreshList(): Promise<void> {
    if (loading || !listLoaded) {
      refreshPending = true;
      return;
    }
    const mine = generation;
    const started = Date.now();
    const result = await fetchConversations(route.folder);
    if (!result.ok) {
      // A background refresh keeps quiet about a failed load, but not about a sign-out: the
      // session ends with this answer, and the next request could only say "signed out".
      if (result.error === 'password_changed' || result.error === 'signed_out') handle(result.error);
      return;
    }
    if (mine !== generation) return;
    const page = result.value.conversations;
    const last = page.at(-1);
    if (result.value.next === undefined || !last) {
      rows = page;
      next = undefined;
    } else {
      const ids = new Set(page.map((c) => c.id));
      rows = [...page, ...rows.filter((r) => !ids.has(r.id) && r.date < last.date)];
      next ??= result.value.next;
    }
    // A flag or read change made here outlives a refresh that set off before the server had it.
    for (const [id, change] of pendingFlags) {
      if (change.done && change.done < started) {
        pendingFlags.delete(id);
        continue;
      }
      const row = rows.find((r) => r.id === id);
      if (row) Object.assign(row, change.patch);
    }
  }

  function markedRead(id: number): void {
    const row = rows.find((r) => r.id === id);
    if (row) row.unread = false;
    if (openLoaded?.id === id) patchFound(openLoaded.messages.map((m) => m.uid), { unread: false });
    loadFolders(true);
  }

  // A new folder: start its list from the top. Only the folder is a dependency; the list state
  // this resets must not re-run it.
  $effect(() => {
    void route.folder;
    untrack(() => {
      generation++;
      rows = [];
      next = undefined;
      loading = false;
      listLoaded = false;
      refreshPending = false;
      listFailure = null;
      folderMissing = false;
      hidden.clear();
      checked = [];
      loadPage(true);
    });
  });

  // Folder counts and the open list: now, every minute, and whenever the tab comes back into
  // view. The event stream covers the Inbox at once; this catches every other folder.
  $effect(() => {
    loadFolders(true);
    const timer = setInterval(() => {
      loadFolders(true);
      refreshList();
    }, 60_000);
    const onFocus = () => loadFolders();
    addEventListener('focus', onFocus);
    return () => {
      clearInterval(timer);
      removeEventListener('focus', onFocus);
    };
  });

  // News from the mail server, as it happens.
  $effect(() => {
    const events = new EventSource('/api/events');
    events.addEventListener('inbox', () => {
      loadFolders(true);
      if (route.folder === 'INBOX') refreshList();
    });
    events.addEventListener('signed_out', () => onSignedOut());
    events.addEventListener('unreachable', () => (pushDown = true));
    events.addEventListener('reachable', () => {
      pushDown = false;
      loadFolders(true);
      refreshList();
    });
    events.addEventListener('password_changed', () => onSignedOut('password_changed'));
    // A stream refused outright (signed out elsewhere) is not retried by the browser; asking for
    // the folders finds out why and acts on it.
    events.addEventListener('error', () => {
      if (events.readyState === EventSource.CLOSED) loadFolders(true);
    });
    return () => events.close();
  });

  // While loads fail, try again every five seconds: the folders, and the list from where it
  // stopped.
  $effect(() => {
    if (!failure) return;
    const timer = setInterval(() => {
      if (foldersFailure) loadFolders(true);
      if (listFailure) loadPage(!listLoaded);
    }, 5_000);
    return () => clearInterval(timer);
  });

  // --- search ---
  // A search shows in place of the folder's list until it is closed. Its scope is set by the
  // folder it was started from.
  let searchText = $state('');
  let searchBox = $state<HTMLInputElement>();
  let searching = $state<{
    query: string;
    from: string;
    results: Found[];
    next?: number;
    loading: boolean;
    failed: boolean;
  } | null>(null);
  // The search request in flight; a newer one, or closing the search, stops it on the server too.
  let searchRequest: AbortController | undefined;

  async function runSearch(query: string, from: string, more = false): Promise<void> {
    if (!query) return closeSearch();
    searchRequest?.abort();
    const request = (searchRequest = new AbortController());
    const offset = more ? (searching?.next ?? 0) : 0;
    if (more && searching) Object.assign(searching, { next: undefined, loading: true, failed: false });
    else {
      // Ticks in the hidden list must not be what e and # act on.
      checked = [];
      searching = { query, from, results: [], next: undefined, loading: true, failed: false };
    }
    const result = await fetchSearch(query, from, offset, request.signal);
    if (request !== searchRequest || !searching) return;
    searching.loading = false;
    if (!result.ok) {
      searching.failed = true;
      if (handle(result.error) !== null) notice = { text: strings.actions.failed };
      return;
    }
    // A message that arrived since the last page shifts the rest down: skip what is already shown.
    const shown = new Set(searching.results.map((r) => `${r.folder}\u0000${r.id}`));
    searching.results.push(...result.value.messages.filter((r) => !shown.has(`${r.folder}\u0000${r.id}`)));
    searching.next = result.value.next;
  }

  function closeSearch(): void {
    searchRequest?.abort();
    searchRequest = undefined;
    if (!searching) return;
    searching = null;
    searchText = '';
    // Moves made from the results may have changed the folder's list.
    void refreshList();
  }

  // Search results in the open folder among uids take patch, as their conversations' rows do.
  function patchFound(uids: number[], patch: Partial<Found>): void {
    for (const r of searching?.results ?? []) if (r.folder === route.folder && uids.includes(r.id)) Object.assign(r, patch);
  }

  // Opens a conversation in folder; a draft opens in the composer, not the reading pane.
  function openItem(folder: string, id: number, latest?: number): void {
    if (folderNamed(folder)?.role === 'drafts') void openDraft(folder, latest ?? id);
    else openMessage(folder, id);
  }

  const folderNamed = (name: string): Folder | undefined => folderList.find((f) => f.name === name);
  const folderLabel = (name: string): string => folderNamed(name)?.label ?? name;

  // --- keyboard shortcuts ---
  // Inactive while typing, in Settings, and while a composer, dialog or menu is open.
  function shortcut(event: KeyboardEvent): void {
    if (event.key === 'Escape') menuOpen = false;
    // Option is part of typing # on some keyboards.
    if (event.defaultPrevented || event.ctrlKey || event.metaKey || (event.altKey && event.key !== '#')) return;
    // Any open dialog, whether or not it holds the focus.
    if (route.settings || composing || menuOpen || showFolders || document.querySelector('dialog[open]')) return;
    const target = event.target as HTMLElement | null;
    const typing =
      'textarea, select, [contenteditable]:not([contenteditable="false"]), ' +
      'input:not([type="checkbox"], [type="radio"], [type="button"], [type="submit"], [type="reset"])';
    if (target?.closest(typing)) return;
    const role = currentFolder?.role;
    const ticked = searching ? [] : checked;
    const acting = ticked.length > 0 ? ticked : openConversationRow ? [openConversationRow.id] : [];
    switch (event.key) {
      case 'c':
        void compose('new');
        break;
      case 'r': {
        const latest = openConversationRow?.uids.at(-1);
        if (latest === undefined) return;
        void compose('reply', route.folder, latest);
        break;
      }
      case 'e':
        if (acting.length === 0 || role === 'archive') return;
        act('archive', acting);
        break;
      case '#':
        if (acting.length === 0) return;
        act('delete', acting);
        break;
      case '/':
        searchBox?.focus();
        break;
      case 'j':
      case 'k':
        step(event.key === 'j' ? 1 : -1);
        break;
      default:
        return;
    }
    event.preventDefault();
  }

  // Opens the next (1) or previous (-1) conversation in the list on screen, or the first.
  function step(by: 1 | -1): void {
    if (searching) {
      const list = searching.results;
      const at = list.findIndex((r) => r.folder === route.folder && r.id === route.conversation);
      const r = list[at < 0 ? 0 : at + by];
      if (r) openItem(r.folder, r.id, r.id);
      return;
    }
    const at = shownRows.findIndex((r) => r.id === route.conversation);
    const row = shownRows[at < 0 ? 0 : at + by];
    if (row) openItem(route.folder, row.id, row.uids.at(-1));
  }

  // --- actions on conversations ---

  function failed(error: ErrorCode): void {
    if (error === 'too_many_files') {
      notice = { text: strings.compose.tooManyFiles };
      return;
    }
    if (handle(error) === null) return;
    notice = { text: strings.actions.failed };
    refreshList();
    loadFolders(true);
  }

  // The rows for ids. The open conversation is taken from its own messages, which are fresher
  // than its row (a reply may have come since the list was loaded) and are there even when its
  // row is not loaded (opened from a link).
  function rowsOf(ids: number[]): Conversation[] {
    const out = rows.filter((r) => ids.includes(r.id) && r.id !== openConversationRow?.id);
    if (openConversationRow && ids.includes(openConversationRow.id)) out.push(openConversationRow);
    return out;
  }

  // Moves conversations away at once (the list changes before the server answers), then tells
  // the server, and offers an undo that moves the messages back by their new UIDs.
  async function moveAway(ids: number[], dest: Destination, text: (n: number) => string): Promise<void> {
    const targets = rowsOf(ids);
    if (targets.length === 0) return;
    const folder = route.folder;
    const uids = targets.flatMap((r) => r.uids);
    for (const r of targets) hidden.add(r.id);
    checked = checked.filter((id) => !ids.includes(id));
    if (route.conversation && ids.includes(route.conversation)) closeConversation();
    const result = await move(folder, uids, dest);
    if (!result.ok) {
      for (const r of targets) hidden.delete(r.id);
      return failed(result.error);
    }
    loadFolders(true);
    if (searching) searching.results = searching.results.filter((r) => r.folder !== folder || !uids.includes(r.id));
    const moved = result.value;
    notice = {
      text: text(targets.length),
      undo: async () => {
        const back = await move(moved.folder, moved.uids, { to: folder });
        if (!back.ok) return failed(back.error);
        if (route.folder === folder) await refreshList();
        if (searching) void runSearch(searching.query, searching.from);
        loadFolders(true);
      },
    };
  }

  // Read, unread, flag and unflag change the rows at once, then the server.
  async function flagAway(ids: number[], flag: 'seen' | 'flagged', on: boolean): Promise<void> {
    const targets = rowsOf(ids);
    if (targets.length === 0) return;
    // Flagging marks the latest message; unflagging and read state cover every message.
    const uids = flag === 'flagged' && on ? targets.map((r) => r.uids.at(-1)!) : targets.flatMap((r) => r.uids);
    const patch: Partial<Conversation> = flag === 'seen' ? { unread: !on } : { flagged: on };
    for (const r of targets) {
      // r may stand in for the open conversation; its row, if loaded, changes too.
      Object.assign(r, patch);
      const row = rows.find((row) => row.id === r.id);
      if (row) Object.assign(row, patch);
      pendingFlags.set(r.id, { patch });
    }
    patchFound(uids, patch);
    const result = await setFlag(route.folder, uids, flag, on);
    // The open conversation shows the change without fetching it again.
    if (openLoaded && targets.some((r) => r.id === openLoaded?.id)) {
      const changed = new Set(uids);
      for (const m of openLoaded.messages) {
        if (m.folder !== route.folder || !changed.has(m.uid)) continue;
        if (flag === 'seen') m.unread = !on;
        else m.flagged = on;
      }
    }
    for (const r of targets) {
      const change = pendingFlags.get(r.id);
      if (change?.patch === patch) change.done = Date.now();
    }
    if (!result.ok) return failed(result.error);
    if (flag === 'seen') loadFolders(true);
  }

  function act(action: Action, ids: number[]): void {
    const role = currentFolder?.role;
    switch (action) {
      case 'archive':
        return void moveAway(ids, { role: 'archive' }, strings.actions.archived);
      case 'delete':
        if (role === 'trash') {
          // The messages are fixed now, so what the person confirms is what goes.
          asking = { kind: 'expunge', ids, uids: rowsOf(ids).flatMap((r) => r.uids) };
          return;
        }
        return void moveAway(ids, { role: 'trash' }, strings.actions.trashed);
      case 'spam':
        return void moveAway(ids, { role: 'junk' }, strings.actions.spammed);
      case 'notSpam':
        return void moveAway(ids, { role: 'inbox' }, strings.actions.unspammed);
      case 'moveTo':
        asking = { kind: 'moveTo', ids };
        return;
      case 'read':
      case 'unread':
        return void flagAway(ids, 'seen', action === 'read');
      case 'flag':
      case 'unflag':
        return void flagAway(ids, 'flagged', action === 'flag');
    }
  }

  function moveTo(ids: number[], folder: Folder): void {
    asking = null;
    void moveAway(ids, { to: folder.name }, (n) => strings.actions.moved(n, folder.label));
  }

  async function expungeNow(ids: number[], uids: number[]): Promise<void> {
    asking = null;
    const targets = rowsOf(ids);
    for (const r of targets) hidden.add(r.id);
    checked = checked.filter((id) => !ids.includes(id));
    if (route.conversation && ids.includes(route.conversation)) closeConversation();
    const result = await expunge(route.folder, uids);
    if (!result.ok) {
      for (const r of targets) hidden.delete(r.id);
      return failed(result.error);
    }
    loadFolders(true);
  }

  const checkedRows = $derived(rowsOf(checked));

  // --- folders ---

  async function create(parent: string, label: string): Promise<ErrorCode | null> {
    const result = await createFolder(parent, label);
    if (!result.ok) return result.error;
    await loadFolders(true);
    return null;
  }

  // Renames or reparents a folder, keeps an open folder at or under it open under its new name,
  // and reloads the folders. Returns the new name, or the error.
  async function renameTo(folder: Folder, parent: string, label: string): Promise<{ name: string } | { error: ErrorCode }> {
    const result = await renameFolder(folder.name, parent, label);
    if (!result.ok) return { error: result.error };
    const { name, delimiter } = result.value;
    const at = route.folder;
    if (at === folder.name || at.startsWith(folder.name + delimiter)) followRename(name + at.slice(folder.name.length));
    await loadFolders(true);
    return { name };
  }

  async function rename(folder: Folder, label: string): Promise<ErrorCode | null> {
    const result = await renameTo(folder, folder.parent ?? '', label);
    return 'error' in result ? result.error : null;
  }

  // A new parent, from "Move folder…" or a drag: a failure shows as a notice.
  async function reparent(folder: Folder, parent: string): Promise<string | null> {
    asking = null;
    const result = await renameTo(folder, parent, folder.label);
    if (!('error' in result)) return result.name;
    notice = { text: result.error === 'folder_exists' ? strings.folders.exists(folder.label) : strings.actions.failed };
    return null;
  }

  function descendants(folder: Folder): Folder[] {
    // The list is ordered as a tree, so a folder's parent always comes before it.
    const out: Folder[] = [];
    for (const f of folderList) {
      if (f.parent && (f.parent === folder.name || out.some((d) => d.name === f.parent))) out.push(f);
    }
    return out;
  }

  function askDelete(folder: Folder): void {
    const under = descendants(folder);
    const messages = [folder, ...under].reduce((n, f) => n + f.total, 0);
    const text = under.length
      ? strings.folders.confirmDeleteWithSubfolders(folder.label, under.length, messages)
      : strings.folders.confirmDelete(folder.label, messages);
    asking = { kind: 'deleteFolder', folder, text };
  }

  async function deleteNow(folder: Folder): Promise<void> {
    asking = null;
    const gone = new Set([folder.name, ...descendants(folder).map((f) => f.name)]);
    folderList = folderList.filter((f) => !gone.has(f.name));
    if (gone.has(route.folder)) openFolder('INBOX');
    const result = await deleteFolder(folder.name);
    if (!result.ok) failed(result.error);
    loadFolders(true);
  }

  // Nesting renames the folder under its new parent; reordering stores the arrangement, which
  // is Postbox's own since IMAP has no folder order.
  async function moveFolder(folder: Folder, target: Folder, zone: 'before' | 'into' | 'after'): Promise<void> {
    let name = folder.name;
    const parent = zone === 'into' ? target.name : (target.parent ?? '');
    if (parent !== (folder.parent ?? '')) {
      const renamed = await reparent(folder, parent);
      if (!renamed) return;
      name = renamed;
    }
    if (zone === 'into') return;

    // The moved folder and everything under it go before or after the target and its subtree.
    const moved = folderList.find((f) => f.name === name);
    const anchor = folderList.find((f) => f.name === target.name);
    if (!moved || !anchor) return;
    const block = [moved, ...descendants(moved)];
    const rest = folderList.filter((f) => !block.includes(f));
    let at = rest.indexOf(anchor);
    if (zone === 'after') at += 1 + descendants(anchor).length;
    folderList = [...rest.slice(0, at), ...block, ...rest.slice(at)];
    const saved = await saveFolderOrder(folderList.map((f) => f.name));
    if (!saved.ok) failed(saved.error);
  }

  // The sign-in screen appears only once the server confirms: showing it after a failed
  // "Sign out everywhere" would let someone believe a stolen session had ended.
  async function leave(everywhere: boolean): Promise<void> {
    leaving = true;
    signOutFailed = false;
    if (await signOut(everywhere)) {
      closeSettings(); // the next sign-in starts in the mail
      return onSignedOut();
    }
    leaving = false;
    signOutFailed = true;
  }

</script>

<svelte:window onkeydown={shortcut} />

<div class="shell">
  <header>
    <Brand />
    <button type="button" class="compose" onclick={() => compose('new')}>
      <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linejoin="round" aria-hidden="true">
        <path d="M8 3H4a1 1 0 0 0-1 1v8a1 1 0 0 0 1 1h8a1 1 0 0 0 1-1V8M7 9l1-3 4.5-4.5 2 2L10 8z" />
      </svg>
      {strings.compose.compose}
    </button>
    <form
      class="search"
      role="search"
      onsubmit={(e) => {
        e.preventDefault();
        // Out of the box, so j and k move through the results.
        searchBox?.blur();
        closeSettings();
        void runSearch(searchText.trim(), route.folder);
      }}
    >
      <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" aria-hidden="true">
        <circle cx="7" cy="7" r="4.25" />
        <path d="m10.25 10.25 3 3" />
      </svg>
      <input
        type="search"
        bind:this={searchBox}
        bind:value={searchText}
        aria-label={strings.search.label}
        aria-keyshortcuts="/"
        placeholder={strings.search.placeholder}
        onkeydown={(e) => {
          if (e.key === 'Escape' && searching) {
            closeSearch();
            searchBox?.blur();
          }
        }}
      />
      <kbd aria-hidden="true">/</kbd>
    </form>
    <div class="account">
      <button
        type="button"
        class="account-button"
        aria-haspopup="menu"
        aria-expanded={menuOpen}
        aria-label={`${strings.account.menu}: ${account.account}`}
        onclick={() => (menuOpen = !menuOpen)}
      >
        {account.account}
      </button>
      {#if menuOpen}
        <div class="menu" role="menu">
          <button
            type="button"
            role="menuitem"
            onclick={() => {
              menuOpen = false;
              openSettings();
            }}>{strings.account.settings}</button
          >
          <button
            type="button"
            role="menuitem"
            onclick={() => {
              menuOpen = false;
              signOutFailed = false;
              signingOut = { everywhere: false };
            }}>{strings.account.signOut}</button
          >
        </div>
      {/if}
    </div>
  </header>

  {#if failure}
    <p class="error-banner banner" role="alert">
      {failure === 'unreachable' ? strings.unreachableBanner : strings.failedBanner}
    </p>
  {/if}
  {#if signOutFailed && !signingOut}
    <p class="error-banner banner" role="alert">{strings.account.signOutFailed}</p>
  {/if}
  {#each pageNotices as n (n.id)}
    <div class="error-banner banner page-notice" role="alert">
      <span>{noticeText(n)}</span>
      <button
        type="button"
        onclick={() => {
          pageNotices = pageNotices.filter((p) => p.id !== n.id);
          void dismissNotice(n.id);
        }}>{strings.compose.dismiss}</button
      >
    </div>
  {/each}

  {#if route.settings}
    <Settings
      account={account.account}
      status={settingsState}
      section={route.settings}
      {preferences}
      {identities}
      {accountAPI}
      onPreferences={setPreferences}
      onIdentities={(list) => (identities = list)}
      onSection={openSettings}
      onClose={closeSettings}
    />
  {/if}

  <!-- Kept while Settings is open, so closing it returns to the same place. -->
  <div class="panes" data-view={view} hidden={route.settings !== undefined}>
    <FolderList
      account={account.account}
      folders={folderList}
      current={route.folder}
      onOpen={(name) => {
        showFolders = false;
        closeSearch();
        openFolder(name);
      }}
      onDropConversations={(name, from, ids) => {
        const target = folderList.find((f) => f.name === name);
        // Only a drag from the list on screen: another tab's rows are not these.
        if (target && from === route.folder) moveTo(ids, target);
      }}
      onPickParent={(folder) => (asking = { kind: 'moveFolder', folder })}
      onCreate={create}
      onRename={rename}
      onDelete={askDelete}
      onMoveFolder={moveFolder}
    />

    <div class="middle">
      {#if searching}
        <div class="title">
          <h1>{strings.search.heading(searching.query)}</h1>
          <button type="button" class="close-search" onclick={closeSearch}>{strings.search.close}</button>
        </div>
        <SearchResults
          account={account.account}
          results={searching.results}
          loading={searching.loading}
          failed={searching.failed}
          hasMore={searching.next !== undefined && !searching.loading}
          label={folderLabel}
          selected={route.conversation ? { folder: route.folder, id: route.conversation } : undefined}
          onMore={() => searching && runSearch(searching.query, searching.from, true)}
          onOpen={(r) => openItem(r.folder, r.id, r.id)}
        />
      {:else}
      <div class="title">
        <button type="button" class="folders-button" onclick={() => (showFolders = true)}>
          ☰ <span class="visually-hidden">{strings.reading.folders}</span>
        </button>
        <h1>{currentFolder?.label ?? route.folder}</h1>
      </div>
      {#if checkedRows.length > 0}
        <div class="selection">
          <span>{strings.actions.selected(checkedRows.length)}</span>
          <button type="button" class="clear" onclick={() => (checked = [])}>{strings.actions.clearSelection}</button>
          <ActionBar
            role={currentFolder?.role}
            unread={checkedRows.some((r) => r.unread)}
            flagged={checkedRows.some((r) => r.flagged)}
            onAction={(a) => act(a, checked)}
          />
        </div>
      {/if}
      {#if folderMissing}
        <p class="note">{strings.folders.missing}</p>
      {:else}
        <ConversationList
          account={account.account}
          conversations={shownRows}
          loading={loading || !listLoaded}
          hasMore={next !== undefined}
          folder={route.folder}
          selected={route.conversation}
          {checked}
          onCheck={(ids) => (checked = ids)}
          onMore={() => loadPage(false)}
          onOpen={(id) => {
            const row = rows.find((r) => r.id === id);
            if (row) openItem(route.folder, row.id, row.uids.at(-1));
          }}
        />
      {/if}
      {/if}
    </div>

    {#if route.conversation}
      <ConversationView
        account={account.account}
        folder={route.folder}
        id={route.conversation}
        hidden={route.settings !== undefined}
        onBack={closeConversation}
        onRead={markedRead}
        onError={(e) => (listFailure = handle(e))}
        refresh={openRowState}
        onLoaded={(folder, id, messages) => (openLoaded = { folder, id, messages })}
        onCompose={(mode, m) => compose(mode, m.folder, m.uid)}
      >
        {#if openConversationRow}
          {const target = $derived(openConversationRow)}
          <ActionBar
            role={currentFolder?.role}
            unread={target.unread}
            flagged={target.flagged}
            onAction={(a) => act(a, [target.id])}
          />
        {/if}
      </ConversationView>
    {:else}
      <section class="empty" aria-label="Reading pane">
        <p class="note">{strings.reading.nothingSelected}</p>
      </section>
    {/if}
  </div>
</div>

{#snippet picker(choices: Folder[], pick: (f: Folder) => void)}
  <ul class="picker">
    {#each choices as f (f.name)}
      <li><button type="button" onclick={() => pick(f)}>{f.parent ? `${f.parent} / ${f.label}` : f.label}</button></li>
    {/each}
  </ul>
  <div class="buttons">
    <button type="button" onclick={() => (asking = null)}>{strings.actions.cancel}</button>
  </div>
{/snippet}

{#if composing}
  {#key composing}
    {const view = $derived(composing.view)}
    <Composer
      bind:this={composer}
      {view}
      account={account.account}
      {preferences}
      problem={composing.problem}
      onSent={(id, inWindow) => sent(view, id, inWindow)}
      onClose={() => composerClosed(view)}
      onLeave={composerLeft}
      onLeftOut={(recipient) => (notice = { text: strings.compose.leftOut(recipient) })}
      onError={failed}
    />
  {/key}
{/if}

{#if notice}
  <UndoNotice {notice} onDone={() => (notice = null)} />
{/if}

{#if signingOut}
  {const choice = $derived(signingOut)}
  <Dialog label={strings.account.signOutQuestion} busy={leaving} onClose={() => (signingOut = null)}>
    <h2 class="dialog-title">{strings.account.signOutQuestion}</h2>
    <label class="everywhere">
      <input type="checkbox" bind:checked={choice.everywhere} />
      <span>
        {strings.account.signOutEverywhere}
        <small>{strings.account.everywhereNote}</small>
      </span>
    </label>
    {#if signOutFailed}<p class="error-banner" role="alert">{strings.account.signOutFailed}</p>{/if}
    <div class="buttons">
      <button
        type="button"
        disabled={leaving}
        onclick={() => {
          signingOut = null;
          signOutFailed = false;
        }}>{strings.actions.cancel}</button
      >
      <!-- Focused first, so Space or Enter confirms rather than ticking the checkbox. -->
      <!-- svelte-ignore a11y_autofocus -->
      <button type="button" class="danger" autofocus disabled={leaving} onclick={() => leave(choice.everywhere)}
        >{strings.account.signOut}</button
      >
    </div>
  </Dialog>
{/if}

{#if asking?.kind === 'moveTo'}
  {const ids = $derived(asking.ids)}
  <Dialog label={strings.actions.moveHeading} onClose={() => (asking = null)}>
    <h2 class="dialog-title">{strings.actions.moveHeading}</h2>
    {@render picker(
      folderList.filter((f) => f.selectable && f.name !== route.folder),
      (f) => moveTo(ids, f),
    )}
  </Dialog>
{:else if asking?.kind === 'expunge'}
  {const { ids, uids } = $derived(asking)}
  <Dialog label={strings.actions.deleteForever} onClose={() => (asking = null)}>
    <p>{strings.actions.deleteForever}</p>
    <div class="buttons">
      <button type="button" onclick={() => (asking = null)}>{strings.actions.cancel}</button>
      <button type="button" class="danger" onclick={() => expungeNow(ids, uids)}>{strings.actions.confirmDelete}</button>
    </div>
  </Dialog>
{:else if asking?.kind === 'moveFolder'}
  {const folder = $derived(asking.folder)}
  <Dialog label={strings.folders.moveFolderHeading(folder.label)} onClose={() => (asking = null)}>
    <h2 class="dialog-title">{strings.folders.moveFolderHeading(folder.label)}</h2>
    {const under = $derived(new Set(descendants(folder)))}
    {#if folder.parent}
      <button type="button" class="top-level" onclick={() => reparent(folder, '')}>{strings.folders.topLevel}</button>
    {/if}
    {@render picker(
      folderList.filter((f) => f.name !== folder.name && f.name !== folder.parent && !under.has(f)),
      (f) => reparent(folder, f.name),
    )}
  </Dialog>
{:else if asking?.kind === 'deleteFolder'}
  {const folder = $derived(asking.folder)}
  <Dialog label={asking.text} onClose={() => (asking = null)}>
    <p>{asking.text}</p>
    <div class="buttons">
      <button type="button" onclick={() => (asking = null)}>{strings.actions.cancel}</button>
      <button type="button" class="danger" onclick={() => deleteNow(folder)}>{strings.actions.confirmDelete}</button>
    </div>
  </Dialog>
{/if}

<style>
  .shell {
    height: 100dvh;
    display: flex;
    flex-direction: column;
  }

  header {
    display: flex;
    align-items: center;
    gap: 0.75rem;
    padding: 0.65rem 1rem;
    border-bottom: 1px solid var(--border);
    background: var(--surface);
  }

  .account {
    position: relative;
    margin-left: auto;
    min-width: 0;
    max-width: 16rem;
  }

  .compose {
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    border: none;
    border-radius: 0.5rem;
    padding: 0.4rem 0.7rem;
    background: var(--accent);
    color: var(--on-accent);
    font-weight: 600;
    cursor: pointer;
  }

  .compose svg,
  .search svg {
    width: 1rem;
    height: 1rem;
    flex: none;
  }

  .search {
    position: relative;
    flex: 1;
    max-width: 36rem;
    min-width: 0;
  }

  .search svg,
  .search kbd {
    position: absolute;
    top: 50%;
    transform: translateY(-50%);
    pointer-events: none;
    color: var(--text-muted);
  }

  .search svg {
    inset-inline-start: 0.6rem;
  }

  .search input {
    box-sizing: border-box;
    width: 100%;
    padding: 0.4rem 0.6rem 0.4rem 2rem;
    border: 1px solid var(--border);
    border-radius: 0.5rem;
    background: var(--rail);
    color: var(--text);
  }

  .search input::placeholder {
    color: var(--text-muted);
    opacity: 1;
  }

  .search input:focus-visible {
    outline: 2px solid var(--accent);
    outline-offset: 1px;
  }

  .search kbd {
    display: none;
    inset-inline-end: 0.5rem;
    padding: 0 0.3rem;
    border: 1px solid var(--border);
    border-radius: 0.25rem;
    background: var(--surface);
    font: inherit;
    font-size: 0.75rem;
  }

  @media (min-width: 768px) and (pointer: fine) {
    .search input:placeholder-shown:not(:focus) + kbd {
      display: block;
    }
  }

  .close-search {
    margin: 0 0.75rem 0 auto;
    border: none;
    background: transparent;
    color: var(--accent);
    cursor: pointer;
    white-space: nowrap;
  }

  .page-notice {
    display: flex;
    justify-content: center;
    align-items: center;
    gap: 1rem;
  }

  .page-notice button {
    border: none;
    background: transparent;
    color: inherit;
    text-decoration: underline;
    cursor: pointer;
  }

  .account-button {
    font-size: 0.9rem;
    color: var(--text);
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: 0.5rem;
    padding: 0.35rem 0.6rem;
    cursor: pointer;
    max-width: 100%;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .menu {
    position: absolute;
    right: 0;
    top: calc(100% + 0.4rem);
    min-width: 12rem;
    display: grid;
    padding: 0.35rem;
    border-radius: 0.75rem;
    background: var(--surface);
    box-shadow: var(--shadow);
    z-index: 10;
  }

  .menu button {
    text-align: left;
    color: var(--text);
    background: transparent;
    border: none;
    border-radius: 0.5rem;
    padding: 0.55rem 0.75rem;
    cursor: pointer;
  }

  .menu button:hover,
  .menu button:focus-visible {
    background: var(--hover);
    outline: none;
  }

  .banner {
    border-radius: 0;
    text-align: center;
  }

  .panes {
    flex: 1;
    min-height: 0;
    display: grid;
    grid-template-columns: clamp(10rem, 17vw, 14rem) clamp(16rem, 29vw, 28rem) minmax(0, 1fr);
  }

  .panes[hidden] {
    display: none;
  }

  /* Phone width: one pane at a time, chosen by what is open. */
  @media (max-width: 767px) {
    header {
      display: grid;
      grid-template-columns: minmax(0, 1fr) 8rem;
      gap: 0.5rem;
      padding-inline: 0.75rem;
    }

    .compose,
    .account {
      justify-self: end;
    }

    .account {
      max-width: 100%;
    }

    .panes {
      grid-template-columns: minmax(0, 1fr);
    }

    .panes > :global(*) {
      display: none !important;
    }

    .panes[data-view='list'] > .middle {
      display: flex !important;
    }

    .panes[data-view='reading'] > :global(.reading),
    .panes[data-view='folders'] > :global(nav) {
      display: block !important;
    }

    .folders-button {
      display: inline-block !important;
    }
  }

  .selection {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.5rem 0.75rem;
    padding: 0.5rem 1rem;
    border-bottom: 1px solid var(--border);
    background: var(--surface);
    font-size: 0.9rem;
  }

  .clear {
    border: none;
    background: transparent;
    color: var(--accent);
    cursor: pointer;
  }

  .picker {
    list-style: none;
    margin: 0 0 1rem;
    padding: 0;
    max-height: 18rem;
    overflow-y: auto;
  }

  .picker button,
  .top-level {
    width: 100%;
    text-align: left;
    border: none;
    background: transparent;
    color: var(--text);
    padding: 0.5rem 0.6rem;
    border-radius: 0.4rem;
    cursor: pointer;
  }

  .picker button:hover,
  .top-level:hover {
    background: var(--hover);
  }

  .everywhere {
    display: flex;
    align-items: flex-start;
    gap: 0.5rem;
    margin-bottom: 1rem;
    cursor: pointer;
  }

  .everywhere + .error-banner {
    margin-bottom: 1rem;
  }

  .everywhere input {
    margin-top: 0.2rem;
  }

  .everywhere small {
    display: block;
    margin-top: 0.15rem;
    font-size: 0.85rem;
    color: var(--text-muted);
  }

  .buttons {
    display: flex;
    justify-content: flex-end;
    gap: 0.5rem;
  }

  .buttons button {
    border: 1px solid var(--border);
    border-radius: 0.5rem;
    padding: 0.45rem 0.9rem;
    background: var(--surface);
    color: var(--text);
    cursor: pointer;
  }

  .buttons .danger {
    border-color: var(--danger);
    background: var(--danger);
    color: var(--on-danger);
  }

  .title {
    display: flex;
    align-items: center;
    gap: 0.25rem;
    border-bottom: 1px solid var(--border);
  }

  .folders-button {
    display: none;
    margin-left: 0.5rem;
    border: none;
    background: transparent;
    color: var(--text);
    font-size: 1.1rem;
    padding: 0.4rem 0.5rem;
    cursor: pointer;
  }

  .visually-hidden {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip-path: inset(50%);
    white-space: nowrap;
  }

  .panes > :global(nav) {
    border-right: 1px solid var(--border);
  }

  .middle {
    min-height: 0;
    display: flex;
    flex-direction: column;
    border-right: 1px solid var(--border);
    background: var(--surface);
  }

  .middle > :global(.list) {
    flex: 1;
  }

  h1 {
    margin: 0;
    padding: 0.85rem 1rem 0.6rem;
    font-size: 1.25rem;
    font-weight: 650;
    letter-spacing: -0.02em;
  }

  .empty {
    display: grid;
    place-items: center;
    background: var(--surface);
  }
</style>
