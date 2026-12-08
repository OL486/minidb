# minidb

从零写的嵌入式 SQL 数据库（Go，零外部依赖）。和 [minilang](https://github.com/OL486/minilang)
同一系列的 from-scratch 作品：语言有了，数据库是它底下缺的那层存储。

## 当前状态：M5（连接与收尾）——五里程碑完成

M1 的 SQL 子集全部跑通：`CREATE TABLE` / `INSERT` / `SELECT` + `WHERE` /
`ORDER BY` / `LIMIT` / `COUNT(*)` / `COUNT(列)`，表达式支持比较、AND / OR / NOT、
`IS [NOT] NULL`、四则运算。解析失败返回带行列的错误，不 panic。

M2 把数据落进单文件：pager（4096 字节页、LRU 缓存、空闲链表）+
磁盘 B+ 树（按字节分裂、墓碑删除）+ catalog 系统表。
传数据库文件路径启动即落盘，重启后数据还在；
验收测试插入 10 万行、重开后 `COUNT(*)` 仍为 100000。

M3 加上 WAL（预写日志）：每次成功的写语句先把页镜像作为一个
事务追加进 `<db>.wal` 并 fsync，提交才算数；`kill -9` 后重启
自动重放已提交事务。崩溃语义：**凡是 `Exec` 返回成功的写入，
重启后必然还在；没返回成功的整批丢掉**（多行 INSERT 同理，
要么整批在要么整批不在）。200 轮 kill -9 崩溃测试全过
（`scripts/crash_loop.sh`）。主文件由 checkpoint 回写
（WAL 超 4 MiB、正常关闭或显式 `Checkpoint()` 时），
checkpoint 后 WAL 清空。

M4 加上二级索引：`CREATE [UNIQUE] INDEX` 在单列上建一棵
以 (列值, 行号) 为键的 B+ 树（保序编码，字节序与比较语义
完全一致，含 2^53 边界）。`WHERE 列 = 字面量` 走 IndexScan
等值查找，单键升序 `ORDER BY` 走索引序省掉排序，
`EXPLAIN SELECT` 看计划。10 万行点查 P50 实测 73µs；
有/无索引的差分测试逐行一致——索引只改变路径，不改变结果。
索引随库落盘、与数据同事务提交，崩溃恢复后与表一致。

M5 加上两表内连接并收尾：`JOIN … ON …` 支持限定列名
（`表.列`、`表.*`），裸列名两边都有时报不明确。ON 里有
跨表等值时走哈希连接，否则嵌套循环；WHERE 里只引用
一边的条件会下推到那边的扫描之后先过滤。随机 SQL
差分测试对照 SQLite 逐行比对（默认 1000 条、本地
10000 条零差异），`make bench` 给出四组性能数字（见下）。

## 能跑什么、不能跑什么

能跑：

- 建表、插入（多行、列列表可选）、查询、过滤、排序、分页、计数
- 二级索引：`CREATE [UNIQUE] INDEX`、`DROP INDEX`、等值下推、
  `ORDER BY` 走索引序、`EXPLAIN SELECT` 看计划
- 两表内连接：`JOIN … ON …`、限定列名与 `表.*`、哈希/嵌套
  循环两种执行、连接上的过滤/排序/计数
- 落盘数据库（主文件 + WAL 文件）：写语句后自动提交进 WAL，
  重启恢复表结构、索引与数据，`kill -9` 不丢已确认的写入
- 交互式 REPL（`.tables`、`.schema`、`.indexes`、`.explain`、
  `.help`、`.quit`）与 `run <file.sql> [dbfile]`

不能跑（明确不做清单）：

- 外连接、自连接、表别名、三表以上连接；多列索引、
  索引范围扫描（`<` / `>` 不下推）；JOIN 不走索引
- 事务、GROUP BY、ALTER TABLE、并发写、多进程同开一个文件
- 单行编码后超过约 4080 字节时插入报错（不支持溢出页）
- 写入中途发生 IO 错误（如磁盘满）时，内存里可能留下该语句的
  部分行（下一次成功刷盘前不落盘，崩溃即丢；校验类错误不会写一半）

完整语义见 [docs/02-sql-semantics.md](docs/02-sql-semantics.md)，
设计见 [docs/00-design.md](docs/00-design.md)，
存储格式（精确到字节）见 [docs/01-storage-format.md](docs/01-storage-format.md)。

## 怎么跑

```sh
# 需要 Go 1.22+。工具链在 ~/go/bin 时先加 PATH：
export PATH="$HOME/go/bin:$PATH"

# 落盘：跑示例写入 my.db（主文件 + my.db.wal 两个文件）
go run ./cmd/minidb run examples/basic.sql my.db

# 落盘交互式：重开 my.db，刚才的数据还在
go run ./cmd/minidb my.db
minidb> SELECT COUNT(*) FROM users;
minidb> .schema users
minidb> .quit

# 内存模式（不传文件，退出就丢）：跑示例
make examples
go run ./cmd/minidb run examples/index.sql   # M4 索引示例
go run ./cmd/minidb run examples/join.sql    # M5 连接示例
```

示例输出：

```
表 users 已创建
插入 3 行
插入 1 行
id | name | age
1 | Alice | 30
2 | Bob | 25
3 | Carol | NULL
4 | Dave | 40
(4 rows)
```

## 怎么测

```sh
make check   # go vet + go test ./...（含 10 万行落盘验收、点查延迟、30 轮崩溃测试与 SQLite 差分）
./scripts/crash_loop.sh   # 崩溃验收：200 轮 kill -9 恢复校验（含带索引变体）
make bench   # 性能基准：插入吞吐、索引/全表点查、范围扫描、等值连接
MINIDB_DIFF_N=10000 go test ./test/ -run TestDifferentialSQLite   # 差分加大到 10000 条
python3 scripts/bench_sqlite.py   # SQLite 对照基准（同机同 workload）
```

## 性能基准（M5 实测）

同一台机器（AMD EPYC 共享 VM，2026-12-03，数字随负载
±20% 浮动）。minidb 数字由 `make bench` 测得（落盘库，
每次 `Query` 含 SQL 解析与规划）；SQLite 3.45.1 数字由
`scripts/bench_sqlite.py` 测得（python3 sqlite3，WAL +
`synchronous=FULL`，点查用预备语句，含 Python 调用开销）。

| workload | minidb | SQLite | 差距 |
| --- | --- | --- | --- |
| 插入 10 万行（每批 100 行一提交，含 fsync） | 20,978 rows/s | 393,294 rows/s | ~19× |
| 索引点查（10 万行随机 id） | 77.6 µs/op | 6.31 µs/op | ~12× |
| 全表点查（无索引对照） | 110 ms/op | — | 索引比全表快 ~1400× |
| 范围扫描（10 万行取 1 万行 + ORDER BY） | 188 ms/op | 23.2 ms/op | ~8× |
| 等值连接计数（1k × 10k） | 21.4 ms/op | 6.13 ms/op | ~3.5× |

差距来源（不藏）：插入与点查的差距主要在每条语句的
SQL 解析、逐行 B+ 树插入与节点解码的分配开销，SQLite
是二十年打磨的 C 实现，追不上是正常的。连接在 M5 基准
里先测出纯嵌套循环 3.18 s/op（SQLite 会自动建临时
索引），加上哈希连接后降到 21.4 ms；范围扫描先测出
索引有序扫描逐行回表 2.85 s/op，改成一次扫描建映射
重排后降到 188 ms。两处都是基准测出来再修的。

## 结构

```
cmd/minidb/            CLI：run <file.sql> [dbfile]、REPL（落盘/内存）
internal/sql/          词法、语法树、解析器、值类型、脚本切分
internal/planner/      SELECT → 计划树（等值下推、索引序、连接算法选择、WHERE 分流）、Explain
internal/executor/     迭代器算子链（SeqScan / IndexScan / HashJoin / NestedLoopJoin / Filter / Project / Sort / Limit / Count）
internal/storage/      行编解码、pager、磁盘 B+ 树、内存 B-tree、表、二级索引、catalog
internal/db/           顶层：New / Open / Close、Exec / Query / Explain
test/                  端到端（examples/*.sql）、SQLite 差分、性能基准
examples/              basic.sql（建表/插入/查询）、index.sql（M4 索引）、join.sql（M5 连接）
scripts/               crash_loop.sh（崩溃验收）、bench_sqlite.py（SQLite 对照基准）
docs/                  设计、存储格式与语义文档
```
