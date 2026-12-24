package ops

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/zeropsio/zcp/internal/devsup"
)

// The kept sign-in's own way into Chrome (docs/spec-mate.md §2.6c): zcp
// speaks Chrome's DevTools protocol to the warm browser's Chrome itself, on
// the browser target, never through agent-browser's state save or state load.
// Cookies are read and written browser-wide (Storage.getCookies,
// Storage.setCookies); local storage, which Chrome hands out only to a page of
// its origin, on the base tab, whose every request zcp answers itself with
// an empty page while it borrows it, so no site is ever loaded.

// browserStubCloseTimeout bounds giving the base tab back, which runs after
// the save's or restore's own bound may have run out.
const browserStubCloseTimeout = 2 * time.Second

// browserStubPage is the page every request of the borrowed base tab is
// answered with.
var browserStubPage = base64.StdEncoding.EncodeToString([]byte("<!doctype html><title>zcp kept sign-in</title>"))

// browserCDPConn is one websocket to Chrome's DevTools protocol, whole JSON
// messages each way.
type browserCDPConn interface {
	ReadMessage() ([]byte, error)
	WriteMessage(ctx context.Context, data []byte) error
	Close() error
}

// browserCDPDial opens the websocket to url. Tests replace it with an
// in-process Chrome.
var browserCDPDial = dialBrowserCDP

// dialBrowserCDP opens a websocket to a DevTools URL on this machine; any
// other host is refused, since the cookies of the kept sign-in travel on it.
func dialBrowserCDP(ctx context.Context, raw string) (browserCDPConn, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("devtools url: %w", err)
	}
	if u.Scheme != "ws" || !browserLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("devtools url %q is not a websocket on this machine", u.Redacted())
	}
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, raw, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("devtools dial: %w", err)
	}
	return gorillaCDPConn{conn}, nil
}

func browserLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type gorillaCDPConn struct{ conn *websocket.Conn }

func (c gorillaCDPConn) ReadMessage() ([]byte, error) {
	_, data, err := c.conn.ReadMessage()
	return data, err
}

func (c gorillaCDPConn) WriteMessage(ctx context.Context, data []byte) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Time{}
	}
	if err := c.conn.SetWriteDeadline(deadline); err != nil {
		return fmt.Errorf("devtools write: %w", err)
	}
	return c.conn.WriteMessage(websocket.TextMessage, data)
}

func (c gorillaCDPConn) Close() error { return c.conn.Close() }

// browserCDPURL asks agent-browser for the DevTools URL of the Chrome it
// drives now. Its daemon is the only one that knows it: a Chrome it
// relaunched has a new port and a new profile folder.
func browserCDPURL(ctx context.Context, run browserStepExec) (string, error) {
	out, _, err := run(ctx, []string{"get", "cdp-url"})
	var answer struct {
		Success bool `json:"success"`
		Data    struct {
			CDPURL string `json:"cdpUrl"`
		} `json:"data"`
		Error *string `json:"error"`
	}
	if jsonErr := json.Unmarshal([]byte(strings.TrimSpace(out)), &answer); jsonErr != nil || !answer.Success || answer.Data.CDPURL == "" {
		reason := "no url in its answer"
		if answer.Error != nil {
			reason = *answer.Error
		}
		return "", fmt.Errorf("get cdp-url: %s: %w", reason, errors.Join(err, jsonErr))
	}
	return answer.Data.CDPURL, nil
}

// browserCDP is a DevTools session on Chrome's browser target. One reader
// hands each answer to its call and answers every paused request of a stub
// tab with browserStubPage.
type browserCDP struct {
	conn    browserCDPConn
	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan browserCDPMessage
	readErr error
	done    chan struct{}
	event   func(browserCDPMessage)
}

type browserCDPMessage struct {
	ID        int64            `json:"id,omitempty"`
	Method    string           `json:"method,omitempty"`
	Params    json.RawMessage  `json:"params,omitempty"`
	SessionID string           `json:"sessionId,omitempty"`
	Result    json.RawMessage  `json:"result,omitempty"`
	Error     *browserCDPError `json:"error,omitempty"`
}

// browserCDPError is Chrome's own refusal of a command, as against a
// connection that failed or a bound that ran out.
type browserCDPError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *browserCDPError) Error() string { return e.Message }

// connectBrowserCDP opens a DevTools session on the Chrome agent-browser
// drives now.
func connectBrowserCDP(ctx context.Context, run browserStepExec) (*browserCDP, error) {
	raw, err := browserCDPURL(ctx, run)
	if err != nil {
		return nil, err
	}
	conn, err := browserCDPDial(ctx, raw)
	if err != nil {
		return nil, err
	}
	c := &browserCDP{conn: conn, pending: map[int64]chan browserCDPMessage{}, done: make(chan struct{})}
	// The reader lives as long as the connection, not as ctx.
	go c.read(context.WithoutCancel(ctx))
	return c, nil
}

// close ends the session and waits for its reader.
func (c *browserCDP) close() {
	_ = c.conn.Close()
	<-c.done
}

func (c *browserCDP) read(ctx context.Context) {
	defer close(c.done)
	for {
		data, err := c.conn.ReadMessage()
		if err != nil {
			c.mu.Lock()
			c.readErr = err
			for id, ch := range c.pending {
				close(ch)
				delete(c.pending, id)
			}
			c.mu.Unlock()
			return
		}
		var msg browserCDPMessage
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.ID != 0 {
			c.mu.Lock()
			ch, ok := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if ok {
				ch <- msg
			}
			continue
		}
		c.mu.Lock()
		event := c.event
		c.mu.Unlock()
		if event != nil {
			event(msg)
		}
		if msg.Method == "Fetch.requestPaused" && msg.SessionID != "" {
			var paused struct {
				RequestID string `json:"requestId"`
			}
			if json.Unmarshal(msg.Params, &paused) == nil {
				// No answer is awaited: the navigation it holds up is.
				go c.post(ctx, msg.SessionID, "Fetch.fulfillRequest", map[string]any{
					"requestId":       paused.RequestID,
					"responseCode":    200,
					"responseHeaders": []map[string]string{{"name": "content-type", "value": "text/html"}, {"name": "cache-control", "value": "no-store"}},
					"body":            browserStubPage,
				})
			}
		}
	}
}

// post sends a command whose answer nobody waits for.
func (c *browserCDP) post(ctx context.Context, sessionID, method string, params any) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	data, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params, "sessionId": sessionID})
	if err != nil {
		return
	}
	wctx, cancel := context.WithTimeout(ctx, browserStubCloseTimeout)
	defer cancel()
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.WriteMessage(wctx, data)
}

// call sends method to the browser target (sessionID "") or to a session and
// decodes its answer into result (nil drops it), bounded by ctx.
func (c *browserCDP) call(ctx context.Context, sessionID, method string, params, result any) error {
	if params == nil {
		params = struct{}{}
	}
	ch := make(chan browserCDPMessage, 1)
	c.mu.Lock()
	if c.readErr != nil {
		err := c.readErr
		c.mu.Unlock()
		return fmt.Errorf("%s: %w", method, err)
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}
	msg := map[string]any{"id": id, "method": method, "params": params}
	if sessionID != "" {
		msg["sessionId"] = sessionID
	}
	data, err := json.Marshal(msg)
	if err != nil {
		forget()
		return fmt.Errorf("%s: %w", method, err)
	}
	c.writeMu.Lock()
	err = c.conn.WriteMessage(ctx, data)
	c.writeMu.Unlock()
	if err != nil {
		forget()
		return fmt.Errorf("%s: %w", method, err)
	}
	select {
	case <-ctx.Done():
		forget()
		return fmt.Errorf("%s: %w", method, ctx.Err())
	case answer, ok := <-ch:
		if !ok {
			return fmt.Errorf("%s: the devtools connection closed", method)
		}
		if answer.Error != nil {
			return fmt.Errorf("%s: %w", method, answer.Error)
		}
		if result == nil {
			return nil
		}
		if err := json.Unmarshal(answer.Result, result); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		return nil
	}
}

// browserNavigationTimeout bounds waiting for response headers and commit;
// the caller's larger deadline still leaves room to diagnose a slow page.
const browserNavigationTimeout = 30 * time.Second

// browserPageSession observes and navigates the call's own tab, without
// waiting for its load event. Closing the connection detaches this session.
type browserPageSession struct {
	cdp     *browserCDP
	session string
	target  string
	mu      sync.Mutex
	fault   string

	// world is the page's own script world, one per document; module is the
	// fault that left its code unloaded, thrown at moduleAt; lostScript is
	// the first script request that failed for it without an answer.
	world      int64
	module     string
	moduleAt   time.Time
	lostScript string

	// scripts counts, by scriptFolder, the scripts that a new browser requests
	// from origin for the document the page shows.
	origin  string
	scripts map[string]int

	// drawn is the CPU time Chrome's GPU process had used when the page was
	// opened, at drawnAt; browserUnread when Chrome did not say.
	drawn   time.Duration
	drawnAt time.Time
}

const (
	browserUnread = time.Duration(-1)
	// browserDrawnRead bounds one read of the GPU process's CPU time.
	browserDrawnRead = time.Second
	// browserDrawnLong is the least drawing a walk names.
	browserDrawnLong = 10 * time.Second
)

// browserDrawn heads the note of a page Chrome drew slowly.
const browserDrawn = "this container has no graphics card, so Chrome draws on the CPU: "

const browserDrawnMend = "drawing this page used %d s of CPU time in %d s. A smaller page draws faster: start the call with [\"set\",\"viewport\",\"640\",\"360\"], and ask for one view a call"

// drawnSoFar is the CPU time Chrome's GPU process has used, browserUnread
// when Chrome does not say within browserDrawnRead. It outlives ctx: a call
// cut while its page draws is the one that asks.
func (c *browserCDP) drawnSoFar(ctx context.Context) time.Duration {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), browserDrawnRead)
	defer cancel()
	var chrome struct {
		Processes []struct {
			Type    string  `json:"type"`
			CPUTime float64 `json:"cpuTime"`
		} `json:"processInfo"`
	}
	if c.call(ctx, "", "SystemInfo.getProcessInfo", nil, &chrome) != nil {
		return browserUnread
	}
	for _, process := range chrome.Processes {
		if process.Type == "GPU" {
			return time.Duration(process.CPUTime * float64(time.Second))
		}
	}
	return browserUnread
}

// drewSlowly is the note of a page whose drawing took browserDrawnLong and
// half of the walk's time, "" for any other or when Chrome did not say.
func (p *browserPageSession) drewSlowly(ctx context.Context) string {
	if p.drawn == browserUnread {
		return ""
	}
	walked := time.Since(p.drawnAt)
	drawn := p.cdp.drawnSoFar(ctx)
	// A GPU process that crashed counts from 0 again.
	if drawn >= p.drawn {
		drawn -= p.drawn
	}
	if drawn < browserDrawnLong || drawn < walked/2 {
		return ""
	}
	return browserDrawn + fmt.Sprintf(browserDrawnMend, int(drawn.Seconds()), int(walked.Seconds()))
}

// browserModuleFault is Chrome's error for a module script that did not load
// when the page's code imported it: nothing asks for that module again until
// the page is opened again.
const browserModuleFault = "Failed to fetch dynamically imported module"

// browserScriptsMany is how many scripts a page may load without a note. The
// balancer ends a connection at its 1,000th request, and Chrome can lose the
// files it requests at that moment.
const browserScriptsMany = 300

const (
	browserLibraries = "/node_modules/"
	// browserScript is the type DevTools gives a script's request.
	browserScript = "Script"
)

const browserManyScripts = "the page loaded %d scripts one by one, %d of them from %s. Chrome sometimes leaves such a page blank at its zerops.app address. To load fewer: zerops_knowledge uri=\"zerops://themes/dev-servers\", section \"A page of hundreds of files\""

func openBrowserPage(ctx context.Context, run browserStepExec, target string) (*browserPageSession, error) {
	if target == "" {
		return nil, errors.New("the call's tab has no DevTools target")
	}
	cdp, err := connectBrowserCDP(ctx, run)
	if err != nil {
		return nil, fmt.Errorf("connect to the call's tab: %w", err)
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := cdp.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": target, "flatten": true}, &attached); err != nil {
		cdp.close()
		return nil, fmt.Errorf("attach to the call's tab: %w", err)
	}
	if attached.SessionID == "" {
		cdp.close()
		return nil, errors.New("attach to the call's tab: no session id")
	}
	page := &browserPageSession{cdp: cdp, session: attached.SessionID, target: target}
	cdp.mu.Lock()
	cdp.event = page.observe
	cdp.mu.Unlock()
	for _, method := range []string{"Runtime.enable", "Network.enable"} {
		if err := cdp.call(ctx, page.session, method, nil, nil); err != nil {
			if ctx.Err() != nil {
				cdp.close()
				return nil, fmt.Errorf("observe the call's tab: %w", err)
			}
			// Each observer is optional; try the other one and retain the
			// attached session for navigation.
		}
	}
	page.drawn, page.drawnAt = cdp.drawnSoFar(ctx), time.Now()
	return page, nil
}

// observe remembers the first page exception or failed document/script
// response of the call's own tab, and the module fault of the document it
// shows now. The DevTools reader delivers the events in order; reading the
// stored failure never waits for another event.
func (p *browserPageSession) observe(msg browserCDPMessage) {
	if msg.SessionID != p.session {
		return
	}
	var fault string
	switch msg.Method {
	case "Runtime.executionContextsCleared":
		p.newDocument(0, "")
	case "Runtime.executionContextCreated":
		var event struct {
			Context struct {
				ID     int64  `json:"id"`
				Origin string `json:"origin"`
				Aux    struct {
					IsDefault bool   `json:"isDefault"`
					FrameID   string `json:"frameId"`
				} `json:"auxData"`
			} `json:"context"`
		}
		// A page target's own frame carries the target's id.
		if json.Unmarshal(msg.Params, &event) == nil && event.Context.Aux.IsDefault && event.Context.Aux.FrameID == p.target {
			p.newDocument(event.Context.ID, event.Context.Origin)
		}
	case "Network.loadingFailed":
		var event struct {
			Type string `json:"type"`
			Text string `json:"errorText"`
		}
		if json.Unmarshal(msg.Params, &event) == nil && event.Type == browserScript && event.Text != "" {
			p.mu.Lock()
			if p.lostScript == "" {
				p.lostScript = event.Text
			}
			p.mu.Unlock()
		}
	case "Runtime.exceptionThrown":
		var event struct {
			Details struct {
				World     int64  `json:"executionContextId"`
				Text      string `json:"text"`
				Exception struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(msg.Params, &event) == nil {
			description := event.Details.Exception.Description
			if description == "" {
				description = event.Details.Text
			}
			if description != "" {
				fault = "uncaught page error: " + description
			}
			if strings.Contains(description, browserModuleFault) {
				p.moduleFailed(event.Details.World, fault)
			}
		}
	case "Network.responseReceived":
		var event struct {
			Type     string `json:"type"`
			Response struct {
				Status  int               `json:"status"`
				URL     string            `json:"url"`
				Headers map[string]string `json:"headers"`
				Cached  bool              `json:"fromDiskCache"`
			} `json:"response"`
		}
		if json.Unmarshal(msg.Params, &event) != nil {
			break
		}
		if (event.Type == "Document" || event.Type == browserScript) && event.Response.Status >= 500 && event.Response.Status < 600 &&
			!devsupAnswered(event.Response.Headers) {
			fault = fmt.Sprintf("%s answered HTTP %d: %s", strings.ToLower(event.Type), event.Response.Status, event.Response.URL)
		}
		if event.Type == browserScript && (!event.Response.Cached || keptForGood(event.Response.Headers)) {
			p.scriptCame(event.Response.URL)
		}
	}
	if fault != "" {
		p.mu.Lock()
		if p.fault == "" {
			p.fault = capUTF8(fault, browserOutputCap)
		}
		p.mu.Unlock()
	}
}

// devsupAnswered tells the dev-server supervisor's own holding page by the
// mark its answer carries (devsup PV-MARKHEAD): its 503 is no fault of the
// app's, which the call reports in that page's own words (BP-DEVSUP), so it
// never stands first ahead of the app's real error once the app answers.
func devsupAnswered(headers map[string]string) bool {
	for name, value := range headers {
		if strings.EqualFold(name, devsup.PageMarkHeader) && (value == devsup.PageMarkHold || value == devsup.PageMarkFinal) {
			return true
		}
	}
	return false
}

// keptForGood reports whether the browser keeps the file for good, as it keeps
// a library's file from Vite. Another person's browser still requests it.
func keptForGood(headers map[string]string) bool {
	for name, value := range headers {
		if strings.EqualFold(name, "Cache-Control") && strings.Contains(value, "immutable") {
			return true
		}
	}
	return false
}

// newDocument forgets the module fault and the scripts of the previous
// document: a reload requests every module again.
func (p *browserPageSession) newDocument(world int64, origin string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.world, p.module, p.lostScript = world, "", ""
	p.origin, p.scripts = origin, nil
}

// forget drops the faults of the document the page is about to leave.
func (p *browserPageSession) forget() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.world, p.module, p.lostScript, p.fault = 0, "", "", ""
}

// scriptCame counts a script that the page's own server sent. It leaves out a
// tool's folder in node_modules (.vite), whose pre-bundled files are few.
func (p *browserPageSession) scriptCame(address string) {
	script, err := url.Parse(address)
	if err != nil {
		return
	}
	folder := scriptFolder(script.Path)
	p.mu.Lock()
	defer p.mu.Unlock()
	if script.Scheme+"://"+script.Host != p.origin || strings.HasPrefix(folder, browserLibraries+".") {
		return
	}
	if p.scripts == nil {
		p.scripts = map[string]int{}
	}
	p.scripts[folder]++
}

// scriptFolder returns the library a script belongs to, else its src folder,
// else its first folder.
func scriptFolder(path string) string {
	if at := strings.LastIndex(path, browserLibraries); at >= 0 {
		name, rest, _ := strings.Cut(path[at+len(browserLibraries):], "/")
		if strings.HasPrefix(name, "@") {
			inScope, _, _ := strings.Cut(rest, "/")
			name += "/" + inScope
		}
		return browserLibraries + name
	}
	if before, _, ok := strings.Cut(path, "/src/"); ok {
		return before + "/src"
	}
	first, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	return "/" + first
}

// manyScripts returns the note of a page that loaded over browserScriptsMany
// scripts, else "".
func (p *browserPageSession) manyScripts() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	total, most := 0, ""
	for folder, n := range p.scripts {
		total += n
		if n > p.scripts[most] || n == p.scripts[most] && folder < most {
			most = folder
		}
	}
	if total <= browserScriptsMany {
		return ""
	}
	return fmt.Sprintf(browserManyScripts, total, p.scripts[most], most)
}

// moduleFailed keeps the module fault a page's own document threw, with why
// the browser first lost a script of the page, when it said so. A frame inside the page, whose
// world is another, throws no fault of the page's.
func (p *browserPageSession) moduleFailed(world int64, fault string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if world == 0 || world != p.world || p.module != "" {
		return
	}
	if p.lostScript != "" {
		fault += " (a script request of the page failed: " + p.lostScript + ")"
	}
	p.module, p.moduleAt = capUTF8(fault, browserOutputCap), time.Now()
}

// moduleLost reports whether the document the page shows threw a module fault
// at least settled ago.
func (p *browserPageSession) moduleLost(settled time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.module != "" && time.Since(p.moduleAt) >= settled
}

// browserPaintedScript answers whether the page has drawn any content.
const browserPaintedScript = "performance.getEntriesByName('first-contentful-paint').length>0"

// blank reports whether the page has drawn nothing yet. A page that does not
// say within browserWaitTurn is not called blank.
func (p *browserPageSession) blank(ctx context.Context) bool {
	bctx, cancel := context.WithTimeout(ctx, browserWaitTurn)
	defer cancel()
	var answer struct {
		Result struct {
			Value *bool `json:"value"`
		} `json:"result"`
	}
	err := p.cdp.call(bctx, p.session, "Runtime.evaluate", map[string]any{"expression": browserPaintedScript, "returnByValue": true}, &answer)
	return err == nil && answer.Result.Value != nil && !*answer.Result.Value
}

// failure is the fault a failed step carries: the module fault of the
// document the page shows, else the first fault of the call.
func (p *browserPageSession) failure() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.module != "" {
		return p.module
	}
	return p.fault
}

func (p *browserPageSession) navigate(ctx context.Context, url string) (browserAnswer, error) {
	nctx, cancel := context.WithTimeout(ctx, browserNavigationTimeout)
	defer cancel()
	var nav struct {
		ErrorText string `json:"errorText"`
	}
	if err := p.cdp.call(nctx, p.session, "Page.navigate", map[string]any{"url": url}, &nav); err != nil {
		if errors.Is(nctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			message := browserNavigationNoAnswer
			return browserAnswer{Error: &message}, nil
		}
		return browserAnswer{}, fmt.Errorf("navigate: %w", err)
	}
	if nav.ErrorText != "" {
		message := "Navigation failed: " + nav.ErrorText
		return browserAnswer{Error: &message}, nil
	}
	var target struct {
		Info struct {
			URL   string `json:"url"`
			Title string `json:"title"`
		} `json:"targetInfo"`
	}
	infoCtx, cancelInfo := context.WithTimeout(ctx, browserLivenessTimeout)
	defer cancelInfo()
	if err := p.cdp.call(infoCtx, "", "Target.getTargetInfo", map[string]any{"targetId": p.target}, &target); err == nil && target.Info.URL != "" {
		url = target.Info.URL
	}
	data, err := json.Marshal(map[string]string{"url": url, "title": target.Info.Title, "targetId": p.target})
	if err != nil {
		return browserAnswer{}, fmt.Errorf("navigation result: %w", err)
	}
	return browserAnswer{Success: true, Data: data}, nil
}

// browserCookie is a kept cookie: the fields of Chrome's own cookie
// agent-browser's state keeps, and its partition (CHIPS), which a cookie set
// back without it would lose.
type browserCookie struct {
	Name         string          `json:"name"`
	Value        string          `json:"value"`
	Domain       string          `json:"domain"`
	Path         string          `json:"path"`
	Expires      float64         `json:"expires"`
	Size         int64           `json:"size"`
	HTTPOnly     bool            `json:"httpOnly"`
	Secure       bool            `json:"secure"`
	Session      bool            `json:"session"`
	SameSite     string          `json:"sameSite,omitempty"`
	PartitionKey json.RawMessage `json:"partitionKey,omitempty"`
}

// cookies reads every cookie of the browser's default context.
func (c *browserCDP) cookies(ctx context.Context) ([]browserCookie, error) {
	var answer struct {
		Cookies []browserCookie `json:"cookies"`
	}
	if err := c.call(ctx, "", "Storage.getCookies", nil, &answer); err != nil {
		return nil, err
	}
	if answer.Cookies == nil {
		answer.Cookies = []browserCookie{}
	}
	return answer.Cookies, nil
}

// cookieParam is the cookie as Storage.setCookies takes it: a session
// cookie, or one with no expiry, is set without one.
func (k browserCookie) cookieParam() map[string]any {
	p := map[string]any{"name": k.Name, "value": k.Value, "domain": k.Domain, "path": k.Path, "secure": k.Secure, "httpOnly": k.HTTPOnly}
	if k.SameSite != "" {
		p["sameSite"] = k.SameSite
	}
	if !k.Session && k.Expires > 0 {
		p["expires"] = k.Expires
	}
	if len(k.PartitionKey) > 0 && string(k.PartitionKey) != "null" {
		p["partitionKey"] = k.PartitionKey
	}
	return p
}

// setCookies sets cookies into the browser's default context, all in one
// command; when Chrome refuses that, one by one, so a cookie it refuses costs
// only itself. refused names those; err is a connection that failed or ctx's
// end.
func (c *browserCDP) setCookies(ctx context.Context, cookies []browserCookie) (refused []string, err error) {
	if len(cookies) == 0 {
		return nil, nil
	}
	params := make([]map[string]any, 0, len(cookies))
	for _, k := range cookies {
		params = append(params, k.cookieParam())
	}
	err = c.call(ctx, "", "Storage.setCookies", map[string]any{"cookies": params}, nil)
	var refusal *browserCDPError
	if !errors.As(err, &refusal) {
		return nil, err
	}
	for i, p := range params {
		err := c.call(ctx, "", "Storage.setCookies", map[string]any{"cookies": []map[string]any{p}}, nil)
		if errors.As(err, &refusal) {
			name := cookies[i].Name
			if cookies[i].Domain != "" {
				name += " (" + cookies[i].Domain + ")"
			}
			refused = append(refused, name)
			continue
		}
		if err != nil {
			return refused, err
		}
	}
	return refused, nil
}

// holds reports whether this Chrome still has target, the base tab
// agent-browser listed: a Chrome agent-browser relaunched since has another.
func (c *browserCDP) holds(ctx context.Context, target string) error {
	if err := c.call(ctx, "", "Target.getTargetInfo", map[string]any{"targetId": target}, nil); err != nil {
		return fmt.Errorf("the base tab %s is not in this Chrome: %w", target, err)
	}
	return nil
}

// browserStub is the base tab, borrowed by zcp for the kept sign-in through a
// DevTools session of its own: while zcp holds it, every request of the tab
// is answered with browserStubPage, never by a site, and no service worker
// answers it. zcp opens no tab of its own: agent-browser tracks every tab it
// discovers, and a tab opened and closed behind its back left it a stale
// entry — a hand-back closing a tab it no longer had, a command waiting 30 s
// on a closed active tab (agent-browser 0.39.4 on a Mate).
type browserStub struct {
	cdp             *browserCDP
	target, session string
}

// withStub runs use on the base tab (target) as a stub, and gives the tab
// back whatever use did, its bound run out included: on about:blank, as
// agent-browser left it, and without zcp's session, which takes its request
// answering and service-worker bypass with it.
func (c *browserCDP) withStub(ctx context.Context, target string, use func(*browserStub) error) error {
	stub, err := c.openStub(ctx, target)
	if err != nil {
		return fmt.Errorf("borrow the base tab: %w", err)
	}
	defer stub.close(ctx)
	return use(stub)
}

// openStub attaches to target and makes it a stub; withStub gives it back.
func (c *browserCDP) openStub(ctx context.Context, target string) (*browserStub, error) {
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": target, "flatten": true}, &attached); err != nil {
		return nil, err
	}
	s := &browserStub{cdp: c, target: target, session: attached.SessionID}
	for _, step := range []struct {
		method string
		params any
	}{
		// Chrome takes the bypass only once the Network domain is on.
		{"Network.enable", nil},
		{"Network.setBypassServiceWorker", map[string]any{"bypass": true}},
		{"Fetch.enable", map[string]any{"patterns": []map[string]string{{"urlPattern": "*", "requestStage": "Request"}}}},
	} {
		if err := c.call(ctx, s.session, step.method, step.params, nil); err != nil {
			s.close(ctx)
			return nil, err
		}
	}
	return s, nil
}

// close sends the base tab back to about:blank and detaches zcp's session,
// under its own bound, ctx's end aside. The stub pages it went through pin no
// renderer: the warm browser runs with Chrome's back/forward cache off
// (browserEnv).
func (s *browserStub) close(ctx context.Context) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), browserStubCloseTimeout)
	defer cancel()
	if err := s.cdp.call(cctx, s.session, "Page.navigate", map[string]any{"url": "about:blank"}, nil); err != nil {
		logBrowserSignIn(fmt.Errorf("send the base tab back to about:blank: %w", err))
	}
	if err := s.cdp.call(cctx, "", "Target.detachFromTarget", map[string]any{"sessionId": s.session}, nil); err != nil {
		logBrowserSignIn(fmt.Errorf("detach from the base tab: %w", err))
	}
}

// errBrowserStubElsewhere is a stub that did not land on the origin asked
// for — a navigation error, or Chrome's HTTPS upgrade of an http:// site —
// where nothing was read or written.
var errBrowserStubElsewhere = errors.New("the stub did not land on the origin")

// errBrowserStorageRefused is the page refusing a write of local storage —
// a quota, say: its script threw.
var errBrowserStorageRefused = errors.New("the page refused the local storage")

// visit puts the stub on origin's root.
func (s *browserStub) visit(ctx context.Context, origin string) error {
	var nav struct {
		ErrorText string `json:"errorText"`
	}
	if err := s.cdp.call(ctx, s.session, "Page.navigate", map[string]any{"url": origin + "/"}, &nav); err != nil {
		return err
	}
	if nav.ErrorText != "" {
		return fmt.Errorf("%w: %s: %s", errBrowserStubElsewhere, origin, nav.ErrorText)
	}
	return nil
}

// eval calls fn, a function expression, with args in the stub's page and
// answers its string value. A script that threw is errBrowserScriptThrew;
// any other failure is the connection's or the tab's.
func (s *browserStub) eval(ctx context.Context, fn string, args ...any) (string, error) {
	// json.Marshal escapes U+2028 and U+2029, so its output is a JavaScript
	// literal as it stands.
	literals := make([]string, 0, len(args))
	for _, arg := range args {
		literal, err := json.Marshal(arg)
		if err != nil {
			return "", fmt.Errorf("encode the stub's script: %w", err)
		}
		literals = append(literals, string(literal))
	}
	expression := fn + "(" + strings.Join(literals, ", ") + ")"
	var answer struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := s.cdp.call(ctx, s.session, "Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true}, &answer); err != nil {
		return "", err
	}
	if d := answer.ExceptionDetails; d != nil {
		reason := d.Exception.Description
		if reason == "" {
			reason = d.Text
		}
		return "", fmt.Errorf("%w: %s", errBrowserScriptThrew, reason)
	}
	var value string
	if err := json.Unmarshal(answer.Result.Value, &value); err != nil {
		return "", fmt.Errorf("the stub page answered no string: %w", err)
	}
	return value, nil
}

// errBrowserScriptThrew is a stub script that threw.
var errBrowserScriptThrew = errors.New("the stub page threw")

// browserStorageItem is one local storage entry.
type browserStorageItem struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// browserStorageRead, called with an origin, answers the stub page's local
// storage when the page is on that origin, and only its origin otherwise.
const browserStorageRead = `((origin) => { if (location.origin !== origin) return JSON.stringify({elsewhere: location.origin}); const items = []; ` +
	`for (let i = 0; i < localStorage.length; i++) { const name = localStorage.key(i); items.push({name, value: localStorage.getItem(name)}); } ` +
	`return JSON.stringify({localStorage: items}); })`

// browserStorageWrite, called with an origin and the items, sets them into
// the stub page's local storage when the page is on that origin — answering
// "" — and answers the page's origin, writing nothing, otherwise.
const browserStorageWrite = `((origin, items) => { if (location.origin !== origin) return location.origin; ` +
	`for (const item of items) localStorage.setItem(item.name, item.value); return ""; })`

// readStorage answers origin's local storage, read on the stub.
func (s *browserStub) readStorage(ctx context.Context, origin string) ([]browserStorageItem, error) {
	if err := s.visit(ctx, origin); err != nil {
		return nil, err
	}
	raw, err := s.eval(ctx, browserStorageRead, origin)
	if err != nil {
		return nil, err
	}
	var page struct {
		Elsewhere    *string              `json:"elsewhere"`
		LocalStorage []browserStorageItem `json:"localStorage"`
	}
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		return nil, fmt.Errorf("read the local storage of %s: %w", origin, err)
	}
	if page.Elsewhere != nil {
		return nil, fmt.Errorf("%w: %s: the page is on %s", errBrowserStubElsewhere, origin, *page.Elsewhere)
	}
	return page.LocalStorage, nil
}

// writeStorage sets items into origin's local storage on the stub: the page
// refusing them is errBrowserStorageRefused, a stub that landed elsewhere
// errBrowserStubElsewhere (nothing written); any other error is the
// connection's or the tab's.
func (s *browserStub) writeStorage(ctx context.Context, origin string, items []browserStorageItem) error {
	if err := s.visit(ctx, origin); err != nil {
		return err
	}
	elsewhere, err := s.eval(ctx, browserStorageWrite, origin, items)
	if errors.Is(err, errBrowserScriptThrew) {
		return fmt.Errorf("%w: %w", errBrowserStorageRefused, err)
	}
	if err != nil {
		return err
	}
	if elsewhere != "" {
		return fmt.Errorf("%w: %s: the page is on %s", errBrowserStubElsewhere, origin, elsewhere)
	}
	return nil
}
