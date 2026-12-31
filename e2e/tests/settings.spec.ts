import { expect, test, type Locator, type Page } from '@playwright/test';
import { expectInbox, fromIP, openSettings, seedPassword, showSection, signIn } from '../helpers';

test.use(fromIP('203.0.113.170'));

const account = 'reader@example.test';

/** Answers for daily triage, which the test stack's mailctl does not offer. Returns the changes
 * the page asked for. */
async function offerTriage(page: Page): Promise<string[]> {
  const changes: string[] = [];
  await page.route('**/api/triage{,/**}', (route) => {
    const request = route.request();
    if (request.method() !== 'GET') changes.push(`${request.method()} ${new URL(request.url()).pathname}`);
    return route.fulfill({
      json: { on: false, version: 2, text: '- Keep it all', changed: '2026-12-01T10:00:00Z', suggestion: { text: '- Trash it all', time: '2026-12-02T10:00:00Z' } },
    });
  });
  return changes;
}

const triageHeading = (page: Page) => page.getByRole('heading', { name: 'Daily triage' });

test('Settings: each section has an address that a reload and the back button keep', async ({ page }) => {
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  const settings = await openSettings(page, 'Identities');
  await expect(page).toHaveURL(/\/settings\/identities$/);
  await expect(settings.getByRole('heading', { name: 'General' })).toBeHidden();
  await page.reload();
  await expect(settings.getByRole('heading', { name: 'Identities' })).toBeVisible();

  await showSection(settings, 'App passwords');
  await page.goBack();
  await expect(settings.getByRole('heading', { name: 'Identities' })).toBeVisible();
  await page.getByRole('button', { name: 'Back to mail' }).click();
  await expect(settings).toHaveCount(0);
  await expectInbox(page);
});

test('Settings: closing it returns to the open conversation, and a search closes it', async ({ page }) => {
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  await page.getByRole('region', { name: 'Conversations' }).getByRole('listitem').first().getByRole('link').click();
  await expect(page).toHaveURL(/\/folder\/INBOX\/\d+$/);
  const conversation = page.url();
  const settings = await openSettings(page);
  await showSection(settings, 'Identities');
  await page.reload();
  await page.getByRole('button', { name: 'Back to mail' }).click();
  await expect(page).toHaveURL(conversation);

  await openSettings(page);
  await page.getByRole('searchbox').fill('hello');
  await page.getByRole('searchbox').press('Enter');
  await expect(settings).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Close search' })).toBeVisible();
});

test('the link to daily triage opens its section, after a sign-in and in an open tab, and changes nothing', async ({ page }) => {
  const changes = await offerTriage(page);
  await page.goto('/#triage');
  await page.getByLabel('Email').fill(account);
  await page.getByLabel('Password').fill(seedPassword());
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  await expect(triageHeading(page)).toBeVisible();
  await expect(page).toHaveURL(/\/settings\/triage$/);

  await page.getByRole('button', { name: 'Back to mail' }).click();
  await expectInbox(page);
  await page.evaluate(() => (location.hash = '#triage'));
  await expect(triageHeading(page)).toBeVisible();
  await expect(page.getByText('- Trash it all')).toBeVisible();
  expect(changes).toEqual([]);
});

test('Settings: going to another section keeps unsaved triage instructions', async ({ page }) => {
  await offerTriage(page);
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  await page.evaluate(() => (location.hash = '#triage'));
  const box = page.getByLabel('What Claude should do with your new mail');
  await box.fill('- Not saved yet');
  const settings = page.getByRole('region', { name: 'Settings', exact: true });
  await showSection(settings, 'General');
  await expect(box).toBeHidden();
  await page.goBack();
  await expect(box).toHaveValue('- Not saved yet');
});

test('the link to daily triage opens General where triage is not offered', async ({ page }) => {
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  await page.goto('/#triage');
  const settings = page.getByRole('region', { name: 'Settings', exact: true });
  await expect(settings.getByRole('heading', { name: 'General' })).toBeVisible();
  await expect(settings.getByRole('button', { name: 'Daily triage' })).toHaveCount(0);
});

test('Settings at phone width: the list of sections, then one section, neither wider than the screen', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await offerTriage(page);
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  await page.getByRole('button', { name: /^Account:/ }).click();
  await page.getByRole('menuitem', { name: 'Settings' }).click();
  const settings = page.getByRole('region', { name: 'Settings', exact: true });
  // Each scrolls by itself, so the page's own width would not show it.
  const fits = (pane: Locator) => pane.evaluate((e) => e.scrollWidth <= e.clientWidth && e.clientWidth <= innerWidth);
  await expect(settings.getByRole('navigation')).toBeVisible();
  await expect(settings.getByRole('heading', { name: 'General' })).toBeHidden();
  expect(await fits(settings.getByRole('navigation'))).toBe(true);
  for (const section of ['General', 'Identities', 'Daily triage', 'Sign-in', 'App passwords'] as const) {
    await showSection(settings, section);
    await expect(settings.getByRole('navigation')).toBeHidden();
    expect(await fits(settings.locator('.content'))).toBe(true);
    await settings.getByRole('button', { name: 'Settings', exact: true }).click();
    await expect(settings.getByRole('navigation')).toBeVisible();
  }
});
