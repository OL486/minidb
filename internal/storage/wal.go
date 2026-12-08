package storage

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sort"
)

// WAL（预写日志）是 M3 的崩溃恢复机制：物理页镜像的 redo 日志。
//
// 为什么选物理 redo 而不是逻辑日志：pager 这一层只懂页，
// 「某页的新镜像」就是它能记录的最完整事实。恢复 = 把已提交
// 事务的页镜像按序写回主文件，幂等、不用理解 B+ 树结构。
// 代价是每帧一整页（4096 字节），对教学规模的库完全够用。
//
// 帧格式（全部大端）：
//
//	帧头 20 字节：
//	  [0:4]   页号 uint32（0 = 提交帧）
//	  [4:12]  事务号 uint64
//	  [12:16] 载荷长度 uint32
//	  [16:20] CRC32（覆盖帧头前 16 字节 + 载荷）
//	数据帧载荷：页镜像，长度 = 页大小
//	提交帧载荷 8 字节：[帧数 uint32][事务校验和 uint32]
//	  事务校验和 = 本事务全部数据帧（帧头+载荷）拼接的 CRC32
//
// 恢复规则：顺序扫描，数据帧先攒进待定集，遇到提交帧且帧数与
// 校验和都对上才合并进索引；任何一帧不合法（半截、长度不对、
// CRC 不对、事务号对不上）就停在那里——kill -9 写一半的撕裂尾
// 就此被丢弃，它之后的字节一律不看。已提交事务的页镜像随后
// 写回主文件（数据页升序、头页最后），再清空 WAL。
// 这保证：凡是 Flush（即 Exec 的刷盘）返回成功的事务，
// 重启后其页镜像必然在；没返回成功的可以整批丢掉。
const (
	walHdrSize    = 20
	commitPageNum = 0
	commitPaySize = 8
)

// defaultCheckpointBytes 是自动 checkpoint 的 WAL 大小阈值：
// WAL 超过它就在 Flush 后顺手回写主文件并清空 WAL，
// 避免 WAL 无限增长、恢复扫描越来越慢。
const defaultCheckpointBytes = 4 << 20 // 4 MiB

// encodeFrame 把一帧编码成字节（帧头 + 载荷，CRC 已填）。
func encodeFrame(pageNum uint32, txnID uint64, payload []byte) []byte {
	frame := make([]byte, walHdrSize+len(payload))
	binary.BigEndian.PutUint32(frame[0:], pageNum)
	binary.BigEndian.PutUint64(frame[4:], txnID)
	binary.BigEndian.PutUint32(frame[12:], uint32(len(payload)))
	copy(frame[walHdrSize:], payload)
	crc := crc32.NewIEEE()
	crc.Write(frame[:16])
	crc.Write(payload)
	binary.BigEndian.PutUint32(frame[16:], crc.Sum32())
	return frame
}

// walScanResult 是 scanWAL 的产出：已提交事务的页索引与恢复元数据。
type walScanResult struct {
	index   map[uint32]int64 // 页号 → 该页最新已提交帧的载荷偏移
	nextTxn uint64           // 下一个可用事务号
}

// scanWAL 顺序扫描 WAL 文件，返回已提交事务的页索引。
// 扫描停在第一帧不合法处（撕裂尾），不报错——那是崩溃的正常形态。
// 真正的 IO 错误（读不到文件等）才返回 error。
func scanWAL(f *os.File, pageSize int) (walScanResult, error) {
	res := walScanResult{index: make(map[uint32]int64), nextTxn: 1}
	st, err := f.Stat()
	if err != nil {
		return res, fmt.Errorf("读取 WAL 状态失败：%v", err)
	}
	size := st.Size()
	var off int64
	pending := make(map[uint32]int64)
	pendingCRC := crc32.NewIEEE()
	pendingCount := 0
	var curTxn uint64
	hdr := make([]byte, walHdrSize)
	for off+walHdrSize <= size {
		if _, err := f.ReadAt(hdr, off); err != nil {
			if err == io.EOF {
				break
			}
			return res, fmt.Errorf("读 WAL 帧头失败（偏移 %d）：%v", off, err)
		}
		pageNum := binary.BigEndian.Uint32(hdr[0:])
		txnID := binary.BigEndian.Uint64(hdr[4:])
		payLen := binary.BigEndian.Uint32(hdr[12:])
		wantCRC := binary.BigEndian.Uint32(hdr[16:])
		// 载荷长度先验：数据帧必须恰好一页，提交帧恰好 8 字节。
		if pageNum == commitPageNum {
			if payLen != commitPaySize {
				break
			}
		} else if int(payLen) != pageSize {
			break
		}
		if off+walHdrSize+int64(payLen) > size {
			break // 半截帧：撕裂尾
		}
		payload := make([]byte, payLen)
		if _, err := f.ReadAt(payload, off+walHdrSize); err != nil {
			return res, fmt.Errorf("读 WAL 载荷失败（偏移 %d）：%v", off, err)
		}
		crc := crc32.NewIEEE()
		crc.Write(hdr[:16])
		crc.Write(payload)
		if crc.Sum32() != wantCRC {
			break // CRC 不对：撕裂或损坏，停在这里
		}
		if txnID >= res.nextTxn {
			res.nextTxn = txnID + 1
		}
		if pageNum != commitPageNum {
			// 数据帧：事务号必须与当前待定事务一致（首帧定事务号）。
			if pendingCount == 0 {
				curTxn = txnID
			} else if txnID != curTxn {
				break
			}
			pending[pageNum] = off + walHdrSize
			pendingCRC.Write(hdr)
			pendingCRC.Write(payload)
			pendingCount++
		} else {
			// 提交帧：事务号、帧数、校验和三样都对上才算提交。
			if txnID != curTxn || pendingCount == 0 {
				break
			}
			wantCount := binary.BigEndian.Uint32(payload[0:])
			wantSum := binary.BigEndian.Uint32(payload[4:])
			if int(wantCount) != pendingCount || wantSum != pendingCRC.Sum32() {
				break
			}
			for pg, po := range pending {
				res.index[pg] = po
			}
			pending = make(map[uint32]int64)
			pendingCRC = crc32.NewIEEE()
			pendingCount = 0
		}
		off += walHdrSize + int64(payLen)
	}
	return res, nil
}

// applyWALIndex 把索引里的页镜像写回主文件：数据页升序、头页最后，
// 写完 fsync。页镜像重放是幂等的——checkpoint 写一半崩溃、
// 重启再重放一遍，结果一致。
func applyWALIndex(dbFile, walFile *os.File, index map[uint32]int64, pageSize int) error {
	if len(index) == 0 {
		return nil
	}
	pages := make([]uint32, 0, len(index))
	for pg := range index {
		pages = append(pages, pg)
	}
	sort.Slice(pages, func(i, j int) bool { return pages[i] < pages[j] })
	buf := make([]byte, pageSize)
	write := func(pg uint32) error {
		if _, err := walFile.ReadAt(buf, index[pg]); err != nil {
			return fmt.Errorf("读 WAL 页 %d 镜像失败：%v", pg, err)
		}
		if _, err := dbFile.WriteAt(buf, int64(pg-1)*int64(pageSize)); err != nil {
			return fmt.Errorf("回写页 %d 到主文件失败：%v", pg, err)
		}
		return nil
	}
	for _, pg := range pages {
		if pg == 1 {
			continue
		}
		if err := write(pg); err != nil {
			return err
		}
	}
	if _, ok := index[1]; ok {
		if err := write(1); err != nil {
			return err
		}
	}
	if err := dbFile.Sync(); err != nil {
		return fmt.Errorf("fsync 主文件失败：%v", err)
	}
	return nil
}
