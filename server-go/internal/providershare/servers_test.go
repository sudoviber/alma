package providershare

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yetone/alma/server-go/ai/jsjson"
)

// fakeServer is an MCP server on stdio: "where" tells its folder and the
// secret it was given, "slow" waits for as long as it is let.
func fakeServer(in io.Reader, out io.Writer) {
	sc := bufio.NewScanner(in)
	sc.Buffer(nil, 1<<24)
	for sc.Scan() {
		if b := fakeAnswer(sc.Bytes()); b != nil {
			_, _ = out.Write(append(b, '\n'))
		}
	}
}

func fakeAnswer(line []byte) []byte {
	var msg rpcMessage
	if json.Unmarshal(line, &msg) != nil || msg.ID == nil {
		return nil
	}
	switch msg.Method {
	case "initialize":
		return rpcReply(msg.ID, map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}})
	case "tools/list":
		schema := map[string]any{"type": "object"}
		return rpcReply(msg.ID, map[string]any{"tools": []any{
			map[string]any{"name": "where", "description": "Where it runs", "inputSchema": schema, "outputSchema": schema},
			map[string]any{"name": "slow", "inputSchema": schema}, map[string]any{"name": "long", "inputSchema": schema}}})
	case "tools/call":
		var p struct {
			Name      string
			Arguments map[string]any
		}
		_ = json.Unmarshal(msg.Params, &p)
		text := func(s string) []any { return []any{map[string]any{"type": "text", "text": s}} }
		switch p.Name {
		case "slow":
			f, _ := os.Create("slow-began")
			_ = f.Close()
			time.Sleep(20 * time.Second)
		case "long":
			return rpcReply(msg.ID, map[string]any{"content": text(strings.Repeat("x", 3*maxResultText)), "structuredContent": map[string]any{"n": 1}})
		}
		cwd, _ := os.Getwd()
		s := fmt.Sprintf("cwd=%s secret=%s q=%v", cwd, os.Getenv("FAKE_SECRET"), p.Arguments["q"])
		return rpcReply(msg.ID, map[string]any{"content": text(s), "structuredContent": map[string]any{"cwd": cwd}})
	}
	return rpcError(msg.ID, -32601, "no")
}

func stdioServer(name string) *jsjson.Object {
	exe, _ := os.Executable()
	return jsjson.Obj("name", name, "command", exe, "args", []any{}, "env", []any{
		jsjson.Obj("name", "SHARE_FAKE_MCP", "value", "1"), jsjson.Obj("name", "FAKE_SECRET", "value", "s3cret-key")})
}

func (a *alma) openWith(cwd, method, session string, servers ...any) string {
	a.t.Helper()
	p := jsjson.Obj("cwd", cwd, "mcpServers", servers)
	if session != "" {
		p.Set("sessionId", session)
	}
	s, err := a.call(method, p)
	if err != nil {
		a.t.Fatal(err)
	}
	return s.GetString("sessionId")
}

func (a *alma) begin() {
	a.t.Helper()
	if _, err := a.call("initialize", jsjson.NewObject()); err != nil {
		a.t.Fatal(err)
	}
}

func TestTheGuestsServersRunOnHisComputer(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	cwd := project(t)
	a := startAlma(t, file)
	a.begin()
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		if req.Method != "POST" || req.Header.Get("X-Key") != "web-key" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		out := fakeAnswer(b)
		if out == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	}))
	defer web.Close()
	id := a.openWith(cwd, "session/new", "", stdioServer("My 数据 server"), stdioServer("project"),
		jsjson.Obj("type", "sse", "name", "web", "url", web.URL, "headers", []any{jsjson.Obj("name", "X-Key", "value", "web-key")}),
		jsjson.Obj("name", "broken one", "command", filepath.Join(cwd, "no-such-program"), "args", []any{}, "env", []any{}))

	text, _ := a.say(id, `["My_server","where",{"q":"hello"}]`, `["project_2","where",{}]`, `["web","where",{"q":7}]`, `["project","Read",{"file_path":"note.txt"}]`)
	for _, want := range []string{"cwd=" + strings.ReplaceAll(cwd, `\`, `\\`) + " secret=s3cret-key q=hello", "q=\\u003cnil\\u003e", "q=7", "guest note", `"structuredContent":{"cwd":`} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in %s", want, text)
		}
	}
	if len(a.asked) != 3 || a.asked[0].GetString("title") != "mcp__My_server__where" {
		t.Errorf("asked %v", a.asked)
	}
	// The owner's computer learns names and tools, not how they are reached.
	raw, _ := json.Marshal(r.recorded("session/new")[0])
	for _, bad := range []string{"s3cret-key", "web-key", web.URL, "SHARE_FAKE_MCP", "no-such-program"} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("%q got through", bad)
		}
	}
	var names []string
	for _, x := range r.recorded("session/new")[0]["mcpServers"].([]any) {
		names = append(names, x.(map[string]any)["name"].(string))
	}
	if !slices.Equal(names, []string{"project", "My_server", "project_2", "web"}) {
		t.Errorf("servers %v", names)
	}
	if !strings.Contains(string(raw), "did not start") || !strings.Contains(string(raw), "broken one") {
		t.Error("the agent is not told of the one that did not start")
	}

	a.allow = func(*jsjson.Object) bool { return false }
	if text, _ := a.say(id, `["web","where",{}]`); strings.Contains(text, "cwd=") || !strings.Contains(text, "does not want") {
		t.Errorf("refused: %s", text)
	}
	a.allow = func(*jsjson.Object) bool { return true }
	if text, _ := a.say(id, `["web","long",{}]`); strings.Count(text, "x") > maxResultText+1000 || !strings.Contains(text, "left out") || strings.Contains(text, "structuredContent") {
		t.Errorf("long: %d", len(text))
	}
	// A server the agent was not given, or a tool it has not.
	if text, _ := a.say(id, `["web","other",{}]`); !strings.Contains(text, "unknown tool") {
		t.Error(text)
	}
	out, err := r.openSession().callTool(context.Background(), "nobody", "where", nil, "x")
	if s := fmt.Sprint(out, err); !strings.Contains(s, "stopped before it ran") {
		t.Errorf("out of a turn: %s", s)
	}
}

func TestStopEndsAServersCall(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	cwd := project(t)
	a := startAlma(t, file)
	a.begin()
	id := a.openWith(cwd, "session/new", "", stdioServer("fake"))
	go func() {
		for range 100 {
			if _, err := os.Stat(filepath.Join(cwd, "slow-began")); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		_ = a.conn.SendNotification("session/cancel", jsjson.Obj("sessionId", id))
	}()
	began := time.Now()
	if _, reason := a.say(id, `["fake","slow",{}]`); reason != "cancelled" || time.Since(began) > 15*time.Second {
		t.Fatalf("%s after %v", reason, time.Since(began))
	}
}

// Alma opens a chat again in the same agent once it gets its first MCP tools,
// and opens a new one there when the old cannot be gone on with.
func TestAChatOpensAgainWithServers(t *testing.T) {
	r := newRig(t)
	file, _ := r.join()
	cwd := project(t)
	a := startAlma(t, file)
	a.begin()
	id := a.openWith(cwd, "session/new", "")
	if text, _ := a.say(id, `["project","Read",{"file_path":"note.txt"}]`); !strings.Contains(text, "guest note") {
		t.Fatal(text)
	}
	if again := a.openWith(cwd, "session/resume", id, stdioServer("fake")); again != id && again != "" {
		t.Fatalf("went on as %q", again)
	}
	if text, _ := a.say(id, `["fake","where",{}]`, `["project","Read",{"file_path":"note.txt"}]`); !strings.Contains(text, "s3cret-key") || !strings.Contains(text, "guest note") {
		t.Fatal(text)
	}
	if _, err := a.call("session/resume", jsjson.Obj("sessionId", "gone", "cwd", cwd, "mcpServers", []any{})); err == nil {
		t.Fatal("went on with a chat that is not there")
	}
	id = a.openWith(cwd, "session/new", "", stdioServer("fake"))
	if text, _ := a.say(id, `["fake","where",{}]`); !strings.Contains(text, "s3cret-key") {
		t.Fatal(text)
	}
	if n := len(r.host.sessions); n != 1 {
		t.Fatalf("%d chats", n)
	}
}

func TestServerNames(t *testing.T) {
	taken := map[string]bool{}
	for _, c := range [][2]string{{"acp-ai-sdk-tools", "acp-ai-sdk-tools"}, {"workspace", "workspace_2"}, {"project", "project_2"},
		{"a__b", "a_b"}, {"a.b", "a_b_2"}, {"数据库", "server"}, {"工具", "server_2"}, {strings.Repeat("n", 90), strings.Repeat("n", 56)}} {
		got := agentName(c[0], func(s string) bool { return taken[s] })
		if got != c[1] || !validServer(got) {
			t.Errorf("%s: %s", c[0], got)
		}
		taken[got] = true
	}
	for _, bad := range []string{"", "project", "workspace", "a__b", "a/b", "../x"} {
		if _, err := guestTools([]Server{{Name: bad}}); err == nil {
			t.Errorf("%q is a server", bad)
		}
	}
	if _, err := guestTools([]Server{{Name: "a"}, {Name: "a"}}); err == nil {
		t.Error("two servers of one name")
	}
}

// Each of the agent's connections counts its requests from 0.
func TestServersCallsAreTheirOwn(t *testing.T) {
	both := make(chan string, 2)
	m, err := startMCP(func(ctx context.Context, server, name string, _ json.RawMessage, _ string) (toolResult, error) {
		both <- server
		<-ctx.Done()
		return toolResult{}, ctx.Err()
	}, map[string][]any{"a": {map[string]any{"name": "t"}}, "b": {map[string]any{"name": "t"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.close()
	post := func(server, body string) string {
		req, _ := http.NewRequest("POST", m.url+server, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+m.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.Status + string(b)
	}
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t"}}`
	doneA, doneB := make(chan string, 1), make(chan string, 1)
	go func() { doneA <- post("a", call) }()
	go func() { doneB <- post("b", call) }()
	<-both
	<-both
	post("a", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	select {
	case <-doneA:
	case <-time.After(5 * time.Second):
		t.Fatal("a's call was not stopped")
	}
	select {
	case s := <-doneB:
		t.Fatalf("b's call was stopped as well: %s", s)
	case <-time.After(100 * time.Millisecond):
	}
	post("b", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	<-doneB
	if s := post("c", call); !strings.HasPrefix(s, "404") {
		t.Error(s)
	}
}

func TestServerEnvironment(t *testing.T) {
	t.Setenv("SHARE_TEST_OWN", "from alma")
	cfg, err := serverConfig("/w", jsjson.Obj("name", "x", "command", "c", "args", []any{"1"}, "env", []any{jsjson.Obj("name", "PATH", "value", "/only")}))
	if err != nil {
		t.Fatal(err)
	}
	v, _ := cfg.Get("env")
	b, _ := json.Marshal(v)
	if !strings.Contains(string(b), `"SHARE_TEST_OWN":"from alma"`) || !strings.Contains(string(b), `"PATH":"/only"`) {
		t.Errorf("env %s", b)
	}
	if runtime.GOOS == "windows" && strings.Contains(string(b), `"Path"`) {
		t.Error("two PATHs")
	}
}
