package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"sacabox/internal/files/keys"
	"sacabox/internal/files/mover"
)

// worstNames are maxEntries valid outbox paths whose JSON encoding is as large as the key rules
// allow: 400-byte final keys below a collected/<stamp>-NN/ prefix, every `<` escaped to six bytes.
func worstNames(n int) []string {
	const prefix = "collected/20261217T120000Z-10/"
	dir := strings.Repeat("<", 255)
	fileLen := 400 - len(prefix) - len(dir) - 1
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%s/%s%05d", dir, strings.Repeat("<", fileLen-5), i)
	}
	return names
}

func TestClearBatchesWorstCase(t *testing.T) {
	const prefix = "collected/20261217T120000Z-10/"
	var files []mover.ClearFile
	for _, n := range worstNames(10000) {
		if err := keys.Check(prefix + n); err != nil || len(prefix+n) != keys.MaxKeyBytes {
			t.Fatalf("test name invalid (%d bytes): %v", len(prefix+n), err)
		}
		files = append(files, mover.ClearFile{Name: n, Size: 1 << 40, Mtime: 4102444800})
	}
	batches := clearBatches(files, ClearBatchEntries, ClearBatchBytes)
	total := 0
	for i, b := range batches {
		// exactly what the mover client sends
		body, _ := json.Marshal(map[string]any{"files": b})
		if len(body) > ClearBatchBytes || len(body) > 16<<20/2 {
			t.Errorf("batch %d: %d bytes", i, len(body))
		}
		if len(b) == 0 || len(b) > ClearBatchEntries {
			t.Errorf("batch %d: %d files", i, len(b))
		}
		for j, f := range b {
			if f.Name != files[total+j].Name {
				t.Fatalf("batch %d reorders or drops files", i)
			}
		}
		total += len(b)
	}
	if total != len(files) {
		t.Errorf("%d of %d files in batches", total, len(files))
	}
	// short names: the entry bound applies
	small := make([]mover.ClearFile, 2500)
	for i := range small {
		small[i] = mover.ClearFile{Name: fmt.Sprint(i)}
	}
	if b := clearBatches(small, 1000, ClearBatchBytes); len(b) != 3 || len(b[0]) != 1000 || len(b[2]) != 500 {
		t.Errorf("short names: %d batches", len(b))
	}
}

// stubMover answers clears from a script of errors; nil means success.
type stubMover struct {
	mu      sync.Mutex
	answers []error
	calls   int
}

func (m *stubMover) Status(context.Context, string) (bool, error) { return true, nil }
func (m *stubMover) Push(context.Context, string, io.Reader) (*mover.PushResult, error) {
	return nil, nil
}
func (m *stubMover) Collect(context.Context, string) (*mover.Collection, error) { return nil, nil }
func (m *stubMover) Clear(_ context.Context, _ string, files []mover.ClearFile) (*mover.ClearResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var err error
	if m.calls < len(m.answers) {
		err = m.answers[m.calls]
	}
	m.calls++
	if err != nil {
		return nil, err
	}
	res := &mover.ClearResult{}
	for _, f := range files {
		res.Removed = append(res.Removed, f.Name)
	}
	return res, nil
}

func TestClearBusyRetry(t *testing.T) {
	busy := &mover.Error{Code: "busy", Msg: "busy"}
	files := []mover.ClearFile{{Name: "a"}}

	// the mover is still letting go of the machine after the collect: a few busy answers
	m := &stubMover{answers: []error{busy, busy, busy}}
	s := &Service{Mover: m}
	cr, err := s.clearBatch(context.Background(), "dev", files)
	if err != nil || len(cr.Removed) != 1 || m.calls != 4 {
		t.Errorf("retry: %+v %v after %d calls", cr, err, m.calls)
	}

	// bounded: a machine that stays busy gives up after ClearBusyWait
	defer func(d time.Duration) { ClearBusyWait = d }(ClearBusyWait)
	ClearBusyWait = 300 * time.Millisecond
	always := make([]error, 1000)
	for i := range always {
		always[i] = busy
	}
	m = &stubMover{answers: always}
	s = &Service{Mover: m}
	start := time.Now()
	_, err = s.clearBatch(context.Background(), "dev", files)
	if moverErr(err).Code != "busy" || time.Since(start) > 2*time.Second {
		t.Errorf("stays busy: %v after %s", err, time.Since(start))
	}

	// other errors are not retried
	m = &stubMover{answers: []error{&mover.Error{Code: "guest_error", Msg: "x"}}}
	s = &Service{Mover: m}
	if _, err := s.clearBatch(context.Background(), "dev", files); moverErr(err).Code != "guest_error" || m.calls != 1 {
		t.Errorf("guest_error: %v, %d calls", err, m.calls)
	}
}

func TestClearFailedBatchDoesNotStopOthers(t *testing.T) {
	defer func(n int) { ClearBatchEntries = n }(ClearBatchEntries)
	ClearBatchEntries = 2
	m := &stubMover{answers: []error{nil, &mover.Error{Code: "guest_error", Msg: "x"}, nil}}
	s := &Service{Mover: m}
	files := []mover.ClearFile{{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}, {Name: "e"}}
	removed, _, clearErr := s.clearAll(context.Background(), "dev", files)
	if strings.Join(removed, " ") != "a b e" || clearErr != "guest_error" || m.calls != 3 {
		t.Errorf("removed %v, error %q, %d calls", removed, clearErr, m.calls)
	}
}
