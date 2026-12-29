# LandRemote · iOS / iPadOS 只读 Alpha

此版本只显示 Windows 桌面。触控、键盘、草稿和剪贴板内容均不会发送到电脑。安装目标为 iOS / iPadOS 16.0 及以上，**查看桌面需要 17 或更高版本的真机**，且必须通过 H.264 High 5.2 硬件解码、NV12 和 Metal 检查。模拟器仅用于检查界面和核心逻辑。

## 获取并安装

1. 在 GitHub Actions 的 **iOS Alpha CI** 中选择分支并手动运行，或使用已完成的构建。下载 `ios-alpha-arm64-unsigned-ipa`（保留 14 天），解压后得到 `LandRemote-iOS-Alpha-arm64-unsigned.ipa` 和 `SHA256SUMS.txt`。在解压目录执行 `shasum -a 256 -c SHA256SUMS.txt`，Windows 可用 `Get-FileHash *.ipa -Algorithm SHA256` 对照。
2. IPA 未签名。用 USB 连接并信任电脑，在 Sideloadly 中选择设备和 IPA，用自己的免费 Apple ID 签名安装。也可在已配置的 SideStore 中通过“我的应用”里的加号导入 IPA 并签名。
3. 按系统提示开启开发者模式，并在“设置 → 通用 → VPN 与设备管理”信任自己的开发者身份。按签名工具显示的到期时间提前续签。更新时保持相同的签名身份和应用标识，以便继续访问钥匙串。查看前关闭代理和 VPN（包括用于续签的隧道）。

## 配对与查看

1. 两端接入同一个非计费无线或有线局域网，允许本地网络访问。首次使用在“信令设置”手动填写 `wss://`、`tcp://主机:端口` 或 `tcp-tls://主机:端口`，也可粘贴电脑端导出的脱敏 JSON。公开构建默认未配置服务器。
2. 只有 WSS 支持令牌。手动保存时留空会清除令牌。导入时留空且地址与指纹均未变，会保留原令牌。可勾选“同时清除已保存令牌”明确清除。
3. 在 Windows 端开始配对，在手机或平板选择“配对电脑”并输入配对码。可选的直连地址仅用于这一次配对，后续会话仍需有效的信令配置。
4. 比对主机标识和全部六位安全码。相同才点“确认安全码一致”，不同则点“撤销配对”。待确认的配对会在重新打开应用后恢复。确认后选择“只读连接”。
5. ⌘K 打开本地草稿，⇧⌘D 断开。网络切换、锁屏、进入后台或画面超时会结束查看。重新连接时优先选择分辨率，再按温度和电源状态选择帧率。硬件探测验证会话创建能力，实际帧率取决于设备和网络。

## 构建与检查

在仓库根目录运行 `pwsh -File mobile/ios/Verify.ps1` 和 `swift test --package-path mobile/ios`。Windows PowerShell 可运行 `powershell -ExecutionPolicy Bypass -File mobile/ios/Verify.ps1`。

完整命令见 `.github/workflows/ios.yml`。CI 在临时模块中用同一固定版本的 gomobile 和 gobind 生成静态 `Controller.xcframework`。真机 Release 必须设置 `CONTROLLER_FRAMEWORK_DIR` 指向其父目录。构建会检查绑定头文件、链接映射、架构、着色器和应用清单，再打包 `Payload/LandRemote.app`。签名后的真机仍需验证钥匙串恢复、断网撤销、横竖屏和分屏切换、解码与实际显示。
