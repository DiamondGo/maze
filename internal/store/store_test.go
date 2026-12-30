package store

import (
	"testing"
	"time"
)

// 同一秒内的编号也不能重复。只用 2 字节随机数时，这里会出现几十次重复。
func TestStampIsUnique(t *testing.T) {
	now := time.Now()
	s := &Store{Now: func() time.Time { return now }}
	seen := map[string]bool{}
	for range 2000 {
		id := s.Stamp()
		if seen[id] {
			t.Fatalf("编号重复：%s", id)
		}
		seen[id] = true
	}
}
