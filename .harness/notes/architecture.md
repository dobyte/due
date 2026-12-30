# Due 框架架构设计

## 1. 文档基线与阅读范围

本文面向游戏服务架构师、业务开发者和运维人员，说明 Due 的模块边界、消息路径、状态归属、并发机制和生产部署约束。分析以当前仓库实现为准，开发指南与 README 用作索引；涉及业务拆分、容量规划和演进的内容明确标为建议。

| 项目 | 基线 |
| --- | --- |
| 阅读日期 | 2026-12-22 |
| 框架版本 | `due.Version = v2.6.8` |
| 代码提交 | `bf18b637f84774f9eed961f278ad43a9d1076c49`，含本轮工作区广播、路由与限流变更 |
| 分支 | `v2-feature-route-handler` |
| 根模块 | `github.com/dobyte/due/v2` |
| Go 要求 | 当前根模块与子模块声明 `go 1.27.0` |
| 组织方式 | 多 Go module 单仓库；本次快照包含 30 个 `go.mod` |
| 分析方法 | 静态阅读入口、集群、协议、并发及插件实现，并对照相关回归测试；未执行部署、测试或性能测量 |
| 第 8.3 节路由补充 | 2026-12-22，基于 `v2-feature-route-handler` 的 `a68a2e89` 及本轮优化，`due.Version = v2.6.8`，全仓库共 30 个 `go.mod` |

文中的“已实现”表示源码中存在相应路径，不等同于对所有故障条件给出保证。README 中的吞吐数字不作为本项目容量预算，旧指南里的默认值也不覆盖当前代码。

## 2. 定位、设计目标与责任边界

Due 是面向实时游戏服务的通信与运行框架。它把玩家连接、业务消息执行、通用微服务和外部基础设施分开，通过容器、接口、路由元数据和可替换实现进行组合。

核心设计可以概括为四个分离：

1. **连接与游戏状态分离**：Gate 管理长连接，Node 管理业务状态；业务服务可以重构和扩展，而不必直接处理 socket。
2. **逻辑寻址与物理连接分离**：业务按 UID、路由、节点 ID 或服务名发起操作，链接器通过定位器和注册中心解析实际地址。
3. **消息执行与外部 I/O 分离**：Node 的串行执行路径适合状态修改，任务池适合并发 I/O，Actor 提供局部状态隔离。
4. **核心接口与供应商实现分离**：注册、定位、配置、缓存、锁、事件、网络和 RPC 可以按部署条件替换。

| 责任 | 框架提供 | 业务工程负责 |
| --- | --- | --- |
| 网络接入 | TCP、KCP、WebSocket、QUIC 连接和回调 | 入口地址、证书、客户端兼容与网关流量调度 |
| 消息处理 | 包格式、路由、编解码接口、Node/Actor 执行路径 | 消息 Schema、路由编号、协议版本、业务错误响应 |
| 用户状态归属 | UID 与 Gate、指定 Node 服务组的绑定关系 | 登录鉴权、唯一登录策略、用户/房间生命周期与迁移 |
| 服务通信 | 内建 DRPC 集群链路及可选 gRPC/RPCX 微服务链路 | 超时预算、幂等、重试策略、服务契约 |
| 状态存储 | 缓存与锁接口及相应实现 | 数据库接入、事务、资产账本、持久化和恢复 |
| 上下线 | 状态发布、关闭钩子、部分任务/会话等待 | 流量摘除、业务排空、停服期限、Kubernetes 等编排 |
| 观测 | 日志、多种输出端、pprof 与基础统计工具 | 指标、追踪、告警、容量与故障演练 |

Due 没有在当前仓库中实现完整的数据库访问层、分布式事务、持久 Actor、自动房间迁移、跨机共识或分布式任务调度服务。`cluster.Master` 是实例类型定义，当前 `cluster/` 下没有与 Gate/Node/Mesh 对等的 Master 组件实现。

源码：[due.go](../../due.go)、[cluster/cluster.go](../../cluster/cluster.go)、[component/component.go](../../component/component.go)。

## 3. 总体架构与通信平面

### 3.1 逻辑视图

```mermaid
flowchart TB
    C[玩家客户端 / cluster.Client] -->|TCP / KCP / WS / QUIC| G[Gate 集群]
    G -->|内建 DRPC：消息与事件| N[Node 集群]
    N -->|transport.Client：gRPC / RPCX| M[Mesh 微服务]
    M -->|内建链接器：Deliver / Push| N
    M -->|内建链接器：玩家推送| G
    N -->|内建 DRPC：玩家回包与广播| G
    R[Registry：实例、地址、路由、状态] -.发现与通知.-> G
    R -.发现与通知.-> N
    R -.服务发现.-> M
    L[Locator：UID 的 Gate 与 Node 归属] -.定位与通知.-> G
    L -.定位与通知.-> N
    L -.定位与通知.-> M
    N --> D[业务接入的数据库 / 持久化服务]
    M --> D
    F[Config / Cache / Lock / Eventbus / Log] -.可选基础设施.-> N
    F -.可选基础设施.-> M
```

图表示逻辑关系，不要求所有项目都部署 Mesh，也不要求每种基础设施都启用。Gate、Node、Mesh 可以在一个进程内组合，也可以作为独立进程部署；同进程组合仍使用各自的组件边界和通信实现，不能据此假定自动切换为函数直调。

### 3.2 三条通信平面

| 平面 | 实现 | 主要负载 | 关键边界 |
| --- | --- | --- | --- |
| 玩家连接平面 | `network` + `packet` | 玩家请求、回包、心跳 | 维护真实连接，受网络写队列与协议大小约束 |
| 集群消息平面 | `internal/link` + `internal/transporter` + DRPC | Gate→Node、Node→Node、Node/Mesh→Gate | 路由与 UID 定位驱动；部分操作是单向入队 |
| 微服务 RPC 平面 | `transport` + gRPC/RPCX | Node/Mesh 等调用注册的服务 | 基于服务描述与服务发现，使用插件的调用/停服语义 |

注册中心和定位器属于控制与寻址基础设施，不承担正常业务消息体转发。`transport/grpc`、`transport/rpcx` 不能直接理解为 Gate→Node 游戏消息通道的可插拔替代品：这条热路径在当前实现中走内建 DRPC。

### 3.3 角色与状态归属

| 角色 | 核心职责 | 进程内状态 | 扩展方式 |
| --- | --- | --- | --- |
| Gate | 连接接入、会话、转发、推送与频道订阅 | socket、CID→Conn、UID→Conn、频道成员 | 增加网关实例承接新连接；已有连接仍归原实例 |
| Node | 路由、事件、业务状态、定时任务、Actor | 路由表、请求队列、Actor、业务内存、绑定用户 | 无状态路由可分流；有状态归属需业务迁移 |
| Mesh | 按服务描述托管微服务 | transport server/client、服务对象、业务自身状态 | 适合不依赖本机玩家会话的服务；状态约束由业务保证 |
| Client | 服务端侧机器人、调试、压测或集群外连接客户端 | 连接、路由回调、事件回调、编解码配置 | 创建多个连接或独立客户端进程 |

Gate 不承载游戏业务状态，但并非完全无状态；Mesh 也不会通过类型系统强制业务无状态。Node 同时支持无状态路由和有状态路由，路由选项才是具体请求的调度依据。

### 3.4 代码组织

```text
due/
├── container.go, due.go         进程生命周期与框架元信息
├── cluster/                    Gate / Node / Mesh / Client 组件
├── network/                    网络接口与四种协议实现
├── packet/                     玩家帧格式与全局 Packer
├── session/                    Gate 本机会话和频道
├── internal/
│   ├── dispatcher/             注册实例到路由/事件表的转换
│   ├── link/                   GateLinker / NodeLinker
│   └── transporter/            Gate / Node 内部服务、DRPC、内部协议
├── transport/                  微服务 Transporter 接口与 gRPC/RPCX
├── core/                       buffer、queue、endpoint、limiter、pool 等
├── task/                       任务池和任务组
├── registry/, locate/          实例发现与用户定位
├── etc/, config/, env/, flag/  启动配置、配置中心与运行输入
├── cache/, lock/, eventbus/    缓存、分布式锁、事件抽象与插件
├── encoding/, crypto/          内容编解码、加解密与签名
├── log/, errors/, codes/       日志、错误链与错误码
├── component/                 通用组件、HTTP、MQTT、pprof
├── utils/                     类型转换、网络、时间、调用等工具
├── benchmark/, testdata/       压测工程、测试和配置样例
└── .harness/                  开发工作流与设计记录
```

根模块承载共享接口和核心实现，子模块按需引入供应商 SDK，减少单一使用者必须拉取的依赖。子模块常通过相对 `replace` 使用本地根模块。从 v2.7.0 起，[统一版本发布流程](../workflows/autorelease.md)将根模块和所有子模块的同版本标签指向同一提交。此前的版本仍需按发布提交核对子模块。

## 4. 应用容器与组件生命周期

### 4.1 组合方式

`component.Component` 定义 `Name / Init / Start / Close / Destroy`，`component.Base` 提供空实现。`Container.Add` 仅按顺序追加组件，不提供依赖图、自动注入、反向关闭或健康探针编排。

`Container.Serve` 的实际执行顺序：

```mermaid
flowchart LR
    A[打印框架信息] --> B[顺序执行全部 Init]
    B --> C[顺序执行全部 Start]
    C --> D[保存 PID / 等待信号]
    D --> E[并发执行全部 Close]
    E --> F[并发执行全部 Destroy]
    F --> G[删除 PID / 清理全局模块]
```

`Serve(true)` 在启动后跳过信号等待并立即进入关闭流程，适用于特定测试或受控运行，不是“启动后立即返回并后台运行”。Windows 监听 `os.Interrupt`，其他平台监听 SIGINT、SIGQUIT、SIGABRT、SIGTERM。

### 4.2 初始化与清理约束

组件初始化通常校验必须注入的插件，失败路径可能调用 `log.Fatal`，而不是把错误返回给 Container。依赖对象及配置应在启动前准备好；Node 路由等注册操作应在允许注册的初始化阶段完成。

关闭阶段并发进行，不保证“先关业务、再关网关”的顺序。Close 等待完成或达到期限后，Container 才发起并发 Destroy。所有组件共享 5 秒销毁窗口。对于实现了 `SetDestroyDeadline(time.Time)` 的组件，Container 在调用原有 `Destroy()` 前传入同一个绝对截止时间。之后清理 eventbus、lock、cache、task、config、etc、log 等全局模块。

`etc.shutdownMaxWaitTime` 的真实语义来自 `xcall.Goroutines.Run`：只有设置为正数才创建超时，`0` 在当前实现中表示无额外超时、等待全部 Close 完成。超时只是 Container 停止等待，不会强制取消仍在执行的函数。因此 Close 超时后，尚未完成的 Close 可能与 Destroy 重叠；业务回调需要能承受这种情形。

**部署建议**：设置明确的正数停服预算，业务排空期限应小于该预算，进程编排器的 termination grace period 应更长；避免在单个回调中同步关闭正在执行该回调的网络服务器或连接。

源码：[container.go](../../container.go) 的 `Serve/closeAllComponents/destroyAllComponents`、[utils/xcall/goroutines.go](../../utils/xcall/goroutines.go) 的 `Run`。

### 4.3 集群实例状态

```mermaid
stateDiagram-v2
    [*] --> Shut
    Shut --> Work: Start
    Work --> Busy: SetState
    Busy --> Work: SetState
    Work --> Hang: Close
    Busy --> Hang: Close
    Hang --> Shut: Node Close 计数清零 / Destroy
```

| 状态 | 含义与实际影响 |
| --- | --- |
| `Shut` | 未工作或已销毁；Gate/Node 的主要 provider 操作拒绝此状态 |
| `Work` | 正常工作；无状态路由优先选取 |
| `Busy` | 调度提示；Gate 仍接受新连接，Node 仍可处理请求；无状态路由在没有 Work 时可回退到 Busy |
| `Hang` | 进入关闭阶段；Gate 拒绝新连接，Node 有状态定向路由仍可能到达；不是统一的入站防火墙 |

Work 与 Busy 可通过管理操作切换；Hang 通常由 Close 引入。Node 正常在 Close 等待计数清零后进入 Shut；若提前进入 Destroy，也会将 Hang 转为 Shut 并释放 Close 等待者，这不证明业务收尾已经完成。其余集群组件主要在 Destroy 时进入 Shut，该图不意味着每个组件逐行实现完全相同。状态更新先影响本地，再尝试刷新注册中心；发布失败可能造成远端视图滞后，不构成分布式原子状态切换。

## 5. Gate、会话与用户身份

### 5.1 Gate 的实际构成

Gate 组合一个 `network.Server`、一个 `locate.Locator` 和一个 `registry.Registry`。启动时依次启动玩家网络监听、内建 Gate RPC 服务、注册自身，再开启位置和实例监听。玩家地址与内建 RPC 地址是两种不同的端点，不应混用。

Gate 上没有 Node 那样的游戏路由 handler：接收消息后从 packet 提取路由和序号，把原缓冲区交给 NodeLinker。Gate 一般不反序列化业务消息体，也不承担游戏规则处理。

### 5.2 身份标识

| 标识 | 作用域与作用 |
| --- | --- |
| GID | Gate 实例 ID，用于跨节点找到玩家所连接的网关 |
| CID | 某网关上的连接 ID；跨 Gate 操作需同时提供 GID |
| UID | 业务用户 ID；绑定后可以据此定位 Gate 与不同 Node 服务组 |
| NID | Node 实例 ID；可以显式定向或由 UID 与服务组查询 |
| Node 服务组 | Node 的逻辑名称/注册 Alias；UID 的 Node 归属按此名称区分 |
| Route | 业务路由编号；玩家包通过它选择处理路径 |
| Seq | 消息序号；用于协议层关联响应，不是资产操作的幂等凭据 |
| PID | Node 本地 Actor 标识，后文说明；不是全局分布式 Actor 地址 |

一名用户可以绑定多个不同服务组的 Node，例如 `player` 与 `battle`；同一服务组记录一个当前 NID。服务组改名会改变定位键的语义，应作为兼容性变更处理。

### 5.3 本机会话与绑定流程

Gate 内部的 `session` 使用按 ID 分片的连接表和用户表，频道订阅表按频道名分片并在发布时读取不可变订阅快照；断连清理在摘除会话映射后执行。`cluster.Conn` 以 CID 操作连接；`cluster.User` 以 UID 操作用户连接。

Gate provider 的 Bind 先更新本机会话，再写 Locator；定位写入失败时，仅在 CID 仍是该 UID 的当前绑定时撤销本机绑定，不会撤销另一连接的替代绑定。同一 CID 的绑定请求串行执行，避免旧请求的回滚影响同一连接上的后续请求。该过程不是跨本机状态和 Redis 的事务，也不意味着被替换的旧连接能够恢复。业务登录应考虑失败返回和状态补偿。

同一 UID 的定位写入、主动解绑和断连清理通过 Gate 内的用户锁协调，不同 UID 可独立执行。Bind 在本机绑定完成后获取锁并确认 CID/UID 仍匹配，再写定位；断连先移除本机会话，再等待先前的定位写入完成后清理，避免晚到的绑定写入留下离线定位。若本机用户表已有替代连接，旧连接断开时保留该 UID 的定位。用户锁不能覆盖 `session.bind`，因为它可能同步关闭旧连接并等待读取同一用户锁的断连回调；排队中的 Reconnect 也会在同一锁内核验当前绑定，连接已移除或 UID 已更换时不再发送。

同一连接更换 UID 时，先清理旧 UID 的定位并有条件地解绑旧身份，再尝试绑定新 UID；旧定位清理失败则返回错误，不继续切换身份。旧、新 UID 的锁分别获取，不同时持有；已被另一连接接管的旧 UID 不受影响。新 UID 绑定失败时不会恢复已经清理的旧身份。

Gate Destroy 先切换 Shut 以拒绝新业务请求，内部断连清理仍可解除定位并发送 Disconnect。停止网络服务器及安全关闭协程后，Destroy 等待已接纳连接的断连回调完成，再并行等待各条 Gate → Node 连接将已入队的消息写入套接字，最后停止 linker 并取消组件 context。每条连接使用本地队尾标记，最后一批写入结束后才确认。该确认不代表 Node 业务处理成功。

Gate 使用容器传入的销毁期限，独立调用 Destroy 默认从调用起计 5 秒。注册中心、定位清理等请求各自最多等待 3 秒，并在总期限前 1 秒取消，为断连通知留出时间。连接接纳与进入 Hang/Shut 共用互斥锁，保证等待阶段不会新增连接计数。断连回调完成后，各连接共享最多 3 秒的写入时间。队尾标记入队只受停服期限和连接取消影响，普通命令仍沿用原写超时。

总期限前 500 毫秒，Gate 结束断连等待并强制关闭仍未排空的 Node 客户端。监听退出最多等到总期限前 100 毫秒。超时或连接故障仍可能丢失事件。没有返回的外部 Stop 调用和忽略上下文取消的插件仍可能拖延销毁，容器无法强制终止这类调用。

同一 Gate 内，UID 已绑定另一连接时，新绑定替换旧连接并强制关闭旧连接；断开回调检查用户表仍指向自身，避免旧连接移除新连接的映射。跨 Gate 的覆盖关系依赖 Locator 通知及链接器处理，不能把通知当成严格同步的全局唯一登录锁。

`Connect` 是连接建立事件；`Reconnect` 在 Gate 绑定 UID 成功后触发，也可能出现在首次登录绑定，并不证明框架恢复了断线期间的业务状态。Disconnect 会清理会话、尝试解绑定并通知相关 Node，事件处理属于异步链路。

### 5.4 推送、组播与频道

Gate 内部的 session 支持 push、multicast、broadcast、subscribe、unsubscribe、publish。频道成员存储在具体 Gate 的内存中，断开连接时移除；跨 Gate 发布由链接器扇出，不是持久消息订阅系统。

按 UID 订阅或退订且没有指定 Gate 时，[GateLinker](../../internal/link/gate.go) 对单个目标直接执行定位和 RPC。多个目标共享同一个任务函数，各任务通过原子计数领取一个下标。重复 UID 仍逐次并发执行，首个错误会取消同批次的其他任务。两条路径共用定位和重试规则。

按 UID 间接多播时，每个目标仍独立定位和重试。调用方可取消、需要 ACK 且目标数至少为 128 时，按目标下标轮流使用 8 个子上下文，减少并发等待同一个取消通道的竞争。每个 RPC 独立计算超时，调用方取消时所有组都会收到通知。分组不限制并发数，也不合并重复 UID。

GateLinker.Stat 每次读取一份 Gate 地址快照。没有 Gate 时返回零，单个 Gate 直接查询，多个 Gate 并发查询。多 Gate 查询沿用部分成功规则，成功计数总和大于零时返回该值，否则同时返回查询错误（如有）。

同一频道的 CID 和 UID 订阅操作在频道分片锁内同步更新连接属性和成员表。成员表保留订阅时的 CID。Gate 单播、多播、广播和频道发布都携带捕获的 CID，避免连接对象复用后将旧消息发送给新连接。广播逐个读取会话分片，把连接和 CID 追加到同一个切片。多播和广播按容量分档复用临时切片，全部发送任务结束后清空连接引用再归还。容量超过 4096 或收集期间发生扩容的切片不归池。多播超过 4096 个目标时，先收集前 64 个目标。若全部命中且会话数不少于目标数，则直接预留全量空间，否则先使用容量为 4096 的池化切片。再有命中超出容量时，按剩余目标数上限扩容一次。每个目标只查找一次，保留重复目标和原顺序。频道发布使用独立的只读订阅快照。会话计数只用于预估容量，缓冲区的释放次数以实际快照长度为准。多播、广播和频道发布在锁外发送，单连接直接推送。多个目标且未要求断开时，Gate 先通过可选的 `TryPushIf` 尝试按 CID 立即入队。队满、连接锁忙、加密连接或缺少该能力时，交给每批最多 64 个任务动态领取。只有部分连接需要重试时，按实际未完成的数量分级扩容，少量重试的初始容量最多为 32，替换切片后立即归还可复用的旧切片。全部连接均需重试时直接沿用原快照。要求断开的批次始终使用原有任务池。每个目标消费一次缓冲区引用，推送失败时由 Gate 释放，成功时由网络层释放。只有推送成功才执行请求的断开操作。

内置 TCP、KCP、WebSocket 和 QUIC 服务端连接提供可选的 `PushIf(id, buf)` 和 `GraceCloseIf(id)`。传输层在锁内核对 CID 后入队，优雅关闭在等待写队列排空后再次核对 CID。加密连接将原 CID 传递到密文入队步骤。强制关闭使用 `CloseIf(id)`。这些可选方法不改变 `network.Conn` 接口。未实现可选方法的插件只能在调用前检查 CID。若插件会复用连接对象，须实现相应方法才能消除检查与操作之间的竞态。

返回成功或成功数量通常表示相应入队路径成功，不代表所有玩家已经读取或处理。部分失败应结合成功计数和日志判断；需要业务确认的房间指令或资产通知应另建应用层 ACK/补拉协议。

源码：[cluster/gate/gate.go](../../cluster/gate/gate.go)、[cluster/gate/proxy.go](../../cluster/gate/proxy.go)、[cluster/gate/provider.go](../../cluster/gate/provider.go)、[cluster/gate/session.go](../../cluster/gate/session.go)。

## 6. Node、路由与端到端消息链路

### 6.1 Node 的运行时组成

Node 内部包含 Router、Trigger、函数任务队列、Scheduler、Proxy、内建 Node RPC server，以及可选的微服务 transport server。Router 承接业务请求，Trigger 承接连接事件，Scheduler 管理本机 Actor；Proxy 将通信与定位细节封装为业务 API。

Node 可以仅处理无状态请求，也可以承载玩家、房间和战斗状态。是否采用有状态路由、是否转入 Actor、是否执行异步 I/O 是三个独立选择。

### 6.2 路由元数据与选择策略

Node 将注册的路由能力写入 `registry.ServiceInstance.Routes`。Gate/Node 链接器通过发现快照构建路由表，而不是在每次请求时从注册中心查整张表。

| `RouteOptions` 字段 | 已实现机制 | 业务仍需处理 |
| --- | --- | --- |
| `Internal` | 发现路由路径禁止 Gate 调用该路由 | 内网访问控制及业务调用权限 |
| `Stateful` | 以 UID 与 Node 服务组定位 NID；Node provider 再核对实际绑定 | 业务状态创建、加载、迁移及异常恢复 |
| `Authorized` | 发现路由路径要求 UID 非零 | Token 验证、身份真实性、资源权限与风控 |
| `Middlewares` | 按顺序拦截和推进 handler | 请求校验、指标、幂等、错误响应等统一逻辑 |

无状态路由优先从 Work 实例中选择；没有 Work 时回退 Busy；Hang 不参与普通无状态选择。支持 random、rr、wrr。显式 NID 或已绑定 NID 的定向路由可以找到 Work、Busy、Hang 中的目标。

指定 NID 的直连分支不经过所有发现路由策略检查；Node provider 对 Stateful 路由核查位置，但并未把全部 Internal/Authorized 标志当作每次本地执行的统一鉴权器。因此这些选项是路由政策的一部分，不能替代业务鉴权中间件或内网安全。

每次刷新时，同一服务实例的路由与事件共用本次快照的只读端点。当所有实例的路由 ID 集合相同，或这些集合可分为互不相交的组时，每组路由共享本次快照内的只读端点列表与实例索引。分组按完整的 ID 集合判定，与别名和 ID 顺序无关。实例内有重复 ID 或集合部分重叠时，整个快照回退到逐条插入。端点解析失败的实例不参与投递，组内首个有效实例提供各路由的元数据。每条路由独立维护元数据、轮询计数器和动态权重。未指定实例且只有一个可用端点时，随机和轮询策略直接返回该端点。wrr 首次选址时，同一索引组内只计算一次不可变的选址序列或双端点选址参数。各路由仍独立推进选址，快照之间不复用序列。非正权重按 1 处理，平滑加权分数相同时优先选择快照中靠前的端点。等权时直接轮询。不等权时先用最大公约数归一化，归一化权重之和为周期长度。

- 周期不超过 1024 时预计算完整平滑序列。每张预计算表最多保存 1024 个端点指针。
- 周期更长时，双端点且周期不超过 `2^32-1` 的路由根据累计配额直接选址。归一化后最大和最小权重相差 1 且端点不超过 1024 个时，可保存一轮按权重从高到低、同权保持原顺序的端点列表。每个周期由若干完整轮次和最后一轮高权重端点组成。这两种路径与完整序列一样通过原子计数器取号。
- 其余长周期逐次计算并按路由加锁。归一化权重和或中间分数可能超出 64 位整数范围时使用大整数逐次计算。

发现侧路由表以 Route ID 为键，多个实例应对同一编号发布一致的服务组和选项。不同服务组复用同一编号会发生能力混合，而不是得到天然命名空间隔离。**建议**统一管理 Route ID、Schema、服务组和兼容性版本；同组副本发布相同契约。

源码：[cluster/node/router.go](../../cluster/node/router.go)、[cluster/node/provider.go](../../cluster/node/provider.go)、[internal/dispatcher/dispatcher.go](../../internal/dispatcher/dispatcher.go)、[internal/dispatcher/route.go](../../internal/dispatcher/route.go)、[internal/link/node.go](../../internal/link/node.go) 的 `doRPC`。

### 6.3 玩家请求与响应

```mermaid
sequenceDiagram
    participant C as Client
    participant G as Gate
    participant L as NodeLinker
    participant N as Node Provider / Router
    participant H as Handler / Actor
    C->>G: Due packet：Route + Seq + Payload
    G->>L: CID + 本机绑定 UID + 原 packet
    L->>L: 查路由 / 定位 NID / 选 endpoint
    L->>N: DRPC Deliver（内部 seq=0）
    Note over L,N: 发送成功表示本地入队，无 Node 处理 ACK
    N->>N: Unpack / 有状态归属校验 / 入 Router 队列
    N->>H: 调度 Context
    H->>G: Response：原 Route + Seq，经 GateLinker
    G->>C: Session / 外网写队列 / packet
```

1. 客户端按 codec 编码消息，可选 payload 加密，再封成 packet；裸 `[]byte` 可跳过序列化。
2. Gate 使用连接对象的 CID/UID，提取 Route/Seq 并转发完整 packet。UID 不由玩家包自行声明。
3. NodeLinker 使用发现路由和用户归属解析 endpoint，按地址取得连接池；Deliver 使用 CID 选择池内连接。
4. Node provider 解包并对 Stateful 校验 `UID + 当前服务组 + 当前 NID`；成功后进入 Router。
5. handler 通过 `Context.Parse` 解密/反序列化；Gate 来源才执行相应公网解密路径。[类型化路由处理器](../../cluster/node/README-ZH.md)可按函数签名自动解析请求并在正常返回后回复，原有 `RouteHandler` 仍由业务自行控制。
6. `Response` 复用原 Route/Seq，通常按 GID+CID 回原连接，再由客户端路由回调处理。

`Reply` 不总是回玩家：它按请求来源选择 Gate、源 Actor 或源 Node。`Response` 也不是框架自动维护的同步 Promise；业务要自行决定应答时机、错误格式及超时处理。投递错误可能仅在转发侧记录日志，不自动转换为可供玩家理解的错误包。

入站 Node Context 默认由 `WithContextFunc` 或 `context.Background()` 建立，不自动沿用 provider 的 transport context；调用方的 deadline、取消和 trace 信息需要显式传递或重建。

### 6.4 成功返回和 ACK 的定义

| 操作 | 成功表示 |
| --- | --- |
| 裸 `network.Conn.Push` | 本连接写队列已接纳 Buffer |
| 内部 Node Deliver/Trigger | DRPC 发送队列接纳命令；默认内部 seq=0，不等待 Node ACK |
| Gate 推送 `Ack=false` | 内部发送队列接纳命令 |
| Gate 推送 `Ack=true` | Gate provider 已执行对应会话操作；正常推送是外网写队列接纳 |
| 跨 Gate 多播/广播 `Ack=true` 返回的数量 | 成功接纳推送的会话数量；`Ack=false` 正常返回 0，不提供成功数量，0 不代表未推送 |

按 UID 间接调用 Gate 时，若发送前找不到网关端点，调用方会清除仍指向该网关的位置缓存，再定位一次。若新位置也没有端点，同样清除失效缓存并返回错误。端点缺失、会话不存在和按 UID 查询得到离线结果共用一次重新定位机会。在线查询回查到同一 Gate 或无绑定时保留离线结果，定位到其他 Gate 才再次查询。ACK 推送收到会话不存在时，只有目标 Gate 改变才重发，定位到原 Gate 时保留本次推送的会话错误。超时或断链不会触发重新投递。显式指定 GID 的调用不会自动切换网关。

Node 和 Mesh 未指定 GID 的 UID 多播仍逐个目标发起独立 RPC，重复的 UID 逐次投递。无 ACK 时每批最多 16 个协程动态领取目标，全部协程等待定位或入队时，剩余目标需要排队。带 ACK 时每个目标独立并发等待响应和执行重定位。单个目标失败不会取消其他推送。开启 ACK 后，部分成功时只计成功数，全部失败时返回 0 和错误。解绑仍允许同一 Gate 上的会话已不存在。

以上均不表示玩家已收到、解码或执行业务。对于需要确认的状态变更，业务协议应另设 request ID、应用层 ACK、补拉和去重。公网 Seq、内部 RPC seq、事件 ID 是不同概念，不应共同充当事务提交凭据。

源码：[cluster/client/conn.go](../../cluster/client/conn.go)、[cluster/node/request.go](../../cluster/node/request.go) 的 `Parse/Reply/Response`、[internal/transporter/node/client.go](../../internal/transporter/node/client.go)、[internal/transporter/gate/client.go](../../internal/transporter/gate/client.go)。

## 7. 并发模型、Context 与 Actor

### 7.1 三种模型通过 API 组合

Node 只有一个 `dispatch` goroutine，通过 `select` 消费函数任务、路由请求和事件三个独立队列。同步 handler 在这一执行域串行运行；它不是固定 OS 线程，三个队列之间也不存在统一全序或优先级保证。

| 业务选择 | 实际运行位置 | 合适场景 | 状态访问约束 |
| --- | --- | --- | --- |
| handler 直接处理 | Node dispatcher | 短逻辑、进程内共享状态调度 | 保持所有相关访问在同一执行域 |
| `ctx.Task` | 全局任务池，必要时降级到独立 goroutine | 数据库、HTTP 等并发 I/O | 共享业务数据仍需锁、消息回投或其他同步 |
| `ctx.Next` / `Actor.Next` | 目标 Actor dispatcher | 玩家、房间、战斗的局部状态 | 同 Actor 的消息与函数任务串行，但队列间无统一全序 |

代码没有用于切换 single/multi/actor 的统一模式开关；一个 Node 可同时使用三种方式。Stateful 仅保证节点亲和性，不自动选择 Actor，也不承诺跨请求互斥事务。

```mermaid
flowchart LR
    R[Router / Trigger / Tasker] --> D[Node dispatcher]
    D --> S[直接执行短逻辑]
    D -->|ctx.Task：转交 Context| P[任务池 worker]
    D -->|ctx.Next：转交 Context| A[Actor mailbox / dispatcher]
    P -->|Invoke 或独立消息| D
    A -->|外部 I/O 后回投| A
```

### 7.2 Context 是受管理的短生命周期对象

request、event、middleware 使用对象池。Context version 标记执行阶段，避免旧阶段在对象已经转交后重复回收；它不是任意并发读写的安全屏障。

- `node.Handle` 在注册时按消息类型或有序请求响应类型对取得共享池，自动回复完成后清零回收。`node.Async` 将解析、业务调用、响应和回收一并交给 `ctx.Task`。`node.NoPool` 分开分配请求和响应，不延长 Context 或接收缓冲区的生命周期。
- 显式启用 [`node.ReuseProtoBytes`](../../cluster/node/README-ZH.md#按路由复用-protobuf-字节) 时，符合条件的单个 proto3 `bytes` 字段复制到独立的池化缓冲区，处理器退出及自动响应完成后归还。未启用时和 `node.NoPool` 仍走原解码路径。
- 普通处理器调用 `ctx.Task` 交出同一个 Context，随后应立即返回。每个 Context 最多一次 Task，不能与 Next 混用。任务被接受时取消原阶段的延迟回调。Task 不返回提交状态，Node 已进入 Shut 时不调度任务，原延迟回调保留。
- 执行 `Defer` 前先分离本阶段的回调链。回调内成功转交 Task 或 Actor 后，旧链停止执行剩余回调，新阶段的回调独立保留。Actor 入队失败时恢复原链。事件 `ctx.Next()` 成功返回时取消此前的回调，之后注册的回调仍可执行。
- 前置和后置路由钩子只借用请求。钩子内的 Task 使用独立的 Context 副本，副本回收时跳过后置钩子。钩子和它们的任务不能通过 `ctx.Next` 或 `Actor.Next` 转交请求。异步前置任务可能和主路由并发执行。
- `Actor.Next` 成功后 Context 归 mailbox；失败时撤销阶段变更，所有权仍在调用方。成功后不得继续访问或自行释放原 Context。
- `Clone` 复制请求元数据；字节与 Buffer 复制内容，普通对象可能通过 JSON 序列化路径克隆；标准 `context.Context` 引用仍共享。
- Node Context 内部请求消息可能持有池化 Buffer，处理阶段结束时会释放。异步持有 Context 必须采用受支持的转交或复制方式，不能只把接口变量存入业务对象；解析后的业务值是否独立仍需按 codec 和字段类型判断。Client Context 另提供 Data，它返回的内容也受接收 Buffer 生命周期限制。
- 中间件的 `Next` 决定是否推进，不调用可以短路。中间件对象返回后立即回池，不得捕获它供异步调用。
- post-route handler 位于最终回收阶段；Task/Actor 转交后它可能在 worker 或 Actor 执行域运行，不能假设始终属于 Node dispatcher。

**业务建议**：handler 内解析为业务值，短暂修改本执行域状态；慢 I/O 只带必要的值和独立超时，在完成后回投结果，同时检查状态版本和对象是否仍存活。

### 7.3 Actor 的寻址与调度

Actor 的 PID 由 `kind/id` 组成，存于当前 Node Scheduler 的本地表中。每个 Actor 拥有消息 mailbox、函数队列、dispatcher、Processor、用户绑定与处理器。框架没有对应的跨 Node Actor 注册、持久 mailbox 或自动迁移协议。

请求经 Scheduler 按 `Route → Kind`、`UID + Kind → Actor` 定位；绑定表按 UID 分成 256 个分片，分片内按 Kind 组织 UID 到 Actor 的映射，最后一个用户解绑时移除该分片内对应的 Kind 表。同一 UID 可绑定多个 Kind，每个 Kind 对应一个当前 Actor。重新绑定同一 Kind 时，Scheduler 在 UID 分片锁内同时更新用户映射和 Actor 的反向记录。旧 Actor 销毁时只清理仍归它所有的绑定。请求缺少 UID、路由映射或绑定时返回具体错误。

事件 `ctx.Next` 向注册了该事件的所有可调度 Actor 投递，不按 UID 过滤。Scheduler 按事件缓存只读订阅快照，成员变化后由下一次分发重建。每次投递仍在锁外为各订阅者单独 Clone。事件对象回收时清空延迟回调和取消状态，保留空链供下次使用。调度器先尝试立即入队，暂时无法投递的副本由调用方和整个 Scheduler 共享的最多 15 个辅助协程重试。默认每个目标沿用自己的写超时，全部尝试结束后同步返回。失败副本由框架释放，事件 Next 不汇总返回各 Actor 的错误。单个慢目标仍会影响 Node 同步调度，连续同步广播保持先后次序。

`node.WithEventBroadcastTimeout` 或配置 `etc.cluster.node.eventBroadcastTimeout` 可限制一次事件广播的累计等待时间，默认 `0s` 关闭。正值从广播开始计时，仍先尝试所有目标的即时入队。重试受共享截止时间和各自写超时约束，先到者生效。截止时放弃尚未成功的重试并回收副本，不撤回已入队消息。遍历、复制和回收仍消耗时间，整个调用可能超过等待预算。

`Proxy.EventBroadcastStats()` 返回 Node 存活期内有订阅者的广播完成次数、累计耗时、首次未能投递而进入重试的目标数、因共享截止时间而失败的目标数。各项为独立采样的累计值。

`Proxy.ActorQueueStats()` 按 Kind 汇总当前注册 Actor 的消息队列深度、容量、进入等待路径次数、超时和失败次数。失败包含队列写超时与共享截止时间导致的失败，按存活实例累计，移除 Actor 后相应计数也会移除。采样遍历全部注册 Actor，适合定期采集。Actor 或 Node 执行 Destroy 时会中断等待中的消息写入，包括未设置写超时的情况。已入队消息仍按原有生命周期处理。

多个 Kind 不应竞争同一 Route 的映射。Actor 创建后的动态处理器注册通过任务队列提交，API 返回并不一定意味着路由已生效；需要明确的初始化完成屏障。

### 7.4 Invoke、Timer 与销毁边界

Node 和 Actor 的 Tasker 共用任务对象池。任务执行或取消后清空回调和等待组引用再归池。各自的队列、容量和关闭状态独立，每次同步提交单独创建等待组。

| API | 已实现语义 |
| --- | --- |
| `Proxy.Invoke` | 回 Node 函数队列；默认不等待 |
| `Actor.Invoke` | 回 Actor 函数队列；默认不等待 |
| `ctx.Invoke` | 根据当前 Actor 归属选择执行域 |
| `Invoke(..., true)` | 等待函数完成；同 dispatcher 内检测到自调用则直接执行 |
| `AfterFunc` | timer goroutine 执行，不自动保持 Node/Actor 串行状态约束 |
| `AfterInvoke` | 定时后回到指定 Node/Actor 执行域 |

同队列自等待防护不能解决 Node 与 Actor 互相同步等待的循环；入队超时也不限制已入队函数的执行时长。跨执行域应优先采用异步请求和结果回投。

`Actor.Destroy()` 只移除当前实例，旧句柄不能销毁同 PID 的新实例。`Proxy.Kill` 按 PID 移除当前注册的实例。若销毁先于 Start 取得执行权，框架跳过 Start。若 Start 正在运行，销毁会先关闭队列、清理剩余 Context 和事件订阅，等 Start 退出后再调用 Processor.Destroy 并释放 Node 等待计数。Start 内可以调用自身的 Destroy。

Actor 的生命周期回调可以在 dispatcher 之外执行。销毁不会等待已运行的 handler 退出。Node Destroy 也没有自动遍历并销毁所有 Actor。

**业务建议**：先在 Actor 执行域标记业务终结、停止新工作、保存数据并处理状态版本，再由受控路径销毁；不要把 Destroy 当成“mailbox 全部处理完毕”的屏障。Actor 对象及 Timer 都应按一次生命周期管理。

`Actor.Push` 先经 Node Router，携带源 Actor PID；回复定向回发送 Actor。直接 `Actor.Deliver` 不保留该源 PID，防止应答再次反馈同一 Actor。这是异步消息机制，不是自动等待应答的 Actor Ask。

源码：[cluster/node/node.go](../../cluster/node/node.go)、[cluster/node/context.go](../../cluster/node/context.go)、[cluster/node/request.go](../../cluster/node/request.go)、[cluster/node/event.go](../../cluster/node/event.go)、[cluster/node/middleware.go](../../cluster/node/middleware.go)、[cluster/node/scheduler.go](../../cluster/node/scheduler.go)、[cluster/node/actor.go](../../cluster/node/actor.go)、[cluster/node/timer.go](../../cluster/node/timer.go)。

## 8. 玩家协议、网络后端与缓冲区所有权

### 8.1 玩家 packet 格式

默认数据帧：

```text
[size:4][header:1][route:2][seq:2][payload:0..5000]
```

| 字段 | 当前机制 |
| --- | --- |
| size | 不包含自身 4 字节，包含其余头部和 payload |
| byte order | 默认大端，可统一配置为小端 |
| header | bit7 为 heartbeat，bit6 表示心跳时间，bit0 为 security handshake；普通数据为 0 |
| route | 支持 1、2、4 字节，默认 2 |
| seq | 支持 0、1、2、4 字节，默认 2；0 表示不编码序号 |
| payload | `etc.packet.bufferBytes` / `WithBufferBytes` 限制编码、加密后的正文，默认 5000 字节 |
| heartbeat | `[size:4][header:1]`，可选额外 8 字节服务器时间，默认不带时间 |

默认最大完整数据帧为 5009 字节；5000 是正文上限，不是整个帧上限。默认 2 字节 Route/Seq 的发送检查使用有符号范围，建议协议统一约定非负 `0..32767`；不能据两字节就宣称所有 `uint16` 值都可发送，也不要依赖负值在不同位宽下往返一致。

`packet.Read` 读取完整帧；`ExtractRouteSeq` 只检查和提取；`UnpackMessage` 用 `Slide` 移动 Buffer 视图，并不另复制正文。`packet.SetPacker` 可以替换全局封包逻辑，应在启动前完成配置，所有客户端、Gate 和 Node 采用兼容设置；当前没有协商不同 Packer 版本的通用握手。

Client 在首次启动前持注册锁构建路由表。开始安装网络回调后，接收路径直接读取已发布的路由快照。即使 Destroy 后状态再次变为 Shut，后续路由注册仍通过复制发布新表，避免改变在途回调正在使用的快照。

Codec 与包格式分开：packet 解决帧边界、路由和序号；codec 解决 payload 对象序列化；Encryptor 解决指定路径中的 payload 加解密。内网传递裸 `[]byte` 的部分路径直接透传并跳过后续加密，不应假定任意 raw byte API 都自动执行相同变换。

源码：[packet/options.go](../../packet/options.go)、[packet/packer.go](../../packet/packer.go)、[packet/packet.go](../../packet/packet.go)、[encoding/codec.go](../../encoding/codec.go)。

### 8.2 四种网络后端的差异

| 后端 | 当前实现特点 | 选择与限制 |
| --- | --- | --- |
| TCP | bufio 解包、独立读写 goroutine、批量 scatter write、TLS/ProxyProtocol 支持 | 成熟长连接方案；需关注队头阻塞与代理配置 |
| KCP | UDP session，支持 MTU、NoDelay、窗口等参数 | 需结合丢包和移动网络测量；当前建连传 nil cipher、FEC=0/0，不是默认加密/FEC |
| WebSocket | HTTP Upgrade、TLS、Origin、压缩；BinaryMessage 解析 Due packet | 适合浏览器；TextMessage 不作为 Due 消息处理，组合 Buffer 发送可能 flatten |
| QUIC | TLS 必需，ALPN `due-quic`，每连接绑定一个双向 stream | 当前不使用 datagram，也不提供多游戏流并行调度；仍需应用层协议 |

TCP 默认最大连接数 5000、写队列 1024、心跳间隔 10 秒、resp 心跳；写超时、授权超时、关闭超时默认 0。其他后端必须按各自 options 核对，不能把 TCP 默认参数直接当全网统一值。

公网服务器可响应式或定时推送心跳；心跳关闭不等于 TCP/QUIC 传输层完全没有保活行为。QUIC 首次 Dial 用心跳宣告 stream，使服务器能够先推送；其 transport keepalive 与应用心跳配置也有独立作用。

授权超时判断是否及时绑定 UID，不替代账号 Token 验证。网络连接的 graceful Close 主要排空写队列后关闭，Force Close 中断底层 I/O；两者都不承诺玩家已处理消息。TCP 的正值 `closeTimeout` 从尝试写入关闭标记前开始计时，覆盖满队列等待和最后一批写出。超时会关闭该次连接的套接字，业务回调仍需自行退出。回调中同步关闭自身执行链可能阻塞，应通过异步受控路径操作。

### 8.3 Buffer 与零拷贝边界

`core/buffer` 包含池化 Bytes、Writer 和组合式 NocopyBuffer。Bytes 使用视图游标，NocopyBuffer 可挂载多个片段，通过 `VisitBytes` 支持分片写出；多片段调用 `Bytes()` 可能分配并合并，因此“减少复制”比“端到端零复制”更准确。

多播、订阅和取消订阅等请求通过 `Writer.WriteInt64s` 批量写入目标 ID。多个值采用标准大端字节序时一次预留连续空间并统一更新写入位置，单值及其他字节序沿用逐值写入逻辑。

内建 Gate 通过 `NewServerWithBorrowedTargets` 启用[目标切片复用](../../internal/transporter/internal/protocol/targets.go)。接收端校验请求后，按容量分档借用 1 至 16,384 个 ID 的切片，在 Provider 返回后归还。更大的列表和普通 `NewServer` 使用独立切片。Provider 如需异步保留 ID，必须使用普通构造方式或自行复制。

多播正文可在 Provider 返回后继续由多个连接共享。接收缓冲区容量至少为 32 KiB、正文非空且不超过 4 KiB 时，[Gate 传输层](../../internal/transporter/gate/server.go)在分发前将正文复制一次并释放原帧，避免慢连接长期占用目标列表所在的大块内存。

Push、Multicast、Broadcast、Publish 的响应，以及 Bind、Unbind、GetIP、Disconnect、Subscribe、Unsubscribe、Stat、IsOnline、GetState、SetState 和 Trigger 的请求和响应由单段 Writer 直接入队，失败时仍由 DRPC 释放。Node Trigger 仍按 CID 选择连接，默认不等待响应。

[DRPC 服务端](../../internal/transporter/internal/drpc/server.go)复用异步管理命令的任务对象，处理结束后清空连接、处理器和请求引用再归池。请求缓冲区仍由处理器释放。Push、Multicast、Broadcast、Publish、Deliver 和 Trigger 继续在读取协程内同步执行。

Push 请求在独占的 Bytes 缓冲区且预留空间足够时原地写入包头。共享的 Bytes 或预留空间不足时，传输层为每个目标借用一个[双段推送帧](../../internal/transporter/internal/protocol/push_frame.go)。各帧独立保存包头和读取位置，各持有正文的一次释放权。写完、写入失败或清理队列时，帧释放正文引用并清空指针后归池。其他缓冲区继续使用原分段编码。带 ACK 的 Push 保留轮询选连接方式。Writer 与非空原始字节切片组成的双段缓冲区将容器和两个节点合并分配，原始字节仍由调用方提供，发送完成前不能修改。

无 ACK 的 Broadcast 和 Publish 在分发前构造一次[完整请求帧](../../internal/transporter/internal/protocol/fanout.go)，内部序列号为零。独占缓冲区的预留空间足够时原地写头，否则使用分段帧。各网关只读共享同一帧，每个目标持有一次释放权，建连或发送失败也会释放。带 ACK 的广播和发布仍由各网关客户端分别分配序列号并等待响应。

TCP 和内部 DRPC 的写协程在同步写入期间借用各段字节。单段直接调用 `Write`，多段使用 `net.Buffers.WriteTo`。写完或发生写错误后，清空分段引用并释放本批 Buffer。TCP 写协程取出单个非空 `*buffer.Bytes` 且队列无积压时，跳过批次组装，沿用原写超时和释放规则。TCP 初始预留 4 条消息和 8 个分段，按需增长，每批最多取 64 条消息。TCP 和 DRPC 每个写协程最多保留 256 个分段的切片容量。实际分段数在上限内但扩容超过上限时，换成容量 256 的切片供后续复用。超过 256 段仍完整写入本批，随后丢弃该切片。

| 边界 | 所有权规则 |
| --- | --- |
| `network.OnReceive` 的 Buffer | 注册的接收方负责释放；没有接收回调时网络层释放 |
| 裸 `network.Conn.Push` 成功 | 所有权交网络层，调用方不能再使用或释放 |
| 裸 `network.Conn.Push` 失败 | 所有权仍在调用方，必须释放 |
| `session.push` | 包装层处理会话不存在及裸 Push 失败时的释放 |
| 内部 DRPC Call/Push | 内部层失败路径也可能释放其命令 Buffer；不能套用裸 network 的释放规则再次释放 |
| 广播共享 Buffer | 发送前设置 `Delay(n)`，每个消费者负责一次释放，期间内容必须不变 |
| 本地 Actor 的 `Push` 和 `Deliver` | 未配置加密器时，内置 Protobuf 编码结果为 1 字节至 64 KiB 的消息可直接写入池化 Buffer。请求处理结束或入队失败时释放，跨队列传递的仍是编码后的消息 |
| Node 异步路由钩子 | 独立复制正文及已缓存的明文。`[]byte`、`*buffer.Bytes`、`*buffer.NocopyBuffer` 的正文和明文各自在 1 字节至 64 KiB 时可使用池化副本。释放前清空池化明文及可能包含明文的池化正文。公开的 `Context.Clone` 仍独立复制字节 |

Client、GateLinker 和 NodeLinker 共用[池化编码实现](../../internal/packetbuf/encoder.go)。Client 在默认打包器、内置 Protobuf 或 JSON 且未开启会话安全和静态加密时，直接向预留包头的 Buffer 编码结构化消息。Client 初始容量为含包头的 128 字节，同一个 Client 下的连接共享容量提示。原始字节、空载荷、自定义编解码器和自定义打包器沿用原有发送流程。

GateLinker 和 NodeLinker 在默认打包器下分别为 Push 和 Deliver 预留传输头。内置 Protobuf 和 JSON 无需加密时，初始缓冲区为含预留头部的 256 字节，已知长度的字符串可直接申请更大容量。自定义 Appender 仍按初始正文 1024 字节处理。编码结果超出初始缓冲区时沿用分段打包。内置编解码器打包成功且正文与预留头部合计不超过 64 KiB 时，记录容量提示。该上限只约束容量提示，消息大小仍由 Packer 校验。

如果 `Appender.Append` 返回偏移切片，且结果长度在原目标容量内，编码器先把内容复制回持有的缓冲区再打包。只有结果长度超过原目标容量时，才会提前归还原缓冲区并使用分段打包。

- Protobuf 按路由号低 14 位设置位图。命中后测量当前消息，多个路由共享同一位时不会互相清除提示。
- JSON 使用两组各 256 个槽位。主槽按路由号低 8 位选取，备用槽混合路由号各字节选取，两者均核对完整路由号。连续 16 次正文不超过记录长度的一半时，降低或移除对应提示，避免偶发大包长期影响小包。

验证场景见 [Node 路由基准](../../cluster/node/handler_bench_test.go)、[打包基准](../../internal/link/pack_bench_test.go) 和 [Deliver 帧测试](../../internal/transporter/node/client_test.go)。

网络层既有的读写错误清理路径会使用公共任务池，需保持 `etc.task.nonblocking = true`（默认），自定义任务池也不得阻塞提交；该约束与是否开启安全会话无关。Gate 的独立关闭协程只消除了 Gate 自身的任务池依赖。

Buffer 的计数原子性不代表支持并发 `Slide/Mount` 等结构修改；挂载裸 slice 不复制，也不替调用者冻结内容。池化连接对象关闭后可能复用，应保留 CID/UID 等值，不长期持有旧连接指针并在关闭后继续操作。

源码：[network/conn.go](../../network/conn.go)、[network/server.go](../../network/server.go)、[core/buffer/buffer.go](../../core/buffer/buffer.go)、[core/buffer/bytes.go](../../core/buffer/bytes.go)、[core/buffer/nocopy_buffer.go](../../core/buffer/nocopy_buffer.go)、[network/quic/writer.go](../../network/quic/writer.go)。

### 8.4 会话安全与消息缓冲区（2026-10-19 补充）

Gate 与 Client 可通过 `WithSessionSecurity` 启用会话安全。握手建立 AEAD Session 后，业务 payload 使用 `epoch:1 | counter:8 | ciphertext | tag` 格式；AAD 绑定 version、direction、epoch、route 和 seq，发送 counter 保持原子递增，接收重放窗口仅在认证成功后推进，并继续使用互斥锁保护。

安全校验失败或握手超时时，Gate 为每个安全会话最多启动一个独立的强制关闭协程，避免接收回调在同步 Close 中等待自身退出；Destroy 在网络服务器停止后先停止接受新的关闭请求并停掉各会话的握手定时器，再等待已启动的协程完成，避免清理滞后于网络服务器停止的断连回调在等待期间登记新协程。任务绑定捕获的 CID 与原安全状态，执行前再次检查映射，断开时移除状态、停止定时器，使过期任务失效；最终关闭通过 `network.Conn.CloseIf` 在传输层内按 CID 比较后再执行，因此连接对象被回收复用后不会误关新连接。启用安全会话时，Connect 在握手确认后触发，未确认会话断开不触发 Disconnect。

`Session.SealMessage` / `OpenMessage` 接受调用方的目标切片，复用每次调用独占的 nonce/AAD 工作区；原有 `Seal` / `Open` 保留独立输出的语义。Gate 和 Client 使用池化 Bytes 保存输出。Gate 解密上行消息时，若使用默认 Packer 且预留传输头不会扩大缓冲区容量档位，则为 Deliver 帧头预留空间，供后续原地编码。其他情况沿用 Packer 原有的消息头预留量。广播明文可以共享，每个连接必须生成独立密文；密文 buffer 成功入队后由网络写出路径释放，失败时释放新密文，原明文仍按调用方的所有权规则处理。

默认 Packer 的 `ExtractRouteSeq` 和 `ExtractMessage` 使用 `NocopyBuffer.Slice` 读取指定范围；范围位于单个连续块内时直接引用，跨块时仅复制所需范围。`packet.PackMessageBuffer` 成功后接管池化 payload，失败时由调用方释放；自定义 Packer 可实现可选的 `MessageBufferPacker` 接口，否则经复制兼容原接口。Client 接收 handler 返回后释放池化明文，异步保存数据应复制内容或显式延长 buffer 生命周期。

源码：[Session](../../core/security/handshake/session.go)、[Gate](../../cluster/gate/security.go)、[Client](../../cluster/client/client.go)、[Packer](../../packet/packet.go)。测量方法和基准记录见 [security 性能优化](security-performance.md)。

## 9. 内建集群链路与 DRPC

### 9.1 链接器、服务封装与物理连接

NodeLinker/GateLinker 负责实例发现、位置缓存、endpoint 选择、业务 packet 编码及目标服务操作；`internal/transporter/node`、`gate` 将操作封装成内部命令；DRPC 用自定义 TCP 协议承载命令和响应。

Gate 触发连接、重连、断开事件时，单订阅节点直接调用。多个节点订阅时，调用方负责其中一个节点，其余节点并发发送，等待全部尝试结束。单节点建连或发送错误保留原告警。找不到事件订阅时，各 Gate 对每种事件每分钟最多记录一次常规告警，下一条告警汇总省略次数，关闭时输出剩余计数。

Builder 按地址懒创建 Client，并用 singleflight 合并并发建连；不是注册中心每出现一个实例就立即建立全部连接。每个 Client 默认 5 条连接，给定索引按池大小取模，无索引时轮询；玩家 Deliver/Trigger 通常按 CID 选择连接，有助于同 CID 保持同一路径，但不提供跨连接或跨进程全局顺序。

GateLinker 和 NodeLinker 用成功获取的完整实例快照更新连接缓存。共用地址的最后一个实例消失后，旧连接池保留 30 秒。重复缺失通知不延长期限，地址恢复会取消待执行的回收。监听报错保留上次快照，成功返回空列表会启动所有缓存地址的回收。旧路由在地址消失后才完成建连时，从建连完成算起保留 30 秒。

Builder 在刷新和建连发布共用的锁内复用地址集合，已缓存客户端的查询无需获取这把锁。集合规模曾达到 64 且当前快照条目数降至历史峰值的四分之一以下时，按当前快照重建集合，释放原有大表。

宽限期结束时如仍有在途 RPC，每秒重新检查一次。空闲后停止接收新请求，最多用 3 秒将已入队消息写入套接字，再关闭连接池。连接故障或超时仍可能丢失消息。此时恢复的地址会等待旧池结束写入，再按需建连。新池在同一进程内使用新连接编号，原连接断线重连仍沿用原编号。Gate 停服排空会等待已经开始的回收，强制关闭可中断排空。

### 9.2 内部帧

```text
[size:4][header:1][command:1][internal seq:8][private payload]
```

内部帧固定大端，正常公共部分含 size 共 14 字节，接收完整帧上限为 16 MiB。公网 Route/Seq 的位宽不会改变这里的命令头；内部 uint64 seq 用于 pending Call 相关性，0 表示无需响应。

| 私有负载 | 示例字段 |
| --- | --- |
| Handshake | Kind + instance ID + epoch |
| Deliver | CID 8 字节 + UID 8 字节 + 完整玩家 packet |
| Push | session kind + target 8 字节 + disconnect 标志 + 完整玩家 packet |
| 结果 | 通常含 uint16 code，部分命令再带计数、地址或状态 |

命令包括 Bind/Unbind、GetIP、IsOnline、Stat、Disconnect、Push/Multicast/Broadcast/Publish、Subscribe/Unsubscribe、Trigger/Deliver、GetState/SetState。握手中的 Kind/ID/epoch 是来源识别与连接恢复信息，不是密码学身份认证。

源码：[internal/transporter/internal/route/route.go](../../internal/transporter/internal/route/route.go)、[internal/transporter/internal/protocol/deliver.go](../../internal/transporter/internal/protocol/deliver.go)、[internal/transporter/internal/protocol/push.go](../../internal/transporter/internal/protocol/push.go)、[internal/transporter/internal/drpc/reader.go](../../internal/transporter/internal/drpc/reader.go)。

### 9.3 执行、超时与恢复

DRPC server 在连接读 goroutine 中顺序执行 Deliver/Trigger 及推送家族命令，其他部分管理操作进入任务池。这既维持一条连接上的命令顺序，也使下游队满时压力回传到 TCP；实际业务 handler 仍由 Node/Actor 执行域决定。

Gate 和 Node 的 Builder 在地址解析完成后调用 DRPC Establish。首次建立连接池时，所有并发连接共享一份 `dialTimeout` 预算（默认 3 秒），覆盖 TCP 拨号、握手、重试及退避。关闭 Builder 或客户端可取消进行中的建连。后台重连按单次拨号和握手限制时间，等待重连的调用可单独取消。

DRPC Call 的 `callTimeout`（默认 3 秒）覆盖等待重连、入队和等待响应。调用方截止时间更早或相同时直接沿用其上下文。内部期限更早时，已连接且能立即入队的调用用计时器等待响应，同时监听调用方取消。重连、锁竞争或队满时按同一截止时间创建子上下文，等待入队后不会重新计时。两种超时配置非正值时不额外设置对应期限。Push 的重连和入队也可通过调用方上下文取消。

pending 使用 64 个连续分片，按需初始化各自的 map。收到响应时先在分片锁内移除记录，再发送唯一的响应。调用方成功取出响应后才将等待通道和已停用的计时器归还到当前客户端的池中。取消、超时、入队失败和断连时不复用等待对象。入队失败时释放请求，迟到响应会被释放。超时无法撤销已入队的命令或远端副作用。

重拨有退避和连接 session 检查。客户端关闭旧套接字后等待旧写协程退出队列消费，再建立新 session。排空时只接受原 session 仍有效的确认。尚未取出的出站命令可能保留到恢复后发送，已经取出的失败写批次不会自动放回。服务端先登记连接再启动读写协程，强制关闭时先中断阻塞的入队和套接字写入，等待写协程释放当前批次并关闭队列后，按 Kind/ID/epoch 暂存剩余响应。空队列不缓存，同时清理同一键的旧积压。同 epoch 在约 1 秒有效窗口内重连可回放，该机制只提供短期内存恢复。

框架没有由这一链路实现的业务去重日志或 exactly-once 保证。应用层重试需按操作性质分类：查询可重试，写入使用业务 request ID 与幂等存储；超时应视为结果不确定，而不是执行失败的证明。

源码：[internal/transporter/internal/drpc/client.go](../../internal/transporter/internal/drpc/client.go)、[internal/transporter/internal/drpc/client_conn.go](../../internal/transporter/internal/drpc/client_conn.go)、[internal/transporter/internal/drpc/server.go](../../internal/transporter/internal/drpc/server.go)、[internal/transporter/internal/drpc/server_conn.go](../../internal/transporter/internal/drpc/server_conn.go)、[internal/transporter/node/builder.go](../../internal/transporter/node/builder.go)。

## 10. Mesh 与微服务 RPC

### 10.1 Mesh 是服务宿主

Mesh 通过 `Proxy.AddServiceProvider(name, desc, provider)` 在 Shut 阶段登记服务，实现可以来自业务自己的 gRPC service descriptor 或 RPCX service 描述。Init 要求 codec、registry、transporter；Locator 可选，但缺少它时基于 UID 的定位操作受限。

实例注册 Name 为 `mesh`，业务显示名称存于 Alias，`Services` 列出实际微服务名。启动 transport server 后注册实例，客户端根据服务名而非玩家 Route ID 找到 provider。Node 也可注入 Transporter 托管普通服务，因此 Node/Mesh 的区别是职责与生命周期组织，而不是绝对功能隔离。

Mesh Proxy 同时持有 GateLinker/NodeLinker，可向玩家 Push 或向 Node Deliver；这些操作继续走内建 DRPC，不能据此把 Mesh 的所有调用画成 gRPC。

### 10.2 服务发现和均衡

| target 形式 | 行为 |
| --- | --- |
| `direct://host:port` | 地址直连，不要求 Discovery |
| `direct://instance_id` | 依赖发现缓存按 Mesh 实例解析 |
| `discovery://business_service_name` | 订阅 Mesh 实例并按 Services 过滤 |

gRPC 和 RPCX 都在首次 `NewClient` 时初始化同一 `Transporter` 共享的构建器。首次创建客户端前已配置 Discovery 时，所有目标（包括直连地址）都要先完成 Mesh 实例订阅和查询。两个传输器均先订阅再查询，查询失败时释放本次订阅。

初始化失败后，重试间隔从 1 秒起逐次翻倍，最长 30 秒，从每次失败返回时计时。间隔内直接返回最近一次初始化错误，到期后的下一次调用触发重试，并发调用共享结果。初始化成功后复用构建器，`Close` 后禁止再次初始化。该机制不重放业务 RPC，也不改变 RPCX 的 FailMode。

gRPC 的 `SetDefaultDiscovery` 仅在未配置 Discovery 时生效。先直连再注入时，已有构建器仍可处理 `direct://host:port`。如已创建 `direct://实例ID` 客户端，注入后会在后台补建订阅，失败时与前台调用共用 1 至 30 秒的退避，原客户端可原地恢复。只创建过地址直连时，等下一次非地址目标调用 `NewClient` 再初始化。初始化和重试冷却均不阻塞地址直连。内置直连地址要求主机非空且端口为 1 至 65535，非法目标返回 `ErrInvalidArgument`，显式原生 Resolver 可处理自己的格式。没有可用解析器的 `discovery://` 目标返回 `ErrMissingDiscovery`。原生 `ClientConn` 由传输器共享管理，业务关闭它会影响所有持有者。再次调用 `NewClient` 会替换已进入 Shutdown 的连接。构建器每分钟清理一次已关闭的缓存项，保留空闲或暂时断线的连接。

gRPC 在初始化锁外调用 `Watch` 和 `Services`。同一协程从初始化回调再次请求依赖本次初始化的客户端会立即收到错误，其他并发调用共享当次结果。回调不能同步等待其他协程完成同一次初始化。关闭开始后所有目标均拒绝新客户端。首次 `Close` 并行停止订阅和关闭已发布连接。停止订阅与等待监听退出共用 1 秒，等待连接进入 `Shutdown` 和原生回调退出共用 250 毫秒。同一协程重入关闭直接返回，其他并发关闭等到连接进入 `Shutdown` 或连接关闭时限届满。自定义 `Watcher.Stop` 仍需及时返回。超时后，首次关闭返回 `context.DeadlineExceeded`，未完成的清理可在后台继续。若空闲回收中的解析器同步发起关闭，超时后发起方收到 `context.DeadlineExceeded`（已有订阅停止错误优先），原生清理在回调返回后继续。尚未返回的初始化调用负责释放迟到的订阅。

gRPC 首次订阅和重建订阅时，若推送与初始列表有差异，会重新调用 `Services` 校准。校准查询失败后间隔 1 秒再试一次，连续两次失败则保留最后有效快照，停止旧订阅并按退避策略重建。未提供版本的实现应让 `Services` 返回最新完整列表，并按序推送。Discovery 和 Watcher 也可分别提供 `ServicesWithRevision(context.Context, string)` 和 `NextWithRevision()`，均返回 `([]*registry.ServiceInstance, uint64, error)`。两个方法同时存在时，以同一订阅内单调递增的版本为准，忽略重复及过期事件。

gRPC 将订阅初始化期间 `Watch`、`Services` 的同步 panic 转成初始化错误，释放本轮已取得的订阅并按原策略退避。`Watch` 同时返回非空订阅和错误时也会释放该订阅。监听期间，普通 `Next` 错误在 1 秒后重试，读取推送或校准时发生 panic 则重建订阅。Watcher 意外返回 `ErrWatcherStopped` 时，传输器保留最后一次快照，按 1 至 30 秒的指数退避重新订阅并查询，成功后刷新原有连接的地址。主动关闭会取消重试。

关闭时，传输器先取消初始化，在锁内移除构建器，再在锁外停止订阅并释放连接。自定义 Watcher 的 `Stop` 应及时返回并唤醒阻塞的 `Next`。若 `Stop` 返回错误，传输器保留该错误并继续清理。若 `Stop` 返回成功，传输器最多再等待 1 秒让监听协程退出，超时返回 `context.DeadlineExceeded` 并继续清理。该期限不覆盖 `Stop` 本身或注册中心的同步调用。自定义实现迟到返回的 `Next` 结果会被丢弃。

按服务名或实例 ID 寻址时，gRPC 先注册解析器，再读取地址。推送期间收到的变更会在当前推送结束后重新读取。RPCX 在订阅时补发当前快照，每个订阅者独立持有地址列表。慢订阅者只保留最近一次未消费的完整快照，全部实例下线时也会收到空列表。地址变化不会触发业务请求重放。

RPCX 的 Due 客户端按调用隔离请求和响应元数据。响应回填会合并到调用方的 map，调用方应等共享该 map 的调用全部结束后再读取。

默认 MessagePack 参数只预编码一次。常用内置标量和不超过 1 KiB 的字符串、字节切片在调用协程中编码。其他参数及发送前回调在独立协程中执行。每个构建器最多同时运行 64 个编码或发送前回调任务。取消或超时会结束等待并丢弃结果。已经开始的自定义序列化函数和发送前回调可能继续运行，需自行保证能退出，避免同时修改其读取的参数。

重试和并发备用请求可只读共享预编码结果。发送前插件和压缩器各次尝试使用独立的载荷副本。只有未交给发送前插件的请求消息才可复用。等待响应的对象在收到唯一结果或确认从登记表中独占移除后回收，取消时已由解码协程接管的对象不回收。

RPCX 的 Due 客户端每次尝试都用独立的零值对象接收响应，成功后整体替换响应值。非空响应参数必须是有效指针，自定义解码器需要支持零值接收者，不能依赖调用方预填字段。传入 `nil` 仍是单向调用。默认 MessagePack 路径会将 `MarshalMsg` 和 `UnmarshalMsg` 的 panic 转换为调用错误。解码失败不会触发重试，调用返回错误后，迟到的解码不会覆盖调用方复用的对象。

Due 的 `Call` 通过 RPCX OneClient 进行服务发现、鉴权和选址，按池成员、服务与地址复用 TCP 连接。同一轮并发建连共享结果，发起者取消后等待者可重新建连。TCP 拨号、TLS 握手和重试等待受调用上下文约束。单个节点建连超时后，若调用仍有剩余时间，按失败策略继续尝试。仅 `ClientConnected` 回调在当前协程同步重入时可使用待确认连接，其他请求等待回调通过。回调不能同步等待另一个协程通过同一池成员、服务和地址建连。

Due 使用 RPCX 的消息格式和编解码器，按连接分配序号并登记等待响应的请求。响应、写失败、断连和取消按序号竞争一次完成权。同一连接串行写入，排队期间取消不影响当前写入。写入前刷新服务端剩余超时并检查取消，单次网络写入上限为 10 秒，调用期限更早时采用调用期限。写入失败、连接关闭或地址从发现列表移除时淘汰对应连接。地址变更允许在途调用完成。已经开始的写入无法保证撤回。

插件应在并发使用客户端前配置完成。首次 `PreCall` 拒绝会终止本次调用。插件可以在 `ClientBeforeEncode` 修改该次请求的内容和元数据，序号和单向标记由客户端管理。该回调返回错误时，本次尝试不会写入或触发重试。

Failbackup 超过备用延迟后可并行发送第二个请求。一路选址、建连、发送前回调或网络传输失败时继续等待已启动的另一路。成功响应或服务端业务错误在释放连接引用和执行 `PostCall` 前确认，慢关闭回调不会触发额外的备用请求。两路独立使用请求和响应元数据，最终只回填所选结果的元数据。调用返回前会取消未完成的另一路，等待已启动的尝试和 `PostCall` 退出。两路都可能在服务端执行，写操作需要业务去重。

通过 `Client()` 直接调用原生 `*client.OneClient` 时，SDK 自行管理连接和失败策略，与 Due 的 `Call` 使用独立连接。上述取消、重试和编解码保护仅适用于 Due 的调用路径。

RPCX 传输器关闭后，已取得的 Due 客户端再调用 `Call` 会返回 `ErrClientClosed`。关闭会取消进行中的 Due 调用，连接池在最后一个调用返回后释放。取消不保证服务端尚未执行。通过 `Client()` 取得的原生 RPCX 句柄由连接池管理，业务方应在关闭前停止使用。

gRPC 随机、加权轮询和一致性哈希在地址为空或所有连接均失败时，默认返回 `Unavailable`。显式启用 `WaitForReady` 的调用仍等待恢复或上下文结束。

gRPC 客户端的以下三个选项仅作用于一元调用，默认值均为零，非正值关闭对应功能。配置项前缀为 `etc.transport.grpc.client.`。

| 选项 | 配置项 | 行为 |
| --- | --- | --- |
| `WithClientEmptySnapshotWait` | `emptySnapshotWait` | 内置解析器曾为服务名或实例 ID 解析出地址，随后整个 Mesh 快照变空时立即撤销旧地址。从撤销时开始计时，处于 `TransientFailure` 的调用可在剩余窗口内等待状态变化。重复空快照不续期。 |
| `WithClientConcurrencyLimit` | `concurrencyLimit` | 同一 Transporter 下所有目标和连接共享一元调用名额。等待空快照恢复的额外时间不占名额。流式 RPC 不占名额。 |
| `WithClientQueueTimeout` | `queueTimeout` | 仅限制等待名额的时间，超时返回 `DeadlineExceeded`。取得名额后沿用原调用上下文。未设置并发上限时无效。 |

Nacos 重启与最后一个实例正常下线都可能产生空快照。启用等待可能推迟下线报错。初次为空、非空快照中某个目标消失、直连主机端口和用户自定义解析器均不触发该窗口。每次调用显式传入的 `grpc.WaitForReady(true)` 或 `grpc.WaitForReady(false)` 优先。窗口结束后交由 gRPC 处理，框架不重发业务请求。调用方应设置覆盖路由等待、排队和执行的总截止时间。排队期间取消返回 `Canceled`，关闭 Transporter 会唤醒排队者并返回 `Unavailable`。只设并发上限时，无截止时间的调用可能长期排队，建议同时设置排队超时。

gRPC 的 `WithClientDialOptions` 传入的本地 Resolver 优先于 Due 同名解析器，并保留原始目标参数。内置解析器按协议和主机部分复用连接，忽略末尾的单个斜杠、查询参数和片段。内置地址须使用 `direct://` 或 `discovery://`，不接受省略斜杠的格式。默认 HTTP/2 `:authority` 取目标主机部分，保留显式设置的 authority 和凭证中的 ServerName。

随机、加权轮询和一致性哈希支持 `Addresses` 与 `Endpoints`，同一 Endpoint 的多个地址按顺序尝试，只计一次权重。单纯重排地址时，已就绪的连接在下一次拨号前应用新顺序。传输属性或可比较的原生 `Address.Metadata` 变化时立即更新 SubConn。Due 四种内置策略均保留非空的 `*metadata.MD`，在交给底层连接之前过滤不可比较的元数据及类型为 `*metadata.MD` 的空指针。默认轮询经 `due_round_robin` 过滤后仍由 grpc-go 原生轮询策略调度。显式指定其他原生策略时由该策略处理元数据。Due 解析器通过 `BalancerAttributes` 传递权重，默认轮询只改权重时复用连接。优先使用 Endpoint 权重，未指定时取地址中的最大有效权重，缺省为 1。临时解析错误保留已就绪的连接，明确推送空列表仍会移除所有地址。

gRPC 使用无版本号的服务发现时，首次同步和重新订阅会逐字段比较查询结果与监听事件，保留列表顺序并区分 `nil` 和空集合。路由刷新只比较 ID、Endpoint、状态、有效权重和服务列表。实例重排时按 ID 和 Endpoint 查找移动的记录。仅状态或有效权重变化时复用已复制的身份、地址和服务列表。权重 1～16 共享不可变属性，其他权重按需创建。标准 `grpc://IPv4:端口` 地址可带 `?is_secure=true` 或 `?is_secure=false`，直接校验地址和端口。其他形式沿用 URL 解析。

每个客户端构建器最多保留上一批前 4096 个位置、16384 个服务名条目和 1 MiB 路由文本。增删实例时复用快照私有数组并移动未变的尾段，缩容时清空多余引用，长度低于容量的四分之一时更换数组。超出预算的记录仅参与当前批次，仍按原顺序处理。超限记录的非常用权重只在需要发布生效服务路由时创建属性。首次刷新、从空列表恢复、上批或本批超限、大范围重排时比较全部路由。列表变空时清空地址索引和路由表，向订阅方通知已移除的目标。其余刷新只比较受影响的实例 ID 和服务名。

地址索引按保留的实例记录统计每个 Endpoint 的引用次数。局部增删和替换只更新相关条目，最后一个引用移除后删除该地址。大范围重排或原有地址因超限移出保留区时重建索引。超限记录复用相邻的相同地址，标准 IPv4 地址直接解析，其余地址按需使用批次内的临时映射。

直连解析器按实例 ID 比较地址，忽略权重。服务发现解析器按服务名优先选择 Work，其次 Busy，最后 Hang。只有生效地址、顺序或有效权重变化时才替换地址列表。增量刷新只涉及一个目标且最终只有一个生效地址时，直接用首轮比较结果生成新状态。多地址仍按注册中心顺序填充。

每条订阅首次发送完整地址列表，之后遍历变更目标与已订阅目标中较小的集合，调度匹配目标的所有订阅。推送失败的订阅在下次刷新时重试，即使路由没有变化。

随机、加权轮询和一致性哈希各自复用核对后端地址的临时映射，每个后端键只记录当前批次首次出现的下标，刷新结束即清空条目。超过 512 个 Endpoint 的批次使用单独的临时映射，仍处理全部后端。没有就绪连接时直接按聚合连接状态发布等待或失败 Picker，保留重复状态通知。就绪集合与选址所需的属性不变时复用 Picker。单个就绪实例直接返回。

解析器刷新时，新连接从 Idle 开始。已有就绪连接且没有移除就绪成员时，随机和一致性哈希直接复用当前 Picker。加权轮询还会在就绪成员的地址或属性变动时核对有效权重。随机和加权轮询在单个连接进入或离开就绪集合时，按上一版 Picker 的成员数增减。两种策略都按就绪数量分配成员切片，加权轮询在连续数组中保存成员和权重。

等权轮询使用原子计数器，不等权时按平滑加权算法分配请求。权重之和除以最大公约数得到归一化周期。就绪成员不超过 256 个时用 `uint8` 索引记录最长 8192 次选址，超过 256 个时用 `uint16` 索引记录最长 4096 次选址。每个 Picker 最多使用一张 8 KiB 的索引表。首个周期结束且动态权重全部归零后按原顺序循环选址。超出周期上限时继续逐次计算。轮询计数器与只读选址字段间隔 64 字节，降低并发写入时的缓存行竞争。权重变化时复用连接并更新 Picker，移除权重后回到默认值 1。

一致性哈希每次查找只计算一次请求键哈希。更新已有哈希环时过滤离开的成员，将新增成员的虚拟节点排序后与旧环合并。仅移除一个成员时按成员指针过滤，多个成员离开时先建立离开成员的指针集合。旧成员数超过新成员数的 8 倍时，直接按新集合重建哈希环。哈希值相同时依次按实例键和虚拟节点编号排序。

一致性哈希在 SubConn 总数不超过 256 且就绪集合收缩时，最多额外保留一版不可变 Picker。只有就绪成员数量、连接身份和实例键全部一致时才复用。解析器刷新、收到 Shutdown、没有就绪连接或关闭负载均衡器时清除缓存。

gRPC 内置目标地址标准化后再次检查连接缓存。带普通查询参数的 `direct://IPv4:端口` 地址可直接校验主机和端口，借用原字符串前缀查询缓存。创建连接前复制该前缀，避免长期持有查询参数。带转义、片段或非 ASCII 字符的地址仍使用 URL 解析。通用 `Call` 在进程内共享 128 个方法路径缓存槽，只缓存服务名和方法名均非空、完整路径不超过 512 字节的调用。命中时核对两个名称，缓存不持有客户端、连接、请求或调用选项。

按服务名或实例 ID 解析时，gRPC 跳过 `rpcx://`，RPCX 跳过 `grpc://`。保留自定义协议和直接指定主机端口的用法。gRPC/RPCX discovery 按每个业务服务独立采用 `Work > Busy > Hang`：没有 Work/Busy 时仍回退 Hang。它与 Node 无状态路由排除 Hang 的规则不同，Hang 不能单独充当 Mesh 的强制流量隔离措施；direct 实例调用也不遵循上述统一选择。

gRPC 和 RPCX 均支持随机、轮询、加权轮询和一致性哈希。gRPC 一致性哈希可通过 `grpc.WithHashKey(ctx, key)` 按业务键路由，未设置或键为空时按 RPC FullMethodName 路由。RPCX 一致性哈希按服务、方法和参数的文本表示对当前地址做 Rendezvous 哈希。连接池各客户端使用同一地址快照时，选择结果与地址顺序无关。升级后原有键可能重新分配，业务需确保参数的文本表示稳定。RPCX 默认 Failtry 可能向已从发现列表移除的原实例重试。奖励等非幂等操作应按业务流水号去重，可为这类客户端单独配置 Failfast。

### 10.3 启停与扩展

Mesh Close 切换 Hang、发布状态并执行 Close hooks，没有自身在途 RPC 计数或禁止新请求的统一门禁。Destroy 才注销并停止 server。gRPC 默认给 `GracefulStop` 5 秒，超时会关闭仍由 gRPC 管理的套接字（含握手中的连接），保留通过 `credentials.ErrConnDispatched` 移交的连接，异步完成原生 `Stop`，并向调用方返回 `context.DeadlineExceeded`。可通过 `WithServerShutdownTimeout` 或 `etc.transport.grpc.server.shutdownTimeout` 调整，非正值恢复无限等待。自定义握手和业务方法仍需自行退出，阻塞的回调可能延迟原生资源回收。通过原生选项配置凭证时，框架根据最终生效的 TLS 凭证发布 `is_secure` 标记。仅实现握手的凭证若在 `Info()` 中 panic，框架记录警告，沿用 `is_secure=false` 并保留原握手实现。启用限时停服时，框架包装 `ServerHandshake`，只在返回 `credentials.ErrConnDispatched` 时放弃原始套接字的所有权。grpc-go v1.86.0 没有公开的服务端凭证读取接口，框架通过反射只读访问未启动服务器的 `opts.creds`，字段布局不兼容时创建服务器会返回错误。升级 grpc-go 时须回归凭证选项与混合连接停服测试。RPCX Shutdown 使用 5 秒 context。Container 的等待期限不能让阻塞函数自动终止。

Mesh Destroy 不自动关闭注入的 Registry、Locator、Transporter，Container 的全局清理也未覆盖这些注入对象。应用需统一安排客户端和插件生命周期，尤其不能由单个组件提前关闭其他组件仍在使用的共享实例。

gRPC 的 `NewServer` 在返回前完成端口绑定，`Start` 复用该监听器。端口占用、凭证无效等创建失败场景返回空的服务接口和对应错误。即使尚未启动，也应调用 `Stop` 释放端口，已停止后迟到的 `Start` 会直接返回。通配监听地址使用 `WithServerExpose` 选择公网或私网注册地址。

启用限时停服、传入原生 ServerOption 且未使用 Due 服务端证书时，Due 在监听前通过反射只读检查 grpc-go v1.86.0 的 `Server.opts.creds` 是否为空。确认没有凭证时跳过内部连接跟踪用的 StatsHandler，用户注册的统计处理器仍生效。存在原生凭证或无法判断时，Due 先停止尚未监听的原生 Server，再带连接跟踪创建 Server。升级 grpc-go 时需要回归凭证检测、统计回调及混合协议停服测试。

直接调用 `RegisterService` 时，重复方法名、未声明流方向、实现类型不符、重复注册和启动后注册均返回错误。只有不声明 `HandlerType` 的自包含描述符可使用 nil 实现。Mesh 和 Node 仍按自己的启动策略处理注册失败。

gRPC 提供原生 ServerOption/DialOption 扩展点，可安装认证、deadline、指标和追踪拦截器。框架捕获 Unary 和 Stream 业务方法、链式拦截器以及原生 Unary 拦截器中的同步 panic，向客户端返回 `Internal`。原生 `grpc.StreamInterceptor` 在链外执行，需自行处理其自身的 panic，也可使用 `grpc.ChainStreamInterceptor` 接入。业务自行启动的协程需独立处理 panic。TLS 需完整配置证书/密钥或客户端 CA/ServerName，不是只填一个参数就启用。

**业务建议**：Mesh 适合账号查询、配置计算、匹配入口、排行榜查询和通用业务接口。匹配池、排行榜写入等若持有内存状态，仍须设计分片与恢复，不能因为使用 Mesh 就随意重启。

源码：[cluster/mesh/mesh.go](../../cluster/mesh/mesh.go)、[cluster/mesh/proxy.go](../../cluster/mesh/proxy.go)、[transport/transporter.go](../../transport/transporter.go)、[transport/grpc/transporter.go](../../transport/grpc/transporter.go)、[transport/rpcx/transporter.go](../../transport/rpcx/transporter.go)。

## 11. 服务注册、能力发现与用户定位

### 11.1 Registry 是能力目录

`ServiceInstance` 发布 ID、Name、Kind、Alias、State、Endpoint、Weight、Metadata，以及 Routes、Events、Services。注册中心同时描述地址和能力：Node 的路由/事件、Mesh 的服务描述，都影响调用侧如何选择实例。

`Watcher.Next` 通常返回完整实例快照，链接器通过 `Dispatcher.ReplaceServices` 重建路由、事件与 endpoint 表，用 atomic.Value 发布新表。多个表的独立发布不等于跨表/跨进程原子切换；变更传播仍受发现实现与网络影响。

| 注册实现 | 当前机制 | 一致性与恢复边界 |
| --- | --- | --- |
| etcd | 实例 key + Lease，默认 TTL 15 秒；KeepAlive；revision 连续 watch | 初始/恢复全量拉取、定期校正；通知合并为最新快照，调用端不瞬时同步 |
| Consul | metadata 映射、TCP 检查 + TTL 心跳、passingOnly 健康查询 | blocking query 与退避；有限恢复失败可终止监听，需关注健康状态 |
| Nacos | naming SDK、ephemeral/healthy 实例及订阅 | 先订阅再同步快照，每 10 秒校准。Services 和 Watch 可取消等待，底层调用仍受 SDK 超时约束 |
| Polaris | Provider/Consumer API、实例订阅与权重 | 重复注册兼容；一致性与超时依赖 SDK 和配置 |

Nacos 注册和发现要求非空的 `ID`、`Name`、`Kind`、`State` 以及带协议、主机和有效端口的 `Endpoint`。发现时，元数据中的名称必须与查询的服务名一致。内建服务的类型必须与名称一致，状态限于 `work`、`busy`、`hang`、`shut`。发现时跳过无效实例。若健康、启用且权重大于零的实例全部解析失败，监听保留旧快照。可用实例确实为零时发布空列表。

etcd watcher 默认约每 5 分钟全量校正；etcd/Consul 的 Services 在 manager 健康时可读本地缓存，而非每次直读远端。注册成功、已开始监听、业务 readiness 是不同条件。

**治理建议**：统一环境 namespace、实例 ID 唯一性、Node 服务组、路由契约和 Mesh 服务名；将 readiness 与注册元数据、入口摘流配合使用。外部插件的 ctx 参数不必然保证所有 SDK 调用都可取消。

源码：[registry/registry.go](../../registry/registry.go)、[registry/etcd/registrar.go](../../registry/etcd/registrar.go)、[registry/etcd/watcher.go](../../registry/etcd/watcher.go)、[registry/consul/registry.go](../../registry/consul/registry.go)、[registry/nacos/registry.go](../../registry/nacos/registry.go)、[registry/polaris/registry.go](../../registry/polaris/registry.go)。

### 11.2 Locator 与发现职责不同

| 信息 | 存储与作用 |
| --- | --- |
| 实例地址/能力 | Registry；回答 NID/GID 对应哪个服务端点 |
| 用户网关归属 | Redis String；回答 UID 当前对应哪个 GID |
| 用户节点归属 | Redis Hash，以 Node 服务组为 field；回答 UID 在某组对应哪个 NID |
| Actor 绑定 | Node 本地 Scheduler；回答 UID+Kind 对应哪个本机 Actor |

Redis BindGate 覆盖 GID 并保留已有 TTL，BindNode 覆盖服务组字段；实现不主动为新定位数据设置 TTL。Unbind 使用 Lua 比较 GID/NID 后删除，旧实例不能误删已换绑的新位置；不匹配时无删除，API 仍可能返回 nil。

Redis 在同一 Lua 脚本内更新定位并发布 Pub/Sub 事件，避免并发写入和发布交错。解绑条件不匹配时不发布。调用账户需要脚本执行和相关数据命令权限。发布失败时记录日志，已生效的写入仍返回成功。每个 Watcher 独立接收事件副本，缓冲容量为 1024，满时丢弃最旧的事件。停止后 Next 返回 ErrWatcherStopped。

Redis Watch 等待所有频道的订阅确认，最长等待 5 秒，调用方可提前取消。首次订阅失败会返回错误。已建立的订阅断开后持续重试，退避从 100 毫秒增加到最多 3 秒。重订阅成功或队列溢出时，配套版本的 Due 核心和 Redis 定位模块通过可选的 NextWithReset 通知 GateLinker、NodeLinker 清除旧位置缓存。NodeLinker 在后台重新核对本机等待中的用户，查询失败时退避重试。普通 Next 仅返回定位事件。断线期间缓存可能过期，Redis Pub/Sub 不补放历史消息。

GateLinker 合并同一 UID 的并发位置查询。同一批等待者共享未命中和查询错误，后续请求可重新查询。发起查询的上下文取消时，仍有效的等待者可接手查询。绑定通知可覆盖在途查询的旧结果和未命中错误。条件解绑会唤醒等待者，并按 GID 排除已解绑的查询结果。收到新绑定通知、匹配的解绑或发起后续绑定后，旧绑定响应不能再写回缓存。带 GID 的解绑通知和成功的解绑 RPC 只清理匹配的缓存。相同 GID 上的新旧会话仍需业务版本号区分。

GateLinker 和 NodeLinker 在父上下文取消或关闭时主动停止定位及实例监听。关闭时最多等待监听退出 3 秒。Redis 最后一个监听器停止或定位器关闭时会主动断开当前订阅，等待接收协程退出。重连后的连接也遵循这一规则，外部注入的客户端仍由调用方管理。自定义监听器应确保 `Stop` 能唤醒阻塞的 `Next`。

NodeLinker 按 UID 选择分片，分片内按服务组保存 UID 到 NID 的映射。相同 UID 和服务组的并发未命中共用一次定位查询。等待者可以单独取消，发起方因取消而失败时，其他请求可在原有两次尝试的上限内接手。普通错误和空结果只通知当前等待者，不写入缓存。新绑定和订阅重置会唤醒等待者，旧查询不能覆盖新位置。

重置时逐分片清空服务组映射。Gate 和 Mesh 无需遍历每个 UID。Node 先保留仍计入停服等待的本机位置，再由后台任务核对归属。NodeLinker 按 UID 和服务组跟踪绑定变更，收到新绑定或匹配的解绑后丢弃旧结果。旧节点的条件解绑不影响其他节点的查询结果。重叠写入结束后，通过定位器核对最终归属。发送有状态消息前找不到节点端点时，仅清除仍匹配的路由缓存并允许一次重新定位。本机停服等待计数在确认解绑或迁移后才释放。显式指定 NID 或发送结果不确定时不重投。定位通知质量仍会影响局部缓存与停服等待。进程崩溃后，Registry 租约到期不会自动删除所有 Locator 记录。

**业务建议**：登录和迁移使用 session generation 或业务 fencing、明确旧连接踢除与位置校正；为崩溃后的旧绑定设计清理和恢复。定位 Hash 不能替代持久的玩家/房间状态表。

源码：[locate/locator.go](../../locate/locator.go)、[locate/redis/locator.go](../../locate/redis/locator.go)、[locate/redis/script.go](../../locate/redis/script.go)、[locate/redis/watcher.go](../../locate/redis/watcher.go)、[internal/link/gate.go](../../internal/link/gate.go)、[internal/link/node.go](../../internal/link/node.go)。

## 12. 配置体系与基础设施插件

### 12.1 启动配置与动态配置

`etc` 是框架启动参数入口，默认从 `./etc` 的只读文件源加载。配置目录优先级为 `--etc > DUE_ETC > ./etc`；文件名去除扩展名后形成顶层名字，例如 `etc.toml` 对应 `etc.cluster.node.*`。

构造组件时，`defaultOptions` 先读 etc，再依次应用 `With*`，显式 Option 通常覆盖文件值。配置文件变化不自动重建 listener、连接池或队列。`etc.Set` 可改内存视图，但默认文件源不允许持久写回。

`config` 是独立的业务配置中心，支持 File、etcd、Consul、Nacos、Polaris Source，以及 Get/Set/Match/Watch/Load/Store：

- 各业务配置源默认不启用任何文件。省略 `files` 或清单为空时，批量读取返回空结果，指定文件读写受清单限制，监听不产生事件。需要全量时使用 `files = ["*"]` 或 `WithFiles("*")`。框架启动配置 `etc` 仍读取启动路径下的配置文件。
- 初始加载按 source 参数顺序，同名配置后加载者覆盖前者；同名 Source 保留首个实例。
- Watch 以新事件合并当前视图，不是持续按静态 source 优先级重算；同名内容可能由后到事件覆盖。
- Set 修改内存；Store 才尝试写源，仍受读写模式限制。
- 配置内容支持 JSON/XML/YAML/TOML；它与消息 codec 的支持列表不同。
- 未显式标记删除时，文件缺失、空内容或解码失败会保留旧值。Nacos 对列表中消失的文件按 dataId 回查，回查失败时保留旧值。回查或精确条目读取成功且内容为空时发送 `Configuration.Deleted`，仅当来源和路径仍匹配时删除当前值。
- Nacos 可读源的 Watch 在后台单独扫描通配列表，每个源同时最多一次扫描。精确读取、通配内容读取和删除回查都由异步任务执行，每个源最多同时读取 8 个文件。读取结果只向该次读取开始前已注册的 Watcher 发布。刷新协程统一校验并发布读取结果，收到同一 dataId 的变更后会丢弃过期内容或删除结果。监听注册失败时按 dataId 独立退避重试，不依赖目录扫描恢复。内置 SDK 默认禁止远程失败时回退磁盘快照，兼容开关见 [Nacos 配置说明](../../config/nacos/README-ZH.md)。
- 配置器通过可选的 `WithWatchSnapshot` 为每个 Nacos 监听保留启动快照摘要，重开时沿用 `Next` 已交付的进度。`Configurator.Load` 只查询，不推进该进度。直接调用 `Source.Watch` 默认仍以最近一次成功的全量加载为准。
- 日志默认值：`core/config` 不内置 logger，未通过 `core/config.WithLogger` 注入时丢弃日志；`config` 门面默认注入 Due logger（`log` 包未初始化时回退标准库）；`etc` 在 `etc/logger.go` 自行实现标准库 logger 并显式注入。

运行模式支持 debug、test、pre-release、release，优先级为配置文件 < `DUE_MODE` < `--mode` < `mode.SetMode`。mode 是进程级运行标志，不能代替环境 namespace、权限或部署隔离。

**配置建议**：关键启动参数显式校验；动态参数采用版本化整包、原子应用与失败回滚；明确空值/删除语义，避免同名文件和同名 Source。只有设计了重配置回调的参数才视为可在线调整。

源码：[etc/etc.go](../../etc/etc.go)、[etc/logger.go](../../etc/logger.go)、[core/config/configurator.go](../../core/config/configurator.go)、[core/config/source.go](../../core/config/source.go)、[core/config/options.go](../../core/config/options.go)、[internal/logger/logger.go](../../internal/logger/logger.go)、[mode/mode.go](../../mode/mode.go)、[testdata/etc/etc.toml](../../testdata/etc/etc.toml)。

### 12.2 公共接口与实现矩阵

| 模块 | 抽象 | 当前实现与用途 |
| --- | --- | --- |
| registry | Register/Deregister/Services/Watch | etcd、Consul、Nacos、Polaris；能力发现 |
| locate | Bind/Unbind/Locate/Watch | Redis；用户位置 |
| transport | NewServer/NewClient/Discovery | gRPC、RPCX；微服务 |
| config | Source + Configurator | File、etcd、Consul、Nacos、Polaris；配置 |
| cache | Get/Set/GetSet/Delete/计数 | Redis、Memcache；读优化 |
| lock | Maker + Acquire/TryAcquire/Release | Redis、Memcache；跨进程互斥 |
| eventbus | Publish/Subscribe | Process、NATS、Redis、Kafka；事件解耦 |
| encoding | Marshal/Unmarshal | JSON、Proto、MsgPack、XML、YAML、TOML |
| crypto | Encryptor 与 Signer | RSA、ECC；payload 加密及独立签名 |
| log | Logger + Syncer | Console、File、Aliyun、Tencent |
| component | 生命周期与业务代理 | HTTP、MQTT、pprof 等独立组件 |

接口统一不意味着各后端具有相同的超时、取消、持久性和一致性语义。全局便捷入口还带来进程级共享状态；运行时更换全局实例可能关闭旧实例，不是无风险的在线切换协议。

### 12.3 缓存

GetSet 未命中执行加载 callback，同一 Cache 实例内用 singleflight 合并并发加载；不是跨进程防击穿锁。空值 sentinel 和随机过期区间用于降低穿透、集中失效。

缓存结果有字符串及类型转换路径，不保证保持任意 Go 对象原生类型。Redis 与 Memcache 的 TTL/计数语义不同；Memcache 的浮点增减实际转换为整数，不能用它维护精确金额。

**建议**：数据库作为资产与进度的权威来源，明确 cache-aside 失效策略；对热点、空值 TTL 和后端故障降级分别限流，不把缓存命中当作授权或事务成功。

### 12.4 分布式锁

Redis 锁通过 SET NX + TTL 获取，UUID owner token 校验续租与释放；默认租期 3 秒、获取间隔 20 毫秒、自动续租。Acquire 的 ctx 约束获取阶段，不意味着成功持锁后取消 ctx 会自动释放。TryAcquire 传显式正 TTL 时不自动续租。

Memcache 实现采用 Add、CAS 和秒级到期；部分底层 API 不透传 ctx。UUID 是所有权 token，不是递增 fencing token。续租失败或丢锁不会自动停止业务临界区，也没有统一 Lost 通知接口。

**建议**：锁用于限制竞争；交易正确性仍依靠数据库事务、条件写、唯一键、幂等和必要的 fencing。进程暂停或分区后，原执行者与新锁持有者可能并行，不应凭租期推导绝对互斥。

### 12.5 事件总线

公共 `EventHandler func(*Event)` 保留原签名，正常返回视为处理成功。四种实现均支持可选的 `PublishWithID`，重试可沿用业务 ID。Redis 和 Kafka 支持 `SubscribeReliable`，处理器用返回值报告消费结果。详见[事件总线使用说明](../../eventbus/README-ZH.md)。

| 实现 | 已实现投递方式 | 可靠性边界 |
| --- | --- | --- |
| Process | 进程内异步任务，可指定默认均衡模式 | 无持久化，无订阅者也可成功返回 |
| NATS | 有前缀时拒绝首段通配符。按实际 Subject 校验事件主题，连接重建或 SDK 自动重连后，本实例发布前等待匹配的订阅恢复 | 重连后订阅超额时匹配的发布返回错误，内置连接退避重连，外部连接由所有者恢复。无持久业务 ACK 或离线补发 |
| Redis 广播 | 写 Stream 后 Pub/Sub 通知 | 普通订阅不回读 Stream，离线广播仍会丢 |
| Redis 消费组 | 启动失败时检查新建组能否回滚，默认保护已有组未读消息，处理期间续租，读失败后重新等待就绪。可通过 `WithStreamPrefix` 单独隔离 Stream、组和死信 | 空前缀默认沿用旧组，切换前缀不迁移进度。不删除有待确认记录的消费者，显式保留期允许裁剪过期未读消息，过期回收或已标记失败的消息转入死信 |
| Kafka 广播 | 初始分区记录启动时的具体末尾偏移量，首条消息前中断也从该位置恢复。每 30 秒发现新增分区并从最早保留位置读取，新增订阅等待已知分区就绪 | 中断时处理已缓冲的消息，按日志保留范围恢复偏移量，不保证历史重放 |
| Kafka 消费组 | 订阅和消费等待当前会话分区就绪，可靠组过期消息写入死信后再 MarkMessage | 普通组仍跳过过期消息，标记与实际提交存在时间差，重平衡可能重复投递 |

Redis 和 Kafka 在读者就绪后才激活新增订阅，等待期间不向新处理器投递。等待失败不影响已激活的订阅。两种消费组每次投递最多尝试处理三次，解码失败直接进入死信流程。事件 ID 不自动去重，确认与业务事务相互独立。奖励、支付和结算建议使用事务发件箱，在业务事务中按事件 ID 幂等处理，并监控积压和死信。

源码：[cache/cache.go](../../cache/cache.go)、[cache/redis/cache.go](../../cache/redis/cache.go)、[cache/memcache/cache.go](../../cache/memcache/cache.go)、[lock/redis/locker.go](../../lock/redis/locker.go)、[lock/redis/script.go](../../lock/redis/script.go)、[lock/memcache/maker.go](../../lock/memcache/maker.go)、[eventbus/eventbus.go](../../eventbus/eventbus.go)、[eventbus/redis/eventbus.go](../../eventbus/redis/eventbus.go)、[eventbus/redis/consumer.go](../../eventbus/redis/consumer.go)、[eventbus/kafka/consumer.go](../../eventbus/kafka/consumer.go)。

## 13. 队列、背压与容量模型

### 13.1 关键默认值

以下为本次源码基线，实际参数可由配置/Option 覆盖：

| 资源 | 默认值 | 含义 |
| --- | --- | --- |
| Node 函数任务队列 | 4096，写超时 0 | 回到 Node 执行域的任务 |
| Node 路由请求/事件队列 | 各 10240，写超时 0 | 两个独立队列，不共享全序 |
| Actor 函数/消息队列 | 各 1024，写超时 3 秒 | 每 Actor 的局部队列 |
| DRPC 出站连接池 | 每地址 5 条 | 调用方进程各自持有 |
| DRPC 出站命令队列 | 每连接 4096，写超时 0 | 多连接总积压可能远大于 4096 |
| Gate/Node 内建 DRPC server 回包队列 | 每连接 128，写超时 0（实现最低容量 128） | 当前创建 server 未传入上述出站队列参数 |
| DRPC 调用/拨号/故障恢复配置 | 3 秒 / 3 秒 / 5 秒 | 局部时间参数，不是完整端到端硬期限 |
| 默认 task pool | 100000，非阻塞提交 | ants 实现；拒绝时便捷 Add 可降级 goroutine |
| 公网 TCP 写队列 | 1024 | 特定无 ACK 单推在队满时每连接最多额外暂存 16 条，其他协议各自核对 |

公网 TCP 的写超时为 0 时，无 ACK 且不要求断开的普通 DRPC 单推遇到满队列后，由该连接的一个临时协程按接收顺序转入主队列。每批最多暂存 16 条，不循环补位。超过上限后，调用方仍会等待。后续同步推送和优雅关闭标记必须等待已接纳的暂存消息入队。强关会中断套接字写入，回收前等待该协程结束。加密连接、带 ACK、要求断开或配置正写超时的推送不使用暂存。

可通过 TCP 服务端的可选接口 `interface{ WriteQueueStats() tcp.WriteQueueStats }` 查看应用推送的背压。`Pending` 是当前暂存消息数，`Deferred`、`Blocked` 和 `Timeouts` 分别累计暂存、同步等待和入队超时次数。`Wait` 累计已完成的同步等待和每批暂存的排空耗时。源码见 [write_backlog.go](../../network/tcp/write_backlog.go)。

0 写超时表示队满后阻塞等待，不是立即失败。队列的 Done 在消费者取出时归还容量，不代表 handler 已完成；sentinel/Wait 也只是局部队列协议，不是数据库或业务确认。

全局 `task.Add` 在池满或不可用时降级到独立 goroutine，因此 pool size 不是硬并发上限。需要硬限制的数据库/HTTP/交易入口应另设 admission、信号量、任务组限制或业务拒绝策略。

### 13.2 背压传播

```text
Node/Actor 处理变慢
→ 下游消息队列积压或入队阻塞
→ DRPC 读 handler 停顿
→ TCP 接收/发送停顿
→ DRPC 出站队列积压
→ Gate 接收回调停顿
→ 玩家侧延迟、写积压或断线
```

有界队列限制局部内存增长，但链路默认无限入队等待可能拉长整体时延。短时背压有助于保护下游；持续过载应通过业务限流、明确超时和负载反馈治理，不能只增大所有队列。

### 13.3 容量估算与优化取舍

连接成本近似 `调用方进程数 × 已建立的目标地址数 × ConnNum`，另有玩家连接。滚动部署时新旧地址并存，估算峰值时还需计入宽限期内、仍有在途 RPC 或正在排空的旧连接池。

内存预算至少拆分为：连接对象和读写缓冲、队列槽、积压 payload、Actor 对象/队列、业务状态、位置缓存、日志缓冲。队列按条数有界不代表字节预算固定；可用 `积压条数 × 实际平均 payload` 估算动态部分，并按最大值检查尖峰。

串行执行域稳定时需满足到达速率小于处理速率；当平均 handler 耗时升高，继续扩队列只能延后过载暴露。关注 queue wait、handler p95/p99、内外网写阻塞与 GC，而不只看 TPS。

热路径采用缓冲池、请求池、组合 Buffer、批量写、原子发布路由表、分片位置缓存和预计算 wrr。这些手段减少分配、锁竞争与系统调用，同时提高所有权管理、参数治理和生命周期处理的复杂度。

源码：[core/queue/queue.go](../../core/queue/queue.go)、[core/queue/tasker.go](../../core/queue/tasker.go)、[task/pool.go](../../task/pool.go)、[task/options.go](../../task/options.go)、[cluster/node/options.go](../../cluster/node/options.go)、[cluster/node/actor_options.go](../../cluster/node/actor_options.go)、[cluster/gate/options.go](../../cluster/gate/options.go)。

## 14. 停服、滚动更新与状态迁移

### 14.1 各角色的排空范围

| 角色 | Close 阶段 | Destroy 阶段 | 不能据此推导 |
| --- | --- | --- | --- |
| Gate | Hang + 注册刷新，拒绝新连接，等待已有会话断开 | 注销、停止内外网服务、取消 context | 自动迁移旧 socket 或主动让全部玩家离线 |
| Node | Hang + 注册刷新、Close hooks、等待 counter，正常完成后 Shut | 兜底转 Shut、关闭队列/服务、等待 dispatcher、清理 | Close 等全部 Router/Trigger 消息处理完；自动销毁全部 Actor |
| Mesh | Hang + 注册刷新、Close hooks | 注销、停止 transport server、取消 context | 强制摘除所有 RPC、新旧连接无缝迁移 |
| Client | 状态切换与 Close hooks | 关闭连接、清表、取消 context | 默认完整的重登录与业务状态恢复 |

Node counter 包含登记的 Invoke、Node 定时器、ctx.Task、默认 wait Actor、归属本节点的用户；不以入站路由/事件积压量为完成条件。长期用户绑定、未销毁 Actor 或长 Timer 会持续阻塞 Close。Destroy 清理剩余消息与等待者，也不提供业务副作用原子完成屏障。

### 14.2 推荐滚动流程

以下是需由业务与部署系统实现的流程：

1. 启动新实例，核验依赖、服务监听和业务 readiness，再允许承担新业务。
2. 在入口调度/LB/readiness 摘除旧实例；更新 Due 状态并检查发现传播。
3. Node 不再分配新玩家/房间，保留对现有绑定用户的受控服务；Mesh 额外阻断新 RPC，避免 Hang fallback。
4. Close hook 处理存量业务、保存状态、停止长 Timer、解绑/迁移用户、终结 Actor。
5. 在业务期限内核验排空条件；到达总期限时采取明确的降级或断线策略。
6. 由 Destroy 注销并释放资源；检查旧定位、连接和后台任务是否残留。

Gate 扩容主要承接新连接；客户端重连后重新登录和绑定，不自动保留旧 CID。Node 扩容首先改善无状态路由分流，已有 UID→NID 和本地 Actor 不会因新实例加入自动再平衡。

### 14.3 状态迁移协议建议

迁移的最小业务状态机应包含“停止接纳新操作 → 保存一致版本 → 建立新 owner → 条件换绑 → 激活新 owner → 终止旧 owner”。业务需要定义失败回滚、重复执行与超时状态；不能只修改 Redis NID 后就假定两端状态一致。

房间迁移还需协调全体成员的 battle Node 归属和 Actor 绑定；数据库版本/session generation/fencing 应阻止旧 owner 继续写入。进程崩溃后从持久化重建业务与 Actor，再完成重新定位；DRPC 的秒级缓冲回放不承担该恢复任务。

## 15. 故障模型与业务一致性

| 故障 | 框架可见行为/机制 | 推荐业务处理 |
| --- | --- | --- |
| 玩家断线 | Disconnect、会话清理、尝试解绑 Gate | 重登录、恢复会话、快照补拉；不要假定所有断线事件必达 |
| Gate 崩溃 | socket 断开，实例随健康/租约失效 | 重连新 Gate，校正旧 Locator；持久状态放业务侧 |
| Node 崩溃 | 实例下线，本机 Actor/内存状态消失 | 协调器确定新 owner，从持久状态恢复并条件换绑 |
| 位置通知丢失 | 链接器缓存可能过期，部分路径再定位 | generation 校验、主动校正、失效策略 |
| 注册中心不可用 | 新注册/状态传播/发现受影响，缓存可能继续使用 | 受控降级、禁止不确定迁移、观测 stale 状态 |
| Redis 不可用 | 定位、锁、缓存/事件插件按依赖失败 | 区分关键位置与非关键缓存，避免同时放大故障 |
| RPC 超时/断链 | 命令可能已执行或仍在队列 | 视作结果不确定；request ID、查询结果、幂等重试 |
| Queue 满 | 阻塞或写超时；便捷任务池可能降级 | admission、限流、背压指标与明确拒绝 |
| 锁失效/租期到期 | 自动续租不再保证 ownership | 数据库条件写/fencing，避免旧执行者覆盖新结果 |
| 事件消费失败 | 没有共同业务 ACK/NACK 契约 | 关键链路 outbox、幂等、重试和死信 |

游戏一致性应按数据重要性分层：战斗帧与即时表现可按特定恢复策略处理；房间/玩家进度需版本化快照；货币、支付、道具发放必须由持久事务或条件写决定。Actor 串行、Stateful 绑定和分布式锁分别解决执行、寻址和竞争问题，都不能单独提供跨服务交易一致性。

源码：[errors/error.go](../../errors/error.go)、[codes/code.go](../../codes/code.go) 提供错误链、堆栈及错误码工具；业务需定义对玩家的稳定错误契约，不直接暴露内部地址、堆栈或后端错误。

## 16. 典型游戏服务拓扑与状态建模建议

本节是架构建议，不代表仓库已经包含这些业务服务。

### 16.1 从开发单体到生产集群

| 阶段 | 推荐组合 | 需要保持的边界 |
| --- | --- | --- |
| 开发/小型部署 | 一个 Container 中组合 Gate、Node 和管理组件 | 保持消息/状态接口，准备外部 Registry/Locator；同进程不自动消除网络依赖 |
| 玩家与房间分离 | 多 Gate + `player` Node + `battle` Node + 必要 Mesh | UID 分组定位；房间 owner 与全部成员路由保持一致 |
| 大型分区部署 | 按环境/区服/地域分隔 Registry 与定位数据，节点按业务分片 | 跨区调用显式设计，不能用同一 Route 表隐式拼接多个集群 |

扩容指标应按角色选取：Gate 看连接数与网络吞吐，Node 看执行域利用率、队列等待和状态容量，Mesh 看 RPC 延迟与下游饱和度。增加副本不会自动迁走已有连接、用户绑定或 Actor。

### 16.2 玩家、房间与微服务划分

| 业务域 | 推荐载体 | 权威状态与一致性 |
| --- | --- | --- |
| 登录接入 | HTTP/Mesh 或未授权无状态 Node 路由 | 身份验证后由服务端确定 UID，并建立 session generation |
| 玩家在线状态 | `player` Node + Player Actor | 单 owner 修改，持久化进度与恢复版本 |
| 房间/战斗 | `battle` Node + Room Actor | 同房间在同 owner；成员 battle NID 与本地 Actor 绑定一致 |
| 匹配 | Mesh 接口 + 业务自建匹配状态/协调器 | 有内存匹配池时仍需分片和恢复 |
| 资产/支付/背包结算 | 持久服务或业务事务层 | DB 事务、唯一 request ID、幂等与账本 |
| 排行榜 | Mesh 查询 + 业务存储 | 明确写入顺序、聚合延迟和最终一致性 |
| 聊天/房间广播 | Gate 频道 + Node/Mesh | 在线推送可补拉；历史消息另行持久化 |

推荐登录链路：未绑定连接进入公开登录路由 → 服务端验证 Token → 确定 UID 与 generation → BindGate → 协调选定 Node owner/加载状态 → BindNode 与本地 Actor 绑定 → 返回业务快照。框架提供其中的通信和绑定工具，账号校验、owner 选择与一致性控制由业务实现。

Stateful 路由以 UID 定位，Room Actor 以本地 Kind/ID 组织状态，两者不是同一层。将房间成员绑定到同一 battle NID后，还需 Scheduler 用户绑定才能 `ctx.Next` 到房间 Actor；跨 Node 房间操作要经 Node 路由，而不是直接传本地 PID。

### 16.3 部署原则

- 公网只暴露玩家入口、受控 HTTP API；DRPC、注册/定位和管理端点置于受保护内网。
- 生产固定可路由的广告地址或验证随机监听地址的注册可达性；分别管理外网和内网端口。
- Gate 列表/LB 与 readiness 由部署系统维护；客户端需要重连、重登录、状态补拉和协议版本策略。
- 隔离关键定位、锁与非关键缓存的资源预算及前缀；物理共用 Redis 时评估阻塞、容量和共同故障影响。
- 多模块依赖按兼容提交选取并锁定；下游应用不会自动继承仓库的本地 replace。

## 17. 可观测性、附属组件与安全

### 17.1 日志与管理组件现状

日志使用 Logger/Syncer，可输出 Console、File、Aliyun、Tencent，文件支持缓冲、轮转与压缩。默认配置含 Console+File、info 级别；文件默认约 1 秒刷新、32 KiB 缓冲。日志调用不保证将出口写入失败反馈业务，也不等同持久审计账本。

内置 Logger 仅在至少一个终端接收日志时格式化消息。Gate 在 Debug 模式下按装配时的内置 Logger 过滤规则决定是否构造投递成功日志参数。自定义 Logger 仍自行决定如何处理 `Debugf`。

当前 slog 适配的 WithAttrs/WithGroup 返回自身，记录转换不完整保留全部 attrs；接入结构化关联字段时应专项验证。Fatal/Fatalf 调用 `os.Exit(1)`，不会走完整的组件退出流程。

| 组件 | 实现与边界 |
| --- | --- |
| HTTP | Fiber v3、路由/中间件、Swagger、TLS、可信代理；可创建 Mesh client，不自行注册为集群实例；Destroy 有单独 Shutdown 期限 |
| MQTT | mochi-mqtt，TCP/WS、TLS、hooks；独立协议服务，不自动成为 Due packet Gate |
| pprof | 标准 pprof HTTP 路由，默认仅监听 loopback；当前继承空 Close/Destroy，没有内建鉴权和 server Shutdown |

当前源码没有统一内建的 Prometheus/OpenTelemetry 业务观测链路。可沿 Node middleware、组件 hooks、gRPC interceptors、网络回调和业务状态机接入。

### 17.2 推荐指标

| 层次 | 推荐观察项 |
| --- | --- |
| Gate/network | 活跃连接/UID、接入拒绝、授权超时、断线原因、写队列深度、包大小/吞吐、写阻塞 |
| Node | Router/Trigger/Tasker 积压、入队等待、handler p95/p99、非法路由/位置不匹配 |
| Actor | 存活数、mailbox 积压、单 Actor 热点、处理时间、创建/销毁失败、绑定数 |
| DRPC/transport | 连接池数、建连/握手耗时、pending、超时、重连、迟到响应、扇出失败 |
| Registry/Locator | 续租错误、watch 终止、快照更新时间、通知丢弃、位置校正与旧绑定 |
| Cache/Lock/Eventbus | hit/miss、加载耗时、获取/续租失败、消费滞后、重试/重复/业务失败 |
| 进程/停服 | goroutine/GC/RSS、任务池降级、Close 等待用户/Actor/Timer、阶段耗时 |

request ID、UID、room ID、GID/NID、Route、generation 用于日志和追踪关联；不要把高基数 UID/room ID 直接用作无限增长的指标标签。先度量入队到处理、处理到推送的分段延迟，再定义整体 SLO。

### 17.3 生产安全边界

- DRPC 默认是裸 TCP，Kind/ID 握手不认证调用者。需网络隔离或在受控入口建立认证/加密保护。
- Authorized 表示 UID 非零，不验证 Token。每个业务接口需身份、权限、输入与频率检查；`limiter/memory` 内置 token bucket，但不会自动保护所有路由。
- `limiter/memory` 默认每分钟启动一轮清理。维度键短于 32 字节时按原 FNV-1a 算法选择分片，达到 32 字节时使用进程内固定种子的 `maphash.String` 并混入场景编号。桶仍按完整场景编号和维度键区分。32 个分片轮流扫描，每次持锁至多检查 512 个键。每轮按各分片初始键数的四分之一安排最低扫描量，按批向上取整。当批过期比例达到 1/8 时可继续扫描。每个分片每轮最多 32 批，且不追扫新增键。清理时达到过 4096 键的分片清空后，下一轮仍为空时更换空 Map。大分片连续两轮开始时仅剩 1～512 个键，则按现有键顺序重建索引和切片，每轮最多处理 8 个非空分片。保留扫描游标和原桶指针，缩容不会补充令牌。令牌桶直接存放在桶结构内，首次填充和访问共用创建时间。清理在批次之间检查 2 ms 工作预算，达到预算后暂停 5 ms，Close 可中断暂停。Allow 在分片锁内刷新访问时间，避免刚访问的桶被当作过期桶删除。
- payload Encryptor 与独立 Signer 不自动构成完整的传输认证、签名校验和防重放协议；TLS、业务签名和重放防护分别设计。
- WebSocket Origin 与可信代理范围按实际客户端配置；Forwarded 地址不能直接作为可信用户身份。
- MQTT 没有 auth/ACL 配置时可能安装 AllowHook；debug hook 可输出敏感包信息和密码，生产需明确认证并禁用该调试方式。
- pprof、Swagger、管理 RPC、配置写接口分别收敛访问权限；日志对 Token、凭据及个人数据脱敏。

源码：[log/logger.go](../../log/logger.go)、[log/file/syncer.go](../../log/file/syncer.go)、[component/http/server.go](../../component/http/server.go)、[component/mqtt/server.go](../../component/mqtt/server.go)、[component/pprof/pprof.go](../../component/pprof/pprof.go)、[limiter/memory/bucket.go](../../limiter/memory/bucket.go)、[crypto/encryptor.go](../../crypto/encryptor.go)、[crypto/signer.go](../../crypto/signer.go)。

## 18. 验证策略与工程约束

### 18.1 现有测试证据

下列测试已阅读，用于核对设计意图；本次文档工作未执行它们，不以阅读结果报告运行通过。

| 测试入口 | 关注点 |
| --- | --- |
| [node_extra_lifecycle_test.go](../../cluster/node/node_extra_lifecycle_test.go) | 生命周期、状态迁移和等待计数 |
| [scheduler_test.go](../../cluster/node/scheduler_test.go) | Actor 用户绑定、并发分片与销毁竞态 |
| [actor_queue_regression_test.go](../../cluster/node/actor_queue_regression_test.go) | mailbox 计数、满队列超时与 timer 分配 |
| [actor_reply_regression_test.go](../../cluster/node/actor_reply_regression_test.go) | Actor 回包避免循环反馈 |
| [request_test.go](../../cluster/node/request_test.go) | Clone、字节复制与缓存回收 |
| [packer_extra_test.go](../../packet/packer_extra_test.go) | 位宽、长度、心跳、错误输入 |
| [drpc/server_test.go](../../internal/transporter/internal/drpc/server_test.go) | 同连接 Deliver 顺序与阻塞背压 |
| [drpc/client_e2e_test.go](../../internal/transporter/internal/drpc/client_e2e_test.go) | Call、Push 与无响应超时 |
| [gate_fanout_test.go](../../internal/link/gate_fanout_test.go) | 广播/发布/多播扇出、计数与释放 |
| [watcher_test.go](../../internal/link/watcher_test.go) | 终止性监听错误后的停止 |
| [nocopy_concurrent_test.go](../../core/buffer/nocopy_concurrent_test.go) | 共享 Buffer 并发扇出与释放 |
| [quic_test.go](../../network/quic/quic_test.go) | 首帧、关闭、所有权、TLS 与短写 |

### 18.2 建议验证层次

1. **模块测试**：协议异常、Buffer 生命周期、路由选项、Context 转交、队列写超时与 Actor 生命周期。
2. **集成测试**：真实 Gate→Node→Client、UID换绑、跨 Gate 推送、不同 Registry/transport 配置。
3. **并发验证**：race 检查、广播共享缓冲、迁移与解绑竞态、销毁与在途 handler、跨执行域调用。
4. **故障演练**：断开 Redis/Registry/DRPC、阻塞握手和写入、重复请求、进程崩溃、watch 恢复与缓存校正。
5. **停服演练**：长期连接、默认 wait Actor、长 Timer、Hang fallback、总期限与强制终止后的恢复。
6. **容量压测**：真实业务 handler、房间分布、慢客户端、payload 大小和下游延迟；记录硬件、Go版本、并发、错误率和尾延迟。

当前 `.github/workflows/go.yml` 使用 Go 1.27.x，在根模块运行 build、test/coverage，并提供 etcd/Consul/Redis。根目录 `go test ./...` 不涵盖嵌套模块，生产质量门禁应逐模块运行适用检查并提供对应中间件。不能以根 coverage 代替所有网络和供应商插件的质量结论。

源码：[.github/workflows/go.yml](../../.github/workflows/go.yml)、[go.mod](../../go.mod)、[network/tcp/go.mod](../../network/tcp/go.mod)、[transport/grpc/go.mod](../../transport/grpc/go.mod)。

## 19. 设计取舍、现状限制与演进方向

### 19.1 主要取舍

| 设计选择 | 收益 | 代价与适用条件 |
| --- | --- | --- |
| Gate 与 Node 分离 | 隔离连接和业务生命周期，支持角色独立扩容 | 增加内部连接、定位与故障恢复复杂度 |
| 自定义 DRPC 热路径 | 轻量命令、批量写、专门的 Buffer 管理 | 自行承担 deadline、安全、版本和可靠性语义 |
| 节点串行 + 局部 Actor | 状态访问容易建立所有权 | 长 handler/同步等待形成队头阻塞和死锁风险 |
| 共享池化 Buffer/Context | 降低分配和 GC 压力 | 转交/回收规则必须严格，异步使用易破坏生命周期 |
| 位置本地缓存 + 通知 | 降低路由时远端读取成本 | 通知丢失、旧位置和主动校正必须治理 |
| 多 module 与接口插件 | 按需引入供应商依赖，组合灵活 | 版本矩阵、多模块 CI 与语义差异管理成本 |
| Hang 排空与绑定路由 | 支持存量业务在旧节点收尾 | 不是全局摘流屏障，需业务与部署系统配合 |

### 19.2 需要专项验证的当前实现点

1. **DRPC GetState 空载荷**：`EncodeGetStateReq` 只写公共头；服务端只跳过序号为 0 的空推送，带请求序号的空负载应进入状态 handler。
2. **端到端 deadline**：首次建连与单次调用分别计时，服务发现、地址解析和远端业务执行没有共用这两份预算。
3. **Actor 终结屏障**：destroy 不等待正在运行的 handler，生命周期回调并非全部串行；需业务终结协议，或后续明确 drain/join 契约。
4. **配置删除与优先级**：动态合并不等于快照替换；Source 同名、删除和空值应有明确可测试语义。
5. **消息可靠性**：DRPC 队列恢复与总线 ACK 不是业务提交确认；关键数据链路应先补幂等、持久化和恢复协议。

前两点的直接代码入口：[protocol/state.go](../../internal/transporter/internal/protocol/state.go)、[drpc/server_conn.go](../../internal/transporter/internal/drpc/server_conn.go)、[node/builder.go](../../internal/transporter/node/builder.go)、[drpc/client_conn.go](../../internal/transporter/internal/drpc/client_conn.go)。

### 19.3 建议演进顺序

- 优先统一协议/Route/服务组契约、幂等和权威状态模型，给关键业务定义成功与结果不确定的处理方式。
- 再补整条消息链路的 deadline、admission、队列/连接指标与业务 trace 传递。
- 将 readiness、强摘流、Actor 终结和停服等待原因变成明确、可观测的协议。
- 增强定位校正、连接缓存回收、配置删除、事件完成确认等基础设施边界。
- 以多模块集成、race、故障和滚动更新演练作为演进验收，而不是仅凭吞吐数字判断架构改善。

## 20. 源码导航与文档维护

| 问题 | 优先阅读位置 |
| --- | --- |
| 进程如何启动与退出 | `container.go`、`component/component.go`、`utils/xcall/goroutines.go` |
| 连接到 UID 怎样绑定 | `cluster/gate/provider.go`、`cluster/gate/session.go`、`locate/redis/` |
| 某 Route 为何选择该 Node | `cluster/node/router.go`、`internal/link/node.go`、`internal/dispatcher/` |
| handler 在哪个执行域运行 | `cluster/node/node.go`、`request.go`、`actor.go`、`task/pool.go` |
| Actor 为何找不到或不能销毁 | `cluster/node/scheduler.go`、`actor_options.go`、`actor.go` |
| 消息为何成功返回但未到达 | `network/conn.go`、`internal/transporter/{node,gate}/client.go`、DRPC pending/queue |
| 数据包为何溢出或解不开 | `packet/options.go`、`packer.go`、`encoding/`、`crypto/` |
| 超时、重连及内存回收 | `internal/transporter/internal/drpc/`、`core/buffer/`、`core/queue/` |
| Mesh 如何发现与调度 | `cluster/mesh/`、`transport/{grpc,rpcx}/internal/resolver/` |
| 实例发现与位置缓存差异 | `registry/`、`locate/`、`internal/link/` |
| 动态配置为何未生效 | `etc/etc.go`、`core/config/configurator.go`、组件 `defaultOptions` |
| 缓存、锁、事件保证什么 | `cache/`、`lock/`、`eventbus/` 的具体实现 |

维护本文时先更新代码 SHA、版本及模块基线，再核查通信路径、默认值和接口契约。涉及路由选项、Context/Buffer 所有权、ACK、状态选择、Actor 终结或配置合并的变更，应同步修改对应设计章节和验证场景；业务建议始终与已实现机制分开描述。
