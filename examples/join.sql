-- minidb M5 示例：两表连接、限定列名与连接上的计数。
-- 跑法：minidb run examples/join.sql

CREATE TABLE users (id INT, name TEXT, age INT);
CREATE TABLE orders (id INT, user_id INT, amount FLOAT);
INSERT INTO users VALUES (1, 'Alice', 30), (2, 'Bob', 25), (3, 'Carol', NULL);
INSERT INTO orders VALUES (10, 1, 9.5), (11, 1, 2.25), (12, 3, 7.0), (13, 99, 1.5);

-- 等值连接：没有订单的 Bob 不出现，悬空的 user_id=99 也不出现。
SELECT users.name, orders.amount
FROM users JOIN orders ON users.id = orders.user_id
ORDER BY orders.amount DESC;

-- WHERE 里只引用一边的条件会下推到那边的扫描之后先过滤
-- （EXPLAIN 能看到），结果与连接后再过滤一致。
EXPLAIN SELECT users.name FROM users JOIN orders ON users.id = orders.user_id WHERE users.age > 20;
SELECT users.name, orders.id FROM users JOIN orders ON users.id = orders.user_id WHERE users.age > 20;

-- 连接上计数：COUNT(列) 跳过 NULL（Carol 的 age）。
SELECT COUNT(*), COUNT(users.age) FROM users JOIN orders ON users.id = orders.user_id;

-- 表.* 只展开一张表；裸 id 两边都有，必须写限定名。
SELECT orders.* FROM users JOIN orders ON users.id = orders.user_id ORDER BY orders.id;
