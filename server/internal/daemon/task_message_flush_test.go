package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/pkg/agent"
)

// MUL-11279: the server sets each run's transcript report interval, and a
// longer interval puts more on each report, so a failed one is retried.

type reportedBatch struct {
	FlushIntervalMs int64             `json:"flush_interval_ms"`
	Messages        []TaskMessageData `json:"messages"`
}

// batchServer records every transcript report and answers the nth (0-based)
// with respond(n).
type batchServer struct {
	mu      sync.Mutex
	batches []reportedBatch
	arrived chan struct{}
}

func newBatchServer(t *testing.T, respond func(n int, w http.ResponseWriter)) (*Daemon, *batchServer) {
	t.Helper()
	s := &batchServer{arrived: make(chan struct{}, 64)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/messages") {
			w.WriteHeader(http.StatusOK)
			return
		}
		var b reportedBatch
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Errorf("decode batch: %v", err)
		}
		s.mu.Lock()
		n := len(s.batches)
		s.batches = append(s.batches, b)
		s.mu.Unlock()
		respond(n, w)
		select {
		case s.arrived <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(srv.Close)
	return &Daemon{client: NewClient(srv.URL), logger: slog.Default()}, s
}

func (s *batchServer) snapshot() []reportedBatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]reportedBatch(nil), s.batches...)
}

func answerInterval(ms int64) func(int, http.ResponseWriter) {
	return func(_ int, w http.ResponseWriter) {
		fmt.Fprintf(w, `{"status":"ok","flush_interval_ms":%d}`, ms)
	}
}

// scriptedBackend sends its messages with a pause between each, then holds
// the run open until release closes (nil: end at once).
type scriptedBackend struct {
	messages []agent.Message
	pause    time.Duration
	sent     chan struct{}
	release  chan struct{}
}

func (b scriptedBackend) Execute(ctx context.Context, _ string, _ agent.ExecOptions) (*agent.Session, error) {
	msgCh := make(chan agent.Message)
	resCh := make(chan agent.Result, 1)
	go func() {
		defer close(resCh)
		defer close(msgCh)
		for _, m := range b.messages {
			msgCh <- m
			time.Sleep(b.pause)
		}
		if b.sent != nil {
			close(b.sent)
		}
		if b.release != nil {
			select {
			case <-b.release:
			case <-ctx.Done():
			}
		}
		resCh <- agent.Result{Status: "completed", Output: "done"}
	}()
	return &agent.Session{Messages: msgCh, Result: resCh}, nil
}

func textMessages(n int, content string) []agent.Message {
	msgs := make([]agent.Message, n)
	for i := range msgs {
		msgs[i] = agent.Message{Type: agent.MessageText, Content: content}
	}
	return msgs
}

func runDrain(t *testing.T, d *Daemon, backend agent.Backend) {
	t.Helper()
	if _, _, err := d.executeAndDrain(context.Background(), backend, "p", agent.ExecOptions{}, slog.Default(), "task-"+t.Name(), "", new(atomic.Int32)); err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
}

func deliveredText(batches []reportedBatch) string {
	var b strings.Builder
	for _, batch := range batches {
		for _, m := range batch.Messages {
			b.WriteString(m.Content)
		}
	}
	return b.String()
}

func TestExecuteAndDrain_AdoptsServerFlushInterval(t *testing.T) {
	t.Parallel()
	d, srv := newBatchServer(t, answerInterval(1000))
	// About 1.2s of steady output: some eight reports at the 150ms default.
	start := time.Now()
	runDrain(t, d, scriptedBackend{messages: textMessages(48, "x"), pause: 25 * time.Millisecond})
	elapsed := time.Since(start)

	batches := srv.snapshot()
	if got := deliveredText(batches); got != strings.Repeat("x", 48) {
		t.Fatalf("delivered %q, want all 48 chunks", got)
	}
	// The first visible output, one report per server second, and the tail.
	if limit := 2 + int(elapsed/time.Second); len(batches) > limit {
		t.Fatalf("reported %d batches in %s at a 1s server interval, want at most %d", len(batches), elapsed, limit)
	}
	if batches[0].FlushIntervalMs != 150 {
		t.Fatalf("first batch says it was collected over %dms, want the 150ms default", batches[0].FlushIntervalMs)
	}
	for _, b := range batches[1:] {
		if b.FlushIntervalMs != 1000 {
			t.Fatalf("later batch says %dms, want the server's 1000ms", b.FlushIntervalMs)
		}
	}
}

func TestClampTaskMessageFlushInterval(t *testing.T) {
	current := 2 * time.Second
	for _, tc := range []struct{ next, want time.Duration }{
		{0, current}, // an older server sets none
		{-time.Second, current},
		{50 * time.Millisecond, minTaskMessageFlushInterval},
		{150 * time.Millisecond, 150 * time.Millisecond},
		{3 * time.Second, 3 * time.Second},
		{time.Hour, maxTaskMessageFlushInterval},
	} {
		if got := clampTaskMessageFlushInterval(tc.next, current); got != tc.want {
			t.Errorf("clamp(%s) = %s, want %s", tc.next, got, tc.want)
		}
	}
}

func TestReportTaskMessagesReadsServerInterval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		body string
		want time.Duration
	}{
		{`{"status":"ok","flush_interval_ms":2000}`, 2 * time.Second},
		{`{"status":"ok"}`, 0},
		{``, 0},
		{`not json`, 0},
		{`{"flush_interval_ms":9223372036854775807}`, maxTaskMessageFlushInterval},
		{`{"flush_interval_ms":-9223372036855}`, 0},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, tc.body)
		}))
		got, err := NewClient(srv.URL).ReportTaskMessages(context.Background(), "task", []TaskMessageData{{Seq: 1, Type: "text"}}, 0)
		srv.Close()
		if err != nil || got != tc.want {
			t.Errorf("body %q: interval %s, err %v; want %s, nil", tc.body, got, err, tc.want)
		}
	}
}

// A report that fails with a retryable error goes out again with the next
// flush, under the same keys, so the server stores each message once even
// when the failed attempt had in fact committed.
func TestExecuteAndDrain_RetriesFailedReportWithSameKeys(t *testing.T) {
	t.Parallel()
	d, srv := newBatchServer(t, func(n int, w http.ResponseWriter) {
		if n == 0 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	d.taskMessageRetry = fastRetry(5 * time.Second)
	runDrain(t, d, scriptedBackend{
		messages: []agent.Message{{Type: agent.MessageText, Content: "a"}, {Type: agent.MessageToolUse, Tool: "bash"}},
		pause:    400 * time.Millisecond,
	})

	batches := srv.snapshot()
	if len(batches) < 2 {
		t.Fatalf("reported %d batches, want the failed one and its retry", len(batches))
	}
	failed := batches[0].Messages
	if len(failed) != 1 || failed[0].Content != "a" {
		t.Fatalf("first batch = %+v, want the first visible text", failed)
	}
	key := failed[0].IdempotencyKey
	if k, err := uuid.Parse(key); err != nil || k.Version() != 7 {
		t.Fatalf("message key %q, want a UUIDv7", key)
	}
	retry := batches[1].Messages
	if len(retry) == 0 || retry[0].Seq != failed[0].Seq || retry[0].IdempotencyKey != key {
		t.Fatalf("retry = %+v, want it to lead with seq %d under key %s", retry, failed[0].Seq, key)
	}
	seen := map[string]bool{}
	for _, b := range batches[1:] {
		for _, m := range b.Messages {
			if seen[m.IdempotencyKey] {
				t.Fatalf("key %s sent again after it was stored", m.IdempotencyKey)
			}
			seen[m.IdempotencyKey] = true
		}
	}
	if len(seen) != 2 {
		t.Fatalf("stored %d messages, want the text and the tool use", len(seen))
	}
}

func TestExecuteAndDrain_DoesNotRetryRejectedReport(t *testing.T) {
	t.Parallel()
	d, srv := newBatchServer(t, func(n int, w http.ResponseWriter) {
		if n == 0 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	runDrain(t, d, scriptedBackend{
		messages: []agent.Message{{Type: agent.MessageText, Content: "a"}, {Type: agent.MessageText, Content: "b"}},
		pause:    400 * time.Millisecond,
	})
	if got := deliveredText(srv.snapshot()[1:]); got != "b" {
		t.Fatalf("after a rejected report the daemon sent %q, want only the later text", got)
	}
}

// fastRetry is a retry policy scaled down so a test can span a whole streak.
func fastRetry(budget time.Duration) *taskMessageRetryPolicy {
	return &taskMessageRetryPolicy{
		budget:      budget,
		minBackoff:  20 * time.Millisecond,
		maxBackoff:  50 * time.Millisecond,
		maxMessages: 1000,
		maxBytes:    1 << 20,
	}
}

// waitUntil polls cond until it holds or the deadline passes.
func waitUntil(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// storedMessages returns what a server that stored every 2xx batch holds,
// keyed by idempotency key, failing on a key stored twice.
func storedMessages(t *testing.T, batches []reportedBatch, stored func(n int) bool) map[string]TaskMessageData {
	t.Helper()
	out := map[string]TaskMessageData{}
	for n, b := range batches {
		if !stored(n) {
			continue
		}
		for _, m := range b.Messages {
			if _, dup := out[m.IdempotencyKey]; dup {
				t.Fatalf("key %s sent again after it was stored", m.IdempotencyKey)
			}
			out[m.IdempotencyKey] = m
		}
	}
	return out
}

// A server restart that outlasts the old three-attempt limit loses nothing:
// reports back off and are retried until the server is back, within the
// budget. The outage is counted in failed reports, not wall-clock time.
func TestExecuteAndDrain_RidesOutOutageWithinBudget(t *testing.T) {
	t.Parallel()
	const outageReports = 6
	d, srv := newBatchServer(t, func(n int, w http.ResponseWriter) {
		if n < outageReports {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	d.taskMessageRetry = fastRetry(time.Minute)
	msgs := make([]agent.Message, 10)
	for i := range msgs {
		msgs[i] = agent.Message{Type: agent.MessageToolUse, Tool: fmt.Sprintf("tool-%d", i)}
	}
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDrain(t, d, scriptedBackend{messages: msgs, pause: 10 * time.Millisecond, release: release})
	}()
	// Hold the run open until the server is back and has taken everything,
	// so the whole outage happens mid-run.
	waitUntil(t, 10*time.Second, "messages never all landed after the outage", func() bool {
		batches := srv.snapshot()
		return len(batches) > outageReports && len(storedMessages(t, batches, func(n int) bool { return n >= outageReports })) == len(msgs)
	})
	close(release)
	<-done
	stored := storedMessages(t, srv.snapshot(), func(n int) bool { return n >= outageReports })
	if len(stored) != len(msgs) {
		t.Fatalf("stored %d of %d messages across the outage", len(stored), len(msgs))
	}
}

// A run that ends while the server is down hands its result over without
// waiting for the outage, and its transcript tail still lands afterwards.
func TestExecuteAndDrain_RetriesTailAfterRunEnds(t *testing.T) {
	t.Parallel()
	var up, delivered atomic.Bool
	d, _ := newBatchServer(t, func(_ int, w http.ResponseWriter) {
		if !up.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		delivered.Store(true)
		fmt.Fprint(w, `{"status":"ok"}`)
	})
	d.taskMessageRetry = fastRetry(time.Minute)
	// The server stays down until runDrain has returned, so returning at all
	// proves the hand-off did not wait for the outage.
	runDrain(t, d, scriptedBackend{messages: textMessages(1, "tail")})
	if delivered.Load() {
		t.Fatal("tail delivered while the server was down")
	}
	up.Store(true)
	waitUntil(t, 5*time.Second, "transcript tail never landed after the server came back", delivered.Load)
}

// Past the budget, what the server has not taken is dropped and the daemon
// stops sending it.
func TestExecuteAndDrain_BoundsReportRetries(t *testing.T) {
	t.Parallel()
	d, srv := newBatchServer(t, func(_ int, w http.ResponseWriter) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	})
	const budget = 300 * time.Millisecond
	d.taskMessageRetry = fastRetry(budget)
	runDrain(t, d, scriptedBackend{messages: textMessages(1, "a"), pause: 100 * time.Millisecond})

	time.Sleep(budget + 200*time.Millisecond)
	settled := len(srv.snapshot())
	time.Sleep(300 * time.Millisecond)
	batches := srv.snapshot()
	if len(batches) != settled {
		t.Fatalf("still sending after the budget: %d reports, then %d", settled, len(batches))
	}
	// Backoff spaces the attempts: far fewer than one per 150ms tick would be
	// impossible to tell apart, so only bound it from both sides.
	if maxAttempts := int(budget/(20*time.Millisecond)) + 2; len(batches) < 3 || len(batches) > maxAttempts {
		t.Fatalf("sent the failing batch %d times, want between 3 and %d", len(batches), maxAttempts)
	}
	key := batches[0].Messages[0].IdempotencyKey
	for _, b := range batches {
		if len(b.Messages) != 1 || b.Messages[0].IdempotencyKey != key {
			t.Fatalf("retry carried %+v, want the one message under key %s", b.Messages, key)
		}
	}
}

// gatedBackend sends first, waits for gate, sends rest, then holds the run
// open until release.
type gatedBackend struct {
	first               agent.Message
	rest                []agent.Message
	gate, sent, release chan struct{}
}

func (b gatedBackend) Execute(ctx context.Context, _ string, _ agent.ExecOptions) (*agent.Session, error) {
	msgCh := make(chan agent.Message)
	resCh := make(chan agent.Result, 1)
	go func() {
		defer close(resCh)
		defer close(msgCh)
		msgCh <- b.first
		<-b.gate
		for _, m := range b.rest {
			msgCh <- m
		}
		close(b.sent)
		select {
		case <-b.release:
		case <-ctx.Done():
		}
		resCh <- agent.Result{Status: "completed", Output: "done"}
	}()
	return &agent.Session{Messages: msgCh, Result: resCh}, nil
}

// Messages that arrive while a failed report waits out its backoff are held
// to the caps as they come: the first report after the server is back carries
// only the newest messages that fit, whichever cap binds.
func TestExecuteAndDrain_CapsRetryBufferDuringBackoff(t *testing.T) {
	t.Parallel()
	output := strings.Repeat("o", 1000)
	for _, tc := range []struct {
		name        string
		maxMessages int
		maxBytes    int
		want        int
	}{
		{"message cap", 3, 1 << 20, 3},
		{"byte cap", 1000, 2500, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var up atomic.Bool
			var mu sync.Mutex
			firstOK := -1
			d, srv := newBatchServer(t, func(n int, w http.ResponseWriter) {
				if !up.Load() {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				mu.Lock()
				if firstOK < 0 {
					firstOK = n
				}
				mu.Unlock()
				fmt.Fprint(w, `{"status":"ok"}`)
			})
			d.taskMessageRetry = &taskMessageRetryPolicy{
				budget:      time.Minute,
				minBackoff:  50 * time.Millisecond,
				maxBackoff:  100 * time.Millisecond,
				maxMessages: tc.maxMessages,
				maxBytes:    tc.maxBytes,
			}
			msgs := make([]agent.Message, 10)
			for i := range msgs {
				msgs[i] = agent.Message{Type: agent.MessageToolResult, Tool: "bash", Output: output}
			}
			backend := gatedBackend{first: msgs[0], rest: msgs[1:], gate: make(chan struct{}), sent: make(chan struct{}), release: make(chan struct{})}
			release, done := backend.release, make(chan struct{})
			go func() {
				defer close(done)
				runDrain(t, d, backend)
			}()
			// The first visible output fails at once; the rest arrives while
			// that report backs off.
			<-srv.arrived
			close(backend.gate)
			<-backend.sent
			failed := srv.snapshot()
			if len(failed) == 0 {
				t.Fatal("no report failed before the server came back")
			}
			for _, b := range failed {
				if len(b.Messages) > tc.want {
					t.Fatalf("a retry carried %d messages, over the cap of %d", len(b.Messages), tc.want)
				}
			}
			up.Store(true)
			waitUntil(t, 5*time.Second, "no report after the server came back", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return firstOK >= 0
			})
			close(release)
			<-done

			batches := srv.snapshot()
			mu.Lock()
			recovered := batches[firstOK].Messages
			mu.Unlock()
			if len(recovered) != tc.want {
				t.Fatalf("first report after recovery has %d messages, want the newest %d", len(recovered), tc.want)
			}
			maxSeq := 0
			for _, b := range batches {
				for _, m := range b.Messages {
					maxSeq = max(maxSeq, m.Seq)
				}
			}
			for i, m := range recovered {
				if want := maxSeq - tc.want + 1 + i; m.Seq != want {
					t.Fatalf("recovered seqs end with %d at index %d, want the newest %d ending at %d", m.Seq, i, tc.want, maxSeq)
				}
			}
		})
	}
}

func TestTaskMessageRetryPolicyTrimOldest(t *testing.T) {
	p := taskMessageRetryPolicy{maxMessages: 3, maxBytes: 100}
	text := func(n int) TaskMessageData { return TaskMessageData{Content: strings.Repeat("x", n)} }
	size := func(buf []TaskMessageData) int {
		n := 0
		for _, m := range buf {
			n += bufferedTaskMessageBytes(m)
		}
		return n
	}
	for _, tc := range []struct {
		name     string
		buffered []TaskMessageData
		want     int
	}{
		{"empty", nil, 0},
		{"within caps", []TaskMessageData{text(10), text(10), text(10)}, 0},
		{"over count", []TaskMessageData{text(1), text(1), text(1), text(1), text(1)}, 2},
		{"over bytes", []TaskMessageData{text(60), text(30), text(30)}, 1},
		{"input counts", []TaskMessageData{{Input: map[string]any{"k": strings.Repeat("y", 80)}}, text(30)}, 1},
		{"newest always kept", []TaskMessageData{text(10), text(500)}, 1},
	} {
		backing := tc.buffered
		kept, keptSize, dropped := p.trimOldest(tc.buffered, size(tc.buffered))
		if dropped != tc.want || len(kept) != len(backing)-tc.want || keptSize != size(kept) {
			t.Errorf("%s: dropped %d, kept %d (size %d); want %d dropped and the size of what is kept (%d)", tc.name, dropped, len(kept), keptSize, tc.want, size(kept))
		}
		for i := range dropped {
			if backing[i].Content != "" || backing[i].Input != nil {
				t.Errorf("%s: dropped entry %d still holds its content", tc.name, i)
			}
		}
	}
}

func TestTaskMessageRetryPolicyBackoff(t *testing.T) {
	p := taskMessageRetryPolicy{minBackoff: time.Second, maxBackoff: 10 * time.Second}
	var got []time.Duration
	var b time.Duration
	for range 6 {
		b = p.nextBackoff(b)
		got = append(got, b)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second, 10 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("backoff = %v, want %v", got, want)
		}
	}
}

// largeFrameBackend sends one short text, waits until it was reported, then
// sends 40KB of text in 1KB chunks and holds the run open until release.
type largeFrameBackend struct {
	reported, sent, release chan struct{}
}

func (b largeFrameBackend) Execute(ctx context.Context, _ string, _ agent.ExecOptions) (*agent.Session, error) {
	msgCh := make(chan agent.Message)
	resCh := make(chan agent.Result, 1)
	go func() {
		defer close(resCh)
		defer close(msgCh)
		msgCh <- agent.Message{Type: agent.MessageThinking, Content: "first"}
		<-b.reported
		for range 40 {
			msgCh <- agent.Message{Type: agent.MessageText, Content: strings.Repeat("y", 1024)}
		}
		close(b.sent)
		select {
		case <-b.release:
		case <-ctx.Done():
		}
		resCh <- agent.Result{Status: "completed", Output: "done"}
	}()
	return &agent.Session{Messages: msgCh, Result: resCh}, nil
}

// A long interval must not hold a large frame back: 32KB of text is sealed
// and reported without waiting for the next tick.
func TestExecuteAndDrain_FlushesLargeFrameBeforeTick(t *testing.T) {
	t.Parallel()
	d, srv := newBatchServer(t, answerInterval(10_000))
	backend := largeFrameBackend{reported: make(chan struct{}), sent: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDrain(t, d, backend)
	}()

	waitBatches := func(n int, what string) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for len(srv.snapshot()) < n {
			select {
			case <-srv.arrived:
			case <-deadline:
				t.Fatal(what)
			}
		}
	}
	waitBatches(1, "first visible output was not reported")
	close(backend.reported)
	<-backend.sent
	waitBatches(2, "no report while 40KB waited on a 10s interval")
	close(backend.release)
	<-done

	batches := srv.snapshot()
	large := batches[1].Messages
	// Text that arrived while the flush was on its way rides along as the
	// start of the next frame.
	if len(large) == 0 || len(large[0].Content) != taskMessageFrameMaxBytes {
		t.Fatalf("early report has %d messages, want it to lead with a frame sealed at %d bytes", len(large), taskMessageFrameMaxBytes)
	}
	if got := deliveredText(batches); got != "first"+strings.Repeat("y", 40*1024) {
		t.Fatalf("delivered %d bytes, want all of them in order", len(got))
	}
}
