import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { test, expect } from '../fixtures';

// The shared counter the docs tell a reader to upload, run as written.
const doc = readFileSync(join(import.meta.dirname, '..', '..', 'docs', 'APPS.md'), 'utf8');
const example = doc.match(/```html\n([\s\S]*?)```/)![1];

test('the documented shared counter counts across two visitors', async ({ server, browser }) => {
  const app = server.upload(example);
  await server.waitReady(app);

  const first = await browser.newPage();
  await first.goto(app.url);
  const count = first.locator('#count');
  await expect(count).toHaveText('clicks: 0');
  await count.click();
  await expect(count).toHaveText('clicks: 1');

  const second = await browser.newPage();
  await second.goto(first.url());
  await expect(second.locator('#count')).toHaveText('clicks: 1');
  await second.locator('#count').click();
  await expect(count).toHaveText('clicks: 2');

  await first.close();
  await second.close();
});
