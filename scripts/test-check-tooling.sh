#!/bin/sh
set -eu
# Fixtures must not inherit user hooks, templates, or signing settings.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
repo_dir=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
test_dir=$(mktemp -d "${TMPDIR:-/tmp}/hindsight-tooling-test.XXXXXX")
trap 'rm -rf "$test_dir"' EXIT HUP INT TERM
tooling=$test_dir/tooling
fixture=$test_dir/plugin
mkdir -p "$tooling/apps/backend/cmd/plugin-pack" "$tooling/pluginsdk" "$fixture" "$test_dir/not-git"
printf 'package main\n' > "$tooling/apps/backend/cmd/plugin-pack/main.go"
printf 'module fixture\n' > "$tooling/pluginsdk/go.mod"
git -C "$tooling" init -q
git -C "$tooling" config user.name 'Hindsight tooling test'
git -C "$tooling" config user.email 'hindsight-tooling@example.invalid'
git -C "$tooling" config commit.gpgsign false
git -C "$tooling" add .
git -C "$tooling" commit -qm 'seed tooling fixture'
git -C "$tooling" rev-parse HEAD > "$fixture/.kandev-tooling-ref"

check_tooling() {
	make -s -C "$fixture" -f "$repo_dir/Makefile" check-tooling "KANDEV_TOOLING=${1-$tooling}"
}
expect_failure() {
	label=$1
	expected_error=$2
	shift 2
	if check_tooling "$@" > "$test_dir/output" 2>&1; then
		printf 'expected check-tooling to reject %s\n' "$label" >&2
		exit 1
	fi
	grep -F "$expected_error" "$test_dir/output" >/dev/null || { cat "$test_dir/output" >&2; exit 1; }
}

check_tooling
expect_failure 'missing explicit path' 'Set KANDEV_TOOLING' ''
expect_failure 'non-Git directory' 'Git checkout root' "$test_dir/not-git"
expect_failure 'backend path instead of checkout root' 'Git checkout root' "$tooling/apps/backend"
printf '// dirty\n' >> "$tooling/apps/backend/cmd/plugin-pack/main.go"
expect_failure 'unstaged tooling edits' 'must be clean'
git -C "$tooling" add .
expect_failure 'staged tooling edits' 'must be clean'
git -C "$tooling" restore --staged --worktree .
printf 'untracked\n' > "$tooling/apps/backend/extra.go"
expect_failure 'untracked tooling source' 'must be clean'
rm "$tooling/apps/backend/extra.go"
check_tooling
printf '%040d\n' 0 > "$fixture/.kandev-tooling-ref"
expect_failure 'a different pinned revision' 'must match .kandev-tooling-ref'
git -C "$tooling" rev-parse HEAD > "$fixture/.kandev-tooling-ref"
git -C "$tooling" rm -q pluginsdk/go.mod
git -C "$tooling" commit -qm 'remove SDK directory'
git -C "$tooling" rev-parse HEAD > "$fixture/.kandev-tooling-ref"
expect_failure 'missing SDK directory' 'apps/backend/cmd/plugin-pack and root pluginsdk'
mkdir "$tooling/pluginsdk"
printf 'module fixture\n' > "$tooling/pluginsdk/go.mod"
git -C "$tooling" rm -q apps/backend/cmd/plugin-pack/main.go
git -C "$tooling" add pluginsdk/go.mod
git -C "$tooling" commit -qm 'remove packaging command directory'
git -C "$tooling" rev-parse HEAD > "$fixture/.kandev-tooling-ref"
expect_failure 'missing packaging command directory' 'apps/backend/cmd/plugin-pack and root pluginsdk'
printf 'tooling checkout positive and negative checks passed\n'
