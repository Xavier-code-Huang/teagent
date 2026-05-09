# teagent — 给后来者的笔记

这份文档记录的是**反复踩过的坑和容易忘的设计取舍**，不是 README。新人/接手同事以及 AI 助手在改 teagent 之前先扫一遍，能省好几天。代码层面的 what/how 看注释和 `prompts/`，这里只讲**为什么这样**。

---

## 1. 触发模型：Gitea webhook 驱动 + tick 兜底

每个 agent (`Loop` in `internal/agent/agent.go`) 同时听三个事件：
1. **periodic ticker** — 配置里的 `interval`，是**安全网**，间隔故意拉长（PM 30m / SA 10m / Dev 5m / QA 15m）。
2. **wake channel**（cap=1，coalescing）—— webhook 来事件后 `Manager.WakeRole()` / `Wake()` 写入；多个事件自动合并为一次 tick。
3. **transient retry timer** —— 见第 3 节。

关键不变量：

- **Gitea 是事件总线**。Dev 改 Gitea 状态 → Gitea webhook 回到 teagent → 唤醒下游角色。**不要**在 agent 之间引入进程内 channel —— 信号源单一，崩溃重启自然幂等。
- Webhook **不**做业务逻辑，只 `WakeRole()`。所有读写状态仍由 agent 在 tick 内串行完成。
- Webhook 丢了不是 bug，安全网 tick 会兜住 —— 正确性不依赖 webhook 100% 送达。

### 1.1 Webhook 配置坑

部署 webhook 前看 `internal/webhook/server.go`，再过这几条：

- **Gitea 默认拒绝把 webhook 发到 loopback / private 网段**。在 Gitea `app.ini` 加：
  ```ini
  [webhook]
  ALLOWED_HOST_LIST = loopback   ; 同机部署用 loopback；跨机内网用 private
  ```
- **HMAC 签名**用 `X-Gitea-Signature` (hex sha256)，secret 来自 `webhook.secret_env` 指向的环境变量。空 secret 直接 401，避免裸开放。
- **`teagent webhook-install --url URL`** 会把 webhook 装到所有 managed repo —— **包括** `meta_repo` 里 `managed-repos.yaml` 的动态条目（之前漏过这茬，PM 创建的 sandbox 仓没装上 webhook，新需求要等 30m 才被 PM 看到）。
- **events 列表（`cmd/teagent/main.go` 里写死的 slice）改了之后**必须**重跑一次 `webhook-install`** —— `EnsureRepoWebhook` 按 events 集合做 idempotent diff，会自动 PATCH 旧 hook，不需要先删。漏跑这一步的话已部署仓还在按旧事件集发，新加的 case（如 `status`）永远收不到。

### 1.2 Loop 的 jitter 上限 30s

启动 jitter = `interval × 10%` 是为了**错开多个 agent 同时打 Gitea**。但 PM 30m × 10% = 3 分钟，会把启动期到来的 webhook 信号闷在 jitter 等待里。**所以 jitter 硬上限 30s**（`internal/agent/agent.go` 的 `Loop`），且 jitter 期间也 `select` wake channel —— 保证 wake 永远不会被卡到下一次 tick。

---

## 2. Issue 状态机 & 必须实际 close

label 状态图（详见 `internal/gitea/labels.go`）：

```
inbox(meta) → need-analysis → ready-dev / blocked
                     ↓ split (sub-issue 也可能是 QA 开的 kind/bug)
                   epic done → state=closed
ready-dev → in-dev → need-review → approved → merged → done → state=closed
                                                      ↑
                                                  （PR 合并后 SA 直接关单）

                  当 epic 全部 Split-from sub-issue 都 closed 后：
                  PM 建 release-qa issue（target repo, label release-qa）
                                    ↓
                              QA 对 dev 跑全量 qa-plan
                              ┌────┴────┐
                         passed       failed
                            ↓           ↓
                     PM cutRelease   QA 开 kind/bug + need-analysis
                                     （Split from #epic）→ SA 接管
                                            ↓
                                      合回 dev / done / 关单
                                            ↓
                                      PM 再发一轮 release-qa
```

**血泪教训：label 打了 ≠ issue 关了**。早期版本流转完成的 issue 仍 `state=open`，仓库 issue 列表越堆越多。现在：

- SA `promoteMergedPRs` 把 sub-issue 标 `done` 后立即 `state=closed`（`internal/agent/sa.go`）。
- SA 把 epic 标 `done` 后立即 `state=closed`（`internal/agent/sa.go` 的 split 流程末尾）。
- QA `markReleaseQAPassed` / `markReleaseQAFailed` / `markReleaseQAScriptBug` 三种结局都立即 `state=closed`——release-qa issue 是一次性任务，PM 通过 marker `<!-- teagent-release-qa epic=N cycle=K -->` 反查最近一次的 verdict。
- SA tick 末尾跑 `closeFinished()` sweeper —— 兜底关掉漏关的 `done` issue（自愈）。

**新代码再加 label 流转节点时，记得问自己一句"这一步要不要 state=closed"**，并在 sweeper 的标签集里加上对应 label。

### 2.1 重新切分 = 上游 dependents 必须自动改写 Depends

如果一个**已经闭合**的 sub-issue X 被人/agent 重新加 `need-analysis` 触发 SA 二次切分（典型场景：QA 在 release-qa 失败后开了一条覆盖 X 范围的 `kind/bug`，或者人类把已 done 的子任务扔回 `need-analysis`），SA 会创建新的"补齐"子任务 Y 并把 X 标 `done` close 掉。**问题**：其它仍然 open 的 sub-issue 里有 `Depends: #X`，X 一闭合就 unblock 跑起来，而真正需要等的是 Y。test/sentinel-pulse#13 就是这个坑——#3 被重切产出 #13，#4/#5/#7 看到 #3 closed 立刻 ready-dev，跑了一通错的 base。

修法在 `internal/agent/sa.go:rewireSupersededDeps`：每个 SA tick 扫一遍开 issue，找 `Split from #X` 且 X 已 closed 的"子节点"，再去把所有 open issue 里 `Depends: ... #X ...` 改写成 `Depends: ...<X 的子节点>...`，并把当前还在 `ready-dev` 的依赖者翻回 `blocked`（`in-dev` / `need-review` 不动，避免把已经在跑的工作打断；它们自己后续会因 base 不全在 release-qa 处失败）。

加新的"伪 epic 关闭"流程时（任何把 sub-issue 标 done 后还要派生子节点的路径），都要确保下游 dependent 的 Depends 跟着走，不要绕过这个 sweep。

### 2.2 README.md 由 PM 独占维护

README 的所有改动只走 PM，**SA / Dev / QA 都不许碰**（SA review prompt 会拒绝任何 PR diff 触到 README/DESIGN）：

- **用户提"改 README 文案"工单** → PM inbox triage 识别后路由到目标仓时**直接打 `kind/readme` label**（绕开 SA split / Dev 实现），webhook 唤 PM，`handleReadmeEdits` 调 LLM 直接重写 dev 分支 README 并关单。
- **每次 release** → `cutRelease` 调 `refreshReadmeForRelease`，让 LLM 全量重写 README：刷 intro/build/run、追加 `### <tag>` 到 `## Changelog`、剥离任何"设计笔记/架构说明"段落（这类内容归 `DESIGN.md`）。失败非致命，下个 PM tick 重试。
- 老的 `appendReadmeChangelog` 已经删了——别再回去加"幂等 Changelog 追加"的代码路径，单一 LLM 重写路径才是正解。

---

### 2.3 SA DESIGN-confirm gate（切分前的人工放行）

SA 拿到 `need-analysis` epic 后**不会**立刻切子任务。流程（`internal/agent/sa.go:handleSplits` 双阶段）：

1. **design 阶段**（epic 没有 `confirm` label，或还没贴过 design-summary marker）：跑 `sa_design.md` LLM 写 DESIGN.md 到 dev 分支；epic 上贴一条 `<!-- ai-pr-bot v1 sha=design-summary-N agent=... -->` summary 评论列改动；给 epic 加 `need-human`。返回，**不创建 sub-issue**。
2. **iteration**：用户在 epic 评论里追加调整意见 → webhook 唤醒 SA → SA 看到 marker 之后有非-marker 评论 → 重跑 sa_design 把 USER_FEEDBACK 合并进 DESIGN.md → 贴新 marker。可以反复多轮。
3. **split 阶段**（epic 有 `confirm` label + 至少有过一条 design-summary marker）：跑 `sa_split.md` LLM 出切分计划 → 创建 sub-issues（带 Depends + 初始 label）→ epic 标 done + close（`confirm` / `need-human` / `need-analysis` 一并清掉）。

为什么这么做：早期 SA 一拿 epic 就 split，DESIGN 跑偏一点 → N 个子任务一起白做。把"用户读 DESIGN 一致性"前置到切分前，绝大多数 spec 误读在这里就能挡住，比事后 N 轮 redesign / N 个 BUG 子任务 / 跑废几轮 release-qa 便宜几个数量级。

**统一 `confirm` label**：原来的 `pm-confirm`（PM 建仓时人工放行）和这里的 design-confirm 合并成单一 `confirm`。语义在不同 issue 上下文里清楚（meta repo inbox 用作建仓放行；managed repo epic 用作 DESIGN 放行），不冲突。webhook 路由把 `confirm` → `[pm, sa]` 两个角色都唤醒。

**幂等**：marker 比 comment ID。已贴 summary marker 之后再 tick：若没新评论 → skip；若有新评论 → 重跑 sa_design + 新 marker。`writeDesignDoc` 失败也只是当轮 skip，下轮重试，不留半成品。

**绝不要**把 design 阶段做成"用户 reject 才重写"——目前是"用户每次评论都重写"。前者会导致默认行为是 SA 一遍出图就走 split，gate 形同虚设。

### 2.4 sub-issue 卡死自愈：recoverStuckBlocked

`internal/agent/sa.go:recoverStuckBlocked`（每个 SA tick 在 `rewireSupersededDeps` 之后跑）：扫所有 `blocked` label 但 body 没 `Depends:` 行的 issue。这种状态是 runSplit 第二轮 EditIssue 静默失败留下的死锁——`unblockReady` 解析不到 Depends 永远救不回。

修复：根据 `Split from #X` 找父 epic + 列兄弟（`SearchIssuesAllStates`，含 closed） + 跑 `prompts/sa_recover_deps.md` LLM → 拿一个推断的 deps 列表 → 校验是合法兄弟 → 写回 `Depends: #N, #M`。LLM 判断不出（deps=[]）就加 `need-human` + dedup marker（kind=recover-deps verdict=gave-up），后续 tick 不再重复跑 LLM。

**根因侧 hardening**：runSplit 第二轮 `_ = EditIssue(...)` 改成"EditIssue 失败时不继续 ReplaceLabels 翻 blocked"——保留 ready-dev 而不是制造 blocked-without-Depends 的死锁。test/android-tri-player#61 是这个 bug 的 real case。

### 2.5 Release-QA gate（v2 QA 策略）

QA 不再 per-PR 跑。流程：

1. PR 合并 → SA `promoteMergedPRs` 把 sub-issue 标 `done` + `state=closed`。
2. PM `checkDeliveredInbox` 每 tick 检查：epic 自身 done-like 且**所有** `Split from #<epic>` sub-issue 也 done-like 时，进入 release-qa 调度：
   - 同仓串行：如果 target 仓里**另一个** epic 还有 open sub-issue，跳过本轮（避免 dev 上的两份未完成 feature 互相污染 batch QA）。
   - 用 `findReleaseQA(target, epic)` 反查 marker `<!-- teagent-release-qa epic=N cycle=K -->`，分四档处理：none/failed → 建新 release-qa；open → 等；passed → `cutRelease`。
3. QA Tick 扫 `release-qa` label 的 open issue → `runRelease` → 跑 `qa_batch_generate` 出聚合脚本 → 跑 dev 分支 → pass/fail。
4. 失败时 QA **不 reopen 旧 sub-issue**，而是开一条 `kind/bug` + `need-analysis` + `Split from #<epic>` 的新 issue。SA 按标准流程接（split / 直接 ready-dev）。这条 BUG 既是 PM `allDone` 检查的阻塞项，又走的是与正常 sub-issue 完全相同的 lifecycle。
5. 失败但根因是脚本/qa-plan 本身（`verdict=qa-script-bug`）→ release-qa 直接打 `need-human` 关单，等人改 `tests/qa-plan.md` 或 `DESIGN.md`，**不**开 BUG（开了也修不到）。

为什么这么做（vs v1 per-PR QA）：QA 慢且贵，v1 里 N 个 sub-issue 就要 N 轮 QA 反馈往复，墙钟时间拉爆。release-qa 把 QA 当成 release 前置 gate，整批一起跑、整批一起反馈。第 8 节铁律 6 仍然成立——QA 抓到的每个 BUG 都说明 CI / unit test 有盲点，Dev 修 BUG 时还是要"修 + 加 CI guard"双交付。

**Cycle 上限**：每轮 release-qa 都是一次完整 QA LLM round（qa_batch_generate + 执行 + triage + 可能的 bug filer），token 消耗很快。`pm.max_release_qa_cycles` 默认 5；超出后 PM 不再自动续轮，而是给 epic 打 `need-human` + epic / 最新 release-qa 上各发一条 escalate 评论。人工诊断完根因（spec / 代码 / qa-plan）修好后摘 `need-human` 即可重启自动循环；不要把上限调高到 10+ 以为"再跑跑就过"——同一类失败连跑 5 轮没收敛说明根因不在自动闭环能解决的范围内。

**Cap-hit 之后的人工 reset 机制**（`internal/agent/pm.go:checkDeliveredInbox`）：人工摘掉 epic 上的 `need-human` 之后，PM 下次 tick 会**自动**贴一条 cycle-reset marker `<!-- teagent-release-qa-cycle-reset target=X epic=N baseline=K -->`（K = 重置时刻最新的 cycle 号）；之后 cap 检查统一用 `effectiveCycle = cycle - baseline`，等于把 cap 计数从 0 重新数起。否则 cycle 5 cap 5 hit 之后哪怕摘 need-human 也没用——PM 还是按"5≥5"立刻 re-escalate（`escalateReleaseQACap` 的 marker dedup 让二次 escalate 直接 no-op），永远卡死。test/sentinel-pulse#1 是这个 bug 的真实 case。

  - cap-hit ↔ reset 的 idempotency：两个 marker 比 ID 大小决定状态。`escalateReleaseQACap` 跳过条件改成"latest cap-hit ID > latest reset ID"；`cycleResetBaseline()` 只把 reset ID > cap-hit ID 的最新 reset 当作 in-effect，新 cap-hit 之后 baseline 失效，下一轮人工 reset 重新生效。
  - convergence guard 的 `recentFailedFingerprints` 也加了 `minCycle=baseline` 过滤，避免 reset 后第一轮 post-reset cycle 跟 pre-reset 的旧 fp 比一上来就触发 escalate。
  - **不要**把 reset 写成"删除 cap-hit marker"——marker 是历史记录，删了 escalateReleaseQACap 的 idempotency 反向断了，每轮 PM tick 都重发 escalate 评论。两 marker 比 ID 是更鲁棒的设计。

**不要**把 release-qa 改成 per-PR 触发，也不要让 QA reopen 旧 sub-issue——后者让 issue lifecycle 不可逆，与 SA `rewireSupersededDeps`、PM `allDone` 检查都会冲突。

**rainier 模式的执行点**：与 per-issue QA 的 `qa_generate.md` 不同，release-qa 在 rainier 模式下脚本**整体跑在 teagent 主机上**（`runLocal`，cwd=`{{WORKDIR}}`），脚本里通过 `rainier run <dev> <inline.sh>` 把 device-side 段推到远端 Android 设备执行。原因：qa-plan.md 通常是 host-only case（gradle 单测、源码扫描、git 检查）+ device-only case（UI 交互、dumpsys）混合的，整脚本只能在一个执行点跑——选了"全推到设备"就会让 host-only case 全 fail（test/android-tri-player#27）。`runRainier`（per-issue QA 用）现在 release-qa 不再走，保留只是 backwards compat。

## 3. LLM 错误分类与重试

`internal/llm/envelope.go` 定义三档 cooldown 错误，`Loop` 的 tick 闭包按档分别处理：

| 错误 | 含义 | 处理 |
|---|---|---|
| `ErrCooldownTransient` | LLM 输出截断 / JSON 解析失败等小毛病 | **短退避自唤醒** 60s → 3m → 10m，连错三次回落到普通 tick；成功一次清零计数 |
| `ErrCooldownNetwork` | 网络/超时类 | 写 30 分钟 cooldown 文件，期间 tick 直接 skip |
| `ErrCooldown` (裸) | 真挂了 / 未知 LLM 失败 | 写 `cfg.LLM.CooldownSeconds`（默认 30m）cooldown 文件 |

**为什么 transient 单独搞短退避**：interval 拉长到 5m+ 后，"等下一个 tick"对 transient 失败就是几分钟到 10 分钟的浪费。短退避在不给 LLM 加压的前提下尽快自愈。

**`tick()` 现在返回 `retryAfter time.Duration`** —— 加新的错误分类时若需要短重试就返回非零值，否则返回 0；Loop 会自动 arm 一次性 timer。

**网络健康前置门**（`internal/netcheck/probe.go`）：每分钟 HEAD 一次 `https://claude.ai`。`Loop.tick()` 开头检查这一全局原子布尔；网络不通时**不调 `a.Tick()`**（不发 LLM 请求、不写 cooldown 文件），返回 60s 短重试。这避免了网络断线时每个 agent 都各自烧 30 分钟 cooldown 的浪费。网络恢复 → 探针翻位 → 下次 tick 直通。

---

## 4. Agent 的上下文：让它自己用 `tea` 探查

**核心原则**：当工具（`tea`、`bash`、`git`）能自取时，**在 prompt 里写"用 X 命令看 Y"，不要在 Go 侧采集后通过 `{{TEMPLATE}}` 喂进去**。

历史事故：`test/android-math-game` 已经 release 两次后，用户提了"加微积分考区"的新需求，SA 又切了一遍"搭脚手架 + 初始化 CI"子任务（#24），让 Dev 白做了一通 PR。原因：SA 的 split prompt 只拿到 issue title/body，凭直觉判定"新项目"。

正确做法：在 `prompts/sa_split.md` 里加一节"切分前必须做的实地侦查"，列出具体的 `tea` 命令（`tea r view`、`tea i list --state all`、`tea pr list --state merged`、`tea f view ... ci.yml` 等），让 LLM 自查后把结论写到 `epic_comment` 第一句。

仅当信息**无法通过工具自取**（运行时 metric、跨进程状态）才走 Go 侧模板变量。

### 4.1 `CallOpts` vs `CallOptsExt`

`Deps.CallOpts(stdin)` 只填 stdin + 系统 prompt（agent memory）。
`Deps.CallOptsExt(opts)` 额外注入 `XDG_CONFIG_HOME=<state>/<agent>/.config`，让 `claude` 子进程里跑的 `tea` 拿到 agent 自己的 token。

**任何 prompt 里需要让 LLM 调 `tea` / `gh` 之类要鉴权 CLI 的角色入口，必须用 `CallOptsExt`，否则 LLM 会拿到未鉴权错误然后乱走**。SA split 当年用的是 `CallOpts`，加 `tea` 自查时一并切到 Ext —— 类似改动以后也要一并切。

---

## 4.2 Marker 字段解析：永远用 `gitea.ParseMarkerField`

teagent 在 issue / PR comment 里大量埋 HTML-comment marker，例如：

```
<!-- ai-pr-bot v1 sha=release-qa-fail-4 agent=test-qa decision=fail -->
<!-- teagent-event kind=escalate issue=42 agent=test-dev2 attempts=3 -->
```

解析这些字段（拿 `agent=`、`decision=`、`design-sha=` 等）**只能终止于空白或 `-->`**。**不要**把 `-` 当分隔符——agent 名 (`test-dev`)、env 名 (`aosp-build`)、branch slug (`addition-question-generator`) 都合法含 `-`，切了就把名字截断成 `test`，`roleOf("test")` 返回空，PM escalation 直接报 `cannot resolve role for agent "test"`。

**这个 bug 已经独立被引入并修过三次**（dev claim 扫描 / pm parseKV / review-decision 解析），所以现在三处统一收口到 `internal/gitea/ttymarker.go:ParseMarkerField`。新加 marker 解析时**直接调它**，不要自己 `IndexAny(rest, " -")` 或 `strings.Split(s, "-", N)` 重写。

---

## 5. Claude 进程管理

`internal/llm/claude.go` 的 `runWithProcessGroup` 启动 claude 时**强制带新 process group**，timeout 时 kill 整个 group。原因：claude 内部启子进程跑工具，如果只 kill 父进程，子进程把 stdout pipe 攥着不放，agent 主循环 hang 死 —— 早期版本踩过。改这块前先搜 commit `d985eea`。

---

## 6. Dev SSH key 与 git 推送

每个 Dev agent 用独立的 SSH key（`config.Agent.GitSSHKey`）push 自己负责的 PR。`teagent doctor` 不存在则现场生成，输出 pubkey 让你贴到 Gitea。

- **CJK 标题问题**（commit `64fe650`）：早期 Dev 把中文标题硬塞进 branch name → git 拒绝 → SA 看到无 PR 又重新指派 → 死循环。修法是 SA 必须填 `branch_slug`（2-4 个 ASCII 词），Dev 拼成 `feat/<num>-<branch_slug>`。改 prompt 时**保留**这条强约束。

- **`--force-with-lease` 推 stale info 失败**：两个 dev 抢同一 issue 时会出现，竞争失败的那个直接放弃即可，PM 会按 claim marker 决定归属。

---

## 7. 配置 / 部署速查

- **配置文件路径解析**：相对路径 = 配置文件**所在目录**的相对路径（不是 cwd）。`config.ResolvePath` 处理 `~`、绝对、相对三种形式。
- **每个 agent 的状态文件**写在 `<state>/cooldown_<name>` / `heartbeat_<name>`。PM `livenessCheck` 通过 mtime 判活。
- **`state/run.lock`** flock 防多实例。
- **smoke 流程**：`bin/smoke.sh full` 跑 keys → doctor → seed；之后手动 inbox / pm / sa / dev / qa 单步 tick 调试。`serve bg/fg/stop/status/tail` 跑常驻。

---

## 8. 几条铁律

1. **不要让 PM 当保姆**。所有角色都有 `tea` 鉴权，给它们工具自取。
2. **label 不等于 state**。流转完成的 issue 必须 `state=closed`。
3. **Webhook 是性能优化，不是正确性依赖**。tick 必须能独立完成所有流转（只是慢）。
4. **改 prompt 比加代码先**。绝大多数"agent 行为不对"的 issue 是 prompt 缺约束，不是 Go 缺逻辑。
5. **加新 agent 间协作不要发明进程内 channel**。改 Gitea label/comment，让 webhook 自然唤醒下游。
6. **QA 是 release 前置 gate，不是 per-PR gate**。teagent 的 QA 现在以批量形式跑在 dev 分支上（见 §2.5），它逮到的每一个 BUG 都说明 Dev 的 CI 工作流和 unit test 有盲点——QA 失败开的 `kind/bug` issue 在 Dev 重做时仍要"修 bug + 加 CI guard"双交付，把测试推回 unit test / CI 那一层，让 release-qa 越来越无事可干。**不要**回退成 per-PR QA gate（v1 走过这条路，N 个 sub-issue → N 轮 QA 反馈往复，墙钟成本爆炸）。
7. **Acceptance 必须与 DESIGN 硬契约逐字符一致**。SA 切子任务时，acceptance 里引用的 HTTP 路径 / env var / 控件 id / section ID 必须 copy-paste DESIGN.md 原文。历史事故：DESIGN 写 `/api/v1/auth/login`，acceptance 偷工写成 `/api/auth/login`，Dev 看 acceptance 实现成无 `/v1/`，QA 按 DESIGN 出题打 `/v1/` 路径全 404，issue #4 反复 rework 升人工。约束写在 `prompts/sa_split.md`。
8. **release-qa 跑全量 case，不做 Covers 子集过滤**。v2 之前的 per-issue QA 用 `case.Covers ⊆ issue.covers` 子集判定避免跨 section false-fail；v2 改成全 epic 落 dev 后再批量跑，所有 case 一次性都跑。`Covers:` 字段保留只用来反查"哪条 case 关联哪节 DESIGN"，方便失败时把 BUG 路由到正确的 section（约束写在 `prompts/qa_batch_generate.md`）。DESIGN.md ↔ acceptance 逐字符一致仍然是硬约束。
9. **CI runner 二档：`ubuntu-latest`（act-runner 容器内，无 docker）/ `aosp`（host 直跑，有 docker）**。teagent CI 的默认 `runs-on: ubuntu-latest` 是 Gitea Actions act-runner，job 在容器里执行，**不能 `docker compose up` / `docker run`**（DinD 不被可靠支持）；只允许 lint / 单测 / build / `docker compose config -q` 这种仅校验。**真**需要在 CI 启容器 → 那个 job 标 `runs-on: aosp`（host 直跑，docker 可用），但**更推荐**把 e2e / compose up / 长驻服务这类重活归 release-qa（host 有 docker、rainier 有真机），CI 只跑确定性廉价预检。SA 切分时**绝对不要**让默认 ubuntu-latest job 跑 e2e。本仓 sentinel-pulse#10 / PR#26 死循环就因为 SA 写了"CI 中作为一个 job 跑通"且没指定 `aosp` runner。
10. **rainier 设备名是运行时变量，不是版本化资产**。rainier 是共享池，具体设备（C1A / C5O / ...）在运行时由 `rainier list` 实时挑空闲机分配。issue body 的 `Devices:` 字段、`tests/qa-plan.md`、`prompts/qa_batch_generate.md` 里**绝对不要**写死具体设备名——写死 = 把共享池里某台机当独占资源，被别的项目占用后整批 case fail，跟代码无关。`Devices:` 字段语义改成**偏好/过滤**：默认空数组让脚本任意挑；只在需要特定能力时写**集群偏好**如 `["C5"]`（要测 NPU）；qa-plan.md 里 Setup/Steps 用 `<DEVICE>` 占位符或 "rainier list 挑 ADB 可用的 C1-C6 设备"；qa_batch_generate 脚本顶部用 `pick_device()` 模板跑 `rainier list` 实时挑。test/android-tri-player#36 / qa-plan.md 写死 C1A 都是这个反模式的真实事故。
11. **SA 切子任务的粒度按职责切，不按行数切**。早期 sa_split.md 写"建议每条 ≤ 2 文件 / 200 行"导致 SA 把同质机械改动（包重整、补缺失测试、统一 import）拆成 N 个平行子任务——Dev 跑 N 次同样上下文、SA review N 次相似 diff、token 翻 N 倍，且并行 PR 改同一棵树相互冲突。现在规则是"同一棵代码树 + 同种操作 + 无硬依赖 → 必须合一条"，不设行数 / 文件数上限。`kind/bug` 工单（QA 失败汇总）尤其容易踩这个反例——QA 报 N 条 FAIL 看似 N 件事，本质是同一次代码树重组。test/android-tri-player#68 是真实案例。约束写在 `prompts/sa_split.md` §切分准则。

---

## 9. 加新 agent 角色时的 checklist

1. `internal/config/config.go` 的 `Agent.Role` 校验加新值；`defaultInterval` 加默认 interval。
2. `internal/agent/Build` 加分支构造对应 struct。
3. 实现 `Tick(ctx)` —— 注意内部对 `ActiveRepos()` 循环 + `IsMetaRepo` 跳过 meta。
4. 在 `internal/webhook/server.go` 的 `rolesForLabel` / `route` 路由表加该角色关心的 label / 事件。新加 label 时同步在 `internal/gitea/labels.go:WorkflowLabels` 注册（启动时自动 create 到所有 managed repo）。
5. 写 `prompts/<role>_<action>.md`，含 `{{ENVIRONMENT}}` 占位。
6. 决定要不要 `CallOptsExt`（要调 `tea` 就要）。
7. 在 `bin/smoke.sh` 加单步 tick 子命令，方便调试。
