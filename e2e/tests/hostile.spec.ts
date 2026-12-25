import { expect, test, type Page } from '@playwright/test';
import { deliver, expectInbox, fromIP, imap, seedPassword, signIn } from '../helpers';

// Criterion 13: every message of the hostile corpus (testdata/hostile) is opened. None may run
// a script, and the page may make no request but Postbox's own for the message and its parts.
// deploy/ci/test.sh also checks that the sink container, where every remote reference in the
// corpus points, logged nothing.
test.use(fromIP('203.0.113.95'));

test('criterion 13: the hostile corpus runs no script and makes no outside request', async ({ page, baseURL }) => {
  test.setTimeout(120_000);
  // Postbox's own requests for the app, the list and each message. Anything else, to Postbox's
  // address or another, came from a message.
  const own = /^\/(folder\/|assets\/|api\/(session|folders|conversations?|body|seen|events|notices|settings)(\?|$))/;
  const outside: string[] = [];
  page.on('request', (r) => {
    const url = new URL(r.url());
    if (url.origin !== new URL(baseURL!).origin || !own.test(url.pathname + url.search)) outside.push(r.url());
  });
  page.on('dialog', (d) => {
    outside.push(`dialog: ${d.message()}`);
    d.dismiss();
  });

  await signIn(page, 'hostile@example.test', seedPassword());
  outside.length = 0; // the sign-in page's own load is not under test
  await expectInbox(page);
  const rows = page.getByRole('region', { name: 'Conversations' }).getByRole('listitem');
  await expect(rows).toHaveCount(34);
  for (let i = 0; i < 34; i++) {
    const row = rows.nth(i);
    const subject = (await row.locator('.subject').innerText()).trim();
    await row.getByRole('link').click();
    const pane = page.getByRole('region', { name: 'Reading pane' });
    await expect(pane.getByRole('heading')).toHaveText(subject);
    await expect(pane.locator('iframe').or(pane.getByText('This message has no content.')).first()).toBeVisible();
    // Give anything that might fire (onload, autofocus, animations, refresh) its chance.
    await page.waitForTimeout(300);
    expect(await page.title(), subject).toBe('Postbox');
  }
  expect(outside).toEqual([]);
});

// A message nested 16,000 multiparts deep (1.1 MB), delivered as mail from outside is. Dovecot goes
// 100 levels down and serves the multipart there as one part. A forward and a draft carry that part
// whole, however often they are saved, and open at once: Postbox takes no part of it apart itself.
test('a message nested 16,000 parts deep is forwarded whole', async ({ page, baseURL }) => {
  const account = 'deep@example.test';
  const subject = `Nested 16,000 parts deep ${Date.now()}`;
  const depth = 16_000;
  const boundary = (i: number) => `b${String(i).padStart(5, '0')}`;
  const lines: string[] = [];
  for (let i = 1; i < depth; i++) lines.push(`--${boundary(i - 1)}\r\nContent-Type: multipart/mixed; boundary=${boundary(i)}\r\n`);
  lines.push(
    `--${boundary(depth - 1)}\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=x.pdf\r\n` +
      'Content-Transfer-Encoding: base64\r\n\r\nSGVsbG8=',
  );
  for (let i = depth - 1; i >= 0; i--) lines.push(`--${boundary(i)}--`);
  const body = lines.join('\r\n');
  await deliver(account, subject, body, ['MIME-Version: 1.0', `Content-Type: multipart/mixed; boundary=${boundary(0)}`]);
  const uid = await arrived(account, 'INBOX', subject);
  // What is inside the multipart at level 100.
  const inside = body.slice(body.indexOf(`--${boundary(99)}\r\n`), body.indexOf(`\r\n--${boundary(98)}--`));

  await signIn(page, account, seedPassword());
  await expectInbox(page);
  const started = Date.now();
  expect((await page.request.get(`/api/compose?mode=reply&folder=INBOX&uid=${uid}`)).status()).toBe(200);
  const forward = await open(page, 'forward', 'INBOX', uid);
  expect(Date.now() - started).toBeLessThan(10_000);
  const { messages } = (await (await page.request.get(`/api/conversation?folder=INBOX&id=${uid}`)).json()) as {
    messages: { attachments: Part[] }[];
  };
  expect(names(forward.attachments)).toEqual(['attachment']);
  expect(names(forward.attachments)).toEqual(names(messages[0]!.attachments));

  await imap(account, ['SELECT INBOX', `UID COPY ${uid} Drafts`]);
  const reopened = await open(page, 'draft', 'Drafts', await arrived(account, 'Drafts', subject));
  for (const draft of [forward, reopened]) {
    let saved = await save(page, baseURL!, draft);
    saved = await save(page, baseURL!, saved);
    expect((await contents(page, saved.attachments)).map(([, content]) => content)).toEqual([inside]);
  }
});

// The CSS parser holds over a hundred times a sheet's size, so only the first 512 KiB of a message's
// <style> blocks are used. The message opens without the rest.
test('a message with over 512 KiB of style opens without the rest', async ({ page }) => {
  const account = 'deep@example.test';
  const run = Date.now();
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  const pane = page.getByRole('region', { name: 'Reading pane' });
  for (const [size, whole] of [[400, true], [600, false]] as const) {
    const subject = `${size} KiB of style ${run}`;
    const rule = 'td, .c { color: rgb(10, 20, 30); padding: 1px }\r\n';
    const style = `<style>${rule.repeat((size << 10) / rule.length)}</style><style>.note { display: none }</style>`;
    await deliver(account, subject, `<html><head>${style}</head><body><p class="c">Hello</p><p class="note">Note</p></body></html>`, ['MIME-Version: 1.0', 'Content-Type: text/html']);
    await arrived(account, 'INBOX', subject);
    await page.getByRole('link', { name: subject }).click();
    await expect(pane.getByRole('heading')).toHaveText(subject);
    const body = pane.frameLocator('iframe');
    await expect(body.getByText('Hello')).toHaveCSS('padding-top', '1px');
    await expect(body.getByText('Note')).toBeVisible({ visible: !whole });
  }
});

// Dovecot tells 10,000 parts apart. A draft with more was saved, and then lost files.
test('a draft with more files than Dovecot tells apart is refused and the saved one stays', async ({ page, baseURL }) => {
  test.setTimeout(90_000);
  const account = 'deep@example.test';
  const subject = `Many files ${Date.now()}`;
  const files = (n: number) => Array.from({ length: n }, (_, i) => ({ name: `f${i + 1}`, type: 'text/plain', data: Buffer.from(`file ${i + 1}`).toString('base64') }));
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  const post = (path: string, data: object) => page.request.post(path, { headers: { Origin: baseURL! }, data });
  const draft = { subject, text: 'Hello', to: [{ name: '', email: account }], cc: [], bcc: [] };

  // The most there can be: the last file is whole, and the draft opens again.
  const saved = (await (await post('/api/drafts', { ...draft, attachments: files(9_995) })).json()) as Draft;
  expect(await contents(page, saved.attachments.slice(-1))).toEqual([['f9995', 'file 9995']]);
  expect((await open(page, 'draft', 'Drafts', String(saved.uid))).attachments).toHaveLength(9_995);

  for (const path of ['/api/drafts', '/api/send']) {
    const answer = await post(path, { ...draft, uid: saved.uid, attachments: files(9_996) });
    expect(answer.status(), path).toBe(422);
    expect(await answer.json()).toEqual({ error: 'too_many_files' });
  }
  expect(await arrived(account, 'Drafts', subject)).toBe(String(saved.uid));
  await post('/api/drafts/discard', { uid: saved.uid });

  // What the person sees.
  await page.route('**/api/drafts', (route) => route.fulfill({ status: 422, json: { error: 'too_many_files' } }));
  await page.getByRole('button', { name: 'Compose', exact: true }).click();
  await page.getByRole('textbox', { name: 'Subject' }).fill(subject);
  await expect(page.getByRole('status').filter({ hasText: 'This message has too many files to be saved or sent. Remove some of them.' })).toBeVisible();
});

type Part = { folder?: string; uid?: number; part?: string; name: string };
type Draft = { uid?: number; messageId?: string; subject: string; text: string; html?: string; to: { name: string; email: string }[]; attachments: Part[] };

const names = (parts: Part[]) => parts.map((p) => p.name);

/** The UID of the one message with subject in its Subject, in a folder, once it is there. */
async function arrived(account: string, folder: string, subject: string): Promise<string> {
  let uid: string | undefined;
  await expect
    .poll(async () => {
      uid = /^\* SEARCH (\d+)\s*$/m.exec(await imap(account, [`SELECT ${folder}`, `UID SEARCH HEADER SUBJECT "${subject}"`]))?.[1];
      return uid;
    }, { timeout: 30_000 })
    .toBeTruthy();
  return uid!;
}

async function open(page: Page, mode: string, folder: string, uid: string): Promise<Draft> {
  const answer = await page.request.get(`/api/compose?mode=${mode}&folder=${folder}&uid=${uid}`);
  expect(answer.status(), `${mode} ${uid}`).toBe(200);
  return ((await answer.json()) as { draft: Draft }).draft;
}

async function save(page: Page, origin: string, draft: Draft): Promise<Draft> {
  const answer = await page.request.post('/api/drafts', { headers: { Origin: origin }, data: draft });
  expect(answer.status(), draft.subject).toBe(200);
  return { ...draft, ...((await answer.json()) as Partial<Draft>) };
}

/** The name and content of each part, as downloaded. */
async function contents(page: Page, parts: Part[]): Promise<[string, string][]> {
  const out: [string, string][] = [];
  for (const p of parts) {
    const answer = await page.request.get(`/api/attachment?folder=${p.folder}&uid=${p.uid}&part=${p.part}`);
    expect(answer.status(), p.name).toBe(200);
    out.push([p.name, (await answer.body()).toString('utf8')]);
  }
  return out;
}

const file = (name: string, content: string) =>
  `Content-Type: application/pdf; name=${name}\r\nContent-Disposition: attachment; filename=${name}\r\n` +
  `Content-Transfer-Encoding: base64\r\n\r\n${Buffer.from(content).toString('base64')}\r\n`;
const text = 'Content-Type: text/plain\r\n\r\nHello\r\n';
const [a, b] = [file('a.pdf', 'The first file.'), file('b.pdf', 'The second file.')];

// Malformed mail Postbox and Dovecot used to take apart at different places: a forward, or a draft
// saved again, had a file missing or with another's content, and saving the draft deleted the
// original. Every file is now carried as Dovecot serves it.
test('files of malformed mail keep their names and contents when forwarded, saved and sent', async ({ page, baseURL }) => {
  test.setTimeout(90_000);
  const account = 'writer@example.test';
  const run = Date.now();
  const shapes: Record<string, [type: string, body: string]> = {
    'Comment in the type': ['Multipart/Mixed (note); boundary=b', `--b\r\n${text}--b\r\n${a}--b\r\n${b}--b--`],
    'Comment in an inner type': [
      'multipart/mixed; boundary=b',
      `--b\r\n${text}--b\r\nContent-Type: Multipart/Mixed (note); boundary=i\r\n\r\n--i\r\n${a}--i--\r\n--b\r\n${b}--b--`,
    ],
    'Boundary starting another': [
      'multipart/mixed; boundary=b',
      `--b\r\n${text}--b\r\nContent-Type: multipart/mixed; boundary="b--"\r\n\r\n--b--\r\n${a}--b----\r\n--b\r\n${b}--b--`,
    ],
  };
  const want = [
    ['a.pdf', 'The first file.'],
    ['b.pdf', 'The second file.'],
  ];
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  const sent: string[] = [];
  for (const [shape, [type, body]] of Object.entries(shapes)) {
    const subject = `${shape} ${run}`;
    await deliver(account, subject, body, ['MIME-Version: 1.0', `Content-Type: ${type}`]);
    const uid = await arrived(account, 'INBOX', subject);
    await imap(account, ['SELECT INBOX', `UID COPY ${uid} Drafts`]);
    for (const [mode, folder, original] of [
      ['draft', 'Drafts', await arrived(account, 'Drafts', subject)],
      ['forward', 'INBOX', uid],
    ] as const) {
      const draft = await open(page, mode, folder, original);
      expect(names(draft.attachments), `${subject}, ${mode}`).toEqual(['a.pdf', 'b.pdf']);
      const copy = await save(page, baseURL!, { ...draft, to: [{ name: '', email: account }], subject: `${mode}: ${subject}` });
      expect(await contents(page, copy.attachments), `${subject}, ${mode}`).toEqual(want);
      const answer = await page.request.post('/api/send', { headers: { Origin: baseURL! }, data: copy });
      expect(answer.status(), `${subject}, ${mode}`).toBe(200);
      sent.push(copy.subject);
    }
  }
  for (const subject of sent) {
    const uid = Number(await arrived(account, 'INBOX', subject));
    const conversation = (await (await page.request.get(`/api/conversation?folder=INBOX&id=${uid}`)).json()) as {
      messages: { folder: string; uid: number; attachments: Part[] }[];
    };
    const { folder, attachments } = conversation.messages.find((m) => m.folder === 'INBOX' && m.uid === uid)!;
    expect(await contents(page, attachments.map((p) => ({ ...p, folder, uid }))), subject).toEqual(want);
  }
});

// Mail Dovecot serves without one of its files, or with one emptied or cut: it is not opened as a
// forward or a draft, the person is told, and the original stays. A reply still works.
test('mail whose files cannot be told apart is not forwarded or opened as a draft', async ({ page }) => {
  test.setTimeout(90_000);
  const account = 'deep@example.test';
  const run = Date.now();
  const shapes: Record<string, string> = {
    'File after the last line': `--b\r\n${text}--b\r\n${a}--b--\r\n--b\r\n${b}--b--`,
    'File before the first line': `--bx\r\n${a}--b\r\n${text}--b\r\n${b}--b--`,
    'Line starting as the boundary': `--b\r\n${text.replace('Hello', 'Hello\r\n--bee\r\nthere')}--b\r\n${a}--b--`,
    'No empty line after a header': `--b\r\n${text}--b\r\n${a.replace('\r\n\r\n', '\r\n')}--b\r\n${b}--b--`,
    'Another boundary': `--c\r\n${text}--c\r\n${a}--c--`,
    'Damaged file': `--b\r\n${text}--b\r\n${a.replace(/=*\r\n$/, '!\r\n')}--b--`,
    'No parts, then one': `--b--\r\n--b\r\n${a}`,
  };
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  for (const [shape, body] of Object.entries(shapes)) {
    const subject = `${shape} ${run}`;
    await deliver(account, subject, body, ['MIME-Version: 1.0', 'Content-Type: multipart/mixed; boundary=b']);
    const uid = await arrived(account, 'INBOX', subject);
    await imap(account, ['SELECT INBOX', `UID COPY ${uid} Drafts`]);
    const draft = await arrived(account, 'Drafts', subject);
    for (const query of [`forward&folder=INBOX&uid=${uid}`, `draft&uid=${draft}`]) {
      const answer = await page.request.get(`/api/compose?mode=${query}`);
      expect(answer.status(), `${subject}, ${query}`).toBe(422);
      expect(await answer.json()).toEqual({ error: 'parts_unclear' });
    }
    expect((await page.request.get(`/api/compose?mode=reply&folder=INBOX&uid=${uid}`)).status(), subject).toBe(200);
    expect(await arrived(account, 'Drafts', subject)).toBe(draft);
  }

  // What the person sees.
  const subject = `File after the last line ${run}`;
  await page.getByRole('link', { name: subject }).click();
  const pane = page.getByRole('region', { name: 'Reading pane' });
  await pane.getByRole('button', { name: 'Forward' }).click();
  const notice = page.getByRole('status');
  await expect(notice.filter({ hasText: "This message can't be forwarded: parts of it can't be read reliably." })).toBeVisible();
  await page.getByRole('navigation', { name: 'Folders' }).getByRole('button', { name: /^Drafts/ }).click();
  await page.getByRole('link', { name: subject }).click();
  await expect(notice.filter({ hasText: "This draft can't be opened: parts of it can't be read reliably." })).toBeVisible();
  await expect(page.getByRole('region', { name: subject })).toHaveCount(0);
});

// A Content-ID alone does not put a file in the body: one the body does not show is listed, and
// stays when the draft is edited.
test('a file the body of a draft does not show is listed and kept', async ({ page }) => {
  const account = 'deep@example.test';
  const subject = `Unseen file ${Date.now()}`;
  const png = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==';
  const image = (name: string, id: string) => `Content-Type: image/png; name=${name}\r\nContent-ID: <${id}>\r\nContent-Transfer-Encoding: base64\r\n\r\n${png}\r\n`;
  const html = 'Content-Type: text/html\r\n\r\n<p>Hello cid:unseen@x</p><img src="cid:dot%40x"><img src="cid:two%40x"><p>End</p>\r\n';
  const unseen = a.replace('\r\n\r\n', '\r\nContent-ID: <unseen@x>\r\n\r\n').replace(/Content-Disposition: [^\r]*\r\n/, '');
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  await deliver(account, subject, `--b\r\n${html}--b\r\n${image('dot.png', 'dot@x')}--b\r\n${image('two.png', 'two%40x')}--b\r\n${unseen}--b--`, ['MIME-Version: 1.0', 'Content-Type: multipart/related; boundary=b']);
  await imap(account, ['SELECT INBOX', `UID COPY ${await arrived(account, 'INBOX', subject)} Drafts`]);
  const before = await arrived(account, 'Drafts', subject);

  await page.getByRole('navigation', { name: 'Folders' }).getByRole('button', { name: /^Drafts/ }).click();
  await page.getByRole('link', { name: subject }).click();
  const composer = page.getByRole('region', { name: subject });
  await expect(composer.getByText('a.pdf')).toBeVisible();
  await expect(composer.getByText(/(dot|two)\.png/)).toHaveCount(0);
  await composer.getByRole('textbox', { name: 'Message' }).press('End');
  await page.keyboard.type(' and more');
  await expect(async () => expect(await arrived(account, 'Drafts', subject)).not.toBe(before)).toPass({ timeout: 20_000 });
  const saved = await open(page, 'draft', 'Drafts', await arrived(account, 'Drafts', subject));
  expect(names(saved.attachments).sort()).toEqual(['a.pdf', 'dot.png', 'two.png']);
  expect(saved.html).toContain('cid:dot%40x');
  expect(saved.html).toContain('cid:two%40x');

  // The editor waits for the image. Changing to plain text before it has loaded keeps the body.
  let release = () => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  await page.route('**/api/attachment?**', async (route) => {
    await held;
    await route.continue();
  });
  await page.reload();
  await page.getByRole('link', { name: subject }).click();
  await composer.getByRole('button', { name: 'Plain text' }).click();
  await expect(composer.getByRole('textbox', { name: 'Message' })).toHaveValue(/Hello cid:unseen@x/);
  release();
});

// Text beside the message was lost: a saved draft kept one of the two, a forward quoted the other.
test('text that is not the message travels as a file', async ({ page, baseURL }) => {
  const account = 'writer@example.test';
  const subject = `Text beside HTML ${Date.now()}`;
  const body =
    '--b\r\nContent-Type: text/html\r\n\r\n<p>The message</p>\r\n' +
    '--b\r\nContent-Type: text/plain; charset=iso-8859-1; name="my notes.txt"\r\nContent-Disposition: inline; filename=my notes.txt\r\n\r\nThe notes\r\n' +
    '--b\r\nContent-Type: text/plain; charset=iso-8859-1\r\n\r\nThe footer\r\n--b--';
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  await deliver(account, subject, body, ['MIME-Version: 1.0', 'Content-Type: multipart/mixed; boundary=b']);
  const uid = await arrived(account, 'INBOX', subject);
  await imap(account, ['SELECT INBOX', `UID COPY ${uid} Drafts`]);
  for (const [mode, folder, original] of [
    ['draft', 'Drafts', await arrived(account, 'Drafts', subject)],
    ['forward', 'INBOX', uid],
  ] as const) {
    const draft = await open(page, mode, folder, original);
    expect(draft.text, mode).toContain('The message');
    const saved = await save(page, baseURL!, { ...draft, subject: `${mode}: ${subject}` });
    expect(await contents(page, saved.attachments), mode).toEqual([
      ['my notes.txt', 'The notes'],
      ['attachment', 'The footer'],
    ]);
  }
});

// Structures the IMAP library could not parse: one such message made the whole Inbox fail to load,
// so it could not even be deleted from Postbox.
test('mail with an unusual structure leaves the Inbox working, and can be read, answered and deleted', async ({ page, baseURL }) => {
  test.setTimeout(90_000);
  const account = 'deep@example.test';
  const run = Date.now();
  const attached = 'Subject: The message inside\r\n\r\nInside';
  const shapes: Record<string, { headers: string[]; body: string; files: string[]; text?: string }> = {
    'International message attached': {
      headers: ['Content-Type: multipart/mixed; boundary=b'],
      body: `--b\r\n${text}--b\r\nContent-Type: message/global\r\n\r\n${attached}\r\n--b--`,
      files: ['attachment'],
      text: 'Hello',
    },
    'International message alone': { headers: ['Content-Type: message/global'], body: attached, files: ['attachment'] },
    'Parameter without a name': {
      headers: ['Content-Type: multipart/mixed; boundary=b; =x'],
      body: `--b\r\n${text.replace('plain', 'plain; =x')}--b\r\n${a.replace('attachment;', 'attachment; =x;')}--b--`,
      files: ['a.pdf'],
      text: 'Hello',
    },
  };
  await deliver(account, `Ordinary ${run}`, 'Hello');
  await arrived(account, 'INBOX', `Ordinary ${run}`);
  for (const [shape, { headers, body }] of Object.entries(shapes)) {
    await deliver(account, `${shape} ${run}`, body, ['MIME-Version: 1.0', ...headers]);
    await arrived(account, 'INBOX', `${shape} ${run}`);
  }

  await signIn(page, account, seedPassword());
  await expectInbox(page);
  await expect(page.getByRole('link', { name: `Ordinary ${run}` })).toBeVisible();
  const search = await page.request.get(`/api/search?folder=INBOX&q=${run}`);
  expect(((await search.json()) as { messages: unknown[] }).messages).toHaveLength(1 + Object.keys(shapes).length);
  const pane = page.getByRole('region', { name: 'Reading pane' });
  for (const [shape, { files, text }] of Object.entries(shapes)) {
    const subject = `${shape} ${run}`;
    const uid = await arrived(account, 'INBOX', subject);
    await page.getByRole('link', { name: subject }).click();
    await expect(pane.getByRole('heading')).toHaveText(subject);
    if (text) await expect(pane.frameLocator('iframe').getByText(text)).toBeVisible();
    else await expect(pane.getByText('This message has no content.')).toBeVisible();
    const { messages } = (await (await page.request.get(`/api/conversation?folder=INBOX&id=${uid}`)).json()) as {
      messages: { attachments: Part[] }[];
    };
    expect(names(messages[0]!.attachments), subject).toEqual(files);
    const [[, content] = []] = await contents(page, messages[0]!.attachments.map((p) => ({ ...p, folder: 'INBOX', uid: Number(uid) })));
    expect(content?.trimEnd(), subject).toBe(files[0] === 'a.pdf' ? 'The first file.' : attached);

    await imap(account, ['SELECT INBOX', `UID COPY ${uid} Drafts`]);
    for (const [mode, folder, original] of [
      ['draft', 'Drafts', await arrived(account, 'Drafts', subject)],
      ['forward', 'INBOX', uid],
    ] as const) {
      const copy = await save(page, baseURL!, await open(page, mode, folder, original));
      const kept = await contents(page, copy.attachments);
      expect(kept.map(([name, c]) => [name, c.trimEnd()]), `${subject}, ${mode}`).toEqual([[files[0], content?.trimEnd()]]);
    }
    const reply = await save(page, baseURL!, await open(page, 'reply', 'INBOX', uid));
    expect(reply.to.map((p) => p.email), subject).toEqual(['outside@example.org']);
    if (text) expect(reply.text, subject).toContain(text);

    await pane.getByRole('button', { name: 'Delete', exact: true }).click();
    await expect(page.getByRole('link', { name: subject })).toHaveCount(0);
    await arrived(account, 'Trash', subject);
  }
  await expect(page.getByRole('link', { name: `Ordinary ${run}` })).toBeVisible();
});

// Dovecot gives no structure Postbox cannot read, as far as is known, so this one is made up.
test('a message whose structure cannot be read says so', async ({ page }) => {
  const account = 'deep@example.test';
  const subject = `Unreadable ${Date.now()}`;
  await deliver(account, subject, 'Hello');
  await arrived(account, 'INBOX', subject);
  await page.route('**/api/conversation?**', async (route) => {
    const answer = await route.fetch();
    const { messages } = (await answer.json()) as { messages: Record<string, unknown>[] };
    await route.fulfill({ response: answer, json: { messages: messages.map((m) => ({ ...m, unreadable: true, hasBody: false, body: undefined })) } });
  });
  await signIn(page, account, seedPassword());
  await page.getByRole('link', { name: subject }).click();
  const pane = page.getByRole('region', { name: 'Reading pane' });
  await expect(pane.getByText("This message couldn't be loaded.")).toBeVisible();
  await expect(pane.getByText('This message has no content.')).toHaveCount(0);
  await expect(pane.getByRole('button', { name: 'Delete', exact: true })).toBeVisible();
});
