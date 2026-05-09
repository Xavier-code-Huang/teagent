# teagent — Gitea + Claude Code/Gemini CLI 多 Agent 协作平台

一个常驻 daemon。读配置文件后为每个 *agent* 启一个 goroutine，按 interval tick；每个 agent 承担四种角色之一：

| Role | 触发 | 行为 |
|---|---|---|
| **PM**  | meta repo 中的 inbox issue / `need-human` 事件评论 / `pm-status` sticky | (1) 处理 inbox：route / create_repo / 反问 (2) 事件触发改 agent 长期记忆 (3) 每日固定时间出项目报告（默认 09:30） (4) liveness 检查 (5) 自动 merge approved PR |
| **SA**  | `need-analysis` 顶层 issue / 全部 open PR | (1) 切分需求成 `ready-dev` 子 issue (2) 评审 PR：approve / comment |
| **Dev** | `ready-dev` issue | 在 issue 指定的代码仓里改代码，提 `need-review` PR |
| **QA**  | `release-qa` issue（PM 在 epic 全部 sub-issue 落 dev 后建立） | 用 claude 生成聚合测试脚本对 `dev` 分支跑一遍，写回 `release-qa-passed` / `release-qa-failed`；失败时开 `kind/bug` 子任务给 SA |

## LLM 分工

- **PM** → `gemini`：主力产出是 markdown 周期总结，inbox/memory 决策有 confirm 闸门和 marker 兜底，频次低，gemini 上下文长 + 便宜
- **SA / Dev / QA** → `claude`：严格 JSON、agentic 工具调用（Read/Edit/Write/Bash）、PR 评审的精度和合规性都直接靠 claude 的能力

切换粒度是单 agent 级（yaml 的 `llm: gemini|claude`），任何角色都能独立换。

**PM 自身 memory 写保护**：PM 在 escalation 流程里被显式禁止修改 `agents/<pm-*>.md` 和 `roles/pm.md`——这是为了防止 PM 通过自己改自己的 prompt 形成回声室；事件即使误指向 PM，也会被打上 processed marker 跳过。

## 每日项目报告（PM）

PM 每 15 分钟 tick，但**项目报告只在每天的固定时间点出一次**——和人类同事的每日报告对齐：

```yaml
pm:
  summary_at: "09:30"     # HH:MM 服务器本地时区
```

判定逻辑（stateless，全部基于 sticky issue 上的评论 marker）：

1. 若当前时间 < 今天的 `summary_at` slot → 跳过
2. 否则扫 `pm-status` sticky 上所有带 `<!-- ai-pr-bot v1 sha=pm-... -->` 的评论；marker 里嵌了写入时刻
3. 若已存在 *时间戳 ≥ 今日 slot* 的评论 → 今日已写过，跳过
4. 否则写一篇，PM 一天只写一次

PM tick 还是 15m（这样 inbox / liveness / automerge / escalation 都能及时跑），但报告这个事被 *钉死在每天 09:30 之后的第一个 tick*。要现场试可以临时把 `summary_at` 改成 1-2 分钟后再 `bin/smoke.sh pm`。

## Liveness 检查（仅 PM）

PM 默认 15 分钟一拍，每拍跑一次 `livenessCheck`，主动判断"哪个 agent 是不是死了"。它检测三类信号：

| 信号 | 来源 | 默认阈值 |
|---|---|---|
| **heartbeat 过期** | 每个 agent tick 起手写 `state/heartbeat_<name>`（unix 时间戳） | `max(agent.interval × 3, 2 × pm.interval)` —— 至少给 2 个 PM 周期，floor 30m |
| **cooldown 卡死** | LLM 反复失败累积 | cooldown 持续 ≥ 2h |
| **队列堆积** | `ready-dev` / `need-review` / `release-qa` 在某仓的条数或最老 issue 龄 | 5 条 / 4h；3 条 / 2h；3 条 / 6h |

为什么需要：原来 PM 只能从 *活着的 agent 自己写的事件评论* (`kind=escalate` / `kind=rework-escalate`) 间接知道问题；如果 agent goroutine panic、token 失效、claude 二进制 hang 死，**它根本不会写评论**，原架构无声失败。现在多了几道兜底：

1. `Loop` 加了 `defer recover()`：任何 tick 内的 panic 都被吞，转成 cooldown 写入并 log，goroutine 不会死掉
2. heartbeat 让 PM 能识别"goroutine 还在但永远不进 tick"（select 卡死、死锁等）
3. cooldown 卡死检测能识别"LLM 一直坏"（schema 不匹配、claude 登录失效）
4. 队列检测能识别"该 agent 没在拿活"（即使 heartbeat 看似正常）

告警去哪：
- 在 `meta_repo` 维护一条 sticky issue `[teagent] liveness alert`（带 `liveness-alert` label）；body 每 tick 改写，反映当前状态；评论是历史快照
- 同步走 `notify.events.liveness` 推企业微信（默认 yaml 已开）

关阀门：`pm.liveness.disabled: true` 或 `notify.events` 删掉 `liveness`。所有阈值都在 `pm.liveness.*` 里可调。

## 企业微信通知（仅 PM 推）

Gitea 在内网，事情堵在 inbox 等用户介入或某 agent 卡死时，没人主动看不到。teagent 内置 *仅 PM* 触发的群机器人通知通道。

```yaml
notify:
  type: wecom                    # "" 关闭
  wecom_url_env: TEAGENT_WECOM_URL
  events:                        # 不写=默认 [inbox_needs_user, escalation]
    - inbox_needs_user           # PM 提议建仓 / 反问
    - escalation                 # need-human 事件处理后
    # - automerge                # 自动合 PR；默认关
    # - summary                  # 周期总结；默认关
```

```sh
export TEAGENT_WECOM_URL='https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=xxxxxxxx'
./teagent notify-test --config test/teagent.test.yaml   # 自检
# 或：bin/smoke.sh notify-test
```

为什么"只 PM 推"：通知是面向 *人* 的；让多个 agent 各自推会刷屏且分不清责任。架构上 Manager 只把真 notifier 给 PM 的 Deps，其它角色拿到的是 `notify.Noop{}`——即使它们误调 `Send`，也是无声 no-op（不报错也不发）。

通知触发点（绑定到 Gitea 上的 marker，所以幂等不重复）：

| event | 何时触发 | 内容 |
|---|---|---|
| `inbox_needs_user` | PM 在 inbox 评论 *提议建仓* 或 *请求补充信息*，加 `inbox-needs-info` label 时 | issue 链接 + PM 的回复摘要 |
| `escalation` | PM 处理完一条 `need-human` 事件（无论实际改没改 memory）| issue 链接 + 事件 marker + memory 是否更新 + LLM notes |
| `automerge` | PM 自动合并一个 SA approved 的 PR | PR 链接 |
| `summary` | PM 在 `pm-status` sticky issue 追加周期总结后 | 总结 markdown 全文 |

通知只是 *额外通道*——所有内容也在 Gitea 上有完整 trail，通知挂了不影响主流程（`Send` 失败被 log + 吞掉）。

## meta repo: `AI/teagent`

teagent 用一个特殊仓库（默认 `AI/teagent`，配置 `meta_repo:`）兼任三件事：

- **inbox**：用户在这里开 issue 描述新需求；PM 决定 route / 建仓 / 反问
- **长期记忆**：`agents/<name>.md` 是该 agent 的私人 memory，`roles/<role>.md` 是该角色全员共享 memory
- **动态名单**：`managed-repos.yaml` 是 PM 在 `create_repo` 后追加的运行时 managed_repos

布局：

```
AI/teagent/
├── README.md
├── managed-repos.yaml         # repos: ["AI/foo", ...]
├── agents/
│   ├── pm-1.md
│   ├── sa-1.md
│   ├── dev-1.md
│   └── qa-1.md
└── roles/
    ├── pm.md
    ├── sa.md
    ├── dev.md
    └── qa.md
```

**记忆生效时机**：daemon 启动时一次 `BootstrapRefresh`；之后只在 PM 完成 escalation 重写后通过 `Manager.RefreshMemory()` 即时刷新。普通 agent 在每次 LLM 调用时把自己的 memory 拼到 system prompt 前。

**事件触发**：Dev `attempts >= 3` 转 `need-human` 时会在 issue 评论里写 `<!-- teagent-event kind=escalate ... -->`；rework PR 反复 review-failed 写 `kind=rework-escalate`。PM tick 扫到未处理的事件就调 `prompts/pm_memory_update.md` 让 LLM 输出新版 memory，commit 到 meta repo。处理完后在该事件下评论 `<!-- teagent-memory-updated event-cm=<id> -->` 防止重复。

**inbox 安全栅栏**：`pm.auto_create_repo: false`（默认）时，PM 检测到 `create_repo` 动作不会立刻建仓，而是在 inbox 评论 *建仓提议* + 加 `inbox-needs-info` label。用户加 `pm-confirm` label 后 PM 才真正调 Gitea API。

**Stateless**：业务状态全在 Gitea（issue / label / comment）。本地 `state/` 仅存 `run.lock` 与每个 agent 的 cooldown 时间戳。

## 架构

```
teagent run --config config/teagent.yaml
     │
     ├── agent[pm-1]   ─── claude -p ─── tea api  (token: TEAGENT_PM1_TOKEN)
     ├── agent[sa-1]   ─── claude -p ─── tea api  (token: TEAGENT_SA1_TOKEN)
     ├── agent[dev-1]  ─── claude -p ─── git ssh + tea api
     ├── agent[dev-2]  ─── ...
     └── agent[qa-1]   ─── claude -p ─── rainier run
```

### Label 状态机

```
need-analysis ──SA切分──► ready-dev ──Dev认领──► in-dev
                                                    │
                                          PR.label=need-review
                                                    │
                                          SA approve / PM auto-merge
                                                    │
                                  SA promoteMergedPRs：sub-issue 标 done + state=closed

epic 全部 sub-issue 关闭后：
PM 在 target repo 建一条 release-qa issue ──► QA 对 dev 分支跑全量 qa-plan
                                                    │
                                  pass ─► release-qa-passed ─► PM cutRelease
                                  fail ─► QA 开 kind/bug 子任务（need-analysis）
                                          ─► SA / Dev 走标准流 ─► PM 再发一轮
```

启动时 teagent 会在每个 `managed_repo` 自动创建缺失的标签（见 `internal/gitea/labels.go`）。

### Issue body 字段

```
Repo: AI/foo
Branch: main
PR-Repo: AI/foo
Test: rainier            # rainier | local-gpu | none
Devices: pixel6,sm8650
Acceptance:
  - 验收点 1
  - 验收点 2
Attempts: 0
---
<自由文本：上下文、提示、测试步骤>
```

PM 创建 epic 时只需 `Repo:`；SA 切分时把字段补全。`Attempts` 由 Dev 自动维护，>=3 自动转 `need-human`。

## 安装

前置：`go 1.22+`，`git`，`tea`，`claude`（lgsh 环境登录），（可选）`gemini`、`rainier`。

```sh
cd /home/lgsh/4teagent
GOPROXY=off GOFLAGS=-mod=mod go build -o teagent ./cmd/teagent
cp config/teagent.example.yaml config/teagent.yaml
$EDITOR config/teagent.yaml
```

在 Gitea 后台手工创建一次 meta repo（auto_init=true，main 分支），并往里推这些骨架文件：

```
managed-repos.yaml         → "repos: []\n"
agents/{pm,sa,dev,qa}-1.md → "# memory\n\n_(empty)_\n"
roles/{pm,sa,dev,qa}.md    → "# guidelines\n\n_(empty)_\n"
```

也可以让 daemon 第一次跑空时自动放置（缺失的文件被当成空字符串处理；首次 `PutFile` 会创建）。

每个 agent 需要一个独立的 Gitea 用户：到 Gitea 后台为 `agent-pm`、`agent-sa`、`agent-dev1`、`agent-qa` 各发一枚 access token，并把它们注入环境变量。**PM 的 token 需要：AI 组织 owner 权限**（用于 `CreateOrgRepo`、`EditRepo`、`AddCollaborator`、`AddBranchProtection`）；其它 agent 只需要对 managed_repos 的写权限。

```sh
export TEAGENT_PM1_TOKEN=...
export TEAGENT_SA1_TOKEN=...
export TEAGENT_DEV1_TOKEN=...
export TEAGENT_QA1_TOKEN=...
./teagent doctor --config config/teagent.yaml
```

Dev agent 还要一个 SSH key（用于 `git push`）：

```sh
ssh-keygen -t ed25519 -f ~/.ssh/teagent_dev1_ed25519 -N ''
# 把 .pub 内容贴到 agent-dev1 的 Gitea SSH 密钥里
```

## 运行

```sh
# 调试：每个 agent 跑一次 tick 就退出
./teagent run --config config/teagent.yaml --once

# 只跑某个角色（同样跑一次）
./teagent run --config config/teagent.yaml --once --once-role sa

# 守护模式
./teagent run --config config/teagent.yaml
```

systemd user unit (`~/.config/systemd/user/teagent.service`)：

```ini
[Unit]
Description=teagent multi-agent daemon
After=network.target

[Service]
Type=simple
WorkingDirectory=%h/4teagent
EnvironmentFile=%h/4teagent/.env
ExecStart=%h/4teagent/teagent run --config %h/4teagent/config/teagent.yaml
Restart=always
RestartSec=10s

[Install]
WantedBy=default.target
```

```sh
systemctl --user daemon-reload
systemctl --user enable --now teagent.service
journalctl --user -u teagent.service -f
```

## test 环境跑通流程

`test/` 目录是隔离的测试配置入口（区别于生产 `AI/` 组织）：

```
test/
├── teagent.test.yaml       # 5 agents (test-pm/sa/dev1/dev2/qa)，meta_repo=test/teagent
├── .env.test.example       # token 骨架；复制为 .env.test 后填值（已 gitignore）
└── README 见下
bin/smoke.sh                # 一键驱动
```

### 一次性准备

1. 在 Gitea 上创建一个 `test` 组织（与生产 `AI` 组织完全隔离）
2. 创建 5 个用户：`test-pm` `test-sa` `test-dev1` `test-dev2` `test-qa`
3. 把 `test-pm` 加到 `test` 组织的 **Owners team**（用于 CreateOrgRepo / 改属性 / 加协作者）；其它 4 个加 **Members**（默认 Read；当 PM 自动建仓后会加它们为 collaborator）
4. 在 Gitea 后台手工建 `test/teagent` 仓（auto_init=true，main 分支）—— 这是 meta repo
5. 每个用户登录 → Settings → Applications → Generate Token：
   - `test-pm`: `write:organization` + `write:repository` + `write:issue`
   - 其它 4 个：`write:repository` + `write:issue`
6. `cp test/.env.test.example test/.env.test`，把 5 个 token 填进去
7. `source test/.env.test`
8. `bin/smoke.sh doctor` —— 检查全部环境；**Dev agent 的 SSH key 缺失时 doctor 会就地用 `ssh-keygen` 生成在 `test/keys/<name>_ed25519`，并打印 pubkey**。把 pubkey 各自贴到对应 Gitea 用户的 Settings → SSH Keys 即可。再跑一次 doctor 全绿即 OK。
9. `bin/smoke.sh seed` —— 把骨架 `managed-repos.yaml` / `agents/*.md` / `roles/*.md` 推到 meta repo（已存在的文件跳过）

> SSH key 路径解析规则（`internal/config/config.ResolvePath`）：`~` 开头展开 `$HOME`；绝对路径原样；其它相对 *配置文件所在目录*。yaml 里写 `keys/test-dev1_ed25519`，实际位置就是 `test/keys/test-dev1_ed25519`。私钥目录 `/test/keys/` 已加进 `.gitignore`，不会进库。

### e2e smoke：从 inbox 到 QA 通过

```sh
source test/.env.test
bin/smoke.sh inbox            # 模拟用户发一条 "新建 sandbox 仓 + Hello() 函数" 的需求
                              # 输出会给出 inbox issue 编号
bin/smoke.sh pm               # PM tick 一次：发提议评论 + 加 inbox-needs-info label
bin/smoke.sh confirm <num>    # 加 pm-confirm label，模拟用户拍板
bin/smoke.sh pm               # PM tick：建 test/sandbox 仓 + epic + 写 managed-repos.yaml
bin/smoke.sh sa               # SA tick：切分 epic 为 ready-dev 子 issue
bin/smoke.sh dev              # Dev tick：抢任务、改代码、push、开 PR (need-review)
bin/smoke.sh sa               # SA tick：评审 PR（comment 或 approve）
bin/smoke.sh pm               # PM tick：自动 merge SA approved 的 PR
bin/smoke.sh sa               # SA tick：promoteMergedPRs 把 sub-issue 标 done + 关单
bin/smoke.sh pm               # PM tick：检测 epic 全部 sub-issue 关闭 → 建 release-qa issue
bin/smoke.sh qa               # QA tick：拉 dev 分支跑聚合脚本，写回 release-qa-passed / -failed
bin/smoke.sh pm               # PM tick：release-qa-passed → cutRelease；failed 则等新 BUG
bin/smoke.sh status           # 当前 inbox + managed-repos.yaml 快照
```

期间每一步都可独立观察；`logs/$(date +%F).log` 记每个 agent 的轨迹；issue label 是状态机权威源。

### inbox 附件 → docs/requirements/

在 Gitea 网页 UI 给 inbox issue 拖文件（`.md` / `.txt` / `.pdf` / 图片等都行），PM 决定 `create_repo` 时会把这些附件原样归档到新仓的 `docs/requirements/<filename>` 下，作为原始需求文档；epic body 末尾自动列出文件名。文本类附件还会**内嵌进 PM 的 LLM prompt**（每个截 ~8KB），让 PM 在写 epic 时直接抽取里面的 acceptance/接口约定。单个附件 >10MB 跳过；同 issue 上限 50 个。CLI `teagent inbox` 暂不支持本地文件上传——仅 web UI 路径。

### 长跑：让 test 环境连续运行

手动 `pm/sa/dev/qa` 是为了单步调试。要让 daemon 按各 agent 的 `interval` 自驱动，用：

```bash
bin/smoke.sh serve            # 前台运行，输出同时进终端和 test/logs/serve.log；Ctrl-C 停
bin/smoke.sh serve bg         # 后台运行，pid 写到 test/logs/serve.pid
bin/smoke.sh serve status     # 查看后台进程
bin/smoke.sh serve tail       # tail -F test/logs/serve.log
bin/smoke.sh serve stop       # 停止后台进程（先 TERM，10s 后 KILL）
```

supervisor 包了一层：daemon 崩溃后按 1→2→4→…→30s 退避重启；`serve.log` 超过 ~10MB 自动轮转到 `serve.log.1`。如果想换成 systemd user unit，本节脚本可以替代——见上文「systemd user 单元」。

### 测试要点

- **inbox 安全栅栏**：默认 `pm.auto_create_repo: false`，PM 第一次扫到 create_repo 不会真建，先在 inbox 评论提议；`bin/smoke.sh confirm` 加 `pm-confirm` 后第二次 tick 才真建。
- **多 Dev 抢占**：第一次 `bin/smoke.sh dev` 时 `test-dev1` `test-dev2` 都会尝试 assign，靠 Gitea assign 互斥；失败的那个会跳过，再下一轮如果还有 ready-dev issue 就轮到它。
- **memory 升级路径**：故意写一个含糊的 inbox（"优化一下系统"），让 Dev attempts 升到 3 → `need-human` + `kind=escalate` 评论 → 下次 PM tick 调 `pm_memory_update.md` → commit 改 `agents/test-dev1.md` 或 `roles/dev.md`。可用 `bin/smoke.sh status` 看 managed-repos.yaml 之外的 commit。
- **token 泄露检查**：完成后 `git -C repos/* log --all --pretty=full | grep -i token` 应无命中。

## 故障排查

| 现象 | 排查 |
|---|---|
| 启动报 `another teagent is running` | `state/run.lock` 被另一个进程持有，确认无 stale 进程后删除 |
| 某个 agent 一直不动 | 看 `state/cooldown_<agent>`：unix 时间戳；超过它前都跳过。删除文件即可立即重试 |
| `claude is_error` 反复触发 cooldown | 多半 prompt 的 `--json-schema` 与 LLM 输出不匹配；查 `logs/` 里 `claude json decode` 行 |
| Dev agent 没改任何文件 | dev_implement.md 里强调了不要 `git commit`，如果工作树没 dirty 会拒绝提 PR；看 issue body 的 Acceptance 是否清晰 |
| PR review 写不进去 | SA agent token 在该仓没有写权限 → 在 Gitea 设置里把该用户加为协作者 |
| `tea` v0.12 行为差异 | 当前没用 `tea` 写动作；全部走 Gitea REST，token 直接 Authorization header |

## 与 giteabot 的关系

`/data/home/wenjun/giteabot` 是 PR 审核的前身。`prompts/sa_review.md` 直接来自它的 `prompts/review.md`；评论标记沿用 `<!-- ai-pr-bot v1 sha=<sha> -->`，所以 teagent 与 giteabot 短期共存时不会互踩对方评论。迁移完成后可停掉 giteabot 的 cron。

## 目录

```
cmd/teagent/main.go          # 入口
internal/config/             # YAML 加载、校验
internal/agent/              # 4 个角色实现 + Loop / Manager
internal/gitea/              # REST 薄封装、label 工具、字段解析、评论标记
internal/git/workspace.go    # 单 agent 的 clone/branch/commit/push
internal/llm/                # claude/gemini exec + envelope + cooldown
internal/rainier/runner.go   # rainier CLI 包装
internal/log/                # 日切日志
prompts/                     # 5 份 prompt
config/teagent.example.yaml
state/, repos/, logs/        # 运行时；.gitignore
```
