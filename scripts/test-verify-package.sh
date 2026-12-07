#!/bin/sh
set -eu
repo_dir=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
verify_script=$repo_dir/scripts/verify-package.sh
test_dir=$(mktemp -d "${TMPDIR:-/tmp}/hindsight-package-test.XXXXXX")
trap 'rm -rf "$test_dir"' EXIT HUP INT TERM
version=$(sed -nE 's/^VERSION := ([^[:space:]]+)$/\1/p' "$repo_dir/Makefile")

write_checksums() {
	(
		cd "$1"
		: > checksums.txt
		for path in README.md manifest.yaml ui/bundle.js server/*; do
			if command -v sha256sum >/dev/null 2>&1; then
				sha256sum "$path"
			else
				shasum -a 256 "$path"
			fi
		done > checksums.txt
	)
}
copy_fixture() {
	mkdir "$test_dir/$1"
	cp -R "$test_dir/valid/." "$test_dir/$1/"
}
expect_failure() {
	label=$1
	expected_error=$2
	shift 2
	if sh "$verify_script" "$@" > "$test_dir/output" 2>&1; then
		printf 'expected package verification to reject %s\n' "$label" >&2
		exit 1
	fi
	grep -F "$expected_error" "$test_dir/output" >/dev/null || { cat "$test_dir/output" >&2; exit 1; }
}

mkdir -p "$test_dir/valid/server" "$test_dir/valid/ui"
cat > "$test_dir/valid/manifest.yaml" <<EOF
id: kandev-plugin-hindsight
version: $version
runtime:
  type: binary
  executables:
    linux-amd64: server/plugin-linux-amd64
    darwin-arm64: server/plugin-darwin-arm64
EOF
printf '# Hindsight fixture\n' > "$test_dir/valid/README.md"
printf 'window.fixture = 1;\n' > "$test_dir/valid/ui/bundle.js"
for platform in linux-amd64 darwin-arm64; do
	printf 'fixture binary: %s\n' "$platform" > "$test_dir/valid/server/plugin-$platform"
done
write_checksums "$test_dir/valid"
sh "$verify_script" "$test_dir/valid" full >/dev/null
archive=$test_dir/kandev-plugin-hindsight-$version.tar.gz
tar -czf "$archive" -C "$test_dir/valid" .
sh "$verify_script" "$archive" full >/dev/null

copy_fixture quoted
sed -E 's/^(id|version): (.*)$/\1: "\2"/; s/^    ([a-z]+-[a-z0-9]+): (.*)$/        \1: "\2"/; s/^  (type|executables):/    \1:/' "$test_dir/quoted/manifest.yaml" > "$test_dir/manifest.next"
mv "$test_dir/manifest.next" "$test_dir/quoted/manifest.yaml"
write_checksums "$test_dir/quoted"
sh "$verify_script" "$test_dir/quoted" full >/dev/null
copy_fixture single-quoted
sed "s/^version:.*/version: '$version'/" "$test_dir/single-quoted/manifest.yaml" > "$test_dir/manifest.next"
mv "$test_dir/manifest.next" "$test_dir/single-quoted/manifest.yaml"
write_checksums "$test_dir/single-quoted"
sh "$verify_script" "$test_dir/single-quoted" full >/dev/null

# Exercise both declared host platforms regardless of the machine running tests.
for platform in linux-amd64 darwin-arm64; do
	copy_fixture "host-$platform"
	host=$test_dir/host-$platform
	for binary in "$host"/server/*; do
		[ "$binary" = "$host/server/plugin-$platform" ] || rm "$binary"
	done
	write_checksums "$host"
	sh "$verify_script" "$host" host "$platform" >/dev/null
	expect_failure 'host-only inventory in full mode' 'missing declared executable' "$host" full
	awk -v platform="$platform" '!/^[[:space:]]+[a-z]+-[a-z0-9]+:/ || $1 == platform ":"' "$host/manifest.yaml" > "$test_dir/manifest.next"
	mv "$test_dir/manifest.next" "$host/manifest.yaml"
	write_checksums "$host"
	sh "$verify_script" "$host" host "$platform" >/dev/null
	mkdir "$test_dir/host-package-$platform"
	host_archive=$test_dir/host-package-$platform/kandev-plugin-hindsight-$version.tar.gz
	tar -czf "$host_archive" -C "$host" .
	sh "$verify_script" "$host_archive" host "$platform" >/dev/null
done

copy_fixture missing-bundle
rm "$test_dir/missing-bundle/ui/bundle.js"
expect_failure 'missing UI bundle' 'missing required file: ui/bundle.js' "$test_dir/missing-bundle" full
copy_fixture missing
rm "$test_dir/missing/server/plugin-linux-amd64"
expect_failure 'missing binary' 'missing declared executable' "$test_dir/missing" full
copy_fixture extra
printf 'unexpected\n' > "$test_dir/extra/debug.log"
expect_failure 'unexpected file' 'unexpected package file inventory' "$test_dir/extra" full
copy_fixture corrupt
printf 'tampered\n' >> "$test_dir/corrupt/server/plugin-linux-amd64"
expect_failure 'tampered binary' 'checksum verification failed' "$test_dir/corrupt" full
copy_fixture omitted
sed '/README.md$/d' "$test_dir/omitted/checksums.txt" > "$test_dir/checksums.next"
mv "$test_dir/checksums.next" "$test_dir/omitted/checksums.txt"
expect_failure 'omitted checksum' 'does not list every package file exactly once' "$test_dir/omitted" full
copy_fixture duplicate
cat "$test_dir/valid/checksums.txt" >> "$test_dir/duplicate/checksums.txt"
expect_failure 'duplicate checksum' 'does not list every package file exactly once' "$test_dir/duplicate" full
copy_fixture malformed-checksum
printf 'not-a-digest  README.md\n' >> "$test_dir/malformed-checksum/checksums.txt"
expect_failure 'malformed checksum' 'checksums.txt has invalid lines' "$test_dir/malformed-checksum" full
copy_fixture version
sed 's/^version:.*/version: 999.999.999/' "$test_dir/version/manifest.yaml" > "$test_dir/manifest.next"
mv "$test_dir/manifest.next" "$test_dir/version/manifest.yaml"
expect_failure 'version mismatch' 'differs from Makefile version' "$test_dir/version" full
copy_fixture platforms
printf '    unsupported-host: server/plugin-unsupported\n' >> "$test_dir/platforms/manifest.yaml"
expect_failure 'extra platform' 'supported platform set' "$test_dir/platforms" full
copy_fixture invalid-path
sed 's#server/plugin-linux-amd64#"server/plugin-linux-amd64 junk"#' "$test_dir/invalid-path/manifest.yaml" > "$test_dir/manifest.next"
mv "$test_dir/manifest.next" "$test_dir/invalid-path/manifest.yaml"
expect_failure 'invalid executable path' 'supported platform set' "$test_dir/invalid-path" full
expect_failure 'unsupported host' 'host platform is not supported' "$test_dir/valid" host linux-arm64
expect_failure 'unknown mode' 'unknown verification mode' "$test_dir/valid" unknown
cp "$archive" "$test_dir/wrong-name.tar.gz"
expect_failure 'wrong archive name' 'package filename' "$test_dir/wrong-name.tar.gz" full

# Links and traversal must fail before extraction, not merely after inventory checks.
copy_fixture link
rm "$test_dir/link/README.md"
ln -s "$test_dir/outside" "$test_dir/link/README.md"
printf 'must remain untouched\n' > "$test_dir/outside"
tar -czf "$archive" -C "$test_dir/link" .
expect_failure 'symlink archive' 'non-file entry' "$archive" full
grep -Fx 'must remain untouched' "$test_dir/outside" >/dev/null
copy_fixture hardlink
rm "$test_dir/hardlink/README.md"
ln "$test_dir/hardlink/manifest.yaml" "$test_dir/hardlink/README.md"
tar -czf "$archive" -C "$test_dir/hardlink" .
expect_failure 'hardlink archive' 'non-file entry' "$archive" full
tar -czPf "$archive" -C "$test_dir/valid" ../outside
expect_failure 'parent traversal archive' 'unsafe or unexpected path' "$archive" full
tar -czPf "$archive" "$test_dir/outside"
expect_failure 'absolute archive path' 'unsafe or unexpected path' "$archive" full
# Distinct inodes keep GNU tar from encoding the second member as a hardlink.
tar -czf "$archive" -C "$test_dir/valid" README.md -C "$test_dir/quoted" README.md
expect_failure 'duplicate archive member' 'archive contains duplicate entries' "$archive" full
printf 'package verifier positive and negative checks passed\n'
