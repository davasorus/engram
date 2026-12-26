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
    open: false,
    items: [],
    active: 0,
    x: 20,
    y: 30,
    triggerPos: -1,
    status: "",
    request: null,
    timer: null,
    dirty: false,
    saving: false,

    init() {
      this._initial = this.elementInitial();
      this.restoreDraft();
      var self = this;
      ["ed-title", "ed-project", "ed-tags", "ed-body", "ed-frontmatter"].forEach(function (id) {
        var el = document.getElementById(id);
        if (!el) return;
        el.addEventListener("input", function () { self.onInput(); });
      });
      window.addEventListener("beforeunload", function (e) {
        if (!self.dirty || self.saving) return;
        e.preventDefault();
        e.returnValue = "";
      });
    },
    elementInitial() {
      try {
        var raw = this.$root.getAttribute("data-initial") || "{}";
        var parsed = JSON.parse(raw);
        return JSON.stringify({
          title: parsed.title || "",
          project: parsed.project || "",
          tags: parsed.tags || "",
          frontmatter: parsed.frontmatter || "",
          body: parsed.body || "",
        });
      } catch (e) {
        return this.snapshot();
      }
    },
    draftKey() {
      var editor = document.querySelector(".editor");
      return "engram-draft:" + (editor.getAttribute("data-id") || "new");
    },
    snapshot() {
      return JSON.stringify({
        title: document.getElementById("ed-title").value,
        project: document.getElementById("ed-project").value,
        tags: document.getElementById("ed-tags").value,
        frontmatter: document.getElementById("ed-frontmatter").value,
        body: document.getElementById("ed-body").value,
      });
    },
    onInput() {
      this.refreshDirty();
      try {
        if (this.dirty) localStorage.setItem(this.draftKey(), this.snapshot());
        else localStorage.removeItem(this.draftKey());
      } catch (e) {}
    },
    refreshDirty() {
      this.dirty = this.snapshot() !== (this._initial || this.snapshot());
    },
    restoreDraft() {
      var raw = null;
      try { raw = localStorage.getItem(this.draftKey()); } catch (e) {}
      if (!raw) return;
      var draft;
      try { draft = JSON.parse(raw); } catch (e) { return; }
      ["title", "project", "tags", "frontmatter", "body"].forEach(function (name) {
        var el = document.getElementById("ed-" + name);
        if (el && typeof draft[name] === "string") el.value = draft[name];
      });
      this.dirty = true;
      this.status = "restored local draft";
      this.$nextTick(function () {
        var ta = document.getElementById("ed-body");
        if (ta) htmx.trigger(ta, "preview");
      });
    },
    clearDraft() {
      try { localStorage.removeItem(this.draftKey()); } catch (e) {}
      this._initial = this.snapshot();
      this.dirty = false;
    },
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
          self.showConflict(res.body);
          return;
        }
        if (res.body.error) { self.status = "error: " + res.body.error; return; }
        self.saving = true;
        self.clearDraft();
        location.href = "/note/" + encodeURIComponent(res.body.id);
      }).catch(function () { self.status = "save failed"; });
    },
    showConflict(body) {
      this.status = "conflict: this note changed on the server; your draft is preserved";
      if (!body || !body.note) {
        if (body && body.error) this.status = "conflict: " + body.error;
        return;
      }
      var server = body.note;
      var local = document.getElementById("ed-body").value;
      try { localStorage.setItem(this.draftKey() + ":local", local); } catch (e) {}
      if (window.confirm("The server has a newer version (" + (server.title || server.id) + ").\n\nOK = load the server version into the editor (your local text stays in local storage).\nCancel = keep editing your version.")) {
        document.getElementById("ed-title").value = server.title || "";
        document.getElementById("ed-project").value = server.project || "";
        document.getElementById("ed-body").value = server.body || "";
        document.getElementById("ed-tags").value = (server.tags || []).join(", ");
        document.getElementById("ed-frontmatter").value = JSON.stringify(server.frontmatter || {});
        var editor = document.querySelector(".editor");
        editor.setAttribute("data-etag", server.etag || "");
        this._initial = this.snapshot();
        this.dirty = true;
        this.status = "server version loaded; your local version is saved in local storage";
      }
    },
    onKeyup(e) {
      if (["ArrowDown", "ArrowUp", "Enter", "Escape", "Tab", "Shift", "Control", "Alt", "Meta"].indexOf(e.key) !== -1) {
        return;
      }
      var ta = this.$refs.ta;
      var pos = ta.selectionStart;
      var m = ta.value.slice(0, pos).match(/\[\[([^\]\n]*)$/);
      if (!m) {
        this.open = false;
        if (this.request) { this.request.abort(); this.request = null; }
        clearTimeout(this.timer);
        return;
      }
      var frag = m[1];
      this.triggerPos = pos - frag.length;
      var self = this;
      clearTimeout(this.timer);
      this.timer = setTimeout(function () { self.fetchTitles(frag); }, 150);
    },
    fetchTitles(prefix) {
      if (this.request) this.request.abort();
      var controller = new AbortController();
      this.request = controller;
      var project = document.getElementById("ed-project").value.trim();
      var params = new URLSearchParams({ prefix: prefix, limit: "8" });
      if (project) params.set("project", project);
      var self = this;
      fetch("/api/titles?" + params.toString(), { signal: controller.signal })
        .then(function (r) {
          if (!r.ok) throw new Error("titles request failed");
          return r.json();
        }).then(function (items) {
          if (self.request !== controller) return;
          self.items = items || [];
          self.active = 0;
          self.open = self.items.length > 0;
          self.x = 20;
          self.y = 30;
        }).catch(function (err) {
          if (err && err.name === "AbortError") return;
          self.items = [];
          self.open = false;
        });
    },
    onKeydown(e) {
      if (!this.open) return;
      if (e.key === "ArrowDown") { this.active = (this.active + 1) % this.items.length; e.preventDefault(); }
      else if (e.key === "ArrowUp") { this.active = (this.active - 1 + this.items.length) % this.items.length; e.preventDefault(); }
      else if (e.key === "Enter" || e.key === "Tab") { this.choose(this.items[this.active]); e.preventDefault(); }
      else if (e.key === "Escape") { this.open = false; e.preventDefault(); }
    },
    choose(item) {
      if (!item) return;
      var ta = this.$refs.ta;
      var pos = ta.selectionStart;
      var before = ta.value.slice(0, this.triggerPos);
      var after = ta.value.slice(pos);
      var currentProject = document.getElementById("ed-project").value.trim();
      var id = item.id || "";
      var title = item.title || id;
      var insertion = title;
      if (id.indexOf("/") !== -1 && item.project && item.project !== currentProject) {
        insertion = id + "|" + title;
      }
      ta.value = before + insertion + "]]" + after;
      var np = (before + insertion + "]]").length;
      ta.setSelectionRange(np, np);
      this.open = false;
      this.onInput();
      ta.dispatchEvent(new Event("preview"));
    },
  };
}
