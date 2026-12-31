package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"maze/internal/layer"
	"maze/internal/spec"
	"maze/internal/store"

	"github.com/go-logr/logr"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

// K3s 在单节点的 k3s 上运行应用。集群里有三个部分：
//
//   - 应用的 Pod：没有任何特权。先由 init 容器确认网络隔离已生效，再启动应用
//   - 驱动（maze-csi）：把应用声明过的内容挂载给它的 Pod，只有它有特权
//   - 控制器：按声明更新网络权限，让后台应用保持运行
//
// 应用之间的一次连接经过两个转发器，它们分别在两个应用的 Pod 里，两端的应用都以为对方就在本机：
//
//	web → 127.0.0.1:5432（web 的转发器）→ Service db:5432 → db 的转发器 → 127.0.0.1:5432 → db
type K3s struct {
	cluster
	s *store.Store
}

func NewK3s(s *store.Store, kubeconfig string) (*K3s, error) {
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("读取 kubeconfig：%w", err)
	}
	cfg.QPS, cfg.Burst = 100, 200
	cfg.WarningHandler = rest.NoWarnings{}
	klog.SetLogger(logr.Discard()) // client-go 的内部日志不要混进应用的输出，错误都会正常返回
	c, err := kubernetes.NewForConfig(cfg)
	return &K3s{cluster{Site{NS: scope(s), UID: int64(os.Getuid()), GID: int64(os.Getgid())}, c, cfg}, s}, err
}

func offline(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("访问 k3s 失败：%w\n如果 k3s 已经删除，用 maze runtime docker --force 换回 Docker；只是没启动的话，先启动它", err)
}

// Verify 检查集群能不能用。只在选择运行方式时调用。
func (k *K3s) Verify() error {
	ctx, cancel := timeout(10 * time.Second)
	defer cancel()
	v, err := k.c.Discovery().ServerVersion()
	if err != nil {
		return offline(err)
	}
	if n, _ := strconv.Atoi(strings.TrimRight(v.Minor, "+")); v.Major == "1" && n < 36 {
		return fmt.Errorf("需要 Kubernetes 1.36 或更新，现在是 %s", v.GitVersion)
	}
	nodes, err := k.c.CoreV1().Nodes().List(ctx, meta.ListOptions{})
	if err != nil {
		return offline(err)
	}
	if len(nodes.Items) != 1 { // 应用要用到本机的目录，不能调度到别的机器
		return fmt.Errorf("原型只支持单节点，现在有 %d 个节点", len(nodes.Items))
	}
	return nil
}

func (k *K3s) Check(a *spec.App) (notes []string, err error) {
	if a.Limits.Pids > 0 {
		return nil, errors.New("k3s 不能按应用限制进程数，请去掉 limits.pids，改用 kubelet 的 pod-max-pids")
	}
	for _, c := range a.Connect {
		t, err := k.s.App(c.App)
		if errors.Is(err, os.ErrNotExist) {
			notes = append(notes, fmt.Sprintf("还没有应用 %s，连接 %s:%d 暂时不通", c.App, c.App, c.Port))
		} else if err != nil {
			return nil, err
		} else if !slices.Contains(t.Listen, c.Port) {
			notes = append(notes, fmt.Sprintf("%s 没有声明 listen %d，连接暂时不通", c.App, c.Port))
		}
	}
	return notes, nil
}

// Sync 把磁盘上的声明写进集群，等控制器按它更新完网络权限。
func (k *K3s) Sync() error {
	names, err := k.s.Names("App")
	if err != nil {
		return err
	}
	want := map[string]*Declaration{}
	for _, n := range names {
		if want[n], err = Declare(k.s, n); err != nil {
			return fmt.Errorf("App/%s：%w", n, err)
		}
	}
	ctx, cancel := timeout(60 * time.Second)
	defer cancel()
	if err := k.deploy(ctx); err != nil {
		return offline(err)
	}
	for _, n := range names {
		o := map[string]any{"apiVersion": apiVersion, "kind": "App", "metadata": map[string]any{"name": n, "labels": map[string]string{labelManaged: "1"}}, "spec": want[n]}
		for { // 第一次部署时，API 要过一会儿才认得这种对象
			_, err := k.apply(ctx, k.appPath(n), o)
			if err == nil {
				break
			}
			if !apierrors.IsNotFound(err) || sleep(ctx, 100*time.Millisecond) != nil {
				return offline(err)
			}
		}
	}
	good, bad, err := k.objects(ctx)
	if len(names) == 0 && apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return offline(err)
	}
	for o := range bad {
		good = append(good, o)
	}
	for _, o := range good {
		if want[o.Name] == nil { // 已经卸载的应用
			if _, err := k.raw(ctx, "DELETE", k.appPath(o.Name), "", nil); ignoreNotFound(err) != nil {
				return offline(err)
			}
		}
	}
	return k.settled(ctx, names...)
}

// settled 等控制器处理完这些应用当前的声明。
func (k *K3s) settled(ctx context.Context, names ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, n := range names {
		for {
			o, err := k.object(ctx, n)
			if err == nil && o.Status.ObservedGeneration >= o.Generation {
				break
			}
			if err != nil && ctx.Err() == nil {
				return offline(err)
			}
			if sleep(ctx, 50*time.Millisecond) != nil {
				t, cancel := timeout(5 * time.Second)
				defer cancel()
				return fmt.Errorf("控制器没有更新网络权限：%s\n详情：kubectl -n %s logs deploy/controller", k.podTrouble(t, "controller"), k.System())
			}
		}
	}
	return nil
}

// ---------- 运行 ----------

func (k *K3s) Start(app string, argv []string, tty bool, unlock func()) (func() (int, error), error) {
	d, err := Declare(k.s, app)
	if err != nil {
		return nil, err
	}
	if _, err := k.Check(d.App); err != nil {
		return nil, err
	}
	if err := k.Sync(); err != nil {
		return nil, err
	}
	ctx, cancel := timeout(10 * time.Second)
	defer cancel()
	o, err := k.object(ctx, app)
	if err != nil {
		return nil, offline(err)
	}
	ips, err := k.targets(ctx, d.App)
	if err != nil {
		return nil, offline(err)
	}
	pod := k.appPod(o, d, ips, runAs{argv: argv, tty: tty})
	return func() (code int, err error) {
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		defer cancel()
		if _, err := k.c.CoreV1().Pods(k.NS).Create(ctx, pod, meta.CreateOptions{}); err != nil {
			return 1, offline(err)
		}
		unlock() // 别的命令现在能看到这个 Pod，知道应用在运行。应用锁交给驱动，它要拿到锁才会挂载
		defer func() {
			if e := k.clean(app); e != nil {
				err = errors.Join(err, fmt.Errorf("清理 %s：%w", app, e))
			}
		}()
		code, err = k.runApp(ctx, pod.Name, tty)
		if ctx.Err() != nil { // 用户按了 Ctrl-C
			return 130, nil
		}
		return code, err
	}, nil
}

// Up 让应用在后台运行，等它启动。
func (k *K3s) Up(app string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	if err := k.setRunning(ctx, app, true); err != nil {
		return offline(err)
	}
	err := k.settled(ctx, app)
	if err == nil {
		err = k.steady(ctx, app)
	}
	if err != nil { // 启动不了就不要留着它反复重试
		return errors.Join(err, k.Stop(app))
	}
	return nil
}

// steady 等后台应用启动，并且没有马上退出。
func (k *K3s) steady(ctx context.Context, app string) error {
	if _, err := k.waitFor(ctx, "app-"+app); err != nil {
		return err
	}
	for range 10 {
		p, err := k.c.CoreV1().Pods(k.NS).Get(ctx, "app-"+app, meta.GetOptions{})
		if err != nil {
			return offline(err)
		}
		if st := status(p.Status.ContainerStatuses, "app"); st != nil && (st.RestartCount > 0 || st.State.Running == nil) {
			b, _ := k.logs(p.Name, core.PodLogOptions{Container: "app", Previous: st.RestartCount > 0}).DoRaw(ctx)
			return fmt.Errorf("%s 启动后马上退出了。后台应用应当一直运行，只运行一次请用 maze run\n%s", app, strings.TrimSpace(string(b)))
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

// Logs 输出后台应用的日志。
func (k *K3s) Logs(app string, follow bool) error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	r, err := k.logs("app-"+app, core.PodLogOptions{Container: "app", Follow: follow}).Stream(ctx)
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%s 没有在运行。停止之后日志不会保留", app)
	}
	if err != nil {
		return offline(err)
	}
	defer r.Close()
	if _, err = io.Copy(os.Stdout, r); ctx.Err() != nil {
		return nil
	}
	return err
}

func (k *K3s) logs(pod string, o core.PodLogOptions) *rest.Request {
	return k.c.CoreV1().Pods(k.NS).GetLogs(pod, &o)
}

func (k *K3s) runApp(ctx context.Context, name string, tty bool) (int, error) {
	p, err := k.waitFor(ctx, name)
	if err != nil {
		return 1, err
	}
	k.remindBig(p.Labels[labelApp])
	if tty {
		err = k.terminal(ctx, p.Name)
	} else {
		err = k.pipe(ctx, p.Name)
	}
	if err != nil {
		return 1, err
	}
	for { // 输出结束和状态更新之间有一点延迟
		p, err := k.c.CoreV1().Pods(k.NS).Get(ctx, p.Name, meta.GetOptions{})
		if apierrors.IsNotFound(err) || (err == nil && p.DeletionTimestamp != nil) {
			return 137, errors.New("应用被停止了")
		}
		if err != nil {
			return 1, offline(err)
		}
		if st := status(p.Status.ContainerStatuses, "app"); st != nil && st.State.Terminated != nil {
			t := st.State.Terminated
			if t.Reason != "Completed" && t.Reason != "Error" { // 例如 OOMKilled、StartError
				fmt.Fprintf(os.Stderr, "应用异常退出：%s %s\n", t.Reason, t.Message)
			}
			return int(t.ExitCode), nil
		}
		if p.Status.Phase == core.PodFailed { // 例如 /tmp 超出上限而被驱逐
			return 1, fmt.Errorf("应用被终止：%s %s", p.Status.Reason, p.Status.Message)
		}
		if err := sleep(ctx, 50*time.Millisecond); err != nil {
			return 1, err
		}
	}
}

var hopeless = strings.Fields(`ErrImagePull ImagePullBackOff InvalidImageName CreateContainerConfigError CreateContainerError ErrImageNeverPull RunContainerError`)

// waitFor 等到应用开始运行（或已经结束）。
func (k *K3s) waitFor(ctx context.Context, name string) (*core.Pod, error) {
	api := k.c.CoreV1().Pods(k.NS)
	shown, look := map[string]bool{}, time.Now().Add(500*time.Millisecond)
	for born := time.Now(); ; {
		p, err := api.Get(ctx, name, meta.GetOptions{})
		if apierrors.IsNotFound(err) && time.Since(born) < 5*time.Second && len(shown) == 0 { // 控制器还没来得及创建
			if err := sleep(ctx, 50*time.Millisecond); err != nil {
				return nil, err
			}
			continue
		}
		if apierrors.IsNotFound(err) || err == nil && p.DeletionTimestamp != nil {
			return nil, errors.New("应用在启动时被停止了")
		} else if err != nil {
			return nil, offline(err)
		}
		shown[""] = true // 见过它了，之后再消失就是被停止
		for _, st := range append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...) {
			if t := st.State.Terminated; t != nil && t.ExitCode != 0 && st.Name != "app" {
				b, _ := k.logs(name, core.PodLogOptions{Container: st.Name}).DoRaw(ctx)
				return nil, fmt.Errorf("启动失败：%s%s", b, t.Message)
			}
			if w := st.State.Waiting; w != nil && slices.Contains(hopeless, w.Reason) {
				return nil, fmt.Errorf("启动失败：%s %s", w.Reason, w.Message)
			}
			if st.Name == "app" && (st.State.Running != nil || st.State.Terminated != nil) {
				return p, nil
			}
		}
		if p.Status.Phase == core.PodFailed {
			return nil, fmt.Errorf("启动失败：%s %s", p.Status.Reason, p.Status.Message)
		}
		if time.Now().After(look) { // 看看有没有出错。拉取大镜像可能要很久，所以不设上限
			look = time.Now().Add(500 * time.Millisecond)
			failed, err := k.warnings(ctx, p, shown, time.Since(born) > 3*time.Second)
			if err != nil {
				return nil, err
			}
			if failed != "" {
				return nil, errors.New("启动失败：" + failed)
			}
		}
		if err := sleep(ctx, 50*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

// 驱动给出的原因。Unavailable 之类是暂时的，kubelet 会重试；其余的重试也没有用。
var refusal = regexp.MustCompile(`(?s)rpc error: code = (\w+) desc = (.*)`)

// warnings 查看 Pod 的警告事件。容器建不起来（例如拉不到镜像）或驱动拒绝挂载时返回原因：
// Pod 状态里要十几秒后才有，或者根本没有。其他警告可能会自己好，等久了才显示给用户。
func (k *K3s) warnings(ctx context.Context, p *core.Pod, shown map[string]bool, late bool) (failed string, err error) {
	es, err := k.c.CoreV1().Events(k.NS).List(ctx, meta.ListOptions{FieldSelector: "type=Warning,involvedObject.name=" + p.Name})
	if err != nil {
		return "", offline(err)
	}
	for _, e := range es.Items {
		if e.InvolvedObject.UID != p.UID || shown[e.Message] {
			continue
		}
		if m := refusal.FindStringSubmatch(e.Message); m != nil && e.Reason == "FailedMount" {
			if !slices.Contains([]string{"Unavailable", "DeadlineExceeded", "Canceled", "Aborted"}, m[1]) {
				return m[2], nil
			}
		}
		if e.Reason == "Failed" {
			if len(e.Message) > len(failed) { // 同一次失败有详细和简略两条
				failed = e.Message
			}
		} else if late {
			shown[e.Message] = true
			fmt.Fprintf(os.Stderr, "还在等待：%s %s\n", e.Reason, e.Message)
		}
	}
	return failed, nil
}

// remindBig 提醒用户缩小挂载范围。清单由驱动那边准备，文件数只能现在才知道。
func (k *K3s) remindBig(app string) {
	ls, _ := layer.All(k.s, app)
	for _, l := range ls {
		if m, err := l.Manifest(); err == nil && len(m) > layer.Big {
			fmt.Fprintf(os.Stderr, "注意：%s 有 %d 个文件，建议用 subPath 只挂需要的部分\n", l.Dir, len(m))
		}
	}
}

// alive 判断应用的进程是否还在。刚退出时状态会晚一点更新，所以多看几次。
func (k *K3s) alive(ctx context.Context, pod string) bool {
	for range 20 {
		p, err := k.c.CoreV1().Pods(k.NS).Get(ctx, pod, meta.GetOptions{})
		if err != nil || p.DeletionTimestamp != nil {
			return false
		}
		if st := status(p.Status.ContainerStatuses, "app"); st == nil || st.State.Running == nil {
			return false
		}
		if sleep(ctx, 100*time.Millisecond) != nil {
			return false
		}
	}
	return true
}

// pipe 转发非终端的输入输出。输出取自日志，它从应用的第一个字节开始；attach 会漏掉连上之前的内容。
func (k *K3s) pipe(ctx context.Context, pod string) error {
	go func() {
		if err := k.attach(ctx, pod, os.Stdin, nil, false, nil); err != nil && ctx.Err() == nil {
			if k.alive(ctx, pod) { // 应用没读完输入就退出，不算错误
				fmt.Fprintln(os.Stderr, "注意：无法把输入传给应用："+err.Error())
			}
		}
	}()
	// 应用没有输出时，日志请求会一直不返回，所以两路要各自等待
	follow := func(stream *string, w io.Writer) error {
		r, err := k.logs(pod, core.PodLogOptions{Container: "app", Follow: true, Stream: stream}).Stream(ctx)
		if err != nil {
			return err
		}
		defer r.Close()
		_, err = io.Copy(w, r)
		return err
	}
	unsupported := func(err error) bool { return apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) }
	done := make(chan error, 1)
	go func() {
		err := follow(ptr("Stderr"), os.Stderr)
		if unsupported(err) {
			err = nil
		}
		done <- err
	}()
	err := follow(ptr("Stdout"), os.Stdout)
	if unsupported(err) { // 集群没有打开 PodLogsQuerySplitStreams，两路输出只能合在一起
		err = follow(nil, os.Stdout)
	}
	return errors.Join(err, <-done)
}

// ---------- 停止 ----------

func (k *K3s) Running(app string) (bool, error) {
	ctx, cancel := timeout(10 * time.Second)
	defer cancel()
	_, err := k.c.CoreV1().Pods(k.NS).Get(ctx, "app-"+app, meta.GetOptions{})
	if err == nil {
		return true, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, offline(err)
	}
	return k.Service(app)
}

// Service 判断应用是否设为在后台运行。
func (k *K3s) Service(app string) (bool, error) {
	ctx, cancel := timeout(10 * time.Second)
	defer cancel()
	o, err := k.object(ctx, app)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, offline(err)
	}
	return o.Spec.Running, nil
}

func (k *K3s) Stop(app string) error {
	on, err := k.Service(app)
	if err != nil {
		return err
	}
	if on {
		ctx, cancel := timeout(40 * time.Second)
		defer cancel()
		if err := k.setRunning(ctx, app, false); ignoreNotFound(err) != nil {
			return offline(err)
		}
		if err := k.settled(ctx, app); err != nil { // 之后控制器不会再创建它的 Pod
			return err
		}
	}
	// 别人也可能用这个应用的身份建过 Pod，它们会占着应用锁，所以要一起停掉
	ctx, cancel := timeout(60 * time.Second)
	defer cancel()
	l, err := k.c.CoreV1().Pods(k.NS).List(ctx, meta.ListOptions{FieldSelector: "spec.serviceAccountName=app-" + app})
	if err != nil {
		return offline(err)
	}
	for _, p := range l.Items {
		if err := k.remove(ctx, p.Name); err != nil {
			return err
		}
	}
	return k.clean(app)
}

// clean 删除应用的 Pod，等驱动卸载完数据。
func (k *K3s) clean(app string) error {
	ctx, cancel := timeout(60 * time.Second)
	defer cancel()
	if err := k.remove(ctx, "app-"+app); err != nil {
		return err
	}
	for {
		un, err := k.s.LockApp(app)
		if err == nil {
			un()
			return nil
		}
		if sleep(ctx, 20*time.Millisecond) != nil {
			return fmt.Errorf("%s 已经退出，但数据还没有卸载：%w", app, err)
		}
	}
}

func (k *K3s) remove(ctx context.Context, name string) error {
	api := k.c.CoreV1().Pods(k.NS)
	for asked := false; ; {
		p, err := api.Get(ctx, name, meta.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return offline(err)
		}
		if finished(p) {
			// 进程都已结束，不用再等 k8s 走完删除流程（要 2 秒左右）
			err = api.Delete(ctx, name, meta.DeleteOptions{GracePeriodSeconds: new(int64), Preconditions: &meta.Preconditions{UID: &p.UID}})
		} else if !asked {
			asked = true
			err = api.Delete(ctx, name, meta.DeleteOptions{})
		}
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return offline(err)
		}
		if err := sleep(ctx, 50*time.Millisecond); err != nil {
			return fmt.Errorf("%s 迟迟没有退出：%w", name, err)
		}
	}
}

// finished 判断应用是否启动过、并且现在没有任何容器在运行。
func finished(p *core.Pod) bool {
	for _, st := range append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...) {
		if st.State.Terminated == nil {
			return false
		}
	}
	return len(p.Status.ContainerStatuses) == 1
}

// Leave 删除这套 maze 在集群里的全部内容。先停应用再停驱动：卸载要靠驱动。
// App 这种对象的定义留着，别的 maze 目录可能也在用。
func (k *K3s) Leave() error {
	ctx, cancel := timeout(90 * time.Second)
	defer cancel()
	both := []string{k.NS, k.System()}
	for _, ns := range both {
		if err := k.empty(ctx, ns); err != nil {
			return offline(err)
		}
	}
	// 已经没有东西在运行了，剩下的由 k8s 在后台删完，要十秒左右。马上又换回来的话，namespace 会等它
	for _, ns := range both {
		if err := ignoreNotFound(k.c.CoreV1().Namespaces().Delete(ctx, ns, meta.DeleteOptions{})); err != nil {
			return offline(err)
		}
	}
	return offline(ignoreNotFound(k.c.StorageV1().CSIDrivers().Delete(ctx, k.Driver(), meta.DeleteOptions{})))
}

// empty 停掉命名空间里的全部 Pod。
func (k *K3s) empty(ctx context.Context, ns string) error {
	one := meta.DeleteOptions{PropagationPolicy: ptr(meta.DeletePropagationBackground)}
	_, err := k.raw(ctx, "DELETE", k.appPath(""), "", nil)
	if err := errors.Join(ignoreNotFound(err),
		ignoreNotFound(k.c.AppsV1().DaemonSets(ns).Delete(ctx, "driver", one)),
		ignoreNotFound(k.c.AppsV1().Deployments(ns).Delete(ctx, "controller", one)),
		k.c.CoreV1().Pods(ns).DeleteCollection(ctx, meta.DeleteOptions{}, meta.ListOptions{})); err != nil {
		return err
	}
	for {
		l, err := k.c.CoreV1().Pods(ns).List(ctx, meta.ListOptions{})
		if err != nil || len(l.Items) == 0 {
			return err
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
}
