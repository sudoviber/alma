package providershare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coder/websocket"
	"github.com/yetone/alma/server-go/ai/acp"
	"github.com/yetone/alma/server-go/ai/jsjson"
)

// The messages between the two computers, JSON-RPC over a link:
//
//	guest → owner
//	  start  {facts, system, resume, model}   opens or resumes the chat; answers {sessionId, configOptions}
//	  prompt {prompt}                         one turn; answers {stopReason, usage}
//	  config {id, value}                      model or effort; answers {configOptions}
//	  stop                                    (notification) stops the turn
//	owner → guest
//	  update  {update}                        (notification) what the agent says and does
//	  tool    {id, server, name, args, call}  run a tool, of an MCP server when one is named; answers {content, isError}
//	  cancel  {id}                            (notification) stop that tool
//	  ask     {...}                           the agent's question to the person
const (
	msgStart  = "start"
	msgPrompt = "prompt"
	msgConfig = "config"
	msgStop   = "stop"
	msgUpdate = "update"
	msgTool   = "tool"
	msgCancel = "cancel"
	msgAsk    = "ask"
)

// Facts is what the agent is told about the guest's project. The agent
// itself runs in an empty folder and could only describe the wrong computer.
type Facts struct {
	Cwd      string   `json:"cwd"`
	Folders  []string `json:"folders,omitempty"`
	Platform string   `json:"platform"`
	Shell    string   `json:"shell"`
	Git      bool     `json:"git"`
	Branch   string   `json:"branch,omitempty"`
	Date     string   `json:"date"`
	// Instructions are the project's CLAUDE.md and the like, in full.
	Instructions []Instruction `json:"instructions,omitempty"`
	// Missing are the person's MCP servers that did not start.
	Missing []string `json:"missing,omitempty"`
}

// Instruction is one instruction file.
type Instruction struct {
	Path string `json:"path"`
	Text string `json:"text"`
}

type startParams struct {
	Facts  Facts  `json:"facts"`
	System string `json:"system"`
	Resume string `json:"resume"`
	Model  string `json:"model"`
	// Servers are the guest's MCP servers. They stay on his computer.
	Servers []Server `json:"servers,omitempty"`
}

// Launch is how the owner's Alma starts Claude Code for itself.
type Launch struct {
	Command string
	Args    []string
	Env     map[string]string // over this process's own
}

// session is one chat of one guest: an agent process and its tools.
type session struct {
	h      *Host
	member string
	link   *link
	peer   *acp.Connection
	mcp    *mcpEndpoint

	mu       sync.Mutex
	agent    *acp.AgentProcess
	conn     *acp.Connection
	id       string // the agent's session id
	dir      string
	cwd      string // the guest's
	toolSeq  int
	starting bool
	prompts  int    // under way
	resuming string // the chat it goes on with
	closed   bool
	cards    map[string]string // tool call id → tool
}

func (h *Host) newSession(memberID string) *session {
	s := &session{h: h, member: memberID, link: newLink(), cards: map[string]string{}}
	s.peer = acp.NewConnection(s.link, s.link, s.onRequest, s.onNote)
	return s
}

func (s *session) grant() (member, error) {
	m, ok := s.h.store.member(s.member)
	switch {
	case !ok:
		return m, errors.New("this share has been taken back")
	case m.Paused:
		return m, errors.New("this share is paused by its owner")
	}
	return m, nil
}

var errOff = errors.New("the owner has turned off the Claude Code of this share")

// allowed is grant, and whether the owner still has the provider on.
func (s *session) allowed(ctx context.Context) (member, error) {
	m, err := s.grant()
	if err != nil {
		return m, err
	}
	err = s.h.cfg.Provider(ctx, m.ProviderID)
	if errors.Is(err, ErrProviderOff) || errors.Is(err, ErrNoProvider) {
		err = errOff
		go s.close(closeTakenBack, err.Error())
	}
	return m, err
}

func (s *session) onNote(_ context.Context, method string, _ any) error {
	if method == msgStop {
		s.mu.Lock()
		conn, id := s.conn, s.id
		s.mu.Unlock()
		if conn != nil {
			return conn.SendNotification("session/cancel", jsjson.Obj("sessionId", id))
		}
	}
	return nil
}

func (s *session) onRequest(ctx context.Context, method string, params any) (any, error) {
	m, err := s.allowed(ctx)
	if err != nil {
		return nil, plain(err)
	}
	var out any
	switch method {
	case msgStart:
		var p startParams
		if err := into(params, &p); err != nil {
			return nil, acp.InvalidParams(nil, "")
		}
		out, err = s.start(ctx, m, p)
	case msgPrompt:
		var p struct {
			Prompt []map[string]any `json:"prompt"`
		}
		if err := into(params, &p); err != nil {
			return nil, acp.InvalidParams(nil, "")
		}
		out, err = s.prompt(ctx, p.Prompt)
	case msgConfig:
		var p struct{ ID, Value string }
		if err := into(params, &p); err != nil {
			return nil, acp.InvalidParams(nil, "")
		}
		out, err = s.config(ctx, m, p.ID, p.Value)
	default:
		return nil, acp.MethodNotFound(method)
	}
	if err != nil {
		text := s.scrub(errorText(err))
		if home := s.h.cfg.Home; home != "" {
			text = strings.ReplaceAll(text, home, "~")
		}
		return nil, plain(errors.New(text))
	}
	return out, nil
}

func into(v any, to any) error {
	b, err := jsjson.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, to)
}

func errorText(err error) string {
	var re *acp.RequestError
	if errors.As(err, &re) {
		return re.Detail()
	}
	return err.Error()
}

// plain is an error the other end shows as it is.
func plain(err error) error { return &acp.RequestError{Code: -32000, Message: err.Error()} }

// scrub takes the chat's folder on this computer out of what the guest gets
// to read. Not the home folder: the guest's may have the same name.
func (s *session) scrub(text string) string {
	s.mu.Lock()
	dir, cwd := s.dir, s.cwd
	s.mu.Unlock()
	if dir != "" {
		for _, d := range []string{filepath.Join(dir, "w"), dir} {
			if real, err := filepath.EvalSymlinks(d); err == nil && real != d {
				text = strings.ReplaceAll(text, jsonInner(real), jsonInner(cwd))
			}
			text = strings.ReplaceAll(text, jsonInner(d), jsonInner(cwd))
		}
	}
	return text
}

// jsonInner is a path as it stands inside a JSON string (Windows' backslashes).
func jsonInner(p string) string {
	b, _ := json.Marshal(p)
	return string(b[1 : len(b)-1])
}

func (s *session) start(ctx context.Context, m member, p startParams) (any, error) {
	s.mu.Lock()
	if s.starting || s.prompts > 0 || s.closed {
		s.mu.Unlock()
		return nil, errors.New("this chat is busy")
	}
	// The guest's Alma may open its chat again, with other MCP servers.
	agent, old := s.agent, s.mcp
	s.agent, s.conn, s.mcp, s.id, s.cards = nil, nil, nil, "", map[string]string{}
	s.starting, s.cwd = true, p.Facts.Cwd
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.starting = false; s.mu.Unlock() }()
	if agent != nil {
		s.h.cfg.Dispose(agent)
	}
	if old != nil {
		old.close()
	}
	if len(m.Models) == 0 {
		return nil, errors.New("this share offers no model")
	}
	if p.Model == "" || !m.allows(p.Model) {
		p.Model = m.Models[0].ID
	}

	// The folder and the config folder of a chat stay the same for its life:
	// the agent finds its transcript by them.
	rel := filepath.Join(s.member, randomID())
	if p.Resume != "" {
		var saved savedSession
		var ok bool
		s.h.store.view(func(st *state) { saved, ok = st.Sessions[p.Resume] })
		if !ok || saved.Member != s.member {
			return nil, errNoSession
		}
		if !s.h.claimResume(p.Resume, s) {
			return nil, errors.New("this chat is still open in another window")
		}
		rel = saved.Dir
	}
	dir := filepath.Join(s.h.store.dir, "s", rel)
	work := filepath.Join(dir, "w")
	if err := os.MkdirAll(work, 0o700); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.dir = dir
	s.mu.Unlock()

	launch, err := s.h.cfg.Launch(ctx, m.ProviderID)
	if err != nil {
		return nil, err
	}
	profile, err := guestProfile(filepath.Join(dir, "c"), launch.Env["CLAUDE_CONFIG_DIR"], s.h.cfg.Home, time.Now())
	if err != nil {
		return nil, err
	}
	env := maps.Clone(launch.Env)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, profile)
	maps.Copy(env, agentEnv)

	servers, err := guestTools(p.Servers)
	if err != nil {
		return nil, err
	}
	mcp, err := startMCP(s.callTool, servers)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.mcp = mcp
	s.mu.Unlock()
	proc, err := acp.SpawnProcess(launch.Command, launch.Args, work, acp.MergeEnv(os.Environ(), env), io.Discard)
	if err != nil {
		return nil, fmt.Errorf("Claude Code could not start on the computer that shares it: %w", err)
	}
	conn := acp.NewConnection(proc.Stdout, proc.Stdin, s.onAgentRequest, s.onAgentNote)
	s.mu.Lock()
	s.agent, s.conn = proc, conn
	gone := s.closed
	s.mu.Unlock()
	if gone { // closed meanwhile: close may not have seen the process
		mcp.close()
		s.h.cfg.Dispose(proc)
		return nil, errLinkClosed
	}
	go func() {
		<-conn.Done()
		s.mu.Lock()
		current := s.conn == conn
		s.mu.Unlock()
		if !current { // opened again since
			return
		}
		s.close(websocket.StatusCode(closeAgentGone), "Claude Code ended")
	}()

	sctx, cancel := context.WithTimeout(ctx, 3*time.Minute) // npx may have to fetch the adapter
	defer cancel()
	if _, err := conn.SendRequest(sctx, "initialize", jsjson.Obj("protocolVersion", 1, "clientCapabilities",
		jsjson.Obj("fs", jsjson.Obj("readTextFile", false, "writeTextFile", false), "terminal", false,
			"elicitation", jsjson.Obj("form", jsjson.NewObject())))); err != nil {
		return nil, err
	}
	req := s.sessionParams(m, p, work, mcp)
	method := "session/new"
	if p.Resume != "" {
		method = "session/resume"
		req.Set("sessionId", p.Resume)
	}
	v, err := conn.SendRequest(sctx, method, req)
	if err != nil {
		if p.Resume != "" {
			log.Printf("[provider-share] resume: %v", errorText(err))
			return nil, errNoSession
		}
		return nil, err
	}
	resp, _ := v.(*jsjson.Object)
	id := p.Resume
	if id == "" {
		if id = resp.GetString("sessionId"); id == "" {
			return nil, errors.New("Claude Code opened no session")
		}
	}
	s.mu.Lock()
	s.id = id
	s.mu.Unlock()
	if err := s.h.saveSession(id, savedSession{Member: s.member, Dir: rel, UsedAt: time.Now()}); err != nil {
		return nil, err
	}
	// Whatever model the owner's Claude Code would start with, this chat
	// starts with a shared one.
	v, err = conn.SendRequest(sctx, "session/set_config_option", jsjson.Obj("sessionId", id, "configId", "model", "value", p.Model))
	if err != nil {
		return nil, err
	}
	resp, _ = v.(*jsjson.Object)
	// The first turn without tools would be answered as if there were no
	// project at all.
	select {
	case <-mcp.listed:
	case <-time.After(time.Minute):
		return nil, errors.New("Claude Code did not connect to the project's tools")
	case <-sctx.Done():
		return nil, sctx.Err()
	}
	select { // the guest's servers are no reason to give the chat up
	case <-mcp.all:
	case <-time.After(20 * time.Second):
		log.Printf("[provider-share] Claude Code has not asked every MCP server for its tools")
	case <-sctx.Done():
	}
	opts, _ := resp.Get("configOptions")
	return jsjson.Obj("sessionId", id, "configOptions", sharedOptions(opts, m)), nil
}

var errNoSession = errors.New("the computer that shares this no longer has this chat")

// agentEnv is set over the owner's environment.
var agentEnv = map[string]string{
	// "@path" in a message would put that file of this computer in it.
	"CLAUDE_CODE_DISABLE_ATTACHMENTS": "1",
	"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1",
	"CLAUDE_CODE_DISABLE_CRON":        "1",
	// The tools must be there before the first turn, and a call may take as
	// long as the person takes to answer.
	"MCP_TIMEOUT":                       "120000",
	"MCP_CONNECTION_NONBLOCKING":        "0",
	"MCP_TOOL_TIMEOUT":                  "86400000",
	"CLAUDE_CODE_MCP_TOOL_IDLE_TIMEOUT": "0",
	"MAX_MCP_OUTPUT_TOKENS":             "200000",
	"ENABLE_TOOL_SEARCH":                "false",
	"DISABLE_AUTOUPDATER":               "1",
}

// agentTools are Claude Code's own tools a guest's chat keeps: none of them
// reaches a file, a process or the network of this computer. WebFetch would
// fetch from it, and Agent could start one with the others.
var agentTools = []any{"AskUserQuestion", "WebSearch", "TodoWrite", "TaskCreate", "TaskGet", "TaskUpdate", "TaskList"}

// sessionParams is session/new's params, every one of them ours.
func (s *session) sessionParams(m member, p startParams, work string, mcp *mcpEndpoint) *jsjson.Object {
	auth := []any{jsjson.Obj("name", "Authorization", "value", "Bearer "+mcp.token)}
	servers := []any{jsjson.Obj("type", "http", "name", toolServer, "url", mcp.url+toolServer, "headers", auth)}
	for _, x := range p.Servers {
		servers = append(servers, jsjson.Obj("type", "http", "name", x.Name, "url", mcp.url+x.Name, "headers", auth))
	}
	models := make([]any, len(m.Models))
	for i, x := range m.Models {
		models[i] = x.ID
	}
	return jsjson.Obj(
		"cwd", work,
		"mcpServers", servers,
		"_meta", jsjson.Obj(
			"systemPrompt", jsjson.Obj("append", p.note()+"\n\n"+p.System),
			"claudeCode", jsjson.Obj("options", jsjson.Obj(
				"tools", agentTools,
				"disallowedTools", []any{"Bash", "BashOutput", "KillShell", "Read", "Write", "Edit", "MultiEdit", "NotebookEdit",
					"Glob", "Grep", "LS", "PowerShell", "WebFetch", "Agent", "Task", "Skill", "EnterWorktree", "ExitWorktree"},
				"settingSources", []any{},
				"strictMcpConfig", true,
				"settings", jsjson.Obj(
					"permissions", jsjson.Obj("deny", []any{"Read(//**)", "Edit(//**)"}),
					"availableModels", models,
					"disableAllHooks", true,
					"disableClaudeAiConnectors", true,
					"disableRemoteControl", true,
					"disableSkillShellExecution", true,
					"autoMemoryEnabled", false,
				),
			)),
		),
	)
}

// note is the part of the system prompt that says where the work is.
func (p startParams) note() string {
	f := p.Facts
	var b strings.Builder
	b.WriteString("# Where you work\n\nThe project is on another computer than the one you run on. " +
		"The tools of the " + toolServer + " server (" + toolPrefix + "Read, Write, Edit, Bash, BashOutput, KillShell, Glob, Grep) work there, " +
		"and they are your only way to its files and shell. Where other instructions say Read, Bash and so on, use them.\n\n" +
		"The working directory, platform and git status given to you elsewhere belong to the computer you run on: ignore them. The project's are:\n")
	fmt.Fprintf(&b, "- Project folder: %s\n", f.Cwd)
	for _, d := range f.Folders {
		fmt.Fprintf(&b, "- Also part of the project: %s\n", d)
	}
	fmt.Fprintf(&b, "- Platform: %s\n- Shell: %s\n- Today's date there: %s\n", f.Platform, f.Shell, f.Date)
	if f.Git {
		b.WriteString("- It is a git repository")
		if f.Branch != "" {
			b.WriteString(", on branch " + f.Branch)
		}
		b.WriteString("\n")
	}
	if len(p.Servers) > 0 {
		b.WriteString("\nThe other MCP servers you have (")
		for i, x := range p.Servers {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(x.Name)
		}
		b.WriteString(") run on the project's computer too: a path given to them is one there.\n")
	}
	if len(f.Missing) > 0 {
		fmt.Fprintf(&b, "\nThese MCP servers of the user did not start, so you do not have them. Say so if they are needed: %q\n", f.Missing)
	}
	if len(f.Instructions) > 0 {
		b.WriteString("\n# The project's instructions\n\nThey override the defaults; follow them.\n")
		for _, i := range f.Instructions {
			fmt.Fprintf(&b, "\nContents of %s:\n\n%s\n", i.Path, i.Text)
		}
	}
	return b.String()
}

func (s *session) prompt(ctx context.Context, blocks []map[string]any) (any, error) {
	clean, err := guestPrompt(blocks)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	conn, id := s.conn, s.id
	if conn == nil || id == "" || s.closed {
		s.mu.Unlock()
		return nil, errors.New("this chat has not started")
	}
	if s.prompts >= maxPrompts {
		s.mu.Unlock()
		return nil, errors.New("this chat still has messages to answer; wait for them")
	}
	s.prompts++
	s.mu.Unlock()
	v, err := conn.SendRequest(ctx, "session/prompt", jsjson.Obj("sessionId", id, "prompt", clean))
	s.mu.Lock()
	s.prompts--
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	resp, _ := v.(*jsjson.Object)
	out := jsjson.Obj("stopReason", resp.GetString("stopReason"))
	if u, ok := resp.Get("usage"); ok {
		out.Set("usage", u)
		var t struct{ InputTokens, OutputTokens, CachedWriteTokens int64 }
		if into(u, &t) == nil {
			if err := s.h.store.addUsage(s.member, Usage{t.InputTokens + t.CachedWriteTokens, t.OutputTokens}, time.Now()); err != nil {
				log.Printf("[provider-share] usage: %v", err)
			}
		}
	}
	return out, nil
}

// maxPrompts is how many messages of a chat may be under way: Alma sends the
// next one while the agent still ends the last.
const maxPrompts = 3

func blank(r rune) bool { return unicode.IsSpace(r) || r == 0x200b || r == 0xfeff }

// guestPrompt keeps the text and pictures of a message. A slash command of
// Claude Code's acts on the computer it runs on (/logout, /mcp), so only
// /compact is one; any other is plain text to the model.
func guestPrompt(blocks []map[string]any) ([]any, error) {
	out := []any{}
	for _, b := range blocks {
		switch b["type"] {
		case "text":
			t, _ := b["text"].(string)
			// In every block: Claude Code looks for a command in the last.
			if lead := strings.TrimLeftFunc(t, blank); strings.HasPrefix(lead, "/") {
				if cmd, _, _ := strings.Cut(lead, " "); strings.TrimSpace(cmd) != "/compact" {
					t = "The user wrote: " + t
				}
			}
			out = append(out, jsjson.Obj("type", "text", "text", t))
		case "image":
			data, _ := b["data"].(string)
			mime, _ := b["mimeType"].(string)
			if data == "" || !strings.HasPrefix(mime, "image/") {
				return nil, errors.New("a picture in the message could not be read")
			}
			out = append(out, jsjson.Obj("type", "image", "data", data, "mimeType", mime))
		case "resource_link":
			uri, _ := b["uri"].(string)
			out = append(out, jsjson.Obj("type", "text", "text", "[File: "+strings.TrimPrefix(uri, "file://")+"]"))
		case "resource":
			r, _ := b["resource"].(map[string]any)
			uri, _ := r["uri"].(string)
			text, _ := r["text"].(string)
			out = append(out, jsjson.Obj("type", "text", "text", "Contents of "+strings.TrimPrefix(uri, "file://")+":\n"+text))
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the message is empty")
	}
	return out, nil
}

func (s *session) config(ctx context.Context, m member, id, value string) (any, error) {
	switch id {
	case "model":
		if !m.allows(value) {
			return nil, fmt.Errorf("the model %q is not shared with you", value)
		}
	case "effort":
	default:
		return nil, errors.New("this setting belongs to the owner of the share")
	}
	s.mu.Lock()
	conn, sid := s.conn, s.id
	s.mu.Unlock()
	if conn == nil || sid == "" {
		return nil, errors.New("this chat has not started")
	}
	v, err := conn.SendRequest(ctx, "session/set_config_option", jsjson.Obj("sessionId", sid, "configId", id, "value", value))
	if err != nil {
		return nil, err
	}
	resp, _ := v.(*jsjson.Object)
	opts, _ := resp.Get("configOptions")
	return jsjson.Obj("configOptions", sharedOptions(opts, m)), nil
}

// sharedOptions is the agent's config options as a guest sees them: the
// models shared with him, and the effort.
func sharedOptions(v any, m member) []any {
	out := []any{}
	list, _ := v.([]any)
	for _, x := range list {
		o, _ := x.(*jsjson.Object)
		switch o.GetString("id") {
		case "effort":
			out = append(out, o)
		case "model":
			o = o.Clone()
			choices := []any{}
			all, _ := o.Get("options")
			arr, _ := all.([]any)
			for _, c := range arr {
				if c, ok := c.(*jsjson.Object); ok && m.allows(c.GetString("value")) {
					choices = append(choices, c)
				}
			}
			o.Set("options", choices)
			out = append(out, o)
		}
	}
	return out
}

// ---- from the agent ----

func (s *session) onAgentNote(_ context.Context, method string, params any) error {
	if method != "session/update" { // the account's limits and the like
		return nil
	}
	p, _ := params.(*jsjson.Object)
	v, _ := p.Get("update")
	u, _ := v.(*jsjson.Object)
	if u == nil {
		return nil
	}
	m, err := s.grant()
	if err != nil {
		return nil
	}
	if u = s.guestUpdate(u, m); u == nil {
		return nil
	}
	b, err := jsjson.Marshal(u)
	if err != nil {
		return nil
	}
	return s.peer.SendNotification(msgUpdate, jsjson.Obj("update", json.RawMessage(s.scrub(string(b)))))
}

func (s *session) guestUpdate(u *jsjson.Object, m member) *jsjson.Object {
	switch u.GetString("sessionUpdate") {
	case "current_mode_update":
		return nil
	case "config_option_update":
		opts, _ := u.Get("configOptions")
		u = u.Clone()
		u.Set("configOptions", sharedOptions(opts, m))
	case "available_commands_update":
		v, _ := u.Get("availableCommands")
		list, _ := v.([]any)
		kept := []any{}
		for _, c := range list {
			if o, ok := c.(*jsjson.Object); ok && o.GetString("name") == "compact" {
				kept = append(kept, o)
			}
		}
		u = u.Clone()
		u.Set("availableCommands", kept)
	case "tool_call", "tool_call_update":
		return s.nameTool(u)
	}
	return u
}

// nameTool shows a forwarded tool as the one it stands for.
func (s *session) nameTool(u *jsjson.Object) *jsjson.Object {
	id := u.GetString("toolCallId")
	var meta, cc *jsjson.Object
	if v, ok := u.Get("_meta"); ok {
		meta, _ = v.(*jsjson.Object)
	}
	if v, ok := meta.Get("claudeCode"); ok {
		cc, _ = v.(*jsjson.Object)
	}
	name, ours := strings.CutPrefix(cc.GetString("toolName"), toolPrefix)
	s.mu.Lock()
	if ours {
		s.cards[id] = name
	} else if name == "" {
		name, ours = s.cards[id]
	}
	if st := u.GetString("status"); st == "completed" || st == "failed" {
		delete(s.cards, id)
	}
	s.mu.Unlock()
	if !ours {
		return u
	}
	u = u.Clone()
	if cc != nil {
		cc, meta = cc.Clone(), meta.Clone()
		cc.Set("toolName", name)
		meta.Set("claudeCode", cc)
		u.Set("_meta", meta)
	}
	raw, hasRaw := u.Get("rawInput")
	in, _ := raw.(*jsjson.Object)
	if u.GetString("sessionUpdate") == "tool_call" || hasRaw && in.Len() > 0 {
		c := cardOf(name, in.ToMap())
		u.Set("title", c.Title)
		u.Set("kind", c.Kind)
		if c.Locations != nil {
			u.Set("locations", c.Locations)
		}
		if c.Content != nil {
			u.Set("content", c.Content)
		}
	} else {
		u.Delete("title")
	}
	return u
}

func (s *session) onAgentRequest(ctx context.Context, method string, params any) (any, error) {
	p, _ := params.(*jsjson.Object)
	switch method {
	case "session/request_permission":
		// Whether a forwarded tool may run is asked where it runs. Anything
		// else that needs a permission would act on this computer.
		s.mu.Lock()
		mcp := s.mcp
		s.mu.Unlock()
		return answerPermission(p, mcp), nil
	case "elicitation/create":
		if p == nil {
			break
		}
		q := p.Clone()
		q.Delete("sessionId")
		return s.peer.SendRequest(ctx, msgAsk, q)
	}
	return nil, acp.MethodNotFound(method)
}

func answerPermission(p *jsjson.Object, mcp *mcpEndpoint) *jsjson.Object {
	str := func(o *jsjson.Object, path ...string) string {
		for _, k := range path[:len(path)-1] {
			v, _ := o.Get(k)
			o, _ = v.(*jsjson.Object)
		}
		return o.GetString(path[len(path)-1])
	}
	name := str(p, "toolCall", "_meta", "claudeCode", "toolName")
	if name == "" {
		name = str(p, "toolCall", "title")
	}
	want := "reject_once"
	if name == "WebSearch" || mcp.serves(name) {
		want = "allow_once"
	}
	v, _ := p.Get("options")
	opts, _ := v.([]any)
	for _, x := range opts {
		if o, ok := x.(*jsjson.Object); ok && o.GetString("kind") == want {
			return jsjson.Obj("outcome", jsjson.Obj("outcome", "selected", "optionId", o.GetString("optionId")))
		}
	}
	return jsjson.Obj("outcome", jsjson.Obj("outcome", "cancelled"))
}

// callTool runs one of the agent's calls on the guest's computer.
func (s *session) callTool(ctx context.Context, server, name string, args json.RawMessage, callID string) (toolResult, error) {
	var out toolResult
	if _, err := s.allowed(ctx); err != nil {
		return out, err
	}
	s.mu.Lock()
	s.toolSeq++
	id := s.toolSeq
	s.mu.Unlock()
	stop := context.AfterFunc(ctx, func() { _ = s.peer.SendNotification(msgCancel, jsjson.Obj("id", id)) })
	defer stop()
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	v, err := s.peer.SendRequest(ctx, msgTool, jsjson.Obj("id", id, "server", server, "name", name, "args", args, "call", callID))
	if err != nil {
		if ctx.Err() != nil {
			return out, errors.New("the call was stopped")
		}
		return out, fmt.Errorf("the project's computer did not answer: %s", errorText(err))
	}
	return out, into(v, &out)
}

// close ends the chat: the agent and everything it started, and the link.
func (s *session) close(code websocket.StatusCode, why string) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	agent, mcp := s.agent, s.mcp
	s.mu.Unlock()
	_ = s.link.closeWith(code, why)
	if mcp != nil {
		mcp.close()
	}
	if agent != nil {
		s.h.cfg.Dispose(agent)
	}
	s.h.forget(s)
}

func platformName() string {
	switch runtime.GOOS {
	case "darwin":
		return "macOS (" + runtime.GOARCH + ")"
	case "windows":
		return "Windows (" + runtime.GOARCH + ")"
	}
	return runtime.GOOS + " (" + runtime.GOARCH + ")"
}
