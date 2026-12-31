// What is open lives in the address, so a reload, the back button or a shared link keeps it:
// /folder/<name> for a folder, /folder/<name>/<id> for a conversation in it, /settings and
// /settings/<section> for Settings.

const folderPrefix = '/folder/';
const settingsPath = '/settings';

const sections = ['general', 'identities', 'triage', 'sign-in', 'app-passwords'] as const;
export type SettingsSection = (typeof sections)[number];

interface Route {
  folder: string;
  conversation?: number;
  /** Set while Settings is open, over the folder and conversation it goes back to. 'index' is
   * /settings: the list of sections, which at desktop width shows the first beside it. */
  settings?: SettingsSection | 'index';
}

// The messages postbox-mcp files about cleanup instructions link to /#triage.
const triageHash = '#triage';

function parseSettings(path: string): Route['settings'] {
  if (path !== settingsPath && !path.startsWith(`${settingsPath}/`)) return undefined;
  return sections.find((s) => path === `${settingsPath}/${s}`) ?? 'index';
}

/** What a history entry of Settings was opened over: go keeps it there, so it outlives a reload. */
function savedUnder(): Route | undefined {
  const s: unknown = history.state;
  if (typeof s !== 'object' || s === null || !('folder' in s) || typeof s.folder !== 'string') return undefined;
  return { folder: s.folder, conversation: 'conversation' in s && typeof s.conversation === 'number' ? s.conversation : undefined };
}

/** What the address says is open. Settings opens over what its entry was opened over, else fallback. */
function parse(fallback: Route): Route {
  const { pathname, hash } = location;
  const settings = hash === triageHash ? 'triage' : parseSettings(pathname);
  if (settings) return { ...(savedUnder() ?? fallback), settings };
  if (!pathname.startsWith(folderPrefix)) return { folder: 'INBOX' };
  const [name = '', id] = pathname.slice(folderPrefix.length).split('/');
  try {
    const folder = decodeURIComponent(name) || 'INBOX';
    const n = Number(id);
    return Number.isInteger(n) && n > 0 ? { folder, conversation: n } : { folder };
  } catch {
    return { folder: 'INBOX' };
  }
}

export function path(r: Route): string {
  if (r.settings) return r.settings === 'index' ? settingsPath : `${settingsPath}/${r.settings}`;
  return folderPrefix + encodeURIComponent(r.folder) + (r.conversation ? `/${r.conversation}` : '');
}

export const route = $state<Route>(parse({ folder: 'INBOX' }));

const entry = (r: Route): Route | null => (r.settings ? { folder: r.folder, conversation: r.conversation } : null);

function show(next: Route): void {
  route.folder = next.folder;
  route.conversation = next.conversation;
  route.settings = next.settings;
}

// The link's own address is replaced, so the back button does not stop at it.
function tidyAddress(): void {
  if (location.hash === triageHash) history.replaceState(entry(route), '', path(route));
}
tidyAddress();

function go(next: Route): void {
  if (next.folder === route.folder && next.conversation === route.conversation && next.settings === route.settings) return;
  show(next);
  history.pushState(entry(next), '', path(next));
}

export function openFolder(name: string): void {
  go({ folder: name });
}

/** Follows the open folder to its new name, leaving Settings open if it is. */
export function followRename(name: string): void {
  if (!route.settings) return openFolder(name);
  show({ folder: name, settings: route.settings });
  history.replaceState(entry(route), '', path(route));
}

export function openMessage(folder: string, id: number): void {
  go({ folder, conversation: id });
}

export function closeConversation(): void {
  go({ folder: route.folder });
}

export function openSettings(section: SettingsSection | 'index' = 'index'): void {
  go({ folder: route.folder, conversation: route.conversation, settings: section });
}

export function closeSettings(): void {
  go({ folder: route.folder, conversation: route.conversation });
}

// Also fires when only the hash changes, as when the link is opened in a tab already here.
addEventListener('popstate', () => {
  show(parse({ folder: route.folder, conversation: route.conversation }));
  tidyAddress();
});
