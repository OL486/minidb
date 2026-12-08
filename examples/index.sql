-- minidb M4 示例：二级索引、唯一索引与 EXPLAIN。
-- 跑法：minidb run examples/index.sql

CREATE TABLE users (id INT, name TEXT, age INT);
INSERT INTO users VALUES (1, 'Alice', 30), (2, 'Bob', 25), (3, 'Carol', NULL), (4, 'Dave', 30);

-- 建索引后，等值查询走 IndexScan（EXPLAIN 看计划，不执行）。
CREATE INDEX idx_age ON users (age);
EXPLAIN SELECT * FROM users WHERE age = 30;
SELECT name FROM users WHERE age = 30;

-- ORDER BY 索引列升序时走索引有序扫描，省掉排序。
EXPLAIN SELECT name, age FROM users ORDER BY age;
SELECT name, age FROM users ORDER BY age;

-- 唯一索引：name 不可重复（多个 NULL 可以并存）。
CREATE UNIQUE INDEX uq_name ON users (name);
SELECT id FROM users WHERE name = 'Bob';

-- 没有索引的列仍走全表扫描，结果照样正确。
EXPLAIN SELECT name FROM users WHERE id = 2;
