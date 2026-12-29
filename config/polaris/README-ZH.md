# 配置中心-polaris

### 1.功能

* 支持配置的读取、修改、热更新
* 支持读写模式设置
* 支持集群内热更新
* 支持json、yaml、toml、xml等多种配置格式
* 支持监听配置文件变动

### 2.快速开始

1.安装

```shell
go get -u github.com/dobyte/due/config/polaris/v2@latest
```

2.etc配置项

```toml
# 配置中心
[config]
    # polaris配置中心
    [config.polaris]
        # 读写模式。可选：read-only | write-only | read-write，默认为read-only
        mode = "read-only"
        # 服务器地址，格式为ip:port，默认为["127.0.0.1:8091"]
        urls = ["127.0.0.1:8091"]
        # 命名空间。默认为default
        namespace = "default"
        # 配置分组。默认为default
        group = "default"
        # 请求Polaris服务端超时时间，支持单位：纳秒（ns）、微秒（us | µs）、毫秒（ms）、秒（s）、分（m）、小时（h）、天（d）。默认为3s
        timeout = "3s"
        # 与Polaris服务端的通信协议，可选：grpc，默认为grpc
        protocol = "grpc"
        # 配置缓存目录，默认为 ./run/polaris/config/cache
        cacheDir = "./run/polaris/config/cache"
        # 日志目录，默认为 ./run/polaris/config/log
        logDir = "./run/polaris/config/log"
        # 需要加载、修改和监听的配置文件清单，相对 group 的文件名。默认不启用任何文件，使用 ["*"] 启用全部文件
        files = ["config.toml", "gateway/*.yaml"]
```

3.开始使用

```go
package main

import (
    "context"
    "github.com/dobyte/due/config/polaris/v2"
    "github.com/dobyte/due/v2/config"
    "github.com/dobyte/due/v2/log"
    "time"
)

func main() {
    // 设置全局配置器
    config.SetConfigurator(config.NewConfigurator(config.WithSources(polaris.NewSource(
        polaris.WithMode(config.ReadWrite),
    ))))

    ctx := context.Background()
    filepath := "config.toml"

    // 更新配置
    if err := config.Store(ctx, polaris.Name, filepath, map[string]any{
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
    if err := config.Store(ctx, polaris.Name, filepath, map[string]any{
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

### 3.文件清单

`files` 用于限定需要加载、修改和监听的配置文件，条目为 `group` 下的文件名（可包含路径前缀）。

未配置 `files`、清单为空或忽略空项后没有有效条目时，不加载、写入或监听任何文件。需要全量时显式设置 `files = ["*"]` 或调用 `polaris.WithFiles("*")`。

* `files = ["config.*"]` 可匹配 `config.json`、`config.yaml`、`config.toml` 等文件。若三者同时存在，`Load` 会返回全部匹配项。配置器按去掉扩展名后的名称保存配置，后应用的同名配置会覆盖先前的值。
* 不含 `*` 的项为精确文件名，必须与配置文件名完全一致。
* 含 `*` 的项为模式，`*` 可匹配任意字符（包括 `/`），其他字符按字面值匹配；仅支持 `*` 一种通配符。
* `Load` 只会返回命中清单的配置；显式加载或存储清单外的文件会返回 `errors.ErrFileNotConfigured`。
* 监听同样只会上报命中清单的配置变更。
* 精确清单不查询分组元数据，显式加载或 watcher 重连触发的 reload 会重新读取清单内全部文件的内容；配置项较多且内容较大时需评估该开销。

### 4.外部SDK上下文

polaris组件支持传入外部SDK上下文，用于复用已有的polaris-go SDK实例，此时SDK上下文的销毁由调用方负责。此时 `cacheDir` 与 `logDir` 不生效，缓存与日志由外部SDK上下文自行配置。

```go
package main

import (
    "github.com/dobyte/due/config/polaris/v2"
    "github.com/dobyte/due/v2/config"
    "github.com/polarismesh/polaris-go/api"
)

func main() {
    // 构建外部SDK上下文
    ctx, err := api.InitContextByConfig(api.NewConfiguration())
    if err != nil {
        panic(err)
    }
    defer ctx.Destroy()

    // 设置全局配置器
    config.SetConfigurator(config.NewConfigurator(config.WithSources(polaris.NewSource(
        polaris.WithClient(ctx),
    ))))
}
```

### 5.服务端版本兼容性

polaris组件兼容不同版本的服务端，部分新接口在旧版本服务端上不可用时，组件会自动降级：

| 功能 | 新版本服务端 | 旧版本服务端（如2023年发布的v1.17.x） |
|---|---|---|
| 配置读取（Load） | 支持 | 支持 |
| 配置保存（Store） | UpsertAndPublishConfigFile一步完成 | 自动降级为创建（已存在则更新）后发布 |
| 分组文件发现 | 支持 | 不支持分组查询接口，自动禁用分组搜索 |
| 变更监听（Watch） | 分组搜索自动发现新文件 | 通过显式加载（Load）订阅文件变更 |

> 注意：旧版本服务端不支持配置分组查询接口。配置了 `files` 时，精确文件名仍可直接加载并订阅变更；含 `*` 的模式条目无法展开，需服务端支持分组查询。配置文件的变更监听需在加载（Load）该文件后生效。

### 6.详细示例

更多详细示例请点击[due-examples](https://github.com/dobyte/due-examples)
