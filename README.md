# LandRemote

> **开源公测版（Public Beta）· AI 辅助开发的个人开源项目**
>
> 项目采用 [GNU GPL-3.0（仅限第 3 版）](LICENSE)，不提供商业 SLA 或长期维护承诺。欢迎按需 Fork、反馈可复现的问题或提交 PR。

LandRemote 是一款面向 Windows 的桌面远程控制软件。它把低延迟、高画质的零拷贝串流与日常办公常用的剪贴板和文件管理放在同一个工作台里。你可以选择直连或自建信令服务，决定哪些设备、网卡和网段可以参与连接。

[下载 Windows x64 公测版](https://github.com/ALandm1ne/LandRemote/releases) · [从源码构建](BUILDING.md) · [安全说明](SECURITY.md)

![深色工作台中四台合成设备的连接状态](docs/assets/workbench-dark-4dev.png)

## 快速开始

1. 在两台**受信任的单用户个人 Windows x64 电脑**上从 [Releases](https://github.com/ALandm1ne/LandRemote/releases) 下载同一版本的 `LandRemote-Setup-<版本>-x64.exe`，核对发布校验值并安装（当前公测版暂不适用于存在不可信本地账户的多用户共享主机，详见 [安全说明](SECURITY.md)）。可选系统服务默认不勾选，仅在确需锁屏/UAC/`Ctrl+Alt+Del` 远控时启用。
2. 在被控端打开「配对新设备」，选择「生成配对码（允许被控）」。同一可信网络内可选「直连地址（免服务器）」，通过可信渠道把可达地址和一次性配对码交给主控端。若使用信令服务器，先按下文在两端配置同一服务。
3. 在主控端选择「输入配对码（连接主机）」，选同一种配对方式，输入配对码和直连时需要的地址。**逐位核对两端的 6 位 SAS 安全核对码**。如不一致，立即撤销配对并停止连接。
4. 为已配对设备选择连接配置。直连时设置可持续访问的主端点和被控端监听端口，临时配对地址只用于配对。工作台显示设备就绪后，选择「进入桌面」或只读观看。被控端可随时收回键鼠控制或断开共享。

## 画面与声音

- 通过 DXGI 或 Windows Graphics Capture（WGC）采集桌面，使用 Media Foundation 硬件编码 H.264 / HEVC。兼容设备上，Qt 与 D3D11 共享 GPU 纹理，避免解码画面在 CPU 与 GPU 间往返复制。
- 实验性 HEVC 4:4:4 可改善彩色小字边缘，设备能力不足时可回退到 4:2:0。音频使用 48 kHz Opus。
- 超级屏（Super Screen）可使用独立虚拟显示器。退出时先移除会话虚拟屏，再按保存的物理显示拓扑恢复并回读核验。需要用户另行安装 SudoVDA，安装包不含该驱动。

![远程桌面查看器及控制工具栏](docs/assets/viewer-dark-control.png)

## 文件与剪贴板

用 `Ctrl+C` / `Ctrl+V` 跨设备复制文件。文件剪贴板按需读取内容，复制时无需预先上传整个文件。双栏文件管理器支持浏览多盘符、双向传输和断点续传。

![双栏文件管理器中的本地和远程目录](docs/assets/filemanager-dark.png)

## 连接与更新

- 设备通过 Ed25519 身份密钥配对并验证会话。可选无服务器直连、自建零信任 WSS 信令或虚拟组网，按网卡和 CIDR 配置允许列表。网络可达时，配对会话可在 IP 变化后自动重连，无需重新配对。
- 信令服务只负责建连协调，不中继媒体。网络受限时可另行配置 STUN / TURN。普通 TCP 直连信令仅适合已有加密保护的网络。
- 应用内自动更新支持 Ed25519 发布签名。内置发布公钥并使用受信更新源时，客户端验证签名和安装包摘要。自建版本请按[构建指南](BUILDING.md)配置自己的公钥。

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

[构建与打包](BUILDING.md) · [安全与漏洞报告](SECURITY.md) · [路线图](ROADMAP.md) · [桌面设计](DESIGN.md) · [第三方许可](THIRD_PARTY_NOTICES.md) · [GPL-3.0-only](LICENSE) · [版权与权利保留](NOTICE)

## Anthropic / Claude 定向训练拒绝声明

版权人仅针对 Anthropic, PBC 及其 Claude 系列模型、训练流程和爬虫保留文本与数据挖掘权利，反对将本仓库的代码、文档和资源用于其训练、微调或数据集构建。本声明**不限制其他任何 AI 或大模型厂商、模型或研究机构进行训练**，不修改 GPL 原文或增加许可限制。完整中英文声明见 [NOTICE](NOTICE)。
