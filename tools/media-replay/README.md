# media-replay：同一码流的旧解码链基线

在 Windows 开发机**生成一次，回放同一文件**。`record` 只调用 `winmedia.Source` 的 `pattern` 模式；`play` 只调用 `winmedia.Sink(..., false, ...)`。不打开查看器，不采集桌面，不连接设备，不发输入，不用凭据。只在可信的本地目录使用本工具自己生成的语料，不是通用 H.264 播放器。

```powershell
# 从仓库根运行。record 不覆盖已有文件；要保留上一次的对照物。
$null = New-Item -ItemType Directory -Force work
.\tools\media-go.ps1 build -trimpath -o work/media-replay.exe ./tools/media-replay
$file = 'work/pattern-60.lrp'
$record = .\work\media-replay.exe record $file 60 | ConvertFrom-Json
if ($LASTEXITCODE -ne 0) { throw $record.error }
foreach ($i in 1..2) {
    .\work\media-replay.exe play $file $record.corpus_sha256
    if ($LASTEXITCODE -ne 0) { throw "play $i failed" }
}
```

- **文件契约（v1）**：8 字节 ASCII `LRPAT01\n`（末字节 `0A`），`uint32` AU 数，随后每个 AU 是 `uint32` 原始 90 kHz RTP stamp、`uint32` 字节数、原样 Annex B 数据。整数均为小端。首 AU 必须是 IDR；1–300 AU，每 AU ≤ 4 MiB，整文件 ≤ 32 MiB，不允许尾随数据。**SHA-256 覆盖整个文件，含顺序、边界和时间戳。** 回放先校验录制时的摘要，再解析同一份内存；按顺序送 AU，不按墙钟节拍重演网络抵达。
- **成功条件**：输入全部取走，收到 N 次解码回调，每次都能从 NV12 像素读出严格递增的 pattern 计数器，并取得 Sink 的解码器选择日志。末 AU 后保持输入通道打开，等异步输出，不补帧。`decoder` 是最后选用的 MFT；`decoder_fallback_observed` 仅反映 Sink 报告的初始化或运行中回落，详情（含可用的 HRESULT）见 `decoder_log`。
- **退出**：`0 ok`；`1 error`（参数、文件、摘要或其他错误）；`2 incomplete`（录制提前结束或回放验证不全）；`3 timeout`（整次 20 秒）；`4 cancelled`（Ctrl+C）。取消后最多再等 2 秒收尾。已返回的 Sink 才输出计数；原生调用卡住则只报错误，不猜末帧。需区分退出码时运行 EXE，`go run` 不透传所有子程序退出码。

## 本机实测 · 2026-12-04

旧链基线 `d0d757c`，Windows/amd64、Go 1.27.4、Zig 0.15.2。NVIDIA H.264 Encoder MFT（1280×720@60）生成的这**一份**文件为 211,612 字节，首末原始 stamp 为 `1541` / `90041`。文件独立散列与 `record` 相同：`6597d6fc2a888b2775935da348951c34de709ed54de33482fc16d35f96976734`。没有提交媒体；重新录制不保证相同摘要。

| 对该文件分别启动 `play` | AU / 解码回调 | 实读像素计数器 | Sink 报告的解码器 | 观测到回落 |
| --- | --- | --- | --- | --- |
| 第一次，退出 0 | 60 / 60 | 0 至 59，逐个递增 | hardware DXVA MFT: Microsoft H264 Video Decoder MFT | 否 |
| 第二次，退出 0 | 60 / 60 | 0 至 59，逐个递增 | 同上 | 否 |

两次均报告 `1280x720 (DXGI surface=true)`。这证明同一合成编码输入在**不可见的旧链**得到这些解码回调，不证明零拷贝、呈现、整帧拷贝次数、丢帧率、P95 或性能改善。无硬件的格式、错摘要、回落日志和异步尾帧负例：`.\tools\media-go.ps1 test -count=1 ./tools/media-replay`。
