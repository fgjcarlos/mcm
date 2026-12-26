// Command gen-env-table renders internal/config.EnvBindingsMarkdown() to
// docs/environment.md so the docs can be regenerated from the
// canonical table. Run with `go run ./scripts/gen-env-table`.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fgjcarlos/mcm/internal/config"
)

const header = `# MCM environment variable reference

<!-- Generated from internal/config/env_bindings.go. Do not edit by hand:
     change the table there and run "task docs:gen". -->

MCM reads its configuration from these variables. An empty variable counts as
unset. A malformed value, or an unknown ` + "`MCM_*`" + ` name, stops MCM at startup
with an error that names the variable.

` + "`MCM_CONFIG_FILE`" + ` points at an optional YAML file with the same options, under
the YAML path of each row. MCM reads the file first and the variables override
it. A path that does not exist is an error.

These options never had an effect and were removed. MCM still starts when one
is set, and logs a warning: ` + "`MCM_AUTH_LOGIN_LOCKOUT_COOLDOWN`, `MCM_ALERTING_COOLDOWN`,\n`MCM_MOSQUITTO_DATA_DIR`, `MCM_MOSQUITTO_DEPLOY_WORKDIR`" + `.

The variables that only the Compose files and the broker container read, such
as ` + "`MCM_IMAGE`" + ` or ` + "`MCM_BROKER_LOG_MAX_BYTES`" + `, are in the comments of
[docker-compose.prod.yml](../docker-compose.prod.yml) and in the
[production guide](./production.md).

`

func main() {
	root, err := findRepoRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	dst := filepath.Join(root, "docs", "environment.md")

	var b strings.Builder
	b.WriteString(header)
	b.WriteString(config.EnvBindingsMarkdown())
	if err := os.WriteFile(dst, []byte(b.String()), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("wrote %s\n", dst)
}

func findRepoRoot() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := cwd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found from %s", cwd)
		}
		dir = parent
	}
}
