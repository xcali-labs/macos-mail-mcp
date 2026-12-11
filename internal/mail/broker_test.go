package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeBroker is a stand-in for the XCOM Broker: a goroutine on a Unix socket
// in a private temp folder. It records every request line.
type fakeBroker struct {
	t       *testing.T
	dir     string
	path    string
	ln      net.Listener
	conns   atomic.Int32
	mu      sync.Mutex
	lines   []string
	handler func(c net.Conn, line []byte)
}

func newFakeBroker(t *testing.T, h func(c net.Conn, line []byte)) *fakeBroker {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "xbt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f := &fakeBroker{t: t, dir: dir, path: filepath.Join(dir, "b.sock"), handler: h}
	f.ln, err = net.Listen("unix", f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.ln.Close(); os.RemoveAll(dir) })
	go func() {
		for {
			c, err := f.ln.Accept()
			if err != nil {
				return
			}
			f.conns.Add(1)
			go func() {
				defer c.Close()
				line, _ := readBrokerLine(c, brokerMaxRequest*2)
				f.mu.Lock()
				f.lines = append(f.lines, string(line))
				f.mu.Unlock()
				f.handler(c, line)
			}()
		}
	}()
	return f
}

func (f *fakeBroker) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lines...)
}

func (f *fakeBroker) engine(accounts func(context.Context) (map[string]string, error)) *BrokerEngine {
	if accounts == nil {
		accounts = testAccounts
	}
	e := NewBrokerEngine(f.path, BrokerChannelCLI, accounts)
	e.callTimeout = 3 * time.Second
	return e
}

func okLine(result string) []byte { return []byte(`{"ok":true,"result":` + result + "}\n") }

func refusalLine(code, msg string, retry int) []byte {
	m, _ := json.Marshal(msg)
	if retry > 0 {
		return []byte(fmt.Sprintf(`{"ok":false,"code":%q,"message":%s,"retry_after_s":%d}`+"\n", code, m, retry))
	}
	return []byte(fmt.Sprintf(`{"ok":false,"code":%q,"message":%s}`+"\n", code, m))
}

const fakeMailboxes = `{"mailboxes":[` +
	`{"id":1,"url":"imap://ACC-1/INBOX"},` +
	`{"id":2,"url":"imap://ACC-1/%5BGmail%5D/All%20Mail"},` +
	`{"id":3,"url":"imap://ACC-1/Trash"},` +
	`{"id":4,"url":"imap://ACC-2/INBOX"},` +
	`{"id":5,"url":"local:///Old%20letters"},` +
	`{"id":6,"url":"imap://GONE/INBOX"}],` +
	`"more":false,"features":{"flagged":true,"conversations":true,"summaries":true,"attachments":true,"recipients":true,"recipient_types":true}}`

func rowJSON(id int64, subject string, mailbox int64) string {
	return fmt.Sprintf(`{"id":%d,"subject":%q,"sender_address":"info@banque.example","sender_name":"Banque Générale","mailbox":%d,"date":1793000000,"read":false,"flagged":true,"has_attachment":true,"global_id":%d}`, id, subject, mailbox, 100+id)
}

// serveVerbs answers the four verbs from fixed data.
func serveVerbs(c net.Conn, line []byte) {
	var req struct {
		Verb string `json:"verb"`
	}
	_ = json.Unmarshal(line, &req)
	switch req.Verb {
	case "mail.mailboxes":
		c.Write(okLine(fakeMailboxes))
	case "mail.search":
		// One row; "more" only when the page was one row long.
		var a struct {
			Args struct {
				Limit     int
				Mailboxes []int64
			}
		}
		_ = json.Unmarshal(line, &a)
		c.Write(okLine(fmt.Sprintf(`{"rows":[%s],"more":%v}`, rowJSON(1, "Échéance", a.Args.Mailboxes[0]), a.Args.Limit == 1)))
	case "mail.thread":
		c.Write(okLine(`{"rows":[` + rowJSON(1, "first", 1) + `,` + rowJSON(3, "second", 4) + `],"more":false}`))
	case "mail.ref":
		c.Write(okLine(`{"mailbox":4}`))
	default:
		c.Write(refusalLine("bad_request", "unknown verb", 0))
	}
}

func TestBrokerSearchHappyPathAndExactRequests(t *testing.T) {
	f := newFakeBroker(t, serveVerbs)
	e := f.engine(nil)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	res, err := e.Search(context.Background(), SearchQuery{
		SubjectContains: "échéance", Limit: 1, Offset: 5, Ascending: true, UnreadOnly: true,
		DateFrom: &from, Words: []string{"zebra"}, HasAttachment: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := MessageSummary{
		ID:      encodeMessageRef("Google", "INBOX", "1"),
		Subject: "Échéance", Sender: "Banque Générale <info@banque.example>",
		Date: time.Unix(1793000000, 0).UTC(), Mailbox: "INBOX", Account: "Google",
		Flagged: true, HasAttachment: true,
	}
	if len(res.Messages) != 1 || res.Messages[0] != want || !res.More || res.Engine != "index" {
		t.Fatalf("result: %+v", res)
	}
	reqs := f.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests: %q", reqs)
	}
	if reqs[0] != `{"v":1,"verb":"mail.mailboxes","channel":"mail.apple-cli","args":{}}` {
		t.Fatalf("mailboxes request: %s", reqs[0])
	}
	// Trash (3) and the removed account (6) are out of scope.
	wantSearch := `{"v":1,"verb":"mail.search","channel":"mail.apple-cli","args":{"mailboxes":[1,2,4,5],"subject":"échéance","words":["zebra"],"unread_only":true,"has_attachment":true,"date_from":1793491200,"limit":1,"offset":5,"ascending":true}}`
	if reqs[1] != wantSearch {
		t.Fatalf("search request:\n got %s\nwant %s", reqs[1], wantSearch)
	}
}

func TestBrokerRequestUsesTheChannelItWasGiven(t *testing.T) {
	f := newFakeBroker(t, serveVerbs)
	e := NewBrokerEngine(f.path, BrokerChannelMCP, testAccounts)
	if _, err := e.Ref(context.Background(), "1"); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.requests() {
		if !strings.Contains(r, `"channel":"mail.apple-mcp"`) {
			t.Fatalf("channel: %s", r)
		}
	}
}

func TestBrokerThreadAndRef(t *testing.T) {
	f := newFakeBroker(t, serveVerbs)
	e := f.engine(nil)
	res, err := e.Thread(context.Background(), " 1 ")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Messages) != 2 || res.Messages[0].Subject != "first" || res.Messages[1].Account != "Work" || res.More || res.Engine != "index" {
		t.Fatalf("thread: %+v", res)
	}
	reqs := f.requests()
	if reqs[1] != `{"v":1,"verb":"mail.thread","channel":"mail.apple-cli","args":{"id":1,"mailboxes":[1,2,4,5]}}` {
		t.Fatalf("thread request: %s", reqs[1])
	}
	ref, err := e.Ref(context.Background(), "3")
	if err != nil {
		t.Fatal(err)
	}
	if ref != encodeMessageRef("Work", "INBOX", "3") {
		t.Fatalf("ref: %s", ref)
	}
	reqs = f.requests()
	if reqs[2] != `{"v":1,"verb":"mail.ref","channel":"mail.apple-cli","args":{"id":3}}` {
		t.Fatalf("ref request: %s", reqs[2])
	}
	if _, err := e.Thread(context.Background(), "abc"); err == nil || !strings.Contains(err.Error(), "must be a number") {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := e.Ref(context.Background(), "x"); err == nil {
		t.Fatal("bad ref id accepted")
	}
}

func TestBrokerRefIntoRemovedAccount(t *testing.T) {
	f := newFakeBroker(t, func(c net.Conn, line []byte) {
		if bytes.Contains(line, []byte("mail.ref")) {
			c.Write(okLine(`{"mailbox":6}`))
			return
		}
		serveVerbs(c, line)
	})
	if _, err := f.engine(nil).Ref(context.Background(), "7"); err == nil || !strings.Contains(err.Error(), "no longer has") {
		t.Fatalf("got %v", err)
	}
}

func TestBrokerThreadWithoutConversationsAndTooLong(t *testing.T) {
	noConv := strings.Replace(fakeMailboxes, `"conversations":true`, `"conversations":false`, 1)
	f := newFakeBroker(t, func(c net.Conn, line []byte) {
		if bytes.Contains(line, []byte("mail.mailboxes")) {
			c.Write(okLine(noConv))
		}
	})
	if _, err := f.engine(nil).Thread(context.Background(), "1"); !errors.Is(err, ErrNoThreads) {
		t.Fatalf("got %v", err)
	}
	f2 := newFakeBroker(t, func(c net.Conn, line []byte) {
		if bytes.Contains(line, []byte("mail.thread")) {
			c.Write(okLine(`{"rows":[],"more":true}`))
			return
		}
		serveVerbs(c, line)
	})
	_, err := f2.engine(nil).Thread(context.Background(), "1")
	var c ErrBrokerCannot
	if !errors.As(err, &c) {
		t.Fatalf("a conversation of more than 100 messages must be ErrBrokerCannot: %v", err)
	}
}

func TestBrokerUnknownAccountIsABadSearchAndMailboxFilterWorks(t *testing.T) {
	f := newFakeBroker(t, serveVerbs)
	e := f.engine(nil)
	_, err := e.Search(context.Background(), SearchQuery{SubjectContains: "lunch", Account: "Nope"})
	if !errors.Is(err, ErrBadSearch) {
		t.Fatalf("got %v", err)
	}
	if _, err := e.Search(context.Background(), SearchQuery{SubjectContains: "lunch", Account: "work", Mailbox: "inbox", MailboxExact: true}); err != nil {
		t.Fatal(err)
	}
	reqs := f.requests()
	if !strings.Contains(reqs[len(reqs)-1], `"mailboxes":[4]`) {
		t.Fatalf("scope: %s", reqs[len(reqs)-1])
	}
}

func TestBrokerRefreshesAccountNamesOnce(t *testing.T) {
	f := newFakeBroker(t, serveVerbs)
	calls := 0
	e := f.engine(func(context.Context) (map[string]string, error) { return map[string]string{"ACC-1": "Google"}, nil })
	e.UseAccountRefresh(func(context.Context) (map[string]string, error) { calls++; return testAccounts(context.Background()) })
	if _, err := e.Search(context.Background(), SearchQuery{SubjectContains: "lunch", Account: "Work"}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("refresh calls = %d", calls)
	}
}

func TestBrokerRefusalCodes(t *testing.T) {
	for _, code := range []string{"bad_request", "off", "not_enforced", "budget", "no_access", "unavailable", "internal"} {
		t.Run(code, func(t *testing.T) {
			retry := 0
			if code == "budget" {
				retry = 90
			}
			f := newFakeBroker(t, func(c net.Conn, line []byte) { c.Write(refusalLine(code, "plain words", retry)) })
			start := time.Now()
			for name, call := range map[string]func() error{
				"search": func() error {
					_, err := f.engine(nil).Search(context.Background(), SearchQuery{SubjectContains: "lunch"})
					return err
				},
				"thread": func() error { _, err := f.engine(nil).Thread(context.Background(), "1"); return err },
				"ref":    func() error { _, err := f.engine(nil).Ref(context.Background(), "1"); return err },
			} {
				err := call()
				var r ErrBrokerRefused
				if !errors.As(err, &r) || r.Code != code || r.Message != "plain words" || r.RetryAfter != time.Duration(retry)*time.Second {
					t.Fatalf("%s: got %#v", name, err)
				}
			}
			if code == "budget" && time.Since(start) > 2*time.Second {
				t.Fatal("a budget refusal must return at once, never sleep")
			}
			// Every call stops at its first refusal: one connection each.
			if n := f.conns.Load(); n != 3 {
				t.Fatalf("connections = %d", n)
			}
		})
	}
}

// The broker refuses a page it cannot list in full with the index engine's
// own words, and the client then gives the index engine's own error.
func TestBrokerTooManyCopiesIsTheIndexEnginesError(t *testing.T) {
	answer := func(code, msg string) func(c net.Conn, line []byte) {
		return func(c net.Conn, line []byte) {
			if bytes.Contains(line, []byte(`"mail.mailboxes"`)) {
				c.Write(okLine(fakeMailboxes))
				return
			}
			c.Write(refusalLine(code, msg, 0))
		}
	}
	q := SearchQuery{SubjectContains: "lunch"}
	f := newFakeBroker(t, answer("unavailable", ErrTooManyCopies.Error()))
	if _, err := f.engine(nil).Search(context.Background(), q); err != ErrTooManyCopies {
		t.Fatalf("got %#v", err)
	}
	for _, other := range [][2]string{{"unavailable", "the mail index is not readable"}, {"internal", ErrTooManyCopies.Error()}} {
		f := newFakeBroker(t, answer(other[0], other[1]))
		_, err := f.engine(nil).Search(context.Background(), q)
		var r ErrBrokerRefused
		if !errors.As(err, &r) || r.Code != other[0] || errors.Is(err, ErrTooManyCopies) {
			t.Fatalf("%v: got %#v", other, err)
		}
	}
}

func TestBrokerRefusalMessageIsMadePrintable(t *testing.T) {
	f := newFakeBroker(t, func(c net.Conn, line []byte) {
		c.Write(refusalLine("off", "bad\u001b[31m\nthing "+strings.Repeat("x", 400), 0))
	})
	_, err := f.engine(nil).Ref(context.Background(), "1")
	var r ErrBrokerRefused
	if !errors.As(err, &r) || strings.ContainsAny(r.Message, "\x1b\n") || len(r.Message) > 200 {
		t.Fatalf("message: %q", r.Message)
	}
}

func TestBrokerBadReplies(t *testing.T) {
	cases := map[string]string{
		"not json":                "hello\n",
		"empty":                   "\n",
		"no ok":                   `{"result":{}}` + "\n",
		"unknown top field":       `{"ok":true,"result":{"mailbox":1},"extra":1}` + "\n",
		"ok without result":       `{"ok":true}` + "\n",
		"ok with null result":     `{"ok":true,"result":null}` + "\n",
		"unknown code":            `{"ok":false,"code":"nope","message":"x"}` + "\n",
		"unknown field in result": `{"ok":true,"result":{"mailbox":1,"extra":2}}` + "\n",
		"missing field in result": `{"ok":true,"result":{}}` + "\n",
		"wrong type":              `{"ok":true,"result":{"mailbox":"1"}}` + "\n",
		"null for a number":       `{"ok":true,"result":{"mailbox":null}}` + "\n",
		"cut off":                 `{"ok":true,"result":{"mail`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeBroker(t, func(c net.Conn, line []byte) { c.Write([]byte(body)) })
			_, err := NewBrokerEngine(f.path, BrokerChannelCLI, testAccounts).Ref(context.Background(), "1")
			var b ErrBrokerBadAnswer
			if !errors.As(err, &b) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestBrokerUnknownOrMissingRowFieldsAreRefused(t *testing.T) {
	good := rowJSON(1, "x", 1)
	for name, row := range map[string]string{
		"unknown row field":                  strings.Replace(good, `"global_id"`, `"preview":"secret","global_id"`, 1),
		"missing row field":                  strings.Replace(good, `"read":false,`, "", 1),
		"row mailbox that was not asked for": strings.Replace(good, `"mailbox":1`, `"mailbox":99`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeBroker(t, func(c net.Conn, line []byte) {
				if bytes.Contains(line, []byte("mail.search")) {
					c.Write(okLine(`{"rows":[` + row + `],"more":false}`))
					return
				}
				serveVerbs(c, line)
			})
			_, err := f.engine(nil).Search(context.Background(), SearchQuery{SubjectContains: "lunch"})
			var b ErrBrokerBadAnswer
			if !errors.As(err, &b) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestBrokerReplyOverEightMiB(t *testing.T) {
	// A refusal padded to an exact line length. 8 MiB is allowed, one byte more is not.
	pad := func(n int) []byte {
		head := []byte(`{"ok":false,"code":"off","message":"`)
		tail := []byte(`"}`)
		fill := bytes.Repeat([]byte("a"), n-len(head)-len(tail))
		return append(append(append(head, fill...), tail...), '\n')
	}
	for _, tc := range []struct {
		name string
		size int
		want string
	}{{"exactly the limit", brokerMaxReply, "refused"}, {"one byte over", brokerMaxReply + 1, "bad"}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeBroker(t, func(c net.Conn, line []byte) { c.Write(pad(tc.size)) })
			_, err := f.engine(nil).Ref(context.Background(), "1")
			var r ErrBrokerRefused
			var b ErrBrokerBadAnswer
			switch tc.want {
			case "refused":
				if !errors.As(err, &r) {
					t.Fatalf("got %v", err)
				}
			default:
				if !errors.As(err, &b) || !strings.Contains(b.Detail, "longer") {
					t.Fatalf("got %v", err)
				}
			}
		})
	}
	// A line that never ends is refused too, without reading it all.
	f := newFakeBroker(t, func(c net.Conn, line []byte) {
		chunk := bytes.Repeat([]byte("a"), 1<<20)
		for i := 0; i < 12; i++ {
			if _, err := c.Write(chunk); err != nil {
				return
			}
		}
	})
	_, err := f.engine(nil).Ref(context.Background(), "1")
	var b ErrBrokerBadAnswer
	if !errors.As(err, &b) {
		t.Fatalf("endless line: %v", err)
	}
}

func TestBrokerNoReplyTimesOut(t *testing.T) {
	f := newFakeBroker(t, func(c net.Conn, line []byte) { io.Copy(io.Discard, c) })
	e := f.engine(nil)
	e.callTimeout = 200 * time.Millisecond
	start := time.Now()
	_, err := e.Ref(context.Background(), "1")
	var b ErrBrokerBadAnswer
	if !errors.As(err, &b) || time.Since(start) > 3*time.Second {
		t.Fatalf("got %v after %s", err, time.Since(start))
	}
	// The context's deadline wins when it is sooner.
	e.callTimeout = 30 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start = time.Now()
	if _, err := e.Ref(ctx, "1"); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("context deadline: %v after %s", err, time.Since(start))
	}
	// A cancelled context stops the call.
	ctx2, cancel2 := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel2() }()
	start = time.Now()
	if _, err := e.Ref(ctx2, "1"); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("cancel: %v after %s", err, time.Since(start))
	}
}

func TestBrokerSocketChecks(t *testing.T) {
	good := newFakeBroker(t, serveVerbs)
	if _, err := good.engine(nil).Ref(context.Background(), "1"); err != nil {
		t.Fatalf("a good socket must work: %v", err)
	}
	notRunning := func(t *testing.T, path string, real *fakeBroker) {
		t.Helper()
		before := real.conns.Load()
		e := NewBrokerEngine(path, BrokerChannelCLI, testAccounts)
		_, err := e.Ref(context.Background(), "1")
		if !errors.Is(err, ErrBrokerNotRunning) {
			t.Fatalf("got %v", err)
		}
		if real.conns.Load() != before {
			t.Fatal("a connection was made to a socket that failed the checks")
		}
	}
	t.Run("missing", func(t *testing.T) {
		notRunning(t, filepath.Join(good.dir, "nope.sock"), good)
	})
	t.Run("regular file", func(t *testing.T) {
		d, _ := os.MkdirTemp("/tmp", "xbt")
		defer os.RemoveAll(d)
		os.Chmod(d, 0o700)
		p := filepath.Join(d, "b.sock")
		os.WriteFile(p, []byte("x"), 0o600)
		notRunning(t, p, good)
	})
	t.Run("symlink to a real socket", func(t *testing.T) {
		d, _ := os.MkdirTemp("/tmp", "xbt")
		defer os.RemoveAll(d)
		os.Chmod(d, 0o700)
		p := filepath.Join(d, "b.sock")
		if err := os.Symlink(good.path, p); err != nil {
			t.Fatal(err)
		}
		notRunning(t, p, good)
	})
	t.Run("socket folder is a link", func(t *testing.T) {
		d, _ := os.MkdirTemp("/tmp", "xbt")
		defer os.RemoveAll(d)
		os.Chmod(d, 0o700)
		link := filepath.Join(d, "dir")
		os.Symlink(good.dir, link)
		notRunning(t, filepath.Join(link, "b.sock"), good)
	})
	for _, mode := range []os.FileMode{0o750, 0o705, 0o770, 0o755} {
		t.Run(fmt.Sprintf("folder mode %o", mode), func(t *testing.T) {
			f := newFakeBroker(t, serveVerbs)
			os.Chmod(f.dir, mode)
			defer os.Chmod(f.dir, 0o700)
			notRunning(t, f.path, f)
		})
	}
	t.Run("a socket nobody listens on", func(t *testing.T) {
		d, _ := os.MkdirTemp("/tmp", "xbt")
		defer os.RemoveAll(d)
		os.Chmod(d, 0o700)
		p := filepath.Join(d, "b.sock")
		ln, _ := net.Listen("unix", p)
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		ln.Close()
		_, err := NewBrokerEngine(p, BrokerChannelCLI, testAccounts).Ref(context.Background(), "1")
		if !errors.Is(err, ErrBrokerNotRunning) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestBrokerSocketPathIgnoresHOME(t *testing.T) {
	before, err := BrokerSocketPath()
	if err != nil {
		t.Skip("no home folder in the user database here:", err)
	}
	t.Setenv("HOME", "/tmp/somewhere-else")
	after, _ := BrokerSocketPath()
	if before != after || after != filepath.Join(RealHome(), "Library/Application Support/ai.xcali.xcom.broker/broker.sock") {
		t.Fatalf("socket moved: %s -> %s", before, after)
	}
}

func TestBrokerCannotWithoutConnecting(t *testing.T) {
	f := newFakeBroker(t, serveVerbs)
	e := f.engine(nil)
	long := strings.Repeat("a", 201)
	nine := []string{"aa", "bb", "cc", "dd", "ee", "ff", "gg", "hh", "ii"}
	cases := map[string]SearchQuery{
		"no text filter":          {Limit: 10},
		"only flags":              {UnreadOnly: true, FlaggedOnly: true, HasAttachment: true, ReadOnly: true},
		"only dates":              {DateFrom: new(time.Time)},
		"only account":            {Account: "Google"},
		"one letter subject":      {SubjectContains: "a"},
		"punctuation only":        {SubjectContains: "!! ??"},
		"one folded letter":       {SenderContains: "é"},
		"one letter filename":     {Filename: "x"},
		"one letter to":           {To: "x"},
		"one letter cc":           {Cc: "-x-"},
		"long subject":            {SubjectContains: long},
		"long sender":             {SenderContains: long},
		"long to":                 {To: long},
		"long cc":                 {Cc: long},
		"long filename":           {Filename: long},
		"nine words":              {Words: nine},
		"long word":               {Words: []string{strings.Repeat("b", 101)}},
		"one letter word":         {Words: []string{"x"}},
		"empty word":              {Words: []string{""}},
		"offset 451":              {SubjectContains: "lunch", Offset: 451},
		"page past row 500":       {SubjectContains: "lunch", Offset: 450, Limit: 51},
		"page past row 500 again": {SubjectContains: "lunch", Offset: 301, Limit: 200},
		"conversation search":     {SubjectContains: "lunch", conversation: 5},
	}
	for name, q := range cases {
		_, err := e.Search(context.Background(), q)
		var c ErrBrokerCannot
		if !errors.As(err, &c) || c.Reason == "" {
			t.Fatalf("%s: got %v", name, err)
		}
	}
	if n := f.conns.Load(); n != 0 {
		t.Fatalf("%d connections were made for searches the broker refuses", n)
	}
	// What the broker accepts is not "cannot".
	for name, q := range map[string]SearchQuery{
		"two letters":      {SubjectContains: "ab"},
		"two digits":       {SenderContains: "42"},
		"offset 450":       {SubjectContains: "lunch", Offset: 450, Limit: 50},
		"200 bytes":        {SubjectContains: strings.Repeat("a", 200)},
		"eight words":      {Words: nine[:8]},
		"non-latin letter": {SubjectContains: "請求"},
		"to only":          {To: "friend"},
	} {
		if _, err := e.Search(context.Background(), q); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestBrokerRequestOverSixtyFourKiB(t *testing.T) {
	f := newFakeBroker(t, serveVerbs)
	err := f.engine(nil).call(context.Background(), "mail.search", BrokerChannelCLI, brokerSearchArgs{Words: []string{strings.Repeat("a", brokerMaxRequest)}}, nil)
	var c ErrBrokerCannot
	if !errors.As(err, &c) || f.conns.Load() != 0 {
		t.Fatalf("got %v, connections %d", err, f.conns.Load())
	}
}

func TestBrokerNoFeatureIsABadSearchLikeTheIndex(t *testing.T) {
	none := strings.Replace(fakeMailboxes, `"flagged":true`, `"flagged":false`, 1)
	none = strings.Replace(none, `"attachments":true`, `"attachments":false`, 1)
	none = strings.Replace(none, `"recipient_types":true`, `"recipient_types":false`, 1)
	f := newFakeBroker(t, func(c net.Conn, line []byte) { c.Write(okLine(none)) })
	for name, q := range map[string]SearchQuery{
		"flagged":     {SubjectContains: "lunch", FlaggedOnly: true},
		"attachments": {SubjectContains: "lunch", HasAttachment: true},
		"filename":    {Filename: "pdf"},
		"cc":          {Cc: "boss"},
	} {
		if _, err := f.engine(nil).Search(context.Background(), q); !errors.Is(err, ErrBadSearch) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestBrokerPagesAreAssembledFromSeveralCalls(t *testing.T) {
	const total = 70 // rows the fake index holds for the query
	var mu sync.Mutex
	var calls [][2]int
	f := newFakeBroker(t, func(c net.Conn, line []byte) {
		if !bytes.Contains(line, []byte("mail.search")) {
			serveVerbs(c, line)
			return
		}
		var req struct {
			Args struct{ Limit, Offset int }
		}
		json.Unmarshal(line, &req)
		mu.Lock()
		calls = append(calls, [2]int{req.Args.Offset, req.Args.Limit})
		mu.Unlock()
		var rows []string
		for i := req.Args.Offset; i < req.Args.Offset+req.Args.Limit && i < total; i++ {
			rows = append(rows, rowJSON(int64(1000+i), fmt.Sprintf("row %d", i), 1))
		}
		more := req.Args.Offset+req.Args.Limit < total
		c.Write(okLine(fmt.Sprintf(`{"rows":[%s],"more":%v}`, strings.Join(rows, ","), more)))
	})
	e := f.engine(nil)

	res, err := e.Search(context.Background(), SearchQuery{SubjectContains: "row", Offset: 10, Limit: 120})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Messages) != 60 || res.More || res.Messages[0].Subject != "row 10" || res.Messages[59].Subject != "row 69" {
		t.Fatalf("assembled page: %d rows, more=%v", len(res.Messages), res.More)
	}
	if fmt.Sprint(calls) != "[[10 50] [60 50]]" {
		t.Fatalf("calls: %v", calls)
	}

	calls = nil
	res, err = e.Search(context.Background(), SearchQuery{SubjectContains: "row", Limit: 30})
	if err != nil || len(res.Messages) != 30 || !res.More || fmt.Sprint(calls) != "[[0 30]]" {
		t.Fatalf("one call: %v %d %v %v", err, len(res.Messages), res.More, calls)
	}

	// A full page that ends exactly at the limit says there is more.
	calls = nil
	res, err = e.Search(context.Background(), SearchQuery{SubjectContains: "row", Limit: 100})
	if err != nil || len(res.Messages) != 70 || res.More || fmt.Sprint(calls) != "[[0 50] [50 50]]" {
		t.Fatalf("two calls: %v %d %v %v", err, len(res.Messages), res.More, calls)
	}
}

func TestBrokerPageBrokenByARefusalIsAnErrorNotAShortPage(t *testing.T) {
	n := 0
	f := newFakeBroker(t, func(c net.Conn, line []byte) {
		if !bytes.Contains(line, []byte("mail.search")) {
			serveVerbs(c, line)
			return
		}
		n++
		if n == 1 {
			var rows []string
			for i := 0; i < 50; i++ {
				rows = append(rows, rowJSON(int64(i+1), "x", 1))
			}
			c.Write(okLine(`{"rows":[` + strings.Join(rows, ",") + `],"more":true}`))
			return
		}
		c.Write(refusalLine("budget", "used up", 30))
	})
	res, err := f.engine(nil).Search(context.Background(), SearchQuery{SubjectContains: "ab", Limit: 80})
	var r ErrBrokerRefused
	if !errors.As(err, &r) || len(res.Messages) != 0 {
		t.Fatalf("got %v with %d rows", err, len(res.Messages))
	}
}

func TestBrokerHealthStates(t *testing.T) {
	health := func(enforced, index bool) string {
		return fmt.Sprintf(`{"version":"0.1.0","started_at":1793000000,"enforced":%v,"mail_index":%v,"verbs":{"mail.search":{"calls_hour":1,"rows_hour":2,"calls_today":3,"rows_today":4,"refused_today":0}},"budget":{"mail.search":{"limited":false}}}`, enforced, index)
	}
	for _, tc := range []struct {
		name            string
		enforced, index bool
		want            BrokerState
	}{{"working", true, true, BrokerWorking}, {"not enforced", false, true, BrokerRefuses}, {"no index", true, false, BrokerRefuses}} {
		f := newFakeBroker(t, func(c net.Conn, line []byte) {
			if string(line) != `{"v":1,"verb":"health","args":{}}` {
				t.Errorf("health request: %s", line)
			}
			c.Write(okLine(health(tc.enforced, tc.index)))
		})
		got := BrokerHealthAt(context.Background(), f.path)
		if got.State != tc.want || got.Enforced != tc.enforced || got.MailIndex != tc.index {
			t.Fatalf("%s: %+v", tc.name, got)
		}
	}
	if got := BrokerHealthAt(context.Background(), "/tmp/xbt-does-not-exist/b.sock"); got.State != BrokerNotInstalled {
		t.Fatalf("missing: %+v", got)
	}
	bad := newFakeBroker(t, func(c net.Conn, line []byte) { c.Write(refusalLine("internal", "bug", 0)) })
	if got := BrokerHealthAt(context.Background(), bad.path); got.State != BrokerNoAnswer {
		t.Fatalf("refusing health: %+v", got)
	}
	junk := newFakeBroker(t, func(c net.Conn, line []byte) { c.Write(okLine(`{"version":"x"}`)) })
	if got := BrokerHealthAt(context.Background(), junk.path); got.State != BrokerNoAnswer {
		t.Fatalf("junk health: %+v", got)
	}
	hang := newFakeBroker(t, func(c net.Conn, line []byte) { io.Copy(io.Discard, c) })
	e := NewBrokerEngine(hang.path, "", nil)
	e.callTimeout = 150 * time.Millisecond
	if err := e.call(context.Background(), "health", "", struct{}{}, &brokerHealth{}); err == nil {
		t.Fatal("hanging health answered")
	}
}

// --- B: the wrapper falls back on every broker error ---------------------

type countingEngine struct {
	calls atomic.Int32
	res   SearchResult
	ref   string
	err   error
}

func (c *countingEngine) Search(context.Context, SearchQuery) (SearchResult, error) {
	c.calls.Add(1)
	return c.res, c.err
}
func (c *countingEngine) Thread(context.Context, string) (SearchResult, error) {
	c.calls.Add(1)
	return c.res, c.err
}
func (c *countingEngine) Ref(context.Context, string) (string, error) {
	c.calls.Add(1)
	return c.ref, c.err
}

type fakeBrokerAPI struct {
	countingEngine
	present bool
	msg     Message
}

func (f *fakeBrokerAPI) Message(context.Context, string, bool) (Message, error) {
	f.calls.Add(1)
	return f.msg, f.err
}

func (f *fakeBrokerAPI) SocketPresent() bool { return f.present }

// Another engine answers only when the broker could not have said no.
func TestBrokerFirstFallsBackOnlyWhenTheBrokerCouldNotSayNo(t *testing.T) {
	errs := map[string]error{
		"not running":          fmt.Errorf("%w (no socket)", ErrBrokerNotRunning),
		"cannot":               ErrBrokerCannot{"x"},
		"no threads":           ErrNoThreads,
		"refused not_enforced": ErrBrokerRefused{Code: "not_enforced", Message: "m"},
		"refused no_access":    ErrBrokerRefused{Code: "no_access", Message: "m"},
	}
	want := SearchResult{Messages: []MessageSummary{{ID: "from-fallback"}}, Engine: "index"}
	for name, berr := range errs {
		t.Run(name, func(t *testing.T) {
			fb := &countingEngine{res: want, ref: "mref:fallback"}
			broker := &fakeBrokerAPI{countingEngine: countingEngine{err: berr, res: SearchResult{Messages: []MessageSummary{{ID: "from-broker"}}}}}
			var logged int
			bf := &BrokerFirst{broker: broker, fallback: fb, logger: func(string, error) { logged++ }}
			ctx := context.Background()

			res, err := bf.Search(ctx, SearchQuery{})
			if err != nil || len(res.Messages) != 1 || res.Messages[0].ID != "from-fallback" || fb.calls.Load() != 1 {
				t.Fatalf("search: %+v %v calls=%d", res, err, fb.calls.Load())
			}
			res, err = bf.Thread(ctx, "1")
			if err != nil || res.Messages[0].ID != "from-fallback" || fb.calls.Load() != 2 {
				t.Fatalf("thread: %+v %v calls=%d", res, err, fb.calls.Load())
			}
			ref, err := bf.Ref(ctx, "1")
			if err != nil || ref != "mref:fallback" || fb.calls.Load() != 3 {
				t.Fatalf("ref: %q %v calls=%d", ref, err, fb.calls.Load())
			}
			if broker.calls.Load() != 3 {
				t.Fatalf("the broker was asked %d times, want 3", broker.calls.Load())
			}
		})
	}
}

// A broker that says no is the answer: the switch is off, the budget is
// spent, or the broker failed. Nothing else is asked.
func TestBrokerFirstNeverGoesAroundABrokerThatSaysNo(t *testing.T) {
	errs := map[string]error{
		"bad answer": ErrBrokerBadAnswer{"x"},
		"deadline":   context.DeadlineExceeded,
		"cancelled":  context.Canceled,
		// E-10: an error not on the named list stands, so a new kind of
		// error can never route around the switch.
		"plain error":  errors.New("boom"),
		"wrapped open": fmt.Errorf("read account names: %w", errors.New("x")),
	}
	for _, code := range []string{"bad_request", "off", "budget", "unavailable", "internal"} {
		errs["refused "+code] = ErrBrokerRefused{Code: code, Message: "m", RetryAfter: time.Minute}
	}
	for name, berr := range errs {
		t.Run(name, func(t *testing.T) {
			for _, withFallback := range []bool{true, false} {
				fb := &countingEngine{res: SearchResult{Messages: []MessageSummary{{ID: "from-fallback"}}}, ref: "mref:fallback"}
				broker := &fakeBrokerAPI{countingEngine: countingEngine{err: berr}}
				bf := &BrokerFirst{broker: broker}
				if withFallback {
					bf.fallback = fb
				}
				ctx := context.Background()
				check := func(what string, err error) {
					t.Helper()
					var st errBrokerStands
					if !errors.As(err, &st) || !errors.Is(err, berr) {
						t.Fatalf("fallback=%v %s: %v", withFallback, what, err)
					}
				}
				res, err := bf.Search(ctx, SearchQuery{})
				check("search", err)
				if len(res.Messages) != 0 {
					t.Fatalf("search returned %+v", res)
				}
				_, err = bf.Thread(ctx, "1")
				check("thread", err)
				ref, err := bf.Ref(ctx, "1")
				check("ref", err)
				if ref != "" {
					t.Fatalf("ref = %q", ref)
				}
				if fb.calls.Load() != 0 {
					t.Fatalf("fallback=%v: the fallback was asked %d times", withFallback, fb.calls.Load())
				}
				var r ErrBrokerRefused
				if errors.As(err, &r) && r.RetryAfter != time.Minute {
					t.Fatalf("RetryAfter lost: %v", r.RetryAfter)
				}
			}
		})
	}
}

// The user and the agent are told plainly not to look for another way.
func TestABrokerRefusalSaysNothingElseWasTried(t *testing.T) {
	off := errBrokerStands{ErrBrokerRefused{Code: "off", Message: "mail.cli is off"}}.Error()
	if !strings.Contains(off, "(off): mail.cli is off") || !strings.Contains(off, "switched off in XCOM") || !strings.Contains(off, "do not look for another way") {
		t.Fatalf("off: %s", off)
	}
	budget := errBrokerStands{ErrBrokerRefused{Code: "budget", Message: "spent", RetryAfter: 90 * time.Second}}.Error()
	if !strings.Contains(budget, "Try again in 90 s.") || !strings.Contains(budget, "Nothing else was tried.") {
		t.Fatalf("budget: %s", budget)
	}
}

// A search that names an account or folder that does not exist is the
// caller's mistake. The wrapper hands it back as it is: with no index behind
// it, a fall-through would send the search to slow Mail scripting.
func TestBrokerFirstReturnsABadSearchWithoutAskingAnyoneElse(t *testing.T) {
	bad := fmt.Errorf("%w: account %q not found", ErrBadSearch, "Nope")
	for _, withFallback := range []bool{true, false} {
		// A page that cannot be listed in full is handed back the same way.
		fb := &countingEngine{res: SearchResult{Messages: []MessageSummary{{ID: "from-fallback"}}}}
		bf := &BrokerFirst{broker: &fakeBrokerAPI{countingEngine: countingEngine{err: ErrTooManyCopies}}}
		if withFallback {
			bf.fallback = fb
		}
		if _, err := bf.Search(context.Background(), SearchQuery{}); err != ErrTooManyCopies || fb.calls.Load() != 0 {
			t.Fatalf("fallback=%v: too many copies: %v, fallback asked %d times", withFallback, err, fb.calls.Load())
		}
	}
	for _, withFallback := range []bool{true, false} {
		fb := &countingEngine{res: SearchResult{Messages: []MessageSummary{{ID: "from-fallback"}}}}
		logged := 0
		bf := &BrokerFirst{broker: &fakeBrokerAPI{countingEngine: countingEngine{err: bad}}, logger: func(string, error) { logged++ }}
		if withFallback {
			bf.fallback = fb
		}
		res, err := bf.Search(context.Background(), SearchQuery{Account: "Nope"})
		if !errors.Is(err, ErrBadSearch) || errors.Is(err, ErrNoFastEngine) || len(res.Messages) != 0 {
			t.Fatalf("fallback=%v: %+v %v", withFallback, res, err)
		}
		if fb.calls.Load() != 0 || logged != 0 {
			t.Fatalf("fallback=%v: fallback asked %d times, logged %d times", withFallback, fb.calls.Load(), logged)
		}
	}
}

func TestBrokerFirstReturnsTheFallbacksOwnError(t *testing.T) {
	boom := errors.New("fallback failed")
	fb := &countingEngine{err: boom}
	bf := &BrokerFirst{broker: &fakeBrokerAPI{countingEngine: countingEngine{err: ErrBrokerNotRunning}}, fallback: fb}
	if _, err := bf.Search(context.Background(), SearchQuery{}); err != boom {
		t.Fatalf("got %v", err)
	}
}

func TestBrokerFirstDoesNotCallTheFallbackWhenTheBrokerAnswers(t *testing.T) {
	fb := &countingEngine{res: SearchResult{Messages: []MessageSummary{{ID: "from-fallback"}}}, ref: "fallback"}
	broker := &fakeBrokerAPI{countingEngine: countingEngine{res: SearchResult{Messages: []MessageSummary{{ID: "from-broker"}}, Engine: "index"}, ref: "mref:broker"}}
	bf := &BrokerFirst{broker: broker, fallback: fb}
	ctx := context.Background()
	res, err := bf.Search(ctx, SearchQuery{})
	if err != nil || res.Messages[0].ID != "from-broker" {
		t.Fatalf("%+v %v", res, err)
	}
	if res, err = bf.Thread(ctx, "1"); err != nil || res.Messages[0].ID != "from-broker" {
		t.Fatalf("%+v %v", res, err)
	}
	if ref, err := bf.Ref(ctx, "1"); err != nil || ref != "mref:broker" {
		t.Fatalf("%q %v", ref, err)
	}
	if fb.calls.Load() != 0 {
		t.Fatalf("the fallback was called %d times", fb.calls.Load())
	}
}

func TestBrokerFirstWithoutAnIndexActsLikeNoIndex(t *testing.T) {
	bf := &BrokerFirst{broker: &fakeBrokerAPI{countingEngine: countingEngine{err: ErrBrokerNotRunning}}}
	ctx := context.Background()
	if _, err := bf.Search(ctx, SearchQuery{}); !errors.Is(err, ErrNoFastEngine) {
		t.Fatalf("search: %v", err)
	}
	if _, err := bf.Thread(ctx, "1"); !errors.Is(err, ErrNeedsIndex) {
		t.Fatalf("thread: %v", err)
	}
	if ref, err := bf.Ref(ctx, "42"); err != nil || ref != "42" {
		t.Fatalf("ref: %q %v", ref, err)
	}
	if bf.Available() {
		t.Fatal("no socket and no index must not be available")
	}
	bf.broker = &fakeBrokerAPI{present: true}
	if !bf.Available() {
		t.Fatal("a socket makes it available")
	}
}

func TestBrokerFirstLogsEverythingButNotRunningAndCannot(t *testing.T) {
	for err, want := range map[error]int{
		ErrBrokerNotRunning:                         0,
		ErrBrokerCannot{"x"}:                        0,
		ErrBrokerRefused{Code: "off", Message: "m"}: 1,
		ErrBrokerBadAnswer{"x"}:                     1,
	} {
		n := 0
		bf := &BrokerFirst{broker: &fakeBrokerAPI{countingEngine: countingEngine{err: err}}, fallback: &countingEngine{}, logger: func(string, error) { n++ }}
		bf.Search(context.Background(), SearchQuery{})
		if n != want {
			t.Fatalf("%v logged %d times, want %d", err, n, want)
		}
	}
}

// A BrokerFirst with no index behind it must leave the client exactly as it is
// without any index: Mail's scripting, no "fallback" note.
func TestClientWithBrokerFirstAndNoIndexBehavesLikeNoIndex(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	row := "META\x1f60\x1f60\x1ffalse\x1e1\x1fHello\x1fa@example.com\x1f2026-11-3-0\x1ffalse\x1fINBOX"
	run := func(ctx context.Context, s string) (string, error) { return row, nil }

	plain := NewClient(&fakeRunner{runFunc: run}, logger)
	want, wantErr := plain.SearchMessages(context.Background(), SearchQuery{Account: "Google"})

	wrapped := NewClient(&fakeRunner{runFunc: run}, logger)
	wrapped.UseIndex(&BrokerFirst{broker: &fakeBrokerAPI{countingEngine: countingEngine{err: ErrBrokerNotRunning}}}, false)
	got, err := wrapped.SearchMessages(context.Background(), SearchQuery{Account: "Google"})
	if (err != nil) != (wantErr != nil) || fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) || got.Fallback {
		t.Fatalf("got %+v %v, want %+v %v", got, err, want, wantErr)
	}
	if wrapped.HasIndex() {
		t.Fatal("HasIndex must stay false with no index and no socket")
	}
	// A search only the index can do still says so.
	if _, err := wrapped.SearchMessages(context.Background(), SearchQuery{To: "x"}); !errors.Is(err, ErrNeedsIndex) {
		t.Fatalf("got %v", err)
	}
	if _, err := wrapped.Thread(context.Background(), "5"); !errors.Is(err, ErrNeedsIndex) {
		t.Fatalf("thread: %v", err)
	}
}

// The whole path: a client with the broker first and the real index engine
// behind it. A refusing broker gives exactly the index engine's answer.
func TestClientWithBrokerRefusingGivesTheIndexAnswer(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	index := NewIndexEngine(buildIndex(t, false), testAccounts)
	q := SearchQuery{SubjectContains: "echeance", Limit: 20}
	want, err := index.Search(context.Background(), q)
	if err != nil || len(want.Messages) == 0 {
		t.Fatalf("index: %+v %v", want, err)
	}
	for _, code := range []string{"not_enforced", "no_access"} {
		f := newFakeBroker(t, func(c net.Conn, line []byte) { c.Write(refusalLine(code, "no", 5)) })
		c := NewClient(&fakeRunner{}, logger)
		c.UseIndex(NewBrokerFirst(f.engine(nil), index, nil), false)
		got, err := c.SearchMessages(context.Background(), q)
		if err != nil || fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
			t.Fatalf("%s: got %+v %v\nwant %+v", code, got, err, want)
		}
		if f.conns.Load() != 1 {
			t.Fatalf("%s: connections = %d", code, f.conns.Load())
		}
	}
	// Every other refusal is the answer: neither the index nor Mail's
	// scripting is asked, with or without an index behind the broker.
	for _, code := range []string{"off", "budget", "unavailable", "bad_request", "internal"} {
		for _, behind := range []*IndexEngine{index, nil} {
			f := newFakeBroker(t, func(c net.Conn, line []byte) { c.Write(refusalLine(code, "no", 5)) })
			var scripts atomic.Int32
			c := NewClient(&fakeRunner{runFunc: func(context.Context, string) (string, error) {
				scripts.Add(1)
				return "", nil
			}}, logger)
			var fb Searcher
			if behind != nil {
				fb = behind
			}
			c.UseIndex(NewBrokerFirst(f.engine(nil), fb, nil), false)
			got, err := c.SearchMessages(context.Background(), q)
			var r ErrBrokerRefused
			if !errors.As(err, &r) || r.Code != code || len(got.Messages) != 0 {
				t.Fatalf("%s (index behind: %v): got %+v %v", code, behind != nil, got, err)
			}
			if r.RetryAfter != 5*time.Second {
				t.Fatalf("%s: RetryAfter = %v", code, r.RetryAfter)
			}
			if scripts.Load() != 0 {
				t.Fatalf("%s: Mail scripting was asked %d times", code, scripts.Load())
			}
			if _, err := c.Thread(context.Background(), "5"); !errors.As(err, &r) || r.Code != code {
				t.Fatalf("%s: thread: %v", code, err)
			}
			if _, err := c.Ref(context.Background(), "5"); !errors.As(err, &r) || r.Code != code {
				t.Fatalf("%s: ref: %v", code, err)
			}
		}
	}
	// A dead socket is the same.
	c := NewClient(&fakeRunner{}, logger)
	c.UseIndex(NewBrokerFirst(NewBrokerEngine("/tmp/xbt-nothing/b.sock", BrokerChannelCLI, testAccounts), index, nil), false)
	got, err := c.SearchMessages(context.Background(), q)
	if err != nil || fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Fatalf("dead socket: %+v %v", got, err)
	}
}
