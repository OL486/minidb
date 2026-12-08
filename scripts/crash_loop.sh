#!/bin/sh
# M3/M4 崩溃验收：200 轮 kill -9 恢复校验。
# 每轮子进程逐行 INSERT 并在 Exec 成功后 ACK，父进程随机时刻
# kill -9 后重开校验：ACK 过的行必须都在，恢复集合是前缀；
# 带索引的变体还校验索引与表一致、唯一索引恢复后仍生效。
set -eu
cd "$(dirname "$0")/.."
MINIDB_CRASH_ROUNDS="${MINIDB_CRASH_ROUNDS:-200}" \
  go test ./internal/db/ -run '^TestCrashRecovery(WithIndexes)?$' -count=1 -timeout 900s -v
