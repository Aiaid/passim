package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/passim/passim/internal/db"
	"github.com/passim/passim/internal/docker"
	"github.com/passim/passim/internal/hy2probe"
	"github.com/passim/passim/internal/task"
)

var hy2TestRef = "tobyxdd/hysteria@sha256:" + strings.Repeat("b", 64)

type hy2EngineStub struct {
	docker.MockClient
	mode, live                string
	pulls, switches, restores int
}

func (s *hy2EngineStub) Hy2RemoveRetained(context.Context, string, string, string, string, string) error {
	return nil
}

func (s *hy2EngineStub) Hy2RollbackReady(_ context.Context, appID, oldID, imageID string) error {
	if appID == "" || oldID != s.live || imageID != "old-image" || s.mode == "no_rollback" {
		return errors.New("original image unavailable for rollback")
	}
	return nil
}

func (s *hy2EngineStub) Hy2Inspect(_ context.Context, app, id string) (docker.Hy2Image, error) {
	if s.live != id {
		return docker.Hy2Image{}, errors.New("not running")
	}
	if id == "new" {
		return docker.Hy2Image{Version: "v2.14.1", Ref: hy2TestRef, ID: "new-image"}, nil
	}
	return docker.Hy2Image{Version: "v2.14.0", Ref: "tobyxdd/hysteria", ID: "old-image"}, nil
}
func (s *hy2EngineStub) Hy2Prepare(_ context.Context, app, id, ref, attempt string) (string, error) {
	s.pulls++
	if ref != hy2TestRef || s.mode == "pull" {
		return "", errors.New("pull failed")
	}
	return "new", nil
}
func (s *hy2EngineStub) Hy2Switch(_ context.Context, app, old, new, attempt string) error {
	s.switches++
	s.live = new
	return nil
}
func (s *hy2EngineStub) Hy2Restore(_ context.Context, app, old, new, attempt string) error {
	s.restores++
	if s.mode == "restore" {
		return errors.New("restore failed")
	}
	s.live = old
	return nil
}

type maintenanceFixture struct {
	deps          Deps
	engine        *hy2EngineStub
	router        http.Handler
	token, id     string
	now           time.Time
	releaseWorker chan struct{}
}

func newMaintenanceFixture(t *testing.T, mode string) *maintenanceFixture {
	t.Helper()
	database := openDB(t)
	jwt := initAuth(t, database)
	engine := &hy2EngineStub{live: "old", mode: mode}
	q := task.NewQueue(database, 8)
	f := &maintenanceFixture{id: "00000000-0000-0000-0000-000000000011", engine: engine, now: time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC)}
	m := &Hy2Maintenance{engine: engine, now: func() time.Time { return f.now },
		resolve: func(context.Context) (string, string, error) { return "v2.14.1", hy2TestRef, nil },
		ready:   func(Deps, *db.App) error { return nil },
		probe: func(context.Context, Deps, *db.App) error {
			if mode == "baseline" || engine.live == "new" && mode != "" || engine.live == "old" && engine.restores > 0 && mode == "restore_probe" {
				return errors.New("IPv6 Hysteria probe failed")
			}
			return nil
		}}
	f.deps = Deps{DB: database, JWT: jwt, Docker: engine, Hy2: m, Tasks: q}
	if err := db.CreateApp(database, &db.App{ID: f.id, Template: "hysteria", ContainerID: "old", Status: "running", Settings: `{"port":41443,"dual_stack":true,"password":"synth-pw"}`, Generated: `{"stats_secret":"synth-stat"}`}); err != nil {
		t.Fatal(err)
	}
	RegisterTaskHandlers(q, f.deps)
	f.releaseWorker = make(chan struct{})
	q.RegisterHandler("hold-test-worker", func(ctx context.Context, _ *task.Task) error {
		select {
		case <-f.releaseWorker:
		case <-ctx.Done():
		}
		return nil
	})
	q.Start(1)
	t.Cleanup(q.Stop)
	if _, err := q.Enqueue("hold-test-worker", "", "{}"); err != nil {
		t.Fatal(err)
	}
	f.token, _, _ = jwt.Issue(1)
	f.router = NewRouter(f.deps)
	return f
}
func (f *maintenanceFixture) call(t *testing.T, method, suffix string, body any, want int) hy2Status {
	t.Helper()
	w := doRequest(f.router, method, "/api/apps/"+f.id+"/image-update"+suffix, f.token, body)
	if w.Code != want {
		t.Fatalf("%s %s = %d: %s", method, suffix, w.Code, w.Body)
	}
	for _, credential := range []string{"synth-pw", "synth-stat", "hysteria2://"} {
		if strings.Contains(w.Body.String(), credential) {
			t.Fatal("credential in maintenance response")
		}
	}
	var s hy2Status
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	return s
}
func (f *maintenanceFixture) startWorker(t *testing.T) {
	t.Helper()
	close(f.releaseWorker)
}

func TestHy2ImageUpdateRoutes(t *testing.T) {
	for _, tc := range []struct {
		mode, status, live        string
		pulls, switches, restores int
	}{
		{"", "installed", "new", 1, 1, 0}, {"baseline", "failed", "old", 0, 0, 0}, {"pull", "failed", "old", 1, 0, 0}, {"probe", "restored", "old", 1, 1, 1},
		{"restore", "rollback_failed", "new", 1, 1, 1}, {"restore_probe", "rollback_failed", "old", 1, 1, 1},
	} {
		t.Run(tc.status+"_"+tc.mode, func(t *testing.T) {
			f := newMaintenanceFixture(t, tc.mode)
			s := f.call(t, "GET", "", nil, 200)
			if !s.AutoInstall || s.WindowHour != 3 || s.Status != "idle" || len(s.History) != 0 {
				t.Fatal(s)
			}
			s = f.call(t, "POST", "/check", nil, 200)
			if s.Status != "available" || s.TargetImage != hy2TestRef || s.LastChecked == "" {
				t.Fatal(s)
			}
			f.call(t, "POST", "/install", map[string]string{"digest": "tobyxdd/hysteria:latest"}, 409)
			f.call(t, "POST", "/install", map[string]string{"digest": s.TargetImage}, 202)
			f.call(t, "POST", "/install", map[string]string{"digest": s.TargetImage}, 409)
			for _, method := range []string{"PATCH", "DELETE"} {
				if w := doRequest(f.router, method, "/api/apps/"+f.id, f.token, nil); w.Code != 409 {
					t.Fatalf("%s allowed concurrent write: %d", method, w.Code)
				}
			}
			s = f.call(t, "GET", "", nil, 200)
			if len(s.History) != 1 || s.Status != "queued" || s.History[0].Automatic {
				t.Fatal(s)
			}
			f.startWorker(t)
			tsk := waitForTask(t, f.deps.DB, s.History[0].ID, 4*time.Second)
			s = f.call(t, "GET", "", nil, 200)
			wantTask := task.StatusFailed
			if tc.status == "installed" {
				wantTask = task.StatusCompleted
			}
			if s.Status != tc.status || tsk.Status != wantTask || len(s.History) != 1 || s.History[0].Status != tc.status || s.History[0].OldImage != "old-image" {
				t.Fatalf("state=%+v task=%+v", s, tsk)
			}
			if f.engine.live != tc.live || f.engine.pulls != tc.pulls || f.engine.switches != tc.switches || f.engine.restores != tc.restores {
				t.Fatalf("unexpected engine: %+v", f.engine)
			}
			app, err := db.GetApp(f.deps.DB, f.id)
			if err != nil || !strings.Contains(app.Generated, "synth-stat") || !strings.Contains(app.Settings, "synth-pw") {
				t.Fatal("original configuration lost")
			}
			if tc.status == "installed" {
				s = f.call(t, "POST", "/check", nil, 200)
				if s.Status != "current" || s.RunningVersion != "v2.14.1" || app.ContainerID != "new" {
					t.Fatal(s)
				}
				f.call(t, "POST", "/install", map[string]string{"digest": s.TargetImage}, 409)
			}
			if tc.status == "rollback_failed" && tc.mode == "restore" {
				f.call(t, "POST", "/verify-recovery", nil, 409)
				f.engine.live = "old" // operator restored the recorded container
				s = f.call(t, "POST", "/verify-recovery", nil, 200)
				if s.Status != "restored" || s.History[0].Status != "rollback_failed" {
					t.Fatal(s)
				}
			}
		})
	}
}

func TestHy2WindowAndSuppression(t *testing.T) {
	f := newMaintenanceFixture(t, "probe")
	f.now = f.now.Add(-time.Hour)
	f.deps.Hy2.tick(context.Background(), f.deps)
	var attempts int
	if err := f.deps.DB.QueryRow("SELECT COUNT(*) FROM hy2_attempts WHERE app_id=?", f.id).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatal("scheduler ran outside default window", err)
	}
	// No prior status read or saved policy: the scheduler must find existing apps.
	f.now = f.now.Add(time.Hour)
	f.deps.Hy2.tick(context.Background(), f.deps)
	f.deps.Hy2.tick(context.Background(), f.deps)
	s := f.call(t, "GET", "", nil, 200)
	if !s.AutoInstall || s.PolicyExplicit || s.WindowHour != 3 || len(s.History) != 1 || !s.History[0].Automatic {
		t.Fatal(s)
	}
	f.startWorker(t)
	waitForTask(t, f.deps.DB, s.History[0].ID, 4*time.Second)
	f.now = f.now.AddDate(0, 0, 1)
	f.deps.Hy2.tick(context.Background(), f.deps)
	s = f.call(t, "GET", "", nil, 200)
	if len(s.History) != 1 || s.History[0].Status != "restored" || f.engine.pulls != 1 {
		t.Fatal(s)
	}
}

func TestHy2SavedOffSurvivesRestart(t *testing.T) {
	f := newMaintenanceFixture(t, "baseline")
	s := f.call(t, "GET", "", nil, 200)
	if !s.AutoInstall || s.PolicyExplicit {
		t.Fatal(s)
	}
	s = f.call(t, "PUT", "/policy", map[string]any{"auto_install": false, "window_hour_utc": 3}, 200)
	if s.AutoInstall || !s.PolicyExplicit {
		t.Fatal("explicit OFF was not saved when baseline was unhealthy")
	}
	if err := db.Migrate(f.deps.DB); err != nil {
		t.Fatal(err)
	}
	if err := RecoverHy2Updates(f.deps.DB); err != nil {
		t.Fatal(err)
	}
	f.deps.Hy2.tick(context.Background(), f.deps)
	s = f.call(t, "POST", "/check", nil, 200)
	if s.AutoInstall || !s.PolicyExplicit || s.Status != "available" || len(s.History) != 0 {
		t.Fatal(s)
	}
	f.engine.mode = ""
	f.deps.Hy2.probe = func(context.Context, Deps, *db.App) error { return nil }
	f.call(t, "POST", "/install", map[string]string{"digest": hy2TestRef}, 202)
	id := f.call(t, "GET", "", nil, 200).History[0].ID
	f.startWorker(t)
	waitForTask(t, f.deps.DB, id, 4*time.Second)
	s = f.call(t, "GET", "", nil, 200)
	if s.AutoInstall || s.Status != "installed" || len(s.History) != 1 || s.History[0].Automatic {
		t.Fatal("manual install while automatic maintenance is disabled", s)
	}
}

func TestHy2LegacyPolicyMigration(t *testing.T) {
	for _, tc := range []struct {
		name         string
		row, enabled bool
		hour         int
	}{
		{"saved ON", true, true, 9},
		{"saved OFF", true, false, 9},
		{"no saved row", false, true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMaintenanceFixture(t, "")
			// Only replace the empty table in this test's temporary SQLite DB.
			// Old installations defaulted the column to OFF and had no marker
			// to distinguish a saved OFF from a settings read.
			if _, err := f.deps.DB.Exec(`DROP TABLE hy2_maintenance;
				CREATE TABLE hy2_maintenance (
					app_id TEXT PRIMARY KEY REFERENCES apps(id) ON DELETE CASCADE,
					auto_install INTEGER NOT NULL DEFAULT 0,
					window_hour INTEGER NOT NULL DEFAULT 3,
					last_window TEXT NOT NULL DEFAULT '',
					last_checked TEXT NOT NULL DEFAULT '',
					target_version TEXT NOT NULL DEFAULT '',
					target_image TEXT NOT NULL DEFAULT '',
					installed_pin TEXT NOT NULL DEFAULT '',
					status TEXT NOT NULL DEFAULT 'idle',
					detail TEXT NOT NULL DEFAULT ''
				)`); err != nil {
				t.Fatal(err)
			}
			if tc.row {
				if _, err := f.deps.DB.Exec("INSERT INTO hy2_maintenance(app_id,auto_install,window_hour) VALUES(?,?,?)", f.id, tc.enabled, tc.hour); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := db.Migrate(f.deps.DB); err != nil {
					t.Fatal(err)
				}
				if err := RecoverHy2Updates(f.deps.DB); err != nil {
					t.Fatal(err)
				}
				s := f.call(t, "GET", "", nil, 200)
				if s.AutoInstall != tc.enabled || s.PolicyExplicit != tc.row || s.WindowHour != tc.hour {
					t.Fatalf("legacy policy was overwritten: %+v", s)
				}
			}
		})
	}
}

func TestHy2InterruptedAttempt(t *testing.T) {
	for _, phase := range []string{"preparing", "switching", "verifying", "rolling_back"} {
		t.Run(phase, func(t *testing.T) {
			f := newMaintenanceFixture(t, "")
			f.call(t, "POST", "/check", nil, 200)
			f.call(t, "POST", "/install", map[string]string{"digest": hy2TestRef}, 202)
			id := f.call(t, "GET", "", nil, 200).History[0].ID
			candidate := "new"
			if phase == "preparing" {
				candidate = ""
			}
			if err := hy2Phase(f.deps.DB, id, f.id, phase, "", candidate, "", ""); err != nil {
				t.Fatal(err)
			}
			if err := RecoverHy2Updates(f.deps.DB); err != nil {
				t.Fatal(err)
			}
			s := f.call(t, "GET", "", nil, 200)
			tsk, err := task.Get(f.deps.DB, id)
			if err != nil || tsk == nil || tsk.Status != task.StatusFailed || len(s.History) != 1 || s.Status != "manual_review" || s.History[0].Status != "manual_review" || s.History[0].Candidate != candidate || s.History[0].OldContainer != "old" {
				t.Fatal(s, tsk, err)
			}
			f.call(t, "POST", "/check", nil, 409)
			f.call(t, "POST", "/verify-recovery", nil, 200)
		})
	}
}

func TestHy2DeferredWindowCanRunNextDay(t *testing.T) {
	f := newMaintenanceFixture(t, "")
	f.deps.Hy2.tick(context.Background(), f.deps)
	s := f.call(t, "GET", "", nil, 200)
	if len(s.History) != 1 {
		t.Fatalf("missing default automatic reservation: %+v", s)
	}
	first := s.History[0].ID
	f.now = f.now.Add(time.Hour) // blocked worker missed the selected hour
	f.startWorker(t)
	waitForTask(t, f.deps.DB, first, 4*time.Second)
	if s := f.call(t, "GET", "", nil, 200); s.Status != "deferred" || f.engine.switches != 0 {
		t.Fatal(s)
	}
	f.now = f.now.Add(23 * time.Hour)
	f.deps.Hy2.tick(context.Background(), f.deps)
	var id string
	if err := f.deps.DB.QueryRow("SELECT id FROM hy2_attempts ORDER BY rowid DESC LIMIT 1").Scan(&id); err != nil || id == first {
		t.Fatal("next window was suppressed", err)
	}
	waitForTask(t, f.deps.DB, id, 4*time.Second)
	if s := f.call(t, "GET", "", nil, 200); s.Status != "installed" {
		t.Fatal(s)
	}
}

func TestHy2LateProbeFailure(t *testing.T) {
	f := newMaintenanceFixture(t, "")
	count := 0
	f.deps.Hy2.probe = func(context.Context, Deps, *db.App) error {
		count++
		if count == 3 {
			return errors.New("IPv4 Hysteria probe failed")
		} // second candidate sample
		return nil
	}
	f.call(t, "POST", "/check", nil, 200)
	f.call(t, "POST", "/install", map[string]string{"digest": hy2TestRef}, 202)
	id := f.call(t, "GET", "", nil, 200).History[0].ID
	f.startWorker(t)
	waitForTask(t, f.deps.DB, id, 4*time.Second)
	if s := f.call(t, "GET", "", nil, 200); s.Status != "restored" || count != 4 {
		t.Fatal(s, count)
	}
}

func TestHy2CommittedOutcomeSurvivesWorkerCrash(t *testing.T) {
	f := newMaintenanceFixture(t, "")
	f.call(t, "POST", "/check", nil, 200)
	f.call(t, "POST", "/install", map[string]string{"digest": hy2TestRef}, 202)
	id := f.call(t, "GET", "", nil, 200).History[0].ID
	if err := hy2Phase(f.deps.DB, id, f.id, "installed", "Verified", "new", "new", hy2TestRef); err != nil {
		t.Fatal(err)
	}
	if err := RecoverHy2Updates(f.deps.DB); err != nil {
		t.Fatal(err)
	}
	tsk, err := task.Get(f.deps.DB, id)
	if err != nil || tsk.Status != "completed" {
		t.Fatal(tsk, err)
	}
}

func TestHy2WorkerJournalFailure(t *testing.T) {
	f := newMaintenanceFixture(t, "")
	f.call(t, "POST", "/check", nil, 200)
	f.call(t, "POST", "/install", map[string]string{"digest": hy2TestRef}, 202)
	id := f.call(t, "GET", "", nil, 200).History[0].ID
	if err := task.UpdateStatus(f.deps.DB, id, "failed", "fixture disk error", 1); err != nil {
		t.Fatal(err)
	}
	if err := reconcileHy2Tasks(f.deps.DB); err != nil {
		t.Fatal(err)
	}
	if s := f.call(t, "GET", "", nil, 200); s.Status != "manual_review" || s.History[0].Status != "manual_review" {
		t.Fatal(s)
	}
}

func TestHy2AutomaticPreflight(t *testing.T) {
	for _, failure := range []string{"configuration", "IPv4 probe", "IPv6 probe", "rollback image"} {
		t.Run(failure, func(t *testing.T) {
			f := newMaintenanceFixture(t, "")
			if failure == "rollback image" {
				f.engine.mode = "no_rollback"
			} else if failure == "configuration" {
				f.deps.Hy2.ready = func(Deps, *db.App) error { return errors.New("missing trusted probe configuration") }
			} else {
				f.deps.Hy2.probe = func(context.Context, Deps, *db.App) error { return errors.New(failure + " failed") }
			}
			s := f.call(t, "PUT", "/policy", map[string]any{"auto_install": true, "window_hour_utc": 3}, 200)
			if !s.AutoInstall || !s.PolicyExplicit {
				t.Fatal("valid policy was not persisted independently of runtime health", s)
			}
			f.deps.Hy2.tick(context.Background(), f.deps)
			s = f.call(t, "GET", "", nil, 200)
			if s.Status != "available" || s.Detail == "" || len(s.History) != 0 || f.engine.pulls != 0 || f.engine.switches != 0 {
				t.Fatalf("unsafe attempt after %s: %+v", failure, s)
			}
			if strings.Contains(failure, "probe") && !strings.Contains(s.Detail, failure) {
				t.Fatalf("skipped automatic attempt omitted the failed address family: %s", s.Detail)
			}
			var tasks int
			if err := f.deps.DB.QueryRow("SELECT count(*) FROM tasks WHERE type='hy2-image-update'").Scan(&tasks); err != nil || tasks != 0 {
				t.Fatal("preflight failure created a task", err)
			}
			f.now = f.now.AddDate(0, 0, 1)
			f.deps.Hy2.ready = func(Deps, *db.App) error { return nil }
			f.deps.Hy2.probe = func(context.Context, Deps, *db.App) error { return nil }
			f.engine.mode = ""
			f.deps.Hy2.tick(context.Background(), f.deps)
			s = f.call(t, "GET", "", nil, 200)
			if len(s.History) != 1 || !s.History[0].Automatic {
				t.Fatal("healthy next window suppressed", s)
			}
			f.startWorker(t)
			if tsk := waitForTask(t, f.deps.DB, s.History[0].ID, 4*time.Second); tsk.Status != task.StatusCompleted {
				t.Fatal(tsk)
			}
		})
	}
}

func TestHy2QueuedAutomaticRechecksBeforeSwitch(t *testing.T) {
	for _, change := range []string{"probe", "rollback image", "user disables policy", "probe after pull"} {
		t.Run(change, func(t *testing.T) {
			f := newMaintenanceFixture(t, "")
			f.deps.Hy2.tick(context.Background(), f.deps)
			s := f.call(t, "GET", "", nil, 200)
			if len(s.History) != 1 || !s.History[0].Automatic {
				t.Fatal("missing queued automatic attempt", s)
			}
			switch change {
			case "probe":
				f.deps.Hy2.probe = func(context.Context, Deps, *db.App) error { return errors.New("IPv6 client unavailable") }
			case "rollback image":
				f.engine.mode = "no_rollback"
			case "user disables policy":
				f.call(t, "PUT", "/policy", map[string]any{"auto_install": false, "window_hour_utc": 3}, 200)
			case "probe after pull":
				f.deps.Hy2.probe = func(context.Context, Deps, *db.App) error {
					if f.engine.pulls > 0 && f.engine.live == "old" {
						return errors.New("IPv6 client unavailable after pull")
					}
					return nil
				}
			}
			f.startWorker(t)
			tsk := waitForTask(t, f.deps.DB, s.History[0].ID, 4*time.Second)
			s = f.call(t, "GET", "", nil, 200)
			if tsk.Status != task.StatusFailed || s.Detail == "" || f.engine.switches != 0 || f.engine.live != "old" {
				t.Fatalf("worker switched after losing precondition %s: %+v", change, s)
			}
			if change == "probe after pull" && (s.Status != "deferred" || s.History[0].Candidate != "new" || f.engine.pulls != 1 || f.engine.restores != 0) {
				t.Fatalf("prepared candidate and deferred outcome were not retained: %+v", s)
			}
		})
	}
}

func TestHy2ProbeRetriesHandshakeTimeoutOnly(t *testing.T) {
	fatal := errors.New("certificate mismatch")
	for _, tt := range []struct {
		name      string
		first     error
		wantCalls int
		wantErr   error
	}{
		{"slow-listener", hy2probe.ErrHandshakeTimeout, 2, nil},
		{"invalid-certificate", fatal, 1, fatal},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls int
			m := Hy2Maintenance{probe: func(context.Context, Deps, *db.App) error {
				calls++
				if calls == 1 {
					return tt.first
				}
				return nil
			}}
			if err := m.probeWithHandshakeRetry(context.Background(), Deps{}, &db.App{}); !errors.Is(err, tt.wantErr) || calls != tt.wantCalls {
				t.Fatalf("probe outcome = %v after %d calls; want %v after %d", err, calls, tt.wantErr, tt.wantCalls)
			}
		})
	}
}
