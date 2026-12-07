// The failed page. testdata/shells-golden.json pins it.

function statusPage(title, refresh, style, card) {
  return `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
${refresh}<title>${title}</title>
<style>
  :root { color-scheme: light dark; }
  html, body { height: 100%; margin: 0; }
  body {
    display: flex; align-items: center; justify-content: center;
    font: 15px/1.5 ui-monospace, SFMono-Regular, Menlo, monospace;
    background: #0e0e10; color: #e6e6e6;
  }
${style}</style>
</head>
<body>
  <div class="card">
${card}  </div>
</body>
</html>
`;
}

export const FAILED_PAGE = statusPage("paste unavailable", "",
  `  .card { text-align: center; padding: 2rem; max-width: 28rem; }
  h1 { font-size: 1.1rem; margin: 0 0 .5rem; }
  .muted { color: #8a8a8a; font-size: 13px; }
`,
  `    <h1>this paste could not be saved</h1>
    <p class="muted">upload it again.</p>
`);
