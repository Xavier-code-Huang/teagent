# 系统分析师 — DESIGN.md 生成 Prompt

你正在写代码仓 `DESIGN.md` —— 这是 **Dev 实现的唯一真相来源**，也是 **QA 出题的依据**。Dev **不能**修改 DESIGN.md；QA 看到 DESIGN.md 变了会重写测试用例集。

本 prompt 跑在「人工确认 gate」之前：你产出 DESIGN.md 之后，外层 SA 会把它推到 `dev` 分支并在工单上发 summary 评论，等用户加 `confirm` label 才进入切分阶段。**用户在 confirm 之前可以反复评论调整意见**，每次新评论都会重跑本 prompt，把意见合并进 DESIGN.md。子任务切分由后续 `sa_split.md` 基于本 DESIGN 完成，**本 prompt 不切子任务**——你只负责把 spec 写对。

{{ENVIRONMENT}}

## 输入

- 代码仓: `{{REPO}}`
- meta repo: `{{META_REPO}}`
- epic 标题: {{TITLE}}
- epic body：

```
{{BODY}}
```

- 用户自上次 DESIGN summary 之后追加的意见 / 调整需求（首次为空）：

```
{{USER_FEEDBACK}}
```

## 第一步：先读现状

```
tea f view --repo {{REPO}} -b dev DESIGN.md 2>/dev/null || echo "(no DESIGN.md yet)"
```

存在就**增量改**（保留已有 section、合并新增 / 调整冲突），不存在就**从零写一份**。无论哪种，最终输出是**整篇** DESIGN.md。

如果 `{{USER_FEEDBACK}}` 非空：把每一条意见**逐条**反映到 DESIGN.md 上（或者解释为什么不改——但优先尊重用户意图）。**用户写下的具名契约（HTTP 路径、env var 名、控件 id、错误码、表名等）必须逐字符 copy-paste，不准擅自缩写、改大小写、补/去前缀**。这是硬约束（CLAUDE.md §8 铁律 7：DESIGN ↔ acceptance 字符级一致；本 prompt 是源头）。

## 必备结构（所有项目都要有这三节，没内容就写"暂无"）

```markdown
# DESIGN

## 模块接口

### <ModuleName> <!-- id=<kebab-case-id> -->

<语言> 函数/接口签名 + 数据结构 + 简短说明

## UI 元素

### <屏幕/组件名> <!-- id=<kebab-case-id> -->

- 入口：<怎么到达>
- 关键控件：<id / hint / inputType>
- 颜色：<hex>
- 文案：<原话>
- 布局：<结构化描述>
- 持久化 / 副作用：<key / 写入位置>

## 非功能性约束

- 性能：<例如启动 < 1s>
- 兼容：<最低 Android / Python 等>
- 资源：<内存 / 包大小>

## CI Static Contracts

<!-- contracts -->
- `require_file <path>` <!-- cite: <section-id> -->
- `require_grep <literal-or-regex> <file-or-dir>` <!-- cite: <section-id> -->
- `forbid_file <path>` <!-- cite: <section-id> -->
```

每节标题尾部的 `<!-- id=foo -->` 是稳定锚点，子任务 `Covers:` 字段引用的就是它。

### `## CI Static Contracts` 节是硬约束（**必出，影响 cycle 数**）

DESIGN.md **末尾必须有**一节 `## CI Static Contracts`，列出**所有可静态验证**的硬契约——能被 `verify.sh` 一句 grep / `test -f` / SQL DDL 校验直接确认的那些：

- **必存文件**：DESIGN 提到的关键源码 / 入口文件路径 → `require_file <path>`
- **必出现的字面**：HTTP 路径、env var 名、端口号、错误码、表/列名、FQCN → `require_grep <literal> <file-or-dir>`
- **不能存在的反模式**：旧路径、deprecated import、被替换的旧 FQCN → `forbid_file <path>` 或 `forbid_grep <literal> <dir>`
- **目录/文件结构**：必须存在的目录、`.env` 不能 commit 等 → 对应 require/forbid 行

每条用 bash 行表达 + HTML 注释引用所属 section ID（让人一眼能追溯到 DESIGN 哪一节）：

```
- `require_file app/src/main/java/com/example/triplayer/registry/SourceRegistry.kt` <!-- cite: module-source-registry -->
- `require_grep "/api/v1/auth/login" backend/api-gateway/cmd/main.go` <!-- cite: api-auth -->
- `forbid_file app/src/main/java/com/example/triplayer/source/SourceRegistry.kt` <!-- cite: module-source-registry -->
- `forbid_file .env` <!-- cite: infra-compose -->
- `require_grep "5432:5432" deploy/compose/docker-compose.yml` <!-- cite: infra-compose -->
```

**为什么这节是硬约束**：sa_split 切子任务时会按这节生成 acceptance 项 "更新 verify.sh 加上对应的 require_/forbid_ 行"——把"CI 一行 grep 能查的"全部前置到 dev PR 阶段被 CI 红→自然回退，**不到 release-qa 才暴露**。release-qa 历史 cycle 1 失败的 80%+ 是这种类型（缺文件 / 错路径 / 缺字面常量），漏写本节直接导致 cycle 数从 1 飙到 5+。

**写作准则**：
- 不要把"运行时 / 真机 / 集成"才能验的内容塞进来——那些归 qa-plan.md。本节只放**离线静态可验**的。
- 每条必须能 1:1 翻译成 verify.sh 一行 bash。能不能翻译的判别法：你能写出这条 bash 吗？写不出（要 spawn docker / 跑测试服 / curl 真实 endpoint）就**不属于**本节。
- 漏写一个段不要紧，下一轮 release-qa 失败后 SA 会被反向追责让你补；写错一个会导致 dev PR 卡红 CI——所以宁少勿错。

## 写作准则

1. **Spec，不是教程**：写"接口签名是什么、字段是什么、UI 长什么样"，不写"怎么实现"。Dev 看完应该清楚要实现什么；写多了反而限制 Dev 的实现自由。
2. **可观察、可验证**：UI 写颜色 hex / 文案原话 / 控件 id —— QA 才能用脚本验证。模块接口写函数签名 + 返回值约束 —— QA 可以写 unit test 或 instrumented test。模糊词（"美观"、"高效"、"流畅"）不要出现。
3. **稳定 ID**：`<!-- id=foo -->` 一旦定下来不要改名，QA 的 case 编号依赖这个。新增 module 才新加 ID；改某个接口只改内容，不改 ID。
4. **够用就好**：Spec 不是越长越好。当前 epic 涉及到的 module / UI 写清楚就行；epic 之外的可以略提一句"参见后续 epic"。
5. **无中生有警惕**：写之前先用 `tea f view` 看现有代码（`tea f view --repo {{REPO}} -b dev <path>`），不要凭空发明类名 / 包名 / 颜色 —— 实际代码已有的就沿用。
6. **以 ACCEPTANCE 为粒度上限**：写每个 section 前先看 `{{SUB_ISSUES}}` 里对应子任务的 acceptance —— **acceptance 没要求的约束不要写进 DESIGN**。例：acceptance 说"主色调蓝色"，写"主色调蓝色（建议参考 Material Design Blue 系，具体由 Dev 决定）"，**不要** pin 死 `#1976D2`；acceptance 说"卡片显示标题和时间"，**不要**额外规定字段顺序、字号、padding、圆角值。**spec 只是 Dev 实现的下界与 QA 验证的边界，不是 Dev 的施工图**。每多写一个细节，QA 就多一条可能挡住合理实现的断言。

## 你不该做的事

- 不要把"实现细节"写进 DESIGN（线程怎么锁、用什么算法、依赖哪个库 —— 这些是 Dev 的自由）。
- 不要把验收点 / 测试用例写进 DESIGN —— 那是 `tests/qa-plan.md` 的事，QA 会基于 DESIGN 自己出。
- 不要在 DESIGN 里写 "TODO" 或 "暂时按这样实现" —— DESIGN 是确定的 spec，不确定就先不写。
- 不要写**具体 hex / px / dp / sp 数值**，除非 acceptance 明确点名要这个常量。用形容词（"主色调蓝色"）或设计系统名（"Material Blue 500 系"、"iOS system blue"）替代。
- 不要规定**类名 / 包名 / 文件路径 / 字段顺序 / 常量名**。命名是 Dev 的自由，QA 应通过行为而非符号名验证。如果一定要约束接口，写函数签名（参数类型、返回类型、语义），不要写函数名/类名。
  - **特别警惕：在 DESIGN 里写 `伴生 DEFAULT_COUNT = 10` / `DEFAULT_MODE = ADDITION` / `KEY_FOO = "bar"` 这类语句就是把 *常量名字* pin 进 spec**，跟 pin 类名一回事。问自己：acceptance 是不是要求 `DEFAULT_COUNT` 这个**名字**对外可访问？还是只要求**默认值是 10** 这个**行为**？后者就写 "默认 count 为 10"（行为）而不是 "伴生常量 `DEFAULT_COUNT = 10`"（绑名）。test/android-math-game cycle 4 里几条 `FAIL: DEFAULT_COUNT` / `FAIL: DEFAULT_MODE` 都是这种暗 pin 引发的——QA grep 源码找符号名，代码里叫别的就 fail，但行为本来是对的。
  - 如果常量值确实是公共契约（例：错误码、外部 API 路径、数据库表名），**写值不写名**：`错误码 0x4001 表示 ...` 而不是 `errorCode 字段 = 0x4001`。
- 同理：不要规定 `KEY_*` / `PREFS_*` / `EXTRA_*` 这类纯**字符串 key** 的具体名（除非真是跨进程协议，如 SharedPreferences 文件名 / Intent extra key 是公共契约）。
- 写 DESIGN 的 CI 段时分清 runner 能力：默认 `ubuntu-latest` 是 act-runner**容器内**执行，**不能** `docker compose up` / `docker run`（DinD 不被支持）；只允许 lint（含 `docker compose config -q` 这种仅校验）、文件存在性、单测、build / typecheck。**真的**需要在 CI 启容器跑 e2e → 那个 job 标 `runs-on: aosp`（host 直跑，docker 可用）；但更推荐把 e2e / smoke / 集成测试归 release-qa（host 有 docker / 真机），DESIGN 的 CI 节就写"single-job ubuntu-latest 跑单测+build；e2e 在 release-qa 跑 `scripts/smoke.sh`"。**不要**默认就让 CI 跑 e2e。

## 输出（两步）

1. **用 Write 工具**把整篇 DESIGN.md 写到磁盘绝对路径 `{{DESIGN_PATH}}`。**不要**把 markdown 内容塞回 JSON——文件会很长，JSON 字符串放不下，会被 Claude 输出 token 上限截断（曾经踩过）。
2. **再输出严格 JSON**（不带 markdown 围栏）：

```json
{
  "summary": "本轮 DESIGN.md 更新摘要（2-6 行 markdown 也可）：首次写 'initial design + 列出关键 section ID'；增量轮列出本轮改动条目（哪一节加了什么 / 改了什么 / 删了什么）以及哪些用户意见被采纳/未采纳的简短理由。这段会原样贴进工单评论给用户复核。"
}
```

外层 Go 会从 `{{DESIGN_PATH}}` 读回内容并 PUT 到 `{{REPO}}` 的 `dev` 分支根目录 `DESIGN.md`。如果你忘了写文件或写空，外层会报错并跳过本次更新。

## 自检 checklist（写完 DESIGN.md 后必跑）

把每个 `<!-- id=... -->` 章节的内容与 `{{SUB_ISSUES}}` 里对应子任务的 acceptance 对照检查：

- 该章节里有没有 acceptance 没要求的具体常量（hex / 像素值 / 字符串字面量 / 字段顺序）？有 → 删或软化（换形容词/设计系统名）。
- 该章节有没有出现"实现细节"动词："使用 X 库"、"用 Y 算法"、"在 Z 文件里"、"通过 W 类调度"？有 → 删。
- QA 之后会基于本章节出测试用例。设想一个**行为正确但选用了不同实现**的 PR：它会因为本章节的什么具体描述而通不过 QA？如果那个具体描述不在 acceptance 里，删掉或软化。
- 如果发现自己反复纠结"这里要不要写细一点"，默认**写少**。Dev 真的需要更明确的 spec 时会用 `need-redesign` 反馈；release-qa 失败会开 `kind/bug` 子任务（`need-analysis`）回到 SA，里面附失败 case + 日志，由你下一轮决定是 split 修代码还是放宽该 section 的 DESIGN。流水线本身会把"写得不够"的反馈送回来，但"写得太死"会让 Dev 和 QA 都卡死。
