#!/bin/bash
# e2e-remote.sh USER@HOST ACCOUNT VAULT: build Opload.app and run the end-to-end
# tests (e2e_test.go) with it on another Mac, against the 1Password there.
# Nothing is installed: the app and the test program go to ~/opload-e2e, and the
# tests keep their settings and their agent away from an Opload of that Mac.
set -euo pipefail
unset CDPATH # with it, cd can print the directory

fail() {
	printf 'e2e-remote: %s\n' "$1" >&2
	exit 1
}

[ $# -eq 3 ] || fail "usage: e2e-remote.sh USER@HOST ACCOUNT VAULT"
host=$1 account=$2 vault=$3
case $host in
'' | -*) fail "not a host: $host" ;;
esac
[ -n "$account" ] || fail "ACCOUNT is empty: it is the name at the top of 1Password's sidebar"
[ -n "$vault" ] || fail "VAULT is empty: name the only vault the tests may read"
root=$(cd "$(dirname "$0")/.." && pwd -P)

# Before the build, which takes longer.
ssh "$host" /bin/bash -s <<'EOF' || fail "$host cannot run the tests"
fail() {
	echo "$1" >&2
	exit 1
}
version=$(sw_vers -productVersion) || fail "it is not a Mac"
[ "$(uname -m)" = arm64 ] || fail "it needs Apple silicon"
[ "${version%%.*}" -ge 26 ] || fail "it needs macOS 26 or later and has $version"
[ -d /Applications/1Password.app ] || fail "1Password is not in Applications"
launchctl print "gui/$(id -u)" >/dev/null 2>&1 || fail "log in on its screen first; 1Password asks there"
EOF

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
make -C "$root" app
go -C "$root/cli" test -c -o "$tmp/opload-e2e.test" .
rsync -a --delete "$root/Opload.app" "$tmp/opload-e2e.test" "$host:opload-e2e/"

echo
echo "Running the tests on $host. Approve the prompt of 1Password on its screen."
# The names go through stdin, so that no shell reads them as code.
# shellcheck disable=SC2016 # expanded over there
printf '%s\n%s\n' "$account" "$vault" | ssh "$host" 'cd opload-e2e &&
	IFS= read -r account && IFS= read -r vault &&
	OPLOAD_TEST_BIN="$PWD/Opload.app/Contents/Helpers/opload" \
	OPLOAD_TEST_ACCOUNT=$account OPLOAD_TEST_VAULT=$vault \
	./opload-e2e.test -test.run "^TestE2E\$" -test.v -test.timeout 20m'
