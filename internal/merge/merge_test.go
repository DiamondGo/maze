package merge_test

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"maze/internal/layer"
	"maze/internal/merge"
	"maze/internal/store"
	tu "maze/internal/testutil"
)

func TestMain(m *testing.M) { tu.Main(m) }

const objects = `
kind: HomeDir
metadata: {name: docs}
spec:
  path: DOCS
  accept: [{from: "*", merge: auto}]
---
kind: App
metadata: {name: abc}
spec: {image: abc, mounts: [{dir: docs, mode: propose, at: docs}]}
`

type env struct {
	*testing.T
	s    *store.Store
	docs string
	l    *layer.Layer
}

func setup(t *testing.T, files ...string) *env {
	t.Helper()
	return setupAt(t, false, files...)
}

// setupAt 的 far 为真时，主人的目录在另一个分区上。
func setupAt(t *testing.T, far bool, files ...string) *env {
	t.Helper()
	s, docs := tu.StoreWithDocs(t, far, objects)
	e := &env{t, s, docs, tu.Place(t, s, "abc", docs)}
	for i := 0; i < len(files); i += 2 {
		tu.Write(t, filepath.Join(e.docs, files[i]), files[i+1])
	}
	return e
}

// session 运行一次应用；ops 每四个一组：谁、动作、路径、参数。
func (e *env) session(ops ...string) {
	e.Helper()
	if r, err := merge.Pending(e.s, "abc", e.l); err != nil {
		e.Fatal(err)
	} else if r == nil {
		tu.Must(e, e.l.Tidy(e.docs))
	}
	_, err := e.l.Prepare(e.docs)
	tu.Must(e, err)
	var o []tu.Op
	for i := 0; i < len(ops); i += 4 {
		o = append(o, tu.Op{Who: ops[i], Do: ops[i+1], Path: ops[i+2], Arg: ops[i+3]})
	}
	tu.Session(e, e.docs, e.l.Upper(), e.l.Work(), o...)
}

func (e *env) submit() *merge.Request {
	e.Helper()
	r, err := merge.Submit(e.s, "abc", e.l)
	tu.Must(e, err)
	if r == nil {
		e.Fatal("应该有改动")
	}
	return r
}

func (e *env) merge(r *merge.Request, take merge.Take) *merge.Journal {
	e.Helper()
	j, err := merge.Merge(e.s, r, take)
	tu.Must(e, err)
	return j
}

func (e *env) want(files ...string) {
	e.Helper()
	w := map[string]string{}
	for i := 0; i < len(files); i += 2 {
		w[files[i]] = files[i+1]
	}
	if got := tu.Tree(e, e.docs); !reflect.DeepEqual(got, w) {
		e.Fatalf("主人的目录：\n得到 %q\n应为 %q", got, w)
	}
}

func (e *env) clean() {
	e.Helper()
	if ok, err := e.l.Empty(); err != nil || !ok {
		e.Errorf("合并后改动层应该是空的：%v %v", tu.Tree(e, e.l.Upper()), err)
	}
}

func TestMergeAndUndo(t *testing.T) {
	t.Parallel()
	e := setup(t, "a", "1", "b", "1", "keep", "k", "d/x", "x", "d/y", "y", "old/deep/z", "z")
	e.session("app", "write", "a", "2", "app", "del", "b", "", "app", "save", "new/n", "n",
		"app", "del", "d", "", "app", "write", "d/x2", "x2", "app", "del", "old", "", "app", "mkdir", "empty", "")
	e.want("a", "1", "b", "1", "keep", "k", "d/", "", "d/x", "x", "d/y", "y", "old/", "", "old/deep/", "", "old/deep/z", "z")
	j := e.merge(e.submit(), merge.None)
	e.want("a", "2", "keep", "k", "new/", "", "new/n", "n", "d/", "", "d/x2", "x2", "empty/", "")
	e.clean()
	_, _, err := merge.Undo(e.s, j.ID, false)
	tu.Must(t, err)
	e.want("a", "1", "b", "1", "keep", "k", "d/", "", "d/x", "x", "d/y", "y", "old/", "", "old/deep/", "", "old/deep/z", "z")
	if _, _, err := merge.Undo(e.s, j.ID, false); err == nil {
		t.Error("不能撤销两次")
	}
}

func TestOwnerAndAppTouchDifferentFiles(t *testing.T) {
	t.Parallel()
	e := setup(t, "a", "1", "b", "1", "c", "1")
	e.session("app", "read", "b", "", "app", "write", "a", "app", "owner", "save", "b", "owner", "owner", "del", "c", "", "owner", "write", "d", "owner")
	e.merge(e.submit(), merge.None)
	e.want("a", "app", "b", "owner", "d", "owner")
	e.clean()
}

func TestConflicts(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		ops  []string
		take map[merge.Take][]string // 选择 → 期望结果，@ 代表另存的名字
	}{
		{"双方都改", []string{"app", "write", "f", "app", "owner", "write", "f", "own"},
			map[merge.Take][]string{merge.App: {"f", "app"}, merge.Mine: {"f", "own"}, merge.Both: {"f", "own", "@", "app"}}},
		{"主人先改应用后改", []string{"owner", "save", "f", "own", "app", "write", "f", "app"},
			map[merge.Take][]string{merge.App: {"f", "app"}, merge.Mine: {"f", "own"}, merge.Both: {"f", "own", "@", "app"}}},
		{"应用改主人删", []string{"app", "write", "f", "app", "owner", "del", "f", ""},
			map[merge.Take][]string{merge.App: {"f", "app"}, merge.Mine: {}, merge.Both: {"@", "app"}}},
		{"应用删主人改", []string{"app", "del", "f", "", "owner", "write", "f", "own"},
			map[merge.Take][]string{merge.App: {}, merge.Mine: {"f", "own"}, merge.Both: {"f", "own"}}},
		{"双方都新建", []string{"app", "write", "g", "app", "owner", "write", "g", "own"},
			map[merge.Take][]string{merge.App: {"f", "1", "g", "app"}, merge.Mine: {"f", "1", "g", "own"}, merge.Both: {"f", "1", "g", "own", "@", "app"}}},
	} {
		for take, want := range c.take {
			t.Run(c.name+"/"+string(take), func(t *testing.T) {
				t.Parallel()
				e := setup(t, "f", "1")
				e.session(c.ops...)
				before := tu.Tree(t, e.docs)
				r := e.submit()
				var ce *merge.ConflictError
				if _, err := merge.Merge(e.s, r, merge.None); !errors.As(err, &ce) {
					t.Fatalf("应该报冲突，得到 %v", err)
				}
				if got := tu.Tree(t, e.docs); !reflect.DeepEqual(got, before) {
					t.Fatalf("报冲突时不应改动任何东西：%v", got)
				}
				j := e.merge(r, take)
				w := map[string]string{}
				name := "f"
				if c.name == "双方都新建" {
					name = "g"
				}
				for i := 0; i < len(want); i += 2 {
					w[strings.Replace(want[i], "@", name+".abc-"+r.ID[len(r.ID)-4:], 1)] = want[i+1]
				}
				if got := tu.Tree(t, e.docs); !reflect.DeepEqual(got, w) {
					t.Fatalf("得到 %q，应为 %q", got, w)
				}
				e.clean()
				if _, _, err := merge.Undo(e.s, j.ID, false); err != nil {
					t.Fatal(err)
				}
				if got := tu.Tree(t, e.docs); !reflect.DeepEqual(got, before) {
					t.Fatalf("撤销后 %q，应为 %q", got, before)
				}
			})
		}
	}
}

// 应用整个删掉的目录里，主人后来放了新文件：新文件必须留下。
func TestDeletedDirKeepsOwnersNewFiles(t *testing.T) {
	t.Parallel()
	e := setup(t, "d/x", "x")
	e.session("app", "del", "d", "")
	tu.Write(t, e.docs+"/d/precious", "p")
	e.merge(e.submit(), merge.None)
	e.want("d/", "", "d/precious", "p")
	e.clean()
}

// 双方都删了的文件，主人以后重建时应用要能看到。
func TestBothDeletedThenOwnerRecreates(t *testing.T) {
	t.Parallel()
	e := setup(t, "a", "1")
	e.session("app", "del", "a", "", "owner", "del", "a", "")
	if r, err := merge.Submit(e.s, "abc", e.l); r != nil || err != nil {
		t.Fatalf("不应有改动：%v %v", r, err)
	}
	e.session()
	tu.Write(t, e.docs+"/a", "主人重建的")
	e.session("app", "mv", "a", "b")
	e.merge(e.submit(), merge.None)
	e.want("b", "主人重建的")
}

// 撤销把旧文件换回来，会改变它的 ctime。另一个应用依据旧文件做的改动不应因此冲突。
func TestUndoDoesNotCauseFalseConflicts(t *testing.T) {
	t.Parallel()
	e := setup(t, "a", "1")
	tu.Must(t, tu.Apply(e.s, "kind: App\nmetadata: {name: other}\nspec: {image: o, mounts: [{dir: docs, mode: propose, at: docs}]}"))
	o := &env{t, e.s, e.docs, tu.Place(t, e.s, "other", e.docs)}
	o.session("app", "write", "a", "other")
	e.session("app", "write", "a", "2")
	j := e.merge(e.submit(), merge.None)
	_, _, err := merge.Undo(e.s, j.ID, false)
	tu.Must(t, err)
	r, err := merge.Submit(e.s, "other", o.l)
	tu.Must(t, err)
	e.merge(r, merge.None)
	e.want("a", "other")
}

// 只碰了时间戳或 ctime，内容没变，不应该算冲突。
func TestTouchAfterSubmitIsNotConflict(t *testing.T) {
	t.Parallel()
	e := setup(t, "a", "1")
	e.session("app", "write", "a", "2")
	r := e.submit()
	tu.Must(t, os.Chtimes(e.docs+"/a", e.s.Now(), e.s.Now()))
	e.merge(r, merge.None)
	e.want("a", "2")
}

// 提交等待确认期间应用继续改动，这些新改动不能丢。
func TestChangesAfterSubmitSurvive(t *testing.T) {
	t.Parallel()
	e := setup(t, "a", "1", "b", "1", "d/x", "1")
	e.session("app", "write", "a", "2", "app", "write", "b", "2", "app", "write", "n/new", "2", "app", "write", "same", "2",
		"app", "del", "d", "", "app", "write", "d/y", "2")
	r := e.submit()
	e.session("app", "write", "a", "3", "app", "del", "b", "", "app", "del", "n", "", "app", "write", "later", "3", "app", "del", "d/y", "")
	e.merge(r, merge.None)
	e.want("a", "2", "b", "2", "n/", "", "n/new", "2", "same", "2", "d/", "", "d/y", "2")
	e.merge(e.submit(), merge.None)
	e.want("a", "3", "same", "2", "later", "3", "d/", "")
	e.clean()
}

func TestUndoRefusesWhenChangedLater(t *testing.T) {
	t.Parallel()
	e := setup(t, "a", "1", "b", "1")
	e.session("app", "write", "a", "2", "app", "write", "b", "2")
	j := e.merge(e.submit(), merge.None)
	tu.Write(t, e.docs+"/a", "主人后来改的")
	if _, _, err := merge.Undo(e.s, j.ID, false); err == nil {
		t.Fatal("应该拒绝")
	}
	e.want("a", "主人后来改的", "b", "2")
	_, skipped, err := merge.Undo(e.s, j.ID, true)
	tu.Must(t, err)
	if len(skipped) != 1 {
		t.Errorf("跳过了 %v", skipped)
	}
	e.want("a", "主人后来改的", "b", "1")
}

func TestNeedsReview(t *testing.T) {
	t.Parallel()
	e := setup(t, "notes", "n", "run.sh", "echo")
	for _, c := range []struct{ why, ops string }{
		{"普通文件", "write|ok.txt|hi"}, {"脚本", "write|x|#!/bin/sh\n"}, {"可执行", "chmod|run.sh|"}, {"链接", "link|l|/etc/passwd"},
		{"启动文件", "write|.bashrc|x"}, {"git 钩子", "write|p/.git/hooks/pre-commit|x"}, {"自启动", "write|autostart/a.desktop|x"},
	} {
		o := strings.SplitN(c.ops, "|", 3)
		e.session("app", o[0], o[1], o[2])
		r := e.submit()
		if (len(r.Reasons) == 0) != (c.why == "普通文件") {
			t.Errorf("%s：需要确认的理由是 %v", c.why, r.Reasons)
		}
		e.merge(r, merge.None)
	}
}

func TestRules(t *testing.T) {
	t.Parallel()
	e := setup(t)
	tu.Must(t, tu.Apply(e.s, `
kind: HomeDir
metadata: {name: docs}
spec:
  path: Docs
  accept:
    - {from: abc, paths: ["secret/**"], merge: reject}
    - {from: abc, paths: ["in/**"], merge: auto}`))
	e.session("app", "write", "in/a", "1")
	if r := e.submit(); len(r.Reasons) != 0 {
		t.Errorf("应自动合并：%v", r.Reasons)
	} else {
		e.merge(r, merge.None)
	}
	e.session("app", "write", "other", "1")
	r := e.submit()
	if len(r.Reasons) != 1 {
		t.Errorf("没有匹配规则时应要求确认：%v", r.Reasons)
	}
	if _, err := merge.Submit(e.s, "abc", e.l); err == nil {
		t.Error("已有待处理的提交时不能再提交")
	}
	tu.Must(t, merge.Reject(e.s, r))
	e.session("app", "write", "secret/x", "1")
	if _, err := merge.Submit(e.s, "abc", e.l); err == nil {
		t.Error("reject 规则没有生效")
	}
}

// 应用把目录换成同名的真实目录，而主人那边是指向外面的链接：合并不能写到外面。
func TestOwnerSymlinkIsNotFollowed(t *testing.T) {
	t.Parallel()
	e := setup(t, "sub/x", "1")
	tu.Must(t, os.Mkdir(e.s.Root+"/outside", 0o755))
	e.session("app", "write", "sub/new", "evil")
	r := e.submit()
	tu.Must(t, os.Rename(e.docs+"/sub", e.docs+"/sub2"))
	tu.Must(t, os.Symlink("../outside", e.docs+"/sub"))
	for _, take := range []merge.Take{merge.None, merge.App, merge.Both} {
		if _, err := merge.Merge(e.s, r, take); err == nil {
			t.Errorf("take=%q 应该失败", take)
		}
	}
	if got := tu.Tree(t, e.s.Root+"/outside"); len(got) != 0 {
		t.Errorf("写到了目录之外：%v", got)
	}
}

func TestWeirdNames(t *testing.T) {
	t.Parallel()
	bad := "bad\xff name\n\x1b[31m"
	e := setup(t, bad+"/f", "1")
	e.session("app", "write", bad+"/g", "2") // 经过 JSON 传参会改坏名字，所以下面直接写改动层
	tu.Must(t, os.RemoveAll(e.l.Upper()))
	tu.Write(t, filepath.Join(e.l.Upper(), bad, "f"), "2")
	e.merge(e.submit(), merge.None)
	if got := tu.Tree(t, e.docs)[bad+"/f"]; got != "2" {
		t.Errorf("得到 %q", tu.Tree(t, e.docs))
	}
}

func (e *env) mergeCrashing(r *merge.Request, n int) (crashed bool) {
	e.Helper()
	return tu.CrashAt(e, e.s, n, func() error { _, err := merge.Merge(e.s, r, merge.None); return err })
}

func TestCrashAtEveryStep(t *testing.T) {
	for _, far := range []bool{false, true} {
		t.Run(fmt.Sprintf("far=%v", far), func(t *testing.T) { t.Parallel(); crashAtEveryStep(t, far) })
	}
}

func crashAtEveryStep(t *testing.T, far bool) {
	for n := 1; ; n++ {
		e := setupAt(t, far, "a", "1", "b", "1", "d/x", "1", "e/deep/y", "1")
		e.session("app", "write", "a", "2", "app", "del", "b", "", "app", "write", "n/m/new", "2", "app", "del", "e", "", "app", "write", "d/x", "2")
		before := tu.Tree(t, e.docs)
		r := e.submit()
		crashed := e.mergeCrashing(r, n)
		notes, err := merge.Recover(e.s)
		tu.Must(t, err)
		after := map[string]string{"a": "2", "n/": "", "n/m/": "", "n/m/new": "2", "d/": "", "d/x": "2"}
		got := tu.Tree(t, e.docs)
		if !crashed {
			if n < 8 {
				t.Fatalf("检查点太少：%d", n)
			}
			return
		}
		if len(notes) > 0 { // 已还原，应能重新合并
			if !reflect.DeepEqual(got, before) {
				t.Fatalf("第 %d 步崩溃后没有还原：%q", n, got)
			}
			r, err := merge.Get(e.s, r.ID)
			tu.Must(t, err)
			e.merge(r, merge.None)
			got = tu.Tree(t, e.docs)
		}
		if !reflect.DeepEqual(got, after) {
			t.Fatalf("第 %d 步崩溃后重新合并：%q", n, got)
		}
		e.clean()
		if rs, _ := merge.List(e.s); len(rs) != 0 {
			t.Errorf("提交没有清理")
		}
	}
}

// 主人恰好在合并的每个间隙保存文件：新内容不能丢，其余文件要么全合并要么全不合并。
func TestOwnerRacesMerge(t *testing.T) {
	t.Parallel()
	for n := 1; n <= 8; n++ {
		for _, victim := range []string{"a", "b", "new"} {
			e := setup(t, "a", "1", "b", "1", "c", "1")
			e.session("app", "write", "a", "2", "app", "del", "b", "", "app", "write", "new", "2", "app", "write", "c", "2")
			r := e.submit()
			i := 0
			e.s.Checkpoint = func(string) {
				if i++; i == n {
					tu.Write(t, e.docs+"/.tmp-owner", "主人刚保存的")
					tu.Must(t, os.Rename(e.docs+"/.tmp-owner", filepath.Join(e.docs, victim)))
				}
			}
			_, err := merge.Merge(e.s, r, merge.None)
			if got := tu.Tree(t, e.docs)[victim]; i >= n && got != "主人刚保存的" {
				t.Fatalf("间隙 %d，%s：主人的内容丢了，现在是 %q（%v）", n, victim, got, err)
			}
			if c := tu.Tree(t, e.docs)["c"]; (err == nil) != (c == "2") {
				t.Fatalf("间隙 %d，%s：合并不完整，c=%q，err=%v", n, victim, c, err)
			}
		}
	}
}

func contents(m map[string]string) map[string]bool {
	out := map[string]bool{}
	for _, v := range m {
		out[v] = true
	}
	return out
}

func files(m map[string]string) map[string]string {
	m = maps.Clone(m)
	maps.DeleteFunc(m, func(k, _ string) bool { return strings.HasSuffix(k, "/") })
	return m
}

func slotContents(t *testing.T, s *store.Store) map[string]bool {
	out := map[string]bool{}
	pools, err := s.Pools()
	tu.Must(t, err)
	for _, pool := range pools {
		m, _ := filepath.Glob(filepath.Join(pool, "undo", "*", "slots", "*"))
		for _, p := range m {
			b, err := os.ReadFile(p)
			tu.Must(t, err)
			out[string(b)] = true
		}
	}
	return out
}
