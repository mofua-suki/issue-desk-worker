#!/bin/sh
set -eu
unset GODEBUG
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
GO=${GO:-go}
GOFMT=${GOFMT:-gofmt}
if [ "$#" -eq 0 ]; then
  shards=${VERIFY_EXECUTION_SHARDS:-4}
  if ! [ "$shards" -gt 0 ] 2>/dev/null; then
    printf '%s\n' 'VERIFY_EXECUTION_SHARDS は実行シェルで扱える正の整数（1以上）を指定してください。' >&2
    exit 1
  fi
fi
GOCACHE=$("$GO" env GOCACHE)
GOMODCACHE=$("$GO" env GOMODCACHE)
export GOCACHE GOMODCACHE
run_dir=$(mktemp -d "${TMPDIR:-/tmp}/verify.XXXXXXXXXX")
trap 'rm -rf -- "$run_dir"' 0
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir "$run_dir/home" "$run_dir/tmp"
HOME=$run_dir/home
TMPDIR=$run_dir/tmp
TEMP=$TMPDIR
export HOME TMPDIR TEMP
cd "$ROOT"
# 作業ツリーの .tmp/（追跡外の一時置き場）には途中の .go 断片を置くことがあるので、gofmt の対象から外す。
unformatted=$(find . -path ./.tmp -prune -o ! -type d -name '*.go' ! -name '.*' -exec "$GOFMT" -l {} +)
if [ -n "$unformatted" ]; then
  printf 'gofmtが必要です:\n%s\n' "$unformatted" >&2
  exit 1
fi
"$GO" run ./cmd/check-test-quality
GO="$GO" "$GO" run ./cmd/check-ai-usage-boundary
GO="$GO" sh scripts/check-go-quality.sh
sh scripts/check-docs.sh
"$GO" vet ./...
# 検証全体の上限15分を考慮し、各パッケージの既定のテスト期限を12分にする。
# 引数があるとき（テストの絞り込みなど）は、そのまま1回で流す。組に分けたまま全テストに付けるフラグ
# （make check の -race など）は VERIFY_TEST_FLAGS で渡す。
flags=${VERIFY_TEST_FLAGS:-}
if [ "$#" -gt 0 ]; then
  # shellcheck disable=SC2086
  "$GO" test -timeout=12m $flags "$@" ./...
  exit
fi
# internal/execution はテスト時間の大半を占め、1パッケージは1プロセスで直列に流れるため、
# テスト名で組に分けて別プロセスで同時に流す。ほかのパッケージも同時に流す。
# 出力は組ごとに貯め、終わってから順に出す（行が混ざると失敗の解析が崩れるため）。
slow=./internal/execution
# shellcheck disable=SC2086
test_list=$("$GO" test $flags -list '.*' "$slow")
names=$(printf '%s\n' "$test_list" | grep -E '^(Test|Example|Fuzz)')
# NR は1始まりなので、件数を超える場合は件数+1で列挙順を保てる。
max_shards=$(printf '%s\n' "$names" | awk 'END { print NR + 1 }')
if [ "$shards" -gt "$max_shards" ]; then
  shards=$max_shards
fi
package_list=$("$GO" list ./...)
test -n "$package_list"
others=$(printf '%s\n' "$package_list" | grep -vx 'issue-desk-worker/internal/execution')
i=0
pids=
while [ "$i" -lt "$shards" ]; do
  pattern=$(printf '%s\n' "$names" | awk -v n="$shards" -v k="$i" 'NR % n == k' | paste -sd'|' -)
  if [ -n "$pattern" ]; then
    # shellcheck disable=SC2086
    "$GO" test -timeout=12m $flags -run "^($pattern)\$" "$slow" >"$run_dir/execution-$i.out" 2>&1 &
    pids="$pids $!"
  fi
  i=$((i + 1))
done
# shellcheck disable=SC2086
"$GO" test -timeout=12m $flags $others >"$run_dir/others.out" 2>&1 &
pids="$pids $!"
status=0
for pid in $pids; do
  wait "$pid" || status=1
done
cat "$run_dir/others.out"
i=0
while [ "$i" -lt "$shards" ]; do
  [ -f "$run_dir/execution-$i.out" ] && cat "$run_dir/execution-$i.out"
  i=$((i + 1))
done
exit "$status"
