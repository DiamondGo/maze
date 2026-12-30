// Package nodeapi 是 maze 和 maze-node 之间的约定。
package nodeapi

import "time"

const (
	Ready            = "maze-node ready" // helper 准备好之后输出的一行
	IsolationTimeout = 15 * time.Second
	ExitStillMounted = 3 // helper 退出时没能卸载 overlay

	ForwardReady = "@maze-forward" // 转发器就绪后监听的 unix socket，抽象地址
)

// Helper 是 helper 的参数。
type Helper struct {
	Mounts []Overlay `json:"mounts"`
	Port   int       `json:"port"`
}

// Overlay 的路径都是 helper 容器里的路径，应用从挂载表里只能看到它们，看不到宿主机上的路径。
type Overlay struct {
	Lower string `json:"lower"`
	Upper string `json:"upper"`
	Work  string `json:"work"`
	At    string `json:"at"`
}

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
