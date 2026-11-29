package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashiqfardus/claude-sessions-sync/internal/archive"
	"github.com/ashiqfardus/claude-sessions-sync/internal/panel"
)

// isolateUI points the home and temp folders at a test folder: the redirect files go
// there (the home folder on Linux), and archive detection finds nothing.
func isolateUI(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "TMPDIR", "TMP", "TEMP"} {
		t.Setenv(k, dir)
	}
}

type opens struct {
	mu    sync.Mutex
	paths []string
}

func (o *opens) get() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.paths...)
}

// recordOpens replaces the browser opener, so no test opens a browser.
func recordOpens(t *testing.T) *opens {
	t.Helper()
	o := &opens{}
	old := openBrowser
	openBrowser = func(path string) error {
		o.mu.Lock()
		o.paths = append(o.paths, path)
		o.mu.Unlock()
		return nil
	}
	t.Cleanup(func() { openBrowser = old })
	return o
}

func newTestUI(t *testing.T, o uiOpts) *uiServer {
	t.Helper()
	isolateUI(t)
	if o.ClaudeDir == "" {
		o.ClaudeDir = t.TempDir()
	}
	if o.IdleAfter == 0 {
		o.IdleAfter = time.Hour
	}
	if o.Tick == 0 {
		o.Tick = time.Hour
	}
	u, err := newUIServer(o)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

type uiRun struct {
	done chan struct{} // closed when run returns; err and out are then safe to read
	err  error
	out  bytes.Buffer
}

func (r *uiRun) running() bool {
	select {
	case <-r.done:
		return false
	default:
		return true
	}
}

// waitDone fails the test unless run returns within d.
func (r *uiRun) waitDone(t *testing.T, d time.Duration, why string) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(d):
		t.Fatalf("the panel is still running %v after %s", d, why)
	}
}

// runUI serves u on a fresh loopback port until the test ends.
func runUI(t *testing.T, u *uiServer) *uiRun {
	t.Helper()
	l, err := u.panel.Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	r := &uiRun{done: make(chan struct{})}
	go func() {
		r.err = u.run(l, &r.out)
		close(r.done)
	}()
	t.Cleanup(func() {
		u.stopSoon()
		select {
		case <-r.done:
		case <-time.After(10 * time.Second):
			t.Error("run did not return after the test")
		}
	})
	return r
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func panelFileExists(root string) bool {
	_, err := os.Stat(panelFilePath(root))
	return err == nil
}

func (u *uiServer) url(p string) string {
	return "http://127.0.0.1:" + strconv.Itoa(u.panel.Port()) + p
}

// send makes one request. A POST carries the Origin and token the panel's page sends.
func send(t *testing.T, u *uiServer, method, url, cookie string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if method == http.MethodPost {
		req.Header.Set("Origin", "http://"+req.URL.Host)
		req.Header.Set("X-CS-Token", u.panel.Token())
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

func sessionCookie(t *testing.T, resp *http.Response) string {
	t.Helper()
	for _, c := range resp.Cookies() {
		if strings.HasPrefix(c.Name, "cs_panel_") {
			return c.Name + "=" + c.Value
		}
	}
	t.Fatal("no session cookie")
	return ""
}

// login swaps a fresh key for the session cookie.
func login(t *testing.T, u *uiServer) string {
	t.Helper()
	resp, _ := send(t, u, http.MethodGet, u.panel.KeyURL(u.panel.NewKey()), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/k/ gave %d", resp.StatusCode)
	}
	return sessionCookie(t, resp)
}

var keyedURL = regexp.MustCompile(`url=(http://127\.0\.0\.1:(\d+)/k/([0-9a-f]{64}))"`)

// redirectTarget reads the keyed URL, its port and its key out of a redirect file.
func redirectTarget(t *testing.T, path string) (url string, port int, key string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := keyedURL.FindStringSubmatch(string(b))
	if m == nil {
		t.Fatalf("no keyed URL in the redirect file:\n%s", b)
	}
	port, _ = strconv.Atoi(m[2])
	return m[1], port, m[3]
}

// blockingJob starts a job that runs until the returned func is called (or the test ends).
func blockingJob(t *testing.T, u *uiServer, label string) func() {
	t.Helper()
	release := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	if _, err := u.jobs.Start("push", label, nil, func(context.Context, io.Writer) (any, error) { <-release; return nil, nil }); err != nil {
		t.Fatal(err)
	}
	return free
}

func TestUIOpensARedirectFileNotTheKey(t *testing.T) {
	rec := recordOpens(t)
	u := newTestUI(t, uiOpts{})
	r := runUI(t, u)
	waitUntil(t, "the browser to be opened", func() bool { return len(rec.get()) > 0 })

	path := rec.get()[0]
	url, port, key := redirectTarget(t, path)
	if strings.Contains(path, key) {
		t.Errorf("the key is in the path handed to the opener: %s", path)
	}
	if port != u.panel.Port() {
		t.Errorf("the redirect file points at port %d, want %d", port, u.panel.Port())
	}
	if resp, _ := send(t, u, http.MethodGet, url, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("the redirect file's key gave %d", resp.StatusCode)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the redirect file is still there after its key was used (%v)", err)
	}

	u.stopSoon()
	r.waitDone(t, 10*time.Second, "Stop")
	if got := rec.get(); len(got) != 1 {
		t.Errorf("the opener got %d paths, want 1: %v", len(got), got)
	}
	want := fmt.Sprintf("The panel is open at http://127.0.0.1:%d/ - press Ctrl-C to stop it.\nIf your browser did not open, paste this address once: %s\n", u.panel.Port(), url)
	if r.out.String() != want {
		t.Errorf("printed:\n%s\nwant:\n%s", r.out.String(), want)
	}
}

func TestSecondLaunchReusesThePanel(t *testing.T) {
	rec := recordOpens(t)
	u := newTestUI(t, uiOpts{NoOpen: true})
	r := runUI(t, u)
	waitUntil(t, "panel.json", func() bool { return panelFileExists(u.root) })

	var out bytes.Buffer
	ok, err := reuseRunning(u.root, false, &out, u.logf)
	if err != nil || !ok {
		t.Fatalf("reuseRunning = %v, %v with a panel running", ok, err)
	}
	// Of this same version, it is left running, not stopped as one of another would be.
	if !r.running() || !panelFileExists(u.root) {
		t.Error("a launch stopped the running panel of its own version")
	}
	paths := rec.get()
	if len(paths) != 1 {
		t.Fatalf("the opener got %v, want one redirect file", paths)
	}
	t.Cleanup(func() { os.Remove(paths[0]) })
	if out.String() != "The panel is already running; opened a new tab.\n" {
		t.Errorf("printed %q", out.String())
	}
	url, port, _ := redirectTarget(t, paths[0])
	if port != u.panel.Port() {
		t.Errorf("the new tab goes to port %d, want the running panel's %d", port, u.panel.Port())
	}
	resp, _ := send(t, u, http.MethodGet, url, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the new key gave %d", resp.StatusCode)
	}
	sessionCookie(t, resp)
	if resp, _ := send(t, u, http.MethodGet, url, ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("the new key worked twice: %d", resp.StatusCode)
	}

	// --no-open prints a new keyed address instead.
	out.Reset()
	if ok, err := reuseRunning(u.root, true, &out, u.logf); err != nil || !ok {
		t.Fatalf("reuseRunning --no-open = %v, %v", ok, err)
	}
	prefix := fmt.Sprintf("Open this address once: http://127.0.0.1:%d/k/", u.panel.Port())
	if !strings.HasPrefix(out.String(), prefix) || len(rec.get()) != 1 {
		t.Errorf("--no-open printed %q (opened %v)", out.String(), rec.get())
	}
}

// deadPID is the PID of a process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("go", "version")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestStalePanelFileStartsANewPanel(t *testing.T) {
	dead := deadPID(t) // before newTestUI moves HOME, where the go tool keeps its toolchains
	rec := recordOpens(t)
	u := newTestUI(t, uiOpts{NoOpen: true})
	runUI(t, u)
	root := t.TempDir()
	write := func(f panelFile) {
		b, _ := json.Marshal(f)
		writeFile(t, panelFilePath(root), string(b))
	}

	// A dead PID is no panel, even when something answers on its port.
	write(panelFile{PID: dead, Port: u.panel.Port(), Launch: u.panel.LaunchSecret(), ProofKey: u.panel.ProofKey()})
	if archive.ProcessAlive(dead) {
		t.Log("the dead PID was reused: that case is skipped")
	} else if ok, err := reuseRunning(root, false, io.Discard, u.logf); ok || err != nil {
		t.Errorf("a dead PID: reuseRunning = %v, %v", ok, err)
	}

	// A live PID whose port another program has taken: it answers a key of the panel's
	// form, unsigned, or signed with the secret the request carried. Neither is opened.
	for name, proof := range map[string]func(secret, key string) string{
		"no proof":              func(string, string) string { return "" },
		"proof from the secret": panel.LaunchProof,
	} {
		key := strings.Repeat("ab", 32)
		fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]string{"key": key, "proof": proof(r.Header.Get("X-CS-Launch"), key)})
		}))
		port, _ := strconv.Atoi(fake.URL[strings.LastIndex(fake.URL, ":")+1:])
		write(panelFile{PID: os.Getpid(), Port: port, Launch: "the-old-secret", ProofKey: "the-old-proof-key"})
		if ok, err := reuseRunning(root, false, io.Discard, u.logf); ok || err != nil {
			t.Errorf("%s: reuseRunning = %v, %v", name, ok, err)
		}
		fake.Close()
	}

	// A live PID (this one) whose port has no panel: the request fails.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	write(panelFile{PID: os.Getpid(), Port: port, Launch: "x"})
	if ok, err := reuseRunning(root, false, io.Discard, u.logf); ok || err != nil {
		t.Errorf("no panel on the port: reuseRunning = %v, %v", ok, err)
	}
	if got := rec.get(); len(got) != 0 {
		t.Errorf("opened %v for a stale panel file", got)
	}
}

// start sweeps old redirect files, then reuses a running panel before it listens:
// asked for the running panel's own port, it opens a tab there instead of failing.
func TestUIStartReusesBeforeListening(t *testing.T) {
	recordOpens(t)
	u := newTestUI(t, uiOpts{NoOpen: true})
	runUI(t, u)
	waitUntil(t, "panel.json", func() bool { return panelFileExists(u.root) })
	old := filepath.Join(os.TempDir(), "claude-sessions-panel-1.html") // isolateUI: also the Linux home
	writeFile(t, old, "")
	then := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(old, then, then); err != nil {
		t.Fatal(err)
	}

	second, err := newUIServer(uiOpts{ClaudeDir: u.root, Port: u.panel.Port(), NoOpen: true, IdleAfter: time.Hour, Tick: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := second.start(&out); err != nil {
		t.Fatalf("start with the running panel's port: %v", err)
	}
	if want := fmt.Sprintf("Open this address once: http://127.0.0.1:%d/k/", u.panel.Port()); !strings.HasPrefix(out.String(), want) {
		t.Errorf("printed %q, want %s<key>", out.String(), want)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("start left a redirect file from an earlier run (%v)", err)
	}
}

func TestUIPortInUse(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	u := newTestUI(t, uiOpts{NoOpen: true, Port: port})
	err = u.start(io.Discard)
	if want := fmt.Sprintf("port %d is in use: choose another with --port, or leave it out", port); err == nil || err.Error() != want {
		t.Errorf("start on a busy port: %v, want %q", err, want)
	}
	if panelFileExists(u.root) {
		t.Error("a panel that never listened wrote panel.json")
	}
}

// Started from the shortcut there is no terminal: whatever catches its output must
// not get a keyed address, from a new panel or from a reused one.
func TestShortcutPanelPrintsNoKey(t *testing.T) {
	rec := recordOpens(t)
	u := newTestUI(t, uiOpts{FromShortcut: true})
	var out bytes.Buffer
	var startErr error
	done := make(chan struct{})
	go func() { startErr = u.start(&out); close(done) }()
	t.Cleanup(func() {
		u.stopSoon()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("start did not return after Stop")
		}
	})
	waitUntil(t, "the browser to be opened", func() bool { return len(rec.get()) == 1 })
	waitUntil(t, "panel.json", func() bool { return panelFileExists(u.root) })

	second, err := newUIServer(uiOpts{ClaudeDir: u.root, FromShortcut: true, IdleAfter: time.Hour, Tick: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	var out2 bytes.Buffer
	if err := second.start(&out2); err != nil || len(rec.get()) != 2 {
		t.Fatalf("a second shortcut launch: %v, opened %v", err, rec.get())
	}
	os.Remove(rec.get()[1])
	if out2.Len() != 0 {
		t.Errorf("a reused shortcut panel printed %q", out2.String())
	}
	u.stopSoon()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("start did not return after Stop")
	}
	if startErr != nil {
		t.Errorf("start: %v", startErr)
	}
	if out.Len() != 0 {
		t.Errorf("a shortcut panel printed %q", out.String())
	}
}

func TestShortcutPanelStopsAfterIdle(t *testing.T) {
	u := newTestUI(t, uiOpts{NoOpen: true, FromShortcut: true, IdleAfter: 200 * time.Millisecond, Tick: 20 * time.Millisecond})
	start := time.Now()
	r := runUI(t, u)
	r.waitDone(t, 5*time.Second, "200 ms without a heartbeat")
	if took := time.Since(start); took < 200*time.Millisecond {
		t.Errorf("stopped after %v, before IdleAfter", took)
	}
	if r.err != nil {
		t.Errorf("run: %v", r.err)
	}
	if !strings.HasPrefix(r.out.String(), "Open this address once: ") {
		t.Errorf("printed %q", r.out.String()) // printed only once panel.json is written
	}
	if panelFileExists(u.root) {
		t.Error("panel.json is left behind")
	}
}

func TestShortcutPanelNeverStopsDuringJob(t *testing.T) {
	u := newTestUI(t, uiOpts{NoOpen: true, FromShortcut: true, IdleAfter: 100 * time.Millisecond, Tick: 10 * time.Millisecond})
	free := blockingJob(t, u, "Back up now") // before run, so the job outlasts IdleAfter however slow the runner
	r := runUI(t, u)
	t.Cleanup(free)

	time.Sleep(500 * time.Millisecond)
	if !r.running() {
		t.Fatal("the panel stopped while a job was running")
	}
	cookie := login(t, u)
	// Not even set to stop after the job: the page may come back before it ends.
	if _, body := send(t, u, http.MethodGet, u.url("/api/state"), cookie); !strings.Contains(body, `"stopping":false`) {
		t.Errorf("/api/state during the job: %s", body)
	}
	free()
	r.waitDone(t, 5*time.Second, "the job ended")
	if panelFileExists(u.root) {
		t.Error("panel.json is left behind")
	}
}

func TestTerminalPanelHasNoIdleStop(t *testing.T) {
	u := newTestUI(t, uiOpts{NoOpen: true, IdleAfter: 100 * time.Millisecond, Tick: 10 * time.Millisecond})
	r := runUI(t, u)
	time.Sleep(300 * time.Millisecond)
	if !r.running() {
		t.Error("a panel started from a terminal stopped by itself")
	}
}

func TestStopWaitsForTheJob(t *testing.T) {
	u := newTestUI(t, uiOpts{NoOpen: true})
	free := blockingJob(t, u, "Back up now")
	r := runUI(t, u)
	t.Cleanup(free)
	cookie := login(t, u)

	resp, body := send(t, u, http.MethodPost, u.url("/api/stop"), cookie)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(body) != `{"stopping":"after","label":"Back up now","dropped":[]}` {
		t.Fatalf("/api/stop during a job gave %d %s", resp.StatusCode, body)
	}
	if panelFileExists(u.root) {
		t.Error("panel.json is still there once the panel is stopping: a new `ui` would open a tab on it")
	}
	_, body = send(t, u, http.MethodGet, u.url("/api/state"), cookie)
	var st struct {
		Stopping bool
		Job      *panel.Summary
	}
	if err := json.Unmarshal([]byte(body), &st); err != nil || !st.Stopping || st.Job == nil || st.Job.Label != "Back up now" {
		t.Errorf("/api/state while stopping: %s", body)
	}
	if _, err := u.jobs.Start("push", "Back up now", nil, func(context.Context, io.Writer) (any, error) { return nil, nil }); !errors.Is(err, panel.ErrClosed) {
		t.Errorf("a job started after Stop: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if !r.running() {
		t.Fatal("Stop cut the job off")
	}
	free()
	r.waitDone(t, 5*time.Second, "the job ended")
	if panelFileExists(u.root) {
		t.Error("panel.json is left behind")
	}
}

func TestStopWhenIdleStopsNow(t *testing.T) {
	u := newTestUI(t, uiOpts{NoOpen: true})
	r := runUI(t, u)
	cookie := login(t, u)
	resp, body := send(t, u, http.MethodPost, u.url("/api/stop"), cookie)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(body) != `{"stopping":"now","dropped":[]}` {
		t.Fatalf("/api/stop gave %d %s", resp.StatusCode, body)
	}
	r.waitDone(t, 5*time.Second, "Stop with no job")
	if r.err != nil {
		t.Errorf("run: %v", r.err)
	}
	if panelFileExists(u.root) {
		t.Error("panel.json is left behind")
	}
}

// The page polls /api/state every 5 s per tab: a long job's log must not ride along
// (Ruling P47). Its lines come from /api/jobs/events alone.
func TestUIStateCarriesNoJobLog(t *testing.T) {
	u := newTestUI(t, uiOpts{NoOpen: true})
	wrote, release := make(chan struct{}), make(chan struct{})
	if _, err := u.jobs.Start("push", "Back up now", nil, func(_ context.Context, log io.Writer) (any, error) {
		for i := 0; i < 5000; i++ {
			fmt.Fprintf(log, "%0100d\n", i)
		}
		close(wrote)
		<-release
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	runUI(t, u)
	t.Cleanup(func() { close(release) })
	cookie := login(t, u)
	<-wrote

	b, _ := json.Marshal(u.jobs.Get("1").Summary()) // the job's state, place and times, no lines
	job := string(b)
	if _, body := send(t, u, http.MethodGet, u.url("/api/jobs/current"), cookie); strings.TrimSpace(body) != job {
		t.Errorf("/api/jobs/current = %.200s, want %s", body, job)
	}
	if _, body := send(t, u, http.MethodGet, u.url("/api/state"), cookie); len(body) > 600 || !strings.Contains(body, `"job":`+job) {
		t.Errorf("/api/state is %d bytes: %.200s", len(body), body)
	}
}

func TestUIStateAndLog(t *testing.T) {
	u := newTestUI(t, uiOpts{NoOpen: true, FromShortcut: true})
	var log strings.Builder
	for i := 1; i <= 250; i++ {
		fmt.Fprintf(&log, "line %d\n", i)
	}
	writeFile(t, filepath.Join(u.root, "session-sync.log"), log.String())
	runUI(t, u)
	cookie := login(t, u)

	_, body := send(t, u, http.MethodGet, u.url("/api/state"), cookie)
	want := fmt.Sprintf(`{"version":%q,"machine":%q,"fromShortcut":true,"stopping":false,"job":null,"queue":[],"recent":[],"now":"`, version, machineName())
	if !strings.HasPrefix(body, want) {
		t.Errorf("/api/state = %s, want %s", body, want)
	}
	if _, body := send(t, u, http.MethodGet, u.url("/api/jobs/current"), cookie); strings.TrimSpace(body) != "null" {
		t.Errorf("/api/jobs/current with no job = %s", body)
	}
	if resp, _ := send(t, u, http.MethodPost, u.url("/api/heartbeat"), cookie); resp.StatusCode/100 != 2 {
		t.Errorf("/api/heartbeat gave %d", resp.StatusCode)
	}

	_, body = send(t, u, http.MethodGet, u.url("/api/log"), cookie)
	var lines []string
	if err := json.Unmarshal([]byte(body), &lines); err != nil {
		t.Fatalf("/api/log: %v: %s", err, body)
	}
	if len(lines) != 200 || lines[0] != "line 51" || lines[199] != "line 250" {
		t.Errorf("/api/log gave %d lines, %q ... %q", len(lines), lines[0], lines[len(lines)-1])
	}
}

func TestReadPageIsSandboxed(t *testing.T) {
	isolateUI(t)
	root, dest := t.TempDir(), t.TempDir()
	if err := archive.SaveConfig(root, archive.Config{Destination: dest}); err != nil {
		t.Fatal(err)
	}
	const id, linkedID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", "bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee"
	writeFile(t, pagePath(dest, "web-app", id), "<p>the conversation</p>")
	secretDir := t.TempDir()
	secret := filepath.Join(secretDir, linkedID+".html")
	writeFile(t, secret, "SECRET")
	writeFile(t, filepath.Join(dest, "secret", "x"), "SECRET")

	u := newTestUI(t, uiOpts{ClaudeDir: root, NoOpen: true})
	runUI(t, u)
	cookie := login(t, u)

	resp, body := send(t, u, http.MethodGet, u.url("/read/web-app/"+id), cookie)
	if resp.StatusCode != http.StatusOK || body != "<p>the conversation</p>" {
		t.Fatalf("the page gave %d %q", resp.StatusCode, body)
	}
	if csp := resp.Header.Values("Content-Security-Policy"); len(csp) != 1 || csp[0] != panel.PageCSP {
		t.Errorf("CSP %q, want exactly %q", csp, panel.PageCSP)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type %q", ct)
	}

	refused := []string{"/read/..%2f..%2fsecret/x", "/read/web-app/not-a-session-id", "/read/web-app/" + id + "/x", "/read/web-app"}
	if os.Symlink(secret, pagePath(dest, "web-app", linkedID)) == nil {
		refused = append(refused, "/read/web-app/"+linkedID)
	} else {
		t.Log("no symlinks here: the linked-page cases are skipped")
	}
	if os.Symlink(secretDir, filepath.Join(dest, "html", "linked")) == nil {
		refused = append(refused, "/read/linked/"+linkedID)
	}
	const dirID = "cccccccc-bbbb-cccc-dddd-eeeeeeeeeeee"
	if err := os.MkdirAll(pagePath(dest, "web-app", dirID), 0o755); err != nil {
		t.Fatal(err)
	}
	refused = append(refused, "/read/web-app/"+dirID) // a folder named as a page
	for _, p := range refused {
		resp, body := send(t, u, http.MethodGet, u.url(p), cookie)
		if resp.StatusCode != http.StatusNotFound || strings.Contains(body, "SECRET") || !strings.Contains(body, "This conversation has no readable page.") {
			t.Errorf("%s gave %d %q", p, resp.StatusCode, body)
		}
		if csp := resp.Header.Get("Content-Security-Policy"); csp != panel.PageCSP {
			t.Errorf("%s: CSP %q", p, csp)
		}
	}

	// An archive whose html folder itself is a link: the same page is refused there.
	linked := t.TempDir()
	if os.Symlink(filepath.Join(dest, "html"), filepath.Join(linked, "html")) != nil {
		return
	}
	if err := archive.SaveConfig(root, archive.Config{Destination: linked}); err != nil {
		t.Fatal(err)
	}
	if resp, body := send(t, u, http.MethodGet, u.url("/read/web-app/"+id), cookie); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a page through a linked html folder gave %d %q", resp.StatusCode, body)
	}
}

func TestPlainErrorNeverLeaksRawText(t *testing.T) {
	const generic = "That didn't work. The details are in the log on the Settings page."
	for err, want := range map[error]string{
		errors.New("open /x/y: permission denied"):                                                            generic,
		fmt.Errorf("push: %w", fmt.Errorf("%w (pid 7, 3s old)", archive.ErrLockHeld)):                         "Another backup or import is running on this computer. Try again in a minute.",
		errors.New("no archive destination: run `claude-sessions config set-destination`"):                    "No archive folder yet. Choose the folder your sync app keeps in sync.",
		errors.New("/a/b is not reachable - is the sync client mounted?"):                                     "The archive folder can't be reached right now. Check that your sync app is running, then try again.",
		errors.New("/a is not available - is the sync client mounted?"):                                       "The archive folder can't be reached right now. Check that your sync app is running, then try again.",
		errors.New(`"a b" cannot name a machine: use letters, digits, dots and dashes`):                       "Use letters, digits, dots and dashes in the name.",
		errors.New("/x does not exist or is not a folder"):                                                    "That folder doesn't exist on this computer.",
		errors.New("the archive can't be read to check whether OLD was this computer; try again when it can"): "The archive can't be read to check whether OLD was this computer; try again when it can.",
		fmt.Errorf("source not readable: %w", &os.PathError{Op: "open", Path: "/x", Err: os.ErrNotExist}):     "That folder doesn't exist on this computer.",
		fmt.Errorf("source not readable: %w", &os.PathError{Op: "open", Path: "/x", Err: os.ErrPermission}):   generic,
	} {
		if got := plainError(err); got != want {
			t.Errorf("plainError(%q) = %q, want %q", err, got, want)
		}
	}
}

// E2E L-1: a page served by the panel has no "all sessions" link: it leads to
// /read/index.html, which the sandboxed page has no cookie for. The archive's page keeps it.
func TestReadPageHasNoLinkOut(t *testing.T) {
	root, dest := queryFixture(t)
	if _, err := runRender(quietStreams(), renderOpts{ClaudeDir: root, ArchiveDir: dest, Force: true}); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(pagePath(dest, qbWeb, qZipped))
	if err != nil || !strings.Contains(string(stored), `href="../index.html"`) {
		t.Fatalf("the rendered page has no link to remove: %v", err)
	}
	u := newTestUI(t, uiOpts{ClaudeDir: root, NoOpen: true})
	runUI(t, u)
	resp, body := send(t, u, http.MethodGet, u.url("/read/"+qbWeb+"/"+qZipped), login(t, u))
	if resp.StatusCode != http.StatusOK || strings.Contains(body, "index.html") || !strings.Contains(body, "Map the stock tables") {
		t.Errorf("the page gave %d:\n%.600s", resp.StatusCode, body)
	}
	if again, _ := os.ReadFile(pagePath(dest, qbWeb, qZipped)); string(again) != string(stored) {
		t.Error("the archive's page was changed")
	}
}

// holdAction registers a temporary action that runs until the returned func is called.
func holdAction(t *testing.T, name string) func() {
	t.Helper()
	_, free := probeAction(t, name, false)
	return free
}

// probeAction is holdAction whose called is closed once the action runs. With locks, it
// waits for the archive lock as push does.
func probeAction(t *testing.T, name string, locks bool) (called <-chan struct{}, free func()) {
	t.Helper()
	ran, release := make(chan struct{}), make(chan struct{})
	var ranOnce, once sync.Once
	a := uiAction{Label: name,
		Run: func(*uiServer, json.RawMessage, streams) (any, error) {
			ranOnce.Do(func() { close(ran) })
			<-release
			return nil, nil
		},
		decode: func(json.RawMessage) error { return nil }}
	if locks {
		a.Locks = func(json.RawMessage) bool { return true }
	}
	uiActions[name] = a
	free = func() { once.Do(func() { close(release) }) }
	t.Cleanup(func() { free(); delete(uiActions, name) })
	return ran, free
}

type placed struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	Position int    `json:"position"`
	Label    string `json:"label"`
}

func runPlaced(t *testing.T, u *uiServer, cookie, name string) placed {
	t.Helper()
	return runPlacedBody(t, u, cookie, name, "")
}

func runPlacedBody(t *testing.T, u *uiServer, cookie, name, body string) placed {
	t.Helper()
	resp, text := postRun(t, u, cookie, name, body)
	var p placed
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(text), &p) != nil {
		t.Fatalf("run %s %s gave %d %s", name, body, resp.StatusCode, text)
	}
	return p
}

func TestRunAnswersPlaceInLine(t *testing.T) {
	u := newTestUI(t, uiOpts{})
	runUI(t, u)
	cookie := login(t, u)
	holdAction(t, "hold-a")
	holdAction(t, "hold-b")
	if a := runPlaced(t, u, cookie, "hold-a"); a.ID == "" || a.Position != 0 || a.Label != "hold-a" {
		t.Errorf("first run answered %+v", a)
	}
	if b := runPlaced(t, u, cookie, "hold-b"); b.ID == "" || b.State != "waiting" || b.Position != 1 || b.Label != "hold-b" {
		t.Errorf("second run answered %+v, want waiting at 1", b)
	}
}

func TestStateListsQueueAndRecent(t *testing.T) {
	u := newTestUI(t, uiOpts{})
	runUI(t, u)
	cookie := login(t, u)
	freeA, freeB := holdAction(t, "hold-a"), holdAction(t, "hold-b")
	a, b := runPlaced(t, u, cookie, "hold-a"), runPlaced(t, u, cookie, "hold-b")
	var st struct {
		Job    *panel.Summary
		Queue  []panel.Summary
		Recent []panel.Summary
		Now    string
	}
	getJSON(t, u, cookie, "/api/state", &st)
	if len(st.Queue) != 2 || st.Queue[0].ID != a.ID || st.Queue[1].ID != b.ID || st.Job == nil || st.Job.ID != a.ID {
		t.Fatalf("queue %+v job %+v", st.Queue, st.Job)
	}
	freeA()
	freeB()
	waitUntil(t, "both to end", func() bool { return !u.jobs.Busy() })
	getJSON(t, u, cookie, "/api/state", &st)
	if len(st.Recent) != 2 || st.Recent[0].ID != b.ID || st.Recent[1].ID != a.ID || st.Job != nil {
		t.Errorf("recent %+v job %+v", st.Recent, st.Job)
	}
	if _, err := time.Parse(time.RFC3339, st.Now); err != nil {
		t.Errorf("now %q: %v", st.Now, err)
	}
}

func TestRemoveEndpoint(t *testing.T) {
	u := newTestUI(t, uiOpts{})
	runUI(t, u)
	cookie := login(t, u)
	holdAction(t, "hold-a")
	holdAction(t, "hold-b")
	a, b := runPlaced(t, u, cookie, "hold-a"), runPlaced(t, u, cookie, "hold-b")
	for _, c := range []struct {
		id, cookie string
		code       int
		want       string
	}{
		{b.ID, "", http.StatusForbidden, ""},
		{a.ID, cookie, http.StatusConflict, "It has already started, so it runs to the end."},
		{"j-nope", cookie, http.StatusNotFound, "That action is no longer in line."},
		{b.ID, cookie, http.StatusOK, `"removed":true`},
	} {
		resp, body := send(t, u, http.MethodPost, u.url("/api/jobs/remove?id="+c.id), c.cookie)
		if resp.StatusCode != c.code || !strings.Contains(body, c.want) {
			t.Errorf("remove %s gave %d %s, want %d %q", c.id, resp.StatusCode, body, c.code, c.want)
		}
	}
}

func TestRunAfterStopIs409(t *testing.T) {
	u := newTestUI(t, uiOpts{})
	runUI(t, u)
	cookie := login(t, u)
	holdAction(t, "hold-a")
	u.jobs.Close()
	if resp, body := send(t, u, http.MethodPost, u.url("/api/run/hold-a"), cookie); resp.StatusCode != http.StatusConflict {
		t.Errorf("run after Close gave %d %s", resp.StatusCode, body)
	}
}

// lockedPanel runs a panel on a profile whose archive is empty, with the archive lock
// held as the automatic backup holds it. The lock is looked at every 10 ms.
func lockedPanel(t *testing.T) (u *uiServer, cookie string, lock *archive.Lock) {
	t.Helper()
	root, dest := t.TempDir(), t.TempDir()
	if err := archive.SaveConfig(root, archive.Config{Destination: dest}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(archive.ProjectsDir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	hook(t, &lockWaitEvery, 10*time.Millisecond)
	lock, err := archive.AcquireLock(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lock.Release)
	u = newTestUI(t, uiOpts{ClaudeDir: root})
	// Runs after the panel's stop: no job reads lockWaitEvery once it is put back.
	t.Cleanup(func() { waitUntil(t, "the jobs to end", func() bool { return !u.jobs.Busy() }) })
	runUI(t, u)
	return u, login(t, u), lock
}

const lockHeldText = "Another backup or import is running on this computer. Try again in a minute."

func TestLockWaitBlocksThenRuns(t *testing.T) {
	u, cookie, lock := lockedPanel(t)
	// A preview takes no lock, so it does not wait for one.
	if st := runAction(t, u, cookie, "clean", map[string]any{}); !st.OK || st.State != "done" {
		t.Fatalf("a clean preview with the lock held ended %s: %s", st.State, st.Error)
	}
	hash, _ := json.Marshal(withFingerprint(t, u.root, "clean", map[string]any{"yes": true}))
	p := runPlacedBody(t, u, cookie, "clean", string(hash))
	j := u.jobs.Get(p.ID)
	waitUntil(t, "clean --yes to wait for the lock", func() bool { return j.Summary().State == "blocked" })
	if s := j.Summary(); s.Wait != "Waiting for the automatic backup to finish" || !s.Running || s.Position != 0 {
		t.Errorf("the blocked job is %+v", s)
	}
	lock.Release()
	if st := j.Wait(); st.State != "done" || !st.OK {
		t.Errorf("after the lock was released, clean --yes ended %s: %s", st.State, st.Error)
	}
}

func TestLockWaitGivesUp(t *testing.T) {
	u, cookie, _ := lockedPanel(t)
	hook(t, &lockWaitLimit, 50*time.Millisecond)
	start := time.Now()
	if st := runAction(t, u, cookie, "clean", withFingerprint(t, u.root, "clean", map[string]any{"yes": true})); st.State != "failed" || st.Error != lockHeldText {
		t.Errorf("clean --yes behind a held lock ended %s: %q", st.State, st.Error)
	}
	if took := time.Since(start); took > 10*time.Second { // clean's own wait for the lock is a minute
		t.Errorf("gave up after %v, not after the 50ms limit", took)
	}
}

func TestLockWaitRetriesARace(t *testing.T) {
	hook(t, &lockWaitEvery, 10*time.Millisecond)
	root := t.TempDir() // no lock: it is taken between the check and the run
	r := panel.NewRunner(plainError, func(string, ...any) {})
	calls := 0
	var j *panel.Job
	ready := make(chan struct{})
	j, err := r.Start("push", "Back up now", nil, func(ctx context.Context, _ io.Writer) (any, error) {
		<-ready
		return waitForLock(ctx, j, root, func() (any, error) {
			if calls++; calls == 1 {
				return nil, fmt.Errorf("push: %w", archive.ErrLockHeld)
			}
			return "ran", nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	close(ready)
	if st := j.Wait(); st.State != "done" || st.Result != "ran" || calls != 2 {
		t.Errorf("ended %s with %v after %d runs: %s", st.State, st.Result, calls, st.Error)
	}
}

// Only a run that takes the archive lock waits for it: a preview of clean or prune
// takes none.
func TestLockWaitOnlyForLockingRuns(t *testing.T) {
	for _, c := range []struct {
		name, body string
		want       bool
	}{
		{"push", `{}`, true}, {"push", `{"dryRun":true}`, true},
		{"import", `{"dryRun":true}`, true}, {"import", `{"profileOnly":true}`, true},
		{"pull", `{"dryRun":true}`, true}, {"restore", `{"dryRun":true}`, true},
		{"clean", `{}`, false}, {"clean", `{"yes":true}`, true},
		{"prune", `{"ids":["x"]}`, false}, {"prune", `{"ids":["x"],"yes":true}`, true},
		{"prune-undo", `{"ids":["x"]}`, true},
		{"render", `{}`, false}, {"backup", `{}`, false}, {"doctor", `{}`, false},
		{"config", `{"action":"exclude-folder","args":["/x"]}`, false},
	} {
		a := uiActions[c.name]
		if got := a.Locks != nil && a.Locks(json.RawMessage(c.body)); got != c.want {
			t.Errorf("%s %s waits for the lock: %v, want %v", c.name, c.body, got, c.want)
		}
	}
}

func TestStopDropsBlockedJob(t *testing.T) {
	u, cookie, lock := lockedPanel(t)
	called, _ := probeAction(t, "lock-probe", true)
	holdAction(t, "hold-b")
	a := runPlaced(t, u, cookie, "lock-probe")
	j := u.jobs.Get(a.ID)
	waitUntil(t, "the probe to wait for the lock", func() bool { return j.Summary().State == "blocked" })
	b := runPlaced(t, u, cookie, "hold-b")

	resp, body := send(t, u, http.MethodPost, u.url("/api/stop"), cookie)
	if want := `{"stopping":"now","dropped":["lock-probe","hold-b"]}`; resp.StatusCode != http.StatusOK || strings.TrimSpace(body) != want {
		t.Fatalf("/api/stop with a blocked job and a waiting one gave %d %s, want %s", resp.StatusCode, body, want)
	}
	lock.Release()
	if st := j.Wait(); st.State != "removed" || st.OK || st.Error != "" {
		t.Errorf("the blocked job ended as %+v", st.Summary)
	}
	if s := u.jobs.Get(b.ID).Summary(); s.State != "removed" {
		t.Errorf("the waiting job ended %s", s.State)
	}
	select {
	case <-called:
		t.Error("the blocked job ran after Stop dropped it")
	default:
	}
	if archive.LockHeld(u.root) {
		t.Error("the lock is held after Stop")
	}
}

func TestStopAfterRunning(t *testing.T) {
	u := newTestUI(t, uiOpts{})
	r := runUI(t, u)
	cookie := login(t, u)
	freeA := holdAction(t, "hold-a")
	holdAction(t, "hold-b")
	runPlaced(t, u, cookie, "hold-a")
	b := runPlaced(t, u, cookie, "hold-b")

	resp, body := send(t, u, http.MethodPost, u.url("/api/stop"), cookie)
	if want := `{"stopping":"after","label":"hold-a","dropped":["hold-b"]}`; resp.StatusCode != http.StatusOK || strings.TrimSpace(body) != want {
		t.Fatalf("/api/stop with a running job and a waiting one gave %d %s, want %s", resp.StatusCode, body, want)
	}
	if s := u.jobs.Get(b.ID).Summary(); s.State != "removed" {
		t.Errorf("the waiting job is %s after Stop", s.State)
	}
	freeA()
	r.waitDone(t, 5*time.Second, "the running job ended")
}

func TestTestHookOffByDefault(t *testing.T) {
	t.Setenv("CLAUDE_SESSIONS_PANEL_TEST_DELAY", "")
	u := newTestUI(t, uiOpts{})
	runUI(t, u)
	if resp, body := postRun(t, u, login(t, u), "test-sleep", `{"seconds":0}`); resp.StatusCode != http.StatusNotFound {
		t.Errorf("test-sleep without the test variable gave %d %s", resp.StatusCode, body)
	}
}

func TestTestHookDelays(t *testing.T) {
	t.Setenv("CLAUDE_SESSIONS_PANEL_TEST_DELAY", "200ms")
	u := newTestUI(t, uiOpts{})
	runUI(t, u)
	cookie := login(t, u)
	called, free := probeAction(t, "probe", false)
	start := time.Now()
	p := runPlaced(t, u, cookie, "probe")
	if s := u.jobs.Get(p.ID).Summary(); s.State != "running" {
		t.Errorf("a delayed job is %s, want running", s.State)
	}
	select {
	case <-called:
	case <-time.After(10 * time.Second):
		t.Fatal("the delayed action never ran")
	}
	if took := time.Since(start); took < 200*time.Millisecond {
		t.Errorf("the action ran %v after it was asked for, before the 200ms delay", took)
	}
	free()
	if st := runAction(t, u, cookie, "test-sleep", map[string]any{"seconds": 0}); !st.OK || st.State != "done" {
		t.Errorf("test-sleep with the test variable ended %s: %s", st.State, st.Error)
	}
}

// Stop while a locking job runs but has not yet looked at the lock answers "after";
// when the job then finds the lock held, it is dropped at once and the panel stops.
func TestStopDropsAJobThatBlocksAfterIt(t *testing.T) {
	t.Setenv("CLAUDE_SESSIONS_PANEL_TEST_DELAY", "500ms") // holds the job just before its look at the lock
	u, cookie, _ := lockedPanel(t)
	called, _ := probeAction(t, "lock-probe", true)
	j := u.jobs.Get(runPlaced(t, u, cookie, "lock-probe").ID)

	resp, body := send(t, u, http.MethodPost, u.url("/api/stop"), cookie)
	if want := `{"stopping":"after","label":"lock-probe","dropped":[]}`; resp.StatusCode != http.StatusOK || strings.TrimSpace(body) != want {
		t.Fatalf("/api/stop during the delay gave %d %s, want %s", resp.StatusCode, body, want)
	}
	ended := make(chan panel.State, 1)
	go func() { ended <- j.Wait() }()
	select {
	case st := <-ended:
		if st.State != "removed" || st.OK || st.Error != "" {
			t.Errorf("the job ended as %+v, want removed", st.Summary)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the job waited for the lock after Stop")
	}
	select {
	case <-called:
		t.Error("the job ran after Stop")
	default:
	}
	select {
	case <-u.stop:
	case <-time.After(5 * time.Second):
		t.Error("the panel did not stop once the job was dropped")
	}
}

// /api/state's started is the panel's start time, the same on every request: a tab tells a
// restarted panel (whose job ids begin again) by it.
func TestUIStateStartedIsFixed(t *testing.T) {
	u := newTestUI(t, uiOpts{NoOpen: true})
	runUI(t, u)
	cookie := login(t, u)
	started := func() string {
		_, body := send(t, u, http.MethodGet, u.url("/api/state"), cookie)
		var v struct{ Started string }
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatal(err)
		}
		return v.Started
	}
	a := started()
	if _, err := time.Parse(time.RFC3339Nano, a); err != nil {
		t.Fatalf("started = %q: %v", a, err)
	}
	time.Sleep(1100 * time.Millisecond)
	if b := started(); b != a {
		t.Errorf("started changed between requests: %q then %q", a, b)
	}
}
