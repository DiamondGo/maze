package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"maze/internal/nodeapi"
	"maze/internal/spec"
	"maze/internal/store"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// 这个文件在驱动的子进程里运行，身份是普通用户。它回答：这个 Pod 能不能挂载这个卷，应当挂载什么。

// ErrRefused 表示 Pod 没有资格挂载；ErrRetry 表示暂时无法判断。
var (
	ErrRefused = errors.New("拒绝挂载")
	ErrRetry   = errors.New("暂时无法核对 Pod")
)

// FindPod 用驱动的 ServiceAccount 读取要挂载的 Pod。
func FindPod(r nodeapi.Request) (*core.Pod, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	c, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := c.CoreV1().Pods(r.Namespace).Get(ctx, r.Pod, meta.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w：Pod 已经不在了", ErrRefused)
	}
	if err != nil {
		return nil, fmt.Errorf("%w：%w", ErrRetry, err)
	}
	return p, nil
}

// Admit 核对 Pod，返回磁盘上的声明里对应的卷。
//
// 应用是谁由 ServiceAccount 决定，能挂什么由磁盘上的声明决定。Pod 里写的内容只用来比对：
// 有人用同一个名字换了镜像，或者直接改了集群里的声明，都会在这里被拒绝。
func Admit(s *store.Store, r nodeapi.Request, p *core.Pod) (*spec.App, *Volume, error) {
	if string(p.UID) != r.UID || p.Spec.ServiceAccountName != "app-"+r.App {
		return nil, nil, refuse("Pod %s 已经换了一个", r.Pod)
	}
	d, err := Declare(s, r.App)
	if err != nil {
		return nil, nil, refuse("磁盘上没有 %s 的有效声明：%v", r.App, err)
	}
	node := Volume{Name: nodeapi.VolumeNode, ReadOnly: true}
	if r.Volume == node.Name { // 里面没有应用的数据，不用核对声明
		return d.App, &node, checkMounts(d.App, []Volume{node}, r, p)
	}
	// 数据的来历也要对得上：旧数据可能来自另一个镜像
	if m, err := s.Meta(r.App); err != nil {
		return nil, nil, err
	} else if src := spec.ImageSource(d.App.Image); m != nil && m.Source != src {
		return nil, nil, refuse("%s 的数据来自 %s，不是 %s。确认要交给它，请用 maze apply --adopt", r.App, m.Source, src)
	}
	if h := d.Hash(); r.Declaration != h {
		return nil, nil, refuse("Pod 依据的声明和磁盘上的不一致。修改声明请用 maze apply")
	}
	i := slices.IndexFunc(d.Volumes, func(v Volume) bool { return v.Name == r.Volume })
	if i < 0 {
		return nil, nil, refuse("%s 没有声明 %s", r.App, r.Volume)
	}
	// 检查 Pod 用到的全部卷，不只是这一个。只要有一处不对，就一个也不挂：
	// 否则它虽然启动不了，却会一直占着应用锁，真正的应用也启动不了
	return d.App, &d.Volumes[i], checkMounts(d.App, append(slices.Clone(d.Volumes), node), r, p)
}

func refuse(f string, a ...any) error { return fmt.Errorf("%w：%s", ErrRefused, fmt.Sprintf(f, a...)) }

// checkMounts 检查 Pod 的每个容器怎样使用 vs 里的卷。
func checkMounts(a *spec.App, vs []Volume, r nodeapi.Request, p *core.Pod) error {
	ours := map[string]Volume{} // Pod 里的卷名 → 声明里的卷，同一个卷可以起几个名字
	for _, v := range p.Spec.Volumes {
		if v.CSI == nil || v.CSI.Driver != r.Driver {
			continue
		}
		for _, w := range vs {
			if w.Name == v.CSI.VolumeAttributes[nodeapi.AttrVolume] {
				ours[v.Name] = w
			}
		}
	}
	all := append(slices.Clone(p.Spec.InitContainers), p.Spec.Containers...)
	for _, c := range p.Spec.EphemeralContainers {
		all = append(all, core.Container(c.EphemeralContainerCommon))
	}
	for _, c := range all {
		for _, m := range c.VolumeMounts {
			v, ok := ours[m.Name]
			if !ok {
				continue
			}
			// 有应用数据的容器必须用声明过的镜像
			if v.Name != nodeapi.VolumeNode && c.Image != a.Image {
				return refuse("容器 %s 的镜像是 %s，而 %s 声明的是 %s", c.Name, c.Image, r.App, a.Image)
			}
			// 驱动已经把它设成只读，但容器运行时会按 Pod 的写法重新设置，所以 Pod 也必须这样写
			if v.ReadOnly && (!m.ReadOnly || m.RecursiveReadOnly == nil || *m.RecursiveReadOnly != core.RecursiveReadOnlyEnabled) {
				return refuse("容器 %s 没有把 %s 设为只读", c.Name, m.MountPath)
			}
		}
	}
	return nil
}

// Provide 准备好一个卷，返回驱动应当挂载的内容。调用者要持有全局锁，应用锁由驱动持有。
func Provide(s *store.Store, r nodeapi.Request, p *core.Pod) (src nodeapi.Source, note string, err error) {
	a, v, err := Admit(s, r, p)
	if err != nil {
		return src, "", err
	}
	if v.Name == nodeapi.VolumeNode { // 位置只有驱动知道
		return src, "", nil
	}
	m, note, err := PrepareVolume(s, r.App, a, *v)
	if err != nil {
		return src, "", err
	}
	src = nodeapi.Source{Path: m.Src, ReadOnly: m.ReadOnly}
	if m.Layer != nil {
		src.Upper, src.Work = m.Layer.Upper(), m.Layer.Work()
	}
	return src, note, nil
}
