# Node 路由处理器

[`node.Handle`](handler.go) 将带类型的业务函数转换为已有的 `node.RouteHandler`。Router、Proxy、RouterGroup 和 Actor 的注册接口保持不变。同一项目可以逐条迁移，已有 `func(node.Context)` 继续直接注册。

## 注册

以下示例使用默认的 Protobuf 编解码器。请求和响应可以使用不同的消息类型，Go 会从函数签名推导类型。

```go
package routes

import (
    "github.com/dobyte/due/v2/cluster/node"
    "google.golang.org/protobuf/types/known/wrapperspb"
)

func register(proxy *node.Proxy) {
    proxy.AddRouteHandler(101, node.Handle(increment))
    proxy.AddRouteHandler(102, node.Handle(currentUser), node.AuthorizedRoute)
    proxy.AddRouteHandler(103, node.Handle(recordAction))
    proxy.AddRouteHandler(104, node.Handle(increment, node.Async, node.NoPool))
}

func increment(_ node.Context, req *wrapperspb.Int64Value, res *wrapperspb.Int64Value) {
    res.Value = req.Value + 1
}

func currentUser(ctx node.Context, _ node.NoRequest, res *wrapperspb.Int64Value) {
    res.Value = ctx.UID()
}

func recordAction(ctx node.Context, req *wrapperspb.StringValue, _ node.NoResponse) {
    ctx.SetValue("action", req.Value)
}
```

| 请求参数 | 响应参数 | 调用行为 |
| --- | --- | --- |
| `*Req` | `*Res` | 调用 `ctx.Parse(req)`，业务正常返回后调用 `ctx.Response(res)` |
| `*Req` | `node.NoResponse` | 仅解析请求。业务可选择手动回复或不回复 |
| `node.NoRequest` | `*Res` | 跳过解析，正常返回后自动回复 |
| `node.NoRequest` | `node.NoResponse` | 跳过解析和自动回复。也可以直接注册旧式函数 |

两个占位类型本身已经是指针别名，回调收到的占位值为 `nil`。空字节请求沿用 [Context.Parse](request.go) 的行为，处理器收到零值请求对象。

## 响应和错误

- 需要自动回复时，只填充 `res`。即使业务提前 `return` 也会发送一次响应，沿用原 Route、Seq 和来源。不要再手动调用 `Response` 或 `Reply`，框架不会拦截重复发送。
- 需要条件响应、自定义路由或多次回复时，使用 `node.NoResponse`。手动发送的错误由业务处理。
- 解析失败时跳过业务和自动响应。自动响应失败后不重试。两种错误默认记录日志，可通过 [WithHandlerError](handler_options.go) 替换默认处理。传入多个回调时最后一个生效，传入 `nil` 恢复默认日志。
- 业务 panic 时不自动发送响应，适配器清理借用的消息，panic 交给原调用链处理。业务错误码由业务写入响应。

```go
onError := node.WithHandlerError(func(ctx node.Context, stage node.HandlerErrorStage, err error) {
    switch stage {
    case node.HandlerParseError:
        log.Errorf("decode route %d failed: %v", ctx.Route(), err)
    case node.HandlerResponseError:
        log.Errorf("reply to route %d failed: %v", ctx.Route(), err)
    }
})
proxy.AddRouteHandler(105, node.Handle(increment, node.Async, onError))
```

上例使用 Due 的 `github.com/dobyte/due/v2/log`，错误回调在当前处理阶段执行。

## 调度和对象所有权

- 默认同步执行。相同消息类型的处理器共享对象池。请求和响应同时存在时，按有序类型对共享池，成对借用。池只在构造适配器时查找，不保存业务函数或 Actor 实例。处理结束后整体清零，释放引用。编解码器仍可能为消息内部字段分配内存。
- 仅在处理器调用期间使用借用的 `req`、`res`。不要在 `ctx.Defer`、计时器、缓存或其他协程中持有它们。需要延后访问时，复制必要的业务数据。对于可能引用接收缓冲区的字段，也要复制其底层数据。
- `node.NoPool` 分别创建请求和响应，不会清零回收。单独保留一个消息不会因框架的分配方式而留住另一个消息。Context 和底层消息缓冲区的有效期保持不变。`node.Handle(fn, node.Async | node.NoPool)` 与分开传入两个选项等效。
- `node.Async` 通过一次 `ctx.Task` 执行获取对象、解析、业务处理、回复和回收。任务被接受时取消此前注册的 `ctx.Defer`，任务内部可以重新注册回调。Node 已关闭时不调度任务，原有回调仍按当前阶段执行。
- 普通路由的任务接管原 Context，外层处理器和中间件不得继续访问它。前置和后置钩子（`SetPreRouteHandler`、`SetPostRouteHandler`）中的任务使用独立副本，回收副本不会再触发后置钩子。任务内请使用回调参数。副本会复制消息字节，Context 中保存的业务指针仍然共享。
- 钩子及其任务调用 `ctx.Next()` 或 `actor.Next(ctx)` 会返回 `errors.ErrIllegalOperation`。需要影响主路由的前置操作请同步执行。只做观察的钩子使用 `node.NoResponse`，避免与主路由重复回复。
- 异步处理可以与其他请求并发执行，也可能改变完成顺序。Actor 内需要串行访问房间、玩家等状态时使用同步处理。自动响应型处理器内不要调用 `ctx.Task` 或 `ctx.Next`。需要转发到 Actor 时，在旧式入口中转发，在最终 Actor 上注册 `node.Handle`。

## 按路由复用 Protobuf 字节

对频繁接收二进制负载的路由，可以显式启用 [`node.ReuseProtoBytes`](handler_options.go)。例如下面的回显会在归还字节缓冲区之前完成响应编码。

```go
proxy.AddRouteHandler(106, node.Handle(func(_ node.Context, req, res *wrapperspb.BytesValue) {
    res.Value = req.Value
}, node.ReuseProtoBytes))
```

- 默认关闭。仅当使用内置 Protobuf 编解码器、未配置加密器、报文中只编码了一个长度为 512 B 至 64 KiB 的普通 proto3 `bytes` 字段时复用。字段号不限。带显式存在性的字段、重复字段、未知字段、多字段报文和其他不符合条件的输入均走原有 `ctx.Parse`。
- 字段内容复制到独立可写缓冲区。修改字段不影响原报文或再次解析。需要在回调后访问该切片时，在回调内用 `bytes.Clone(req.Value)` 复制。处理器替换字段不会将业务切片归还框架池。
- 可与 `node.Async` 一起使用。`node.NoPool` 优先，禁用字节复用。直接调用 `ctx.Parse` 的行为保持不变。

## 本地验证

在仓库根目录执行以下命令。基准覆盖处理器、Actor 本地往返、异步任务、钩子快照、中间件、Protobuf 和 JSON 打包，以及跨 Node 投递的传输头编码。网关回复查找基准执行到找不到网关端点为止，可单独观察响应对象的分配。所有基准均不包含网络 I/O。

```shell
go test -race ./cluster/node ./internal/link ./internal/transporter/node
go test -run '^$' -bench '^Benchmark(RouteHandler|HandlerProtoBytes|TypedActorRoundTrip|RouteStages|GatewayResponseLookup|HookSnapshot)$' -benchmem ./cluster/node
go test -run '^$' -bench '^Benchmark(ProtobufPack|GateLinkerPackMessage|NodeDeliverFrame)$' -benchmem ./internal/link ./internal/transporter/node
```
