package mcpclient

import (
	"context"
	"errors"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

// Conn is one connected MCP server outside the Manager and its mcp.json.
type Conn struct {
	conn *rpc
	ring *stderrRing
}

// Dial starts (command, args, env, cwd) or connects to (url, headers) the
// server cfg describes, as the Manager does, and shakes hands with it.
func Dial(name string, cfg *jsonx.Object, timeout time.Duration) (*Conn, error) {
	m, c := &Manager{}, &Conn{ring: &stderrRing{}}
	var err error
	if cfg.Has("command") {
		c.conn, _, err = m.connectStdio(cfg, c.ring, timeout.Seconds())
	} else {
		c.conn, _, err = m.connectRemote(name, cfg, timeout.Seconds())
	}
	if err != nil {
		return nil, errors.New(c.ring.format(err))
	}
	return c, nil
}

// Tools is every tool the server has.
func (c *Conn) Tools(timeout time.Duration) ([]*jsonx.Object, error) {
	res, err := listAll(c.conn, "tools/list", "tools", "tools", timeout.Seconds())
	if err != nil {
		return nil, err
	}
	tools, _, err := parseTools(res)
	return tools, err
}

// Call runs a tool; the result is CallToolResult's. Ending ctx cancels it.
func (c *Conn) Call(ctx context.Context, tool string, args *jsonx.Object, timeout time.Duration) (*jsonx.Object, error) {
	p := jsonx.NewObject()
	p.Set("name", tool)
	if args != nil {
		p.Set("arguments", args)
	}
	res, err := c.conn.request(ctx, "tools/call", p, timeout)
	if err != nil {
		return nil, err
	}
	return callToolResult(res)
}

// Close ends the connection, and a server that was started.
func (c *Conn) Close() { c.conn.close() }
