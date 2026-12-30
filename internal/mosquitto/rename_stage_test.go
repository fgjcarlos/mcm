package mosquitto

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileApplierNamesAFailedPasswdRename(t *testing.T) {
	dir := t.TempDir()
	passwd := filepath.Join(dir, "passwd")
	applier := FileApplier{
		ACLPath:       filepath.Join(dir, "acl"),
		PasswdPath:    passwd,
		ReloadCommand: []string{"true"},
		// A directory in place of the password file makes its rename fail.
		afterReplace: func(int) {
			if err := os.MkdirAll(filepath.Join(passwd, "x"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	}
	err := applier.Apply(context.Background(), ApplyRequest{ACLBody: "acl", PasswdBody: "pw"})
	if err == nil || !strings.HasPrefix(err.Error(), "rename passwd: ") {
		t.Fatalf("Apply() error = %v, want the rename passwd stage", err)
	}
}
