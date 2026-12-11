package mail

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// batchDialogWait is how long the confirmation window stays open. When it
// closes by itself the answer is no. Two minutes, so that the window and the
// batch after it fit in one tool call of an AI app (Jan allows 300 s).
const batchDialogWait = 2 * time.Minute

// OsaBatchConfirm opens the confirmation window on this Mac and says whether
// the owner pressed the action button. Cancel, Return, Escape, a closed
// window, no screen to show it on, and two minutes without an answer are all
// a no. It is not a Mail script: it runs without the Mail app.
func OsaBatchConfirm(ctx context.Context, d BatchDialog) (bool, error) {
	if d.Button == "" || strings.EqualFold(d.Button, "Cancel") || hasAnyControl(d.Button) || hasAnyControl(d.Title) {
		return false, errors.New("the confirmation window has no usable button")
	}
	script := fmt.Sprintf(`set dlgText to %s
set btn to %s
try
	tell current application to activate
end try
set r to display dialog dlgText with title %s buttons {"Cancel", btn} default button "Cancel" cancel button "Cancel" with icon caution giving up after %d
if (gave up of r) then return "no"
if (button returned of r) is btn then return "confirmed"
return "no"`, quoteASMultiline(d.Text), quoteAS(d.Button), quoteAS(d.Title), int(batchDialogWait.Seconds()))
	ctx, cancel := context.WithTimeout(ctx, batchDialogWait+30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && strings.Contains(string(exit.Stderr), "-128") {
			return false, nil // the owner pressed Cancel
		}
		return false, errors.New("osascript could not show it")
	}
	return strings.TrimSpace(string(out)) == "confirmed", nil
}
