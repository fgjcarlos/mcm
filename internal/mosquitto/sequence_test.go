package mosquitto

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
)

func TestWriteThenActivate(t *testing.T) {
	writeErr := errors.New("write failed")
	activateErr := errors.New("reload failed")
	restoreErr := errors.New("restore failed")

	for name, tt := range map[string]struct {
		write, activate, restore error
		wantCalls                []string
		wantErrs                 []error
	}{
		"success":                {wantCalls: []string{"write", "activate"}},
		"write failure":          {write: writeErr, wantCalls: []string{"write", "restore"}, wantErrs: []error{writeErr}},
		"activate failure":       {activate: activateErr, wantCalls: []string{"write", "activate", "restore"}, wantErrs: []error{activateErr}},
		"write, failing restore": {write: writeErr, restore: restoreErr, wantCalls: []string{"write", "restore"}, wantErrs: []error{writeErr, restoreErr}},
		"activate, failing restore": {
			activate: activateErr, restore: restoreErr,
			wantCalls: []string{"write", "activate", "restore"}, wantErrs: []error{activateErr, restoreErr},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var calls []string
			step := func(label string, err error) func() error {
				return func() error {
					calls = append(calls, label)
					return err
				}
			}
			err := WriteThenActivate(step("write", tt.write), step("activate", tt.activate), func(cause error) error {
				calls = append(calls, "restore")
				if tt.restore != nil {
					return fmt.Errorf("%w: %w", cause, tt.restore)
				}
				return cause
			})
			if !reflect.DeepEqual(calls, tt.wantCalls) {
				t.Errorf("calls = %v, want %v", calls, tt.wantCalls)
			}
			if len(tt.wantErrs) == 0 && err != nil {
				t.Errorf("error = %v, want nil", err)
			}
			for _, want := range tt.wantErrs {
				if !errors.Is(err, want) {
					t.Errorf("error = %v, want %v", err, want)
				}
			}
		})
	}
}
