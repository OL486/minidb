# minidb Makefile（M5：连接与收尾）
#
# go 工具链不在默认 PATH 里时这样调：
#   PATH="$HOME/go/bin:$PATH" make check

GO ?= go

.PHONY: check test vet fmt bench examples clean

# check：vet + 全部测试。
check: vet test

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

# fmt：检查 gofmt。
fmt:
	@test -z "$$($(GO)fmt -l .)" || ($(GO)fmt -l . && exit 1)

# bench：性能基准（插入吞吐/索引点查/全表点查/范围扫描/连接）。
# SQLite 对照数字跑 python3 scripts/bench_sqlite.py。
bench:
	$(GO) test -run '^$$' -bench . -benchmem ./test/

# examples：跑示例 SQL。
examples:
	$(GO) run ./cmd/minidb run examples/basic.sql

clean:
	$(GO) clean ./...
