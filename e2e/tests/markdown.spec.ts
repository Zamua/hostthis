import { test, expect } from '../fixtures';

// Tilde fences avoid escaping backticks inside a template literal.
const markdownFixture = `# Renderer proof

A paragraph with **bold text** and *italic text*.

> Rendered in the browser, never on the server.

| kind     | renderer   |
| -------- | ---------- |
| markdown | marked     |
| mermaid  | mermaid.js |
| csv      | duckdb     |

~~~go
func main() {
	fmt.Println("fenced")
}
~~~

- [x] upload over ssh
- [ ] render in the browser
`;

// The markdown shell turns an uploaded document into a rendered DOM: heading,
// inline emphasis, table, blockquote, language-tagged fence and task list.
test('markdown render', async ({ server, page, pageErrors, shot }) => {
  const paste = server.upload(markdownFixture, { type: 'md', name: 'markdown render' });
  await page.goto(paste.url);

  // The document arrives in one innerHTML assignment and heading ids are added
  // after it, so an anchored h1 means every other block is already in the DOM.
  await expect(page.locator('#content h1.anchored')).toBeVisible();
  const got = await page.evaluate(() => {
    const root = document.getElementById('content')!;
    const text = (el: Element | null) => (el ? el.textContent!.trim() : '');
    const all = (sel: string) => Array.from(root.querySelectorAll(sel));
    const h1 = root.querySelector('h1');
    const code = root.querySelector('pre > code');
    const boxes = all('li input[type="checkbox"]') as HTMLInputElement[];
    return {
      heading: text(h1),
      headingID: h1 ? h1.id : '',
      strong: all('strong').map(text),
      em: all('em').map(text),
      blockquote: text(root.querySelector('blockquote')),
      tableHead: all('table thead th').map(text),
      tableRows: all('table tbody tr').map((tr) => Array.from((tr as HTMLTableRowElement).cells).map(text)),
      codeClass: code ? code.className : '',
      codeText: code ? code.textContent! : '',
      tasks: boxes.length,
      tasksDone: boxes.filter((b) => b.checked).length,
    };
  });
  await shot('rendered');

  expect.soft(got.heading).toBe('Renderer proof');
  expect.soft(got.headingID).toBe('renderer-proof');
  expect.soft(got.strong).toEqual(['bold text']);
  expect.soft(got.em).toEqual(['italic text']);
  expect.soft(got.blockquote).toBe('Rendered in the browser, never on the server.');
  expect.soft(got.tableHead).toEqual(['kind', 'renderer']);
  expect.soft(got.tableRows).toEqual([
    ['markdown', 'marked'],
    ['mermaid', 'mermaid.js'],
    ['csv', 'duckdb'],
  ]);
  expect.soft(got.codeClass).toContain('language-go');
  expect.soft(got.codeText).toContain('fmt.Println("fenced")');
  expect.soft([got.tasks, got.tasksDone]).toEqual([2, 1]);
  // The go fence is coloured once the highlighter arrives.
  await expect(page.locator('#content pre code.hljs .hljs-keyword')).toHaveText('func');
  await shot('highlighted');
  pageErrors.expectNone();
});

// Only a fence naming a known language brings the highlighter in, and the
// text of every block stays what was uploaded.
test('markdown without a known language loads no highlighter', async ({ server, page, pageErrors }) => {
  const paste = server.upload('# plain\n\n~~~\nfunc a()\n~~~\n\n~~~diff\n+x\n~~~\n', { type: 'md' });
  const fetched: string[] = [];
  page.on('request', (r) => fetched.push(r.url()));
  await page.goto(paste.url);
  await expect(page.locator('#content h1.anchored')).toBeVisible();
  await page.waitForLoadState('networkidle');
  expect(fetched.filter((u) => u.includes('highlight') || u.includes('hljs'))).toEqual([]);
  pageErrors.expectNone();
});

// A long unbroken token wraps inside the article at phone width instead of
// widening the page, which would make the browser zoom the whole document out.
test('markdown long token does not widen a phone page', async ({ server, page, pageErrors }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const paste = server.upload(`# Long token\n\nSee ${'a1b2c3d4'.repeat(20)} for details.\n`, {
    type: 'md',
    name: 'markdown long token',
  });
  await page.goto(paste.url);
  await expect(page.locator('#content h1.anchored')).toBeVisible();
  const widths = await page.evaluate(() => ({
    page: document.documentElement.scrollWidth,
    viewport: window.innerWidth,
  }));
  expect(widths.page).toBeLessThanOrEqual(widths.viewport);
  pageErrors.expectNone();
});

// A table keeps its words whole: columns take the width their longest word
// needs, and a table wider than the phone scrolls in its own box instead of
// crushing the columns or widening the page. Prose still wraps a long token.
const phoneTables = `# Tables

Prose with ${'a1b2c3d4'.repeat(20)} inside it.

| Area | Today | With the new setup |
| --- | --- | --- |
| Deploys | A person runs the release steps by hand after checking the staging results | One command runs every step and stops at the first failure |
| Rollback | Redeploy the previous version | Put the previous version back at one hundred percent |

| Name | Reference |
| --- | --- |
| Long | ${'0123456789abcdef'.repeat(8)} |
`;

test('markdown tables keep words whole and scroll on a phone', async ({ server, page, pageErrors, shot }) => {
  await page.setViewportSize({ width: 402, height: 874 });
  const paste = server.upload(phoneTables, { type: 'md', name: 'markdown phone tables' });
  await page.goto(paste.url);
  await expect(page.locator('#content h1.anchored')).toBeVisible();
  await shot('phone tables');
  const got = await page.evaluate(() => {
    const tables = Array.from(document.querySelectorAll('#content table'));
    const box = (t: Element) => ({ client: t.clientWidth, scroll: t.scrollWidth });
    const firstColumn = (t: Element) => (t.querySelector('th') as HTMLElement).getBoundingClientRect().width;
    const words = Array.from(tables[0].querySelectorAll('th, td')).map((c) => {
      // The widest word in the cell, measured as the browser laid it out.
      const range = document.createRange();
      range.selectNodeContents(c);
      return { broken: range.getClientRects().length > 1 && c.scrollWidth > c.clientWidth };
    });
    const prose = document.querySelector('#content p') as HTMLElement;
    return {
      page: document.documentElement.scrollWidth,
      viewport: window.innerWidth,
      wide: { first: firstColumn(tables[0]), ...box(tables[0]) },
      long: box(tables[1]),
      cellOverflow: words.filter((w) => w.broken).length,
      prose: { client: prose.clientWidth, scroll: prose.scrollWidth },
    };
  });
  // "Rollback" is eight characters: a column crushed to one stays under this.
  expect(got.wide.first).toBeGreaterThan(60);
  // The unbroken token is wider than the phone, so its table scrolls.
  expect(got.long.scroll).toBeGreaterThan(got.long.client);
  expect(got.cellOverflow).toBe(0);
  expect(got.page).toBeLessThanOrEqual(got.viewport);
  expect(got.prose.scroll).toBeLessThanOrEqual(got.prose.client);
  pageErrors.expectNone();
});

// Highlighting rewrites a block's markup after the sanitizer ran, so markup in
// the code must stay text, and an odd class must not stop the later fences.
test('markdown highlighting keeps code as text', async ({ server, page, pageErrors }) => {
  const hostile = '<img src=x onerror="window.pwned=1">';
  const paste = server.upload(
    `# x\n\n<pre><code class="x-language-y">odd</code></pre>\n\n~~~html\n${hostile}\n~~~\n`,
    { type: 'md' },
  );
  await page.goto(paste.url);
  const code = page.locator('#content code.language-html.hljs');
  await expect(code).toHaveText(hostile);
  await expect(page.locator('#content img')).toHaveCount(0);
  expect(await page.evaluate(() => 'pwned' in window)).toBe(false);
  pageErrors.expectNone();
});

// Assets are cached for a year, so one loaded late must carry the version too.
test('a lazy-loaded asset carries the shell version', async ({ server, page, pageErrors }) => {
  const paste = server.upload('# x\n\n~~~mermaid\ngraph TD\n  A --> B\n~~~\n', { type: 'md' });
  const pele = page.waitForRequest((r) => r.url().includes('pele.min.js'));
  await page.goto(paste.url);
  expect(new URL((await pele).url()).search).toMatch(/^\?v=mdshell-v\d+$/);
  await expect(page.locator('#content .mermaid-block svg')).toBeVisible();
  pageErrors.expectNone();
});
