import { expect, test } from '@playwright/test';
import { advanceClock, expectInbox, fromIP, openSettings, seedPassword, signIn } from '../../helpers';

test.use(fromIP('203.0.113.162'));

test('app passwords criterion 2: creating an app password asks for the password after 10 minutes', async ({ page, baseURL }) => {
  await signIn(page, 'appconfirm@example.test', seedPassword());
  await expectInbox(page);
  await advanceClock(page.request, baseURL!, 11 * 60);
  const section = (await openSettings(page, 'App passwords')).getByRole('region', { name: 'App passwords' });
  await section.getByRole('button', { name: 'Create app password' }).click();
  const prompt = section.getByRole('form', { name: 'Enter your password to create an app password.' });
  await expect(prompt).toBeVisible();
  await prompt.getByLabel('Password').fill('not the password');
  await prompt.getByRole('button', { name: 'Continue' }).click();
  await expect(prompt.getByRole('alert')).toHaveText('Wrong password.');
  await prompt.getByLabel('Password').fill(seedPassword());
  await prompt.getByRole('button', { name: 'Continue' }).click();
  const form = section.getByRole('form', { name: 'Create app password' });
  await expect(form.getByLabel('Name')).toHaveValue('');
  await expect(form.getByLabel('Can send mail')).not.toBeChecked();
  await expect(form.getByLabel('Can delete mail')).not.toBeChecked();
});
