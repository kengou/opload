#!/bin/bash
# licenses.sh: print the licenses of everything that is linked into the command:
# Go itself and each module, with its notice. They have to come with the app. Fails
# when one has none. (The app links only what macOS has.)
set -euo pipefail
shopt -s nullglob nocaseglob
unset CDPATH
cd "$(dirname "$0")/../cli"

fail() {
	printf 'licenses: %s\n' "$1" >&2
	exit 1
}

show() { # name file...
	local name=$1 file
	shift
	[ $# -gt 0 ] || fail "$name has no license file"
	for file in "$@"; do
		printf '======== %s: %s\n\n' "$name" "${file##*/}"
		cat "$file"
		printf '\n\n'
	done
}

printf 'The command opload contains the following software.\n\n\n'

goroot=$(go env GOROOT)
license=$goroot/LICENSE
[ -f "$license" ] || license=$goroot/../LICENSE # Homebrew
[ -f "$license" ] || fail "Go has no license file in $goroot"
show "Go $(go env GOVERSION)" "$license"

modules=$(CGO_ENABLED=1 go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}{{"\t"}}{{.Dir}}{{end}}{{end}}' . | sort -u)
while IFS=$'\t' read -r name dir; do
	licenses=("$dir"/licen[sc]e* "$dir"/copying*)
	[ ${#licenses[@]} -gt 0 ] || fail "$name has no license file"
	show "$name" "${licenses[@]}" "$dir"/notice*
done <<<"$modules"
