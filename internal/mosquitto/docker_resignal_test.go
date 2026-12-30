package mosquitto

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

type cancellingRunner struct {
	cancel context.CancelFunc
	errs   []error
}

func (r *cancellingRunner) Run(ctx context.Context, _ string, _ ...string) ([]byte, error) {
	r.errs = append(r.errs, ctx.Err())
	if len(r.errs) == 1 {
		r.cancel()
		return nil, errors.New("reload failed")
	}
	return nil, nil
}

func TestDockerApplierResignalsAfterTheRequestIsCancelled(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := &cancellingRunner{cancel: cancel}
	applier := DockerApplier{
		ACLPath:       filepath.Join(dir, "acl"),
		PasswdPath:    filepath.Join(dir, "passwd"),
		ContainerName: "broker",
		Runner:        runner,
	}
	err := applier.Apply(ctx, ApplyRequest{ACLBody: "acl", PasswdBody: "pw"})
	if !errors.Is(err, ErrApplyRestored) || len(runner.errs) != 2 || runner.errs[1] != nil {
		t.Fatalf("Apply() error = %v, signal context errors = %v", err, runner.errs)
	}
}
