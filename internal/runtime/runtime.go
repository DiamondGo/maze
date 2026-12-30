// Package runtime 运行应用。目前有两种方式：Docker（没有网络）和 k3s。
package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"maze/internal/fsx"
	"maze/internal/layer"
	"maze/internal/merge"
	"maze/internal/spec"
	"maze/internal/store"
)

// Home 是容器里的 $HOME。
const Home = "/home/u"

// Runtime 是运行应用的方式。
type Runtime interface {
	// Check 检查应用用到的功能是否受支持。不能"声明了却没生效"。
	Check(a *spec.App) (notes []string, err error)
	// Sync 让已声明的网络权限生效，包括正在运行的应用。声明变化后调用。
	Sync() error
	// Start 做好准备，返回真正运行应用的函数，它会一直等到应用退出并清理干净。
	Start(app string, mounts []Mount, argv []string, tty bool) (run func() (int, error), err error)
	// Running 判断应用是否还在运行，或者还占用着改动层。即使 maze 被杀，应用也可能还在。
	Running(app string) (bool, error)
	// Stop 停止应用，等它完全退出。没有在运行时什么都不做。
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

// Mount 是容器里的一个挂载点。
type Mount struct {
	At       string // 相对 $HOME，空表示 $HOME 本身
	Src      string // 宿主机上的路径；有 Layer 时是 overlay 的下层
	ReadOnly bool
	Layer    *layer.Layer // 非空表示 overlay
}

// Prepare 准备卷和改动层。调用者要持有应用锁。
func Prepare(s *store.Store, app string) (out []Mount, notes []string, err error) {
	a, err := s.App(app)
	if err != nil {
		return nil, nil, err
	}
	base := s.AppDir(app)
	state := filepath.Join(base, "state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		return nil, nil, err
	}
	// 预先建好挂载点。否则容器运行时会以 root 身份建，应用就写不了同级目录了
	point := func(at string, dir bool) error {
		mk := fsx.MkdirAll
		if !dir {
			mk = fsx.Touch
		}
		err := mk(state, at)
		if errors.Is(err, fsx.ErrUnsafe) {
			return fmt.Errorf("应用数据里的挂载点 %s 被应用换成了链接或文件，拒绝启动", at)
		}
		return err
	}
	out = append(out, Mount{Src: state})
	for _, c := range append([]string{".cache"}, a.Cache...) {
		d := filepath.Join(base, "cache", strings.NewReplacer("%", "%25", "/", "%2F").Replace(c))
		if err := errors.Join(os.MkdirAll(d, 0o755), point(c, true)); err != nil {
			return nil, nil, err
		}
		out = append(out, Mount{At: c, Src: d})
	}
	for _, m := range a.Mounts {
		at, err := s.MountAt(m)
		if err != nil {
			return nil, nil, err
		}
		overlay := m.Mode == "cow" || m.Mode == "propose"
		src, err := layer.Source(s, m.Dir, m.SubPath, overlay)
		if err != nil {
			return nil, nil, err
		}
		if !overlay {
			st, err := os.Stat(src)
			if err != nil {
				return nil, nil, err
			}
			if err := point(at, st.IsDir()); err != nil {
				return nil, nil, err
			}
			out = append(out, Mount{At: at, Src: src, ReadOnly: m.Mode == "ro"})
			continue
		}
		l, err := layer.Place(s, app, m.Dir, m.SubPath, src)
		if err != nil {
			return nil, nil, err
		}
		if r, err := merge.Pending(s, app, l); err != nil {
			return nil, nil, err
		} else if r == nil {
			if err := l.Tidy(src); err != nil {
				return nil, nil, err
			}
		}
		n, err := l.Prepare(src)
		if err != nil {
			return nil, nil, err
		}
		if n > layer.Big {
			notes = append(notes, fmt.Sprintf("%s 有 %d 个文件，建议用 subPath 只挂需要的部分", m.Dir, n))
		}
		if err := point(at, true); err != nil {
			return nil, nil, err
		}
		out = append(out, Mount{At: at, Src: src, Layer: l})
	}
	return out, notes, nil
}
