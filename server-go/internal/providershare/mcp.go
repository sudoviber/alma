package providershare

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// toolCaller runs one call on the guest's computer. It must stop the call when
// ctx ends.
// server is "" for the project's own tools.
type toolCaller func(ctx context.Context, server, name string, args json.RawMessage, callID string) (toolResult, error)

// mcpEndpoint is the agent's MCP servers, on 127.0.0.1 with a token of its own
// per session: the project's tools, and each of the guest's servers.
type mcpEndpoint struct {
	token  string
	call   toolCaller
	srv    *http.Server
	url    string           // a server's name goes behind it
	tools  map[string][]any // by server; not changed after the start
	listed chan struct{}    // closed once the agent has the project's tools
	all    chan struct{}    // closed once it has every server's

	mu    sync.Mutex
	asked map[string]bool               // servers whose tools it has
	calls map[string]context.CancelFunc // by server and JSON-RPC id
}

// keepAlive is how often a waiting call says so: Claude Code gives up on a
// call that has sent nothing for a minute. Tests shorten it.
var keepAlive = 15 * time.Second

// guestTools are the guest's servers' tools by server, as the agent gets them.
func guestTools(servers []Server) (map[string][]any, error) {
	if len(servers) > maxServers {
		return nil, errors.New("too many MCP servers")
	}
	out := map[string][]any{}
	for _, s := range servers {
		if !validServer(s.Name) || out[s.Name] != nil {
			return nil, errors.New("an MCP server has a name that cannot be used")
		}
		list := []any{}
		for _, t := range s.Tools {
			// The agent would check the results against it, and one that was
			// cut short would not pass.
			delete(t, "outputSchema")
			list = append(list, wholeTool(t))
		}
		out[s.Name] = list
	}
	return out, nil
}

func startMCP(call toolCaller, guest map[string][]any) (*mcpEndpoint, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	m := &mcpEndpoint{token: randomText(32), call: call, url: "http://" + ln.Addr().String() + "/mcp/", tools: map[string][]any{toolServer: toolList()},
		listed: make(chan struct{}), all: make(chan struct{}), asked: map[string]bool{}, calls: map[string]context.CancelFunc{}}
	maps.Copy(m.tools, guest)
	m.srv = &http.Server{Handler: m, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = m.srv.Serve(ln) }()
	return m, nil
}

func (m *mcpEndpoint) close() { _ = m.srv.Close() }

// hasTools notes that the agent has a server's tools.
func (m *mcpEndpoint) hasTools(server string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.asked[server] {
		return
	}
	m.asked[server] = true
	if server == toolServer {
		close(m.listed)
	}
	if len(m.asked) == len(m.tools) {
		close(m.all)
	}
}

// serves reports whether the agent's name of a tool is one of a server here.
func (m *mcpEndpoint) serves(name string) bool {
	rest, ok := strings.CutPrefix(name, "mcp__")
	server, _, ok2 := strings.Cut(rest, "__")
	return ok && ok2 && m != nil && m.tools[server] != nil
}

func (m *mcpEndpoint) offers(server, tool string) bool {
	for _, t := range m.tools[server] {
		if t, ok := t.(map[string]any); ok && t["name"] == tool {
			return true
		}
	}
	return false
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func rpcReply(id json.RawMessage, result any) []byte {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	return b
}

func rpcError(id json.RawMessage, code int, msg string) []byte {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
	return b
}

func (m *mcpEndpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// A web page has no token, and is refused on its Origin as well.
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+m.token)) != 1 || r.Header.Get("Origin") != "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	server := strings.TrimPrefix(r.URL.Path, "/mcp/")
	if m.tools[server] == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMessage))
	if err != nil {
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
		return
	}
	var msg rpcMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(msg.ID) == 0 || string(msg.ID) == "null" {
		if msg.Method == "notifications/cancelled" {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			m.mu.Lock()
			if stop := m.calls[server+" "+string(p.RequestID)]; stop != nil {
				stop()
			}
			m.mu.Unlock()
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	reply := func(b []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}
	switch msg.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		reply(rpcReply(msg.ID, map[string]any{"protocolVersion": p.ProtocolVersion,
			"capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": server, "version": "1"}}))
	case "ping":
		reply(rpcReply(msg.ID, map[string]any{}))
	case "tools/list":
		reply(rpcReply(msg.ID, map[string]any{"tools": m.tools[server]}))
		m.hasTools(server)
	case "tools/call":
		m.toolCall(w, r, server, msg)
	default:
		reply(rpcError(msg.ID, -32601, "method not found"))
	}
}

func (m *mcpEndpoint) toolCall(w http.ResponseWriter, r *http.Request, server string, msg rpcMessage) {
	var p struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"arguments"`
		Meta map[string]any  `json:"_meta"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil || !m.offers(server, p.Name) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(rpcError(msg.ID, -32602, "unknown tool"))
		return
	}
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	id := server + " " + string(msg.ID) // each server's connection counts for itself
	if server == toolServer {
		server = ""
	}
	m.mu.Lock()
	if m.calls[id] != nil { // sent again while it still runs: it must not run twice
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(rpcError(msg.ID, -32600, "this call is already running"))
		return
	}
	m.calls[id] = stop
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.calls, id); m.mu.Unlock() }()

	callID, _ := p.Meta["claudecode/toolUseId"].(string)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	fl, _ := w.(http.Flusher)
	beat := func() {
		_, _ = io.WriteString(w, ": waiting\n\n")
		if fl != nil {
			fl.Flush()
		}
	}
	beat()
	done := make(chan []byte, 1)
	go func() {
		out, err := m.call(ctx, server, p.Name, p.Args, callID)
		if err != nil {
			out = toolResult{Content: textResult(err.Error()), IsError: true}
		}
		if out.Content == nil {
			out.Content = []any{}
		}
		done <- rpcReply(msg.ID, out)
	}()
	t := time.NewTicker(keepAlive)
	defer t.Stop()
	for {
		select {
		case b := <-done:
			_, _ = io.WriteString(w, "event: message\ndata: "+string(b)+"\n\n")
			return
		case <-t.C:
			beat()
		case <-r.Context().Done():
			stop()
			<-done
			return
		}
	}
}
