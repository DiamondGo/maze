package merge_test

import (
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"maze/internal/merge"
	tu "maze/internal/testutil"

	"golang.org/x/sys/unix"
)

var seeds = flag.Int("seeds", 150, "随机测试的种子数")

// TestRandom 让主人和应用随机改同一个目录，每轮和一个独立的三方合并模型对照。
// 单数种子把目录放在另一个分区上。
//
// 模型只看文件内容：每次写入的内容都不同，所以能追踪每个版本的去向。
func TestRandom(t *testing.T) {
	for seed := range *seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			randomRun(t, rand.New(rand.NewPCG(uint64(seed), 7)), seed%2 == 1)
		})
	}
}

func randomRun(t *testing.T, rnd *rand.Rand, far bool) {
	e := setupAt(t, far)
	n := 0
	fresh := func(who string) string { n++; return fmt.Sprintf("%s-%d", who, n) }
	path := func() string {
		dirs := []string{"", "", "d1/", "d2/", "d1/s/", "d3/s/t/"}
		return dirs[rnd.IntN(len(dirs))] + "f" + fmt.Sprint(rnd.IntN(4))
	}
	randomOp := func(who string) []string {
		switch rnd.IntN(8) {
		case 0, 1:
			return []string{who, "del", path(), ""}
		case 2:
			return []string{who, "del", []string{"d1", "d2", "d1/s", "d3"}[rnd.IntN(4)], ""}
		case 3, 4:
			return []string{who, "save", path(), fresh(who)}
		case 5:
			return []string{who, "read", path(), ""}
		default:
			return []string{who, "write", path(), fresh(who)}
		}
	}
	for range 6 {
		tu.Write(t, filepath.Join(e.docs, path()), fresh("owner"))
	}
	base := files(tu.Tree(t, e.docs)) // 应用每个文件所依据的版本
	view := base                      // 应用上次看到的内容
	var history []string
	defer func() {
		if t.Failed() {
			t.Log("经过：\n" + strings.Join(history, "\n"))
		}
	}()
	for round := range 5 {
		// 应用没改过的文件，这次启动时会换成主人的最新版本
		now := files(tu.Tree(t, e.docs))
		nb := map[string]string{}
		for p := range union(now, base, view) {
			src := now
			if !eq(get(view, p), get(now, p)) { // 应用的改动还没提交，依据不变
				src = base
			}
			if v, ok := src[p]; ok {
				nb[p] = v
			}
		}
		base = nb

		var ops []string
		for range rnd.IntN(8) {
			who := "app"
			if rnd.IntN(3) == 0 {
				who = "owner"
			}
			ops = append(ops, randomOp(who)...)
		}
		e.session(ops...)
		// 重新挂载后再看，避开"运行中可能看到旧内容"。用临时副本挂载，不影响清单
		dump := filepath.Join(e.s.Root, fmt.Sprintf("dump%d", round))
		tu.Must(t, os.Mkdir(dump, 0o755))
		tu.Session(t, e.docs, e.l.Upper(), e.l.Work(), tu.Op{Who: "app", Do: "dump", Arg: dump})
		view = files(tu.Tree(t, dump))
		history = append(history, fmt.Sprintf("第 %d 轮 %q → 应用看到 %v", round, ops, view))
		if rnd.IntN(3) == 0 { // 应用退出后主人又改了
			p := path()
			tu.Write(t, filepath.Join(e.docs, p), fresh("owner"))
			if v, _ := e.appTouched(p); !v {
				view[p] = fmt.Sprintf("owner-%d", n) // 应用没动过它，会直接看到
			}
		}

		owner := files(tu.Tree(t, e.docs))
		before := tu.Tree(t, e.docs)
		want, conflict := map[string]string{}, map[string]bool{}
		for p := range union(owner, base, view) {
			a, o, b := get(view, p), get(owner, p), get(base, p)
			switch {
			case eq(a, o) || eq(o, b):
				o = a
			case eq(a, b):
			default:
				conflict[p] = true
			}
			if o != nil {
				want[p] = *o
			}
		}

		r, err := merge.Submit(e.s, "abc", e.l)
		tu.Must(t, err)
		if r == nil {
			if !reflect.DeepEqual(view, owner) {
				t.Fatalf("第 %d 轮：漏掉了改动\n应用 %v\n主人 %v", round, view, owner)
			}
			continue
		}
		if rnd.IntN(3) == 0 && len(conflict) == 0 {
			e.mergeCrashing(r, 1+rnd.IntN(6))
			_, err := merge.Recover(e.s)
			tu.Must(t, err)
			if r, err = merge.Get(e.s, r.ID); err != nil { // 崩溃前其实已经完成
				if got := files(tu.Tree(t, e.docs)); !reflect.DeepEqual(got, want) {
					t.Fatalf("第 %d 轮恢复后：得到 %v\n应为 %v", round, got, want)
				}
				base, view = want, want
				continue
			}
			if got := tu.Tree(t, e.docs); !reflect.DeepEqual(got, before) {
				t.Fatalf("第 %d 轮崩溃后没有还原：得到 %v\n应为 %v", round, got, before)
			}
		}
		if rnd.IntN(5) == 0 { // 有时候拒绝，改动留到下一轮
			tu.Must(t, merge.Reject(e.s, r))
			continue
		}
		j, err := merge.Merge(e.s, r, merge.None)
		var ce *merge.ConflictError
		if errors.As(err, &ce) {
			if len(conflict) == 0 {
				t.Fatalf("第 %d 轮误报冲突：%v\n依据 %v\n主人 %v\n应用 %v", round, err, base, owner, view)
			}
			if got := tu.Tree(t, e.docs); !reflect.DeepEqual(got, before) {
				t.Fatalf("报冲突时改动了主人的目录")
			}
			take := []merge.Take{merge.App, merge.Mine, merge.Both}[rnd.IntN(3)]
			j = e.merge(r, take)
			// 主人的每个版本都要能找到；应用的版本只有选 mine 时才允许放弃
			have := contents(files(tu.Tree(t, e.docs)))
			for v := range slotContents(t, e.s) {
				have[v] = true
			}
			for p, v := range owner {
				if !have[v] {
					t.Fatalf("第 %d 轮 take=%s：主人的 %s（%s）丢了", round, take, p, v)
				}
			}
			for p, v := range view {
				if take != merge.Mine && !have[v] {
					t.Fatalf("第 %d 轮 take=%s：应用的 %s（%s）丢了", round, take, p, v)
				}
			}
		} else {
			tu.Must(t, err)
			if len(conflict) > 0 {
				t.Fatalf("第 %d 轮漏报冲突 %v", round, conflict)
			}
			if got := files(tu.Tree(t, e.docs)); !reflect.DeepEqual(got, want) {
				t.Fatalf("第 %d 轮合并结果：得到 %v\n应为 %v\n操作 %v", round, got, want, ops)
			}
		}
		e.clean()
		if rnd.IntN(3) == 0 {
			_, _, err := merge.Undo(e.s, j.ID, false)
			tu.Must(t, err)
			if got := files(tu.Tree(t, e.docs)); !reflect.DeepEqual(got, files(before)) {
				t.Fatalf("第 %d 轮撤销后：得到 %v\n应为 %v", round, got, files(before))
			}
		}
		base = files(tu.Tree(t, e.docs))
		view = base
	}
}

// appTouched 判断改动层里有没有 p 或遮住 p 的内容。
func (e *env) appTouched(p string) (bool, error) {
	for q := p; ; q = filepath.Dir(q) {
		st, err := os.Lstat(filepath.Join(e.l.Upper(), q))
		if err == nil && !st.IsDir() {
			return true, nil
		}
		if err == nil && q != p {
			b := make([]byte, 1)
			if n, _ := getxattr(filepath.Join(e.l.Upper(), q), b); n == 1 && b[0] == 'y' {
				return true, nil
			}
		}
		if q == "." {
			return false, nil
		}
	}
}

func get(m map[string]string, p string) *string {
	if v, ok := m[p]; ok {
		return &v
	}
	return nil
}

func eq(a, b *string) bool { return a == b || a != nil && b != nil && *a == *b }

func getxattr(p string, b []byte) (int, error) { return unix.Getxattr(p, "user.overlay.opaque", b) }

func union(ms ...map[string]string) map[string]bool {
	out := map[string]bool{}
	for _, m := range ms {
		for p := range m {
			out[p] = true
		}
	}
	return out
}
