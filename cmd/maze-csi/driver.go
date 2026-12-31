package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"maze/internal/fsx"
	"maze/internal/nodeapi"
	"maze/internal/spec"
	"maze/internal/store"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type driver struct {
	csi.UnimplementedNodeServer
	nodeapi.Driver
	s *store.Store

	mu   sync.Mutex
	apps map[string]*holder
}

// holder 表示一个应用正在被某个 Pod 使用。只要还有一个卷没卸载，应用锁就不放开，
// 所以不会有两个 Pod 同时用一份数据，maze 也不会在应用运行时提交或移动它的改动。
type holder struct {
	pod     string // UID
	targets map[string]bool
	unlock  func()
}

// record 是一个已挂载的卷，存在磁盘上。
type record struct {
	App    string `json:"app"`
	Pod    string `json:"pod"`
	Target string `json:"target"`
}

func recordPath(target string) string {
	return filepath.Join(records, fmt.Sprintf("%x.json", sha256.Sum256([]byte(target))))
}

var errBusy = errors.New("应用的数据正在被别的 Pod 或 maze 命令使用")

// hold 让 r.Pod 占用应用。应用刚被别人用完时要等一会儿。
func (d *driver) hold(ctx context.Context, r record) error {
	try := func() error {
		d.mu.Lock()
		defer d.mu.Unlock()
		h := d.apps[r.App]
		if h == nil {
			unlock, err := d.s.LockApp(r.App)
			if err != nil {
				return fmt.Errorf("%w：%w", errBusy, err)
			}
			h = &holder{pod: r.Pod, targets: map[string]bool{}, unlock: unlock}
			d.apps[r.App] = h
			// 锁文件可能是现在才建的，要还给用户，否则以后用户自己打不开
			os.Chown(d.s.AppLock(r.App), int(d.UID), int(d.GID))
		}
		if h.pod != r.Pod {
			return errBusy
		}
		h.targets[r.Target] = true
		return nil
	}
	for end := time.Now().Add(20 * time.Second); ; {
		err := try()
		if err == nil || time.Now().After(end) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (d *driver) release(r record) {
	os.Remove(recordPath(r.Target))
	d.mu.Lock()
	defer d.mu.Unlock()
	if h := d.apps[r.App]; h != nil && h.pod == r.Pod {
		if delete(h.targets, r.Target); len(h.targets) == 0 {
			h.unlock()
			delete(d.apps, r.App)
		}
	}
}

// restore 在驱动重启后重新拿到应用锁。应用不受驱动重启影响，挂载一直都在。
func (d *driver) restore() error {
	paths, err := fsx.Glob(records, "*.json")
	if err != nil {
		return err
	}
	mounts, err := mountsUnder(podsDir)
	if err != nil {
		return err
	}
	for _, p := range paths {
		var r record
		if _, err := fsx.ReadJSON(p, &r); err != nil {
			return err
		}
		if !contains(mounts, r.Target) { // 机器重启过，或者当时没来得及挂载
			os.Remove(p)
			continue
		}
		if err := d.hold(context.Background(), r); err != nil {
			return fmt.Errorf("%s：%w", r.App, err)
		}
		log.Printf("%s 仍在使用 %s", r.App, r.Target)
	}
	return nil
}

func (d *driver) NodePublishVolume(ctx context.Context, q *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	err := d.publish(ctx, q.TargetPath, q.VolumeContext)
	if err != nil {
		log.Printf("挂载 %s 的 %s：%v", q.VolumeContext["csi.storage.k8s.io/pod.name"], q.VolumeContext[nodeapi.AttrVolume], err)
	}
	return &csi.NodePublishVolumeResponse{}, err
}

func (d *driver) publish(ctx context.Context, target string, attr map[string]string) error {
	info := func(k string) string { return attr["csi.storage.k8s.io/"+k] } // 由 kubelet 填写，Pod 不能伪造
	refuse := func(f string, a ...any) error {
		return status.Error(codes.PermissionDenied, "拒绝挂载："+fmt.Sprintf(f, a...))
	}
	if filepath.Clean(target) != target || !store.Inside(target, podsDir) || target == podsDir {
		return status.Errorf(codes.InvalidArgument, "目标 %q 不对", target)
	}
	if info("ephemeral") != "true" {
		return refuse("只能写在 Pod 里作为内联卷使用")
	}
	if ns := info("pod.namespace"); ns != d.Namespace {
		return refuse("命名空间 %s 不归这套 maze 管理", ns)
	}
	app, ok := strings.CutPrefix(info("serviceAccount.name"), "app-")
	if !ok || spec.CheckName(app) != nil {
		return refuse("ServiceAccount %s 不是应用的身份", info("serviceAccount.name"))
	}
	if ms, err := mountsUnder(target); err != nil {
		return err
	} else if contains(ms, target) { // kubelet 重启后会再调用一次
		return nil
	}

	r := record{App: app, Pod: info("pod.uid"), Target: target}
	if r.Pod == "" {
		return refuse("缺少 Pod 的信息")
	}
	ask := nodeapi.Request{Namespace: d.Namespace, Pod: info("pod.name"), UID: r.Pod, App: app,
		Driver: d.Name, Volume: attr[nodeapi.AttrVolume], Declaration: attr[nodeapi.AttrDeclaration]}
	if ask.Volume == nodeapi.VolumeNode { // 不涉及应用的数据，不用占用应用
		if _, err := os.Stat(filepath.Join(nodeDir, nodeapi.CanarySocket)); err != nil {
			return status.Error(codes.Unavailable, "驱动还没有准备好")
		}
		if _, err := d.prepare(ctx, ask); err != nil {
			return err
		}
		return mount(nodeapi.Source{Path: nodeDir, ReadOnly: true}, target)
	}
	if err := d.hold(ctx, r); err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	src, err := d.prepare(ctx, ask)
	if err == nil {
		if err = d.allowed(src); err == nil {
			// 先记录再挂载。反过来的话，中途被杀就会留下一个没有锁的挂载
			if err = fsx.WriteJSON(recordPath(target), r); err == nil {
				err = mount(src, target)
			}
		}
	}
	if err != nil {
		d.release(r)
	}
	return err
}

// allowed 再检查一遍子进程的回答：它不是特权程序，出了问题也不能让驱动挂载别处的内容。
func (d *driver) allowed(s nodeapi.Source) error {
	for _, p := range []string{s.Path, s.Upper, s.Work} {
		ok := p == "" && p != s.Path
		for _, dir := range d.Dirs {
			ok = ok || filepath.Clean(p) == p && p != dir && store.Inside(p, dir)
		}
		if !ok {
			return status.Errorf(codes.Internal, "%q 不在允许的目录里", p)
		}
	}
	return nil
}

// prepare 以用户的身份运行 maze prepare，由它核对 Pod、准备目录和改动层。
func (d *driver) prepare(ctx context.Context, r nodeapi.Request) (src nodeapi.Source, err error) {
	arg, err := json.Marshal(r)
	if err != nil {
		return src, err
	}
	c := exec.CommandContext(ctx, mazeBin, "--root", d.Root, "prepare", string(arg))
	c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: d.UID, Gid: d.GID}, Pdeathsig: syscall.SIGKILL}
	var out, msg bytes.Buffer
	c.Dir, c.Stdout, c.Stderr = "/", &out, &msg
	err = c.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code := codes.FailedPrecondition
		switch ee.ExitCode() {
		case nodeapi.ExitRefused:
			code = codes.PermissionDenied
		case nodeapi.ExitRetry, -1: // -1 是超时后被杀
			code = codes.Unavailable
		}
		return src, status.Error(code, strings.TrimSpace(msg.String()))
	}
	if err != nil {
		return src, err
	}
	if msg.Len() > 0 {
		log.Printf("%s：%s", r.App, strings.TrimSpace(msg.String()))
	}
	return src, json.Unmarshal(out.Bytes(), &src)
}

func (d *driver) NodeUnpublishVolume(_ context.Context, q *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	target := q.TargetPath
	if filepath.Clean(target) != target || !store.Inside(target, podsDir) || target == podsDir {
		return nil, status.Errorf(codes.InvalidArgument, "目标 %q 不对", target)
	}
	if err := unmount(target); err != nil {
		log.Printf("卸载 %s：%v", target, err)
		return nil, err // kubelet 会重试，应用锁继续持有
	}
	var r record
	if ok, err := fsx.ReadJSON(recordPath(target), &r); err != nil {
		return nil, err
	} else if ok {
		d.release(r)
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}
