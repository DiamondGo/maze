package layer_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"maze/internal/layer"
	"maze/internal/life"
	"maze/internal/merge"
	"maze/internal/store"
	tu "maze/internal/testutil"
)

func TestMain(m *testing.M) { tu.Main(m) }

const objects = `
kind: HomeDir
metadata: {name: docs}
spec: {path: DOCS, accept: [{from: "*", merge: auto}]}
---
kind: App
metadata: {name: abc}
spec: {image: abc, mounts: [{dir: docs, mode: propose, at: docs}]}
`

func edit(t *testing.T, l *layer.Layer, docs, path, data string) {
	t.Helper()
	_, err := l.Prepare(docs)
	tu.Must(t, err)
	tu.Session(t, docs, l.Upper(), l.Work(), tu.Op{Who: "app", Do: "write", Path: path, Arg: data})
}

// 目录在哪个分区，改动层、提交和撤销备份就在哪个分区，主目录的分区上什么都没有。
func TestEverythingStaysOnThePartition(t *testing.T) {
	t.Parallel()
	s, docs := tu.StoreWithDocs(t, true, objects)
	pool := filepath.Join(filepath.Dir(docs), ".maze")
	l := tu.Place(t, s, "abc", docs)
	edit(t, l, docs, "a", "1")
	r, err := merge.Submit(s, "abc", l)
	tu.Must(t, err)
	for _, p := range []string{l.Upper() + "/a", r.Payload(0)} {
		if _, err := os.Stat(p); err != nil || !store.Inside(p, pool) {
			t.Errorf("%s 应该在 %s 里：%v", p, pool, err)
		}
	}
	_, err = merge.Merge(s, r, merge.None)
	tu.Must(t, err)
	for _, d := range []string{"apps/abc/layers", "crs", "undo"} {
		if ds, _ := os.ReadDir(filepath.Join(s.Pool, d)); len(ds) != 0 {
			t.Errorf("主目录的分区上不应有 %s：%v", d, ds)
		}
	}
	if m := tu.Tree(t, docs); m["a"] != "1" {
		t.Errorf("没有合并：%v", m)
	}
}

// NTFS 之类的分区不能存放改动层，要放回主目录的分区；合并仍然在目标分区上进行。
func TestFallsBackWhenPartitionCannotHoldLayers(t *testing.T) {
	t.Parallel()
	s, docs := tu.StoreWithDocs(t, true, objects)
	s.CanBeUpper = func(p string) (bool, error) { return p == s.Pool, nil }
	l := tu.Place(t, s, "abc", docs)
	if l.Pool != s.Pool {
		t.Fatalf("改动层在 %s", l.Base)
	}
	edit(t, l, docs, "a", "1")
	r, err := merge.Submit(s, "abc", l)
	tu.Must(t, err)
	_, err = merge.Merge(s, r, merge.None)
	tu.Must(t, err)
	if m := tu.Tree(t, docs); m["a"] != "1" {
		t.Errorf("没有合并：%v", m)
	}
}

// HomeDir 换到另一个分区之后：有改动的层留在原处，没有改动的才换过去。
func TestMovedHomeDirKeepsUnsubmittedChanges(t *testing.T) {
	t.Parallel()
	s := tu.Store(t, strings.ReplaceAll(objects, "DOCS", "Docs"), "Docs")
	near, dir := s.Root+"/Docs", tu.Far(t)
	far := dir + "/Docs"
	tu.Must(t, os.Mkdir(far, 0o755))
	tu.Must(t, s.AddStorage("far", dir))
	old := tu.Place(t, s, "abc", near)
	edit(t, old, near, "a", "没提交")
	tu.Must(t, tu.Apply(s, strings.ReplaceAll(objects, "DOCS", far)))
	l := tu.Place(t, s, "abc", far)
	if b, _ := os.ReadFile(l.Upper() + "/a"); l.Base != old.Base || string(b) != "没提交" {
		t.Fatalf("改动丢了：%s", l.Base)
	}
	_, err := life.Discard(s, "abc", []*layer.Layer{l})
	tu.Must(t, err)
	_, err = l.Prepare(far) // 留下一个空的层
	tu.Must(t, err)
	if l = tu.Place(t, s, "abc", far); !store.Inside(l.Base, dir) {
		t.Errorf("没有改动时应换到新的分区：%s", l.Base)
	}
	if _, err := os.Lstat(old.Base); !os.IsNotExist(err) {
		t.Errorf("旧的空层没有清理：%v", err)
	}
}

// 分区没登记或没挂载时要报错，不能当作那里没有数据。
func TestMissingPartition(t *testing.T) {
	t.Parallel()
	s, docs := tu.StoreWithDocs(t, true, objects)
	edit(t, tu.Place(t, s, "abc", docs), docs, "a", "1")
	pool := filepath.Join(filepath.Dir(docs), ".maze")
	tu.Must(t, os.Rename(pool, pool+"-away"))
	if _, err := layer.All(s, "abc"); err == nil || !strings.Contains(err.Error(), "没有挂载") {
		t.Errorf("应该报错：%v", err)
	}
	if _, err := life.Remove(s, "abc", life.Trash); err == nil {
		t.Error("改动层所在的分区不可用时不应归档")
	}
	if _, err := os.Stat(s.AppDir("abc") + "/meta.json"); err != nil {
		t.Error("应用数据不应被动过")
	}
	tu.Must(t, os.Rename(pool+"-away", pool))
	if ls, err := layer.All(s, "abc"); err != nil || len(ls) != 1 {
		t.Errorf("重新挂载后应能找到：%v %v", ls, err)
	}
}

func TestUnregisteredPartition(t *testing.T) {
	t.Parallel()
	s := tu.Store(t, "")
	if _, err := s.LayerPool(tu.Far(t)); err == nil || !strings.Contains(err.Error(), "storage add") {
		t.Errorf("应提示登记：%v", err)
	}
}

func TestAddStorageGuards(t *testing.T) {
	t.Parallel()
	s := tu.Store(t, "kind: HomeDir\nmetadata: {name: in}\nspec: {path: Mounted}", "Mounted/sub")
	a, b := tu.Dir(t), tu.Dir(t)
	tu.Must(t, s.AddStorage("a", a))
	tu.Must(t, s.AddStorage("a", a)) // 重复登记没有影响
	other := tu.Store(t, "")
	for what, err := range map[string]error{
		"换掉已登记的路径":       s.AddStorage("a", b),
		"同一个路径用两个名字":     s.AddStorage("a2", a),
		"主目录自己":          s.AddStorage("root", s.Root),
		"另一套 maze 的主目录":  s.AddStorage("o", other.Root),
		"另一套 maze 在用的分区": other.AddStorage("a", a),
		"HomeDir 里面":     s.AddStorage("in", s.Root+"/Mounted/sub"),
	} {
		if err == nil {
			t.Errorf("应该拒绝：%s", what)
		}
	}
	if _, err := store.Init(a); err == nil {
		t.Error("别人的 storage 不能再初始化成主目录")
	}
	if ps, err := s.Pools(); err != nil || len(ps) != 2 {
		t.Errorf("%v %v", ps, err)
	}
}

// 目录名里的 [ ] * 不能被当成通配符，否则数据会像不存在一样。
func TestGlobCharactersInPath(t *testing.T) {
	t.Parallel()
	root := filepath.Join(tu.Dir(t), "a[1]*?")
	tu.Must(t, os.MkdirAll(root+"/Docs", 0o755))
	s, err := store.Init(root)
	tu.Must(t, err)
	tu.Must(t, tu.Apply(s, strings.ReplaceAll(objects, "DOCS", "Docs")))
	l := tu.Place(t, s, "abc", root+"/Docs")
	edit(t, l, root+"/Docs", "a", "1")
	if ls, err := layer.All(s, "abc"); err != nil || len(ls) != 1 {
		t.Fatalf("找不到改动层：%v %v", ls, err)
	}
	_, err = life.Remove(s, "abc", life.Attic)
	tu.Must(t, err)
	if es, err := life.Entries(s, life.Attic); err != nil || len(es) != 1 {
		t.Errorf("找不到归档：%v %v", es, err)
	}
}
