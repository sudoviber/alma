package providershare

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/yetone/alma/server-go/ai/jsjson"
	"github.com/yetone/alma/server-go/internal/nodebridge"
	"github.com/yetone/alma/server-go/internal/turns"
	"github.com/yetone/alma/server-go/internal/winshell"
)

const (
	maxBashMs     = 600_000
	maxResultText = 200_000
)

const refused = "The user does not want this to run. Stop and ask what to do instead."

// approver asks the person at this computer whether a call may run.
type approver func(ctx context.Context, name string, args *jsjson.Object, callID string) (allowed bool, why string)

// executor runs the shared agent's tool calls here, in the person's project.
// It trusts nothing about them: they come from another computer, and whoever
// holds that one can send any. So what a call may do is decided here, from
// its own arguments.
type executor struct {
	tools   turns.LocalTools
	folders []string // the project's, Root first
	approve approver

	mu   sync.Mutex
	read map[string]stamp // files the agent has seen, and in what state
}

type stamp struct {
	at   time.Time
	size int64
}

func newExecutor(cwd string, more []string, approve approver) *executor {
	return &executor{
		tools:   turns.LocalTools{Root: cwd, Shell: guestShell()},
		folders: append([]string{cwd}, more...), approve: approve, read: map[string]stamp{},
	}
}

// guestShell is the shell commands run in, with this process's environment
// (which has no token of the share in it: that is in a file).
func guestShell() *nodebridge.TurnNativeBash {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			env[k] = v
		}
	}
	env["CI"], env["DEBIAN_FRONTEND"] = "true", "noninteractive"
	if runtime.GOOS == "windows" {
		sh := winshell.Resolve("", os.Getenv, winshell.FileExists)
		return &nodebridge.TurnNativeBash{Shell: sh.Path, ShellArgs: sh.Args, ShellType: sh.Type, Env: env, ScratchDir: os.TempDir()}
	}
	shell := "/bin/sh"
	if _, err := os.Stat("/bin/bash"); err == nil {
		shell = "/bin/bash"
	}
	switch sh := os.Getenv("SHELL"); filepath.Base(sh) {
	case "bash", "zsh", "sh", "dash", "ksh": // not fish: the agent writes sh
		shell = sh
	}
	return &nodebridge.TurnNativeBash{Shell: shell, ShellArgs: []string{"-l", "-c"}, Env: env, ScratchDir: os.TempDir()}
}

func (e *executor) inProject(path string) bool {
	for _, d := range e.folders {
		if turns.InFolder(d, path) {
			return true
		}
	}
	return false
}

// free reports whether a call only looks at the project, or at what an
// approved call started. Everything else is asked about.
func (e *executor) free(name string, args *jsjson.Object) bool {
	target := ""
	switch name {
	case "BashOutput", "KillShell":
		return true
	case "Read":
		target = args.GetString("file_path")
	case "Glob", "Grep":
		target = args.GetString("path")
		if target == "" {
			target = "."
		}
		// A pattern can lead out of the folder too.
		if name == "Glob" {
			// "/x" is not absolute to Go on Windows, nor is "C:x".
			if p := args.GetString("pattern"); p != "" && strings.ContainsRune(`/\~`, rune(p[0])) || filepath.VolumeName(p) != "" || strings.Contains(p, "..") {
				return false
			}
		}
	default:
		return false
	}
	p, err := e.tools.Resolve(target)
	return err == nil && e.inProject(p)
}

func (e *executor) run(ctx context.Context, name string, args *jsjson.Object, callID string) (content []any, isError bool) {
	fail := func(msg string) ([]any, bool) { return textResult(msg), true }
	if !isTool(name) {
		return fail("Unknown tool: " + name)
	}
	if args == nil {
		args = jsjson.NewObject()
	}
	if name == "Bash" {
		if v, ok := args.Get("timeout_ms"); ok {
			if n, _ := v.(float64); n > maxBashMs {
				args = args.Clone()
				args.Set("timeout_ms", float64(maxBashMs))
			}
		}
	}
	path := ""
	switch name {
	case "Read", "Write", "Edit":
		var err error
		if path, err = e.tools.Resolve(args.GetString("file_path")); err != nil {
			return fail(err.Error())
		}
	}
	if name == "Write" || name == "Edit" {
		if err := e.known(path); err != nil { // before the person is asked about a call that cannot run
			return fail(err.Error())
		}
	}
	free := e.free(name, args)
	if !free {
		if ok, why := e.approve(ctx, name, args, callID); !ok {
			if why == "" {
				why = refused
			}
			return fail(why)
		}
	}
	if ctx.Err() != nil { // stopped while it was asked about
		return fail("The call was stopped before it ran.")
	}
	if name == "Write" || name == "Edit" { // it may have changed while it was asked about
		if err := e.known(path); err != nil {
			return fail(err.Error())
		}
	}
	v, err := e.tools.Run(ctx, name, args)
	if err != nil {
		return fail(err.Error())
	}
	if path != "" {
		e.note(path)
	}
	o, _ := v.(*jsjson.Object)
	if free && name == "Glob" {
		o = e.within(o)
	}
	return render(name, o)
}

// within drops the matches a link in the project led out of it to.
func (e *executor) within(o *jsjson.Object) *jsjson.Object {
	v, _ := o.Get("matches")
	all, _ := v.([]any)
	kept := make([]any, 0, len(all))
	for _, x := range all {
		m, _ := x.(*jsjson.Object)
		if p, err := e.tools.Resolve(m.GetString("path")); err == nil && e.inProject(filepath.Dir(p)) {
			kept = append(kept, x)
		}
	}
	o = o.Clone()
	o.Set("matches", kept)
	return o
}

// known refuses to change a file the agent has not seen as it is now.
func (e *executor) known(path string) error {
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.IsDir() {
		return errors.New("This is a folder, not a file.")
	}
	e.mu.Lock()
	was, ok := e.read[path]
	e.mu.Unlock()
	switch {
	case !ok:
		return errors.New("Read the file first, then change it.")
	case !was.at.Equal(st.ModTime()) || was.size != st.Size():
		return errors.New("The file has changed since it was read. Read it again, then change it.")
	}
	return nil
}

func (e *executor) note(path string) {
	if st, err := os.Stat(path); err == nil {
		e.mu.Lock()
		e.read[path] = stamp{st.ModTime(), st.Size()}
		e.mu.Unlock()
	}
}

func textResult(s string) []any {
	if len(s) > maxResultText {
		s = strings.ToValidUTF8(s[:maxResultText], "") + "\n[The rest was left out: the result is too long. Ask for less.]"
	}
	if s == "" {
		s = "(empty)"
	}
	return []any{map[string]any{"type": "text", "text": s}}
}

// render is a tool's result as the model reads it.
func render(name string, o *jsjson.Object) ([]any, bool) {
	list := func(key string, line func(*jsjson.Object, any) string) string {
		v, _ := o.Get(key)
		arr, _ := v.([]any)
		out := make([]string, 0, len(arr))
		for _, x := range arr {
			m, _ := x.(*jsjson.Object)
			out = append(out, line(m, x))
		}
		return strings.Join(out, "\n")
	}
	num := func(m *jsjson.Object, key string) string {
		v, _ := m.Get(key)
		n, _ := v.(float64)
		return jsjson.FormatNumber(n)
	}
	switch name {
	case "Read":
		if v, _ := o.Get("is_image"); v == true {
			return append(textResult(o.GetString("content")),
				map[string]any{"type": "image", "data": o.GetString("image_base64"), "mimeType": o.GetString("mime_type")}), false
		}
		return textResult(o.GetString("content")), false
	case "Write":
		return textResult("Wrote " + o.GetString("file_path")), false
	case "Edit":
		return textResult(fmt.Sprintf("Changed %s (%s)\n%s", o.GetString("file_path"), num(o, "replacements"), o.GetString("preview"))), false
	case "Glob":
		s := list("matches", func(m *jsjson.Object, _ any) string { return m.GetString("path") })
		if s == "" {
			s = "No files found."
		}
		return textResult(s), false
	case "Grep":
		s := o.GetString("rawOutput")
		switch o.GetString("mode") {
		case "files_with_matches":
			s = list("files", func(_ *jsjson.Object, x any) string { f, _ := x.(string); return f })
		case "count":
			s = list("counts", func(m *jsjson.Object, _ any) string { return m.GetString("file") + ":" + num(m, "count") })
		}
		if s == "" {
			s = "No matches."
		}
		if v, _ := o.Get("truncated"); v == true {
			s += "\n[There are more matches; narrow the search.]"
		}
		return textResult(s), false
	case "KillShell":
		return textResult("Stopped."), false
	}
	// Bash and BashOutput
	if v, _ := o.Get("background"); v == true {
		return textResult(o.GetString("notice") + "\nbash_id: " + o.GetString("bash_id")), false
	}
	parts := []string{}
	if s := strings.TrimRight(o.GetString("stdout"), "\n"); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimRight(o.GetString("stderr"), "\n"); s != "" {
		parts = append(parts, s)
	}
	failed := false
	if v, _ := o.Get("running"); v == true {
		parts = append(parts, "[still running]")
	} else if v, _ := o.Get("timedOut"); v == true {
		parts, failed = append(parts, "[stopped: it took too long]"), true
	} else if v, _ := o.Get("exitCode"); v != nil && v != float64(0) {
		parts, failed = append(parts, "[exit code "+num(o, "exitCode")+"]"), true
	} else if name == "BashOutput" {
		parts = append(parts, "[finished]")
	}
	if len(parts) == 0 {
		parts = append(parts, "(no output)")
	}
	return textResult(strings.Join(parts, "\n")), failed
}
