import { expect, test, type Locator } from '@playwright/test';
import { accountAPI, closeSettings, deliver, expectInbox, expectSignInScreen, fromIP, imap, openSettings, seedPassword, showSection, signIn, signOut, smtpAuth } from '../helpers';

// App passwords and the password change in Settings, against mailctl's account API
// (docs/specs/app-passwords.md in kspears/mailstack).
test.use(fromIP('203.0.113.160'));

const appForm = /^[a-z]{4}(-[a-z]{4}){3}$/;

function appPasswords(settings: Locator): Locator {
  return settings.getByRole('region', { name: 'App passwords' });
}

function changeForm(settings: Locator): Locator {
  return settings.getByRole('region', { name: 'Change password' });
}

/** Creates an app password in Settings and returns its secret, after "Done". */
async function create(settings: Locator, name: string, send = false, del = false): Promise<string> {
  const section = appPasswords(settings);
  await section.getByRole('button', { name: 'Create app password' }).click();
  const form = section.getByRole('form', { name: 'Create app password' });
  await expect(form.getByLabel('Name')).toHaveValue('');
  await expect(form.getByLabel('Can send mail')).not.toBeChecked();
  await expect(form.getByLabel('Can delete mail')).not.toBeChecked();
  await form.getByLabel('Name').fill(name);
  if (send) await form.getByLabel('Can send mail').check();
  if (del) await form.getByLabel('Can delete mail').check();
  await form.getByRole('button', { name: 'Create', exact: true }).click();
  const secret = section.getByLabel('App password', { exact: true });
  await expect(secret).toHaveText(appForm);
  await expect(section.getByText('Copy it now. It is shown only this once.')).toBeVisible();
  await expect(section.getByRole('button', { name: 'Copy' })).toBeVisible();
  const value = (await secret.textContent()) ?? '';
  await section.getByRole('button', { name: 'Done' }).click();
  await expect(secret).toHaveCount(0);
  return value;
}

/** Fills in the change password form and presses its button. */
async function changeTo(form: Locator, current: string, next: string, repeat = next): Promise<void> {
  await form.getByLabel('Current password').fill(current);
  await form.getByLabel('New password', { exact: true }).fill(next);
  await form.getByLabel('Confirm new password').fill(repeat);
  await form.getByRole('button', { name: 'Change password' }).click();
}

/** Creates an app password through the account API and returns its secret. */
async function createByAPI(account: string, name: string): Promise<string> {
  const made = await accountAPI('/v1/app-passwords/create', { address: account, password: seedPassword(), name });
  expect(made.status).toBe(200);
  return made.body.secret as string;
}

function row(settings: Locator, name: string): Locator {
  return appPasswords(settings).getByRole('row').filter({ has: settings.page().getByRole('cell', { name, exact: true }) });
}

const loggedIn = /^t0 OK/m;

test('app passwords criteria 1, 3, 9 and 11: create, list, refuse at sign-in and revoke app passwords', async ({ page }) => {
  const account = 'appkeeper@example.test';
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  let settings = await openSettings(page, 'App passwords');
  await expect(appPasswords(settings).getByText('No app passwords yet.')).toBeVisible();
  await expect(appPasswords(settings).getByText('An app password lets one mail app or tool sign in without your account password. It cannot sign in to Postbox.')).toBeVisible();

  // Signed in just now, so no password prompt.
  const mcp = await create(settings, 'Claude MCP');
  await expect(row(settings, 'Claude MCP')).toContainText('Cannot send or delete');
  await expect(row(settings, 'Claude MCP').getByRole('cell').nth(2)).not.toBeEmpty();
  const sender = await create(settings, 'Sender', true);
  await create(settings, 'Deleter', false, true);
  await create(settings, 'Both', true, true);
  await expect(row(settings, 'Sender')).toContainText('Can send');
  await expect(row(settings, 'Deleter')).toContainText('Can delete');
  await expect(row(settings, 'Both')).toContainText('Can send and delete');
  // Newest first.
  await expect(appPasswords(settings).getByRole('row').nth(1)).toContainText('Both');

  // The passwords log in to the mail server; only one that may send gets past SMTP.
  expect(await imap(account, [], mcp)).toMatch(loggedIn);
  expect(await smtpAuth(account, mcp)).toBe('535');
  expect(await smtpAuth(account, sender)).toBe('235');

  // Never shown again, after a reload either.
  await page.reload();
  settings = await openSettings(page, 'App passwords');
  await expect(row(settings, 'Claude MCP')).toBeVisible();
  await expect(page.locator('body')).not.toContainText(mcp);

  // Criterion 9: never a way into Postbox, nor into the account API.
  await closeSettings(page);
  await signOut(page);
  await signIn(page, account, mcp);
  await expect(page.getByRole('alert')).toHaveText('Wrong email or password.');
  const viaAPI = await accountAPI('/v1/app-passwords/list', { address: account, password: mcp });
  expect(viaAPI).toEqual({ status: 403, body: { error: 'wrong_password' } });

  // Criterion 11: revoking takes effect at once for new logins, the account password stays.
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  settings = await openSettings(page, 'App passwords');
  for (const name of ['Claude MCP', 'Sender']) {
    await row(settings, name).getByRole('button', { name: `Revoke ${name}` }).click();
    const dialog = page.getByRole('dialog', { name: `Revoke ${name}` });
    await expect(dialog).toContainText(`Revoke "${name}"? New sign-ins with it will fail. An app that is connected now stays connected until it disconnects.`);
    await dialog.getByRole('button', { name: 'Revoke', exact: true }).click();
    await expect(row(settings, name)).toHaveCount(0);
  }
  await expect.poll(() => imap(account, [], mcp), { intervals: [1100, 500], timeout: 15_000 }).not.toMatch(loggedIn);
  expect(await imap(account, [], sender)).not.toMatch(loggedIn);
  expect(await smtpAuth(account, sender)).toBe('535');
  expect(await imap(account, [])).toMatch(loggedIn);
});

test('app passwords criterion 4: duplicate names and the limit of 10', async ({ page }) => {
  const account = 'applimit@example.test';
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  const settings = await openSettings(page, 'App passwords');
  await create(settings, 'Claude MCP');

  const section = appPasswords(settings);
  await section.getByRole('button', { name: 'Create app password' }).click();
  const form = section.getByRole('form', { name: 'Create app password' });
  await form.getByLabel('Name').fill('claude mcp');
  await form.getByRole('button', { name: 'Create', exact: true }).click();
  await expect(form.getByRole('alert')).toHaveText('An app password named "claude mcp" already exists.');
  await form.getByRole('button', { name: 'Cancel' }).click();

  for (let i = 2; i <= 10; i++) {
    await createByAPI(account, `Device ${i}`);
  }
  await section.getByRole('button', { name: 'Create app password' }).click();
  await form.getByLabel('Name').fill('Eleventh');
  await form.getByRole('button', { name: 'Create', exact: true }).click();
  await expect(form.getByRole('alert')).toHaveText('This mailbox already has 10 app passwords. Revoke one first.');
});

test('app passwords criteria 15 and 16: changing the password keeps this session and ends the others', async ({ page, browser }) => {
  // Two browsers, two deliveries and a live-update ping.
  test.setTimeout(60_000);
  const account = 'pwchanger@example.test';
  const appSecret = await createByAPI(account, 'Phone');

  const other = await browser.newContext(fromIP('203.0.113.161'));
  const otherPage = await other.newPage();
  await signIn(otherPage, account, seedPassword());
  await expectInbox(otherPage);

  await signIn(page, account, seedPassword());
  await expectInbox(page);
  // A second tab of the same session, open through the change.
  const tab = await page.context().newPage();
  await tab.goto('/');
  await expectInbox(tab);
  const settings = await openSettings(page, 'Sign-in');
  const form = changeForm(settings);
  const changed = `changed-${Date.now()}`;
  await changeTo(form, seedPassword(), changed);
  await expect(form.getByRole('status')).toHaveText('Password changed.');
  await expect(form.getByLabel('Current password')).toHaveValue('');
  await closeSettings(page);

  // Both tabs hear of new mail without a reload. Their live-update streams move to the new
  // cookie at the next ping: every 25 seconds, 3 in the test build.
  const subject = `After the change ${Date.now()}`;
  await deliver(account, subject, 'Still here.');
  for (const p of [page, tab]) {
    await expect(p.getByRole('region', { name: 'Conversations' }).getByRole('listitem').filter({ hasText: subject })).toBeVisible({ timeout: 20_000 });
  }
  const later = `Later ${Date.now()}`;
  await page.waitForTimeout(5_000);
  await deliver(account, later, 'Still listening.');
  for (const p of [page, tab]) {
    await expect(p.getByRole('region', { name: 'Conversations' }).getByRole('listitem').filter({ hasText: later })).toBeVisible({ timeout: 20_000 });
  }
  await tab.reload();
  await expectInbox(tab);
  await tab.close();

  // The mail server takes the new password, not the old one; the app password still works.
  await expect.poll(() => imap(account, [], changed), { intervals: [1100, 500], timeout: 15_000 }).toMatch(loggedIn);
  expect(await imap(account, [], seedPassword())).not.toMatch(loggedIn);
  expect(await smtpAuth(account, seedPassword())).toBe('535');
  expect(await smtpAuth(account, changed)).toBe('235');
  expect(await imap(account, [], appSecret)).toMatch(loggedIn);

  // The other browser is signed out at its next action: here, loading the new mail.
  await expectSignInScreen(otherPage);
  await expect(otherPage.getByText('Your password has changed. Sign in again.')).toBeVisible();
  await other.close();
});

test('app passwords criterion 16: the tick box revokes every app password with the change', async ({ page }) => {
  const account = 'pwrevoker@example.test';
  const secrets: string[] = [];
  for (const name of ['One', 'Two']) {
    secrets.push(await createByAPI(account, name));
  }
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  const settings = await openSettings(page, 'App passwords');
  await expect(row(settings, 'One')).toBeVisible();
  await showSection(settings, 'Sign-in');
  const form = changeForm(settings);
  const changed = `changed-${Date.now()}`;
  await form.getByLabel('Also revoke all app passwords').check();
  await changeTo(form, seedPassword(), changed);
  await expect(form.getByRole('status')).toHaveText('Password changed.');
  await showSection(settings, 'App passwords');
  await expect(appPasswords(settings).getByText('No app passwords yet.')).toBeVisible();
  await expect.poll(() => imap(account, [], changed), { intervals: [1100, 500], timeout: 15_000 }).toMatch(loggedIn);
  for (const secret of secrets) expect(await imap(account, [], secret)).not.toMatch(loggedIn);
});

test('app passwords criterion 17: the change password form explains each refusal', async ({ page }) => {
  const account = 'pwforms@example.test';
  await signIn(page, account, seedPassword());
  await expectInbox(page);
  const settings = await openSettings(page, 'Sign-in');
  const form = changeForm(settings);
  await changeTo(form, 'not the password', 'a long enough password');
  await expect(form.getByRole('alert')).toHaveText('Wrong password.');
  await changeTo(form, seedPassword(), 'a long enough password', 'a different one entirely');
  await expect(form.getByRole('alert')).toHaveText('Passwords do not match.');
  await changeTo(form, seedPassword(), 'elevenchars');
  await expect(form.getByRole('alert')).toHaveText('Password must be at least 12 characters.');
  await changeTo(form, seedPassword(), 'abcd-efgh-ijkl-mnop');
  await expect(form.getByRole('alert')).toHaveText('That password has the form of an app password. Choose a different one.');
  expect(await imap(account, [])).toMatch(loggedIn);
});
