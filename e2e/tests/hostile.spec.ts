import { expect, test } from '@playwright/test';
import { deliver, expectInbox, fromIP, imap, seedPassword, signIn, subjectsIn } from '../helpers';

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

// A message nested 16,000 multiparts deep (1.1 MB), delivered as mail from outside is. Opening
// it to reply or forward read it for over half a minute; Postbox now takes it apart as Dovecot
// does, 100 levels down, so both open at once. The forward carries the part the reading pane
// lists, which holds everything below, and a draft saved from it still does.
test('a message nested 16,000 parts deep opens for reply and forward at once', async ({ page, baseURL }) => {
  const account = 'deep@example.test';
  const subject = 'Nested 16,000 parts deep';
  const depth = 16_000;
  // No boundary may start with another: Dovecot would take the longer for both.
  const boundary = (i: number) => `b${String(i).padStart(5, '0')}`;
  const lines: string[] = [];
  for (let i = 1; i < depth; i++) lines.push(`--${boundary(i - 1)}\r\nContent-Type: multipart/mixed; boundary=${boundary(i)}\r\n`);
  lines.push(
    `--${boundary(depth - 1)}\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=x.pdf\r\n` +
      'Content-Transfer-Encoding: base64\r\n\r\nSGVsbG8=',
  );
  for (let i = depth - 1; i >= 0; i--) lines.push(`--${boundary(i)}--`);
  await deliver(account, subject, lines.join('\r\n'), ['MIME-Version: 1.0', `Content-Type: multipart/mixed; boundary=${boundary(0)}`]);
  await expect.poll(() => subjectsIn(account, 'INBOX')).toContain(subject);
  const uid = /^\* SEARCH (?:\d+ )*(\d+)/m.exec(await imap(account, ['SELECT INBOX', `UID SEARCH SUBJECT "${subject}"`]))?.[1];
  expect(uid).toBeTruthy();

  await signIn(page, account, seedPassword());
  await expectInbox(page);
  type Part = { part: string; name: string; type: string; size: number };
  const listed = (list: Part[]) => list.map(({ part, name, type }) => ({ part, name, type }));
  const started = Date.now();
  const reply = await page.request.get(`/api/compose?mode=reply&folder=INBOX&uid=${uid}`);
  expect(reply.status()).toBe(200);
  const forward = await page.request.get(`/api/compose?mode=forward&folder=INBOX&uid=${uid}`);
  expect(forward.status()).toBe(200);
  expect(Date.now() - started).toBeLessThan(10_000);

  const { draft } = (await forward.json()) as { draft: { attachments: Part[] } };
  const { messages } = (await (await page.request.get(`/api/conversation?folder=INBOX&id=${uid}`)).json()) as {
    messages: { attachments: Part[] }[];
  };
  const deepest = Array(99).fill('1').join('.');
  expect(listed(messages[0]!.attachments)).toEqual([{ part: deepest, name: 'attachment', type: 'application/octet-stream' }]);
  expect(listed(draft.attachments)).toEqual(listed(messages[0]!.attachments));

  // Saved, reopened and saved again, the draft still holds the PDF below the last level.
  let content: unknown = draft;
  for (let i = 0; i < 2; i++) {
    const saved = await page.request.post('/api/drafts', { headers: { Origin: baseURL! }, data: content });
    expect(saved.status(), await saved.text()).toBe(200);
    const { uid: at } = (await saved.json()) as { uid: number };
    const reopened = (await (await page.request.get(`/api/compose?mode=draft&uid=${at}`)).json()) as { draft: { attachments: Part[] } };
    const [file, ...more] = reopened.draft.attachments;
    expect(more).toEqual([]);
    expect(file!.size).toBe(draft.attachments[0]!.size);
    const download = await page.request.get(`/api/attachment?folder=Drafts&uid=${at}&part=${file!.part}`);
    const text = await download.text();
    expect(text.length).toBe(file!.size);
    expect(text).toContain('filename=x.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nSGVsbG8=');
    content = reopened.draft;
  }
});
