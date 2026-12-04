// Package client talks to a grokbox server: join a room with a key, send
// lines, and follow everything anyone else says.
//
// When the invite names a certificate, the client pins it and will talk to
// nothing else — which is what lets a room on a bare IP be reached privately,
// with no certificate authority in the picture.
package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/justin06lee/grokbox/internal/proto"
)

// UserAgent identifies the client to the server; the CLI stamps its version.
var UserAgent = "grokbox/dev"

// APIError is a non-2xx response from the server.
type APIError struct {
	Code int
	Msg  string
}

func (e *APIError) Error() string { return e.Msg }

// Expired reports whether the server rejected our session token.
func (e *APIError) Expired() bool { return e.Code == http.StatusUnauthorized }

// Client is one membership of one room. A reader goroutine (Stream, Follow)
// and a writer goroutine (Say, Poll) may share one client; the session token
// and cursor are guarded. Name is set before the first join and not written
// afterwards.
type Client struct {
	Server      string // base URL
	Room        string
	Key         string
	Fingerprint string // pinned server certificate, when self-signed
	Name        string

	HTTP *http.Client

	mu    sync.Mutex
	token string
	seq   int64
}

// New builds a client for an invite.
func New(in proto.Invite, name string) *Client {
	return &Client{
		Server:      strings.TrimRight(in.Server, "/"),
		Room:        in.Room,
		Key:         in.Key,
		Fingerprint: in.Fingerprint,
		Name:        name,
		// No client-wide timeout: /v1/stream is meant to stay open. Every
		// request that should time out carries its own context deadline.
		HTTP: &http.Client{Transport: transportFor(in.Fingerprint), CheckRedirect: noDowngrade},
	}
}

// noDowngrade follows redirects the way the default client does, except off
// HTTPS: a redirect to plain HTTP would carry the session token in the clear.
func noDowngrade(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return errors.New("the server redirected from HTTPS to plain HTTP; not following")
	}
	return nil
}

// transportFor pins the server's certificate when the invite named one.
//
// Skipping the usual verification and checking a hash instead is not a
// weakening here, it is the opposite: the fingerprint arrived with the invite,
// out of band, before any connection was made. There is no first contact to be
// impersonated on, and no authority to be mis-issued by.
func transportFor(fingerprint string) http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// A server that accepts the connection and then says nothing — a host
	// asleep, a machine mid-reboot, a NAT entry gone stale — would otherwise
	// hold a request open indefinitely: the stream carries no deadline of its
	// own, and a stalled Join is a room that never comes back.
	t.ResponseHeaderTimeout = 30 * time.Second
	if fingerprint == "" {
		return t
	}
	t.TLSClientConfig = &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, // replaced by the check below, not dropped
		// VerifyConnection rather than VerifyPeerCertificate: the latter is
		// skipped on a resumed TLS session, so the pin would hold only for as
		// long as nobody turned session caching on.
		VerifyConnection: func(cs tls.ConnectionState) error {
			return checkPin(cs.PeerCertificates, fingerprint)
		},
	}
	return t
}

func checkPin(certs []*x509.Certificate, fingerprint string) error {
	if len(certs) == 0 {
		return errors.New("the server presented no certificate")
	}
	if !proto.SameFingerprint(proto.Fingerprint(certs[0].Raw), fingerprint) {
		return errors.New("the server's certificate does not match the invite — either the invite is stale, or this is not the server it names")
	}
	return nil
}

// Invite renders the invite this client was built from, so a member can pass
// it on to somebody else.
func (c *Client) Invite() proto.Invite {
	return proto.Invite{
		Server:      c.Server,
		Room:        c.Room,
		Key:         c.Key,
		Fingerprint: c.Fingerprint,
	}
}

// Seq is the sequence number of the last message this client has seen.
func (c *Client) Seq() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seq
}

// SetSeq rewinds or fast-forwards the cursor.
func (c *Client) SetSeq(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq = n
}

// advance moves the cursor forward only, and reports whether it moved.
func (c *Client) advance(n int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n <= c.seq {
		return false
	}
	c.seq = n
	return true
}

// Joined reports whether we currently hold a session token.
func (c *Client) Joined() bool { return c.Token() != "" }

// Token exposes the session token so a one-shot command can save it and reuse
// the same membership on its next run instead of re-joining every time.
func (c *Client) Token() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

// SetToken restores a session token saved by an earlier run.
func (c *Client) SetToken(tok string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = tok
}

// Resume makes sure there is a usable session, reusing a restored token when
// the server still honours it and joining afresh when it does not. It returns
// the join response when it had to re-join — the caller owns the backlog that
// comes with it — and nil when the old session was still good.
func (c *Client) Resume(ctx context.Context) (*proto.JoinResponse, error) {
	if c.Joined() {
		if _, err := c.Members(ctx); err == nil {
			return nil, nil
		}
	}
	return c.Join(ctx)
}

// Join authenticates with the room key and claims the display name. The
// returned backlog is whatever the server still remembers.
func (c *Client) Join(ctx context.Context) (*proto.JoinResponse, error) {
	var out proto.JoinResponse
	err := c.do(ctx, http.MethodPost, "/v1/join", proto.JoinRequest{
		Room:    c.Room,
		Key:     c.Key,
		Name:    c.Name,
		Token:   c.Token(), // reclaim a session we were cut off from
		Version: proto.Version,
	}, &out, false)
	if err != nil {
		return nil, err
	}
	seq := out.Seq
	if n := len(out.History); n > 0 {
		seq = out.History[n-1].Seq
	}
	c.mu.Lock()
	c.token, c.seq = out.Token, seq
	c.mu.Unlock()
	return &out, nil
}

// Say posts a chat line.
func (c *Client) Say(ctx context.Context, text string) (int64, error) {
	return c.say(ctx, proto.KindChat, text)
}

// Act posts a third-person line ("/me waves").
func (c *Client) Act(ctx context.Context, text string) (int64, error) {
	return c.say(ctx, proto.KindAction, text)
}

func (c *Client) say(ctx context.Context, kind, text string) (int64, error) {
	text, err := proto.CleanText(text)
	if err != nil {
		return 0, err
	}
	var out proto.SendResponse
	if err := c.do(ctx, http.MethodPost, "/v1/send", proto.SendRequest{Text: text, Kind: kind}, &out, true); err != nil {
		return 0, err
	}
	return out.Seq, nil
}

// Poll returns everything said since the client's cursor. A non-zero wait
// makes the server hold the request open until something is said, which is
// how a polling reader stays responsive without hammering the server.
func (c *Client) Poll(ctx context.Context, wait time.Duration) ([]proto.Message, error) {
	path := fmt.Sprintf("/v1/messages?since=%d&wait=%d", c.Seq(), int(wait.Seconds()))
	var out proto.MessagesResponse
	if err := c.do(ctx, http.MethodGet, path, nil, &out, true); err != nil {
		return nil, err
	}
	// A room whose latest sequence number sits behind our cursor has been
	// restarted without its transcript, so the cursor points at nothing that
	// will ever exist. Rewind rather than going silent forever.
	if out.Seq < c.Seq() {
		c.SetSeq(0)
	}
	for _, m := range out.Messages {
		c.advance(m.Seq)
	}
	return out.Messages, nil
}

// Members lists who is in the room right now.
func (c *Client) Members(ctx context.Context) ([]proto.Member, error) {
	var out struct {
		Members []proto.Member `json:"members"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/members", nil, &out, true); err != nil {
		return nil, err
	}
	return out.Members, nil
}

// Hooks lists the wake-ups registered in this room. Keys are never returned:
// a hook's bearer token goes to the server and stays there.
func (c *Client) Hooks(ctx context.Context) ([]proto.Hook, error) {
	var out proto.HooksResponse
	if err := c.do(ctx, http.MethodGet, "/v1/hooks", nil, &out, true); err != nil {
		return nil, err
	}
	return out.Hooks, nil
}

// AddHook registers an address for the server to call whenever this member is
// mentioned, replacing whatever they had registered before.
func (c *Client) AddHook(ctx context.Context, url, key string, aliases []string) (proto.Hook, error) {
	var out proto.HookResponse
	req := proto.HookAddRequest{URL: url, Key: key, Aliases: aliases}
	if err := c.do(ctx, http.MethodPost, "/v1/hooks", req, &out, true); err != nil {
		return proto.Hook{}, err
	}
	return out.Hook, nil
}

// RemoveHook takes a hook away. Only the member it wakes may do it.
func (c *Client) RemoveHook(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/v1/hooks/"+url.PathEscape(id), nil, nil, true)
}

// TestHook calls a hook once, now, and reports what the far end said. It is
// how you find out the wiring works without waiting to be mentioned.
func (c *Client) TestHook(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/v1/hooks/"+url.PathEscape(id)+"/test", struct{}{}, nil, true)
}

// Leave ends the session politely so the room sees a leave line immediately
// instead of waiting for the idle timeout.
func (c *Client) Leave(ctx context.Context) error {
	if !c.Joined() {
		return nil
	}
	err := c.do(ctx, http.MethodPost, "/v1/leave", struct{}{}, nil, true)
	c.SetToken("")
	return err
}

// Health pings the server without joining anything.
func (c *Client) Health(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	if err := c.do(ctx, http.MethodGet, "/v1/health", nil, &out, false); err != nil {
		return nil, err
	}
	return out, nil
}

// Stream opens a server-sent-events connection and calls fn for every message
// until the context ends or the connection drops.
func (c *Client) Stream(ctx context.Context, fn func(proto.Message) error) error {
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	req, err := c.request(ctx, http.MethodGet, fmt.Sprintf("/v1/stream?since=%d", c.Seq()), nil, true)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")

	// The server says something at least every 20 seconds, even when the room
	// is silent. A connection that has gone quiet for much longer than that is
	// dead — the laptop slept, the network changed under it — and reading
	// from it would block until the kernel gave up, which can be the better
	// part of an hour. Nothing arrives in that time and the window looks
	// merely calm. Cut it and let Follow reconnect instead.
	watchdog := time.AfterFunc(streamQuiet, cancel)
	defer watchdog.Stop()
	stale := func(err error) error {
		if ctx.Err() != nil && parent.Err() == nil {
			return errQuiet
		}
		return err
	}

	// friendly, the same as every other request: a dropped stream is the most
	// likely thing to end up in front of a person, and a raw *url.Error names
	// a Go method and a dial target rather than saying what is wrong.
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return stale(friendly(c.Server, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return apiError(resp)
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	var data strings.Builder
	for sc.Scan() {
		watchdog.Reset(streamQuiet)
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, ":"): // comment / keepalive
			continue
		case strings.HasPrefix(line, "data:"):
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case line == "":
			payload := data.String()
			data.Reset()
			if payload == "" {
				continue
			}
			var m proto.Message
			if err := json.Unmarshal([]byte(payload), &m); err != nil {
				continue
			}
			if !c.advance(m.Seq) {
				continue
			}
			if err := fn(m); err != nil {
				return &callbackError{err}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return stale(friendly(c.Server, err))
	}
	return stale(io.EOF) // the server closed the stream
}

// streamQuiet is how long a stream may say nothing before it is presumed
// dead. The server pings every 20 seconds; this allows three to go missing.
var streamQuiet = 75 * time.Second

var errQuiet = errors.New("the server went quiet — reconnecting")

// callbackError is an error the caller's own function returned, as opposed
// to one the connection did. Follow stops on the first and retries the second.
type callbackError struct{ err error }

func (e *callbackError) Error() string { return e.err.Error() }
func (e *callbackError) Unwrap() error { return e.err }

// Follow keeps a stream open forever: it reconnects with backoff when the
// connection drops and re-joins if the session expires. It returns only when
// the context ends or fn returns an error (ErrStop, or any other), which it
// passes back.
func (c *Client) Follow(ctx context.Context, fn func(proto.Message) error, onNotice func(string)) error {
	backoff := time.Second
	for {
		if !c.Joined() {
			before := c.Seq()
			resp, err := c.Join(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				var ae *APIError
				if errors.As(err, &ae) && ae.Code == http.StatusConflict {
					// Our old session is still holding the name; it will time
					// out shortly, so wait rather than mangling the name.
					if onNotice != nil {
						onNotice("waiting for the room to release " + c.Name + "…")
					}
				} else if onNotice != nil {
					onNotice("reconnecting: " + err.Error())
				}
				if !sleep(ctx, backoff) {
					return ctx.Err()
				}
				backoff = nextBackoff(backoff)
				continue
			}
			if onNotice != nil {
				onNotice("connected to " + c.Room)
			}
			backoff = time.Second
			// Having to join again means the old session lapsed, and what was
			// said in the meantime came back as the backlog rather than on
			// the stream. Hand it over: to the caller it is the same thing as
			// a message arriving, only late. Join moved the cursor to the end
			// of the backlog, so the stream picks up from there.
			for _, m := range resp.History {
				if m.Seq <= before {
					continue
				}
				if err := fn(m); err != nil {
					return err
				}
			}
		}

		started := time.Now()
		err := c.Stream(ctx, fn)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// What fn says is final. Retrying it would replay nothing — the
		// cursor has already moved past the message — and a writer that has
		// failed once (a full disk, a closed pipe) would fail forever while
		// the loop reported it as a lost connection.
		var ce *callbackError
		if errors.As(err, &ce) {
			return ce.err
		}
		if err != nil && !errors.Is(err, io.EOF) {
			var ae *APIError
			if errors.As(err, &ae) && ae.Expired() {
				c.SetToken("") // re-join on the next pass
			} else if onNotice != nil {
				onNotice("connection lost: " + err.Error())
			}
		}
		// A stream that held for a while was a working connection; whatever
		// ended it is a fresh failure, not the latest of a run of them.
		if time.Since(started) > 30*time.Second {
			backoff = time.Second
		}
		if !sleep(ctx, backoff) {
			return ctx.Err()
		}
		backoff = nextBackoff(backoff)
	}
}

// ErrStop can be returned by a Follow callback to end the loop.
var ErrStop = errors.New("stop following")

func nextBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > 15*time.Second {
		d = 15 * time.Second
	}
	return d
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ------------------------------------------------------------------ plumbing

func (c *Client) request(ctx context.Context, method, path string, body any, auth bool) (*http.Request, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Server+path, rdr)
	if err != nil {
		return nil, fmt.Errorf("bad server address %q: %w", c.Server, err)
	}
	// The pin lives in the TLS handshake. Over plain HTTP there is none, so
	// a pinned invite on an http:// address would quietly verify nothing and
	// send the room key in the clear: refuse instead.
	if c.Fingerprint != "" && req.URL.Scheme != "https" {
		return nil, fmt.Errorf("the invite pins a certificate, but %s is not an https:// address — refusing to send the room key in the clear", c.Server)
	}
	req.Header.Set("User-Agent", UserAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		tok := c.Token()
		if tok == "" {
			return nil, errors.New("not joined: call join first")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return req, nil
}

func (c *Client) do(ctx context.Context, method, path string, body, out any, auth bool) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	req, err := c.request(ctx, method, path, body, auth)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return friendly(c.Server, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		return apiError(resp)
	}
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func apiError(resp *http.Response) error {
	var e proto.Error
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	_ = json.Unmarshal(body, &e)
	if e.Error == "" {
		e.Error = strings.TrimSpace(string(body))
	}
	if e.Error == "" {
		e.Error = resp.Status
	}
	// Whatever the far end said ends up on somebody's terminal.
	return &APIError{Code: resp.StatusCode, Msg: proto.StripControl(e.Error)}
}

// friendly turns a raw dial failure into something a person can act on.
func friendly(server string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "connection refused"):
		return fmt.Errorf("nothing is listening at %s — is the server running?", server)
	case strings.Contains(msg, "no such host"):
		return fmt.Errorf("cannot resolve the host in %s", server)
	case strings.Contains(msg, "i/o timeout"):
		return fmt.Errorf("%s did not answer — check the address and any firewall in between", server)
	case strings.Contains(msg, "does not match the invite"):
		return errors.New(msg)
	case strings.Contains(msg, "certificate"):
		return fmt.Errorf("%s presented a certificate this client will not accept: %w", server, err)
	}
	return err
}
