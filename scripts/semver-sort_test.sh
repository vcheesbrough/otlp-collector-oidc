#!/bin/sh
# semver-sort_test.sh: semver-sort.sh orders versions by semver precedence.
set -eu
sorter=$(cd "$(dirname "$0")" && pwd)/semver-sort.sh
failures=0

# check NAME WANT INPUT...: sorting the INPUT lines gives the WANT lines,
# space-separated.
check() {
	name=$1 want=$2
	shift 2
	got=$(printf '%s\n' "$@" | "$sorter" | tr '\n' ' ' | sed 's/ $//')
	if [ "$got" = "$want" ]; then
		echo "ok   $name"
	else
		echo "FAIL $name"
		echo "  want: $want"
		echo "  got:  $got"
		failures=$((failures + 1))
	fi
}

check "numbers compare by value, field by field" \
	"0.9.0 0.9.10 0.10.0 1.0.0 10.0.0" \
	10.0.0 0.10.0 1.0.0 0.9.10 0.9.0
check "a pre-release sorts below its release" \
	"0.14.0 0.15.0-rc.1 0.15.0 0.15.1" \
	0.15.0 0.15.1 0.15.0-rc.1 0.14.0
check "pre-releases sort by their identifiers (semver.org's example)" \
	"1.0.0-alpha 1.0.0-alpha.1 1.0.0-alpha.beta 1.0.0-beta 1.0.0-beta.2 1.0.0-beta.11 1.0.0-rc.1 1.0.0" \
	1.0.0 1.0.0-rc.1 1.0.0-beta.11 1.0.0-beta.2 1.0.0-beta 1.0.0-alpha.beta 1.0.0-alpha.1 1.0.0-alpha
check "a numeric identifier sorts below an alphanumeric one" \
	"1.0.0-9 1.0.0-10 1.0.0-a" \
	1.0.0-a 1.0.0-10 1.0.0-9
check "an identifier sorts below a longer one it begins" \
	"1.0.0-alpha.z 1.0.0-alpha-1 1.0.0-alphabet" \
	1.0.0-alphabet 1.0.0-alpha-1 1.0.0-alpha.z
check "build metadata does not count" \
	"1.0.0-rc.1+b 1.0.0+a 1.0.1" \
	1.0.1 1.0.0+a 1.0.0-rc.1+b
check "no input gives no output" ""

[ "$failures" -eq 0 ] || { echo "$failures failed" >&2; exit 1; }
