#!/bin/bash
# verify-bundle.sh APP: check an assembled Opload.app (macOS). Exits non-zero
# with one reason line for the first check that fails. The layout comes first, so
# that a broken bundle is named for what is wrong with it and not only for its
# signature; the embedded binary runs last, after its signature has been checked.
set -euo pipefail
unset CDPATH # with it, cd can print the directory

fail() {
	printf 'verify-bundle: %s\n' "$1" >&2
	exit 1
}

[ $# -eq 1 ] || fail "usage: verify-bundle.sh APP"
[ -d "$1" ] || fail "no bundle at $1"
app=$(cd "$1" && pwd -P)
plist=$app/Contents/Info.plist
helper=$app/Contents/Helpers/opload
main=$app/Contents/MacOS/OploadApp

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# Layout.
find "$app" -type l >"$tmp/links"
while IFS= read -r link; do
	target=$(realpath "$link" 2>/dev/null) || fail "dangling symlink: ${link#"$app"/}"
	case $target in
	"$app"/*) ;;
	*) fail "symlink points outside the bundle: ${link#"$app"/}" ;;
	esac
done <"$tmp/links"

for exe in "$main" "$helper"; do
	name=${exe#"$app"/}
	[ -e "$exe" ] || fail "missing $name"
	[ ! -L "$exe" ] && [ -f "$exe" ] || fail "$name is not a regular file"
	[ -x "$exe" ] || fail "$name is not executable"
done

# The icon, the accent colour, the changelog, the licenses.
for resource in Opload.icns Assets.car CHANGELOG.md LICENSE ThirdPartyLicenses.txt; do
	resource=Contents/Resources/$resource
	[ ! -L "$app/$resource" ] && [ -f "$app/$resource" ] || fail "$resource is missing or not a regular file"
done

# What the command says it was built from, against the licenses that come with it.
go version -m "$helper" >"$tmp/built" 2>/dev/null || fail "cannot read what the embedded opload was built from"
awk '$1 == "dep" { print $2, $3 }' "$tmp/built" >"$tmp/modules"
[ -s "$tmp/modules" ] || fail "the embedded opload names no modules"
while IFS= read -r module; do
	grep -qF "======== $module: " "$app/Contents/Resources/ThirdPartyLicenses.txt" ||
		fail "ThirdPartyLicenses.txt lacks $module"
done <"$tmp/modules"

# Sparkle, without its XPC services: exactly these programs.
sparkle=$app/Contents/Frameworks/Sparkle.framework
programs=$(cd "$app/Contents/Frameworks" 2>/dev/null && find . -type f -perm +111 | LC_ALL=C sort) ||
	fail "missing Contents/Frameworks"
[ "$programs" = "./Sparkle.framework/Versions/B/Autoupdate
./Sparkle.framework/Versions/B/Sparkle
./Sparkle.framework/Versions/B/Updater.app/Contents/MacOS/Updater" ] ||
	fail "Contents/Frameworks has other programs than Sparkle's three: ${programs//$'\n'/ }"
grep -q '^======== Sparkle ' "$app/Contents/Resources/ThirdPartyLicenses.txt" ||
	fail "ThirdPartyLicenses.txt lacks Sparkle"

stray=$(cd "$app" && find . -type f -perm +111 ! -path './Contents/MacOS/*' ! -path './Contents/Helpers/*' \
	! -path './Contents/Frameworks/*')
[ -z "$stray" ] || fail "executable outside Contents/MacOS, Helpers and Frameworks: ${stray%%$'\n'*}"

# Info.plist.
expect() { # key type value
	local got
	got=$(plutil -extract "$1" raw -expect "$2" -o - "$plist" 2>/dev/null) ||
		fail "Info.plist: $1 is missing or not of type $2"
	[ "$got" = "$3" ] || fail "Info.plist: $1 is '$got', want '$3'"
}
[ -f "$plist" ] || fail "missing Contents/Info.plist"
expect CFBundleIdentifier string com.opload.app
# The app knows its own requests by the caller name the kernel reports, which
# comes from the bundle's name.
expect CFBundleName string Opload
if plutil -extract CFBundleDisplayName raw -o - "$plist" >/dev/null 2>&1; then
	expect CFBundleDisplayName string Opload
fi
expect CFBundleExecutable string OploadApp
expect CFBundleIconFile string Opload
expect LSUIElement bool true
expect NSAccentColorName string AccentColor
expect LSMinimumSystemVersion string 26.0
# From the changelog, by the Makefile.
version=$(plutil -extract CFBundleVersion raw -o - "$plist" 2>/dev/null) || version=
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "Info.plist: CFBundleVersion is '$version', not like 1.2.0"
expect CFBundleShortVersionString string "$version"
# Updates: only signed ones, only from here, and only with a click.
expect SUFeedURL string https://github.com/kengou/opload/releases/latest/download/appcast.xml
for key in SUVerifyUpdateBeforeExtraction SURequireSignedFeed SURequireFeedBundleIdentifier; do
	expect "$key" bool true
done
expect SUSignedFeedFailureExpirationInterval integer 0
expect SUAllowsAutomaticUpdates bool false
expect SUAllowsPackageUpdates bool false
key=$(plutil -extract SUPublicEDKey raw -expect string -o - "$plist" 2>/dev/null) || key=
[ "$(base64 -d <<<"$key" 2>/dev/null | wc -c)" -eq 32 ] || fail "Info.plist: SUPublicEDKey is not a public key"

# Signatures.
codesign --verify --deep --strict "$app" 2>"$tmp/verify" ||
	fail "signature does not verify: $(head -n 1 "$tmp/verify")"

# The command loads 1Password's library, the app only Sparkle, which has the app's own
# signature: the entitlement that allows it and the constraint that narrows it to 1Password's team are both
# in the command's signature, or both in neither.
team=2BUA8C4S2C
entitled='{"com.apple.security.cs.disable-library-validation":true}'

check_signature() { # path identifier
	local name info entitlements
	name=${1#"$app"/}
	[ "$1" != "$app" ] || name="the app"
	info=$(codesign -d --verbose=2 "$1" 2>&1) || fail "cannot read the signature of $name"
	grep -qxF "Identifier=$2" <<<"$info" || fail "$name is not signed with the identifier $2"
	if ! grep -qxF 'Signature=adhoc' <<<"$info"; then
		grep -qE '^CodeDirectory .*flags=0x[0-9a-f]+\([^)]*runtime' <<<"$info" ||
			fail "$name lacks the hardened runtime"
	fi
	entitlements=$(codesign -d --entitlements - --xml "$1" 2>/dev/null) ||
		fail "cannot read the entitlements of $name"
	case $entitlements in
	*get-task-allow*) fail "$name has the entitlement get-task-allow" ;;
	esac
	if [ "$1" != "$helper" ]; then
		[ -z "$entitlements" ] || fail "$name has entitlements"
		! codesign -d --verbose=6 "$1" 2>&1 | grep -q 'Library Load Constraints' ||
			fail "$name has a library constraint"
		return
	fi
	[ -n "$entitlements" ] || fail "$name lacks the entitlement disable-library-validation"
	[ "$(plutil -convert json -o - - <<<"$entitlements")" = "$entitled" ] ||
		fail "$name has other entitlements than disable-library-validation"
	info=$(codesign -d --verbose=6 "$1" 2>&1) || fail "cannot read the signature of $name"
	grep -q 'Has Library Load Constraints' <<<"$info" || fail "$name lacks the library constraint"
	# What the constraint requires, from codesign's dump of it, without the blanks.
	required=$(sed -n '/\[Key\] reqs/,/\[Key\] vers/p' <<<"$info" | tr -d ' \t\n')
	[ "$required" = "[Key]reqs[Value][Dict][Key]team-identifier[Value][String]$team[Key]vers" ] ||
		fail "$name has a library constraint that does not admit exactly the team $team"
}
check_signature "$app" com.opload.app
check_signature "$helper" com.opload.cli
check_signature "$sparkle" org.sparkle-project.Sparkle
check_signature "$sparkle/Versions/B/Autoupdate" Autoupdate
check_signature "$sparkle/Versions/B/Updater.app" org.sparkle-project.Sparkle.Updater

# The embedded binary, with nothing of the user's environment. Its output is not
# printed.
env -i HOME="$tmp" TMPDIR="$tmp" "$helper" paths --json >"$tmp/paths.json" 2>/dev/null ||
	fail "the embedded opload fails 'paths --json'"
json=$(cat "$tmp/paths.json")
case $json in
*$'\n'*) fail "'paths --json' printed more than one line" ;;
'{'*'}') ;;
*) fail "'paths --json' did not print a JSON object" ;;
esac
for key in runtime_dir socket agent_log profile settings audit_dir; do
	plutil -extract "$key" raw -expect string -o - "$tmp/paths.json" >/dev/null 2>&1 ||
		fail "'paths --json' has no string $key"
done
