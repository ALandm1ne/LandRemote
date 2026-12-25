# LandRemote · Windows 设备工作台

工作台与独立的远程桌面窗口由同一个 `landremote-qt.exe` 管理。相邻的 `landremote.exe desktop-bridge` 负责设备身份、连接与设置持久化。就绪设备可选择「进入桌面」或「只读观看」。Qt 使用返回的会话描述符打开本地管道，在自己的 D3D11 设备上解码和呈现画面。关闭查看器只结束本次出站连接。

## 构建和打包

以下为 **Windows x64 / PowerShell**，从开发工作树根目录执行。使用同一套 Qt 6.8.3 MinGW 和配套的 13.1 x64 编译器，不混用 MSVC。Qt 需要 Quick、Qml、Widgets、Quick Controls Basic、Layouts，以及测试用的 Test、offscreen 插件。使用一个新的空打包目录，以免混入旧 DLL 或测试程序。

```powershell
$qt = $env:QT_ROOT
$cc = $env:MINGW_BIN
$env:Path = "$qt\bin;$cc;$env:Path"
$build = 'work/qt-prod'
$stage = 'work/qt-package'
cmake -S desktop/qt -B $build -G Ninja "-DCMAKE_PREFIX_PATH=$qt" -DCMAKE_BUILD_TYPE=Release -DBUILD_TESTING=OFF
cmake --build $build --target landremote-qt
cmake --install $build --prefix $stage
windeployqt --release --no-translations --compiler-runtime --skip-plugin-types qmltooling --qmldir desktop/qt/ui "$stage/landremote-qt.exe"
```

每步须成功再继续。Ninja 单配置的产物是 **`$build/landremote-qt.exe`**（Windows GUI 子系统，无控制台）。安装目标复制该程序、字体目录和 `qt.conf`；`windeployqt` 补齐 Qt/MinGW DLL、平台/图片插件和 QML 模块。保留整个运行时目录结构。**另放**与本协议匹配的 Go `landremote.exe` 和它自身所需的原生依赖到包内；前后端 exe 必须相邻。不要把测试构建的 `tests/landremote.exe`、`shell_test.exe`、组件演示或夹具放进产品包。无需 `desktop/render`、QML 源码树或测试插件即可运行。

启动入口是 `landremote-qt.exe`。传 `--state-dir "<临时目录>"` 会将绝对化的目录作为单独参数传给子进程；省略时使用后端自己的默认位置。**真实后端即便使用空目录也不是合成测试**；本目录的 CTest 不需要它。

## 首次启动与关闭

- 成功读到空快照：标题为「LandRemote · 设备工作台」，设备数为 0，详情为「未选择设备」，没有开始或唤回按钮；底部显示后端提供的本机状态和安全提示。可从工作台发起配对。已配对后可手动刷新，选择设备不会自动连接。
- 就绪设备的「进入桌面」只发 `start`；已连接设备的查看按钮只发 `reveal`，不会找不到 viewer 就重连。工作台底部和托盘菜单单独显示**别人是否正在共享本机屏幕**，与选中设备无关。入站共享时可撤销键鼠并保留观看，也可断开共享（工作台需确认）；托盘图标加红点，不弹窗抢焦点。设置中的「重新允许未来会话控制」不升级当前会话。
- 「设置」修改关闭方式，后端确认才生效。在托盘可用、已确认本机服务和隐藏偏好时，X 隐藏；一次过期的设备操作被拒不会把 X 临时变成退出。单击托盘图标或「打开工作台」返回。**无托盘时 X 始终退出**。从设置或托盘选「退出」会收回自己的子进程。其他所有者占用时，只显示安全状态，不接管、不重试。Windows 版另外检查当前桌面的 Explorer 任务栏是否存在；不能仅凭 Qt 报告支持托盘就隐藏。
- 缺少相邻后端会显示安装错误，不尝试 PATH、SSH 或备用网络连接。失败时仍可退出。

## 查看器画面缩放

在右上角「控制中心」选择「适应」「1:1 原画」或「填充」。适应显示完整桌面，1:1 让每个远端像素占用一个本机物理像素，填充按窗口比例裁切。画面超出窗口时可拖动滚动条，开启「边缘跟随平移」或点击「居中视野」。只读观看还支持拖动画面和滚轮缩放。控制会话保留远端拖动和滚轮操作。

查看器以普通窗口打开，按目标显示器工作区限制上次保存的窗口位置和尺寸。缩放模式、边缘跟随和普通窗口位置保存在本机 `LandRemote/LandRemoteQt` 的 `viewer` 设置中，所有设备共用。手动缩放比例和平移位置仅在当前会话生效。上述本地选项不写入 Go 桥接消息。

## 私有管道与生命周期

`bridge.cpp` 直接用绝对路径 `QProcess::start(program, args)`；标准错误丢弃。按 LF 切分 v1 JSON，一个请求一个回复，允许分片，最多 1 MiB/行。启动及空闲观察用 `snapshot`（间隔 2 秒）；只有明确点击刷新才发 `refresh`。返回的设备身份、阶段和入站能力是操作依据，不按名称或地址匹配。快照在途时最多缓冲一次用户意图，在最新状态上再次验证；操作在途时不重发。仅本地激活窗口的唤回点击可向**自己的运行中子进程 PID** 授权前台，不使用全局前台权限。

`canDisconnect` 表示本机有入站共享；`controlPolicy` 是本机政策，不证明当前会话持有键鼠。字段缺失或值未知一律当作 `unavailable`，不妨碍旧后端的断开操作。设备操作被拒会暂停出站操作，但不会使已确认归属的健康子进程失去本机管理权；同一回复里的入站字段仍生效。撤销与重新允许只发 `set-control`（`mode` 分别为 `read-only`、`allowed`），不会重连设备。

仅在 windows QPA 下，Qt 将实际工作台 HWND 作为定位提示传给自己的直接子进程；主窗或托盘可达、且后端确认可以管理键鼠权限时，才在该窗上设置 `LandRemote.HostControls.v1`。被控端逐次核对句柄所属 PID 是自己的父进程，且标记仍在；仅有环境变量不能关闭独立提示窗。退出、桥失败、权限管理不可用或原生窗口销毁时撤标；隐藏到托盘后若托盘消失，先显示工作台。会话开始时缺少可核验的管理面就使用独立提示窗；已由工作台接管的会话失去该管理面时则停止。

启动/快照限时 8 秒，用户操作 60 秒；协议损坏、超时、进程退出或 `resident-in-use` 后撤销操作能力且不重启。正常空闲退出发 `quit` 后关闭 stdin；忙时只关 stdin，让 EOF 接续当前请求。4 秒后仍不退出才终止这个子进程。窗口线程不阻塞等回复。若管理壳被强制结束，子进程应读到 EOF；真实后端的资源回收由其实现负责。

## 隔离测试及证据边界

```powershell
$test = 'work/qt-test'
cmake -S desktop/qt -B $test -G Ninja "-DCMAKE_PREFIX_PATH=$qt" -DCMAKE_BUILD_TYPE=Release -DBUILD_TESTING=ON
cmake --build $test
# 可选：在 $test/tests 下保存 synthetic-empty.png、synthetic-ready.png
$env:LANDREMOTE_QT_TEST_IMAGES = '1'
ctest --test-dir $test -j 2 --output-on-failure
```

`qt_shell_protocol` 用原生合成子进程覆盖分片、严格校验、超限、进程退出、超时、只观察不刷新、陈旧/重复动作、两种 viewer 操作和占用不重试。`qt_shell_lifecycle` 在 offscreen/software 下装载实际资源，覆盖空状态、选择及连接/唤回路由、设置、模拟有托盘时隐藏、无托盘 X 退出、忙时 EOF 和超时收尾；还在独立临时目录运行真正的 GUI exe，强制结束这个测试实例并验证合成子进程读到 EOF。截图仅来自测试自身的 offscreen 窗口。测试子进程要求明确的临时夹具标记；没有真实设备、凭据、通知区域或前台交互。

2026-12-05 新增合成验证：协议测试覆盖旧后端、未知政策和排队期间入站消失；生命周期测试用真实 QML 按钮和托盘的 QAction 验证撤销、仅对未来重新允许及断开。`qt_shell_native_marker` 用 windows QPA 创建**不显示**的真实工作台 HWND，以模拟托盘可达性验证属性值、失去入口、窗口重建、出站或设置操作被拒时仍可撤权/断开、政策丢失、桥退出及壳退出；不注册系统托盘。三组均不启动正式后端，不证明媒体原窗已实际退场或当前会话已停止接受输入。

2026-12-04 在原生 Windows / Qt 6.8.3 / MinGW 13.1.0 上构建并通过上述两组 CTest。此外，在独立打包副本（仅测试副本加 `qoffscreen.dll` 和合成后端、PATH 不含 SDK）观察到启动快照、后续快照以及壳退出后的 EOF。该组测试不用正式 Go 后端。打包后的正式前后端验证见[构建指南](../../BUILDING.md)；真实 Explorer 托盘点击、可见桌面上的前台切换与双机远控另验。
