package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"maze/internal/nodeapi"
	"maze/internal/store"

	"golang.org/x/sys/unix"
)

// open 打开一个路径，途中不允许有符号链接：路径已经解析过，现在还有链接就说明刚被换掉了。
func open(path string) (int, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return fd, nil
}

func mount(s nodeapi.Source, target string) (err error) {
	src, err := open(s.Path)
	if err != nil {
		return err
	}
	defer unix.Close(src)
	var st unix.Stat_t
	if err := unix.Fstat(src, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		err = os.Mkdir(target, 0o750)
	} else {
		var f *os.File
		if f, err = os.OpenFile(target, os.O_CREATE, 0o640); err == nil {
			f.Close()
		}
	}
	if err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if s.Upper != "" {
		err = overlay(s, src, target)
	} else {
		err = bind(s, src, target)
	}
	if err != nil {
		os.Remove(target)
	}
	return err
}

// bind 先在一边设好属性再放到目标上，不会有短暂可写的时刻。只读由驱动保证，不依赖 Pod 怎么写。
func bind(s nodeapi.Source, src int, target string) error {
	tree, err := unix.OpenTree(src, "", unix.AT_EMPTY_PATH|unix.AT_RECURSIVE|unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return fmt.Errorf("open_tree %s：%w", s.Path, err)
	}
	defer unix.Close(tree)
	attr := &unix.MountAttr{Attr_set: unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV, Propagation: unix.MS_PRIVATE}
	if s.ReadOnly {
		attr.Attr_set |= unix.MOUNT_ATTR_RDONLY // 递归生效，目录里另外挂着的分区也只读
	}
	if err := unix.MountSetattr(tree, "", unix.AT_EMPTY_PATH|unix.AT_RECURSIVE, attr); err != nil {
		return fmt.Errorf("mount_setattr %s：%w", s.Path, err)
	}
	if err := unix.MoveMount(tree, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
		return fmt.Errorf("move_mount %s：%w", s.Path, err)
	}
	return nil
}

// overlay 用 fd 指定各层：路径里可以有任何字符，应用从挂载表里也看不到宿主机上的路径。
func overlay(s nodeapi.Source, lower int, target string) error {
	upper, err := open(s.Upper)
	if err != nil {
		return err
	}
	defer unix.Close(upper)
	work, err := open(s.Work)
	if err != nil {
		return err
	}
	defer unix.Close(work)
	opt := fmt.Sprintf("lowerdir=/proc/self/fd/%d,upperdir=/proc/self/fd/%d,workdir=/proc/self/fd/%d,userxattr,redirect_dir=nofollow", lower, upper, work)
	if err := unix.Mount("overlay", target, "overlay", unix.MS_NOSUID|unix.MS_NODEV, opt); err != nil {
		return fmt.Errorf("在 %s 上挂载 overlay：%w", s.Path, err)
	}
	return nil
}

// unmount 卸载 target 和它里面的全部挂载，然后删掉挂载点。没有挂载时什么都不做。
func unmount(target string) error {
	ms, err := mountsUnder(target)
	if err != nil {
		return err
	}
	slices.Reverse(ms) // 后挂载的先卸载
	for _, m := range ms {
		if err := unix.Unmount(m, unix.UMOUNT_NOFOLLOW); err != nil {
			return &os.PathError{Op: "umount", Path: m, Err: err}
		}
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func contains(ms []string, target string) bool { return slices.Contains(ms, target) }

// mountsUnder 按挂载的先后列出 dir 及其下的挂载点。
func mountsUnder(dir string) ([]string, error) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return parseMounts(string(b), dir), nil
}

func parseMounts(info, dir string) (out []string) {
	for l := range strings.Lines(info) {
		if f := strings.Fields(l); len(f) > 4 {
			if p := unescape(f[4]); store.Inside(p, dir) {
				out = append(out, p)
			}
		}
	}
	return out
}

// unescape 还原 mountinfo 里的 \040 之类的写法。
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
