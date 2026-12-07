#!/usr/bin/env bash
# Tests for hack/brew-formula.sh (PET-111): the formula it prints for a valid
# release, and every input it must refuse without printing anything. Run with
# `make test-brew-formula` or `bash hack/brew-formula_test.sh`. Needs no
# Homebrew; the formula itself was proven with `brew install`, `brew test` and
# `brew audit --strict --online` (see docs/releasing.md).
set -u

here="$(cd "$(dirname "$0")" && pwd)"
script="$here/brew-formula.sh"

fails=0
pass() { printf 'ok   %s\n' "$1"; }
fail() { printf 'FAIL %s\n' "$1"; fails=$((fails + 1)); }

dir="$(mktemp -d)"
trap 'rm -rf -- "$dir"' EXIT

a=1111111111111111111111111111111111111111111111111111111111111111
b=2222222222222222222222222222222222222222222222222222222222222222
c=3333333333333333333333333333333333333333333333333333333333333333
d=4444444444444444444444444444444444444444444444444444444444444444
good="$dir/good.txt"
printf '%s  hydra-darwin-amd64\n%s  hydra-darwin-arm64\n%s  hydra-linux-amd64\n%s  hydra-linux-arm64\n' \
	"$a" "$b" "$c" "$d" >"$good"

# --- a valid release -------------------------------------------------------
if out="$(bash "$script" v1.2.3 "$good" 2>"$dir/err")"; then
	pass "valid release renders"
else
	fail "valid release renders: $(cat "$dir/err")"
	out=""
fi

# expect NAME LINE...: each LINE appears in the formula, in this order.
expect() {
	local name="$1" rest="$out" line
	shift
	for line in "$@"; do
		case "$rest" in
		*"$line"*) rest="${rest#*"$line"}" ;;
		*) fail "$name: missing or out of order: $line"; return ;;
		esac
	done
	pass "$name"
}
base=https://github.com/Petatron/hydra/releases/download/v1.2.3
expect "macOS arm64 then amd64" "on_macos do" "on_arm do" "url \"$base/hydra-darwin-arm64\"" "sha256 \"$b\"" \
	"on_intel do" "url \"$base/hydra-darwin-amd64\"" "sha256 \"$a\""
expect "Linux arm64 then amd64" "on_linux do" "on_arm do" "url \"$base/hydra-linux-arm64\"" "sha256 \"$d\"" \
	"on_intel do" "url \"$base/hydra-linux-amd64\"" "sha256 \"$c\""
expect "conflicts with THC-Hydra and Ory Hydra" 'conflicts_with "hydra"' 'conflicts_with "ory-hydra"'
expect "installs and tests the binary" 'bin.install "hydra-#{os}-#{arch}" => "hydra"' 'chmod 0755, bin/"hydra"' \
	'assert_match "hydra v#{version}"'

# The checksums file `make dist` writes in binary mode marks names with '*'.
sed 's/  hydra-/ *hydra-/' "$good" >"$dir/star.txt"
if [ "$(bash "$script" v1.2.3 "$dir/star.txt" 2>/dev/null)" = "$out" ]; then
	pass "binary-mode checksums give the same formula"
else
	fail "binary-mode checksums give the same formula"
fi

# --- refusals: non-zero, nothing on stdout -----------------------------------
# refuse NAME TAG SUMS
refuse() {
	local got
	if got="$(bash "$script" "$2" "$3" 2>/dev/null)"; then
		fail "$1: accepted"
	elif [ -n "$got" ]; then
		fail "$1: refused but printed output"
	else
		pass "$1"
	fi
}
refuse "pre-release tag" v1.2.3-rc.1 "$good"
refuse "tag without v" 1.2.3 "$good"
refuse "tag with leading zero" v01.2.3 "$good"
refuse "tag with shell metacharacters" 'v1.2.3;id' "$good"
refuse "unreadable checksums" v1.2.3 "$dir/absent.txt"

grep -v linux-arm64 "$good" >"$dir/missing.txt"
refuse "missing platform" v1.2.3 "$dir/missing.txt"
{ cat "$good"; grep linux-arm64 "$good"; } >"$dir/dup.txt"
refuse "duplicated platform" v1.2.3 "$dir/dup.txt"
sed "s/^$d/zz${d#44}/" "$good" >"$dir/bad.txt"   # still 64 characters
refuse "non-hex checksum" v1.2.3 "$dir/bad.txt"
sed "s/^$d/${d#4}/" "$good" >"$dir/short.txt"
refuse "short checksum" v1.2.3 "$dir/short.txt"
grep -v linux-arm64 "$good" >"$dir/extra.txt"
printf '%s  hydra-linux-arm64 trailing\n' "$d" >>"$dir/extra.txt"
refuse "extra field after the file name" v1.2.3 "$dir/extra.txt"
refuse "checksums path is a directory" v1.2.3 "$dir"
grep -v linux-arm64 "$good" >"$dir/similar.txt"
printf '%s  hydra-linux-arm64.sig\n' "$d" >>"$dir/similar.txt"
refuse "similar file name is not the binary" v1.2.3 "$dir/similar.txt"

if bash "$script" v1.2.3 >/dev/null 2>&1; then fail "one argument: accepted"; else pass "one argument"; fi

echo
if [ "$fails" -ne 0 ]; then
	echo "$fails failed"
	exit 1
fi
echo "all passed"
