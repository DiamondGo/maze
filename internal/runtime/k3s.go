package runtime

import (
	"bufio"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"maze/internal/fsx"
	"maze/internal/nodeapi"
	"maze/internal/spec"
	"maze/internal/store"

	"github.com/go-logr/logr"
	core "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

const (
	labelApp     = "maze.app"
	labelRole    = "maze.role" // app 或 helper
	labelManaged = "maze.managed"

	helperPort = 4000
	// 转发器接收别的应用连接的端口从这里开始。它在系统自动分配的范围（到 60999）之外，也很少有程序使用
	forwardPort = 61000
	// k3s 自带这个镜像，不用另外拉取。这里只用它提供一个空的文件系统，实际运行的是挂进去的 maze-node
	helperImage = "rancher/mirrored-pause:3.10.2"
	// 节点上放 overlay 挂载点的地方。不放在数据目录里，免得清理数据时误删挂载里的内容
	nodeMounts = "/run/maze"
)

// K3s 在单节点的 k3s 上运行应用。每次运行有两个 Pod：
//
//   - helper：挂载 overlay（只有它有特权），并充当网络隔离的探测目标
//   - app：应用本身，没有任何特权。先由 init 容器确认网络隔离已生效，再启动应用
//
// 应用之间的一次连接经过两个转发器，它们分别在两个应用的 Pod 里，两端的应用都以为对方就在本机：
//
//	web → 127.0.0.1:5432（web 的转发器）→ Service db:5432 → db 的转发器 → 127.0.0.1:5432 → db
type K3s struct {
	s   *store.Store
	c   *kubernetes.Clientset
	cfg *rest.Config
	ns  string // 每个 maze 目录一个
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
	return &K3s{s, c, cfg, scope(s)}, err
}

func timeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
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

// ---------- 网络权限 ----------

func (k *K3s) meta(name, app, role string) meta.ObjectMeta {
	return meta.ObjectMeta{Name: name, Namespace: k.ns, Labels: map[string]string{labelManaged: "1", labelApp: app, labelRole: role}}
}

func pods(sel map[string]string) *meta.LabelSelector { return &meta.LabelSelector{MatchLabels: sel} }

func appPods(app string) *meta.LabelSelector {
	return pods(map[string]string{labelApp: app, labelRole: "app"})
}

func ports(proto core.Protocol, ns ...int) (out []netv1.NetworkPolicyPort) {
	for _, n := range ns {
		p := intstr.FromInt(n)
		out = append(out, netv1.NetworkPolicyPort{Protocol: &proto, Port: &p})
	}
	return
}

// portName 是应用的 port 端口对外的名字，指向转发器实际监听的端口。
// 后者在 Pod 启动时就固定了，所以 Service 和网络策略都用名字：每个 Pod 各自解析，修改声明也不会错位。
func portName(port int) string { return fmt.Sprint("p", port) }

func forwarded(port int) []netv1.NetworkPolicyPort {
	return []netv1.NetworkPolicyPort{{Protocol: ptr(core.ProtocolTCP), Port: ptr(intstr.FromString(portName(port)))}}
}

// private 是 internet: any 也不能访问的地址：本机、局域网、集群内部、链路本地（含云主机的元数据服务）。
var private = strings.Fields(`0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12
	192.0.0.0/24 192.168.0.0/16 198.18.0.0/15 224.0.0.0/4 240.0.0.0/4`)

// policies 把全部应用的声明翻译成网络策略。连接要双方都声明：一方 connect，另一方 listen。
func (k *K3s) policies(apps map[string]*spec.App) []*netv1.NetworkPolicy {
	both := []netv1.PolicyType{netv1.PolicyTypeIngress, netv1.PolicyTypeEgress}
	out := []*netv1.NetworkPolicy{
		{ObjectMeta: k.meta("default-deny", "", ""), Spec: netv1.NetworkPolicySpec{PolicyTypes: both}},
		// 谁都可以连 helper，这样连不上时就能确定是自己的出口已被限制
		{ObjectMeta: k.meta("helper", "", ""), Spec: netv1.NetworkPolicySpec{
			PodSelector: *pods(map[string]string{labelRole: "helper"}), PolicyTypes: both,
			Ingress: []netv1.NetworkPolicyIngressRule{{Ports: ports(core.ProtocolTCP, helperPort)}}}},
	}
	for _, name := range slices.Sorted(maps.Keys(apps)) {
		a := apps[name]
		p := &netv1.NetworkPolicy{ObjectMeta: k.meta("app-"+name, name, ""), Spec: netv1.NetworkPolicySpec{PodSelector: *appPods(name), PolicyTypes: both}}
		for _, c := range a.Connect {
			if t := apps[c.App]; t != nil && slices.Contains(t.Listen, c.Port) {
				p.Spec.Egress = append(p.Spec.Egress, netv1.NetworkPolicyEgressRule{
					To: []netv1.NetworkPolicyPeer{{PodSelector: appPods(c.App)}}, Ports: forwarded(c.Port)})
			}
		}
		for _, from := range slices.Sorted(maps.Keys(apps)) {
			for _, c := range apps[from].Connect {
				if c.App == name && slices.Contains(a.Listen, c.Port) {
					p.Spec.Ingress = append(p.Spec.Ingress, netv1.NetworkPolicyIngressRule{
						From: []netv1.NetworkPolicyPeer{{PodSelector: appPods(from)}}, Ports: forwarded(c.Port)})
				}
			}
		}
		if a.Internet == "any" {
			p.Spec.Egress = append(p.Spec.Egress,
				netv1.NetworkPolicyEgressRule{To: []netv1.NetworkPolicyPeer{{IPBlock: &netv1.IPBlock{CIDR: "0.0.0.0/0", Except: private}}}},
				// 域名服务器通常在局域网里，只放行 53 端口
				netv1.NetworkPolicyEgressRule{Ports: append(ports(core.ProtocolUDP, 53), ports(core.ProtocolTCP, 53)...)})
		}
		out = append(out, p)
	}
	return out
}

// services 给每个被连接的应用一个固定地址，即使它还没有安装：这样先启动哪一个、中途重装哪一个都没关系。
func (k *K3s) services(apps map[string]*spec.App) (out []*core.Service) {
	want := map[string][]int{}
	for _, a := range apps {
		for _, c := range a.Connect {
			if !slices.Contains(want[c.App], c.Port) {
				want[c.App] = append(want[c.App], c.Port)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		svc := &core.Service{TypeMeta: meta.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: k.meta("app-"+name, name, ""),
			Spec: core.ServiceSpec{Selector: appPods(name).MatchLabels}}
		for _, p := range slices.Sorted(slices.Values(want[name])) {
			svc.Spec.Ports = append(svc.Spec.Ports, core.ServicePort{Name: portName(p), Port: int32(p), TargetPort: intstr.FromString(portName(p)), Protocol: core.ProtocolTCP})
		}
		out = append(out, svc)
	}
	return out
}

func (k *K3s) apps() (map[string]*spec.App, error) {
	names, err := k.s.Names("App")
	if err != nil {
		return nil, err
	}
	out := map[string]*spec.App{}
	for _, n := range names {
		if out[n], err = k.s.App(n); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (k *K3s) Sync() error {
	apps, err := k.apps()
	if err != nil {
		return err
	}
	ctx, cancel := timeout(20 * time.Second)
	defer cancel()
	cv, force := k.c.CoreV1(), true
	opt := meta.PatchOptions{FieldManager: "maze", Force: &force}
	// Namespace 可能正在删除（刚切换过运行方式），这时等它删完
	for {
		ns := &core.Namespace{TypeMeta: meta.TypeMeta{APIVersion: "v1", Kind: "Namespace"}, ObjectMeta: meta.ObjectMeta{Name: k.ns, Labels: map[string]string{labelManaged: "1"}}}
		got, err := cv.Namespaces().Patch(ctx, k.ns, types.ApplyPatchType, encode(ns), opt)
		if err != nil {
			return offline(err)
		}
		if got.DeletionTimestamp == nil {
			break
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return fmt.Errorf("旧的命名空间 %s 还没删完", k.ns)
		}
	}
	// 先更新策略，再更新其他对象
	keep := map[string]bool{}
	for _, p := range k.policies(apps) {
		p.TypeMeta = meta.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"}
		keep[p.Name] = true
		if _, err := k.c.NetworkingV1().NetworkPolicies(k.ns).Patch(ctx, p.Name, types.ApplyPatchType, encode(p), opt); err != nil {
			return offline(err)
		}
	}
	for name := range apps {
		sa := &core.ServiceAccount{TypeMeta: meta.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}, ObjectMeta: k.meta("app-"+name, name, ""), AutomountServiceAccountToken: new(bool)}
		if _, err := cv.ServiceAccounts(k.ns).Patch(ctx, sa.Name, types.ApplyPatchType, encode(sa), opt); err != nil {
			return offline(err)
		}
	}
	for _, svc := range k.services(apps) {
		keep["svc/"+svc.Name] = true
		if _, err := cv.Services(k.ns).Patch(ctx, svc.Name, types.ApplyPatchType, encode(svc), opt); err != nil {
			return offline(err)
		}
	}
	// 清理已卸载的应用
	list := meta.ListOptions{LabelSelector: labelManaged + "=1"}
	nps, e1 := k.c.NetworkingV1().NetworkPolicies(k.ns).List(ctx, list)
	svcs, e2 := cv.Services(k.ns).List(ctx, list)
	sas, e3 := cv.ServiceAccounts(k.ns).List(ctx, list)
	if err := errors.Join(e1, e2, e3); err != nil {
		return offline(err)
	}
	for _, x := range nps.Items {
		if !keep[x.Name] {
			err = errors.Join(err, k.c.NetworkingV1().NetworkPolicies(k.ns).Delete(ctx, x.Name, meta.DeleteOptions{}))
		}
	}
	for _, x := range svcs.Items {
		if !keep["svc/"+x.Name] {
			err = errors.Join(err, cv.Services(k.ns).Delete(ctx, x.Name, meta.DeleteOptions{}))
		}
	}
	for _, x := range sas.Items {
		if apps[x.Labels[labelApp]] == nil {
			err = errors.Join(err, cv.ServiceAccounts(k.ns).Delete(ctx, x.Name, meta.DeleteOptions{}))
		}
	}
	return offline(err)
}

func encode(o runtime.Object) []byte {
	b, err := json.Marshal(o)
	if err != nil {
		panic(err) // 对象都是上面刚建的
	}
	return b
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// ---------- Pod ----------

func ptr[T any](v T) *T { return &v }

// locked 是没有任何特权的安全设置。
func locked() *core.SecurityContext {
	return &core.SecurityContext{ReadOnlyRootFilesystem: ptr(true), AllowPrivilegeEscalation: ptr(false), Privileged: ptr(false),
		Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}}}
}

func size(mem int64, milli int64) core.ResourceList {
	return core.ResourceList{core.ResourceMemory: *resource.NewQuantity(mem, resource.BinarySI), core.ResourceCPU: *resource.NewMilliQuantity(milli, resource.DecimalSI)}
}

func hostPath(name, path string, t core.HostPathType) core.Volume {
	return core.Volume{Name: name, VolumeSource: core.VolumeSource{HostPath: &core.HostPathVolumeSource{Path: path, Type: &t}}}
}

// base 是两个 Pod 共同的部分。
func (k *K3s) base(app, role, node string) *core.Pod {
	uid, gid := int64(os.Getuid()), int64(os.Getgid())
	return &core.Pod{ObjectMeta: k.meta(role+"-"+app, app, role), Spec: core.PodSpec{
		RestartPolicy: core.RestartPolicyNever, ServiceAccountName: "app-" + app, AutomountServiceAccountToken: ptr(false),
		EnableServiceLinks: ptr(false), // 否则环境变量里会出现别的应用的名字和地址
		SecurityContext: &core.PodSecurityContext{RunAsUser: &uid, RunAsGroup: &gid, RunAsNonRoot: ptr(true),
			SeccompProfile: &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault}},
		DNSPolicy: core.DNSNone, DNSConfig: &core.PodDNSConfig{Nameservers: []string{"127.0.0.1"}},
		TerminationGracePeriodSeconds: ptr(int64(10)),
		Volumes:                       []core.Volume{hostPath("node", node, core.HostPathFile)},
	}}
}

func nodeContainer(name string, args ...string) core.Container {
	return core.Container{Name: name, Image: helperImage, ImagePullPolicy: core.PullIfNotPresent, Command: append([]string{"/maze-node"}, args...),
		SecurityContext: locked(), Resources: core.ResourceRequirements{Limits: size(64<<20, 500), Requests: size(16<<20, 10)},
		VolumeMounts: []core.VolumeMount{{Name: "node", MountPath: "/maze-node", ReadOnly: true}}}
}

func (k *K3s) helperPod(app, node string, mounts []Mount) *core.Pod {
	p := k.base(app, "helper", node)
	h := nodeapi.Helper{Port: helperPort}
	var vm []core.VolumeMount
	for i, m := range mounts {
		if m.Layer == nil {
			continue
		}
		lower, up := fmt.Sprintf("/lower/%d", i), fmt.Sprintf("/layer/%d", i)
		h.Mounts = append(h.Mounts, nodeapi.Overlay{Lower: lower, Upper: up + "/upper", Work: up + "/work", At: k.nodeMount(app, i)})
		p.Spec.Volumes = append(p.Spec.Volumes, hostPath(fmt.Sprint("lower", i), m.Src, core.HostPathDirectory), hostPath(fmt.Sprint("layer", i), m.Layer.Base, core.HostPathDirectory))
		vm = append(vm, core.VolumeMount{Name: fmt.Sprint("lower", i), MountPath: lower, ReadOnly: true, RecursiveReadOnly: ptr(core.RecursiveReadOnlyEnabled)},
			core.VolumeMount{Name: fmt.Sprint("layer", i), MountPath: up})
	}
	c := nodeContainer("helper", "helper", string(encodeJSON(h)))
	c.TerminationMessagePolicy = core.TerminationMessageFallbackToLogsOnError
	if len(h.Mounts) > 0 { // 挂载 overlay 需要特权。没有 overlay 时 helper 也没有特权
		c.SecurityContext = &core.SecurityContext{Privileged: ptr(true), ReadOnlyRootFilesystem: ptr(true), RunAsUser: ptr(int64(0)), RunAsGroup: ptr(int64(0)), RunAsNonRoot: ptr(false)}
		p.Spec.Volumes = append(p.Spec.Volumes, hostPath("run", nodeMounts, core.HostPathDirectoryOrCreate))
		vm = append(vm, core.VolumeMount{Name: "run", MountPath: nodeMounts, MountPropagation: ptr(core.MountPropagationBidirectional)})
	}
	c.VolumeMounts = append(c.VolumeMounts, vm...)
	p.Spec.Containers = []core.Container{c}
	return p
}

func encodeJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func (k *K3s) nodeMount(app string, i int) string {
	return filepath.Join(nodeMounts, k.ns, app, fmt.Sprint(i))
}

// forwards 决定应用的转发器怎么转发。ips 是所连接的应用的 Service 地址。
func forwards(a *spec.App, ips map[string]string) (f nodeapi.Forward) {
	used := slices.Clone(a.Listen)
	for _, c := range a.Connect {
		used = append(used, c.Local())
		f.Out = append(f.Out, nodeapi.Out{Port: c.Local(), To: fmt.Sprintf("%s:%d", ips[c.App], c.Port)})
	}
	next := forwardPort
	for _, p := range a.Listen {
		for slices.Contains(used, next) {
			next++
		}
		f.In = append(f.In, nodeapi.In{Port: next, To: p})
		next++
	}
	return f
}

func (k *K3s) appPod(app string, a *spec.App, node, canary string, ips map[string]string, mounts []Mount, argv []string, tty bool) (*core.Pod, error) {
	p := k.base(app, "app", node)
	mem, cpus, _ := limits(a)
	c := core.Container{Name: "app", Image: a.Image, ImagePullPolicy: core.PullIfNotPresent, Args: argv, WorkingDir: Home,
		Stdin: true, StdinOnce: true, TTY: tty, SecurityContext: locked(), Env: []core.EnvVar{{Name: "HOME", Value: Home}},
		Resources: core.ResourceRequirements{Limits: size(mem, int64(cpus*1000)), Requests: size(min(mem, 16<<20), 10)}}
	if len(argv) == 0 {
		c.Args = a.Command
	}
	// k8s 会展开环境变量和参数里的 $(名字)，每个 $ 都写成 $$ 才是原样
	literal := func(s string) string { return strings.ReplaceAll(s, "$", "$$") }
	for _, n := range slices.Sorted(maps.Keys(a.Env)) {
		c.Env = append(c.Env, core.EnvVar{Name: n, Value: literal(a.Env[n])})
	}
	c.Args = slices.Clone(c.Args)
	for i := range c.Args {
		c.Args[i] = literal(c.Args[i])
	}
	userns := true
	for i, m := range mounts {
		name, src, t := fmt.Sprint("home", i), m.Src, core.HostPathDirectory
		if m.Layer != nil {
			src, userns = k.nodeMount(app, i), false // overlay 不支持 ID 映射
		} else if st, err := os.Stat(src); err != nil {
			return nil, err
		} else if !st.IsDir() {
			t = core.HostPathFile
		}
		if userns { // ID 映射也需要文件系统支持，正好和能存放改动层的是同一批
			ok, err := k.s.CanBeUpper(src)
			if err != nil {
				return nil, err
			}
			userns = ok
		}
		v := core.VolumeMount{Name: name, MountPath: filepath.Join(Home, m.At), ReadOnly: m.ReadOnly}
		if m.ReadOnly { // 默认只有最外层只读，目录里若还挂着别的分区，仍然能写
			v.RecursiveReadOnly = ptr(core.RecursiveReadOnlyEnabled)
		}
		p.Spec.Volumes = append(p.Spec.Volumes, hostPath(name, src, t))
		c.VolumeMounts = append(c.VolumeMounts, v)
	}
	p.Spec.Volumes = append(p.Spec.Volumes, core.Volume{Name: "tmp", VolumeSource: core.VolumeSource{
		EmptyDir: &core.EmptyDirVolumeSource{Medium: core.StorageMediumMemory, SizeLimit: resource.NewQuantity(512<<20, resource.BinarySI)}}})
	c.VolumeMounts = append(c.VolumeMounts, core.VolumeMount{Name: "tmp", MountPath: "/tmp"})
	p.Spec.HostUsers = ptr(!userns)
	p.Spec.ShareProcessNamespace = ptr(true) // 应用不当 1 号进程，僵尸进程有人回收，信号也有默认处理
	for _, name := range slices.Sorted(maps.Keys(ips)) {
		p.Spec.HostAliases = append(p.Spec.HostAliases, core.HostAlias{IP: ips[name], Hostnames: []string{name}})
	}
	if a.Internet == "any" {
		p.Spec.DNSPolicy, p.Spec.DNSConfig = core.DNSDefault, nil
	}
	isolation := nodeContainer("isolation", "wait", canary)
	if f := forwards(a, ips); len(f.In)+len(f.Out) > 0 {
		fc := nodeContainer("forward", "forward", string(encodeJSON(f)))
		fc.RestartPolicy = ptr(core.ContainerRestartPolicyAlways) // 和应用同时运行，应用退出后才停止
		fc.Resources.Limits = size(256<<20, 2000)
		p.Spec.InitContainers = append(p.Spec.InitContainers, fc)
		// k8s 只保证转发器的进程先启动，不保证端口已经打开
		isolation.Command = append(isolation.Command, "forward")
		// 应用要能用 1024 以下的端口，例如 127.0.0.1:80，转发器和应用都不是 root
		p.Spec.SecurityContext.Sysctls = []core.Sysctl{{Name: "net.ipv4.ip_unprivileged_port_start", Value: "0"}}
		for _, in := range f.In {
			// 端口是转发器监听的，但要写在应用的容器上：k3s 的网络策略组件不看 sidecar 的端口名（已实测）
			c.Ports = append(c.Ports, core.ContainerPort{Name: portName(in.To), ContainerPort: int32(in.Port), Protocol: core.ProtocolTCP})
		}
	}
	p.Spec.InitContainers = append(p.Spec.InitContainers, isolation)
	p.Spec.Containers = []core.Container{c}
	return p, nil
}

// installNode 把 maze-node 放进 .maze，节点从那里挂载它。
func (k *K3s) installNode() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	src := filepath.Join(filepath.Dir(exe), "maze-node")
	b, err := os.ReadFile(src)
	if err != nil {
		return "", fmt.Errorf("maze-node 要和 maze 放在同一个目录，请用 make build 编译：%w", err)
	}
	f, err := elf.Open(src)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if f.Section(".interp") != nil {
		return "", fmt.Errorf("%s 不是静态链接的，请用 make build 编译", src)
	}
	dir := filepath.Join(k.s.Pool, "bin")
	dst := filepath.Join(dir, fmt.Sprintf("maze-node-%x", sha256.Sum256(b))[:len("maze-node-")+16])
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp := dst + ".new"
	if err := errors.Join(fsx.WriteFile(tmp, b), os.Chmod(tmp, 0o555)); err != nil {
		return "", err
	}
	return dst, os.Rename(tmp, dst)
}

// targets 返回应用所连接的各个应用的地址。
// 不用集群的 DNS：那样应用能查到所有服务，还能借查询外传数据。
func (k *K3s) targets(a *spec.App) (map[string]string, error) {
	ctx, cancel := timeout(10 * time.Second)
	defer cancel()
	ips := map[string]string{}
	for _, c := range a.Connect {
		if ips[c.App] != "" {
			continue
		}
		svc, err := k.c.CoreV1().Services(k.ns).Get(ctx, "app-"+c.App, meta.GetOptions{}) // Sync 刚建好
		if err != nil {
			return nil, offline(err)
		}
		ips[c.App] = svc.Spec.ClusterIP
	}
	return ips, nil
}

// ---------- 运行 ----------

func (k *K3s) Start(app string, mounts []Mount, argv []string, tty bool) (func() (int, error), error) {
	a, err := k.s.App(app)
	if err != nil {
		return nil, err
	}
	if _, err := k.Check(a); err != nil {
		return nil, err
	}
	if err := k.Sync(); err != nil {
		return nil, err
	}
	node, err := k.installNode()
	if err != nil {
		return nil, err
	}
	ips, err := k.targets(a)
	if err != nil {
		return nil, err
	}
	return func() (code int, err error) {
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		defer cancel()
		defer func() { // 改动层卸载之后才能提交，所以要等 Pod 完全删除
			if e := k.Stop(app); e != nil {
				err = errors.Join(err, fmt.Errorf("清理 %s：%w", app, e))
			}
		}()
		canary, err := k.startHelper(ctx, k.helperPod(app, node, mounts))
		if err == nil {
			var p *core.Pod
			if p, err = k.appPod(app, a, node, canary, ips, mounts, argv, tty); err == nil {
				code, err = k.runApp(ctx, p, tty)
			}
		}
		if ctx.Err() != nil { // 用户按了 Ctrl-C
			return 130, nil
		}
		return code, err
	}, nil
}

func (k *K3s) startHelper(ctx context.Context, p *core.Pod) (addr string, err error) {
	p, err = k.waitFor(ctx, p, "helper")
	if err != nil {
		return "", err
	}
	r, err := k.logs(p.Name, "helper", "").Stream(ctx)
	if err != nil {
		return "", err
	}
	defer r.Close()
	var out []string
	for sc := bufio.NewScanner(r); sc.Scan(); {
		if sc.Text() == nodeapi.Ready {
			return fmt.Sprintf("%s:%d", p.Status.PodIP, helperPort), nil
		}
		out = append(out, sc.Text())
	}
	return "", fmt.Errorf("准备挂载失败：%s", strings.Join(out, "\n"))
}

func (k *K3s) logs(pod, container, stream string) *rest.Request {
	o := &core.PodLogOptions{Container: container, Follow: true}
	if stream != "" {
		o.Stream = &stream
	}
	return k.c.CoreV1().Pods(k.ns).GetLogs(pod, o)
}

func (k *K3s) runApp(ctx context.Context, p *core.Pod, tty bool) (int, error) {
	p, err := k.waitFor(ctx, p, "app")
	if err != nil {
		return 1, err
	}
	if tty {
		err = k.terminal(ctx, p.Name)
	} else {
		err = k.pipe(ctx, p.Name)
	}
	if err != nil {
		return 1, err
	}
	for { // 输出结束和状态更新之间有一点延迟
		p, err := k.c.CoreV1().Pods(k.ns).Get(ctx, p.Name, meta.GetOptions{})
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

func status(all []core.ContainerStatus, name string) *core.ContainerStatus {
	for i := range all {
		if all[i].Name == name {
			return &all[i]
		}
	}
	return nil
}

var hopeless = strings.Fields(`ErrImagePull ImagePullBackOff InvalidImageName CreateContainerConfigError CreateContainerError ErrImageNeverPull RunContainerError`)

// waitFor 创建 Pod，等到 container 开始运行（或已经结束）。
func (k *K3s) waitFor(ctx context.Context, p *core.Pod, container string) (*core.Pod, error) {
	api := k.c.CoreV1().Pods(k.ns)
	p, err := api.Create(ctx, p, meta.CreateOptions{})
	if err != nil {
		return nil, err
	}
	name, shown, warn := p.Name, map[string]bool{}, time.Now().Add(2*time.Second)
	for {
		if p, err = api.Get(ctx, name, meta.GetOptions{}); apierrors.IsNotFound(err) {
			return nil, errors.New("应用在启动时被停止了")
		} else if err != nil {
			return nil, err
		}
		for _, st := range append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...) {
			if t := st.State.Terminated; t != nil && t.ExitCode != 0 && st.Name != container {
				b, _ := k.logs(name, st.Name, "").DoRaw(ctx)
				return nil, fmt.Errorf("启动失败：%s%s", b, t.Message)
			}
			if w := st.State.Waiting; w != nil && slices.Contains(hopeless, w.Reason) {
				return nil, fmt.Errorf("启动失败：%s %s", w.Reason, w.Message)
			}
			if st.Name == container && (st.State.Running != nil || st.State.Terminated != nil) {
				return p, nil
			}
		}
		if p.Status.Phase == core.PodFailed {
			return nil, fmt.Errorf("启动失败：%s %s", p.Status.Reason, p.Status.Message)
		}
		if time.Now().After(warn) { // 迟迟没有启动，看看原因。拉取大镜像可能要很久，所以不设上限
			warn = time.Now().Add(time.Second)
			failed, err := k.warnings(ctx, p, shown)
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

// warnings 查看 Pod 的警告事件。容器建不起来（例如拉不到镜像）时返回原因：
// Pod 状态里要十几秒后才有。其他警告可能会自己好，只显示给用户。
func (k *K3s) warnings(ctx context.Context, p *core.Pod, shown map[string]bool) (failed string, err error) {
	es, err := k.c.CoreV1().Events(k.ns).List(ctx, meta.ListOptions{FieldSelector: "type=Warning,involvedObject.name=" + p.Name})
	if err != nil {
		return "", offline(err)
	}
	for _, e := range es.Items {
		if e.InvolvedObject.UID != p.UID || shown[e.Message] {
			continue
		}
		shown[e.Message] = true
		if e.Reason != "Failed" {
			fmt.Fprintf(os.Stderr, "还在等待：%s %s\n", e.Reason, e.Message)
		} else if len(e.Message) > len(failed) { // 同一次失败有详细和简略两条
			failed = e.Message
		}
	}
	return failed, nil
}

// alive 判断应用的进程是否还在。刚退出时状态会晚一点更新，所以多看几次。
func (k *K3s) alive(ctx context.Context, pod string) bool {
	for range 20 {
		p, err := k.c.CoreV1().Pods(k.ns).Get(ctx, pod, meta.GetOptions{})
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
	follow := func(stream string, w io.Writer) error {
		r, err := k.logs(pod, "app", stream).Stream(ctx)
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
		err := follow("Stderr", os.Stderr)
		if unsupported(err) {
			err = nil
		}
		done <- err
	}()
	err := follow("Stdout", os.Stdout)
	if unsupported(err) { // 集群没有打开 PodLogsQuerySplitStreams，两路输出只能合在一起
		err = follow("", os.Stdout)
	}
	return errors.Join(err, <-done)
}

// ---------- 停止 ----------

func (k *K3s) list(ctx context.Context, app string) ([]core.Pod, error) {
	l, err := k.c.CoreV1().Pods(k.ns).List(ctx, meta.ListOptions{LabelSelector: labelApp + "=" + app})
	if err != nil {
		return nil, offline(err)
	}
	return l.Items, nil
}

func (k *K3s) Running(app string) (bool, error) {
	ctx, cancel := timeout(10 * time.Second)
	defer cancel()
	ps, err := k.list(ctx, app)
	return len(ps) > 0, err
}

// Stop 先删应用，再删 helper：overlay 要等应用退出后才能卸载。
func (k *K3s) Stop(app string) error {
	ctx, cancel := timeout(40 * time.Second)
	defer cancel()
	return errors.Join(k.remove(ctx, "app-"+app), k.remove(ctx, "helper-"+app))
}

func (k *K3s) remove(ctx context.Context, name string) error {
	api := k.c.CoreV1().Pods(k.ns)
	var failed error
	for asked := false; ; {
		p, err := api.Get(ctx, name, meta.GetOptions{})
		if apierrors.IsNotFound(err) {
			return failed
		}
		if err != nil {
			return offline(err)
		}
		if t := finished(p); t != nil {
			if t.ExitCode == nodeapi.ExitStillMounted {
				failed = fmt.Errorf("改动层没有卸载干净：%s", t.Message)
			}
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

// finished 在主容器启动过、并且现在没有任何容器在运行时，返回主容器的退出情况。
func finished(p *core.Pod) *core.ContainerStateTerminated {
	for _, st := range append(slices.Clone(p.Status.InitContainerStatuses), p.Status.ContainerStatuses...) {
		if st.State.Terminated == nil {
			return nil
		}
	}
	if len(p.Status.ContainerStatuses) != 1 {
		return nil
	}
	return p.Status.ContainerStatuses[0].State.Terminated
}

func (k *K3s) Leave() error {
	ctx, cancel := timeout(60 * time.Second)
	defer cancel()
	err := k.c.CoreV1().Namespaces().Delete(ctx, k.ns, meta.DeleteOptions{})
	for err == nil {
		if err = sleep(ctx, 200*time.Millisecond); err == nil {
			_, err = k.c.CoreV1().Namespaces().Get(ctx, k.ns, meta.GetOptions{})
		}
	}
	if apierrors.IsNotFound(err) {
		return nil
	}
	return offline(err)
}
