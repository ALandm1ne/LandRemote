# Windows x64 构建指南

从仓库根目录运行以下 PowerShell 命令。每步检查退出码，遇到错误先停止。编译前固定源码修订、`go.mod`、`go.sum` 和工具版本，记录发布版本、架构及构建参数，便于复现。安装包的时间戳和工具链元数据可能不同。

## 1. 工具链

| 用途 | 环境 |
| --- | --- |
| Go 后端和工具 | Windows x64，Go 1.27.4（以 [go.mod](go.mod) 为准），Windows OpenSSH 客户端（含 ssh、sftp、ssh-keygen） |
| 原生媒体 | Zig 0.15+，本指南使用 0.15.2。单独构建后端也可使用 MinGW-w64 |
| 桌面与测试 | Qt 6.8.3 MinGW 64 位，配套 GCC 13.1.0，CMake 3.21+，Ninja，Python 3.10+ |
| 安装包 | Inno Setup 6.5+，Qt 套件中的 windeployqt，Zig 和 Go |

Qt 需安装 Widgets、QML、Quick、Quick Controls 2（Basic）、Layouts、Test、Network、Qt Quick Test 和 Windows / offscreen 平台插件。硬件视频验证还需要可用的 D3D11 驱动及对应的 Media Foundation 编解码器。

下例假设 SDK 解压在仓库的 `.local` 下。已安装到其他位置时改用实际目录。Go 和 Zig 若已在 PATH 上，可跳过对应的变量赋值。

```powershell
$env:GO = "$PWD\.local\go\bin\go.exe"
$env:ZIG = "$PWD\.local\zig-x86_64-windows-0.15.2\zig.exe"
$env:QT_ROOT = "$PWD\.local\Qt\6.8.3\mingw_64"
$env:MINGW_BIN = "$PWD\.local\Qt\Tools\mingw1310_64\bin"
$env:Path = "$env:QT_ROOT\bin;$env:MINGW_BIN;$PWD\.local\go\bin;$env:Path"
$env:GOARCH = 'amd64'
$env:GOOS = 'windows'
New-Item -ItemType Directory -Force bin, build | Out-Null
go version
cmake --version
ninja --version
g++ --version
```

`tools/media-go.ps1` 依次查找 `ZIG` 指向的文件、`.local\zig-*\zig.exe`、PATH 上的 `zig.exe`。各构建脚本依次使用 `GO` 指向的文件、`.local\go\bin\go.exe`、PATH 上的 `go.exe`。仅当 `.local\gopath` 已存在时脚本才切换 GOPATH。直接执行 `go` 时请确保 PATH 指向同一版本。

## 2. 无 cgo 的检查与工具构建

```powershell
$env:CGO_ENABLED = '0'
go mod download
go mod verify
go vet ./...
go test -count=1 ./...
go build -trimpath -o bin/landremote-signal.exe ./cmd/landremote-signal
go build -trimpath -o bin/landremote-update.exe ./cmd/landremote-update
go build -trimpath -o bin/release-sign.exe ./tools/release-sign
go test -count=1 ./tools/release-sign/...
python -m unittest discover -s tools -p "test_installer_contract.py"
```

这些检查覆盖信令、协议和安全策略。SSH 测试使用临时配置、合成密钥和回环服务器，无需真实 SSH 凭据。Windows 防火墙或安全软件若拦截本地回环连接，相关测试可能失败。面向 Linux 的自建信令服务见 [README](README.md#自建-wss-信令服务)。

## 3. 启用原生媒体的 Go 后端

```powershell
.\tools\media-go.ps1 build -trimpath -o bin/landremote.exe ./cmd/landremote
.\tools\media-go.ps1 test -count=1 ./cmd/landremote ./internal/winmedia
```

脚本在调用期间启用 cgo 并设置 Zig 的 C/C++ 编译器及缓存。若需使用 MinGW 单独构建后端，在独立的 PowerShell 中准备好相同 PATH 后运行以下命令。

```powershell
$env:CGO_ENABLED = '1'
$env:CC = 'gcc'
$env:CXX = 'g++'
go build -trimpath -o bin/landremote.exe ./cmd/landremote
```

## 4. Qt 桌面与 CTest

```powershell
$version = '0.2.1'
cmake -S desktop/qt -B build/qt-tests -G Ninja "-DCMAKE_PREFIX_PATH=$env:QT_ROOT" -DCMAKE_CXX_COMPILER=g++ -DCMAKE_BUILD_TYPE=Release -DBUILD_TESTING=ON "-DLANDREMOTE_VERSION=$version"
cmake --build build/qt-tests
ctest --test-dir build/qt-tests --output-on-failure --no-tests=error
```

CTest 使用隔离的模拟后端。不要发布 `build/qt-tests/tests` 中的程序。若要验证完整桌面包，请用两个全新、互不嵌套的目录。

```powershell
.\tools\package-qt-windows.ps1 -Version $version -BuildDirectory build/qt-release -PackageDirectory build/stage
python tools/test_qt_package.py build/stage --offline-version $version
```

打包脚本会重新编译 Qt、Zig/cgo 后端和无 cgo 更新助手。`landremote-qt.exe` 是启动入口，需保留相邻的两个 Go 程序、DLL、QML、插件、字体和许可文件。离线检查不启动 GUI 或服务。省略 `--offline-version` 的完整冒烟测试另需 pywin32 和 psutil，会检查 V4 更新设置在桥接进程重启后仍然生效，以及令牌受 DPAPI 保护。

## 5. Inno Setup 安装包

带本机声音策略的安装包需要高于 0.2.1 的一致发布版本。打包前核对主程序、Qt 和更新助手的来源与版本。托管发行还需同批构建并验证服务管理程序。保留受保护安装目录中的完整恢复安装包，升级和回滚均需验证声音策略兼容性。旧版更新助手无法恢复托管服务时会拒绝升级。

用 `.\tools\media-go.ps1 build -tags landremote_no_process_loopback ./cmd/landremote` 检查兼容构建。该构建可识别跨设备策略并保持静音。发行前运行 `py -3 tools/test_installer_contract.py`，并在隔离的 Windows 主机上验证安装、紧急关闭和回滚。

```powershell
.\tools\build-installer.ps1 -Version $version -OutputDir "build/release-$version" -Archive
```

`-QtRoot` 和 `-MingwBin` 优先于 `QT_ROOT` 和 `MINGW_BIN`。若 ISCC.exe 不在 Inno Setup 6 默认安装目录或 PATH 上，传入 `-InnoCompiler` 的完整路径。输出目录必须尚不存在。脚本只编译，生成 `LandRemote-Setup-<版本>-x64.exe` 和 `SHA256SUMS.txt`。可选 `-Archive` 在目录旁生成独立 ZIP，供本地检查。上述构建未配置自动更新信任根。

## 6. 可选的离线 Ed25519 发布签名

1. 将上文编译的 `release-sign.exe` 送到离线签名机，在受限目录生成密钥。私钥只保留在签名机，公钥文件可复制到构建机。
2. 在构建机将公钥嵌入后端。将仓库名换成实际的公开发布仓库，并把 `LANDREMOTE_RELEASE_MIRROR` 设为正式镜像的 HTTPS 网址（路径以 `.json` 结尾）。
3. 把安装包和原始清单送到离线机，核对版本与安装包摘要后签名并验签。签名覆盖版本与清单，签名后保持清单字节不变。

```powershell
# 离线机，仅在首次建立信任根时执行
.\release-sign.exe keygen -out release-key.pem -pub-out release.pub

# 构建机，使用新的输出目录
$pub = (Get-Content -Raw .\release.pub).Trim()
.\tools\build-installer.ps1 -Version $version -OfficialRelease -DefaultUpdateRepo 'ALandm1ne/LandRemote' -DefaultUpdateMirror $env:LANDREMOTE_RELEASE_MIRROR -DefaultUpdatePublicKey $pub -OutputDir "build/signed-$version"

# 离线机，在含待签名文件的受限目录运行
$version = '0.2.1'
$pub = (Get-Content -Raw .\release.pub).Trim()
Get-FileHash ".\LandRemote-Setup-$version-x64.exe" -Algorithm SHA256
Get-Content .\SHA256SUMS.txt
# 核对摘要和来源后继续
.\release-sign.exe sign -key release-key.pem -version $version -sums SHA256SUMS.txt -out SHA256SUMS.txt.sig
.\release-sign.exe verify -pub $pub -version $version -sums SHA256SUMS.txt -sig SHA256SUMS.txt.sig
```

`package-qt-windows.ps1` 和 `build-installer.ps1` 的 `-OfficialRelease` 要求稳定版 SemVer、有效的仓库名、镜像地址和显式指定的 Ed25519 公钥。该模式自动启用 `-DefaultUpdateRepoPublic`，并检查更新助手的 `--protocol-version` 是否返回 `2`。其他构建可单独启用 `-DefaultUpdateRepoPublic` 来声明默认仓库公开。

为让 v0.2.0 客户端能验证并升级到 v0.2.1，清单签名沿用默认 V1 格式。请勿添加 `-format v2` 或仅适用于 V2 的 `-security-critical`。在可信离线构建机也可向安装包脚本传入 `-ReleaseSigningKey`，脚本会核对公钥并执行签名和自验。

不要把私钥放入仓库、安装包或常规 CI。发布时同时提供安装包、清单、签名、对应版本的完整源码和构建材料，以及所分发 Qt 二进制对应的源码。核对 [第三方声明](THIRD_PARTY_NOTICES.md) 和实际分发的运行库。发布清单签名与 Windows Authenticode 是两项独立机制。

### 6.1 B2 托管版发行

以上示例默认构建传统版。两个打包脚本均支持 `-B2Channel`。B2 使用独立的发布仓库和 HTTPS 镜像。桌面包另含 `landremote-service.exe`，正式构建会检查服务程序的角色限制和更新助手的两项协议版本。可用 `python tools/test_qt_package.py <目录> --offline-version 0.2.6 --b2-channel` 离线检查桌面包。

在受信任的离线构建机上，使用独立的新目录生成 B2 安装包。下例中的环境变量分别指向 B2 仓库名、镜像地址和签名私钥文件。可选的 `-B2ReleasePublicKeys` 接受逗号分隔的公钥，默认沿用 `-DefaultUpdatePublicKey`。两组公钥均须包含本次签名密钥对应的公钥。

```powershell
$pub = (Get-Content -Raw .\release.pub).Trim()
.\tools\build-installer.ps1 -B2Channel -OfficialRelease -Version 0.2.6 `
    -DefaultUpdateRepo $env:LANDREMOTE_B2_REPO -DefaultUpdateMirror $env:LANDREMOTE_B2_MIRROR `
    -DefaultUpdatePublicKey $pub -ReleaseSigningKey $env:LANDREMOTE_SIGNING_KEY `
    -OutputDir build/release-b2-0.2.6
```

脚本对安装包和描述文件生成校验清单，签名后分别由签名工具和更新助手验签。一起发布 `LandRemote-B2-Setup-0.2.6-x64.exe`、`LandRemote-B2-Release-0.2.6-x64.json`、`SHA256SUMS.txt` 和 `SHA256SUMS.txt.sig`。可用 `python -B -m unittest discover -s tools -p test_b2_release_gate.py -v` 对临时样本执行离线签名与篡改检测。

## 7. 可选的旧版 SSH 引导

仅 `selftest`、`stream` 和 `view` 这组旧命令需要下列配置。工作台和设备配对无需 SSH。

| 变量 | 要求 |
| --- | --- |
| `LANDREMOTE_SSH_ALIAS` | 必填，指向本机 OpenSSH 配置中的主机别名。以字母、数字或下划线开头，其余字符还可含点和短横线 |
| `LANDREMOTE_SSH_KEY_ALIAS` | 默认 `landremote-controller-windows`，按上述规则填写已核实的 known_hosts 主机密钥别名 |
| `LANDREMOTE_SSH_FINGERPRINT` | 必填，通过独立可信渠道核验的 Ed25519 主机密钥指纹，格式为 `SHA256:<Base64>`，摘要长度 32 字节 |
| `LANDREMOTE_SSH_WORKSPACE_REL` | 默认为 `Documents\LandRemote-workspace`。用反斜杠分隔，分段限 ASCII 字母、数字、下划线、点和短横线，禁止路径回退、末尾点和保留设备名 |

远端用户须事先在 `$env:USERPROFILE` 下创建工作目录。旧版部署守卫要求常规 `C:\Users\<用户名>` 路径并拒绝重解析点。别名、指纹、已知主机条目或目录核验失败时会停止部署。
