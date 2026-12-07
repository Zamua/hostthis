// The small bar under a rendered paste (source link, copy, provenance) and the
// copy button it shares with markdown code blocks.
(function () {
  "use strict";

  function icon(name) {
    var NS = "http://www.w3.org/2000/svg";
    var svg = document.createElementNS(NS, "svg");
    svg.setAttribute("viewBox", "0 0 256 256");
    svg.setAttribute("fill", "currentColor");
    svg.setAttribute("aria-hidden", "true");
    var path = document.createElementNS(NS, "path");
    path.setAttribute("d", window.HostthisIcons[name]);
    svg.appendChild(path);
    return svg;
  }

  // canCopy is false outside a secure context, where no button is offered.
  var canCopy = !!(navigator.clipboard && navigator.clipboard.writeText);

  // copyButton copies text and shows a check for a moment. label is the visible
  // word, or "" for an icon alone, named by ariaLabel.
  function copyButton(text, label, ariaLabel) {
    var b = document.createElement("button");
    b.type = "button";
    b.className = "ht-btn";
    b.setAttribute("aria-label", ariaLabel);
    var mark = icon("copy");
    function show(name) {
      var next = icon(name);
      mark.replaceWith(next);
      mark = next;
    }
    b.append(mark, label);
    b.addEventListener("click", function () {
      navigator.clipboard.writeText(text).then(function () {
        show("check");
        setTimeout(function () { show("copy"); }, 1500);
      }, function () {});
    });
    return b;
  }

  // add appends the footer for a paste that rendered. resp is the raw fetch,
  // whose Last-Modified is when the paste was updated; source is its text.
  function add(resp, source) {
    var footer = document.createElement("footer");
    footer.className = "ht-footer";

    var raw = document.createElement("a");
    raw.className = "ht-btn";
    raw.href = "?raw=1";
    raw.append(icon("code"), "Raw");
    footer.appendChild(raw);
    if (canCopy) footer.appendChild(copyButton(source, "Copy", "copy source"));

    var from = document.createElement("p");
    var name = document.createElement("strong");
    name.textContent = "hostthis";
    from.appendChild(name);
    var updated = new Date(resp.headers.get("Last-Modified") || NaN);
    if (!isNaN(updated)) {
      from.append(" \u00b7 updated " + updated.toLocaleDateString("en-US",
        { year: "numeric", month: "short", day: "numeric" }));
    }
    footer.appendChild(from);
    document.body.appendChild(footer);
  }

  window.HostthisFooter = { add: add, canCopy: canCopy, copyButton: copyButton };
})();
