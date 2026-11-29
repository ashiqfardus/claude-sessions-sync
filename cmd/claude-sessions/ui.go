package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ashiqfardus/claude-sessions-sync/internal/archive"
	"github.com/ashiqfardus/claude-sessions-sync/internal/claude"
	"github.com/ashiqfardus/claude-sessions-sync/internal/panel"
)

// openBrowser shows a redirect file in the default browser; a test replaces it.
var openBrowser = panel.Open

func cmdUI(args []string) error {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	claudeDir := fs.String("claude-dir", "", "override $CLAUDE_CONFIG_DIR / ~/.claude")
	noOpen := fs.Bool("no-open", false, "print the address instead of opening the browser")
	port := fs.Int("port", 0, "listen on this port (default: a free one)")
	fromShortcut := fs.Bool("from-shortcut", false, "stop 10 minutes after the page was last open (the desktop shortcut sets it)")
	if err := parseFlags(fs, args, false); err != nil {
		return err
	}
	u, err := newUIServer(uiOpts{ClaudeDir: *claudeDir, Port: *port, NoOpen: *noOpen, FromShortcut: *fromShortcut,
		IdleAfter: 10 * time.Minute, Tick: 30 * time.Second})
	if err != nil {
		return err
	}
	if err := u.start(os.Stdout); err != nil {
		if *fromShortcut {
			u.logf("PANEL: %v", err) // a windowless start has no console: the log is the only place to say why
		}
		return err
	}
	return nil
}

type uiOpts struct {
	ClaudeDir            string
	Port                 int
	NoOpen, FromShortcut bool
	// From the shortcut, the panel stops IdleAfter after the last heartbeat; it looks every Tick.
	IdleAfter, Tick time.Duration
}

// cleanSummary is this run's last duplicates check, which Storage shows.
type cleanSummary struct {
	At     time.Time `json:"at"`
	Copies int       `json:"copies"`
	Bytes  int64     `json:"bytes"`
}

// panelFile tells a second `ui` where the running panel is and how to ask it for a key.
type panelFile struct {
	PID          int    `json:"pid"`
	Port         int    `json:"port"`
	Launch       string `json:"launch"`
	ProofKey     string `json:"proofKey"` // checks the reply to /launch; never sent
	FromShortcut bool   `json:"fromShortcut"`
}

// ownPanelFile is what this panel writes to its panel file.
func (u *uiServer) ownPanelFile() panelFile {
	return panelFile{PID: os.Getpid(), Port: u.panel.Port(), Launch: u.panel.LaunchSecret(), ProofKey: u.panel.ProofKey(), FromShortcut: u.opts.FromShortcut}
}

func panelFilePath(root string) string { return filepath.Join(root, "session-sync-base", "panel.json") }

type uiServer struct {
	root    string
	started string // RFC 3339 with nanoseconds, set once: tabs tell a restarted panel by it
	opts    uiOpts
	panel   *panel.Server
	jobs    *panel.Runner
	logf    func(string, ...any)

	stop     chan struct{} // closed when the panel is to stop
	stopOnce sync.Once

	testDelay time.Duration // CLAUDE_SESSIONS_PANEL_TEST_DELAY: every action waits this long before it starts

	mu           sync.Mutex
	lastBeat     time.Time
	stopAfterJob bool
	lastClean    *cleanSummary

	// One doctor, and one walk of the archive, at a time (Ruling P15); their answers are kept.
	health   flight[[]healthItem]
	storage  flight[storageView]
	profiles profileCache
	listings listings // the Conversations page's folder listings
}

func newUIServer(o uiOpts) (*uiServer, error) {
	root, _, err := resolveRoot(o.ClaudeDir)
	if err != nil {
		return nil, err
	}
	u := &uiServer{root: root, opts: o, started: time.Now().Format(time.RFC3339Nano), logf: newLogger(root, true, nil), stop: make(chan struct{})}
	// Only for checking the page by hand: a real screen's action can be seen running. A
	// value that is not a Go duration, or not above 0, leaves it off.
	if d, err := time.ParseDuration(os.Getenv("CLAUDE_SESSIONS_PANEL_TEST_DELAY")); err == nil && d > 0 {
		u.testDelay = d
	}
	u.jobs = panel.NewRunner(plainError, u.logf)
	if u.panel, err = panel.New(panel.Options{Routes: u.routes(), Logf: u.logf}); err != nil {
		return nil, err
	}
	return u, nil
}

// start opens a new tab on the panel already running for this profile, or starts one.
func (u *uiServer) start(out io.Writer) error {
	if u.opts.FromShortcut {
		out = io.Discard // no terminal: whatever catches the output must not get a keyed address
	}
	panel.CleanRedirects(time.Minute)
	if ok, err := reuseRunning(u.root, u.opts.NoOpen, out, u.logf); ok {
		return err
	}
	l, err := u.panel.Listen(u.opts.Port)
	if err != nil {
		// Windows reports WSAEADDRINUSE, 10048, which is not its syscall.EADDRINUSE.
		if u.opts.Port != 0 && (errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, syscall.Errno(10048))) {
			return fmt.Errorf("port %d is in use: choose another with --port, or leave it out", u.opts.Port)
		}
		return err
	}
	return u.run(l, out)
}

// run serves l until Ctrl-C, Stop, or - started from the shortcut - IdleAfter without
// a heartbeat and no job running.
func (u *uiServer) run(l net.Listener, out io.Writer) error {
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // under nohup it stays ignored
		sigs = append(sigs, syscall.SIGHUP) // the terminal was closed
	}
	ctx, cancel := signal.NotifyContext(context.Background(), sigs...)
	defer cancel()
	srv := &http.Server{Handler: u.panel.Handler(), ReadHeaderTimeout: 10 * time.Second}

	u.beat() // the start counts as a heartbeat
	pf := u.ownPanelFile()
	b, _ := json.Marshal(pf)
	if err := archive.WriteFileAtomic(panelFilePath(u.root), b, 0o600); err != nil {
		l.Close()
		return err
	}
	defer removePanelFile(u.root, pf)

	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()

	key := u.panel.NewKey()
	url := u.panel.KeyURL(key)
	if u.opts.NoOpen {
		fmt.Fprintf(out, "Open this address once: %s\n", url)
	} else {
		if path, err := panel.WriteRedirect(url); err != nil {
			u.logf("PANEL: the browser was not opened: %v", err)
		} else {
			// Deleted when its key is used, after 60 s, or at exit, whichever comes first.
			gone := func() { os.Remove(path) }
			defer gone()
			defer time.AfterFunc(time.Minute, gone).Stop()
			u.panel.OnKeyUsed(func(k string) {
				if k == key {
					gone()
				}
			})
			if err := openBrowser(path); err != nil {
				u.logf("PANEL: the browser was not opened: %v", err)
			}
		}
		fmt.Fprintf(out, "The panel is open at http://127.0.0.1:%d/ - press Ctrl-C to stop it.\nIf your browser did not open, paste this address once: %s\n", u.panel.Port(), url)
	}

	tick := time.NewTicker(u.opts.Tick)
	defer tick.Stop()
	for {
		select {
		case err := <-served:
			return err
		case <-ctx.Done():
			srv.Close() // Ctrl-C stops at once, even during a job (Ruling P12)
			return nil
		case <-u.stop:
			// An event stream whose reader stopped reading keeps its connection busy, so Shutdown gets a deadline.
			sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer scancel()
			if srv.Shutdown(sctx) != nil {
				srv.Close()
			}
			return nil
		case <-tick.C:
			panel.CleanRedirects(time.Minute) // a second `ui`'s file, which it left to this panel
			if u.opts.FromShortcut && u.idle() {
				u.stopSoon()
			}
		}
	}
}

// removePanelFile removes the panel file only if it is still this panel's: two panels
// started at once both write it, and the first to exit must not take the other's.
func removePanelFile(root string, pf panelFile) {
	var cur panelFile
	if b, err := os.ReadFile(panelFilePath(root)); err == nil && json.Unmarshal(b, &cur) == nil && cur == pf {
		os.Remove(panelFilePath(root))
	}
}

// panelAlive reports whether a panel's process still runs; a test fakes it.
var panelAlive = archive.ProcessAlive

// readPanelFile gives the panel file of the panel running for this profile, if its
// process still runs.
func readPanelFile(root string) (panelFile, bool) {
	var pf panelFile
	b, err := os.ReadFile(panelFilePath(root))
	if err != nil || json.Unmarshal(b, &pf) != nil || pf.PID <= 0 || !panelAlive(pf.PID) {
		return pf, false
	}
	return pf, true
}

// reuseRunning opens a new tab on the panel already running for this profile, and
// reports whether there is one. A stale panel file, or a panel that does not answer,
// is no panel: the caller starts a new one. So is an idle panel of another version,
// which is stopped first: after an upgrade its open tab would keep it running forever.
func reuseRunning(root string, noOpen bool, out io.Writer, logf func(string, ...any)) (bool, error) {
	pf, ok := readPanelFile(root)
	if !ok {
		return false, nil
	}
	key, ok := launchKey(pf)
	if !ok {
		return false, nil
	}
	stopped, note := replaceOtherVersion(pf, key)
	if note != "" {
		logf("PANEL: %s", note)
		fmt.Fprintln(out, note)
	}
	if stopped {
		return false, nil
	}
	if key, ok = launchKey(pf); !ok { // the first key went to reading its state
		return false, nil
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/k/%s", pf.Port, key)
	if noOpen {
		fmt.Fprintf(out, "Open this address once: %s\n", url)
		return true, nil
	}
	path, err := panel.WriteRedirect(url)
	if err == nil {
		if err = openBrowser(path); err != nil {
			os.Remove(path)
		}
	}
	if err != nil {
		fmt.Fprintf(out, "The panel is already running. Open this address once: %s\n", url)
		return true, err
	}
	// This process exits now; the running panel removes the file after 60 s.
	fmt.Fprintln(out, "The panel is already running; opened a new tab.")
	return true, nil
}

// launchKey asks the panel pf names for a new one-time key.
func launchKey(pf panelFile) (string, bool) {
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/launch", pf.Port), nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("X-CS-Launch", pf.Launch)
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	var k struct {
		Key   string `json:"key"`
		Proof string `json:"proof"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<10)).Decode(&k) != nil {
		return "", false
	}
	// The port may be another program's by now, which has just seen pf.Launch: only the
	// panel itself holds pf.ProofKey, so only its key is opened.
	if b, err := hex.DecodeString(k.Key); err != nil || len(b) != 32 || pf.ProofKey == "" ||
		!hmac.Equal([]byte(k.Proof), []byte(panel.LaunchProof(pf.ProofKey, k.Key))) {
		return "", false
	}
	return k.Key, true
}

// replaceOtherVersion stops the panel pf names if it runs another version and no job,
// and waits up to 10 s for its process to exit; stopped reports that it is stopping.
// note says what was done or why not: "" for the same version, or for a panel whose
// state could not be read, which is handed off to as before.
//
// It asks only what a panel's own page asks, which every panel since 0.7.0 answers:
// key swapped for the cookie, GET /api/state, then POST /api/stop with the page's
// token. Stop is answered "after" with a job running, so a job that starts in between
// is still waited for. It never kills the process: the panel file records no start
// time, so a reused PID cannot be told apart, and every released panel answers Stop.
// One that does not is handed off to, and the user is told how to stop it.
func replaceOtherVersion(pf panelFile, key string) (stopped bool, note string) {
	c := panelClient{port: pf.Port}
	var st struct {
		Version string          `json:"version"`
		Job     *panel.Summary  `json:"job"`
		Queue   []panel.Summary `json:"queue"`
	}
	// Only an older panel is replaced. Two builds that disagree - a package manager
	// updated the one on PATH but not the shortcut's - would otherwise stop each
	// other's panel, and its open tab, on every launch.
	if c.login(key) != nil || c.getJSON("/api/state", &st) != nil || !olderVersion(st.Version, version) {
		return false, ""
	}
	busy := func(label string) string {
		return fmt.Sprintf("The running panel is version %s and busy with %s. It is replaced by %s when you open the panel after that ends.", st.Version, label, version)
	}
	if st.Job != nil {
		return false, busy(st.Job.Label)
	}
	if len(st.Queue) > 0 { // only waiting jobs, none started
		return false, busy(st.Queue[0].Label)
	}
	var stop struct{ Stopping, Label string }
	if err := c.stop(&stop); err != nil {
		return false, fmt.Sprintf("The running panel is version %s and could not be asked to stop. Use Stop the panel on its Settings page, then open the panel again to start %s.", st.Version, version)
	}
	if stop.Stopping != "now" {
		return false, busy(stop.Label)
	}
	for end := time.Now().Add(10 * time.Second); panelAlive(pf.PID) && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
	}
	return true, fmt.Sprintf("Stopped the running panel of version %s.", st.Version)
}

// olderVersion reports whether running is a release older than ours. A development
// build ("dev") counts as newer than every release; a version either side cannot read
// is never taken for older, so that panel is handed off to as before.
func olderVersion(running, ours string) bool {
	r, ok := releaseParts(running)
	if !ok {
		return false
	}
	if ours == "dev" {
		return true
	}
	o, ok := releaseParts(ours)
	if !ok {
		return false
	}
	for i := range r {
		if r[i] != o[i] {
			return r[i] < o[i]
		}
	}
	return false
}

// releaseParts reads "0.7.3" or "v0.7.3" (a suffix such as "-rc1" is ignored).
func releaseParts(v string) ([3]int, bool) {
	var out [3]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// panelClient makes a running panel's requests as its page does. Panels already
// released answer exactly these, so they must not change.
type panelClient struct {
	port   int
	cookie string
}

func (c *panelClient) send(method, path, token string) ([]byte, error) {
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", c.port, path), nil)
	if err != nil {
		return nil, err
	}
	if c.cookie != "" {
		req.Header.Set("Cookie", c.cookie)
	}
	if token != "" {
		req.Header.Set("Origin", "http://"+req.URL.Host)
		req.Header.Set("X-CS-Token", token)
	}
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	for _, ck := range resp.Cookies() { // only /k/ sets one
		c.cookie = ck.Name + "=" + ck.Value
	}
	return b, err
}

// login swaps a one-time key for the panel's cookie.
func (c *panelClient) login(key string) error {
	if _, err := c.send(http.MethodGet, "/k/"+key, ""); err != nil {
		return err
	}
	if c.cookie == "" {
		return errors.New("no cookie for the key")
	}
	return nil
}

func (c *panelClient) getJSON(path string, v any) error {
	b, err := c.send(http.MethodGet, path, "")
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

var pageToken = regexp.MustCompile(`<meta name="cs-token" content="([0-9a-f]{64})">`)

// stop asks the panel to stop, with the token its page carries.
func (c *panelClient) stop(v any) error {
	page, err := c.send(http.MethodGet, "/", "")
	if err != nil {
		return err
	}
	m := pageToken.FindSubmatch(page)
	if m == nil {
		return errors.New("no token in the panel's page")
	}
	b, err := c.send(http.MethodPost, "/api/stop", string(m[1]))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (u *uiServer) beat() {
	u.mu.Lock()
	u.lastBeat = time.Now()
	u.mu.Unlock()
}

func (u *uiServer) idle() bool {
	u.mu.Lock()
	quiet := time.Since(u.lastBeat) > u.opts.IdleAfter
	u.mu.Unlock()
	return quiet && !u.jobs.Busy()
}

// stopSoon stops the panel now, or when the running job ends, and gives that job and
// the ones it dropped: the waiting ones, and one blocked on the archive lock. Runner.Close
// decides and refuses every later job in one step, so no job starts once the panel is
// stopping (Ruling P22). A job that started just after an idle check is waited for like
// any other.
func (u *uiServer) stopSoon() (running *panel.Job, dropped []*panel.Job) {
	removePanelFile(u.root, u.ownPanelFile()) // the next `ui` starts a new panel, not a tab on this one
	j, dropped := u.jobs.Close()
	if j == nil {
		u.stopOnce.Do(func() { close(u.stop) })
		return nil, dropped
	}
	u.mu.Lock()
	u.stopAfterJob = true
	u.mu.Unlock()
	go func() {
		j.Wait()
		u.stopSoon() // the runner is free now, so this stops it
	}()
	return j, dropped
}

func (u *uiServer) routes() []panel.Route {
	get, post := http.MethodGet, http.MethodPost
	return []panel.Route{
		{Method: get, Path: "/api/state", Handler: u.apiState},
		{Method: post, Path: "/api/heartbeat", Handler: func(w http.ResponseWriter, r *http.Request) {
			u.beat()
			w.WriteHeader(http.StatusNoContent)
		}},
		{Method: post, Path: "/api/stop", Handler: u.apiStop},
		{Method: post, Path: "/api/run/", Prefix: true, Handler: u.apiRun},
		{Method: post, Path: "/api/jobs/remove", Handler: u.apiRemove},
		{Method: get, Path: "/api/commands", Handler: func(w http.ResponseWriter, r *http.Request) { sendJSON(w, commandMap) }},
		{Method: get, Path: "/api/jobs/current", Handler: func(w http.ResponseWriter, r *http.Request) { sendJSON(w, currentJob(u.jobs)) }},
		{Method: get, Path: "/api/jobs/events", Handler: u.jobs.ServeEvents},
		{Method: get, Path: "/api/log", Handler: u.apiLog},
		{Method: get, Path: "/api/projects", Handler: u.apiProjects},
		{Method: get, Path: "/api/conversations", Handler: u.apiConversations},
		{Method: get, Path: "/api/summary", Handler: u.apiSummary},
		{Method: get, Path: "/api/storage", Handler: u.apiStorage},
		{Method: get, Path: "/api/health", Handler: u.apiHealth},
		{Method: get, Path: "/api/activity", Handler: func(w http.ResponseWriter, r *http.Request) { sendJSON(w, queryActivity(u.root)) }},
		{Method: get, Path: "/api/retention", Handler: u.withArchive(func(dest string) any { return queryRetention(dest) })},
		{Method: get, Path: "/api/deleted", Handler: u.withArchive(func(dest string) any { return queryDeleted(u.root, dest) })},
		{Method: get, Path: "/api/settings", Handler: u.apiSettings},
		{Method: get, Path: "/api/folders", Handler: u.apiFolders},
		{Method: get, Path: "/api/profile", Handler: u.withArchive(func(dest string) any { return queryProfile(dest, &u.profiles) })},
		{Method: get, Path: "/read/", Prefix: true, Handler: u.readPage},
	}
}

func sendJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func sendStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// currentJob is the head of the queue when it is running or blocked. Queue hides a job
// removed while blocked, which Current can still give for a moment.
func currentJob(r *panel.Runner) *panel.Summary {
	if q := r.Queue(); len(q) > 0 && (q[0].State == "running" || q[0].State == "blocked") {
		return &q[0]
	}
	return nil
}

func (u *uiServer) apiState(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	stopping := u.stopAfterJob
	u.mu.Unlock()
	select {
	case <-u.stop:
		stopping = true
	default:
	}
	sendJSON(w, struct {
		Version      string          `json:"version"`
		Machine      string          `json:"machine"`
		FromShortcut bool            `json:"fromShortcut"`
		Stopping     bool            `json:"stopping"`
		Job          *panel.Summary  `json:"job"`
		Queue        []panel.Summary `json:"queue"`
		Recent       []panel.Summary `json:"recent"`
		Now          string          `json:"now"`
		Started      string          `json:"started"`
	}{version, machineName(), u.opts.FromShortcut, stopping, currentJob(u.jobs), u.jobs.Queue(), u.jobs.Recent(10), time.Now().Format(time.RFC3339), u.started})
}

// apiStop stops at once with no job running, else when the job ends (Ruling P12), and
// names the jobs it dropped, which never ran. Shutdown waits for this handler, so the
// answer is always sent.
func (u *uiServer) apiStop(w http.ResponseWriter, r *http.Request) {
	j, dropped := u.stopSoon()
	answer := struct {
		Stopping string   `json:"stopping"`
		Label    string   `json:"label,omitempty"` // the running job's, when stopping after it
		Dropped  []string `json:"dropped"`
	}{Stopping: "now", Dropped: []string{}}
	if j != nil {
		answer.Stopping, answer.Label = "after", j.Label()
	}
	for _, d := range dropped {
		answer.Dropped = append(answer.Dropped, d.Label())
	}
	sendJSON(w, answer)
}

// apiLog gives the last 200 lines of this computer's log.
func (u *uiServer) apiLog(w http.ResponseWriter, r *http.Request) {
	raw, _ := os.ReadFile(filepath.Join(u.root, "session-sync.log"))
	lines := []string{}
	if s := strings.TrimRight(string(raw), "\n"); s != "" {
		lines = strings.Split(s, "\n")
	}
	if len(lines) > 200 {
		lines = lines[len(lines)-200:]
	}
	sendJSON(w, lines)
}

const noPage = "This conversation has no readable page. Rebuild pages in Settings, or check that its project is not left out of pages."

// readPage serves a conversation's page, under the guard's PageCSP: no script.
func (u *uiServer) readPage(w http.ResponseWriter, r *http.Request) {
	bucket, id, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/read/"), "/")
	f := openPage(u.root, bucket, id)
	if f == nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, noPage+"\n")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Security-Policy", panel.PageCSP)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The page's link to its project's list leads to a 403 here: the sandboxed page has
	// no cookie. It comes right after the page's head, well inside the first 64 KiB.
	head := make([]byte, 64<<10)
	n, _ := io.ReadFull(f, head)
	w.Write(bytes.Replace(head[:n], backLink, nil, 1))
	io.Copy(w, f)
}

// backLink is what render writes at the top of a conversation's page.
var backLink = []byte(`<p class="back"><a href="../index.html">&larr; all sessions</a></p>`)

// openPage opens a page in the archive, or gives nil. The archive is shared, so a name
// or a link planted there must not reach a file outside it.
func openPage(root, bucket, id string) *os.File {
	if !archive.ValidName(bucket) || !claude.IsSessionID(id) {
		return nil
	}
	dest, _, err := archive.ResolveDestination(root, "")
	if err != nil || dest == "" {
		return nil
	}
	p := pagePath(dest, bucket, id)
	if !archive.IsRealDir(filepath.Join(dest, "html")) || !archive.IsRealDir(filepath.Dir(p)) {
		return nil
	}
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() {
		return nil
	}
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	// The file opened must be the one checked, not a link swapped in between.
	if fst, err := f.Stat(); err != nil || !os.SameFile(st, fst) {
		f.Close()
		return nil
	}
	return f
}

// plainError is the sentence the page shows for a failed action. The raw error goes
// only to the log: it can hold paths and other detail.
func plainError(err error) string {
	msg := err.Error()
	var r refusal
	switch {
	case errors.As(err, &r):
		return string(r)
	case errors.Is(err, archive.ErrLockHeld):
		return "Another backup or import is running on this computer. Try again in a minute."
	case strings.Contains(msg, "no archive destination"):
		return "No archive folder yet. Choose the folder your sync app keeps in sync."
	case strings.Contains(msg, "is not reachable"), strings.Contains(msg, "is not available"):
		return "The archive folder can't be reached right now. Check that your sync app is running, then try again."
	case strings.Contains(msg, "cannot name a machine"): // config set-machine refused the name
		return "Use letters, digits, dots and dashes in the name."
	case strings.HasPrefix(msg, "the archive can't be read to check whether "): // set-machine's, a valid name and plain words
		return "The" + strings.TrimPrefix(msg, "the") + "."
	case strings.Contains(msg, "does not exist or is not a folder"),
		strings.Contains(msg, "source not readable") && errors.Is(err, os.ErrNotExist): // restore's
		return "That folder doesn't exist on this computer."
	}
	return "That didn't work. The details are in the log on the Settings page."
}
