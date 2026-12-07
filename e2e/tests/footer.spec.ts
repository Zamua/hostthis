import { test, expect } from '../fixtures';

// Each rendered kind ends with the same bar: raw source, copy, provenance.
const kinds = [
  { type: 'md', body: '# t\n\n~~~go\nfunc aVeryLongFunctionNameThatRunsPastThePhoneEdge(first string, second string) (string, error)\n~~~\n' },
  { type: 'diff', body: '--- a/f\n+++ b/f\n@@ -1 +1 @@\n-a\n+b\n' },
  { type: 'mermaid', body: 'graph TD\n  A --> B\n' },
];

for (const { type, body } of kinds) {
  test(`${type} footer`, async ({ server, page, pageErrors, shot }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    const paste = server.upload(body, { type });
    await page.goto(paste.url);

    const footer = page.locator('footer.ht-footer');
    await expect(footer.getByRole('link', { name: 'Raw' })).toHaveAttribute('href', '?raw=1');
    await expect(footer.getByRole('button', { name: 'copy source' })).toBeVisible();
    await expect(footer).toContainText(/hostthis · updated [A-Z][a-z]{2} \d{1,2}, \d{4}/);
    await shot('footer');
    pageErrors.expectNone();
  });
}

test('a code block copy button covers no code', async ({ server, page, pageErrors, shot }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const paste = server.upload(kinds[0].body, { type: 'md' });
  await page.goto(paste.url);

  const button = await page.getByRole('button', { name: 'copy code' }).boundingBox();
  const code = await page.locator('#content pre code').boundingBox();
  expect(button!.y + button!.height).toBeLessThanOrEqual(code!.y);
  await shot('long-first-line');
  pageErrors.expectNone();
});
