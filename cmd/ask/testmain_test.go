package main

import (
	"os/exec"
	"testing"

	"github.com/Cidan/ask/internal/testhome"
)

func TestMain(m *testing.M) {
	notifyLookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	notifyRun = func(string, ...string) error { return nil }
	testhome.Main(m, testhome.NoClaude()...)
}
