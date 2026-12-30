#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only

# Prints, as a JSON array, the direct Go module version bumps that go.mod went through between two commits, plus the
# Go release itself when the go directive moved to a newer release.
#
# Usage: go-dependency-bumps.sh <base-commit> <head-commit>
#
# Each element is {"module", "from", "to", "kind"} where kind is "major", "minor" or "patch". The Go release is the
# element whose module is "go", for example {"module": "go", "from": "1.27.3", "to": "1.28.0", "kind": "minor"}. It
# only appears when the release (1.27 to 1.28) changes: a patch release carries fixes and no new features to adopt.
# Left out: indirect requirements (the repository has no call sites for them), bumps to a pseudo-version (no release
# notes to read), requirements that only moved within go.mod with the same version, new and removed requirements (not
# bumps), and replace directives (maintained by hand).

set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: $0 <base-commit> <head-commit>" >&2
  exit 2
fi

# The version in the go directive of a commit's go.mod, for example 1.27.3. Empty if there is none.
go_directive() {
  # Read all of the input: quitting early would kill git with SIGPIPE, which pipefail turns into a failure.
  git show "$1:go.mod" 2>/dev/null | awk '$1 == "go" && !found { print $2; found = 1 }'
}

# The release a Go version belongs to, for example 1.27 for 1.27.3 and for 1.27rc1.
go_release() {
  sed -E 's/^([0-9]+)\.([0-9]+).*/\1.\2/' <<<"$1"
}

go_entry='[]'
go_from=$(go_directive "$1")
go_to=$(go_directive "$2")
if [ -n "$go_from" ] && [ -n "$go_to" ] && [ "$(go_release "$go_from")" != "$(go_release "$go_to")" ]; then
  go_entry=$(jq -n -c --arg from "$go_from" --arg to "$go_to" \
    '[{module: "go", from: $from, to: $to, kind: (if ($from | split(".")[0]) != ($to | split(".")[0]) then "major" else "minor" end)}]')
fi

git diff -U0 --no-color "$1" "$2" -- go.mod |
  awk '
    # Requirement lines inside a require block start with a tab. The header lines (---, +++, @@) never do.
    /^[-+][ \t]/ {
      sign = substr($0, 1, 1)
      $0 = substr($0, 2)
      if ($0 ~ /=>/) next
      direct = !($3 == "//" && $4 == "indirect")
      if (sign == "-") { from[$1] = $2; seen[$1] = 1 } else { to[$1] = $2; seen[$1] = 1 }
      if (direct) isdirect[$1] = 1
    }
    END {
      for (m in seen) if (m in from && m in to && (m in isdirect)) printf "%s\t%s\t%s\n", m, from[m], to[m]
    }' |
  jq -R -s -c '
    def parse: sub("\\+incompatible$"; "") | capture("^v(?<major>[0-9]+)\\.(?<minor>[0-9]+)\\.(?<patch>[0-9]+)(?<rest>.*)$");
    def pseudo: test("[-.][0-9]{14}-[0-9a-f]{12}$");
    [ split("\n")[] | select(length > 0) | split("\t") | {module: .[0], from: .[1], to: .[2]} ]
    | map(select(.from != .to))
    | map(select(.to | pseudo | not))
    | map(. + {a: (.from | parse), b: (.to | parse)})
    | map(. + {kind: (if .a.major != .b.major then "major" elif .a.minor != .b.minor then "minor" else "patch" end)})
    | map({module, from, to, kind})' |
  jq -c --argjson go "$go_entry" '$go + . | sort_by(.module)'
