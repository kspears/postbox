import { expect, test } from '@playwright/test';
import { expectInbox, fromIP, openSettings, seedPassword, signIn, writeMessage } from '../../helpers';

// deploy/ci/test.sh stops mailctl before this and starts it again after.
test.use(fromIP('203.0.113.163'));

test('app passwords criterion 21: with the account API stopped, Settings says so and mail still works', async ({ page }) => {
  await signIn(page, 'writer@example.test', seedPassword());
  await expectInbox(page);
  const settings = await openSettings(page);
  const section = settings.getByRole('region', { name: 'App passwords' });
  // The list call may take up to its 10 seconds to give up.
  await expect(section.getByRole('alert')).toHaveText('App passwords are unavailable right now. Try again later.', { timeout: 15_000 });
  await expect(section.getByRole('button', { name: 'Create app password' })).toHaveCount(0);
  await settings.getByRole('button', { name: 'Close' }).click();

  const subject = `Without mailctl ${Date.now()}`;
  const composer = await writeMessage(page, 'bob@example.test', subject, 'Mail does not need the admin container.');
  await composer.getByRole('button', { name: 'Send' }).click();
  await expect(page.getByRole('status')).toHaveText('Sent.', { timeout: 20_000 });
});
