#!/bin/bash
# release.sh: build and notarize the version at the top of CHANGELOG.md and put it on
# GitHub as a draft, with the signed file appcast.xml that tells installed apps of it. Run
# it with `make release`. Nothing is public until you publish the draft; that also creates
# the tag. It runs on your Mac, so that the certificate, the update key and the login for
# Apple's notary service never leave it.
set -euo pipefail
unset CDPATH
cd "$(dirname "$0")/.."

fail() {
	printf 'release: %s\n' "$1" >&2
	exit 1
}

# What is released has to be exactly what is on main.
[ -z "$(git status --porcelain)" ] || fail "there are changes that are not committed"
git fetch --quiet origin main
commit=$(git rev-parse HEAD)
[ "$commit" = "$(git rev-parse FETCH_HEAD)" ] || fail "this is not the newest commit of main"

version=$(sed -n 's/^## //p' CHANGELOG.md | head -n 1)
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
	fail "the top heading of CHANGELOG.md is '$version', not a version such as 1.2.0"
tag=v$version
releases=$(gh release list --limit 1000 --json tagName --jq '.[].tagName')
! grep -qxF "$tag" <<<"$releases" || fail "$tag exists on GitHub already, maybe as a draft"

# The installed apps accept an update only with the signature of this key.
swift package --package-path app resolve
sparkle=app/.build/artifacts/sparkle/Sparkle/bin
key=$("$sparkle/generate_keys" --account opload -p) || fail "no update key in the keychain, see docs/development.md"
[ "$key" = "$(plutil -extract SUPublicEDKey raw -o - app/Info.plist)" ] ||
	fail "the update key in the keychain is not the one in app/Info.plist"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
awk '/^## / { if (found++) exit; next } found' CHANGELOG.md >"$tmp/notes.md"
grep -q '[^[:space:]]' "$tmp/notes.md" || fail "CHANGELOG.md says nothing about $version"

make app-notarize
built=$(plutil -extract CFBundleShortVersionString raw -o - Opload.app/Contents/Info.plist)
[ "$built" = "$version" ] || fail "the app says it is $built, not $version"

mkdir "$tmp/update"
zip=$tmp/update/Opload-$version.zip
ditto -c -k --sequesterRsrc --keepParent Opload.app "$zip"
cp "$tmp/notes.md" "${zip%.zip}.md" # the text goes into the appcast
feed=$(plutil -extract SUFeedURL raw -o - app/Info.plist)
"$sparkle/generate_appcast" --account opload --embed-release-notes --maximum-deltas 0 \
	--download-url-prefix "${feed%/latest/*}/download/$tag/" "$tmp/update"
"$sparkle/sign_update" --account opload --verify "$tmp/update/appcast.xml"

gh release create "$tag" "$zip" "$tmp/update/appcast.xml" --draft --target "$commit" \
	--title "Opload $version" --notes-file "$tmp/notes.md"
echo "release: $tag is a draft. Check it on GitHub, then publish it there."
