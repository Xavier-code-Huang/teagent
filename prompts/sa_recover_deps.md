# 系统分析师 — 恢复丢失的 Depends 行

issue #{{ISSUE_NUM}} 在 `{{REPO}}` 里被标了 `blocked`，但 body 里**没有** `Depends: #N, ...` 这一行。这是 split 第二轮 EditIssue 静默失败留下的不可逆状态——`unblockReady` 解析不到 Depends，永远不会翻 `ready-dev`。你的任务是基于上下文重建依赖列表，把它写回 body。

{{ENVIRONMENT}}

## 输入

- 父 epic：`#{{EPIC_NUM}}`
- 父 epic body（含 acceptance / DESIGN 提示）：

```
{{EPIC_BODY}}
```

- 本 issue 标题：{{TITLE}}
- 本 issue body：

```
{{BODY}}
```

- 本 issue 的 `covers:` 字段（DESIGN.md 段 ID）：`{{COVERS}}`

- 兄弟子任务（同 `Split from #{{EPIC_NUM}}`，按编号升序，每条一行 `#N <title> covers=... state=open|closed`）：

```
{{SIBLINGS}}
```

如有 DESIGN.md，可以读：

```
tea f view --repo {{REPO}} -b dev DESIGN.md 2>/dev/null
```

## 任务

判定本 issue 在「实现先后顺序」上**实际**依赖哪几条兄弟 issue：

- 先看 covers / 标题：本 issue 要落的 DESIGN section（如 `ui-add-to-playlist`）通常依赖更底层的 module section（如 `module-source-registry`、`module-channel-playlist`）。**只**列出那些"接口/数据/能力被本 issue 直接消费"的兄弟，不要把所有兄弟一股脑塞进去。
- 当一条候选兄弟 state=closed 时仍然算依赖（这是好事，把它列上后，外层 `unblockReady` 看到全 closed 就直接 unblock）。
- 当兄弟跟本 issue 完全没有先后关系（独立模块），不要列。
- 如果你判断不出来（信息不足、推断不可靠），返回 `deps=[]` + 解释。外层会保持 blocked + 加 `need-human` 等人工补。

## 输出

严格 JSON，不带 markdown 围栏：

```json
{
  "deps": [57, 58],
  "reason": "本 issue covers ui-add-to-playlist + module-source-deletion-cascade，依赖 #57 source-registry 提供 SourceRegistry 接口、#58 channel-playlist 提供 ChannelPlaylistStore 接口。其余兄弟（settings UI / channel tab UI）与本 issue 不在前置链上。"
}
```

`deps` 为整数数组（issue 号），可以为空。`reason` 一句话足以。
