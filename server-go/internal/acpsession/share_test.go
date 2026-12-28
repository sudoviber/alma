package acpsession

import (
	"os"
	"slices"
	"testing"
)

func TestASharedClaudeCodeStartsTheBridge(t *testing.T) {
	exe, _ := os.Executable()
	l := DefaultHost().ResolveAcpLaunch(ShareCommand, []string{"/x/joined/1.json"})
	if l.Command != exe || !slices.Equal(l.Args, []string{ShareBridge, "/x/joined/1.json"}) {
		t.Fatalf("%+v", l)
	}
	if !IsClaudeCodeAcp(l.Command, l.Args) || !IsClaudeCodeAcp(ShareCommand, nil) {
		t.Fatal("not taken for a Claude Code")
	}
}
