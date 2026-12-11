package mail

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// F5: a check that could not be made is not a "no". When Mail did
// not answer for the own addresses, or the lookup of sent mail failed, an
// address that is not known is refused with that reason, never with the
// definite "not someone the user has written to before". Never let the draft
// through on a failed check.

type errRecipients struct{ err error }

func (e errRecipients) KnownRecipient(context.Context, string) (bool, error) { return false, e.err }

func recipientClient(ownFails bool, checker RecipientChecker) (*Client, *int) {
	created := 0
	c := newTestClient(func(ctx context.Context, s string) (string, error) {
		switch {
		case strings.Contains(s, "email addresses of acc"):
			if ownFails {
				return "", &ExecError{ExitCode: 1, Stderr: "Mail got an error: Application isn't running. (-600)"}
			}
			return "me@example.com", nil
		case strings.Contains(s, "make new outgoing message"):
			created++
			return "9", nil
		}
		return "", nil
	})
	c.UseRecipientCheck(checker, "")
	return c, &created
}

const (
	notWritten = "is not someone the user has written to before"
)

func TestRecipientCheckFailedIsNotANo(t *testing.T) {
	draft := func(c *Client, to string) error {
		_, err := c.CreateDraft(context.Background(), ComposeInput{To: []string{to}, Subject: "s", Body: "b"})
		return err
	}
	// The own-address script fails and the lookup says no: the new wording.
	c, created := recipientClient(true, fakeRecipients{})
	err := draft(c, "me@example.com")
	if err == nil || !strings.Contains(err.Error(), "nothing was saved: Mail did not answer when asked whether me@example.com is someone the user has written to. Try again in a moment") || strings.Contains(err.Error(), notWritten) || *created != 0 {
		t.Fatalf("script fails, lookup says no: %v (created %d)", err, *created)
	}
	// Both checks worked and the address is not known: the wording is what it was.
	c, created = recipientClient(false, fakeRecipients{})
	err = draft(c, "stranger@example.net")
	if err == nil || !strings.Contains(err.Error(), "nothing was saved: stranger@example.net "+notWritten) || *created != 0 {
		t.Fatalf("both worked: %v", err)
	}
	// The own-address script works: the user's own address passes.
	c, created = recipientClient(false, fakeRecipients{})
	if err := draft(c, "me@example.com"); err != nil || *created != 1 {
		t.Fatalf("own address: %v", err)
	}
	// The script fails and the lookup says yes: it still saves.
	c, created = recipientClient(true, fakeRecipients{"ivan@example.com": true})
	if err := draft(c, "ivan@example.com"); err != nil || *created != 1 {
		t.Fatalf("script fails, lookup says yes: %v (created %d)", err, *created)
	}
	// The lookup returns an error: the new wording, even when the script worked.
	c, created = recipientClient(false, errRecipients{errors.New("index locked")})
	err = draft(c, "ivan@example.com")
	if err == nil || !strings.Contains(err.Error(), "Mail did not answer when asked whether ivan@example.com") || strings.Contains(err.Error(), notWritten) || *created != 0 {
		t.Fatalf("lookup error: %v", err)
	}
	// Both failed.
	c, created = recipientClient(true, errRecipients{errors.New("index locked")})
	if err := draft(c, "ivan@example.com"); err == nil || !strings.Contains(err.Error(), "Mail did not answer") || *created != 0 {
		t.Fatalf("both failed: %v", err)
	}
	// With no checker at all and a failed script: still a refusal, and the reason is the failed check.
	c, created = recipientClient(true, nil)
	if err := draft(c, "ivan@example.com"); err == nil || *created != 0 {
		t.Fatalf("no checker: %v", err)
	}
	// A switch that is off is said as such, not as a recipient problem.
	c = NewClient(&GatedRunner{Inner: &countRunner{}, Gate: stubGate{ErrSwitchedOff{Channel: "c"}}}, nil)
	c.waitBudget = 0
	c.UseRecipientCheck(fakeRecipients{}, "")
	if err := draft(c, "ivan@example.com"); !IsGateError(err) {
		t.Fatalf("gate off: %v", err)
	}
	// A reply or a cc goes through the same check.
	c, created = recipientClient(true, fakeRecipients{})
	_, err = c.CreateDraft(context.Background(), ComposeInput{To: []string{"me@example.com"}, CC: []string{"x@example.com"}, Subject: "s", Body: "b"})
	if err == nil || !strings.Contains(err.Error(), "Mail did not answer") || *created != 0 {
		t.Fatalf("cc: %v", err)
	}
}
