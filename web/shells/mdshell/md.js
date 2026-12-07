// Client-side markdown renderer bootstrap. Fetches the raw markdown
// bytes for this paste (?raw=1 forces the raw branch on the server),
// renders them with marked, sanitizes the result with DOMPurify, and
// drops the HTML into #content. No server-side render: the server only
// streamed us the fixed shell + the raw bytes.
(async function () {
  "use strict";
  var DL = window.HostthisDeepLink;
  var content = document.getElementById("content");
  // This script's own "?v=...": assets are cached for a year, so what is loaded
  // later carries the shell's version too. Read before the first await.
  var version = new URL(document.currentScript.src).search;

  // Fenced blocks are rendered by the same libraries the standalone kinds use,
  // fetched ONLY once a fence of that language is known to be present: most
  // documents contain no diagram.
  function loadScript(src) {
    return new Promise(function (resolve, reject) {
      var s = document.createElement("script");
      s.src = src;
      s.onload = resolve;
      s.onerror = function () { reject(new Error(src + " failed to load")); };
      document.head.appendChild(s);
    });
  }

  function loadStyle(href, media) {
    var l = document.createElement("link");
    l.rel = "stylesheet";
    l.href = href;
    if (media) l.media = media;
    document.head.appendChild(l);
  }

  function loadPele() {
    if (window.pele) return Promise.resolve(window.pele);
    return loadScript("/_hostthis/pele.min.js" + version).then(function () { return window.pele; });
  }

  // addCodeCopy gives a code block its copy button, in a strip of its own above
  // the first line. Called before tinting, while the text is still the source.
  function addCodeCopy(code) {
    var box = document.createElement("div");
    box.className = "codeblock";
    var pre = code.parentElement;
    pre.replaceWith(box);
    box.append(pre, window.HostthisFooter.copyButton(code.textContent.replace(/\n$/, ""), "", "copy code"));
  }

  // tintDiff colours a fenced diff line by line. textContent is read and
  // written per line, so the user's bytes are never interpreted as markup.
  function tintDiff(code) {
    var lines = code.textContent.replace(/\n$/, "").split("\n");
    code.textContent = "";
    lines.forEach(function (line) {
      var cls = "d-line";
      if (line.startsWith("+++") || line.startsWith("---")) cls += " d-file";
      else if (line.startsWith("@@")) cls += " d-hunk";
      else if (line.startsWith("+")) cls += " d-ins";
      else if (line.startsWith("-")) cls += " d-del";
      var span = document.createElement("span");
      span.className = cls;
      // The line's own newline is NOT re-added: every line is a block, so the
      // break comes from layout. Adding one too would double-space the block,
      // and copying still yields newlines because block elements produce them.
      span.textContent = line;
      code.appendChild(span);
    });
    code.parentElement.classList.add("diff-code");
  }

  async function renderMermaidBlocks(blocks) {
    var pele;
    try {
      pele = await loadPele();
    } catch (e) {
      blocks.forEach(function (b) { b.el.textContent = b.src; });
      return;
    }
    blocks.forEach(function (b, i) {
      // A distinct prefix per block keeps marker and gradient ids from
      // colliding between diagrams on one page.
      var diagram = pele.mount(b.el, b.src, { idPrefix: "mmd-" + i + "-", onError: function () {} });
      if (diagram.error) {
        // A broken diagram keeps its source visible rather than vanishing.
        diagram.destroy();
        b.el.textContent = b.src;
        b.el.className = "mermaid-block mermaid-err";
      }
    });
  }

  // A fence longer than this stays plain: highlighting it would stall the page.
  var MAX_HIGHLIGHT_CHARS = 100000;

  // Colours the fences that name a language, with the highlighter the diff view
  // ships. A document without one fetches nothing.
  async function highlightBlocks(blocks) {
    loadStyle("/_hostthis/hljs-light.css" + version, "(prefers-color-scheme: light)");
    loadStyle("/_hostthis/hljs-dark.css" + version, "(prefers-color-scheme: dark)");
    try {
      await loadScript("/_hostthis/highlight.min.js" + version);
    } catch (e) {
      return; // the source is already on screen, uncoloured
    }
    blocks.forEach(function (code) {
      // The selector also matches a class that merely contains "language-".
      var lang = (/(?:^|\s)language-(\S+)/.exec(code.className) || [])[1];
      if (!lang || !window.hljs.getLanguage(lang) || code.textContent.length > MAX_HIGHLIGHT_CHARS) return;
      // Highlighted from the text, so markup an author put inside the block is
      // shown as it was rendered, never reparsed.
      code.innerHTML = window.hljs.highlight(code.textContent, { language: lang }).value;
      code.classList.add("hljs");
    });
  }

  // loadFailed says why nothing rendered and offers the stored source.
  function loadFailed(msg) {
    content.textContent = msg + " ";
    var a = document.createElement("a");
    a.href = "?raw=1";
    a.textContent = "Open the source.";
    content.appendChild(a);
  }


  // sectionLink is the heading's own "#" link: a real anchor, so a keyboard or
  // screen reader reaches it, that sets the fragment and reveals the section
  // instead of the browser's jump. The "#" is drawn by CSS, so the heading's
  // text stays its own.
  function sectionLink(h, id) {
    var a = document.createElement("a");
    a.className = "anchor";
    a.href = "#" + id;
    a.setAttribute("aria-label", "link to this section");
    a.addEventListener("click", function (ev) {
      ev.preventDefault();
      DL.setHash(id);
      DL.reveal(h);
    });
    return a;
  }


  // Heading anchors, added here because marked no longer emits ids: without
  // them a #heading fragment has nothing to resolve against.
  function addHeadingIds(root) {
    var used = Object.create(null);
    root.querySelectorAll("h1,h2,h3,h4,h5,h6").forEach(function (h) {
      if (h.id) return;
      var base = DL.slug(h.textContent) || "section";
      var id = base, n = 1;
      while (used[id]) id = base + "-" + n++;
      used[id] = true;
      h.id = id;
      h.classList.add("anchored");
      h.appendChild(sectionLink(h, id));
    });
  }

  try {
    var resp = await fetch(location.pathname + "?raw=1");
    if (!resp.ok) {
      // A 503 explains itself (docs/SPEC.md "Pod storage").
      loadFailed(resp.status === 503 ? (await resp.text()).trim() : "Failed to load paste.");
      return;
    }
    var md = await resp.text();
    var html = DOMPurify.sanitize(marked.parse(md));
    content.innerHTML = html;
    // Use the first <h1> as the document title, mirroring the old
    // server-side title extraction. Leave the generic title if none.
    var h1 = content.querySelector("h1");
    if (h1 && h1.textContent.trim()) {
      document.title = h1.textContent.trim();
    }

    addHeadingIds(content);

    // marked renders a fenced ```mermaid block as <pre><code class="language-mermaid">.
    var blocks = [];
    content.querySelectorAll("pre > code.language-mermaid").forEach(function (code) {
      var holder = document.createElement("div");
      holder.className = "mermaid-block";
      code.parentElement.replaceWith(holder);
      blocks.push({ el: holder, src: code.textContent });
    });
    if (blocks.length) renderMermaidBlocks(blocks);

    if (window.HostthisFooter.canCopy) content.querySelectorAll("pre > code").forEach(addCodeCopy);

    // A ```diff fence is a LANGUAGE TAG, the same as ```java: it asks for
    // highlighting inside a code block, not for the standalone diff viewer's
    // chrome. Tinting by leading character is the whole grammar, so it needs
    // no highlighter library.
    content.querySelectorAll("pre > code.language-diff, pre > code.language-patch")
      .forEach(tintDiff);

    // Diagrams are gone from the DOM by now, and diffs are tinted above.
    var fences = content.querySelectorAll(
      'pre > code[class*="language-"]:not(.language-diff):not(.language-patch)');
    if (fences.length) highlightBlocks(fences);

    window.HostthisFooter.add(resp, md);

    // Resolve the fragment only now. The browser already tried at parse time,
    // when #content was empty, so without this a deep link lands at the top.
    DL.onResolve(function (t) {
      if (t.type !== "id") return;
      var el = document.getElementById(t.id);
      if (el) DL.reveal(el);
    });
  } catch (e) {
    loadFailed("Failed to load paste.");
  }
})();
