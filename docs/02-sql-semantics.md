# minidb SQL 语义（M5）

本文档定义 minidb 支持的 SQL 方言（M1 子集 + M4 索引 + M5 连接）。
凡是本文档没写的语义，一律返回错误，不猜。

## 支持的语句

```sql
CREATE TABLE users (id INT, name TEXT, age INT);
INSERT INTO users (id, name) VALUES (1, 'Alice'), (2, 'Bob');
INSERT INTO users VALUES (3, 'Carol', NULL);
SELECT * FROM users WHERE age > 26 ORDER BY age DESC LIMIT 2;
SELECT COUNT(*) FROM users;
SELECT COUNT(age) FROM users;
CREATE INDEX idx_age ON users (age);
CREATE UNIQUE INDEX uq_name ON users (name);
DROP INDEX idx_age;
EXPLAIN SELECT * FROM users WHERE age = 30;
SELECT users.name, orders.amount FROM users JOIN orders ON users.id = orders.user_id;
```

- 关键字大小写不敏感；表名、列名、索引名不区分大小写。
- 标识符：字母或下划线开头，后跟字母、数字、下划线。`count` 是保留字
  （`COUNT(...)` 专用），不能用作列名；`UNIQUE`、`DROP`、`EXPLAIN`、
  `INDEX` 同为保留字。
- `--` 是行注释；字符串用单引号，`''` 转义为一个单引号。
- 每条语句以 `;` 结尾（REPL 里可跨多行）。

## 列类型

| 声明 | 规范化 | 接受的值 |
| --- | --- | --- |
| `INT`、`INTEGER` | INT | 整数、NULL |
| `FLOAT`、`REAL` | FLOAT | 整数（自动提升为浮点）、浮点、NULL |
| `TEXT` | TEXT | 字符串、NULL |
| `BOOL`、`BOOLEAN` | BOOL | TRUE、FALSE、NULL |

不支持的类型（如 `VARCHAR`、`DATE`）在建表时就报错。

## 值与比较

值分五种：NULL、整数（int64）、浮点（float64）、字符串（UTF-8）、布尔。

- **NULL 最小**：任何值都大于 NULL；两个 NULL 相等。
- **Int 与 Float 比较按 float64 提升**：`1 = 1.0` 为真。
- **不同类型按固定顺序排**：NULL < 数字 < 字符串 < 布尔。
  也就是说 `1 < 'a'` 为真，`'a' < TRUE` 为真——这是本方言自定的顺序，
  不是 SQLite 的类型亲和。
- 字符串按字节序比较；布尔 false < true。

## 表达式

优先级：`OR` → `AND` → 比较（含 `IS [NOT] NULL`）→ 加减 → 乘除 →
一元（`-`、`NOT`）→ 原子（字面量、列、括号）。

- 比较：`= != <> < <= > >=`。任一操作数为 NULL 时结果为 NULL
  （不是 false——但 `WHERE` 只保留结果为真（Bool true）的行，
  所以 NULL 在 WHERE 里等效于不保留）。
- `IS NULL` / `IS NOT NULL`：判空的唯一正确写法。`= NULL` 永远得到 NULL，
  永远不保留行——这是 SQL 标准行为，不是 bug。
- 逻辑：`AND` / `OR` / `NOT` 按三值真值表：
  - `NULL AND FALSE = FALSE`，`NULL AND TRUE = NULL`；
  - `NULL OR TRUE = TRUE`，`NULL OR FALSE = NULL`；
  - `NOT NULL = NULL`。
- 算术：`+ - * /`。任一操作数为 NULL 时结果为 NULL；
  整数与整数运算结果仍为整数（除法是截断的整数除法，`7 / 2 = 3`）；
  只要有一方是浮点数，结果就是浮点数。
- **除零是错误**，不是 NULL 也不是 Inf：`1 / 0` 与 `1 / 0.0` 都报错。
- 非数字参与算术、非布尔参与逻辑都报错。

## SELECT

- 列表：`*`、列名、`COUNT(*)`、`COUNT(列)`。`COUNT` 不能和普通列混用；
  一条语句里可以有多个 `COUNT`（输出多列）。
- `COUNT(*)` 计全部行；`COUNT(列)` 只计该列非 NULL 的行。
- `WHERE` 只保留谓词为 Bool true 的行；谓词结果不是布尔也不是 NULL 时报错。
- `ORDER BY` 可写多列，各自 `ASC`（默认）或 `DESC`；NULL 最小，
  所以升序时 NULL 在最前，降序时 NULL 在最后；排序是稳定的。
  `ORDER BY` 可以引用不在 SELECT 列表里的列。
- `LIMIT n`：n 是非负整数；`LIMIT 0` 返回 0 行。

## JOIN（M5）

- 形式：`FROM 左表 JOIN 右表 ON 表达式`，内连接，只支持
  连接两张表。`LEFT JOIN` 等外连接、`INNER`/`CROSS` 关键字、
  第二次 `JOIN`、表别名都明确报错。
- 执行分两种（规划时确定，`EXPLAIN` 可见）：`ON` 的顶层
  合取项里有跨表等值（`左列 = 右列`）时走哈希连接——
  等值做哈希键，候选组合行再完整求值 `ON`；否则走嵌套
  循环。两种执行下语义一致：组合行 `ON` 为真（Bool true）
  时输出，为 NULL 或 false 时丢弃，`ON` 结果不是布尔也
  不是 NULL 时报错；输出顺序一致（左行顺序优先，同键右行
  保持扫描序）。`ON TRUE` 就是交叉连接；`ON` 可以只引用
  一边。哈希键按比较语义规范化：`1` 与 `1.0` 同键，
  NULL 键永不匹配（等值对 NULL 恒为 NULL）。
- **限定列名**：`表.列` 在 SELECT 列表、`COUNT` 参数、
  `WHERE`、`ON`、`ORDER BY` 里都能写；`表.*` 只展开该表
  的列。限定名的表名必须在本次查询里，否则报错。
- **裸列名**：恰好在一张表里出现时可用；两张表都有同名列
  时报错「列 x 不明确，请用 表名.列名 限定」（与 SQLite
  的 ambiguous column 一致）。单表查询同样接受限定列名。
- 输出列名是裸列名（`SELECT users.name` 的表头是 `name`，
  与 SQLite 一致）；`SELECT *` 输出左表全部列接右表全部列，
  同名列各占一格。
- `WHERE`、`ORDER BY`、`LIMIT`、`COUNT` 在连接上照常工作：
  `COUNT(*)` 计连接后的行数，`COUNT(列)` 跳过该列为 NULL
  的组合行。`ORDER BY` 可以引用未选的列。
- 自连接（`FROM t JOIN t ...`）不支持：没有表别名时限定
  列名分不开两边，规划时明确报错。
- 规划规则（无代价模型，确定性）：两表各 `SeqScan`，
  中间 `HashJoin` 或 `NestedLoopJoin`（按上一条选）；
  `WHERE` 的顶层合取项按引用的表分流——只引用一边的
  下推到该边扫描之后先过滤，同时引用两边（或不引用
  任何表）的留在连接之上。内连接下结果行集与全部在
  连接后过滤一致。JOIN 查询不走索引（等值下推与索引
  嵌套循环都不做）；表上有索引时结果不变。
- 与索引下推相同的副作用：下推的单边谓词在该边全部行上
  求值。会报错的表达式（如对 TEXT 做算术）在某些行上
  可能报错，即使该行连接后会被丢弃——结果行集不受影响，
  报错时机不同。哈希连接同理：`ON` 只在键匹配的候选行
  上求值，会报错的 `ON` 子表达式在候选行为空时可能
  不报错。
- `EXPLAIN` 把右子树内联在连接节点里，左子树在它前面，
  例如 `SeqScan(table=users) -> Filter((users.age > 20)) -> HashJoin(right=SeqScan(table=orders), key=users.id = orders.user_id, on=(users.id = orders.user_id)) -> Project(users.name)`。

## INSERT

- 列列表可选：不写就是按建表顺序插全部列；写了就按列表顺序，
  没提到的列填 NULL。
- 值必须是字面量（数字、字符串、NULL、TRUE、FALSE、一元负号加数字），
  `VALUES (1+2)` 这样的表达式会被拒绝。
- 行长度与列数不一致、类型不匹配、列重复、表不存在时都报错，
  整条语句不插入任何行（校验在写入之前做完）。
- NaN 不是合法的 FLOAT 值（SQL 里也写不出 NaN 字面量；
  这条是给库调用方的兜底）。

## 索引（M4）

- `CREATE INDEX 名 ON 表 (列)`：在单列上建二级索引，建时回填
  已有数据；之后插入的行自动维护。索引名全库唯一；同一列可建
  多个不同名的索引。多列索引明确报错。
- `CREATE UNIQUE INDEX`：该列非 NULL 值不可重复。**NULL 不参与
  唯一性**——多行 NULL 合法（与 SQLite 一致）。已有重复值时
  建唯一索引失败且不留半个索引；插入冲突时整条语句不写入
  （批内重复也算冲突）。
- `DROP INDEX 名`：删除索引；不存在时报错。删后同名可重建。
- 索引只改变执行路径，不改变查询结果：有索引与没索引的
  同一查询逐行一致（差分测试覆盖，含 NULL、负数、2^53 边界）。
- 规划规则（无代价模型，确定性）：
  - `WHERE` 顶层 AND 合取项里有 `列 = 字面量` 且该列有索引 →
    `IndexScan` 等值查找，被下推的合取项从过滤里拿掉；
    其余谓词仍逐行过滤。
  - 否则 `ORDER BY` 是单键升序且该列有索引 →
    `IndexOrderedScan` 按索引序读行，省掉排序（同值按行号，
    与稳定排序一致；NULL 在最前）。
  - 其余情况全表扫描 `SeqScan`；范围谓词（`<`、`>`、`!=`）、
    `OR` 内部的等值、`= NULL`、非字面量右边都不下推。
- 一个可见的副作用：走索引时 `WHERE` 里其他子表达式只在
  候选行上求值。会报错的表达式（如对 TEXT 做算术）在候选行
  为空时可能不报错——结果行集不受影响，报错时机不同。
- `EXPLAIN SELECT ...` 只返回计划文本不执行，例如
  `IndexScan(table=users, index=idx_age, key=30) -> Project(*)`;
  REPL 的 `.explain` 与它等价。`EXPLAIN` 后面只接受 `SELECT`。
- 索引随库落盘：重开后索引仍在且继续维护；索引页与数据页在
  同一 WAL 事务提交，崩溃恢复后索引与表一致。

## 错误

解析失败返回带行列与源码摘录的错误，例如：

```
第 1 行第 10 列：需要 FROM，但得到 "FORM"
SELECT * FORM t
         ^
```

不支持的语法、未知的表或列、类型错误都返回错误，绝不 panic。

## 与 SQLite 的差异点（已知）

- 没有类型亲和：`'123'` 插进 INT 列会报错，SQLite 会存成整数 123。
- `1 / 0` 报错，SQLite 返回 NULL。
- 浮点打印用最短表示（`1.0` 打印成 `1`）。
- 没有 `AUTOINCREMENT`、没有默认值（没给的列就是 NULL）。
- 索引只支持单列、只下推等值谓词；SQLite 还会用索引做范围
  扫描与覆盖索引。唯一索引对 NULL 的处理与 SQLite 一致。
- Int 与 Float 比较按 float64 提升：`9007199254740993 = 9007199254740992.0`
  在 minidb 为真，SQLite 精确比较为假。
- 布尔是独立类型且排序在字符串之后（`'a' < TRUE` 为真）；
  SQLite 没有布尔类型，`TRUE` 是整数 1，`'a' < TRUE` 为假。
- `WHERE` 谓词必须是布尔或 NULL；SQLite 接受整数真值
  （`WHERE age`），minidb 报错。`ON` 同理。
- JOIN 只支持两表内连接：SQLite 的外连接、自连接（别名）、
  多表连接、逗号连接 minidb 都不支持。

差分测试（`test/differential_test.go`）用随机 SQL 对照
SQLite 验证上述差异之外的语义一致：生成器避开这些已知
差异（类型正确的插入、不除零、浮点只用二进有理数、
整数绝对值 < 2^53、布尔只与布尔比较），其余逐行比对。
