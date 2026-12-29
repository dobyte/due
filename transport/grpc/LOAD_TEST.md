# Due gRPC 回环与分进程压测

在 `transport/grpc` 目录运行。默认 `go test ./...` 跳过压测。默认压测使用同一进程中的 Due 服务端和客户端，通过本机 TCP、HTTP/2 和 gRPC 的 Protobuf 测试服务回传等长消息。每个工作协程同时最多发出一次请求。真实业务处理、TLS 和流式 RPC 不在测量范围内。

## 运行

用 PowerShell 编译一次，再启动独立的测试进程。压测占用本机 CPU 和内存，比较不同配置时应串行执行并保持机器负载一致。

```powershell
$out = Join-Path $env:TEMP ("due-load-" + [guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $out | Out-Null
$exe = Join-Path $out 'grpc.test.exe'
go test -c -o $exe .
if ($LASTEXITCODE) { throw 'Build failed' }
$common = @('-test.run=^TestUnaryLoad$', '-test.v', '-test.timeout=32m')
& $exe @common '-load.mode=wrr' '-load.nodes=8' '-load.workers=100' '-load.bytes=1024' '-load.duration=30m'
```

| 参数 | 含义 |
| --- | --- |
| `-load.mode` | `direct` 直连、`random` 随机、`wrr` 平滑加权轮询、`ch` 一致性哈希 |
| `-load.nodes` | 本机服务端数量，1 到 128，直连限定 1 |
| `-load.workers` | 并发工作协程数，1 到 10000 |
| `-load.bytes` | 每个方向的负载字节数，1 到 102400，不含协议头 |
| `-load.duration` | 发起请求的持续时间，默认 0 跳过，超时参数需留出预热和收尾时间 |
| `-load.channels` | 独立 Transporter 数，默认 1，最多 16 且不能超过工作协程数。每个 Transporter 复用自己的 ClientConn |
| `-load.limit` | 压测程序外层排队，所有客户端合计允许的在途 RPC 数，0 表示不排队，正数不能超过工作协程数 |
| `-load.client-limit` | 每个 Transporter 使用 `WithClientConcurrencyLimit` 的上限，默认 0。不能与正数 `-load.limit` 同时启用。内部排队计入 `rpc_p99_us`，`wait_p99_us` 只统计外层排队 |

可用下列命令对照客户端内部排队的影响。保持相同工作协程数并结合总耗时、失败数、P50、P99 和吞吐量选择上限。多个 Transporter 的总上限为各自上限之和。

```powershell
foreach ($limit in 0,1000) {
    & $exe @common '-load.mode=wrr' '-load.nodes=8' '-load.workers=5000' '-load.duration=5s' "-load.client-limit=$limit"
}
```

部署环境可在有充足内存余量的独立进程中对照 `GOGC=100` 和 `GOGC=200`，同时记录峰值 RSS、GC 次数、吞吐量与尾延迟。较高的值可能以更多内存换取较少的 GC。结合容器内存上限和非 Go 内存开销评估，框架不修改进程 GC 参数，也不增加连接池。

按单一变量扫过 13 组配置。大包和高并发会放大在途内存占用，先分开测试。

```powershell
$cases = @('direct 1 100 1024', 'random 8 100 1024', 'ch 8 100 1024')
$cases += 100,1000,5000,10000 | ForEach-Object { "wrr 8 $_ 1024" }
$cases += 128,10240,102400 | ForEach-Object { "wrr 8 100 $_" }
$cases += 1,32,128 | ForEach-Object { "wrr $_ 100 1024" }
foreach ($case in $cases) {
    $mode, $nodes, $workers, $size = $case.Split(' ')
    & $exe @common '-load.duration=4s' "-load.mode=$mode" "-load.nodes=$nodes" "-load.workers=$workers" "-load.bytes=$size"
    if ($LASTEXITCODE) { throw "Failed $case" }
}
```

## 如何解读

- 每次预热持续到所有服务端至少响应一次，最多 15 秒。正式计时前所有工作协程就位。加权轮询的节点权重依次为 1、2、3，循环分配。一致性哈希每个工作协程绑定一个固定键，实际命中节点数可能小于配置数。
- 默认共享一个 Due 客户端，多通道时按工作协程编号取余分配。每次调用超时 5 秒，校验响应内容，失败时测试最终返回非零。成功 QPS 包括最后一批请求排空的时间。失败率等于 `failed / (ok + failed)`。
- 延迟从创建超时上下文前到 `Client.Call` 返回，成功样本计入 P50、P99、P99.9。按微秒向上取整，再用每个二倍区间 32 桶的直方图报告分位数所在桶上界。闭环压测会在响应变慢时降低发包率。
- 排队和调用共享 5 秒预算。`p99_us` 含等待，`wait_p99_us` 表示准入前耗时，`rpc_p99_us` 表示准入后调用耗时，分位数不能相加。未开启排队时等待为零。`dials` 是预热和测量期间成功建立的 TCP 连接总数。
- 默认 `B/op`、`allocs/op` 包含两端和测试进程的开销，按全部请求计算。GC 次数和累计暂停为测量期间的增量。每分钟输出一次累计成功、失败、进程堆、GC 总次数和协程数。最终堆与协程数采集于工作协程退出后、客户端与服务端关闭前。

## 分进程测试

在隔离测试网络运行，服务端明文监听指定的回环或私网 IP。下面的示例使用 Linux 上的两个终端。

1. 在终端 A 启动服务端。它会输出 `ENDPOINTS` 及逗号分隔的地址列表。

   ```sh
   go test -c -o /tmp/due-grpc.test .
   /tmp/due-grpc.test -test.run='^TestUnaryLoadPeer$' -test.timeout=5m -load.listen=127.0.0.1 -load.nodes=8
   ```

2. 在终端 B 把地址列表赋给 `ENDPOINTS` 后启动客户端。它会在预热后输出 `WARM`。

   ```sh
   /tmp/due-grpc.test -test.run='^TestUnaryLoad$' -test.v -test.timeout=5m \
     -load.endpoints="$ENDPOINTS" -load.sync -load.nodes=8 -load.workers=5000 \
     -load.channels=1 -load.limit=1000 -load.duration=10s
   ```

3. 依次在 A、B 输入 `start` 并回车。B 输出 `DRAINED` 后，在两个终端分别输入 `stop`。自动采集时应由脚本衔接这些信号，缩短两端测量窗口的时间差。

分进程时客户端只统计自身资源。服务端输出的 `alloc_bytes` 和 `allocs` 是测量窗口内的总量。零失败时除以客户端成功次数即可得到服务端每请求开销。每个进程可单独设置 `-test.cpuprofile` 和 `-test.memprofile`，两端应使用不同文件名。

## 单独采样与故障恢复

采样和竞态检测会改变吞吐量。用单独的进程定位热点，不把这些结果混入常规吞吐量统计。

```powershell
& $exe @common '-load.duration=6s' '-load.mode=wrr' '-load.nodes=8' "-test.cpuprofile=$out\cpu.pprof" "-test.memprofile=$out\mem.pprof"
go tool pprof -top $exe "$out\cpu.pprof"
go tool pprof -top -sample_index=alloc_space $exe "$out\mem.pprof"
go tool pprof -top -sample_index=alloc_objects $exe "$out\mem.pprof"
go test -tags integration -race -count=3 -run '^TestUnaryDiscoveryRecovery$' -v .
```

恢复用例在服务发现接口注入监听中断与重订阅失败。它对两个本地服务端发起真实 RPC，验证上次有效路由、自动切换节点、明确撤空与恢复，整个过程复用原客户端。此用例不操作真实 Nacos 进程。
