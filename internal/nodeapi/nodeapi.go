// Package nodeapi 是 maze、maze-csi 和 maze-node 之间的约定。
package nodeapi

import "time"

const (
	IsolationTimeout = 15 * time.Second
	ForwardReady     = "@maze-forward" // 转发器就绪后监听的 unix socket，抽象地址

	// 每个 Pod 都能用的 node 卷里有这两样东西
	NodeProgram  = "maze-node"
	CanarySocket = "canary.sock"
)

// Forward 是转发器的参数。
type Forward struct {
	Out []Out `json:"out,omitempty"`
	In  []In  `json:"in,omitempty"`
}

// Out 把本 Pod 的 127.0.0.1:Port 转到另一个应用。
type Out struct {
	Port int    `json:"port"`
	To   string `json:"to"`
}

// In 把别的应用连到 Port 的连接转到本 Pod 的 127.0.0.1:To。
type In struct {
	Port int `json:"port"`
	To   int `json:"to"`
}

// Driver 是 maze-csi 的参数。
type Driver struct {
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"` // 只为这个命名空间里的应用服务
	Root      string   `json:"root"`
	Dirs      []string `json:"dirs"` // 只挂载这些目录里的内容：主目录和各个 storage
	UID       uint32   `json:"uid"`  // 目录的主人。读取声明和扫描文件都用这个身份
	GID       uint32   `json:"gid"`
}

// Pod 里的 CSI 卷带有这两个属性。它们只是 Pod 自己的说法，能不能挂由磁盘上的声明决定。
const (
	AttrVolume      = "volume"      // node、home、cache-<n> 或 mount-<n>
	AttrDeclaration = "declaration" // 创建 Pod 时依据的声明，和磁盘上的不一致就拒绝

	VolumeNode = "node"
	VolumeHome = "home"
)

// Request 是 maze-csi 交给 maze prepare 的参数：某个 Pod 要挂载某个卷。
type Request struct {
	Namespace   string `json:"namespace"`
	Pod         string `json:"pod"`
	UID         string `json:"uid"`
	App         string `json:"app"` // 取自 ServiceAccount
	Driver      string `json:"driver"`
	Volume      string `json:"volume"`
	Declaration string `json:"declaration"`
}

// Source 是 maze prepare 的回答：应当挂载什么。有 Upper 时是 overlay。
type Source struct {
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	Upper    string `json:"upper,omitempty"`
	Work     string `json:"work,omitempty"`
}

// maze prepare 的退出码。其他非零值表示这次准备失败了，原因在 stderr。
const (
	ExitRefused = 4 // Pod 没有资格挂载
	ExitRetry   = 5 // 暂时查不到，稍后再试
)
