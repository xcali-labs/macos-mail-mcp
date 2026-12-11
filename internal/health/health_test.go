package health

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeProxy answers like the local proxy; chatStatus is what a chat returns.
type fakeProxy struct {
	srv        *httptest.Server
	chatStatus atomic.Int32
	chats      atomic.Int32
}

func newFakeProxy(t *testing.T, status int) *fakeProxy {
	p := &fakeProxy{}
	p.chatStatus.Store(int32(status))
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			w.Write([]byte(`{"data":[]}`))
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			p.chats.Add(1)
			w.WriteHeader(int(p.chatStatus.Load()))
			w.Write([]byte(`{"error":{"message":"Connection error."}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

type fakeMac struct {
	restarts  int
	notes     []string
	onRestart func()
}

func (m *fakeMac) RestartApp(context.Context, string) error {
	m.restarts++
	if m.onRestart != nil {
		m.onRestart()
	}
	return nil
}
func (m *fakeMac) Notify(_, msg string) error { m.notes = append(m.notes, msg); return nil }
func (m *fakeMac) AppVersion(string) string   { return "1.0" }

type clock struct{ t time.Time }

func (c *clock) now() time.Time        { return c.t }
func (c *clock) sleep(d time.Duration) { c.t = c.t.Add(d) }

func setup(t *testing.T, p *fakeProxy, mac *fakeMac) (*Checker, *clock, string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "app.jsonl")
	online := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("Success")) }))
	t.Cleanup(online.Close)
	cfg := Config{BaseURL: p.srv.URL + "/v1", Model: "m", ProxyApp: "Proxy", ProxyLog: logPath,
		Language: "en", Support: "Pat", InternetURL: online.URL,
		ProbeEvery: "25m", RestartEvery: "10m", RemindEvery: "6h"}
	c := &clock{t: time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)}
	k := &Checker{Config: cfg, HTTP: &http.Client{Timeout: 5 * time.Second}, Mac: mac, Now: c.now, Sleep: c.sleep, ReadyWait: 30 * time.Second}
	return k, c, logPath
}

func logChat(t *testing.T, path, ts string, status int) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteString(`{"ts":"` + ts + `","kind":"request","msg":"GET /","fields":{"path":"/","status":404}}` + "\n")
	f.WriteString(`{"ts":"` + ts + `","kind":"request","msg":"POST","fields":{"path":"/v1/chat/completions","status":` + itoa(status) + `}}` + "\n")
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestHealthyRunsQuietly(t *testing.T) {
	p := newFakeProxy(t, 200)
	mac := &fakeMac{}
	k, _, _ := setup(t, p, mac)
	var st State
	r := k.Heal(context.Background(), &st, Options{Notify: true})
	if !r.OK || mac.restarts != 0 || len(mac.notes) != 0 {
		t.Fatalf("ok=%v restarts=%d notes=%v", r.OK, mac.restarts, mac.notes)
	}
}

func TestFailedChatIsRepairedAndTold(t *testing.T) {
	p := newFakeProxy(t, 500)
	mac := &fakeMac{}
	mac.onRestart = func() { p.chatStatus.Store(200) }
	k, c, logPath := setup(t, p, mac)
	st := State{LastProbe: c.t} // a probe just ran: only the log can trigger
	logChat(t, logPath, "2026-11-10T09:00:00Z", 500)
	r := k.Heal(context.Background(), &st, Options{Notify: true})
	if !r.OK || !r.Fixed || mac.restarts != 1 {
		t.Fatalf("ok=%v fixed=%v restarts=%d detail=%s", r.OK, r.Fixed, mac.restarts, r.Detail)
	}
	if len(mac.notes) != 1 || !strings.Contains(mac.notes[0], "Regenerate") {
		t.Fatalf("notes=%v", mac.notes)
	}
	// The same failed line must not trigger again.
	before := p.chats.Load()
	k.Heal(context.Background(), &st, Options{Notify: true})
	if p.chats.Load() != before {
		t.Fatal("re-probed on an already handled log line")
	}
}

func TestScheduledRepairStaysSilent(t *testing.T) {
	p := newFakeProxy(t, 500)
	mac := &fakeMac{}
	mac.onRestart = func() { p.chatStatus.Store(200) }
	k, _, _ := setup(t, p, mac)
	var st State // probe due, no failed chat in the log
	r := k.Heal(context.Background(), &st, Options{Notify: true})
	if !r.Fixed || len(mac.notes) != 0 {
		t.Fatalf("fixed=%v notes=%v", r.Fixed, mac.notes)
	}
}

func TestOutageToldOnceNoRestartLoop(t *testing.T) {
	p := newFakeProxy(t, 500)
	mac := &fakeMac{}
	k, c, _ := setup(t, p, mac)
	var st State
	r := k.Heal(context.Background(), &st, Options{Notify: true})
	if r.Cause != CauseOutage || mac.restarts != 1 || len(mac.notes) != 1 || !strings.Contains(mac.notes[0], "Pat") {
		t.Fatalf("cause=%s restarts=%d notes=%v", r.Cause, mac.restarts, mac.notes)
	}
	c.t = c.t.Add(time.Minute)
	k.Heal(context.Background(), &st, Options{Notify: true, Force: true})
	if mac.restarts != 1 {
		t.Fatalf("restarted again within the restart window: %d", mac.restarts)
	}
	if len(mac.notes) != 1 {
		t.Fatalf("told again within the remind window: %v", mac.notes)
	}
	// Recovery after the user was told is announced.
	p.chatStatus.Store(200)
	c.t = c.t.Add(30 * time.Minute)
	k.Heal(context.Background(), &st, Options{Notify: true})
	if len(mac.notes) != 2 || !strings.Contains(mac.notes[1], "connected again") {
		t.Fatalf("recovery not told: %v", mac.notes)
	}
}

func TestKeyRejectedIsToldNotRestarted(t *testing.T) {
	p := newFakeProxy(t, 401)
	mac := &fakeMac{}
	k, _, _ := setup(t, p, mac)
	var st State
	r := k.Heal(context.Background(), &st, Options{Notify: true})
	if r.Cause != CauseKeyRejected || mac.restarts != 0 || len(mac.notes) != 1 {
		t.Fatalf("cause=%s restarts=%d notes=%v", r.Cause, mac.restarts, mac.notes)
	}
}

func TestProxyNotRunning(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens there now
	p := newFakeProxy(t, 200)
	mac := &fakeMac{}
	k, _, _ := setup(t, p, mac)
	k.Config.BaseURL = "http://" + addr + "/v1"
	r := k.Check(context.Background())
	if r.Cause != CauseProxyDown {
		t.Fatalf("cause=%s detail=%s", r.Cause, r.Detail)
	}
}

func TestNotDueDoesNothing(t *testing.T) {
	p := newFakeProxy(t, 200)
	mac := &fakeMac{}
	k, c, _ := setup(t, p, mac)
	st := State{LastProbe: c.t.Add(-time.Minute)}
	k.Heal(context.Background(), &st, Options{Notify: true})
	if p.chats.Load() != 0 {
		t.Fatal("probed before it was due")
	}
}

func TestMessages(t *testing.T) {
	if m := Message("sk-SK", CauseKeyRejected, false, ""); !strings.Contains(m, "podporu") {
		t.Fatalf("sk default support: %s", m)
	}
	if m := Message("xx", CauseOK, true, "Pat"); !strings.Contains(m, "Regenerate") {
		t.Fatalf("fallback: %s", m)
	}
	for l, set := range messages {
		for k, v := range set {
			if strings.Contains(v, "—") || strings.Contains(v, "--") {
				t.Fatalf("%s/%s has a dash: %s", l, k, v)
			}
		}
	}
}

func TestLoadConfigReadsProxyPort(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "Library", "Application Support", "privatemode-proxy-app")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"port":8097}`), 0o600)
	c, err := LoadConfig(home, filepath.Join(home, "none.json"))
	if err != nil || c.BaseURL != "http://localhost:8097/v1" {
		t.Fatalf("%v %s", err, c.BaseURL)
	}
}
