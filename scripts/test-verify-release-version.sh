#!/bin/sh
set -eu
repo_dir=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
verify_script=$repo_dir/scripts/verify-release-version.sh
test_dir=$(mktemp -d "${TMPDIR:-/tmp}/hindsight-release-test.XXXXXX")
trap 'rm -rf "$test_dir"' EXIT HUP INT TERM
version=$(sed -nE 's/^VERSION := ([^[:space:]]+)$/\1/p' "$repo_dir/Makefile")

make_fixture() {
	mkdir "$test_dir/$1"
	cp "$repo_dir/Makefile" "$repo_dir/manifest.yaml" "$test_dir/$1/"
}
expect_failure() {
	label=$1
	fixture=$2
	expected_error=$3
	shift 3
	if (cd "$fixture" && sh "$verify_script" "$@") > "$test_dir/output" 2>&1; then
		printf 'expected release verification to reject %s\n' "$label" >&2
		exit 1
	fi
	grep -F "$expected_error" "$test_dir/output" >/dev/null || { cat "$test_dir/output" >&2; exit 1; }
}

make_fixture valid
(cd "$test_dir/valid" && sh "$verify_script" "v$version")
make_fixture quoted
sed "s/^version:.*/version: \"$version\"/" "$test_dir/quoted/manifest.yaml" > "$test_dir/manifest.next"
mv "$test_dir/manifest.next" "$test_dir/quoted/manifest.yaml"
(cd "$test_dir/quoted" && sh "$verify_script" "v$version")
make_fixture single-quoted
sed "s/^version:.*/version: '$version'/" "$test_dir/single-quoted/manifest.yaml" > "$test_dir/manifest.next"
mv "$test_dir/manifest.next" "$test_dir/single-quoted/manifest.yaml"
(cd "$test_dir/single-quoted" && sh "$verify_script" "v$version")
make_fixture prerelease
sed 's/^version:.*/version: "0.1.0-rc.2"/' "$test_dir/prerelease/manifest.yaml" > "$test_dir/manifest.next"
mv "$test_dir/manifest.next" "$test_dir/prerelease/manifest.yaml"
sed 's/^VERSION := .*/VERSION := 0.1.0-rc.2/' "$test_dir/prerelease/Makefile" > "$test_dir/Makefile.next"
mv "$test_dir/Makefile.next" "$test_dir/prerelease/Makefile"
(cd "$test_dir/prerelease" && sh "$verify_script" v0.1.0-rc.2)
expect_failure 'wrong tag' "$test_dir/valid" 'differs from manifest version' v999.999.999
expect_failure 'non-version tag' "$test_dir/valid" 'tag is not a release version' "release-$version"
make_fixture manifest-mismatch
sed 's/^version:.*/version: 999.999.999/' "$test_dir/manifest-mismatch/manifest.yaml" > "$test_dir/manifest.next"
mv "$test_dir/manifest.next" "$test_dir/manifest-mismatch/manifest.yaml"
expect_failure 'manifest mismatch' "$test_dir/manifest-mismatch" 'differs from Makefile version' "v$version"
make_fixture make-mismatch
sed 's/^VERSION := .*/VERSION := 999.999.999/' "$test_dir/make-mismatch/Makefile" > "$test_dir/Makefile.next"
mv "$test_dir/Makefile.next" "$test_dir/make-mismatch/Makefile"
expect_failure 'Makefile mismatch' "$test_dir/make-mismatch" 'differs from Makefile version' "v$version"

package_file=kandev-plugin-hindsight-$version.tar.gz
mkdir "$test_dir/archive"
cp "$test_dir/valid/manifest.yaml" "$test_dir/archive/manifest.yaml"
tar -czf "$test_dir/valid/$package_file" -C "$test_dir/archive" manifest.yaml
(cd "$test_dir/valid" && sh "$verify_script" "v$version" "$package_file")
# tar implementations commonly use ./ prefixes when archiving a directory.
cp "$test_dir/quoted/manifest.yaml" "$test_dir/archive/manifest.yaml"
tar -czf "$test_dir/valid/$package_file" -C "$test_dir/archive" .
(cd "$test_dir/valid" && sh "$verify_script" "v$version" "$package_file")
cp "$test_dir/valid/$package_file" "$test_dir/valid/wrong-name.tar.gz"
expect_failure 'archive filename mismatch' "$test_dir/valid" 'package filename' "v$version" wrong-name.tar.gz
sed 's/^version:.*/version: 999.999.999/' "$test_dir/archive/manifest.yaml" > "$test_dir/manifest.next"
mv "$test_dir/manifest.next" "$test_dir/archive/manifest.yaml"
tar -czf "$test_dir/valid/$package_file" -C "$test_dir/archive" manifest.yaml
expect_failure 'packaged version mismatch' "$test_dir/valid" 'package manifest version 999.999.999 differs from tag' "v$version" "$package_file"
rm "$test_dir/archive/manifest.yaml"
printf 'no manifest\n' > "$test_dir/archive/README.md"
tar -czf "$test_dir/valid/$package_file" -C "$test_dir/archive" .
expect_failure 'missing packaged manifest' "$test_dir/valid" 'exactly one root manifest.yaml' "v$version" "$package_file"
printf 'not an archive\n' > "$test_dir/valid/$package_file"
expect_failure 'corrupt archive' "$test_dir/valid" 'could not list package archive' "v$version" "$package_file"
expect_failure 'missing archive' "$test_dir/valid" 'package file not found' "v$version" missing.tar.gz
printf 'release version positive and negative checks passed\n'
