package app

import (
	"slices"
	"testing"

	"github.com/yetone/alma/desktop-native/internal/api"
)

// A skill the ACP agent lists among its commands is not listed again as
// Alma's; one that only shares its name with a command still is.
func TestCmpSlashSkillListedOnce(t *testing.T) {
	a, ts := liveApp()
	a.cmpInit()
	ts.data.Model = "claude:opus"
	a.threads[0].Model = "claude:opus"
	a.cmp.models = []api.CmpModel{
		{ProviderID: "claude", ProviderType: "acp", ID: "opus", Name: "Opus"},
		{ProviderID: "p", ProviderType: "openai", ID: "m", Name: "M"},
	}
	a.tk.acp = map[string]*tkACPList{"t1\x00claude": {cmds: []api.TkACPCommand{
		{Name: "cua-driver", Description: "Drive a native GUI app (user)"},
		{Name: "docx", Description: "Word documents (claude.ai sync)"},
		{Name: "$sora", Description: "Make videos"},
		{Name: "deep-research", Description: "Fan-out web searches"},
		{Name: "notes", Description: "Notes of a release (user)"},
		{Name: "bare", Description: "(user)"},
	}}}
	a.cmp.skillList = []api.SKSkill{
		{ID: "1", Name: "cua-driver", Description: "Drive a native\n  GUI app", Enabled: true},
		{ID: "2", Name: "docx", Description: "Word documents", Enabled: true},
		{ID: "3", Name: "sora", Description: "Make videos", Enabled: true},
		{ID: "4", Name: "deep-research", Description: "Use when the prompt needs sources", Enabled: true},
		{ID: "5", Name: "notes", Description: "Notes", Enabled: true},
		{ID: "6", Name: "bare", Enabled: true},
		{ID: "7", Name: "browser", Description: "Browse the web", Enabled: true},
	}
	list := func(search string) (got []string) {
		for _, it := range a.cmpSlashRefresh("t1", "/"+search).items {
			if it.kind != cmpSlashBuiltIn {
				got = append(got, it.label)
			}
		}
		return got
	}
	for search, want := range map[string][]string{
		"": {"/cua-driver", "/docx", "/$sora", "/deep-research", "/notes", "/bare",
			"/skills:deep-research", "/skills:notes", "/skills:bare", "/skills:browser"},
		"cua":  {"/cua-driver"},
		"deep": {"/deep-research", "/skills:deep-research"},
		// The agent's row does not match these: the skill's is the only one.
		"skills:cua": {"/skills:cua-driver"},
		"cuadriver":  {"/skills:cua-driver"},
	} {
		if got := list(search); !slices.Equal(got, want) {
			t.Errorf("/%s lists %q, want %q", search, got, want)
		}
	}

	// Another provider's model has no agent to list them.
	ts.data.Model, a.threads[0].Model = "p:m", "p:m"
	a.cmpSlashRefresh("t1", "")
	if got, want := list("cua"), []string{"/skills:cua-driver"}; !slices.Equal(got, want) {
		t.Errorf("without an agent /cua lists %q, want %q", got, want)
	}
}
