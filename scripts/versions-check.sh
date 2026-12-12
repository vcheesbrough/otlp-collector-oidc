#!/bin/sh
# versions-check.sh: every module builder.yaml pins, and the ocb and mdatagen
# tools, belong to one collector release, the one go.mod is on.
#
#  1. Each module builder.yaml pins is required at the same version in go.mod.
#  2. Each pinned module, and mdatagen, belongs to go.mod's release: its own
#     go.mod (read from the module cache) requires every collector core
#     module below that it requires at the version this go.mod does, and it
#     requires at least one of them. Contrib modules version on more than one
#     line (transformprocessor is v1.x beside contrib's v0.x), so no pin's own
#     version names the release; what it was built against does.
#  3. ocb (cmd/builder) requires none of them, so it must be mdatagen's
#     version: the two are released together from the core repository.
#
# The repository root is $1, the current directory by default (the test
# points it at a copy).
set -eu
cd "${1:-.}"

# The core modules every collector component is built against; go.mod's
# versions of them are the release.
anchors="go.opentelemetry.io/collector/component go.opentelemetry.io/collector/pdata go.opentelemetry.io/collector/confmap go.opentelemetry.io/collector/featuregate"
builder=go.opentelemetry.io/collector/cmd/builder
mdatagen=go.opentelemetry.io/collector/cmd/mdatagen

fail() {
	echo "versions-check: $*" >&2
	status=1
}

# required GOMOD MODULE: the version GOMOD requires MODULE at, if it does.
required() {
	awk -v m="$2" '
		$1 == "require" && $2 == "(" { block = 1; next }
		block && $1 == ")" { block = 0; next }
		block && $1 == m { print $2 }
		$1 == "require" && $2 == m { print $3 }
	' "$1"
}

# selected MODULE: the version go.mod requires MODULE at.
selected() {
	printf '%s\n' "$selected" | awk -v m="$1" '$1 == m { print $2 }'
}

# belongs MODULE VERSION GOMOD: MODULE@VERSION, whose go.mod is GOMOD, was
# built against go.mod's release.
belongs() {
	seen=0
	for anchor in $anchors; do
		got=$(required "$3" "$anchor")
		[ -n "$got" ] || continue
		seen=1
		want=$(selected "$anchor")
		[ "$got" = "$want" ] ||
			fail "$1 $2 does not belong to the pinned collector release: it requires $anchor $got, go.mod has $want"
	done
	[ "$seen" = 1 ] ||
		fail "$1 $2 requires no collector core module, so its release cannot be told"
}

status=0
# "  - gomod: <module> <version>" lines; v0.0.0 is this repository itself.
pins=$(grep -E '^[[:space:]]*- gomod:' builder.yaml | awk '$4 != "v0.0.0" { print $3, $4 }')
# Every go list starts slowly, so each kind of lookup is one call.
# shellcheck disable=SC2046,SC2086 # one word per module
selected=$(go list -m -f '{{.Path}} {{.Version}}' $anchors $builder $mdatagen $(printf '%s\n' "$pins" | awk '{ print $1 }'))
while read -r module version; do
	[ -n "$module" ] || continue
	actual=$(selected "$module")
	[ "$actual" = "$version" ] ||
		fail "$module: builder.yaml pins $version, go.mod has $actual"
done <<EOF
$pins
EOF

tools=$(selected "$mdatagen")
# The go.mod of each pinned module at its pin, and of mdatagen, from the
# module cache.
# shellcheck disable=SC2046 # one word per module
gomods=$(go list -m -f '{{.Path}} {{.Version}} {{.GoMod}}' "$mdatagen@$tools" $(printf '%s\n' "$pins" | awk '{ print $1 "@" $2 }')) || {
	fail "cannot read the go.mod of every pinned module"
	exit 1
}
while read -r module version gomod; do
	belongs "$module" "$version" "$gomod"
done <<EOF
$gomods
EOF

ocb=$(selected "$builder")
[ "$ocb" = "$tools" ] ||
	fail "$builder: go.mod has $ocb, mdatagen is $tools; the two are released together"
exit $status
