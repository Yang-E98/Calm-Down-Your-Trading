# Calm Down Your Trading — Android App

Kotlin + Jetpack Compose 原生 Android 客户端（`minSdk 34` / `targetSdk 35`，Android 14+ 直接可用）。

## 功能概览

- **信号（Signals）**：自选股全池定量信号列表、实时/收盘报价、独立安全门提示与盘后冲击保护标签
- **依据（Rationale）**：单只标的五段式结构化研判依据（定量技术面、基本面/现金流、RTH 资金流、风险与失效条件、综合概率），支持一键安全预填到价提醒
- **持仓（Positions）**：实时持仓与 SQLite 离线快照回退展示（现价、成本、盈亏，严格十进制字符串契约）
- **计划（Plans）**：目标价/止损价确定性提醒规则管理；**理由必填**——到价触发时会原样推送给你
- **枢纽（Hub）**：后端地址与 Token 配置、后端 / OpenD / 行情 / 交易连接状态监测、AI 报告与概率计分板查看、语言切换
- **体验**：中英双语切换（跟随系统 / English / 中文，持久化生效）、下拉刷新、深色模式（Material You 动态取色）

## 从源码构建

需要 JDK 17 与 Android SDK（`platforms;android-35`、`build-tools;35.0.0`）。

```bash
cd android
# 首次构建：创建 local.properties 指向本机 SDK
echo "sdk.dir=$HOME/Library/Android/sdk" > local.properties   # 按实际路径修改
./gradlew assembleDebug
# 产物：app/build/outputs/apk/debug/app-debug.apk
```

运行单元测试（含后端金样跨端契约测试）：

```bash
cd android
./gradlew :app:testDebugUnitTest
```

macOS 无 Android Studio 时，可用 Homebrew 安装命令行工具链：

```bash
brew install openjdk@17 && brew install --cask android-commandlinetools
export ANDROID_HOME=$(brew --prefix)/share/android-commandlinetools
yes | sdkmanager --licenses
sdkmanager "platforms;android-35" "build-tools;35.0.0" "platform-tools"
```

## 安装到手机

- **直接下载预编译包**：前往项目 [GitHub Releases](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest) 下载最新 APK，传到手机后点击安装（需允许「安装未知应用」）。
- **通过 ADB 安装**（需开启开发者选项 → USB 调试）：

```bash
adb install app/build/outputs/apk/debug/app-debug.apk
```

## 首次配置

1. 手机与后端主机加入同一个 [Tailscale](https://tailscale.com/) 私有网络（推荐，全程 WireGuard 加密，无需公网域名）；
2. 在后端 `config.yaml` 中配置强随机 `http.auth_token`（`openssl rand -hex 24`）；
3. 打开 App → 枢纽/设置页 → 填入后端地址 `http://<后端 Tailscale IP>:8080` 与同一份 API Token；
4. 保存后即可看到后端、OpenD、行情与交易服务的实时连通状态。
