# minidb 设计（M5：落盘 + WAL 崩溃恢复 + 二级索引 + 连接）

minidb 是一个单进程、主文件 + WAL 文件的嵌入式 SQL 数据库，Go 实现，
SQL 方言自定，对标 SQLite 的常用子集，但不追求兼容 SQLite 的类型亲和等边角语义。

## 分层

从上到下四层，每层只依赖下一层：

```
SQL 文本
  → internal/sql      词法、语法树、解析器、值类型
  → internal/planner  SELECT → 计划树（SeqScan / IndexScan / HashJoin / NestedLoopJoin / Filter / Project / Sort / Limit / Count）
  → internal/executor 迭代器算子链（Next() 逐行吐数据）
  → internal/storage  行编解码 + pager + 磁盘 B+ 树 + 表 + 二级索引 + catalog
  → internal/db       顶层：解析 → 规划 → 执行，单写者一把锁
```

CLI（`cmd/minidb`）只调 `internal/db` 的公开接口：`New`、`Open`、`Close`、`Exec`、`Query`、
`Tables`、`Schema`、`Explain`、`FormatRows`。

## M5 的范围（M1 的 SQL 子集 + 落盘 + WAL + 二级索引 + 连接）

能做：

- `CREATE TABLE`（列类型 INT / FLOAT / TEXT / BOOL）
- `INSERT INTO … VALUES …`（多行，列列表可选）
- `SELECT` + `WHERE` + `ORDER BY` + `LIMIT` + `COUNT(*)` / `COUNT(列)`
- 表达式：比较、AND / OR / NOT、IS [NOT] NULL、四则运算、一元负号
- 落盘：pager + 磁盘 B+ 树 + catalog，重启恢复表与数据
- WAL 崩溃恢复：`Exec` 返回成功的写入 `kill -9` 后必然还在；
  多行 INSERT 语句级原子（报错或崩溃都不写一半）
- 二级索引：`CREATE [UNIQUE] INDEX` / `DROP INDEX`、等值下推
  IndexScan、单键 ASC 的 ORDER BY 走索引有序扫描省 Sort、
  `EXPLAIN SELECT` 语句
- 两表内连接：`JOIN … ON …`、限定列名（`表.列`、`表.*`）、
  哈希连接与嵌套循环按 ON 形状确定性选择、WHERE 单边
  合取项下推到对应扫描之后
- 交互式 REPL（`.tables`、`.schema`、`.indexes`、`.explain`、
  `.help`、`.quit`）与 `run <file.sql> [dbfile]`；
  不传 dbfile 时仍是内存模式

不能做（明确不做清单）：

- 外连接、自连接、表别名、三表以上连接；多列索引、
  索引范围扫描（`<` / `>` 不下推）
- 多语句事务（只有单写者锁与单语句原子性；无 BEGIN/COMMIT）
- GROUP BY / HAVING、ALTER TABLE、视图、触发器、外键
- 并发写、多进程同开一个文件（无文件锁）

## 存储层（M2 落盘 + M3 WAL）

`internal/storage` 的落盘件，接口与 M1 完全兼容：

- `pager.go`：4096 字节页，页 1 是头页（魔数、页大小、总页数、
  空闲链表头、catalog 根页、版本）。LRU 缓存上限 128 页；
  未提交脏页钉住不驱逐，已提交页驱逐后从 WAL 索引读回。
  打开时先恢复 WAL，再处理主文件尾部撕裂
  （截断到整数页、总页数钳制）。
- `wal.go`：物理页镜像 redo 日志。`Flush` 把脏页写成一个
  事务的帧（数据帧 + 提交帧，CRC 校验）追加进 `<db>.wal`
  并 fsync——这是提交点。`Checkpoint` 把已提交镜像回写
  主文件并清空 WAL（超 4 MiB 自动、Close 时、或显式调用）。
  恢复扫描停在第一帧不合法处，撕裂尾与未提交事务整批丢弃。
- `diskbtree.go`：磁盘 B+ 树，实现 M1 的 `BTree` 接口。
  节点按序列化字节数判满并分裂；叶节点串成升序链表；
  删除只置墓碑不合并。结构损坏记在 `Err()` 上浮，绝不 panic。
- `catalog.go`：系统表 `_tables` 本身是一棵 B+ 树
  （键为小写表名，值为表名/nextID/根页号/列定义；M4 起
  索引条目以 `\x00idx\x00` 前缀键同存一棵树）。
  `OpenStore` 读 catalog 重建全部表与索引；`Store.Sync` 在每次
  成功的写语句后写回 catalog 并刷盘。
- `index.go` / `indexkey.go`（M4）：二级索引与保序键编码，
  见下「二级索引」。

格式细节（精确到字节）见 `docs/01-storage-format.md`。
验收：`TestPersistence100k` 插入 10 万行、关闭重开后 COUNT
仍为 100000、点查正确、WAL 为空；崩溃验收
`scripts/crash_loop.sh` 200 轮 kill -9 恢复校验全过。

## 二级索引（M4）

每个索引是一棵独立 B+ 树，键是复合键 (列值, 行号)、值为空，
与表树共用 Pager（同一 WAL 事务提交，崩溃语义一致）。
复合键的列值部分用保序编码（`internal/storage/indexkey.go`）：
字节序与 `sql.Compare` 的顺序/相等完全一致——数字统一走
float64 保序变换（跟随 Compare 的 float64 提升语义，
2^53 边界也不例外），字符串用 memcomparable 转义，
NULL 编码最小。编码前缀自由，所以等值查找是 B+ 树上的一段
连续区间 `[前缀, 后继串)`，`RangeScan` 下到首叶沿链走、
到上界即停。

规划层（`internal/planner`）无代价模型，两条确定性规则：
WHERE 顶层 AND 合取项 `列 = 字面量` 且该列有索引 →
IndexScan（该合取项从 Filter 拿掉）；单键 ASC 的 ORDER BY
且该列有索引 → IndexOrderedScan 省 Sort。唯一索引在整批
校验阶段查冲突（批内 + 已有，NULL 不参与），保证语句原子性。

验收（规划原文）：`EXPLAIN SELECT * FROM t WHERE age = 30`
输出含 `IndexScan`（`TestExplainAcceptance`）；10 万行点查
P50 实测 73µs（P95 336µs，本机 200 次采样，
`TestIndexPointQueryLatency100k`，断言 < 1ms）；无索引查询
仍走 SeqScan 且结果正确；有/无索引差分测试逐行一致
（`TestIndexDifferential`，2000 行 × 25 条查询）。

## 连接（M5）

规划层先把全部列引用解析到本次查询的表上：限定列名
（`表.列`）的表名必须在查询里，裸列名在两张表都有时报
不明确；JOIN 路径把引用改写成规范限定形式，执行层按
全名精确匹配，不靠后缀猜。连接算法按 ON 形状确定性
选择：顶层合取项里有跨表等值 → `HashJoin`（等值做
哈希键，右表建表、左表探查，候选行再完整求值 ON；
哈希键按比较语义规范化，`1` 与 `1.0` 同键、NULL
永不匹配）；否则 `NestedLoopJoin`。两种算法输出顺序
一致（左行优先、同键右行保持扫描序）。WHERE 的顶层
合取项按引用表分流：单边下推到该边扫描后过滤，
跨边留在连接之上——内连接下结果行集不变。JOIN 不走
索引（索引嵌套循环不做）。

`IndexOrderedRows` 在 M5 改成一次全表扫描建行号映射
再按索引序重排：逐行 `GetRow` 回表每次都要重新下降
B+ 树并解码节点，基准实测 10 万行约 3 秒，改后约
0.19 秒（见 README 基准表）。

验收：`SELECT * FROM a JOIN b ON a.id = b.a_id WHERE ...`
与 SQLite 对照一致（`test/differential_test.go` 随机
SQL 差分，默认 1000 条、本地 10000 条零差异）；`make bench`
输出插入吞吐、点查、范围扫描、连接四组数，SQLite 对照
见 README。

## 关键设计决策

### 内存 B-tree 的接口就是磁盘 B-tree 的接口

`internal/storage/btree.go` 定义了 `BTree` 接口（`Insert` / `Get` /
`Delete` / `Scan` / `Len`），M1 的 `MemBTree` 是排序切片 + 二分查找实现，
刻意保持与 B+ 树相同的有序扫描语义。M2 的 `DiskBTree` 实现同一接口
直接替换，`Table` 与执行层确实没有改动（只多了根页号同步与
`GetRow` 点查）。键的排序靠解码后 `sql.Compare`，不靠字节序，
所以键编码不需要保序设计。

### 行先序列化再存

`Table.Insert` 先把行 `EncodeRow` 成字节再放进 B-tree，`Scan` 时再
`DecodeRow`。行格式（`[列数 varint][每列：tag 1 字节 + 长度 varint + 数据]`）
是 M2 磁盘格式的同一份，M1 已经用它存行，M2 直接复用，不用重写编解码。
`DecodeRow` 对损坏输入只返回错误，绝不 panic。

### 表达式求值是三值逻辑

`WHERE` 只保留谓词为 Bool true 的行；比较与算术里任一操作数为 NULL
时结果为 NULL；AND / OR / NOT 按三值真值表算。实现在
`internal/executor` 的 `Eval`，语义表见 `docs/02-sql-semantics.md`。

### 规划层只做结构翻译，不做代价估算

`planner.Plan` 的工作是解析列、生成算子链、决定输出列名。
M4 起按两条确定性规则选扫描（见上「二级索引」）：等值下推
与 ORDER BY 索引序。规则刻意保守——范围谓词、OR 内部等值、
`= NULL` 都不下推，宁可全表扫描也不冒语义漂移的风险；
差分测试钉住「索引只改变路径、不改变结果」。M5 的连接
算法选择与 WHERE 分流下推同理：只认结构上可证明等价的
形状（顶层合取项、跨表等值），其余一律走最直白的路径。

### 类型检查在写入时做，不在解析时做

`INSERT` 的值先按字面量解析，再由 `db.checkValue` 按列类型校验：
NULL 任何列都接受；INT 列只接受整数；FLOAT 列接受整数（提升为浮点）
或浮点；TEXT 只接受字符串；BOOL 只接受布尔。类型不对返回错误，不猜测转换。

## 测试策略

- 每包内 `_test.go`：lexer / parser 正例反例、Value 比较语义、
  record 编解码 round-trip 与损坏输入、MemBTree 有序扫描、
  planner 计划形状、executor 各算子、db 端到端。
- `test/e2e_test.go`：跑 `examples/basic.sql`，断言 5 条查询的结果。
- M2 存储测试：pager 用 256 字节小页 + 3 页缓存强制触发分裂与驱逐；
  磁盘 B+ 树乱序插 2000 键验证扫描序、重开、墓碑复活、超限报错；
  db 层 10 万行落盘验收（重开 COUNT 与点查）。
- M3 崩溃测试：`internal/storage/wal_test.go` 覆盖重放、撕裂尾、
  未提交丢弃、CRC 损坏、checkpoint 与脏页钉住；
  `internal/db/crash_test.go` 用子进程 kill -9 做端到端校验
  （单行与多行批次两种形态，默认 30 轮，脚本跑 200 轮）；
  `atomicity_test.go` 覆盖报错不写一半。
- M4 索引测试：保序编码与 `sql.Compare` 的全对性质测试
  （随机值两两比对，含 2^53 边界与含 `\x00` 的字符串）、
  小页强制分裂的 RangeScan、唯一性与原子性、落盘重开、
  带索引的 kill -9 崩溃恢复、有/无索引差分（2000 行 ×
  25 条查询逐行一致）、10 万行点查 P50 断言 < 1ms。
- M5 连接测试：解析层限定列名与拒绝形状（多次 JOIN、
  外连接、别名）、规划层算法选择与 WHERE 分流的 EXPLAIN
  形状、执行层等值/范围/交叉连接、哈希键规范化边角
  （INT/FLOAT 同键、2^53 边界、NULL 不匹配、与嵌套
  循环结果一致）。
- M5 差分测试（`test/differential_test.go`）：随机 SQL
  生成器（两表、WHERE/ORDER BY/LIMIT/JOIN/COUNT、随机
  插入）对照 SQLite（python3 标准库 sqlite3 常驻子进程，
  JSON 行协议，不给 go.mod 加测试依赖）。已知语义差异
  由生成器避开（见 `docs/02-sql-semantics.md` 差异清单）；
  有 ORDER BY 的查询带全列 tiebreaker 逐行有序比对，
  其余按多重集比对；故意不明确的裸列名要求两边都报错。
  默认 1000 条查询，`MINIDB_DIFF_N=10000` 本地跑零差异，
  种子可用 `MINIDB_DIFF_SEED` 固定，失败打印种子与 SQL。
- M5 基准（`test/bench_test.go`，`make bench`）：落盘
  插入吞吐、索引/全表点查、范围扫描、等值连接；
  SQLite 对照由 `scripts/bench_sqlite.py` 在同机测得，
  数字与方法写进 README。
