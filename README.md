# LandRemote

LandRemote 是一款开源的 Windows 桌面远程控制软件，将低延迟、高画质的零拷贝串流与日常常用的剪贴板、文件管理整合在同一个工作台中。支持无服务器直连、自建零信任 WSS 信令与虚拟组网，由你自行掌控可参与连接的设备、网卡和网段。

[下载 Windows x64 安装包](https://github.com/ALandm1ne/LandRemote/releases) · [从源码构建](BUILDING.md) · [安全说明](SECURITY.md) · [GPL-3.0-only](LICENSE)

![深色工作台中四台合成设备的连接状态](docs/assets/workbench-dark-4dev.png)

## 快速开始

1. 在两台**受信任的单用户个人 Windows x64 电脑**上从 [Releases](https://github.com/ALandm1ne/LandRemote/releases) 下载同一版本的 `LandRemote-Setup-<版本>-x64.exe`，核对发布校验值并安装（当前版本暂不适用于存在不可信本地账户的多用户共享主机，详见 [安全说明](SECURITY.md)）。可选系统服务默认不勾选，确需锁屏、UAC 或 `Ctrl+Alt+Del` 远控时，可在安装时勾选或随后在「设置 → 常规与权限」中按需安装与启停。
2. 点击工作台左侧 `+` 打开「配对新设备」，在被控端选择「生成配对码（允许被控）」，选择「信令服务器」或「直连地址（免服务器）」。直连模式需通过可信渠道把可达地址和一次性配对码交给主控端；使用自建信令服务器时，先在「设置 → 网络与信令」完成配置并通过连通性自检（空闲时保存会自动热重连）。若已启动系统服务，请先用直连配对，或在设置中临时停止服务后再通过信令服务器配对。
3. 在主控端选择「输入配对码（连接主机）」，选用相同配对方式并输入配对码（直连模式同时填写地址）。**逐位核对两端的 6 位 SAS 安全核对码**；如不一致，立即撤销配对并停止连接。
4. 若使用直连，为已配对设备配置可持续访问的主端点和被控端监听端口（临时配对地址仅用于配对）。工作台显示设备就绪后，选择「进入桌面」或只读观看。被控端可随时收回键鼠控制或断开共享；不再需要某台设备时，可在设备详情页底部或左侧右键菜单中「解除配对」，或在「设置 → 常规与权限」中清空全部配对设备、重置本机设备身份。

## 画面与声音

- 通过 DXGI 或 Windows Graphics Capture（WGC）采集桌面，使用 Media Foundation 硬件编码 H.264 / HEVC。兼容设备上，Qt 与 D3D11 共享 GPU 纹理，避免解码画面在 CPU 与 GPU 间往返复制。
- 实验性 HEVC 4:4:4 可改善彩色小字边缘，设备能力不足时可回退到 4:2:0。音频使用 48 kHz Opus。
- 本机作为被控端时，声音共享默认关闭。主控端的音量和静音只影响接收播放。请在被控电脑上确认是否共享默认播放设备，可随时从声音设置或托盘请求紧急关闭。看到“关闭中”或“保存未确认”时，请核实关闭结果。
- 跨设备声音采集暂未开放，也不会自动切换到默认播放设备。非托管命令行须将 `--share-default-audio` 放在 `host` 或 `paired-stream` 后作为首个选项，并在本机确认，仅当次有效。`--no-audio` 始终优先。
- 超级屏（Super Screen）可使用独立虚拟显示器。退出时先移除会话虚拟屏，再按保存的物理显示拓扑恢复并回读核验。需要用户另行安装 SudoVDA，安装包不含该驱动。

![远程桌面查看器及控制工具栏](docs/assets/viewer-dark-control.png)

## 文件与剪贴板

用 `Ctrl+C` / `Ctrl+V` 跨设备复制文件。文件剪贴板按需读取内容，复制时无需预先上传整个文件。双栏文件管理器支持浏览多盘符、双向传输和断点续传。

![双栏文件管理器中的主控端和被控端目录](docs/assets/filemanager-dark.png)

## 连接与更新

- 设备通过 Ed25519 身份密钥配对并验证会话。可选无服务器直连、自建零信任 WSS 信令或虚拟组网，按网卡和 CIDR 配置允许列表。网络可达时，配对会话可在 IP 变化后自动重连，无需重新配对。
- 信令服务只负责建连协调，不中继媒体。网络受限时可另行配置 STUN / TURN。普通 TCP 直连信令仅适合已有加密保护的网络。
- 应用内支持自动检查与静默下载更新，具备多源测速与自动回退、Ed25519 发布签名与 SHA-256 校验，并在顶栏提供一键安装入口（不会自动中断活跃远控会话）。自建版本请按[构建指南](BUILDING.md)配置自己的公钥。
- 卸载程序提供进程校验与可选数据清理，可按需保留或彻底移除配置与配对数据。

![设置窗口中的常规选项](docs/assets/settings-dark-general.png)

## 自建 WSS 信令服务

从 [cmd/landremote-signal](cmd/landremote-signal) 构建服务端。以下命令在 Linux 主机的仓库根目录运行，生成证书后只打印指纹并退出。请将示例域名替换为自己的域名。

```sh
umask 077
CGO_ENABLED=0 go build -trimpath -o landremote-signal ./cmd/landremote-signal
./landremote-signal --gen-cert --san signal.example.com --print-pin
```

按 [systemd 单元模板](deploy/landremote-signal.service) 创建专用 `landremote` 用户和组，将程序放入 `/usr/local/bin/`，把 `server.crt`、`server.key` 放入 `/var/lib/landremote-signal/`。将独立生成的高熵访问令牌写入 `/etc/landremote-signal/token`，限制私钥和令牌的读取权限，确保服务用户可读。

将模板复制到 `/etc/systemd/system/`，执行 `sudo systemctl daemon-reload` 和 `sudo systemctl enable --now landremote-signal`。按需放通 TCP 8443。在两端选择「信令服务器」，填入 `wss://signal.example.com:8443/v1/ws`，选择「指纹固定」，经可信渠道核对证书指纹并填写访问令牌。保存并通过连通性自检后再配对。

## 项目文档

项目采用 [GNU GPL-3.0（仅限第 3 版）](LICENSE) 开源，欢迎反馈可复现的问题或提交 PR。

[构建与打包](BUILDING.md) · [安全与漏洞报告](SECURITY.md) · [路线图](ROADMAP.md) · [桌面设计](DESIGN.md) · [第三方许可](THIRD_PARTY_NOTICES.md) · [GPL-3.0-only](LICENSE) · [版权与权利保留](NOTICE)

## Anthropic / Claude 定向训练拒绝声明

版权人仅针对 Anthropic, PBC 及其 Claude 系列模型、训练流程和爬虫保留文本与数据挖掘权利，反对将本仓库的代码、文档和资源用于其训练、微调或数据集构建。本声明**不限制其他任何 AI 或大模型厂商、模型或研究机构进行训练**，不修改 GPL 原文或增加许可限制。完整中英文声明见 [NOTICE](NOTICE)。
