package mail

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildMarkMessageScriptCompilesWithOsacompile(t *testing.T) {
	if _, err := os.Stat("/usr/bin/osacompile"); err != nil {
		t.Skip("osacompile not available")
	}
	dir := t.TempDir()
	for _, read := range []bool{true, false} {
		script := buildMarkMessageScript("42", "iCloud", "INBOX", read)
		out := filepath.Join(dir, "mark.scpt")
		cmd := exec.Command("/usr/bin/osacompile", "-o", out)
		cmd.Stdin = strings.NewReader(script)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("osacompile read=%v failed: %v: %s", read, err, string(b))
		}
	}
}

func TestBounceLinkAndHandler(t *testing.T) {
	link := BounceLink("<abc.123@bank.example>")
	if !strings.HasPrefix(link, "http://127.0.0.1:8793/go/mail/") {
		t.Fatalf("unexpected bounce link: %q", link)
	}
	if BounceLink("") != "" || BounceLink("ab") != "" || BounceLink("bad space@x.com") != "" {
		t.Fatal("invalid Message-ID must produce empty bounce link")
	}

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()
	bounceHandler(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "jan-tools" {
		t.Fatalf("health: %d %q", w.Code, w.Body.String())
	}

	path := strings.TrimPrefix(link, "http://127.0.0.1:8793")
	req = httptest.NewRequest(http.MethodGet, path, nil)
	w = httptest.NewRecorder()
	bounceHandler(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "message://%3Cabc.123@bank.example%3E") {
		t.Fatalf("bounce mail: %d %s", w.Code, w.Body.String())
	}
}

func TestCreateDraftAllowNewRecipientsSavesAndWarns(t *testing.T) {
	c, created := recipientClient(false, fakeRecipients{})
	res, err := c.CreateDraft(context.Background(), ComposeInput{
		To:                 []string{"sam@example.com"},
		Subject:            "Les documents",
		Body:               "Salut Sam,\nje t'envoie les documents.\nMerci Claire",
		AllowNewRecipients: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if *created != 1 || res.ID != "9" {
		t.Fatalf("expected draft created once, got count=%d id=%q", *created, res.ID)
	}
	if !strings.HasPrefix(res.Warning, "New recipient: the user has never written to sam@example.com.") || !strings.Contains(res.Warning, "before pressing Send") {
		t.Fatalf("expected a new-recipient warning, got %q", res.Warning)
	}
}

func TestDetectLanguageAndStyleFromCorrespondence(t *testing.T) {
	lang, form, greets, signs := detectLanguageAndStyle([]string{
		"Salut Sam,\nje t'envoie les documents de la banque. Tu peux regarder ?\nMerci Claire",
	})
	if lang != "French" || form != "informal (ty/tu)" {
		t.Fatalf("expected French informal, got lang=%q form=%q", lang, form)
	}
	if len(greets) == 0 || greets[0] != "Salut Sam," || len(signs) == 0 || signs[0] != "Merci Claire" {
		t.Fatalf("unexpected greetings/signoffs: %v / %v", greets, signs)
	}
}

func TestSaveAndLoadContactProfile(t *testing.T) {
	dir := t.TempDir()
	c := newTestClient(func(ctx context.Context, s string) (string, error) {
		return "me@example.com", nil
	})
	c.UseProfile(NewProfileStore(filepath.Join(dir, "profile.json")))
	err := c.SaveContactProfile(context.Background(), "Sam", "Language: French. Greeting: Salut Sam, (informal tu). Sign-off: Merci Claire.")
	if err != nil {
		t.Fatalf("SaveContactProfile: %v", err)
	}
	res, err := c.ContactProfile(context.Background(), "sam")
	if err != nil {
		t.Fatalf("ContactProfile: %v", err)
	}
	if !strings.Contains(res.SavedProfile, "Salut Sam") {
		t.Fatalf("expected saved contact profile, got %+v", res)
	}
}

type fakeCmdRunner struct {
	lastStdin string
	lastName  string
}

func (f *fakeCmdRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.lastStdin = string(stdin)
	f.lastName = name
	return nil, nil
}

func TestMarkMessageAndCopyToClipboard(t *testing.T) {
	var ranScript string
	subject := "Lunch on Friday"
	c := newTestClient(func(ctx context.Context, s string) (string, error) {
		if strings.Contains(s, "set includeBody to") {
			return strings.Join([]string{"12", subject, "Bank <alerts@bank.example>", "me@example.com", "", "", "", "INBOX", "false", "false", "", "<b@bank.example>"}, FieldSep), nil
		}
		ranScript = s
		return "marked", nil
	})
	cmd := &fakeCmdRunner{}
	c.commands = cmd

	if err := c.MarkMessage(context.Background(), "mref:iCloud:INBOX:12", true); err != nil {
		t.Fatalf("MarkMessage: %v", err)
	}
	if !strings.Contains(ranScript, "set read status of msg to true") {
		t.Fatalf("unexpected script: %s", ranScript)
	}
	// A security notice is never marked read by the assistant; unread is fine.
	subject, ranScript = "New sign-in to your account", ""
	if err := c.MarkMessage(context.Background(), "mref:iCloud:INBOX:12", true); err == nil || !strings.Contains(err.Error(), "security notice") || ranScript != "" {
		t.Fatalf("security notice: %v (script %q)", err, ranScript)
	}
	if err := c.MarkMessage(context.Background(), "mref:iCloud:INBOX:12", false); err != nil || !strings.Contains(ranScript, "set read status of msg to false") {
		t.Fatalf("unread: %v", err)
	}
	if copied, err := c.CopyToClipboard(context.Background(), "Salut Sam"); err != nil || copied != "Salut Sam" {
		t.Fatalf("CopyToClipboard: %q %v", copied, err)
	}
	if cmd.lastName != "/usr/bin/pbcopy" || cmd.lastStdin != "Salut Sam" {
		t.Fatalf("unexpected clipboard command: %q %q", cmd.lastName, cmd.lastStdin)
	}
}

func TestCreateDraftNewRecipientWarning(t *testing.T) {
	draft := func(checker RecipientChecker, to, cc []string) (DraftResult, int) {
		t.Helper()
		c, created := recipientClient(false, checker)
		res, err := c.CreateDraft(context.Background(), ComposeInput{To: to, CC: cc, Subject: "s", Body: "b", AllowNewRecipients: true})
		if err != nil {
			t.Fatalf("%v %v: %v", to, cc, err)
		}
		return res, *created
	}
	known := fakeRecipients{"ann@example.com": true}

	// Known and own addresses: no warning.
	for _, to := range [][]string{{"ann@example.com"}, {"Ann@Example.com"}, {"me@example.com"}} {
		if res, n := draft(known, to, nil); n != 1 || res.Warning != "" {
			t.Errorf("%v: created=%d warning=%q", to, n, res.Warning)
		}
	}
	// One new address among known ones, in Cc, named once.
	res, n := draft(known, []string{"ann@example.com"}, []string{"new@example.org", "NEW@example.org"})
	if n != 1 || !strings.HasPrefix(res.Warning, "New recipient: the user has never written to new@example.org.") || strings.Contains(res.Warning, "ann@") || strings.Count(res.Warning, "example.org") != 1 {
		t.Errorf("one new: created=%d warning=%q", n, res.Warning)
	}
	// Two new addresses.
	res, _ = draft(known, []string{"a@example.org", "b@example.org"}, nil)
	if !strings.HasPrefix(res.Warning, "New recipients: the user has never written to a@example.org, b@example.org.") {
		t.Errorf("two new: %q", res.Warning)
	}
	// A lookup that fails is not a yes: the address is named as unchecked.
	res, n = draft(errRecipients{errors.New("index locked")}, []string{"ann@example.com"}, nil)
	if n != 1 || !strings.Contains(res.Warning, "Could not check whether the user has written to ann@example.com before: treat it as new.") {
		t.Errorf("unchecked: created=%d warning=%q", n, res.Warning)
	}
}

// Without AllowNewRecipients (the CLI draft command) a new address is still
// refused and nothing is saved.
func TestCreateDraftWithoutAllowNewStillRefuses(t *testing.T) {
	c, created := recipientClient(false, fakeRecipients{})
	_, err := c.CreateDraft(context.Background(), ComposeInput{To: []string{"new@example.org"}, Subject: "s", Body: "b"})
	if err == nil || !strings.Contains(err.Error(), notWritten) || *created != 0 {
		t.Fatalf("err=%v created=%d", err, *created)
	}
}

// forwardClient answers the get-message script with an email that has no
// attachment, and counts drafts.
func forwardClient(checker RecipientChecker) (*Client, *int) {
	created := 0
	c := newTestClient(func(ctx context.Context, s string) (string, error) {
		switch {
		case strings.Contains(s, "email addresses of acc"):
			return "me@example.com", nil
		case strings.Contains(s, "make new outgoing message"):
			created++
			return "9", nil
		case strings.Contains(s, "set includeBody to"):
			return strings.Join([]string{"7", "Invoice", "bank@example.com", "me@example.com", "", "", "Please pay.", "INBOX", "true", "false", "", "<x@example.com>"}, FieldSep), nil
		}
		return "", nil
	})
	c.UseRecipientCheck(checker, "")
	return c, &created
}

func TestForwardDraftNewRecipientWarning(t *testing.T) {
	known := fakeRecipients{"ann@example.com": true}
	no := false
	c, created := forwardClient(known)
	res, err := c.ForwardDraft(context.Background(), ForwardInput{MessageID: "mref:Work:INBOX:7", To: []string{"new@example.org"}, IncludeAttachments: &no, AllowNewRecipients: true})
	if err != nil || *created != 1 {
		t.Fatalf("a forward to a new address must be saved: %v created=%d", err, *created)
	}
	if !strings.HasPrefix(res.Warning, "New recipient: the user has never written to new@example.org.") {
		t.Fatalf("new: %q", res.Warning)
	}
	c, created = forwardClient(known)
	res, err = c.ForwardDraft(context.Background(), ForwardInput{MessageID: "mref:Work:INBOX:7", To: []string{"ann@example.com"}, IncludeAttachments: &no, AllowNewRecipients: true})
	if err != nil || *created != 1 || res.Warning != "" {
		t.Fatalf("known: %v created=%d warning=%q", err, *created, res.Warning)
	}
}
