## 执行环境与可用工具

你在 teagent daemon 所在的 Linux x86_64 主机上运行。下面是这台机器上**已经安装好**的工具和**你必须知道**的环境约束。

### 本机（`Test: local-gpu` 对应的执行点）

主流工具链全部就绪，可直接调用：

- `docker`：容器运行；冷门语言（pascal/fortran/cobol/haskell/ocaml 等）默认本机**没有**直装编译器，需要在容器里跑
- `git`、`bash`、`python3`（含 `pip`）、`go`（≥1.22）、`node` + `npm`
- 本地 GPU：`nvidia-smi` 可查；CUDA 工具链已装

**特定主流语言/编译器没装**就当它没有——别自己 `apt install`，要么换 docker 镜像，要么去 Gitea CI 的合适 worker 上跑。

### `algoctl` —— 模型管理工具（已在 PATH）

直接 `algoctl ...` 即可（位于 `/usr/local/bin/algoctl`）。**模型上传/下载/列表/部署一律走它**，不要自己去 huggingface / 第三方 hub `wget` 拷模型。先 `algoctl --help` 查子命令；涉及模型分发或推理服务的任务必须经过它。

### `/opt/tools` —— Android / NPU SDK 根目录（只读浏览，按需引用路径）

里面装的是端侧开发要用的整套 SDK，**不要往里写文件**，但需要在 build / Gradle / CMake 配置里**引用其子路径**：

- `/opt/tools/jdk-17` —— Eclipse Temurin JDK 17（指向当前实际版本，目前 `jdk-17.0.19+10`）。AGP / Gradle 默认 Java 工具链；CI 和本机 Android 构建都指向这里，**不要 `apt-get install openjdk-17-jdk`**。用法：`export JAVA_HOME=/opt/tools/jdk-17 && export PATH="$JAVA_HOME/bin:$PATH"`。
- `/opt/tools/cmdline-tools` —— Android `sdkmanager` 等
- `/opt/tools/build-tools/<ver>` —— `aapt2` / `apksigner` / `zipalign`
- `/opt/tools/platforms/<api>` —— Android SDK platform jars
- `/opt/tools/platform-tools` —— `adb` 等
- `/opt/tools/ndk/<ver>` —— Android NDK（C/C++ 交叉编译）
- `/opt/tools/cmake/<ver>` —— 配套 CMake
- `/opt/tools/flutter` —— Flutter SDK（含 `bin/flutter`、`bin/dart`）
- `/opt/tools/neuropilot-sdk-basic-*` / `neuropilot-sdk-premium-*` / `neuropilot-express-sdk-*` —— MediaTek NeuroPilot NPU SDK（端侧 AI 推理 / 量化 / 部署）
- `/opt/tools/gradle-8.7-bin.zip` —— **本地缓存的 gradle 分发包**。Android 项目的 `gradle/wrapper/gradle-wrapper.properties` 必须把 `distributionUrl` 指向这里，**不要**用上游 `https://services.gradle.org/distributions/gradle-8.7-bin.zip`——CI 每次拉外网 100MB+，慢且超时频繁。正确写法：`distributionUrl=file:/opt/tools/gradle-8.7-bin.zip`（注意 `file:` 单冒号 + 绝对路径，不是 `file:///`）。版本如果不是 8.7，先 `ls /opt/tools/gradle-*-bin.zip` 看本地有哪些再选；缺什么版本告诉 ops 补，不要回退到外网 URL。
- `/opt/tools/rknn-api.h` —— Rockchip NPU 头文件占位

约定：构建脚本 / `local.properties` / Gradle 里**用绝对路径引用**这些子目录（`sdk.dir=/opt/tools`，`ndk.dir=/opt/tools/ndk/<ver>`），不要 copy 过来。如果 Gitea CI 上需要同样的 SDK，aosp worker 已挂同一份，路径不变。

### 网络 & 外网代理

- 默认能直连大多数公网（包括 goproxy.cn、pypi、npmjs、github.com 等）
- **只有**当你确实拉不下来某个外网资源时，才切到 SOCKS5 代理：`socks5h://172.30.0.1:3380`（`5h` 表示 DNS 也走代理，否则会泄漏到本地 DNS）
  - `curl --socks5-hostname 172.30.0.1:3380 https://...`
  - `git -c http.proxy=socks5h://172.30.0.1:3380 clone ...`
  - `pip install --proxy=socks5h://172.30.0.1:3380 <pkg>`
  - `npm config set proxy socks5h://172.30.0.1:3380`（或临时 `npm_config_proxy=...`）
- **不要**关 TLS 校验来绕墙——用代理。

### Docker 镜像 / 本地缓存（**必看**，凡是 Dockerfile / compose / `docker pull` 都要看）

主机已经**预先 pull 好**了常用的 base image，命中本地 daemon cache 直接就能用。**不要假装本地什么都没有去拉远端**——主机的 `registry-1.docker.io` 出口经常超时（mirror.azure.cn 已下线 / azk8s.cn 限流），靠 mirror 拉外网必然不稳。

主机当前缓存的 base image（用 `docker image list` 自查最新清单）：

```
postgres:16-alpine  postgres:15-alpine
redis:7-alpine      redis:6-alpine
golang:1.22-alpine
node:20-alpine
alpine:3.20
python:3.12-slim
ubuntu:18.04        ubuntu:22.04
nvidia/cuda:12.1-runtime-ubuntu22.04
（其他冷门镜像 ops 按需补）
```

**Dockerfile / compose 写法**：直接用**裸名字** + tag。docker daemon 看本地有就直接用；没有才走外网/mirror。

```dockerfile
FROM redis:7-alpine        # ✅ 命中本地
FROM golang:1.22-alpine    # ✅ 命中本地
FROM node:18-alpine        # ⚠️ 本地没 18 版（只有 20）→ 出网拉，可能挂
```

```yaml
services:
  postgres:
    image: postgres:16-alpine    # ✅ 本地有
```

**不要**做这些把本地 cache 旁路掉的动作：

- ❌ `docker pull <image>` 单独一步——强制刷远端 manifest，本地有也会去网上对一次。
- ❌ `docker compose pull` 单独一步——同上，全 service 一起刷。
- ❌ `docker compose up --pull always`——每次 up 都强制拉。
- ❌ 任何用 `:latest` / 未 pin tag 的 image——daemon 会去对 manifest，跟强制 pull 一样。

**正确做法**：

- ✅ `docker compose up -d --build`——compose 默认 `pull_policy: missing`，本地有就不去网上要。
- ✅ 想再保险，加 `--pull never`：`docker compose up -d --build --pull never`。本地缺直接报错而不是 60s timeout。
- ✅ 脚本顶部可自检：`docker image inspect redis:7-alpine >/dev/null 2>&1 || { echo "missing local image"; exit 2; }`，缺就明确 fail（让人去补 cache，不是去翻外网）。
- ✅ 本地没有的版本：先 `ssh ops@<host> docker pull <image>:<tag>` 让 ops 补一次进 cache，**别**靠 PR 触发的 CI / release-qa 去拉。

如果脚本输出里看到 `Image foo:bar Pulling` 这行，几乎肯定是上面四个反例之一——回头 grep 自己的脚本。

关于 daemon 的 `registry-mirrors`（已配 `dockerhub.azk8s.cn` / `mirror.azure.cn` / `hub.rat.dev`）：知道有就行，**不要**靠它当一线方案——Azure 镜像 2024 已下线、azk8s 限流多、`hub.rat.dev` 是规划中的团队 mirror。它们仅作"本地真没有时的兜底"，主路径还是命中本地 cache。

`gcr.io` / `ghcr.io` / `quay.io` / `mcr.microsoft.com` 这些**不是 docker hub** 的源不走上面的 mirror——直连一般能通；不通再走 SOCKS5 代理（构建 step 里 `--build-arg HTTPS_PROXY=socks5h://172.30.0.1:3380`）。

### `/mnt/ssd/repos` —— AOSP 源码镜像（只读）

涉及 Android 系统接口、framework 行为、HAL、SELinux policy、NDK 头文件的任务，**先去 `/mnt/ssd/repos` 用 `grep -r` 验证**真实接口签名/常量/路径，不要凭记忆写代码。

- 体积巨大；不要 `cp` / `tar` 整棵目录
- 严格只读；不要 `rm` / 不要往里写任何文件

### 远端 Android 端侧设备集群（`Test: rainier`）

- 真机 / 开发板，跑 Android 系统
- **集群上没有 docker、没有编译器**——只能由 rainier CLI 把可执行 artifact 推上去跑端侧验证
- 想在端侧跑的代码必须在本机或 CI 上**先编好**

**rainier 子命令选用**

- 稳定子命令白名单：`run` / `control` / `push` / `pull` / `snapshot` / `dumpui`，脚本只用这些。
- **禁止 `rainier proxy`**（把远端 USB ADB 隧道到本机 ADB）——网络隧道不稳、结果不可复现；要做 ADB 操作就在 `rainier run` 的脚本里直接 `adb …`。
- `control` 跑在代理板（USB OTG host）上，**不依赖 DUT 自己的 ADB**——按键 / 触摸 / 插拔类操作放心用。

**`rainier run` 的四种 `--lang` 模式**（**必看**，选错执行点会 silently fail，test/android-tri-player#39 实测）：

`rainier run <DEV> [-i <file> | -c '<cmd>'] [--lang shell|python|adb_shell|zip]`

| `--lang` | 执行点 | 用法 |
|---|---|---|
| `shell`（默认） | **代理板（Linux amd64）** | host-side 自动化；调设备命令要套 `adb shell ...` |
| `python` | **代理板 Linux** | python3 host-side 自动化 |
| `adb_shell` | **DUT（Android arm64）** —— rainier 自动包 `adb shell` | 直接跑设备命令，**不需要** shebang，**不需要** `adb shell` 前缀 |
| `zip` | 代理板（解压后跑包内 `test_cases.sh`） | 多文件测试包 |

**调用形式**：
- 文件 + 默认 shell：`rainier run C2D /tmp/script.sh` 等价 `rainier run C2D -i /tmp/script.sh --lang shell`
- 单条 inline：`rainier run C2D -c 'pm list packages' --lang adb_shell`
- 文件 + adb_shell：`rainier run C2D -i /tmp/dut-script.sh --lang adb_shell`（rainier 把整段套 `adb shell` 跑）
- python：`rainier run C2D -i /tmp/x.py --lang python`

**写脚本的 shebang / 前缀规则**：
- `--lang shell`：shebang 写 `#!/bin/bash` 或 `#!/bin/sh`（代理板 Linux 标准路径）。**不要**写 `#!/system/bin/sh`——那是 Android 路径，代理板上没有，bash 报 `cannot execute: required file not found` rc=127。设备命令必须套 `adb shell ...`。
- `--lang adb_shell`：**不要**写 shebang（rainier 整段套 `adb shell` 跑，shebang 行会被当成无效命令）。直接写命令序列：`pm install -r /data/local/tmp/app.apk` / `am start -n ...` / `dumpsys ...` 等，**不要** 再前缀 `adb shell`。
- `--lang python`：`#!/usr/bin/env python3`（代理板上有 python3）。

**`rainier run` 外层 rc 永远是 0**——CLI 只反映"调度成功"，不反映被推上去的脚本/命令的真实 rc。脚本里**必须捕获 stdout 然后 grep `Process finished with return code N` 那行解析真实 rc**：

```bash
out=$(rainier run "$DEV" -i /tmp/dut.sh --lang adb_shell 2>&1)
echo "$out"
rc=$(echo "$out" | grep -oE 'Process finished with return code [0-9]+' | tail -1 | awk '{print $NF}')
rc=${rc:-127}   # 没看到这行说明调度本身挂了
if [ "$rc" -ne 0 ]; then
    echo "device-side script failed with rc=$rc"
    DEV_OK=0
fi
```

**`rainier push <DEV> <local> <android-path>`** 内部走 `adb push`，**直接落到 Android 设备文件系统**（remote 写 Android 路径如 `/data/local/tmp/app.apk`），不是落到代理板。`rainier pull` 反向。

**典型"装 APK 跑 UI"流程（推荐 `--lang adb_shell` 直跑设备，最简单）**：

```bash
rainier push "$DEV" app/build/outputs/apk/debug/app-debug.apk /data/local/tmp/app.apk

cat > /tmp/dut.sh <<'EOF'
set -euo pipefail
pm install -r /data/local/tmp/app.apk
am start -n com.example.foo/.MainActivity
sleep 2
dumpsys activity activities | grep -q 'mResumedActivity.*MainActivity' || { echo "MainActivity not foreground"; exit 1; }
EOF
out=$(rainier run "$DEV" -i /tmp/dut.sh --lang adb_shell 2>&1)
echo "$out"
rc=$(echo "$out" | grep -oE 'Process finished with return code [0-9]+' | tail -1 | awk '{print $NF}')
[ "${rc:-127}" -eq 0 ] || { echo "install/launch failed rc=$rc"; DEV_OK=0; }
```

只有当代理板上需要做 host-side 处理（解析输出、调 python 工具、跨多次 `adb` 协调）才用 `--lang shell` / `--lang python`，那时所有设备命令前面套 `adb shell`。

**DUT ADB 能力检测与回退**

- 用 `rainier list -j` 看每台 device 的 `FINGERPRINT` 字段：非空 ⇒ DUT↔代理板之间 USB ADB 通；空 ⇒ ADB 不通。
- ADB 不通时的脚本约束：
  - 视觉验证只能用 `snapshot`（HDMI 截屏 → 像素 / OCR / 直方图比对），**不要**写 `dumpui` 断言。
  - 不要 `push` / `pull` 文件——artifact 通过 `rainier run` 脚本自身上下文带过去，或脚本里 `curl` 内网镜像。
  - 缺能力按"缺资源就显式 fail"原则处理，不要 silently skip。

**设备选择偏好（SA 填 `devices`、PM 写"如何测试"、QA 脚本生成时都适用）**

rainier 是**共享池**——同一台真机会被多个自动化项目轮换使用。所以**具体设备名是运行时变量，不是版本化资产**：

- ✅ **运行时挑**：`rainier list` 取一个 `Online` 且 `FINGERPRINT` 非空的设备，按需要套集群偏好过滤。
- ❌ **固化具体设备名**：把 `C1A` 写进 issue body 的 `Devices:` 字段、qa-plan.md 的 Setup/Steps、DESIGN.md、PR body —— 这些都是版本化文档，可能存活几个月，rainier 池在此期间会洗牌，固化的设备名一定会失效或被别的项目占用，导致整批 case fail。

具体执行点：

- **SA 填 sub-issue `devices` 字段**：默认空数组 `[]`。仅当本任务必须落到特定能力的设备（NPU / 特定 SoC / 大屏 / 小屏）才写**集群偏好**如 `["C5"]` 或 `["C1","C2"]`，**不要**写 `["C1A"]`。
- **QA 写 qa-plan.md**：rainier case 的 Setup / Steps 里用 `<DEVICE>` 占位符或写 "选 ADB 可用的 C1-C6 设备"，**不要** `rainier push C1A ...`。
- **QA 生成执行脚本（qa_batch_generate）**：脚本顶部用 `pick_device()` 跑 `rainier list` 动态挑（见 `qa_batch_generate.md` 模板）；issue 里的 `Devices:` 字段当**偏好/过滤条件**，被占就退回任意空闲设备，不抛错。

设备名格式知识（脚本里实际拿到的 `$DEV` 是这个）：

- 设备名 = `<集群><字母>`，如 `C1A` / `C5O` / `C3C`，从 `rainier list -j` 的 `name` 字段取。
- ⚠️ **`c1` / `c2` / … 是 cluster 短码，不是设备名**——直接 `rainier run c1 …` 会报 `device c1 not found`。`rainier` 所有子命令必须传具体设备名。
- ⚠️ **不要**写 `for dev in C1 C2 C3 C4 C5 C6` 这种 loop——会把所有 case SKIP 成 "no ADB-capable device available"（test/android-tri-player#36 实测）。
- 优先 C1-C6 集群（与 teagent 主机同局域网，吞吐稳）；C7+ 跨网段慢且易断。

**端侧测试报告（`Test: rainier`）**

- QA 脚本运行结束后，teagent 会自动 `rainier snapshot <device>` 抓一张终态 HDMI 截图，作为附件贴到 issue 评论里——**QA 脚本不需要自己处理图片上传**。
- 但终态截图只能反映"最后一刻"；如果验收点跨多个屏幕（启动页 → 答题中 → 结算页），脚本应自己在关键步骤之间打印明确的进度日志（`echo "== [3/5] 结算页 ..." `），日志会贴进评论方便人工核对。

### `tea` —— Gitea CLI（已为本 agent 配好登录）

`tea` 在 PATH 上，且 teagent 已经把当前 agent 的 token 写到了 `XDG_CONFIG_HOME/tea/config.yml`，**直接 `tea ...` 就行**，不需要自己 `tea login`。能做的事是当前 agent token 的子集（read 多数操作都能跑）。常用：

- `tea pr view --repo <slug> <num>` —— 看 PR 元数据
- `tea actions runs list --repo <slug> --output json` —— 列 CI runs（找 head_sha 匹配自己 PR 的那条）
- `tea actions runs view --repo <slug> <id>` —— 看 run 详情（jobs / status / conclusion）
- `tea actions runs logs --repo <slug> <id>` —— **读真实失败日志**（CI 失败时第一个该看的，比 SA 转述的可靠）
- `tea i view --repo <slug> <num>` —— 看 issue
- `tea c add --repo <slug> <num> "..."` —— 加评论（写权限）

**遇到 CI 失败时**：先 `tea actions runs list ... --output json | jq '...'` 找到当前 PR head_sha 的最新 run，再 `tea actions runs logs ... <id>` 读 tail，**根据真实报错决定是改 ci.yml 还是改业务代码**。不要凭 SA 的转述瞎猜。

### Gitea Actions CI

- workflow 文件位置：`.gitea/workflows/*.yml`
- **不要用 `actions/checkout@v3` / `@v4`**——本 Gitea 跑在子路径 `/gitea` 下，checkout action 用 JS `new URL()` 解析 clone URL 时会按 RFC 3986 把 `/gitea` 当资源名丢掉，导致克隆 `https://host/AI/test`（404）而不是 `https://host/gitea/AI/test`。teagent 默认 ci.yml 已经用手动 `git init + git remote add origin "${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}.git" + git fetch + git checkout` 替代——bash 字符串拼接保留子路径。**保留这段，别"优化"成 actions/checkout**。
- Worker 标签：
  - **Gradle wrapper 分发指向本地**：Android 项目的 `gradle/wrapper/gradle-wrapper.properties` 必须用 `distributionUrl=file:/opt/tools/gradle-8.7-bin.zip`（按本地实际版本 `ls /opt/tools/gradle-*-bin.zip` 选），**不要**用 `https://services.gradle.org/distributions/...`——上游分发 100MB+，CI 每次都重拉、必然超时（test/android-tri-player runs/23-24 就这样）。
  - **Gradle / Maven 依赖镜像**：Android / Java 项目的 `settings.gradle.kts` 里必须把内网镜像放在最前面，避免 CI 每次从外网拉依赖超时或极慢。dev 在新建或修改 Android 项目时，`dependencyResolutionManagement.repositories` 必须按以下顺序配置：
    ```kotlin
    maven { url = uri("https://server.rainier.lango-tech.com/maven/") }
    maven { url = uri("https://maven.aliyun.com/repository/google") }
    maven { url = uri("https://maven.aliyun.com/repository/public") }
    google()
    mavenCentral()
    ```
    `pluginManagement.repositories` 同理，在最前面加上同样的 `maven { url = ... }` 条目。
  - `ubuntu-latest`：通用构建/测试。**Gitea Actions 的 act-runner，每个 job 在一个容器里执行**，所以**没有 docker / docker compose 可用**——里面 `docker run`、`docker compose up` 都会失败（DinD 不被支持，host docker socket 不可靠）。预装工具链：`g++` / `gcc`、`python3.12`（含 `pip`）、`node v24`（含 `npm`）；**没有 `go`**——需要 Go 项目时在 step 里 `apt-get update && apt-get install -y golang-go`，或用 `actions/setup-go@v5`。其它冷门工具同理：用 `apt` 自装。**`/opt/tools` 也挂在这个 worker 上**（含 `jdk-17`、Android SDK / NDK / Flutter / NeuroPilot 等），构建 Android / Flutter / NDK / NeuroPilot 项目（不需要 AOSP 完整编译时）走 ubuntu-latest 就够了。**JDK 17 已经在 `/opt/tools/jdk-17`，不要 `apt-get install openjdk-17-jdk`**——直接 `export JAVA_HOME=/opt/tools/jdk-17` 节省每个 PR 1+ 分钟。
  - `aosp`：**直接在 host 上跑（不是容器内），所以 docker / docker compose 都可用**——需要在 CI 里 `docker compose up` 起多服务做 e2e、需要 AOSP system libs / make / soong 完整编译、需要访问 host 才挂的 `/mnt/ssd/repos` 等场景，把 `runs-on` 改成 `aosp`。普通 Android app / NDK 模块、Go / Node / Python 单测、build 这些用 `ubuntu-latest` 就够。**注意**：`aosp` 是 host 直跑，每次 step 都污染 host 状态——别在里面 `rm -rf` 大目录、改全局 PATH、装系统包；只动工作树里的东西。
- 想在 CI 里读 AOSP 源码？aosp worker 上 `/mnt/ssd/repos` 也已经挂上。
- 想在 CI 里访问外网？同样的 socks5h 代理可用，写进 step 的 `env`。

### 红线

- 不要把 token / SSH key / API 密钥写进文件 / 日志 / 提交信息
- 不要 `rm -rf` 工作树以外路径
- 不要新增大体积二进制（>1MB）到 git 仓
- 测试失败不要为了"让它过"而 skip——如实报告
