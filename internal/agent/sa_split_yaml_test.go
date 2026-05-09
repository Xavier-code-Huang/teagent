package agent

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Sanity-check the YAML schema for sa_split output. Specifically: multi-line
// CJK strings via `|` block scalars (the whole point of switching off inline
// JSON) must round-trip into splitOutput cleanly.
func TestSplitOutput_YAMLBlockScalar(t *testing.T) {
	const doc = `
sub_issues:
  - title: 加法题目生成器
    kind: feature
    repo: AI/foo
    branch: dev
    test: local-gpu
    env_spec: ""
    devices: []
    covers:
      - addition-question-generator
    acceptance:
      - 在 com.foo.AdditionGenerator 里实现 generate(count) -> List<Question>
      - |
        加数 / 被加数范围 [1, 50]，
        结果 ≤ 100；多行也不需要转义
      - 单测覆盖边界值
    body: |
      在 app/src/main/java/com/foo/ 下新增 AdditionGenerator.kt。
      关键实现点：
      - 范围控制保证不出现负数
      - generate(count) 复用同一 seed 输出确定性序列
    branch_slug: addition-question-generator
    depends_on: []
  - title: 第二个子任务
    kind: feature
    repo: AI/foo
    branch: dev
    test: local-gpu
    covers:
      - second-section
    acceptance:
      - 接口签名匹配 DESIGN
    body: 单行 body 也行
    branch_slug: second-task
    depends_on:
      - 0
epic_comment: |
  已确认 AI/foo CI 已切实接入 gradle。
  本次切成 2 条 feature 子任务，#1 依赖 #0。
`
	var out splitOutput
	if err := yaml.Unmarshal([]byte(doc), &out); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if len(out.SubIssues) != 2 {
		t.Fatalf("want 2 sub_issues, got %d", len(out.SubIssues))
	}
	first := out.SubIssues[0]
	if first.Title != "加法题目生成器" {
		t.Errorf("title CJK lost: %q", first.Title)
	}
	if len(first.Acceptance) != 3 {
		t.Errorf("acceptance items want 3, got %d", len(first.Acceptance))
	}
	// The second acceptance item is a block scalar with embedded newline.
	if !strings.Contains(first.Acceptance[1], "结果 ≤ 100") {
		t.Errorf("block-scalar acceptance lost CJK: %q", first.Acceptance[1])
	}
	if !strings.Contains(first.Acceptance[1], "\n") {
		t.Errorf("block-scalar acceptance lost newline: %q", first.Acceptance[1])
	}
	if !strings.Contains(first.Body, "AdditionGenerator.kt") {
		t.Errorf("body lost content: %q", first.Body)
	}
	if !strings.Contains(first.Body, "范围控制") {
		t.Errorf("body lost CJK: %q", first.Body)
	}
	if first.BranchSlug != "addition-question-generator" {
		t.Errorf("branch_slug: got %q", first.BranchSlug)
	}
	second := out.SubIssues[1]
	if len(second.DependsOn) != 1 || second.DependsOn[0] != 0 {
		t.Errorf("depends_on parse: got %v", second.DependsOn)
	}
	if !strings.Contains(out.EpicComment, "本次切成 2 条 feature 子任务") {
		t.Errorf("epic_comment lost CJK: %q", out.EpicComment)
	}
}

// Regression: title with `:` (conventional-commit prefix `fix(scope): subject`)
// MUST be quoted; sentinel-pulse 23:50 broke because the LLM emitted bare
// title with a colon, which YAML parsed as a nested mapping. With quotes the
// title round-trips intact.
func TestSplitOutput_TitleWithColonQuoted(t *testing.T) {
	const doc = `
sub_issues:
  - title: "fix(websocket-hub): snapshot 帧含 6 个服务的最近 60 点"
    kind: "feature"
    repo: "test/sentinel-pulse"
    branch: "dev"
    test: "local-gpu"
    env_spec: ""
    devices: []
    covers: ["websocket-hub"]
    acceptance:
      - "WS 客户端鉴权升级成功后立即收到一帧 type=snapshot"
    body: |
      具体改 backend/gateway 里的 hub.go ...
    branch_slug: "ws-snapshot-six-services"
    depends_on: []
epic_comment: "切了 1 条 fix"
`
	var out splitOutput
	if err := yaml.Unmarshal([]byte(doc), &out); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if len(out.SubIssues) != 1 {
		t.Fatalf("want 1 sub_issue, got %d", len(out.SubIssues))
	}
	got := out.SubIssues[0].Title
	want := "fix(websocket-hub): snapshot 帧含 6 个服务的最近 60 点"
	if got != want {
		t.Fatalf("title:\n want: %q\n got:  %q", want, got)
	}
}

// Regression: bare `title: fix(scope): subject` MUST fail with a useful error
// (we don't silently truncate). This is the actual sentinel-pulse 23:50 reproducer.
func TestSplitOutput_BareTitleColonFails(t *testing.T) {
	const doc = `
sub_issues:
  - title: fix(websocket-hub): snapshot 帧含 6 个服务
    kind: feature
`
	var out splitOutput
	err := yaml.Unmarshal([]byte(doc), &out)
	if err == nil {
		t.Fatalf("expected YAML error on bare title with colon, got nil; out=%+v", out)
	}
}

// Regression: make sure inline list-of-string acceptance also still works,
// for cases where the LLM picks the compact form.
func TestSplitOutput_InlineAcceptance(t *testing.T) {
	const doc = `
sub_issues:
  - title: 简单任务
    kind: feature
    repo: AI/foo
    branch: dev
    test: local-gpu
    covers: [foo]
    acceptance: ["验收点 1", "验收点 2"]
    body: "单行 body"
    branch_slug: simple-task
    depends_on: []
epic_comment: 一句话
`
	var out splitOutput
	if err := yaml.Unmarshal([]byte(doc), &out); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if got := out.SubIssues[0].Acceptance; len(got) != 2 || got[0] != "验收点 1" {
		t.Errorf("inline acceptance: got %v", got)
	}
}
