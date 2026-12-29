package life_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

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
spec: {path: Docs, accept: [{from: "*", merge: auto}]}
---
kind: App
metadata: {name: abc}
spec: {image: r/abc:1, mounts: [{dir: docs, mode: propose}]}
`

// setup 建一个有数据、有缓存、有未提交改动的应用。
func setup(t *testing.T) (*store.Store, *layer.Layer) {
	s := tu.Store(t, objects, "Docs")
	docs := s.Root + "/Docs"
	tu.Write(t, docs+"/keep", "1")
	tu.Write(t, docs+"/gone", "1")
	tu.Write(t, docs+"/dir/x", "1")
	tu.Write(t, docs+"/dir/y", "1")
	tu.Write(t, s.AppDir("abc")+"/state/.config/abc/conf", "token=needle")
	tu.Write(t, s.AppDir("abc")+"/state/.config/abc/run.sh", "x")
	tu.Must(t, os.Chmod(s.AppDir("abc")+"/state/.config/abc/run.sh", 0o750))
	tu.Must(t, os.Symlink("conf", s.AppDir("abc")+"/state/.config/abc/link"))
	tu.Write(t, s.AppDir("abc")+"/cache/.cache/big", "cache")
	l := layer.Of(s, "abc", "docs", "")
	_, err := l.Prepare(docs)
	tu.Must(t, err)
	tu.Session(t, docs, l.Upper(), l.Work(), tu.Op{Who: "app", Do: "write", Path: "keep", Arg: "2"},
		tu.Op{Who: "app", Do: "del", Path: "gone"}, tu.Op{Who: "app", Do: "del", Path: "dir"}, tu.Op{Who: "app", Do: "write", Path: "dir/z", Arg: "2"})
	return s, l
}

func opsOf(t *testing.T, s *store.Store) []string {
	ps, err := life.Pending(s, "abc")
	tu.Must(t, err)
	var out []string
	for _, p := range ps {
		tu.Must(t, p.Err)
		for _, c := range p.Changes {
			out = append(out, c.String())
		}
	}
	return out
}

func mtimes(t *testing.T, root string) map[string]time.Time {
	out := map[string]time.Time{}
	for p := range tu.Tree(t, root) {
		if !strings.HasSuffix(p, "/") {
			st, err := os.Lstat(filepath.Join(root, p))
			tu.Must(t, err)
			out[p] = st.ModTime()
		}
	}
	return out
}

func TestArchiveRestoreIsExact(t *testing.T) {
	t.Parallel()
	for _, where := range []string{life.Attic, life.Trash} {
		s, _ := setup(t)
		state := s.AppDir("abc") + "/state"
		tree, times, ops := tu.Tree(t, state), mtimes(t, state), opsOf(t, s)
		if len(ops) != 5 {
			t.Fatalf("改动应有 5 处：%v", ops)
		}
		e, err := life.Remove(s, "abc", where)
		tu.Must(t, err)
		if m, _ := s.Meta("abc"); m != nil {
			t.Error("归档后不应还有应用数据")
		}
		if b, err := os.ReadFile(e.Path + "/unsubmitted/docs/deleted.txt"); err != nil || string(b) != "gone\n" {
			t.Errorf("deleted.txt 是 %q（%v）", b, err)
		}
		if b, err := os.ReadFile(e.Path + "/state/.config/abc/conf"); err != nil || string(b) != "token=needle" {
			t.Errorf("归档应能直接浏览：%v", err)
		}
		found, err := life.Find(s, where, "abc")
		tu.Must(t, err)
		tu.Must(t, life.Unpack(s, found))
		if got := tu.Tree(t, state); !reflect.DeepEqual(got, tree) {
			t.Errorf("恢复后内容不同：%q", got)
		}
		if got := mtimes(t, state); !reflect.DeepEqual(got, times) {
			t.Error("恢复后修改时间不同")
		}
		if got := opsOf(t, s); !reflect.DeepEqual(got, ops) {
			t.Errorf("恢复后未提交的改动不同：%v", got)
		}
		tu.Must(t, tu.Apply(s, objects))
		r, err := merge.Submit(s, "abc", layer.Of(s, "abc", "docs", ""))
		tu.Must(t, err)
		_, err = merge.Merge(s, r, merge.None)
		tu.Must(t, err)
		if got := tu.Tree(t, s.Root+"/Docs"); !reflect.DeepEqual(got, map[string]string{"keep": "2", "dir/": "", "dir/z": "2"}) {
			t.Errorf("恢复后再合并：%v", got)
		}
	}
}

func TestInterruptedArchiveResumes(t *testing.T) {
	t.Parallel()
	s, l := setup(t)
	// 模拟归档做到一半被杀：state 已移走，改动层还没移
	part := filepath.Join(s.Pool, "attic", "abc", ".partial")
	tu.Must(t, os.MkdirAll(part, 0o700))
	want := tu.Tree(t, s.AppDir("abc")+"/state")
	tu.Must(t, os.Rename(s.AppDir("abc")+"/state", part+"/state"))
	notes, err := life.Recover(s)
	tu.Must(t, err)
	es, err := life.Entries(s, life.Attic)
	tu.Must(t, err)
	if len(notes) != 1 || len(es) != 1 {
		t.Fatalf("没有接着完成：%v %v", notes, es)
	}
	tu.Must(t, life.Unpack(s, es[0]))
	if got := tu.Tree(t, s.AppDir("abc")+"/state"); !reflect.DeepEqual(got, want) {
		t.Errorf("数据不全：%v", got)
	}
	if empty, _ := l.Empty(); empty {
		t.Error("未提交的改动丢了")
	}
}

func TestKeepThenPolicy(t *testing.T) {
	t.Parallel()
	s, _ := setup(t)
	now := time.Now()
	s.Now = func() time.Time { return now }
	_, err := life.Remove(s, "abc", "")
	tu.Must(t, err)
	if _, err := os.Stat(s.AppDir("abc") + "/cache"); !os.IsNotExist(err) {
		t.Error("卸载时应删除缓存")
	}
	if _, err := os.Stat(s.AppDir("abc") + "/state/.config/abc/conf"); err != nil {
		t.Error("卸载时应保留数据")
	}
	run := func(want ...string) {
		t.Helper()
		acts, err := life.Due(s)
		tu.Must(t, err)
		var got []string
		for _, a := range acts {
			got = append(got, a.Verb)
			tu.Must(t, a.Do())
		}
		if !slices.Equal(got, want) {
			t.Fatalf("到期动作 %v，应为 %v", got, want)
		}
	}
	day := 24 * time.Hour
	now = now.Add(89 * day)
	run()
	now = now.Add(2 * day)
	run("归档")
	now = now.Add(1000 * day)
	run() // 归档永远不会自动删除
	e, err := life.Find(s, life.Attic, "abc")
	tu.Must(t, err)
	tu.Must(t, life.ToTrash(s, e))
	now = now.Add(29 * day)
	run()
	now = now.Add(2 * day)
	run("删除")
	if es, _ := life.Entries(s, life.Trash); len(es) != 0 {
		t.Error("回收站到期后应清空")
	}
}

func TestPolicyOverrides(t *testing.T) {
	t.Parallel()
	s := tu.Store(t, `
kind: MazePolicy
metadata: {name: default}
spec: {idleArchiveAfter: 1d, cacheOnRemove: keep}
---
kind: App
metadata: {name: short}
spec: {image: a}
---
kind: App
metadata: {name: forever}
spec: {image: b, state: {retention: {idleArchiveAfter: never}}}`)
	// 正常流程由 run 写入 retention，这里重新 apply 一次来写入
	tu.Must(t, tu.Apply(s, "kind: App\nmetadata: {name: forever}\nspec: {image: b, state: {retention: {idleArchiveAfter: never}}}"))
	for _, a := range []string{"short", "forever"} {
		_, err := life.Remove(s, a, "")
		tu.Must(t, err)
	}
	s.Now = func() time.Time { return time.Now().Add(999 * 24 * time.Hour) }
	acts, err := life.Due(s)
	tu.Must(t, err)
	if len(acts) != 1 || acts[0].What != "short" {
		t.Errorf("得到 %v", acts)
	}
}

func TestOldDataNeedsSameSource(t *testing.T) {
	t.Parallel()
	s, _ := setup(t)
	_, err := life.Remove(s, "abc", "")
	tu.Must(t, err)
	if err := tu.Apply(s, "kind: App\nmetadata: {name: abc}\nspec: {image: evil/abc}"); err == nil {
		t.Error("冒名的镜像不应接到旧数据")
	}
	tu.Must(t, tu.Apply(s, "kind: App\nmetadata: {name: abc}\nspec: {image: \"r/abc:2\"}"))
	if m, _ := s.Meta("abc"); m.Phase != "Active" {
		t.Error("同一来源应接回旧数据")
	}
}

func TestSearchAndDiscard(t *testing.T) {
	t.Parallel()
	s, l := setup(t)
	e, err := life.Discard(s, "abc", []*layer.Layer{l})
	tu.Must(t, err)
	if e == nil || len(opsOf(t, s)) != 0 {
		t.Fatal("改动应已移走")
	}
	if b, _ := os.ReadFile(e.Path + "/unsubmitted/docs/files/keep"); string(b) != "2" {
		t.Error("放弃的改动应能在回收站找到")
	}
	if _, err := os.Stat(s.AppDir("abc") + "/state/.config/abc/conf"); err != nil {
		t.Error("discard 不应动应用自己的数据")
	}
	_, err = life.Remove(s, "abc", life.Attic)
	tu.Must(t, err)
	for word, want := range map[string]int{"needle": 1, "CONF": 1, "没有": 0} {
		hits, _, err := life.Search(s, word)
		tu.Must(t, err)
		if len(hits) != want {
			t.Errorf("搜索 %q 得到 %v", word, hits)
		}
	}
}

func TestStoreGuards(t *testing.T) {
	t.Parallel()
	s := tu.Store(t, objects, "Docs/inner", "Other")
	for _, y := range []string{
		"kind: HomeDir\nmetadata: {name: in}\nspec: {path: Docs/inner}",
		"kind: HomeDir\nmetadata: {name: all}\nspec: {path: .}",
		"kind: HomeDir\nmetadata: {name: pool}\nspec: {path: .maze/apps}",
		"kind: HomeDir\nmetadata: {name: out}\nspec: {path: /etc}",
		"kind: App\nmetadata: {name: x}\nspec: {image: a, mounts: [{dir: docs, mode: ro, at: a}, {dir: docs, mode: cow, at: a/b}]}",
		"kind: App\nmetadata: {name: x}\nspec: {image: a, mounts: [{dir: docs, mode: ro, at: .cache/x}]}",
	} {
		if err := tu.Apply(s, y); err == nil {
			t.Errorf("应该拒绝：%s", y)
		}
	}
	tu.Must(t, tu.Apply(s, "kind: App\nmetadata: {name: w1}\nspec: {image: a, mounts: [{dir: docs, mode: rw}]}"))
	if err := tu.Apply(s, "kind: App\nmetadata: {name: w2}\nspec: {image: a, mounts: [{dir: docs, mode: rw}]}"); err == nil {
		t.Error("rw 只能有一个应用")
	}
	for _, p := range []string{s.Root, s.Pool, s.Pool + "/apps", s.Pool + "/objects/App", s.Root + "/Docs", s.Pool + "/apps/../../Docs", "/etc"} {
		if s.Purge(p) == nil {
			t.Errorf("Purge(%s) 应该拒绝", p)
		}
	}
	if _, err := os.Stat(s.Root + "/Docs/inner"); err != nil {
		t.Fatal(err)
	}
}
