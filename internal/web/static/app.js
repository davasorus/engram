// engram UI helpers. HTMX handles all the request/swap wiring declaratively
// (search, live preview, save); this file only holds:
//   1. rich rendering (mermaid + KaTeX) applied after any content swap
//   2. the Alpine component for [[wikilink]] autocomplete (caret-anchored
//      dropdown is the one bit HTMX alone does not do well)

// --- rich rendering ---------------------------------------------------------
var mermaidReady = false;
function renderRich(root) {
  root = root || document;
  if (window.mermaid) {
    try {
      if (!mermaidReady) {
        // securityLevel "strict" is mermaid's default, but pin it explicitly:
        // note bodies are agent-written from outside content, so diagram
        // source is only semi-trusted.
        mermaid.initialize({ startOnLoad: false, theme: "dark", securityLevel: "strict" });
        mermaidReady = true;
      }
      // mermaid.run() renders AND inserts internally (with its sanitizer),
      // instead of us piping textContent -> render -> innerHTML ourselves
      // (CodeQL js/xss-through-dom). It also marks nodes data-processed,
      // so re-runs after htmx swaps skip already-rendered diagrams.
      var nodes = Array.prototype.filter.call(
        root.querySelectorAll(".mermaid"),
        function (el) { return !el.hasAttribute("data-processed"); }
      );
      if (nodes.length) mermaid.run({ nodes: nodes }).catch(function () {});
    } catch (e) {}
  }
  if (window.katex) {
    root.querySelectorAll(".math-block").forEach(function (el) {
      try { katex.render(el.textContent, el, { displayMode: true, throwOnError: false }); } catch (e) {}
    });
    root.querySelectorAll(".math-inline").forEach(function (el) {
      try { katex.render(el.textContent, el, { displayMode: false, throwOnError: false }); } catch (e) {}
    });
  }
}
document.addEventListener("DOMContentLoaded", function () { renderRich(document); });
// Re-render after HTMX swaps content (e.g. live preview updates).
document.body && document.addEventListener("htmx:afterSwap", function (e) { renderRich(e.target); });

// --- delete note -----------------------------------------------------------
// Delegated, like restore below: CSP blocks inline onclick handlers.
document.addEventListener("click", function (e) {
  var btn = e.target.closest ? e.target.closest(".delbtn") : null;
  if (!btn) return;
  var id = btn.getAttribute("data-note-id");
  if (!id) return;
  if (!confirm("Delete " + (btn.getAttribute("data-note-title") || id) + "?")) return;
  btn.disabled = true;
  fetch("/api/notes/" + encodeURIComponent(id), { method: "DELETE" }).then(function (r) {
    if (!r.ok) throw new Error("delete failed (" + r.status + ")");
    location.href = "/";
  }).catch(function (err) {
    alert(err.message || "delete failed");
    btn.disabled = false;
  });
});

// --- restore revision --------------------------------------------------------
// Delegated so history rows can be rendered without inline script (CSP blocks
// inline handlers). IDs are URI-encoded as a single path segment, matching
// the REST /api/notes/{id}/restore contract for project-scoped IDs.
document.addEventListener("click", function (e) {
  var btn = e.target.closest ? e.target.closest(".restorebtn") : null;
  if (!btn) return;
  var id = btn.getAttribute("data-note-id");
  var revision = Number(btn.getAttribute("data-revision"));
  if (!id || !Number.isInteger(revision) || revision <= 0) return;
  if (!confirm("Restore revision " + revision + "? This creates a new revision.")) return;
  btn.disabled = true;
  var oldText = btn.textContent;
  btn.textContent = "restoring…";
  fetch("/api/notes/" + encodeURIComponent(id) + "/restore", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ revision: revision })
  }).then(function (r) {
    if (!r.ok) {
      return r.json().catch(function () { return {}; }).then(function (body) {
        throw new Error(body.error || ("restore failed (" + r.status + ")"));
      });
    }
    return r.json();
  }).then(function (n) {
    location.href = "/note/" + encodeURIComponent(n.id || id);
  }).catch(function (err) {
    alert(err.message || "restore failed");
    btn.disabled = false;
    btn.textContent = oldText;
  });
});
// --- Alpine component: wikilink autocomplete --------------------------------
// Registered via the alpine:init event so the component is guaranteed to be
// defined before Alpine scans the DOM for x-data — otherwise a load-order race
// can leave x-data="wikilinks()" undefined and the editor renders inert.
document.addEventListener("alpine:init", function () {
  window.Alpine.data("wikilinks", wikilinks);
  window.Alpine.data("quicksearch", quicksearch);
  window.Alpine.data("fullsearch", fullsearch);
});

// Nav quick-search: dropdown of results from any page.
function quicksearch() {
  return {
    open: false,
    close() { this.open = false; },
    clear() { this.$refs.q.value = ""; document.getElementById("qs-dropdown").innerHTML = ""; this.open = false; },
    rerun() { this.$refs.q.dispatchEvent(new Event("rerun")); },   // re-fire htmx with new kind
    goFull() {
      var q = this.$refs.q.value.trim();
      if (!q) return;
      var kind = document.querySelector("[name=qs-kind]").value;
      var project = document.getElementById("qs-project") ? document.getElementById("qs-project").value : "";
      var params = { q: q, kind: kind };
      if (project) params.project = project;
      window.location.href = "/search?" + new URLSearchParams(params);
    },
  };
}

// Full /search page: re-run search when the mode radio changes.
function fullsearch() {
  return {
    rerun() {
      var q = this.$refs.q;
      var project = document.getElementById("sp-project");
      var quickProject = document.getElementById("qs-project");
      if (project && quickProject) quickProject.value = project.value;
      q.dispatchEvent(new Event("rerun"));
    },
    filters() {
      return {
        kind: document.querySelector("[name=sp-kind]:checked").value,
        project: document.getElementById("sp-project").value,
        tags: document.getElementById("sp-tags").value,
        metadata: document.getElementById("sp-metadata").value
      };
    },
  };
}

function wikilinks() {
  return {
    open: false, items: [], active: 0, x: 0, y: 0, triggerPos: -1, status: "",
    save() {
      var editor = document.querySelector(".editor");
      var id = editor.getAttribute("data-id") || "";
      var etag = editor.getAttribute("data-etag") || "";
      var title = document.getElementById("ed-title").value;
      var project = document.getElementById("ed-project").value.trim();
      var body = document.getElementById("ed-body").value;
      var tags = document.getElementById("ed-tags").value.split(",").map(function (s) { return s.trim(); }).filter(Boolean);
      var frontmatterText = document.getElementById("ed-frontmatter").value.trim();
      var frontmatter = {};
      if (frontmatterText) {
        try { frontmatter = JSON.parse(frontmatterText); }
        catch (e) { this.status = "metadata must be valid JSON"; return; }
        if (!frontmatter || Array.isArray(frontmatter) || typeof frontmatter !== "object") {
          this.status = "metadata must be a JSON object"; return;
        }
      }
      this.status = "saving…";
      var self = this;
      var headers = { "Content-Type": "application/json" };
      if (etag) headers["If-Match"] = etag;
      fetch("/api/notes", {
        method: "POST", headers: headers,
        body: JSON.stringify({ id: id, title: title, project: project, body: body, frontmatter: frontmatter, tags: tags })
      }).then(function (r) {
        return r.json().then(function (body) { return { status: r.status, body: body }; });
      }).then(function (res) {
        if (res.status === 409) {
          self.status = "conflict: this note changed on the server; reload and merge your edits";
          return;
        }
        if (res.body.error) { self.status = "error: " + res.body.error; return; }
        location.href = "/note/" + encodeURIComponent(res.body.id);
      }).catch(function () { self.status = "save failed"; });
    },
    onKeyup(e) {
      var ta = this.$refs.ta;
      var pos = ta.selectionStart;
      var m = ta.value.slice(0, pos).match(/\[\[([^\]\n]*)$/);
      if (!m) { this.open = false; return; }
      var frag = m[1].toLowerCase();
      this.triggerPos = pos - m[1].length;
      var self = this;
      fetch("/api/notes?limit=200").then(function (r) { return r.json(); }).then(function (notes) {
        self.items = (notes || []).filter(function (n) {
          return n.title.toLowerCase().indexOf(frag) !== -1;
        }).slice(0, 8);
        if (!self.items.length) { self.open = false; return; }
        self.active = 0;
        var r = ta.getBoundingClientRect();
        self.x = 20; self.y = 30;   // simple offset within the wrap
        self.open = true;
      });
    },
    onKeydown(e) {
      if (!this.open) return;
      if (e.key === "ArrowDown") { this.active = (this.active + 1) % this.items.length; e.preventDefault(); }
      else if (e.key === "ArrowUp") { this.active = (this.active - 1 + this.items.length) % this.items.length; e.preventDefault(); }
      else if (e.key === "Enter") { this.choose(this.items[this.active]); e.preventDefault(); }
      else if (e.key === "Escape") { this.open = false; }
    },
    choose(item) {
      var ta = this.$refs.ta;
      var pos = ta.selectionStart;
      var before = ta.value.slice(0, this.triggerPos);
      var after = ta.value.slice(pos);
      ta.value = before + item.title + "]]" + after;
      var np = (before + item.title + "]]").length;
      ta.setSelectionRange(np, np);
      this.open = false;
      ta.dispatchEvent(new Event("keyup"));   // refresh preview via htmx trigger
    }
  };
}