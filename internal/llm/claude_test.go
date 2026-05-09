package llm

import "testing"

func TestExtractJSON(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "bare object",
			in:   `{"a":1}`,
			want: `{"a":1}`,
		},
		{
			name: "json fence",
			in:   "prose\n```json\n{\"a\":1}\n```\nmore",
			want: `{"a":1}`,
		},
		{
			name: "bare fence",
			in:   "```\n{\"a\":1}\n```",
			want: `{"a":1}`,
		},
		{
			// Regression: claude returned narrative containing a bash code
			// block ahead of (or instead of) the JSON. Previously the
			// generic fence match grabbed "bash\necho ..." → unmarshal
			// failed on character 'b'.
			name: "bash fence in prose, json after",
			in: "推荐写法：\n" +
				"```bash\n" +
				"echo \"sdk.dir=/opt/tools\" > local.properties\n" +
				"```\n" +
				"返回：\n" +
				"```json\n" +
				"{\"action\":\"edit\",\"new_readme\":\"# x\"}\n" +
				"```\n",
			want: `{"action":"edit","new_readme":"# x"}`,
		},
		{
			// Same shape but no json fence — fall through to brace slice.
			name: "bash fence in prose, json bare",
			in: "推荐：\n```bash\necho hi\n```\n" +
				`{"action":"edit","new_readme":"# x"}`,
			want: `{"action":"edit","new_readme":"# x"}`,
		},
		{
			name: "object with leading prose",
			in:   "Here is the result:\n{\"k\":\"v\"}",
			want: `{"k":"v"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractJSON(tc.in)
			if got != tc.want {
				t.Fatalf("extractJSON\nin:   %q\nwant: %q\ngot:  %q", tc.in, tc.want, got)
			}
		})
	}
}
