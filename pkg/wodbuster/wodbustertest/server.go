// Package wodbustertest runs a fake WodBuster that speaks the real protocol.
//
// It exists because the real thing can only be tested once a week. A gym
// publishes its schedule at a fixed hour on a fixed day; if the booking fails
// there is no second attempt until the next one. Generated mocks do not help
// with that — a mock asserts what you believe the client does, whereas this
// serves the bytes the client actually parses, and can be told to publish late,
// run out of places or reject a booking.
//
//	srv := wodbustertest.New(t)
//	srv.PublishAfter(500 * time.Millisecond)
//	srv.AddClass(wodbustertest.Class{Name: "Wod", Start: "07:00", Capacity: 12})
//	client, _ := wodbuster.NewClient(srv.Session())
package wodbustertest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MihaiLupoiu/wodbuster-bot/pkg/wodbuster"
)

// Class describes a class to serve. Zero values are filled in with sane
// defaults by AddClass.
type Class struct {
	ID       int64
	Name     string
	Date     wodbuster.Date
	Start    string // "07:00"
	Capacity int
	Booked   int
	State    string // WodBuster's own TipoEstado; defaults to "Inscribible"

	// OnWaitlist puts the athlete on the waiting list, which the real server
	// shows as EstadoListaEspera.EnLista with an empty TipoEstado. Joining
	// the list through Calendario_Avisar sets it too.
	OnWaitlist bool
}

// Request is one call the client made, recorded for assertions.
type Request struct {
	Handler string // "LoadClass", "Calendario_Inscribir", ...
	ClassID int64  // decoded from Token; 0 when the token was not one of ours
	Token   string // the id exactly as the client sent it
	Ticks   int64
	Idu     string
	At      time.Time

	// UserAgent and Cookies are what the client actually put on the wire.
	// Identity travels in the cookies, so a test that cares which athlete a
	// booking was made for has to look here.
	UserAgent string
	Cookies   []*http.Cookie
}

// Server is a fake WodBuster. Safe for concurrent use: the client under test
// will hit it from several goroutines at once, which is the point.
type Server struct {
	mu        sync.Mutex
	classes   []Class
	publishAt time.Time
	requests  []Request
	nextID    int64
	tokenSeq  int64 // bumped on every token minted, so no two reads match

	// RejectBooking, when set, makes every booking fail with this message
	// instead of consuming a place. Use it to exercise the losing path.
	rejectBooking string

	// rejectNext makes the next n bookings fail with rejectNextMsg, after
	// which the class behaves normally. It is how you rehearse losing the
	// first few rounds of a race and still getting in.
	rejectNext    int
	rejectNextMsg string

	// ExpireSession makes every handler answer with the login page.
	expireSession bool

	// challenge makes every handler answer with a Cloudflare challenge page.
	challenge bool

	// setCookies are sent in the Set-Cookie of every LoadClass answer, the
	// way WodBuster renews .WBAuth on an ordinary schedule read.
	setCookies []*http.Cookie

	// ServerSkew shifts the Date header, to test clock synchronisation.
	serverSkew time.Duration

	// delay holds every handler open for this long, widening the window in
	// which two requests can overlap.
	delay time.Duration

	// allowConcurrentBookings lifts the one-at-a-time rule, for tests that
	// want to isolate something else.
	allowConcurrentBookings bool

	// inFlight and maxInFlight record overlap per handler, which is how a test
	// can tell "queued" from "happened to be fast".
	inFlight    map[string]int
	maxInFlight map[string]int

	// booking holds the athlete ids with a booking operation in flight. The
	// real server allows one per athlete and refuses the rest — see
	// serveAction. Keyed by idu, so two athletes never block each other.
	booking map[string]bool

	srv *httptest.Server
}

// New starts a fake server that publishes immediately and shuts down with t.
func New(t *testing.T) *Server {
	t.Helper()
	s := &Server{
		nextID:      40000,
		inFlight:    map[string]int{},
		maxInFlight: map[string]int{},
		booking:     map[string]bool{},
	}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *Server) URL() string { return s.srv.URL }

// Session is a session pointing at this fake server. The Box is bogus on
// purpose — Client takes its base URL from the session, and tests override it
// through ClientOptions.
func (s *Server) Session() wodbuster.Session {
	return wodbuster.Session{
		Box:       "fake",
		AthleteID: "beca0b8c769d41fdbe5e29612b1ea99b",
		Cookies:   []*http.Cookie{{Name: "wb-test", Value: "1", Path: "/"}},
		IssuedAt:  time.Now(),
	}
}

// SessionFor is Session for a second athlete, so a test can put two of them on
// the same server and watch them not collide.
func (s *Server) SessionFor(athleteID string) wodbuster.Session {
	sess := s.Session()
	sess.AthleteID = athleteID
	return sess
}

// Transport routes every request to this fake server regardless of host, so a
// Client built from Session() reaches it.
func (s *Server) Transport() http.RoundTripper {
	target, _ := url.Parse(s.srv.URL)
	return &rewriteTransport{target: target, base: http.DefaultTransport}
}

// HTTPClient is the convenience form of Transport.
func (s *Server) HTTPClient() *http.Client {
	return &http.Client{Transport: s.Transport(), Timeout: 5 * time.Second}
}

type rewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt *rewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	clone.Host = rt.target.Host
	return rt.base.RoundTrip(clone)
}

// PublishAfter hides the schedule until d from now. Until then the handlers
// answer exactly as the real site does for an unpublished day: no classes, and
// a countdown.
func (s *Server) PublishAfter(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publishAt = time.Now().Add(d)
}

// AddClass registers a class and returns its id.
func (s *Server) AddClass(c Class) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.ID == 0 {
		s.nextID++
		c.ID = s.nextID
	}
	if c.Capacity == 0 {
		c.Capacity = 12
	}
	if c.State == "" && !c.OnWaitlist {
		c.State = "Inscribible"
	}
	if c.Name == "" {
		c.Name = "Wod"
	}
	if c.Start == "" {
		c.Start = "07:00"
	}
	s.classes = append(s.classes, c)
	return c.ID
}

// RejectBookings makes every booking fail with msg. Empty msg restores normal
// behaviour.
func (s *Server) RejectBookings(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectBooking = msg
}

// RejectNextBookings makes the next n booking calls fail with msg, then lets
// bookings succeed again.
func (s *Server) RejectNextBookings(n int, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectNext, s.rejectNextMsg = n, msg
}

// FillClass takes every remaining place, as if the rest of the gym got there
// first.
func (s *Server) FillClass(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.classes {
		if s.classes[i].ID == id {
			s.classes[i].Booked = s.classes[i].Capacity
			s.classes[i].State = "Avisable"
		}
	}
}

// MarkBooked makes the class read as booked by this athlete, as it would after
// a booking whose answer never arrived.
func (s *Server) MarkBooked(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.classes {
		if s.classes[i].ID == id {
			s.classes[i].Booked++
			s.classes[i].State = "Borrable"
		}
	}
}

// ExpireSession makes every handler answer with the login page.
func (s *Server) ExpireSession(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireSession = v
}

// Challenge makes every handler answer the way Cloudflare does when it steps
// in: a 403 marked cf-mitigated, with the "Just a moment..." page.
func (s *Server) Challenge(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.challenge = v
}

// RenewCookies makes every schedule read set these cookies, as WodBuster does
// when it renews .WBAuth. No arguments stops it.
func (s *Server) RenewCookies(cookies ...*http.Cookie) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setCookies = cookies
}

// SetSkew makes the server's Date header differ from the local clock.
func (s *Server) SetSkew(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serverSkew = d
}

// Requests returns a copy of everything the client asked for.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Count is how many times a handler was called.
func (s *Server) Count(handler string) int {
	n := 0
	for _, r := range s.Requests() {
		if r.Handler == handler {
			n++
		}
	}
	return n
}

// Delay holds every handler open for d, so that requests a client sends
// together actually overlap at the server.
func (s *Server) Delay(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delay = d
}

// AllowConcurrentBookings lifts the one-booking-per-athlete rule. The real
// server does not allow this; use it only to isolate behaviour that would
// otherwise be masked by the refusals.
func (s *Server) AllowConcurrentBookings(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowConcurrentBookings = v
}

// MaxConcurrent is the highest number of calls to a handler that were in
// flight at the same moment. One means the caller queued them.
func (s *Server) MaxConcurrent(handler string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxInFlight[handler]
}

// BookedCount is how many places have been taken on a class.
func (s *Server) BookedCount(id int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.classes {
		if c.ID == id {
			return c.Booked
		}
	}
	return -1
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	skew := s.serverSkew
	expired := s.expireSession
	challenge := s.challenge
	setCookies := s.setCookies
	s.mu.Unlock()

	w.Header().Set("Date", time.Now().Add(skew).UTC().Format(http.TimeFormat))

	q := r.URL.Query()
	id := classOf(q.Get("id"))
	ticks, _ := strconv.ParseInt(q.Get("ticks"), 10, 64)
	handler := strings.TrimSuffix(pathBase(r.URL.Path), ".ashx")

	s.mu.Lock()
	s.requests = append(s.requests, Request{
		Handler: handler, ClassID: id, Token: q.Get("id"), Ticks: ticks, Idu: q.Get("idu"), At: time.Now(),
		UserAgent: r.Header.Get("User-Agent"), Cookies: r.Cookies(),
	})
	s.inFlight[handler]++
	if s.inFlight[handler] > s.maxInFlight[handler] {
		s.maxInFlight[handler] = s.inFlight[handler]
	}
	delay := s.delay
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight[handler]--
		s.mu.Unlock()
	}()
	// Actions take their delay inside the athlete's lock — see serveAction —
	// so that "in flight" means what a test needs it to mean.
	if delay > 0 && !isAction(handler) {
		time.Sleep(delay)
	}

	if challenge {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cf-Mitigated", "challenge")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<!DOCTYPE html><html lang="en-US"><head><title>Just a moment...</title></head>`+
			`<body>Checking your browser</body></html>`)
		return
	}
	if expired {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `<!doctype html><html><head><title>Iniciar sesión</title></head>`+
			`<body><form action="/account/login.aspx"><input type="password"></form></body></html>`)
		return
	}

	switch handler {
	case "LoadClass":
		for _, c := range setCookies {
			http.SetCookie(w, c)
		}
		s.serveDay(w, ticks)
	case "Calendario_Inscribir", "Calendario_Avisar", "Calendario_Borrar":
		s.serveAction(w, handler, id, q.Get("idu"))
	default:
		// reservas.aspx and anything else: an empty 200 with a Date header,
		// which is all ServerTime needs.
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body>ok</body></html>")
	}
}

// Token mints an id for class id the way the real server does since
// 2026-12-20: an opaque string, different every time it is asked. Tests that
// call Book directly use it in place of a Schedule read.
func (s *Server) Token(id int64) wodbuster.ClassID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return wodbuster.ClassID(s.mint(id))
}

// ClassOf is the class a token minted by this server stands for, 0 if none.
func (s *Server) ClassOf(id wodbuster.ClassID) int64 { return classOf(string(id)) }

// mint must be called with s.mu held. The real tokens look like
// "r1_kj2_kMP1yQAsy…"; these keep the prefix and are readable in a failure.
func (s *Server) mint(id int64) string {
	s.tokenSeq++
	return fmt.Sprintf("r1_%d_%d", id, s.tokenSeq)
}

func classOf(token string) int64 {
	rest, ok := strings.CutPrefix(token, "r1_")
	if !ok {
		return 0
	}
	num, _, ok := strings.Cut(rest, "_")
	if !ok {
		return 0
	}
	id, err := strconv.ParseInt(num, 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// busyMsg is what WodBuster answers when an athlete already has a booking
// operation in flight, verbatim from firespain on 2026-09-27.
const busyMsg = "Estás usando la reserva de clases en otro sitio, " +
	"espera que termine y vuelve a intentarlo"

// serveAction enforces the rule that made a real opening interesting: one
// booking operation per athlete at a time. A second one arriving while the
// first is still running is refused outright — it does not queue, it does not
// take the place, it just loses. The athlete id is the key, so two athletes
// booking at the same moment do not see each other at all.
func (s *Server) serveAction(w http.ResponseWriter, handler string, id int64, idu string) {
	s.mu.Lock()
	if s.allowConcurrentBookings {
		d := s.delay
		s.mu.Unlock()
		if d > 0 {
			time.Sleep(d)
		}
		s.dispatchAction(w, handler, id)
		return
	}
	if s.booking[idu] {
		s.mu.Unlock()
		writeResult(w, false, busyMsg)
		return
	}
	s.booking[idu] = true
	delay := s.delay
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.booking, idu)
		s.mu.Unlock()
	}()
	if delay > 0 {
		time.Sleep(delay)
	}

	s.dispatchAction(w, handler, id)
}

func isAction(handler string) bool {
	switch handler {
	case "Calendario_Inscribir", "Calendario_Avisar", "Calendario_Borrar":
		return true
	}
	return false
}

func (s *Server) dispatchAction(w http.ResponseWriter, handler string, id int64) {
	switch handler {
	case "Calendario_Inscribir":
		s.serveBook(w, id)
	case "Calendario_Avisar":
		s.serveWaitlist(w, id)
	case "Calendario_Borrar":
		s.serveCancel(w, id)
	}
}

func (s *Server) serveDay(w http.ResponseWriter, ticks int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.publishAt.IsZero() && time.Now().Before(s.publishAt) {
		writeJSON(w, map[string]any{
			"Title":                    "sin publicar",
			"TipoNoClases":             "NoCalendar",
			"SegundosHastaPublicacion": time.Until(s.publishAt).Seconds(),
			"Data":                     []any{},
		})
		return
	}

	byHour := map[string][]any{}
	var order []string
	for _, c := range s.classes {
		if !c.Date.IsZero() && c.Date.String() != dateFromTicks(ticks) {
			continue
		}
		hour := c.Start + ":00"
		if _, seen := byHour[hour]; !seen {
			order = append(order, hour)
		}
		athletes := make([]map[string]any, c.Booked)
		for i := range athletes {
			athletes[i] = map[string]any{}
		}
		byHour[hour] = append(byHour[hour], map[string]any{
			"TipoEstado": c.State,
			"Valor": map[string]any{
				"Id": s.mint(c.ID), "Nombre": c.Name, "Plazas": c.Capacity,
				"HoraComienzo": hour, "AtletasEntrenando": athletes,
				"EstadoListaEspera": map[string]any{"EnLista": c.OnWaitlist},
			},
		})
	}

	if len(order) == 0 {
		// A day without classes in a published week, as firespain sent
		// 25/12 on 2026-12-20: no countdown field at all.
		writeJSON(w, map[string]any{"Title": "sin clases", "TipoNoClases": "NoCalendar", "Data": []any{}})
		return
	}
	data := make([]any, 0, len(order))
	for _, h := range order {
		data = append(data, map[string]any{"Hora": h, "Valores": byHour[h]})
	}
	writeJSON(w, map[string]any{
		"Title": "día de prueba", "SegundosHastaPublicacion": -100.0, "Data": data,
	})
}

func (s *Server) serveBook(w http.ResponseWriter, id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.rejectBooking != "" {
		writeResult(w, false, s.rejectBooking)
		return
	}
	if s.rejectNext > 0 {
		s.rejectNext--
		writeResult(w, false, s.rejectNextMsg)
		return
	}
	for i := range s.classes {
		c := &s.classes[i]
		if c.ID != id {
			continue
		}
		if c.Booked >= c.Capacity {
			writeResult(w, false, "La clase está completa")
			return
		}
		c.Booked++
		c.State = "Borrable"
		writeResult(w, true, "")
		return
	}
	writeResult(w, false, "Clase inexistente")
}

func (s *Server) serveWaitlist(w http.ResponseWriter, id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.classes {
		if c := &s.classes[i]; c.ID == id {
			c.OnWaitlist, c.State = true, ""
			writeResult(w, true, "")
			return
		}
	}
	writeResult(w, false, "Clase inexistente")
}

func (s *Server) serveCancel(w http.ResponseWriter, id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.classes {
		c := &s.classes[i]
		if c.ID == id && c.Booked > 0 {
			c.Booked--
			c.State = "Inscribible"
			writeResult(w, true, "")
			return
		}
	}
	writeResult(w, false, "No estabas inscrito")
}

// writeResult answers an action the way WodBuster does: the verdict under
// "Res", wrapped in a body that also carries the refreshed day. Getting this
// shape wrong here is not a detail — the client was written against a guess of
// it, passed every test, and reported real bookings as failures in production.
func writeResult(w http.ResponseWriter, ok bool, msg string) {
	writeJSON(w, map[string]any{
		"Res": map[string]any{
			"EsCorrecto": ok, "ErrorMsg": msg, "NeedAdminConfirm": false,
		},
		"Mantenimiento": false,
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func pathBase(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func dateFromTicks(ticks int64) string {
	return time.Unix(ticks, 0).UTC().Format("2006-01-02")
}
