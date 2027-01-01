// Copy the browser dependencies from node_modules into internal/web/static
// so the UI works offline and the CSP can stay 'self'-only. package.json is
// the version manifest; `npm run assets` refreshes the tracked files.
import { cp, mkdir, rm } from "node:fs/promises";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = dirname(dirname(fileURLToPath(import.meta.url)));
const from = (...parts) => join(root, "node_modules", ...parts);
const to = (...parts) => join(root, "internal", "web", "static", ...parts);

// Remove stale fonts before copying: an npm bump can drop or rename font
// files, and cp alone would leave the old ones behind in the tracked tree.
await rm(to("katex", "fonts"), { recursive: true, force: true });
await mkdir(to("katex", "fonts"), { recursive: true });
await cp(from("htmx.org", "dist", "htmx.min.js"), to("htmx.min.js"));
await cp(from("alpinejs", "dist", "cdn.min.js"), to("alpine.min.js"));
await cp(from("mermaid", "dist", "mermaid.min.js"), to("mermaid.min.js"));
await cp(from("katex", "dist", "katex.min.js"), to("katex", "katex.min.js"));
await cp(from("katex", "dist", "katex.min.css"), to("katex", "katex.min.css"));
await cp(from("katex", "dist", "fonts"), to("katex", "fonts"), {
  recursive: true,
});

console.log("vendored htmx, alpine, mermaid, and katex into internal/web/static");