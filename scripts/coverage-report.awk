# Formats linecov.awk output as a GitHub-flavored Markdown coverage table.
# Input (tab-separated): TOTAL<TAB>covered<TAB>total<TAB>pct
#                        DIR<TAB>path<TAB>covered<TAB>total<TAB>pct
# Variables: mn = minimum passing coverage, tg = target coverage,
#            total_tier = label for the total row's status.
BEGIN {
  print "| Scope | Covered lines | Line Coverage | Status |"
  print "|-------|--------------:|--------------:|--------|"
}
$1 == "TOTAL" {
  total = sprintf("| **Total** | %d / %d | **%.2f%%** | %s |\n", $2, $3, $4, total_tier)
}
$1 == "DIR" {
  rows[++n] = sprintf("| %s | %d / %d | %.1f%% | %s |\n", $2, $3, $4, $5, tier($5))
}
END {
  if (total != "") printf "%s", total
  for (i = 1; i <= n; i++) printf "%s", rows[i]
}
function tier(c) {
  if (c + 0 >= 100) return "🌟"
  if (c + 0 >= tg + 0) return "✅"
  if (c + 0 >= mn + 0) return "⚠️"
  return "❌"
}
