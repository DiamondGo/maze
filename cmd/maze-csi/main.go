// maze-csi 是 CSI 驱动，在 k3s 的节点上把应用声明过的内容挂载给它的 Pod。
//
// 它是整个系统里唯一有特权的部分，所以只做三件事：核对 Pod 的来源、持有应用锁、挂载。
// 能不能挂、挂什么，由 maze prepare 判断，它以普通用户的身份作为子进程运行。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"maze/internal/store"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	registration "k8s.io/kubelet/pkg/apis/pluginregistration/v1"
)

// 容器里的路径，和 runtime 包里创建 DaemonSet 的代码对应。
const (
	plugin  = "/csi"          // 宿主机的 /var/lib/kubelet/plugins/<驱动名>
	records = "/csi/mounts"   // 已挂载的卷，驱动重启后靠它恢复应用锁
	regDir  = "/registration" // 宿主机的 /var/lib/kubelet/plugins_registry
	podsDir = "/var/lib/kubelet/pods"
	nodeDir = "/node" // 金丝雀放好的 maze-node 和 socket
	mazeBin = "/maze"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if len(os.Args) != 2 {
		log.Fatal("maze-csi 由 maze 部署到 k3s 里，不直接运行")
	}
	d := &driver{apps: map[string]*holder{}}
	if err := json.Unmarshal([]byte(os.Args[1]), &d.Driver); err != nil {
		log.Fatal(err)
	}
	if err := d.run(); err != nil {
		log.Fatal(err)
	}
}

func (d *driver) run() (err error) {
	if d.s, err = store.Open(d.Root); err != nil {
		return err
	}
	if err := os.MkdirAll(records, 0o700); err != nil {
		return err
	}
	if err := d.restore(); err != nil {
		return fmt.Errorf("恢复之前的状态：%w", err)
	}
	node := grpc.NewServer()
	csi.RegisterIdentityServer(node, &identity{name: d.Name})
	csi.RegisterNodeServer(node, d)
	reg := grpc.NewServer()
	registration.RegisterRegistrationServer(reg, &registrar{name: d.Name})

	failed := make(chan error, 2)
	serve := func(s *grpc.Server, path string) error {
		os.Remove(path)
		l, err := net.Listen("unix", path)
		if err != nil {
			return err
		}
		go func() { failed <- s.Serve(l) }()
		return nil
	}
	if err := serve(node, filepath.Join(plugin, "csi.sock")); err != nil {
		return err
	}
	if err := serve(reg, filepath.Join(regDir, d.Name+"-reg.sock")); err != nil {
		return err
	}
	log.Printf("驱动 %s 已启动", d.Name)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	select {
	case err := <-failed:
		return err
	case <-stop: // 正在进行的挂载做完再退出。关闭 socket 时文件会一起删除，kubelet 由此知道驱动不在了
		reg.Stop()
		node.GracefulStop()
		return nil
	}
}

// ---------- 向 kubelet 登记 ----------

type registrar struct {
	registration.UnimplementedRegistrationServer
	name string
}

func (r *registrar) GetInfo(context.Context, *registration.InfoRequest) (*registration.PluginInfo, error) {
	return &registration.PluginInfo{Type: "CSIPlugin", Name: r.name, SupportedVersions: []string{"1.0.0"},
		Endpoint: filepath.Join("/var/lib/kubelet/plugins", r.name, "csi.sock")}, nil
}

func (r *registrar) NotifyRegistrationStatus(_ context.Context, s *registration.RegistrationStatus) (*registration.RegistrationStatusResponse, error) {
	if !s.PluginRegistered {
		log.Printf("kubelet 拒绝了登记：%s", s.Error)
	}
	return &registration.RegistrationStatusResponse{}, nil
}

type identity struct {
	csi.UnimplementedIdentityServer
	name string
}

func (i *identity) GetPluginInfo(context.Context, *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{Name: i.name, VendorVersion: "1"}, nil
}

func (i *identity) GetPluginCapabilities(context.Context, *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	return &csi.GetPluginCapabilitiesResponse{}, nil
}

func (i *identity) Probe(context.Context, *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{}, nil
}

func (d *driver) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{}, nil
}

func (d *driver) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	h, err := os.Hostname()
	return &csi.NodeGetInfoResponse{NodeId: h}, err
}
