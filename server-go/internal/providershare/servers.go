package providershare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yetone/alma/server-go/ai/jsjson"
	"github.com/yetone/alma/server-go/internal/jsonx"
	"github.com/yetone/alma/server-go/internal/mcpclient"
)

// The guest's own MCP servers run on the guest's computer. The owner's gets
// their names and tools, never a command, an address or a key, and gives the
// agent a server of the same name that sends each call back here.

// Server is one of them as the owner's computer gets it.
type Server struct {
	Name  string           `json:"name"`
	Tools []map[string]any `json:"tools"`
}

const (
	maxServers     = 64
	maxServerTools = 2 << 20 // bytes of one server's tool list
	maxServerReply = 24 << 20
)

// serverStart is how long a server may take to start and list its tools: npx
// may have to fetch it first. Tests shorten it.
var serverStart = 60 * time.Second

var serverName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// validServer reports whether the agent can have a server of this name.
// Claude Code keeps "workspace" for itself, and "__" ends a name in its tools'.
func validServer(name string) bool {
	return serverName.MatchString(name) && !strings.Contains(name, "__") && name != toolServer && name != "workspace"
}

var notInName = regexp.MustCompile(`[^A-Za-z0-9-]+`)

// agentName is a server's name as the agent can have it, unlike the taken ones.
func agentName(name string, taken func(string) bool) string {
	base := strings.Trim(notInName.ReplaceAllString(name, "_"), "_")
	if len(base) > 56 {
		base = strings.Trim(base[:56], "_")
	}
	if base == "" {
		base = "server"
	}
	out := base
	for i := 2; !validServer(out) || taken(out); i++ {
		out = base + "_" + strconv.Itoa(i)
	}
	return out
}

// guestServers are the MCP servers of one chat, on the guest's computer.
type guestServers struct {
	list    []Server
	missing []string // did not start, by the names the person gave them
	conns   map[string]*mcpclient.Conn
}

// openServers starts or connects to every server of session/new's mcpServers.
// One that fails is left out: the chat goes on without it.
func openServers(cwd string, entries []any) *guestServers {
	g := &guestServers{conns: map[string]*mcpclient.Conn{}}
	type opened struct {
		name  string
		conn  *mcpclient.Conn
		tools []map[string]any
		err   error
	}
	all := make([]opened, len(entries))
	var wg sync.WaitGroup
	for i, e := range entries {
		o, _ := e.(*jsjson.Object)
		all[i].name = o.GetString("name")
		if i >= maxServers {
			all[i].err = errors.New("too many MCP servers")
			continue
		}
		wg.Go(func() { all[i].conn, all[i].tools, all[i].err = openServer(cwd, o) })
	}
	wg.Wait()
	for _, x := range all {
		if x.err != nil {
			log.Printf("[provider-share] MCP server %q: %v", x.name, x.err)
			g.missing = append(g.missing, x.name)
			continue
		}
		name := agentName(x.name, func(s string) bool { return g.conns[s] != nil })
		g.conns[name] = x.conn
		g.list = append(g.list, Server{Name: name, Tools: x.tools})
	}
	return g
}

func openServer(cwd string, entry *jsjson.Object) (*mcpclient.Conn, []map[string]any, error) {
	cfg, err := serverConfig(cwd, entry)
	if err != nil {
		return nil, nil, err
	}
	until := time.Now().Add(serverStart)
	conn, err := mcpclient.Dial(entry.GetString("name"), cfg, serverStart)
	if err != nil {
		return nil, nil, err
	}
	list, err := conn.Tools(max(time.Until(until), time.Second))
	if err != nil {
		go conn.Close()
		return nil, nil, err
	}
	tools, size := []map[string]any{}, 0
	for _, t := range list {
		b := jsonx.Marshal(t)
		var m map[string]any
		if size += len(b); size > maxServerTools {
			go conn.Close()
			return nil, nil, errors.New("its list of tools is too long")
		}
		if json.Unmarshal(b, &m) == nil {
			tools = append(tools, m)
		}
	}
	return conn, tools, nil
}

// serverConfig is an entry of session/new's mcpServers as mcp.json has it.
func serverConfig(cwd string, entry *jsjson.Object) (*jsonx.Object, error) {
	pairs := func(key string) *jsonx.Object {
		out := jsonx.NewObject()
		v, _ := entry.Get(key)
		list, _ := v.([]any)
		for _, x := range list {
			if o, ok := x.(*jsjson.Object); ok {
				out.Set(o.GetString("name"), o.GetString("value"))
			}
		}
		return out
	}
	cfg := jsonx.NewObject()
	if u := entry.GetString("url"); u != "" {
		// Alma calls every address "sse"; most speak streamable HTTP, which
		// is tried first when no transport is named.
		cfg.Set("url", u)
		cfg.Set("headers", pairs("headers"))
		return cfg, nil
	}
	command := entry.GetString("command")
	if command == "" {
		return nil, errors.New("it has no command and no address")
	}
	args := []any{}
	if v, ok := entry.Get("args"); ok {
		args, _ = v.([]any)
	}
	// Claude Code starts a server with all of its own environment.
	env := jsonx.NewObject()
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			env.Set(k, v)
		}
	}
	own := pairs("env")
	for _, k := range own.Keys() {
		for _, have := range env.Keys() { // Windows: Path and PATH are one
			if have != k && strings.EqualFold(have, k) && os.PathSeparator == '\\' {
				env.Delete(have)
			}
		}
		env.Set(k, own.Val(k))
	}
	cfg.Set("command", command)
	cfg.Set("args", args)
	cfg.Set("env", env)
	cfg.Set("cwd", cwd)
	return cfg, nil
}

func (g *guestServers) has(server, tool string) bool {
	for _, s := range g.list {
		if s.Name != server {
			continue
		}
		for _, t := range s.Tools {
			if t["name"] == tool {
				return true
			}
		}
	}
	return false
}

// call runs a tool the person has allowed. An error is a result as well: the
// agent reads why.
func (g *guestServers) call(ctx context.Context, server, tool string, args *jsjson.Object) toolResult {
	fail := func(msg string) toolResult { return toolResult{Content: textResult(msg), IsError: true} }
	var in *jsonx.Object
	if args != nil {
		b, err := jsjson.Marshal(args)
		if err != nil {
			return fail(err.Error())
		}
		v, err := jsonx.Parse(b)
		if err != nil {
			return fail(err.Error())
		}
		in, _ = jsonx.AsObject(v)
	}
	res, err := g.conns[server].Call(ctx, tool, in, 24*time.Hour)
	if ctx.Err() != nil {
		return fail("The call was stopped.")
	}
	if err != nil {
		return fail(fmt.Sprintf("The MCP server %s: %v", server, err))
	}
	b := jsonx.Marshal(res)
	if len(b) > maxServerReply {
		return fail("The result is too long to send. Ask for less.")
	}
	var out toolResult
	if err := json.Unmarshal(b, &out); err != nil {
		return fail(err.Error())
	}
	left, cut := maxResultText, false
	for _, x := range out.Content {
		c, _ := x.(map[string]any)
		s, ok := c["text"].(string)
		if !ok {
			continue
		}
		if len(s) > left {
			c["text"] = strings.ToValidUTF8(s[:left], "") + "\n[The rest was left out: the result is too long. Ask for less.]"
			left, cut = 0, true
			continue
		}
		left -= len(s)
	}
	if s, _ := json.Marshal(out.Structured); cut || len(s) > maxResultText {
		out.Structured = nil
	}
	if len(out.Content) == 0 && out.Structured == nil {
		out.Content = textResult("")
	}
	return out
}

func (g *guestServers) close() {
	if g == nil {
		return
	}
	var wg sync.WaitGroup
	for _, c := range g.conns {
		wg.Go(c.Close)
	}
	wg.Wait()
}

// toolResult is what a call gave, as MCP has it.
type toolResult struct {
	Content    []any `json:"content"`
	Structured any   `json:"structuredContent,omitempty"`
	IsError    bool  `json:"isError"`
}
