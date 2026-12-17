# AGENT.md — Sharkode 自建自用项目操作与维护规范

> 本文档面向接手本仓库的 AI Agent 与维护者，统一约定架构、环境、构建、部署、安全与 GitHub 发布同步流程。  
> 当前实时进度、交付物与交接状态请查看同目录的 [`项目进展.md`](./项目进展.md)。  
> **隐私原则**：本仓库为公开仓库，严禁在文档、代码、提交记录或 Release 说明中写入任何个人邮箱、密码、服务器 IP、SSH 凭据、其它业务域名或本地密钥路径。

---

## 1. 项目概况与自用目标

本项目基于 **Sharkode Community（内部代号 PulseLink）** 二次配置，目标是构建并维护个人自用的四端闭环：

| 组件 | 运行环境 | 源码目录 | 核心作用 |
| --- | --- | --- | --- |
| **PC 被控端（Windows）** | Windows 11 x64 | `Windows/`、`Peer/` | 采集窗口/屏幕（FFmpeg `gfxcapture` + `h264_mf`）、WebView2 控制面板、WebRTC 直连与中转 |
| **iOS 移动端** | iPhone（iOS 17+，免费 Apple ID 侧载） | `Phone/`、`Shared/`、`Widgets/`、`LiveActivity/`、`Peer/`、`project.yml` | 远程看屏、触控、虚拟键盘、传文件、系统听写 |
| **Android 移动端** | Android 9+（`arm64-v8a`，自签名 APK） | `Android/`、`Peer/` | 远程看屏、触控、虚拟键盘、传文件、任务提醒、WebRTC 直连与中转 |
| **自建 Cloud 网关 + STUN** | Linux VPS（Ubuntu 24.04） | `Cloud/`、`Peer/cmd/stun/` | 账号认证、扫码配对、信令交换、网络受限时画面中转、UDP 443 NAT 穿透发现 |

---

## 2. 环境与基础设施清单

### 2.1 本机 Windows（开发与构建宿主）
- **PowerShell 规范**：执行命令/脚本优先使用 PowerShell 7（`C:\Program Files\PowerShell\7\pwsh.exe`），避免依赖 Windows PowerShell 5.1；跨壳传递复杂脚本优先写临时 `.ps1`/`.sh` 文件执行。
- **空间红线**：所有工具、Go 缓存、虚拟机数据与构建产物统一放数据盘（如 `D:\Tools`、`D:\Reims-Go`），避免占用系统盘。
- **本机工具链**：
  - Go `1.26.2`（`GOPATH` / `GOMODCACHE` / `GOCACHE` 均配置在数据盘，`GOPROXY=https://goproxy.cn,direct`）
  - FFmpeg（Windows x64，需包含 `gfxcapture`、`h264_mf`、`mpdecimate`、`gdigrab`）
  - Microsoft Edge WebView2 Runtime（系统预装，`go-webview2` 内嵌 loader，无需单独放置 `WebView2Loader.dll`）
  - 无 CGO 依赖：Windows / Cloud / Peer 均为纯 Go，不需要安装 MSVC 或 MinGW。
  - Android 原生直编工具链（全部位于数据盘，不占用 C 盘、不覆盖全局 `JAVA_HOME`）：
    - Eclipse Temurin OpenJDK 21（`D:\Tools\jdk-21`）
    - Android SDK（`D:\Tools\android-sdk`）：`cmdline-tools`、`platforms;android-35`、`build-tools;35.0.0`、`ndk;27.2.12479018`（r27c）
    - `gomobile` / `gobind`（严格锁定 `Peer/go.mod` 中 `golang.org/x/mobile` 版本，安装于 `D:\Tools\gopath\bin`）
    - 长期自用签名密钥存放于仓库外 `D:\Tools\android-keys\`（严禁提交或外泄）
  - GitHub CLI（`gh`）：用于推送代码与上传 Releases 安装包。

### 2.2 公网服务端（Cloud 网关 + STUN）
- **网关域名**：`https://sharkode.soudong.win`（A 记录直连服务器，不可开启 CDN 代理，以保证 HTTPS/WebSocket 与 UDP 443 STUN 正常）。
- **服务架构**：
  - 反向代理（Caddy）：负责 TCP `80/443` 自动 TLS 与反代至 `127.0.0.1:48700`（`flush_interval -1`）；需在全局配置关闭 HTTP/3（`protocols h1 h2`）以释放 UDP `443`。修改配置前务必备份并执行 `caddy validate`。
  - `sharkode-cloud.service`：二进制 `/opt/sharkode/sharkode-cloud`，状态目录 `/var/lib/sharkode`，监听 `127.0.0.1:48700`（网关）与 `127.0.0.1:48701`（管理后台），环境变量 `PULSE_STATE=/var/lib/sharkode`、`SHARKODE_EMAIL_LOGIN=1`。
  - `sharkode-stun.service`：二进制 `/opt/sharkode/sharkode-stun`，监听公网网卡 UDP `443`。
- **账号管理**：在服务端通过 `PULSE_STATE=/var/lib/sharkode /opt/sharkode/sharkode-cloud add-user <email>` 创建自用账号（密码 ≥ 12 字节），配合 `SHARKODE_EMAIL_LOGIN=1` 免 SMTP 直接使用邮箱+密码登录。

### 2.3 macOS 构建虚拟机（Reims-Go）
- **运行方式**：Windows 下通过 [Reims-Go](https://github.com/Nwflower/Reims-Go)（WHPX + Vulkan vGPU）运行 `macOS Tahoe 26.7.4 (x86_64)` 虚拟机（8 vCPU / 16 GB RAM / 160 GB NVMe 稀疏盘），CLI 统一使用 `--data-root <DATA_ROOT>` 并加 `| Out-Host`。
- **SSH 与代理**：
  - 配置本机 SSH 端口转发 `127.0.0.1:2222 -> guest:22`，使用独立 Ed25519 密钥免密连接。
  - 若宿主机使用本地代理，可在 macOS `Ethernet` 系统网络代理与 `~/.zshrc` / `~/.zprofile` 指向 QEMU 宿主回环地址 `10.0.2.2:<HOST_PROXY_PORT>`，确保 `xcodebuild` / SwiftPM / `curl` 走代理。
- **虚拟机内工具链**：Xcode `26.6 (17F113)` + `MetalToolchain (17F109)` + `iOS 26.5` 平台运行时、Go `1.26.2`（`darwin/amd64`）、XcodeGen `2.49.1`、`gomobile`/`gobind`（严格匹配 `Peer/go.mod` 版本）、本地离线 `ThirdParty/Sparkle.framework (2.10.1)`。

---

## 3. 自建改造清单（相对上游的定制点）

拉取上游（`upstream` → `https://github.com/challmy/Sharkode`）更新合并时，以下定制点必须保留或重新核对：

1. **网关域名替换为 `sharkode.soudong.win`**
   - `Windows/account.go`（`productionServer` 及 `endpoint()`）
   - `Shared/Protocol.swift`（`SharkodeService.activeHost`）
   - `Shared/InterfaceLanguage.swift`、`Phone/ReviewLinks.swift`、`Phone/PairView.swift`
   - `Peer/peer.go`（`builtInPrimary` 包含 `stun:sharkode.soudong.win:443`）
   - `Android/src/cn/sharkode/mobile/`：`HostClient.java`、`DirectPreview.java`（STUN）、`LiveVoice.java`、`ReleaseReminder.java`、`Feedback.java`、`AccountEntry.java`、`Main.java`、`DeviceShelf.java`、`FriendPage.java`
2. **自建免 SMTP 邮箱密码登录**
   - `Cloud/email_access.go`：`readEmailAccess` 在未写入 `settings/email-login` 且 `SHARKODE_EMAIL_LOGIN=1` 时默认放行邮箱密码登录。
3. **iOS 免费 Apple ID 侧载 & Xcode 26.6 SDK 适配**
   - `Phone/Store.entitlements`：清空 `aps-environment` 与 `com.apple.developer.applesignin`（免费个人 Apple ID 无法签这两项能力）。
   - `project.yml`：Bundle ID 统一为 `win.soudong.sharkode`、`win.soudong.sharkode.widgets`、`win.soudong.sharkode.host`。
   - `Phone/PhoneApp.swift`：对 2 处依赖 `iOS 27.1 SDK (Xcode 27+)` 的折叠屏实验性 API（`GeometryProxy.reservedRegions` 与 `View.onHingeChange`）加了 `#if false` 兼容回退，使 Xcode 26.6（iOS 26.5 SDK）可干净编译；未来升级 Xcode 27 后可移除。
4. **Android 自建包名、版本与 Windows 原生构建**
   - `Android/AndroidManifest.xml`：包名改为 `win.soudong.sharkode`（自动门控关闭官方支付与官方自更新）、应用名 `Sharkode`、版本号与多端 Release 对齐（`versionName="1.0.9"`、`versionCode="138"`）。
   - `Android/build-windows.ps1`：Windows 原生 PowerShell 7 直编脚本（1:1 复刻 `Android/build-preview.sh` 流程，`aapt2` + `gomobile` + `javac -encoding UTF-8` + `d8` + `zipalign` + `apksigner`，通过环境变量传递签名口令并脱敏日志）。
5. **Windows 锁屏与安全桌面系统服务支持（纯 Go）**
   - `Windows/secure_*.go`、`Windows/video_windows.go`、`Windows/monitor_windows.go`、`Windows/desktop_windows.go`、`Windows/host.go`、`Windows/main.go`、`Windows/panel.html`、`Windows/panel.js`、`Windows/language.go`：提供可一键 UAC 安装的 `SharkodeSecureDesktop` `LocalSystem` 服务与活跃会话提权 Helper，使整屏视图在锁屏（`Winlogon`）与普通桌面（`Default`）之间同连接无缝热切并支持手机端输入密码/PIN 解锁（普通未提权客户端仅在 `WTSSessionInfoEx` 实时确认会话锁定时授权，防止解锁态 UAC 旁路）。
6. **敏感文件保护**
   - `.gitignore`：已忽略本地密码文件（`*密码*.txt`、`自建账号信息.txt`、`*.secret`）、大安装包（`*.xip`、`*.dmg`、`*.ipa`、`*.exe`）及 `build/` 目录。

---

## 4. 标准构建、部署与 GitHub 发布流程

### 4.1 构建 Windows PC 被控端
在 Windows PowerShell 7 中执行（视频助手 SHA-256 必须与 `media\sharkode-video.exe` 严格一致，否则运行期会拒绝采集）：

```powershell
$winOut = 'D:\sharkode\build\Sharkode-Windows'
New-Item -ItemType Directory -Force -Path "$winOut\media" | Out-Null
Copy-Item 'D:\Tools\ffmpeg\bin\ffmpeg.exe' "$winOut\media\sharkode-video.exe" -Force
$sha = (Get-FileHash "$winOut\media\sharkode-video.exe" -Algorithm SHA256).Hash.ToLower()

Set-Location D:\sharkode\Windows
$env:GOOS = 'windows'; $env:GOARCH = 'amd64'; $env:CGO_ENABLED = '0'
go build -ldflags "-H=windowsgui -X main.releaseVersion=1.0.9 -X main.releaseBuild=138 -X main.captureHelperSHA=$sha" -o "$winOut\Sharkode.exe" .
```

### 4.2 构建并部署 Cloud 网关与 STUN
1. 本机交叉编译 Linux amd64 静态二进制：
   ```powershell
   $env:GOOS = 'linux'; $env:GOARCH = 'amd64'; $env:CGO_ENABLED = '0'
   Set-Location D:\sharkode\Cloud; go build -o D:\sharkode\build\linux\sharkode-cloud .
   Set-Location D:\sharkode\Peer;  go build -o D:\sharkode\build\linux\sharkode-stun ./cmd/stun
   ```
2. 上传至服务器 `/opt/sharkode/`，重启 `sharkode-cloud` / `sharkode-stun`，并验证：
   ```bash
   systemctl is-active caddy sharkode-cloud sharkode-stun
   curl -i https://sharkode.soudong.win/health   # 期望 HTTP 204
   ```

### 4.3 构建 iOS 未签名 `.ipa`（在 macOS 构建虚拟机内）
1. 同步源码至虚拟机 `~/sharkode`（排除 `.git/`、`build/` 及所有本地敏感文件）。
2. 在虚拟机内执行（注意去除从 Windows 同步的 CRLF）：
   ```bash
   cd ~/sharkode
   perl -pi -e 's/\r$//' Tools/build-peer.sh Tools/apple-project.py project.yml
   bash Tools/build-peer.sh          # 生成 ThirdParty/SharkPeer.xcframework
   python3 Tools/apple-project.py    # 生成 PulseLink.xcodeproj（复用本地 ThirdParty/Sparkle.framework）
   xcodebuild -project PulseLink.xcodeproj -scheme PulseLink \
     -configuration Release -sdk iphoneos -destination 'generic/platform=iOS' \
     CODE_SIGNING_ALLOWED=NO CODE_SIGNING_REQUIRED=NO CODE_SIGN_IDENTITY="" \
     AD_HOC_CODE_SIGNING_ALLOWED=NO \
     -derivedDataPath build/ios-derived build
   ```
3. 打包产出两份未签名 `.ipa` 并导出至本机 `D:\sharkode\build\Sharkode-iOS\`：
   - `Sharkode.ipa`（完整版，含 `PlugIns/PulseLinkWidgets.appex`）
   - `Sharkode-NoWidgets.ipa`（免费 Apple ID 友好版，移除扩展仅占 1 个 App ID，主远控功能完整）

### 4.4 构建 Android 签名 `.apk`（本机 Windows 原生）
在 Windows PowerShell 7 中执行（脚本自动注入进程级 `JAVA_HOME`、`ANDROID_HOME`、`ANDROID_NDK_HOME`，按输入哈希缓存 `peer.aar`，并从仓库外本地路径加载签名密钥）：

```powershell
& 'C:\Program Files\PowerShell\7\pwsh.exe' -NoProfile -File D:\sharkode\Android\build-windows.ps1
```

产物输出至 `D:\sharkode\build\Sharkode-Android\Sharkode-Android-arm64-v<VERSION>-<BUILD>.apk`，并自动通过 `apksigner verify` 校验。

### 4.5 同步更新到 GitHub 仓库与 Releases（每次发版必做）
- **分支与远端约定**：
  - `origin`：`https://github.com/kazima123/Sharkode`（个人维护发布仓库）
  - `upstream`：`https://github.com/challmy/Sharkode.git`（上游官方仓库，用于按需拉取新版本）
- **发布前隐私强制体检**：
  1. 确认 `git status` 不含任何密码文件、账号文件、证书私钥或 `build/` 产物。
  2. 对 `git diff` 执行关键字排查，确保无个人邮箱、密码、服务器 IP、私钥或无关服务信息。
- **发布流程**：
  1. 提交源码变更与更新后的 [`项目进展.md`](./项目进展.md) 并推送：`git push origin main`。
  2. 将 PC 成品压缩为 `Sharkode-Windows-x64-v<VERSION>-<BUILD>.zip`，连同 `Sharkode-iOS-v<VERSION>-<BUILD>.ipa`、`Sharkode-iOS-NoWidgets-v<VERSION>-<BUILD>.ipa`、`Sharkode-Android-arm64-v<VERSION>-<BUILD>.apk` 及 `SHA256SUMS.txt` 一起发布到 **GitHub Releases**（切勿将大体积二进制直接提交到 Git 历史）。

---

## 5. 安全与合规红线

1. **严禁外泄凭据与隐私**：严禁将任何密码、账号邮箱、服务器 IP、私钥、令牌、session-key 写入代码、文档、Git 提交、Release 描述或聊天输出。
2. **仅限个人非商业使用**：遵守上游 [`LICENSE.md`](./LICENSE.md)（非商业自用许可）与 Apple 软件许可说明（macOS 虚拟化仅用于个人学习与研究）。
3. **版本对齐**：更新 `project.yml` 中的 `MARKETING_VERSION` / `CURRENT_PROJECT_VERSION` 时，同步更新 Windows 构建命令中的 `releaseVersion` / `releaseBuild` 与 GitHub Release 标签，避免网关版本校验报 HTTP 412。

---

## 6. Agent 交接要求

- 每次完成代码修改、重新构建、服务端更新或 GitHub 发版后，**必须同步更新 [`项目进展.md`](./项目进展.md)** 并推送到 `origin`（注意保持脱敏）。
