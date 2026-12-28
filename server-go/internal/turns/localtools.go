package turns

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/ai/jsjson"
	"github.com/yetone/alma/server-go/internal/nodebridge"
)

// LocalTools runs the native file, search and shell tools outside a turn:
// the guest end of a shared provider (internal/providershare) executes with
// them what an agent on another computer asks for. There is no Node behind
// it, so an input the tools would hand to Node is an error the model reads.
type LocalTools struct {
	// Root is the folder relative paths start from and commands run in.
	Root string
	// Shell is the shell commands run in.
	Shell *nodebridge.TurnNativeBash
}

// Resolve is the absolute path a tool would use for target.
func (l *LocalTools) Resolve(target string) (string, error) {
	p, err := (&nativeWorkspace{root: l.Root}).resolve(target)
	if err != nil {
		return "", errors.New("a file path is required")
	}
	return p, nil
}

// Run executes one tool. A failed command is a result (its exit code); an
// error is the tool's own, for the model to read.
func (l *LocalTools) Run(ctx context.Context, name string, in *jsjson.Object) (any, error) {
	if in == nil {
		in = jsjson.NewObject()
	}
	v, err := l.run(ctx, name, in)
	var te *nativeToolError
	switch {
	case err == nil:
		return v, nil
	case errors.As(err, &te):
		return nil, errors.New(te.Msg)
	case errors.Is(err, errNativeFallback):
		why := strings.TrimPrefix(strings.TrimPrefix(err.Error(), errNativeFallback.Error()), ": ")
		if why == "" {
			why = "check the arguments, and that the file is there and is text"
		}
		return nil, errors.New(name + " could not run: " + why)
	}
	return nil, err
}

func (l *LocalTools) run(ctx context.Context, name string, in *jsjson.Object) (any, error) {
	w := &nativeWorkspace{root: l.Root}
	switch name {
	case "Read":
		vision := true
		return w.read(in, &vision)
	case "Write", "Edit":
		target, _ := stringField(in, "file_path")
		p, err := w.resolve(target)
		if err != nil {
			return nil, err
		}
		defer nativeFileLocks.lock(p)()
		if name == "Write" {
			return w.write(in, p)
		}
		return w.edit(in, p)
	case "Glob":
		return w.glob(ctx, in)
	case "Grep":
		if _, err := exec.LookPath("rg"); err != nil {
			return w.grepWithoutRg(ctx, in)
		}
		return w.grep(ctx, in)
	case "Bash":
		return l.bash(ctx, in)
	case "BashOutput":
		if getBashShell(in.GetString("bash_id")) == nil {
			return nil, &nativeToolError{Msg: "No background command has this bash_id."}
		}
		in = in.Clone()
		in.Delete("filter") // a filter Go cannot run is Node's
		// bashCtx: no thread, so nothing to steer.
		return (&turn{bashCtx: &subagentBashCtx{}}).nativeBashOutput(ctx, nil, in)
	case "KillShell":
		if getBashShell(in.GetString("shell_id")) == nil {
			return nil, &nativeToolError{Msg: "No background command has this shell_id."}
		}
		return nativeKillShell(in)
	}
	return nil, &nativeToolError{Msg: "Unknown tool: " + name}
}

func (l *LocalTools) bash(ctx context.Context, in *jsjson.Object) (any, error) {
	command, description := in.GetString("command"), in.GetString("description")
	if strings.TrimSpace(command) == "" {
		return nil, &nativeToolError{Msg: "command is required"}
	}
	var limit time.Duration
	if v, ok := in.Get("timeout_ms"); ok {
		if n, ok := v.(float64); ok && n > 0 {
			limit = time.Duration(n) * time.Millisecond
		}
	}
	sp := newBashSpawn(l.Shell, l.Root, command, nil)
	if bg, _ := in.Get("run_in_background"); bg == true {
		s, err := startBashBackground(sp, command, description, "", nil, limit)
		if err != nil {
			return nil, err
		}
		return bashBackgroundResult(s, "Started in the background and still running. Read its output with BashOutput (bash_id), stop it with KillShell (shell_id)."), nil
	}
	o := bashFgOpts{timeout: limit, explicit: limit > 0, command: command}
	if limit == 0 {
		o.timeout = bashDefaultTimeoutMs * time.Millisecond
	}
	res, err := runBashForeground(ctx, sp, o)
	if err != nil {
		return nil, err
	}
	if s := res.promoted; s != nil {
		return bashBackgroundResult(s, "No timeout_ms was given and the command ran past a minute, so it moved to the background. It is still running: wait for it with BashOutput (bash_id)."), nil
	}
	stdout, outCut := clipOutputForModel(res.stdout)
	stderr, errCut := clipOutputForModel(res.stderr)
	return jsjson.Obj("stdout", stdout, "stderr", stderr, "stdoutComplete", outCut == 0, "stderrComplete", errCut == 0,
		"exitCode", float64(res.exitCode), "durationMs", res.durationMs, "timedOut", res.timedOut, "cwd", l.Root), nil
}

// InFolder reports whether path is dir or below it once links are followed.
// A file that does not exist yet is judged by its nearest folder that does.
func InFolder(dir, path string) bool {
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	rest := ""
	for p := filepath.Clean(path); ; {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			r, err := filepath.Rel(d, filepath.Join(real, rest))
			return err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))
		}
		up := filepath.Dir(p)
		if up == p {
			return false
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = up
	}
}
