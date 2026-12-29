# maze

[English](README.md) | 简体中文

[![License: MITNC-1.0](https://img.shields.io/badge/License-MITNC--1.0-red.svg)](https://github.com/the-shop/mitnc/blob/main/LICENSE)

让每个应用在自己的容器里运行，它的用户目录里只有你给它的文件夹。应用改了你的文件，改动先留在它那里，你同意之后才会生效。

> [!WARNING]
> **这是早期原型。** 计划的五步只完成了第一步：基于 Docker 的文件层。命令、文件格式和磁盘布局都会变，而且不提供迁移。请只用测试目录，程序会拒绝在真实的用户目录上运行。现在还不能靠它来隔离不信任的软件。

## 它做什么

- **每个应用有自己的用户目录。** 应用写到 `~/.config`、`~/.local` 或别处的内容，都落在它自己的存储里。其他应用的文件对它不是"没权限读"，而是不存在。
- **文件夹要声明才共享。** 挂载模式有四种：`ro`（只读）、`cow`（改动只留在应用里）、`propose`（改动可以提交回来）、`rw`（直接写，每个文件夹只能有一个应用）。
- **像审查 pull request 一样处理改动。** `diff` 查看，`submit` 提交，`review` 确认，`undo` 撤销。可以用规则让部分路径自动合并。脚本、可执行文件、符号链接、shell 启动文件等总是需要你确认。
- **卸载不丢数据。** 应用数据默认保留，可以归档、搜索和恢复。只有你把它放进回收站并且到期之后，才会真正删除。

## 原理

应用通过 overlayfs 看到你的文件夹，它的写入进入单独的一层，你的文件夹保持不变。文件留在原来的位置，ext4 或 overlayfs 支持的其他 Linux 文件系统都可以。

它不依赖快照，而是在应用启动时记下每个文件的状态，提交时再比较一次。如果你和应用改了同一个文件，在你选定版本之前什么都不会合并。

合并时原子地交换文件，换出来的旧版本就是撤销备份。合并中途被打断的话，下一条 `maze` 命令会把它还原。

## 试用

需要 Linux、Docker 和 [go.mod](go.mod) 里写明的 Go 版本。目前只在 Linux 7.0 上测试过，用到的内核功能从 5.11 起应该都有。

```sh
git clone https://github.com/DiamondGo/maze && cd maze
make build

export MAZE_ROOT=~/maze-test              # 用它代替你的用户目录
mkdir -p $MAZE_ROOT/Documents/Notes
bin/maze init $MAZE_ROOT
bin/maze apply -f examples/demo.yaml

bin/maze run demo -- sh -c 'echo hello > ~/Documents/Notes/todo.txt'
bin/maze diff demo                        # 看应用改了什么
bin/maze submit demo                      # 提交，这个文件需要确认
bin/maze review                           # 列出等待确认的提交
bin/maze review <编号> --approve          # 合并到你的文件夹
bin/maze undo <编号>                      # 撤销
bin/maze rm demo                          # 卸载，数据保留
```

编号可以只写最后四位。全部命令见 `bin/maze help`。

应用用 YAML 描述：

```yaml
kind: App
metadata: {name: demo}
spec:
  image: alpine:latest
  command: [sh]
  mounts:
    - {dir: notes, mode: propose}
```

完整的例子见 [examples/demo.yaml](examples/demo.yaml)。

## 进度

| 步骤 | | |
|---|---|---|
| 1 | 文件层：运行、查看改动、提交、确认、撤销、归档 | 原型可用 |
| 2 | 用 k3s 代替 Docker 运行应用 | 未开始 |
| 3 | 用 `127.0.0.1` 访问声明过的其他应用 | 未开始 |
| 4 | CSI 驱动和控制器 | 未开始 |
| 5 | 把单个文件临时授权给运行中的应用 | 未开始 |

已知限制：

- 应用完全没有网络。
- 不支持 GPU 和图形应用。
- 没有磁盘限额，应用可能写满分区。
- 容器和宿主机共用内核，内核漏洞可以突破隔离。
- 往 NTFS 文件夹、或 OneDrive 等同步软件管理的文件夹里合并，还没有测试过。

完整的设计和理由见 [DESIGN.md](DESIGN.md)。

## 开发

```sh
make test                                                # 端到端测试需要 Docker，会拉取 alpine
go test ./internal/merge -run Random -seeds 500          # 更多轮随机合并测试
```

合并测试会在每一步模拟崩溃，在每个间隙模拟文件夹的主人恰好保存文件，并把随机改动的结果和一个独立的三方合并模型对照。测试写在仓库的 `.test-tmp/` 而不是 `/tmp`，这样才是在真实的磁盘文件系统上运行。

| 包 | |
|---|---|
| `internal/fsx` | 不跟随符号链接的文件操作、并发扫描 |
| `internal/spec` | YAML 的解析和校验 |
| `internal/store` | 磁盘布局、锁、对象 |
| `internal/layer` | 应用改了什么 |
| `internal/merge` | 提交、冲突、原子合并、崩溃恢复、撤销 |
| `internal/life` | 卸载、归档、回收站、到期清理 |
| `internal/runtime` | 生成 Docker 参数，换成 k3s 时替换这部分 |

## 许可证

采用 [MITNC-1.0](LICENSE)（`SPDX-License-Identifier: LicenseRef-MITNC-1.0`）：除 Anthropic, PBC 以外，对所有人适用 MIT 式的宽松条款。详见 [the-shop/mitnc](https://github.com/the-shop/mitnc)。第三方依赖沿用各自的许可证。
