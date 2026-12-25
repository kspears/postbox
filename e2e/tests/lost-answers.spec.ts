import { expect, test, type Locator, type Page, type Route } from '@playwright/test';
import { expectInbox, fetchBySubject, fromIP, seedPassword, signIn, subjectsIn, writeMessage } from '../helpers';

// A save or send that did its work on the server and then failed, or whose answer never came.
test.use(fromIP('203.0.113.141'));

const writer = 'writer@example.test';
const failed = "Couldn't do that. Try again.";

async function count(account: string, folder: string, subject: string): Promise<number> {
  return ((await subjectsIn(account, folder)) ?? []).filter((s) => s === subject).length;
}

/** A composer with a message to Bob, saved in Drafts with a file attached. */
async function draftWithFile(page: Page, subject: string): Promise<Locator> {
  await signIn(page, writer, seedPassword());
  await expectInbox(page);
  const composer = await writeMessage(page, 'bob@example.test', subject, 'Bring this.');
  await composer.locator('input[type=file]').setInputFiles({ name: 'notes.txt', mimeType: 'text/plain', buffer: Buffer.from('the ladder') });
  await expectOneDraft(subject, 'Bring this.');
  // Until the composer knows it, too, and has nothing left to save.
  await expect(composer.getByText('Draft saved')).toBeVisible();
  return composer;
}

/** Waits until Drafts holds one copy of the draft, with text in its body and its file. */
async function expectOneDraft(subject: string, text: string, file = true): Promise<void> {
  await expect(async () => {
    expect(await count(writer, 'Drafts', subject)).toBe(1);
    const raw = await fetchBySubject(writer, 'Drafts', subject, 'BODY.PEEK[]');
    expect(raw).toContain(text);
    if (file) expect(raw).toContain(Buffer.from('the ladder').toString('base64'));
  }).toPass({ timeout: 15_000 });
}

async function typeMore(composer: Locator, text: string): Promise<void> {
  await composer.getByLabel('Message').press('End');
  await composer.page().keyboard.type(text);
}

/** The server does what was asked, and the browser gets no answer. */
async function loseAnswer(route: Route): Promise<void> {
  expect((await route.fetch()).status()).toBe(200);
  await route.abort('connectionreset');
}

/** As loseAnswer, but the connection breaks partway through the answer. */
async function cutAnswer(route: Route): Promise<void> {
  const response = await route.fetch();
  expect(response.status()).toBe(200);
  await route.fulfill({ status: 200, contentType: 'application/json', body: (await response.text()).slice(0, 10) });
}

test('a draft with a file still saves and sends after a send that failed late', async ({ page, baseURL }) => {
  const subject = `Late failure ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  // The server replaces the draft, then fails.
  await page.route('**/api/send', async (route) => {
    expect((await route.fetch({ url: `${baseURL}/api/drafts` })).status()).toBe(200);
    await route.fulfill({ status: 500, json: { error: 'internal' } });
  }, { times: 1 });
  await composer.getByRole('button', { name: 'Send' }).click();
  await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible();

  await typeMore(composer, ' And gloves.');
  await expectOneDraft(subject, 'And gloves.');
  // By keyboard: the notice covers the button.
  await composer.getByRole('button', { name: 'Send' }).press('Enter');
  await expect(page.getByRole('status').filter({ hasText: 'Sent.' })).toBeVisible({ timeout: 20_000 });
  expect(await count('bob@example.test', 'INBOX', subject)).toBe(1);
  expect(await count(writer, 'Drafts', subject)).toBe(0);
});

for (const [how, answer] of [['never comes', loseAnswer], ['is cut off', cutAnswer]] as const) {
  test(`a draft with a file still saves after a save whose answer ${how}`, async ({ page }) => {
    const subject = `Lost save ${Date.now()}`;
    const composer = await draftWithFile(page, subject);
    await page.route('**/api/drafts', answer, { times: 1 });
    await typeMore(composer, ' And gloves.');
    await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible({ timeout: 10_000 });

    await typeMore(composer, ' And a rope.');
    await expectOneDraft(subject, 'And gloves. And a rope.');
    await composer.getByRole('button', { name: 'Close' }).click();
    await expect(composer).toBeHidden();
    await expectOneDraft(subject, 'And gloves. And a rope.');
  });

  test(`a message is sent once when the answer to its send ${how}`, async ({ page }) => {
    const subject = `Lost send ${Date.now()}`;
    await signIn(page, writer, seedPassword());
    await expectInbox(page);
    const composer = await writeMessage(page, 'bob@example.test', subject, 'Once only.');
    await page.route('**/api/send', answer, { times: 1 });
    await composer.getByRole('button', { name: 'Send' }).click();
    await expect(page.getByRole('status').filter({ hasText: 'Sending…' })).toBeVisible();
    await expect(composer).toBeHidden();
    await expect(page.getByRole('status').filter({ hasText: 'Sent.' })).toBeVisible({ timeout: 20_000 });
    expect(await count('bob@example.test', 'INBOX', subject)).toBe(1);
    expect(await count(writer, 'Drafts', subject)).toBe(0);
  });
}

test('the first save of a new message leaves one draft when its answer is lost', async ({ page }) => {
  const subject = `Lost first save ${Date.now()}`;
  await signIn(page, writer, seedPassword());
  await expectInbox(page);
  await page.route('**/api/drafts', loseAnswer, { times: 1 });
  const composer = await writeMessage(page, 'bob@example.test', subject, 'Bring this.');
  await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible({ timeout: 10_000 });
  await typeMore(composer, ' And gloves.');
  await expectOneDraft(subject, 'And gloves.', false);
});

test('a message cannot be changed until it is known whether it was sent', async ({ page }) => {
  const subject = `Unknown send ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  const body = composer.getByLabel('Message');
  // Postbox cannot be reached, and the message never got there.
  await page.route('**/api/send{,?**}', (route) => route.abort('connectionrefused'));
  await composer.getByRole('button', { name: 'Send' }).click();
  const checking = composer.getByRole('status').filter({ hasText: 'Checking' });
  await expect(checking).toHaveText("Can't reach Postbox. Checking whether this message was sent…");
  await expect(body).toHaveAttribute('contenteditable', 'false');
  await expect(composer.getByLabel('Subject')).not.toBeEditable();
  await expect(composer.getByRole('listbox')).toBeHidden();
  for (const name of ['Send', 'Close', 'Discard', 'Attach']) await expect(composer.getByRole('button', { name, exact: true })).toBeDisabled();

  await page.unroute('**/api/send{,?**}');
  await expect(checking).toBeHidden({ timeout: 10_000 });
  await expect(body).toHaveAttribute('contenteditable', 'true');
  await typeMore(composer, ' And gloves.');
  await expectOneDraft(subject, 'And gloves.');
  await composer.getByRole('button', { name: 'Send' }).press('Enter');
  await expect(page.getByRole('status').filter({ hasText: 'Sent.' })).toBeVisible({ timeout: 20_000 });
  expect(await count('bob@example.test', 'INBOX', subject)).toBe(1);
});

test('a lost save does not remove the copy another tab saved of the same draft', async ({ page, context }) => {
  const subject = `Two tabs ${Date.now()}`;
  await signIn(page, writer, seedPassword());
  await expectInbox(page);
  const first = await writeMessage(page, 'bob@example.test', subject, 'Bring this.');
  await first.getByRole('button', { name: 'Close' }).click();
  await expect(first).toBeHidden();
  const open = async (tab: Page) => {
    await tab.goto('/');
    await tab.getByRole('navigation', { name: 'Folders' }).getByRole('button', { name: /^Drafts/ }).click();
    await tab.getByRole('region', { name: 'Conversations' }).getByRole('listitem').filter({ hasText: subject }).getByRole('link').click();
    const composer = tab.getByRole('region', { name: subject });
    await expect(composer.getByLabel('Message')).toContainText('Bring this.');
    return composer;
  };
  const other = await context.newPage();
  const [mine, theirs] = [await open(page), await open(other)];

  await page.route('**/api/drafts', loseAnswer, { times: 1 });
  await typeMore(mine, ' And gloves.');
  await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible({ timeout: 10_000 });
  await typeMore(theirs, ' And a map.');
  await expect(theirs.getByText('Draft saved')).toBeVisible({ timeout: 10_000 });
  await typeMore(mine, ' And a rope.');
  await expect(mine.getByText('Draft saved')).toBeVisible({ timeout: 10_000 });
  expect(await count(writer, 'Drafts', subject)).toBe(2);
});

/** Holds requests to url until the returned function is called. */
async function hold(page: Page, url: string): Promise<{ asked: Promise<unknown>; release: () => void }> {
  let release = () => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  const asked = page.waitForRequest(url);
  await page.route(url, async (route) => {
    await held;
    await route.continue();
  });
  return { asked, release };
}

test('opening another composer while a lost save is being looked up keeps the text typed since', async ({ page }) => {
  const subject = `Closed while looking ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  await page.route('**/api/drafts', loseAnswer, { times: 1 });
  await typeMore(composer, ' And gloves.');
  await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible({ timeout: 10_000 });
  const { asked, release } = await hold(page, '**/api/drafts/find');
  await typeMore(composer, ' And a rope.');
  await asked;
  await page.getByRole('button', { name: 'Compose', exact: true }).click();
  await expect(composer).toBeHidden();
  const saved = page.waitForResponse('**/api/drafts');
  release();
  await saved;
  await expectOneDraft(subject, 'And gloves. And a rope.');
});

test('a message is sent as it was when another composer opens while a lost save is being looked up', async ({ page }) => {
  const subject = `Sent while looking ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  await page.route('**/api/drafts', loseAnswer, { times: 1 });
  await typeMore(composer, ' And gloves.');
  await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible({ timeout: 10_000 });
  const { asked, release } = await hold(page, '**/api/drafts/find');
  await typeMore(composer, ' And a rope.');
  await composer.getByRole('button', { name: 'Send' }).press('Enter');
  await asked;
  await page.getByRole('button', { name: 'Compose', exact: true }).click();
  await expect(composer).toBeHidden();
  const sent = page.waitForResponse('**/api/send');
  release();
  expect((await sent).status()).toBe(200);
  await expect(page.getByRole('status').filter({ hasText: 'Sent.' })).toBeVisible({ timeout: 20_000 });
  // The other composer is still there.
  await expect(page.getByRole('region', { name: 'New message' })).toBeVisible();
  const raw = await fetchBySubject('bob@example.test', 'INBOX', subject, 'BODY.PEEK[]');
  expect(raw).toContain('Bring this. And gloves. And a rope.');
  expect(raw).toContain(Buffer.from('the ladder').toString('base64'));
  expect(await count(writer, 'Drafts', subject)).toBe(0);
});

test('text typed through several failed saves is kept when another composer opens', async ({ page }) => {
  const subject = `Outage ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  await page.route(/\/api\/drafts(\/find)?$/, (route) => route.abort('connectionrefused'));
  for (const text of [' And gloves.', ' And a rope.']) {
    const asked = page.waitForEvent('requestfailed', (r) => r.url().includes('/api/drafts'));
    await typeMore(composer, text);
    await asked;
  }
  await page.unroute(/\/api\/drafts(\/find)?$/);
  await page.getByRole('button', { name: 'Compose', exact: true }).click();
  await expect(composer).toBeHidden();
  await expectOneDraft(subject, 'And gloves. And a rope.');
});

test('a send found to have gone out offers no Undo', async ({ page }) => {
  const subject = `Found sent ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  await page.route('**/api/send', loseAnswer, { times: 1 });
  await page.route('**/api/send?**', (route) => route.abort('connectionrefused'));
  await composer.getByRole('button', { name: 'Send' }).click();
  await expect(composer.getByRole('status').filter({ hasText: 'Checking' })).toBeVisible();
  await expect.poll(() => count('bob@example.test', 'INBOX', subject), { timeout: 20_000 }).toBe(1);
  await page.unroute('**/api/send?**');
  await expect(composer).toBeHidden({ timeout: 10_000 });
  await expect(page.getByRole('button', { name: 'Undo' })).toBeHidden();
  await expect(page.getByRole('status').filter({ hasText: 'Sent.' })).toBeVisible({ timeout: 10_000 });
  expect(await count('bob@example.test', 'INBOX', subject)).toBe(1);
});

/** The server refuses the request before doing anything. */
async function refuse(route: Route): Promise<void> {
  await route.fulfill({ status: 500, json: { error: 'internal' } });
}

for (const [how, answer] of [['lost its answer', loseAnswer], ['stored nothing', refuse]] as const) {
  test(`opening another composer after a save that ${how} keeps the draft's text`, async ({ page }) => {
    const subject = `Closed after ${Date.now()}`;
    const composer = await draftWithFile(page, subject);
    await page.route('**/api/drafts', answer, { times: 1 });
    await typeMore(composer, ' And gloves.');
    await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible({ timeout: 10_000 });
    await page.getByRole('button', { name: 'Compose', exact: true }).click();
    await expect(composer).toBeHidden();
    await expectOneDraft(subject, 'And gloves.');
    // And it stays so once every request has been answered.
    await page.waitForLoadState('networkidle');
    await expectOneDraft(subject, 'And gloves.');
  });
}

test('opening another composer while a send is being checked keeps the text of a message that was not sent', async ({ page }) => {
  const subject = `Closed while checking ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  await page.route('**/api/send{,?**}', (route) => route.abort('connectionrefused'));
  await typeMore(composer, ' And gloves.');
  await composer.getByRole('button', { name: 'Send' }).click();
  await expect(composer.getByRole('status').filter({ hasText: 'Checking' })).toBeVisible();
  await page.getByRole('button', { name: 'Compose', exact: true }).click();
  await expect(composer).toBeHidden();
  await page.unroute('**/api/send{,?**}');
  await expectOneDraft(subject, 'And gloves.');
  await expect(page.getByRole('region', { name: 'New message' })).toBeVisible();
});

for (const mode of ['rich', 'plain'] as const) {
  const open = async (page: Page, subject: string): Promise<Locator> => {
    const composer = await draftWithFile(page, subject);
    if (mode === 'plain') {
      await composer.getByRole('button', { name: 'Plain text' }).click();
      await expect(composer.getByText('Draft saved')).toBeHidden();
      await expect(composer.getByText('Draft saved')).toBeVisible({ timeout: 10_000 });
    }
    return composer;
  };
  const replace = async (page: Page, composer: Locator): Promise<void> => {
    await page.getByRole('button', { name: 'Compose', exact: true }).click();
    await expect(composer).toBeHidden();
  };

  test(`${mode} text typed just before another composer opens is saved`, async ({ page }) => {
    const subject = `Just typed ${mode} ${Date.now()}`;
    const composer = await open(page, subject);
    await typeMore(composer, ' And gloves.');
    await replace(page, composer);
    await expectOneDraft(subject, 'Bring this. And gloves.');
  });

  test(`${mode} text typed while a save is under way is saved when another composer opens`, async ({ page }) => {
    const subject = `Typed during ${mode} ${Date.now()}`;
    const composer = await open(page, subject);
    const { asked, release } = await hold(page, '**/api/drafts');
    await typeMore(composer, ' And gloves.');
    await asked;
    await typeMore(composer, ' And a rope.');
    await replace(page, composer);
    release();
    await expectOneDraft(subject, 'Bring this. And gloves. And a rope.');
  });

  test(`${mode} text and the subject changed after a failed save are saved when another composer opens`, async ({ page }) => {
    const subject = `Changed after ${mode} ${Date.now()}`;
    const composer = await open(page, subject);
    await page.route('**/api/drafts', refuse, { times: 1 });
    await typeMore(composer, ' And gloves.');
    await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible({ timeout: 10_000 });
    await typeMore(composer, ' And a rope.');
    await composer.getByLabel('Subject').fill(`${subject} new`);
    await replace(page, composer);
    await expectOneDraft(`${subject} new`, 'Bring this. And gloves. And a rope.');
    expect(await count(writer, 'Drafts', subject)).toBe(0);
  });

  test(`${mode} text typed while a lost save is being looked up is saved when another composer opens`, async ({ page }) => {
    const subject = `Typed while looking ${mode} ${Date.now()}`;
    const composer = await open(page, subject);
    await page.route('**/api/drafts', loseAnswer, { times: 1 });
    await typeMore(composer, ' And gloves.');
    await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible({ timeout: 10_000 });
    const { asked, release } = await hold(page, '**/api/drafts/find');
    await typeMore(composer, ' And a rope.');
    await asked;
    await typeMore(composer, ' And a map.');
    await replace(page, composer);
    release();
    await expectOneDraft(subject, 'Bring this. And gloves. And a rope. And a map.');
  });

  for (const [how, answer] of [['loses its answer', loseAnswer], ['stores nothing', refuse]] as const) {
    test(`${mode} text is saved in the end when a save ${how} after another composer has opened`, async ({ page }) => {
      const subject = `Fails after ${mode} ${Date.now()}`;
      const composer = await open(page, subject);
      let release = (): void => {};
      const held = new Promise<void>((resolve) => (release = resolve));
      const asked = page.waitForRequest('**/api/drafts');
      await page.route('**/api/drafts', async (route) => {
        await held;
        await answer(route);
      }, { times: 1 });
      await typeMore(composer, ' And gloves.');
      await asked;
      await typeMore(composer, ' And a rope.');
      await replace(page, composer);
      release();
      await expectOneDraft(subject, 'Bring this. And gloves. And a rope.');
    });
  }
}

/** Whether leaving the page would ask first. */
async function asksToLeave(page: Page): Promise<boolean> {
  return page.evaluate(() => !dispatchEvent(new Event('beforeunload', { cancelable: true })));
}

test('a save that failed before a send does not save again over the message sent', async ({ page }) => {
  const subject = `Retry and send ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  let release = (): void => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  const asked = page.waitForRequest('**/api/drafts');
  await page.route('**/api/drafts', async (route) => {
    await held;
    await refuse(route);
  }, { times: 1 });
  await page.route('**/api/send', loseAnswer, { times: 1 });
  await page.route('**/api/send?**', (route) => route.abort('connectionrefused'));
  await typeMore(composer, ' And gloves.');
  await asked;
  await composer.getByRole('button', { name: 'Send' }).press('Enter');
  await page.getByRole('button', { name: 'Compose', exact: true }).click();
  await expect(composer).toBeHidden();
  let saves = 0;
  page.on('request', (r) => (saves += r.url().endsWith('/api/drafts') ? 1 : 0));
  release();
  // The first retry would come after five seconds, within the send's undo window.
  await page.waitForTimeout(8_000);
  await page.unroute('**/api/send?**');
  await expect.poll(() => count('bob@example.test', 'INBOX', subject), { timeout: 20_000 }).toBe(1);
  expect(await fetchBySubject('bob@example.test', 'INBOX', subject, 'BODY.PEEK[]')).toContain('Bring this. And gloves.');
  await expect.poll(() => count(writer, 'Drafts', subject)).toBe(0);
  expect(saves).toBe(0);
});

test('a half-typed recipient does not keep the text from being saved when another composer opens', async ({ page }) => {
  const subject = `Half typed ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  await composer.getByLabel('To', { exact: true }).fill('bob@example.test, car');
  await typeMore(composer, ' And gloves.');
  await page.getByRole('button', { name: 'Compose', exact: true }).click();
  await expect(composer).toBeHidden();
  await expect(page.getByRole('status').filter({ hasText: 'A draft was saved without “car”' })).toBeVisible();
  await expectOneDraft(subject, 'Bring this. And gloves.');
  expect(await fetchBySubject(writer, 'Drafts', subject, 'BODY.PEEK[]')).toMatch(/^To: .*bob@example\.test/m);
  await expect.poll(() => asksToLeave(page)).toBe(false);
});

test('leaving the page asks first until a save that failed after another composer opened has worked', async ({ page }) => {
  const subject = `Leaving ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  let release = (): void => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  const asked = page.waitForRequest('**/api/drafts');
  await page.route('**/api/drafts', async (route) => {
    await held;
    await refuse(route);
  }, { times: 1 });
  await typeMore(composer, ' And gloves.');
  await asked;
  await page.getByRole('button', { name: 'Compose', exact: true }).click();
  await expect(composer).toBeHidden();
  release();
  await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible();
  expect(await asksToLeave(page)).toBe(true);
  await expectOneDraft(subject, 'Bring this. And gloves.');
  await expect.poll(() => asksToLeave(page)).toBe(false);
});

test('a save refused for good after another composer opened is not tried again', async ({ page }) => {
  const subject = `Refused ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  let saves = 0;
  await page.route('**/api/drafts', async (route) => {
    saves++;
    await route.fulfill({ status: 400, json: { error: 'bad_request' } });
  });
  await typeMore(composer, ' And gloves.');
  await page.getByRole('button', { name: 'Compose', exact: true }).click();
  await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible();
  await page.waitForTimeout(7_000);
  expect(saves).toBe(1);
  expect(await asksToLeave(page)).toBe(false);
});

/** The draft's row in the Drafts folder, which it opens. */
async function draftRow(page: Page, subject: string): Promise<Locator> {
  await page.getByRole('navigation', { name: 'Folders' }).getByRole('button', { name: /^Drafts/ }).click();
  const row = page.getByRole('region', { name: 'Conversations' }).getByRole('listitem').filter({ hasText: subject });
  await expect(row).toBeVisible();
  return row;
}

for (const file of [true, false]) {
  const kind = file ? 'with a file' : 'without files';
  const start = async (page: Page, subject: string): Promise<Locator> => {
    const composer = await draftWithFile(page, subject);
    if (!file) {
      await composer.getByRole('button', { name: 'Remove notes.txt' }).click();
      await expect(composer.getByText('Draft saved')).toBeHidden();
      await expect(composer.getByText('Draft saved')).toBeVisible({ timeout: 10_000 });
    }
    return composer;
  };

  test(`a draft ${kind} opened from the copy that a lost save stored keeps its composer`, async ({ page }) => {
    const subject = `Lost and opened ${file} ${Date.now()}`;
    const composer = await start(page, subject);
    const row = await draftRow(page, subject);
    await page.route('**/api/drafts', loseAnswer, { times: 1 });
    // The list is loaded again once the save has failed, and shows the new copy.
    await typeMore(composer, ' And gloves.');
    await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible({ timeout: 10_000 });
    await page.waitForLoadState('networkidle');
    await typeMore(composer, ' And a map.');
    await row.getByRole('link').click();
    await expect(composer.getByLabel('Message')).toContainText('And a map.');
    await typeMore(composer, ' And a rope.');
    await expectOneDraft(subject, 'Bring this. And gloves. And a map. And a rope.', file);
  });

  test(`a draft ${kind} opened while its earlier composer still saves it opens as saved`, async ({ page }) => {
    const subject = `Opened early ${file} ${Date.now()}`;
    const composer = await start(page, subject);
    const row = await draftRow(page, subject);
    const { asked, release } = await hold(page, '**/api/drafts');
    await typeMore(composer, ' And gloves.');
    await page.getByRole('button', { name: 'Compose', exact: true }).click();
    await asked;
    await expect(composer).toBeHidden();
    await row.getByRole('link').click();
    await page.waitForTimeout(1_000);
    release();
    await expect(composer.getByLabel('Message')).toContainText('Bring this. And gloves.');
    await typeMore(composer, ' And a rope.');
    await expectOneDraft(subject, 'Bring this. And gloves. And a rope.', file);
  });
}

test('opening a draft whose composer is open keeps what it has not saved', async ({ page }) => {
  const subject = `Opened twice ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  const row = await draftRow(page, subject);
  await typeMore(composer, ' And gloves.');
  await row.getByRole('link').click();
  await expect(composer.getByLabel('Message')).toContainText('Bring this. And gloves.');
  await expectOneDraft(subject, 'Bring this. And gloves.');
  // The list still shows the copy that save replaced.
  await row.getByRole('link').click();
  await typeMore(composer, ' And a rope.');
  await expectOneDraft(subject, 'Bring this. And gloves. And a rope.');
  await expect(page.getByRole('status').filter({ hasText: failed })).toBeHidden();
});

test('text typed while Close waits for a save is saved', async ({ page }) => {
  const subject = `Closing ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  const { asked, release } = await hold(page, '**/api/drafts');
  await typeMore(composer, ' And gloves.');
  await composer.getByRole('button', { name: 'Close' }).press('Enter');
  await asked;
  await typeMore(composer, ' And a rope.');
  release();
  await expect(composer).toBeHidden();
  await expectOneDraft(subject, 'Bring this. And gloves. And a rope.');
});

test('Discard after a lost save leaves no draft, and waits until it can tell', async ({ page }) => {
  const subject = `Discarded ${Date.now()}`;
  const composer = await draftWithFile(page, subject);
  await page.route('**/api/drafts', loseAnswer, { times: 1 });
  await page.route('**/api/drafts/find', (route) => route.abort('connectionrefused'), { times: 1 });
  await typeMore(composer, ' And gloves.');
  await expect(page.getByRole('status').filter({ hasText: failed })).toBeVisible({ timeout: 10_000 });
  // By keyboard: the notice may cover the buttons.
  await composer.getByRole('button', { name: 'Discard' }).press('Enter');
  await expect.poll(() => count(writer, 'Drafts', subject)).toBe(1);
  await expect(composer.getByLabel('Message')).toContainText('And gloves.');
  await composer.getByRole('button', { name: 'Discard' }).press('Enter');
  await expect(composer).toBeHidden();
  expect(await count(writer, 'Drafts', subject)).toBe(0);
});
