package turns

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/alma/server-go/ai/jsjson"
)

// The search without ripgrep finds what ripgrep finds.
func TestGrepWithoutRg(t *testing.T) {
	root := t.TempDir()
	for name, text := range map[string]string{
		"a.txt": "one\nneedle here\nthree\nfour\nfive\nsix\nNEEDLE\n", "src/b.go": "package b\n\nfunc needle() {\n}\n", "src/deep/c.ts": "needle",
		".hidden": "needle", ".git-not/x": "needle", "bin.dat": "\x00needle", "skip/d.txt": "needle\n", ".gitignore": "skip/\n", "crlf.txt": "needle\r\nx\r\n",
		"-dash.txt": "--pre=sh needle\n",
	} {
		f := filepath.Join(root, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(f), 0o700)
		if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w := &nativeWorkspace{root: root}
	type search func(context.Context, *jsjson.Object) (any, error)
	run := func(s search, in *jsjson.Object) string {
		v, err := s(context.Background(), in)
		if err != nil {
			t.Fatalf("%s: %v", jsjson.MarshalString(in), err)
		}
		o := v.(*jsjson.Object)
		var lines []string
		for _, k := range []string{"files", "counts"} {
			x, _ := o.Get(k)
			l, _ := x.([]any)
			for _, e := range l {
				lines = append(lines, strings.ReplaceAll(jsjson.MarshalString(e), `\\`, "/"))
			}
		}
		lines = append(lines, strings.Split(strings.ReplaceAll(filepath.ToSlash(o.GetString("rawOutput")), "\r", ""), "\n")...)
		slices.Sort(lines)
		return strings.Join(slices.DeleteFunc(lines, func(s string) bool { return s == "" }), "\n")
	}
	_, noRg := exec.LookPath("rg")
	repo := false
	check := func() {
		for _, c := range []struct {
			in   *jsjson.Object
			want string // where there is no rg to compare with
		}{
			{jsjson.Obj("pattern", "needle"), "src/b.go"},
			{jsjson.Obj("pattern", "needle", "-i", true, "output_mode", "count"), `"count":2`},
			{jsjson.Obj("pattern", "needle", "output_mode", "content"), "./src/b.go:3:func needle() {"},
			{jsjson.Obj("pattern", "needle", "output_mode", "content", "-C", 1.0), "./a.txt-3-three"},
			{jsjson.Obj("pattern", "^needle", "output_mode", "content", "path", "a.txt"), "2:needle here"},
			{jsjson.Obj("pattern", "needle$", "output_mode", "content", "glob", "*.{ts,txt}"), "./src/deep/c.ts:1:needle"},
			{jsjson.Obj("pattern", "needle", "glob", "src/**/*.ts"), "c.ts"},
			{jsjson.Obj("pattern", "needle", "glob", "!*.txt"), "src/b.go"},
			{jsjson.Obj("pattern", "needle", "type", "go"), "src/b.go"},
			{jsjson.Obj("pattern", `b\n\nfunc`, "multiline", true), "src/b.go"},
			{jsjson.Obj("pattern", "--pre=sh"), "-dash.txt"},
		} {
			got := run(w.grepWithoutRg, c.in)
			if !strings.Contains(got, c.want) {
				t.Errorf("%s:\n%s", jsjson.MarshalString(c.in), got)
			}
			if strings.Contains(got, "hidden") || strings.Contains(got, "bin.dat") || repo && strings.Contains(got, "skip") {
				t.Errorf("%s has what rg leaves out:\n%s", jsjson.MarshalString(c.in), got)
			}
			// CRLF: rg's $ is before \n only.
			if noRg == nil && !strings.Contains(c.in.GetString("pattern"), "$") {
				if rg := run(w.grep, c.in); rg != got {
					t.Errorf("%s:\nwithout rg\n%s\nrg\n%s", jsjson.MarshalString(c.in), got, rg)
				}
			}
		}
	}
	check()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err == nil {
		repo = true
		check()
	} else {
		t.Logf("no git: %s", out)
	}
	if _, err := w.grepWithoutRg(context.Background(), jsjson.Obj("pattern", "(")); err == nil {
		t.Error("a bad pattern is an error")
	}
	if s := run(w.grepWithoutRg, jsjson.Obj("pattern", ".", "output_mode", "content", "head_limit", 2.0)); strings.Count(s, "\n") != 1 {
		t.Errorf("head_limit: %s", s)
	}
}

func TestLocalToolsSearchWithoutRg(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("needle\n"), 0o600)
	t.Setenv("PATH", t.TempDir())
	v, err := (&LocalTools{Root: root}).Run(context.Background(), "Grep", jsjson.Obj("pattern", "needle"))
	if err != nil || !strings.Contains(jsjson.MarshalString(v), "a.txt") {
		t.Fatalf("%v %v", v, err)
	}
}
