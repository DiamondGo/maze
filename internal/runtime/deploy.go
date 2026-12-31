package runtime

import (
	"context"
	"crypto/sha256"
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"maze/internal/fsx"
	"maze/internal/nodeapi"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// 这个文件把驱动和控制器部署到集群里。

const (
	kubelet   = "/var/lib/kubelet"
	tokenDir  = "/var/run/secrets/kubernetes.io/serviceaccount"
	driverSA  = "driver"
	controlSA = "controller"
)

// programs 是从宿主机挂进去的程序，不用制作镜像。
type programs struct{ maze, csi, node string }

// installPrograms 把程序复制到 .maze/bin，文件名带有内容的哈希：更新 maze 之后，驱动和控制器会随之更新。
func (k *K3s) installPrograms() (p programs, err error) {
	exe, err := os.Executable()
	if err != nil {
		return p, err
	}
	dir := filepath.Join(k.s.Pool, "bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return p, err
	}
	for _, x := range []struct {
		dst      *string
		name, at string
	}{{&p.maze, "maze", exe}, {&p.csi, "maze-csi", filepath.Join(filepath.Dir(exe), "maze-csi")}, {&p.node, "maze-node", filepath.Join(filepath.Dir(exe), "maze-node")}} {
		b, err := os.ReadFile(x.at)
		if err != nil {
			return p, fmt.Errorf("maze-csi 和 maze-node 要和 maze 放在同一个目录，请用 make build 编译：%w", err)
		}
		*x.dst = filepath.Join(dir, fmt.Sprintf("%s-%x", x.name, sha256.Sum256(b))[:len(x.name)+17])
		if _, err := os.Stat(*x.dst); err == nil {
			continue
		}
		f, err := elf.Open(x.at)
		if err != nil {
			return p, err
		}
		dynamic := f.Section(".interp") != nil
		f.Close()
		if dynamic { // 容器里没有动态链接器
			return p, fmt.Errorf("%s 不是静态链接的，请用 make build 编译", x.at)
		}
		tmp := *x.dst + ".new"
		if err := errors.Join(fsx.WriteFile(tmp, b), os.Chmod(tmp, 0o555), os.Rename(tmp, *x.dst)); err != nil {
			return p, err
		}
	}
	return p, nil
}

// prunePrograms 在新的驱动和控制器都启动之后删掉旧的程序。
func (k *K3s) prunePrograms(p programs) error {
	old, err := fsx.Glob(filepath.Join(k.s.Pool, "bin"), "maze*")
	for _, f := range old {
		if !slices.Contains([]string{p.maze, p.csi, p.node}, f) {
			err = errors.Join(err, os.Remove(f))
		}
	}
	return err
}

// crd 不描述 app 里的字段：声明由 maze 和控制器严格校验，这里再写一份只会不一致。
func crd() any {
	type m = map[string]any
	return m{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "metadata": m{"name": "apps." + group},
		"spec": m{"group": group, "scope": "Namespaced", "names": m{"plural": "apps", "singular": "app", "kind": "App"},
			"versions": []m{{"name": "v1", "served": true, "storage": true, "subresources": m{"status": m{}},
				"additionalPrinterColumns": []m{
					{"name": "Phase", "type": "string", "jsonPath": ".status.phase"},
					{"name": "Image", "type": "string", "jsonPath": ".spec.app.image"},
					{"name": "Message", "type": "string", "jsonPath": ".status.message"}},
				"schema": m{"openAPIV3Schema": m{"type": "object",
					"description": "maze 应用声明的副本，由 maze apply 写入。直接修改它的话，驱动会因为和磁盘上的声明不一致而拒绝挂载",
					"properties": m{
						"spec": m{"type": "object", "required": []string{"app", "volumes"}, "properties": m{
							"app":     m{"type": "object", "x-kubernetes-preserve-unknown-fields": true, "x-kubernetes-map-type": "atomic"},
							"volumes": m{"type": "array", "x-kubernetes-list-type": "atomic", "items": m{"type": "object", "x-kubernetes-preserve-unknown-fields": true}},
							"userNS":  m{"type": "boolean"},
							"running": m{"type": "boolean"}}},
						"status": m{"type": "object", "x-kubernetes-preserve-unknown-fields": true}}}}}}}}
}

func (k *K3s) deploy(ctx context.Context) error {
	p, err := k.installPrograms()
	if err != nil {
		return err
	}
	dirs, err := k.s.Dirs()
	if err != nil {
		return err
	}
	sys := k.System()
	in := func(name string) meta.ObjectMeta {
		return meta.ObjectMeta{Name: name, Namespace: sys, Labels: map[string]string{labelManaged: "1"}}
	}
	kind := func(api, kind string) meta.TypeMeta { return meta.TypeMeta{APIVersion: api, Kind: kind} }

	if _, err := k.apply(ctx, "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/apps."+group, crd()); err != nil {
		return err
	}
	// 应用的命名空间由 k8s 强制最严格的安全级别：即使控制器被攻破，也建不出带特权或能访问宿主机的 Pod
	for ns, level := range map[string]string{k.NS: "restricted", sys: "privileged"} {
		if err := k.namespace(ctx, ns, level); err != nil {
			return err
		}
	}
	// 权限都只在这两个命名空间之内。控制器管理应用的 Pod 和网络；驱动只能读取 Pod，用来核对来源
	all := []string{"get", "list", "watch", "create", "update", "patch", "delete"}
	roles := map[string][]rbac.PolicyRule{
		controlSA: {
			{APIGroups: []string{group}, Resources: []string{"apps"}, Verbs: []string{"get", "list", "watch"}},
			{APIGroups: []string{group}, Resources: []string{"apps/status"}, Verbs: []string{"patch"}},
			{APIGroups: []string{""}, Resources: []string{"pods", "services", "serviceaccounts"}, Verbs: all},
			{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"}, Verbs: all}},
		driverSA: {{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}},
	}
	type item struct {
		path string
		obj  any
	}
	var items []item
	for _, sa := range []string{controlSA, driverSA} {
		role := meta.ObjectMeta{Name: "maze-" + sa, Namespace: k.NS, Labels: map[string]string{labelManaged: "1"}}
		items = append(items,
			item{"/api/v1/namespaces/" + sys + "/serviceaccounts/" + sa, &core.ServiceAccount{TypeMeta: kind("v1", "ServiceAccount"), ObjectMeta: in(sa), AutomountServiceAccountToken: new(bool)}},
			item{"/apis/rbac.authorization.k8s.io/v1/namespaces/" + k.NS + "/roles/" + role.Name, &rbac.Role{TypeMeta: kind("rbac.authorization.k8s.io/v1", "Role"), ObjectMeta: role, Rules: roles[sa]}},
			item{"/apis/rbac.authorization.k8s.io/v1/namespaces/" + k.NS + "/rolebindings/" + role.Name, &rbac.RoleBinding{TypeMeta: kind("rbac.authorization.k8s.io/v1", "RoleBinding"), ObjectMeta: role,
				RoleRef:  rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "Role", Name: role.Name},
				Subjects: []rbac.Subject{{Kind: "ServiceAccount", Name: sa, Namespace: sys}}}})
	}
	sel := func(role string) map[string]string { return map[string]string{labelManaged: "1", labelRole: role} }
	items = append(items,
		item{"/apis/storage.k8s.io/v1/csidrivers/" + k.Driver(), &storagev1.CSIDriver{TypeMeta: kind("storage.k8s.io/v1", "CSIDriver"),
			ObjectMeta: meta.ObjectMeta{Name: k.Driver(), Labels: map[string]string{labelManaged: "1"}},
			Spec: storagev1.CSIDriverSpec{AttachRequired: ptr(false), PodInfoOnMount: ptr(true), FSGroupPolicy: ptr(storagev1.NoneFSGroupPolicy),
				VolumeLifecycleModes: []storagev1.VolumeLifecycleMode{storagev1.VolumeLifecycleEphemeral}}}},
		item{"/apis/apps/v1/namespaces/" + sys + "/daemonsets/driver", &apps.DaemonSet{TypeMeta: kind("apps/v1", "DaemonSet"), ObjectMeta: in("driver"),
			Spec: apps.DaemonSetSpec{Selector: pods(sel("driver")), Template: core.PodTemplateSpec{ObjectMeta: meta.ObjectMeta{Labels: sel("driver")}, Spec: k.driverPod(p, dirs)}}}},
		item{"/apis/apps/v1/namespaces/" + sys + "/deployments/controller", &apps.Deployment{TypeMeta: kind("apps/v1", "Deployment"), ObjectMeta: in("controller"),
			Spec: apps.DeploymentSpec{Replicas: ptr(int32(1)), Selector: pods(sel("controller")), Strategy: apps.DeploymentStrategy{Type: apps.RecreateDeploymentStrategyType},
				Template: core.PodTemplateSpec{ObjectMeta: meta.ObjectMeta{Labels: sel("controller")}, Spec: k.controllerPod(p)}}}})
	for _, x := range items {
		if _, err := k.apply(ctx, x.path, x.obj); err != nil {
			return err
		}
	}
	if err := k.driverReady(ctx); err != nil {
		return err
	}
	return k.prunePrograms(p)
}

// namespace 创建命名空间。它可能正在删除（刚切换过运行方式），这时等它删完。
func (k *K3s) namespace(ctx context.Context, name, level string) error {
	for {
		ns := &core.Namespace{TypeMeta: meta.TypeMeta{APIVersion: "v1", Kind: "Namespace"}, ObjectMeta: meta.ObjectMeta{Name: name,
			Labels: map[string]string{labelManaged: "1", "pod-security.kubernetes.io/enforce": level}}}
		if _, err := k.apply(ctx, "/api/v1/namespaces/"+name, ns); err != nil {
			return err
		}
		got, err := k.c.CoreV1().Namespaces().Get(ctx, name, meta.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil && got.DeletionTimestamp == nil {
			return nil
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return fmt.Errorf("旧的命名空间 %s 还没删完", name)
		}
	}
}

func hostPath(name, path string, t core.HostPathType) core.Volume {
	return core.Volume{Name: name, VolumeSource: core.VolumeSource{HostPath: &core.HostPathVolumeSource{Path: path, Type: &t}}}
}

// token 只给需要访问 API 的容器，而不是整个 Pod。
func token() core.Volume {
	return core.Volume{Name: "token", VolumeSource: core.VolumeSource{Projected: &core.ProjectedVolumeSource{Sources: []core.VolumeProjection{
		{ServiceAccountToken: &core.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: ptr(int64(3607))}},
		{ConfigMap: &core.ConfigMapProjection{LocalObjectReference: core.LocalObjectReference{Name: "kube-root-ca.crt"}, Items: []core.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}}}}}}
}

// driverPod 是全部特权所在。它只看得到 maze 的目录和 kubelet 存放卷的目录，看不到宿主机的其他内容。
func (k *K3s) driverPod(p programs, dirs []string) core.PodSpec {
	arg := nodeapi.Driver{Name: k.Driver(), Namespace: k.NS, Root: k.s.Root, Dirs: dirs, UID: uint32(k.UID), GID: uint32(k.GID)}
	c := core.Container{Name: "csi", Image: emptyImage, ImagePullPolicy: core.PullIfNotPresent, Command: []string{"/maze-csi", string(encode(arg))},
		SecurityContext: &core.SecurityContext{Privileged: ptr(true), ReadOnlyRootFilesystem: ptr(true), RunAsUser: ptr(int64(0)), RunAsGroup: ptr(int64(0)), RunAsNonRoot: ptr(false)},
		Resources:       core.ResourceRequirements{Limits: size(1<<30, 4000), Requests: size(32<<20, 10)}, // 清单可能很大
		VolumeMounts: []core.VolumeMount{
			{Name: "csi", MountPath: "/maze-csi", ReadOnly: true}, {Name: "maze", MountPath: "/maze", ReadOnly: true},
			{Name: "plugin", MountPath: "/csi"}, {Name: "registry", MountPath: "/registration"}, {Name: "node", MountPath: "/node"},
			{Name: "pods", MountPath: kubelet + "/pods", MountPropagation: ptr(core.MountPropagationBidirectional)},
			{Name: "token", MountPath: tokenDir, ReadOnly: true}}}
	spec := core.PodSpec{ServiceAccountName: driverSA, AutomountServiceAccountToken: ptr(false), EnableServiceLinks: ptr(false),
		PriorityClassName: "system-node-critical", Tolerations: []core.Toleration{{Operator: core.TolerationOpExists}}, TerminationGracePeriodSeconds: ptr(int64(30)),
		Volumes: []core.Volume{hostPath("csi", p.csi, core.HostPathFile), hostPath("maze", p.maze, core.HostPathFile), hostPath("maze-node", p.node, core.HostPathFile),
			hostPath("plugin", kubelet+"/plugins/"+k.Driver(), core.HostPathDirectoryOrCreate), hostPath("registry", kubelet+"/plugins_registry", core.HostPathDirectory),
			hostPath("pods", kubelet+"/pods", core.HostPathDirectory), token(), {Name: "node", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}}}}
	for i, d := range dirs {
		name := fmt.Sprint("dir", i)
		spec.Volumes = append(spec.Volumes, hostPath(name, d, core.HostPathDirectory))
		// 用户以后在目录里挂上的分区，驱动也要看得到
		c.VolumeMounts = append(c.VolumeMounts, core.VolumeMount{Name: name, MountPath: d, MountPropagation: ptr(core.MountPropagationHostToContainer)})
	}
	canary := core.Container{Name: "canary", Image: emptyImage, ImagePullPolicy: core.PullIfNotPresent, Command: []string{"/maze-node", "canary", "/node"},
		Env:             []core.EnvVar{{Name: "POD_IP", ValueFrom: &core.EnvVarSource{FieldRef: &core.ObjectFieldSelector{FieldPath: "status.podIP"}}}},
		SecurityContext: locked(), Resources: core.ResourceRequirements{Limits: size(64<<20, 500), Requests: size(16<<20, 10)},
		VolumeMounts: []core.VolumeMount{{Name: "maze-node", MountPath: "/maze-node", ReadOnly: true}, {Name: "node", MountPath: "/node"}}}
	canary.SecurityContext.RunAsUser, canary.SecurityContext.RunAsGroup = &k.UID, &k.GID
	spec.Containers = []core.Container{c, canary}
	return spec
}

// controllerPod 没有特权，也看不到用户的目录。
func (k *K3s) controllerPod(p programs) core.PodSpec {
	c := core.Container{Name: "controller", Image: emptyImage, ImagePullPolicy: core.PullIfNotPresent, Command: []string{"/maze", "controller", string(encode(k.Site))},
		SecurityContext: locked(), Resources: core.ResourceRequirements{Limits: size(256<<20, 1000), Requests: size(32<<20, 10)},
		VolumeMounts: []core.VolumeMount{{Name: "maze", MountPath: "/maze", ReadOnly: true}, {Name: "token", MountPath: tokenDir, ReadOnly: true}}}
	return core.PodSpec{ServiceAccountName: controlSA, AutomountServiceAccountToken: ptr(false), EnableServiceLinks: ptr(false), SecurityContext: k.podSecurity(),
		TerminationGracePeriodSeconds: ptr(int64(5)), Containers: []core.Container{c}, Volumes: []core.Volume{hostPath("maze", p.maze, core.HostPathFile), token()}}
}

// driverReady 等驱动启动完、并且 kubelet 认得它。
func (k *K3s) driverReady(ctx context.Context) error {
	why := ""
	for {
		ds, err := k.c.AppsV1().DaemonSets(k.System()).Get(ctx, "driver", meta.GetOptions{})
		if err != nil {
			return err
		}
		st := ds.Status
		if st.ObservedGeneration == ds.Generation && st.DesiredNumberScheduled > 0 && st.UpdatedNumberScheduled == st.DesiredNumberScheduled && st.NumberAvailable == st.DesiredNumberScheduled {
			nodes, err := k.c.StorageV1().CSINodes().List(ctx, meta.ListOptions{})
			if err != nil {
				return err
			}
			for _, n := range nodes.Items {
				if slices.ContainsFunc(n.Spec.Drivers, func(d storagev1.CSINodeDriver) bool { return d.Name == k.Driver() }) {
					return nil
				}
			}
			why = "kubelet 还没有登记它"
		} else {
			why = k.podTrouble(ctx, "driver")
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return fmt.Errorf("maze 的驱动没有启动：%s\n详情：kubectl -n %s describe pods", why, k.System())
		}
	}
}

// podTrouble 简单说明系统命名空间里的某个 Pod 为什么还没启动。
func (k *K3s) podTrouble(ctx context.Context, role string) string {
	l, err := k.c.CoreV1().Pods(k.System()).List(ctx, meta.ListOptions{LabelSelector: labelRole + "=" + role})
	if err != nil {
		return ""
	}
	var out []string
	for _, p := range l.Items {
		for _, st := range p.Status.ContainerStatuses {
			if w := st.State.Waiting; w != nil {
				out = append(out, strings.TrimSpace(st.Name+" "+w.Reason+" "+w.Message))
			}
			if t := st.LastTerminationState.Terminated; t != nil {
				b, _ := k.c.CoreV1().Pods(k.System()).GetLogs(p.Name, &core.PodLogOptions{Container: st.Name, Previous: true, TailLines: ptr(int64(3))}).DoRaw(ctx)
				out = append(out, strings.TrimSpace(string(b)))
			}
		}
		// 例如宿主机上的目录在节点里看不到
		es, err := k.c.CoreV1().Events(k.System()).List(ctx, meta.ListOptions{FieldSelector: "type=Warning,involvedObject.name=" + p.Name})
		if err == nil && len(es.Items) > 0 {
			out = append(out, es.Items[len(es.Items)-1].Message)
		}
	}
	return strings.Join(out, "；")
}
