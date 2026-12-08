#!/usr/bin/env python3
"""SQLite 对照基准：与 test/bench_test.go 相同的 workload。

用法：python3 scripts/bench_sqlite.py
输出四组数字：插入吞吐（rows/s）、索引点查、范围扫描、等值连接。
注意：点查与连接的数字含 Python 调用开销，SQLite 实际更快；
插入与范围扫描以引擎工作为主，开销占比小。
SQLite 用 WAL + synchronous=FULL，与 minidb 的 WAL fsync 提交对齐。
"""

import random
import sqlite3
import tempfile
import time
import os


def bench_insert(con, rows=100_000, batch=100):
    cur = con.cursor()
    cur.execute("CREATE TABLE bench (id INT, grp INT, payload TEXT)")
    con.commit()
    start = time.perf_counter()
    for base in range(1, rows + 1, batch):
        vals = ",".join(
            f"({i}, {i % 100}, 'payload-{i}')" for i in range(base, min(base + batch, rows + 1))
        )
        cur.execute(f"INSERT INTO bench VALUES {vals}")
        con.commit()
    elapsed = time.perf_counter() - start
    return rows / elapsed


def bench_point_lookup(con, n=10_000):
    cur = con.cursor()
    rng = random.Random(1)
    ids = [rng.randint(1, 100_000) for _ in range(n)]
    start = time.perf_counter()
    for i in ids:
        cur.execute("SELECT payload FROM bench WHERE id = ?", (i,))
        row = cur.fetchone()
        assert row is not None
    return (time.perf_counter() - start) / n * 1e6  # µs/op


def bench_range_scan(con, n=20):
    cur = con.cursor()
    start = time.perf_counter()
    for _ in range(n):
        cur.execute("SELECT id, payload FROM bench WHERE grp >= 10 AND grp < 20 ORDER BY id")
        rows = cur.fetchall()
        assert len(rows) == 10_000
    return (time.perf_counter() - start) / n * 1e3  # ms/op


def bench_join(con, n=5):
    cur = con.cursor()
    cur.execute("CREATE TABLE users (id INT, name TEXT)")
    cur.execute("CREATE TABLE orders (id INT, user_id INT, amount FLOAT)")
    for base in range(1, 1001, 100):
        vals = ",".join(f"({i}, 'user-{i}')" for i in range(base, base + 100))
        cur.execute(f"INSERT INTO users VALUES {vals}")
    for base in range(1, 10001, 100):
        vals = ",".join(f"({i}, {(i % 1000) + 1}, 1.5)" for i in range(base, base + 100))
        cur.execute(f"INSERT INTO orders VALUES {vals}")
    con.commit()
    start = time.perf_counter()
    for _ in range(n):
        cur.execute("SELECT COUNT(*) FROM users JOIN orders ON users.id = orders.user_id")
        assert cur.fetchone()[0] == 10_000
    return (time.perf_counter() - start) / n * 1e3  # ms/op


def main():
    path = os.path.join(tempfile.mkdtemp(), "bench.db")
    con = sqlite3.connect(path)
    con.execute("PRAGMA journal_mode=WAL")
    con.execute("PRAGMA synchronous=FULL")
    print(f"SQLite {sqlite3.sqlite_version}  (WAL, synchronous=FULL)")
    rps = bench_insert(con)
    print(f"insert 100k rows (batch 100, commit per batch): {rps:,.0f} rows/s")
    con.execute("CREATE INDEX idx_bench_id ON bench (id)")
    con.execute("CREATE INDEX idx_bench_grp ON bench (grp)")
    con.commit()
    us = bench_point_lookup(con)
    print(f"point lookup by index (100k rows): {us:.2f} µs/op")
    ms = bench_range_scan(con)
    print(f"range scan 10k rows + ORDER BY: {ms:.2f} ms/op")
    ms = bench_join(con)
    print(f"join count 1k x 10k: {ms:.2f} ms/op")
    con.close()


if __name__ == "__main__":
    main()
