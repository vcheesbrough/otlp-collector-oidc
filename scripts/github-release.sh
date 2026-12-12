#!/bin/sh
# Publishes the GitHub release of one version, linking it to its image on
# GHCR: the release notes open with the image's package-version page, its
# pull-by-tag and its pull-by-digest. The image links back through its
# org.opencontainers.image.url label (scripts/release-plan.sh). Run by
# release.yml after the image is pushed, from a checkout with every tag;
# by hand, it backfills the release of a version already published.
# Inputs (environment):
#   IMAGE     image name, e.g. ghcr.io/vcheesbrough/otlp-collector-oidc
#   VERSION   the released version, X.Y.Z (the tag is vX.Y.Z)
#   REPO      owner/repo the release is created in
#   DIGEST    the image's digest, as the push reported it; if unset, the
#             one GHCR lists for the version
#   GH        the GitHub CLI, gh by default (the test points it at a stub)
#   ATTEMPTS  how often to look for the version's page, 6 by default
#   PAUSE     seconds between those looks, 10 by default: GHCR lists a
#             version pushed a moment ago only after a short delay
# A release that already exists is left as it is, so a rerun changes
# nothing. The image's url label already names this release when it runs,
# so a version GHCR does not list (late, or the API refused) still gets its
# release, linking the package's page instead. Only a non-GHCR IMAGE or a
# failing create fails it.
set -eu

: "${IMAGE:?}" "${VERSION:?}" "${REPO:?}"
GH=${GH:-gh}
DIGEST=${DIGEST:-}
ATTEMPTS=${ATTEMPTS:-6}
PAUSE=${PAUSE:-10}
tag="v$VERSION"

fail() {
	echo "github-release: $*" >&2
	exit 1
}

if "$GH" release view "$tag" --repo "$REPO" >/dev/null 2>&1; then
	echo "github-release: $tag already has a release, left as it is"
	exit 0
fi

path=${IMAGE#ghcr.io/}
[ "$path" != "$IMAGE" ] || fail "not a GHCR image: $IMAGE"
owner=${path%%/*}
package=$(printf '%s' "${path#*/}" | sed 's|/|%2F|g')
type=$("$GH" api "users/$owner" --jq .type) || type=""
case "$type" in
Organization) scope="orgs/$owner" ;;
*) scope="users/$owner" ;;
esac
# The package version tagged with this version: its page and its digest.
attempt=1
while :; do
	versions=$("$GH" api --paginate "$scope/packages/container/$package/versions?per_page=100" \
		--jq ".[] | select(.metadata.container.tags | index(\"$VERSION\")) | \"\(.html_url) \(.name)\"") || versions=""
	found=$(printf '%s\n' "$versions" | head -n 1)
	[ -z "$found" ] || break
	[ "$attempt" -lt "$ATTEMPTS" ] || break
	attempt=$((attempt + 1))
	sleep "$PAUSE"
done
if [ -n "$found" ]; then
	page=${found% *}
	digest=${DIGEST:-${found#* }}
else
	# The repository's package page: it needs no account-type lookup, which
	# fails along with the listing, and the source label links the two.
	page="https://github.com/$REPO/pkgs/container/$package"
	digest=$DIGEST
	echo "::warning::github-release: GHCR did not list $IMAGE:$VERSION after $ATTEMPTS looks; linking the package page" >&2
fi

notes=$(mktemp)
trap 'rm -f "$notes"' EXIT
cat >"$notes" <<EOF
Image: [\`$IMAGE:$VERSION\`]($page)

\`\`\`sh
docker pull $IMAGE:$VERSION
EOF
[ -z "$digest" ] || echo "docker pull $IMAGE@$digest" >>"$notes"
echo '```' >>"$notes"

set -- --repo "$REPO" --verify-tag --title "$tag" --notes-file "$notes" --generate-notes
# The changes since the release before this one, not since the first commit:
# the highest version below it by semver precedence that is not a
# pre-release, so a release's notes cover its pre-releases too. VERSION is
# listed as well, in case its tag has not been fetched.
previous=$({
	git tag --list 'v[0-9]*.[0-9]*.[0-9]*' | sed 's/^v//'
	echo "$VERSION"
} | "$(dirname "$0")/semver-sort.sh" |
	awk -v v="$VERSION" '$0 == v { print prev; exit } !/-/ { prev = $0 }')
[ -z "$previous" ] || set -- "$@" --notes-start-tag "v$previous"
# Pre-1.0 and pre-release versions are GitHub pre-releases, as they get no
# :latest image.
case "$VERSION" in 0.* | *-*) set -- "$@" --prerelease ;; esac

"$GH" release create "$tag" "$@"
echo "github-release: $tag released, image $page"
