package main

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
)

// Tests never ask the real XCOM gate: this Mac may be enforced, and a test
// must not depend on its switches. Tests that need the gate set their own.
func TestMain(m *testing.M) {
	xcomEnforced = func() bool { return false }
	newGate = func(string) gateChecker { return failGate{} }
	// Nor the real XCOM Broker socket, nor the folder it lives in.
	brokerSocket = func() (string, error) { return "", errors.New("a test reached the real broker socket") }
	brokerHealth = func(context.Context) mail.BrokerStatus { return mail.BrokerStatus{State: mail.BrokerNotInstalled} }
	os.Exit(m.Run())
}

type failGate struct{}

func (failGate) Check(context.Context) error {
	return errors.New("a test reached the real XCOM gate")
}
