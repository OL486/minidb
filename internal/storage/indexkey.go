package storage

import (
	"encoding/binary"
	"math"

	"github.com/OL486/minidb/internal/sql"
)

// 索引键的保序编码（M4）。
//
// 二级索引的键是复合键 (列值, 行号)，需要满足：
//   - 按字节序比较复合键 == 先按 sql.Compare 比较列值、再按行号比较；
//   - 同一列值的键共享同一个前缀（前缀匹配 == 列值相等，
//     等值查找靠它定位候选行）；
//   - 每种列值的编码是前缀自由的（一种值的编码不是另一种的前缀），
//     否则前缀匹配会误伤。
//
// 列值编码（1 字节类型序 + 数据，与 sql.Compare 的跨类型顺序一致：
// NULL < 数字 < 字符串 < 布尔）：
//
//	NULL    [0x00]
//	数字    [0x01][8 字节保序 float64]
//	字符串  [0x02][转义后的字节][0x00 0x00]
//	布尔    [0x03][0x00 或 0x01]
//
// 数字统一走 float64：sql.Compare 对 Int/Float 按 float64 提升比较
// （1 与 1.0 相等、2^53 以上的整数按 float64 精度比较），索引键
// 必须与 Compare 的相等/顺序语义完全一致，否则 IndexScan 会漏行
// 或乱序。把 Int 也编码成 float64(float64(v)) 的保序形式后，
// 两个在 Compare 下相等的数必然同前缀；同前缀内按行号排序，
// 与 Sort 的稳定排序（同值保持行号序）结果一致。-0.0 归一化为
// +0.0（Compare 下 -0.0 == 0.0）。
//
// 字符串用 memcomparable 转义：0x00 写成 0x00 0xFF，结尾补
// 0x00 0x00。转义后字节序与原字符串字节序一致，且编码前缀自由。
//
// 行号是 8 字节大端 uint64，天然保序。
//
// 复合键整体作为 StrVal 存进 B-tree（Str 的 Compare 是字节序），
// 所以索引树与表树共用同一套 BTree 实现。
const (
	ordNull = 0x00
	ordNum  = 0x01
	ordStr  = 0x02
	ordBool = 0x03
)

// EncodeOrderedValue 把一个值编码成保序字节串（见文件头说明）。
// NaN 没有确定的序（sql.Compare 对 NaN 与任何值都返回 0），
// 调用方必须保证不把 NaN 编进索引键：插入路径拒绝 NaN，
// 规划层对 NaN 字面量不走索引。
func EncodeOrderedValue(v sql.Value) string {
	switch v.Kind {
	case sql.KindNull:
		return string([]byte{ordNull})
	case sql.KindInt:
		return encodeOrderedFloat(float64(v.Int))
	case sql.KindFloat:
		return encodeOrderedFloat(v.Float)
	case sql.KindStr:
		b := make([]byte, 0, len(v.Str)+3)
		b = append(b, ordStr)
		for i := 0; i < len(v.Str); i++ {
			c := v.Str[i]
			if c == 0x00 {
				b = append(b, 0x00, 0xFF)
			} else {
				b = append(b, c)
			}
		}
		b = append(b, 0x00, 0x00)
		return string(b)
	case sql.KindBool:
		if v.Bool {
			return string([]byte{ordBool, 0x01})
		}
		return string([]byte{ordBool, 0x00})
	default:
		return string([]byte{ordNull})
	}
}

// encodeOrderedFloat 把 float64 编成 9 字节保序形式：
// 符号位为 1（负数）时全部取反，否则只置符号位——
// 这是 IEEE754 的经典保序变换，字节序与数值序一致。
func encodeOrderedFloat(f float64) string {
	if f == 0 {
		f = 0 // 把 -0.0 归一化为 +0.0
	}
	bits := math.Float64bits(f)
	if bits&(1<<63) != 0 {
		bits = ^bits
	} else {
		bits |= 1 << 63
	}
	var b [9]byte
	b[0] = ordNum
	binary.BigEndian.PutUint64(b[1:], bits)
	return string(b[:])
}

// EncodeIndexKey 把 (列值, 行号) 编成复合索引键。
func EncodeIndexKey(v sql.Value, rowID uint64) sql.Value {
	var rb [8]byte
	binary.BigEndian.PutUint64(rb[:], rowID)
	return sql.StrVal(EncodeOrderedValue(v) + string(rb[:]))
}

// IndexKeyPrefix 返回列值的编码前缀：复合键以它开头
// 当且仅当该键的列值与 v 在 sql.Compare 下相等。
func IndexKeyPrefix(v sql.Value) string {
	return EncodeOrderedValue(v)
}

// DecodeIndexRowID 从复合索引键里取出行号（最后 8 字节）。
// 键长不足 9 字节时 ok 为 false（损坏的键）。
func DecodeIndexRowID(key sql.Value) (uint64, bool) {
	if key.Kind != sql.KindStr || len(key.Str) < 9 {
		return 0, false
	}
	return binary.BigEndian.Uint64([]byte(key.Str[len(key.Str)-8:])), true
}
