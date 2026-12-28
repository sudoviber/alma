package turns

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/ai/jsjson"
)

// Most computers have no ripgrep, and Alma does not bring one: a turn's Grep
// goes to Node then, which LocalTools has not. This is its search without rg,
// with rg's rules (no hidden, ignored or binary files) and rg's output.

const localGrepMaxFile = 16 << 20

// localGrepTypes are the --type names worth knowing; any other is an extension.
var localGrepTypes = map[string][]string{
	"js": {"js", "jsx", "mjs", "cjs", "vue"}, "ts": {"ts", "tsx", "mts", "cts"}, "py": {"py", "pyi"}, "python": {"py", "pyi"},
	"rust": {"rs"}, "ruby": {"rb"}, "markdown": {"md", "markdown", "mdx"}, "md": {"md", "markdown", "mdx"}, "yaml": {"yaml", "yml"},
	"c": {"c", "h"}, "cpp": {"cpp", "cc", "cxx", "hpp", "hh", "h"}, "sh": {"sh", "bash", "zsh"}, "html": {"html", "htm"},
	"kotlin": {"kt", "kts"}, "csharp": {"cs"}, "cs": {"cs"}, "objc": {"m", "h"},
}

func (w *nativeWorkspace) grepWithoutRg(ctx context.Context, in *jsjson.Object) (any, error) {
	fail := func(msg string) (any, error) { return nil, &nativeToolError{Msg: msg} }
	pattern := in.GetString("pattern")
	if pattern == "" {
		return fail("pattern is required")
	}
	flags := "(?m)"
	if v, _ := in.Get("-i"); v == true {
		flags = "(?mi)"
	}
	re, err := regexp.Compile(flags + pattern)
	if err != nil {
		return fail(err.Error())
	}
	mode := in.GetString("output_mode")
	switch mode {
	case "":
		mode = "files_with_matches"
	case "files_with_matches", "count", "content":
	default:
		return fail("output_mode is files_with_matches, content or count")
	}
	target := in.GetString("path")
	if target == "" {
		target = "."
	}
	root, err := w.resolve(target)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(root)
	if err != nil {
		return fail(`Path "` + target + `" does not exist.`)
	}
	number := func(k string) int { n, _, _ := intField(in, k); return max(n, 0) }
	limit, before, after := number("head_limit"), number("-B"), number("-A")
	if n := number("-C"); n > 0 {
		before, after = max(before, n), max(after, n)
	}
	multiline, _ := in.Get("multiline")

	cwd, files, single := root, []string{filepath.Base(root)}, true
	if st.IsDir() {
		single = false
		if files, err = localGrepFiles(ctx, root, in.GetString("glob"), in.GetString("type")); err != nil {
			return fail(err.Error())
		}
	} else {
		cwd = filepath.Dir(root)
	}

	var out bytes.Buffer
	found, counts := []any{}, []any{}
	lines, truncated := 0, false
	full := func() bool { return limit > 0 && lines >= limit || out.Len() > grepMaxBytes }
	for _, rel := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if full() {
			truncated = true
			break
		}
		file := filepath.Join(cwd, filepath.FromSlash(rel))
		if st, err := os.Lstat(file); err != nil || !single && !st.Mode().IsRegular() || st.Size() > localGrepMaxFile {
			continue
		}
		b, err := os.ReadFile(file)
		if err != nil || bytes.IndexByte(b[:min(len(b), 8192)], 0) >= 0 {
			continue
		}
		text := strings.Split(strings.TrimSuffix(strings.ToValidUTF8(string(b), "\uFFFD"), "\n"), "\n")
		hit := make([]bool, len(text))
		n := 0
		if multiline == true {
			all := strings.Join(text, "\n")
			for _, m := range re.FindAllStringIndex(all, -1) {
				first := strings.Count(all[:m[0]], "\n")
				n++
				for i := first; i <= first+strings.Count(all[m[0]:m[1]], "\n") && i < len(hit); i++ {
					hit[i] = true
				}
			}
		} else {
			for i, l := range text {
				if re.MatchString(strings.TrimSuffix(l, "\r")) {
					hit[i], n = true, n+1
				}
			}
		}
		if n == 0 {
			continue
		}
		shown := w.rel(file)
		switch mode {
		case "files_with_matches":
			found, lines = append(found, shown), lines+1
			continue
		case "count":
			counts, lines = append(counts, jsjson.Obj("file", shown, "count", float64(n))), lines+1
			continue
		}
		name := "./" + rel
		last := -1
		for i := range text {
			show := hit[i]
			for j := max(0, i-after); !show && j <= min(len(hit)-1, i+before); j++ {
				show = hit[j]
			}
			if !show {
				continue
			}
			if full() {
				truncated = true
				break
			}
			if before+after > 0 && (last >= 0 && i > last+1 || last < 0 && out.Len() > 0) {
				out.WriteString("--\n")
			}
			last = i
			sep := "-"
			if hit[i] {
				sep = ":"
			}
			if !single {
				out.WriteString(name + sep)
			}
			fmt.Fprintf(&out, "%d%s%s\n", i+1, sep, strings.TrimSuffix(text[i], "\r"))
			lines++
		}
	}
	res := jsjson.Obj("cwd", w.rel(cwd), "pattern", pattern, "mode", mode)
	switch mode {
	case "files_with_matches":
		res.Set("files", found)
	case "count":
		res.Set("counts", counts)
	default:
		kept, cut := grepCut(out.Bytes(), limit)
		truncated = truncated || cut
		res.Set("rawOutput", string(kept))
	}
	if truncated {
		res.Set("truncated", true)
	}
	return res, nil
}

// localGrepFiles are the files of a search in root, slash paths from it: what
// git does not ignore in a repository, else every file but the hidden ones.
func localGrepFiles(ctx context.Context, root, glob, kind string) ([]string, error) {
	var want *regexp.Regexp
	glob, not := strings.CutPrefix(glob, "!")
	if glob != "" {
		var err error
		if want, err = localGrepGlob(glob); err != nil {
			return nil, err
		}
	}
	exts := localGrepTypes[kind]
	if kind != "" && exts == nil {
		exts = []string{kind}
	}
	var out []string
	add := func(rel string) {
		for _, seg := range strings.Split(rel, "/") {
			if strings.HasPrefix(seg, ".") {
				return
			}
		}
		if want != nil && want.MatchString(rel) == not {
			return
		}
		if exts != nil && !slices.Contains(exts, strings.TrimPrefix(path.Ext(rel), ".")) {
			return
		}
		out = append(out, rel)
	}
	gctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	// A repository's config names a program for fsmonitor; it is not run.
	cmd := exec.CommandContext(gctx, "git", "-c", "core.fsmonitor=false", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = root
	if b, err := cmd.Output(); err == nil {
		for _, rel := range strings.Split(string(b), "\x00") {
			if rel != "" {
				add(rel)
			}
		}
	} else {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if p != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules") {
					return fs.SkipDir
				}
				return nil
			}
			if rel, err := filepath.Rel(root, p); err == nil {
				add(filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// localGrepGlob is --glob: one without a slash is about the name, at any depth.
func localGrepGlob(glob string) (*regexp.Regexp, error) {
	g := strings.TrimPrefix(glob, "/")
	var b strings.Builder
	b.WriteString("^")
	if !strings.Contains(glob, "/") {
		b.WriteString("(?:.*/)?")
	}
	deep := 0
	for i := 0; i < len(g); i++ {
		switch c := g[i]; {
		case strings.HasPrefix(g[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(g[i:], "**"):
			b.WriteString(".*")
			i++
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '{':
			b.WriteString("(?:")
			deep++
		case c == '}' && deep > 0:
			b.WriteString(")")
			deep--
		case c == ',' && deep > 0:
			b.WriteString("|")
		case c == '[' && strings.IndexByte(g[i:], ']') > 1:
			end := i + strings.IndexByte(g[i:], ']')
			class := strings.ReplaceAll(g[i+1:end], `\`, `\\`)
			if class[0] == '!' {
				class = "^" + class[1:]
			}
			b.WriteString("[" + class + "]")
			i = end
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
