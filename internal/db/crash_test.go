package db

import (
	"bufio"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// M3 崩溃验收：子进程逐行 INSERT 并在每次 Exec 成功后打印 ACK，
// 父进程随机时刻 kill -9，重启校验——凡是 ACK 过的行必须都在，
// 且恢复出的行号集合是 0..k-1 的前缀（单写者顺序插入，
// 至多一行在途未 ACK）。轮数由 MINIDB_CRASH_ROUNDS 控制，
// 默认 30；scripts/crash_loop.sh 跑规划验收的 200 轮。

func TestCrashChildProcess(t *testing.T) {
	if os.Getenv("MINIDB_CRASH_CHILD") != "1" {
		t.Skip("crash 子进程入口，仅由 TestCrashRecovery 拉起")
	}
	path := os.Getenv("MINIDB_CRASH_PATH")
	d, err := Open(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "child open: %v\n", err)
		os.Exit(2)
	}
	if _, err := d.Exec("CREATE TABLE t (id INT, v TEXT)"); err != nil {
		fmt.Fprintf(os.Stderr, "child create: %v\n", err)
		os.Exit(2)
	}
	if os.Getenv("MINIDB_CRASH_INDEX") == "1" {
		for _, stmt := range []string{
			"CREATE INDEX idx_v ON t (v)",
			"CREATE UNIQUE INDEX uq_id ON t (id)",
		} {
			if _, err := d.Exec(stmt); err != nil {
				fmt.Fprintf(os.Stderr, "child index %q: %v\n", stmt, err)
				os.Exit(2)
			}
		}
	}
	batch := 1
	if v := os.Getenv("MINIDB_CRASH_BATCH"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			fmt.Fprintf(os.Stderr, "child batch=%q 无效\n", v)
			os.Exit(2)
		}
		batch = n
	}
	for i := 0; i < 100000; i++ {
		var sb strings.Builder
		sb.WriteString("INSERT INTO t VALUES ")
		for j := 0; j < batch; j++ {
			if j > 0 {
				sb.WriteString(", ")
			}
			id := i*batch + j
			fmt.Fprintf(&sb, "(%d, 'row-%d')", id, id)
		}
		if _, err := d.Exec(sb.String()); err != nil {
			fmt.Fprintf(os.Stderr, "child insert %d: %v\n", i, err)
			os.Exit(2)
		}
		fmt.Printf("ACK %d\n", i)
	}
}

func TestCrashRecovery(t *testing.T) {
	runCrashRounds(t, 1, false)
}

// 多行 INSERT 崩溃原子性：每批 10 行一个 Exec，恢复后的行数
// 必须是 10 的倍数——语句要么整批在，要么整批不在。
func TestCrashMultiRowAtomicity(t *testing.T) {
	runCrashRounds(t, 10, false)
}

// 带索引的崩溃恢复（M4）：索引页与数据页在同一 WAL 事务里提交，
// 恢复后索引必须与表一致——走索引查得到每一行，唯一索引仍生效。
func TestCrashRecoveryWithIndexes(t *testing.T) {
	runCrashRounds(t, 5, true)
}

func runCrashRounds(t *testing.T, batch int, withIndex bool) {
	rounds := 30
	if v := os.Getenv("MINIDB_CRASH_ROUNDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("MINIDB_CRASH_ROUNDS=%q 无效", v)
		}
		rounds = n
	}
	rng := rand.New(rand.NewSource(20261202))
	for round := 0; round < rounds; round++ {
		dir := t.TempDir()
		path := filepath.Join(dir, "crash.db")
		cmd := exec.Command(os.Args[0], "-test.run=^TestCrashChildProcess$", "-test.v")
		cmd.Env = append(os.Environ(),
			"MINIDB_CRASH_CHILD=1",
			"MINIDB_CRASH_PATH="+path,
			"MINIDB_CRASH_BATCH="+strconv.Itoa(batch),
		)
		if withIndex {
			cmd.Env = append(cmd.Env, "MINIDB_CRASH_INDEX=1")
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		killAfter := 1 + rng.Intn(30)
		// 子进程的 ACK 先进管道缓冲：停读不等于子进程停写。
		// 杀后必须把管道排空，数清子进程实际打印的全部 ACK，
		// 否则会把「已 ACK 但父进程没读到」误判成多恢复。
		ackCh := make(chan int, 4096)
		go func() {
			n := 0
			scanner := bufio.NewScanner(stdout)
			for scanner.Scan() {
				if strings.HasPrefix(scanner.Text(), "ACK ") {
					n++
					ackCh <- n
				}
			}
			close(ackCh)
		}()
		acks := 0
		for n := range ackCh {
			acks = n
			if acks >= killAfter {
				break
			}
		}
		if err := cmd.Process.Kill(); err != nil {
			t.Fatalf("round %d: kill 子进程失败：%v", round, err)
		}
		cmd.Wait()
		for n := range ackCh { // 排空管道里已打印的 ACK
			acks = n
		}
		if acks == 0 {
			t.Fatalf("round %d: 子进程一行都没 ACK 就被杀，stderr=%s", round, stderr.String())
		}

		d, err := Open(path)
		if err != nil {
			t.Fatalf("round %d: 崩溃后重开失败：%v", round, err)
		}
		rows, _, err := d.Query("SELECT id FROM t ORDER BY id")
		if err != nil {
			d.Close()
			t.Fatalf("round %d: 恢复后查询失败：%v", round, err)
		}
		// 前缀性质：恢复出的 id 恰好是 0..len-1。
		for i, row := range rows {
			if row[0].Int != int64(i) {
				d.Close()
				t.Fatalf("round %d: 恢复行号不连续：第 %d 行 id=%d", round, i, row[0].Int)
			}
		}
		if len(rows)%batch != 0 {
			d.Close()
			t.Fatalf("round %d: 恢复后 %d 行不是批大小 %d 的倍数——语句被写了一半", round, len(rows), batch)
		}
		if len(rows) < acks*batch {
			d.Close()
			t.Fatalf("round %d: ACK 了 %d 批，恢复后只有 %d 行——已提交数据丢失", round, acks, len(rows))
		}
		if len(rows) > (acks+1)*batch {
			d.Close()
			t.Fatalf("round %d: ACK 了 %d 批，恢复后有 %d 行——多出超过一批在途", round, acks, len(rows))
		}
		if withIndex {
			// 索引与表一致：走索引的点查逐行命中，计划确实走 IndexScan，
			// 且唯一索引在恢复后继续挡重复 id。
			plan, err := d.Explain("SELECT v FROM t WHERE id = 0")
			if err != nil || !strings.Contains(plan, "IndexScan") {
				d.Close()
				t.Fatalf("round %d: 恢复后计划 = %q, %v； want IndexScan", round, plan, err)
			}
			for _, row := range rows {
				id := row[0].Int
				got, _, err := d.Query(fmt.Sprintf("SELECT v FROM t WHERE id = %d", id))
				if err != nil || len(got) != 1 || got[0][0].Str != fmt.Sprintf("row-%d", id) {
					d.Close()
					t.Fatalf("round %d: 索引点查 id=%d = %v, %v", round, id, got, err)
				}
			}
			if _, err := d.Exec("INSERT INTO t VALUES (0, 'dup')"); err == nil {
				d.Close()
				t.Fatalf("round %d: 恢复后唯一索引没挡住重复 id", round)
			}
		}
		if err := d.Close(); err != nil {
			t.Fatalf("round %d: 恢复后 Close 失败：%v", round, err)
		}
	}
}
