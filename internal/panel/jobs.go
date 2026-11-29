package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

var (
	// ErrClosed is Start's answer after Close.
	ErrClosed = errors.New("the panel is stopping")
	// ErrNotFound is Remove's answer for a job not in line: unknown, or ended.
	ErrNotFound = errors.New("the job is not in line")
	// ErrStarted is Remove's answer for a running job: actions have no safe cancel.
	ErrStarted = errors.New("the job has started")
)

// A job's states. A waiting job is in line. The current job is running, or blocked:
// waiting for something outside the line, such as the archive lock.
const (
	stateWaiting = "waiting"
	stateBlocked = "blocked"
	stateRunning = "running"
	stateDone    = "done"
	stateFailed  = "failed"
	stateRemoved = "removed"
)

const (
	jobsKept        = 20
	jobLinesKept    = 10000
	jobProgressKept = 16       // progress texts a slow stream can still catch up on
	jobTextMax      = 64 << 10 // bytes in one line or progress text, "…" included
)

var jobPingEvery = 15 * time.Second // a var so a test can shorten it

// Func is a job's work. Its ctx is cancelled when the job is removed or dropped while
// blocked.
type Func func(ctx context.Context, log io.Writer) (any, error)

// Summary is a job without its log or result, for views polled often: the log comes
// from ServeEvents, the result from its done event (Ruling P47).
type Summary struct {
	ID       string          `json:"id"`
	Action   string          `json:"action"`
	Label    string          `json:"label"`
	Running  bool            `json:"running"` // running or blocked
	State    string          `json:"state"`
	Position int             `json:"position"` // 0 for the current job, n for the nth waiting one
	Wait     string          `json:"wait,omitempty"`
	OK       bool            `json:"ok"`
	Error    string          `json:"error,omitempty"`
	Body     json.RawMessage `json:"body,omitempty"`
	QueuedAt time.Time       `json:"queuedAt"`
	EndedAt  *time.Time      `json:"endedAt,omitempty"`
}

// State is a job as the page sees it: its summary, result and log.
type State struct {
	Summary
	Result any      `json:"result"`
	Lines  []string `json:"lines"`
}

// Runner runs one job at a time, first in first out, and keeps the last few ended.
type Runner struct {
	plain func(error) string
	logf  func(string, ...any)

	mu     sync.Mutex
	seq    int
	cur    *Job   // running or blocked, or removed while blocked and its fn not yet back
	line   []*Job // waiting, oldest first
	ended  []*Job // the last jobsKept ended, oldest first
	closed bool

	flushFailed sync.Once // a writer that cannot flush fails every request alike
}

// NewRunner makes a runner. plain turns a job's error into the sentence the page
// shows; the raw error goes only to logf.
func NewRunner(plain func(error) string, logf func(string, ...any)) *Runner {
	return &Runner{plain: plain, logf: logf}
}

// Job is one run of an action, with its log.
type Job struct {
	id, action, label string
	body              json.RawMessage
	fn                Func
	queuedAt          time.Time

	mu       sync.Mutex
	state    string
	position int
	wait     string
	cancel   context.CancelFunc // set when the job becomes current
	closing  bool               // running when the runner closed: a Block drops it
	endedAt  *time.Time
	lines    []string // a ring of the last jobLinesKept lines
	total    int      // lines ever written; line n (from 1) is lines[(n-1)%jobLinesKept]
	partial  []byte   // text not yet ended by \n or \r
	progress []progressText
	progN    int // progress texts ever written
	ok       bool
	result   any
	errText  string
	changed  chan struct{} // closed and replaced on every change
	done     chan struct{}
}

type progressText struct {
	after int // lines written before it, to keep it in order with them
	text  string
}

// jobLog is the writer a job's fn gets; Job itself is not a writer.
type jobLog struct{ j *Job }

func (l jobLog) Write(p []byte) (int, error) { return l.j.write(p) }

// Start puts fn in line as a job, which runs once the jobs before it have ended. The
// same action with equal body bytes as a waiting or current job gives that job, so a
// double click or a second tab runs it once. After Close it returns nil and ErrClosed.
// fn may run before Start returns: a fn that needs its own job must wait for it.
func (r *Runner) Start(action, label string, body json.RawMessage, fn Func) (*Job, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		body = nil // the same request as none, and a Summary could not encode it
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrClosed
	}
	if j := r.cur; j != nil && j.is(action, body) && j.Summary().Running {
		return j, nil
	}
	for _, j := range r.line {
		if j.is(action, body) {
			return j, nil
		}
	}
	r.seq++
	j := &Job{id: strconv.Itoa(r.seq), action: action, label: label, body: body, fn: fn,
		queuedAt: time.Now(), state: stateWaiting, position: len(r.line) + 1,
		changed: make(chan struct{}), done: make(chan struct{})}
	r.line = append(r.line, j)
	r.next()
	return j, nil
}

func (j *Job) is(action string, body json.RawMessage) bool {
	return j.action == action && bytes.Equal(j.body, body)
}

// next makes the head of the line current when no job is. r.mu is held.
func (r *Runner) next() {
	if r.cur != nil || len(r.line) == 0 {
		return
	}
	j := r.line[0]
	r.line = append(r.line[:0:0], r.line[1:]...)
	ctx, cancel := context.WithCancel(context.Background())
	j.mu.Lock()
	j.state, j.position, j.cancel = stateRunning, 0, cancel
	j.notify()
	j.mu.Unlock()
	r.cur = j
	r.renumber()
	go r.run(ctx, j)
}

// renumber gives each waiting job its place, and tells its viewers when it moved.
// r.mu is held.
func (r *Runner) renumber() {
	for i, j := range r.line {
		j.mu.Lock()
		if j.position != i+1 {
			j.position = i + 1
			j.notify()
		}
		j.mu.Unlock()
	}
}

func (r *Runner) run(ctx context.Context, j *Job) {
	var res any
	var err error
	var stack []byte
	func() {
		defer func() {
			if p := recover(); p != nil {
				err, stack = fmt.Errorf("panicked: %v", p), debug.Stack()
			}
		}()
		res, err = j.fn(ctx, jobLog{j})
	}()
	text := ""
	if stack != nil {
		r.logf("PANEL: %s: %v\n%s", j.action, err, stack) // the stack goes to the log only
	} else if err != nil {
		r.logf("PANEL: %s: %v", j.action, err)
	}
	if err != nil {
		text = r.plain(err)
	}

	// Under both locks, so whoever sees the job done also finds it out of the runner.
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cur = nil
	j.mu.Lock()
	if len(j.partial) > 0 {
		j.addLine(clipText(j.partial))
		j.partial = nil
	}
	switch {
	case j.state == stateRemoved && err != nil: // removed while blocked: fn gave up on its ctx
		text = ""
	case err != nil:
		j.state = stateFailed
	default:
		j.state = stateDone
	}
	j.ok, j.result, j.errText = err == nil, res, text
	j.end()
	j.mu.Unlock()
	j.cancel()
	r.keep(j)
	r.next()
}

// end marks the job ended. j.mu is held.
func (j *Job) end() {
	now := time.Now()
	j.endedAt, j.position, j.wait = &now, 0, ""
	j.notify()
	close(j.done)
}

// keep files an ended job, dropping the oldest ended past jobsKept. A job waiting or
// current is never among them. r.mu is held.
func (r *Runner) keep(j *Job) {
	r.ended = append(r.ended, j)
	if len(r.ended) > jobsKept {
		r.ended = append([]*Job(nil), r.ended[len(r.ended)-jobsKept:]...)
	}
}

// drop ends a waiting job, taken out of line, as removed. r.mu is held.
func (r *Runner) drop(j *Job) {
	j.mu.Lock()
	j.state = stateRemoved
	j.end()
	j.mu.Unlock()
	r.keep(j)
}

// removeBlocked marks a blocked job, or one about to block, removed and cancels its
// ctx; it ends when its fn returns. j.mu is held.
func (j *Job) removeBlocked() {
	j.state, j.wait = stateRemoved, ""
	j.cancel()
	j.notify()
}

// Remove takes a waiting job out of line, or drops a blocked one by cancelling its
// ctx. A running job runs to its end: ErrStarted. An unknown or ended one gives
// ErrNotFound.
func (r *Runner) Remove(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, j := range r.line {
		if j.id == id {
			r.line = append(r.line[:i:i], r.line[i+1:]...)
			r.drop(j)
			r.renumber()
			return nil
		}
	}
	if j := r.cur; j != nil && j.id == id {
		j.mu.Lock()
		defer j.mu.Unlock()
		switch j.state {
		case stateBlocked:
			j.removeBlocked()
			return nil
		case stateRunning:
			return ErrStarted
		}
	}
	return ErrNotFound
}

// Close refuses every later Start and drops the jobs that have changed nothing: the
// waiting ones, and a blocked current one. It gives the running job, or nil, so the
// panel can stop now or after that job, and the dropped ones, to name them. A running
// job that blocks afterwards is dropped by Block.
func (r *Runner) Close() (running *Job, dropped []*Job) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if j := r.cur; j != nil {
		j.mu.Lock()
		switch j.state {
		case stateRunning:
			running, j.closing = j, true
		case stateBlocked:
			j.removeBlocked()
			dropped = append(dropped, j)
		}
		j.mu.Unlock()
	}
	for _, j := range r.line {
		r.drop(j)
		dropped = append(dropped, j)
	}
	r.line = nil
	return running, dropped
}

// Busy reports a job current or waiting.
func (r *Runner) Busy() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cur != nil || len(r.line) > 0
}

// Current is the running or blocked job, or nil.
func (r *Runner) Current() *Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cur
}

// Queue is the current job, then the waiting ones in order.
func (r *Runner) Queue() []Summary {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Summary{}
	if r.cur != nil {
		if s := r.cur.Summary(); s.State != stateRemoved { // removed while blocked: out of line
			out = append(out, s)
		}
	}
	for _, j := range r.line {
		out = append(out, j.Summary())
	}
	return out
}

// Recent is up to n ended jobs, newest first.
func (r *Runner) Recent(n int) []Summary {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Summary{}
	for i := len(r.ended) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, r.ended[i].Summary())
	}
	return out
}

// Get finds a current or waiting job, or one of the last jobsKept ended, or gives nil.
func (r *Runner) Get(id string) *Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil && r.cur.id == id {
		return r.cur
	}
	for _, list := range [][]*Job{r.line, r.ended} {
		for _, j := range list {
			if j.id == id {
				return j
			}
		}
	}
	return nil
}

// Block marks the running job as waiting for something outside the line, which text
// names. It stays at the head of the line; Remove and Close drop it by cancelling its
// ctx. Once Close has run, a job that would wait has changed nothing and is dropped
// at once the same way, so a stopping panel does not wait for it.
func (j *Job) Block(text string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch {
	case !j.live():
	case j.closing:
		j.removeBlocked()
	default:
		j.state, j.wait = stateBlocked, text
		j.notify()
	}
}

// Unblock marks a blocked job running again. A job removed while blocked stays
// removed, so its fn checks ctx after Unblock, before it changes anything.
func (j *Job) Unblock() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.state == stateBlocked {
		j.state, j.wait = stateRunning, ""
		j.notify()
	}
}

// live reports a job whose fn runs and may write: running or blocked. j.mu is held.
func (j *Job) live() bool { return j.state == stateRunning || j.state == stateBlocked }

func (j *Job) State() State {
	j.mu.Lock()
	defer j.mu.Unlock()
	lines, _ := j.linesAfter(0)
	return State{Summary: j.summary(), Result: j.result, Lines: lines}
}

// Summary copies no lines, so it holds the job's lock only briefly.
func (j *Job) Summary() Summary {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.summary()
}

// summary is Summary with j.mu held.
func (j *Job) summary() Summary {
	return Summary{ID: j.id, Action: j.action, Label: j.label, Running: j.live(),
		State: j.state, Position: j.position, Wait: j.wait, OK: j.ok, Error: j.errText,
		Body: j.body, QueuedAt: j.queuedAt, EndedAt: j.endedAt}
}

// Label needs no lock: it never changes.
func (j *Job) Label() string { return j.label }

// Wait blocks until the job ends and gives its final state.
func (j *Job) Wait() State {
	<-j.done
	return j.State()
}

// write splits p into lines (ended by \n) and progress (ended by \r).
func (j *Job) write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.live() {
		return len(p), nil // a goroutine fn left behind; the log is closed
	}
	for rest := p; ; {
		i := bytes.IndexAny(rest, "\r\n")
		if i < 0 {
			j.partial = appendText(j.partial, rest)
			break
		}
		text := clipText(appendText(j.partial, rest[:i]))
		j.partial = j.partial[:0]
		if rest[i] == '\n' {
			j.addLine(text)
		} else if text != "" { // clean's counter starts with \r; an empty one would blank the page's
			j.progress = append(j.progress, progressText{j.total, text})
			if len(j.progress) > jobProgressKept {
				j.progress = j.progress[1:]
			}
			j.progN++
		}
		rest = rest[i+1:]
	}
	j.notify()
	return len(p), nil
}

// appendText adds b to an unfinished text, keeping at most one byte past
// jobTextMax: enough for clipText to know the text is too long.
func appendText(buf, b []byte) []byte {
	if room := jobTextMax + 1 - len(buf); len(b) > room {
		b = b[:max(room, 0)]
	}
	return append(buf, b...)
}

// clipText cuts a text longer than jobTextMax at a rune boundary and ends it with "…".
func clipText(b []byte) string {
	if len(b) <= jobTextMax {
		return string(b)
	}
	cut := jobTextMax - len("…")
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	return string(b[:cut]) + "…"
}

func (j *Job) addLine(s string) {
	if len(j.lines) < jobLinesKept {
		j.lines = append(j.lines, s)
	} else {
		j.lines[j.total%jobLinesKept] = s
	}
	j.total++
}

// linesAfter gives the kept lines numbered above n and the number of the first.
// Once lines have been dropped, the oldest kept one says how many are not shown.
func (j *Job) linesAfter(n int) ([]string, int) {
	first := j.total - len(j.lines) + 1
	if n < first-1 {
		n = first - 1
	}
	out := make([]string, 0, max(j.total-n, 0)) // n may be past the end: a forged Last-Event-ID
	for s := n + 1; s <= j.total; s++ {
		if s == first && first > 1 {
			out = append(out, fmt.Sprintf("… %d earlier lines", first))
		} else {
			out = append(out, j.lines[(s-1)%jobLinesKept])
		}
	}
	return out, n + 1
}

func (j *Job) notify() {
	close(j.changed)
	j.changed = make(chan struct{})
}

// ServeEvents streams job ?id= as server-sent events: until the job ends, a state event
// first and on every change of state, place or wait text; the stored lines after
// Last-Event-ID, then live lines and progress; then done.
func (r *Runner) ServeEvents(w http.ResponseWriter, req *http.Request) {
	j := r.Get(req.URL.Query().Get("id"))
	if j == nil {
		http.NotFound(w, req)
		return
	}
	lineN, _ := strconv.Atoi(req.Header.Get("Last-Event-ID"))
	j.mu.Lock()
	// Progress before the connection is history, except the latest of a job still
	// running: a screen opened mid-job shows where it is now, not nothing until the next.
	progN := j.progN
	if j.live() && progN > 0 && len(j.progress) > 0 {
		progN--
	}
	opening, show := j.stateNow()
	j.mu.Unlock()

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // a stream outlives any server write timeout
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	var sent stateEvent
	if show { // in the headers' flush: a viewer, or a reconnect, learns the state first
		writeState(w, opening)
		sent = opening
	}
	if err := rc.Flush(); err != nil {
		r.flushFailed.Do(func() { r.logf("PANEL: job events: cannot stream: %v", err) })
		return
	}
	ping := time.NewTicker(jobPingEvery)
	defer ping.Stop()

	var buf bytes.Buffer
	for {
		buf.Reset()
		j.mu.Lock()
		lines, first := j.linesAfter(lineN)
		lineN = first + len(lines) - 1
		var progress []progressText
		if skip := len(j.progress) - (j.progN - progN); skip < len(j.progress) {
			progress = append(progress, j.progress[max(skip, 0):]...)
		}
		progN = j.progN
		ended, changed := j.endedAt != nil, j.changed
		now, show := j.stateNow()
		done := struct {
			OK     bool   `json:"ok"`
			Result any    `json:"result"`
			Error  string `json:"error"`
			State  string `json:"state"`
		}{j.ok, j.result, j.errText, j.state}
		j.mu.Unlock()

		if show && now != sent {
			writeState(&buf, now)
			sent = now
		}
		for i, line := range lines {
			for len(progress) > 0 && progress[0].after < first+i {
				writeEvent(&buf, "progress", "", progress[0].text)
				progress = progress[1:]
			}
			writeEvent(&buf, "line", strconv.Itoa(first+i), line)
		}
		for _, p := range progress {
			writeEvent(&buf, "progress", "", p.text)
		}
		if ended {
			data, err := json.Marshal(done)
			if err != nil {
				r.logf("PANEL: %s: result: %v", j.action, err)
				done.Result = nil
				data, _ = json.Marshal(done)
			}
			fmt.Fprintf(&buf, "event: done\ndata: %s\n\n", data)
		}
		if buf.Len() > 0 {
			if _, err := w.Write(buf.Bytes()); err != nil || rc.Flush() != nil {
				return
			}
		}
		if ended {
			return
		}

		select {
		case <-changed:
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		case <-req.Context().Done():
			return
		}
	}
}

// stateEvent is what a job is doing, its place in line, and what it waits for.
type stateEvent struct {
	State    string `json:"state"`
	Position int    `json:"position"`
	Wait     string `json:"wait,omitempty"`
}

// stateNow gives the job's state event, and false once it has ended or was removed:
// done tells those. j.mu is held.
func (j *Job) stateNow() (stateEvent, bool) {
	return stateEvent{j.state, j.position, j.wait}, j.endedAt == nil && j.state != stateRemoved
}

func writeState(w io.Writer, e stateEvent) {
	data, _ := json.Marshal(e) // strings and an int always marshal
	fmt.Fprintf(w, "event: state\ndata: %s\n\n", data)
}

func writeEvent(buf *bytes.Buffer, event, id, text string) {
	data, _ := json.Marshal(text) // a string always marshals
	buf.WriteString("event: " + event + "\n")
	if id != "" {
		buf.WriteString("id: " + id + "\n")
	}
	buf.WriteString("data: " + string(data) + "\n\n")
}
