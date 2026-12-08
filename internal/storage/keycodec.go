package storage

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/OL486/minidb/internal/sql"
)

// 单个值的编解码，用作磁盘 B+ 树的键。格式与行编码里的每列相同：
// 1 字节 tag + 数据（NULL 无数据，Int/Float 8 字节大端，
// Str 为长度 varint + UTF-8 字节，Bool 1 字节 0/1）。
// 键的排序不靠字节序，而是解码后用 sql.Compare 比较，
// 所以这里不需要保序编码。

// EncodeValue 把一个值序列化成键字节。
func EncodeValue(v sql.Value) []byte {
	var b []byte
	switch v.Kind {
	case sql.KindNull:
		b = append(b, tagNull)
	case sql.KindInt:
		b = append(b, tagInt)
		var tmp [8]byte
		binary.BigEndian.PutUint64(tmp[:], uint64(v.Int))
		b = append(b, tmp[:]...)
	case sql.KindFloat:
		b = append(b, tagFloat)
		var tmp [8]byte
		binary.BigEndian.PutUint64(tmp[:], math.Float64bits(v.Float))
		b = append(b, tmp[:]...)
	case sql.KindStr:
		b = append(b, tagStr)
		b = binary.AppendUvarint(b, uint64(len(v.Str)))
		b = append(b, v.Str...)
	case sql.KindBool:
		b = append(b, tagBool)
		if v.Bool {
			b = append(b, 1)
		} else {
			b = append(b, 0)
		}
	}
	return b
}

// DecodeValue 把 EncodeValue 的输出还原成值。输入必须恰好是一个值：
// 多余字节也算损坏。损坏时返回错误，绝不 panic。
func DecodeValue(b []byte) (sql.Value, error) {
	if len(b) == 0 {
		return sql.Value{}, fmt.Errorf("键数据损坏：空输入")
	}
	tag, rest := b[0], b[1:]
	var v sql.Value
	switch tag {
	case tagNull:
		v = sql.Null()
	case tagInt:
		if len(rest) < 8 {
			return sql.Value{}, fmt.Errorf("键数据损坏：Int 只有 %d 字节", len(rest))
		}
		v = sql.IntVal(int64(binary.BigEndian.Uint64(rest[:8])))
		rest = rest[8:]
	case tagFloat:
		if len(rest) < 8 {
			return sql.Value{}, fmt.Errorf("键数据损坏：Float 只有 %d 字节", len(rest))
		}
		v = sql.FloatVal(math.Float64frombits(binary.BigEndian.Uint64(rest[:8])))
		rest = rest[8:]
	case tagStr:
		ln, m := binary.Uvarint(rest)
		if m <= 0 {
			return sql.Value{}, fmt.Errorf("键数据损坏：字符串长度 varint 无效")
		}
		rest = rest[m:]
		if uint64(len(rest)) < ln {
			return sql.Value{}, fmt.Errorf("键数据损坏：字符串要 %d 字节只剩 %d 字节", ln, len(rest))
		}
		v = sql.StrVal(string(rest[:ln]))
		rest = rest[ln:]
	case tagBool:
		if len(rest) < 1 {
			return sql.Value{}, fmt.Errorf("键数据损坏：Bool 缺数据")
		}
		if rest[0] > 1 {
			return sql.Value{}, fmt.Errorf("键数据损坏：Bool 值为 %d", rest[0])
		}
		v = sql.BoolVal(rest[0] == 1)
		rest = rest[1:]
	default:
		return sql.Value{}, fmt.Errorf("键数据损坏：未知 tag %d", tag)
	}
	if len(rest) != 0 {
		return sql.Value{}, fmt.Errorf("键数据损坏：值之后还有 %d 字节", len(rest))
	}
	return v, nil
}
