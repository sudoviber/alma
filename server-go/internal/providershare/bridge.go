package providershare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/yetone/alma/server-go/ai/acp"
	"github.com/yetone/alma/server-go/ai/jsjson"
	"github.com/yetone/alma/server-go/internal/turns"
)

// bridge is an ACP agent on stdio. What it is asked it asks the computer that
// shares the provider; what the agent there wants done it does here.
type bridge struct {
	joined Joined
	client *http.Client    // to the owner's computer, and no other
	acp    *acp.Connection // Alma
	link   *link
	name   string          // the link's
	peer   *acp.Connection // the owner's computer

	mu       sync.Mutex
	why      error // why the link has ended
	session  string
	early    []any // updates that came before the chat had its id
	exec     *executor
	servers  *guestServers // the person's MCP servers
	running  map[int]context.CancelFunc
	stopped  map[int]bool // cancelled before they began
	turns    int          // messages of Alma's under way
	open     bool         // tools may run: a turn is on, and was not stopped
	dialOnce sync.Once
	dialErr  error
	ended    chan struct{}
	ready    chan struct{} // both connections are set
}

// RunBridge serves in and out until Alma closes them or the share ends.
func RunBridge(file string, in io.Reader, out io.Writer) error {
	j, err := readJoined(file)
	if err != nil {
		return fmt.Errorf("the shared provider's file cannot be read: %w", err)
	}
	if j.Pin == "" {
		return errors.New("the shared provider's file is not complete; add it again with a new link")
	}
	b := &bridge{joined: j, client: pinned(j.Pin), link: newLink(), name: randomText(16), running: map[int]context.CancelFunc{}, stopped: map[int]bool{}, ended: make(chan struct{}), ready: make(chan struct{})}
	defer turns.KillShells()
	defer func() {
		b.mu.Lock()
		g := b.servers
		b.mu.Unlock()
		g.close()
	}()
	b.peer = acp.NewConnection(b.link, b.link, b.onPeerRequest, b.onPeerNote)
	b.acp = acp.NewConnection(in, out, b.onAlmaRequest, b.onAlmaNote)
	close(b.ready)
	select {
	case <-b.acp.Done():
		_ = b.link.Close()
		// The close frame tells the owner's computer to end the agent now
		// rather than wait for us to come back.
		time.Sleep(200 * time.Millisecond)
		return nil
	case <-b.ended:
		// What waits for an answer gets it (failed) before Alma sees the exit.
		time.Sleep(500 * time.Millisecond)
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.why
	}
}

func (b *bridge) end(err error) {
	b.mu.Lock()
	if b.why != nil {
		b.mu.Unlock()
		return
	}
	b.why = err
	for _, stop := range b.running {
		stop()
	}
	b.mu.Unlock()
	_ = b.link.Close()
	close(b.ended)
}

// ---- the connection ----

// answerWait is how long one address gets to answer.
var answerWait = 8 * time.Second

// watchConnect notes in met that the other computer took a connection. One
// that takes it and then says nothing is most often a firewall: macOS accepts
// for an app it has not been told to allow, and holds the data back.
func watchConnect(ctx context.Context, met *atomic.Bool) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{ConnectDone: func(_, _ string, err error) {
		if err == nil {
			met.Store(true)
		}
	}})
}

// unreachable says why no address of a computer answered.
func unreachable(who string, met, stranger bool) error {
	if stranger {
		return fmt.Errorf("%s cannot be reached: another computer has its address on this network", who)
	}
	if met {
		return fmt.Errorf("%s is there, but its Alma does not answer. A firewall on it may be holding Alma back: allow Alma there (on a Mac: System Settings > Network > Firewall), then try again", who)
	}
	return fmt.Errorf("%s cannot be reached. Check that it is on, that sharing is on in its Alma, that both computers are on the same network or on Tailscale, and that no firewall on it holds Alma back", who)
}

// refusal is an answer that trying again would not change.
type refusal struct{ msg string }

func (r *refusal) Error() string { return r.msg }

func (b *bridge) dial(ctx context.Context) (*websocket.Conn, uint64, error) {
	var met atomic.Bool
	stranger := false
	for _, host := range b.joined.Hosts {
		dctx, cancel := context.WithTimeout(watchConnect(ctx, &met), answerWait)
		conn, resp, err := websocket.Dial(dctx, "wss://"+host+"/share/v1/session", &websocket.DialOptions{
			HTTPClient: b.client, CompressionMode: websocket.CompressionContextTakeover,
			HTTPHeader: http.Header{"Authorization": {"Bearer " + b.joined.Token}, headerLink: {b.name},
				headerSeen: {strconv.FormatUint(b.link.received(), 10)}},
		})
		cancel()
		if err == nil {
			seen, err := strconv.ParseUint(resp.Header.Get(headerSeen), 10, 64)
			if err != nil {
				_ = conn.CloseNow()
				return nil, 0, &refusal{"the other computer answered something else than Alma would"}
			}
			return conn, seen, nil
		}
		stranger = stranger || errors.Is(err, errStranger)
		if resp != nil {
			switch resp.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden, http.StatusGone, http.StatusTooManyRequests:
				var e struct{ Error string }
				_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
				if e.Error != "" {
					return nil, 0, &refusal{e.Error}
				}
			}
		}
	}
	return nil, 0, unreachable(b.owner(), met.Load(), stranger)
}

// connect makes the first connection and keeps it up from then on.
func (b *bridge) connect(ctx context.Context) error {
	b.dialOnce.Do(func() {
		conn, seen, err := b.dial(ctx)
		if err != nil {
			b.dialErr = err
			return
		}
		go b.keep(conn, seen)
	})
	return b.dialErr
}

func (b *bridge) owner() string {
	if b.joined.Owner != "" {
		return b.joined.Owner
	}
	return "The computer that shares this provider"
}

func (b *bridge) keep(conn *websocket.Conn, seen uint64) {
	for {
		err := b.link.serve(conn, seen)
		var ce websocket.CloseError
		if errors.As(err, &ce) && (ce.Code == closeTakenBack || ce.Code == closeAgentGone) {
			b.end(errors.New(b.owner() + ": " + ce.Reason))
			return
		}
		wait := 300 * time.Millisecond
		for {
			select {
			case <-b.link.done:
				b.end(errLinkClosed)
				return
			case <-time.After(wait):
			}
			wait = min(wait*2, 5*time.Second)
			if b.link.down() > reconnectGrace {
				b.end(fmt.Errorf("the connection to %s was lost", b.owner()))
				return
			}
			if conn, seen, err = b.dial(context.Background()); err == nil {
				break
			}
			var r *refusal
			if errors.As(err, &r) {
				b.end(r)
				return
			}
		}
	}
}

// ask sends a request to the owner's computer; an error says why in words.
func (b *bridge) ask(ctx context.Context, method string, params any) (*jsjson.Object, error) {
	if err := b.connect(ctx); err != nil {
		return nil, plain(err)
	}
	v, err := b.peer.SendRequest(ctx, method, params)
	if err != nil {
		if errors.Is(err, acp.ErrConnectionClosed) || errors.Is(err, errLinkClosed) {
			b.mu.Lock()
			why := b.why
			b.mu.Unlock()
			if why == nil {
				why = err
			}
			return nil, plain(why)
		}
		return nil, err
	}
	o, _ := v.(*jsjson.Object)
	if o == nil {
		o = jsjson.NewObject()
	}
	return o, nil
}

// ---- Alma's side: an ACP agent ----

func (b *bridge) onAlmaRequest(ctx context.Context, method string, params any) (any, error) {
	<-b.ready
	p, _ := params.(*jsjson.Object)
	switch method {
	case "initialize":
		if err := b.connect(ctx); err != nil {
			return nil, plain(err)
		}
		return jsjson.Obj("protocolVersion", 1,
			"agentCapabilities", jsjson.Obj("loadSession", false,
				"promptCapabilities", jsjson.Obj("image", true, "embeddedContext", true),
				"sessionCapabilities", jsjson.Obj("resume", jsjson.NewObject(), "close", jsjson.NewObject())),
			// The adapter's name: Alma knows by it how to give the system prompt.
			"agentInfo", jsjson.Obj("name", "acp-extension-claude", "title", "Claude Agent", "version", "0"),
			"authMethods", []any{}), nil
	case "session/new":
		return b.start(ctx, p, "")
	case "session/resume":
		return b.start(ctx, p, p.GetString("sessionId"))
	case "session/prompt":
		prompt, _ := p.Get("prompt")
		b.mu.Lock()
		b.turns++
		b.open = true
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			if b.turns--; b.turns == 0 {
				b.open = false
			}
			b.mu.Unlock()
		}()
		return b.ask(ctx, msgPrompt, jsjson.Obj("prompt", prompt))
	case "session/set_config_option":
		value, _ := p.Get("value")
		return b.ask(ctx, msgConfig, jsjson.Obj("id", p.GetString("configId"), "value", value))
	case "session/close":
		go b.end(errors.New("closed"))
		return jsjson.NewObject(), nil
	}
	return nil, acp.MethodNotFound(method)
}

func (b *bridge) onAlmaNote(_ context.Context, method string, _ any) error {
	<-b.ready
	if method == "session/cancel" {
		// The calls here stop at once, without waiting for the other computer
		// to say so, and none begins until the next message.
		b.mu.Lock()
		b.open = false
		for _, stop := range b.running {
			stop()
		}
		b.mu.Unlock()
		return b.peer.SendNotification(msgStop, nil)
	}
	return nil
}

func (b *bridge) start(ctx context.Context, p *jsjson.Object, resume string) (any, error) {
	cwd := p.GetString("cwd")
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return nil, plain(fmt.Errorf("the project folder %s is not on this computer", cwd))
	}
	var more []string
	if v, ok := p.Get("additionalDirectories"); ok {
		_ = into(v, &more)
	}
	system := ""
	if v, ok := p.Get("_meta"); ok {
		meta, _ := v.(*jsjson.Object)
		v, _ = meta.Get("systemPrompt")
		sp, _ := v.(*jsjson.Object)
		system = sp.GetString("append")
	}
	ex := newExecutor(cwd, more, b.approve)
	v, _ := p.Get("mcpServers")
	entries, _ := v.([]any)
	// Alma opens a chat again in the same agent when it gets its first MCP
	// tools: the servers are started anew, as Claude Code would.
	b.mu.Lock()
	old := b.servers
	b.servers, b.session, b.early = nil, "", nil
	b.mu.Unlock()
	old.close()
	servers := openServers(cwd, entries)
	b.mu.Lock()
	b.exec, b.servers = ex, servers
	b.mu.Unlock()
	facts := gatherFacts(ctx, cwd, more, ex.tools.Shell.Shell)
	facts.Missing = servers.missing
	resp, err := b.ask(ctx, msgStart, startParams{Facts: facts, System: system, Resume: resume, Servers: servers.list})
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.session = resp.GetString("sessionId")
	b.mu.Unlock()
	time.AfterFunc(50*time.Millisecond, func() { // once Alma has the answer
		b.mu.Lock()
		early := b.early
		b.early = nil
		b.mu.Unlock()
		for _, u := range early {
			b.update(u)
		}
	})
	return resp, nil
}

func (b *bridge) sessionID() string { b.mu.Lock(); defer b.mu.Unlock(); return b.session }

func (b *bridge) update(u any) error {
	return b.acp.SendNotification("session/update", jsjson.Obj("sessionId", b.sessionID(), "update", u))
}

// approve asks through Alma, as any ACP agent asks.
func (b *bridge) approve(ctx context.Context, name string, args *jsjson.Object, callID string) (bool, string) {
	c := cardOf(name, args.ToMap())
	call := jsjson.Obj("toolCallId", callID, "title", c.Title, "kind", c.Kind, "status", "pending", "rawInput", args)
	if c.Content != nil {
		call.Set("content", c.Content)
	}
	v, err := b.acp.SendRequest(ctx, "session/request_permission", jsjson.Obj("sessionId", b.sessionID(), "toolCall", call,
		"options", []any{
			jsjson.Obj("kind", "allow_once", "name", "Allow", "optionId", "allow"),
			jsjson.Obj("kind", "reject_once", "name", "Reject", "optionId", "reject"),
		}))
	if err != nil {
		return false, "The user could not be asked, so this did not run."
	}
	resp, _ := v.(*jsjson.Object)
	o, _ := resp.Get("outcome")
	outcome, _ := o.(*jsjson.Object)
	return outcome.GetString("outcome") == "selected" && outcome.GetString("optionId") == "allow", ""
}

// serverCall runs a tool of one of the person's MCP servers. Each call is asked
// about, as Claude Code asks: what such a tool does only its server knows.
func (b *bridge) serverCall(ctx context.Context, g *guestServers, server, tool string, args *jsjson.Object, callID string) toolResult {
	fail := func(msg string) toolResult { return toolResult{Content: textResult(msg), IsError: true} }
	if g == nil || !g.has(server, tool) {
		return fail("Unknown tool: " + server + " " + tool)
	}
	if args == nil {
		args = jsjson.NewObject()
	}
	if ok, why := b.approve(ctx, "mcp__"+server+"__"+tool, args, callID); !ok {
		if why == "" {
			why = refused
		}
		return fail(why)
	}
	if ctx.Err() != nil {
		return fail("The call was stopped before it ran.")
	}
	return g.call(ctx, server, tool, args)
}

// ---- the other computer's side ----

func (b *bridge) onPeerNote(_ context.Context, method string, params any) error {
	<-b.ready
	p, _ := params.(*jsjson.Object)
	switch method {
	case msgUpdate:
		u, _ := p.Get("update")
		b.mu.Lock()
		if b.session == "" {
			b.early = append(b.early, u)
			b.mu.Unlock()
			return nil
		}
		b.mu.Unlock()
		return b.update(u)
	case msgCancel:
		v, _ := p.Get("id")
		n, _ := v.(float64)
		b.mu.Lock()
		if stop := b.running[int(n)]; stop != nil {
			stop()
		} else {
			b.stopped[int(n)] = true
		}
		b.mu.Unlock()
	}
	return nil
}

func (b *bridge) onPeerRequest(ctx context.Context, method string, params any) (any, error) {
	<-b.ready
	p, _ := params.(*jsjson.Object)
	switch method {
	case msgTool:
		v, _ := p.Get("id")
		n, _ := v.(float64)
		id := int(n)
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		b.mu.Lock()
		ex, servers, gone := b.exec, b.servers, b.stopped[id] || b.why != nil || !b.open
		delete(b.stopped, id)
		b.running[id] = stop
		b.mu.Unlock()
		defer func() { b.mu.Lock(); delete(b.running, id); b.mu.Unlock() }()
		if gone || ex == nil {
			return nil, plain(errors.New("the call was stopped before it ran"))
		}
		raw, _ := p.Get("args")
		args, _ := raw.(*jsjson.Object)
		callID := p.GetString("call")
		if callID == "" {
			callID = "share-" + strconv.Itoa(id)
		}
		if server := p.GetString("server"); server != "" {
			return b.serverCall(ctx, servers, server, p.GetString("name"), args, callID), nil
		}
		content, isError := ex.run(ctx, p.GetString("name"), args, callID)
		return toolResult{Content: content, IsError: isError}, nil
	case msgAsk:
		b.mu.Lock()
		open := b.open
		b.mu.Unlock()
		if !open {
			return nil, plain(errors.New("no turn is on"))
		}
		q := p.Clone()
		q.Set("sessionId", b.sessionID())
		return b.acp.SendRequest(ctx, "elicitation/create", q)
	}
	return nil, acp.MethodNotFound(method)
}

// ---- joining ----

// Join trades a link for a share: the file the bridge reads is written to
// dir, and the models are what the new provider offers.
func Join(ctx context.Context, dir, link string) (j Joined, file string, models []Model, err error) {
	hosts, code, pin, err := parseLink(link)
	if err != nil {
		return j, "", nil, err
	}
	client := pinned(pin)
	defer client.CloseIdleConnections()
	body, _ := json.Marshal(map[string]string{"code": code})
	var met atomic.Bool
	stranger := false
	for i, host := range hosts {
		rctx, cancel := context.WithTimeout(watchConnect(ctx, &met), answerWait)
		req, rerr := http.NewRequestWithContext(rctx, http.MethodPost, "https://"+host+"/share/v1/join", strings.NewReader(string(body)))
		if rerr != nil {
			cancel()
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, rerr := client.Do(req)
		if rerr != nil {
			stranger = stranger || errors.Is(rerr, errStranger)
			cancel()
			continue
		}
		var out struct {
			Token, Owner, Error string
			Models              []Model
			Hosts               []string
		}
		derr := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
		resp.Body.Close()
		cancel()
		if out.Error != "" {
			return j, "", nil, errors.New(out.Error)
		}
		if derr != nil || resp.StatusCode != http.StatusOK || out.Token == "" {
			return j, "", nil, errors.New("no Alma that shares answers at this address")
		}
		j = Joined{ID: randomID(), Owner: out.Owner, Token: out.Token, Pin: pin, Hosts: []string{host}}
		for _, h := range append(append([]string{}, hosts[:i]...), append(hosts[i+1:], out.Hosts...)...) {
			if validHost(h) && !contains(j.Hosts, h) {
				j.Hosts = append(j.Hosts, h)
			}
		}
		file = joinedFile(dir, j.ID)
		b, _ := json.MarshalIndent(j, "", "  ")
		if err := writePrivate(file, b); err != nil {
			return j, "", nil, err
		}
		return j, file, out.Models, nil
	}
	return j, "", nil, unreachable("the computer that made this link", met.Load(), stranger)
}
