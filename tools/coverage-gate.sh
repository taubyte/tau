#!/usr/bin/env bash
#
# coverage-gate.sh — fail if any package touched by this branch is below the
# coverage threshold. Runs both layers the repo cares about (plain unit tests
# and the `dreaming`-tagged integration sweep) and takes the better of the two
# per package.
#
# Usage:
#   tools/coverage-gate.sh [base-ref]
#
# base-ref defaults to the merge-base with main. Set THRESHOLD to override 80.
#
# Coverage per package is the union of the unit and dreaming layers, measured in
# one dreaming-tagged run of PKG/... with -coverpkg=PKG (see cover() below).

set -euo pipefail

MODULE="github.com/taubyte/tau"
THRESHOLD="${THRESHOLD:-80}"
BASE="${1:-$(git merge-base HEAD main)}"

# Packages exempt from the gate: generated code and dream-only test harnesses
# where a coverage number is meaningless. Matched as substrings of the import
# path. Keep this list short and justified — every entry weakens the gate.
EXEMPT=(
	"/pkg/tcc/taubyte/v2/wasm" # GOOS=js only, cannot run under host go test
	"/pkg/containers/backends/conformance" # a test library only the backends' integration runs call, measured by make cover-containers
	"/pkg/proto/gen/" # buf generate output, never edited by hand; the services serving it measure it
)

is_exempt() {
	local pkg="$1"
	for e in "${EXEMPT[@]}"; do
		if [[ "$e" == *'$' ]]; then
			# Anchored: exact package match only (won't catch child packages).
			[[ "$pkg" == "${e%\$}" ]] && return 0
		else
			[[ "$pkg" == *"$e"* ]] && return 0
		fi
	done
	return 1
}

# Touched Go package dirs (skip deletions; a dir with no remaining .go files
# is dropped by the go-list step below).
mapfile -t dirs < <(
	git diff --name-only --diff-filter=d "$BASE"...HEAD -- '*.go' \
		| xargs -r -n1 dirname \
		| sort -u
)

if [[ ${#dirs[@]} -eq 0 ]]; then
	echo "coverage-gate: no touched Go packages vs $BASE — nothing to check."
	exit 0
fi

# Resolve dirs to import paths (drops non-package dirs and test-only packages —
# a package whose only sources are _test.go files has nothing to cover).
pkgs=()
for d in "${dirs[@]}"; do
	p=$(go list "./$d" 2>/dev/null) || continue
	gofiles=$(go list -f '{{len .GoFiles}}' "./$d" 2>/dev/null || echo 0)
	[[ "$gofiles" -gt 0 ]] && pkgs+=("$p")
done

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# cover PKG -> prints the package's coverage percent, or FAIL on a test error.
#
# One dreaming-tagged run of PKG/... measures the true union: unit tests build
# under the dreaming tag too, and PKG/... pulls in sibling test packages (e.g.
# services/worker/dream) whose coverage -coverpkg attributes back to PKG. So a
# service exercised only through an external _test package is still counted.
#
# Heavy dreaming suites can flake under the cumulative load of a full gate run
# (many clouds back-to-back), so a failed run is retried once; the per-package
# output is kept in $tmp/<pkg>.log for diagnosis.
cover() {
	local pkg="$1"
	local out="$tmp/$(echo "$pkg" | tr / _).out"
	local log="$tmp/$(echo "$pkg" | tr / _).log"
	local attempt
	for attempt in 1 2; do
		# Heavy dreaming suites under coverage instrumentation can exceed go
		# test's default 10m timeout, so raise it well past any real run.
		if env GOMEMLIMIT=4GiB go test -p 1 -tags dreaming -timeout 30m -covermode=set \
			-coverpkg="$pkg" -coverprofile="$out" "$pkg/..." >"$log" 2>&1; then
			if [[ ! -s "$out" ]]; then
				echo "0.0"
				return
			fi
			go tool cover -func="$out" 2>/dev/null | awk '/^total:/ {gsub(/%/,"",$3); print $3}'
			return
		fi
	done
	echo "FAIL"
}

printf '%-72s %10s %s\n' "PACKAGE" "COVERAGE" ""
printf '%s\n' "$(printf '%.0s-' {1..92})"

failed=0
for pkg in "${pkgs[@]}"; do
	short="${pkg#$MODULE}"
	if is_exempt "$short"; then
		printf '%-72s %10s %s\n' "$short" "-" "EXEMPT"
		continue
	fi

	c=$(cover "$pkg")
	if [[ "$c" == "FAIL" ]]; then
		printf '%-72s %10s %s\n' "$short" "FAIL" "(build/test error)"
		failed=1
		continue
	fi

	mark="ok"
	if awk -v c="$c" -v t="$THRESHOLD" 'BEGIN{exit !(c < t)}'; then
		mark="LOW"
		failed=1
	fi
	printf '%-72s %9s%% %s\n' "$short" "$c" "$mark"
done

echo
if [[ $failed -ne 0 ]]; then
	echo "coverage-gate: FAILED — some touched package is below ${THRESHOLD}% (or a test failed)."
	exit 1
fi
echo "coverage-gate: PASS — all touched packages ≥ ${THRESHOLD}%."
