package runtime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"maze/internal/spec"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// controller 在集群里运行，让集群的状态和 App 对象一致：网络权限、服务地址，以及在后台运行的应用。
//
// 它没有特权，也看不到用户的目录。应用能挂载什么由驱动按磁盘上的声明决定，控制器说了不算。
type controller struct {
	cluster
	retry   map[string]time.Time // 失败的 Pod 最早什么时候重建
	network string               // 上次写入的网络对象
	synced  time.Time
}

// RunController 一直运行到收到 SIGTERM。
func RunController(t Site) error {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	cfg.QPS, cfg.Burst = 100, 200
	cl, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	c := &controller{cluster: cluster{t, cl, cfg}, retry: map[string]time.Time{}}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	// 有变化就重新核对全部内容。应用不多，这比逐个处理事件简单得多，也不会漏
	kick := make(chan struct{}, 1)
	go c.watch(ctx, kick, c.appPath(""))
	go c.watch(ctx, kick, "/api/v1/namespaces/"+c.NS+"/pods")
	log.Printf("控制器已启动，负责 %s", c.NS)
	for {
		wait := 30 * time.Second // 平时也定期核对，恢复被别人改动的对象
		if err := c.reconcile(ctx); err != nil && ctx.Err() == nil {
			log.Print(err)
			wait = 2 * time.Second
		}
		for _, t := range c.retry {
			wait = min(wait, max(time.Until(t), 100*time.Millisecond))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-kick:
		case <-time.After(wait):
		}
	}
}

// watch 在 path 下的对象变化时发出通知。
func (c *controller) watch(ctx context.Context, kick chan<- struct{}, path string) {
	for ctx.Err() == nil {
		r, err := c.c.CoreV1().RESTClient().Get().AbsPath(path).SetHeader("Accept", "application/json").Param("watch", "true").Stream(ctx)
		if err == nil {
			// 只需要知道有变化。一行是一个事件，可能很长，所以不用 Scanner
			for b := bufio.NewReader(r); ; {
				if _, err = b.ReadSlice('\n'); err != nil && !errors.Is(err, bufio.ErrBufferFull) {
					break
				}
				if err == nil {
					select {
					case kick <- struct{}{}:
					default:
					}
				}
			}
			r.Close()
		}
		sleep(ctx, time.Second)
	}
}

func (c *controller) reconcile(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	objs, bad, err := c.objects(ctx)
	if err != nil {
		return err
	}
	pl, err := c.c.CoreV1().Pods(c.NS).List(ctx, meta.ListOptions{LabelSelector: labelManaged + "=1"})
	if err != nil {
		return err
	}
	running := map[string]*core.Pod{}
	for i := range pl.Items {
		running[pl.Items[i].Name] = &pl.Items[i]
	}
	apps, byName := map[string]*spec.App{}, map[string]*object{}
	for _, o := range objs {
		byName[o.Name] = o
		if o.DeletionTimestamp == nil {
			apps[o.Name] = o.Spec.App
		}
	}
	// 先更新网络权限。失败时不能继续，也不能说已经按新的声明更新了
	if err := c.syncNetwork(ctx, apps, byName); err != nil {
		return err
	}
	var errs []error
	for _, o := range objs {
		if o.DeletionTimestamp != nil {
			continue
		}
		st, err := c.syncPod(ctx, o, running["app-"+o.Name])
		if err != nil {
			errs = append(errs, fmt.Errorf("%s：%w", o.Name, err))
			st.Message = err.Error()
		}
		errs = append(errs, c.report(ctx, o, st))
	}
	for o, why := range bad {
		errs = append(errs, c.report(ctx, o, objectStatus{Phase: "Invalid", Message: why.Error()}))
	}
	// 声明已经不在或不合法的应用，它的后台 Pod 也要停掉
	for name, p := range running {
		if app := p.Labels[labelApp]; p.Labels[labelService] != "" && apps[app] == nil {
			errs = append(errs, c.deletePod(ctx, name, p.UID))
		}
	}
	return errors.Join(errs...)
}

func (c *controller) report(ctx context.Context, o *object, st objectStatus) error {
	st.ObservedGeneration = o.Generation
	if o.Status == st {
		return nil
	}
	// 三个字段都写出来：合并时没写的字段会保留旧值
	b := encode(map[string]any{"status": map[string]any{"observedGeneration": st.ObservedGeneration, "phase": st.Phase, "message": st.Message}})
	_, err := c.raw(ctx, "PATCH", c.appPath(o.Name)+"/status", types.MergePatchType, b)
	return ignoreNotFound(err)
}

// syncNetwork 更新网络策略、ServiceAccount 和服务地址，删掉多余的。
func (c *controller) syncNetwork(ctx context.Context, apps map[string]*spec.App, objs map[string]*object) error {
	type item struct {
		path, name string
		obj        any
	}
	var items []item
	keep := map[string]bool{}
	add := func(base, name string, o any) {
		items = append(items, item{base + "/namespaces/" + c.NS + "/", name, o})
		keep[name] = true
	}
	for _, p := range c.policies(apps) { // 网络策略排在最前面
		p.TypeMeta = meta.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"}
		if o := objs[p.Labels[labelApp]]; o != nil {
			p.OwnerReferences = o.owns()
		}
		add("/apis/networking.k8s.io/v1", "networkpolicies/"+p.Name, p)
	}
	for _, name := range slices.Sorted(maps.Keys(apps)) {
		m := c.meta("app-"+name, name, "")
		m.OwnerReferences = objs[name].owns()
		add("/api/v1", "serviceaccounts/"+m.Name, &core.ServiceAccount{TypeMeta: meta.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}, ObjectMeta: m, AutomountServiceAccountToken: new(bool)})
	}
	for _, s := range c.services(apps) {
		add("/api/v1", "services/"+s.Name, s)
	}
	all := make([]any, len(items))
	for i, x := range items {
		all[i] = x.obj
	}
	h := digest(all)
	if h == c.network && time.Since(c.synced) < 30*time.Second {
		return nil
	}
	for _, x := range items {
		if _, err := c.apply(ctx, x.path+x.name, x.obj); err != nil {
			return err
		}
	}
	list := meta.ListOptions{LabelSelector: labelManaged + "=1"}
	nps, e1 := c.c.NetworkingV1().NetworkPolicies(c.NS).List(ctx, list)
	svcs, e2 := c.c.CoreV1().Services(c.NS).List(ctx, list)
	sas, e3 := c.c.CoreV1().ServiceAccounts(c.NS).List(ctx, list)
	if err := errors.Join(e1, e2, e3); err != nil {
		return err
	}
	var errs []error
	for _, x := range nps.Items {
		if !keep["networkpolicies/"+x.Name] {
			errs = append(errs, ignoreNotFound(c.c.NetworkingV1().NetworkPolicies(c.NS).Delete(ctx, x.Name, meta.DeleteOptions{})))
		}
	}
	for _, x := range svcs.Items {
		if !keep["services/"+x.Name] {
			errs = append(errs, ignoreNotFound(c.c.CoreV1().Services(c.NS).Delete(ctx, x.Name, meta.DeleteOptions{})))
		}
	}
	for _, x := range sas.Items {
		if !keep["serviceaccounts/"+x.Name] {
			errs = append(errs, ignoreNotFound(c.c.CoreV1().ServiceAccounts(c.NS).Delete(ctx, x.Name, meta.DeleteOptions{})))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	c.network, c.synced = h, time.Now()
	return nil
}

func (c *controller) deletePod(ctx context.Context, name string, uid types.UID) error {
	return ignoreNotFound(c.c.CoreV1().Pods(c.NS).Delete(ctx, name, meta.DeleteOptions{Preconditions: &meta.Preconditions{UID: &uid}}))
}

// syncPod 让后台运行的应用有且只有一个 Pod，内容和声明一致。maze run 在前台创建的 Pod 不归它管。
func (c *controller) syncPod(ctx context.Context, o *object, p *core.Pod) (objectStatus, error) {
	st := objectStatus{Phase: "Stopped"}
	if p != nil && p.Labels[labelService] == "" {
		return objectStatus{Phase: "Running", Message: "由 maze run 在前台运行"}, nil
	}
	if !o.Spec.Running {
		delete(c.retry, o.Name)
		if p != nil && p.DeletionTimestamp == nil {
			return objectStatus{Phase: "Stopping"}, c.deletePod(ctx, p.Name, p.UID)
		}
		return st, nil
	}
	ips, err := c.targets(ctx, o.Spec.App)
	if err != nil {
		return st, err
	}
	want := c.appPod(o, &o.Spec.Declaration, ips, runAs{service: true})
	st.Phase = "Starting"
	switch {
	case p == nil:
		if t, ok := c.retry[o.Name]; ok && time.Now().Before(t) {
			return objectStatus{Phase: "Failed", Message: "稍后重试"}, nil
		}
		delete(c.retry, o.Name)
		_, err := c.c.CoreV1().Pods(c.NS).Create(ctx, want, meta.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			err = nil // 列出 Pod 之后才有的，下一轮再看
		}
		return st, err
	case p.DeletionTimestamp != nil: // 等它退出、数据卸载完
		return st, nil
	case p.Annotations[annotTemplate] != want.Annotations[annotTemplate]: // 声明变了
		return st, c.deletePod(ctx, p.Name, p.UID)
	case p.Status.Phase == core.PodFailed || p.Status.Phase == core.PodSucceeded: // 应用退出由 k8s 重启，这里是被驱逐之类
		c.retry[o.Name] = time.Now().Add(10 * time.Second)
		return objectStatus{Phase: "Failed", Message: p.Status.Reason + " " + p.Status.Message}, c.deletePod(ctx, p.Name, p.UID)
	}
	if s := status(p.Status.ContainerStatuses, "app"); s != nil {
		if s.State.Running != nil {
			st.Phase = "Running"
		} else if w := s.State.Waiting; w != nil && w.Reason == "CrashLoopBackOff" {
			st = objectStatus{Phase: "Failed", Message: "反复退出，k8s 会继续重启它"}
		}
	}
	return st, nil
}
