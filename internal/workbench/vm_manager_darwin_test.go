package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
)

func vmTestRegistry(t *testing.T) vmRegistry {
	t.Helper()
	// Short, physical path for Darwin's Unix socket limit.
	home, err := os.MkdirTemp("/private/tmp", "vm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	config := filepath.Join(home, ".claude-cage", "config.json")
	t.Setenv(cage.ConfigEnv, config)
	r, err := newVMRegistry(config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(r.root, 0700); err != nil {
		t.Fatal(err)
	}
	return r
}

func vmPipe(t *testing.T, current string, req vmRequest) vmReply {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	if err = DesktopVM(current, bytes.NewReader(body), &buffer); err != nil {
		t.Fatal(err)
	}
	var reply vmReply
	if err = json.Unmarshal(buffer.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestVMManagerProfiles(t *testing.T) {
	r := vmTestRegistry(t)
	old := filepath.Join(r.home, "Existing Cage")
	if err := writePrivate(filepath.Join(old, "config.json"), cage.DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	initial := vmPipe(t, filepath.Join(old, "config.json"), vmRequest{Action: "list"})
	if len(initial.Rows) != 2 || !initial.Rows[0].Default || !initial.Rows[1].Current {
		t.Fatal(initial)
	}
	if len(vmPipe(t, r.current, vmRequest{Action: "list"}).Rows) != 1 {
		t.Fatal("automatically approved an arbitrary sibling")
	}
	for _, req := range []vmRequest{{Action: "add", Name: "A", Directory: old}, {Action: "create", Name: "B $(false)"}} {
		if result := vmPipe(t, r.current, req); result.Issue != "" {
			t.Fatal(result.Issue)
		}
	}
	records, err := r.records()
	if err != nil || len(records) != 2 {
		t.Fatal(err, records)
	}
	if records[0].Directory != old || records[1].Directory == old || strings.Contains(records[1].Directory, "false") {
		t.Fatal(records)
	}
	if entries, err := os.ReadDir(records[1].Directory); err != nil || len(entries) > 0 {
		t.Fatal("copied data into new profile")
	}
	if err := writePrivate(cage.ResourceAllocationPath(records[1].config()), cage.ResourceAllocation{MemoryGiB: 2, CPUs: 1}); err != nil {
		t.Fatal(err)
	}
	list := vmPipe(t, records[1].config(), vmRequest{Action: "list"})
	if len(list.Rows) != 3 || list.Rows[0].Current || list.Rows[2].State != "setup" || !list.Rows[2].Current || list.Rows[2].CPUs != 1 || list.Rows[2].Memory != 2 || list.Rows[1].ID == list.Rows[2].ID {
		t.Fatal(list)
	}
	for i, p := range records {
		if reply := vmPipe(t, r.current, vmRequest{Action: "open", ID: list.Rows[i+1].ID}); reply.Config != p.config() {
			t.Fatal(reply)
		}
		if _, err := validateWorkspace(p.Directory, r.root); err == nil {
			t.Fatal("managed profile was shareable")
		}
	}
	if _, err := vmPrivate(r.index(), false); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv(cage.ConfigEnv); got != r.current {
		t.Fatalf("parent profile changed %s", got)
	}
}

func TestVMManagerRejectsAliasesEscapesAndReplacements(t *testing.T) {
	r := vmTestRegistry(t)
	p, err := r.add("Build", "")
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(r.home, "alias")
	if err := os.Symlink(p.Directory, alias); err != nil {
		t.Fatal(err)
	}
	for _, req := range []vmRequest{
		{Action: "create", Name: "Ｂuild"}, {Action: "create", Name: "build"}, {Action: "create", Name: "\u202eabc"},
		{Action: "create", Name: "a", Directory: alias}, {Action: "add", Name: "alias", Directory: alias},
		{Action: "add", Name: "a", Directory: r.root}, {Action: "add", Name: "a", Directory: p.Directory + "/../" + filepath.Base(p.Directory)},
		{Action: "add", Name: "a", Directory: t.TempDir()}, {Action: "add", Name: "a", Directory: r.home},
		{Action: "start", Directory: p.Directory, ID: p.ID}, {Action: "stop", ID: "../config.json"},
		{Action: "restart", ID: p.ID}, {Action: "open", ID: "default"}, {Action: "reset", ID: p.ID},
	} {
		if reply, err := r.execute(t.Context(), req); err == nil || reply.Config != "" {
			t.Fatalf("accepted %+v", req)
		}
	}
	if err := os.Symlink(r.current, p.config()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.execute(t.Context(), vmRequest{Action: "open", ID: p.ID}); err == nil {
		t.Fatal("accepted symlinked config")
	}
	if err := os.Rename(p.Directory, p.Directory+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	if result := vmPipe(t, r.current, vmRequest{Action: "list"}); result.Rows[1].State != "error" || result.Rows[0].State != "setup" {
		t.Fatal(result)
	}
	if _, err := r.execute(t.Context(), vmRequest{Action: "open", ID: p.ID}); err == nil {
		t.Fatal("replacement reused approval")
	}
	if err := os.WriteFile(r.index(), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.add("second", ""); err == nil {
		t.Fatal("overwrote corrupt index")
	}
}

func TestVMManagerLocksAndFailure(t *testing.T) {
	r := vmTestRegistry(t)
	lock, err := vmLock(filepath.Join(r.root, "local-vms.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.add("one", ""); err != errVMBusy {
		t.Fatal(err)
	}
	lock.Close()
	p, err := r.add("one", "")
	if err != nil {
		t.Fatal(err)
	}
	lock, err = vmLock(filepath.Join(p.Directory, "vm-operation.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.execute(t.Context(), vmRequest{Action: "start", ID: p.ID}); err != errVMBusy {
		t.Fatal(err)
	}
	lock.Close()
	if _, err := r.execute(t.Context(), vmRequest{Action: "start", ID: p.ID}); err != errVMState {
		t.Fatal(err)
	}
	if err := os.WriteFile(cage.ResourceAllocationPath(p.config()), []byte("private-data"), 0600); err != nil {
		t.Fatal(err)
	}
	if row := r.inspect(t.Context(), p); row.State != "error" || row.Issue != "resources" {
		t.Fatal(row)
	}
	var out bytes.Buffer
	if DesktopVM(r.current, strings.NewReader(`{"action":"start","command":"anything"}`), &out) == nil || out.Len() != 0 {
		t.Fatal("unexpected fields accepted")
	}
}

func TestVMManagerProjectAndStorageBoundary(t *testing.T) {
	r := vmTestRegistry(t)
	shared := filepath.Join(r.home, "projects")
	dir := filepath.Join(shared, "private")
	if err := writePrivate(filepath.Join(dir, "config.json"), cage.DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(filepath.Join(r.root, "projects.json"), sharedProjects{Paths: []string{shared}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.add("import", dir); err != errVMProfile {
		t.Fatal("approved a guest-writable project", err)
	}
	p, err := r.add("alpha", "")
	if err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(r.home, "backup")
	if err := os.Mkdir(backup, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(filepath.Join(p.Directory, "environment-storage.json"), map[string]any{
		"directory": filepath.Join(r.home, "storage"), "id": strings.Repeat("a", 32), "backups": []string{backup},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := validateWorkspace(backup, r.root); err == nil {
		t.Fatal("another environment's backup was shareable")
	}
	if err := os.Symlink(r.root, filepath.Join(p.Directory, "state")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.execute(t.Context(), vmRequest{Action: "open", ID: p.ID}); err != errVMProfile {
		t.Fatal("accepted unverified storage", err)
	}
}

func TestVMManagerRejectsDifferentControllerConfig(t *testing.T) {
	r := vmTestRegistry(t)
	f := newVMFixture(t, r, "A")
	f.configPath = filepath.Join(f.Directory, "other.json")
	for _, action := range []string{"open", "start", "stop", "restart"} {
		if _, err := r.execute(t.Context(), vmRequest{Action: action, ID: f.ID}); err != errVMState {
			t.Fatal(action, err)
		}
	}
	if len(f.history()) > 0 {
		t.Fatal("routed to another controller")
	}
	r.current = filepath.Join(r.root, "other.json")
	rows, err := r.execute(t.Context(), vmRequest{Action: "list"})
	if err != nil || rows.Rows[0].State != "error" {
		t.Fatal("alternate filename silently selected the default", err)
	}
}

// Use real launch tickets, controller file locks, status, session cookies
// and job polling. Intercept only the operations which would run a VM.
type vmFixture struct {
	*Server
	vmProfile
	mu       sync.Mutex
	calls    []string
	failStop bool
}

func (f *vmFixture) history() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func newVMFixture(t *testing.T, r vmRegistry, name string) *vmFixture {
	t.Helper()
	p, err := r.add(name, "")
	if err != nil {
		t.Fatal(err)
	}
	s := testServer(t)
	s.profile, s.configPath = p.Directory, p.config()
	s.token, s.session, s.instanceID = randomToken(), randomToken(), randomToken()
	s.identity, err = currentController()
	if err != nil {
		t.Fatal(err)
	}
	f := &vmFixture{Server: s, vmProfile: p}
	if err = writePrivate(filepath.Join(s.instanceDir(), "lima.yaml"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(s.instanceDir(), "disk"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	owner := filepath.Join(s.instanceDir(), "cage-running.json")
	real := s.handler()
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/api/start", "/api/desktop-local/release":
			f.mu.Lock()
			defer f.mu.Unlock()
			job := Job{Kind: "start", ID: randomToken()[:12]}
			if req.URL.Path == "/api/start" {
				if !s.hasTrustedView(req) || req.Header.Get(connectionHeader) != "local" {
					t.Error("missing local session")
					w.WriteHeader(401)
					return
				}
				if err := writePrivate(owner, map[string]int{"pid": os.Getpid()}); err != nil {
					t.Error(err)
				}
			} else {
				var in desktopLocalRequest
				if json.NewDecoder(req.Body).Decode(&in) != nil || !in.Stop || !in.Running || in.Token != s.token || in.ControllerID != s.desktopLocalSnapshot().ControllerID {
					t.Error("wrong stop owner")
					w.WriteHeader(409)
					return
				}
				job.Kind = "stop"
				if f.failStop {
					job.Error = "private-data"
				} else if err := os.Remove(owner); err != nil {
					t.Error(err)
				}
			}
			f.calls = append(f.calls, job.Kind)
			s.setJobForTest(job)
			if job.Kind == "stop" {
				jsonReply(w, desktopLocalReply{JobRunning: true, JobID: job.ID})
			} else {
				jsonReply(w, job)
			}
		default:
			real.ServeHTTP(w, req)
		}
	}))
	t.Cleanup(service.Close)
	port := service.Listener.Addr().(*net.TCPAddr).Port
	s.origin = strings.Replace(service.URL, "127.0.0.1", "localhost", 1)
	lock, err := vmLock(filepath.Join(s.profile, "control.lock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	if err := writePrivate(filepath.Join(s.profile, "control.json"), controlFile{Port: port, PID: os.Getpid(), Token: s.token, Controller: s.identity}); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestVMManagerLifecycleAndIsolation(t *testing.T) {
	r := vmTestRegistry(t)
	a, b := newVMFixture(t, r, "A"), newVMFixture(t, r, "B")
	act := func(f *vmFixture, action string) string {
		t.Helper()
		row := r.inspect(context.Background(), f.vmProfile)
		reply := vmPipe(t, r.current, vmRequest{Action: action, ID: row.ID, Revision: row.Revision})
		if reply.Issue != "" {
			t.Fatalf("%s %+v returned %s", action, row, reply.Issue)
		}
		return row.Revision
	}
	act(a, "start")
	act(b, "start")
	revision := act(a, "restart")
	if _, err := r.execute(t.Context(), vmRequest{Action: "stop", ID: a.ID, Revision: revision}); err != errVMState {
		t.Fatal("reused stale confirmation", err)
	}
	if !slices.Equal(a.history(), []string{"start", "stop", "start"}) || !slices.Equal(b.history(), []string{"start"}) {
		t.Fatal(a.history(), b.history())
	}
	act(a, "stop")
	if r.inspect(t.Context(), a.vmProfile).State != "stopped" || r.inspect(t.Context(), b.vmProfile).State != "running" {
		t.Fatal("stopped wrong profile")
	}
	b.mu.Lock()
	b.failStop = true
	b.mu.Unlock()
	row := r.inspect(t.Context(), b.vmProfile)
	if got := vmPipe(t, r.current, vmRequest{Action: "restart", ID: b.ID, Revision: row.Revision}); got.Issue != "job" || !slices.Equal(b.history(), []string{"start", "stop"}) {
		t.Fatal(got, b.history())
	}
	b.account.lock()
	if row := r.inspect(t.Context(), b.vmProfile); row.State != "locked" || !row.Running {
		t.Fatal(row)
	}
	if _, err := r.execute(t.Context(), vmRequest{Action: "stop", ID: b.ID, Revision: row.Revision}); err != errVMState {
		t.Fatal("ignored manual lock")
	}
	b.setJobForTest(Job{Running: true})
	if row := r.inspect(t.Context(), b.vmProfile); row.State != "busy" {
		t.Fatal(row)
	}
	if _, err := os.Stat(filepath.Join(r.root, "control.json")); !os.IsNotExist(err) {
		t.Fatal("default controller started")
	}
}
