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
// it to reply or forward used to read every level, for 6 s or more each time; Postbox now goes 100
// levels down, as Dovecot does, so both open at once. The forward lists the part the reading pane lists, but a
// message that deep cannot be taken apart with certainty, so a forward or draft with its
// attachments is refused, saying why, and the draft it came from stays.
test('a message nested 16,000 parts deep opens at once, and its attachments are refused', async ({ page, baseURL }) => {
  const account = 'deep@example.test';
  const subject = 'Nested 16,000 parts deep';
  const refusal = "This draft can't be saved or sent: it has attachments from a message nested too deeply.";
  const depth = 16_000;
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
  const only = async (folder: string) =>
    /^\* SEARCH (\d+)\s*$/m.exec(await imap(account, [`SELECT ${folder}`, `UID SEARCH SUBJECT "${subject}"`]))?.[1];
  const uid = await only('INBOX');
  expect(uid).toBeTruthy();

  await signIn(page, account, seedPassword());
  await expectInbox(page);
  type Part = { name: string; type: string };
  const listed = (list: Part[]) => list.map(({ name, type }) => ({ name, type }));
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
  expect(listed(draft.attachments)).toEqual([{ name: 'attachment', type: 'application/octet-stream' }]);
  expect(listed(draft.attachments)).toEqual(listed(messages[0]!.attachments));

  // The message as a draft: neither saved again nor sent, and still there.
  await imap(account, ['SELECT INBOX', `UID COPY ${uid} Drafts`]);
  const at = await only('Drafts');
  const reopened = (await (await page.request.get(`/api/compose?mode=draft&uid=${at}`)).json()) as { draft: { attachments: Part[] } };
  expect(listed(reopened.draft.attachments)).toEqual(listed(draft.attachments));
  for (const path of ['/api/drafts', '/api/send']) {
    const data = { ...reopened.draft, to: [{ name: '', email: account }] };
    const answer = await page.request.post(path, { headers: { Origin: baseURL! }, data });
    expect(answer.status(), path).toBe(422);
    expect(await answer.json(), path).toEqual({ error: 'nested_too_deep' });
  }
  expect(await only('Drafts')).toBe(at);

  // What the person sees, for a forward: the refusal, until the attachment is removed.
  await page.getByRole('link', { name: subject }).click();
  await page.getByRole('region', { name: 'Reading pane' }).getByRole('button', { name: 'Forward' }).click();
  const composer = page.getByRole('region', { name: `Fwd: ${subject}` });
  await composer.getByLabel('To', { exact: true }).fill(account);
  await expect(composer.getByRole('alert')).toHaveText(refusal);
  await composer.getByRole('button', { name: 'Send' }).click();
  await expect(composer.getByRole('alert')).toHaveText(refusal);
  await composer.getByRole('button', { name: 'Remove attachment' }).click();
  await expect(composer.getByText('Draft saved')).toBeVisible();
  await expect(composer.getByRole('alert')).toHaveCount(0);
  await composer.getByRole('button', { name: 'Discard' }).click();
  await expect(composer).toHaveCount(0);

  // Another composer opening in its place saves it first; the refusal then shows as a notice.
  await page.getByRole('region', { name: 'Reading pane' }).getByRole('button', { name: 'Forward' }).click();
  await composer.getByLabel('To', { exact: true }).fill(account);
  await page.getByRole('button', { name: 'Compose', exact: true }).click();
  await expect(page.getByRole('region', { name: 'New message' })).toBeVisible();
  await expect(page.getByRole('status').filter({ hasText: refusal })).toBeVisible();
});
