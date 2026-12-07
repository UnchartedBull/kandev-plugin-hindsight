#!/bin/sh
set -eu

fail() {
	printf 'package verification failed: %s\n' "$1" >&2
	exit 1
}

[ "$#" -ge 2 ] && [ "$#" -le 3 ] || fail 'usage: verify-package.sh PACKAGE_FILE_OR_DIR full | host PLATFORM'
input=$1
mode=$2
host_platform=${3-}
if [ -d "$input" ]; then
	package_dir=$(CDPATH= cd -- "$input" && pwd)
elif [ -f "$input" ]; then
	temporary_dir=$(mktemp -d "${TMPDIR:-/tmp}/hindsight-package-verify.XXXXXX")
	trap 'rm -rf "$temporary_dir"' EXIT HUP INT TERM
	# Check effective tar paths and entry types before allowing any disk writes.
	tar -tzf "$input" > "$temporary_dir/paths" || fail 'could not list package archive'
	awk '
		/^\// { exit 1 }
		{ sub(/^\.\//, ""); sub(/\/$/, "") }
		$0 == "" || $0 == "." || $0 == "server" || $0 == "ui" { next }
		$0 == "ui/bundle.js" { next }
		$0 == "manifest.yaml" || $0 == "README.md" || $0 == "checksums.txt" { next }
		$0 == "server/plugin-linux-amd64" || $0 == "server/plugin-darwin-arm64" { next }
		{ exit 1 }
	' "$temporary_dir/paths" || fail 'archive contains an unsafe or unexpected path'
	tar -tvzf "$input" > "$temporary_dir/entries" || fail 'could not inspect package archive'
	awk 'substr($0, 1, 1) != "-" && substr($0, 1, 1) != "d" { exit 1 }' "$temporary_dir/entries" || fail 'archive contains a non-file entry (links are forbidden)'
	duplicates=$(sed 's#^\./##; s#/$##' "$temporary_dir/paths" | LC_ALL=C sort | uniq -d)
	[ -z "$duplicates" ] || fail 'archive contains duplicate entries'
	mkdir "$temporary_dir/package"
	tar -xzf "$input" -C "$temporary_dir/package" || fail 'could not extract package archive'
	package_dir=$temporary_dir/package
else
	fail "package file or directory not found: $input"
fi

unexpected_entry=$(cd "$package_dir" && find . ! -type f ! -type d -print)
[ -z "$unexpected_entry" ] || fail 'package contains a non-file entry (links are forbidden)'
for required in manifest.yaml README.md checksums.txt; do
	[ -f "$package_dir/$required" ] || fail "missing required file: $required"
done
manifest_id=$(sed -nE 's/^id: "([^"[:space:]]+)"$/\1/p; s/^id: ([^"[:space:]]+)$/\1/p' "$package_dir/manifest.yaml")
[ "$manifest_id" = kandev-plugin-hindsight ] || fail "unexpected manifest id: ${manifest_id:-missing}"
manifest_version=$(sed -nE -e 's/^version: "([^"[:space:]]+)"$/\1/p' -e "s/^version: '([^'[:space:]]+)'$/\\1/p" -e "s/^version: ([^\"'[:space:]]+)$/\\1/p" "$package_dir/manifest.yaml")
make_version=$(sed -nE 's/^VERSION := ([^[:space:]]+)$/\1/p' "$(dirname "$0")/../Makefile")
printf '%s\n' "$manifest_version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$' || fail "manifest version is invalid: $manifest_version"
[ "$manifest_version" = "$make_version" ] || fail "manifest version $manifest_version differs from Makefile version $make_version"
if [ -f "$input" ]; then
	expected_archive="kandev-plugin-hindsight-$manifest_version.tar.gz"
	[ "$(basename "$input")" = "$expected_archive" ] || fail "package filename $(basename "$input") differs from $expected_archive"
fi

manifest_executables=$(awk '
	$0 == "runtime:" { in_runtime = 1; next }
	in_runtime && /^[[:space:]]+executables:$/ { in_executables = 1; next }
	in_executables && /^[^[:space:]]/ { exit }
	in_executables && /^[[:space:]]+[[:alnum:]_-]+: / {
		if ($0 !~ /^[[:space:]]+[[:alnum:]_-]+: ("[^"[:space:]]+"|[^"[:space:]]+)$/) {
			print "invalid executable declaration"; next
		}
		platform = $1; sub(/:$/, "", platform)
		path = $2; gsub(/"/, "", path)
		print platform " " path
	}
' "$package_dir/manifest.yaml" | LC_ALL=C sort)
expected_executables=$(printf '%s\n' \
	'darwin-arm64 server/plugin-darwin-arm64' \
	'linux-amd64 server/plugin-linux-amd64' | LC_ALL=C sort)
case "$mode" in
	full)
		[ "$#" -eq 2 ] || fail 'full mode takes no platform'
		[ "$manifest_executables" = "$expected_executables" ] || fail 'manifest runtime.executables does not match the supported platform set'
		executable_paths=$(printf '%s\n' "$manifest_executables" | awk '{ print $2 }')
		;;
	host)
		[ -n "$host_platform" ] || fail 'host mode requires a platform name'
		expected_host=$(printf '%s\n' "$expected_executables" | awk -v platform="$host_platform" '$1 == platform { print }')
		[ -n "$expected_host" ] || fail "host platform is not supported: $host_platform"
		[ "$manifest_executables" = "$expected_executables" ] || [ "$manifest_executables" = "$expected_host" ] || fail 'manifest runtime.executables does not match the supported platform set'
		executable_paths=$(printf '%s\n' "$expected_host" | awk '{ print $2 }')
		;;
	*) fail "unknown verification mode: $mode" ;;
esac
for executable in $executable_paths; do
	[ -f "$package_dir/$executable" ] || fail "missing declared executable: $executable"
done
unexpected_dir=$(cd "$package_dir" && find . -type d -print | sed 's#^\./##' | awk '$0 != "." && $0 != "server" && $0 != "ui" { print; exit }')
[ -z "$unexpected_dir" ] || fail "package contains an unexpected directory: $unexpected_dir"
[ -f "$package_dir/ui/bundle.js" ] || fail 'missing required file: ui/bundle.js'
expected_files=$(printf '%s\n' manifest.yaml README.md checksums.txt ui/bundle.js $executable_paths | LC_ALL=C sort)
actual_files=$(cd "$package_dir" && find . -type f -print | sed 's#^\./##' | LC_ALL=C sort)
[ "$actual_files" = "$expected_files" ] || fail 'unexpected package file inventory'
checksum_entries=$(awk '
	NF != 2 || $1 !~ /^[0-9a-fA-F]+$/ || length($1) != 64 { invalid = 1; next }
	{ path = $2; sub(/^\*/, "", path); print path }
	END { if (NR == 0 || invalid) exit 1 }
' "$package_dir/checksums.txt") || fail 'checksums.txt has invalid lines'
checksum_files=$(printf '%s\n' "$checksum_entries" | LC_ALL=C sort)
expected_checksum_files=$(printf '%s\n' manifest.yaml README.md ui/bundle.js $executable_paths | LC_ALL=C sort)
[ "$checksum_files" = "$expected_checksum_files" ] || fail 'checksums.txt does not list every package file exactly once'
if command -v sha256sum >/dev/null 2>&1; then
	(cd "$package_dir" && sha256sum -c checksums.txt) || fail 'checksum verification failed'
elif command -v shasum >/dev/null 2>&1; then
	(cd "$package_dir" && shasum -a 256 -c checksums.txt) || fail 'checksum verification failed'
else
	fail 'sha256sum or shasum is required'
fi
