// Package merge 负责提交、合并和撤销。
//
// 合并的保证：
//   - 主人的任何版本都不会丢。覆盖用原子交换，换出来的旧文件就是撤销备份；
//     换出来的如果不是预期的版本（主人刚好在这一刻保存），立刻换回并报冲突。
//   - 要么全部合并，要么全部不合并。中途失败或进程被杀，按日志还原。
package merge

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
	"maze/internal/store"

	"golang.org/x/sys/unix"
)

const (
	massDelete = 20
	// MinFree 是提交后必须剩下的空间。
	MinFree = 1 << 30
)

// Request 是一次改动提交。它自带全部内容，不引用改动层，以后可以发到别的机器上合并。
type Request struct {
	ID      string          `json:"id"`
	App     string          `json:"app"`
	Source  string          `json:"source"`
	Dir     string          `json:"dir"`
	Sub     string          `json:"sub"`
	Created time.Time       `json:"created"`
	Status  string          `json:"status"` // pending / merged
	Items   []*Item         `json:"items"`
	Reasons []string        `json:"reasons"` // 需要人工确认的原因，空表示可以自动合并
	Markers layer.Markers   `json:"markers"`
	Outcome []layer.Settled `json:"outcome,omitempty"`
	path    string          // <分区>/.maze/crs/<ID>，和改动层在同一个分区
}

// Item 是其中一个改动。第 n 个的内容存放在 files/<n>。
type Item struct {
	layer.Change
	Path       fsx.Path `json:"path"` // 相对 HomeDir
	SHA256     string   `json:"sha256,omitempty"`
	BaseSHA256 string   `json:"baseSha256,omitempty"`
}

// Payload 返回第 n 个改动的内容文件。
func (r *Request) Payload(n int) string { return filepath.Join(r.path, "files", fmt.Sprint(n)) }

func (r *Request) save() error { return fsx.WriteJSON(filepath.Join(r.path, "cr.json"), r) }

func List(s *store.Store) ([]*Request, error) {
	pools, err := s.Pools()
	if err != nil {
		return nil, err
	}
	var out []*Request
	for _, pool := range pools {
		m, err := fsx.Glob(pool, "crs/[0-9]*/cr.json")
		if err != nil {
			return nil, err
		}
		for _, p := range m {
			r := &Request{path: filepath.Dir(p)}
			if _, err := fsx.ReadJSON(p, r); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b *Request) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// MatchID 允许只写编号最后四位。
func MatchID(id, arg string) bool {
	return id == arg || (len(arg) == 4 && strings.HasSuffix(id, "-"+arg))
}

func Get(s *store.Store, id string) (*Request, error) {
	all, err := List(s)
	if err != nil {
		return nil, err
	}
	all = slices.DeleteFunc(all, func(r *Request) bool { return !MatchID(r.ID, id) })
	if len(all) != 1 {
		return nil, fmt.Errorf("编号 %q 对应 %d 个提交", id, len(all))
	}
	return all[0], nil
}

// Pending 返回某个改动层尚未处理的提交，没有则为 nil。
func Pending(s *store.Store, app string, l *layer.Layer) (*Request, error) {
	all, err := List(s)
	for _, r := range all {
		if r.App == app && r.Dir == l.Dir && r.Sub == l.Sub {
			return r, err
		}
	}
	return nil, err
}

var (
	riskyNames = strings.Fields(`.bashrc .bash_profile .bash_login .bash_logout .bash_aliases .profile .zshrc .zshenv
		.zprofile .zlogin .inputrc .envrc .netrc .gitconfig .pam_environment .xprofile .xinitrc .xsessionrc authorized_keys`)
	riskyDirs = strings.Fields(`.git .ssh .gnupg autostart systemd .vscode fish environment.d`)
	riskyExts = strings.Fields(`.desktop .service .timer .socket .so .appimage`)
)

// risky 返回必须人工确认的理由。这些内容可能在隔离之外被执行。full 是相对用户目录的路径。
func risky(it *Item, payload, full string) (string, error) {
	parts := strings.Split(full, "/")
	name := parts[len(parts)-1]
	switch {
	case it.Target != "":
		return "符号链接", nil
	case slices.Contains(riskyNames, name) || slices.Contains(riskyExts, strings.ToLower(filepath.Ext(name))):
		return "会被系统自动执行或读取的文件", nil
	}
	for _, p := range parts {
		if slices.Contains(riskyDirs, p) {
			return "位于敏感目录 " + p, nil
		}
	}
	if !it.IsWrite() {
		return "", nil
	}
	if it.Mode()&0o111 != 0 {
		return "可执行文件", nil
	}
	f, err := os.Open(payload)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b := make([]byte, 4)
	n, err := io.ReadFull(f, b)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	if b = b[:n]; bytes.HasPrefix(b, []byte("#!")) || bytes.Equal(b, []byte("\x7fELF")) {
		return "脚本或程序", nil
	}
	return "", nil
}

// Submit 把改动打包成 Request，没有改动时返回 nil。调用者要保证应用没在运行。
func Submit(s *store.Store, app string, l *layer.Layer) (*Request, error) {
	hd, err := s.HomeDir(l.Dir)
	if err != nil {
		return nil, err
	}
	root, err := s.HomeDirPath(l.Dir)
	if err != nil {
		return nil, err
	}
	lower, err := l.Lower(s)
	if err != nil {
		return nil, err
	}
	if p, err := Pending(s, app, l); err != nil {
		return nil, err
	} else if p != nil {
		return nil, fmt.Errorf("已有一个等待处理的提交 %s，先用 maze review 处理它", p.ID)
	}
	changes, err := l.Changes(lower)
	if err != nil || len(changes) == 0 {
		return nil, err
	}
	meta, err := s.Meta(app)
	if err != nil {
		return nil, err
	}
	r := &Request{ID: s.Stamp(), App: app, Source: meta.Source, Dir: l.Dir, Sub: l.Sub, Created: s.Now(), Status: "pending"}
	var bad, rejected, manual []string
	var need int64
	deletes := 0
	filled := map[string]bool{} // 里面有文件改动的目录，跟随其中文件的规则
	for _, c := range changes {
		if c.IsWrite() || c.Op == layer.Delete {
			for d := filepath.Dir(string(c.Rel)); d != "."; d = filepath.Dir(d) {
				filled[d] = true
			}
		}
	}
	for _, c := range changes {
		it := &Item{Change: *c, Path: fsx.Path(filepath.Join(l.Sub, string(c.Rel)))}
		r.Items = append(r.Items, it)
		if c.Op == layer.TypeChange || c.Op == layer.Unsupported {
			bad = append(bad, "  "+c.String())
		}
		if c.IsWrite() {
			need += c.Upper.Size
		}
		if c.Op == layer.Delete {
			deletes++
		}
		if (c.Op == layer.Mkdir || c.Op == layer.Rmdir) && filled[string(c.Rel)] {
			continue
		}
		switch hd.Verdict(app, string(it.Path)) {
		case "reject":
			rejected = append(rejected, "  "+fsx.Show(string(it.Path)))
		case "review":
			manual = append(manual, string(it.Path))
		}
	}
	if bad != nil {
		return nil, fmt.Errorf("这些改动不能提交（目录和文件互换，或特殊文件）：\n%s", strings.Join(bad, "\n"))
	}
	if rejected != nil {
		return nil, fmt.Errorf("HomeDir/%s 不接受 %s 改这些路径：\n%s", l.Dir, app, strings.Join(rejected, "\n"))
	}
	pool, err := s.PoolFor(root)
	if err != nil {
		return nil, err
	}
	if ok, err := fsx.SupportsExchange(pool); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("%s 所在分区不支持原子交换，原型还不能往这里合并", root)
	}
	if err := checkSpace(l.Pool, need); err != nil {
		return nil, err
	}

	r.path = filepath.Join(l.Pool, "crs", r.ID)
	tmp := filepath.Join(l.Pool, "crs", ".tmp-"+r.ID)
	if err := os.MkdirAll(filepath.Join(tmp, "files"), 0o700); err != nil {
		return nil, err
	}
	if err := r.pack(s, l, root, tmp, manual); err != nil {
		return nil, errors.Join(err, s.Purge(tmp))
	}
	if deletes > massDelete {
		r.Reasons = append(r.Reasons, fmt.Sprintf("一次删除 %d 个文件", deletes))
	}
	if r.Markers, err = l.Markers(); err != nil {
		return nil, err
	}
	if err := fsx.WriteJSON(filepath.Join(tmp, "cr.json"), r); err != nil {
		return nil, err
	}
	return r, os.Rename(tmp, r.path)
}

func (r *Request) pack(s *store.Store, l *layer.Layer, root, tmp string, manual []string) error {
	for n, it := range r.Items {
		dst := filepath.Join(tmp, "files", fmt.Sprint(n))
		if it.IsWrite() {
			if it.Target != "" {
				if err := os.Symlink(string(it.Target), dst); err != nil {
					return err
				}
			} else {
				var err error
				if it.SHA256, err = fsx.Copy(l.Upper(), string(it.Rel), dst); err != nil {
					return err
				}
				if err := setAttrs(dst, it); err != nil {
					return err
				}
			}
		}
		// 主人没动过时记下原文件的哈希：之后即使只有 ctime 变了，也能认出内容没变
		if it.Base != nil && it.Base.Kind == fsx.File {
			if cur, err := fsx.Stat(root, string(it.Path)); err == nil && fsx.Same(cur, it.Base) {
				if it.BaseSHA256, err = fsx.Hash(root, string(it.Path)); err != nil {
					return err
				}
			}
		}
		full, err := filepath.Rel(s.Root, filepath.Join(root, string(it.Path)))
		if err != nil {
			return err
		}
		why, err := risky(it, dst, full)
		if err != nil {
			return err
		}
		if why == "" && slices.Contains(manual, string(it.Path)) {
			why = "规则要求确认"
		}
		if why != "" {
			r.Reasons = append(r.Reasons, fsx.Show(string(it.Path))+"："+why)
		}
	}
	return nil
}

// setAttrs 给 maze 自己刚建的文件设置权限和修改时间。
func setAttrs(p string, it *Item) error {
	t := time.Unix(0, it.Upper.Mtime)
	return errors.Join(os.Chmod(p, os.FileMode(it.Mode())), os.Chtimes(p, t, t))
}

func checkSpace(dir string, need int64) error {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return err
	}
	if free := int64(st.Bavail) * st.Bsize; free-need < MinFree {
		return fmt.Errorf("%s 空间不足：需要 %d MB，剩余 %d MB，之后至少要留 %d MB", dir, need>>20, free>>20, MinFree>>20)
	}
	return nil
}

// Reject 不合并。应用的改动仍留在它自己的改动层里。
func Reject(s *store.Store, r *Request) error { return s.Purge(r.path) }

// ---------- 判断冲突 ----------

// State 是一个改动对照主人当前内容的结果。
type State struct {
	Conflict string   // 非空表示冲突，内容是原因
	Same     bool     // 不用做：主人那边已经是这个样子，或者应当保留主人的
	Note     string   // 给用户看的说明
	Cur      *fsx.Sig // 主人那边的当前签名
}

func Evaluate(root string, it *Item) (State, error) {
	path := string(it.Path)
	cur, err := fsx.Stat(root, path)
	if errors.Is(err, fsx.ErrUnsafe) {
		return State{Conflict: "主人把上级目录换成了链接或文件"}, nil
	}
	if err != nil {
		return State{}, err
	}
	st := State{Cur: cur}
	switch it.Op {
	case layer.Mkdir:
		if st.Same = cur != nil && cur.Kind == fsx.Dir; cur != nil && !st.Same {
			st.Conflict = "主人在这里建了同名文件"
		}
		return st, nil
	case layer.Rmdir:
		if st.Same = cur == nil; cur != nil && cur.Kind != fsx.Dir {
			st.Conflict = "主人把目录换成了文件"
		}
		return st, nil
	}

	untouched := fsx.Same(cur, it.Base)
	if !untouched && cur != nil && cur.Kind == fsx.File && it.BaseSHA256 != "" && cur.Size == it.Base.Size && cur.Mode == it.Base.Mode {
		h, err := fsx.Hash(root, path)
		if err != nil {
			return st, err
		}
		untouched = h == it.BaseSHA256
	}
	if it.Op == layer.Delete {
		switch {
		case cur == nil:
			st.Same = true
		case it.Base == nil: // 通常是应用删了整个目录，而主人在里面放了新文件
			st.Same, st.Note = true, "它是主人新建的，会保留"
		case !untouched:
			st.Conflict = "应用删除了它，主人修改过它"
		}
		return st, nil
	}

	if cur != nil && cur.Kind == it.Upper.Kind {
		if cur.Kind == fsx.Link {
			t, err := fsx.Readlink(root, path)
			if st.Same = t == string(it.Target); err != nil || st.Same {
				return st, err
			}
		} else if cur.Size == it.Upper.Size && cur.Mode&0o777 == it.Mode() {
			h, err := fsx.Hash(root, path)
			if st.Same = h == it.SHA256; err != nil || st.Same {
				return st, err
			}
		}
	}
	switch {
	case it.Op == layer.Add && cur != nil:
		st.Conflict = "双方都新建了它"
	case it.Op == layer.Modify && cur == nil:
		st.Conflict = "应用修改了它，主人删除了它"
	case it.Op == layer.Modify && !untouched:
		st.Conflict = "双方都修改了它"
	}
	return st, nil
}

// ConflictError 列出冲突。返回它时主人的目录保持原样。
type ConflictError struct{ Items []string }

func (e *ConflictError) Error() string {
	return "有冲突，什么都没有合并：\n  " + strings.Join(e.Items, "\n  ")
}

func conflictLine(path, why string) string { return fsx.Show(path) + "：" + why }

// Conflicts 列出当前的冲突。
func Conflicts(s *store.Store, r *Request) ([]string, error) {
	root, err := s.HomeDirPath(r.Dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, it := range r.Items {
		st, err := Evaluate(root, it)
		if err != nil {
			return nil, err
		}
		if st.Conflict != "" {
			out = append(out, conflictLine(string(it.Path), st.Conflict))
		}
	}
	return out, nil
}
