#!/usr/bin/env bash
# Reads the report written by the dependency upgrade opportunities workflow.
#
#   upgrade-findings.sh list <report.md>            prints a JSON array, one element per finding:
#                                                   {n, title, effort, risk, verified, eligible}
#   upgrade-findings.sh section <report.md> <n>     prints the text of finding <n>
#
# A finding is eligible when its effort is XS or S, its risk is low, and it is marked verified. The facts line under
# each title has a fixed shape ("hot path · effort XS · risk low · ✔ verified") that the report prompt prescribes.
set -euo pipefail

mode="${1:?usage: $0 list|section <report.md> [n]}"
report="${2:?missing report file}"

case "$mode" in
list)
  awk '
    function flush() {
      if (n != "") printf "%s\t%s\t%s\t%s\t%s\n", n, title, effort, risk, verified
      n = ""
    }
    /^#### [0-9]+\. / {
      flush()
      n = $2; sub(/\.$/, "", n)
      title = $0; sub(/^#### [0-9]+\. */, "", title)
      effort = ""; risk = ""; verified = "no"
      next
    }
    /^(### |<details>)/ { flush(); next }
    n != "" && effort == "" && /(hot|cold) path · effort / {
      line = $0
      if (match(line, /effort [A-Za-z]+/)) effort = substr(line, RSTART + 7, RLENGTH - 7)
      if (match(line, /risk [A-Za-z]+/)) risk = substr(line, RSTART + 5, RLENGTH - 5)
      if (index(line, "✔ verified") > 0) verified = "yes"
    }
    END { flush() }
  ' "$report" |
    jq -R -s -c '
      split("\n") | map(select(length > 0) | split("\t")) |
      map({n: (.[0] | tonumber), title: .[1], effort: .[2], risk: .[3], verified: (.[4] == "yes")}) |
      map(. + {eligible: ((.effort == "XS" or .effort == "S") and .risk == "low" and .verified)})'
  ;;
section)
  n="${3:?missing finding number}"
  awk -v want="$n" '
    /^#### [0-9]+\. / { cur = $2; sub(/\.$/, "", cur); printing = (cur == want) }
    /^(### |<details>)/ { printing = 0 }
    printing { print }
  ' "$report"
  ;;
*)
  echo "unknown mode: $mode" >&2
  exit 2
  ;;
esac
