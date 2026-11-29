package panel

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

type jobEvent struct{ Event, ID, Data string }

// runningEvent opens a stream on a running job.
var runningEvent = jobEvent{"state", "", `{"state":"running","position":0}`}

// readJobEvent reads one event from an SSE stream, skipping comments.
func readJobEvent(t *testing.T, br *bufio.Reader) jobEvent {
	t.Helper()
	var e jobEvent
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended before an event: %v (have %+v)", err, e)
		}
		l = strings.TrimSuffix(l, "\n")
		switch {
		case l == "":
			if e.Event != "" {
				return e
			}
		case strings.HasPrefix(l, "event: "):
			e.Event = l[len("event: "):]
		case strings.HasPrefix(l, "id: "):
			e.ID = l[len("id: "):]
		case strings.HasPrefix(l, "data: "):
			e.Data = l[len("data: "):]
		}
	}
}

// readJobEvents reads events up to and including done, then expects the stream to end.
func readJobEvents(t *testing.T, br *bufio.Reader) []jobEvent {
	t.Helper()
	var out []jobEvent
	for {
		e := readJobEvent(t, br)
		out = append(out, e)
		if e.Event == "done" {
			if rest, _ := io.ReadAll(br); len(rest) != 0 {
				t.Fatalf("stream went on after done: %q", rest)
			}
			return out
		}
	}
}

type jobLogRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (l *jobLogRecorder) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *jobLogRecorder) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

const jobPlainText = "That didn't work. The details are in the log on the Settings page."

func newJobRunner() (*Runner, *jobLogRecorder) {
	rec := &jobLogRecorder{}
	return NewRunner(func(error) string { return jobPlainText }, rec.logf), rec
}

// subscribeJob opens the job's event stream with an optional Last-Event-ID. It
// returns once the response headers are in, so the handler is already attached.
func subscribeJob(t *testing.T, srv *httptest.Server, j *Job, lastID string) *bufio.Reader {
	t.Helper()
	req, err := http.NewRequest("GET", srv.URL+"/?id="+j.State().ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d, Content-Type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	return bufio.NewReader(resp.Body)
}

// blocker starts a job that runs until the returned func is called, or the test ends.
func blocker(t *testing.T, r *Runner, action, body string) (*Job, func()) {
	t.Helper()
	release := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	t.Cleanup(free)
	j, err := r.Start(action, action, json.RawMessage(body), func(context.Context, io.Writer) (any, error) { <-release; return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	return j, free
}

// startSelf starts fn with its own job. fn reads j only once Start has returned, as a
// fn that calls Block must: it may run before Start's caller has the job.
func startSelf(t *testing.T, r *Runner, action string, fn func(j *Job, ctx context.Context) (any, error)) *Job {
	t.Helper()
	var j *Job
	ready := make(chan struct{})
	j, err := r.Start(action, action, nil, func(ctx context.Context, _ io.Writer) (any, error) { <-ready; return fn(j, ctx) })
	if err != nil {
		t.Fatal(err)
	}
	close(ready)
	return j
}

func quick(context.Context, io.Writer) (any, error) { return nil, nil }

func TestQueueRunsInOrder(t *testing.T) {
	r, _ := newJobRunner()
	var mu sync.Mutex
	var order []string
	ends := func(name string) Func {
		return func(context.Context, io.Writer) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			order = append(order, name)
			return nil, nil
		}
	}
	release := make(chan struct{})
	a, err := r.Start("push", "A", nil, func(ctx context.Context, log io.Writer) (any, error) { <-release; return ends("A")(ctx, log) })
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.Start("render", "B", nil, ends("B"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := r.Start("doctor", "C", nil, ends("C"))
	if err != nil {
		t.Fatal(err)
	}
	if s := a.Summary(); s.State != "running" || s.Position != 0 || !s.Running {
		t.Fatalf("A is %+v, want running at 0", s)
	}
	for i, j := range []*Job{b, c} {
		if s := j.Summary(); s.State != "waiting" || s.Position != i+1 || s.Running {
			t.Fatalf("%s is %+v, want waiting at %d", s.Label, s, i+1)
		}
	}
	if !r.Busy() || r.Current() != a {
		t.Fatalf("Busy %v, Current %v: want A", r.Busy(), r.Current())
	}
	close(release)
	c.Wait()
	mu.Lock()
	got := strings.Join(order, ",")
	mu.Unlock()
	if got != "A,B,C" {
		t.Fatalf("ended in the order %s, want A,B,C", got)
	}
	for _, j := range []*Job{a, b, c} {
		if s := j.Summary(); s.State != "done" || !s.OK || s.EndedAt == nil || s.QueuedAt.IsZero() {
			t.Fatalf("%s ended as %+v", s.Label, s)
		}
	}
	if r.Busy() || r.Current() != nil {
		t.Fatal("still busy after C ended")
	}
	if r.Get(a.Summary().ID) != a || r.Get(c.Summary().ID) != c || r.Get("nope") != nil {
		t.Fatal("Get does not find the jobs by ID")
	}
}

// Two tabs, or a double click: the same request at the same moment is one job, run once.
func TestQueueDedupeConcurrent(t *testing.T) {
	r, _ := newJobRunner()
	release, ready := make(chan struct{}), make(chan struct{})
	var ran atomic.Int32
	got := make([]*Job, 20)
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-ready
			j, err := r.Start("clean", "x", json.RawMessage(`{"yes":true}`), func(context.Context, io.Writer) (any, error) {
				ran.Add(1)
				<-release
				return nil, nil
			})
			if err != nil {
				t.Error(err)
			}
			got[i] = j
		}(i)
	}
	close(ready)
	wg.Wait()
	for i, j := range got {
		if j == nil || j != got[0] {
			t.Fatalf("Start %d gave job %v, want the first one's", i, j)
		}
	}
	close(release)
	got[0].Wait()
	if n := ran.Load(); n != 1 {
		t.Fatalf("fn ran %d times, want once", n)
	}
}

func TestQueueDedupeDifferentBody(t *testing.T) {
	r, _ := newJobRunner()
	a, _ := blocker(t, r, "clean", `{"yes":false}`)
	b, err := r.Start("clean", "x", json.RawMessage(`{"yes":true}`), quick)
	if err != nil || b == a {
		t.Fatalf("a different body gave %v, %v: want a new job", b, err)
	}
	if c, _ := r.Start("clean", "x", json.RawMessage(`{"yes":true}`), quick); c != b {
		t.Fatal("the same body as a waiting job gave another job")
	}
	if d, _ := r.Start("prune", "x", json.RawMessage(`{"yes":true}`), quick); d == b {
		t.Fatal("the same body for another action gave the same job")
	}
	if q := r.Queue(); len(q) != 3 {
		t.Fatalf("the queue holds %d jobs, want 3", len(q))
	}
}

func TestQueueRemoveWaiting(t *testing.T) {
	r, _ := newJobRunner()
	_, free := blocker(t, r, "push", "")
	var ran atomic.Bool
	b, _ := r.Start("render", "B", nil, func(context.Context, io.Writer) (any, error) { ran.Store(true); return nil, nil })
	c, _ := r.Start("doctor", "C", nil, quick)
	if err := r.Remove(b.Summary().ID); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	st := b.Wait()
	if st.State != "removed" || st.OK || st.Running || st.Error != "" || st.EndedAt == nil {
		t.Fatalf("B ended as %+v", st)
	}
	if q := r.Queue(); len(q) != 2 || q[1].ID != c.Summary().ID || q[1].Position != 1 {
		t.Fatalf("queue %+v, want C moved up to 1", q)
	}
	free()
	c.Wait()
	if ran.Load() {
		t.Fatal("a removed job ran")
	}
}

func TestQueueRemoveRunning(t *testing.T) {
	r, _ := newJobRunner()
	a, _ := blocker(t, r, "push", "")
	if err := r.Remove(a.Summary().ID); !errors.Is(err, ErrStarted) {
		t.Fatalf("Remove of the running job: %v, want ErrStarted", err)
	}
	if s := a.Summary(); s.State != "running" {
		t.Fatalf("A is %+v after a refused Remove", s)
	}
}

func TestQueueRemoveUnknown(t *testing.T) {
	r, _ := newJobRunner()
	if err := r.Remove("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Remove of an unknown id: %v, want ErrNotFound", err)
	}
	j, _ := r.Start("push", "x", nil, quick)
	j.Wait()
	if err := r.Remove(j.Summary().ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Remove of an ended job: %v, want ErrNotFound", err)
	}
}

func TestQueueRemoveBlocked(t *testing.T) {
	r, _ := newJobRunner()
	srv := httptest.NewServer(http.HandlerFunc(r.ServeEvents))
	defer srv.Close()
	blocked := make(chan struct{})
	j := startSelf(t, r, "push", func(j *Job, ctx context.Context) (any, error) {
		j.Block("w")
		close(blocked)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	<-blocked
	if s := j.Summary(); s.State != "blocked" || s.Wait != "w" || !s.Running || s.Position != 0 {
		t.Fatalf("blocked job is %+v", s)
	}
	br := subscribeJob(t, srv, j, "")
	if e := readJobEvent(t, br); e != (jobEvent{"state", "", `{"state":"blocked","position":0,"wait":"w"}`}) {
		t.Fatalf("blocked job's first event %v", e)
	}
	if err := r.Remove(j.Summary().ID); err != nil {
		t.Fatalf("Remove of a blocked job: %v", err)
	}
	st := j.Wait()
	if st.State != "removed" || st.OK || st.Running || st.Error != "" {
		t.Fatalf("blocked job ended as %+v", st)
	}
	if got := readJobEvents(t, br); len(got) != 1 || got[0] != (jobEvent{"done", "", `{"ok":false,"result":null,"error":"","state":"removed"}`}) {
		t.Fatalf("then %v, want done", got)
	}
	if r.Busy() {
		t.Fatal("busy after the blocked job was removed")
	}
}

func TestQueueUnblock(t *testing.T) {
	r, _ := newJobRunner()
	j := startSelf(t, r, "push", func(j *Job, _ context.Context) (any, error) {
		j.Block("w")
		j.Unblock()
		return j.Summary(), nil
	})
	if s := j.Wait().Result.(Summary); s.State != "running" || s.Wait != "" || !s.Running {
		t.Fatalf("after Unblock the job was %+v, want running", s)
	}
}

// A remove that races the job's start: removed and not run, or refused and run.
func TestQueueRemoveRacesStart(t *testing.T) {
	for i := 0; i < 200; i++ {
		r, _ := newJobRunner()
		if _, err := r.Start("push", "A", nil, quick); err != nil {
			t.Fatal(err)
		}
		var ran atomic.Bool
		b, err := r.Start("render", "B", nil, func(context.Context, io.Writer) (any, error) { ran.Store(true); return nil, nil })
		if err != nil {
			t.Fatal(err)
		}
		for k := 0; k < i%10; k++ { // a little later each loop, so both outcomes happen
			runtime.Gosched()
		}
		err = r.Remove(b.Summary().ID)
		st := b.Wait()
		switch {
		case err == nil && st.State == "removed" && !ran.Load():
		case err != nil && st.State == "done" && ran.Load():
		default:
			t.Fatalf("loop %d: Remove %v, B ended %s, ran %v", i, err, st.State, ran.Load())
		}
	}
}

func TestQueueCloseDropsWaiting(t *testing.T) {
	r, _ := newJobRunner()
	a, free := blocker(t, r, "push", "")
	b, _ := r.Start("render", "B", nil, quick)
	c, _ := r.Start("doctor", "C", nil, quick)
	running, dropped := r.Close()
	if running != a || len(dropped) != 2 || dropped[0] != b || dropped[1] != c {
		t.Fatalf("Close gave %v, %v: want A, and B and C dropped", running, dropped)
	}
	for _, j := range dropped {
		if s := j.Summary(); s.State != "removed" {
			t.Fatalf("%s is %+v, want removed", s.Label, s)
		}
		j.Wait()
	}
	if _, err := r.Start("push", "x", nil, quick); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after Close: %v, want ErrClosed", err)
	}
	free()
	if st := a.Wait(); st.State != "done" {
		t.Fatalf("A ended as %+v", st)
	}

	// A blocked job has changed nothing yet: Close drops it too, and gives no running job.
	r, _ = newJobRunner()
	blocked := make(chan struct{})
	h := startSelf(t, r, "push", func(j *Job, ctx context.Context) (any, error) {
		j.Block("w")
		close(blocked)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	<-blocked
	w, _ := r.Start("render", "W", nil, quick)
	if running, dropped := r.Close(); running != nil || len(dropped) != 2 || dropped[0] != h || dropped[1] != w {
		t.Fatalf("Close with a blocked job gave %v, %v", running, dropped)
	}
	if st := h.Wait(); st.State != "removed" {
		t.Fatalf("the blocked job ended as %+v", st)
	}
}

// Trimming the kept jobs never drops one still waiting or running.
func TestQueueTrimKeepsUnended(t *testing.T) {
	r, _ := newJobRunner()
	for i := 0; i < jobsKept; i++ { // the kept ended jobs are full
		j, _ := r.Start("push", "x", nil, quick)
		j.Wait()
	}
	blocked := make(chan struct{})
	jobs := []*Job{startSelf(t, r, "push", func(j *Job, ctx context.Context) (any, error) {
		j.Block("w")
		close(blocked)
		<-ctx.Done()
		return nil, ctx.Err()
	})}
	<-blocked
	for i := 0; i < 25; i++ {
		j, err := r.Start("render", "x", json.RawMessage(fmt.Sprintf(`{"n":%d}`, i)), quick)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, j)
	}
	check := func() {
		t.Helper()
		q := r.Queue()
		if len(q) != len(jobs) {
			t.Fatalf("the queue holds %d jobs, want %d", len(q), len(jobs))
		}
		for i, j := range jobs {
			if r.Get(j.Summary().ID) != j || q[i].ID != j.Summary().ID || q[i].Position != i {
				t.Fatalf("job %d: Get %v, queue %+v", i, r.Get(j.Summary().ID), q[i])
			}
		}
	}
	check()
	if err := r.Remove(jobs[25].Summary().ID); err != nil { // one more ended job, so a trim
		t.Fatal(err)
	}
	jobs = jobs[:25]
	check()
	if n := len(r.Recent(100)); n != jobsKept {
		t.Fatalf("%d ended jobs kept, want %d", n, jobsKept)
	}
	r.Close()
	jobs[0].Wait()
}

func TestQueueRecentNewestFirst(t *testing.T) {
	r, _ := newJobRunner()
	a, freeA := blocker(t, r, "push", "")
	b, _ := r.Start("render", "B", nil, quick)
	c, _ := r.Start("doctor", "C", nil, quick)
	if got := r.Recent(10); got == nil || len(got) != 0 {
		t.Fatalf("Recent before any end: %#v, want empty", got)
	}
	freeA()
	c.Wait()
	blocker(t, r, "clean", "")                                   // running
	if _, err := r.Start("prune", "E", nil, quick); err != nil { // waiting
		t.Fatal(err)
	}
	var ids []string
	for _, s := range r.Recent(10) {
		ids = append(ids, s.ID)
	}
	want := []string{c.Summary().ID, b.Summary().ID, a.Summary().ID}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("Recent gave %v, want %v", ids, want)
	}
	if got := r.Recent(2); len(got) != 2 || got[0].ID != want[0] {
		t.Fatalf("Recent(2) gave %+v", got)
	}
}

func TestServeEventsWaiting(t *testing.T) {
	r, _ := newJobRunner()
	srv := httptest.NewServer(http.HandlerFunc(r.ServeEvents))
	defer srv.Close()
	_, freeA := blocker(t, r, "push", "")
	_, freeB := blocker(t, r, "render", "")
	release := make(chan struct{})
	c, err := r.Start("doctor", "C", nil, func(_ context.Context, log io.Writer) (any, error) {
		<-release // quiet until the test has seen it start
		io.WriteString(log, "x\n")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	br := subscribeJob(t, srv, c, "")
	if e := readJobEvent(t, br); e != (jobEvent{"state", "", `{"state":"waiting","position":2}`}) {
		t.Fatalf("first event %v, want waiting at 2", e)
	}
	freeA()
	if e := readJobEvent(t, br); e != (jobEvent{"state", "", `{"state":"waiting","position":1}`}) {
		t.Fatalf("after A %v, want waiting at 1", e)
	}
	freeB()
	if e := readJobEvent(t, br); e != runningEvent {
		t.Fatalf("after B %v, want running", e)
	}
	close(release)
	got := readJobEvents(t, br)
	want := []jobEvent{{"line", "1", `"x"`}, {"done", "", `{"ok":true,"result":null,"error":"","state":"done"}`}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("then:\n got %v\nwant %v", got, want)
	}
}

func TestServeEventsBlocked(t *testing.T) {
	r, _ := newJobRunner()
	srv := httptest.NewServer(http.HandlerFunc(r.ServeEvents))
	defer srv.Close()
	blocked, unblock, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	j := startSelf(t, r, "push", func(j *Job, _ context.Context) (any, error) {
		j.Block("Waiting for the automatic backup to finish")
		close(blocked)
		<-unblock
		j.Unblock()
		<-release
		return nil, nil
	})
	<-blocked
	br := subscribeJob(t, srv, j, "")
	if e := readJobEvent(t, br); e != (jobEvent{"state", "", `{"state":"blocked","position":0,"wait":"Waiting for the automatic backup to finish"}`}) {
		t.Fatalf("first event %v, want blocked with its text", e)
	}
	close(unblock)
	if e := readJobEvent(t, br); e != runningEvent {
		t.Fatalf("after Unblock %v, want running", e)
	}
	close(release)
	if got := readJobEvents(t, br); len(got) != 1 || got[0].Event != "done" {
		t.Fatalf("then %v, want only done", got)
	}
}

func TestRunnerStreamsLinesInOrder(t *testing.T) {
	r, _ := newJobRunner()
	srv := httptest.NewServer(http.HandlerFunc(r.ServeEvents))
	defer srv.Close()
	release := make(chan struct{})
	j, err := r.Start("push", "Back up now", nil, func(_ context.Context, log io.Writer) (any, error) {
		<-release
		io.WriteString(log, "a\nb")
		io.WriteString(log, "\n")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	br := subscribeJob(t, srv, j, "")
	close(release)
	got := readJobEvents(t, br)
	want := []jobEvent{runningEvent, {"line", "1", `"a"`}, {"line", "2", `"b"`}, {"done", "", `{"ok":true,"result":null,"error":"","state":"done"}`}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events:\n got %v\nwant %v", got, want)
	}
}

func TestRunnerReplaysForLateSubscriber(t *testing.T) {
	r, _ := newJobRunner()
	srv := httptest.NewServer(http.HandlerFunc(r.ServeEvents))
	defer srv.Close()
	wrote, release := make(chan struct{}), make(chan struct{})
	j, err := r.Start("import", "Bring in work", nil, func(_ context.Context, log io.Writer) (any, error) {
		io.WriteString(log, "one\ntwo\nthree\n")
		close(wrote)
		<-release
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-wrote

	all := subscribeJob(t, srv, j, "")
	if e := readJobEvent(t, all); e != runningEvent {
		t.Fatalf("first event %v, want running", e)
	}
	for i, want := range []string{`"one"`, `"two"`, `"three"`} {
		if e := readJobEvent(t, all); e.Event != "line" || e.Data != want || e.ID != fmt.Sprint(i+1) {
			t.Fatalf("event %d: %+v, want line %s", i, e, want)
		}
	}
	resumed := subscribeJob(t, srv, j, "2")
	if e := readJobEvent(t, resumed); e != runningEvent {
		t.Fatalf("resumed first event %v, want running", e)
	}
	if e := readJobEvent(t, resumed); e.Event != "line" || e.Data != `"three"` || e.ID != "3" {
		t.Fatalf("after Last-Event-ID 2: %+v, want line \"three\"", e)
	}

	close(release)
	for _, br := range []*bufio.Reader{all, resumed} {
		if got := readJobEvents(t, br); len(got) != 1 || got[0].Event != "done" {
			t.Fatalf("after the replay: %v, want only done", got)
		}
	}
}

func TestRunnerProgressEvents(t *testing.T) {
	r, _ := newJobRunner()
	srv := httptest.NewServer(http.HandlerFunc(r.ServeEvents))
	defer srv.Close()
	release := make(chan struct{})
	j, err := r.Start("clean", "Remove copies", nil, func(_ context.Context, log io.Writer) (any, error) {
		<-release
		io.WriteString(log, "x 1/3\rx 2/3\r")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	br := subscribeJob(t, srv, j, "")
	close(release)
	got := readJobEvents(t, br)
	want := []jobEvent{runningEvent, {"progress", "", `"x 1/3"`}, {"progress", "", `"x 2/3"`}, {"done", "", `{"ok":true,"result":null,"error":"","state":"done"}`}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events:\n got %v\nwant %v", got, want)
	}
	if lines := j.Wait().Lines; len(lines) != 0 {
		t.Fatalf("progress was stored as lines: %q", lines)
	}
}

func TestRunnerKeepsProgressInOrderWithLines(t *testing.T) {
	r, _ := newJobRunner()
	srv := httptest.NewServer(http.HandlerFunc(r.ServeEvents))
	defer srv.Close()
	release := make(chan struct{})
	j, err := r.Start("clean", "Remove copies", nil, func(_ context.Context, log io.Writer) (any, error) {
		<-release
		io.WriteString(log, "p1\rfirst\np2\rsecond\n")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	br := subscribeJob(t, srv, j, "")
	close(release)
	var got []string
	for _, e := range readJobEvents(t, br) {
		got = append(got, e.Event+" "+e.Data)
	}
	want := `state {"state":"running","position":0}|progress "p1"|line "first"|progress "p2"|line "second"|done {"ok":true,"result":null,"error":"","state":"done"}`
	if strings.Join(got, "|") != want {
		t.Fatalf("events:\n got %s\nwant %s", strings.Join(got, "|"), want)
	}
}

func TestRunnerRecoversPanic(t *testing.T) {
	var gotErr string
	rec := &jobLogRecorder{}
	r := NewRunner(func(err error) string { gotErr = err.Error(); return jobPlainText }, rec.logf)
	j, err := r.Start("prune", "Delete", nil, func(context.Context, io.Writer) (any, error) { panic("boom") })
	if err != nil {
		t.Fatal(err)
	}
	st := j.Wait()
	if st.Running || st.OK || st.Error != jobPlainText {
		t.Fatalf("a panicking job ended as %+v", st)
	}
	if gotErr != "panicked: boom" {
		t.Fatalf("plain got %q, want %q", gotErr, "panicked: boom")
	}
	if !strings.Contains(rec.text(), "panicked: boom") {
		t.Fatalf("the panic was not logged: %q", rec.text())
	}
	next, err := r.Start("push", "Back up now", nil, func(context.Context, io.Writer) (any, error) { return nil, nil })
	if err != nil {
		t.Fatalf("Start after a panic: %v", err)
	}
	next.Wait()
}

func TestRunnerPlainErrorOnly(t *testing.T) {
	r, rec := newJobRunner()
	raw := "open /x/secret/y: permission denied"
	j, err := r.Start("restore", "Restore", nil, func(_ context.Context, log io.Writer) (any, error) {
		io.WriteString(log, "working\n")
		return nil, errors.New(raw)
	})
	if err != nil {
		t.Fatal(err)
	}
	j.Wait()
	w := httptest.NewRecorder()
	r.ServeEvents(w, httptest.NewRequest("GET", "/api/jobs/events?id="+j.State().ID, nil))
	body := w.Body.String()
	if strings.Contains(body, "secret") {
		t.Fatalf("the raw error reached the page: %q", body)
	}
	want := "event: done\ndata: {\"ok\":false,\"result\":null,\"error\":\"That didn't work. The details are in the log on the Settings page.\",\"state\":\"failed\"}\n\n"
	if !strings.HasSuffix(body, want) {
		t.Fatalf("body %q\ndoes not end with %q", body, want)
	}
	if !strings.Contains(rec.text(), raw) {
		t.Fatalf("the raw error was not logged: %q", rec.text())
	}
}

func TestRunnerKeepsTheLastLines(t *testing.T) {
	r, _ := newJobRunner()
	j, err := r.Start("push", "Back up now", nil, func(_ context.Context, log io.Writer) (any, error) {
		for i := 1; i <= 10001; i++ {
			fmt.Fprintf(log, "l%d\n", i)
		}
		io.WriteString(log, "no newline")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	lines := j.Wait().Lines
	if len(lines) != 10000 || lines[0] != "… 3 earlier lines" || lines[1] != "l4" || lines[9998] != "l10001" || lines[9999] != "no newline" {
		t.Fatalf("%d lines, first %q %q, last %q %q", len(lines), lines[0], lines[1], lines[len(lines)-2], lines[len(lines)-1])
	}

	// A client resuming inside the kept window gets no marker.
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/?id="+j.State().ID, nil)
	req.Header.Set("Last-Event-ID", "10000")
	r.ServeEvents(w, req)
	if !strings.HasPrefix(w.Body.String(), "event: line\nid: 10001\ndata: \"l10001\"\n\nevent: line\nid: 10002\ndata: \"no newline\"\n\nevent: done\n") {
		t.Fatalf("resumed body: %q", w.Body.String())
	}

	// A Last-Event-ID past the end gives just done.
	w = httptest.NewRecorder()
	req.Header.Set("Last-Event-ID", "99999")
	r.ServeEvents(w, req)
	if !strings.HasPrefix(w.Body.String(), "event: done\n") {
		t.Fatalf("body past the end: %q", w.Body.String())
	}
}

func TestRunnerKeepsTheLast20Jobs(t *testing.T) {
	r, _ := newJobRunner()
	var ids []string
	for i := 0; i < 21; i++ {
		j, err := r.Start("push", "Back up now", nil, func(context.Context, io.Writer) (any, error) { return nil, nil })
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.Wait().ID)
	}
	if r.Get(ids[0]) != nil || r.Get(ids[1]) == nil || r.Get(ids[20]) == nil {
		t.Fatal("want the oldest of 21 jobs dropped and the other 20 kept")
	}
}

func TestRunnerSurvivesADisconnectedBrowser(t *testing.T) {
	r, _ := newJobRunner()
	release := make(chan struct{})
	j, err := r.Start("import", "Bring in work", nil, func(_ context.Context, log io.Writer) (any, error) {
		<-release
		io.WriteString(log, "still here\n")
		return "done", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		r.ServeEvents(httptest.NewRecorder(), httptest.NewRequest("GET", "/?id="+j.State().ID, nil).WithContext(ctx))
	}()
	cancel()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end when the browser went away")
	}
	if !r.Busy() {
		t.Fatal("the job stopped with the browser")
	}
	close(release)
	if st := j.Wait(); !st.OK || st.Result != "done" || len(st.Lines) != 1 {
		t.Fatalf("job ended as %+v", st)
	}

	w := httptest.NewRecorder()
	r.ServeEvents(w, httptest.NewRequest("GET", "/?id=nope", nil))
	if w.Code != 404 {
		t.Fatalf("unknown job: %d, want 404", w.Code)
	}
}

// Starts at the same moment, each a different request, all run, one at a time.
func TestRunnerConcurrentStartsRunOneAtATime(t *testing.T) {
	r, _ := newJobRunner()
	ready := make(chan struct{})
	var now atomic.Int32
	var overlap atomic.Bool
	got := make([]*Job, 16)
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-ready
			j, err := r.Start("push", "Back up now", json.RawMessage(fmt.Sprintf(`{"n":%d}`, i)), func(context.Context, io.Writer) (any, error) {
				if now.Add(1) > 1 {
					overlap.Store(true)
				}
				time.Sleep(time.Millisecond)
				now.Add(-1)
				return nil, nil
			})
			if err != nil {
				t.Error(err)
			}
			got[i] = j
		}(i)
	}
	close(ready)
	wg.Wait()
	seen := map[*Job]bool{}
	for _, j := range got {
		if st := j.Wait(); st.State != "done" {
			t.Fatalf("job ended as %+v", st)
		}
		seen[j] = true
	}
	if len(seen) != 16 || overlap.Load() {
		t.Fatalf("%d jobs, two at once %v: want 16, one at a time", len(seen), overlap.Load())
	}
}

func TestRunnerBoundsLongText(t *testing.T) {
	r, _ := newJobRunner()
	wrote, release := make(chan struct{}), make(chan struct{})
	long := strings.Repeat("é", 1<<19) // 1 MiB, two bytes a rune
	j, err := r.Start("push", "Back up now", nil, func(_ context.Context, log io.Writer) (any, error) {
		io.WriteString(log, long[:1<<19])
		io.WriteString(log, long[1<<19:])
		close(wrote)
		<-release
		io.WriteString(log, long+"\r"+long+"\n")
		io.WriteString(log, long) // no newline: becomes the last line when the job ends
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-wrote
	j.mu.Lock()
	held := len(j.partial)
	j.mu.Unlock()
	if held > jobTextMax+1 {
		t.Fatalf("a 1 MiB partial line holds %d bytes, want at most %d", held, jobTextMax+1)
	}
	close(release)
	st := j.Wait()
	if len(st.Lines) != 2 {
		t.Fatalf("%d lines, want 2", len(st.Lines))
	}
	for i, l := range st.Lines {
		if len(l) > jobTextMax || !strings.HasSuffix(l, "…") || !utf8.ValidString(l) {
			t.Fatalf("line %d: %d bytes, ends %q, valid UTF-8 %v", i, len(l), l[len(l)-8:], utf8.ValidString(l))
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if p := j.progress[len(j.progress)-1].text; len(p) > jobTextMax || !strings.HasSuffix(p, "…") {
		t.Fatalf("progress text: %d bytes", len(p))
	}
}

func TestRunnerSkipsEmptyProgress(t *testing.T) {
	r, _ := newJobRunner()
	srv := httptest.NewServer(http.HandlerFunc(r.ServeEvents))
	defer srv.Close()
	release := make(chan struct{})
	j, err := r.Start("clean", "Remove copies", nil, func(_ context.Context, log io.Writer) (any, error) {
		<-release
		// clean's counter puts \r first
		io.WriteString(log, "\rcomparing copies: 1/2")
		io.WriteString(log, "\rcomparing copies: 2/2\n")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	br := subscribeJob(t, srv, j, "")
	close(release)
	var got []string
	for _, e := range readJobEvents(t, br) {
		got = append(got, e.Event+" "+e.Data)
	}
	want := `state {"state":"running","position":0}|progress "comparing copies: 1/2"|line "comparing copies: 2/2"|done {"ok":true,"result":null,"error":"","state":"done"}`
	if strings.Join(got, "|") != want {
		t.Fatalf("events:\n got %s\nwant %s", strings.Join(got, "|"), want)
	}
}

func TestRunnerLogsThePanicStack(t *testing.T) {
	r, rec := newJobRunner()
	j, err := r.Start("prune", "Delete", nil, func(context.Context, io.Writer) (any, error) { panic("boom") })
	if err != nil {
		t.Fatal(err)
	}
	st := j.Wait()
	if !strings.Contains(rec.text(), "goroutine ") || !strings.Contains(rec.text(), "jobs_test.go") {
		t.Fatalf("the log has no stack: %q", rec.text())
	}
	if st.Error != jobPlainText {
		t.Fatalf("the page got %q", st.Error)
	}
}

func TestRunnerPingsAnIdleStream(t *testing.T) {
	old := jobPingEvery
	jobPingEvery = 20 * time.Millisecond
	t.Cleanup(func() { jobPingEvery = old })
	r, _ := newJobRunner()
	srv := httptest.NewServer(http.HandlerFunc(r.ServeEvents))
	defer srv.Close()
	release := make(chan struct{})
	j, err := r.Start("push", "Back up now", nil, func(context.Context, io.Writer) (any, error) { <-release; return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	br := subscribeJob(t, srv, j, "")
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended before a ping: %v", err)
		}
		if l == ": ping\n" {
			break
		}
	}
	close(release)
	if got := readJobEvents(t, br); got[len(got)-1].Event != "done" {
		t.Fatalf("after the ping: %v", got)
	}
}

func TestRunnerFlushFailureIsLoggedOnce(t *testing.T) {
	r, rec := newJobRunner()
	j, err := r.Start("push", "Back up now", nil, func(context.Context, io.Writer) (any, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	j.Wait()
	for i := 0; i < 2; i++ {
		r.ServeEvents(noFlushWriter{httptest.NewRecorder()}, httptest.NewRequest("GET", "/?id="+j.State().ID, nil))
	}
	if n := strings.Count(rec.text(), "cannot stream"); n != 1 {
		t.Fatalf("logged %d times: %q", n, rec.text())
	}
}

// noFlushWriter hides the recorder's Flush, as a wrapping ResponseWriter would.
type noFlushWriter struct{ w *httptest.ResponseRecorder }

func (n noFlushWriter) Header() http.Header         { return n.w.Header() }
func (n noFlushWriter) Write(b []byte) (int, error) { return n.w.Write(b) }
func (n noFlushWriter) WriteHeader(code int)        { n.w.WriteHeader(code) }

func TestRunnerCloseRefusesNewJobs(t *testing.T) {
	r, _ := newJobRunner()
	if running, dropped := r.Close(); running != nil || dropped != nil {
		t.Fatalf("Close on an idle runner gave %v, %v", running, dropped)
	}
	if j, err := r.Start("push", "Back up now", nil, func(context.Context, io.Writer) (any, error) { return nil, nil }); !errors.Is(err, ErrClosed) || j != nil {
		t.Fatalf("Start after Close: %v, %v, want ErrClosed", j, err)
	}

	r, _ = newJobRunner()
	block := make(chan struct{})
	a, err := r.Start("import", "Bring in work", nil, func(context.Context, io.Writer) (any, error) { <-block; return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Close(); got != a {
		t.Fatalf("Close gave %v, want the running job", got)
	}
	if _, err := r.Start("push", "Back up now", nil, func(context.Context, io.Writer) (any, error) { return nil, nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after Close during a job: %v, want ErrClosed", err)
	}
	close(block)
	if st := a.Wait(); !st.OK {
		t.Fatalf("the running job did not finish: %+v", st)
	}
	if _, err := r.Start("push", "Back up now", nil, func(context.Context, io.Writer) (any, error) { return nil, nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after the job ended: %v, want ErrClosed", err)
	}
}

// Summary is what /api/state polls: no lines, and running turns false when the job ends.
func TestJobSummaryHasNoLog(t *testing.T) {
	r, _ := newJobRunner()
	block := make(chan struct{})
	j, err := r.Start("push", "Back up now", nil, func(_ context.Context, log io.Writer) (any, error) {
		fmt.Fprintln(log, "a line")
		<-block
		return "result", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := j.Summary(); got.ID != "1" || got.Action != "push" || got.Label != "Back up now" || !got.Running || got.State != "running" {
		t.Errorf("Summary during the job = %+v", got)
	}
	close(block)
	j.Wait()
	if j.Summary().Running {
		t.Error("Summary says running after the job ended")
	}
}

// A screen that opens while a job runs is shown where it is now: the latest progress
// text first, not the ones before it, and not nothing until the next one.
func TestRunnerSendsTheLatestProgressToALateViewer(t *testing.T) {
	r, _ := newJobRunner()
	srv := httptest.NewServer(http.HandlerFunc(r.ServeEvents))
	defer srv.Close()
	written, release := make(chan struct{}), make(chan struct{})
	j, err := r.Start("push", "Back up now", nil, func(_ context.Context, log io.Writer) (any, error) {
		io.WriteString(log, "copying conversations: 1/3\rcopying conversations: 2/3\r")
		close(written)
		<-release
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-written
	br := subscribeJob(t, srv, j, "")
	if e := readJobEvent(t, br); e != runningEvent {
		t.Fatalf("first event %v, want running", e)
	}
	if e := readJobEvent(t, br); e.Event != "progress" || e.Data != `"copying conversations: 2/3"` {
		t.Fatalf("first event %v, want the latest progress", e)
	}
	close(release)
	if got := readJobEvents(t, br); len(got) != 1 || got[0].Event != "done" {
		t.Fatalf("then %v, want only done", got)
	}
}

// A job running when the panel stops, which then would wait for something outside the
// line, has changed nothing: it is dropped at once, not waited for (ruling R7).
func TestBlockAfterCloseCancels(t *testing.T) {
	r, _ := newJobRunner()
	closed := make(chan struct{})
	j := startSelf(t, r, "push", func(j *Job, ctx context.Context) (any, error) {
		<-closed
		j.Block("w")
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return nil, errors.New("Block after Close left the job blocked")
		}
	})
	if running, dropped := r.Close(); running != j || len(dropped) != 0 {
		t.Fatalf("Close gave running %v, dropped %v; want the job running", running, dropped)
	}
	close(closed)
	st := j.Wait()
	if st.State != "removed" || st.OK || st.Running || st.Error != "" || st.Wait != "" {
		t.Errorf("the job ended as %+v, want removed", st.Summary)
	}
	if q := r.Queue(); len(q) != 0 {
		t.Errorf("the queue holds %+v after the job ended", q)
	}
}
