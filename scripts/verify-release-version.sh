#!/bin/sh
set -eu

fail() {
	printf 'release version verification failed: %s\n' "$1" >&2
	exit 1
}

[ "$#" -ge 1 ] && [ "$#" -le 2 ] || fail 'usage: verify-release-version.sh TAG [PACKAGE_FILE]'
tag=$1
printf '%s\n' "$tag" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$' || fail "tag is not a release version: $tag"
tag_version=${tag#v}
manifest_version=$(sed -nE -e 's/^version: "([^"[:space:]]+)"$/\1/p' -e "s/^version: '([^'[:space:]]+)'$/\\1/p" -e "s/^version: ([^\"'[:space:]]+)$/\\1/p" manifest.yaml)
make_version=$(sed -nE 's/^VERSION := ([^[:space:]]+)$/\1/p' Makefile)
[ -n "$manifest_version" ] || fail 'manifest.yaml has no version'
[ -n "$make_version" ] || fail 'Makefile has no VERSION'
[ "$manifest_version" = "$make_version" ] || fail "manifest version $manifest_version differs from Makefile version $make_version"
[ "$tag_version" = "$manifest_version" ] || fail "tag $tag differs from manifest version $manifest_version"

if [ "$#" -eq 2 ]; then
	package_file=$2
	expected_package="kandev-plugin-hindsight-$make_version.tar.gz"
	[ -f "$package_file" ] || fail "package file not found: $package_file"
	[ "$(basename "$package_file")" = "$expected_package" ] || fail "package filename $(basename "$package_file") differs from $expected_package"
	# Reading to stdout never extracts archive paths onto disk.
	entries=$(tar -tzf "$package_file") || fail 'could not list package archive'
	manifest_entry=$(printf '%s\n' "$entries" | awk '$0 == "manifest.yaml" || $0 == "./manifest.yaml" { print }')
	[ -n "$manifest_entry" ] && [ "$(printf '%s\n' "$manifest_entry" | wc -l | tr -d ' ')" = 1 ] || fail 'archive must contain exactly one root manifest.yaml'
	package_manifest=$(tar -xOzf "$package_file" "$manifest_entry") || fail 'could not read package manifest'
	package_version=$(printf '%s\n' "$package_manifest" | sed -nE -e 's/^version: "([^"[:space:]]+)"$/\1/p' -e "s/^version: '([^'[:space:]]+)'$/\\1/p" -e "s/^version: ([^\"'[:space:]]+)$/\\1/p")
	[ "$package_version" = "$tag_version" ] || fail "package manifest version ${package_version:-missing} differs from tag $tag"
fi
