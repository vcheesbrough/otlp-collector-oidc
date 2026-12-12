#!/bin/sh
# semver-sort.sh: sorts the versions on stdin, X.Y.Z[-pre][+build] one per
# line, by semver precedence, lowest first. sort -V puts X.Y.Z-pre after
# X.Y.Z; semver puts a pre-release below its release, and orders
# pre-releases by their dot-separated identifiers: numeric ones by value and
# below alphanumeric ones, which compare in ASCII order; when every
# identifier of the shorter list matches, it sorts first. Build metadata
# does not count. Used by every version lookup (scripts/version.sh,
# scripts/github-release.sh).
set -eu

# Each version gets a key that sorts byte by byte in that order, then the
# key is cut off again: numbers are zero-padded, a release's key ends in 1
# where a pre-release's has 0, and identifiers are joined with "!", which
# sorts below every character an identifier may hold. The tab after the key
# sorts below "!", so a shorter list of identifiers comes first.
awk '
	function pad(n) {
		n = sprintf("%20s", n)
		gsub(/ /, "0", n)
		return n
	}
	NF == 0 { next }
	{
		v = $0
		sub(/\+.*/, "", v)
		pre = ""
		i = index(v, "-")
		if (i > 0) {
			pre = substr(v, i + 1)
			v = substr(v, 1, i - 1)
		}
		split(v, core, ".")
		key = pad(core[1]) "." pad(core[2]) "." pad(core[3])
		if (pre == "") {
			key = key "1"
		} else {
			key = key "0"
			n = split(pre, ids, ".")
			for (j = 1; j <= n; j++)
				key = key "!" (ids[j] ~ /^[0-9]+$/ ? "0" pad(ids[j]) : "1" ids[j])
		}
		printf "%s\t%s\n", key, $0
	}
' | LC_ALL=C sort | cut -f 2-
