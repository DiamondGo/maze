package runtime

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"maze/internal/layer"
	"maze/internal/nodeapi"
	"maze/internal/spec"
	"maze/internal/store"

	core "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// 这个文件把声明翻译成集群里的对象，只做计算，不访问磁盘和集群。命令行和控制器都用它。

const (
	labelApp      = "maze.app"
	labelRole     = "maze.role"
	labelManaged  = "maze.managed"
	labelService  = "maze.service"  // 控制器在后台运行的 Pod
	annotTemplate = "maze.template" // Pod 是按什么内容创建的，内容变了就要重建

	// 转发器接收别的应用连接的端口从这里开始。它在系统自动分配的范围（到 60999）之外，也很少有程序使用
	forwardPort = 61000
	// k3s 自带这个镜像，不用另外拉取。这里只用它提供一个空的文件系统，实际运行的是挂进去的程序
	emptyImage = "rancher/mirrored-pause:3.10.2"
)

// Site 是一套 maze 在集群里的固定信息。
type Site struct {
	NS  string `json:"ns"` // 应用所在的命名空间，每个 maze 目录一个。里面不能有带特权的 Pod
	UID int64  `json:"uid"`
	GID int64  `json:"gid"`
}

// System 是驱动和控制器所在的命名空间。
func (t Site) System() string { return t.NS + "-system" }

// Driver 是 CSI 驱动的名字。每套 maze 有自己的驱动，它只看得到这套 maze 的目录。
func (t Site) Driver() string { return t.NS + "." + group }

// scope 区分不同的 maze 目录，它们可以有同名应用。
func scope(s *store.Store) string {
	h := sha256.Sum256([]byte(s.Root))
	return fmt.Sprintf("maze-%x", h[:4])
}

// Declaration 是一个应用的完整声明，由磁盘上的对象算出来。
// 集群里的副本只用来创建 Pod：驱动挂载之前会重新计算，和副本不一致就拒绝。
type Declaration struct {
	App     *spec.App `json:"app"`
	Volumes []Volume  `json:"volumes"`
	UserNS  bool      `json:"userNS,omitempty"` // 能否使用用户命名空间
}

// Declare 读取磁盘上的声明。
func Declare(s *store.Store, app string) (*Declaration, error) {
	a, err := s.App(app)
	if err != nil {
		return nil, err
	}
	d := &Declaration{App: a, UserNS: true}
	if d.Volumes, err = Volumes(s, a); err != nil {
		return nil, err
	}
	// ID 映射需要文件系统支持，正好和能存放改动层的是同一批。overlay 本身不支持
	srcs := []string{s.Pool}
	for _, m := range a.Mounts {
		if m.Mode == "cow" || m.Mode == "propose" {
			d.UserNS = false
		} else if src, err := layer.Source(s, m.Dir, m.SubPath, false); err == nil { // 目录不在时，挂载会报错
			srcs = append(srcs, src)
		}
	}
	for _, src := range srcs {
		if ok, err := s.CanBeUpper(src); err != nil {
			return nil, err
		} else if !ok {
			d.UserNS = false
		}
	}
	return d, nil
}

func (d *Declaration) Hash() string { return digest(d) }

func digest(v any) string { return fmt.Sprintf("%x", sha256.Sum256(encode(v)))[:32] }

func encode(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // 都是我们自己定义的类型
	}
	return b
}

func ptr[T any](v T) *T { return &v }

// ---------- 网络权限 ----------

func (t Site) meta(name, app, role string) meta.ObjectMeta {
	return meta.ObjectMeta{Name: name, Namespace: t.NS, Labels: map[string]string{labelManaged: "1", labelApp: app, labelRole: role}}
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
func (t Site) policies(apps map[string]*spec.App) []*netv1.NetworkPolicy {
	both := []netv1.PolicyType{netv1.PolicyTypeIngress, netv1.PolicyTypeEgress}
	out := []*netv1.NetworkPolicy{
		{ObjectMeta: t.meta("default-deny", "", ""), Spec: netv1.NetworkPolicySpec{PolicyTypes: both}},
	}
	for _, name := range slices.Sorted(maps.Keys(apps)) {
		a := apps[name]
		p := &netv1.NetworkPolicy{ObjectMeta: t.meta("app-"+name, name, ""), Spec: netv1.NetworkPolicySpec{PodSelector: *appPods(name), PolicyTypes: both}}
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
func (t Site) services(apps map[string]*spec.App) (out []*core.Service) {
	want := map[string][]int{}
	for _, a := range apps {
		for _, c := range a.Connect {
			if !slices.Contains(want[c.App], c.Port) {
				want[c.App] = append(want[c.App], c.Port)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		svc := &core.Service{TypeMeta: meta.TypeMeta{APIVersion: "v1", Kind: "Service"}, ObjectMeta: t.meta("app-"+name, name, ""),
			Spec: core.ServiceSpec{Selector: appPods(name).MatchLabels}}
		for _, p := range slices.Sorted(slices.Values(want[name])) {
			svc.Spec.Ports = append(svc.Spec.Ports, core.ServicePort{Name: portName(p), Port: int32(p), TargetPort: intstr.FromString(portName(p)), Protocol: core.ProtocolTCP})
		}
		out = append(out, svc)
	}
	return out
}

// ---------- Pod ----------

// locked 是没有任何特权的安全设置。
func locked() *core.SecurityContext {
	return &core.SecurityContext{ReadOnlyRootFilesystem: ptr(true), AllowPrivilegeEscalation: ptr(false), Privileged: ptr(false),
		Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}}}
}

func size(mem int64, milli int64) core.ResourceList {
	return core.ResourceList{core.ResourceMemory: *resource.NewQuantity(mem, resource.BinarySI), core.ResourceCPU: *resource.NewMilliQuantity(milli, resource.DecimalSI)}
}

func (t Site) podSecurity() *core.PodSecurityContext {
	return &core.PodSecurityContext{RunAsUser: &t.UID, RunAsGroup: &t.GID, RunAsNonRoot: ptr(true),
		SeccompProfile: &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault}}
}

// readOnly 挂载一个只读卷。默认只有最外层只读，目录里若还挂着别的分区，仍然能写，所以要写明递归。
// 驱动会检查这一点，见 checkMounts。
func readOnly(name, path string) core.VolumeMount {
	return core.VolumeMount{Name: name, MountPath: path, ReadOnly: true, RecursiveReadOnly: ptr(core.RecursiveReadOnlyEnabled)}
}

// nodeContainer 运行 maze-node，它来自 node 卷。
func nodeContainer(name string, args ...string) core.Container {
	return core.Container{Name: name, Image: emptyImage, ImagePullPolicy: core.PullIfNotPresent, Command: append([]string{"/node/" + nodeapi.NodeProgram}, args...),
		SecurityContext: locked(), Resources: core.ResourceRequirements{Limits: size(64<<20, 500), Requests: size(16<<20, 10)},
		VolumeMounts: []core.VolumeMount{readOnly(nodeapi.VolumeNode, "/node")}}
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

// runAs 是同一个应用不同的运行方式。
type runAs struct {
	service bool // 在后台运行，退出后自动重启
	argv    []string
	tty     bool
}

// appPod 是应用的 Pod。owner 是集群里的 App 对象：删除它，Pod 也随之删除，但数据不受影响。
func (t Site) appPod(owner *object, d *Declaration, ips map[string]string, how runAs) *core.Pod {
	app, a := owner.Name, d.App
	mem, cpus, _ := limits(a)
	c := core.Container{Name: "app", Image: a.Image, ImagePullPolicy: core.PullIfNotPresent, Args: a.Command, WorkingDir: Home,
		SecurityContext: locked(), Env: []core.EnvVar{{Name: "HOME", Value: Home}},
		Resources: core.ResourceRequirements{Limits: size(mem, int64(cpus*1000)), Requests: size(min(mem, 16<<20), 10)}}
	if !how.service {
		c.Stdin, c.StdinOnce, c.TTY = true, true, how.tty
	}
	if len(how.argv) > 0 {
		c.Args = how.argv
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

	p := &core.Pod{ObjectMeta: t.meta("app-"+app, app, "app"), Spec: core.PodSpec{
		RestartPolicy: core.RestartPolicyNever, ServiceAccountName: "app-" + app, AutomountServiceAccountToken: ptr(false),
		EnableServiceLinks: ptr(false), // 否则环境变量里会出现别的应用的名字和地址
		SecurityContext:    t.podSecurity(),
		DNSPolicy:          core.DNSNone, DNSConfig: &core.PodDNSConfig{Nameservers: []string{"127.0.0.1"}},
		TerminationGracePeriodSeconds: ptr(int64(10)),
		HostUsers:                     ptr(!d.UserNS),
		ShareProcessNamespace:         ptr(true), // 应用不当 1 号进程，僵尸进程有人回收，信号也有默认处理
	}}
	p.OwnerReferences = owner.owns()
	if a.Internet == "any" {
		p.Spec.DNSPolicy, p.Spec.DNSConfig = core.DNSDefault, nil
	}
	for _, name := range slices.Sorted(maps.Keys(ips)) {
		p.Spec.HostAliases = append(p.Spec.HostAliases, core.HostAlias{IP: ips[name], Hostnames: []string{name}})
	}

	csi := func(name string, attr map[string]string) core.Volume {
		return core.Volume{Name: name, VolumeSource: core.VolumeSource{CSI: &core.CSIVolumeSource{Driver: t.Driver(), VolumeAttributes: attr}}}
	}
	p.Spec.Volumes = []core.Volume{csi(nodeapi.VolumeNode, map[string]string{nodeapi.AttrVolume: nodeapi.VolumeNode})}
	hash := d.Hash()
	for _, v := range d.Volumes {
		p.Spec.Volumes = append(p.Spec.Volumes, csi(v.Name, map[string]string{nodeapi.AttrVolume: v.Name, nodeapi.AttrDeclaration: hash}))
		m := core.VolumeMount{Name: v.Name, MountPath: filepath.Join(Home, v.At)}
		if v.ReadOnly {
			m = readOnly(m.Name, m.MountPath)
		}
		c.VolumeMounts = append(c.VolumeMounts, m)
	}
	p.Spec.Volumes = append(p.Spec.Volumes, core.Volume{Name: "tmp", VolumeSource: core.VolumeSource{
		EmptyDir: &core.EmptyDirVolumeSource{Medium: core.StorageMediumMemory, SizeLimit: resource.NewQuantity(512<<20, resource.BinarySI)}}})
	c.VolumeMounts = append(c.VolumeMounts, core.VolumeMount{Name: "tmp", MountPath: "/tmp"})

	isolation := nodeContainer("isolation", "wait", "/node/"+nodeapi.CanarySocket)
	if f := forwards(a, ips); len(f.In)+len(f.Out) > 0 {
		fc := nodeContainer("forward", "forward", string(encode(f)))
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
	if how.service {
		p.Labels[labelService] = "1"
		p.Spec.RestartPolicy = core.RestartPolicyAlways
		p.Annotations = map[string]string{annotTemplate: digest(p.Spec)}
	}
	return p
}
