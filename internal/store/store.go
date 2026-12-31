// Package store 管理磁盘布局、对象和锁。所有东西都在 <root>/.maze 下。
package store

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"maze/internal/fsx"
	"maze/internal/spec"

	"golang.org/x/sys/unix"
	"sigs.k8s.io/yaml"
)

type Store struct {
	Root string // 相当于用户的 $HOME，已解析符号链接
	Pool string // <Root>/.maze
	Now  func() time.Time

	// CanBeUpper 判断一个分区能否存放改动层，测试时可以替换。
	CanBeUpper func(dir string) (bool, error)

	// Checkpoint 供测试在合并的每一步之间注入崩溃或并发修改。
	Checkpoint func(step string)
}

// AppMeta 记录一份应用数据的来历。它属于数据，不属于 App 对象，所以卸载后仍在。
type AppMeta struct {
	Source    string      `json:"source"`
	Image     string      `json:"image"`
	Phase     string      `json:"phase"` // Active / Idle
	Created   time.Time   `json:"created"`
	LastRun   time.Time   `json:"lastRun,omitzero"`
	IdleSince time.Time   `json:"idleSince,omitzero"`
	Retention spec.Policy `json:"retention,omitzero"`
}

var purgeable = []string{"apps", "attic", "trash", "undo", "crs"}

func Init(root string) (*Store, error) {
	root, err := realDir(root)
	if err != nil {
		return nil, err
	}
	home, _ := os.UserHomeDir()
	if home, _ = filepath.EvalSymlinks(home); root == home && os.Getenv("MAZE_ALLOW_REAL_HOME") == "" {
		return nil, errors.New("原型阶段不使用真实的用户目录，请指定一个测试目录")
	}
	if _, err := os.Lstat(filepath.Join(root, ".maze", ownerFile)); err == nil {
		return nil, fmt.Errorf("%s 已经是另一套 maze 的 storage", root)
	}
	for _, d := range []string{"objects/HomeDir", "objects/App", "objects/MazePolicy", "apps", "attic", "trash", "undo", "crs", "locks"} {
		if err := os.MkdirAll(filepath.Join(root, ".maze", d), 0o700); err != nil {
			return nil, err
		}
	}
	return Open(root)
}

func Open(root string) (*Store, error) {
	root, err := realDir(root)
	if err != nil {
		return nil, err
	}
	s := &Store{Root: root, Pool: filepath.Join(root, ".maze"), Now: time.Now, CanBeUpper: fsx.CanBeUpper, Checkpoint: func(string) {}}
	if _, err := os.Stat(filepath.Join(s.Pool, "objects")); err != nil {
		return nil, fmt.Errorf("%s 还没有初始化，先运行 maze init %s", root, root)
	}
	return s, nil
}

func realDir(p string) (string, error) {
	p, err := filepath.Abs(p)
	if err == nil {
		p, err = filepath.EvalSymlinks(p)
	}
	return p, err
}

// Stamp 生成按时间排序的唯一编号，例如 20260102-150405-1f3a-b6bd。平时只写最后四位就够了；
// 但只有四位的话，同一秒内的两次提交有可能重号，所以前面还有四位。
func (s *Store) Stamp() string {
	b := make([]byte, 4)
	rand.Read(b)
	return s.Now().Format("20060102-150405") + fmt.Sprintf("-%x-%x", b[:2], b[2:])
}

// ---------- 锁 ----------

func (s *Store) lock(name string, how int) (func(), error) {
	f, err := os.OpenFile(filepath.Join(s.Pool, "locks", name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

func (s *Store) Lock() (func(), error) { return s.lock("global", unix.LOCK_EX) }

// AppLock 是应用锁的文件。
func (s *Store) AppLock(app string) string { return filepath.Join(s.Pool, "locks", "app-"+app) }

// LockApp 保证同一时间只有一个操作在用这个应用的数据。
// 应用在 k3s 上运行时，锁由 CSI 驱动持有，直到数据真正卸载。
func (s *Store) LockApp(app string) (func(), error) {
	if err := spec.CheckName(app); err != nil {
		return nil, err
	}
	un, err := s.lock("app-"+app, unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil, fmt.Errorf("%s 还在运行，请先退出它，或者 maze stop %s", app, app)
	}
	return un, err
}

// ---------- 分区 ----------

func (s *Store) storages() (map[string]string, error) {
	m := map[string]string{}
	_, err := fsx.ReadJSON(filepath.Join(s.Pool, "storages.json"), &m)
	return m, err
}

// ownerFile 记录一个 storage 的 .maze 归哪套 maze 使用。
const ownerFile = "owner.json"

type owner struct {
	Root string `json:"root"`
}

// AddStorage 登记另一个分区上的目录。该分区上的改动层、提交、归档和撤销备份都放在它的 .maze 里。
func (s *Store) AddStorage(name, path string) error {
	if err := spec.CheckName(name); err != nil {
		return err
	}
	path, err := realDir(path)
	if err != nil {
		return err
	}
	pool := filepath.Join(path, ".maze")
	if pool == s.Pool {
		return fmt.Errorf("%s 就是主目录，不用登记", path)
	}
	m, err := s.storages()
	if err != nil {
		return err
	}
	for n, p := range m {
		if n == name && p != path {
			return fmt.Errorf("%s 已经登记为 %s。换掉它，那里的数据就找不到了", n, p)
		}
		if n != name && p == path {
			return fmt.Errorf("%s 已经登记过，名字是 %s", path, n)
		}
	}
	if _, err := os.Lstat(filepath.Join(pool, "objects")); err == nil {
		return fmt.Errorf("%s 是另一套 maze 的主目录", path)
	}
	// 两套 maze 共用一个 .maze，同名应用就会看到对方的数据，恢复中断的合并时也会互相干扰
	var o owner
	if ok, err := fsx.ReadJSON(filepath.Join(pool, ownerFile), &o); err != nil {
		return err
	} else if ok && o.Root != s.Root {
		return fmt.Errorf("%s 正由 %s 使用。如果那套 maze 已经不要了，先删掉 %s", path, o.Root, filepath.Join(pool, ownerFile))
	}
	names, err := s.Names("HomeDir")
	if err != nil {
		return err
	}
	for _, n := range names {
		p, err := s.HomeDirPath(n)
		if err != nil {
			return err
		}
		if Inside(pool, p) || Inside(p, pool) {
			return fmt.Errorf("%s 在 HomeDir/%s 里面，挂载它的应用会看到 maze 的数据", pool, n)
		}
	}
	if err := os.MkdirAll(filepath.Join(pool, "undo"), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(pool, 0o700); err != nil {
		return err
	}
	if err := fsx.WriteJSON(filepath.Join(pool, ownerFile), owner{s.Root}); err != nil {
		return err
	}
	m[name] = path
	return fsx.WriteJSON(filepath.Join(s.Pool, "storages.json"), m)
}

// Dirs 返回主目录和全部 storage 的路径。
func (s *Store) Dirs() ([]string, error) {
	pools, err := s.Pools()
	for i, p := range pools {
		pools[i] = filepath.Dir(p)
	}
	return pools, err
}

// Pools 返回全部 .maze，主目录的在最前面。有分区没挂载时报错，而不是跳过：
// 跳过的话，那里的改动会像不存在一样，卸载应用时就丢下了。
func (s *Store) Pools() ([]string, error) {
	m, err := s.storages()
	if err != nil {
		return nil, err
	}
	out := []string{s.Pool}
	for n, p := range m {
		q := filepath.Join(p, ".maze")
		if _, err := os.Stat(filepath.Join(q, ownerFile)); err != nil {
			return nil, fmt.Errorf("storage %s（%s）不可用，分区可能没有挂载：%w", n, p, err)
		}
		out = append(out, q)
	}
	slices.Sort(out[1:])
	return out, nil
}

// PoolFor 返回 path 所在分区的 .maze。合并要靠同分区改名才能做到原子。
func (s *Store) PoolFor(path string) (string, error) {
	pools, err := s.Pools()
	if err != nil {
		return "", err
	}
	var want, st unix.Stat_t
	if err := unix.Stat(path, &want); err != nil {
		return "", &os.PathError{Op: "stat", Path: path, Err: err}
	}
	for _, p := range pools {
		if unix.Stat(p, &st) == nil && st.Dev == want.Dev {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s 在另一个分区上，先运行 maze storage add <名字> <该分区上的目录>", path)
}

// LayerPool 返回 path 的改动层应放在哪个 .maze：和 path 同一个分区。
// NTFS 之类的分区不能存放改动层，这时放在主目录的分区。
func (s *Store) LayerPool(path string) (string, error) {
	p, err := s.PoolFor(path)
	if err != nil {
		return "", err
	}
	if ok, err := s.CanBeUpper(p); err != nil || !ok {
		return s.Pool, err
	}
	return p, nil
}

// Purge 真正删除。只允许删 .maze 里指定的几类目录之下的内容。
func (s *Store) Purge(path string) error {
	pools, err := s.Pools()
	if err != nil {
		return err
	}
	for _, pool := range pools {
		rel, err := filepath.Rel(pool, path)
		if err != nil || fsx.Check(rel) != nil {
			continue
		}
		if parts := strings.Split(rel, "/"); len(parts) >= 2 && slices.Contains(purgeable, parts[0]) {
			return fsx.RemoveTree(pool, rel)
		}
	}
	return fmt.Errorf("拒绝删除 %s：不在 maze 管理的范围内", path)
}

// ---------- 对象 ----------

func (s *Store) objPath(kind, name string) string {
	return filepath.Join(s.Pool, "objects", kind, name+".yaml")
}

func (s *Store) get(kind, name string) (any, error) {
	if err := spec.CheckName(name); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(s.objPath(kind, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("没有 %s/%s：%w", kind, name, os.ErrNotExist)
	}
	if err != nil {
		return nil, err
	}
	o, err := spec.Load(b)
	if err != nil {
		return nil, err
	}
	return o[0].Spec, nil
}

func (s *Store) App(name string) (*spec.App, error) {
	v, err := s.get("App", name)
	if err != nil {
		return nil, err
	}
	return v.(*spec.App), nil
}

func (s *Store) HomeDir(name string) (*spec.HomeDir, error) {
	v, err := s.get("HomeDir", name)
	if err != nil {
		return nil, err
	}
	return v.(*spec.HomeDir), nil
}

func (s *Store) Names(kind string) ([]string, error) {
	m, err := fsx.Glob(filepath.Join(s.Pool, "objects", kind), "*.yaml")
	for i, p := range m {
		m[i] = strings.TrimSuffix(filepath.Base(p), ".yaml")
	}
	return m, err
}

func (s *Store) RemoveApp(name string) error {
	if err := os.Remove(s.objPath("App", name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Apply 校验并保存对象，返回提示。adopt 允许新来源的镜像接管同名的旧数据。
func (s *Store) Apply(o spec.Object, adopt bool) (notes []string, err error) {
	name := o.Metadata.Name
	switch v := o.Spec.(type) {
	case *spec.HomeDir:
		err = s.checkHomeDir(name, v)
	case *spec.App:
		notes, err = s.applyApp(name, v, adopt)
	}
	if err != nil {
		return nil, fmt.Errorf("%s/%s：%w", o.Kind, name, err)
	}
	b, err := yaml.Marshal(o)
	if err != nil {
		return nil, err
	}
	return notes, fsx.WriteFile(s.objPath(o.Kind, name), b)
}

// Inside 判断 p 是否等于 base 或在它之下。
func Inside(p, base string) bool {
	return p == base || strings.HasPrefix(p, strings.TrimSuffix(base, "/")+"/")
}

// HomeDirPath 返回真实路径。Documents 之类可能是指向 OneDrive 的链接。
func (s *Store) HomeDirPath(name string) (string, error) {
	h, err := s.HomeDir(name)
	if err != nil {
		return "", err
	}
	return s.resolve(h)
}

func (s *Store) resolve(h *spec.HomeDir) (string, error) {
	p := h.Path
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.Root, p)
	}
	p, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(p); err != nil || !st.IsDir() {
		return "", fmt.Errorf("%s 不是目录", p)
	}
	m, err := s.storages()
	if err != nil {
		return "", err
	}
	ok := Inside(p, s.Root)
	for _, a := range m {
		ok = ok || Inside(p, a)
	}
	if !ok {
		return "", fmt.Errorf("%s 不在 %s 或已登记的 storage 里", p, s.Root)
	}
	return p, nil
}

func (s *Store) checkHomeDir(name string, h *spec.HomeDir) error {
	p, err := s.resolve(h)
	if err != nil {
		return err
	}
	clash := func(label, o string) error {
		if Inside(p, o) || Inside(o, p) {
			return fmt.Errorf("和 %s（%s）互相包含，挂载外层会暴露内层", label, o)
		}
		return nil
	}
	pools, err := s.Pools()
	if err != nil {
		return err
	}
	for _, o := range pools {
		if err := clash("maze 的工作目录", o); err != nil {
			return err
		}
	}
	names, err := s.Names("HomeDir")
	if err != nil {
		return err
	}
	for _, n := range names {
		if n == name {
			continue
		}
		o, err := s.HomeDirPath(n)
		if err != nil {
			return err
		}
		if err := clash("HomeDir/"+n, o); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) applyApp(name string, a *spec.App, adopt bool) (notes []string, err error) {
	seen := append([]string{".cache"}, a.Cache...)
	for _, m := range a.Mounts {
		at, err := s.MountAt(m)
		if err != nil {
			return nil, err
		}
		for _, o := range seen {
			if Inside(at, o) || Inside(o, at) {
				return nil, fmt.Errorf("挂载点 %s 和 %s 互相包含", at, o)
			}
		}
		seen = append(seen, at)
		if m.Mode == "rw" {
			if err := s.checkSoleWriter(name, m.Dir); err != nil {
				return nil, err
			}
		}
	}
	meta, err := s.Meta(name)
	if err != nil || meta == nil {
		return nil, err
	}
	src := spec.ImageSource(a.Image)
	if meta.Source != src && !adopt {
		return nil, fmt.Errorf("已有同名应用的数据，但来自另一个镜像（原来是 %s，现在是 %s）。确认要把旧数据交给它，请加 --adopt", meta.Source, src)
	}
	if meta.Phase == "Idle" {
		notes = append(notes, fmt.Sprintf("接回了 %s 的旧数据（最后使用：%s）", name, When(meta.LastRun)))
	}
	meta.Source, meta.Image, meta.Phase, meta.IdleSince, meta.Retention = src, a.Image, "Active", time.Time{}, a.State.Retention
	return notes, s.SaveMeta(name, meta)
}

func (s *Store) checkSoleWriter(app, dir string) error {
	names, err := s.Names("App")
	if err != nil {
		return err
	}
	for _, n := range names {
		if n == app {
			continue
		}
		o, err := s.App(n)
		if err != nil {
			return err
		}
		for _, m := range o.Mounts {
			if m.Dir == dir && m.Mode == "rw" {
				return fmt.Errorf("HomeDir/%s 已由 App/%s 以 rw 挂载，只能有一个", dir, n)
			}
		}
	}
	return nil
}

// MountAt 返回挂载点，相对容器里的 $HOME。
func (s *Store) MountAt(m spec.Mount) (string, error) {
	h, err := s.HomeDir(m.Dir)
	if err != nil || m.At != "" {
		return m.At, err
	}
	p := filepath.Clean(h.Path)
	if err := fsx.Check(p); err != nil {
		return "", fmt.Errorf("HomeDir/%s 的路径不能直接作为挂载点，请写明 at", m.Dir)
	}
	return filepath.Join(p, m.SubPath), nil
}

// Policy 返回全局策略叠加 over 之后的结果。
func (s *Store) Policy(over spec.Policy) (spec.Policy, error) {
	p := spec.DefaultPolicy
	names, err := s.Names("MazePolicy")
	if err != nil {
		return p, err
	}
	for _, n := range names {
		v, err := s.get("MazePolicy", n)
		if err != nil {
			return p, err
		}
		p = p.Over(*v.(*spec.Policy))
	}
	return p.Over(over), nil
}

// ---------- 应用数据 ----------

// AppDir 是应用自己的数据，在主目录的分区。改动层可能在别的分区，见 layer.All。
func (s *Store) AppDir(app string) string { return filepath.Join(s.Pool, "apps", app) }

// Meta 在没有数据时返回 nil。
func (s *Store) Meta(app string) (*AppMeta, error) {
	if err := spec.CheckName(app); err != nil {
		return nil, err
	}
	m := &AppMeta{}
	ok, err := fsx.ReadJSON(filepath.Join(s.AppDir(app), "meta.json"), m)
	if !ok || err != nil {
		return nil, err
	}
	return m, nil
}

func (s *Store) SaveMeta(app string, m *AppMeta) error {
	if err := os.MkdirAll(s.AppDir(app), 0o700); err != nil {
		return err
	}
	return fsx.WriteJSON(filepath.Join(s.AppDir(app), "meta.json"), m)
}

// AppsWithData 列出有数据的应用，包括已卸载的。
func (s *Store) AppsWithData() ([]string, error) {
	m, err := fsx.Glob(s.Pool, "apps/*/meta.json")
	for i, p := range m {
		m[i] = filepath.Base(filepath.Dir(p))
	}
	return m, err
}

// MountSafe 拒绝含有分隔符的路径：docker 和 overlay 的参数无法安全传递它们。
func MountSafe(p string) (string, error) {
	if strings.ContainsAny(p, ",:\"\\\n") {
		return "", fmt.Errorf("路径含有逗号、冒号、引号或反斜杠，无法挂载：%s", fsx.Show(p))
	}
	return p, nil
}

func When(t time.Time) string {
	if t.IsZero() {
		return "从未"
	}
	return t.Local().Format("2006-01-02 15:04")
}
