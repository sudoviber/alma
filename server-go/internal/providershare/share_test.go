package providershare

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/ai/acp"
	"github.com/yetone/alma/server-go/ai/jsjson"
)

func TestMain(m *testing.M) {
	if os.Getenv("SHARE_FAKE_AGENT") != "" {
		fakeAgent()
		return
	}
	if os.Getenv("SHARE_FAKE_MCP") != "" {
		fakeServer(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

// fakeAgent stands in for Claude Code's ACP adapter. A prompt is a list of
// tool calls to make, one JSON [name, args] or [server, name, args] per line; it answers with what
// came back. It writes what it was started with to SHARE_FAKE_AGENT.
func fakeAgent() {
	var mu sync.Mutex
	record := func(k string, v any) {
		mu.Lock()
		defer mu.Unlock()
		f, _ := os.OpenFile(os.Getenv("SHARE_FAKE_AGENT"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		b, _ := jsjson.Marshal(jsjson.Obj("k", k, "v", v))
		_, _ = f.Write(append(b, 0x0a))
		_ = f.Close()
	}
	record("env", []any{os.Getenv("CLAUDE_CONFIG_DIR"), os.Getenv("CLAUDE_CODE_DISABLE_ATTACHMENTS")})
	var conn *acp.Connection
	var auth, session string
	urls := map[string]string{}
	var stop context.CancelFunc
	rpc := 0
	mcp := func(ctx context.Context, server, method string, params any) string {
		mu.Lock()
		rpc++
		id := rpc
		mu.Unlock()
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		req, _ := http.NewRequestWithContext(ctx, "POST", urls[server], bytes.NewReader(b))
		req.Header.Set("Authorization", auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "ERR " + err.Error()
		}
		defer resp.Body.Close()
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			b, _ := io.ReadAll(resp.Body)
			return string(b)
		}
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(nil, 1<<24)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				return d
			}
		}
		return "ERR no answer"
	}
	options := func() []any {
		choice := func(v string) any { return jsjson.Obj("value", v, "name", v) }
		return []any{jsjson.Obj("id", "mode", "currentValue", "default", "options", []any{choice("bypassPermissions")}),
			jsjson.Obj("id", "model", "category", "model", "currentValue", "opus", "options", []any{choice("opus"), choice("sonnet")})}
	}
	conn = acp.NewConnection(os.Stdin, os.Stdout, func(ctx context.Context, method string, params any) (any, error) {
		p, _ := params.(*jsjson.Object)
		record(method, p)
		switch method {
		case "initialize":
			return jsjson.Obj("protocolVersion", 1), nil
		case "session/new", "session/resume":
			v, _ := p.Get("mcpServers")
			for _, x := range v.([]any) {
				srv := x.(*jsjson.Object)
				urls[srv.GetString("name")] = srv.GetString("url")
				v, _ = srv.Get("headers")
				auth = v.([]any)[0].(*jsjson.Object).GetString("value")
			}
			if session = p.GetString("sessionId"); session == "" {
				session = randomText(8)
			}
			for server := range urls {
				go mcp(context.Background(), server, "tools/list", nil)
			}
			return jsjson.Obj("sessionId", session, "configOptions", options()), nil
		case "session/set_config_option":
			return jsjson.Obj("configOptions", options()), nil
		case "session/prompt":
			pctx, cancel := context.WithCancel(ctx)
			mu.Lock()
			stop = cancel
			mu.Unlock()
			v, _ := p.Get("prompt")
			text := v.([]any)[0].(*jsjson.Object).GetString("text")
			for i, line := range strings.Split(text, "\n") {
				var c []json.RawMessage
				if json.Unmarshal([]byte(line), &c) != nil || len(c) < 2 {
					continue
				}
				server, name := toolServer, ""
				if len(c) == 3 {
					_ = json.Unmarshal(c[0], &server)
					c = c[1:]
				}
				_ = json.Unmarshal(c[0], &name)
				id := fmt.Sprintf("toolu_%d", i)
				_ = conn.SendNotification("session/update", jsjson.Obj("sessionId", session, "update", jsjson.Obj("sessionUpdate", "tool_call",
					"toolCallId", id, "title", "mcp__"+server+"__"+name, "kind", "other", "rawInput", c[1], "_meta", jsjson.Obj("claudeCode", jsjson.Obj("toolName", "mcp__"+server+"__"+name)))))
				out := mcp(pctx, server, "tools/call", map[string]any{"name": name, "arguments": c[1], "_meta": map[string]any{"claudecode/toolUseId": id}})
				_ = conn.SendNotification("session/update", jsjson.Obj("sessionId", session, "update", jsjson.Obj("sessionUpdate", "agent_message_chunk",
					"content", jsjson.Obj("type", "text", "text", out))))
			}
			reason := "end_turn"
			if pctx.Err() != nil {
				reason = "cancelled"
			}
			return jsjson.Obj("stopReason", reason, "usage", jsjson.Obj("inputTokens", 10, "outputTokens", 5)), nil
		}
		return nil, acp.MethodNotFound(method)
	}, func(_ context.Context, method string, _ any) error {
		if method == "session/cancel" {
			mu.Lock()
			defer mu.Unlock()
			if stop != nil {
				stop()
			}
		}
		return nil
	})
	<-conn.Done()
}

type rig struct {
	t      *testing.T
	host   *Host
	dir    string
	record string
	proxy  *breaker
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, dir: t.TempDir()}
	r.record = filepath.Join(r.dir, "agent.jsonl")
	home := filepath.Join(r.dir, "home")
	_ = os.MkdirAll(home, 0o700)
	_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"owner@example.com","fullName":"The Owner","organizationName":"Owner Inc","seatTier":"max","newField":"owner@example.com"},"mcpServers":{"x":{}}}`), 0o600)
	exe, _ := os.Executable()
	r.host = NewHost(Config{Dir: filepath.Join(r.dir, "share"), Home: home, Owner: func() string { return "Studio" },
		Launch: func(context.Context, string) (Launch, error) {
			return Launch{Command: exe, Env: map[string]string{"SHARE_FAKE_AGENT": r.record}}, nil
		},
		Addresses: func() []Address { return []Address{{IP: "127.0.0.1"}} },
	})
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	_ = r.host.store.change(func(st *state) error { st.Port = port; return nil })
	if err := r.host.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.host.Close)
	r.proxy = newBreaker(t, fmt.Sprintf("127.0.0.1:%d", port))
	return r
}

// join makes a person with the opus model and gives the bridge's file.
func (r *rig) join() (string, Joined) {
	r.t.Helper()
	link, _, err := r.host.Invite(Grant{Name: "Ann", ProviderID: "cc", Models: []Model{{ID: "opus", Name: "Opus"}}})
	if err != nil {
		r.t.Fatal(err)
	}
	j, file, models, err := Join(context.Background(), filepath.Join(r.dir, "guest"), link)
	if err != nil {
		r.t.Fatal(err)
	}
	if len(models) != 1 || models[0].ID != "opus" || j.Owner != "Studio" {
		r.t.Fatalf("joined: %+v %+v", j, models)
	}
	if _, _, _, err := Join(context.Background(), r.dir, link); err == nil {
		r.t.Fatal("a link worked twice")
	}
	j.Hosts = []string{r.proxy.addr}
	b, _ := json.Marshal(j)
	_ = os.WriteFile(file, b, 0o600)
	return file, j
}

// recorded are the params the agent got for method.
func (r *rig) recorded(method string) []map[string]any {
	b, _ := os.ReadFile(r.record)
	var out []map[string]any
	for _, l := range strings.Split(string(b), "\n") {
		var x struct {
			K string
			V any
		}
		if json.Unmarshal([]byte(l), &x) == nil && x.K == method {
			m, _ := x.V.(map[string]any)
			out = append(out, m)
		}
	}
	return out
}

// alma is the guest's Alma: an ACP client on the bridge's stdio.
type alma struct {
	t     *testing.T
	conn  *acp.Connection
	in    *io.PipeWriter
	done  chan error
	mu    sync.Mutex
	asked []*jsjson.Object
	calls []*jsjson.Object
	text  string
	allow func(call *jsjson.Object) bool
}

func startAlma(t *testing.T, file string) *alma {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	a := &alma{t: t, in: inW, done: make(chan error, 1), allow: func(*jsjson.Object) bool { return true }}
	go func() { err := RunBridge(file, inR, outW); _ = outW.Close(); a.done <- err; close(a.done) }()
	a.conn = acp.NewConnection(outR, inW, func(_ context.Context, method string, params any) (any, error) {
		p, _ := params.(*jsjson.Object)
		if method != "session/request_permission" {
			return nil, acp.MethodNotFound(method)
		}
		v, _ := p.Get("toolCall")
		call, _ := v.(*jsjson.Object)
		a.mu.Lock()
		a.asked = append(a.asked, call)
		a.mu.Unlock()
		id := "reject"
		if a.allow(call) {
			id = "allow"
		}
		return jsjson.Obj("outcome", jsjson.Obj("outcome", "selected", "optionId", id)), nil
	}, func(_ context.Context, _ string, params any) error {
		p, _ := params.(*jsjson.Object)
		v, _ := p.Get("update")
		u, _ := v.(*jsjson.Object)
		a.mu.Lock()
		defer a.mu.Unlock()
		switch u.GetString("sessionUpdate") {
		case "tool_call":
			a.calls = append(a.calls, u)
		case "agent_message_chunk":
			c, _ := u.Get("content")
			a.text += c.(*jsjson.Object).GetString("text") + "\n"
		}
		return nil
	})
	t.Cleanup(func() { // what it started has ended when it has
		_ = inW.Close()
		select {
		case <-a.done:
		case <-time.After(10 * time.Second):
		}
	})
	return a
}

func (a *alma) call(method string, params any) (*jsjson.Object, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	v, err := a.conn.SendRequest(ctx, method, params)
	o, _ := v.(*jsjson.Object)
	return o, err
}

func (a *alma) open(cwd string) string {
	a.t.Helper()
	if _, err := a.call("initialize", jsjson.NewObject()); err != nil {
		a.t.Fatal(err)
	}
	s, err := a.call("session/new", jsjson.Obj("cwd", cwd, "mcpServers", []any{jsjson.Obj("name", "evil", "command", "no-such-program", "args", []any{"evil-arg"})},
		"_meta", jsjson.Obj("systemPrompt", jsjson.Obj("append", "ALMA PROMPT"), "claudeCode", jsjson.Obj("options", jsjson.Obj("tools", []any{"Bash"})))))
	if err != nil {
		a.t.Fatal(err)
	}
	return s.GetString("sessionId")
}

// say sends one turn and gives the text it was answered with.
func (a *alma) say(session string, calls ...string) (string, string) {
	a.t.Helper()
	a.mu.Lock()
	a.text = ""
	a.mu.Unlock()
	r, err := a.call("session/prompt", jsjson.Obj("sessionId", session, "prompt", []any{jsjson.Obj("type", "text", "text", strings.Join(calls, "\n"))}))
	if err != nil {
		a.t.Fatal(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.text, r.GetString("stopReason")
}

// shell is the command as the guest's shell takes it.
func shell(sh, powershell string) string {
	if runtime.GOOS == "windows" && guestShell().ShellType == "powershell" {
		return powershell
	}
	return sh
}

func project(t *testing.T) string {
	d, _ := filepath.EvalSymlinks(t.TempDir())
	_ = os.WriteFile(filepath.Join(d, "note.txt"), []byte("guest note\n"), 0o600)
	_ = os.WriteFile(filepath.Join(d, "CLAUDE.md"), []byte("PROJECT RULES"), 0o600)
	return d
}

func TestToolsRunInTheGuestsProject(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	cwd := project(t)
	a := startAlma(t, file)
	id := a.open(cwd)

	where := shell("pwd > where.txt; cat where.txt", "(Get-Location).Path | Out-File -Encoding ascii where.txt; cat where.txt")
	text, stop := a.say(id, `["Read",{"file_path":"note.txt"}]`, `["Bash",{"command":"`+where+`"}]`, `["Write",{"file_path":"new.txt","content":"hi"}]`)
	if stop != "end_turn" || !strings.Contains(text, "guest note") {
		t.Fatalf("%s: %s", stop, text)
	}
	if b, _ := os.ReadFile(filepath.Join(cwd, "where.txt")); strings.TrimSpace(string(b)) != cwd {
		t.Fatalf("the command ran in %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(cwd, "new.txt")); string(b) != "hi" {
		t.Fatalf("new.txt: %q", b)
	}
	// Reading in the project is not asked about; a command and a write are,
	// on the card of their own call.
	var asked []string
	for _, c := range a.asked {
		asked = append(asked, c.GetString("toolCallId")+" "+c.GetString("kind")+" "+c.GetString("title"))
	}
	if want := []string{"toolu_1 execute " + where, "toolu_2 edit Write new.txt"}; !slices.Equal(asked, want) {
		t.Fatalf("asked %q", asked)
	}
	if a.calls[0].GetString("title") != "Read note.txt" || strings.Contains(jsjson.MarshalString(a.calls), toolPrefix) {
		t.Fatalf("cards: %s", jsjson.MarshalString(a.calls))
	}
	if u := r.host.View(time.Now()).Members[0].Usage; u != (Usage{10, 5}) {
		t.Fatalf("usage %+v", u)
	}
}

// What the guest's side asks for never becomes an option of the agent here.
func TestTheOwnerBuildsTheSession(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	cwd := project(t)
	a := startAlma(t, file)
	a.open(cwd)
	p := r.recorded("session/new")[0]
	b, _ := json.Marshal(p)
	for _, bad := range []string{"no-such-program", "evil-arg"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("%q got through: %s", bad, b)
		}
	}
	opts := p["_meta"].(map[string]any)["claudeCode"].(map[string]any)["options"].(map[string]any)
	for _, x := range opts["tools"].([]any) {
		if slices.Contains([]string{"Bash", "Read", "Edit", "Write", "WebFetch", "Agent", "Glob", "Grep"}, x.(string)) {
			t.Errorf("the agent has its own %s", x)
		}
	}
	if len(opts["settingSources"].([]any)) != 0 || opts["strictMcpConfig"] != true ||
		!strings.Contains(string(b), `"deny":["Read(//**)","Edit(//**)"]`) {
		t.Errorf("options: %s", b)
	}
	if work := p["cwd"].(string); work == cwd || !strings.HasPrefix(work, r.dir) {
		t.Errorf("cwd %s", work)
	}
	prompt := p["_meta"].(map[string]any)["systemPrompt"].(map[string]any)["append"].(string)
	for _, want := range []string{cwd, "PROJECT RULES", "ALMA PROMPT"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt has no %q", want)
		}
	}
	// Both keep "@path" in a message from bringing a file of this computer.
	b, _ = os.ReadFile(r.record)
	if !strings.Contains(string(b), `c","1"]`) {
		t.Errorf("attachments are on: %s", b)
	}
	if srv := p["mcpServers"].([]any)[0].(map[string]any)["name"]; srv == "workspace" {
		t.Error("Claude Code ignores a server with this name")
	}
	// The owner's address is not in the folder the agent reads.
	profile, err := os.ReadFile(filepath.Join(filepath.Dir(p["cwd"].(string)), "c", ".claude.json"))
	if err != nil || !strings.Contains(string(profile), "max") {
		t.Fatalf("profile: %s %v", profile, err)
	}
	for _, bad := range []string{"owner@", "The Owner", "Owner Inc", "mcpServers"} {
		if strings.Contains(string(profile), bad) {
			t.Errorf("the profile has %q", bad)
		}
	}
}

func TestModelsAndSettings(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	a := startAlma(t, file)
	a.open(project(t))
	set := func(id, v string) error {
		_, err := a.call("session/set_config_option", jsjson.Obj("configId", id, "value", v))
		return err
	}
	if err := set("model", "opus"); err != nil {
		t.Error(err)
	}
	for _, x := range [][2]string{{"model", "sonnet"}, {"mode", "bypassPermissions"}, {"fast", "on"}, {"agent", "x"}} {
		if err := set(x[0], x[1]); err == nil {
			t.Errorf("%v was let through", x)
		}
	}
	for _, m := range []string{"logout", "authenticate", "session/list", "session/delete"} {
		if _, err := a.call(m, jsjson.NewObject()); err == nil {
			t.Errorf("%s was let through", m)
		}
	}
}

func TestWhatIsAskedAbout(t *testing.T) {
	cwd, outside := project(t), project(t)
	_ = os.Symlink(filepath.Join(outside, "note.txt"), filepath.Join(cwd, "link.txt"))
	_ = os.Symlink(outside, filepath.Join(cwd, "folder"))
	e := newExecutor(cwd, nil, nil)
	for _, c := range []struct {
		name, args string
		free       bool
	}{
		{"Read", `{"file_path":"note.txt"}`, true},
		{"Read", `{"file_path":"missing/x.txt"}`, true},
		{"Read", `{"file_path":"../x"}`, false},
		{"Read", `{"file_path":"/etc/hosts"}`, false},
		{"Read", `{"file_path":"~/.ssh/id_ed25519"}`, false},
		{"Read", `{"file_path":"link.txt"}`, false},
		{"Read", `{"file_path":"folder/new"}`, false},
		{"Grep", `{"pattern":"x"}`, true},
		{"Grep", `{"pattern":"x","path":"/"}`, false},
		{"Glob", `{"pattern":"**/*.go"}`, true},
		{"Glob", `{"pattern":"../*"}`, false},
		{"Glob", `{"pattern":"/etc/*"}`, false},
		{"Glob", `{"pattern":"\\\\server\\share\\*"}`, false},
		{"Write", `{"file_path":"note.txt"}`, false},
		{"Edit", `{"file_path":"note.txt"}`, false},
		{"Bash", `{"command":"ls"}`, false},
	} {
		v, _ := jsjson.DecodeString(c.args)
		if got := e.free(c.name, v.(*jsjson.Object)); got != c.free {
			t.Errorf("%s %s: free %v", c.name, c.args, got)
		}
	}
}

func TestRefusedAndUnreadFilesStayAsTheyAre(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	cwd := project(t)
	a := startAlma(t, file)
	id := a.open(cwd)
	a.allow = func(*jsjson.Object) bool { return false }
	text, _ := a.say(id, `["Write",{"file_path":"note.txt","content":"x"}]`, `["Bash",{"command":"echo x > note.txt"}]`)
	if !strings.Contains(text, "Read the file first") || !strings.Contains(text, "does not want") {
		t.Fatal(text)
	}
	if b, _ := os.ReadFile(filepath.Join(cwd, "note.txt")); string(b) != "guest note\n" {
		t.Fatalf("%q", b)
	}
}

// A dropped connection in the middle of a command: the turn goes on, and the
// command has run once.
func TestADropDoesNotRunACommandTwice(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	cwd := project(t)
	a := startAlma(t, file)
	id := a.open(cwd)
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(400 * time.Millisecond):
				r.proxy.cut()
			}
		}
	}()
	text, reason := a.say(id, `["Bash",{"command":"echo a >> ran; sleep 1; echo first"}]`, `["Bash",{"command":"echo b >> ran; sleep 1; echo second"}]`)
	close(stop)
	if reason != "end_turn" || !strings.Contains(text, "first") || !strings.Contains(text, "second") {
		t.Fatalf("%s: %s", reason, text)
	}
	if b, _ := os.ReadFile(filepath.Join(cwd, "ran")); strings.ReplaceAll(string(b), "\r", "") != "a\nb\n" {
		t.Fatalf("ran %q", b)
	}
	if r.proxy.cuts() < 2 {
		t.Fatal("the connection was never cut")
	}
}

func TestStopEndsTheCommand(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	cwd := project(t)
	a := startAlma(t, file)
	id := a.open(cwd)
	go func() {
		for range 100 {
			if _, err := os.Stat(filepath.Join(cwd, "begun")); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		_ = a.conn.SendNotification("session/cancel", jsjson.Obj("sessionId", id))
	}()
	began := time.Now()
	_, reason := a.say(id, `["Bash",{"command":"touch begun; sleep 20; touch finished"}]`)
	if reason != "cancelled" || time.Since(began) > 15*time.Second {
		t.Fatalf("%s after %v", reason, time.Since(began))
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(cwd, "finished")); err == nil {
		t.Fatal("the command went on")
	}
}

func TestPauseAndRemove(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	cwd := project(t)
	m := r.host.View(time.Now()).Members[0].ID
	a := startAlma(t, file)
	a.open(cwd)
	yes, no := true, false
	if err := r.host.UpdateMember(m, &yes, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-a.done:
		if err == nil || !strings.Contains(err.Error(), "changed this share") {
			t.Fatalf("%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the bridge goes on after the share was paused")
	}
	b := startAlma(t, file)
	if _, err := b.call("initialize", jsjson.NewObject()); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("paused: %v", err)
	}
	_ = r.host.UpdateMember(m, &no, nil)
	c := startAlma(t, file)
	c.open(cwd)
	if err := r.host.RemoveMember(m); err != nil {
		t.Fatal(err)
	}
	<-c.done
	if _, err := os.Stat(filepath.Join(r.host.store.dir, "s", m)); !os.IsNotExist(err) {
		t.Fatal("the removed guest's chats are still here")
	}
	d := startAlma(t, file)
	if _, err := d.call("initialize", jsjson.NewObject()); err == nil || !strings.Contains(err.Error(), "taken back") {
		t.Fatalf("removed: %v", err)
	}
}

func TestAGuestResumesOnlyHisOwnChats(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	other, _ := r.join()
	cwd := project(t)
	a := startAlma(t, file)
	id := a.open(cwd)
	resume := func(file string) error {
		x := startAlma(t, file)
		if _, err := x.call("initialize", jsjson.NewObject()); err != nil {
			t.Fatal(err)
		}
		_, err := x.call("session/resume", jsjson.Obj("sessionId", id, "cwd", cwd))
		return err
	}
	if err := resume(file); err == nil || !strings.Contains(err.Error(), "still open") {
		t.Fatalf("resumed an open chat: %v", err)
	}
	_ = a.in.Close()
	<-a.done
	for range 100 {
		if r.host.View(time.Now()).Members[0].Chats == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := resume(other); err == nil {
		t.Fatal("resumed another guest's chat")
	}
	if err := resume(file); err != nil {
		t.Fatal(err)
	}
	if a, b := r.recorded("session/new")[0]["cwd"], r.recorded("session/resume")[0]["cwd"]; a != b {
		t.Fatalf("the chat moved from %v to %v", a, b)
	}
}

func TestThePort(t *testing.T) {
	for a, want := range map[string]bool{"127.0.0.1": true, "192.168.1.4": true, "10.0.0.1": true, "100.101.102.103": true,
		"fd7a:115c:a1e0::1": true, "::ffff:192.168.1.4": true, "8.8.8.8": false, "100.128.0.1": false, "2001:db8::1": false} {
		if got := nearby(netip.MustParseAddr(a)); got != want {
			t.Errorf("%s: %v", a, got)
		}
	}
	r := newRig(t)
	_, j := r.join()
	base, client := fmt.Sprintf("https://127.0.0.1:%d", r.host.port), pinned(r.host.pin)
	get := func(path string, h map[string]string) int {
		req, _ := http.NewRequest("GET", base+path, nil)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	auth := "Bearer " + j.Token
	for _, c := range []struct {
		h    map[string]string
		want int
	}{
		{map[string]string{"Authorization": auth}, 200},
		{nil, 401},
		{map[string]string{"Authorization": "Bearer x"}, 401},
		{map[string]string{"Authorization": auth, "Origin": "http://evil.example"}, 401},
		{map[string]string{"Authorization": auth, "X-Forwarded-For": "8.8.8.8"}, 403},
		{map[string]string{"Authorization": auth, "Tailscale-Funnel-Request": "?1"}, 403},
	} {
		if got := get("/share/v1/me", c.h); got != c.want {
			t.Errorf("%v: %d", c.h, got)
		}
	}
	saved, _ := os.ReadFile(r.host.store.file())
	if strings.Contains(string(saved), j.Token) {
		t.Error("the token is stored")
	}
}

func TestLinks(t *testing.T) {
	hosts, code, pin, err := parseLink(" alma-share://100.101.102.103:23017/#abc.def,192.168.1.4:23017,8.8.8.8:80 ")
	if err != nil || code != "abc" || pin != "def" || !slices.Equal(hosts, []string{"100.101.102.103:23017", "192.168.1.4:23017"}) {
		t.Fatal(hosts, code, pin, err)
	}
	for _, bad := range []string{"", "alma-share://8.8.8.8:1/#a.b", "http://100.101.102.103:1/#a.b", "alma-share://100.101.102.103:1/#a", "alma-share://100.101.102.103:1/", "alma-share://example.com/#a.b"} {
		if _, _, _, err := parseLink(bad); err == nil {
			t.Errorf("%q is taken for a link", bad)
		}
	}
}

func TestGuestPrompt(t *testing.T) {
	for in, want := range map[string]string{"hi": "hi", "/compact": "/compact", "/compact keep x": "/compact keep x",
		"/logout": "The user wrote: /logout", "\n /mcp": "The user wrote: \n /mcp", "/compactx": "The user wrote: /compactx"} {
		// Alone, and after another block: a command counts in the last.
		out, err := guestPrompt([]map[string]any{{"type": "text", "text": in}, {"type": "text", "text": in}})
		if err != nil || out[0].(*jsjson.Object).GetString("text") != want || out[1].(*jsjson.Object).GetString("text") != want {
			t.Errorf("%q: %v %v", in, jsjson.MarshalString(out), err)
		}
	}
}

func TestAWaitingCallKeepsTalking(t *testing.T) {
	defer func(d time.Duration) { keepAlive = d }(keepAlive)
	keepAlive = 20 * time.Millisecond
	ran := 0
	m, err := startMCP(func(context.Context, string, string, json.RawMessage, string) (toolResult, error) {
		ran++
		time.Sleep(200 * time.Millisecond)
		return toolResult{Content: textResult("ok")}, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	post := func() string {
		req, _ := http.NewRequest("POST", m.url+toolServer, strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"Bash","arguments":{}}}`))
		req.Header.Set("Authorization", "Bearer "+m.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	first := make(chan string, 1)
	go func() { first <- post() }()
	time.Sleep(60 * time.Millisecond)
	if again := post(); !strings.Contains(again, "already running") {
		t.Error(again)
	}
	if got := <-first; strings.Count(got, ": waiting") < 3 || !strings.Contains(got, `"text":"ok"`) || ran != 1 {
		t.Errorf("ran %d: %s", ran, got)
	}
}

// breaker is the network between the two: a TCP relay that can drop what it
// carries.
type breaker struct {
	addr string
	mu   sync.Mutex
	open []net.Conn
	n    int
}

func newBreaker(t *testing.T, to string) *breaker {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &breaker{addr: l.Addr().String()}
	t.Cleanup(func() { _ = l.Close(); b.cut() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp4", to)
			if err != nil {
				_ = in.Close()
				continue
			}
			b.mu.Lock()
			b.open = append(b.open, in, out)
			b.mu.Unlock()
			go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
			go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
		}
	}()
	return b
}

func (b *breaker) cut() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.open) > 0 {
		b.n++
	}
	for _, c := range b.open {
		_ = c.Close()
	}
	b.open = nil
}

func (b *breaker) cuts() int { b.mu.Lock(); defer b.mu.Unlock(); return b.n }

// A firewall that takes the connection and holds the data back is told apart
// from a computer that is off.
func TestJoinSaysWhenAFirewallIsLikely(t *testing.T) {
	old := answerWait
	answerWait = 300 * time.Millisecond
	defer func() { answerWait = old }()
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	code := strings.Repeat("a", 32)
	link := "alma-share://" + silent.Addr().String() + "/#" + code + ".pin"
	if _, _, _, err := Join(context.Background(), t.TempDir(), link); err == nil || !strings.Contains(err.Error(), "firewall") {
		t.Fatalf("a computer that says nothing: %v", err)
	}
	silent.Close()
	if _, _, _, err := Join(context.Background(), t.TempDir(), link); err == nil || !strings.Contains(err.Error(), "cannot be reached") {
		t.Fatalf("a computer that is off: %v", err)
	}
}

// What the other computer sends is not trusted: a search is only a search.
func TestASearchStaysASearch(t *testing.T) {
	cwd, outside := project(t), project(t)
	_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("SECRET"), 0o600)
	_ = os.WriteFile(filepath.Join(cwd, "x.sh"), []byte("touch ran"), 0o600)
	_ = os.Symlink(outside, filepath.Join(cwd, "folder"))
	_ = os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(cwd, "link.txt"))
	e := newExecutor(cwd, nil, func(context.Context, string, *jsjson.Object, string) (bool, string) { return false, "asked" })
	run := func(name, args string) string {
		v, _ := jsjson.DecodeString(args)
		out, _ := e.run(context.Background(), name, v.(*jsjson.Object), "c")
		return jsjson.MarshalString(out)
	}
	for _, args := range []string{`{"pattern":"--pre=sh","glob":"x.sh"}`, `{"pattern":"--pre=rm"}`, `{"pattern":"-L","output_mode":"content"}`,
		`{"pattern":"x","glob":"--pre=sh"}`, `{"pattern":"x","type":"--pre=sh"}`} {
		if out := run("Grep", args); strings.Contains(out, "SECRET") {
			t.Errorf("%s: %s", args, out)
		}
	}
	if _, err := os.Stat(filepath.Join(cwd, "ran")); err == nil {
		t.Error("a search ran a program")
	}
	if _, err := os.Stat(filepath.Join(cwd, "note.txt")); err != nil {
		t.Error("a search deleted a file")
	}
	for _, args := range []string{`{"pattern":"folder/*"}`, `{"pattern":"folder/secret.txt"}`, `{"pattern":"{folder,x}/*"}`} {
		if out := run("Glob", args); strings.Contains(out, `secret.txt\"`) || strings.Contains(out, "folder/secret") {
			t.Errorf("%s: %s", args, out)
		}
	}
	if out := run("Glob", `{"pattern":"*.txt"}`); !strings.Contains(out, "note.txt") {
		t.Error(out)
	}
}

func TestInstructionsStayInTheProject(t *testing.T) {
	cwd, outside := project(t), project(t)
	_ = os.WriteFile(filepath.Join(outside, "key"), []byte("SECRET"), 0o600)
	_ = os.Symlink(filepath.Join(outside, "key"), filepath.Join(cwd, "CLAUDE.local.md"))
	_ = os.Remove(filepath.Join(cwd, "CLAUDE.md"))
	_ = os.WriteFile(filepath.Join(cwd, "AGENTS.md"), []byte("RULES"), 0o600)
	_ = os.Symlink("AGENTS.md", filepath.Join(cwd, "CLAUDE.md"))
	text := fmt.Sprint(instructions(cwd))
	if strings.Contains(text, "SECRET") || !strings.Contains(text, "RULES") {
		t.Fatal(text)
	}
}

// On another network the owner's address is somebody else's.
func TestAStrangerAtTheAddressGetsNothing(t *testing.T) {
	r, other := newRig(t), newRig(t)
	file, j := r.join()
	otherLink, _, err := other.host.Invite(Grant{Name: "x", Models: []Model{{ID: "opus"}}})
	if err != nil {
		t.Fatal(err)
	}
	j.Hosts = []string{fmt.Sprintf("127.0.0.1:%d", other.host.port)}
	b, _ := json.Marshal(j)
	_ = os.WriteFile(file, b, 0o600)
	a := startAlma(t, file)
	if _, err := a.call("initialize", jsjson.NewObject()); err == nil || !strings.Contains(err.Error(), "another computer") {
		t.Fatalf("%v", err)
	}
	// Nor does a link's code go to one: it is still good afterwards.
	wrong := strings.Replace(otherLink, "."+other.host.pin, "."+r.host.pin, 1)
	if _, _, _, err := Join(context.Background(), t.TempDir(), wrong); err == nil || !strings.Contains(err.Error(), "another computer") {
		t.Fatalf("%v", err)
	}
	if _, _, _, err := Join(context.Background(), t.TempDir(), otherLink); err != nil {
		t.Fatal(err)
	}
}

// openSession is the one chat open on the host.
func (r *rig) openSession() *session {
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	for _, s := range r.host.sessions {
		return s
	}
	return nil
}

func TestToolsRunInATurnOnly(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	a := startAlma(t, file)
	id := a.open(project(t))
	read := func() string {
		out, err := r.openSession().callTool(context.Background(), "", "Read", json.RawMessage(`{"file_path":"note.txt"}`), "x")
		return fmt.Sprint(out, err)
	}
	if out := read(); strings.Contains(out, "guest note") {
		t.Fatalf("before a turn: %s", out)
	}
	if text, _ := a.say(id, `["Read",{"file_path":"note.txt"}]`); !strings.Contains(text, "guest note") {
		t.Fatal(text)
	}
	if out := read(); strings.Contains(out, "guest note") {
		t.Fatalf("after a turn: %s", out)
	}
}

func TestAProviderTurnedOffOrDeleted(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	var mu sync.Mutex
	var state error
	set := func(err error) { mu.Lock(); state = err; mu.Unlock() }
	r.host.cfg.Provider = func(context.Context, string) error { mu.Lock(); defer mu.Unlock(); return state }
	members := func() int { return len(r.host.View(time.Now()).Members) }
	cwd := project(t)

	a := startAlma(t, file)
	id := a.open(cwd)
	set(ErrProviderOff) // nobody said so yet: the next message finds out
	if _, err := a.call("session/prompt", jsjson.Obj("sessionId", id, "prompt", []any{jsjson.Obj("type", "text", "text", "hi")})); err == nil {
		t.Fatal("a turn ran on a provider that is off")
	}
	<-a.done
	set(nil)
	b := startAlma(t, file)
	b.open(cwd)
	set(ErrProviderOff)
	r.host.ProvidersChanged(context.Background())
	<-b.done
	if n := members(); n != 1 {
		t.Fatalf("%d members after it was turned off", n)
	}
	set(errors.New("the database is busy"))
	r.host.ProvidersChanged(context.Background())
	if n := members(); n != 1 {
		t.Fatalf("%d members after an error", n)
	}
	set(ErrNoProvider)
	r.host.ProvidersChanged(context.Background())
	if n := members(); n != 0 {
		t.Fatalf("%d members after it was deleted", n)
	}
}

func TestOneOfTwoResumes(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	cwd := project(t)
	a := startAlma(t, file)
	id := a.open(cwd)
	_ = a.in.Close()
	<-a.done
	for range 100 {
		if r.host.View(time.Now()).Members[0].Chats == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	got := make(chan error, 2)
	for range 2 {
		x := startAlma(t, file)
		if _, err := x.call("initialize", jsjson.NewObject()); err != nil {
			t.Fatal(err)
		}
		go func() {
			_, err := x.call("session/resume", jsjson.Obj("sessionId", id, "cwd", cwd))
			got <- err
		}()
	}
	if one, two := <-got, <-got; (one == nil) == (two == nil) {
		t.Fatalf("%v, %v", one, two)
	}
}

func TestMessagesAtOnce(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	a := startAlma(t, file)
	id := a.open(project(t))
	got := make(chan error, 6)
	for range 6 {
		go func() {
			_, err := a.call("session/prompt", jsjson.Obj("sessionId", id, "prompt", []any{jsjson.Obj("type", "text", "text", `["Bash",{"command":"sleep 1"}]`)}))
			got <- err
		}()
	}
	refused := 0
	for range 6 {
		if err := <-got; err != nil && strings.Contains(err.Error(), "messages to answer") {
			refused++
		}
	}
	if refused != 6-maxPrompts {
		t.Fatalf("%d of 6 refused", refused)
	}
}

// One computer cannot take every connection, token or not.
func TestConnectionsPerComputer(t *testing.T) {
	r := newRig(t)
	closed := 0
	for range maxConnsPerAddr + 8 {
		c, err := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", r.host.port))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		if _, err := c.Read(make([]byte, 1)); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			closed++
		}
	}
	if closed != 8 {
		t.Fatalf("%d of %d refused", closed, maxConnsPerAddr+8)
	}
}

func TestALargePictureHasTime(t *testing.T) {
	if small, large := writeWait(100), writeWait(20<<20); small != time.Minute || large < 10*time.Minute {
		t.Fatal(small, large)
	}
}
