# Windows：硬解 NV12 到 Qt Quick 的同码流回放

可以用[已保存的 60 个 H.264 AU](../../tools/media-replay/README.md)做一个本机对照：**同一个硬件 D3D11 device、同一份输入、两个新的产品解码器实例、同一个 Qt item 实现**。一路走现有的 `lr_pop` CPU 字节出口，另一路把 MF 解码池的 NV12 slice 直接交给 GPU 视频处理器。两路都绘制到离屏纹理，从 **Qt 最终输出**读帧号。不需要主控机、窗口选择、网络或输入权限。

## 验收结果 · 2026-12-04

Windows x64 build 26300；Qt 6.8.3、MinGW GCC 13.1.0、CMake 4.5.1、Ninja、Release。固定语料 211,612 字节，1280×720，SHA-256 `6597d6fc2a888b2775935da348951c34de709ed54de33482fc16d35f96976734`。测试先对只读取得的**整份文件**验固定摘要，再从同一块内存按原始 AU 边界/时间戳回放；不重新编码、不补 AU，不接受替换摘要。两次 MFT 均为 `hardware DXVA MFT: Microsoft H264 Video Decoder MFT`。

| `decoder.compare`，每列一次 60 AU 回放 | CPU 字节对照 | NV12 租约 |
|---|---:|---:|
| 解码输出 / 与输入匹配的 MF 时间戳 | 60 / 60 | 60 / 60 |
| 经验证的 NV12 租约 / 其中非零 array slice | 不取租约 | 60 / 50 |
| 完整解码子资源 → staging 的 `CopySubresourceRegion` | 60 | **0** |
| 完整 staging `Map(READ)` / 返回 CPU 字节帧 | 60 / 60 | **0 / 0** |
| CPU → GPU 整帧上传 | 60 | **0** |
| GPU NV12 → 独立 RGBA8 `VideoProcessorBlt` | 60 | 60 |
| Qt 导入 / 离屏绘制 / swapchain `Present` | 60 / 60 / 0 | 60 / 60 / 0 |
| **仅测试**：从 Qt 输出拷贝并读回 931×1 marker 行 | 60 | 60 |
| 应用显式 `CopySubresourceRegion` 合计（含上行） | 120 | 60 |

两个结果逐帧读出编号 **0–59**，且每帧 32 个 RGBA 探针的有序字节完全一致（合并 SHA-256 `cdb6f78d7df904014d0e32b87bf1586093cf5e64891db450ab507dc0576f3c6a`）。不是仅用时间戳猜帧号。两路均无 feed 拒绝/覆盖；无交换链，`wrapped` 不当作物理呈现。

**硬件证据不只看 MFT 名字。** 每个租约都通过同设备、单 buffer 的 `IMFDXGIBuffer`、NV12、`BIND_DECODER`、默认 usage、无 CPU access、子资源/边界检查。GPU 路先跑，核对本进程、该适配器的 WDDM `VideoDecode` 引擎原始 Running Time 有正增量；CPU 字节对照也用硬解，区别在于回读/上传。上述实测增量分别为 116430 / 116411 ticks，数值可变、不是逐 AU 的引擎事件或延迟。读不到该计数器、没有增长、实际输出是 CPU buffer、色彩转换不支持、Qt 拒绝或 marker 不符，均**失败**，不把软件成功、跳过或只导入纹理报成通过。

**计数边界：** 旧路使用真实 `lr_pop`/`copySurface`；为了比较同一个终点，测试把这些字节上传一次再经过同一转换器、同一 Qt consumer，**不是**对旧 Win32 swapchain 的上传/Present 测量。新路不另作整帧 GPU→GPU `CopyResource` 或 `CopySubresourceRegion`；但 blit 确实写一张新 RGBA 纹理，Qt 再采样绘制。以上是应用调用计数，不含驱动、MFT、Qt 内部实现或压缩 AU 复制。marker 回读仅在测试中，不能据此声称整机“零拷贝”。图案为灰阶，非色度/全图逐像素比对。串行逐帧等 GPU、读 marker，不报告 CPU 占用、P95、刷新率、桌面可见性或端到端延迟。

## 复现

从此工作树根目录在单独的 PowerShell 中运行。只读现有 SDK 和语料；所有生成物/临时目录放在本树 `work/`，不部署。缺少文件请取回原始语料，而不是重录或改摘要。

```powershell
$qt = $env:QT_ROOT
$cc = $env:MINGW_BIN
$f = (Resolve-Path 'work/proof/pattern-60.lrp').Path
$sha = '6597d6fc2a888b2775935da348951c34de709ed54de33482fc16d35f96976734'
if ((Get-FileHash -LiteralPath $f -Algorithm SHA256).Hash -ne $sha) { throw 'wrong corpus' }
$env:Path = "$qt\bin;$cc;$env:Path"
$env:TMP = $env:TEMP = (New-Item -ItemType Directory -Force work/tmp).FullName
$env:PYTHONDONTWRITEBYTECODE = '1'
cmake -S desktop/decoder -B work/proof-build -G Ninja "-DCMAKE_PREFIX_PATH=$qt" "-DCMAKE_CXX_COMPILER=$cc\g++.exe" -DCMAKE_BUILD_TYPE=Release -DLANDREMOTE_DECODER_SELFTEST=ON -DLANDREMOTE_RENDER_SELFTEST=ON "-DLANDREMOTE_PATTERN_60=$f"
if ($LASTEXITCODE) { throw 'configure failed' }
cmake --build work/proof-build
if ($LASTEXITCODE) { throw 'build failed' }
ctest --test-dir work/proof-build -V --no-tests=error
if ($LASTEXITCODE) { throw 'tests failed' }
```

本机 **6/6 通过，无跳过**。`decoder.compare` 为上述 A/B；`decoder.lease` 持有第 0 帧直到其余 59 帧都已解码/归还，拒绝向未释放租约写入，并从旧帧的非零裁剪区 `(24,24,960,32)` 经 Qt 仍读到 0；`decoder.reject` 拒绝改过的语料、WARP、异 device、越界 slice、奇数裁剪，强制软件解码同一文件得到 60 个 CPU 帧但 **0 个租约**。另三项是[原有 render 自检](../render/README.md)；其中 WARP 正例只验证绘制，不提供硬解证据。

另外用本树修改后的 Go 原生构建（Go 1.27.4 / Zig 0.15.2，无媒体测试标签）运行原 `media-replay play`：同摘要、60 个 DXGI 字节帧、像素编号 0–59、未报告回落。`go test -count=1 ./tools/media-replay` 及 `internal/winmedia` 的 `TestOpenMFT`、`TestNativeFrameBufferContract`、`TestFrameBytes`、`TestFrameCounterIsInPixels` 通过；未跑会解其他码流的全量媒体测试。

## 给产品接线的接口与限制

1. CMake 用 `add_subdirectory(<repo>/desktop/decoder landremote-decoder)`，链接 `LandRemote::QtSurfaceDecoder`；作为子项目时默认不带 proof。库直接编译[产品 MF 实现](../../internal/winmedia/mf_windows.cpp)，没有第二个 H.264 解码器。单个进程内只链接一份 MF 实现。
2. 产品窗口在 `sceneGraphInitialized` 中取得 Qt 的 D3D11 device。解码线程在该设备上验证硬件适配器、H.264/NV12 profile 和多线程保护，再创建 MF 解码器。离屏夹具继续使用自建设备和 `lr_open_surface_decoder`。
3. `RemoteVideoDecoder` 的有界队列接收 AU，通过 MF 输出时间戳关联元数据。解码输出按实际 NV12 slice 和可见区转换至四槽 RGBA8 池。blit 查询保护输入 sample；Qt 释放纹理租约后插入的采样查询保护 RGBA8 槽。尺寸改变时创建新一代槽位。
4. 支持 progressive、偶数裁剪、SDR studio-range BT.709 输入。测试中的 CPU 字节对照仍有独立输出；产品渲染走租约路径。使用固定语料配置桌面测试的 `LANDREMOTE_PATTERN_60` 可运行 `qt_viewer_replay`，验证私有桌面上的管道收包、解码、交换和回执。真实双机验收另行记录。
5. `setViewport` 接收物理画布大小、DPR、缩放模式、平移和几何版本。解码线程保留最近一帧的 NV12 租约，静止画面也能重新绘制。适应模式沿用整数缩放。其余模式通过 `ComputeBlitSource(layout, 2)` 取得偶数边界，在 GPU 上等尺寸转换。RGBA 纹理的私有数据携带精确采样区和目标布局，[ViewerSurface](../qt/viewer_surface.cpp) 在 Qt 场景图中应用奇数或小数裁剪偏移，交换后公开对应的输入布局。
