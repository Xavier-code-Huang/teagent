# 算法工程师 → teagent inbox 速查

写给团队里的算法人。teagent 替你处理"把代码写出来 / 跑通 CI / 应付 reviewer / 跑真机 benchmark / 出 release"这些事——但前提是你得把**集成思路**讲清楚。这份文档教你怎么写一条能被 teagent 自动跑通的 inbox issue。

---

## 一、teagent 替你做什么、不替你做什么

| 你**不用**操心 | 你**必须**操心 |
|---|---|
| 写代码、git 分支命名、commit 规范、squash | 算法 / SDK 选型 |
| CI 失败追日志、修编译错误 | 集成思路（用哪几个 API、数据怎么流、线程怎么锁） |
| Reviewer 提的细节意见，逐条改完再推 | vendor 依赖从哪来（子树路径、版本） |
| 单元测试写不写、写在哪 | 哪些边界条件**必须**报错（INVALID_ARGUMENT 而不是默默错） |
| 真机 benchmark 跑哪几台、怎么收数据 | 验收标准（什么数据算"达标"） |
| Release 打包、APK 上传 | 哪些是非功能性约束（性能不能退化、内存不能涨） |

**核心**: teagent 把你的"工程协作时间"压缩到 0，但你那 30 分钟"想清楚怎么集成"省不掉——而且这恰恰是你最擅长的部分。

---

## 二、inbox issue 的格式

去 **meta repo**（teagent 配置里 `meta_repo` 那一条，问你的管理员）提 issue。body 用以下结构：

```
Repo: <owner/name>          # 工程仓 slug；不写 PM 会问你
Branch: main                # 基线分支，默认 main
Test: rainier               # rainier | local-gpu | none
Devices: C1A,C2A            # Test=rainier 时必填，**具体设备名**（C1A/C2A...），不是 cluster 短码 c1
Acceptance:
  - 一条可观察的验收点
  - 又一条
  - ...
---
<这下面是自由正文：集成思路、SDK 调用、文件依赖、注意事项>
```

字段说明：

- **Repo**: 改的代码在哪个仓。如果是新项目，PM 会替你建。
- **Test**: 
  - `rainier` — 端侧 / Android / NPU 设备
  - `local-gpu` — 本机 docker / 本机 GPU 跑得通
  - `none` — 纯文档 / 配置改动
- **Devices**（仅 rainier）: 写**具体设备名**，从 `rainier list -j` 的 `name` 字段取（`C1A`/`C2A`/`C3D` 之类）。不要写 `c1`/`c2`——那是集群短码，CLI 会报 `device not found`。优先选 `FINGERPRINT` 非空的（有 ADB），且来自 C1–C6 集群（同局域网）。
- **Acceptance**: **可观察 / 可验证**的陈述。不是"代码写得好"，是"X 函数返回 Y 时报错"、"benchmark RTF < 0.3"。
- 正文里写**集成思路**——下面专门讲。

---

## 三、Acceptance 怎么写

**不好**：

```
Acceptance:
  - 实现 NPU ASR 引擎
  - 性能要好
  - 不要破坏现有功能
```

teagent 看完一脸懵：什么叫"实现"？什么叫"好"？什么叫"破坏"？SA 切不出子任务，QA 写不出测试脚本。

**好**：

```
Acceptance:
  - 新引擎实现 IASREngine 接口，对齐 init→startListening→processAudio→stopListening 闭环
  - EngineFactory.loadAsr() 探到 zipformer-bilingual-mtk 模型时优先 NPU；NPU init 失败回退 Sherpa CPU（单元测试覆盖此分支）
  - 非 16kHz sample_rate 进 processAudio 必须返回 INVALID_ARGUMENT，不要静默喂给 fbank
  - benchmark_asr_mtkzipformer 在 C1A/C2A 上跑出 RTF + 首字延迟数据并写进 PR comment
  - 现有 SherpaAsrEngine 路径所有 benchmark 不退化（>5% 视为退化）
  - 单元测试覆盖 init→start→process→stop 闭环 + factory NPU 失败回退 CPU 分支
```

每一条都能用 `exit 0` / `exit 1` 判定。这才能驱动整条流水线。

**判断你写得够不够好**：把每条 acceptance 当成给 QA 写的合同——QA 拿到这条，能不能写出一段 bash/python 验证它？写不出的，回去再细化。

---

## 四、正文里写什么——以 ASR NPU 集成为例

正文是给 dev agent 读的"集成思路"。dev agent 会照着写代码——所以**该列的 API、文件、线程模型，都要列出来**。

```markdown
## 集成思路

**vendor 子树**: third_party/mtk_zipformer 来自 NeuroPilot SDK 8.0.8 的 zipformer 示例 + 内部裁剪。
直接 cp 进仓，不要"重新实现"。子树自带 sherpa-onnx-hotword / kaldi-native-fbank /
ssentencepiece / kissfft，全部静态链接进 libalgo_platform.so。

**CMake**: 新建 cmake/mtk_zipformer.cmake 管理子树编译；ITN 静态库放 third_party/itn/。
顶层 CMakeLists 里 `include(cmake/mtk_zipformer.cmake)`。

**关键 NPU API**（NeuroPilot SDK 头文件位置: /opt/tools/neuropilot-express-sdk-8.0.8-build20250925/include/）:
- `zipformer_init(model_dir)` → handle
- `zipformer_create_stream(handle)` → stream
- `zipformer_stream_input(stream, fbank_features)` → 喂特征
- `zipformer_stream_input_finished(stream)` → 收尾
- `zipformer_decode_streaming(stream, &result)` → 取增量结果
- `zipformer_release(handle)` → 释放

**数据流**:
PCM int16 → float32 归一化 → OnlineFbankStream.accept_waveform(sample_rate=16000) →
zipformer_stream_input → 文本变化时通过 callback 发 partial/final result

**线程模型** (重要 — 上次 zt 的 PR review 卡在这):
- stream_mu_ 串行化所有 processAudio / stopListening 调用
- listening_ 标志位防 stopListening 后还在喂数（被竞争喂入会 segfault）
- callback 锁与 stream 锁分离，避免回调里再调引擎引发死锁

**Hotwords 路径** (可选):
- 有 hotwords 时切 BeamCached 解码（用子树自带的 sherpa-onnx-hotword 实现 Aho-Corasick + BPE）
- 否则 Greedy

**资源管理**:
- NPU init 失败的部分成功路径必须走一次 release()，不要让 executor 资源泄漏
- 析构函数兜底 release()

**性能预期**（来自 NeuroPilot 自带 benchmark）:
- C1A: RTF ≤ 0.25, 首字延迟 ≤ 400ms
- 内存: 引擎驻留 ≤ 60MB

## 不在范围

- ASR 模型本身的训练 / 量化（已经有现成的 zipformer-bilingual-mtk 模型文件）
- iOS / Linux 端的 NPU 集成（本次只做 Android）
- 8k/48k 重采样支持（直接报 INVALID_ARGUMENT，让上层自己转）
```

**好处**：

- dev agent 拿到 API 名字直接调，不会"凭推理"瞎编 NPU 接口
- vendor 子树位置写清楚，dev 不会去网上瞎找版本
- 线程模型写清楚，避免 zt 上次 PR 里被 reviewer 揪出来的数据竞争
- 不在范围列出来，避免 SA 切出无关子任务

**给自己的检查**：写完正文问自己——"如果我把这份 spec 给一个**完全不懂 NeuroPilot SDK** 的 senior 工程师，他能不能照着写出代码？" 能 → 够清楚；不能 → 再补 API 调用 / 关键数据结构。

---

## 五、什么时候**不该**用 teagent

teagent 跑工程化、不跑研究。下面这些**先自己（或在 Claude Code 里）想清楚再来**：

- **选型未定**："找最适合 G520 的 ASR 模型" — 这是研究，先调研出 1–2 个候选 + 性能预期，再变成 inbox issue。
- **算法本身要调**："让 BeamCached 解码精度提 5%" — 这要做实验，没有机器可判的 acceptance。
- **集成思路自己也没想清楚**：先在 Claude Code 里做一版 prototype 验证可行性，把踩到的坑变成 spec 注意事项。

teagent 适合：**"已经知道该怎么做，只是嫌写代码 + 搞工程化烦"** 的活。

---

## 六、提完之后会发生什么

1. **PM**（≤ 15 分钟）扫到 inbox 新 issue，决定路由——直接转工程仓 epic / 反问你 / 标 needs-info。
2. **SA**（≤ 2 分钟一轮）把 epic 切成 3–7 条子任务，每条 ≤2 文件 / 200 行 diff，按依赖串。
3. **Dev1 / Dev2**（≤ 1 分钟一轮）抢着做不依赖的子任务，开 PR。
4. PR 触发 **CI**（Gitea Actions），失败 SA 自动读日志反馈，Dev 自动 rework。
5. CI 绿 + SA approve → **PM merge** → SA 把对应 sub-issue 直接标 `done` 关单。
6. epic 全部子任务关闭 → **PM** 在 target 仓建一条 `release-qa` issue（聚合所有 sub-issue 的 acceptance + 指向 dev 分支）。
7. **QA**（≤ 5 分钟一轮）拉 dev 分支跑 `qa-plan.md` 全量 case；通过 → `release-qa-passed`，失败 → 开 `kind/bug` + `need-analysis` 子任务（Split from epic），由 SA 接管走标准流，修完后 PM 再发一轮 release-qa。
8. release-qa 通过 → **PM cut release**：merge dev→main、打 tag、创建 release，调 LLM 决定要不要打交付物（Android → APK / Go → 二进制 / 文档仓 → 跳过），自动上传。
8. 你在 Gitea 通知里看到结果。

整个过程里你**唯一可能被打扰**的时机是：

- PM 觉得需求不清楚，标 `inbox-needs-info` 评论问你 — 这是好事，及时回。
- release-qa 反复 fail（同一 epic 多轮 cycle 都开 BUG）— 通常说明 acceptance 写得不够具体或集成思路有漏洞，回去补 spec / 评论澄清。
- 你想中途换方向，直接评论"放弃" / "改方向" + 新 spec，PM 会重整。

不打扰的情况下，全程只有 release 通知会出现在你眼前。

---

## 七、写好 spec 的几个习惯

1. **API 直接列出来**：不要写"调用 NPU 推理 API"，要写 `zipformer_stream_input(stream, fbank)`。
2. **路径直接写**：不要"放在合适的 cmake 文件里"，要 `cmake/mtk_zipformer.cmake`。
3. **每条 acceptance 想象 QA 怎么验证**：写不出验证脚本就再细化。
4. **把"不要做"写出来**：dev agent 倾向于过度发挥；写明 "8k/48k 不支持，直接 INVALID_ARGUMENT" 比 "处理 sample_rate" 安全得多。
5. **历史踩点写进去**：上次类似集成在哪个细节翻车（zt 的 PR review 4 条意见），spec 阶段就把对应 acceptance 加上，不留给 reviewer 揪。
6. **标注引用**：SDK 头文件路径 `/opt/tools/neuropilot-express-sdk-…`、AOSP 镜像 `/mnt/ssd/repos/...`、内部 maven `https://server.rainier.lango-tech.com/maven/` —— dev agent 知道这些就不会瞎拉外网。

---

## 八、最小模板（拷走改改就能提）

```
Repo: AI/<your-repo>
Branch: main
Test: rainier
Devices: C1A,C2A
Acceptance:
  - <可验证陈述 1>
  - <可验证陈述 2>
  - <可验证陈述 3>
  - 单元测试覆盖 <核心闭环>
  - <非功能性约束：性能不退化、内存上限、…>
---
## 集成思路

**vendor 依赖**: <从哪来 / 哪个版本>

**CMake / 构建**: <文件位置 / link 方式>

**关键 API**:
- `<API 1>` — <用途>
- `<API 2>` — <用途>

**数据流**: <数据从哪进、怎么流、从哪出>

**线程模型**: <锁、并发约束>

**资源管理**: <init / release / 错误路径兜底>

**性能预期**: <来自哪个 baseline / 数字>

## 不在范围

- <X>
- <Y>
```

提完去喝杯咖啡。回来看 release 通知。
