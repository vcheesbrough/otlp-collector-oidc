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
#   GH        the GitHub CLI, gh by default (the test points it at a stub)
#   ATTEMPTS  how often to look for the image before giving up, 6 by default
#   PAUSE     seconds between those looks, 10 by default: GHCR lists a
#             version pushed a moment ago only after a short delay
# A release that already exists is left as it is, so a rerun changes
# nothing. A version with no image fails: there is nothing to link.
set -eu

: "${IMAGE:?}" "${VERSION:?}" "${REPO:?}"
GH=${GH:-gh}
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
type=$("$GH" api "users/$owner" --jq .type)
case "$type" in
Organization) scope="orgs/$owner" ;;
*) scope="users/$owner" ;;
esac
# The package version tagged with this version: its page and its digest.
attempt=1
while :; do
	versions=$("$GH" api --paginate "$scope/packages/container/$package/versions?per_page=100" \
		--jq ".[] | select(.metadata.container.tags | index(\"$VERSION\")) | \"\(.html_url) \(.name)\"")
	found=$(printf '%s\n' "$versions" | head -n 1)
	[ -z "$found" ] || break
	[ "$attempt" -lt "$ATTEMPTS" ] || fail "$IMAGE:$VERSION is not on GHCR after $ATTEMPTS looks"
	attempt=$((attempt + 1))
	sleep "$PAUSE"
done
page=${found% *}
digest=${found#* }

notes=$(mktemp)
trap 'rm -f "$notes"' EXIT
cat >"$notes" <<EOF
Image: [\`$IMAGE:$VERSION\`]($page)

\`\`\`sh
docker pull $IMAGE:$VERSION
docker pull $IMAGE@$digest
\`\`\`
EOF

set -- --repo "$REPO" --verify-tag --title "$tag" --notes-file "$notes" --generate-notes
# The changes since the release before this one, not since the first commit.
previous=$(git tag --list 'v[0-9]*.[0-9]*.[0-9]*' | sed 's/^v//' | sort -V |
	awk -v v="$VERSION" '$0 == v { print prev; exit } { prev = $0 }')
[ -z "$previous" ] || set -- "$@" --notes-start-tag "v$previous"
# Pre-1.0 and pre-release versions are GitHub pre-releases, as they get no
# :latest image.
case "$VERSION" in 0.* | *-*) set -- "$@" --prerelease ;; esac

"$GH" release create "$tag" "$@"
echo "github-release: $tag released, image $page"
