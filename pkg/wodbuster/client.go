package wodbuster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client talks to one box as one athlete.
//
// Every method is exactly one HTTP request. No retries, no sleeps, no polling,
// no re-authentication: that is policy, and policy belongs to the caller (or to
// the race subpackage). A *Client is safe for concurrent use and cheap to
// build, so one per athlete is the intended shape.
type Client struct {
	http      *http.Client
	base      string
	session   Session
	jar       *recordingJar
	userAgent string
	log       *slog.Logger

	// booking serialises this athlete's Book / JoinWaitlist / Cancel calls.
	//
	// WodBuster allows one booking operation per athlete at a time: a second
	// one arriving while the first is in flight is refused with "Estás usando
	// la reserva de clases en otro sitio". Chasing three classes at an opening
	// therefore has the goals colliding with each other, each collision costing
	// a round trip and a retry. Queueing them here turns a guaranteed refusal
	// into a short wait, and halves the requests the box's server sees.
	//
	// Reads are not affected: Schedule stays parallel, which is where the
	// waiting actually matters.
	booking chan struct{}
}

type config struct {
	httpClient *http.Client
	userAgent  string
	log        *slog.Logger
}

type Option func(*config)

// WithHTTPClient supplies the transport. Use it to set timeouts, a proxy, or —
// importantly for a scheduled run — an IdleConnTimeout longer than the wait,
// so the warm connection survives until the moment it is needed.
func WithHTTPClient(c *http.Client) Option { return func(cf *config) { cf.httpClient = c } }

func WithUserAgent(ua string) Option { return func(cf *config) { cf.userAgent = ua } }

func WithLogger(l *slog.Logger) Option { return func(cf *config) { cf.log = l } }

const defaultUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

// NewClient builds a client for an authenticated session.
func NewClient(s Session, opts ...Option) (*Client, error) {
	if err := s.Valid(); err != nil {
		return nil, err
	}
	base, err := s.baseParsed()
	if err != nil {
		return nil, err
	}

	cf := config{userAgent: defaultUserAgent, log: slog.New(discardHandler{})}
	for _, o := range opts {
		o(&cf)
	}

	// The caller's http.Client is copied, never mutated, and the copy always
	// gets a jar of its own. Sharing one transport across athletes is the point
	// of WithHTTPClient — sharing a cookie jar would put two athletes' sessions
	// in the same request and book for whichever one the server saw last.
	var hc http.Client
	if cf.httpClient != nil {
		hc = *cf.httpClient
	} else {
		hc = http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				MaxIdleConnsPerHost: 4,
				IdleConnTimeout:     30 * time.Minute,
				ForceAttemptHTTP2:   true,
			},
		}
	}
	jar, err := newRecordingJar()
	if err != nil {
		return nil, err
	}
	hc.Jar = jar
	// SetCookies is also what records the seed for Session.
	jar.SetCookies(base, s.Cookies)
	// The login happens on the parent domain; carry the cookies there too.
	if parent, err := url.Parse("https://wodbuster.com"); err == nil {
		jar.SetCookies(parent, s.Cookies)
	}

	return &Client{
		http:      &hc,
		base:      s.BaseURL(),
		session:   s,
		jar:       jar,
		userAgent: cf.userAgent,
		log:       cf.log,
		booking:   make(chan struct{}, 1),
	}, nil
}

// Session returns the session as it stands now: the cookies this client was
// built from, with every cookie the server has set since replacing its older
// version. WodBuster renews .WBAuth on ordinary requests, so after a Ping the
// returned session can outlive the one passed to NewClient. IssuedAt is left
// alone: it stays the time of the login that minted the session.
func (c *Client) Session() Session {
	s := c.session
	s.Cookies = c.jar.snapshot()
	return s
}

// Box is the centre this client is bound to.
func (c *Client) Box() string { return c.session.Box }

func (c *Client) get(ctx context.Context, path string) ([]byte, *http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("User-Agent", c.userAgent)

	// Every call to WodBuster shows up here at debug, with how long it took.
	// At an opening the timings are the evidence: which request landed first,
	// which one the server sat on, how long the day took to appear.
	started := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Debug("wodbuster request failed",
			"path", path, "took", time.Since(started).Round(time.Millisecond), "err", err)
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	c.log.Debug("wodbuster request",
		"path", path, "status", resp.StatusCode, "bytes", len(body),
		"took", time.Since(started).Round(time.Millisecond))
	if err != nil {
		return nil, resp, err
	}
	return body, resp, nil
}

// looksLikeLogin spots the usual shape of an expired session: the handler
// answers with the login page (or a redirect to it) instead of JSON.
//
// A 403 alone is not enough: a Cloudflare "Access denied" page or a WAF block
// answers 403 too, and calling that an expired session makes the bot throw
// away a good one and log in again. A 403 counts only with the login page in
// it, which the checks below find.
func looksLikeLogin(resp *http.Response, body []byte) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return true
	}
	if loc := resp.Header.Get("Location"); strings.Contains(strings.ToLower(loc), "login") {
		return true
	}
	if strings.Contains(strings.ToLower(resp.Request.URL.Path), "login") {
		return true
	}
	if isJSONOK(resp) {
		return false
	}
	head := strings.ToLower(string(body[:min(len(body), 2048)]))
	return strings.Contains(head, "<html") && strings.Contains(head, "login")
}

// looksLikeChallenge spots a Cloudflare challenge page: the cf-mitigated header,
// or the interstitial's title. It says nothing about the session, which may
// well still be good.
func looksLikeChallenge(resp *http.Response, body []byte) bool {
	if resp == nil {
		return false
	}
	if resp.Header.Get("Cf-Mitigated") != "" {
		return true
	}
	if isJSONOK(resp) {
		return false
	}
	head := strings.ToLower(string(body[:min(len(body), 4096)]))
	return strings.Contains(head, "<title>just a moment") ||
		strings.Contains(head, "<title>attention required")
}

// isJSONOK reports a 200 that says it is JSON: how every handler answers when
// all is well. Neither a login page nor a Cloudflare interstitial comes that
// way, so the body scans above can skip it instead of lowercasing a copy of
// every successful response.
func isJSONOK(resp *http.Response) bool {
	if resp.StatusCode != http.StatusOK {
		return false
	}
	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return err == nil && (mt == "application/json" || strings.HasSuffix(mt, "+json"))
}

func (c *Client) getJSON(ctx context.Context, op, path string, out any) error {
	body, resp, err := c.get(ctx, path)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	// Challenge first: Cloudflare answers 403, which looksLikeLogin would
	// otherwise call an expired session.
	if looksLikeChallenge(resp, body) {
		return fmt.Errorf("%s: %w", op, ErrChallenge)
	}
	if looksLikeLogin(resp, body) {
		return fmt.Errorf("%s: %w", op, ErrSessionExpired)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: unexpected HTTP %d", op, resp.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%s: unreadable response: %w", op, err)
	}
	return nil
}

// Schedule reads one day.
func (c *Client) Schedule(ctx context.Context, d Date) (Schedule, error) {
	var raw wireDay
	path := fmt.Sprintf("/athlete/handlers/LoadClass.ashx?ticks=%d&idu=%s",
		d.ticks(), url.QueryEscape(c.session.AthleteID))
	if err := c.getJSON(ctx, "Schedule", path, &raw); err != nil {
		return Schedule{}, err
	}
	return raw.toSchedule(d), nil
}

// Book takes the place. id must come from a Schedule read for the same date —
// see ClassID's doc on why it cannot be stored.
func (c *Client) Book(ctx context.Context, id ClassID, d Date) error {
	return c.action(ctx, "Book", "Calendario_Inscribir", id, d)
}

// JoinWaitlist signs up for the waiting list of a full class.
func (c *Client) JoinWaitlist(ctx context.Context, id ClassID, d Date) error {
	return c.action(ctx, "JoinWaitlist", "Calendario_Avisar", id, d)
}

// Cancel gives the place back.
//
// Incomplete, deliberately: the server can answer a cancellation with
// NeedConfirm, meaning "this is outside the cancellation window, the class will
// count as attended — still want to?", and expects the same call again with
// &confirm=1. This does not do that, so a late cancellation comes back as an
// *APIError and the place is not given up. Saying yes on the caller's behalf
// would be worse than failing: see todo.md item 10.
func (c *Client) Cancel(ctx context.Context, id ClassID, d Date) error {
	return c.action(ctx, "Cancel", "Calendario_Borrar", id, d)
}

func (c *Client) action(ctx context.Context, op, handler string, id ClassID, d Date) error {
	// One booking operation per athlete, waiting our turn rather than being
	// told to. A caller who cancels while queued leaves immediately.
	select {
	case c.booking <- struct{}{}:
		defer func() { <-c.booking }()
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", op, ctx.Err())
	}

	// An empty id is what wireID leaves behind when the server sent none.
	// Sending it would book nothing, or something else.
	if id == "" {
		return fmt.Errorf("%s: %w", op, ErrUnreadableClassID)
	}

	var raw wireAction
	// connectionId is the SignalR channel for live updates; empty is fine.
	// The id is an opaque token; the site's own JS sends it encodeURIComponent'd.
	path := fmt.Sprintf("/athlete/handlers/%s.ashx?id=%s&ticks=%d&idu=%s&connectionId=",
		handler, url.QueryEscape(string(id)), d.ticks(), url.QueryEscape(c.session.AthleteID))
	if err := c.getJSON(ctx, op, path, &raw); err != nil {
		return err
	}
	res := raw.result()
	if res.EsCorrecto {
		if res.NeedAdminConfirm {
			c.log.Warn("the box still has to confirm this booking", "op", op, "class", id)
		}
		return nil
	}
	msg := res.message()
	c.log.Debug("wodbuster rejected an action", "op", op, "class", id, "message", msg)
	return classify(op, msg)
}

// Ping is the cheapest authenticated call there is. It answers one question —
// does the server still accept this session — and returns ErrSessionExpired
// when it does not.
//
// It doubles as the connection warmer: calling it shortly before a booking
// window reopens any TLS connection the transport let go idle.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.Schedule(ctx, DateOf(time.Now()))
	return err
}

// ServerTime reads the server's own clock from the Date response header.
// Resolution is one second, truncated down — ServerClock corrects for that.
func (c *Client) ServerTime(ctx context.Context) (time.Time, error) {
	_, resp, err := c.get(ctx, "/athlete/reservas.aspx")
	if err != nil {
		return time.Time{}, fmt.Errorf("ServerTime: %w", err)
	}
	h := resp.Header.Get("Date")
	if h == "" {
		return time.Time{}, fmt.Errorf("ServerTime: server sent no Date header")
	}
	t, err := http.ParseTime(h)
	if err != nil {
		return time.Time{}, fmt.Errorf("ServerTime: unreadable Date header %q: %w", h, err)
	}
	return t, nil
}

type discardHandler struct{}

func (discardHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardHandler) Handle(context.Context, slog.Record) error { return nil }
func (d discardHandler) WithAttrs([]slog.Attr) slog.Handler      { return d }
func (d discardHandler) WithGroup(string) slog.Handler           { return d }
