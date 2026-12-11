package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
	"github.com/maximbilan/apple-mail-mcp-go/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const version = "0.13.3"

func main() {
	args := os.Args[1:]
	switch {
	case len(args) > 0 && args[0] == "mcp":
		if err := runServer(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	case len(args) > 0 && (isCLICommand(args[0]) || args[0] == "--json" || args[0] == "--version" || args[0] == "-h" || args[0] == "--help"):
		os.Exit(runCLI(args))
	case len(args) == 0 && isTerminal(os.Stdin):
		// A person typed the bare name: show help instead of waiting for MCP.
		os.Exit(runCLI(nil))
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "index-check":
			if err := runIndexCheck(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, terminalSafe(err.Error()))
				os.Exit(1)
			}
			return
		case "attachment-check":
			if err := runAttachmentCheck(); err != nil {
				fmt.Fprintln(os.Stderr, terminalSafe(err.Error()))
				os.Exit(1)
			}
			return
		case "tools-docs":
			if err := runToolsDocs(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		}
	}

	if err := runServer(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runServer(args []string) error {
	fs := flag.NewFlagSet("apple-mail-mcp", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	defaultReadOnly := parseEnvBool("APPLE_MAIL_MCP_READ_ONLY")
	defaultLogLevel := strings.TrimSpace(os.Getenv("APPLE_MAIL_MCP_LOG_LEVEL"))
	if defaultLogLevel == "" {
		defaultLogLevel = "info"
	}
	readOnly := fs.Bool("read-only", defaultReadOnly, "register only read-side tools")
	writeOnly := fs.Bool("write-only", false, "register only the tools that change something")
	logLevel := fs.String("log-level", defaultLogLevel, "log level: debug|info|warn|error")
	engine := fs.String("search-engine", "auto", "search engine: auto (index, else Mail scripting) | index | mail")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *readOnly && *writeOnly {
		return errors.New("--read-only and --write-only cannot be combined")
	}
	level, err := parseLogLevel(*logLevel)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	server := mcp.NewServer(&mcp.Implementation{Name: "apple-mail-mcp", Version: version}, nil)
	st, err := newSetup(logger, *engine, mail.BrokerChannelMCP)
	if err != nil {
		return err
	}
	tools.Register(server, st.client, tools.RegisterOptions{ReadOnly: *readOnly, WriteOnly: *writeOnly, Logger: logger})
	if !*writeOnly {
		registerHealthTool(server, st)
	}
	mail.StartLinkServer()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil {
		return fmt.Errorf("server run failed: %w", err)
	}
	return nil
}

// setup is the mail client with everything the server and the CLI share.
type setup struct {
	client    *mail.Client
	cache     *mail.AccountCache
	home      string
	cachePath string
	save      mail.SaveFolders
	channel   string
	// enforced is true when XCOM enforces the switches on this Mac: every
	// Mail script then passes the XCOM gate and the index is never read
	// directly.
	enforced bool
	index    *mail.IndexEngine
}

// newSetup builds the client: the index engine when it can be read (with the
// account list cached on disk so a search needs no script call), the
// recipient check, profile, audit log and save folders. channel is the name
// this tool gives the XCOM Broker (mail.apple-cli or mail.apple-mcp).
//
// With the engine on auto the XCOM Broker is asked first and everything below
// stays as it was. An engine named on purpose (index or mail) skips the broker.
//
// When XCOM enforces the switches on this Mac (0.8.3), only auto is
// allowed, the index is never read directly, and every Mail script first asks
// `xcom check <channel>`: a switch that is off stops everything.
func newSetup(logger *slog.Logger, engine, channel string) (*setup, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	enforced := xcomEnforced()
	if enforced && engine != "auto" {
		return nil, fmt.Errorf("--search-engine %s is not allowed on this Mac: XCOM enforces the mail switches, so search goes through XCOM Broker", engine)
	}
	runner := newScriptRunner()
	if mail.NoScriptsOn() {
		// A background job: never drive Mail, so macOS never asks about it.
		runner = mail.NoScriptRunner{}
	}
	if enforced {
		runner = &mail.GatedRunner{Inner: runner, Gate: newGate(channel)}
	}
	client := mail.NewClient(runner, logger)
	cachePath := filepath.Join(home, "Library", "Caches", "apple-mail-mcp", "accounts.json")
	cache := mail.NewAccountCache(cachePath, client.AccountDetails)
	if enforced {
		cache.UseGate(client.Allowed)
	}
	var index *mail.IndexEngine
	switch engine {
	case "mail":
	case "auto", "index":
		if enforced {
			break // the broker is the only reader of the index here
		}
		path, err := mail.FindIndexPath(home)
		switch {
		case err == nil:
			index = mail.NewIndexEngine(path, cache.IDs)
			index.UseAccountRefresh(cache.RefreshIDs)
			client.UseIndex(index, engine == "index")
		case engine == "index":
			return nil, fmt.Errorf("--search-engine index: %w", err)
		default:
			logger.Warn("mail index not readable, using Mail scripting", slog.String("error", err.Error()))
		}
	default:
		return nil, fmt.Errorf("invalid --search-engine %q", engine)
	}
	if engine == "auto" {
		useBroker(client, cache, index, channel, logger)
	}
	allowFile := filepath.Join(home, "Library", "Application Support", "apple-mail-mcp", "allowed-recipients.txt")
	if index != nil {
		client.UseRecipientCheck(index, allowFile)
		client.UseSentLister(index)
	} else {
		client.UseRecipientCheck(nil, allowFile)
	}
	client.UseProfile(mail.NewProfileStore(filepath.Join(home, "Library", "Application Support", "apple-mail-mcp", "profile.json")))
	client.UseAuditFile(filepath.Join(home, "Library", "Logs", "apple-mail-mcp", "actions.log"))
	// Where attachments may be saved is measured from the real home folder,
	// not from $HOME: a caller must not be able to move it.
	save := saveFolders(mail.RealHome())
	client.UseSaveFolders(save)
	return &setup{client: client, cache: cache, home: home, cachePath: cachePath, save: save, channel: channel, enforced: enforced, index: index}, nil
}

// useBroker puts the XCOM Broker in front of the index engine (which may be
// nil). The broker is asked first; on any problem the client does what it did
// before the broker existed. A machine without the broker loses one lstat per
// search.
// brokerSocket says where the broker's socket is. Only a test replaces it.
var brokerSocket = mail.BrokerSocketPath

// newScriptRunner makes what drives Mail by AppleScript in newSetup. Only a
// test replaces it, so that no test ever talks to the real Mail.
var newScriptRunner = func() mail.ScriptRunner { return mail.NewOsaScriptRunnerFromEnv() }

// gateChecker is the XCOM gate: nil means the channel may be used now.
type gateChecker interface{ Check(context.Context) error }

// xcomEnforced and newGate find and ask the XCOM gate. Only tests replace
// them.
var (
	xcomEnforced = mail.XcomEnforced
	newGate      = func(channel string) gateChecker { return mail.NewXcomGate(channel) }
)

// errNotWhileEnforced is what the hidden check commands say on a Mac where
// XCOM enforces the switches: they read the index directly, which only the
// broker may do there (E-9).
var errNotWhileEnforced = errors.New("not available on this Mac: XCOM enforces the mail switches, and only XCOM Broker reads the mail index. Use `apple-mail doctor`")

func useBroker(client *mail.Client, cache *mail.AccountCache, index *mail.IndexEngine, channel string, logger *slog.Logger) {
	sock, err := brokerSocket()
	if err != nil {
		return
	}
	b := mail.NewBrokerEngine(sock, channel, cache.IDs)
	b.UseAccountRefresh(cache.RefreshIDs)
	var fallback mail.Searcher
	if index != nil {
		fallback = index
	}
	client.UseIndex(mail.NewBrokerFirst(b, fallback, func(msg string, err error) {
		logger.Warn(msg, slog.String("error", err.Error()))
	}), false)
}

// runCLI runs one command-line call and returns its exit code.
func runCLI(args []string) int {
	level := slog.Level(100) // silent: the CLI reports errors itself
	if strings.EqualFold(os.Getenv("APPLE_MAIL_MCP_LOG_LEVEL"), "debug") {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	name := filepath.Base(os.Args[0])
	st, err := newSetup(logger, "auto", mail.BrokerChannelCLI)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error: "+err.Error())
		return 1
	}
	c := newCLIFor(st, name, os.Stdout, os.Stderr, os.Stdin, isTerminal(os.Stdout))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return c.run(ctx, args)
}

// newCLIFor is the command line on a real setup. Tests use it with buffers.
func newCLIFor(st *setup, name string, out, errOut io.Writer, in io.Reader, outIsTTY bool) *cli {
	return &cli{
		mail:     st.client,
		accounts: st.cache.List,
		doctor: func(ctx context.Context) doctorReport {
			return runDoctor(ctx, st.home, st.cachePath, st.save, st.channel)
		},
		out:         out,
		errOut:      errOut,
		in:          in,
		outIsTTY:    outIsTTY,
		name:        name,
		downloads:   st.save.Default,
		saveFolders: st.save.Report,
		now:         time.Now,
		batch:       newBatcher(st),
	}
}

// errBatchNeedsXcom is what batch says on a Mac where XCOM does not enforce
// the switches: there the owner has no switch for it, so there are no batches.
var errBatchNeedsXcom = mail.BatchRefusal{Msg: "batch actions are only available on a Mac where XCOM enforces the mail switches. Nothing was done."}

// batchConfirm opens the confirmation window. Only a test replaces it, so
// that no test ever opens a window.
var batchConfirm = mail.OsaBatchConfirm

// newBatcher is the batch engine of this setup. Its gate is the XCOM switch
// of the batch channel; its folder is under the real home folder, so a caller
// cannot move the log or the daily count by changing $HOME.
func newBatcher(st *setup) *mail.Batcher {
	gate := func(context.Context) error { return errBatchNeedsXcom }
	if st.enforced {
		gate = newGate(mail.BatchChannel).Check
	}
	return &mail.Batcher{
		Mail:     st.client,
		Accounts: st.cache.List,
		Gate:     gate,
		Confirm:  func(ctx context.Context, d mail.BatchDialog) (bool, error) { return batchConfirm(ctx, d) },
		Dir:      filepath.Join(mail.RealHome(), "Library", "Application Support", "apple-mail-mcp", "batches"),
		Now:      time.Now,
	}
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// runIndexCheck prints the index's shape and search timings. It never prints
// a subject, a sender or a body, so it is safe to run on someone's mailbox.
func runIndexCheck(args []string) error {
	if xcomEnforced() {
		return errNotWhileEnforced
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path, err := mail.FindIndexPath(home)
	if err != nil {
		return err
	}
	ctx := context.Background()
	var engine *mail.IndexEngine
	engine = mail.NewIndexEngine(path, func(ctx context.Context) (map[string]string, error) {
		return engine.AccountHosts(ctx)
	})
	r, err := engine.Check(ctx)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", path, err)
	}
	safePrintf("recipients columns: %s\nsent folders recognised: %d\n", strings.Join(r.RecipientCols, ","), r.SentFolders)
	safePrintf("index: %s\nmessages: %d\nmailboxes: %d\nopen+count: %s\nsender_addresses table: %v\nmessages columns: %s\naddresses columns: %s\n",
		r.Path, r.Messages, r.Mailboxes, r.OpenAndCount.Round(time.Millisecond), r.SenderTable, strings.Join(r.MessageColumns, ","), strings.Join(r.AddressColumns, ","))
	for _, c := range []struct {
		name string
		q    mail.SearchQuery
	}{
		{"latest 20, all mail", mail.SearchQuery{Limit: 20}},
		{"unread 20", mail.SearchQuery{Limit: 20, UnreadOnly: true}},
		{"subject word, no hits", mail.SearchQuery{Limit: 20, SubjectContains: "zzqqxxnomatch"}},
		{"sender word, no hits", mail.SearchQuery{Limit: 20, SenderContains: "zzqqxxnomatch"}},
	} {
		start := time.Now()
		res, err := engine.Search(ctx, c.q)
		if err != nil {
			safePrintf("%s: ERROR %v\n", c.name, err)
			continue
		}
		blankSender, blankDate := 0, 0
		for _, m := range res.Messages {
			if m.Sender == "" {
				blankSender++
			}
			if m.Date.Year() < 1990 {
				blankDate++
			}
		}
		safePrintf("%s: %d results in %s (blank senders %d, bad dates %d)\n", c.name, len(res.Messages), time.Since(start).Round(time.Millisecond), blankSender, blankDate)
	}
	if len(args) > 0 && args[0] == "--deep" {
		return runDeepCheck(ctx, path)
	}
	return nil
}

// runDeepCheck proves index ids are Mail's ids: it opens messages found in the
// index through Mail's scripting and compares subjects. It prints only counts
// and timings. It needs Automation of Mail for the app running it.
func runDeepCheck(ctx context.Context, path string) error {
	if mail.NoScriptsOn() {
		return mail.ErrNoScripts // it drives Mail by script
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	client := mail.NewClient(mail.NewOsaScriptRunnerFromEnv(), logger)
	engine := mail.NewIndexEngine(path, client.AccountIDs)
	ids, err := client.AccountIDs(ctx)
	if err != nil {
		return fmt.Errorf("read accounts through Mail: %w", err)
	}
	safePrintf("accounts known to Mail: %d\n", len(ids))

	fiveYearsAgo := time.Now().AddDate(-5, 0, 0)
	samples := []struct {
		name string
		q    mail.SearchQuery
	}{
		{"newest", mail.SearchQuery{Limit: 200}},
		{"older than 5 years", mail.SearchQuery{Limit: 200, DateTo: &fiveYearsAgo}},
	}
	for _, s := range samples {
		res, err := engine.Search(ctx, s.q)
		if err != nil {
			safePrintf("%s: search ERROR %v\n", s.name, err)
			continue
		}
		picked := map[string]int{}
		matched, wrong, failed := 0, 0, 0
		var slowest time.Duration
		for _, m := range res.Messages {
			key := m.Account + "/" + m.Mailbox
			if picked[key] >= 2 || len(picked) > 12 {
				continue
			}
			picked[key]++
			start := time.Now()
			got, err := client.GetMessage(ctx, m.ID, false)
			took := time.Since(start)
			if took > slowest {
				slowest = took
			}
			switch {
			case err != nil:
				failed++
				safePrintf("  open failed in folder #%d after %s: %s\n", len(picked), took.Round(time.Millisecond), firstWords(err.Error()))
			case sameSubject(got.Subject, m.Subject):
				matched++
			default:
				wrong++
			}
		}
		safePrintf("%s: %d folders sampled, %d matched, %d different, %d failed, slowest open %s\n", s.name, len(picked), matched, wrong, failed, slowest.Round(time.Millisecond))
	}

	res, err := engine.Search(ctx, mail.SearchQuery{Limit: 1})
	if err == nil && len(res.Messages) == 1 {
		needle := res.Messages[0].Sender
		if i := strings.Index(needle, "<"); i >= 0 {
			needle = strings.TrimRight(needle[i+1:], ">")
		}
		start := time.Now()
		hits, err := engine.Search(ctx, mail.SearchQuery{Limit: 5, SenderContains: needle})
		if err != nil {
			return err
		}
		safePrintf("sender search with a real address: %d results in %s\n", len(hits.Messages), time.Since(start).Round(time.Millisecond))
	}
	return nil
}

// runAttachmentCheck reads the attachments of a few recent emails through the
// same path as read_attachment. It prints only kinds, sizes, counts and
// timings: never a file name, a sender, a subject or any text. It needs
// Automation of Mail for the app running it.
func runAttachmentCheck() error {
	if xcomEnforced() {
		return errNotWhileEnforced
	}
	if mail.NoScriptsOn() {
		return mail.ErrNoScripts // it drives Mail by script
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	client := mail.NewClient(mail.NewOsaScriptRunnerFromEnv(), logger)
	if path, err := mail.FindIndexPath(home); err == nil {
		client.UseIndex(mail.NewIndexEngine(path, client.AccountIDs), false)
	}
	ctx := context.Background()
	res, err := client.SearchMessages(ctx, mail.SearchQuery{Limit: 60})
	if err != nil {
		return fmt.Errorf("search: %w", err)
	}
	safePrintf("search engine: %s, messages looked at: %d\n", res.Engine, len(res.Messages))
	emails, listed, read, unreadable, failed := 0, 0, 0, 0, 0
	for i, m := range res.Messages {
		if emails >= 8 {
			break
		}
		msg, err := client.GetMessage(ctx, m.ID, false)
		if err != nil {
			safePrintf("message %d: open failed: %s\n", i+1, firstWords(err.Error()))
			continue
		}
		if len(msg.Attachments) == 0 {
			continue
		}
		emails++
		listed += len(msg.Attachments)
		for j, a := range msg.Attachments {
			if j >= 3 {
				break
			}
			start := time.Now()
			t, err := client.ReadAttachment(ctx, m.ID, a.Number, 0)
			took := time.Since(start).Round(time.Millisecond)
			switch {
			case err != nil:
				failed++
				safePrintf("email %d attachment %d (%s, %d KB): FAILED in %s: %s\n", emails, a.Number, a.Type, a.Size/1024, took, firstWords(err.Error()))
			case t.Unreadable != "":
				unreadable++
				safePrintf("email %d attachment %d (%s, %d KB): no text (%s), %d pages, in %s\n", emails, a.Number, a.Type, a.Size/1024, t.Unreadable, t.Pages, took)
			default:
				read++
				safePrintf("email %d attachment %d (%s, %d KB): %s, %d pages, %d characters in %s\n", emails, a.Number, a.Type, a.Size/1024, t.Kind, t.Pages, t.TotalChars, took)
			}
		}
	}
	safePrintf("emails with attachments: %d, attachments listed: %d, read: %d, no text: %d, failed: %d\n", emails, listed, read, unreadable, failed)
	return nil
}

// safePrintf prints a line of the hidden check commands through the same
// terminal filter as the CLI: a folder type or an error from Mail may carry
// control characters (E-9).
func safePrintf(format string, a ...any) {
	fmt.Fprint(os.Stdout, terminalSafe(fmt.Sprintf(format, a...)))
}

func sameSubject(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a == b || strings.HasSuffix(a, b) || strings.HasSuffix(b, a)
}

// firstWords keeps an error short and free of any script text.
func firstWords(s string) string {
	if i := strings.LastIndex(s, "execution error:"); i >= 0 {
		s = s[i:]
	}
	if len(s) > 90 {
		s = s[:90]
	}
	return s
}

func runToolsDocs(args []string) error {
	fs := flag.NewFlagSet("apple-mail-mcp tools-docs", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	readOnly := fs.Bool("read-only", false, "generate docs for read-only mode")
	writeOnly := fs.Bool("write-only", false, "generate docs for write-only mode")
	if err := fs.Parse(args); err != nil {
		return err
	}

	fmt.Println("| Name | Params | Description |")
	fmt.Println("|---|---|---|")
	for _, d := range tools.ToolDocs(*readOnly, *writeOnly) {
		fmt.Printf("| %s | %s | %s |\n", d.Name, strings.ReplaceAll(d.Params, "|", "\\|"), strings.ReplaceAll(d.Description, "|", "\\|"))
	}
	return nil
}

func parseLogLevel(raw string) (slog.Leveler, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return nil, fmt.Errorf("invalid --log-level %q", raw)
	}
}

func parseEnvBool(name string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}
