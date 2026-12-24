# mediaProxy (goProxy) 开发与调试指南

本文档详细介绍了 drpy-plugin 中 `mediaProxy` (由 Go 编写的视频代理服务，即 `goProxy`) 的完整开发、测试、调试及编译打包流程。

## 0. 下载引擎架构（V1.1.1 起）

- **常规 GET 不探测**：首个上游请求覆盖播放器所需区间，校验响应头后直接取数据。第一个非空读取立即透传并刷新至播放器；其余分片数据仍按 128 KiB 合并，不逐块刷新。
- **同一表示才能并行**：只有强 ETag 或可作强验证器的 Last-Modified 才开启分段下载。后续请求带 `If-Range`，并校验最终 URL、验证器、总长和区间。没有可靠验证器时直接转发同一个上游响应，不跨响应拼接；忽略 Range 返回 200 的源站也走单流。
- **元数据缓存**：HEAD 与后缀 Range 使用 URL 和实际转发头（含 Cookie 等）区分表示。冷探测随播放器请求取消，普通 GET 不用旧缓存决定播放器响应头。
- **有序队列与背压**：followers 按 2 MiB 分段（`-seg`/URL `size` 可调）顺序领取；窗口（`-window`，默认 16 MiB）限制预读占用，当前队首独立使用有界通道，不会被积压的后段卡住。
- **短读与 416**：已入队的字节不重放，从下一偏移退避重试（最多 5 次，429/503 尊重 `Retry-After`）。如收到 416、表示变化或重试耗尽，只发送错误前的连续数据，不会跳过缺口。未满足已承诺长度时，播放器可观察到截断并重新发 Range。
- **读空闲看门狗**：分段单次读取 30 秒无数据则关闭上游响应；等待窗口或播放器读取时不计入读空闲。客户端断开会取消下载及重试。
- **传输层**：连接池 `MaxIdleConnsPerHost=64`、HTTP/2、DNS 缓存 5 分钟。HTTP/1.1 下，未读完的首响应连接可能无法复用。

## 1. 环境准备

确保您的本地开发环境已安装以下工具：
- **Go**: 建议 1.21 或更高版本（用于编译 `proxy.go`）
- **Python**: 3.x（用于运行模拟播放器及测试脚本）
- **PowerShell**: Windows 环境默认自带（用于执行编译及打包脚本）
- **Git**: 用于版本控制
- **UPX**: 可选，用于压缩编译后的可执行文件（在 Android 环境下能大幅缩小体积）

## 2. 本地启动代理服务

在开发阶段，我们直接使用 Go 命令在本地启动代理服务。服务默认运行在 `5575` 端口。

```powershell
cd mediaProxy
go run . -port 5575
```

如果需要查看更详细的调试信息（例如每个分片的下载情况、错误日志），请添加 `-debug` 参数：

```powershell
go run . -debug -port 5575
```

## 3. 测试与模拟播放器请求

在本地服务启动后，需要验证代理是否能正确处理视频的完整播放以及拖拽操作（即 HTTP Range 请求）。

### 3.1 准备测试数据

在 `mediaProxy` 目录下创建一个名为 `playinfo.txt` 的文件，将你需要测试的视频直链（例如迅雷等网盘解析出的原始播放链接）粘贴进去。

### 3.2 运行测试脚本

我们编写了两个 Python 脚本来模拟不同场景的测试：

1. **基础流程测试 (`test_proxy.py`)**: 
   该脚本模拟了完整下载、拖拽到中部、拖拽到尾部以及拖拽后继续播放四个场景。
   ```powershell
   python test_proxy.py
   ```
   **预期结果**: 各个场景返回 `206 Partial Content`，并且能正确下载对应字节数的数据。

2. **播放器模拟测试 (`test_player_sim.py`)**:
   该脚本更贴近实际播放器的行为，通过读取 `playinfo.txt` 中的链接，发起不同 `Range` 的请求，并打印响应头，方便检查 `Content-Range` 和 `Content-Length` 是否正确。
   ```powershell
   python test_player_sim.py
   ```

## 4. 调试错误与代码修改

当遇到播放截断、无法拖拽等问题时，通常是因为 HTTP Range 处理或并发控制不当。以下是常见的排查点：

- **观察 Debug 日志**: 
  检查 `go run . -debug` 输出的日志，特别关注 `statusCode`、`Range` 以及 `ProxyRead/ProxyWorker` 相关的报错。
- **416 错误处理**:
  如果是首请求，返回源站的 416；如果是流中的分段，停止在该分段首个缺失字节，不能继续发送后段或重试 416。
- **429/503 频率限制**: 
  多线程并发请求可能触发服务器的防刷机制。需要加入退避重试（Retry Backoff）机制，并在 `handleGetMethod` 中限制最大线程数（如限制为 16）。
- **Context 与协程泄漏**: 
  使用 `context.WithCancel` 控制并发任务的生命周期。当主请求结束（如用户关闭播放器）时，通过 `cancel()` 通知所有 worker 退出，避免后台持续下载导致内存和连接泄漏。

> **修改建议**: 所有代理逻辑的核心在 `engine`（分段调度 `claim`/`worker`、流式下载 `streamBody`、按序泵出 `pumpTo`）及 `handleGetMethod` 中，修改时需小心 channel 读写顺序与 `context` 生命周期。

### 4.1 自动化测试

仓库内置 `proxy_test.go`，通过 httptest 模拟源站（可注入延迟/限速/429/416/错误 Content-Range 等故障）覆盖以下契约：

```powershell
cd mediaProxy
go test ./...        # 正确性、秒级起播(免探测)、多线程生效、故障重试、降级、seek泄漏
```

关键断言：普通 GET 不额外探测，源站暂停后续数据时播放器仍可读到首块；强验证器源可并发、无验证器源只读一个响应；短读续传不重放，416 和表示变化不跳过缺口；取消 HEAD/GET 后回收源站请求。改动引擎逻辑后必须跑通。

## 5. 编译 Android 二进制文件

### 5.1 DsPlayer Android 市场包

Android 插件子进程不能依赖 Linux `/etc/resolv.conf`：纯 Go `GOOS=linux` 构建会把 DNS 查询发到无服务的 `127.0.0.1:53` / `[::1]:53`。市场 Android 包必须用 Android NDK 的 `GOOS=android` + `CGO_ENABLED=1`，让 `net.DefaultResolver` 走 Android 系统 `getaddrinfo`；新版安全会话的地址预检、实际回源和重定向校验共用这条解析路径。

```powershell
powershell -File .\scripts\build_market_android.ps1 -Ndk "<NDK目录>"
python -I market_zip.py --ver <version> --platform android `
  --android build\mediaProxy-android
```

不要把 `build_goproxy.ps1` 产出的 `GOOS=linux CGO_ENABLED=0` 二进制作为 DsPlayer Android 市场包；它仍可用于旧的 TVBox/JAR 兼容链路。`market_zip.py` 会读取 Go build metadata 拒绝错误目标。Windows 市场包继续使用 `GOOS=windows CGO_ENABLED=0`。


### 5.2 旧 TVBox/JAR 二进制

在本地测试通过后，可将 `mediaProxy` 交叉编译为旧 TVBox/JAR 链路使用的 Android 可执行文件。

在 `mediaProxy` 目录下，直接运行提供的 PowerShell 脚本：

```powershell
.\scripts\build_goproxy.ps1
```

**脚本主要工作**:
1. 设置环境变量 `GOOS=linux`，分别针对 `GOARCH=arm` (32位) 和 `GOARCH=arm64` (64位) 进行编译。
2. 禁用 CGO (`CGO_ENABLED=0`)，移除调试信息 (`-ldflags="-s -w"`) 以减小体积。
3. 输出文件存放至 `goProxy/goProxy-arm` 和 `goProxy/goProxy-arm64`。
4. (可选) 如果系统中存在 `upx` 命令，脚本会自动对编译结果进行 UPX 压缩。

## 6. 打包 custom_spider.jar

编译好的 Android 可执行文件最终需要打包进 `custom_spider.jar` 中的 `assets` 目录下供 TVBox 等客户端使用。

在 `mediaProxy` 目录下，运行打包脚本：

```powershell
.\scripts\update_jar.ps1
```

**脚本主要工作**:
1. 将 `goProxy` 目录下的 `goProxy-arm` 和 `goProxy-arm64` 添加或更新到上一级目录的 `custom_spider.jar` 的 `assets/` 路径中。
2. 自动计算更新后 `custom_spider.jar` 的 MD5 值。
3. 将生成的 MD5 值写入 `custom_spider.jar.md5` 文件中。

至此，整个开发、测试、编译、打包的闭环流程完成。你可以将生成的 `custom_spider.jar` 和 `custom_spider.jar.md5` 发布到你的源中供用户更新。
