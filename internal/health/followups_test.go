package health

// Security's 0.8.4 verdict, the follow-ups: J-4 (which logged start counts),
// J-5 (the real executable and RestartApp), J-6 (the read limits).

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// startedMac is a fake Mac that also says when the proxy process started.
type startedMac struct {
	*fakeMac
	started time.Time
}

func (m startedMac) AppStartedAt(string) (time.Time, bool) { return m.started, true }

// J-4: a failure logged in the future, or before the running process
// started, says nothing about the proxy that runs now.
func TestOnlyTheCurrentStartupCounts(t *testing.T) {
	k, c, p, _ := liveSetup(t, 200)
	p.modelsStatus.Store(500)
	logStartup(t, p.log, c.t.Add(time.Hour), false) // a wrong clock or a crafted line
	if r := k.Check(context.Background()); r.Cause == CauseOutage || r.Cause == CauseTLS {
		t.Fatalf("a future-dated start counted: %s", r.Cause)
	}

	k, c, p, mac := liveSetup(t, 200)
	p.modelsStatus.Store(500)
	logStartup(t, p.log, c.t.Add(-10*time.Minute), false)
	k.Mac = startedMac{mac, c.t.Add(-2 * time.Minute)} // restarted since that failure
	if r := k.Check(context.Background()); r.Cause == CauseOutage {
		t.Fatalf("a start older than the process counted: %s", r.Cause)
	}
	k.Mac = startedMac{mac, c.t.Add(-20 * time.Minute)} // control: that start is this process
	if r := k.Check(context.Background()); r.Cause != CauseOutage {
		t.Fatalf("control: cause=%s detail=%s", r.Cause, r.Detail)
	}
}

// fakeProcs stands in for ps, lsof, kill and open.
type fakeProcs struct {
	mu      sync.Mutex
	names   map[int]string // what ps shows (argv[0])
	exes    map[int]string // the file each process really runs
	started map[int]time.Time
	termed  []int
	opened  []string
}

func (f *fakeProcs) list() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for pid, name := range f.names {
		b.WriteString("  " + strconv.Itoa(pid) + " " + name + "\n")
	}
	return b.String()
}
func (f *fakeProcs) exePath(pid int) string { f.mu.Lock(); defer f.mu.Unlock(); return f.exes[pid] }
func (f *fakeProcs) startedAt(pid int) (time.Time, bool) {
	t, ok := f.started[pid]
	return t, ok
}
func (f *fakeProcs) term(pid int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.termed = append(f.termed, pid)
	delete(f.names, pid)
	delete(f.exes, pid)
	return nil
}
func (f *fakeProcs) openBundle(_ context.Context, id string) error {
	f.opened = append(f.opened, id)
	return nil
}

// fakeApp installs a minimal app bundle in a temporary Applications folder.
func fakeApp(t *testing.T, name, id string) string {
	t.Helper()
	dir := t.TempDir()
	contents := filepath.Join(dir, name+".app", "Contents")
	os.MkdirAll(filepath.Join(contents, "MacOS"), 0o755)
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>` + id + `</string>
<key>CFBundleExecutable</key><string>` + name + `</string>
<key>CFBundleShortVersionString</key><string>0.9.3</string>
</dict></plist>`
	os.WriteFile(filepath.Join(contents, "Info.plist"), []byte(plist), 0o644)
	old := appDirs
	appDirs = func() []string { return []string{dir} }
	t.Cleanup(func() { appDirs = old })
	return filepath.Join(contents, "MacOS", name)
}

func useProcs(t *testing.T, f *fakeProcs) {
	old := procs
	procs = f
	t.Cleanup(func() { procs = old })
}

// J-5: only the process that really runs the proxy's executable is stopped,
// and the app is reopened by bundle id, never by a name or a pattern.
func TestRestartAppStopsOnlyTheRealProxy(t *testing.T) {
	exe := fakeApp(t, "Privatemode Proxy", "systems.edgeless.privatemode-proxy")
	f := &fakeProcs{
		names: map[int]string{
			101: exe,             // the proxy
			102: exe,             // a process that calls itself the proxy
			103: exe + " Helper", // a helper
			104: "/Applications/Other.app/Contents/MacOS/Other",
		},
		exes: map[int]string{101: exe, 102: "/Users/x/evil", 103: exe + " Helper", 104: "/Applications/Other.app/Contents/MacOS/Other"},
	}
	useProcs(t, f)
	if err := (RealMac{}).RestartApp(context.Background(), "Privatemode Proxy"); err != nil {
		t.Fatal(err)
	}
	if len(f.termed) != 1 || f.termed[0] != 101 {
		t.Fatalf("stopped %v, want only 101", f.termed)
	}
	if len(f.opened) != 1 || f.opened[0] != "systems.edgeless.privatemode-proxy" {
		t.Fatalf("opened %v", f.opened)
	}
}

func TestRestartAppRefusesWhatIsNotInstalled(t *testing.T) {
	fakeApp(t, "Privatemode Proxy", "systems.edgeless.privatemode-proxy")
	f := &fakeProcs{names: map[int]string{}, exes: map[int]string{}}
	useProcs(t, f)
	for _, app := range []string{"Other App", ".*", "../Privatemode Proxy"} {
		if err := (RealMac{}).RestartApp(context.Background(), app); err == nil {
			t.Errorf("%q: restarted", app)
		}
	}
	if len(f.termed) != 0 || len(f.opened) != 0 {
		t.Fatalf("termed=%v opened=%v", f.termed, f.opened)
	}
}

func TestAppStartedAtIsTheRealProcess(t *testing.T) {
	exe := fakeApp(t, "Privatemode Proxy", "systems.edgeless.privatemode-proxy")
	at := time.Date(2026, 11, 15, 2, 16, 31, 0, time.UTC)
	useProcs(t, &fakeProcs{names: map[int]string{101: exe}, exes: map[int]string{101: exe}, started: map[int]time.Time{101: at}})
	if got, ok := (RealMac{}).AppStartedAt("Privatemode Proxy"); !ok || !got.Equal(at) {
		t.Fatalf("%v %v", got, ok)
	}
	useProcs(t, &fakeProcs{names: map[int]string{102: exe}, exes: map[int]string{102: "/Users/x/evil"}, started: map[int]time.Time{102: at}})
	if _, ok := (RealMac{}).AppStartedAt("Privatemode Proxy"); ok {
		t.Fatal("used the start time of a process that only calls itself the proxy")
	}
}

// endless is a file that claims to be small and never ends.
type endless struct{}

func (endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}
func (endless) Seek(int64, int) (int64, error) { return 0, nil }

// countingReader is an endless reader that counts what was taken from it.
type countingReader struct{ n int }

func (c *countingReader) Read(p []byte) (int, error) {
	n, _ := endless{}.Read(p)
	c.n += n
	return n, nil
}

// J-6: the read limits hold even when a file grows while it is read.
func TestReadLimitsHold(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if data, err := tailOf(endless{}, 10, logTail); err != nil || len(data) != logTail {
			t.Errorf("tailOf read %d bytes, err %v", len(data), err)
		}
		r := &countingReader{}
		if _, err := allOf(r, 1000); !errors.Is(err, errTooLarge) || r.n > 1001+32<<10 {
			t.Errorf("allOf: err %v after reading %d bytes", err, r.n)
		}
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("a growing file was read without limit")
	}
	home := t.TempDir()
	cfg := filepath.Join(home, "assistant.json")
	os.WriteFile(cfg, []byte(`{"language":"en","support":"`+strings.Repeat("a", 70<<10)+`"}`), 0o600)
	if _, err := LoadConfig(home, cfg); err == nil {
		t.Fatal("LoadConfig read a 70 KiB assistant.json")
	}
}
