#!/usr/bin/env bash
# Builds the repo, then vets and tests the packages the personal patch stack changes.
# A test that also fails at the upstream base tag is upstream's failure and does not fail the build.
set -euo pipefail

base=$(git describe --tags --abbrev=0 --match 'v[0-9]*' HEAD)
mapfile -t pkg_list < <(
	git diff --name-only "$base" HEAD -- '*.go' |
		xargs -r -n1 dirname |
		sort -u |
		while IFS= read -r d; do
			if compgen -G "$d/*.go" >/dev/null; then
				[ "$d" = "." ] && echo "." || echo "./$d"
			fi
		done
)
echo "base $base, packages: ${pkg_list[*]:-(none)}"

echo "=== go build ./... ==="
go build ./...

[ "${#pkg_list[@]}" -gt 0 ] || exit 0

echo "=== go vet ==="
go vet "${pkg_list[@]}"

echo "=== go test ==="
pkgs=$(printf '%s\n' "${pkg_list[@]}")
out=$RUNNER_TEMP/personal-test
mkdir -p "$out"

# Upstream's timing-sensitive tests flake under CI load, so failed tests rerun twice.
if go run gotest.tools/gotestsum@v1.13.0 --format testname --rerun-fails=2 --rerun-fails-max-failures=100 --jsonfile "$out/head.json" \
	--packages="$pkgs" -- -count=1; then
	exit 0
fi

# "<package> <test>" for each top-level test whose last run failed.
jq -r 'select(.Test != null and (.Test | contains("/") | not) and (.Action == "pass" or .Action == "fail"))
	| "\(.Package) \(.Test) \(.Action)"' "$out/head.json" |
	awk '{s[$1" "$2] = $3} END {for (k in s) if (s[k] == "fail") print k}' | sort >"$out/head-fails"

# A package can fail with no failing test (build error, panic, TestMain): nothing to compare.
# Reruns keep the earlier package-level fail events, so compare with every test failure, final or not.
broken=$(comm -23 \
	<(jq -r 'select(.Test == null and .Action == "fail") | .Package' "$out/head.json" | sort -u) \
	<(jq -r 'select(.Test != null and .Action == "fail") | .Package' "$out/head.json" | sort -u))
if [ -n "$broken" ]; then
	echo "::error::Failed outside any test: $broken"
	exit 1
fi

git worktree add -q --detach "$out/base" "$base"
: >"$out/base-fails"
for pkg in $(cut -d' ' -f1 "$out/head-fails" | sort -u); do
	re=$(awk -v p="$pkg" '$1 == p {print "^" $2 "$"}' "$out/head-fails" | paste -sd'|')
	# A package or test missing at the base produces no failures, so it counts as the stack's.
	(cd "$out/base" && go test -json -count=5 -run "$re" "$pkg" || true) |
		jq -r 'select(.Test != null and .Action == "fail") | "\(.Package) \(.Test)"' >>"$out/base-fails"
done
sort -u -o "$out/base-fails" "$out/base-fails"

echo "Failing at $base too (upstream):"
comm -12 "$out/head-fails" "$out/base-fails" | sed 's/^/  /'
stack=$(comm -23 "$out/head-fails" "$out/base-fails")
if [ -n "$stack" ]; then
	echo "::error::Failing only with the patch stack:"
	echo "$stack" | sed 's/^/  /'
	exit 1
fi
