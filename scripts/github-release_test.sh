#!/bin/sh
# Tests scripts/github-release.sh against a stub gh (GH) that answers from
# canned files and records what it was asked, in throwaway git repositories.
set -eu

script=$(cd "$(dirname "$0")" && pwd)/github-release.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failures=0

# The stub: STUB is its state directory.
#   exists     present: the release already exists
#   type       the owner's account type (User if absent)
#   apifail    present: every gh api call fails
#   versions   the package versions, as the REST API lists them
#   late       present: the first versions listing is empty, as GHCR's can
#              be just after a push
#   createfail present: release create fails
# It records every call in calls, the create arguments one per line in
# create, and the notes file's contents in notes.
cat >"$work/gh" <<'EOF'
#!/bin/sh
set -eu
echo "$*" >>"$STUB/calls"
case "$1 $2" in
"release view") [ -e "$STUB/exists" ] ;;
"release create")
	[ ! -e "$STUB/createfail" ] || { echo "HTTP 422" >&2; exit 1; }
	shift 2
	printf '%s\n' "$@" >"$STUB/create"
	while [ $# -gt 0 ]; do
		[ "$1" != --notes-file ] || cp "$2" "$STUB/notes"
		shift
	done
	;;
api*)
	[ ! -e "$STUB/apifail" ] || { echo "HTTP 403" >&2; exit 1; }
	shift
	[ "$1" != --paginate ] || shift
	path=$1 jq=$3
	case "$path" in
	users/*/packages/* | orgs/*/packages/*)
		if [ -e "$STUB/late" ]; then
			rm "$STUB/late"
			echo '[]' | jq -r "$jq"
		else
			jq -r "$jq" "$STUB/versions"
		fi
		;;
	users/*) echo "{\"type\":\"$(cat "$STUB/type" 2>/dev/null || echo User)\"}" | jq -r "$jq" ;;
	*) echo "stub gh: unexpected api $path" >&2; exit 1 ;;
	esac
	;;
*) echo "stub gh: unexpected $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$work/gh"

versions='[
 {"html_url":"https://ghcr.example/v/4","name":"sha256:edge","metadata":{"container":{"tags":["edge"]}}},
 {"html_url":"https://ghcr.example/v/3","name":"sha256:untagged","metadata":{"container":{"tags":[]}}},
 {"html_url":"https://ghcr.example/v/2","name":"sha256:fourteen","metadata":{"container":{"tags":["0.14.0"]}}},
 {"html_url":"https://ghcr.example/v/1","name":"sha256:one","metadata":{"container":{"tags":["1.0.0","latest"]}}}
]'

# scenario NAME [TAG...]: a fresh stub state and a repository tagged
# as given; leaves STUB and DIR set.
scenario() {
	name=$1
	shift
	STUB="$work/$name/stub" DIR="$work/$name/repo"
	mkdir -p "$STUB" "$DIR"
	printf '%s\n' "$versions" >"$STUB/versions"
	git -C "$DIR" init -q
	git -C "$DIR" -c user.name=t -c user.email=t@t commit -q --allow-empty -m first
	for t in "$@"; do git -C "$DIR" -c user.name=t -c user.email=t@t tag -a "$t" -m "$t"; done
}

# run IMAGE VERSION [DIGEST]: runs the script in DIR, prints ok or FAIL.
run() {
	if (cd "$DIR" && STUB=$STUB GH="$work/gh" ATTEMPTS=2 PAUSE=0 IMAGE=$1 VERSION=$2 DIGEST=${3:-} REPO=o/r "$script") >"$STUB/out" 2>&1; then
		echo ok
	else
		echo FAIL
	fi
}

# expect NAME CONDITION...: CONDITION is a test that must hold.
expect() {
	name=$1
	shift
	if "$@"; then
		echo "ok   $name"
	else
		echo "FAIL $name ($*)"
		sed 's/^/  /' "$STUB/out" "$STUB/calls" 2>/dev/null || true
		failures=$((failures + 1))
	fi
}
has() { grep -qxF -- "$2" "$STUB/$1"; }
hasnt() { ! grep -qxF -- "$2" "$STUB/$1" 2>/dev/null; }
notcreated() { [ ! -e "$STUB/create" ]; }

scenario iteration v0.12.0 v0.13.0 v0.13.1 v0.14.0
expect "an iteration release succeeds" [ "$(run ghcr.io/o/p 0.14.0)" = ok ]
expect "it is created for the version's tag" [ "$(head -n 1 "$STUB/create")" = v0.14.0 ]
expect "the tag must already exist" has create --verify-tag
expect "its title is the tag" has create v0.14.0
expect "the notes are generated" has create --generate-notes
expect "the changes start at the previous release" has create v0.13.1
expect "a 0.x version is a pre-release" has create --prerelease
expect "it reads the owner's package versions" has calls "api --paginate users/o/packages/container/p/versions?per_page=100 --jq .[] | select(.metadata.container.tags | index(\"0.14.0\")) | \"\(.html_url) \(.name)\""
expect "the notes link the image's package-version page" has notes 'Image: [`ghcr.io/o/p:0.14.0`](https://ghcr.example/v/2)'
expect "the notes pull by tag" has notes 'docker pull ghcr.io/o/p:0.14.0'
expect "the notes pull by digest" has notes 'docker pull ghcr.io/o/p@sha256:fourteen'

scenario first v0.14.0
expect "the first release succeeds" [ "$(run ghcr.io/o/p 0.14.0)" = ok ]
expect "with no earlier release, the changes start at the beginning" hasnt create --notes-start-tag

scenario stable v0.14.0 v1.0.0
expect "a stable release succeeds" [ "$(run ghcr.io/o/p 1.0.0)" = ok ]
expect "a stable version is not a pre-release" hasnt create --prerelease
expect "the MVP's changes start at the iteration it sits beside" has create v0.14.0
expect "a stable release links its own image" has notes 'Image: [`ghcr.io/o/p:1.0.0`](https://ghcr.example/v/1)'

# A pre-release sorts below its release, and notes never start at one.
scenario prerelease v0.14.0 v0.15.0-rc.1 v0.15.0 v0.15.1
expect "a release after a pre-release beside its release succeeds" [ "$(run ghcr.io/o/p 0.15.1)" = ok ]
expect "its changes start at the release, not the pre-release" has create v0.15.0
scenario prereleased v0.14.0 v0.15.0-rc.1 v0.15.0
expect "a release of a pre-released version succeeds" [ "$(run ghcr.io/o/p 0.15.0)" = ok ]
expect "its changes start at the release before, covering the pre-release" has create v0.14.0
scenario rc v0.15.0 v0.16.0-rc.1 v0.16.0-rc.2
expect "a second pre-release succeeds" [ "$(run ghcr.io/o/p 0.16.0-rc.2)" = ok ]
expect "a pre-release's changes start at the last release, not a pre-release" has create v0.15.0
expect "a pre-release is a GitHub pre-release" has create --prerelease
scenario backfill v0.15.0 v0.16.0-rc.1 v0.16.0
expect "a pre-release backfilled after its release succeeds" [ "$(run ghcr.io/o/p 0.16.0-rc.1)" = ok ]
expect "a backfilled pre-release's changes start below it, not at its release" has create v0.15.0

scenario unfetched v0.14.0
expect "a version whose tag is not fetched succeeds" [ "$(run ghcr.io/o/p 0.15.0)" = ok ]
expect "a version whose tag is not fetched still starts at the previous release" has create v0.14.0

scenario org v0.14.0
echo Organization >"$STUB/type"
expect "an organisation's image succeeds" [ "$(run ghcr.io/o/p 0.14.0)" = ok ]
expect "an organisation's package is read from orgs/" grep -q '^api --paginate orgs/o/packages/container/p/versions' "$STUB/calls"

scenario nested v0.14.0
expect "an image in a sub-path succeeds" [ "$(run ghcr.io/o/team/p 0.14.0)" = ok ]
expect "a package name with a slash is escaped" grep -q '^api --paginate users/o/packages/container/team%2Fp/versions' "$STUB/calls"

scenario rerun v0.14.0
: >"$STUB/exists"
expect "a release that exists already succeeds" [ "$(run ghcr.io/o/p 0.14.0)" = ok ]
expect "a release that exists already is left as it is" notcreated

scenario late v0.14.0
: >"$STUB/late"
expect "an image GHCR lists late succeeds" [ "$(run ghcr.io/o/p 0.14.0)" = ok ]
expect "an image GHCR lists late is still linked" has notes 'Image: [`ghcr.io/o/p:0.14.0`](https://ghcr.example/v/2)'

scenario pushed v0.14.0
expect "a release given the pushed digest succeeds" [ "$(run ghcr.io/o/p 0.14.0 sha256:pushed)" = ok ]
expect "the notes pull by the pushed digest" has notes 'docker pull ghcr.io/o/p@sha256:pushed'

# The url label already names the release: a version GHCR does not list
# still gets one, linking the package's page.
scenario missing v0.15.0
expect "a version GHCR does not list still succeeds" [ "$(run ghcr.io/o/p 0.15.0 sha256:pushed)" = ok ]
expect "a version GHCR does not list is looked for ATTEMPTS times" [ "$(grep -c packages/container "$STUB/calls")" = 2 ]
expect "a version GHCR does not list is still released" has create v0.15.0
expect "a version GHCR does not list links the package's page" has notes 'Image: [`ghcr.io/o/p:0.15.0`](https://github.com/o/r/pkgs/container/p)'
expect "a version GHCR does not list keeps the pushed digest" has notes 'docker pull ghcr.io/o/p@sha256:pushed'

scenario nodigest v0.15.0
expect "with no digest known it still succeeds" [ "$(run ghcr.io/o/p 0.15.0)" = ok ]
expect "with no digest known the notes pull by tag" has notes 'docker pull ghcr.io/o/p:0.15.0'
expect "with no digest known the notes leave out the digest" sh -c '! grep -q "@" "$1"' - "$STUB/notes"

scenario apifail v0.14.0
: >"$STUB/apifail"
expect "a failing GitHub API still succeeds" [ "$(run ghcr.io/o/p 0.14.0 sha256:pushed)" = ok ]
expect "a failing GitHub API still releases, linking the package's page" has notes 'Image: [`ghcr.io/o/p:0.14.0`](https://github.com/o/r/pkgs/container/p)'

scenario orgapifail v0.14.0
echo Organization >"$STUB/type"
: >"$STUB/apifail"
expect "an organisation's image with a failing GitHub API still succeeds" [ "$(run ghcr.io/o/p 0.14.0 sha256:pushed)" = ok ]
expect "an organisation's fallback is the repository's package page" has notes 'Image: [`ghcr.io/o/p:0.14.0`](https://github.com/o/r/pkgs/container/p)'

scenario createfail v0.14.0
: >"$STUB/createfail"
expect "a failing create fails the release" [ "$(run ghcr.io/o/p 0.14.0)" = FAIL ]

scenario notghcr v0.14.0
expect "an image not on GHCR fails" [ "$(run docker.io/o/p 0.14.0)" = FAIL ]

[ "$failures" -eq 0 ] || { echo "$failures failed" >&2; exit 1; }
