package main

import (
	"context"
	"errors"
	"os"

	"github.com/maximbilan/apple-mail-mcp-go/internal/health"
	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type assistantStatusInput struct{}

type assistantStatusOutput struct {
	Connection   health.Result   `json:"connection"`           // the last background check of the AI connection
	Versions     health.Versions `json:"versions,omitempty"`   // installed versions of the apps the assistant needs
	MailAccess   string          `json:"mail_access"`          // "ok", or what is wrong with reading mail
	MailFixes    []string        `json:"mail_fixes,omitempty"` // what the user can do about it, step by step
	BackgroundOn bool            `json:"background_check_on"`  // whether the self-repair job is installed
	SayToUser    string          `json:"say_to_user"`          // the plain sentence to give the user
}

const assistantStatusDescription = "Say why the assistant or email is not working. Call it whenever a mail tool fails, or the user says something is broken, slow or not answering. Then tell the user the cause in plain words and the one thing to do, using say_to_user and mail_fixes. Never answer with only \"connection error\". It reads settings and status only, never email."

// registerHealthTool adds the status tool to the read-side server.
func registerHealthTool(server *mcp.Server, st *setup) {
	mcp.AddTool(server, &mcp.Tool{Name: "assistant_status", Description: assistantStatusDescription},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ assistantStatusInput) (*mcp.CallToolResult, assistantStatusOutput, error) {
			paths := health.DefaultPaths(st.home)
			cfg, _ := health.LoadConfig(st.home, paths.Config)
			state := health.LoadState(paths.State)
			_, err := os.Stat(agentPlistPath(st.home))
			d := runDoctor(ctx, st.home, st.cachePath, st.save, st.channel)
			return nil, statusOutput(cfg, state, err == nil, d.Fixes, st.client.Allowed(ctx)), nil
		})
}

// statusOutput builds what assistant_status returns. Everything the model
// reads from health.json goes through Result.ForModel: a known cause and
// our own message, never stored text.
func statusOutput(cfg health.Config, state health.State, backgroundOn bool, fixes []string, gateErr error) assistantStatusOutput {
	out := assistantStatusOutput{Connection: state.Last.ForModel(cfg.Language, cfg.Support), Versions: state.Versions, BackgroundOn: backgroundOn}
	out.MailFixes = fixes
	out.MailAccess = "ok"
	if len(fixes) > 0 {
		out.MailAccess = "needs a fix"
	}
	applyGate(&out, gateErr)
	switch {
	case len(out.MailFixes) > 0:
		out.SayToUser = out.MailFixes[0]
	case state.Last.CheckedAt.IsZero():
		out.SayToUser = health.Message(cfg.Language, health.CauseOK, false, cfg.Support)
	default:
		// The model is answering this call, so the connection works
		// now even if the last background check found a problem.
		out.SayToUser = health.Message(cfg.Language, health.CauseOK, !state.Last.OK, cfg.Support)
	}
	return out
}

// Fix lines for an XCOM gate that says no. Email access is the owner's
// switch: the assistant tells the user and never looks for another way.
const (
	gateOffFix     = "Email access is switched off in XCOM. Turn it on in XCOM to use the mail assistant again."
	gateRefusedFix = "XCOM did not allow email access just now. Open XCOM and check the email switch. If it is on, call your support contact."
)

// applyGate puts the gate's answer first: when XCOM refuses, nothing else
// about mail access matters (G-10, Security's 0.8.3 verdict).
func applyGate(out *assistantStatusOutput, err error) {
	if err == nil || !mail.IsGateError(err) {
		return
	}
	fix := gateRefusedFix
	var off mail.ErrSwitchedOff
	if errors.As(err, &off) {
		fix = gateOffFix
	}
	out.MailAccess = "switched off in XCOM"
	if !errors.As(err, &off) {
		out.MailAccess = "refused by XCOM"
	}
	out.MailFixes = append([]string{fix}, out.MailFixes...)
}
