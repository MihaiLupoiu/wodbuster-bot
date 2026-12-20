// Package browserauth logs in to WodBuster by driving a headless Chrome.
//
// Why a browser for this and plain HTTP for everything else: the login is an
// ASP.NET WebForms page with CSRFToken, __VIEWSTATE, __VIEWSTATEC and
// __EVENTVALIDATION, followed by a "remember this device" step that lives in an
// UpdatePanel. Replaying that by hand is possible but brittle in a way that
// breaks silently. Chrome just does it.
//
// It costs 5-15 seconds and a few hundred MB, so it belongs in a warm-up phase
// minutes before a booking window, never inside it. Once Authenticate returns a
// Session, the browser is gone and the race runs on plain HTTP.
//
// This package is separate so that the core has no browser dependency. Note
// that chromedp does NOT bundle a browser: Chrome or Chromium must be installed
// (`apt install chromium`), which is the practical cost of this approach.
package browserauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"

	"github.com/MihaiLupoiu/wodbuster-bot/pkg/wodbuster"
)

const loginURL = "https://wodbuster.com/account/login.aspx"

// pageLanguage is the language the browser asks WodBuster for. Since a deploy
// between 2026-11-08 and 2026-11-13 the login page follows Accept-Language,
// and a container's Chromium with no locale asks for English. Every login on
// 2026-11-15 then sat on an English "Remember this device?" that a check for
// the Spanish wording never recognised. Spanish is what the page served for
// as long as this bot has existed, and what every text match here was written
// against; the device prompt is also found by its controls, so a page in
// another language still gets answered.
const (
	pageLanguage   = "es-ES"
	acceptLanguage = "es-ES,es"
)

// headlessUserAgent replaces the one Chrome sends when it has no window, which
// says "HeadlessChrome" and which Cloudflare — sitting in front of WodBuster —
// answers with an interstitial the login form never arrives behind. Any
// ordinary Chrome UA gets through; it is the giveaway string that is the
// problem, not the automation.
const headlessUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) " +
	"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"

// Known control ids, as of 2026-08. They are tried first and the DOM is
// searched by shape if they have moved — see jsMarkFields.
const (
	idEmail       = "body_body_CtlLogin_IoEmail"
	idPassword    = "body_body_CtlLogin_IoPassword"
	idSubmit      = "body_body_CtlLogin_CtlAceptar"
	idTrustDevice = "body_body_CtlConfiar_CtlSeguro"
	idJustOnce    = "body_body_CtlConfiar_CtlNoSeguro"
)

// The "remember this device" choice is a pair of radios that post back on
// click. Their ids are WebForms-generated, but the value= is the control's own
// name and has survived the id changing under us once already.
const (
	valTrustDevice = "CtlSeguro"
	valJustOnce    = "CtlNoSeguro"
)

// Selectors used for typing: jsMarkFields tags the real elements with data-wb
// so we never depend on the literal ASP.NET ids.
const (
	selEmail    = `[data-wb="email"]`
	selPassword = `[data-wb="password"]`
	selSubmit   = `[data-wb="submit"]`
)

// reAthleteID pulls the idu out of the Crossfit.Init(...) call the booking page
// prints inline. It is the sixth argument.
var reAthleteID = regexp.MustCompile(`Crossfit\.Init\(\s*(?:[^,]*,\s*){5}'([^']+)'`)

// jsDescribeClickables lists every clickable on the page with its id and
// trimmed text. When the "remember this device" step changes, this is what
// tells us the new control names without a round trip to the browser.
const jsDescribeClickables = `(function(){
  var els = document.querySelectorAll('a,button,input[type=submit],input[type=button],[onclick],[role=button]');
  var out = [];
  for (var i = 0; i < els.length && out.length < 25; i++) {
    var t = ((els[i].innerText || els[i].textContent || els[i].value || '') + '')
      .replace(/\s+/g, ' ').trim().slice(0, 80);
    out.push({tag: els[i].tagName, id: els[i].id || '', text: t});
  }
  return out;
})()`

// deviceTexts are the label words for each answer, in every language the login
// page offers that we have seen. Lowercase.
const (
	deviceTextsTrust    = `["recordar este dispositivo","remember this device"]`
	deviceTextsJustOnce = `["no recordar","do not remember"]`
)

// jsPickDevice answers the "remember this device" question. It tries the known
// id, then the radio's value=, then the visible label — three independent ways
// in, because this step is the one that has already broken once and it breaks
// after the password is typed, where a failure costs a whole booking window.
// It reports which route worked so a drift shows up in the logs.
const jsPickDevice = `(function(id, value, texts){
  function fire(el, via) {
    if (!el) return '';
    el.click();
    return via;
  }
  var byID = document.getElementById(id);
  if (byID) return fire(byID, 'id');

  var radios = document.querySelectorAll('input[type=radio]');
  for (var i = 0; i < radios.length; i++) {
    if (radios[i].value === value) return fire(radios[i], 'value');
  }

  var labels = document.querySelectorAll('label[for]');
  for (var i = 0; i < labels.length; i++) {
    var t = ((labels[i].innerText || labels[i].textContent || '') + '').toLowerCase();
    for (var j = 0; j < texts.length; j++) {
      if (t.indexOf(texts[j]) !== -1) {
        return fire(document.getElementById(labels[i].htmlFor), 'label');
      }
    }
  }
  return '';
})(%q, %q, %s)`

// jsMarkFields locates the three login controls and tags them.
//
// WebForms ids are generated from control nesting, so moving a control in the
// designer renames it. Falling back to shape — the form that contains a
// password input — survives that. The return value says which route was taken
// for each field so the caller can warn when the ids have drifted.
// jsSubmit clicks the button jsMarkFields marked, from inside the page. The
// click is deferred so that the navigation it starts does not tear down the
// context this script is answering from.
const jsSubmit = `(function(){
	const b = document.querySelector('[data-wb="submit"]');
	if (!b) return false;
	setTimeout(() => b.click(), 0);
	return true;
})()`

const jsMarkFields = `(function(){
  var out = {};
  function mark(el, name, via) {
    if (!el) return false;
    el.setAttribute('data-wb', name);
    out[name] = via;
    return true;
  }
  mark(document.getElementById('body_body_CtlLogin_IoEmail'), 'email', 'id');
  mark(document.getElementById('body_body_CtlLogin_IoPassword'), 'password', 'id');
  mark(document.getElementById('body_body_CtlLogin_CtlAceptar'), 'submit', 'id');

  var pass = document.querySelector('input[type=password]');
  var form = pass ? pass.form : document.querySelector('form');
  if (form) {
    if (!out.password) mark(pass, 'password', 'shape');
    if (!out.email) {
      mark(form.querySelector('input[type=email]') || form.querySelector('input[type=text]'),
           'email', 'shape');
    }
    if (!out.submit) {
      var b = form.querySelectorAll('input[type=submit],button[type=submit],button:not([type])');
      for (var i = 0; i < b.length; i++) {
        var t = ((b[i].value || b[i].innerText || '') + '').toLowerCase();
        if (t.indexOf('acept') !== -1 || t.indexOf('entrar') !== -1 || t.indexOf('iniciar') !== -1) {
          mark(b[i], 'submit', 'text');
          break;
        }
      }
      if (!out.submit && b.length) mark(b[0], 'submit', 'first');
    }
  }
  return out;
})()`

// jsClickByText clicks the first clickable element whose text contains one of
// the given lowercase strings.
const jsClickByText = `(function(texts){
  var els = document.querySelectorAll('a,button,input[type=submit],input[type=button],[onclick],[role=button]');
  for (var i = 0; i < els.length; i++) {
    var t = ((els[i].innerText || els[i].textContent || els[i].value || '') + '').toLowerCase();
    if (!t) continue;
    for (var j = 0; j < texts.length; j++) {
      if (t.indexOf(texts[j]) !== -1) { els[i].click(); return texts[j]; }
    }
  }
  return '';
})(%s)`

// ErrRejected is WodBuster saying no to the email and password. Anything else
// that fails a login — a slow page, a prompt that did not take — may work on a
// second try; this will not, and retrying it only risks locking the account.
var ErrRejected = errors.New("browserauth: WodBuster rejected the credentials")

// Where a login can be when it runs out of time. They are the values of
// StuckError.Reason, and bounded on purpose: the bot counts them in a metric.
const (
	StuckCloudflare   = "cloudflare"    // a Cloudflare challenge is on the page
	StuckDevicePrompt = "device_prompt" // "remember this device" never went away
	StuckRoadToBox    = "roadtobox"     // stopped on WodBuster's box hand-off page
	StuckLoginPage    = "login_page"    // back on, or never left, the login form
	StuckOther        = "other"
)

// StuckError is a login that ran out of time, with what the page showed when
// it did. "Did not finish in time" alone told us nothing on 2026-10-18; where
// it stopped is what tells a Cloudflare challenge apart from WodBuster's own
// pages misbehaving.
type StuckError struct {
	Reason  string   // one of the Stuck* constants
	URL     string   // where the browser was
	Title   string   // the page's <title>
	Cookies []string // cookie names in the jar; cf_clearance or __cf_bm mean Cloudflare stepped in
}

func (e *StuckError) Error() string {
	return fmt.Sprintf("browserauth: login did not finish in time (stuck: %s, at %s, title %q)",
		e.Reason, e.URL, e.Title)
}

// jsPageState reads what the login loop needs from the page in one round trip.
// cf is true when the page carries any of Cloudflare's challenge markers: the
// Turnstile widget or its iframe, the challenge-platform script, or the
// interstitial's wording.
//
// device is true when the "remember this device" question is on the page. It is
// found by its radios first — their value= is the control's name and does not
// change with the language — and by its wording only as a fallback.
const jsPageState = `(function(){
  var body = (document.body ? document.body.innerText : '').slice(0,4000).toLowerCase();
  var title = document.title || '';
  var device = !!document.querySelector(
      'input[type=radio][value="CtlSeguro"], input[type=radio][value="CtlNoSeguro"], ' +
      '#body_body_CtlConfiar_CtlSeguro, #body_body_CtlConfiar_CtlNoSeguro') ||
    /recordar este dispositivo|remember this device/.test(body);
  var lang = (document.documentElement && document.documentElement.lang) || '';
  var cf = !!document.querySelector(
      'iframe[src*="challenges.cloudflare.com"], .cf-turnstile, [name="cf-turnstile-response"], ' +
      'script[src*="/cdn-cgi/challenge-platform"], #challenge-form, #cf-challenge-running') ||
    /just a moment|verify you are human|checking your browser|verifica que eres humano/i
      .test(title + ' ' + body.slice(0,500));
  return {body: body, title: title, cf: cf, device: device, lang: lang};
})()`

type pageState struct {
	Body   string `json:"body"`
	Title  string `json:"title"`
	CF     bool   `json:"cf"`
	Device bool   `json:"device"` // the "remember this device" question is showing
	Lang   string `json:"lang"`   // <html lang>, to tell a language switch apart in the logs
}

// roadToBoxGrace is how long the login waits on roadtobox.aspx for WodBuster to
// move on by itself before going to the box directly. A good login passes
// through it in well under a second; on 2026-10-14 one sat there for 45s.
const roadToBoxGrace = 3 * time.Second

// Credentials are an athlete's WodBuster login.
//
// They are used once, to mint a Session, and are not retained. Callers should
// decrypt them as late as possible and drop them straight after.
type Credentials struct {
	Email    string
	Password string
}

// Authenticator drives a browser to produce a Session. It satisfies the shape
// the consumer is expected to depend on, so a future HTTP-only implementation
// can replace it without touching callers.
type Authenticator struct {
	chromePath     string
	headless       bool
	trustDevice    bool
	diagnosticsDir string
	userAgent      string
	onDrift        func(control, via string)
	timeout        time.Duration
	log            *slog.Logger
}

type Option func(*Authenticator)

// WithChromePath points at a specific browser binary. By default chromedp
// searches the usual locations (chromium, chromium-browser, google-chrome...).
func WithChromePath(p string) Option { return func(a *Authenticator) { a.chromePath = p } }

// WithHeadless(false) opens a real window. Useful when the login breaks and you
// want to watch what the page is doing.
func WithHeadless(v bool) Option { return func(a *Authenticator) { a.headless = v } }

// WithTrustDevice picks "remember this device" instead of "just once". Only
// worth setting if the resulting cookie is going to be persisted.
func WithTrustDevice(v bool) Option { return func(a *Authenticator) { a.trustDevice = v } }

// WithDiagnosticsDir makes a failed login leave an HTML dump and a screenshot
// in that directory. Passwords are stripped from the HTML.
func WithDiagnosticsDir(d string) Option { return func(a *Authenticator) { a.diagnosticsDir = d } }

// WithUserAgent overrides the User-Agent used in headless mode. The default
// already passes Cloudflare; set this only if that stops being true.
func WithUserAgent(ua string) Option {
	return func(a *Authenticator) {
		if ua != "" {
			a.userAgent = ua
		}
	}
}

func WithTimeout(d time.Duration) Option { return func(a *Authenticator) { a.timeout = d } }

func WithLogger(l *slog.Logger) Option { return func(a *Authenticator) { a.log = l } }

// WithDriftObserver is called whenever a control is found by something other
// than its known id — "email" by shape, the device choice by value or label.
// Every such call is WodBuster having moved something under us, which is worth
// a metric rather than a log line nobody reads: the ids have changed once
// already, and the next time should be noticed before an opening, not during.
func WithDriftObserver(f func(control, via string)) Option {
	return func(a *Authenticator) { a.onDrift = f }
}

func New(opts ...Option) *Authenticator {
	a := &Authenticator{
		headless:  true,
		userAgent: headlessUserAgent,
		timeout:   90 * time.Second,
		log:       slog.New(slog.NewTextHandler(io_discard{}, &slog.HandlerOptions{Level: slog.LevelError + 1})),
	}
	for _, o := range opts {
		o(a)
	}
	return a
}

type io_discard struct{}

func (io_discard) Write(p []byte) (int, error) { return len(p), nil }

// allocatorOptions is how the browser is started: a separate method so that a
// test can start the same browser against a local page.
func (a *Authenticator) allocatorOptions() []chromedp.ExecAllocatorOption {
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", a.headless),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.WindowSize(1280, 900),
		chromedp.Flag("lang", pageLanguage),
		chromedp.Flag("accept-lang", acceptLanguage),
	)
	if a.headless {
		opts = append(opts, chromedp.UserAgent(a.userAgent))
	}
	if a.chromePath != "" {
		opts = append(opts, chromedp.ExecPath(a.chromePath))
	}
	return opts
}

// Authenticate logs in and returns a Session. The browser is closed before it
// returns.
func (a *Authenticator) Authenticate(ctx context.Context, box string, cr Credentials) (wodbuster.Session, error) {
	var zero wodbuster.Session
	if strings.TrimSpace(box) == "" {
		return zero, fmt.Errorf("browserauth: no box given")
	}
	if cr.Email == "" || cr.Password == "" {
		return zero, fmt.Errorf("browserauth: email and password are required")
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(ctx, a.allocatorOptions()...)
	defer cancelAlloc()
	browserCtx, cancelBrowser := chromedp.NewContext(allocCtx,
		chromedp.WithErrorf(func(f string, v ...any) { a.log.Debug(fmt.Sprintf(f, v...)) }))
	defer cancelBrowser()

	runCtx, cancelRun := context.WithTimeout(browserCtx, a.timeout)
	defer cancelRun()

	a.log.Info("authenticating", "box", box, "email", cr.Email)

	if err := chromedp.Do(runCtx,
		chromedp.Navigate(loginURL),
		chromedp.WaitReady(chromedp.CSS("form")),
	); err != nil {
		return zero, fmt.Errorf("browserauth: could not open the login page: %w", err)
	}

	// A cookie banner, if present, gets the most private answer available. If
	// there is none, nothing happens and we carry on.
	_, _ = chromedp.Run(runCtx, chromedp.Evaluate[string](
		fmt.Sprintf(jsClickByText, `["rechazar","solo las necesarias","solo necesarias","denegar"]`)))

	via, err := chromedp.Run(runCtx, chromedp.Evaluate[map[string]string](jsMarkFields))
	if err != nil {
		return zero, fmt.Errorf("browserauth: could not inspect the login form: %w", err)
	}
	var missing []string
	for _, f := range []string{"email", "password", "submit"} {
		if via[f] == "" {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		a.dump(runCtx, "login-form")
		return zero, fmt.Errorf("browserauth: the login form changed, cannot find %s",
			strings.Join(missing, ", "))
	}
	for _, f := range []string{"email", "password", "submit"} {
		if via[f] != "id" {
			a.log.Warn("login control no longer has its usual id; found it by shape",
				"field", f, "via", via[f])
			a.drift(f, via[f])
		}
	}

	if err := chromedp.Do(runCtx,
		chromedp.SendKeys(chromedp.CSS(selEmail), cr.Email),
		chromedp.SendKeys(chromedp.CSS(selPassword), cr.Password),
	); err != nil {
		a.dump(runCtx, "login-submit")
		return zero, fmt.Errorf("browserauth: could not submit the login form: %w", err)
	}
	// Submitted through the DOM, not with a mouse click. A mouse click lands
	// on the coordinates the button had when it was measured, and the new
	// login card is still settling then: on 2026-12-20 one click hit nothing
	// (stuck on the login page with the form filled in) and another hit the
	// "¿Olvidaste la contraseña?" link below the button.
	if submitted, err := chromedp.Run(runCtx, chromedp.Evaluate[bool](jsSubmit)); err != nil || !submitted {
		a.dump(runCtx, "login-submit")
		if err == nil {
			err = errors.New("the submit button is gone")
		}
		return zero, fmt.Errorf("browserauth: could not submit the login form: %w", err)
	}

	deviceID, deviceValue, deviceText := idJustOnce, valJustOnce, deviceTextsJustOnce
	if a.trustDevice {
		deviceID, deviceValue, deviceText = idTrustDevice, valTrustDevice, deviceTextsTrust
	}

	deadline := time.Now().Add(a.timeout / 2)
	dumpedPrompt := false
	sawChallenge := false
	var onRoadToBoxSince time.Time
	var href string
	var page pageState
	for {
		if time.Now().After(deadline) {
			a.dump(runCtx, "login-stuck")
			stuck := &StuckError{
				Reason:  stuckReason(href, page),
				URL:     href,
				Title:   page.Title,
				Cookies: cookieNames(runCtx),
			}
			a.log.Warn("login stuck", "reason", stuck.Reason, "url", stuck.URL,
				"title", stuck.Title, "lang", page.Lang, "cookies", stuck.Cookies,
				"cloudflare_seen", sawChallenge || page.CF)
			return zero, stuck
		}

		var err error
		if href, err = chromedp.Run(runCtx, chromedp.Location()); err == nil {
			page, err = chromedp.Run(runCtx, chromedp.Evaluate[pageState](jsPageState))
		}
		if err != nil {
			return zero, fmt.Errorf("browserauth: lost the page during login: %w", err)
		}
		body := page.Body

		if strings.Contains(href, box+".wodbuster.com") {
			break
		}
		if page.CF && !sawChallenge {
			// Logged as it happens, not only at the timeout: a challenge that
			// clears by itself still says Cloudflare is watching.
			sawChallenge = true
			a.log.Warn("Cloudflare challenge on the login", "url", href, "title", page.Title)
			a.dump(runCtx, "cloudflare")
		}
		if looksRejected(body) {
			return zero, ErrRejected
		}
		if strings.Contains(href, "/account/roadtobox.aspx") {
			// WodBuster's hand-off from the shared login to the box. It usually
			// forwards by itself; when it does not, the session is already
			// made, so go to the box ourselves — the booking page below proves
			// it, or fails loudly with a dump.
			if onRoadToBoxSince.IsZero() {
				onRoadToBoxSince = time.Now()
			} else if time.Since(onRoadToBoxSince) >= roadToBoxGrace {
				a.log.Warn("login stopped on roadtobox.aspx; going to the box directly",
					"waited", time.Since(onRoadToBoxSince).Round(time.Millisecond), "title", page.Title)
				break
			}
		}
		if page.Device {
			via, _ := chromedp.Run(runCtx, chromedp.Evaluate[string](
				fmt.Sprintf(jsPickDevice, deviceID, deviceValue, deviceText)))
			switch via {
			case "":
				// None of the three routes found the control. Record what the
				// page does offer, once: this step has already changed under
				// us once, and the dump is how we learn what it changed to.
				a.log.Warn("could not answer the device prompt",
					"id", deviceID, "value", deviceValue, "text", deviceText)
				if !dumpedPrompt {
					dumpedPrompt = true
					a.dump(runCtx, "device-prompt")
					if controls, err := chromedp.Run(runCtx,
						chromedp.Evaluate[[]map[string]string](jsDescribeClickables)); err == nil {
						a.log.Warn("clickables on the device prompt", "controls", controls)
					}
				}
			case "id":
				a.log.Debug("answered the device prompt", "id", deviceID)
			default:
				a.log.Warn("device control id is gone; found it another way",
					"id", deviceID, "via", via)
				a.drift("device", via)
			}
		} else {
			a.log.Debug("waiting for the login to land", "url", href)
		}

		select {
		case <-runCtx.Done():
			return zero, runCtx.Err()
		case <-time.After(400 * time.Millisecond):
		}
	}

	if err := chromedp.Do(runCtx,
		chromedp.Navigate("https://"+box+".wodbuster.com/athlete/reservas.aspx"),
		chromedp.WaitReady(chromedp.CSS("body")),
	); err != nil {
		return zero, fmt.Errorf("browserauth: could not load the booking page: %w", err)
	}
	html, err := chromedp.Run(runCtx, chromedp.OuterHTML(chromedp.CSS("html")))
	if err != nil {
		return zero, fmt.Errorf("browserauth: could not load the booking page: %w", err)
	}
	m := reAthleteID.FindStringSubmatch(html)
	if m == nil {
		a.dump(runCtx, "no-athlete-id")
		return zero, fmt.Errorf("browserauth: could not find the athlete id on the booking page")
	}

	// Storage.getCookies, not Network.getCookies: the latter returns only what
	// the current page can see, which on the box subdomain leaves behind the
	// host-only cookies the login set on wodbuster.com itself.
	res, err := chromedp.Call(runCtx, storage.GetCookies, storage.GetCookiesParams{})
	if err != nil {
		return zero, fmt.Errorf("browserauth: could not read the session cookies: %w", err)
	}
	jar := res.Cookies

	kept := toHTTPCookies(jar, box)
	if a.log.Enabled(runCtx, slog.LevelDebug) {
		names := make([]string, 0, len(kept))
		for _, c := range kept {
			names = append(names, c.Name)
		}
		a.log.Debug("session cookies", "in_jar", len(jar), "kept", names)
	}

	sess := wodbuster.Session{
		Box:       box,
		AthleteID: m[1],
		Cookies:   kept,
		IssuedAt:  time.Now(),
	}
	if err := sess.Valid(); err != nil {
		return zero, fmt.Errorf("browserauth: %w", err)
	}
	a.log.Info("authenticated", "box", box, "cookies", len(sess.Cookies))
	return sess, nil
}

func (a *Authenticator) drift(control, via string) {
	if a.onDrift != nil {
		a.onDrift(control, via)
	}
}

// toHTTPCookies keeps every cookie for wodbuster.com and the box subdomain.
// The whole jar is kept on purpose: a login leaves several cookies and guessing
// which one matters works until it doesn't.
func toHTTPCookies(jar []*network.Cookie, box string) []*http.Cookie {
	hosts := []string{"wodbuster.com", box + ".wodbuster.com"}
	seen := map[string]bool{}
	var out []*http.Cookie
	for _, c := range jar {
		domain := strings.TrimPrefix(c.Domain, ".")
		keep := false
		for _, h := range hosts {
			if h == domain || strings.HasSuffix(h, "."+domain) {
				keep = true
				break
			}
		}
		if !keep {
			continue
		}
		key := c.Name + "\x00" + c.Path
		if seen[key] {
			continue
		}
		seen[key] = true
		hc := &http.Cookie{
			Name:     c.Name,
			Value:    c.Value,
			Path:     c.Path,
			Secure:   c.Secure,
			HttpOnly: c.HTTPOnly,
		}
		// Keep the expiry, so a stored session knows when it runs out.
		// Domain stays out: wodbuster.NewClient sets every cookie on both
		// the box and wodbuster.com, and Chrome reports host-only cookies
		// with a bare domain the jar would refuse on the other host.
		if !c.Session && c.Expires > 0 {
			hc.Expires = time.Unix(int64(c.Expires), 0).UTC()
		}
		out = append(out, hc)
	}
	return out
}

// stuckReason names where a login that ran out of time had stopped. A
// challenge wins over everything else: it is the one that explains the rest.
func stuckReason(href string, p pageState) string {
	switch {
	case p.CF:
		return StuckCloudflare
	case p.Device:
		return StuckDevicePrompt
	case strings.Contains(href, "/account/roadtobox.aspx"):
		return StuckRoadToBox
	case strings.Contains(href, "/account/login.aspx"):
		return StuckLoginPage
	default:
		return StuckOther
	}
}

// cookieNames lists the names, never the values, of every cookie in the
// browser. Best effort: it is only for the log line of a failed login.
func cookieNames(ctx context.Context) []string {
	res, err := chromedp.Call(ctx, storage.GetCookies, storage.GetCookiesParams{})
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(res.Cookies))
	for _, c := range res.Cookies {
		names = append(names, c.Name)
	}
	return names
}

func looksRejected(body string) bool {
	for _, s := range []string{
		"la contraseña no es correcta",
		"contraseña incorrecta",
		"usuario o contraseña",
		"no existe ningún usuario",
		"el email no existe",
	} {
		if strings.Contains(body, s) {
			return true
		}
	}
	return false
}

var rePasswordValue = regexp.MustCompile(
	`(?i)(<input[^>]*type=["']?password["']?[^>]*?)\svalue=(?:"[^"]*"|'[^']*'|[^\s>]*)`)

// dump writes the current page and a screenshot so a broken login can be
// diagnosed after the fact. Passwords are stripped.
func (a *Authenticator) dump(ctx context.Context, name string) {
	if a.diagnosticsDir == "" {
		return
	}
	if err := os.MkdirAll(a.diagnosticsDir, 0o700); err != nil {
		a.log.Warn("could not create the diagnostics directory", "err", err)
		return
	}
	stamp := time.Now().Format("20060102-150405.000")
	base := fmt.Sprintf("%s/%s-%s", strings.TrimRight(a.diagnosticsDir, "/"), name, stamp)

	html, err := chromedp.Run(ctx, chromedp.OuterHTML(chromedp.CSS("html")))
	var png []byte
	if err == nil {
		png, err = chromedp.Run(ctx, chromedp.CaptureScreenshot())
	}
	if err != nil {
		a.log.Warn("could not capture diagnostics", "err", err)
		return
	}
	html = rePasswordValue.ReplaceAllString(html, "$1")
	if err := os.WriteFile(base+".html", []byte(html), 0o600); err != nil {
		a.log.Warn("could not write the diagnostics HTML", "err", err)
	}
	if err := os.WriteFile(base+".png", png, 0o600); err != nil {
		a.log.Warn("could not write the diagnostics screenshot", "err", err)
	}
	a.log.Warn("wrote login diagnostics", "html", base+".html", "png", base+".png")
}
