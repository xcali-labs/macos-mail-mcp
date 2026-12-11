package health

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Two ways the Privatemode connection fails (seen on a real Mac):
//   A. stale attestation (2026-11-09/10): chat 500 "Connection error.", the
//      model list still answers. A proxy restart fixes it.
//   B. service outage (2026-11-14): chat 503 "backend temporarily
//      unavailable", or attestation fails at startup and the proxy app shows
//      "Verification failed". Nothing on the Mac fixes it: wait, say so, and
//      recover by itself when the service is back.

// liveProxy is a fake proxy that, like the real one, writes a request line to
// its log for every chat, stamped with the test clock.
type liveProxy struct {
	srv          *httptest.Server
	chatStatus   atomic.Int32
	modelsStatus atomic.Int32
	chats        atomic.Int32
	log          string
	clock        *clock
}

func newLiveProxy(t *testing.T, chat int, log string, c *clock) *liveProxy {
	p := &liveProxy{log: log, clock: c}
	p.chatStatus.Store(int32(chat))
	p.modelsStatus.Store(200)
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			w.WriteHeader(int(p.modelsStatus.Load()))
			w.Write([]byte(`{"data":[]}`))
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			p.chats.Add(1)
			s := int(p.chatStatus.Load())
			appendLine(t, p.log, `{"ts":"`+p.clock.t.Format(time.RFC3339Nano)+`","kind":"request","msg":"POST /v1/chat/completions","fields":{"path":"/v1/chat/completions","status":`+itoa(s)+`}}`)
			w.WriteHeader(s)
			if s == 503 {
				w.Write([]byte(`{"error":{"message":"backend temporarily unavailable","type":""}}`))
			} else {
				w.Write([]byte(`{"error":{"message":"Connection error."}}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func appendLine(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteString(line + "\n")
}

// logStartup writes the proxy's startup lines: ok=false is the attestation
// failure of 2026-11-14 (the attest endpoint timed out).
func logStartup(t *testing.T, path string, at time.Time, ok bool) {
	t.Helper()
	ts := func(d time.Duration) string { return at.Add(d).Format(time.RFC3339Nano) }
	appendLine(t, path, `{"ts":"`+ts(0)+`","kind":"server","level":"info","msg":"Starting proxy","fields":{"mode":"embedded"}}`)
	appendLine(t, path, `{"ts":"`+ts(time.Millisecond)+`","kind":"attestation","level":"info","msg":"Verifying Privatemode backend","fields":{}}`)
	if ok {
		appendLine(t, path, `{"ts":"`+ts(2*time.Second)+`","kind":"attestation","level":"info","msg":"Attestation successful","fields":{"manifestSha256":"00"}}`)
		appendLine(t, path, `{"ts":"`+ts(2*time.Second+time.Millisecond)+`","kind":"server","level":"info","msg":"Proxy ready","fields":{"endpoint":"http://localhost:1/v1"}}`)
		return
	}
	appendLine(t, path, `{"ts":"`+ts(30*time.Second)+`","kind":"attestation","level":"error","msg":"initializing client: offering credential to secret manager: setting secrets: All attempts fail:\n#1: updating mesh CA: doing attest request: doing request: Post \"https://api.privatemode.ai/privatemode/v1/attest\": context deadline exceeded","fields":{"errorKind":"attestation-failed"}}`)
}

func liveSetup(t *testing.T, chat int) (*Checker, *clock, *liveProxy, *fakeMac) {
	t.Helper()
	mac := &fakeMac{}
	k, c, logPath := setup(t, newFakeProxy(t, 200), mac)
	p := newLiveProxy(t, chat, logPath, c)
	k.Config.BaseURL = p.srv.URL + "/v1"
	k.Config.OutageProbeEvery = "5m"
	return k, c, p, mac
}

func TestStaleAttestationIsRestartedAndFixed(t *testing.T) { // mode A
	k, _, p, mac := liveSetup(t, 500)
	mac.onRestart = func() { p.chatStatus.Store(200) }
	var st State
	r := k.Heal(context.Background(), &st, Options{Notify: true})
	if !r.OK || !r.Fixed || mac.restarts != 1 {
		t.Fatalf("ok=%v fixed=%v restarts=%d cause=%s", r.OK, r.Fixed, mac.restarts, r.Cause)
	}
}

func TestOutage503IsNotRestarted(t *testing.T) { // mode B, chat 503
	k, _, _, mac := liveSetup(t, 503)
	var st State
	r := k.Heal(context.Background(), &st, Options{Notify: true})
	if r.Cause != CauseOutage || mac.restarts != 0 {
		t.Fatalf("cause=%s restarts=%d detail=%s", r.Cause, mac.restarts, r.Detail)
	}
	if len(mac.notes) != 1 || !strings.Contains(mac.notes[0], "not your Mac") {
		t.Fatalf("notes=%v", mac.notes)
	}
}

func TestAttestationFailureAtStartupIsAnOutage(t *testing.T) { // mode B, "Verification failed"
	k, c, p, mac := liveSetup(t, 200)
	p.modelsStatus.Store(500) // the proxy is up but has no verified backend
	logStartup(t, p.log, c.t.Add(-time.Minute), false)
	mac.onRestart = func() { logStartup(t, p.log, c.t, false) } // the service is still down
	var st State
	r := k.Heal(context.Background(), &st, Options{Notify: true})
	if r.Cause != CauseOutage {
		t.Fatalf("cause=%s detail=%s", r.Cause, r.Detail)
	}
	if !strings.Contains(r.Detail, "attestation") {
		t.Fatalf("detail does not name the attestation: %s", r.Detail)
	}
	if mac.restarts != 1 {
		t.Fatalf("a stuck proxy needs one restart to retry verification, got %d", mac.restarts)
	}
	if len(mac.notes) != 1 || !strings.Contains(mac.notes[0], "not your Mac") {
		t.Fatalf("notes=%v", mac.notes)
	}
	// Within the restart window: no second restart, however often it is woken.
	c.t = c.t.Add(5 * time.Minute)
	k.Heal(context.Background(), &st, Options{Notify: true, Force: true})
	if mac.restarts != 1 {
		t.Fatalf("restarted again inside the window: %d", mac.restarts)
	}
}

func TestAttestationFailureWithPortClosedIsAnOutage(t *testing.T) {
	k, c, p, _ := liveSetup(t, 200)
	logStartup(t, p.log, c.t.Add(-time.Minute), false)
	p.srv.Close() // nothing listens: the proxy never got to "ready"
	r := k.Check(context.Background())
	if r.Cause != CauseOutage {
		t.Fatalf("cause=%s detail=%s", r.Cause, r.Detail)
	}
}

func TestProxyDownWithoutAttestationFailureIsStillProxyDown(t *testing.T) {
	k, c, p, _ := liveSetup(t, 200)
	logStartup(t, p.log, c.t.Add(-time.Hour), true) // last start was fine
	p.srv.Close()
	if r := k.Check(context.Background()); r.Cause != CauseProxyDown {
		t.Fatalf("cause=%s detail=%s", r.Cause, r.Detail)
	}
}

func TestRecoveryAfterOutageIsFoundQuicklyAndTold(t *testing.T) {
	k, c, p, mac := liveSetup(t, 503)
	var st State
	k.Heal(context.Background(), &st, Options{Notify: true})
	if st.Last.Cause != CauseOutage || len(mac.notes) != 1 {
		t.Fatalf("cause=%s notes=%v", st.Last.Cause, mac.notes)
	}
	// During an outage the check runs every OutageProbeEvery, not ProbeEvery.
	c.t = c.t.Add(4 * time.Minute)
	before := p.chats.Load()
	k.Heal(context.Background(), &st, Options{Notify: true})
	if p.chats.Load() != before {
		t.Fatal("probed before the outage interval")
	}
	p.chatStatus.Store(200) // the service is back
	c.t = c.t.Add(time.Minute)
	r := k.Heal(context.Background(), &st, Options{Notify: true})
	if !r.OK || mac.restarts != 0 {
		t.Fatalf("ok=%v restarts=%d cause=%s", r.OK, mac.restarts, r.Cause)
	}
	if len(mac.notes) != 2 || !strings.Contains(mac.notes[1], "connected again") {
		t.Fatalf("recovery not told: %v", mac.notes)
	}
}

func TestRecoveryFromStuckVerificationAfterOutage(t *testing.T) {
	k, c, p, mac := liveSetup(t, 200)
	p.modelsStatus.Store(500)
	logStartup(t, p.log, c.t.Add(-time.Minute), false)
	mac.onRestart = func() { logStartup(t, p.log, c.t, false) }
	var st State
	k.Heal(context.Background(), &st, Options{Notify: true})
	// The service comes back while the proxy is still stuck: the next restart,
	// once the window allows it, verifies and the assistant works again.
	mac.onRestart = func() { logStartup(t, p.log, c.t, true); p.modelsStatus.Store(200) }
	c.t = c.t.Add(11 * time.Minute)
	r := k.Heal(context.Background(), &st, Options{Notify: true})
	if !r.OK || mac.restarts != 2 {
		t.Fatalf("ok=%v restarts=%d cause=%s detail=%s", r.OK, mac.restarts, r.Cause, r.Detail)
	}
	if len(mac.notes) != 2 || !strings.Contains(mac.notes[1], "connected again") {
		t.Fatalf("notes=%v", mac.notes)
	}
}

// The probe's own failed chat is written to the proxy log, which wakes the
// background job (WatchPaths). It must never count as a new failure, or the
// job probes every few seconds for as long as the service is down.
func TestOwnProbeLineNeverTriggersAnotherProbe(t *testing.T) {
	k, c, p, _ := liveSetup(t, 503)
	var st State
	k.Heal(context.Background(), &st, Options{Notify: true})
	n := p.chats.Load()
	for i := 0; i < 5; i++ { // woken by the log write, seconds apart
		c.t = c.t.Add(10 * time.Second)
		k.Heal(context.Background(), &st, Options{Notify: true})
	}
	if p.chats.Load() != n {
		t.Fatalf("own log line re-triggered the probe: %d chats after %d", p.chats.Load(), n)
	}
	// A real chat that fails later still wakes it.
	c.t = c.t.Add(time.Minute)
	appendLine(t, p.log, `{"ts":"`+c.t.Format(time.RFC3339Nano)+`","kind":"request","fields":{"path":"/v1/chat/completions","status":503}}`)
	k.Heal(context.Background(), &st, Options{Notify: true})
	if p.chats.Load() != n+1 {
		t.Fatalf("a new failed chat did not trigger a probe")
	}
}

// supportSink is an HTTPS receiver reached as https://example.com (a name
// on the test certificate); the client's dialer maps only that name to it.
type supportSink struct {
	srv      *httptest.Server
	mu       sync.Mutex
	events   []map[string]any
	raw      [][]byte
	posts    atomic.Int32
	status   atomic.Int32 // 0 = 204
	redirect atomic.Value // string: answer 307 to this URL
}

const testInstall = "3f2b6c1e-8a4d-4c2b-9e7f-1a2b3c4d5e6f"

func newSupportSink(t *testing.T) *supportSink {
	s := &supportSink{}
	s.redirect.Store("")
	s.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.posts.Add(1)
		if to := s.redirect.Load().(string); to != "" {
			http.Redirect(w, r, to, http.StatusTemporaryRedirect)
			return
		}
		if c := s.status.Load(); c != 0 {
			w.WriteHeader(int(c))
			return
		}
		body, _ := io.ReadAll(r.Body)
		var e map[string]any
		if json.Unmarshal(body, &e) != nil {
			w.WriteHeader(400)
			return
		}
		s.mu.Lock()
		s.events = append(s.events, e)
		s.raw = append(s.raw, body)
		s.mu.Unlock()
		w.WriteHeader(204)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// attach points the checker at the sink through the real support client
// (same redirect, proxy and TLS rules), with only the dialer replaced.
func (s *supportSink) attach(k *Checker) {
	pool := x509.NewCertPool()
	pool.AddCert(s.srv.Certificate())
	addr := s.srv.Listener.Addr().String()
	var d net.Dialer
	k.SupportHTTP = newSupportClient(pool, func(ctx context.Context, network, a string) (net.Conn, error) {
		if a == "example.com:443" {
			a = addr
		}
		return d.DialContext(ctx, network, a)
	})
	k.Config.SupportURL, k.Config.InstallID, k.Config.SupportAfter = "https://example.com/events", testInstall, "30m"
}

func (s *supportSink) kinds() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, e := range s.events {
		out = append(out, e["event"].(string))
	}
	return out
}

// mirrorEvent is the exact wire shape; decoding with DisallowUnknownFields
// fails on any extra key, nested ones included.
type mirrorEvent struct {
	Install  string `json:"install"`
	Event    string `json:"event"`
	Cause    string `json:"cause"`
	Since    string `json:"since,omitempty"`
	At       string `json:"at"`
	Versions struct {
		ProxyApp string `json:"proxy_app,omitempty"`
		Jan      string `json:"jan,omitempty"`
	} `json:"versions"`
}

func (s *supportSink) strict(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.raw {
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.DisallowUnknownFields()
		var m mirrorEvent
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("event carries more than the status fields: %v: %s", err, b)
		}
	}
}

func TestSupportIsAlertedOnALastingOutageAndItsEnd(t *testing.T) {
	k, c, p, _ := liveSetup(t, 503)
	sink := newSupportSink(t)
	sink.attach(k)
	var st State
	k.Heal(context.Background(), &st, Options{Notify: true})
	if len(sink.kinds()) != 0 {
		t.Fatalf("alerted before the outage lasted: %v", sink.kinds())
	}
	for i := 0; i < 7; i++ { // 35 minutes of outage, probed every 5
		c.t = c.t.Add(5 * time.Minute)
		k.Heal(context.Background(), &st, Options{Notify: true})
	}
	if got := sink.kinds(); len(got) != 1 || got[0] != "down" {
		t.Fatalf("want one down alert, got %v", got)
	}
	if e := sink.events[0]; e["install"] != testInstall || e["cause"] != string(CauseOutage) {
		t.Fatalf("payload %v", e)
	}
	p.chatStatus.Store(200)
	c.t = c.t.Add(5 * time.Minute)
	k.Heal(context.Background(), &st, Options{Notify: true})
	if got := sink.kinds(); len(got) != 2 || got[1] != "recovered" {
		t.Fatalf("want down then recovered, got %v", got)
	}
	sink.strict(t)
}

func TestSupportHearsOfARepair(t *testing.T) {
	k, _, p, mac := liveSetup(t, 500)
	mac.onRestart = func() { p.chatStatus.Store(200) }
	sink := newSupportSink(t)
	sink.attach(k)
	var st State
	k.Heal(context.Background(), &st, Options{Notify: true})
	if got := sink.kinds(); len(got) != 1 || got[0] != "repaired" {
		t.Fatalf("want one repaired event, got %v", got)
	}
	sink.strict(t)
}

// H-1: a redirect is a failed delivery and is never followed, whatever it
// points at (here a plain-HTTP server on this Mac).
func TestSupportNeverFollowsARedirect(t *testing.T) {
	var hit atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit.Add(1) }))
	t.Cleanup(local.Close)
	k, _, p, mac := liveSetup(t, 500)
	mac.onRestart = func() { p.chatStatus.Store(200) }
	sink := newSupportSink(t)
	sink.attach(k)
	sink.redirect.Store(local.URL + "/steal")
	var st State
	k.Heal(context.Background(), &st, Options{Notify: true})
	if hit.Load() != 0 {
		t.Fatalf("the redirect was followed: %d requests reached %s", hit.Load(), local.URL)
	}
	if sink.posts.Load() != 1 || len(st.SupportPending) != 1 || st.SupportTries != 1 {
		t.Fatalf("posts=%d pending=%d tries=%d", sink.posts.Load(), len(st.SupportPending), st.SupportTries)
	}
}

// H-4: retries back off, run only on scheduled probes (never on a wake from
// a chat), and give up after a day.
func TestSupportRetriesBackOffAndIgnoreChats(t *testing.T) {
	k, c, p, mac := liveSetup(t, 500)
	mac.onRestart = func() { p.chatStatus.Store(200) }
	sink := newSupportSink(t)
	sink.attach(k)
	sink.status.Store(500)
	var st State
	k.Heal(context.Background(), &st, Options{Notify: true})
	if sink.posts.Load() != 1 || len(st.SupportPending) != 1 {
		t.Fatalf("posts=%d pending=%d", sink.posts.Load(), len(st.SupportPending))
	}
	// Thirty failed chats in ten minutes wake the job thirty times.
	for i := 0; i < 30; i++ {
		c.t = c.t.Add(20 * time.Second)
		appendLine(t, p.log, `{"ts":"`+c.t.Format(time.RFC3339Nano)+`","kind":"request","fields":{"path":"/v1/chat/completions","status":500}}`)
		k.Heal(context.Background(), &st, Options{Notify: true})
	}
	if n := sink.posts.Load(); n != 1 {
		t.Fatalf("retried on chat wakes: %d posts", n)
	}
	// Scheduled probes retry, spaced out: 5, 10, 20, 40 ... minutes.
	sched := func(runs int) {
		for i := 0; i < runs; i++ {
			c.t = c.t.Add(15 * time.Minute)
			st.LastProbe = time.Time{} // make every run a scheduled one
			k.Heal(context.Background(), &st, Options{Notify: true})
		}
	}
	sched(12) // three hours: without backoff that is 12 more posts
	if n := sink.posts.Load(); n > 6 {
		t.Fatalf("no backoff: %d posts in three hours", n)
	}
	sched(24*4 - 12) // the rest of the day
	if n := sink.posts.Load(); n > 12 {
		t.Fatalf("no backoff: %d posts in a day", n)
	}
	if len(st.SupportPending) != 0 {
		t.Fatalf("a day-old event was kept: %d pending", len(st.SupportPending))
	}
}

func TestSupportAlertIsRetriedWhenUndelivered(t *testing.T) {
	k, c, p, mac := liveSetup(t, 500)
	mac.onRestart = func() { p.chatStatus.Store(200) }
	sink := newSupportSink(t)
	sink.attach(k)
	sink.status.Store(502)
	var st State
	k.Heal(context.Background(), &st, Options{Notify: true})
	if len(sink.kinds()) != 0 || len(st.SupportPending) != 1 {
		t.Fatalf("events=%v pending=%d", sink.kinds(), len(st.SupportPending))
	}
	sink.status.Store(0)
	c.t = c.t.Add(30 * time.Minute)
	k.Heal(context.Background(), &st, Options{Notify: true})
	if got := sink.kinds(); len(got) != 1 || got[0] != "repaired" || len(st.SupportPending) != 0 || st.SupportTries != 0 {
		t.Fatalf("events=%v pending=%d tries=%d", got, len(st.SupportPending), st.SupportTries)
	}
}

// H-3: a typed name as install id never leaves the Mac.
func TestSupportNeedsARandomInstallID(t *testing.T) {
	for _, id := range []string{"", "alice", "install-1", testInstall + "x", "3F2B6C1E-8A4D-4C2B-9E7F-1A2B3C4D5E6"} {
		k, _, p, mac := liveSetup(t, 500)
		mac.onRestart = func() { p.chatStatus.Store(200) }
		sink := newSupportSink(t)
		sink.attach(k)
		k.Config.InstallID = id
		var st State
		k.Heal(context.Background(), &st, Options{Notify: true})
		if sink.posts.Load() != 0 || len(st.SupportPending) != 0 {
			t.Fatalf("install id %q: posts=%d pending=%d", id, sink.posts.Load(), len(st.SupportPending))
		}
	}
}

// H-3: a crafted health.json cannot make the job send what it would never
// queue, or more than the cap.
func TestLoadStateCapsAndChecksPendingEvents(t *testing.T) {
	path := t.TempDir() + "/health.json"
	good := SupportEvent{Install: testInstall, Event: "down", Cause: CauseOutage, At: "2026-11-15T10:00:00Z"}
	var st State
	for i := 0; i < 100; i++ {
		st.SupportPending = append(st.SupportPending, good)
	}
	bad := good
	bad.Install = "Alice"
	st.SupportPending = append(st.SupportPending, bad)
	bad = good
	bad.Versions.ProxyApp = "../../etc"
	st.SupportPending = append(st.SupportPending, bad)
	bad = good
	bad.Cause = "made_up"
	st.SupportPending = append(st.SupportPending, bad)
	if err := SaveState(path, st); err != nil {
		t.Fatal(err)
	}
	got := LoadState(path)
	if len(got.SupportPending) != maxSupportPending {
		t.Fatalf("pending=%d", len(got.SupportPending))
	}
	for _, e := range got.SupportPending {
		if e != good {
			t.Fatalf("kept an invalid event: %+v", e)
		}
	}
	// An oversized file is a fresh state, not a 500 MiB read.
	big := make([]byte, maxStateSize+1)
	os.WriteFile(path, big, 0o600)
	if s := LoadState(path); len(s.SupportPending) != 0 {
		t.Fatal("read an oversized state file")
	}
}

func TestNoSupportURLSendsNothing(t *testing.T) {
	k, c, _, _ := liveSetup(t, 503)
	var st State
	for i := 0; i < 10; i++ {
		k.Heal(context.Background(), &st, Options{Notify: true})
		c.t = c.t.Add(5 * time.Minute)
	}
	if len(st.SupportPending) != 0 {
		t.Fatalf("queued %d alerts with no support URL", len(st.SupportPending))
	}
}

func TestAgentWakesOftenEnoughForTheOutageInterval(t *testing.T) {
	cfg := Config{ProxyLog: "/x/app.jsonl"}
	if pl := AgentPlist("/bin/true", cfg, "/h"); !strings.Contains(pl, "<key>StartInterval</key><integer>300</integer>") {
		t.Fatalf("plist:\n%s", pl)
	}
}

func TestStateLeavesOutAnEmptyDownSince(t *testing.T) {
	data, _ := json.Marshal(State{})
	if strings.Contains(string(data), "down_since") {
		t.Fatalf("zero down_since written: %s", data)
	}
}
