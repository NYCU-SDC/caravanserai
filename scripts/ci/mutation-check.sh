#!/usr/bin/env bash
# Mutation check of the lines changed since a base commit: every condition and
# calculation on them is broken, one at a time, and the unit tests must notice.
#
#   scripts/ci/mutation-check.sh [base]        default base: origin/main
#
# It needs no Docker and prints what the tests missed. Survivors do not make it
# fail; it fails only when the check itself could not run.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
base="$(git merge-base "${1:-origin/main}" HEAD)"
report="$(mktemp)"
trap 'rm -f "$report"' EXIT

status=0
# test/ holds only helpers of the integration suite, which does not run here.
GOTOOLCHAIN=auto go run github.com/go-gremlins/gremlins/cmd/gremlins@v0.10.2 unleash \
	--silent --diff "$base" --exclude-files '^test/' --output "$report" . || status=$?
# 20: Go files changed, but only ones it does not mutate, such as tests.
if ((status == 20)); then
	echo "No changed line to mutate."
	exit 0
fi
((status == 0)) || exit "$status"

jq -r '
	[.files[] | .file_name as $f | .mutations[] | . + {file: $f}] as $all
	| def count($s): [$all[] | select(.status == $s)] | length;
	"Changed lines broken on purpose: \(count("KILLED")) noticed by the unit tests, " +
	"\(count("LIVED")) not noticed, \(count("NOT COVERED")) on lines no unit test runs.",
	($all[] | select(.status == "LIVED")
		| "\(.file):\(.line)\n    now:    \(.original | ltrimstr("\t") | gsub("^\\s+"; ""))\n    broken: \(.mutated | gsub("^\\s+"; ""))")
' "$report" | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"

if [[ -n "${GITHUB_ACTIONS:-}" ]]; then
	jq -r '.files[] | .file_name as $f | .mutations[] | select(.status == "LIVED")
		| "::warning file=\($f),line=\(.line),title=No unit test notices::Tests still pass with: \(.mutated | gsub("^\\s+"; "") | gsub("%"; "%25") | gsub("\n"; "%0A"))"' "$report"
fi
