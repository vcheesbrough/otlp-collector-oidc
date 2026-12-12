#!/bin/sh
# versions-check_test.sh: versions-check.sh passes on the repository and fails
# on each way a pin can leave the collector release, run against a copy of
# go.mod, go.sum and builder.yaml it edits. Moving a pin reads that version's
# go.mod from the module cache (the proxy, the first time), and -mod=mod lets
# the copy's go.sum take its checksum.
set -eu
here=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GOFLAGS=-mod=mod
contrib=github.com/open-telemetry/opentelemetry-collector-contrib
fresh() {
	rm -rf "$tmp/r"
	mkdir -p "$tmp/r"
	cp "$here/go.mod" "$here/go.sum" "$here/builder.yaml" "$tmp/r/"
}
# move MODULE VERSION FILE...: requires MODULE at VERSION in each FILE.
move() {
	module=$1 version=$2
	shift 2
	for f in "$@"; do
		grep -q "$module v" "$tmp/r/$f" || { echo "FAIL: $module is not in $f" >&2; exit 1; }
		sed -i "s|\($module\) v[^ ]*|\1 $version|" "$tmp/r/$f"
	done
}
# expect pass|fail DESCRIPTION [MESSAGE]: a failure must also print MESSAGE.
expect() {
	if "$here/scripts/versions-check.sh" "$tmp/r" >"$tmp/out" 2>&1; then got=pass; else got=fail; fi
	if [ "$got" = "$1" ] && { [ $# -lt 3 ] || grep -qF -- "$3" "$tmp/out"; }; then
		echo "ok: $2"
		return
	fi
	echo "FAIL: $2: got $got, want $1${3:+ printing \"$3\"}" >&2
	sed 's/^/  /' "$tmp/out" >&2
	exit 1
}

fresh
expect pass "the repository as it is"

fresh
move $contrib/processor/attributesprocessor v0.166.0 go.mod builder.yaml
expect fail "a pin moved one release back, in go.mod too" \
	"attributesprocessor v0.166.0 does not belong to the pinned collector release: it requires go.opentelemetry.io/collector/component v1.72.0, go.mod has v1.73.0"

fresh
move $contrib/processor/transformprocessor v0.166.0 go.mod builder.yaml
expect fail "a pin on its own version line moved one release back" \
	"transformprocessor v0.166.0 does not belong to the pinned collector release"

fresh
move go.opentelemetry.io/collector/confmap/provider/envprovider v1.72.0 go.mod builder.yaml
expect fail "a provider moved one release back" \
	"envprovider v1.72.0 does not belong to the pinned collector release: it requires go.opentelemetry.io/collector/confmap v1.72.0"

fresh
move $contrib/processor/attributesprocessor v0.166.0 builder.yaml
expect fail "a pin builder.yaml and go.mod disagree on" \
	"attributesprocessor: builder.yaml pins v0.166.0, go.mod has v0.167.0"

fresh
echo "  - gomod: go.opentelemetry.io/collector/featuregate v1.73.0" >>"$tmp/r/builder.yaml"
expect fail "a pin that requires no collector core module" \
	"featuregate v1.73.0 requires no collector core module"

fresh
move go.opentelemetry.io/collector/cmd/mdatagen v0.166.0 go.mod
expect fail "mdatagen moved one release back" \
	"cmd/mdatagen v0.166.0 does not belong to the pinned collector release"

fresh
move go.opentelemetry.io/collector/cmd/builder v0.166.0 go.mod
expect fail "ocb moved one release back" \
	"cmd/builder: go.mod has v0.166.0, mdatagen is v0.167.0"
