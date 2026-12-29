# Due v2.6.8 → v2.7.0 迁移指南

模块路径仍为 `github.com/dobyte/due/v2`，Go 版本要求仍为 1.27.0。升级前先检查配置源的文件清单和 Nacos 读取策略。已有路由可继续使用原注册方式。

## 1. 显式选择配置文件

文件、Consul、etcd、Nacos 和 Polaris 配置源在省略 `files`、传入空列表或只传入空字符串时，都不会加载、写入或监听任何文件。内置 `etc` 启动加载器已显式选择全部文件。应用自行创建的配置源需要逐个核对。

| 需要的行为 | 配置项 | 本地文件源选项 |
| --- | --- | --- |
| 保留全量加载 | `files = ["*"]` | `file.WithFiles("*")` |
| 选择指定文件 | `files = ["config.toml"]` | `file.WithFiles("config.toml")` |
| 匹配多种扩展名 | `files = ["config.*"]` | `file.WithFiles("config.*")` |
| 禁用该源的全部文件 | `files = []` | `file.WithFiles()` |

只有 `*` 是通配符，也能匹配路径分隔符。`config.*` 可以同时匹配 `config.json`、`config.yaml` 和 `config.toml`。配置器按去掉扩展名后的名称保存配置，多个同名文件可能相互覆盖。若只应加载一个文件，请写出完整文件名。

直接使用 [core/config/file.NewSource](core/config/file/source.go) 时，把 `"*"` 作为第三个参数传入即可全量加载。显式读写清单外的文件会返回错误。详见[文件源配置](config/file/README-ZH.md)。

## 2. 核对 Nacos 离线读取和删除行为

- 内置客户端默认禁用远端读取失败后的磁盘快照回退。若业务允许读取旧值，可设置 `allowSnapshot = true` 或传入 `nacos.WithAllowSnapshot(true)`。注入外部客户端时由调用方配置其回退策略。
- 精确指定的 data ID 缺失且 SDK 返回空内容时，配置器会删除仍归该来源与路径所有的值。不要用空文件表示保留旧值。删除后不会自动恢复此前被覆盖的同名配置。
- 只写配置源拒绝读取和监听。若应用需要热更新，请使用可读模式。

升级根模块和 [Nacos 配置模块](config/nacos/README-ZH.md) 后，在测试环境分别验证远端不可用、文件删除和恢复发布。

## 3. 协调事件消费组升级

同步升级根模块和使用中的 EventBus 插件。已有订阅可继续使用。Redis、Kafka 和 NATS 要求主题、业务 ID 及文本载荷是有效的 UTF-8。若直接发送任意二进制数据，请先约定 Base64 等文本编码，并同步调整消费端。

采用 Redis 或 Kafka 的 `SubscribeReliable` 时，请先完成以下检查。

1. 核对旧均衡订阅的组名和进度，协调同组消费者切换。新建可靠组可能从最早保留的记录开始回放。
2. 业务处理完成后再返回成功。重试发布同一业务事件时沿用同一个事件 ID，并由消费端做幂等处理。
3. 核对 Kafka 的 `due-dlq.` 死信主题及权限。旧死信不会自动迁移。若修改 Redis 的流前缀，需先处理旧组积压和待确认记录。

详见 [EventBus 投递和恢复](eventbus/README-ZH.md)。

## 4. 按需迁移路由

使用 [node.Handle](cluster/node/handler_example_test.go) 时，默认借用请求和响应对象。回调结束后不能继续持有这些对象。需要保留对象时使用 `node.NoPool`。使用 `node.Async` 可将整个处理器交给任务池，仍须遵守对象生命周期。需要手动回复或有条件回复时使用 `node.NoResponse`，避免自动回复与手动回复重复。

## 5. 上线与回退

先在独立环境检验启动配置、热更新、路由回复和事件重放，再分批升级。升级前保存原有依赖清单、配置和消费组进度。回退时一起恢复根模块与配套插件，确认配置文件范围和消费进度，避免重复执行业务操作。
