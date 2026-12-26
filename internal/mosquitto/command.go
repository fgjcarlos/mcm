package mosquitto

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// CommandRunner abstracts command execution for testability.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner is the production CommandRunner that calls the real OS exec.
type ExecRunner struct{}

// Run executes name with args under ctx and returns combined stdout+stderr.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// maxCommandOutput bounds the command output an error carries.
const maxCommandOutput = 500

// CommandError describes a failed operator-configured command together with
// what it printed: "exit status 1" alone does not say what to fix.
func CommandError(kind, name string, output []byte, err error) error {
	text := strings.TrimSpace(string(output))
	if len(text) > maxCommandOutput {
		text = "..." + text[len(text)-maxCommandOutput:]
	}
	if text == "" {
		return fmt.Errorf("%s command %q: %w", kind, name, err)
	}
	return fmt.Errorf("%s command %q: %w: %s", kind, name, err, text)
}
