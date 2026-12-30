package devsup

import (
	"context"
	"encoding/json"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// witness: internal/devsup/control_unix.go | resp.Copy, resp.Code = &snapshot, CodeOK → resp.Copy, resp.Code = &snapshot, CodeFailed
func TestStartPhase_STCopyControl_ReportsSuccessfulSnapshots(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		after Status
	}{
		{name: "snapshot"},
		{name: "already changed", after: StatusRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			s, err := New(Config{Root: dir, StateDir: dir, Tasks: func() (Tasks, bool) { return Tasks{}, false }})
			if err != nil {
				t.Fatal(err)
			}
			client, server := net.Pipe()
			defer client.Close()
			if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			go s.handle(server)
			if err := json.NewEncoder(client).Encode(Request{Verb: VerbCopyState, After: tc.after}); err != nil {
				t.Fatal(err)
			}
			var got Response
			if err := json.NewDecoder(client).Decode(&got); err != nil {
				t.Fatal(err)
			}
			if got.Code != CodeOK || got.Error != "" || got.Copy == nil || got.Copy.Status != StatusStopped {
				t.Fatalf("response = %+v, want a successful stopped snapshot", got)
			}
		})
	}
}

// witness: internal/devsup/supervisor_unix.go | f.accepts = f.answered → f.accepts = false
func TestStartPhase_STCopyWait_TransitionsAnswerTheHeldWait(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Config{Root: dir, StateDir: dir, Tasks: func() (Tasks, bool) { return Tasks{}, false }})
		if err != nil {
			t.Fatal(err)
		}
		g := &group{done: make(chan struct{})}
		sv := &server{name: "web", spec: Server{Name: "web", Port: 3000, Command: "app"}, desired: DesiredRunning, g: g, answered: true, retry: true, starts: 1, startBegun: time.Now()}
		s.servers["web"], s.previewName = sv, "web"
		results := make(chan CopySnapshot, 1)
		wait := func(after Status) {
			go func() {
				got, e := s.WaitCopy(t.Context(), after, nil)
				if e != nil {
					t.Error(e)
					return
				}
				results <- got
			}()
			synctest.Wait()
		}
		wait(StatusRunning)
		select {
		case got := <-results:
			t.Fatalf("running wait answered early: %+v", got)
		default:
		}
		close(g.done)
		s.watchExit(sv, g)
		synctest.Wait()
		if got := <-results; got.Status != StatusCrashed {
			t.Fatalf("exit = %s, want crashed", got.Status)
		}
		wait(StatusCrashed)
		s.mu.Lock()
		sv.starting = true
		s.mu.Unlock()
		s.persist()
		synctest.Wait()
		if got := <-results; got.Status != StatusStarting {
			t.Fatalf("next start = %s, want starting", got.Status)
		}
		wait(StatusStarting)
		if err := s.Stop("web"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := <-results; got.Status != StatusStopped {
			t.Fatalf("stop = %s, want stopped", got.Status)
		}
		got, err := s.WaitCopy(context.Background(), StatusRunning, nil)
		if err != nil || got.Status != StatusStopped {
			t.Fatalf("already left = %+v, %v; want stopped", got, err)
		}
	})
}

// witness: internal/devsup/supervisor_unix.go | 		sv.listenWaitEnded = false → 		sv.answered = true
func TestStartPhase_STCopyLate_APortThatOpensAfterTheWaitRunsTheCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := New(Config{Root: dir, StateDir: dir, Tasks: func() (Tasks, bool) { return Tasks{}, false }})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("the listener has no TCP address")
	}
	g := &group{done: make(chan struct{})}
	sv := &server{name: "web", spec: Server{Name: "web", Port: addr.Port, Command: "app"}, desired: DesiredRunning, g: g, answered: true, listenWaitEnded: true, starts: 1}
	s.servers["web"], s.previewName = sv, "web"
	copyStatus := func() Status {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.copyStatusLocked()
	}
	if got := copyStatus(); got != StatusCrashed {
		t.Fatalf("past the wait with no port = %s, want crashed", got)
	}
	s.awaitLatePort(sv, g, addr.Port)
	if got := copyStatus(); got != StatusRunning {
		t.Errorf("once the port accepts = %s, want running", got)
	}
}

// witness: internal/devsup/supervisor_unix.go | 		v.kind, v.status = previewFinal, StatusStarting → 		v.kind = previewHold
// witness: internal/devsup/supervisor_unix.go | if v.status == StatusRunning && sv.listenWaitEnded { → if sv.listenWaitEnded {
func TestPreview_PVStalled_AServerPastItsListenWaitIsNotSaidToBeStarting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := New(Config{Root: dir, StateDir: dir, Tasks: func() (Tasks, bool) { return Tasks{}, false }})
	if err != nil {
		t.Fatal(err)
	}
	sv := &server{name: "web", spec: Server{Name: "web", Port: 3000, Command: "app"}, desired: DesiredRunning, g: &group{done: make(chan struct{})}, starts: 1}
	s.servers["web"], s.previewName = sv, "web"
	awaited, _ := s.previewView("web")
	if awaited.kind != previewHold {
		t.Fatalf("while its port is awaited = %+v, want the page that says it is starting", awaited)
	}
	sv.answered, sv.listenWaitEnded = true, true
	stalled, _ := s.previewView("web")
	title, says := pageText(stalled, time.Now())
	if pageMark(stalled) != PageMarkFinal || title != "The dev server does not answer" || !slices.Contains(says, "web started, but nothing answers on its port.") {
		t.Errorf("past the wait = %s, %q %q; want the final page that says nothing answers", pageMark(stalled), title, says)
	}
	if !holdDone(pageID(awaited), stalled) {
		t.Error("the page that says it is starting stays open past the wait")
	}
	sv.starting = true
	if again, _ := s.previewView("web"); again.kind != previewHold {
		t.Errorf("once it is started again = %+v, want the page that says it is starting", again)
	}
	sv.starting, sv.listenWaitEnded = false, false
	if late, _ := s.previewView("web"); late.kind != previewForward || !holdDone(pageID(stalled), late) {
		t.Errorf("once its port accepts late = %+v, want its requests forwarded and the page opening it", late)
	}
}

// witness: internal/devsup/preview.go | case time.Since(s.since) >= ListenWait: → case time.Since(s.since) > ListenWait:
// witness: internal/devsup/preview.go | if time.Since(s.last) > 2*holdWait { → if false {
func TestPreview_PVSilent_AWorkingServerStopsAnswering(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		began := time.Now().Add(-2 * ListenWait)
		sv := &server{name: "web", spec: Server{Port: 3000}, desired: DesiredRunning, g: &group{}, answered: true, startedAt: &began}
		s := &Supervisor{servers: map[string]*server{"web": sv}}
		var served string
		for _, tc := range []struct {
			name   string
			after  time.Duration
			reply  reply
			want   previewKind
			reload bool
			// nobody asks during after
			unasked bool
		}{
			{"first refusal", 0, replyNone, previewHold, true, false},
			{"still waiting", ListenWait - time.Second, replyNone, previewHold, false, false},
			{"wait expired", time.Second, replyNone, previewFinal, true, false},
			{"still unavailable", holdWait, replyNone, previewFinal, false, false},
			{"answers again", 0, replyReal, previewForward, true, false},
			{"next outage", 0, replyNone, previewHold, true, false},
			{"wait expired again", ListenWait, replyNone, previewFinal, true, false},
			{"asked after nobody looked", 3 * holdWait, replyNone, previewHold, true, true},
		} {
			// An open page asks all along; a gap longer than its request is nobody asking.
			v, _ := s.previewView("web")
			left := tc.after
			for ; !tc.unasked && left > holdWait; left -= holdWait {
				time.Sleep(holdWait)
				probedView(v, tc.reply)
			}
			time.Sleep(left)
			got := probedView(v, tc.reply)
			if got.kind != tc.want || got.status != StatusRunning || holdDone(served, got) != tc.reload {
				t.Fatalf("%s: view = %+v, reload = %t, want kind %d and reload %t", tc.name, got, holdDone(served, got), tc.want, tc.reload)
			}
			served = pageID(got)
			if tc.want == previewFinal && served != pageID(previewView{kind: previewFinal, name: "web", status: StatusStarting}) {
				t.Fatalf("%s: want the page that says the server does not answer", tc.name)
			}
		}
	})
}

// witness: internal/devsup/supervisor_unix.go | statuses = append(statuses, transition(sv)) → statuses = append(statuses, StatusStopped)
// witness: internal/devsup/supervisor_unix.go | if sv.spec.Port != 0 { → if sv.spec.Port != 0 && false {
// witness: internal/devsup/supervisor_unix.go | if sv.source != SourceDeclared || sv.spec.Command == "" { → if sv.source != SourceDeclared {
// witness: internal/devsup/state.go | for _, status := range []Status{StatusStarting, StatusCrashed, StatusRunning} { → for _, status := range []Status{StatusStarting, StatusCrashed} {
func TestStartPhase_STCopyWorker_ACopyWithNoPreviewServerIsItsProcesses(t *testing.T) {
	t.Parallel()
	live := func() *group { return &group{done: make(chan struct{})} }
	worker := func(port int) Server { return Server{Name: "worker", Port: port, Command: "worker"} }
	for _, tc := range []struct {
		name    string
		servers []*server
		want    Status
	}{
		{name: "a running worker with no port runs", want: StatusRunning, servers: []*server{
			{name: "worker", spec: worker(0), source: SourceDeclared, desired: DesiredRunning, g: live()},
		}},
		{name: "a stopped worker", want: StatusStopped, servers: []*server{
			{name: "worker", spec: worker(0), source: SourceDeclared, desired: DesiredStopped},
		}},
		{name: "a crashed worker beside a running one", want: StatusCrashed, servers: []*server{
			{name: "worker", spec: worker(0), source: SourceDeclared, desired: DesiredRunning, exit: &Exit{Code: 1}},
			{name: "mailer", spec: Server{Name: "mailer", Command: "mailer"}, source: SourceDeclared, desired: DesiredRunning, g: live()},
		}},
		{name: "a starting worker beside a crashed one", want: StatusStarting, servers: []*server{
			{name: "worker", spec: worker(0), source: SourceDeclared, desired: DesiredRunning, starting: true},
			{name: "mailer", spec: Server{Name: "mailer", Command: "mailer"}, source: SourceDeclared, desired: DesiredRunning, exit: &Exit{Code: 1}},
		}},
		// A ported server could carry the preview flag: the copy stays stopped as
		// before, so moving the flag still moves the copy between stopped and
		// running and wakes a held wait.
		{name: "two ported servers, none marked preview", want: StatusStopped, servers: []*server{
			{name: "worker", spec: worker(3001), source: SourceDeclared, desired: DesiredRunning, g: live(), answered: true},
			{name: "admin", spec: Server{Name: "admin", Port: 3002, Command: "admin"}, source: SourceDeclared, desired: DesiredRunning, g: live(), answered: true},
		}},
		{name: "a lease's runtime server is no declared process", want: StatusStopped, servers: []*server{
			{name: "crew", spec: worker(0), source: SourceRuntime, desired: DesiredRunning, g: live()},
		}},
		{name: "a worker known only from saved state, the declaration unreadable", want: StatusRunning, servers: []*server{
			{name: "worker", spec: worker(0), source: SourceDeclared, desired: DesiredRunning, g: live()},
			{name: "mailer", source: SourceDeclared, desired: DesiredRunning},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			s, err := New(Config{Root: dir, StateDir: dir, Tasks: func() (Tasks, bool) { return Tasks{}, false }})
			if err != nil {
				t.Fatal(err)
			}
			for _, sv := range tc.servers {
				s.servers[sv.name] = sv
			}
			got, err := s.WaitCopy(t.Context(), "", nil)
			if err != nil || got.Status != tc.want {
				t.Fatalf("copy = %+v, %v; want %s", got, err, tc.want)
			}
		})
	}
}

// witness: internal/devsup/supervisor_unix.go | if facts.currentStatus(ctx) != afterServers[name] { → if facts.currentStatus(ctx) != afterServers[name] && afterServers[name] == StatusStopped {
func TestStartPhase_STCopyServers_AChangedSiblingAnswersTheHeldWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		before   Status
		starting bool
		exit     *Exit
	}{
		{before: StatusStarting, starting: true},
		{before: StatusCrashed, exit: &Exit{Code: 1}},
	} {
		t.Run(string(tc.before), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				s, err := New(Config{Root: dir, StateDir: dir, Tasks: func() (Tasks, bool) { return Tasks{}, false }})
				if err != nil {
					t.Fatal(err)
				}
				const name = "worker"
				s.servers[name] = &server{name: name, spec: Server{Name: name, Port: 3001, Command: "worker"},
					desired: DesiredRunning, starting: tc.starting, exit: tc.exit}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				type result struct {
					snapshot CopySnapshot
					err      error
				}
				done := make(chan result, 1)
				go func() {
					snapshot, err := s.WaitCopy(ctx, StatusStopped, map[string]Status{name: tc.before})
					done <- result{snapshot, err}
				}()
				synctest.Wait()
				select {
				case got := <-done:
					t.Fatalf("unchanged servers answered the wait: %+v", got)
				default:
				}
				if err := s.Stop(name); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				select {
				case got := <-done:
					if got.err != nil || got.snapshot.Status != StatusStopped {
						t.Fatalf("wait = %+v, want the unchanged stopped preview state", got)
					}
				default:
					t.Fatalf("stopping %s did not answer the held wait", name)
				}
			})
		})
	}
}
