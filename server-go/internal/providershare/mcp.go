package providershare

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// toolCaller runs one call on the guest's computer. It must stop the call when
// ctx ends.
type toolCaller func(ctx context.Context, name string, args json.RawMessage, callID string) (content []any, isError bool, err error)

// mcpEndpoint is the agent's one MCP server, on 127.0.0.1 with a token of its
// own per session.
type mcpEndpoint struct {
	token  string
	call   toolCaller
	srv    *http.Server
	url    string
	listed chan struct{} // closed once the agent has the tools
	once   sync.Once

	mu    sync.Mutex
	calls map[string]context.CancelFunc // by JSON-RPC id
}

// keepAlive is how often a waiting call says so: Claude Code gives up on a
// call that has sent nothing for a minute. Tests shorten it.
var keepAlive = 15 * time.Second

func startMCP(call toolCaller) (*mcpEndpoint, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	m := &mcpEndpoint{token: randomText(32), call: call, url: "http://" + ln.Addr().String() + "/mcp",
		listed: make(chan struct{}), calls: map[string]context.CancelFunc{}}
	m.srv = &http.Server{Handler: m, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = m.srv.Serve(ln) }()
	return m, nil
}

func (m *mcpEndpoint) close() { _ = m.srv.Close() }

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
			if stop := m.calls[string(p.RequestID)]; stop != nil {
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
			"capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": toolServer, "version": "1"}}))
	case "ping":
		reply(rpcReply(msg.ID, map[string]any{}))
	case "tools/list":
		reply(rpcReply(msg.ID, map[string]any{"tools": toolList()}))
		m.once.Do(func() { close(m.listed) })
	case "tools/call":
		m.toolCall(w, r, msg)
	default:
		reply(rpcError(msg.ID, -32601, "method not found"))
	}
}

func (m *mcpEndpoint) toolCall(w http.ResponseWriter, r *http.Request, msg rpcMessage) {
	var p struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"arguments"`
		Meta map[string]any  `json:"_meta"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil || !isTool(p.Name) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(rpcError(msg.ID, -32602, "unknown tool"))
		return
	}
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	id := string(msg.ID)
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
		content, isError, err := m.call(ctx, p.Name, p.Args, callID)
		if err != nil {
			content, isError = []any{map[string]any{"type": "text", "text": err.Error()}}, true
		}
		done <- rpcReply(msg.ID, map[string]any{"content": content, "isError": isError})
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
