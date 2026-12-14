package custosdoor

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// defaultMCPCallTimeout bounds a synchronous MCP-CALL over doors.sock:
// default ask hold (330 s) + default worker exec (60 s) + 30 s slack (§7).
const defaultMCPCallTimeout = (330 + 60 + 30) * time.Second

type mcpState struct {
	mu       sync.RWMutex
	statuses map[string]ConnectorStatus
	tools    map[string][]ToolInfo
	subs     map[int]func([]ConnectorStatus, []ToolInfo)
	nextSub  int
}

func (c *Client) initMCP() {
	c.mcp = &mcpState{
		statuses: make(map[string]ConnectorStatus),
		tools:    make(map[string][]ToolInfo),
		subs:     make(map[int]func([]ConnectorStatus, []ToolInfo)),
	}
}

func (c *Client) handleMCPLine(line string) {
	switch {
	case strings.HasPrefix(line, "MCP-STATUS "):
		var list []ConnectorStatus
		if err := json.Unmarshal([]byte(line[11:]), &list); err != nil {
			c.log.Printf("WARN custos door: dropped malformed MCP-STATUS frame: %v", err)
			return
		}

		c.mcp.mu.Lock()
		c.mcp.statuses = make(map[string]ConnectorStatus, len(list))
		for _, st := range list {
			c.mcp.statuses[st.Name] = st
		}
		// Drop cached tool rows for connectors absent from the new
		// status set, mirroring the wholesale status replacement (#96).
		for name := range c.mcp.tools {
			if _, ok := c.mcp.statuses[name]; !ok {
				delete(c.mcp.tools, name)
			}
		}
		snapStatuses := c.statusesLocked()
		snapTools := c.listToolsLocked()
		subs := c.mcpSubscribersLocked()
		c.mcp.mu.Unlock()

		go dispatchMCPSubs(subs, snapStatuses, snapTools)

	case strings.HasPrefix(line, "MCP-TOOLS "):
		rest := strings.TrimPrefix(line, "MCP-TOOLS ")
		parts := strings.SplitN(rest, " ", 2)
		if len(parts) < 2 {
			c.log.Printf("WARN custos door: dropped malformed MCP-TOOLS frame")
			return
		}
		connName := strings.TrimSpace(parts[0])
		var tools []ToolInfo
		if err := json.Unmarshal([]byte(parts[1]), &tools); err != nil {
			c.log.Printf("WARN custos door: dropped malformed MCP-TOOLS JSON: %v", err)
			return
		}
		for i := range tools {
			tools[i].Connector = connName
		}

		c.mcp.mu.Lock()
		c.mcp.tools[connName] = tools
		snapStatuses := c.statusesLocked()
		snapTools := c.listToolsLocked()
		subs := c.mcpSubscribersLocked()
		c.mcp.mu.Unlock()

		go dispatchMCPSubs(subs, snapStatuses, snapTools)
	}
}

func dispatchMCPSubs(subs []func([]ConnectorStatus, []ToolInfo), statuses []ConnectorStatus, tools []ToolInfo) {
	for _, fn := range subs {
		fn(statuses, tools)
	}
}

func (c *Client) mcpSubscribersLocked() []func([]ConnectorStatus, []ToolInfo) {
	out := make([]func([]ConnectorStatus, []ToolInfo), 0, len(c.mcp.subs))
	for _, fn := range c.mcp.subs {
		out = append(out, fn)
	}
	return out
}

func (c *Client) statusesLocked() []ConnectorStatus {
	out := make([]ConnectorStatus, 0, len(c.mcp.statuses))
	for _, st := range c.mcp.statuses {
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func (c *Client) listToolsLocked() []ToolInfo {
	var readyNames []string
	for name, st := range c.mcp.statuses {
		if st.State == "ready" {
			readyNames = append(readyNames, name)
		}
	}
	sort.Strings(readyNames)
	var out []ToolInfo
	for _, name := range readyNames {
		out = append(out, c.mcp.tools[name]...)
	}
	return out
}

// Status returns current connector statuses via synchronous doors.sock STATUS command.
func (c *Client) Status(ctx context.Context) ([]ConnectorStatus, error) {
	c.cmdMu.Lock()
	defer c.cmdMu.Unlock()

	c.mu.Lock()
	s := c.sess
	c.mu.Unlock()
	if s == nil {
		return nil, ErrDoorDown
	}

	select {
	case <-s.ack:
	default:
	}

	_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := s.conn.Write([]byte("MCP-STATUS\n")); err != nil {
		s.conn.Close()
		return nil, fmt.Errorf("%w: %w", ErrDoorDown, err)
	}

	ackTimeout := c.opts.AckTimeout
	if d, ok := ctx.Deadline(); ok {
		if rem := time.Until(d); rem < ackTimeout && rem > 0 {
			ackTimeout = rem
		}
	}
	t := time.NewTimer(ackTimeout)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.dead:
		return nil, ErrDoorDown
	case <-t.C:
		s.conn.Close()
		return nil, errors.New("custos: door ack timed out")
	case line := <-s.ack:
		if strings.HasPrefix(line, "OK ") {
			var list []ConnectorStatus
			if err := json.Unmarshal([]byte(line[3:]), &list); err != nil {
				return nil, fmt.Errorf("custos: bad STATUS reply: %w", err)
			}
			return list, nil
		}
		if strings.HasPrefix(line, "ERR ") {
			return nil, mapMCPErr(strings.TrimPrefix(line, "ERR "))
		}
		return nil, fmt.Errorf("custos: unexpected reply %q", truncate(line))
	}
}

// Tools returns tools for the specified connector via synchronous doors.sock TOOLS command.
func (c *Client) Tools(ctx context.Context, name string) ([]ToolInfo, error) {
	c.cmdMu.Lock()
	defer c.cmdMu.Unlock()

	c.mu.Lock()
	s := c.sess
	c.mu.Unlock()
	if s == nil {
		return nil, ErrDoorDown
	}

	select {
	case <-s.ack:
	default:
	}

	_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := s.conn.Write([]byte("MCP-TOOLS " + name + "\n")); err != nil {
		s.conn.Close()
		return nil, fmt.Errorf("%w: %w", ErrDoorDown, err)
	}

	ackTimeout := c.opts.AckTimeout
	if d, ok := ctx.Deadline(); ok {
		if rem := time.Until(d); rem < ackTimeout && rem > 0 {
			ackTimeout = rem
		}
	}
	t := time.NewTimer(ackTimeout)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.dead:
		return nil, ErrDoorDown
	case <-t.C:
		s.conn.Close()
		return nil, errors.New("custos: door ack timed out")
	case line := <-s.ack:
		if strings.HasPrefix(line, "OK ") {
			var list []ToolInfo
			if err := json.Unmarshal([]byte(line[3:]), &list); err != nil {
				return nil, fmt.Errorf("custos: bad TOOLS reply: %w", err)
			}
			for i := range list {
				list[i].Connector = name
			}
			return list, nil
		}
		if strings.HasPrefix(line, "ERR ") {
			return nil, mapMCPErr(strings.TrimPrefix(line, "ERR "))
		}
		return nil, fmt.Errorf("custos: unexpected reply %q", truncate(line))
	}
}

// Refresh triggers manual refresh for a connector via synchronous doors.sock REFRESH command.
func (c *Client) Refresh(ctx context.Context, name string) error {
	c.cmdMu.Lock()
	defer c.cmdMu.Unlock()

	c.mu.Lock()
	s := c.sess
	c.mu.Unlock()
	if s == nil {
		return ErrDoorDown
	}

	select {
	case <-s.ack:
	default:
	}

	_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := s.conn.Write([]byte("MCP-REFRESH " + name + "\n")); err != nil {
		s.conn.Close()
		return fmt.Errorf("%w: %w", ErrDoorDown, err)
	}

	// Reply deadline: connector list_timeout + 5 s grace (A3)
	ackTimeout := 35 * time.Second
	if d, ok := ctx.Deadline(); ok {
		if rem := time.Until(d); rem > 0 {
			ackTimeout = rem
		}
	}
	t := time.NewTimer(ackTimeout)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.dead:
		return ErrDoorDown
	case <-t.C:
		s.conn.Close()
		return errors.New("custos: door ack timed out")
	case line := <-s.ack:
		if line == "OK refreshed" || line == "OK" || strings.HasPrefix(line, "OK ") {
			return nil
		}
		if strings.HasPrefix(line, "ERR ") {
			return mapMCPErr(strings.TrimPrefix(line, "ERR "))
		}
		return fmt.Errorf("custos: unexpected reply %q", truncate(line))
	}
}

// PreAuth bridges a turn-level approval to the worker-lane gate for the
// matching call (issue #357): records that connector+tool is already
// human-approved, so the MCP-CALL this invocation is about to make does
// not ask a second time. Best-effort by design — callers must not fail
// the approval they already granted just because this bridge call
// errored; on error, the worker-lane gate simply asks normally, exactly
// as it did before this feature existed. via must be one of the closed
// CUSTOS-SPEC §6.4b values ("web", "telegram", "device").
//
// Uses the persistent session connection (like Status/Refresh) rather
// than a dedicated connection: unlike Call, this never blocks on an
// approval hold, so there's no reason to keep c.sess free of it.
func (c *Client) PreAuth(ctx context.Context, connector, tool, via string) error {
	return c.preAuth(ctx, connector, tool, via, Attribution{}, false)
}

// PreAuthAttributed is PreAuth plus the optional CUSTOS-SPEC amendment
// v18 per-device tail: `MCP-PREAUTH <connector> <tool> <via> [dev <slug>
// [dn <b64>]]`. The tail is emitted only for via == device with a
// daemon-derived DeviceID (validated before the verb is built);
// DisplayName is control-stripped and capped client-side before
// base64url encoding (defense in depth; the server re-sanitizes). Zero
// attribution sends the exact pre-v18 tail-less verb.
//
// Mixed-version downgrade: if the tailed verb receives ERR bad_request
// (a pre-v18 custosd rejects the longer verb outright without recording
// anything), the client retries ONCE with the tail-less verb so the
// bridge still lands and only attribution is lost.
func (c *Client) PreAuthAttributed(ctx context.Context, connector, tool, via string, attr Attribution) error {
	return c.preAuth(ctx, connector, tool, via, attr, true)
}

func (c *Client) preAuth(ctx context.Context, connector, tool, via string, attr Attribution, allowTail bool) error {
	if connector == "" || tool == "" || via == "" {
		return fmt.Errorf("custos: empty connector, tool, or via")
	}

	c.cmdMu.Lock()
	defer c.cmdMu.Unlock()

	base := "MCP-PREAUTH " + connector + " " + tool + " " + via
	verb := base
	hasTail := false
	if allowTail && via == ViaDevice && attr.DeviceID != "" {
		if !deviceSlugRe.MatchString(attr.DeviceID) {
			return fmt.Errorf("%w: invalid device_id", ErrBadRequest)
		}
		tail := " dev " + attr.DeviceID
		if dn := sanitizeClientFreeText(attr.DisplayName, clientDisplayNameCap); dn != "" {
			tail += " dn " + base64.RawURLEncoding.EncodeToString([]byte(dn))
		}
		verb = base + tail
		hasTail = true
	}

	line, err := c.sendPreAuthVerb(ctx, verb+"\n")
	if err != nil {
		return err
	}
	if hasTail && line == "ERR bad_request" {
		// Pre-v18 custosd: the tailed verb was refused before recording
		// anything, so retrying tail-less cannot double-record.
		line, err = c.sendPreAuthVerb(ctx, base+"\n")
		if err != nil {
			return err
		}
	}
	if line == "OK" || strings.HasPrefix(line, "OK ") {
		return nil
	}
	if strings.HasPrefix(line, "ERR ") {
		return mapMCPErr(strings.TrimPrefix(line, "ERR "))
	}
	return fmt.Errorf("custos: unexpected reply %q", truncate(line))
}

// sendPreAuthVerb writes one MCP-PREAUTH frame on the persistent session
// connection and returns the raw ack line (cmdMu must be held by the
// caller so the ack cannot interleave with another command).
func (c *Client) sendPreAuthVerb(ctx context.Context, verb string) (string, error) {
	c.mu.Lock()
	s := c.sess
	c.mu.Unlock()
	if s == nil {
		return "", ErrDoorDown
	}

	select {
	case <-s.ack:
	default:
	}

	_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := s.conn.Write([]byte(verb)); err != nil {
		s.conn.Close()
		return "", fmt.Errorf("%w: %w", ErrDoorDown, err)
	}

	ackTimeout := c.opts.AckTimeout
	if d, ok := ctx.Deadline(); ok {
		if rem := time.Until(d); rem < ackTimeout && rem > 0 {
			ackTimeout = rem
		}
	}
	t := time.NewTimer(ackTimeout)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-s.dead:
		return "", ErrDoorDown
	case <-t.C:
		s.conn.Close()
		return "", errors.New("custos: door ack timed out")
	case line := <-s.ack:
		return line, nil
	}
}

// Call executes one tool on a connector via doors.sock MCP-CALL per
// MCP-SPEC §9 (amendment A3): `MCP-CALL <connector> <tool> <args-json>`
// → `OK <result-json>` | `ERR <reason>`. argsJSON must be a raw JSON
// object matching the tool's InputSchema (empty → "{}"). The returned
// bytes are the raw execution result frame (MCP content[] shape, §6.3).
//
// Because an ask-gated MCP-CALL blocks server-side on the approval card
// hold (up to ask_hold_timeout + worker_exec_timeout + 30 s slack, §7),
// Call opens a dedicated doors.sock connection rather than holding
// c.cmdMu on c.sess. That keeps c.sess free to stream CARD/GONE events
// and settle human resolutions (APPROVE/DENY via ResolveVia) immediately
// inside the hold window (A-2).
func (c *Client) Call(ctx context.Context, connector, tool string, argsJSON json.RawMessage) (json.RawMessage, error) {
	if connector == "" {
		return nil, fmt.Errorf("custos: empty connector name")
	}
	if tool == "" {
		return nil, fmt.Errorf("custos: empty tool name")
	}
	args := string(argsJSON)
	if args == "" {
		args = "{}"
	}

	raw, err := os.ReadFile(c.opts.TokenPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDoorDown, err)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" || strings.ContainsAny(tok, " \t\r\n\x00") {
		return nil, fmt.Errorf("%w: empty or malformed door token", ErrDoorDown)
	}

	callTimeout := defaultMCPCallTimeout
	if d, ok := ctx.Deadline(); ok {
		if rem := time.Until(d); rem > 0 && rem < callTimeout {
			callTimeout = rem
		}
	}

	var d net.Dialer
	dctx, cancelDial := context.WithTimeout(ctx, min(helloTimeout, callTimeout))
	conn, err := d.DialContext(dctx, "unix", c.opts.SockPath)
	cancelDial()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %w", ErrDoorDown, err)
	}
	defer conn.Close()

	t := time.NewTimer(callTimeout)
	defer t.Stop()
	var timedOut atomic.Bool
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-t.C:
			timedOut.Store(true)
			_ = conn.Close()
		case <-stop:
		}
	}()

	_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := conn.Write([]byte("HELLO " + tok + " " + c.name + "\n")); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDoorDown, err)
	}
	_ = conn.SetWriteDeadline(time.Time{})

	br := bufio.NewReaderSize(conn, 64<<10)
	_ = conn.SetReadDeadline(time.Now().Add(min(helloTimeout, callTimeout)))
	helloLine, err := readLine(br)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %w", ErrDoorDown, err)
	}
	_ = conn.SetReadDeadline(time.Time{})

	switch {
	case helloLine == "ERR bad_token":
		return nil, ErrBadToken
	case strings.HasPrefix(helloLine, "OK "):
	case strings.HasPrefix(helloLine, "ERR "):
		return nil, mapMCPErr(strings.TrimPrefix(helloLine, "ERR "))
	default:
		return nil, fmt.Errorf("custos: unexpected HELLO reply %q", truncate(helloLine))
	}

	_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := conn.Write([]byte("MCP-CALL " + connector + " " + tool + " " + args + "\n")); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDoorDown, err)
	}
	_ = conn.SetWriteDeadline(time.Time{})

	for {
		line, err := readLine(br)
		if err != nil {
			if timedOut.Load() {
				return nil, errors.New("custos: MCP-CALL reply timed out")
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: %w", ErrDoorDown, err)
		}
		switch {
		case strings.HasPrefix(line, "CARD "),
			strings.HasPrefix(line, "GONE "),
			strings.HasPrefix(line, "MCP-STATUS "),
			strings.HasPrefix(line, "MCP-TOOLS "):
			c.handleLine(nil, line)
		case strings.HasPrefix(line, "PARKED "):
			// Interim parked notice; continue waiting for terminal OK/ERR.
		case strings.HasPrefix(line, "OK "):
			return json.RawMessage(strings.TrimPrefix(line, "OK ")), nil
		case strings.HasPrefix(line, "ERR "):
			return nil, mapMCPErr(strings.TrimPrefix(line, "ERR "))
		default:
			return nil, fmt.Errorf("custos: unexpected reply %q", truncate(line))
		}
	}
}

// SubscribeMCP registers a callback for pushed rail status and tools frames.
// It converges state immediately by handing the current snapshot to the callback.
func (c *Client) SubscribeMCP(handler func(status []ConnectorStatus, tools []ToolInfo)) (cancel func()) {
	c.mcp.mu.Lock()
	id := c.mcp.nextSub
	c.mcp.nextSub++
	c.mcp.subs[id] = handler

	snapStatuses := c.statusesLocked()
	snapTools := c.listToolsLocked()
	c.mcp.mu.Unlock()

	go handler(snapStatuses, snapTools)

	return func() {
		c.mcp.mu.Lock()
		delete(c.mcp.subs, id)
		c.mcp.mu.Unlock()
	}
}

// Rail returns a scoped RailClient providing Subscribe and verb access.
func (c *Client) Rail() *RailClient {
	return &RailClient{client: c}
}

// RailClient wraps Client to provide rail-specific methods matching the Subscribe(handler) interface.
type RailClient struct {
	client *Client
}

// Status calls Status on the underlying client.
func (r *RailClient) Status(ctx context.Context) ([]ConnectorStatus, error) {
	return r.client.Status(ctx)
}

// Tools calls Tools on the underlying client.
func (r *RailClient) Tools(ctx context.Context, name string) ([]ToolInfo, error) {
	return r.client.Tools(ctx, name)
}

// Refresh calls Refresh on the underlying client.
func (r *RailClient) Refresh(ctx context.Context, name string) error {
	return r.client.Refresh(ctx, name)
}

// Call executes one connector tool (MCP-SPEC §9 amendment A3). argsJSON
// is a raw JSON object matching the tool's InputSchema; the result is
// the raw MCP result frame.
func (r *RailClient) Call(ctx context.Context, connector, tool string, argsJSON json.RawMessage) (json.RawMessage, error) {
	return r.client.Call(ctx, connector, tool, argsJSON)
}

// Subscribe registers a handler for pushed rail status and tool updates.
func (r *RailClient) Subscribe(handler func([]ConnectorStatus, []ToolInfo)) func() {
	return r.client.SubscribeMCP(handler)
}

// Statuses returns the last-seen status for all configured connectors, sorted by name.
func (c *Client) Statuses() []ConnectorStatus {
	c.mcp.mu.RLock()
	defer c.mcp.mu.RUnlock()
	return c.statusesLocked()
}

// ListTools returns tools from all currently ready connectors, sorted by connector name.
func (c *Client) ListTools() []ToolInfo {
	c.mcp.mu.RLock()
	defer c.mcp.mu.RUnlock()
	return c.listToolsLocked()
}

// AllTools returns all available tools from ready rail connectors.
func (c *Client) AllTools() []ToolInfo {
	return c.ListTools()
}

func mapMCPErr(reason string) error {
	switch reason {
	case "locked":
		return ErrLocked
	case "bad_token":
		return ErrBadToken
	default:
		return errors.New(reason)
	}
}
