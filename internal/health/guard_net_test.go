package health

// Security's 0.8.4 verdict: J-1 (retry counter from disk), J-2 (the
// production dialer must carry the guard) and J-3 (the blocklist).
// TestProductionDialerRefusesLoopback and TestDNSRebindThroughFlush are the
// reviewer's probes (zz_attack2_test.go), adopted.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func pendingAt(at time.Time) SupportEvent {
	return SupportEvent{Install: testInstall, Event: "down", Cause: CauseOutage, At: at.UTC().Format(time.RFC3339)}
}

func countingListener(t *testing.T, network, addr string) (net.Listener, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		return nil, nil
	}
	var n atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			c.Close()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return ln, &n
}

// J-2: the client production builds (no test dialer) refuses loopback after
// the name is resolved; a plain dialer to the same place connects.
func TestProductionDialerRefusesLoopback(t *testing.T) {
	ln4, n4 := countingListener(t, "tcp4", "127.0.0.1:0")
	_, port, _ := net.SplitHostPort(ln4.Addr().String())
	_, n6 := countingListener(t, "tcp6", "[::1]:"+port)
	c := newSupportClient(nil, nil)
	for _, u := range []string{"https://localhost:" + port + "/x", "https://127.0.0.1:" + port + "/x", "https://[::ffff:127.0.0.1]:" + port + "/x", "https://[::1]:" + port + "/x"} {
		resp, err := c.Post(u, "application/json", strings.NewReader("{}"))
		if resp != nil {
			resp.Body.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "support alert refused") {
			t.Errorf("%s not refused by the guard: %v", u, err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if n4.Load() != 0 || (n6 != nil && n6.Load() != 0) {
		t.Fatal("a connection reached loopback through the production client")
	}
	ctl, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, 2*time.Second)
	if err != nil {
		t.Fatalf("control dial failed, test proves nothing: %v", err)
	}
	ctl.Close()
	time.Sleep(100 * time.Millisecond)
	if n4.Load() == 0 {
		t.Fatal("control: the listener saw no connection")
	}
}

// fakeDNS answers every A query with 127.0.0.1 and every AAAA with ::1.
func fakeDNS(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	var q atomic.Int32
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			m := buf[:n]
			if n < 17 {
				continue
			}
			i := 12
			for i < n && m[i] != 0 {
				i += int(m[i]) + 1
			}
			if i+5 > n {
				continue
			}
			qend := i + 5
			qtype := binary.BigEndian.Uint16(m[i+1 : i+3])
			q.Add(1)
			out := append(make([]byte, 0, 512), m[0], m[1], 0x81, 0x80, 0, 1)
			var rdata []byte
			switch qtype {
			case 1:
				rdata = net.IPv4(127, 0, 0, 1).To4()
			case 28:
				rdata = net.IPv6loopback
			}
			if rdata != nil {
				out = append(out, 0, 1)
			} else {
				out = append(out, 0, 0)
			}
			out = append(out, 0, 0, 0, 0)
			out = append(out, m[12:qend]...)
			if rdata != nil {
				out = append(out, 0xc0, 0x0c, byte(qtype>>8), byte(qtype), 0, 1, 0, 0, 0, 0, 0, byte(len(rdata)))
				out = append(out, rdata...)
			}
			pc.WriteTo(out, from)
		}
	}()
	return pc.LocalAddr().String(), &q
}

// J-2: DNS rebinding end to end through flushSupport with the production
// client: a public-looking name that resolves to loopback at dial time is
// refused; the same name through a plain dialer reaches the listener.
func TestDNSRebindThroughFlush(t *testing.T) {
	dnsAddr, queries := fakeDNS(t)
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "udp4", dnsAddr)
	}}
	t.Cleanup(func() { net.DefaultResolver = old })
	ln4, n4 := countingListener(t, "tcp4", "127.0.0.1:0")
	_, port, _ := net.SplitHostPort(ln4.Addr().String())
	_, n6 := countingListener(t, "tcp6", "[::1]:"+port)
	u := "https://rebind.example.com:" + port + "/events"
	if !supportURLAllowed(u) {
		t.Fatalf("URL check refused %s, the dial guard is not reached", u)
	}
	now := time.Now()
	k := &Checker{Config: Config{SupportURL: u}} // SupportHTTP nil: the production client
	st := &State{SupportPending: []SupportEvent{pendingAt(now)}}
	k.flushSupport(context.Background(), st, now)
	time.Sleep(100 * time.Millisecond)
	if n4.Load() != 0 || (n6 != nil && n6.Load() != 0) {
		t.Fatal("DNS rebind: the event's connection reached loopback")
	}
	if queries.Load() == 0 {
		t.Fatal("inconclusive: the fake DNS was never asked")
	}
	if len(st.SupportPending) != 1 || st.SupportTries != 1 {
		t.Fatalf("pending=%d tries=%d", len(st.SupportPending), st.SupportTries)
	}
	var d net.Dialer
	c, err := d.DialContext(context.Background(), "tcp", "rebind.example.com:"+port)
	if err == nil {
		c.Close()
	}
	time.Sleep(100 * time.Millisecond)
	if n4.Load() == 0 && (n6 == nil || n6.Load() == 0) {
		t.Fatal("control: the resolver did not send the name to loopback")
	}
}

// J-3: everything that is not the public internet is refused.
func TestBlockedIPTable(t *testing.T) {
	block := []string{
		"127.0.0.1", "127.255.255.254", "::1", "0.0.0.0", "0.0.0.1", "0.1.2.3", "::", "10.0.0.1", "172.31.255.255",
		"192.168.0.1", "169.254.169.254", "fe80::1", "100.64.0.1", "100.100.100.100", "100.127.255.254",
		"fd7a:115c:a1e0::1", "fd00::1", "fc00::1", "fec0::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1",
		"::ffff:100.64.0.1", "::ffff:169.254.169.254", "::7f00:1", "::a00:1", "::ffff:0:7f00:1",
		"64:ff9b::7f00:1", "64:ff9b::a00:1", "64:ff9b::808:808", "64:ff9b:1::7f00:1", "2002:7f00:1::1", "2002:a00:1::1",
		"2001:0:4136:e378:8000:63bf:80ff:fffe", "2001:db8::1", "224.0.0.1", "239.255.255.250", "ff02::1", "ff05::1:3",
		"ff0e::1", "255.255.255.255", "240.0.0.1", "198.18.0.1", "198.19.255.255", "192.0.0.8", "192.0.0.170",
		"192.0.2.1", "198.51.100.1", "203.0.113.1", "192.88.99.1",
	}
	public := []string{"93.184.215.14", "8.8.8.8", "100.128.0.1", "100.63.255.255", "1.1.1.1",
		"2606:4700:4700::1111", "2a00:1450:4001:82a::200e", "2606:2800:21f:cb07:6820:80da:af6b:8b2c"}
	for _, s := range block {
		if !blockedIP(net.ParseIP(s)) {
			t.Errorf("not blocked: %s", s)
		}
	}
	for _, s := range public {
		if blockedIP(net.ParseIP(s)) {
			t.Errorf("public address blocked: %s", s)
		}
	}
	for _, a := range []string{"[fe80::1%lo0]:443", "[fe80::1%en0]:443", "garbage", "[::ffff:7f00:1]:443"} {
		if guardDial("tcp", a, nil) == nil {
			t.Errorf("guardDial allowed %q", a)
		}
	}
}

// J-1: a broken or hand-edited health.json never panics the job or parks
// retries for longer than the cap.
func TestRetryCounterFromDiskIsClamped(t *testing.T) {
	recv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	t.Cleanup(recv.Close)
	sink := &supportSink{srv: recv}
	now := time.Now()
	ev, _ := json.Marshal(pendingAt(now))
	for _, tries := range []int{-3, -1 << 40, 0, 1, 10, 11, 12, 13, 63, 64, 1 << 40} {
		path := filepath.Join(t.TempDir(), "health.json")
		next := ""
		if tries%2 == 0 { // half the cases also carry a next-try time years away
			next = fmt.Sprintf(`"support_next_try": %q, `, now.Add(10*365*24*time.Hour).UTC().Format(time.RFC3339))
		}
		os.WriteFile(path, []byte(fmt.Sprintf(`{"support_tries": %d, %s"support_pending": [%s]}`, tries, next, ev)), 0o600)
		st := LoadState(path)
		if st.SupportTries < 0 || st.SupportTries > maxSupportTries {
			t.Errorf("tries=%d loaded as %d", tries, st.SupportTries)
		}
		k := &Checker{}
		sink.attach(k)
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("panic with support_tries=%d: %v", tries, r)
				}
			}()
			k.flushSupport(context.Background(), &st, now)
		}()
		if st.SupportNextTry.After(now.Add(supportMaxWait)) {
			t.Errorf("tries=%d: next try %s away", tries, st.SupportNextTry.Sub(now))
		}
	}
}

func TestSupportWait(t *testing.T) {
	cases := map[int]time.Duration{-5: 5 * time.Minute, 0: 5 * time.Minute, 1: 5 * time.Minute, 2: 10 * time.Minute,
		3: 20 * time.Minute, 7: 5*time.Hour + 20*time.Minute, 8: supportMaxWait, 64: supportMaxWait, 1 << 40: supportMaxWait}
	for n, want := range cases {
		if got := supportWait(n); got != want {
			t.Errorf("supportWait(%d) = %s, want %s", n, got, want)
		}
	}
}
