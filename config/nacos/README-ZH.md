# 配置中心-nacos

### 1.功能

* 支持配置的读取、修改、热更新
* 支持读写模式设置
* 支持固定文件列表（files），只加载并监听指定的 dataId，支持 `*` 通配匹配
* 支持 Nacos 3.x 的 v3 admin 接口，搜索配置时只返回元数据，降低传输与内存开销
* 支持 json、yaml、xml 配置格式
* 支持监听配置文件变动

### 2.快速开始

1.安装

```shell
go get -u github.com/dobyte/due/config/nacos/v2@latest
```

2.etc配置项

```toml
# 配置中心
[config]
    # nacos配置中心
    [config.nacos]
        # 读写模式。可选：read-only | write-only | read-write，默认为read-only
        mode = "read-only"
        # 服务地址列表，格式：[scheme://]ip:port[/nacos]，scheme省略时默认http。默认为["http://127.0.0.1:8848/nacos"]
        urls = ["http://127.0.0.1:8848/nacos"]
        # 集群名称。默认为DEFAULT
        clusterName = "DEFAULT"
        # 分组名称。默认为DEFAULT_GROUP
        groupName = "DEFAULT_GROUP"
        # 文件列表（dataId），支持精确 dataId 与 `*` 通配。默认不启用任何文件，使用 ["*"] 启用全部配置
        files = ["config.toml"]
        # 请求超时时间，支持单位：纳秒（ns）、微秒（us | µs）、毫秒（ms）、秒（s）、分（m）、小时（h）、天（d）。默认为3s
        timeout = "3s"
        # ACM命名空间ID。默认为空
        namespaceId = ""
        # ACM端点，使用ACM时必填，参见https://help.aliyun.com/document_detail/130146.html。默认为空
        endpoint = ""
        # ACM&KMS地域ID。默认为空
        regionId = ""
        # ACM&KMS的AccessKey。默认为空
        accessKey = ""
        # ACM&KMS的SecretKey。默认为空
        secretKey = ""
        # 是否开启KMS，DataId需以cipher-开头。默认为false
        openKMS = false
        # 远程读取失败时是否允许内置 SDK 使用磁盘快照，默认关闭
        allowSnapshot = false
        # 服务信息缓存目录。默认为./run/nacos/config/cache
        cacheDir = "./run/nacos/config/cache"
        # Nacos服务端API认证用户名。默认为空
        username = ""
        # Nacos服务端API认证密码。默认为空
        password = ""
        # 日志存储路径。默认为./run/nacos/config/log
        logDir = "./run/nacos/config/log"
        # 日志输出级别。默认为info
        logLevel = "info"
```

3.开始使用

```go
package main

import (
    "context"
    "github.com/dobyte/due/config/nacos/v2"
    "github.com/dobyte/due/v2/config"
    "github.com/dobyte/due/v2/log"
    "time"
)

func main() {
    // 设置全局配置器
    config.SetConfigurator(config.NewConfigurator(config.WithSources(nacos.NewSource(nacos.WithMode(config.ReadWrite)))))

    ctx := context.Background()
    filepath := "config.toml"

    // 更新配置
    if err := config.Store(ctx, nacos.Name, filepath, map[string]any{
        "timezone": "Local",
    }); err != nil {
        log.Errorf("store config failed: %v", err)

        return
    }

    time.Sleep(5 * time.Millisecond)

    // 读取配置
    timezone := config.Get("config.timezone", "UTC").String()
    log.Infof("timezone: %s", timezone)

    // 更新配置
    if err := config.Store(ctx, nacos.Name, filepath, map[string]any{
        "timezone": "UTC",
    }); err != nil {
        log.Errorf("store config failed: %v", err)
        return
    }

    time.Sleep(5 * time.Millisecond)

    // 读取配置
    timezone = config.Get("config.timezone", "UTC").String()
    log.Infof("timezone: %s", timezone)
}
```

### 3.files 文件列表

* 未配置 `files`、清单为空或忽略空项后没有有效条目时，不加载、写入或监听任何文件。需要全量时显式设置 `files = ["*"]` 或调用 `nacos.WithFiles("*")`。
* 只加载并监听选中的 dataId。显式加载或存储清单外的文件会返回 `errors.ErrFileNotConfigured`。
* `files = ["config.*"]` 可匹配 `config.json`、`config.yaml`、`config.toml` 等文件。若三者同时存在，`Load` 会返回全部匹配项。配置器按去掉扩展名后的名称保存配置，后应用的同名配置会覆盖先前的值。
* 条目可以是精确 dataId，也可以包含 `*` 通配符（仅支持 `*`），两种写法可以混用；
* 清单中的空项与重复项会被自动忽略；
* 仅含精确条目的清单直接按 dataId 读取，不触发分组搜索，监听在启动时注册。注册失败时独立重试。这些条目不带 md5 元数据，显式加载或 watcher 重连触发的 reload 会重新读取清单内全部 dataId 的内容；
* 含模式条目的清单在启动时与每个刷新周期搜索分组，自动为新命中的配置注册监听、为不再命中的配置取消监听；
* 未被清单选中的配置不会被加载或监听，也不会产生变更通知。

```go
source := nacos.NewSource(
    nacos.WithFiles("config.json", "gate-*.json", "rooms/*.yaml"),
)
```

#### 3.1 匹配规则

* 匹配对象是 dataId（大小写敏感，不含 group 与 namespace），只有 `*` 是通配符，匹配任意字符序列（包括 `/`），其余字符均按字面量匹配；
* 不支持 `?`、`[...]` 与 `\` 转义；dataId 本身含 `*` 时无法用清单精确表达，只能通过前后缀组合匹配；
* Nacos 的 blur 搜索把 dataId 当作通配模式：`*` 由服务端按通配符匹配（等价 SQL `%`），不含 `*` 的字面量只做精确匹配；
* 因此模式条目会原样作为 dataId 下推给服务端（如 `gate-*.json`），结果按 dataId 去重后再由客户端按相同规则过滤，保证与清单一致；
* 仅配置 `files = ["*"]` 时，按分组全量分页扫描。缓存为空且未开启 KMS 时，首次加载可使用分组导出。
* 锚点较弱的模式（如 `*.json`）匹配范围大，接近全量扫描，需评估分组规模；
* 多个模式分别查询、按 dataId 取并集；服务端不支持「或/交/非」组合；
* 精确条目始终按 dataId 直接读取，不触发搜索；含模式时结果按 dataId 升序返回，保证确定性；
* 服务端过滤语义（v1 blur 与 v3 admin list 的 dataId 参数）在不同 Nacos 版本可能存在差异，上线前需在目标版本实测。

### 4.故障恢复与删除

* 空 `groupName` 统一使用 `DEFAULT_GROUP`，包括严格读取时的本地 failover 文件检查。配置列表中的分组和命名空间必须与配置源一致。空命名空间和 `public` 等价。发现范围不符的条目时，全量读取返回错误，监听保留上次成功的快照。
* 通过 `WithClient` 注入自定义客户端时，请确保其命名空间与配置源一致。非默认分组或非公共命名空间的列表结果需要提供相应的 `Group` 或 `Tenant` 字段。
* 内置客户端默认禁用读取失败后的磁盘快照回退。发现本地非空 failover 覆盖文件时，严格读取会返回错误。确需离线回退时设置 `allowSnapshot = true` 或传入 `WithAllowSnapshot(true)`。启用后单文件读取可能返回历史内容。注入的客户端需自行设置 SDK 读取策略。
* 全量加载会校验列表提供的 MD5。导出与列表版本不一致时，组件重新读取对应 dataId。再次校验失败会返回错误并保留上一次成功的缓存。开启 KMS 后只通过 SDK 读取和解密。
* v3 列表和导出共用登录结果。登录失败后冷却 60 秒，再次访问时重试。已知有效期的令牌在接近过期时按需刷新。列表与导出独立降级，接口不支持或权限不足时冷却 1 分钟。导出下载上限为 32 MiB，单文件解压上限为 8 MiB，解压总量上限为 64 MiB，最多 10,000 个 ZIP 条目。超限时放弃导出，改用列表和单项读取。
* 配置了文件的可读配置源在建立 Watch 后和每 10 秒校准一次。混用精确和通配条目时，先按 dataId 注册和校准精确条目。每个源的监听任务最多同时执行一次列表扫描。扫描和通配文件内容读取期间，精确条目仍按周期校准，也能响应变更回调。通配列表失败时，通配条目保留已有值及监听。全量 `Load` 仍会返回错误，不会交付部分列表。回调触发重新读取，写入成功不代表本地 Watch 已应用。
* 每个配置源的后台刷新最多同时读取 8 个文件。精确文件也异步读取，单个慢请求不会阻塞刷新循环。通配内容读取和删除回查共用最多 7 个批量读取名额，混用精确条目时最多 6 个，为回调和精确读取各预留一个名额。刷新协程统一发布结果。新建立的 Watcher 不接收注册前已开始的读取结果，避免旧内容或删除回查覆盖启动快照。读取期间收到同一 dataId 的变更时，组件会丢弃过期内容或删除结果，重新读取当前值。
* 取消监听期间收到同一 dataId 的变更回调时，组件会放弃本次删除，重新注册监听并回查内容。监听注册失败时，每秒检查待恢复的 dataId，按 1 秒起、最长 30 秒的指数退避重试。列表接口不可用时仍会重试，恢复注册后会重新读取内容。关闭时会等待已进入 SDK 的读取和列表请求返回。
* 配套升级 Due 核心和 Nacos 配置模块后，配置器首次监听以自己的启动加载结果为准，启动失败时从空快照恢复。重开监听时以 `Next` 已交付的变更为准。`Configurator.Load` 只查询，不推进该配置器的监听进度。直接调用 `Source.Watch` 仍默认按该源最近一次成功的全量 `Source.Load` 校准。
* 分组或通配配置从完整列表中消失时，组件会按 dataId 回查。回查成功且内容为空才发送 `Configuration.Deleted`，回查失败或仍有内容时保留原值和监听。精确 dataId 不依赖列表，SDK 将不存在的文件返回为空内容，组件据此处理删除。不要用空文件表示保留旧值。配置器只删除仍由该来源和路径提供的值，不恢复此前被覆盖的同名值。
* `write-only` 跳过启动读取和监听，直接调用 Load 或 Watch 会返回权限错误。通过 `WithClient` 注入客户端时，组件关闭会取消自身注册的监听，客户端仍由调用方关闭。SDK 按 namespace、group 和 dataId 共用监听槽，避免多处用同一客户端监听相同条目。

### 5.详细示例

更多详细示例请点击[due-examples](https://github.com/dobyte/due-examples)
