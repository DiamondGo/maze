// Package layer 处理改动层：overlay 的 upper，加上一份清单。
//
// 清单记录应用启动时主人目录里每个文件的签名，用来代替快照：
// 提交时靠它判断主人在这期间有没有动过同一个文件。
package layer

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"maze/internal/fsx"
	"maze/internal/store"

	"golang.org/x/sys/unix"
)

// Big 是建议缩小挂载范围的文件数。
const Big = 100_000

type Manifest map[string]fsx.Sig

type Layer struct {
	Pool string `json:"-"` // 所在分区的 .maze
	Base string `json:"-"` // <Pool>/apps/<app>/layers/<key>
	Dir  string `json:"dir"`
	Sub  string `json:"sub"`
}

func (l *Layer) Upper() string { return filepath.Join(l.Base, "upper") }
func (l *Layer) Work() string  { return filepath.Join(l.Base, "work") }

func key(dir, sub string) string {
	if sub == "" {
		return dir
	}
	return dir + "@" + strings.NewReplacer("%", "%25", "/", "%2F").Replace(sub)
}

// At 返回某个分区上的改动层，不检查它是否存在。
func At(pool, app, name string) *Layer {
	return &Layer{Pool: pool, Base: filepath.Join(pool, "apps", app, "layers", name)}
}

// All 列出一个应用在所有分区上的改动层。
func All(s *store.Store, app string) ([]*Layer, error) {
	pools, err := s.Pools()
	if err != nil {
		return nil, err
	}
	var out []*Layer
	for _, pool := range pools {
		m, err := fsx.Glob(filepath.Join(pool, "apps", app, "layers"), "*/layer.json")
		if err != nil {
			return nil, err
		}
		for _, p := range m {
			l := At(pool, app, filepath.Base(filepath.Dir(p)))
			if _, err := fsx.ReadJSON(p, l); err != nil {
				return nil, err
			}
			out = append(out, l)
		}
	}
	return out, nil
}

// Existing 返回已有的改动层，没有则为 nil。
func Existing(s *store.Store, app, dir, sub string) (*Layer, error) {
	ls, err := All(s, app)
	for _, l := range ls {
		if l.Dir == dir && l.Sub == sub {
			return l, err
		}
	}
	return nil, err
}

// Place 决定改动层放在哪里，在运行应用之前调用：和主人的目录同一个分区。
//
// 已有的层如果在别的分区（例如 HomeDir 换了位置），有改动就留在原处，没有改动才换过来。
func Place(s *store.Store, app, dir, sub, lower string) (*Layer, error) {
	pool, err := s.LayerPool(lower)
	if err != nil {
		return nil, err
	}
	l := At(pool, app, key(dir, sub))
	l.Dir, l.Sub = dir, sub
	old, err := Existing(s, app, dir, sub)
	if err != nil {
		return nil, err
	}
	if old == nil || old.Base == l.Base {
		return l, nil
	}
	if empty, err := old.Empty(); err != nil || !empty {
		return old, err
	}
	return l, s.Purge(old.Base)
}

// Lower 返回主人目录的真实路径。
func (l *Layer) Lower(s *store.Store) (string, error) {
	return Source(s, l.Dir, l.Sub, true)
}

// Source 解析 HomeDir 里的 sub，保证结果没有离开 HomeDir。
func Source(s *store.Store, dir, sub string, wantDir bool) (string, error) {
	root, err := s.HomeDirPath(dir)
	if err != nil {
		return "", err
	}
	p, err := filepath.EvalSymlinks(filepath.Join(root, sub))
	if err != nil {
		return "", fmt.Errorf("HomeDir/%s 里没有 %s", dir, fsx.Show(sub))
	}
	if !store.Inside(p, root) {
		return "", fmt.Errorf("HomeDir/%s 的 %s 指向了目录之外", dir, fsx.Show(sub))
	}
	if st, err := os.Stat(p); err != nil || (wantDir && !st.IsDir()) {
		return "", fmt.Errorf("HomeDir/%s 的 %s 不是目录", dir, fsx.Show(sub))
	}
	return p, nil
}

// ---------- 清单 ----------
// 每行一条：类型 inode 大小 mtime ctime 权限 "路径"。路径用 Go 的引号语法，能表示任意字节。

func (l *Layer) manifestPath() string { return filepath.Join(l.Base, "manifest") }

func (l *Layer) SaveManifest(m Manifest) error {
	var b bytes.Buffer
	for _, p := range sorted(m) {
		s := m[p]
		fmt.Fprintf(&b, "%c %d %d %d %d %o %s\n", s.Kind, s.Ino, s.Size, s.Mtime, s.Ctime, s.Mode, strconv.Quote(p))
	}
	return fsx.WriteFile(l.manifestPath(), b.Bytes())
}

func (l *Layer) Manifest() (Manifest, error) {
	m := Manifest{}
	b, err := os.ReadFile(l.manifestPath())
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 1<<20)
	for n := 1; sc.Scan(); n++ {
		f := strings.SplitN(sc.Text(), " ", 7)
		bad := fmt.Errorf("%s 第 %d 行已损坏", l.manifestPath(), n)
		if len(f) != 7 || len(f[0]) != 1 {
			return nil, bad
		}
		s := fsx.Sig{Kind: fsx.Kind(f[0][0])}
		var e [6]error
		var mode uint64
		var p string
		s.Ino, e[0] = strconv.ParseUint(f[1], 10, 64)
		s.Size, e[1] = strconv.ParseInt(f[2], 10, 64)
		s.Mtime, e[2] = strconv.ParseInt(f[3], 10, 64)
		s.Ctime, e[3] = strconv.ParseInt(f[4], 10, 64)
		mode, e[4] = strconv.ParseUint(f[5], 8, 32)
		p, e[5] = strconv.Unquote(f[6])
		if errors.Join(e[:]...) != nil {
			return nil, bad
		}
		s.Mode = uint32(mode)
		m[p] = s
	}
	return m, sc.Err()
}

func sorted[V any](m map[string]V) []string {
	k := make([]string, 0, len(m))
	for p := range m {
		k = append(k, p)
	}
	slices.Sort(k)
	return k
}

// under 判断 path 是否在 dirs 中某个目录之下。
func under(path string, dirs map[string]bool) bool {
	for i := strings.LastIndexByte(path, '/'); i > 0 && len(dirs) > 0; i = strings.LastIndexByte(path, '/') {
		if path = path[:i]; dirs[path] {
			return true
		}
	}
	return false
}

// Prepare 在挂载之前调用：重建清单，返回文件数。
//
// 应用已改过的路径保留旧记录，其余更新到主人的最新状态。必须先扫描再挂载：
// 扫描之后主人又改了文件，只会误报冲突，不会漏报。
func (l *Layer) Prepare(lower string) (int, error) {
	for _, d := range []string{l.Upper(), l.Work()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return 0, err
		}
	}
	if err := fsx.WriteJSON(filepath.Join(l.Base, "layer.json"), l); err != nil {
		return 0, err
	}
	old, err := l.Manifest()
	if err != nil {
		return 0, err
	}
	up, err := l.entries()
	if err != nil {
		return 0, err
	}
	scan, err := fsx.Scan(lower)
	if err != nil {
		return 0, err
	}
	now := Manifest(scan)
	hidden := map[string]bool{} // 应用看不到主人在这些目录下的新内容
	for rel, k := range up {
		was, had := old[rel]
		wasDir := had && was.Kind == fsx.Dir
		if k == fsx.Whiteout || k == opaque || (k != fsx.Dir && wasDir) {
			hidden[rel] = true
		}
		if (k == fsx.Dir || k == opaque) && (wasDir || !had) {
			continue
		}
		if had {
			now[rel] = was
		} else {
			delete(now, rel)
		}
	}
	if len(hidden) > 0 {
		for p := range now {
			if under(p, hidden) {
				delete(now, p)
			}
		}
		for p, s := range old {
			if under(p, hidden) {
				now[p] = s
			}
		}
	}
	return len(now), l.SaveManifest(now)
}

// ---------- 读取改动 ----------

const opaque fsx.Kind = 'D' // 整个替换掉下层的目录

func (l *Layer) entries() (map[string]fsx.Kind, error) {
	out := map[string]fsx.Kind{}
	m, err := fsx.Scan(l.Upper())
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	for p, s := range m {
		if out[p] = s.Kind; s.Kind == fsx.Dir && fsx.IsOpaque(l.Upper(), p) {
			out[p] = opaque
		}
	}
	return out, err
}

func (l *Layer) Empty() (bool, error) {
	e, err := l.entries()
	return len(e) == 0, err
}

// Split 返回删除标记和整体替换的目录，归档时要单独记录。
func (l *Layer) Split() (deleted, replaced []string, err error) {
	e, err := l.entries()
	for _, p := range sorted(e) {
		switch e[p] {
		case fsx.Whiteout:
			deleted = append(deleted, p)
		case opaque:
			replaced = append(replaced, p)
		}
	}
	return deleted, replaced, err
}

type Op string

const (
	TypeChange  Op = "typechange" // 目录和文件互换
	Unsupported Op = "unsupported"
	Mkdir       Op = "mkdir"
	Add         Op = "add"
	Modify      Op = "modify"
	Delete      Op = "delete"
	Rmdir       Op = "rmdir"
)

var order = map[Op]int{TypeChange: 0, Unsupported: 0, Mkdir: 1, Add: 2, Modify: 3, Delete: 4, Rmdir: 5}

// Change 是应用对一个路径的改动。
type Change struct {
	Op     Op       `json:"op"`
	Rel    fsx.Path `json:"rel"`            // 相对改动层
	Base   *fsx.Sig `json:"base,omitempty"` // 应用启动时主人那边的样子
	Upper  *fsx.Sig `json:"upper,omitempty"`
	Target fsx.Path `json:"target,omitempty"` // 符号链接的目标
}

// Mode 是合并后文件应有的权限，去掉 setuid 等特殊位。
func (c *Change) Mode() uint32 { return c.Upper.Mode & 0o777 }

func (c *Change) IsWrite() bool { return c.Op == Add || c.Op == Modify }

var labels = map[Op]string{Add: "新增", Modify: "修改", Delete: "删除", Mkdir: "新目录", Rmdir: "删目录",
	TypeChange: "类型改变", Unsupported: "不支持"}

func (c *Change) String() string {
	s := labels[c.Op] + "  " + fsx.Show(string(c.Rel))
	if c.Target != "" {
		return s + " -> " + fsx.Show(string(c.Target))
	}
	if c.IsWrite() {
		s += fmt.Sprintf("  (%d 字节", c.Upper.Size)
		if c.Mode()&0o111 != 0 {
			s += "，可执行"
		}
		s += ")"
	}
	return s
}

// lowStat 返回主人那边的签名。中途变成了链接，就等于这个路径已经不在了。
func lowStat(lower, rel string) (*fsx.Sig, error) {
	s, err := fsx.Stat(lower, rel)
	if errors.Is(err, fsx.ErrUnsafe) {
		return nil, nil
	}
	return s, err
}

// Changes 返回应用的全部改动，顺序就是合并时的执行顺序。
func (l *Layer) Changes(lower string) ([]*Change, error) {
	man, err := l.Manifest()
	if err != nil {
		return nil, err
	}
	up, err := l.entries()
	if err != nil {
		return nil, err
	}
	keys, items, blocked := sorted(man), map[string]*Change{}, map[string]bool{}

	base := func(p string) *fsx.Sig {
		if s, ok := man[p]; ok {
			return &s
		}
		return nil
	}
	gone := func(p string) error {
		if k, ok := up[p]; ok && k != fsx.Whiteout {
			return nil // 应用放了新的内容，另行处理
		}
		cur, err := lowStat(lower, p)
		if err != nil || cur == nil { // 双方都删了
			return err
		}
		op := Delete
		if cur.Kind == fsx.Dir {
			op = Rmdir
		}
		items[p] = &Change{Op: op, Rel: fsx.Path(p), Base: base(p)}
		return nil
	}
	// goneBelow 处理 rel 之下的所有路径：清单里的，加上主人后来新增的
	goneBelow := func(rel string) error {
		all := map[string]bool{}
		i, _ := slices.BinarySearch(keys, rel+"/")
		for ; i < len(keys) && strings.HasPrefix(keys[i], rel+"/"); i++ {
			all[keys[i]] = true
		}
		cur, err := lowStat(lower, rel)
		if err != nil {
			return err
		}
		if cur != nil && cur.Kind == fsx.Dir {
			m, err := fsx.Scan(filepath.Join(lower, rel))
			if err != nil {
				return err
			}
			for p := range m {
				all[rel+"/"+p] = true
			}
		}
		for p := range all {
			if err := gone(p); err != nil {
				return err
			}
		}
		return nil
	}

	for _, rel := range sorted(up) {
		if under(rel, blocked) {
			continue
		}
		b, p := base(rel), fsx.Path(rel)
		switch k := up[rel]; k {
		case fsx.Whiteout:
			if err := errors.Join(gone(rel), goneBelow(rel)); err != nil {
				return nil, err
			}
		case fsx.Dir, opaque:
			if b != nil && b.Kind != fsx.Dir {
				items[rel], blocked[rel] = &Change{Op: TypeChange, Rel: p, Base: b}, true
				continue
			}
			if b == nil {
				cur, err := lowStat(lower, rel)
				if err != nil {
					return nil, err
				}
				if cur == nil || cur.Kind != fsx.Dir {
					items[rel] = &Change{Op: Mkdir, Rel: p}
				}
			}
			if k == opaque {
				if err := goneBelow(rel); err != nil {
					return nil, err
				}
			}
		case fsx.File, fsx.Link:
			if b != nil && b.Kind == fsx.Dir {
				items[rel] = &Change{Op: TypeChange, Rel: p, Base: b}
				continue
			}
			c, err := l.write(rel, b)
			if err != nil {
				return nil, err
			}
			if same, err := l.identical(c, lower); err != nil {
				return nil, err
			} else if !same {
				items[rel] = c
			}
		default:
			items[rel] = &Change{Op: Unsupported, Rel: p, Base: b}
		}
	}
	out := make([]*Change, 0, len(items))
	for _, p := range sorted(items) {
		out = append(out, items[p])
	}
	slices.SortStableFunc(out, func(a, b *Change) int { return order[a.Op] - order[b.Op] })
	if i := slices.IndexFunc(out, func(c *Change) bool { return c.Op == Rmdir }); i >= 0 {
		slices.Reverse(out[i:]) // 删目录要从最深的开始
	}
	return out, nil
}

func (l *Layer) identical(c *Change, lower string) (bool, error) {
	rel := string(c.Rel)
	cur, err := lowStat(lower, rel)
	if err != nil || cur == nil || cur.Kind != c.Upper.Kind || cur.Size != c.Upper.Size {
		return false, err
	}
	if cur.Kind == fsx.Link {
		t, err := fsx.Readlink(lower, rel)
		return t == string(c.Target), err
	}
	if cur.Mode&0o777 != c.Mode() {
		return false, nil
	}
	a, err := fsx.Hash(lower, rel)
	if err != nil {
		return false, err
	}
	b, err := fsx.Hash(l.Upper(), rel)
	return a == b, err
}

// ---------- 合并之后收尾 ----------

// Markers 是提交那一刻的删除标记和整体替换的目录，收尾时只清理这些。
type Markers struct {
	Deleted  []fsx.Path `json:"deleted,omitempty"`
	Replaced []Replaced `json:"replaced,omitempty"`
}

// Replaced 不用 map 表示：encoding/json 对字符串类型的键不调用 MarshalText，会改坏非 UTF-8 的路径。
type Replaced struct {
	Path fsx.Path `json:"path"`
	Ino  uint64   `json:"ino"`
}

func (l *Layer) Markers() (Markers, error) {
	var m Markers
	del, rep, err := l.Split()
	for _, p := range del {
		m.Deleted = append(m.Deleted, fsx.Path(p))
	}
	for _, p := range rep {
		if s, e := fsx.Stat(l.Upper(), p); e == nil && s != nil {
			m.Replaced = append(m.Replaced, Replaced{fsx.Path(p), s.Ino})
		}
	}
	return m, err
}

// Settled 是一个已处理完的改动。Merged 表示主人那边现在就是应用的版本。
type Settled struct {
	Rel    fsx.Path `json:"rel"`
	Upper  *fsx.Sig `json:"upper,omitempty"`
	Merged bool     `json:"merged"`
}

// Settle 把已处理的改动从 upper 移走。提交之后应用又做的改动必须保留。
func (l *Layer) Settle(lower string, items []Settled, mk Markers) error {
	up := l.Upper()
	for _, p := range mk.Deleted {
		// 只看类型：overlay 的删除标记共用一个 inode，签名会互相影响
		if s, err := l.upperStat(string(p)); err != nil {
			return err
		} else if s != nil && s.Kind == fsx.Whiteout && s.Ino != 0 {
			if err := fsx.Unlink(up, string(p)); err != nil {
				return err
			}
		}
	}
	man, err := l.Manifest()
	if err != nil {
		return err
	}
	for _, it := range items {
		rel := string(it.Rel)
		now, err := lowStat(lower, rel)
		if err != nil {
			return err
		}
		if it.Upper != nil {
			cur, err := l.upperStat(rel)
			switch {
			case err != nil:
				return err
			case fsx.Same(cur, it.Upper):
				err = fsx.Unlink(up, rel)
			case cur == nil && now != nil:
				err = l.whiteout(rel) // 提交之后应用把它删了，这个删除还没提交
			}
			if err != nil {
				return err
			}
		}
		if it.Merged && now != nil {
			man[rel] = *now
		} else if it.Merged {
			delete(man, rel)
		}
	}
	for _, r := range mk.Replaced {
		p := string(r.Path)
		s, err := l.upperStat(p)
		if err != nil {
			return err
		}
		if s != nil && s.Kind == fsx.Dir && s.Ino == r.Ino && fsx.IsOpaque(up, p) {
			if err := fsx.ClearOpaque(up, p); err != nil {
				return err
			}
		}
	}
	if err := l.prune(lower, man); err != nil {
		return err
	}
	return l.SaveManifest(man)
}

// prune 清掉 upper 里只是为了容纳文件而存在的空目录。应用自己新建的空目录要保留。
func (l *Layer) prune(lower string, man Manifest) error {
	e, err := l.entries()
	if err != nil {
		return err
	}
	replaced := map[string]bool{}
	for p, k := range e {
		if k == opaque {
			replaced[p] = true
		}
	}
	dirs := sorted(e)
	slices.Reverse(dirs)
	for _, p := range dirs {
		if e[p] != fsx.Dir || under(p, replaced) {
			continue
		}
		s, err := lowStat(lower, p)
		if err != nil {
			return err
		}
		_, had := man[p] // 原来就有、后来被主人删掉的目录，也不是应用新建的
		if (s != nil && s.Kind == fsx.Dir) || (s == nil && had) {
			if err := fsx.Rmdir(l.Upper(), p); err != nil && !errors.Is(err, unix.ENOTEMPTY) {
				return err
			}
		}
	}
	return nil
}

// Tidy 清掉已经没有意义的改动：双方都删了的文件，以及和主人内容相同的文件。
// 否则主人以后再改这些文件时，应用会看不到。
//
// 有提交在等待处理时不能调用：Settle 会把"文件不见了"理解为应用后来删了它。
func (l *Layer) Tidy(lower string) error {
	e, err := l.entries()
	if err != nil || len(e) == 0 {
		return err
	}
	replaced := map[string]bool{}
	for _, p := range sorted(e) {
		if e[p] == opaque {
			replaced[p] = true
		}
		if under(p, replaced) { // 这里看不到下层，删掉就真的没了
			continue
		}
		useless := false
		switch e[p] {
		case fsx.Whiteout:
			s, err := lowStat(lower, p)
			if err != nil {
				return err
			}
			useless = s == nil
		case fsx.File, fsx.Link:
			c, err := l.write(p, nil)
			if err != nil {
				return err
			}
			if useless, err = l.identical(c, lower); err != nil {
				return err
			}
		}
		if useless {
			if err := fsx.Unlink(l.Upper(), p); err != nil {
				return err
			}
		}
	}
	man, err := l.Manifest()
	if err != nil {
		return err
	}
	return l.prune(lower, man)
}

// write 读取 upper 里的一个文件或链接，作为一处改动。
func (l *Layer) write(rel string, base *fsx.Sig) (*Change, error) {
	s, err := fsx.Stat(l.Upper(), rel)
	if err != nil || s == nil {
		return nil, fmt.Errorf("读取改动 %s 失败，应用可能还在运行：%v", fsx.Show(rel), err)
	}
	c := &Change{Op: Modify, Rel: fsx.Path(rel), Base: base, Upper: s}
	if base == nil {
		c.Op = Add
	}
	if s.Kind == fsx.Link {
		t, err := fsx.Readlink(l.Upper(), rel)
		if err != nil {
			return nil, err
		}
		c.Target = fsx.Path(t)
	}
	return c, nil
}

// upperStat 类似 Stat，但祖先已不是目录时返回 inode 为 0 的删除标记，表示无须再处理。
func (l *Layer) upperStat(rel string) (*fsx.Sig, error) {
	s, err := fsx.Stat(l.Upper(), rel)
	if errors.Is(err, fsx.ErrUnsafe) {
		return &fsx.Sig{Kind: fsx.Whiteout}, nil
	}
	return s, err
}

// whiteout 在 rel 第一个缺失的祖先处放删除标记。
func (l *Layer) whiteout(rel string) error {
	parts := strings.Split(rel, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		s, err := fsx.Stat(l.Upper(), p)
		if err != nil {
			return err
		}
		if s == nil {
			return fsx.MakeWhiteout(l.Upper(), p)
		}
	}
	return nil
}
