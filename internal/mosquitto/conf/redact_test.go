package conf

import (
	"strings"
	"testing"
)

func TestRedactSecrets(t *testing.T) {
	t.Parallel()
	body := strings.Join([]string{
		"@@ -1,9 +1,9 @@",
		" remote_password hunter1",
		"-    local_password hunter2",
		"+bridge_psk hunter3",
		"\tplugin_opt_db_password hunter4 with spaces",
		"# remote_password hunter5",
		"# password rules are in the wiki",
		"password_file /mosquitto/config/passwd",
		" address broker:1883",
	}, "\n")
	want := strings.Join([]string{
		"@@ -1,9 +1,9 @@",
		" remote_password ********",
		"-    local_password ********",
		"+bridge_psk ********",
		"\tplugin_opt_db_password ********",
		"# remote_password ********",
		"# password rules are in the wiki",
		"password_file /mosquitto/config/passwd",
		" address broker:1883",
	}, "\n")
	if got := RedactSecrets(body); got != want {
		t.Errorf("RedactSecrets =\n%s\nwant\n%s", got, want)
	}
}
