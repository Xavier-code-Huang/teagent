package gitea

// Workflow labels — auto-created in each managed repo.
var WorkflowLabels = []CreateLabelReq{
	{Name: "need-analysis", Color: "#ededed", Description: "Top-level issue waiting for SA to split"},
	{Name: "ready-dev", Color: "#1d76db", Description: "Sub-task ready for Dev"},
	{Name: "blocked", Color: "#ededed", Description: "Sub-task waiting for dependencies (Depends: #N) to close"},
	{Name: "in-dev", Color: "#0e8a16", Description: "Dev is working on it"},
	{Name: "need-review", Color: "#fbca04", Description: "PR waiting for SA review"},
	{Name: "review-failed", Color: "#b60205", Description: "SA rejected the PR; Dev needs to rework"},
	{Name: "done", Color: "#cccccc", Description: "Closed/finished"},
	{Name: "need-human", Color: "#d93f0b", Description: "Escalated for human attention"},
	{Name: "need-redesign", Color: "#a371f7", Description: "Dev cannot implement spec; SA must rewrite DESIGN.md before Dev retries"},
	{Name: "confirm", Color: "#b60205", Description: "User confirmation gate (PM 建仓 / SA 切分前)"},
	{Name: "qa-env-setup", Color: "#5319e7", Description: "QA must produce a docker test environment for this sub-task"},
	{Name: "release-qa", Color: "#5319e7", Description: "PM-gated batch QA against dev branch before release"},
	{Name: "release-qa-passed", Color: "#0e8a16", Description: "Batch QA passed; PM may cut release"},
	{Name: "release-qa-failed", Color: "#b60205", Description: "Batch QA failed; QA filed BUG sub-issues"},
	{Name: "kind/bug", Color: "#d73a4a", Description: "Bug filed by QA after batch QA failure"},
	{Name: "env-ready", Color: "#0e8a16", Description: "QA env-setup output ready; PM will land it into meta repo envs/"},
	{Name: "pm-status", Color: "#bfdadc", Description: "Sticky PM summary issue"},
	{Name: "kind/readme", Color: "#c5def5", Description: "PM directly edits README.md on dev branch (skip SA split)"},
	{Name: "teagent-managed", Color: "#c5def5", Description: "Issue managed by teagent"},
	{Name: "role:pm", Color: "#bfd4f2", Description: ""},
	{Name: "role:sa", Color: "#bfd4f2", Description: ""},
	{Name: "role:dev", Color: "#bfd4f2", Description: ""},
	{Name: "role:qa", Color: "#bfd4f2", Description: ""},
}

// EnsureLabels creates any missing workflow labels and returns name->id map.
func (c *Client) EnsureLabels(repo string) (map[string]int64, error) {
	existing, err := c.ListLabels(repo)
	if err != nil {
		return nil, err
	}
	have := map[string]Label{}
	for _, l := range existing {
		have[l.Name] = l
	}
	out := map[string]int64{}
	for _, want := range WorkflowLabels {
		if l, ok := have[want.Name]; ok {
			out[l.Name] = l.ID
			continue
		}
		nl, err := c.CreateLabel(repo, want)
		if err != nil {
			// Don't fail hard on a single label; some repos may restrict label create.
			continue
		}
		out[nl.Name] = nl.ID
	}
	return out, nil
}

// LabelIDByName loads a single label id (no create).
func (c *Client) LabelIDByName(repo, name string) (int64, bool, error) {
	ls, err := c.ListLabels(repo)
	if err != nil {
		return 0, false, err
	}
	for _, l := range ls {
		if l.Name == name {
			return l.ID, true, nil
		}
	}
	return 0, false, nil
}

// HasLabel checks if an issue carries the named label.
func (i *Issue) HasLabel(name string) bool {
	for _, l := range i.Labels {
		if l.Name == name {
			return true
		}
	}
	return false
}

// LabelNames returns all label names on an issue.
func (i *Issue) LabelNames() []string {
	out := make([]string, 0, len(i.Labels))
	for _, l := range i.Labels {
		out = append(out, l.Name)
	}
	return out
}
