# Windows Qt Quick：同设备 D3D11 纹理呈现

`LandRemote::QtD3D11Surface` 是独立的 **C++ 静态库**（Windows、C++17、Qt 6.8+）。默认 SDR 路径由 `D3D11SurfaceItem` 把已经准备好的不透明 RGBA8 纹理交给 scene graph 的 image node，窗口和交换链归 Quick 管理。独立的 `HdrPresenter` 需要宿主显式接入。原生接口按当前 Qt SDK 重编；此处实测版本是 6.8.3，不承诺跨版本二进制兼容。

## 接入与线程契约

```cmake
add_subdirectory("${LANDREMOTE_SOURCE}/desktop/render" landremote-render)
target_link_libraries(my_viewer PRIVATE LandRemote::QtD3D11Surface)
```

1. **宿主选择设备。** 在第一个 Quick 窗口之前设 `QQuickWindow::setGraphicsApi(QSGRendererInterface::Direct3D11)`。若已有进程内 D3D11 设备，在初始化窗口的 scene graph **之前**调用 `window.setGraphicsDevice(QQuickGraphicsDevice::fromDeviceAndContext(device.Get(), context.Get()))`；宿主持有二者直至 Qt 不再使用它们。若采用 Qt 创建设备，只在受支持的 scene graph render-thread 回调读取 `QSGRendererInterface::DeviceResource`，不要从工作线程查询窗口。相同 adapter/LUID 不等于相同 device。
2. **GUI 线程创建、布局、销毁 item。** `#include <landremote/render/d3d11_surface_item.h>`；`auto *item = new landremote::render::D3D11SurfaceItem(parentItem); item->setSize(parentItem->size());` 宿主控制后续布局；item 居中等比显示整张纹理。查看器通过 `viewportRect` 获取已显示画面的输入坐标范围。把 `auto feed = item->feed();` 的副本交给生产线程，**不要传 item 指针**。
3. **生产端交付一张定稿的纹理。** `feed->submit(std::move(texture))` 的参数是 `Microsoft::WRL::ComPtr<ID3D11Texture2D>`。`Queued` 只表示入槽，不是显示成功；空纹理返回 `EmptyTexture`。只有一个待消费槽，覆盖不积压帧。`feed->clear()` 显式撤下画面，也可覆盖待消费帧。item 析构后提交非空帧或 clear 都返回 `Closed`。`submit/clear/stats` 可在工作线程使用；通知合并并排入 GUI 线程，调用方不必逐帧 invoke 或轮询 item。
4. **GPU 顺序由生产端保证。** 只使用允许多线程持有/释放 COM 资源的设备，不能使用 `D3D11_CREATE_DEVICE_SINGLETHREADED`。输入的写操作必须已经排在 Qt 采样之前（例如同一 immediate context 上按顺序发命令，且与 Qt 正确串行化）。`submit()` 不执行 deferred command list、不等待 fence、不保护共享 immediate context；禁止提交后继续改写/归还复用池。保留 COM 引用保护**对象寿命**，不保护**像素不被覆盖**。池化纹理随元数据传入 `submit(texture, meta, lease)`；生产端在最后一个 lease 释放时插入采样完成查询，查询完成后才能复用槽位。

## 视口几何与输入坐标

`LandRemote::ViewportGeometry` 只依赖 C++17。包含 `<landremote/render/viewport_geometry.h>`，在 `landremote::render` 下调用。Quick 和解码器沿用同一份整数 Fit 算法，Quick 的原始大小和手动缩放通过适配层保留完整图像的 `viewportRect`，供滚动条和锚点缩放使用。Fill、边缘跟随、窗口恢复和偏好解析目前由几何库提供，查看器尚未接入这些操作。

```cpp
auto layout = ComputeViewportLayout(2560, 1440, 1920, 1080, 1.5,
                                    ScaleMode::Actual1To1, FPoint{123, 87}, 42);
auto point = LogicalToPhysicalPx(layout, {100, 200});
auto hit = ClientPxToRemoteNormalized(layout, point.x, point.y);
// Remote pixel (273, 387). Check hit.insideVideo before sending input.
```

- 以画布左上角为原点，客户区尺寸已经扣除标题栏。Qt 逻辑坐标只在边界转换一次。矩形用 `x, y, width, height`，右、下边界不含在内。像素索引从 0 到尺寸减 1，端点间可传小数。首末像素映射到源裁剪区的首末像素，归一化分母为**完整帧**对应尺寸减 1，与 Go 端 `qtPresentation.pixel` 一致。单像素轴没有可插值跨度。
- `Fit` 以实际整数目标矩形做命中测试，缩放时沿用呈现器的偶数对齐规则。`Actual1To1` 始终为一个远端像素对应一个物理像素，源区域吸附到整数像素。`Fill` 保持比例，允许分数裁剪。省略平移时裁剪居中，显式传 `FPoint{0, 0}` 到左上角。平移以远端像素计，下一步保留 `clampedPanPx` 的小数余量，绘制和输入读取同一份 `sourceRectPx` 和 `destRectPx`。
- 窗口取目标显示器的物理工作区。无有效保存位置时先取宽高各 80%，按首帧比例和四边非画面区收紧。把 Qt 的最小窗口尺寸按目标屏 DPR 换算后传入。`ResolveViewportPrefs({}, globalFields)` 校验全局配置，再用 `ResolveViewportPrefs(global, peerFields)` 覆盖指定字段。缺省为窗口化 Fit、关闭边缘跟随、记忆窗口边界。

### 后续接入

1. [NV12 呈现器](../decoder/nv12_presenter.cpp) 的可见帧可能有 `f.x/f.y` 偏移。用 `ComputeBlitSource(layout, 2)` 求包含裁剪区的偶数矩形，叠加偏移后转换为 `RECT{left, top, right, bottom}`。若裁剪有余量，先在 GPU 上按 1:1 转换该区域，再由 Quick 按 `sampleRectPx` 取样，避免将奇数平移挪到相邻像素。若没有合法偶数区域，不可读到帧外。当前 RGBA 纹理仅含画面，目标在纹理内从零开始，画布上的位置由 Quick 按 `destRectPx` 放置，避免重复缩放。
2. [窗口](../qt/remote_viewer_win.cpp) 的 `sizeToWorkArea` 在首帧前调用。可先用未知尺寸计算安全初值，在没有保存位置且用户尚未调整时按首帧收紧。[控制器](../qt/remote_viewer_controller.cpp) 的 `normalized` 同时服务鼠标和文件拖放，应使用已呈现帧对应的布局。几何变化由调用方推进 64 位版本，随事件传递，落点使用前以 `ValidateDropGeometryRevision` 比对。当前传输协议尚未携带版本。

## 接受与拒绝

| 项 | 契约 |
|---|---|
| 设备/后端 | 在 `updatePaintNode` 检查 Qt Direct3D11、非空 device 与纹理所属 device 的 COM 身份。默认拒绝 DXGI 软件 adapter，无法确认 adapter 时也拒绝；只有显式构造 `D3D11SurfaceItem(parent, AdapterPolicy::AllowSoftwareForTest)` 才允许 WARP 纹理。Qt Quick 的 raster/software 后端始终拒绝。 |
| 格式/布局 | 只接 `DXGI_FORMAT_R8G8B8A8_UNORM`，输入约定 alpha 全 1。单个完整 2D surface、1 mip、1 array slice、单采样；必须有 shader-resource bind，可额外有 render-target bind。只接 DEFAULT 或 IMMUTABLE usage，无 CPU access、misc 或其他 bind flags。BGRA、NV12、sRGB/typeless、共享或 keyed-mutex 资源、MSAA/数组切片都不猜、不转。不做 HDR、色域或视频范围转换。 |
| Qt 导入 | 只用公开 `QNativeInterface::QSGD3D11Texture::fromNative`，检查返回的 native interface 仍指向供入的纹理。wrapper 与持有原纹理的 COM 强引用放在渲染节点里；替换/销毁时先移除旧引用方，再释放 native 引用。尺寸或焦点变化无需重新提交。 |
| 失效 | 不合规或导入失败时，下一次 sync 删除旧节点，露出下方内容（不会把旧帧当新帧）。scene graph 失效后不自动重放已消费帧；生产端须为当前设备重新交付。隐藏/暂停 sync 时只保留最新待处理操作。 |

`feed->stats()` 给出线程安全快照：`submitted`（非空入槽）、`superseded`（尚未导入就被覆盖）、`wrapped`（已装到 image node）、`rejected`（sync 拒绝）、`discardedOnClose`（销毁时丢弃的待处理帧）。`lastSync` 给出最近一次处理结果，如 `ForeignDevice`、`UnsupportedFormat`、`SoftwareAdapter`、`Cleared`。提交与 sync 异步；**`wrapped` 不是 `Present()`，也不计解码、扫描输出或物理帧率**。

## 独立 HDR 呈现器

现有查看器仍走 SDR。换代时，GUI 线程调用 `invalidatePresentation()` 清空 SDR 的已显示回执、尺寸和待导入纹理。仅撤销回执并保留布局尺寸时沿用 `revokePresentation()`。两者都会推进可见性代际，旧节点在下次同步时退役。

新窗口通过 `<landremote/render/hdr_presenter.h>` 使用专属 HWND。窗口、离屏 Quick、解码复制池和呈现器共享同一个 D3D11 设备，宿主串行提交 immediate context 命令。

1. 窗口曝光、显示器变化、全屏、DPI 或尺寸变化时，在 GUI 线程调用 `configure`。它核对实际输出、适配器、PQ 模式和白电平。返回 `S_FALSE` 时暂停并等待重新探测。输出不支持或设备失效时隐藏旧画面，交由会话层恢复 SDR。
2. 配置确认成功后调用 `acknowledge`。用 `setLayout` 提交物理像素布局及画布原点，解码前保存 `ticket()`。调用方负责校验码流、时间戳和 P010 复制结果，迟到帧不得换用新 ticket。
3. 在 Quick 的 `endFrame()` 之后调用 `present`。视频由 P010 解包到线性 BT.2020 FP16，合成预乘 sRGB RGBA8 界面后写入 RGB10A2 PQ 交换链。静态画面仍需轮询 `refreshOutput`，白电平变化时用最新界面调用 `redraw`。失焦、隐藏、取消配置和关闭时立即 `invalidate`。
4. `presented()` 只返回当代实际提交成功的帧。输入授权另查焦点、FrameTag 和权限。即使提交失败，也必须保留纹理租约至返回的非空 `SamplingDone` 查询完成。设备丢失时隔离旧池。

独立测试在下方 CMake 配置中加 `-DLANDREMOTE_HDR_SELFTEST=ON`，再执行 `ctest --test-dir $out -L hdr -V --no-tests=error`。默认关闭。回执测试无需 HDR 屏。WARP 和硬件合成测试使用合成 P010 与真实离屏 Quick 纹理。原生窗口测试只在已启用 PQ 的输出上核验交换链，环境不支持时返回 77，不更改系统 HDR 开关。

## 离屏自检与复现

`viewport_geometry_test` 独立验证几何、输入往返、平移、窗口和偏好。仅运行纯 C++ 测试时可传 `-DLANDREMOTE_RENDER_GEOMETRY_ONLY=ON -DBUILD_TESTING=ON`，无需 Qt 或图形设备。完整离屏自检还在 WARP 和硬件设备上检查 1:1 奇数偏移裁剪后的像素与过滤方式。

从本 worktree 根目录，在单独的 PowerShell 会话按 [构建指南](../../BUILDING.md) 设置 SDK 路径。构建及临时目录放在 `desktop/render/.local`（Git 已忽略）。子项目默认不编自检，独立配置时默认开启。

```powershell
$qt = $env:QT_ROOT
$cc = $env:MINGW_BIN
$env:Path = "$qt\bin;$cc;$env:Path"
$src = (Resolve-Path 'desktop/render').Path
$out = "$src\.local\build"
$env:TEMP = $env:TMP = (New-Item -Force -ItemType Directory "$src\.local\tmp").FullName
$env:PYTHONDONTWRITEBYTECODE = '1'
cmake -S $src -B $out -G Ninja "-DCMAKE_PREFIX_PATH=$qt" "-DCMAKE_CXX_COMPILER=$cc\g++.exe" -DCMAKE_BUILD_TYPE=Release -DLANDREMOTE_RENDER_SELFTEST=ON
if ($LASTEXITCODE) { throw 'configure failed' }
cmake --build $out
if ($LASTEXITCODE) { throw 'build failed' }
ctest --test-dir $out -V --no-tests=error
```

`landremote_surface_selftest.exe` 在当前进程设置 `QT_QPA_PLATFORM=offscreen`，`QT_QUICK_BACKEND=rhi`（负例用 `software`）。不调用 `show()`、不采集桌面、不发物理输入。两条 D3D11 测试分别明确请求 HARDWARE 和 WARP；要求的设备不支持/不可用时打印原因，返回 77，CTest 报 **Skipped** 而非通过。已有设备而 Qt 初始化、导入、像素或计数出错是失败。缺编译 SDK 也是配置失败，不伪装成测试结果。

**2026-12-04 开发机，Qt 6.8.3 / MinGW 13.1.0（64 位）/ Release / Ninja：**

| CTest | 实测结果 |
|---|---|
| `surface.hardware` | 通过。非 software 标记的 HARDWARE device 上用 D3D11 clear/copy 生成 8×4 测试纹理，Qt 输出到独立 32×24 render target；测试代码读回红/蓝分区并验证取向、缩放、替换、清除与失效后重交。 |
| `surface.warp` | 通过。默认策略先拒绝 WARP；显式允许后渲染相同图案并检查相同像素。WARP 是软件光栅，不是硬解证据。 |
| `surface.reject-software` | 通过。真实的 Qt 软件 scene graph 拒绝 D3D11 输入，`UnsupportedBackend`、`rejected=1`、`wrapped=0`，离屏底色未变。 |

两条 D3D11 正例还检查：生产线程连续交付时只绘制新帧，生产端释放引用后仍可绘制，拒绝 BGRA/NV12、数组、缺 SRV bind 和同 driver 不同 device，带待处理通知销毁后 feed 仍可安全返回 `Closed`。本机两种设备均可创建 NV12 负例（其他设备无法创建时单独注明）；各正例最终 `submitted=12 / superseded=1 / wrapped=5 / rejected=5 / discardedOnClose=1`。像素读回、staging、raster 负例的 `QImage` **只在测试目标中**。自检是单线程 RenderControl 加独立投递线程，不覆盖可见窗口的 threaded render loop、解码或双机链路。

## 与产品硬解器的接缝

`D3D11SurfaceItem` 仍只接独立的 RGBA8 纹理，不接 NV12 或跨设备句柄。上游 [QtSurfaceDecoder 与同码流验收](../decoder/README.md) 已把产品 MFT 的 NV12 sample/slice 在同一 device 上转换成这种纹理，并用 60 个固定 AU 通过了离屏对照。桌面查看器已通过本地管道接收 Go 网络 Sink 的 AU，在实际窗口交换后发送回执。两份自检各自限定了证据范围，不把 Qt 导入算作 `Present()`。

Qt 6.8 公共契约：[D3D11 纹理导入](https://doc.qt.io/qt-6.8/qnativeinterface-qsgd3d11texture.html)（仅 2D RGBA；不接管原纹理，仅在渲染线程调用）、[指定已有设备与 context](https://doc.qt.io/qt-6.8/qquickgraphicsdevice.html#fromDeviceAndContext)、[item 渲染线程回调](https://doc.qt.io/qt-6.8/qquickitem.html#updatePaintNode)、[离屏 RenderControl](https://doc.qt.io/qt-6.8/qquickrendercontrol.html)。
