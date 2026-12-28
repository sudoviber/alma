package providershare

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/turns"
)

const (
	maxInstruction  = 128 << 10
	maxInstructions = 512 << 10
)

func gatherFacts(ctx context.Context, cwd string, more []string, shell string) Facts {
	f := Facts{Cwd: cwd, Folders: more, Platform: platformName(), Shell: shell, Date: time.Now().Format(time.DateOnly), Instructions: instructions(cwd)}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	git := func(args ...string) (string, bool) {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", cwd}, args...)...).Output()
		return strings.TrimSpace(string(out)), err == nil
	}
	if s, ok := git("rev-parse", "--is-inside-work-tree"); ok && s == "true" {
		f.Git = true
		f.Branch, _ = git("branch", "--show-current")
	}
	return f
}

// instructions are the project's instruction files, from the outermost folder
// to cwd, as Claude Code reads them. The person's own (~/.claude/CLAUDE.md)
// are not sent: they are about them, not about the project.
func instructions(cwd string) []Instruction {
	home, _ := os.UserHomeDir()
	var dirs []string
	for d := filepath.Clean(cwd); d != home; d = filepath.Dir(d) {
		dirs = append(dirs, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	slices.Reverse(dirs)
	out, total := []Instruction{}, 0
	root := ""
	add := func(file string) string {
		// A link out of the folder (CLAUDE.md -> ~/.ssh/id_rsa in a repository
		// somebody else made) would send that file.
		if st, err := os.Stat(file); err != nil || !st.Mode().IsRegular() || !turns.InFolder(root, file) {
			return ""
		}
		b, err := os.ReadFile(file)
		text := strings.TrimSpace(strings.ToValidUTF8(string(b), ""))
		if err != nil || text == "" || len(text) > maxInstruction || total+len(text) > maxInstructions {
			return ""
		}
		total += len(text)
		out = append(out, Instruction{Path: file, Text: text})
		return text
	}
	for _, d := range dirs {
		root = d
		own := add(filepath.Join(d, "CLAUDE.md"))
		own += add(filepath.Join(d, ".claude", "CLAUDE.md"))
		own += add(filepath.Join(d, "CLAUDE.local.md"))
		if own == "" || strings.Contains(own, "@AGENTS.md") {
			add(filepath.Join(d, "AGENTS.md"))
		}
	}
	return out
}
