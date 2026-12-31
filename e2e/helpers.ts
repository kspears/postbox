import { expect, type APIRequestContext, type Locator, type Page } from '@playwright/test';

export const alice = 'alice@example.test';
export const bob = 'bob@example.test';

export function seedPassword(): string {
  const password = process.env.SEED_PASSWORD;
  if (!password) throw new Error('SEED_PASSWORD is not set; run the tests through deploy/ci/test.sh');
  return password;
}

// Postbox trusts X-Test-Client-IP in the test stack. Each test that signs in picks its own
// address from 203.0.113.0/24, so one test's failed attempts never throttle another's.
export function fromIP(ip: string): { extraHTTPHeaders: Record<string, string> } {
  return { extraHTTPHeaders: { 'X-Test-Client-IP': ip } };
}

export async function signIn(page: Page, email: string, password: string, keep = false): Promise<void> {
  await page.goto('/');
  await page.getByLabel('Email').fill(email);
  await page.getByLabel('Password').fill(password);
  if (keep) await page.getByLabel('Keep me signed in').check();
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
}

export async function expectInbox(page: Page): Promise<void> {
  await expect(page.getByRole('heading', { name: 'Inbox' })).toBeVisible();
}

export async function expectSignInScreen(page: Page): Promise<void> {
  await expect(page.getByRole('heading', { name: 'Sign in' })).toBeVisible();
}

// A failed sign-in straight through the API, for tests that need many of them quickly. The
// browser would send Origin itself; a bare API request has to say it.
export async function failSignIn(request: APIRequestContext, baseURL: string, email: string): Promise<void> {
  const response = await request.post('/api/session', {
    headers: { Origin: baseURL },
    data: { email, password: 'not-the-password', keep: false },
  });
  expect(response.status(), `failed sign-in for ${email}`).toBe(401);
}

export async function advanceClock(request: APIRequestContext, baseURL: string, seconds: number): Promise<void> {
  const response = await request.post('/api/test/clock', { headers: { Origin: baseURL }, data: { seconds } });
  expect(response.status()).toBe(204);
}

// A line-at-a-time conversation with a mail server, for the tests that play another client.
async function converse(socket: import('node:net').Socket, steps: [send: string | null, expect: RegExp][]): Promise<string> {
  let buffer = '';
  let transcript = '';
  socket.setEncoding('utf8');
  const waitFor = (re: RegExp) =>
    new Promise<void>((resolve, reject) => {
      const check = () => {
        if (re.test(buffer)) {
          transcript += buffer;
          buffer = '';
          socket.off('data', onData);
          resolve();
        }
      };
      const onData = (chunk: string) => {
        buffer += chunk;
        check();
      };
      socket.on('data', onData);
      socket.once('error', reject);
      setTimeout(() => reject(new Error(`no ${re} from the mail server; got ${JSON.stringify(buffer)}`)), 10_000);
      check();
    });
  for (const [send, expect] of steps) {
    if (send !== null) socket.write(send + '\r\n');
    await waitFor(expect);
  }
  socket.end();
  return transcript;
}

/** Delivers a message to an account the way mail from outside arrives: SMTP on port 25. headers
 * go after the usual ones, such as a Content-Type for a multipart body. */
export async function deliver(to: string, subject: string, body: string, headers: string[] = []): Promise<void> {
  const net = await import('node:net');
  const socket = net.connect(25, 'postfix');
  const message = [
    `From: Outside Sender <outside@example.org>`,
    `To: ${to}`,
    `Subject: ${subject}`,
    `Date: ${new Date().toUTCString()}`,
    `Message-ID: <${Date.now()}.${Math.random().toString(36).slice(2)}@example.org>`,
    ...headers,
    '',
    body,
    '.',
  ].join('\r\n');
  await converse(socket, [
    [null, /^220 /m],
    ['EHLO e2e.example.org', /^250 /m],
    ['MAIL FROM:<outside@example.org>', /^250 /m],
    [`RCPT TO:<${to}>`, /^250 /m],
    ['DATA', /^354 /m],
    [message, /^250 /m],
    ['QUIT', /^221 /m],
  ]);
}

/** The sequence number of the message with subject in one of account's folders. */
async function idBySubject(account: string, folder: string, subject: string): Promise<string> {
  const found = await imap(account, [`EXAMINE ${quoted(folder)}`, `SEARCH SUBJECT ${quoted(subject)}`]);
  const id = /^\* SEARCH (\d+)/m.exec(found)?.[1];
  if (!id) throw new Error(`no message "${subject}" in ${account}'s ${folder}`);
  return id;
}

/** What another IMAP client fetches (items, such as FLAGS) of the message with subject in one of
 * account's folders. */
export async function fetchBySubject(account: string, folder: string, subject: string, items: string): Promise<string> {
  const id = await idBySubject(account, folder, subject);
  return imap(account, [`EXAMINE ${quoted(folder)}`, `FETCH ${id} ${items}`]);
}

/** Moves the message with subject from account's Inbox to folder, as another IMAP client would. */
export async function fileBySubject(account: string, subject: string, folder: string): Promise<void> {
  const id = await idBySubject(account, 'INBOX', subject);
  const out = await imap(account, ['SELECT INBOX', `MOVE ${id} ${quoted(folder)}`]);
  if (!/^t2 OK/m.test(out)) throw new Error(`moving "${subject}" to ${folder}: ${out}`);
}

/** The flags of the message with subject in account's Inbox, as another IMAP client sees them. */
export async function imapFlags(account: string, subject: string): Promise<string> {
  const flags = await fetchBySubject(account, 'INBOX', subject, 'FLAGS');
  return /FLAGS \(([^)]*)\)/.exec(flags)?.[1] ?? '';
}

/** s as an IMAP quoted string. */
function quoted(s: string): string {
  return `"${s.replace(/["\\]/g, '\\$&')}"`;
}

/** Runs commands as another IMAP client would, logged in as account, and returns everything the
 * server said. Each command is tagged t1, t2…, and its answer is waited for. */
export async function imap(account: string, commands: string[], password = seedPassword()): Promise<string> {
  const tls = await import('node:tls');
  const fs = await import('node:fs');
  const socket = tls.connect({ host: 'dovecot', port: 993, servername: 'dovecot', ca: fs.readFileSync('/ca/ca.crt') });
  const all = [`LOGIN ${quoted(account)} ${quoted(password)}`, ...commands];
  return converse(socket, [
    [null, /^\* OK/m],
    ...all.map((c, i): [string, RegExp] => [`t${i} ${c}`, new RegExp(`^t${i} (OK|NO|BAD)`, 'm')]),
  ]);
}

/** Postfix's reply to an AUTH PLAIN for account and password on 465: "235" or "535". */
export async function smtpAuth(account: string, password: string): Promise<string> {
  const tls = await import('node:tls');
  const fs = await import('node:fs');
  const socket = tls.connect({ host: 'postfix', port: 465, servername: 'postfix', ca: fs.readFileSync('/ca/ca.crt') });
  const plain = Buffer.from(`\0${account}\0${password}`).toString('base64');
  const out = await converse(socket, [
    [null, /^220 /m],
    ['EHLO e2e.example.org', /^250 /m],
    [`AUTH PLAIN ${plain}`, /^(235|535) /m],
    ['QUIT', /^221 /m],
  ]);
  return /^(235|535) /m.exec(out)![1]!;
}

/** The subjects of the messages in one of account's folders; null when the folder does not exist. */
export async function subjectsIn(account: string, folder: string): Promise<string[] | null> {
  const out = await imap(account, [`EXAMINE ${quoted(folder)}`, 'FETCH 1:* (BODY.PEEK[HEADER.FIELDS (SUBJECT)])']);
  if (/^t1 NO/m.test(out)) return null;
  return [...out.matchAll(/^Subject: (.*)$/gim)].map((m) => m[1]!.trim());
}

/** Every folder of account, by full name. */
export async function foldersOf(account: string): Promise<string[]> {
  const out = await imap(account, ['LIST "" "*"']);
  return [...out.matchAll(/^\* LIST \([^)]*\) "[^"]*" (?:"((?:[^"\\]|\\.)*)"|(\S+))$/gm)].map((m) => (m[1] ?? m[2]!).replace(/\\(.)/g, '$1'));
}

/** Opens the composer, fills it and returns it, ready to send. */
export async function writeMessage(page: Page, to: string, subject: string, body: string) {
  await page.getByRole('button', { name: 'Compose', exact: true }).click();
  const composer = page.getByRole('region', { name: 'New message' });
  await composer.getByLabel('To', { exact: true }).fill(to);
  await composer.getByLabel('Subject').fill(subject);
  const named = page.getByRole('region', { name: subject });
  await named.getByLabel('Message').fill(body);
  return named;
}

/** The MIME types in a message's structure, as another IMAP client sees it. */
export async function structureOf(account: string, folder: string, subject: string): Promise<string> {
  return (await fetchBySubject(account, folder, subject, 'BODYSTRUCTURE')).toLowerCase();
}

export type SettingsSection = 'General' | 'Identities' | 'Daily triage' | 'Sign-in' | 'App passwords';

/** Opens Settings from the account menu, at section, and returns the page. */
export async function openSettings(page: Page, section: SettingsSection = 'General'): Promise<Locator> {
  await page.getByRole('button', { name: /^Account:/ }).click();
  await page.getByRole('menuitem', { name: 'Settings' }).click();
  const settings = page.getByRole('region', { name: 'Settings', exact: true });
  await showSection(settings, section);
  return settings;
}

export async function showSection(settings: Locator, section: SettingsSection): Promise<void> {
  await settings.getByRole('navigation').getByRole('button', { name: section, exact: true }).click();
  await expect(settings.getByRole('heading', { name: section, exact: true })).toBeVisible();
}

export async function closeSettings(page: Page): Promise<void> {
  await page.getByRole('button', { name: 'Back to mail' }).click();
}

/** Gives page's browser a passkey provider: Chromium's virtual authenticator, which approves
 * every prompt. Without prf its passkeys cannot give Postbox a key. */
export async function addAuthenticator(page: Page, prf = true): Promise<void> {
  const cdp = await page.context().newCDPSession(page);
  await cdp.send('WebAuthn.enable');
  await cdp.send('WebAuthn.addVirtualAuthenticator', {
    options: {
      protocol: 'ctap2',
      ctap2Version: 'ctap2_1',
      transport: 'internal',
      hasResidentKey: true,
      hasUserVerification: true,
      isUserVerified: true,
      hasPrf: prf,
      automaticPresenceSimulation: true,
    },
  });
}

/** Adds a passkey in Settings, through the second prompt when the first gave no key, and
 * leaves Settings open. */
export async function addPasskey(page: Page): Promise<Locator> {
  const settings = await openSettings(page, 'Sign-in');
  const listed = settings.getByRole('listitem').filter({ hasText: /^Added / });
  const before = await listed.count();
  await settings.getByRole('button', { name: 'Add a passkey' }).click();
  await finishAddingPasskey(page, listed, before + 1);
  return settings;
}

/** Waits for a passkey being added to be listed as the count-th, using it a second time if
 * Postbox asks. */
export async function finishAddingPasskey(page: Page, listed: Locator, count: number): Promise<void> {
  const finish = page.getByRole('dialog', { name: 'One more step' }).getByRole('button', { name: 'Use passkey' });
  await expect(listed.nth(count - 1).or(finish)).toBeVisible();
  if (await finish.isVisible()) await finish.click();
  await expect(listed).toHaveCount(count);
}

/** Calls mailctl's account API as Postbox does, with the shared key, and returns its status
 * and body. */
export async function accountAPI(path: string, body: Record<string, unknown>): Promise<{ status: number; body: Record<string, unknown> }> {
  const url = process.env.ACCOUNT_API_URL;
  const key = process.env.ACCOUNT_API_KEY;
  if (!url || !key) throw new Error('ACCOUNT_API_URL and ACCOUNT_API_KEY are not set');
  const response = await fetch(url + path, {
    method: 'POST',
    headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  return { status: response.status, body: (await response.json()) as Record<string, unknown> };
}

/** Changes account's password on the mail server from current (the seed password unless
 * given), through mailctl's account API, as another of the owner's browsers would. */
export async function setMailPassword(account: string, password: string, current = seedPassword()): Promise<void> {
  const result = await accountAPI('/v1/password/change', { address: account, password: current, new_password: password });
  if (result.status !== 200) throw new Error(`password change for ${account}: ${result.status} ${JSON.stringify(result.body)}`);
  // Dovecot looks at the file at most once a second; a login just after the change may still
  // see the old password. Wait until it takes the new one. Each refusal slows dovecot's answers
  // to this address, so the first try waits out the second.
  await expect.poll(() => imap(account, [], password), { intervals: [1100, 500], timeout: 15_000 }).toMatch(/^t0 OK/m);
}

/** Signs out from the account menu, of this browser only unless everywhere is set. */
export async function signOut(page: Page, everywhere = false): Promise<void> {
  await page.getByRole('button', { name: /^Account:/ }).click();
  await page.getByRole('menuitem', { name: 'Sign out', exact: true }).click();
  const confirm = page.getByRole('dialog', { name: 'Sign out of Postbox?' });
  if (everywhere) await confirm.getByRole('checkbox', { name: /^Sign out everywhere/ }).check();
  await confirm.getByRole('button', { name: 'Sign out', exact: true }).click();
  await expectSignInScreen(page);
}
