package listener

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fgjcarlos/mcm/internal/mosquitto/listeners"
	"github.com/fgjcarlos/mcm/internal/storage"
)

type inMemoryListenerStore struct {
	mu     sync.Mutex
	rows   []storage.ListenerSpecRow
	err    error
	events *[]string
}

func newInMemoryListenerStore(rows []storage.ListenerSpecRow) *inMemoryListenerStore {
	return &inMemoryListenerStore{rows: append([]storage.ListenerSpecRow(nil), rows...)}
}

func (s *inMemoryListenerStore) ListListenerSpecs(context.Context) ([]storage.ListenerSpecRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]storage.ListenerSpecRow(nil), s.rows...), nil
}

func (s *inMemoryListenerStore) ReplaceAllListenerSpecs(_ context.Context, rows []storage.ListenerSpecRow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.events != nil {
		*s.events = append(*s.events, "persist")
	}
	if s.err != nil {
		return s.err
	}
	s.rows = append([]storage.ListenerSpecRow(nil), rows...)
	return nil
}

type fakeComposeReader struct {
	configured bool
	disabled   bool
	ports      []int
	err        error
}

func (r fakeComposeReader) IsConfigured() bool { return r.configured }
func (r fakeComposeReader) Disabled() bool     { return r.disabled }
func (r fakeComposeReader) HostPorts(context.Context) ([]int, error) {
	return append([]int(nil), r.ports...), r.err
}

func listenerSpec(id string, port int) listeners.ListenerSpec {
	return listeners.ListenerSpec{ID: id, Port: port, Bind: "0.0.0.0", Protocols: []listeners.Protocol{listeners.ProtocolMQTT}}
}

func listenerRow(id string, port int) storage.ListenerSpecRow {
	return storage.ListenerSpecRow{ID: id, Port: port, Bind: "0.0.0.0", Protocols: []string{"mqtt"}}
}

func newTestService(store *inMemoryListenerStore, opts ...ListenerServiceOption) *ListenerService {
	opts = append([]ListenerServiceOption{WithListenerConfWriter(&fakeConfWriter{})}, opts...)
	return NewListenerService(store, nil, okRestartRunner{}, nil, opts...)
}

// okRestartRunner is a broker restart that always succeeds.
type okRestartRunner struct{}

func (okRestartRunner) Restart(context.Context, string) error { return nil }

func TestListenerService_ComposeAllHostPorts_Disabled(t *testing.T) {
	svc := NewListenerService(nil, fakeComposeReader{configured: true, disabled: true, ports: []int{1883}}, okRestartRunner{}, nil)

	ports, err := svc.ComposeAllHostPorts(context.Background())
	if err != nil {
		t.Fatalf("ComposeAllHostPorts() error = %v", err)
	}
	if ports != nil {
		t.Fatalf("ComposeAllHostPorts() = %v, want nil", ports)
	}
}

func TestListenerService_ComposeAllHostPorts_Sorted(t *testing.T) {
	svc := NewListenerService(nil, fakeComposeReader{configured: true, ports: []int{8883, 1883, 8083}}, okRestartRunner{}, nil)

	ports, err := svc.ComposeAllHostPorts(context.Background())
	if err != nil {
		t.Fatalf("ComposeAllHostPorts() error = %v", err)
	}
	want := []int{1883, 8083, 8883}
	if !reflect.DeepEqual(ports, want) {
		t.Fatalf("ComposeAllHostPorts() = %v, want %v", ports, want)
	}
}

func TestListenerService_Preview_NoDriftSameList(t *testing.T) {
	svc := newTestService(newInMemoryListenerStore([]storage.ListenerSpecRow{listenerRow("one", 1883)}), WithListenerRevisionID(func() (string, error) { return "one", nil }))
	preview, err := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err != nil {
		t.Fatalf("Preview() error = %v", err)
	}
	if preview.NeedsRestart {
		t.Fatal("NeedsRestart = true, want false")
	}
}

func TestListenerService_Preview_DriftTriggers(t *testing.T) {
	svc := newTestService(newInMemoryListenerStore(nil), WithListenerRevisionID(func() (string, error) { return "one", nil }))
	preview, err := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err != nil {
		t.Fatalf("Preview() error = %v", err)
	}
	if !preview.NeedsRestart || preview.Diff == "" {
		t.Fatalf("preview = %+v, want restart and diff", preview)
	}
}

func TestListenerService_Preview_ValidationBlocks(t *testing.T) {
	svc := newTestService(newInMemoryListenerStore(nil))
	preview, err := svc.Preview(context.Background(), []listeners.ListenerSpec{{ID: "bad", Port: 0}}, PreviewOptions{})
	if err == nil || len(preview.Issues) == 0 {
		t.Fatalf("Preview() = (%+v, %v), want validation error and issues", preview, err)
	}
}

func TestListenerService_Preview_ComposeUnmapped(t *testing.T) {
	svc := NewListenerService(newInMemoryListenerStore(nil), fakeComposeReader{configured: true, ports: []int{1883}}, okRestartRunner{}, nil)
	_, err := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 9001)}, PreviewOptions{})
	if !errors.Is(err, ErrListenerComposeUnmapped) {
		t.Fatalf("Preview() error = %v, want ErrListenerComposeUnmapped", err)
	}
}

func TestListenerService_Preview_ComposeUnmapped_ConfirmBypasses(t *testing.T) {
	svc := NewListenerService(newInMemoryListenerStore(nil), fakeComposeReader{configured: true, ports: []int{1883}}, okRestartRunner{}, nil)
	preview, err := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 9001)}, PreviewOptions{Confirm: true})
	if err != nil || len(preview.ComposeStatus.UnmappedPorts) != 1 {
		t.Fatalf("Preview() = (%+v, %v), want unmapped result without error", preview, err)
	}
}

func TestListenerService_Preview_RevisionIDDistinct(t *testing.T) {
	ids := []string{"one", "two"}
	svc := newTestService(newInMemoryListenerStore(nil), WithListenerRevisionID(func() (string, error) { id := ids[0]; ids = ids[1:]; return id, nil }))
	first, err := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if first.RevisionID == second.RevisionID {
		t.Fatal("revision IDs must differ")
	}
}

func TestListenerService_Apply_HappyPath_ConfirmRestart(t *testing.T) {
	store := newInMemoryListenerStore(nil)
	svc := newTestService(store, WithListenerRevisionID(func() (string, error) { return "one", nil }))
	preview, err := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Apply(context.Background(), preview.RevisionID, true); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if rows, _ := store.ListListenerSpecs(context.Background()); len(rows) != 1 {
		t.Fatalf("stored rows = %d, want 1", len(rows))
	}
}

func TestListenerService_Apply_NotConfirmed(t *testing.T) {
	svc := newTestService(newInMemoryListenerStore(nil), WithListenerRevisionID(func() (string, error) { return "one", nil }))
	preview, _ := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err := svc.Apply(context.Background(), preview.RevisionID, false); !errors.Is(err, ErrListenerRestartNotConfirmed) {
		t.Fatalf("Apply() error = %v", err)
	}
}

func TestListenerService_Apply_RestartFailure(t *testing.T) {
	store := newInMemoryListenerStore(nil)
	svc := NewListenerService(store, nil, failingRestartRunner{}, nil, WithListenerConfWriter(&fakeConfWriter{}), WithListenerRevisionID(func() (string, error) { return "one", nil }))
	preview, _ := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err := svc.Apply(context.Background(), preview.RevisionID, true); !errors.Is(err, ErrListenerRestartFailed) {
		t.Fatalf("Apply() error = %v", err)
	}
	if err := svc.Apply(context.Background(), preview.RevisionID, true); !errors.Is(err, ErrListenerRestartFailed) {
		t.Fatalf("failed preview must remain reusable; got %v", err)
	}
}

type failingRestartRunner struct{}

func (failingRestartRunner) Restart(context.Context, string) error {
	return errors.New("restart failed")
}

func TestListenerService_Apply_AlreadyConsumed(t *testing.T) {
	svc := newTestService(newInMemoryListenerStore(nil), WithListenerRevisionID(func() (string, error) { return "one", nil }))
	preview, _ := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err := svc.Apply(context.Background(), preview.RevisionID, true); err != nil {
		t.Fatal(err)
	}
	if err := svc.Apply(context.Background(), preview.RevisionID, true); !errors.Is(err, ErrListenerPreviewConsumed) {
		t.Fatalf("Apply() error = %v", err)
	}
}

func TestListenerService_Apply_RevisionExpired(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	svc := newTestService(newInMemoryListenerStore(nil), WithListenerClock(func() time.Time { return now }), WithListenerRevisionID(func() (string, error) { return "one", nil }))
	preview, _ := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	now = now.Add(ListenerPreviewTTL + time.Second)
	if err := svc.Apply(context.Background(), preview.RevisionID, true); !errors.Is(err, ErrListenerPreviewExpired) {
		t.Fatalf("Apply() error = %v", err)
	}
}

func TestListenerService_AuditOnApply(t *testing.T) {
	var calls int
	svc := NewListenerService(newInMemoryListenerStore(nil), nil, okRestartRunner{}, func(_ context.Context, actor, action, resourceType, resourceID, result string, _ []byte) {
		if actor == "system" && action == "listener.apply" && resourceType == "listener_config" && resourceID == "one" && result == "applied" {
			calls++
		}
	}, WithListenerConfWriter(&fakeConfWriter{}), WithListenerRevisionID(func() (string, error) { return "one", nil }))
	preview, _ := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err := svc.Apply(context.Background(), preview.RevisionID, true); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("audit calls = %d, want 1", calls)
	}
}

// fakeConfWriter captures the calls made by Apply against a
// listener.ListenerConfWriter. Snapshot/Restore operate on an in-memory
// byte slice so tests can assert the rollback path without touching
// the filesystem.
type fakeConfWriter struct {
	mu           sync.Mutex
	snapshot     []byte
	written      [][]byte
	writeErr     error
	snapshotErr  error
	restoreErr   error
	restoreCalls int
	writeCalls   int
	inFile       []listeners.ListenerSpec
	notEditable  []string
}

func (f *fakeConfWriter) Read() ([]listeners.ListenerSpec, []string, error) {
	return f.inFile, f.notEditable, nil
}

func (f *fakeConfWriter) Write(specs []listeners.ListenerSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeCalls++
	if f.writeErr != nil {
		return f.writeErr
	}
	// Encode the applied spec count as a sentinel so tests can assert
	// which topology was rendered without coupling to listener.RenderAll.
	encoded := []byte(fmt.Sprintf("listeners=%d", len(specs)))
	f.written = append(f.written, encoded)
	return nil
}

func (f *fakeConfWriter) Snapshot() ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.snapshotErr != nil {
		return nil, f.snapshotErr
	}
	return append([]byte(nil), f.snapshot...), nil
}

func (f *fakeConfWriter) Restore(snapshot []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restoreCalls++
	if f.restoreErr != nil {
		return f.restoreErr
	}
	f.snapshot = append([]byte(nil), snapshot...)
	return nil
}

func TestListenerService_Apply_HappyPath_WritesConf(t *testing.T) {
	store := newInMemoryListenerStore(nil)
	w := &fakeConfWriter{snapshot: []byte("original-body")}
	svc := NewListenerService(store, nil, okRestartRunner{}, nil,
		WithListenerRevisionID(func() (string, error) { return "one", nil }),
		WithListenerConfWriter(w),
	)
	preview, err := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Apply(context.Background(), preview.RevisionID, true); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if w.writeCalls != 1 {
		t.Fatalf("Write calls = %d, want 1", w.writeCalls)
	}
	if w.restoreCalls != 0 {
		t.Fatalf("Restore calls = %d, want 0 on happy path", w.restoreCalls)
	}
	if rows, _ := store.ListListenerSpecs(context.Background()); len(rows) != 1 {
		t.Fatalf("stored rows = %d, want 1", len(rows))
	}
}

func TestListenerService_Apply_RestartFailure_RollsBackConf(t *testing.T) {
	store := newInMemoryListenerStore(nil)
	w := &fakeConfWriter{snapshot: []byte("original-body")}
	svc := NewListenerService(store, nil, failingRestartRunner{}, nil,
		WithListenerRevisionID(func() (string, error) { return "one", nil }),
		WithListenerConfWriter(w),
	)
	preview, _ := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err := svc.Apply(context.Background(), preview.RevisionID, true); !errors.Is(err, ErrListenerRestartFailed) {
		t.Fatalf("Apply() error = %v, want ErrListenerRestartFailed", err)
	}
	if w.writeCalls != 1 {
		t.Fatalf("Write calls = %d, want 1", w.writeCalls)
	}
	if w.restoreCalls != 1 {
		t.Fatalf("Restore calls = %d, want 1 on restart failure", w.restoreCalls)
	}
	if string(w.snapshot) != "original-body" {
		t.Fatalf("snapshot after restore = %q, want original-body", string(w.snapshot))
	}
	if rows, _ := store.ListListenerSpecs(context.Background()); len(rows) != 0 {
		t.Fatalf("stored rows = %d, want 0 on rollback", len(rows))
	}
}

func TestListenerService_Apply_WriteFailure_NoSQLitePersist(t *testing.T) {
	store := newInMemoryListenerStore(nil)
	w := &fakeConfWriter{snapshot: []byte("original-body"), writeErr: errors.New("disk full")}
	svc := NewListenerService(store, nil, okRestartRunner{}, nil,
		WithListenerRevisionID(func() (string, error) { return "one", nil }),
		WithListenerConfWriter(w),
	)
	preview, _ := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err := svc.Apply(context.Background(), preview.RevisionID, true); !errors.Is(err, ErrListenerRestartFailed) {
		t.Fatalf("Apply() error = %v, want ErrListenerRestartFailed", err)
	}
	if w.restoreCalls != 1 {
		t.Fatalf("Restore calls = %d, want 1 on write failure", w.restoreCalls)
	}
	if rows, _ := store.ListListenerSpecs(context.Background()); len(rows) != 0 {
		t.Fatalf("stored rows = %d, want 0 when writer rejects", len(rows))
	}
}

// An apply that cannot reach the broker must change nothing and must not be
// recorded as applied.
func TestListenerService_Apply_RefusedWithoutBrokerControl(t *testing.T) {
	writer := &fakeConfWriter{}
	for name, tt := range map[string]struct {
		runner ListenerRestartRunner
		opts   []ListenerServiceOption
	}{
		"no conf writer":    {runner: okRestartRunner{}},
		"no restart runner": {opts: []ListenerServiceOption{WithListenerConfWriter(writer)}},
	} {
		t.Run(name, func(t *testing.T) {
			store := newInMemoryListenerStore(nil)
			audits := 0
			svc := NewListenerService(store, nil, tt.runner, func(context.Context, string, string, string, string, string, []byte) { audits++ }, tt.opts...)
			preview, err := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.Apply(context.Background(), preview.RevisionID, true); !errors.Is(err, ErrListenerApplyUnavailable) {
				t.Fatalf("Apply() error = %v, want ErrListenerApplyUnavailable", err)
			}
			if svc.ApplyUnavailableReason() == "" {
				t.Error("ApplyUnavailableReason() is empty")
			}
			if rows, _ := store.ListListenerSpecs(context.Background()); len(rows) != 0 || audits != 0 || writer.writeCalls != 0 {
				t.Errorf("a refused apply left rows = %d, audits = %d, writes = %d", len(rows), audits, writer.writeCalls)
			}
		})
	}
}

func TestListenerService_Apply_PersistFailure_CompensatesRuntime(t *testing.T) {
	persistErr := errors.New("sqlite unavailable")
	events := []string{}
	store := newInMemoryListenerStore(nil)
	store.err = persistErr
	store.events = &events
	writer := &orderedConfWriter{events: &events}
	runner := &orderedRestartRunner{events: &events}
	applyCtx, cancel := context.WithCancel(context.Background())
	runner.cancel = cancel
	svc := NewListenerService(store, nil, runner, nil,
		WithListenerRevisionID(func() (string, error) { return "one", nil }),
		WithListenerConfWriter(writer),
	)
	preview, err := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	events = nil // only the apply is under test
	gotErr := svc.Apply(applyCtx, preview.RevisionID, true)
	if !errors.Is(gotErr, persistErr) {
		t.Fatalf("Apply() error = %v, want persistence error", gotErr)
	}
	wantEvents := []string{"snapshot", "write", "forward restart", "persist", "restore", "compensating restart"}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
	if len(runner.contexts) != 2 || runner.contexts[1].Err != nil || !runner.contexts[1].DeadlineSet {
		t.Fatalf("compensating restart context = %+v, want bounded live context", runner.contexts)
	}
	if err := svc.Apply(context.Background(), preview.RevisionID, true); !errors.Is(err, persistErr) {
		t.Fatalf("retry should retain preview and fail persistence again, got %v", err)
	}
}

type orderedConfWriter struct {
	events     *[]string
	restoreErr error
}

func (w *orderedConfWriter) Read() ([]listeners.ListenerSpec, []string, error) {
	return nil, nil, nil
}
func (w *orderedConfWriter) Snapshot() ([]byte, error) {
	*w.events = append(*w.events, "snapshot")
	return []byte("old"), nil
}
func (w *orderedConfWriter) Write([]listeners.ListenerSpec) error {
	*w.events = append(*w.events, "write")
	return nil
}
func (w *orderedConfWriter) Restore([]byte) error {
	*w.events = append(*w.events, "restore")
	return w.restoreErr
}

type restartContext struct {
	Err         error
	DeadlineSet bool
}
type orderedRestartRunner struct {
	events      *[]string
	contexts    []restartContext
	cancel      context.CancelFunc
	restartErrs []error
}

func (r *orderedRestartRunner) Restart(ctx context.Context, _ string) error {
	idx := len(r.contexts)
	_, deadline := ctx.Deadline()
	r.contexts = append(r.contexts, restartContext{Err: ctx.Err(), DeadlineSet: deadline})
	if idx == 0 {
		*r.events = append(*r.events, "forward restart")
		if r.cancel != nil {
			r.cancel()
		}
	} else {
		*r.events = append(*r.events, "compensating restart")
	}
	if idx < len(r.restartErrs) {
		return r.restartErrs[idx]
	}
	return nil
}

func TestListenerService_Apply_PersistFailure_RestoreFailureSkipsRestart(t *testing.T) {
	persistErr, restoreErr := errors.New("sqlite unavailable"), errors.New("restore denied")
	events := []string{}
	store := newInMemoryListenerStore(nil)
	store.err = persistErr
	store.events = &events
	writer := &orderedConfWriter{events: &events, restoreErr: restoreErr}
	runner := &orderedRestartRunner{events: &events}
	svc := NewListenerService(store, nil, runner, nil, WithListenerRevisionID(func() (string, error) { return "one", nil }), WithListenerConfWriter(writer))
	preview, _ := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	events = nil // only the apply is under test
	err := svc.Apply(context.Background(), preview.RevisionID, true)
	if !errors.Is(err, persistErr) || !errors.Is(err, restoreErr) {
		t.Fatalf("Apply() error = %v, want persistence and restore errors", err)
	}
	if !reflect.DeepEqual(events, []string{"snapshot", "write", "forward restart", "persist", "restore"}) {
		t.Fatalf("events = %v", events)
	}
}

func TestListenerService_Apply_PersistFailure_CompensatingRestartFailure(t *testing.T) {
	persistErr, restartErr := errors.New("sqlite unavailable"), errors.New("recovery restart failed")
	events := []string{}
	store := newInMemoryListenerStore(nil)
	store.err = persistErr
	store.events = &events
	writer := &orderedConfWriter{events: &events}
	runner := &orderedRestartRunner{events: &events, restartErrs: []error{nil, restartErr}}
	svc := NewListenerService(store, nil, runner, nil, WithListenerRevisionID(func() (string, error) { return "one", nil }), WithListenerConfWriter(writer))
	preview, _ := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	err := svc.Apply(context.Background(), preview.RevisionID, true)
	if !errors.Is(err, persistErr) || !errors.Is(err, restartErr) {
		t.Fatalf("Apply() error = %v, want persistence and restart errors", err)
	}
	if len(runner.contexts) != 2 {
		t.Fatalf("restart calls = %d, want 2", len(runner.contexts))
	}
}

func TestListenerService_Apply_SnapshotFailure_NoSQLitePersist(t *testing.T) {
	store := newInMemoryListenerStore(nil)
	w := &fakeConfWriter{}
	svc := NewListenerService(store, nil, okRestartRunner{}, nil,
		WithListenerRevisionID(func() (string, error) { return "one", nil }),
		WithListenerConfWriter(w),
	)
	preview, _ := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
	w.snapshotErr = errors.New("read-only fs")
	if err := svc.Apply(context.Background(), preview.RevisionID, true); !errors.Is(err, ErrListenerRestartFailed) {
		t.Fatalf("Apply() error = %v, want ErrListenerRestartFailed", err)
	}
	if w.writeCalls != 0 {
		t.Fatalf("Write calls = %d, want 0 when snapshot fails", w.writeCalls)
	}
	if rows, _ := store.ListListenerSpecs(context.Background()); len(rows) != 0 {
		t.Fatalf("stored rows = %d, want 0 when snapshot fails", len(rows))
	}
}

// TestListenerServiceStartsFromTheBrokerFile pins that the listeners MCM did
// not create are visible before the first apply, which rewrites all of them:
// otherwise it silently removes the one MCM itself connects to.
func TestListenerServiceStartsFromTheBrokerFile(t *testing.T) {
	ctx := context.Background()
	writer := &fakeConfWriter{
		inFile:      []listeners.ListenerSpec{listenerSpec("listener-1", 1883)},
		notEditable: []string{`"listener 0 /run/mosquitto.sock" (not a TCP port)`},
	}
	store := newInMemoryListenerStore(nil)
	svc := newTestService(store, WithListenerConfWriter(writer))

	rows, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(rows) != 1 || rows[0].Port != 1883 || rows[0].ID != "listener-1" {
		t.Fatalf("List() = %+v, want the listener of mosquitto.conf", rows)
	}

	preview, err := svc.Preview(ctx, []listeners.ListenerSpec{listenerSpec("tls", 8883)}, PreviewOptions{})
	if err != nil {
		t.Fatalf("Preview() error = %v", err)
	}
	if !strings.Contains(preview.Diff, "-listener 1883 0.0.0.0") {
		t.Errorf("the diff hides that listener 1883 is removed:\n%s", preview.Diff)
	}
	if len(preview.Warnings) != 1 || !strings.Contains(preview.Warnings[0].Message, "/run/mosquitto.sock") {
		t.Errorf("warnings = %+v, want one about the listener that MCM cannot edit", preview.Warnings)
	}

	// Once MCM manages the listeners, its own list is the reference.
	store = newInMemoryListenerStore([]storage.ListenerSpecRow{listenerRow("mine", 1884)})
	rows, err = newTestService(store, WithListenerConfWriter(writer)).List(ctx)
	if err != nil || len(rows) != 1 || rows[0].ID != "mine" {
		t.Fatalf("List() = %+v, %v; want the stored listener", rows, err)
	}
}

// TestListenerService_Apply_RejectsExternalChange pins issue #454: a
// mosquitto.conf edited after the preview must not be overwritten.
func TestListenerService_Apply_RejectsExternalChange(t *testing.T) {
	store := newInMemoryListenerStore(nil)
	w := &fakeConfWriter{snapshot: []byte("listener 1883")}
	svc := newTestService(store, WithListenerConfWriter(w))
	desired := []listeners.ListenerSpec{listenerSpec("one", 1883)}
	preview, err := svc.Preview(context.Background(), desired, PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}

	w.snapshot = []byte("listener 1883\nmax_connections 5")
	if err := svc.Apply(context.Background(), preview.RevisionID, true); !errors.Is(err, ErrListenerPreviewStale) {
		t.Fatalf("Apply() error = %v, want ErrListenerPreviewStale", err)
	}
	if w.writeCalls != 0 || w.restoreCalls != 0 {
		t.Errorf("writes = %d, restores = %d; want the file untouched", w.writeCalls, w.restoreCalls)
	}
	if rows, _ := store.ListListenerSpecs(context.Background()); len(rows) != 0 {
		t.Errorf("stored listeners = %v, want none", rows)
	}

	preview, err = svc.Preview(context.Background(), desired, PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Apply(context.Background(), preview.RevisionID, true); err != nil {
		t.Fatalf("Apply() of a new preview error = %v", err)
	}
}

func TestListenerService_Apply_FailingRestoreReportsBothFailures(t *testing.T) {
	for name, tt := range map[string]struct {
		writeErr error
		runner   ListenerRestartRunner
		want     string
	}{
		"write": {
			writeErr: errors.New("disk full"),
			runner:   okRestartRunner{},
			want:     "listener restart failed: write mosquitto.conf: disk full (restore also failed: read only)",
		},
		"restart": {
			runner: failingRestartRunner{},
			want:   "listener restart failed: restart failed (restore also failed: read only)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := &fakeConfWriter{writeErr: tt.writeErr, restoreErr: errors.New("read only")}
			svc := NewListenerService(newInMemoryListenerStore(nil), nil, tt.runner, nil,
				WithListenerRevisionID(func() (string, error) { return "one", nil }),
				WithListenerConfWriter(w),
			)
			preview, err := svc.Preview(context.Background(), []listeners.ListenerSpec{listenerSpec("one", 1883)}, PreviewOptions{})
			if err != nil {
				t.Fatal(err)
			}
			err = svc.Apply(context.Background(), preview.RevisionID, true)
			if !errors.Is(err, ErrListenerRestartFailed) || err.Error() != tt.want {
				t.Fatalf("Apply() error = %v, want %q", err, tt.want)
			}
		})
	}
}
