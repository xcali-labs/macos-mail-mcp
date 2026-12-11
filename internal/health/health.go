// Package health checks that the assistant's model connection works, repairs
// what it can (a stale local proxy), and tells the user in plain words why the
// assistant is not answering when it cannot repair it.
//
// It exists because a chat app shows only "Connection error." when the model
// is unreachable, and the assistant itself cannot speak then: the message has
// to come from outside the chat.
package health

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Cause names why the assistant does not answer. The values are stable: the
// in-chat status tool and the state file carry them.
type Cause string

const (
	CauseOK           Cause = "ok"
	CauseNoInternet   Cause = "no_internet"
	CauseProxyDown    Cause = "proxy_not_running"
	CauseBackend      Cause = "backend_unreachable"
	CauseKeyRejected  Cause = "key_rejected"
	CauseNoCredit     Cause = "no_credit"
	CauseRateLimited  Cause = "rate_limited"
	CauseModelMissing Cause = "model_missing"
	CauseOutage       Cause = "service_outage"
	// CauseTLS: the proxy's secure check of the service failed on TLS, which
	// is this network (a captive page, a filtering proxy) or a wrong clock.
	CauseTLS Cause = "secure_connection_blocked"
)

// attestMaxAge: an attestation failure older than this says nothing about now.
const attestMaxAge = time.Hour

// healable causes are the ones a restart of the local proxy can fix.
func (c Cause) healable() bool { return c == CauseProxyDown || c == CauseBackend }

// Config says what to check. Every field has a default, so an install needs no
// file; assistant.json overrides per Mac.
type Config struct {
	BaseURL      string `json:"base_url"`      // the proxy's OpenAI-compatible URL, e.g. http://localhost:8097/v1
	Model        string `json:"model"`         // the model the probe asks; the user's own model is best
	ProxyApp     string `json:"proxy_app"`     // the macOS app that runs the proxy
	ProxyLog     string `json:"proxy_log"`     // the proxy's request log (JSON lines)
	Language     string `json:"language"`      // notification language: en, sk, de
	Support      string `json:"support"`       // who the user calls, e.g. a first name
	InternetURL  string `json:"internet_url"`  // a page that answers when the internet works
	ProbeEvery   string `json:"probe_every"`   // how often a real 1-token chat is sent, e.g. 25m
	RestartEvery string `json:"restart_every"` // the least time between two restarts, e.g. 10m
	RemindEvery  string `json:"remind_every"`  // how soon the same failure is told again, e.g. 6h
	// OutageProbeEvery is how often the probe runs while the service is down,
	// so the user hears it works again soon after it does, e.g. 5m.
	OutageProbeEvery string `json:"outage_probe_every"`
	// SupportURL receives a short status event (never mail, never the
	// technical detail) when the assistant has been down for SupportAfter,
	// when it recovers, and when a restart repaired it. Empty: nothing leaves
	// the Mac. HTTPS to a public DNS name only: no plain HTTP, no IP
	// literal, and the address it resolves to is checked again when dialing.
	SupportURL   string `json:"support_url"`
	InstallID    string `json:"install_id"`    // a neutral id for this install, never a name
	SupportAfter string `json:"support_after"` // how long a failure lasts before support hears, e.g. 30m
}

// Paths are the files health reads and writes in the user's Library.
type Paths struct {
	Config string // assistant.json
	State  string // health.json
}

// DefaultPaths returns the standard locations under home.
func DefaultPaths(home string) Paths {
	dir := filepath.Join(home, "Library", "Application Support", "apple-mail-mcp")
	return Paths{Config: filepath.Join(dir, "assistant.json"), State: filepath.Join(dir, "health.json")}
}

// LoadConfig reads assistant.json if present and fills the defaults. The
// proxy port comes from the Privatemode app's own settings when the file does
// not name a URL, so a changed port never breaks the check.
func LoadConfig(home, path string) (Config, error) {
	var c Config
	if data, err := readSmall(path, 64<<10); err == nil {
		if err := json.Unmarshal(data, &c); err != nil {
			return c, fmt.Errorf("%s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return c, err
	}
	if c.ProxyApp != "" && !validAppName(c.ProxyApp) {
		return c, fmt.Errorf("%s: proxy_app %q is not a plain app name", path, c.ProxyApp)
	}
	pmDir := filepath.Join(home, "Library", "Application Support", "privatemode-proxy-app")
	if c.BaseURL == "" {
		port := 8080
		var pm struct {
			Port int `json:"port"`
		}
		if data, err := readSmall(filepath.Join(pmDir, "config.json"), 64<<10); err == nil && json.Unmarshal(data, &pm) == nil && pm.Port > 0 && pm.Port < 65536 {
			port = pm.Port
		}
		c.BaseURL = fmt.Sprintf("http://localhost:%d/v1", port)
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.Model == "" {
		c.Model = "glm-latest"
	}
	if c.ProxyApp == "" {
		c.ProxyApp = "Privatemode Proxy"
	}
	if c.ProxyLog == "" {
		c.ProxyLog = filepath.Join(pmDir, "logs", "app.jsonl")
	}
	if c.Language == "" {
		c.Language = "en"
	}
	if c.InternetURL == "" {
		c.InternetURL = "http://captive.apple.com/hotspot-detect.html"
	}
	if c.ProbeEvery == "" {
		c.ProbeEvery = "25m"
	}
	if c.RestartEvery == "" {
		c.RestartEvery = "10m"
	}
	if c.RemindEvery == "" {
		c.RemindEvery = "6h"
	}
	if c.OutageProbeEvery == "" {
		c.OutageProbeEvery = "5m"
	}
	if c.SupportAfter == "" {
		c.SupportAfter = "30m"
	}
	return c, nil
}

func dur(s string, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return fallback
}

// Result is one check. It holds settings and status codes only, never mail.
type Result struct {
	Cause     Cause     `json:"cause"`
	OK        bool      `json:"ok"`
	Message   string    `json:"message"`          // what the user is told, in their language
	Detail    string    `json:"detail,omitempty"` // the technical reason, for support
	Restarted bool      `json:"restarted,omitempty"`
	Fixed     bool      `json:"fixed,omitempty"` // broken, then repaired by a restart
	CheckedAt time.Time `json:"checked_at"`
	// stuck: the proxy failed to verify the service at startup and will not
	// retry by itself, so only a restart (within the restart limit) gets it
	// out once the service is back.
	stuck bool
}

// ForModel is the result as the chat model may see it: a known cause and
// the fixed message for it in the user's language, rebuilt here, never text
// taken from health.json or the proxy log.
func (r Result) ForModel(language, support string) Result {
	if !knownCause(r.Cause) {
		r.Cause = CauseBackend
	}
	r.OK = r.Cause == CauseOK
	r.Message = Message(language, r.Cause, r.Fixed, support)
	r.Detail = ""
	return r
}

// State is health.json: the last result plus what was already done about it.
type State struct {
	Last          Result    `json:"last"`
	LastProbe     time.Time `json:"last_probe"`
	LastRestart   time.Time `json:"last_restart"`
	LastNotified  time.Time `json:"last_notified"`
	NotifiedCause Cause     `json:"notified_cause"`
	LogHandled    string    `json:"log_handled"` // timestamp of the last failed chat already acted on
	Versions      Versions  `json:"versions,omitempty"`
	// DownSince is when the current failure began (zero while it works).
	DownSince time.Time `json:"down_since,omitzero"`
	// SupportAlerted: support was told about the current failure.
	SupportAlerted bool `json:"support_alerted,omitempty"`
	// SupportPending holds events not yet delivered to SupportURL.
	SupportPending []SupportEvent `json:"support_pending,omitempty"`
	// SupportTries and SupportNextTry back off failed deliveries.
	SupportTries   int       `json:"support_tries,omitempty"`
	SupportNextTry time.Time `json:"support_next_try,omitzero"`
}

// SupportEvent is all that reaches support about this Mac: which install,
// what happened, why, and when. No mail, no detail text, no names.
type SupportEvent struct {
	Install  string   `json:"install"`
	Event    string   `json:"event"` // down, recovered, repaired
	Cause    Cause    `json:"cause"`
	Since    string   `json:"since,omitempty"`
	At       string   `json:"at"`
	Versions Versions `json:"versions"`
}

// Versions are the installed versions of the apps the assistant depends on.
type Versions struct {
	ProxyApp string `json:"proxy_app,omitempty"`
	Jan      string `json:"jan,omitempty"`
}

// maxStateSize bounds health.json; a larger file is treated as broken.
const maxStateSize = 256 << 10

// LoadState reads health.json; a missing, oversized or broken file is a fresh
// state. Pending support events are checked again and capped, so a crafted
// file cannot make the job send what it would never queue.
func LoadState(path string) State {
	var s State
	if data, err := readSmall(path, maxStateSize); err == nil {
		_ = json.Unmarshal(data, &s)
	}
	kept := s.SupportPending[:0]
	for _, e := range s.SupportPending {
		if validEvent(e) {
			kept = append(kept, e)
		}
	}
	if n := len(kept); n > maxSupportPending {
		kept = kept[n-maxSupportPending:]
	}
	s.SupportPending = kept
	if len(s.SupportPending) == 0 {
		s.SupportPending = nil
	}
	// A hand-edited or broken file must not stop the job: keep the retry
	// counter in range (the next-try time is capped in flushSupport, which
	// knows the time).
	if s.SupportTries < 0 {
		s.SupportTries = 0
	}
	if s.SupportTries > maxSupportTries {
		s.SupportTries = maxSupportTries
	}
	return s
}

// SaveState writes health.json atomically, readable only by its owner.
func SaveState(path string, s State) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, data)
}

// Mac is what health needs from the machine; tests replace it.
type Mac interface {
	RestartApp(ctx context.Context, app string) error
	Notify(title, message string) error
	AppVersion(app string) string
}

// Checker runs the checks.
type Checker struct {
	Config Config
	HTTP   *http.Client
	Mac    Mac
	Now    func() time.Time
	Sleep  func(time.Duration)
	// ReadyWait is how long to wait for the proxy after a restart.
	ReadyWait time.Duration
	// SupportHTTP sends support events; nil means newSupportClient's default.
	SupportHTTP *http.Client
}

// NewChecker returns a checker with real network timeouts. Its client
// ignores proxy settings from the environment and never follows redirects.
func NewChecker(cfg Config, mac Mac) *Checker {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &Checker{
		Config:    cfg,
		HTTP:      noRedirect(&http.Client{Timeout: 60 * time.Second, Transport: tr}),
		Mac:       mac,
		Now:       time.Now,
		Sleep:     time.Sleep,
		ReadyWait: 90 * time.Second,
	}
}

// Check runs the probe once and says what is wrong, without repairing.
func (k *Checker) Check(ctx context.Context) Result {
	r := k.check(ctx)
	r.CheckedAt = k.Now()
	r.OK = r.Cause == CauseOK
	r.Message = Message(k.Config.Language, r.Cause, false, k.Config.Support)
	return r
}

func (k *Checker) check(ctx context.Context) Result {
	// The proxy first: a refused port needs no internet test.
	models, err := k.get(ctx, k.Config.BaseURL+"/models", 10*time.Second)
	if err != nil {
		// A proxy that failed to verify the service at startup shows
		// "Verification failed" and stays that way, whether or not its port
		// is open. Only a recent start counts: an old line in the log says
		// nothing about now. A timeout or 5xx on the verify request is the
		// service; a TLS failure is this network or the clock.
		if s := LastStartup(k.Config.ProxyLog); s.AttestFailed && k.currentStartup(s) {
			detail := "attestation failed at startup: " + s.Error
			switch {
			case !k.online(ctx):
				return Result{Cause: CauseNoInternet, Detail: detail}
			case s.TLS:
				return Result{Cause: CauseTLS, Detail: detail, stuck: true}
			case s.ServiceSide:
				return Result{Cause: CauseOutage, Detail: detail, stuck: true}
			default:
				return Result{Cause: CauseBackend, Detail: detail}
			}
		}
		if refused(err) {
			return Result{Cause: CauseProxyDown, Detail: err.Error()}
		}
		return Result{Cause: CauseBackend, Detail: "models: " + err.Error()}
	}
	models.Body.Close()

	status, body, err := k.chat(ctx)
	switch {
	case err != nil && refused(err):
		return Result{Cause: CauseProxyDown, Detail: err.Error()}
	case err != nil:
		if !k.online(ctx) {
			return Result{Cause: CauseNoInternet, Detail: err.Error()}
		}
		return Result{Cause: CauseBackend, Detail: "chat: " + err.Error()}
	case status == http.StatusOK:
		return Result{Cause: CauseOK}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return Result{Cause: CauseKeyRejected, Detail: fmt.Sprintf("chat HTTP %d: %s", status, body)}
	case status == http.StatusPaymentRequired:
		return Result{Cause: CauseNoCredit, Detail: fmt.Sprintf("chat HTTP %d: %s", status, body)}
	case status == http.StatusTooManyRequests:
		if strings.Contains(strings.ToLower(body), "quota") || strings.Contains(strings.ToLower(body), "credit") {
			return Result{Cause: CauseNoCredit, Detail: fmt.Sprintf("chat HTTP %d: %s", status, body)}
		}
		return Result{Cause: CauseRateLimited, Detail: fmt.Sprintf("chat HTTP %d: %s", status, body)}
	case status == http.StatusNotFound || (status == http.StatusBadRequest && strings.Contains(strings.ToLower(body), "model")):
		return Result{Cause: CauseModelMissing, Detail: fmt.Sprintf("chat HTTP %d: %s", status, body)}
	case status == http.StatusServiceUnavailable:
		if !k.online(ctx) {
			return Result{Cause: CauseNoInternet, Detail: fmt.Sprintf("chat HTTP %d: %s", status, body)}
		}
		// The service says it is down ("backend temporarily unavailable",
		// seen 2026-11-14). A restart of this Mac's proxy cannot fix that.
		return Result{Cause: CauseOutage, Detail: fmt.Sprintf("chat HTTP %d: %s", status, body)}
	default:
		if !k.online(ctx) {
			return Result{Cause: CauseNoInternet, Detail: fmt.Sprintf("chat HTTP %d: %s", status, body)}
		}
		// A 5xx from the local proxy is what a stale backend session looks
		// like (seen 2026-11-09: HTTP 500 "Connection error." after ~4 s).
		return Result{Cause: CauseBackend, Detail: fmt.Sprintf("chat HTTP %d: %s", status, body)}
	}
}

func (k *Checker) get(ctx context.Context, url string, timeout time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	resp, err := noRedirect(k.HTTP).Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelBody{resp.Body, cancel}
	if resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error { err := b.ReadCloser.Close(); b.cancel(); return err }

// chat sends the smallest real request: one short message, a few tokens out.
func (k *Checker) chat(ctx context.Context) (int, string, error) {
	payload, _ := json.Marshal(map[string]any{
		"model":      k.Config.Model,
		"messages":   []map[string]string{{"role": "user", "content": "Reply with: ok"}},
		"max_tokens": 5,
	})
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, k.Config.BaseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := noRedirect(k.HTTP).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 600))
	return resp.StatusCode, strings.TrimSpace(string(body)), nil
}

// online says whether this Mac reaches the internet. Any answer below 500
// counts, a redirect included, and a redirect is never followed: a captive
// page or someone on the same Wi-Fi cannot steer the request anywhere.
func (k *Checker) online(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.Config.InternetURL, nil)
	if err != nil {
		return false
	}
	resp, err := noRedirect(k.HTTP).Do(req)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	return resp.StatusCode < 500
}

func refused(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// Options say how much Heal may do.
type Options struct {
	Notify bool // tell the user through a macOS notification
	Force  bool // probe now, even if the last probe is recent
}

// Heal is the background run: it reacts to a failed chat in the proxy log at
// once and otherwise probes on its own schedule. A stale proxy is restarted
// at most once per RestartEvery. The user hears only when something matters:
// a repair that worked, or a failure they need to act on.
func (k *Checker) Heal(ctx context.Context, st *State, opt Options) Result {
	now := k.Now()
	failedChat, failedAt := LastChatFailed(k.Config.ProxyLog)
	newFailure := failedChat && failedAt != "" && failedAt != st.LogHandled
	every := dur(k.Config.ProbeEvery, 25*time.Minute)
	if st.Last.Cause == CauseOutage || st.Last.Cause == CauseTLS {
		// Look again soon, so the user hears it works as soon as it does.
		every = dur(k.Config.OutageProbeEvery, 5*time.Minute)
	}
	due := now.Sub(st.LastProbe) >= every
	if !opt.Force && !newFailure && !due {
		return st.Last
	}
	if newFailure {
		st.LogHandled = failedAt
	}

	r := k.Check(ctx)
	st.LastProbe = now
	recentRestart := now.Sub(st.LastRestart) < dur(k.Config.RestartEvery, 10*time.Minute)
	if !r.OK && r.Cause == CauseBackend && recentRestart {
		// Restarted moments ago and still failing: the service, not this Mac.
		r.Cause = CauseOutage
		r.Message = Message(k.Config.Language, CauseOutage, false, k.Config.Support)
	}
	// A restart helps a stale or stopped proxy, and a proxy stuck after a
	// failed verification (it retries only when started again). It never
	// helps a service that answers "unavailable".
	if !r.OK && (r.Cause.healable() || r.stuck) && !recentRestart {
		st.LastRestart = now
		if err := k.Mac.RestartApp(ctx, k.Config.ProxyApp); err != nil {
			r.Detail += "; restart failed: " + err.Error()
		} else {
			k.waitReady(ctx, now)
			after := k.Check(ctx)
			after.Restarted = true
			after.Fixed = after.OK
			if !after.OK {
				// Still broken after a fresh start: the service, not this Mac.
				if after.Cause == CauseBackend {
					after.Cause = CauseOutage
					after.Message = Message(k.Config.Language, CauseOutage, false, k.Config.Support)
				}
				after.Detail = "after restart: " + after.Detail
			}
			r = after
		}
	}
	// The probe's own chat is in the proxy log too, and every log write wakes
	// the background job: mark it handled after every probe, restart or not,
	// or a lasting outage makes the job probe every few seconds.
	if _, at := LastChatFailed(k.Config.ProxyLog); at != "" {
		st.LogHandled = at
	}
	if r.OK && (r.Fixed || (!st.Last.OK && st.NotifiedCause != "" && st.NotifiedCause != CauseOK)) {
		r.Message = Message(k.Config.Language, CauseOK, true, k.Config.Support)
	}
	if opt.Notify {
		// A repair the user never ran into stays silent: only a failed chat
		// they saw, or a failure they were told about, earns a notification.
		k.tell(st, r, newFailure)
	}
	st.Versions = Versions{ProxyApp: cleanVersion(k.Mac.AppVersion(k.Config.ProxyApp)), Jan: cleanVersion(k.Mac.AppVersion("Jan"))}
	queued := k.trackSupport(st, r, now)
	// Deliver only on a scheduled probe or right after a new event, never on
	// a wake caused by a chat: retries must not tell a receiver when the
	// user is chatting.
	if due || opt.Force || queued {
		k.flushSupport(ctx, st, now)
	}
	st.Last = r
	return r
}

// trackSupport queues what support should hear: a failure that lasted
// SupportAfter (once per failure), its end, and a repair by restart. A Mac
// that is offline is the user's own Wi-Fi, and nothing could be sent anyway.
func (k *Checker) trackSupport(st *State, r Result, now time.Time) (queued bool) {
	since := ""
	if !st.DownSince.IsZero() {
		since = st.DownSince.UTC().Format(time.RFC3339)
	}
	switch {
	case r.OK:
		if st.SupportAlerted {
			queued = k.queueSupport(st, "recovered", r.Cause, since, now)
		} else if r.Fixed {
			queued = k.queueSupport(st, "repaired", CauseBackend, "", now)
		}
		st.DownSince, st.SupportAlerted = time.Time{}, false
	case r.Cause == CauseNoInternet:
	default:
		if st.DownSince.IsZero() {
			st.DownSince = now
		}
		if !st.SupportAlerted && now.Sub(st.DownSince) >= dur(k.Config.SupportAfter, 30*time.Minute) {
			queued = k.queueSupport(st, "down", r.Cause, st.DownSince.UTC().Format(time.RFC3339), now)
			st.SupportAlerted = true
		}
	}
	return queued
}

const (
	maxSupportPending = 20
	maxSupportAge     = 24 * time.Hour // an event older than this is dropped, sent or not
	maxSupportTries   = 12
	supportBackoff    = 5 * time.Minute // doubles per failed delivery, up to supportMaxWait
	supportMaxWait    = 6 * time.Hour
)

// supportWait is the pause after the n-th failed delivery: 5 m, 10 m, 20 m
// ... up to 6 h. It never shifts by a negative or oversized count.
func supportWait(tries int) time.Duration {
	wait := supportBackoff
	for i := 1; i < tries && wait < supportMaxWait; i++ {
		wait *= 2
	}
	if wait > supportMaxWait {
		wait = supportMaxWait
	}
	return wait
}

// queueSupport adds an event when support alerts are configured, the
// install id is a random id and every value is one this package knows.
func (k *Checker) queueSupport(st *State, event string, c Cause, since string, now time.Time) bool {
	if !supportURLAllowed(k.Config.SupportURL) {
		return false
	}
	e := SupportEvent{
		Install: strings.ToLower(k.Config.InstallID), Event: event, Cause: c, Since: since,
		At: now.UTC().Format(time.RFC3339), Versions: st.Versions,
	}
	if !validEvent(e) {
		return false
	}
	st.SupportPending = append(st.SupportPending, e)
	if n := len(st.SupportPending); n > maxSupportPending {
		st.SupportPending = st.SupportPending[n-maxSupportPending:]
	}
	return true
}

// flushSupport delivers pending events in order. A failed delivery backs
// off (5 m, 10 m, ... up to 6 h); events older than a day, or after 12
// failed tries, are dropped.
func (k *Checker) flushSupport(ctx context.Context, st *State, now time.Time) {
	kept := st.SupportPending[:0]
	for _, e := range st.SupportPending {
		at, err := time.Parse(time.RFC3339, e.At)
		if err == nil && now.Sub(at) <= maxSupportAge && validEvent(e) {
			kept = append(kept, e)
		}
	}
	st.SupportPending = kept
	if st.SupportTries < 0 {
		st.SupportTries = 0
	}
	if max := now.Add(supportMaxWait); st.SupportNextTry.After(max) {
		st.SupportNextTry = max
	}
	if len(st.SupportPending) == 0 || st.SupportTries >= maxSupportTries {
		st.SupportPending, st.SupportTries, st.SupportNextTry = nil, 0, time.Time{}
		return
	}
	if !supportURLAllowed(k.Config.SupportURL) || now.Before(st.SupportNextTry) {
		return
	}
	client := k.SupportHTTP
	if client == nil {
		client = newSupportClient(nil, nil)
	}
	for len(st.SupportPending) > 0 {
		body, _ := json.Marshal(st.SupportPending[0])
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		req, err := http.NewRequestWithContext(cctx, http.MethodPost, k.Config.SupportURL, bytes.NewReader(body))
		if err != nil {
			cancel()
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		ok := err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 // a redirect is a failure
		if err == nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
		}
		cancel()
		if !ok {
			st.SupportTries++
			st.SupportNextTry = now.Add(supportWait(st.SupportTries))
			return
		}
		st.SupportPending = st.SupportPending[1:]
	}
	st.SupportPending, st.SupportTries, st.SupportNextTry = nil, 0, time.Time{}
}

// tell sends a notification only when it matters: a repair, a recovery the
// user was told about, or a failure that is new or not told for RemindEvery.
func (k *Checker) tell(st *State, r Result, userSaw bool) {
	now := k.Now()
	title := Title(k.Config.Language)
	switch {
	case r.OK && ((r.Fixed && userSaw) || (st.NotifiedCause != "" && st.NotifiedCause != CauseOK)):
		if k.Mac.Notify(title, r.Message) == nil {
			st.NotifiedCause, st.LastNotified = CauseOK, now
		}
	case !r.OK && (r.Cause != st.NotifiedCause || now.Sub(st.LastNotified) >= dur(k.Config.RemindEvery, 6*time.Hour)):
		if k.Mac.Notify(title, r.Message) == nil {
			st.NotifiedCause, st.LastNotified = r.Cause, now
		}
	}
	if r.OK && st.NotifiedCause == CauseOK {
		st.NotifiedCause = ""
	}
}

// currentStartup says whether a logged start is the proxy that runs now:
// not from the future (a wrong clock or a crafted line), not older than an
// hour, and not older than the running process.
func (k *Checker) currentStartup(s Startup) bool {
	age := k.Now().Sub(s.StartedAt)
	if s.StartedAt.IsZero() || age < -2*time.Minute || age > attestMaxAge {
		return false
	}
	if p, ok := k.Mac.(interface {
		AppStartedAt(app string) (time.Time, bool)
	}); ok {
		if started, ok := p.AppStartedAt(k.Config.ProxyApp); ok && s.StartedAt.Before(started.Add(-time.Minute)) {
			return false // the log line belongs to an earlier process
		}
	}
	return true
}

// waitReady waits for the restarted proxy, and stops early when its fresh
// start has already failed to verify the service.
func (k *Checker) waitReady(ctx context.Context, restartedAt time.Time) {
	deadline := k.Now().Add(k.ReadyWait)
	for k.Now().Before(deadline) {
		k.Sleep(2 * time.Second)
		if resp, err := k.get(ctx, k.Config.BaseURL+"/models", 5*time.Second); err == nil {
			resp.Body.Close()
			k.Sleep(3 * time.Second) // the backend check finishes just after the port opens
			return
		}
		if s := LastStartup(k.Config.ProxyLog); s.AttestFailed && !s.StartedAt.Before(restartedAt.Add(-time.Second)) {
			return
		}
	}
}

// Startup is what the proxy's log says about its newest start.
type Startup struct {
	Seen         bool      // a start is in the log tail
	StartedAt    time.Time // when it started
	AttestFailed bool      // it could not verify the service and is not ready
	ServiceSide  bool      // the verify request timed out or got a 5xx: the service
	TLS          bool      // the verify request failed on TLS: this network or the clock
	Error        string    // the proxy's own error line, shortened (support only, never the model)
}

// logTail is how much of the proxy log is read: enough for the last few
// starts and chats, and never more, whatever the file is.
const logTail = 64 << 10

// LastStartup reads the tail of the proxy log for its newest "Starting proxy"
// and what followed it. Unknown formats, and anything that is not a regular
// file, read as "nothing seen".
func LastStartup(path string) Startup {
	var s Startup
	data, err := readTail(path, logTail)
	if err != nil {
		return s
	}
	var e struct {
		TS    string `json:"ts"`
		Kind  string `json:"kind"`
		Level string `json:"level"`
		Msg   string `json:"msg"`
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), logTail+1)
	for sc.Scan() {
		e.TS, e.Kind, e.Level, e.Msg = "", "", "", ""
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		switch {
		case e.Kind == "server" && e.Msg == "Starting proxy":
			s = Startup{Seen: true}
			s.StartedAt, _ = time.Parse(time.RFC3339Nano, e.TS)
		case !s.Seen:
		case e.Kind == "attestation" && e.Level == "error":
			s.AttestFailed = true
			s.TLS, s.ServiceSide = attestShape(e.Msg)
			s.Error = shorten(e.Msg, 200)
		case (e.Kind == "attestation" && e.Msg == "Attestation successful") || (e.Kind == "server" && e.Msg == "Proxy ready"):
			s.AttestFailed, s.ServiceSide, s.TLS, s.Error = false, false, false, ""
		}
	}
	return s
}

// attestShape sorts an attestation error: TLS (this network or the clock),
// or the service (the verify request timed out or the service answered 5xx).
// Anything else is neither, and stays a plain backend failure.
func attestShape(msg string) (tlsFailed, serviceSide bool) {
	m := strings.ToLower(msg)
	if !strings.Contains(m, "doing attest request") {
		return false, false
	}
	for _, t := range []string{"x509:", "tls:", "certificate"} {
		if strings.Contains(m, t) {
			return true, false
		}
	}
	for _, t := range []string{"context deadline exceeded", "timeout", "i/o timeout", "unexpected status code: 5"} {
		if strings.Contains(m, t) {
			return false, true
		}
	}
	return false, false
}

func shorten(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "..."
	}
	return s
}

// LastChatFailed reads the end of the proxy's JSON-lines log and reports
// whether the newest chat request failed with a server error, and its
// timestamp. Unknown log formats read as "no failure".
func LastChatFailed(path string) (bool, string) {
	data, err := readTail(path, logTail)
	if err != nil {
		return false, ""
	}
	type entry struct {
		TS     string `json:"ts"`
		Kind   string `json:"kind"`
		Fields struct {
			Path   string `json:"path"`
			Status int    `json:"status"`
		} `json:"fields"`
	}
	var last *entry
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), logTail+1)
	for sc.Scan() {
		var e entry
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Kind != "request" || !strings.HasSuffix(e.Fields.Path, "/chat/completions") {
			continue
		}
		last = &e
	}
	if last == nil {
		return false, ""
	}
	return last.Fields.Status >= 500, last.TS
}
