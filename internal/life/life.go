// Package life 管理应用数据的一生：使用中 → 闲置 → 归档 → 回收站 → 删除。
//
// 归档和回收站格式相同，都是可以直接浏览的目录树：
//
//	manifest.json  state/  unsubmitted/<目录>/{files/, deleted.txt, restore.json, ...}
//
// 全部操作都是同分区改名，不复制数据。只有 gc 清理到期的回收站，才会真正删除应用数据。
package life

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"maze/internal/fsx"
	"maze/internal/layer"
	"maze/internal/merge"
	"maze/internal/spec"
	"maze/internal/store"
)

const (
	Attic   = "attic"
	Trash   = "trash"
	partial = ".partial"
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
	Path    string        `json:"-"`
	Where   string        `json:"-"`
}

func (e *Entry) ID() string { return filepath.Base(e.Path) }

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

// Pack 把应用数据整体移到 attic 或 trash。中途被打断后重新执行会接着做。
func Pack(s *store.Store, app, where, reason string) (*Entry, error) {
	meta, err := s.Meta(app)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, fmt.Errorf("没有 %s 的数据", app)
	}
	src, tmp := s.AppDir(app), filepath.Join(s.Pool, where, app, partial)
	if err := os.MkdirAll(filepath.Join(tmp, "unsubmitted"), 0o700); err != nil {
		return nil, err
	}
	if err := move(filepath.Join(src, "state"), filepath.Join(tmp, "state")); err != nil {
		return nil, err
	}
	layers, err := layer.All(src)
	if err != nil {
		return nil, err
	}
	for _, l := range layers {
		if err := packLayer(l, filepath.Join(tmp, "unsubmitted", filepath.Base(l.Base))); err != nil {
			return nil, err
		}
	}
	e := &Entry{App: app, Meta: *meta, Reason: reason, Packed: s.Now(), Where: where}
	if e.Files, e.Size, err = Size(tmp); err != nil {
		return nil, err
	}
	if err := fsx.WriteJSON(filepath.Join(tmp, "manifest.json"), e); err != nil {
		return nil, err
	}
	e.Path = filepath.Join(filepath.Dir(tmp), s.Stamp())
	if err := os.Rename(tmp, e.Path); err != nil {
		return nil, err
	}
	return e, s.Purge(src) // 此时只剩空目录、overlay 的 work、缓存和 meta.json
}

func packLayer(l *layer.Layer, dst string) error {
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
		if err := os.Rename(l.Upper(), files); err != nil {
			return err
		}
	}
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
	infos, err := filepath.Glob(filepath.Join(e.Path, "unsubmitted", "*", "restore.json"))
	if err != nil {
		return err
	}
	for _, p := range infos {
		from := filepath.Dir(p)
		to := filepath.Join(dst, "layers", filepath.Base(from))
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
	m := e.Meta
	m.Phase, m.IdleSince = "Idle", s.Now()
	if err := s.SaveMeta(e.App, &m); err != nil {
		return err
	}
	return s.Purge(e.Path)
}

// Recover 接着做完上次被打断的归档。
func Recover(s *store.Store) (notes []string, err error) {
	for _, where := range []string{Attic, Trash} {
		m, _ := filepath.Glob(filepath.Join(s.Pool, where, "*", partial))
		for _, p := range m {
			app := filepath.Base(filepath.Dir(p))
			if _, err := Pack(s, app, where, "上次中断后继续"); err != nil {
				return notes, fmt.Errorf("%s 的归档没有完成，数据在 %s：%w", app, p, err)
			}
			notes = append(notes, fmt.Sprintf("上次归档 %s 被中断，已完成", app))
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
	ls, err := layer.All(s.AppDir(app))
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
	m, err := filepath.Glob(filepath.Join(s.Pool, where, "*", "[0-9]*", "manifest.json"))
	if err != nil {
		return nil, err
	}
	var out []*Entry
	for _, p := range m {
		e := &Entry{Path: filepath.Dir(p), Where: where}
		if _, err := fsx.ReadJSON(p, e); err != nil {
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
	e.Trashed = s.Now()
	if err := fsx.WriteJSON(filepath.Join(e.Path, "manifest.json"), e); err != nil {
		return err
	}
	dst := filepath.Join(s.Pool, Trash, e.App, e.ID())
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	return os.Rename(e.Path, dst)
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
				func() error { return s.Purge(e.Path) }})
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
	const limit = 20 << 20
	for _, where := range []string{Attic, Trash} {
		es, err := Entries(s, where)
		if err != nil {
			return nil, 0, err
		}
		for _, e := range es {
			m, err := fsx.Scan(e.Path)
			if err != nil {
				return nil, 0, err
			}
			for rel, st := range m {
				user := strings.HasPrefix(rel, "state/") || (strings.HasPrefix(rel, "unsubmitted/") && strings.Contains(rel, "/files/"))
				if !user || st.Kind == fsx.Dir {
					continue
				}
				h := Hit{where, e.App, filepath.Join(e.Path, rel), "文件名"}
				if strings.Contains(strings.ToLower(filepath.Base(rel)), strings.ToLower(word)) {
					hits = append(hits, h)
				} else if st.Kind == fsx.File && st.Size > limit {
					skipped++
				} else if st.Kind == fsx.File {
					f, err := fsx.Open(e.Path, rel)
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
	dir := filepath.Join(s.Pool, Trash, app, s.Stamp())
	n := 0
	for _, l := range ls {
		if empty, err := l.Empty(); err != nil {
			return nil, err
		} else if empty {
			continue
		}
		n++
		if err := packLayer(l, filepath.Join(dir, "unsubmitted", filepath.Base(l.Base))); err != nil {
			return nil, err
		}
	}
	if n == 0 {
		return nil, nil
	}
	e := &Entry{App: app, Meta: *meta, Reason: "放弃的改动", Packed: s.Now(), Path: dir, Where: Trash}
	if e.Files, e.Size, err = Size(dir); err != nil {
		return nil, err
	}
	return e, fsx.WriteJSON(filepath.Join(dir, "manifest.json"), e)
}
