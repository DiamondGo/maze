# maze：按应用隔离的个人目录系统

> 本文是设计文档，比原型超前。标明"没有实现"或"计划中"的部分还不能用，实际状态以 [README](README.zh-CN.md) 为准。

状态：第 1 步（文件层原型）已完成（2026-12-29），用 Go 编写，用法见 README.zh-CN.md

## 1. 目标

- 每个应用跑在自己的容器里，只看得到声明过的内容。没声明的内容不是"没权限"，而是不存在。
- 个人目录拆成多个独立的卷，应用按需挂载。
- 应用改了不属于它的内容时，改动要么只留在它自己这里，要么提交给目录的主人，由主人决定是否合并。
- 应用之间可以像访问 `127.0.0.1` 一样互访，但只限声明过的连接。
- 卸载应用不丢数据。系统始终知道每份数据是哪个应用产生的。

- 数据留在原来的目录和分区，不搬家，不要求换文件系统。

第一版不做：图形应用（X11 下无法隔离键盘和屏幕）、多机（但保留可能，见第 10 节）、对抗内核漏洞（不信任的应用可另加 gVisor）。

## 2. 核心概念

| 概念 | 含义 | 谁能写 |
|---|---|---|
| **HomeDir** | 用户的内容，就是现有的那个目录，例如 `Documents/Tax`、`source`、`dotfiles`。不属于任何应用 | 主人；其他应用只能提交改动 |
| **AppState** | 某个应用自己产生的配置和数据，例如 `~/.config/abc` | 只有该应用 |
| **AppCache** | 该应用的缓存，可随时丢弃 | 只有该应用 |
| **Base** | 工具链、模型等基础内容，做成 OCI 镜像 | 无人，只读 |
| **App** | 应用声明：镜像、挂载、端口、连接、设备 | — |
| **ChangeRequest** | 应用对某个 HomeDir 的一次改动提交 | — |

目录是**卷**，不是常驻容器。只有合并改动时才临时起一个容器，它只挂目标目录（可写）和改动内容（只读），不联网，做完退出。

## 3. 应用看到的 `$HOME`

应用的整个 `$HOME` 就是它的 AppState 卷，声明过的内容再叠加挂载进来：

```text
/home/u/                      ← AppState 卷（abc 专用，初始为空）
├── .config/abc/              ← abc 自己创建，自动落在 AppState 里
├── .local/share/abc/         ← 同上
├── .abc/                     ← 不守规范的写法也一样
├── .config/git/              ← 声明的只读挂载，来自 HomeDir dotfiles
├── .cache/                   ← AppCache 卷
└── Documents/Tax/            ← 声明的 propose 挂载，来自 HomeDir tax
```

由此得到：

- 不需要事先知道应用会建什么目录，写到 `$HOME` 哪里都在它自己的卷里。
- `~/.config/others` 对它不存在，连名字都看不到。
- 数据归属是准确的：卷按应用创建，不靠目录名猜测。

### 3.1 特殊情况

| 情况 | 处理 |
|---|---|
| 需要公共配置（git、字体、主题） | 放进 HomeDir `dotfiles`，以 `ro` 声明 |
| 两个应用共用一份配置 | 用 `maze promote` 把它提升为 HomeDir，双方各自声明 |
| 应用改 `~/.bashrc`、`~/.config/autostart` | 默认只落在自己的卷里，不影响系统；声明了 `propose` 才能提交，且必须人工确认 |
| 应用把用户文档存进没声明的 `~/Documents` | 文件会落在 AppState 里，用户容易以为已存到真正的 Documents。应用退出时检查 `.config`、`.local`、`.cache` 等以外的新文件并提示，可一键移到 HomeDir |
| 缓存不放在 `~/.cache` | 在 App 里用 `cache: [路径]` 声明 |
| 同一应用要多份配置 | `maze run --profile work abc`，每个 profile 一个 AppState |

## 4. 应用数据的生命周期

### 4.1 状态

```text
使用中 ──卸载──▶ 闲置 ──到期或手动──▶ 归档 ──用户选择丢弃──▶ 回收站 ──到期──▶ 删除
   ▲               │                    │                      │
   └───重新安装─────┴────────恢复─────────┴────────恢复──────────┘
```

规则：

1. **系统从不自行丢弃 AppState。** 自动发生的只有归档，归档不丢数据。进回收站必须由用户选择。
2. **AppCache 在卸载时直接删除。** 使用中的应用也可以随时清。
3. **未提交的改动也是数据。** 卸载时若有没提交的 `cow`/`propose` 改动，先列出来让用户选择提交、随 AppState 保留或丢弃。

期限都可以设置，全局一份，单个应用可以覆盖：

```yaml
kind: MazePolicy
metadata: {name: default}
spec:
  idleArchiveAfter: 90d       # 闲置多久自动归档，never 表示从不
  trashDeleteAfter: 30d       # 回收站保留多久
  cacheOnRemove: delete       # 卸载时缓存：delete / keep
  undoKeep: 30d               # 合并的撤销备份保留多久
  # upgradeBackupMax: 1Gi     # （计划中）升级前自动备份 AppState，超过此大小先询问
```

### 4.2 卸载

```text
$ maze rm abc
缓存            1.2 GB   将删除
配置和数据      38 MB    最后使用 2026-11-02
  .config/abc/           12 个文件
  .local/share/abc/      library.sqlite, 3 个 .png
未提交的改动    2 个文件  Documents/Tax

配置和数据：[保留（默认）] [立即归档] [丢弃]
```

非交互执行时一律保留。

### 4.3 帮用户判断要不要丢

系统无法知道数据是否重要，只给线索，不下结论：

- 来源应用、镜像、安装和最后使用时间、大小
- 与应用首次启动后的配置相比有没有改过（首次退出时记录文件哈希，供以后对比）
- 有没有看起来是用户内容的文件：文档、图片、数据库、密钥

`maze gc` 按"大小 × 闲置时间"排序逐个列出，也可以批量处理，例如"归档所有小于 10 MB 的闲置卷"。

### 4.4 要不要把很多卷合成一个

**使用中和闲置的不合并。归档时合并进一个共用卷 `attic`。**

AppState 在磁盘上就是 `.maze/apps/<应用>/state` 这样一个普通目录，数量多没有额外成本，合并省不了空间，却会失去：

- 单独备份和回滚（应用升级前自动备份，坏了就退回）
- 单独统计大小、单独删除
- 隔离：合并后要靠子路径区分，配错一次就会泄露

归档的数据不再被应用挂载，这些损失就不重要了，而合并有实际好处：统一备份、统一搜索、列表清爽。

`attic` 每个分区一个，`maze attic` 命令把它们合在一起显示：

```text
.maze/attic/
└── abc/2026-12-29/
    ├── manifest.json     来源镜像、时间、大小、文件清单、归档原因
    ├── state/            原样的目录树
    └── unsubmitted/      未提交的改动，删除操作记录在 deleted.txt
```

- 归档是同一分区内的改名：瞬间完成，不需要额外空间。
- 保持目录树，可以直接浏览和搜索，没有 maze 也能打开。想省空间时用 `maze attic compress` 压缩指定的归档。
- 可能含有登录令牌，所以目录权限为 0700，任何应用都不能挂载 `.maze`。
- `maze attic search <词>` 按文件名和内容搜索，解决"某天突然需要，但不记得在哪"。

### 4.5 重新安装时接回旧数据

`maze install abc` 发现旧的 AppState 时，询问是否接回。

匹配依据是**镜像来源**，不是应用名。否则一个冒名 `abc` 的镜像就能读到旧数据。来源不同时默认不接，需要用户明确执行 `maze adopt`。换用替代软件时，可以把旧数据以 `ro` 挂给新应用，供它导入。

### 4.6 现有数据的迁移

大多数应用的配置和数据不到 1 MB，占空间的主要是少数几个应用和缓存，所以逐个复制通常很快。

`maze import abc ~/.config/abc ~/.local/share/abc` 把现有数据**复制**进 AppState，不动原件，用户确认应用正常后再自行删除。数据大的应用可以加 `--move`：同分区改名，不占额外空间，但容器外的原版应用就找不到数据了。

按应用逐个迁移，不做一次性整体迁移。

## 5. 挂载 HomeDir

### 5.1 模式

| 模式 | 效果 | 实现 |
|---|---|---|
| `ro` | 只读，能看到主人的最新内容 | 只读绑定挂载 |
| `cow` | 可改，改动只留在本应用 | overlayfs |
| `propose` | 同 `cow`，并可提交 | overlayfs + ChangeRequest |
| `rw` | 直接写 | 可写绑定挂载，每个 HomeDir 最多一个应用 |

### 5.2 数据放在哪里

原则：**目录在哪个分区，数据就在哪个分区。**

- **HomeDir 就是现有目录本身**，不复制、不转换。容器外的程序照常使用它。
- **每个分区有一个 `.maze` 工作目录**，主目录所在的分区是 `~/.maze`，其他分区用 `maze storage add` 登记。对某个 HomeDir 的改动层、提交、归档、回收站和撤销备份，都在它那个分区的 `.maze` 里。
- 这样归档、合并、撤销全是同分区改名，不会把大文件搬到别的分区。
- 应用归档时，一个条目在每个有关的分区上各有一个同名目录。先写好计划文件再移动，中断后按计划接着做。
- 一个分区的 `.maze` 只归一套 maze 使用，否则同名应用会看到对方的数据。
- 有登记过的分区没挂载时，所有命令都报错停下。不能跳过它，否则那里的改动会像不存在一样。
- HomeDir 换到别的分区时，已有的未提交改动留在原处，处理完之后才换到新分区。
- **AppState 和缓存**默认放在 `$HOME` 所在分区，计划用 `state.storage` 指定别的 Linux 分区（还没实现）。
- **NTFS 分区**上的目录可以作为 HomeDir，内容留在原处。改动层和 AppState 依赖 Linux 的权限和扩展属性，所以放在 `$HOME` 分区。能否往 NTFS 合并取决于驱动是否支持原子交换，不支持时 maze 会在提交时拒绝。
- **符号链接先解析成真实路径。** `Documents` 之类可能是指向同步盘（例如 OneDrive）目录的链接，应用里仍显示为 `~/Documents/...`。
- HomeDir 之间不能互相包含，也不能包含 `.maze`，否则挂载外层就会暴露内层。

### 5.3 没有快照时怎么保证正确

ext4 和 NTFS 没有快照，所以 overlay 直接叠在正在使用的目录上。主人（包括 OneDrive 同步）随时可能改文件，实测应用看到的情况如下：

| 主人的操作 | 应用运行中 | 应用重启后 |
|---|---|---|
| 原地修改文件 | 看到新内容 | 看到新内容 |
| 新增文件 | 看得到 | 看得到 |
| 替换文件（多数编辑器的保存方式），应用已读过 | 仍是旧内容 | 看到新内容 |
| 删除文件，应用已读过 | 仍能读到 | 消失 |
| 改了应用也改过的文件 | 应用看到自己的版本 | 应用看到自己的版本 |

内核文档把挂载期间改动底层列为"行为未定义，但不会崩溃"。底层对应用只读，所以主人的数据不会受损，代价只是应用可能暂时看到旧内容。不能接受这一点的内容（例如正在写入的数据库）应通过网络连接访问，不要用 overlay 挂载。

**冲突检测靠清单，不靠快照。** 挂载前记录每个文件的路径、inode、大小、mtime 和 ctime，提交时重新比较。实测能发现修改、替换、新增、删除，包括故意保留 mtime 的修改。

清单扫描的耗时：并发扫描 80 万个文件（热缓存）约 0.7 秒，冷缓存时会慢很多。仍然应该挂载具体项目而不是整个代码目录，这更快，也符合最小权限。超过 10 万个文件时给出提醒。

提交与合并：

1. `maze diff abc` 显示改动。改动层里只有新增、修改过的文件和删除标记，可直接作为 diff。
2. `maze submit abc` 冻结当前改动，打包成 ChangeRequest：改动的文件、删除清单、原文件的哈希。
3. 按 HomeDir 的 `accept` 规则决定自动合并、等待确认或拒绝。
4. 合并时逐个文件判断：
   - 主人没改过：采用应用的版本。
   - 双方都改过：报冲突，由用户选用应用的、用主人的，或两份都留。没有快照就没有共同的原始版本，所以第一版不自动合并文本。
   - 应用删了整个目录，而主人在里面新建了文件：删掉其余文件，保留新文件。
   - 只要有一处冲突没解决，整个提交都不合并。
5. 新内容先在目标分区的 `.maze/undo` 写好，再和原文件**原子交换**。换出来的旧文件就是撤销备份。如果换出来的不是预期的版本，说明主人刚好在这一刻保存了，立刻换回并报冲突。
6. 每个文件只产生一次变动，避免 OneDrive 因连续写入而生成冲突副本。
7. 全过程有日志。中途失败或进程被杀，下一条命令会先还原。`maze undo` 用的是同一套还原代码。

无论 `accept` 怎么写，以下改动都要人工确认：shell 启动文件、autostart、systemd、`.git`、`.ssh`、可执行文件和脚本、符号链接、大量删除。否则应用可以借提交在隔离之外执行代码。

已知限制：

- 对只读底层的目录改名会返回 `EXDEV`。`mv` 会自动改为复制加删除，少数程序可能报错。
- ext4 默认没有按目录的硬限额。原型还没有 `quota`，应用可能写满分区。
- 应用能从自己的挂载表里看到主人目录在宿主机上的路径（只有路径，没有内容）。在 k3s 上，`cow`/`propose` 挂载没有这个问题。
- 程序若一直打开着旧文件往里写，合并之后它写的是备份里的那份。

以后若某个目录位于 btrfs 子卷上，可以增加快照作为可选后端，得到完全固定的视图和文本三方合并。

### 5.4 运行中临时授权

静态声明会逼用户把权限开大。补充方式：用户通过 `maze grant abc ~/Downloads/x.pdf` 或文件选择框，只把这一个文件放进应用的 `/run/grants/`，应用退出后失效。

## 6. 网络

- 每个应用有自己的网络空间，默认进出都拒绝。
- 每个 Pod 附带一个转发器：
  - 出：声明 `connect: postgres:5432` 后，本容器的 `127.0.0.1:5432` 转到 postgres。
  - 入：应用只监听 `127.0.0.1` 时，转发器把 Pod 地址上的端口转进去。
- 没声明的端口在本容器内没有监听，直接连接失败，同时被 NetworkPolicy 挡住。
- 两个目标端口相同时，用 `as:` 换一个本地端口。
- 宿主机浏览器通过 `http://<app>.localhost` 访问，由 k3s 自带的 Traefik 转发。
- 访问外网需用 `internet:` 声明。NetworkPolicy 只认 IP，按域名放行需要出口代理，第一版只支持"全开"或"全关"。

目前（第 2 步）的状态：还没有转发器，应用用对方的名字连接，例如 `postgres:5432`。实现上有几点要注意：

- **策略生效有延迟。** Pod 刚启动时网络策略还没装好，实测约有 0.2 秒什么都能访问。所以应用启动前先运行一个 init 容器，反复连接 helper 的端口，连不上了才放行；15 秒后仍连得上就拒绝启动。集群不支持 NetworkPolicy 时也会因此拒绝，而不是悄悄失去隔离。
- **连接要双方都声明**：一方 `connect`，另一方 `listen`。修改声明后立即对正在运行的应用生效，但已经建立的连接不会被切断。
- **不给应用集群的 DNS**，已声明的应用名写进 `/etc/hosts`。否则应用能查到所有服务的名字，还能借域名查询把数据传出去。
- `internet: any` 只包括公网地址，不包括本机、局域网和集群内部。例外是 53 端口，因为域名服务器通常在局域网里。

很多程序把来自 `127.0.0.1` 的连接当作可信来源而不要求登录，这也是不默认全部互通的原因。

## 7. 权限

所有应用 Pod 的默认值：

- 非 root 运行，去掉全部 capability，禁止提权，seccomp 用 `RuntimeDefault`
- 根文件系统只读，只有 AppState、AppCache 和 `/tmp` 可写
- 不挂 k8s 令牌，每个应用一个无权限的 ServiceAccount
- 限制 CPU、内存和进程数（k8s 不能按应用限制进程数，由 kubelet 的 `pod-max-pids` 统一限制）
- 只读挂载要设 `recursiveReadOnly`，否则目录里若还挂着别的分区，那部分仍然可写
- 关闭 `enableServiceLinks`，否则环境变量里会出现其他应用的名字和地址
- `hostUsers: false`（用户命名空间）。**例外**：带 `cow`/`propose` 挂载的应用暂时不能用，因为 overlay 挂载不支持 ID 映射（已实测）
- SSH 只提供 agent socket，不挂 `~/.ssh`
- 不信任的应用可设 `sandbox: gvisor`

## 8. 对象示例

```yaml
kind: HomeDir
metadata: {name: tax}
spec:
  path: Documents/Tax
  node: desktop                  # 数据在哪台机器上
  accept:
    - {from: ledger, paths: ["receipts/**"], merge: auto}
    - {from: "*", merge: review}
---
kind: App
metadata: {name: ledger}
spec:
  image: registry.local/ledger:1.0
  mounts:
    - {dir: tax, mode: propose}
    - {dir: dotfiles, subPath: git, at: .config/git, mode: ro}
  state: {quota: 2Gi, storage: home, retention: {idleArchiveAfter: never}}
  cache: [".npm/_cacache"]        # ~/.cache 默认就算缓存
  listen: [8080]
  connect:
    - {app: postgres, port: 5432}
  internet: none
  devices: []
  sandbox: default
---
kind: AppState                    # 由系统创建，不归 App 所有
metadata: {name: ledger}
spec:
  source: registry.local/ledger
  node: desktop
  storage: home
  phase: Active                   # Active / Idle / Archived / Trashed
```

## 9. 在 k8s 上的实现

| 设计 | k8s |
|---|---|
| 集群 | k3s 单节点，1.36 或更新 |
| App | 自定义资源，由控制器生成 Pod、Service、NetworkPolicy |
| Base | 镜像卷（`volumes.image`） |
| 各种挂载 | 自写 CSI 驱动，内联卷，在节点上完成绑定挂载和 overlay |
| 转发器 | 原生 sidecar（`restartPolicy: Always` 的 init 容器） |
| 合并 | 一次性 Job |

在 CSI 驱动做好之前（第 2、3 步），由 `maze` 命令直接创建 Pod。每次运行有两个：

- **helper**：挂载 overlay，退出时卸载，并充当网络隔离的探测目标。只有它有特权；应用没有 overlay 挂载时，它也没有特权。里面运行的 `maze-node` 是单独的小程序，不含 k8s 的库，方便审查。
- **app**：应用本身，没有任何特权。

`maze` 等到两个 Pod 都删除、overlay 卸载之后才算运行结束，这时才能提交改动。`maze` 自己被杀时 Pod 会留下，之后的命令会拒绝碰这个应用的数据，直到 `maze stop`。

两个要点：

- **数据的生死不交给 k8s。** AppState 不设指向 App 的 `ownerReferences`，否则删 App 会连带删数据。使用内联 CSI 卷，不产生 PV/PVC，也就没有回收策略误删的问题。
- **CSI 驱动要核对身份。** 打开 `podInfoOnMount`，只有 ServiceAccount 与 AppState 主人一致才挂载。特权只集中在这个驱动里，应用和控制器都没有。

磁盘布局（每个分区一份，按需创建）：

```text
~/.maze/                            权限 0700
├── apps/<app>/state/
├── apps/<app>/cache/
├── apps/<app>/layers/<dir>/        overlay 的 upper、work 和清单
├── attic/
├── undo/
└── trash/
```

## 10. 为多机保留的可能

第一版只有一台机器，但以下几点从一开始就按多机设计，因为以后再改代价大：

- **每份数据有唯一 ID 和所在机器**（`node`）。应用调度到它的 AppState 所在的机器。
- **每个 HomeDir 只有一台机器是主人**，不做多主同步。其他机器只能只读访问或提交改动。
- **ChangeRequest 是自包含的包**，不引用本机路径，可以发到另一台机器上合并。
- **应用之间按服务名连接**，跨机器时应用和声明都不用改。

因此保留 k3s：以后加机器只是加入一个节点。跨机器的只读挂载方式留到需要时再选。

## 11. 命令

`import`、`promote`、`grant`、`rebase`、`attic compress` 还没有实现。`adopt` 目前是 `maze apply --adopt`。

```text
maze runtime docker | k3s <kubeconfig>  选择用什么运行应用
maze install | run | stop | rm <app>   安装、运行、停止、卸载
maze import <app> <路径...>            把现有数据复制进 AppState
maze diff | submit | rebase <app>      查看、提交改动，按主人的最新内容重建清单
maze review                            处理等待确认的提交
maze undo <dir>                        撤销上一次合并
maze promote <app> <路径> <dir>        把应用私有内容提升为 HomeDir
maze grant <app> <文件>                临时授权
maze state ls | gc                     查看、清理应用数据
maze attic ls | search | restore | compress   归档
maze adopt <旧数据> <app>              把旧数据交给另一个应用
```

## 12. 验证情况

已在一台 Linux 7.0 的机器上验证：

- ext4 上，overlay 直接叠在使用中的目录上，行为如 5.3 的表格；清单能发现主人的全部改动
- 改动层完整记录新增、修改、删除，底层不变
- NTFS 目录（ntfs-3g）可作为 overlay 底层，改动只写到 Linux 分区
- Docker 的 local 卷驱动能直接挂 overlay，整个原型不需要 root
- 合并在每一步崩溃、每个间隙被主人抢写时都不丢数据；随机测试与独立的三方合并模型一致
- 目录改名返回 `EXDEV`
- 目录在另一个分区时，改动层、提交、归档都留在那个分区；归档在每一步被杀后都能接着做完
- k3s 1.37（在 Docker 里运行，自带的网络策略组件）：未声明的应用间、节点、API、局域网和外网访问，从应用的第一条指令起就全部失败；去掉启动前的检查，测试会报错
- 没有 overlay 的应用可以用用户命名空间，写出的文件仍属于当前用户
- overlay 由另一个 Pod 挂载再传给应用，Pod 删除后不留下挂载
- overlay 挂载不能做 ID 映射，同环境下 tmpfs 可以

尚未验证：

- NTFS 上能否可靠地用 ctime 发现改动，能否原子交换
- OneDrive 客户端对"改名到位"的反应
- 直接装在系统里的 k3s（只测过在 Docker 里运行的）
- k3s 自带的 containerd 是否完整支持镜像卷
- Pod 安全标准的 `restricted` 级别是否允许镜像卷
- 先映射 overlay 的各层再叠加，能否让 `cow`/`propose` 也用上用户命名空间
- gVisor 与 overlay 卷配合是否正常
- GPU 应用在上述权限限制下能否运行

## 13. 实施步骤

| 步骤 | 内容 | 完成标准 |
|---|---|---|
| 1. 文件层 ✅ | overlay + 清单 + Docker，实现 run / diff / submit / undo / rm / attic | 主人和两个应用同时改同一 HomeDir，不丢任何一方的改动，冲突全部标出，撤销正确；卸载、归档、恢复后数据逐字节一致；应用内看不到未声明的路径 |
| 2. k3s ✅ | `maze` 把 App 翻译成 Pod 和 NetworkPolicy | 未声明的应用间访问和外网访问均失败 |
| 3. 转发器 | 双向 localhost 转发 | 未修改的应用可用 `127.0.0.1` 连到声明的服务 |
| 4. 自动化 | CSI 驱动和控制器 | 删除 App 对象后 AppState 仍在；冒名应用挂载被拒 |
| 5. 临时授权 | `/run/grants` | 运行中只增加所选的那个文件 |

第 1 步不依赖 k8s，风险最大，所以先做。原型拒绝使用真实的用户目录。

试点应用：先用一个小的命令行工具，再用一个需要 GPU、第三方插件多的网页应用（例如 ComfyUI），检验"模型只读、输出可写、无外网"。

## 14. 已定的决定（2026-12-29）

1. 第一版不包含图形应用。
2. 以后可能用多台机器，保留可能性，所以继续用 k8s。
3. 闲置归档的期限做成可设置的策略，默认 90 天。
4. 数据留在对应目录所在的分区，不另建分区。
5. 用 Go 编写。CSI 驱动和控制器的框架都是 Go，可以直接复用文件层代码；并发扫描也比单线程快约 6 倍。
