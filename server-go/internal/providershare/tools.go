package providershare

import (
	"encoding/json"
	"strings"
)

// toolServer is the MCP server name the agent sees; toolPrefix what its
// tools are called there.
const (
	toolServer = "project" // not "workspace": Claude Code keeps that name for itself, and leaves such a server out without a word
	toolPrefix = "mcp__" + toolServer + "__"
)

// toolDefs are the tools the agent gets in place of its own. They run on the
// guest's computer (executor.go).
var toolDefs = json.RawMessage(`[
{"name":"Read","description":"Read a text file or an image. Relative paths start at the project folder. Returns up to 2000 lines; use offset (the first line, from 1) and limit for the rest. Read a file before you change it.","inputSchema":{"type":"object","properties":{"file_path":{"type":"string"},"offset":{"type":"integer","minimum":1},"limit":{"type":"integer","minimum":1}},"required":["file_path"]},"annotations":{"readOnlyHint":true}},
{"name":"Write","description":"Write a file, replacing what is there. An existing file must have been read first. Prefer Edit for a change to an existing file.","inputSchema":{"type":"object","properties":{"file_path":{"type":"string"},"content":{"type":"string"}},"required":["file_path","content"]}},
{"name":"Edit","description":"Replace exact text in a file that has been read. old_string must match the file and be unique, unless replace_all is set.","inputSchema":{"type":"object","properties":{"file_path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"},"replace_all":{"type":"boolean"}},"required":["file_path","old_string","new_string"]}},
{"name":"Bash","description":"Run a shell command in the project folder. Each command starts there; a cd does not carry over to the next one. timeout_ms defaults to 120000 and is at most 600000. For something that keeps running, such as a dev server, set run_in_background and read it with BashOutput.","inputSchema":{"type":"object","properties":{"command":{"type":"string"},"description":{"type":"string","description":"What the command does, in a few words"},"timeout_ms":{"type":"integer","minimum":1,"maximum":600000},"run_in_background":{"type":"boolean"}},"required":["command"]}},
{"name":"BashOutput","description":"Read the output of a background command. Waits up to timeout ms (30000 by default) for it to finish; block=false returns at once.","inputSchema":{"type":"object","properties":{"bash_id":{"type":"string"},"block":{"type":"boolean"},"timeout":{"type":"integer","minimum":0,"maximum":600000}},"required":["bash_id"]},"annotations":{"readOnlyHint":true}},
{"name":"KillShell","description":"Stop a background command.","inputSchema":{"type":"object","properties":{"shell_id":{"type":"string"}},"required":["shell_id"]}},
{"name":"Glob","description":"Find files by name, for example **/*.go.","inputSchema":{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string","description":"The folder to look in; the project folder by default"}},"required":["pattern"]},"annotations":{"readOnlyHint":true}},
{"name":"Grep","description":"Search file contents with ripgrep.","inputSchema":{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string"},"glob":{"type":"string"},"type":{"type":"string"},"output_mode":{"type":"string","enum":["files_with_matches","content","count"]},"-i":{"type":"boolean"},"-A":{"type":"integer"},"-B":{"type":"integer"},"-C":{"type":"integer"},"multiline":{"type":"boolean"},"head_limit":{"type":"integer"}},"required":["pattern"]},"annotations":{"readOnlyHint":true}}
]`)

// toolList is toolDefs as tools/list gives them: always in the prompt (the
// agent has no ToolSearch to find a deferred one with), and with results the
// agent takes whole. One it finds too long is saved to a file on this
// computer, which the guest's Read cannot open.
func toolList() []any {
	var defs []map[string]any
	if err := json.Unmarshal(toolDefs, &defs); err != nil {
		panic(err)
	}
	out := make([]any, len(defs))
	for i, d := range defs {
		out[i] = wholeTool(d)
	}
	return out
}

func wholeTool(d map[string]any) map[string]any {
	meta, _ := d["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	meta["anthropic/alwaysLoad"], meta["anthropic/maxResultSizeChars"] = true, 500000
	d["_meta"] = meta
	return d
}

func isTool(name string) bool {
	switch name {
	case "Read", "Write", "Edit", "Bash", "BashOutput", "KillShell", "Glob", "Grep":
		return true
	}
	return false
}

// toolCard is how a call is shown and asked about, as Claude Code's own
// adapter shows its built-in tools.
type toolCard struct {
	Title, Kind string
	Locations   []any
	Content     []any
}

func cardOf(name string, args map[string]any) toolCard {
	str := func(k string) string { s, _ := args[k].(string); return s }
	file := str("file_path")
	c := toolCard{Title: name, Kind: "other"}
	if file != "" {
		c.Locations = []any{map[string]any{"path": file}}
	}
	withFile := func(verb string) string { return strings.TrimSpace(verb + " " + file) }
	switch name {
	case "Read":
		c.Title, c.Kind = withFile("Read"), "read"
	case "Write":
		c.Title, c.Kind = withFile("Write"), "edit"
		if file != "" {
			c.Content = []any{map[string]any{"type": "diff", "path": file, "oldText": nil, "newText": str("content")}}
		}
	case "Edit":
		c.Title, c.Kind = withFile("Edit"), "edit"
		if file != "" {
			c.Content = []any{map[string]any{"type": "diff", "path": file, "oldText": str("old_string"), "newText": str("new_string")}}
		}
	case "Bash":
		c.Kind = "execute"
		if cmd := str("command"); cmd != "" {
			c.Title = cmd
		}
	case "BashOutput", "KillShell":
		c.Kind = "execute"
	case "Glob", "Grep":
		c.Title, c.Kind = strings.TrimSpace(name+" "+str("pattern")), "search"
	}
	return c
}
