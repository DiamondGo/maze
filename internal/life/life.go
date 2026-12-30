// Package life 管理应用数据的一生：使用中 → 闲置 → 归档 → 回收站 → 删除。
//
// 归档和回收站格式相同，都是可以直接浏览的目录树：
//
//	manifest.json  state/  unsubmitted/<目录>/{files/, deleted.txt, restore.json, ...}
//
// 全部操作都是同分区改名，不复制数据，所以别的分区上的改动层归档在它自己的分区：
// 一个条目在每个有关的分区上各有一个同名目录，manifest.json 和 state 在主目录的分区。
// 只有 gc 清理到期的回收站，才会真正删除应用数据。
package life

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"maze/internal/fsx"
	"maze/internal/layer"
	"maze/internal/merge"
	"maze/internal/spec"
	"maze/internal/store"
)

const (
	Attic    = "attic"
	Trash    = "trash"
	partial  = ".partial"
	planFile = ".partial.json"
)

// Entry 是归档或回收站里的一个条目。
type Entry struct {
	App     string        `json:"app"`
	Meta    store.AppMeta `json:"meta"`
	Reason  string        `json:"reason"`
	Packed  time.Time     `json:"packed"`
	Trashed time.Time     `json:"trashed,omitzero"`
	Files   int           `json:"files"`
	Size    int64         `json:"size"`
	Path    string        `json:"-"` // 主目录分区上的目录
	Where   string        `json:"-"`
	Others  []Part        `json:"-"` // 其他分区上的目录
}

// Part 是条目在某个分区上的部分。
type Part struct{ Pool, Dir string }

func (e *Entry) ID() string { return filepath.Base(e.Path) }

// parts 返回全部目录，主目录分区的排在最后：它带有 manifest.json，
// 最后处理它，中断之后条目仍然列得出来，可以重做。
func (e *Entry) parts(s *store.Store) []Part {
	return append(slices.Clone(e.Others), Part{s.Pool, e.Path})
}

// locate 找出条目在其他分区上的目录。
func (e *Entry) locate(s *store.Store) error {
	pools, err := s.Pools()
	if err != nil {
		return err
	}
	e.Others = nil
	for _, p := range pools[1:] {
		dir := filepath.Join(p, e.Where, e.App, e.ID())
		if _, err := os.Lstat(dir); err == nil {
			e.Others = append(e.Others, Part{p, dir})
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

type restoreInfo struct {
	Deleted  []fsx.Path `json:"deleted"`
	Replaced []fsx.Path `json:"replaced"`
}

// move 在 src 存在时改名，否则什么都不做，使整个过程可以中断后重来。
func move(src, dst string) error {
	if _, err := os.Lstat(src); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return os.Rename(src, dst)
}

// Size 返回目录里的文件数和占用空间。
func Size(dir string) (n int, bytes int64, err error) {
	m, err := fsx.Scan(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	for _, s := range m {
		if s.Kind != fsx.Dir {
			n++
			bytes += s.Size
		}
	}
	return n, bytes, err
}

// plan 在移动任何数据之前写好。中断之后按它接着做，不用猜当时要做什么。
type plan struct {
	Entry
	ID     string      `json:"id"`
	Whole  bool        `json:"whole"` // 整个应用；否则只移走下面的改动层
	Layers []planLayer `json:"layers"`
	Moved  bool        `json:"moved"` // 数据已全部移好，只差清理和改名
}

type planLayer struct {
	Pool string `json:"pool"`
	Key  string `json:"key"`
}

// Pack 把应用数据整体移到 attic 或 trash。
func Pack(s *store.Store, app, where, reason string) (*Entry, error) {
	meta, err := s.Meta(app)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, fmt.Errorf("没有 %s 的数据", app)
	}
	ls, err := layer.All(s, app)
	if err != nil {
		return nil, err
	}
	return start(s, where, &plan{Entry: Entry{App: app, Meta: *meta, Reason: reason}, Whole: true}, ls)
}

func start(s *store.Store, where string, p *plan, ls []*layer.Layer) (*Entry, error) {
	p.ID, p.Packed = s.Stamp(), s.Now()
	for _, l := range ls {
		p.Layers = append(p.Layers, planLayer{l.Pool, filepath.Base(l.Base)})
	}
	dir := filepath.Join(s.Pool, where, p.App)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := fsx.WriteJSON(filepath.Join(dir, planFile), p); err != nil {
		return nil, err
	}
	return resume(s, where, p)
}

// resume 执行计划。每一步都可以重复执行，所以中断后从头再来即可。
func resume(s *store.Store, where string, p *plan) (*Entry, error) {
	home := filepath.Join(s.Pool, where, p.App)
	pools := []string{} // 除主目录分区以外，涉及到的分区
	for _, l := range p.Layers {
		if l.Pool != s.Pool && !slices.Contains(pools, l.Pool) {
			pools = append(pools, l.Pool)
		}
	}
	all := append(slices.Clone(pools), s.Pool)
	if !p.Moved {
		if err := os.MkdirAll(filepath.Join(home, partial, "unsubmitted"), 0o700); err != nil {
			return nil, err
		}
		if p.Whole {
			s.Checkpoint("pack-state")
			if err := move(filepath.Join(s.AppDir(p.App), "state"), filepath.Join(home, partial, "state")); err != nil {
				return nil, err
			}
		}
		for _, l := range p.Layers {
			s.Checkpoint("pack-layer")
			if err := packLayer(s, layer.At(l.Pool, p.App, l.Key), filepath.Join(l.Pool, where, p.App, partial, "unsubmitted", l.Key)); err != nil {
				return nil, err
			}
		}
		p.Files, p.Size = 0, 0
		for _, pool := range all {
			n, size, err := Size(filepath.Join(pool, where, p.App, partial))
			if err != nil {
				return nil, err
			}
			p.Files, p.Size = p.Files+n, p.Size+size
		}
		if err := fsx.WriteJSON(filepath.Join(home, partial, "manifest.json"), p.Entry); err != nil {
			return nil, err
		}
		p.Moved = true
		if err := fsx.WriteJSON(filepath.Join(home, planFile), p); err != nil {
			return nil, err
		}
	}
	if p.Whole { // 此时只剩空目录、overlay 的 work、缓存和 meta.json
		for _, pool := range all {
			s.Checkpoint("pack-purge")
			if err := s.Purge(filepath.Join(pool, "apps", p.App)); err != nil {
				return nil, err
			}
		}
	}
	for _, pool := range all { // 主目录的分区最后改名，之后条目才算存在
		s.Checkpoint("pack-commit")
		dir := filepath.Join(pool, where, p.App)
		if err := move(filepath.Join(dir, partial), filepath.Join(dir, p.ID)); err != nil {
			return nil, err
		}
	}
	s.Checkpoint("pack-done")
	e := p.Entry
	e.Path, e.Where = filepath.Join(home, p.ID), where
	if err := e.locate(s); err != nil {
		return nil, err
	}
	return &e, os.Remove(filepath.Join(home, planFile))
}

func packLayer(s *store.Store, l *layer.Layer, dst string) error {
	files := filepath.Join(dst, "files")
	if empty, err := l.Empty(); err != nil {
		return err
	} else if !empty {
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return err
		}
		del, rep, err := l.Split()
		if err != nil {
			return err
		}
		var info restoreInfo
		var txt strings.Builder
		for _, p := range del {
			info.Deleted = append(info.Deleted, fsx.Path(p))
			txt.WriteString(fsx.Show(p) + "\n")
		}
		for _, p := range rep {
			info.Replaced = append(info.Replaced, fsx.Path(p))
		}
		// 先写好恢复信息再移动。反过来的话，写入失败就会丢掉"删除了哪些文件"
		if err := fsx.WriteJSON(filepath.Join(dst, "restore.json"), info); err != nil {
			return err
		}
		if err := fsx.WriteFile(filepath.Join(dst, "deleted.txt"), []byte(txt.String())); err != nil {
			return err
		}
		s.Checkpoint("pack-upper")
		if err := os.Rename(l.Upper(), files); err != nil {
			return err
		}
	}
	s.Checkpoint("pack-markers")
	// 删除标记是特殊设备文件，备份工具处理不了，所以改记在 restore.json 里
	var info restoreInfo
	if ok, err := fsx.ReadJSON(filepath.Join(dst, "restore.json"), &info); err != nil || !ok {
		return err // 没有改动的层不用归档
	}
	for _, p := range info.Deleted {
		if st, err := fsx.Stat(files, string(p)); err != nil {
			return err
		} else if st != nil && st.Kind == fsx.Whiteout {
			if err := fsx.Unlink(files, string(p)); err != nil {
				return err
			}
		}
	}
	return errors.Join(move(filepath.Join(l.Base, "manifest"), filepath.Join(dst, "manifest")),
		move(filepath.Join(l.Base, "layer.json"), filepath.Join(dst, "layer.json")))
}

// Unpack 把条目恢复为闲置状态的应用数据。
func Unpack(s *store.Store, e *Entry) error {
	if m, err := s.Meta(e.App); err != nil {
		return err
	} else if m != nil {
		return fmt.Errorf("%s 现在已有数据，先归档或丢弃它再恢复。也可以直接到 %s 里取文件", e.App, e.Path)
	}
	dst := s.AppDir(e.App)
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	if err := move(filepath.Join(e.Path, "state"), filepath.Join(dst, "state")); err != nil {
		return err
	}
	for _, part := range e.parts(s) {
		if err := unpackLayers(part, e.App); err != nil {
			return err
		}
	}
	m := e.Meta
	m.Phase, m.IdleSince = "Idle", s.Now()
	if err := s.SaveMeta(e.App, &m); err != nil {
		return err
	}
	return Delete(s, e)
}

// Delete 真正删除一个条目。
func Delete(s *store.Store, e *Entry) error {
	for _, p := range e.parts(s) {
		if err := s.Purge(p.Dir); err != nil {
			return err
		}
	}
	return nil
}

func unpackLayers(part Part, app string) error {
	infos, err := fsx.Glob(part.Dir, "unsubmitted/*/restore.json")
	if err != nil {
		return err
	}
	for _, p := range infos {
		from := filepath.Dir(p)
		to := layer.At(part.Pool, app, filepath.Base(from)).Base
		var info restoreInfo
		if _, err := fsx.ReadJSON(p, &info); err != nil {
			return err
		}
		if err := os.MkdirAll(to, 0o700); err != nil {
			return err
		}
		upper := filepath.Join(to, "upper")
		if err := move(filepath.Join(from, "files"), upper); err != nil {
			return err
		}
		for _, d := range info.Deleted {
			if st, err := fsx.Stat(upper, string(d)); err != nil {
				return err
			} else if st == nil {
				if err := fsx.MakeWhiteout(upper, string(d)); err != nil {
					return err
				}
			}
		}
		for _, d := range info.Replaced { // 经过备份工具复制后，这个扩展属性可能丢失
			if err := fsx.SetOpaque(upper, string(d)); err != nil {
				return err
			}
		}
		for _, f := range []string{"manifest", "layer.json"} {
			if err := move(filepath.Join(from, f), filepath.Join(to, f)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Recover 接着做完上次被打断的归档、丢弃。
func Recover(s *store.Store) (notes []string, err error) {
	for _, where := range []string{Attic, Trash} {
		m, err := fsx.Glob(filepath.Join(s.Pool, where), "*/"+planFile)
		if err != nil {
			return notes, err
		}
		for _, f := range m {
			p := &plan{}
			if _, err := fsx.ReadJSON(f, p); err != nil {
				return notes, err
			}
			if _, err := resume(s, where, p); err != nil {
				return notes, fmt.Errorf("%s 的归档没有完成，数据在 %s：%w", p.App, filepath.Dir(f), err)
			}
			notes = append(notes, fmt.Sprintf("上次归档 %s 被中断，已完成", p.App))
		}
	}
	es, err := Entries(s, Attic)
	if err != nil {
		return notes, err
	}
	for _, e := range es {
		if !e.Trashed.IsZero() { // 移到回收站时做到一半
			if err := ToTrash(s, e); err != nil {
				return notes, err
			}
		}
	}
	return notes, nil
}

// Unsubmitted 是一个改动层里还没提交的改动。Err 非空表示主人目录已不可用，无法比较。
type Unsubmitted struct {
	Layer   *layer.Layer
	Changes []*layer.Change
	Err     error
}

func Pending(s *store.Store, app string) ([]Unsubmitted, error) {
	ls, err := layer.All(s, app)
	if err != nil {
		return nil, err
	}
	var out []Unsubmitted
	for _, l := range ls {
		if empty, err := l.Empty(); err != nil {
			return nil, err
		} else if empty {
			continue
		}
		u := Unsubmitted{Layer: l}
		lower, err := l.Lower(s)
		if err == nil {
			u.Changes, err = l.Changes(lower)
		}
		if u.Err = err; err != nil || len(u.Changes) > 0 {
			out = append(out, u)
		}
	}
	return out, nil
}

// Remove 卸载应用。where 为空表示保留数据（闲置），否则移到 attic 或 trash。
func Remove(s *store.Store, app, where string) (*Entry, error) {
	meta, err := s.Meta(app)
	if err != nil {
		return nil, err
	}
	if _, err := s.App(app); err != nil && (meta == nil || !errors.Is(err, os.ErrNotExist)) {
		return nil, err
	}
	if meta != nil {
		p, err := s.Policy(meta.Retention)
		if err != nil {
			return nil, err
		}
		if meta.Phase != "Idle" {
			meta.Phase, meta.IdleSince = "Idle", s.Now()
			if err := s.SaveMeta(app, meta); err != nil {
				return nil, err
			}
		}
		if p.CacheOnRemove == "delete" {
			if err := s.Purge(filepath.Join(s.AppDir(app), "cache")); err != nil {
				return nil, err
			}
		}
	}
	if err := s.RemoveApp(app); err != nil || where == "" || meta == nil {
		return nil, err
	}
	return Pack(s, app, where, "卸载时选择")
}

func Entries(s *store.Store, where string) ([]*Entry, error) {
	m, err := fsx.Glob(filepath.Join(s.Pool, where), "*/[0-9]*/manifest.json")
	if err != nil {
		return nil, err
	}
	var out []*Entry
	for _, p := range m {
		e := &Entry{Path: filepath.Dir(p), Where: where}
		if _, err := fsx.ReadJSON(p, e); err != nil {
			return nil, err
		}
		if err := e.locate(s); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// Find 按编号、编号后四位或应用名查找，必须唯一。
func Find(s *store.Store, where, arg string) (*Entry, error) {
	all, err := Entries(s, where)
	if err != nil {
		return nil, err
	}
	var hit []*Entry
	for _, e := range all {
		if e.App == arg || merge.MatchID(e.ID(), arg) {
			hit = append(hit, e)
		}
	}
	if len(hit) != 1 {
		return nil, fmt.Errorf("%q 对应 %d 个条目，请用完整编号", arg, len(hit))
	}
	return hit[0], nil
}

// ToTrash 把归档移到回收站。
func ToTrash(s *store.Store, e *Entry) error {
	if e.Trashed.IsZero() {
		e.Trashed = s.Now()
		if err := fsx.WriteJSON(filepath.Join(e.Path, "manifest.json"), e); err != nil {
			return err
		}
	}
	for _, p := range e.parts(s) {
		s.Checkpoint("trash")
		dst := filepath.Join(p.Pool, Trash, e.App, e.ID())
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		if err := move(p.Dir, dst); err != nil {
			return err
		}
	}
	return nil
}

// Action 是按策略到期要做的一件事。
type Action struct {
	Verb, What, Why string
	Do              func() error
}

// Due 列出所有到期的事，由调用者决定执行与否。
func Due(s *store.Store) ([]Action, error) {
	var out []Action
	now := s.Now()
	due := func(since time.Time, limit string) bool {
		d, ok, err := spec.Duration(limit)
		return err == nil && ok && now.Sub(since) >= d
	}
	apps, err := s.AppsWithData()
	if err != nil {
		return nil, err
	}
	for _, app := range apps {
		m, err := s.Meta(app)
		if err != nil {
			return nil, err
		}
		p, err := s.Policy(m.Retention)
		if err != nil {
			return nil, err
		}
		if m.Phase == "Idle" && due(m.IdleSince, p.IdleArchiveAfter) {
			out = append(out, Action{"归档", app, fmt.Sprintf("已闲置 %d 天", int(now.Sub(m.IdleSince).Hours()/24)), func() error {
				un, err := s.LockApp(app)
				if err != nil {
					return err
				}
				defer un()
				_, err = Pack(s, app, Attic, "闲置到期")
				return err
			}})
		}
	}
	es, err := Entries(s, Trash)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		p, err := s.Policy(e.Meta.Retention)
		if err != nil {
			return nil, err
		}
		since := e.Packed
		if !e.Trashed.IsZero() {
			since = e.Trashed
		}
		if due(since, p.TrashDeleteAfter) {
			out = append(out, Action{"删除", "回收站 " + e.App + "/" + e.ID(), fmt.Sprintf("%d 个文件，%d KB", e.Files, e.Size>>10),
				func() error { return Delete(s, e) }})
		}
	}
	p, err := s.Policy(spec.Policy{})
	if err != nil {
		return nil, err
	}
	if d, ok, _ := spec.Duration(p.UndoKeep); ok {
		js, err := merge.Journals(s)
		if err != nil {
			return nil, err
		}
		for _, txn := range merge.Expired(js, now.Add(-d)) {
			out = append(out, Action{"删除", "撤销备份 " + filepath.Base(txn), "已到期", func() error { return s.Purge(txn) }})
		}
	}
	return out, nil
}

// Hit 是一条搜索结果。
type Hit struct{ Where, App, Path, By string }

// Search 在归档和回收站里按文件名和内容搜索，skipped 是因为太大而没有搜内容的文件数。
func Search(s *store.Store, word string) (hits []Hit, skipped int, err error) {
	for _, where := range []string{Attic, Trash} {
		es, err := Entries(s, where)
		if err != nil {
			return nil, 0, err
		}
		for _, e := range es {
			for _, p := range e.parts(s) {
				h, n, err := searchIn(p.Dir, word)
				if err != nil {
					return nil, 0, err
				}
				for _, x := range h {
					x.Where, x.App = where, e.App
					hits = append(hits, x)
				}
				skipped += n
			}
		}
	}
	return hits, skipped, nil
}

func searchIn(dir, word string) (hits []Hit, skipped int, err error) {
	const limit = 20 << 20
	m, err := fsx.Scan(dir)
	if err != nil {
		return nil, 0, err
	}
	for rel, st := range m {
		user := strings.HasPrefix(rel, "state/") || (strings.HasPrefix(rel, "unsubmitted/") && strings.Contains(rel, "/files/"))
		if !user || st.Kind == fsx.Dir {
			continue
		}
		h := Hit{Path: filepath.Join(dir, rel), By: "文件名"}
		if strings.Contains(strings.ToLower(filepath.Base(rel)), strings.ToLower(word)) {
			hits = append(hits, h)
		} else if st.Kind == fsx.File && st.Size > limit {
			skipped++
		} else if st.Kind == fsx.File {
			f, err := fsx.Open(dir, rel)
			if err != nil {
				return nil, 0, err
			}
			b, err := io.ReadAll(f)
			f.Close()
			if err != nil {
				return nil, 0, err
			}
			if h.By = "内容"; bytes.Contains(b, []byte(word)) {
				hits = append(hits, h)
			}
		}
	}
	return hits, skipped, nil
}

// Strays 列出应用这次运行写到配置目录以外的文件。用户可能以为它们存进了真正的 Documents。
func Strays(s *store.Store, app string, since time.Time) ([]string, error) {
	a, err := s.App(app)
	if err != nil {
		return nil, err
	}
	points := map[string]bool{}
	for _, m := range a.Mounts {
		at, err := s.MountAt(m)
		if err != nil {
			return nil, err
		}
		points[at] = true
	}
	m, err := fsx.Scan(filepath.Join(s.AppDir(app), "state"))
	var out []string
	for rel, st := range m {
		if !strings.HasPrefix(rel, ".") && st.Kind != fsx.Dir && !points[rel] && st.Ctime >= since.UnixNano() {
			out = append(out, rel)
		}
	}
	return out, err
}

// Discard 把改动层移到回收站，应用自己的数据不动。没有改动时返回 nil。
func Discard(s *store.Store, app string, ls []*layer.Layer) (*Entry, error) {
	meta, err := s.Meta(app)
	if err != nil || meta == nil {
		return nil, err
	}
	var changed []*layer.Layer
	for _, l := range ls {
		if empty, err := l.Empty(); err != nil {
			return nil, err
		} else if !empty {
			changed = append(changed, l)
		}
	}
	if len(changed) == 0 {
		return nil, nil
	}
	return start(s, Trash, &plan{Entry: Entry{App: app, Meta: *meta, Reason: "放弃的改动"}}, changed)
}
