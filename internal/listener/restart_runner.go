// Package listener manages Mosquitto listener preview and restart operations.
package listener

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

var (
	// ErrListenerRestartConfigMissing is returned when a restart runner lacks required configuration.
	ErrListenerRestartConfigMissing = errors.New("listener restart runner missing configuration")
	// ErrListenerRestartFailed identifies a failed listener restart during apply.
	ErrListenerRestartFailed = errors.New("listener restart failed")
)

// ListenerRestartRunner restarts the broker service that serves listeners.
type ListenerRestartRunner interface {
	Restart(ctx context.Context, target string) error
}

// ExecutorFunc executes a command represented as a complete argv slice.
type ExecutorFunc func(ctx context.Context, argv []string) error

// DockerComposeRestartRunner restarts a service through Docker Compose.
type DockerComposeRestartRunner struct {
	ComposePath string
	ServiceName string
	ProjectName string
	Executor    ExecutorFunc
}

// Restart invokes docker compose restart for target or the configured service.
func (r DockerComposeRestartRunner) Restart(ctx context.Context, target string) error {
	service := strings.TrimSpace(target)
	if service == "" {
		service = strings.TrimSpace(r.ServiceName)
	}
	if strings.TrimSpace(r.ComposePath) == "" || service == "" {
		return ErrListenerRestartConfigMissing
	}
	project := strings.TrimSpace(r.ProjectName)
	if project == "" {
		project = strings.TrimSpace(os.Getenv("COMPOSE_PROJECT_NAME"))
	}
	if project == "" {
		project = "mcm"
	}
	executor := r.Executor
	if executor == nil {
		executor = execExecutor
	}
	argv := []string{"docker", "compose", "-f", r.ComposePath, "-p", project, "restart", service}
	if err := executor(ctx, argv); err != nil {
		return fmt.Errorf("docker compose restart %s: %w", service, err)
	}
	return nil
}

func execExecutor(ctx context.Context, argv []string) error {
	if len(argv) == 0 {
		return ErrListenerRestartConfigMissing
	}
	return exec.CommandContext(ctx, argv[0], argv[1:]...).Run()
}
