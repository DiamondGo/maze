// Package runtime 运行应用。目前有两种方式：Docker（没有网络）和 k3s。
package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"maze/internal/fsx"
	"maze/internal/layer"
	"maze/internal/merge"
	"maze/internal/nodeapi"
	"maze/internal/spec"
	"maze/internal/store"
)

// Home 是容器里的 $HOME。
const Home = "/home/u"

// Runtime 是运行应用的方式。
type Runtime interface {
	// Check 检查应用用到的功能是否受支持。不能"声明了却没生效"。
	Check(a *spec.App) (notes []string, err error)
	// Sync 让声明在运行环境里生效，包括正在运行的应用。声明变化后调用。
	Sync() error
	// Start 做好准备，返回真正运行应用的函数，它会一直等到应用退出并清理干净。
	// 调用时持有应用锁。runtime 自己能保证数据不被别人动之后，会提前调用 unlock。
	Start(app string, argv []string, tty bool, unlock func()) (run func() (int, error), err error)
	// Running 判断应用是否还在运行。即使 maze 被杀，应用也可能还在。
	Running(app string) (bool, error)
	// Stop 停止应用，等它完全退出，数据也不再被占用。没有在运行时什么都不做。
	Stop(app string) error
	// Leave 在改用别的运行方式之前清理。
	Leave() error
}

// Config 记录一个 maze 目录使用哪种运行方式。
type Config struct {
	Kind       string `json:"kind"` // docker（默认）或 k3s
	Kubeconfig string `json:"kubeconfig,omitempty"`
}

func configPath(s *store.Store) string { return filepath.Join(s.Pool, "runtime.json") }

// Load 返回当前的运行方式。
func Load(s *store.Store) (Runtime, *Config, error) {
	c := &Config{Kind: "docker"}
	if _, err := fsx.ReadJSON(configPath(s), c); err != nil {
		return nil, nil, err
	}
	r, err := New(s, c)
	return r, c, err
}

func New(s *store.Store, c *Config) (Runtime, error) {
	switch c.Kind {
	case "docker":
		return &Docker{s}, nil
	case "k3s":
		return NewK3s(s, c.Kubeconfig)
	}
	return nil, fmt.Errorf("不认识的运行方式 %q，只能是 docker 或 k3s", c.Kind)
}

func Save(s *store.Store, c *Config) error { return fsx.WriteJSON(configPath(s), c) }

// Volume 是应用的一个卷。名字由它在声明里的位置决定。
type Volume struct {
	Name     string `json:"name"` // home、cache-<n> 或 mount-<n>
	At       string `json:"at"`   // 相对 $HOME，空表示 $HOME 本身
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// Volumes 列出应用的全部卷，外层的在前。
func Volumes(s *store.Store, a *spec.App) ([]Volume, error) {
	out := []Volume{{Name: nodeapi.VolumeHome}}
	for i, c := range caches(a) {
		out = append(out, Volume{Name: fmt.Sprint("cache-", i), At: c})
	}
	for i, m := range a.Mounts {
		at, err := s.MountAt(m)
		if err != nil {
			return nil, err
		}
		out = append(out, Volume{Name: fmt.Sprint("mount-", i), At: at, ReadOnly: m.Mode == "ro"})
	}
	return out, nil
}

func caches(a *spec.App) []string { return append([]string{".cache"}, a.Cache...) }

// Mount 是准备好的卷。
type Mount struct {
	Volume
	Src   string       // 宿主机上的路径；有 Layer 时是 overlay 的下层
	Layer *layer.Layer // 非空表示 overlay
}

// Prepare 准备应用的全部卷。调用者要持有应用锁和全局锁。
func Prepare(s *store.Store, app string) (out []Mount, notes []string, err error) {
	a, err := s.App(app)
	if err != nil {
		return nil, nil, err
	}
	vs, err := Volumes(s, a)
	if err != nil {
		return nil, nil, err
	}
	for _, v := range vs {
		m, note, err := PrepareVolume(s, app, a, v)
		if err != nil {
			return nil, nil, err
		}
		if note != "" {
			notes = append(notes, note)
		}
		out = append(out, *m)
	}
	return out, notes, nil
}

// PrepareVolume 准备一个卷：建好目录和挂载点，overlay 还要重建清单。必须在挂载之前调用，不能在挂载期间调用。
func PrepareVolume(s *store.Store, app string, a *spec.App, v Volume) (out *Mount, note string, err error) {
	base := s.AppDir(app)
	state := filepath.Join(base, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		return nil, "", err
	}
	// 预先建好挂载点。否则容器运行时会以 root 身份建，应用就写不了同级目录了
	point := func(dir bool) error {
		mk := fsx.MkdirAll
		if !dir {
			mk = fsx.Touch
		}
		err := mk(state, v.At)
		if errors.Is(err, fsx.ErrUnsafe) {
			return fmt.Errorf("应用数据里的挂载点 %s 被应用换成了链接或文件，拒绝启动", v.At)
		}
		return err
	}
	kind, num, _ := strings.Cut(v.Name, "-")
	i, _ := strconv.Atoi(num) // 名字都是 Volumes 生成的
	switch kind {
	case nodeapi.VolumeHome:
		return &Mount{Volume: v, Src: state}, "", Begin(s, app, a)
	case "cache":
		d := filepath.Join(base, "cache", strings.NewReplacer("%", "%25", "/", "%2F").Replace(caches(a)[i]))
		return &Mount{Volume: v, Src: d}, "", errors.Join(os.MkdirAll(d, 0o755), point(true))
	}
	m := a.Mounts[i]
	overlay := m.Mode == "cow" || m.Mode == "propose"
	src, err := layer.Source(s, m.Dir, m.SubPath, overlay)
	if err != nil {
		return nil, "", err
	}
	if !overlay {
		st, err := os.Stat(src)
		if err != nil {
			return nil, "", err
		}
		return &Mount{Volume: v, Src: src}, "", point(st.IsDir())
	}
	l, err := layer.Place(s, app, m.Dir, m.SubPath, src)
	if err != nil {
		return nil, "", err
	}
	if r, err := merge.Pending(s, app, l); err != nil {
		return nil, "", err
	} else if r == nil {
		if err := l.Tidy(src); err != nil {
			return nil, "", err
		}
	}
	n, err := l.Prepare(src)
	if err != nil {
		return nil, "", err
	}
	if n > layer.Big {
		note = fmt.Sprintf("%s 有 %d 个文件，建议用 subPath 只挂需要的部分", m.Dir, n)
	}
	return &Mount{Volume: v, Src: src, Layer: l}, note, point(true)
}

// Begin 记下应用开始运行。第一次运行时建立数据的来历。
func Begin(s *store.Store, app string, a *spec.App) error {
	m, err := s.Meta(app)
	if err != nil {
		return err
	}
	if m == nil {
		m = &store.AppMeta{Source: spec.ImageSource(a.Image), Image: a.Image, Phase: "Active", Created: s.Now(), Retention: a.State.Retention}
	}
	m.LastRun = s.Now()
	return s.SaveMeta(app, m)
}
