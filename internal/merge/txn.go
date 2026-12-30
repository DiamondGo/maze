package merge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"maze/internal/fsx"
	"maze/internal/layer"
	"maze/internal/store"

	"golang.org/x/sys/unix"
)

// Step 是合并的一个动作。slots/<n> 在执行前放新内容，执行后放换出来的旧内容。
type Step struct {
	Op     layer.Op `json:"op"`
	Path   fsx.Path `json:"path"`
	Item   int      `json:"item"`
	Expect *fsx.Sig `json:"expect,omitempty"` // 主人那边应有的样子
	New    *fsx.Sig `json:"new,omitempty"`    // 新内容的签名
}

// Journal 是一次合并的日志，也是撤销的依据。
type Journal struct {
	ID      string          `json:"id"`
	App     string          `json:"app"`
	Dir     string          `json:"dir"`
	Root    string          `json:"root"`
	Status  string          `json:"status"` // applying / done / undone / interrupted
	Time    time.Time       `json:"time"`
	Steps   []*Step         `json:"steps"`
	Made    []fsx.Path      `json:"made"` // 合并时新建的目录
	Outcome []layer.Settled `json:"outcome"`
	txn     string
}

func (j *Journal) slots() string { return filepath.Join(j.txn, "slots") }
func (j *Journal) save() error   { return fsx.WriteJSON(filepath.Join(j.txn, "journal.json"), j) }

// Take 决定冲突时采用谁的版本。
type Take string

const (
	None Take = ""     // 有冲突就不合并
	App  Take = "app"  // 用应用的，主人的进撤销备份
	Mine Take = "mine" // 用主人的，丢弃应用对该文件的改动
	Both Take = "both" // 主人的不动，应用的另存一份
)

// Merge 合并一个提交。调用者要持有全局锁和应用锁。
func Merge(s *store.Store, r *Request, take Take) (*Journal, error) {
	if r.Status != "pending" {
		return nil, fmt.Errorf("%s 已经处理过了", r.ID)
	}
	root, err := s.HomeDirPath(r.Dir)
	if err != nil {
		return nil, err
	}
	pool, err := s.PoolFor(root)
	if err != nil {
		return nil, err
	}
	j := &Journal{ID: r.ID, App: r.App, Dir: r.Dir, Root: root, Status: "applying", Time: s.Now(), txn: filepath.Join(pool, "undo", r.ID)}
	if err := j.plan(r, take); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(j.txn); err == nil {
		return nil, fmt.Errorf("%s 已存在，请重新运行一次命令以完成恢复", j.txn)
	}
	if err := j.stage(s, r); err != nil {
		return nil, errors.Join(err, s.Purge(j.txn)) // 主人的目录还没动过
	}
	for n, st := range j.Steps {
		s.Checkpoint(fmt.Sprintf("step%d", n))
		if err := j.do(s, n, st); err != nil {
			changed, e := j.rollback(s)
			if len(changed) > 0 {
				err = fmt.Errorf("%w\n还原时这些文件又被改过，没有动：%s", err, strings.Join(changed, "、"))
			}
			return nil, errors.Join(err, e)
		}
	}
	s.Checkpoint("end")
	j.Status = "done"
	if err := j.save(); err != nil {
		return nil, err
	}
	s.Checkpoint("done")
	r.Status, r.Outcome = "merged", j.Outcome
	if err := r.save(); err != nil {
		return nil, err
	}
	return j, finish(s, r)
}

// plan 对照主人的当前内容，决定每一步做什么。
func (j *Journal) plan(r *Request, take Take) error {
	var left []string
	for n, it := range r.Items {
		path := string(it.Path)
		st, err := Evaluate(j.Root, it)
		if err != nil {
			return err
		}
		step := &Step{Op: it.Op, Path: it.Path, Item: n, Expect: st.Cur}
		merged := true
		switch {
		case st.Same:
			step = nil
		case st.Conflict == "":
		case take == None:
			left = append(left, conflictLine(path, st.Conflict))
			continue
		case take == Mine || (take == Both && !it.IsWrite()):
			step, merged = nil, false
		case take == Both:
			p, err := bothName(j.Root, path, r)
			if err != nil {
				return err
			}
			step.Op, step.Path, step.Expect, merged = layer.Add, fsx.Path(p), nil, false
		case take == App:
			if st.Cur != nil && st.Cur.Kind == fsx.Dir {
				return fmt.Errorf("%s：主人那边现在是目录，不能覆盖，只能选 mine 或 both", fsx.Show(path))
			}
			if it.IsWrite() {
				if step.Op = layer.Modify; st.Cur == nil {
					step.Op = layer.Add
				}
			}
		default:
			return fmt.Errorf("--take 只能是 app、mine 或 both")
		}
		if step != nil {
			j.Steps = append(j.Steps, step)
		}
		j.Outcome = append(j.Outcome, layer.Settled{Rel: it.Rel, Upper: it.Upper, Merged: merged})
	}
	if left != nil {
		return &ConflictError{left}
	}
	return nil
}

func bothName(root, path string, r *Request) (string, error) {
	ext := filepath.Ext(path)
	if ext == filepath.Base(path) { // .bashrc 这样的名字没有扩展名
		ext = ""
	}
	p := strings.TrimSuffix(path, ext) + "." + r.App + "-" + r.ID[len(r.ID)-4:] + ext
	s, err := fsx.Stat(root, p)
	if err == nil && s != nil {
		err = fmt.Errorf("%s 已存在", fsx.Show(p))
	}
	return p, err
}

// stage 把新内容放到目标分区并写好日志。这一步不碰主人的目录。
func (j *Journal) stage(s *store.Store, r *Request) error {
	var need int64
	for _, st := range j.Steps {
		if st.Op != layer.Add && st.Op != layer.Mkdir {
			continue
		}
		parts := strings.Split(string(st.Path), "/")
		if st.Op == layer.Add {
			parts = parts[:len(parts)-1]
		}
		for i := range parts {
			p := strings.Join(parts[:i+1], "/")
			cur, err := fsx.Stat(j.Root, p)
			if err != nil {
				return err
			}
			if cur == nil && !slices.Contains(j.Made, fsx.Path(p)) {
				j.Made = append(j.Made, fsx.Path(p))
			}
		}
	}
	for _, st := range j.Steps {
		if st.Op == layer.Add || st.Op == layer.Modify {
			need += r.Items[st.Item].Upper.Size
		}
	}
	if err := checkSpace(filepath.Dir(j.txn), need); err != nil {
		return err
	}
	if err := os.MkdirAll(j.slots(), 0o700); err != nil {
		return err
	}
	for n, st := range j.Steps {
		if st.Op != layer.Add && st.Op != layer.Modify {
			continue
		}
		it, name := r.Items[st.Item], fmt.Sprint(n)
		slot := filepath.Join(j.slots(), name)
		if it.Target != "" {
			if err := os.Symlink(string(it.Target), slot); err != nil {
				return err
			}
		} else {
			src := r.Payload(st.Item)
			h, err := fsx.Copy(filepath.Dir(src), filepath.Base(src), slot)
			if err != nil {
				return err
			}
			if h != it.SHA256 {
				return fmt.Errorf("提交 %s 的内容已损坏：%s", r.ID, fsx.Show(string(it.Path)))
			}
			if err := setAttrs(slot, it); err != nil {
				return err
			}
		}
		var err error
		if st.New, err = fsx.Stat(j.slots(), name); err != nil {
			return err
		}
	}
	return j.save()
}

func (j *Journal) do(s *store.Store, n int, st *Step) error {
	path, slot := string(st.Path), fmt.Sprint(n)
	raced := &ConflictError{[]string{conflictLine(path, "合并的这一刻主人又改了它，请重试")}}
	// 换出来的旧文件必须是预期的版本。不是也没关系，它还在 slot 里，还原时会换回去
	verify := func() error {
		old, err := fsx.Stat(j.slots(), slot)
		if err == nil && !fsx.SameLoose(old, st.Expect) {
			err = raced
		}
		return err
	}
	switch st.Op {
	case layer.Mkdir:
		return fsx.MkdirAll(j.Root, path)
	case layer.Add:
		err := fsx.Rename(j.slots(), slot, j.Root, path, fsx.NoReplace, true)
		if errors.Is(err, os.ErrExist) {
			return raced
		}
		return err
	case layer.Modify:
		err := fsx.Rename(j.slots(), slot, j.Root, path, fsx.Exchange, false)
		if errors.Is(err, os.ErrNotExist) {
			return raced
		}
		if err != nil {
			return err
		}
		s.Checkpoint("swapped")
		return verify()
	case layer.Delete:
		err := fsx.Rename(j.Root, path, j.slots(), slot, fsx.NoReplace, false)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return verify()
	case layer.Rmdir:
		err := fsx.Rmdir(j.Root, path)
		if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, os.ErrNotExist) {
			return nil // 主人放了新东西，目录留着
		}
		return err
	}
	return fmt.Errorf("未知操作 %q", st.Op)
}

// ---------- 还原：失败回滚、崩溃恢复、maze undo 共用 ----------

// revert 按日志倒着还原。每一步是否执行过，由磁盘上的实际状态判断。
// 返回合并之后又被主人改过、因此没有还原的路径。dry 时只检查。
func (j *Journal) revert(dry bool) (changed []string, err error) {
	for n := len(j.Steps) - 1; n >= 0; n-- {
		st, slot := j.Steps[n], fmt.Sprint(n)
		path := string(st.Path)
		old, err := fsx.Stat(j.slots(), slot)
		if err != nil {
			return changed, err
		}
		cur, err := fsx.Stat(j.Root, path)
		if err != nil && !errors.Is(err, fsx.ErrUnsafe) {
			return changed, err
		}
		var done, clean bool // 这一步执行过；主人之后没再动过
		var act func() error
		switch st.Op {
		case layer.Add:
			done, clean = old == nil && cur != nil, fsx.SameLoose(cur, st.New)
			act = func() error { return fsx.Rename(j.Root, path, j.slots(), slot, fsx.NoReplace, false) }
		case layer.Modify:
			done, clean = old != nil && old.Ino != st.New.Ino, fsx.SameLoose(cur, st.New)
			act = func() error { return fsx.Rename(j.slots(), slot, j.Root, path, fsx.Exchange, false) }
		case layer.Delete:
			done, clean = old != nil, cur == nil
			act = func() error { return fsx.Rename(j.slots(), slot, j.Root, path, fsx.NoReplace, true) }
		case layer.Rmdir:
			done, clean = cur == nil, true
			act = func() error {
				if err := fsx.MkdirAll(j.Root, path); err != nil {
					return err
				}
				return fsx.Chmod(j.Root, path, st.Expect.Mode)
			}
		}
		switch {
		case !done:
		case !clean:
			changed = append(changed, fsx.Show(path))
		case !dry:
			if err := act(); err != nil {
				return changed, err
			}
		}
	}
	if !dry {
		made := slices.Clone(j.Made)
		slices.Sort(made)
		slices.Reverse(made)
		for _, p := range made {
			fsx.Rmdir(j.Root, string(p)) // 非空说明主人放了东西，留着
		}
	}
	return changed, nil
}

// refresh 在还原之后更新各应用的清单。换出又换回会改变文件的 ctime，
// 不更新的话，这些没变过的文件以后会被误报为冲突。
func (j *Journal) refresh(s *store.Store) error {
	apps, err := s.AppsWithData()
	if err != nil {
		return err
	}
	for _, app := range apps {
		ls, err := layer.All(s, app)
		if err != nil {
			return err
		}
		for _, l := range ls {
			if l.Dir != j.Dir {
				continue
			}
			man, err := l.Manifest()
			if err != nil {
				return err
			}
			dirty := false
			for _, st := range j.Steps {
				rel, err := filepath.Rel(filepath.Join("/", l.Sub), filepath.Join("/", string(st.Path)))
				if err != nil {
					return err
				}
				was, ok := man[rel]
				if !ok || !fsx.Same(&was, st.Expect) {
					continue
				}
				cur, err := fsx.Stat(j.Root, string(st.Path))
				if err != nil && !errors.Is(err, fsx.ErrUnsafe) {
					return err
				}
				if fsx.SameLoose(cur, st.Expect) {
					man[rel], dirty = *cur, true
				}
			}
			if dirty {
				if err := l.SaveManifest(man); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// rollback 还原未完成的合并。主人又改过的文件不动，此时旧版本只存在于 slots 里，必须保留。
func (j *Journal) rollback(s *store.Store) ([]string, error) {
	changed, err := j.revert(false)
	if err == nil {
		err = j.refresh(s)
	}
	if err != nil {
		return changed, fmt.Errorf("还原未完成，下次运行时会继续：%w", err)
	}
	if len(changed) == 0 {
		return nil, s.Purge(j.txn)
	}
	j.Status = "interrupted"
	if err := j.save(); err != nil {
		return changed, err
	}
	return changed, os.Rename(j.txn, j.txn+"-interrupted")
}

// finish 在合并生效之后收尾：清理改动层和提交包。可以重复执行。
func finish(s *store.Store, r *Request) error {
	l, err := layer.Existing(s, r.App, r.Dir, r.Sub)
	if err != nil {
		return err
	}
	if l != nil { // 应用数据可能已经归档或丢弃了
		lower, err := l.Lower(s)
		if err != nil {
			return err
		}
		if err := l.Settle(lower, r.Outcome, r.Markers); err != nil {
			return err
		}
	}
	return s.Purge(r.path)
}

// Journals 列出所有合并记录，按时间排序。
func Journals(s *store.Store) ([]*Journal, error) {
	pools, err := s.Pools()
	if err != nil {
		return nil, err
	}
	var out []*Journal
	for _, pool := range pools {
		ds, err := os.ReadDir(filepath.Join(pool, "undo"))
		if err != nil {
			return nil, err
		}
		for _, d := range ds {
			j := &Journal{txn: filepath.Join(pool, "undo", d.Name())}
			if _, err := fsx.ReadJSON(filepath.Join(j.txn, "journal.json"), j); err != nil {
				return nil, err
			}
			out = append(out, j)
		}
	}
	slices.SortStableFunc(out, func(a, b *Journal) int { return a.Time.Compare(b.Time) })
	return out, nil
}

// Recover 在每条命令开始时调用，处理上次被中断的操作。调用者要持有全局锁。
func Recover(s *store.Store) (notes []string, err error) {
	js, err := Journals(s)
	if err != nil {
		return nil, err
	}
	done := map[string]*Journal{}
	for _, j := range js {
		switch j.Status {
		case "": // 日志写好之前就中断了，主人的目录还没动过
			err = s.Purge(j.txn)
		case "applying":
			txn := j.txn
			changed, e := j.rollback(s)
			if err = e; len(changed) > 0 {
				notes = append(notes, fmt.Sprintf("上次合并 %s 被中断，已还原；但这些文件后来又被改过，没有动：%s。旧版本在 %s-interrupted/slots",
					j.ID, strings.Join(changed, "、"), txn))
			} else if err == nil {
				notes = append(notes, fmt.Sprintf("上次合并 %s 被中断，已完全还原，可以重新合并", j.ID))
			}
		case "done":
			done[j.ID] = j
		}
		if err != nil {
			return notes, err
		}
	}
	pools, err := s.Pools()
	if err != nil {
		return notes, err
	}
	for _, pool := range pools {
		tmp, err := fsx.Glob(pool, "crs/.tmp-*")
		if err != nil {
			return notes, err
		}
		for _, p := range tmp { // 提交打包到一半，改动仍在应用的改动层里
			if err := s.Purge(p); err != nil {
				return notes, err
			}
		}
	}
	rs, err := List(s)
	if err != nil {
		return notes, err
	}
	for _, r := range rs {
		if j := done[r.ID]; r.Status == "pending" && j != nil { // 已全部生效，只差收尾
			r.Status, r.Outcome = "merged", j.Outcome
			if err := r.save(); err != nil {
				return notes, err
			}
		}
		if r.Status == "merged" {
			if err := finish(s, r); err != nil {
				return notes, err
			}
		}
	}
	return notes, nil
}

// Undo 撤销一次合并。合并之后又被改过的文件不会动；skipChanged 为假时，遇到这种文件就整个不撤销。
func Undo(s *store.Store, id string, skipChanged bool) (*Journal, []string, error) {
	js, err := Journals(s)
	if err != nil {
		return nil, nil, err
	}
	js = slices.DeleteFunc(js, func(j *Journal) bool { return !MatchID(j.ID, id) || j.Status != "done" })
	if len(js) != 1 {
		return nil, nil, fmt.Errorf("编号 %q 对应 %d 个可以撤销的合并", id, len(js))
	}
	j := js[0]
	changed, err := j.revert(true)
	if err != nil {
		return nil, nil, err
	}
	if len(changed) > 0 && !skipChanged {
		return nil, changed, fmt.Errorf("这些文件合并之后又被改过，撤销会丢掉新内容：\n  %s\n加 --skip-changed 可以跳过它们，只撤销其余的", strings.Join(changed, "\n  "))
	}
	if changed, err = j.revert(false); err != nil {
		return nil, changed, err
	}
	if err := j.refresh(s); err != nil {
		return nil, changed, err
	}
	j.Status = "undone"
	return j, changed, j.save()
}

// Expired 列出早于 t 的撤销备份目录。被中断而保留的不算。
func Expired(js []*Journal, t time.Time) (out []string) {
	for _, j := range js {
		if (j.Status == "done" || j.Status == "undone") && !j.Time.After(t) {
			out = append(out, j.txn)
		}
	}
	return
}
