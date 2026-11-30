package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/passim/passim/internal/db"
	"github.com/passim/passim/internal/docker"
	"github.com/passim/passim/internal/hy2probe"
	"github.com/passim/passim/internal/hy2release"
	"github.com/passim/passim/internal/task"
)

type hy2Runtime interface {
	Hy2RollbackReady(context.Context, string, string, string) error
	Hy2Inspect(context.Context, string, string) (docker.Hy2Image, error)
	Hy2Prepare(context.Context, string, string, string, string) (string, error)
	Hy2Switch(context.Context, string, string, string, string) error
	Hy2Restore(context.Context, string, string, string, string) error
	Hy2RemoveRetained(context.Context, string, string, string, string, string) error
}

// Hy2Maintenance exists only on the node that owns the managed containers.
type Hy2Maintenance struct {
	engine         hy2Runtime
	resolve        func(context.Context) (string, string, error)
	probe          func(context.Context, Deps, *db.App) error
	ready          func(Deps, *db.App) error
	now            func() time.Time
	sampleInterval time.Duration
	locks          sync.Map // keyed only by validated, persisted app IDs
}

func NewHy2Maintenance(client *docker.Client) *Hy2Maintenance {
	m := &Hy2Maintenance{resolve: hy2release.Resolve, probe: probeHy2, ready: hy2ProbeReady, now: time.Now, sampleInterval: 10 * time.Second}
	if client != nil {
		m.engine = client
	}
	return m
}

const defaultHy2Hour = 3

var (
	errWindow  = errors.New("maintenance window closed or automatic installation is disabled")
	errHy2Busy = errors.New("instance is being changed or needs manual recovery")
	errTarget  = errors.New("check the stable image again before installing")
)

func (m *Hy2Maintenance) lock(id string) *sync.Mutex {
	v, _ := m.locks.LoadOrStore(id, &sync.Mutex{})
	return v.(*sync.Mutex)
}

type hy2Attempt struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	Version      string `json:"version"`
	Image        string `json:"image"`
	Detail       string `json:"detail"`
	CreatedAt    string `json:"created_at"`
	OldContainer string `json:"old_container"`
	OldImage     string `json:"old_image"`
	Candidate    string `json:"candidate,omitempty"`
	Automatic    bool   `json:"automatic"`
}

type hy2Status struct {
	AutoInstall    bool         `json:"auto_install"`
	WindowHour     int          `json:"window_hour_utc"`
	PolicyExplicit bool         `json:"policy_explicit"`
	RunningVersion string       `json:"running_version"`
	RunningImage   string       `json:"running_image"`
	RunningID      string       `json:"running_image_id"`
	TargetVersion  string       `json:"target_version"`
	TargetImage    string       `json:"target_image"`
	LastChecked    string       `json:"last_checked"`
	Status         string       `json:"status"`
	Detail         string       `json:"detail"`
	History        []hy2Attempt `json:"history"`
}

func ensureHy2State(database *sql.DB, id string) error {
	_, err := database.Exec(`INSERT INTO hy2_maintenance(app_id,auto_install,window_hour,policy_explicit) VALUES(?,1,?,0) ON CONFLICT DO NOTHING`, id, defaultHy2Hour)
	return err
}

func (m *Hy2Maintenance) status(ctx context.Context, deps Deps, app *db.App) (hy2Status, error) {
	s := hy2Status{History: []hy2Attempt{}}
	if err := ensureHy2State(deps.DB, app.ID); err != nil {
		return s, err
	}
	err := deps.DB.QueryRow(`SELECT auto_install,window_hour,policy_explicit,last_checked,target_version,target_image,status,detail FROM hy2_maintenance WHERE app_id=?`, app.ID).
		Scan(&s.AutoInstall, &s.WindowHour, &s.PolicyExplicit, &s.LastChecked, &s.TargetVersion, &s.TargetImage, &s.Status, &s.Detail)
	if err != nil {
		return s, err
	}
	rows, err := deps.DB.Query(`SELECT id,status,version,image,detail,created_at,old_container,old_image,candidate,automatic
		FROM hy2_attempts WHERE app_id=? ORDER BY rowid DESC LIMIT 50`, app.ID)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var a hy2Attempt
		if err := rows.Scan(&a.ID, &a.Status, &a.Version, &a.Image, &a.Detail, &a.CreatedAt, &a.OldContainer, &a.OldImage, &a.Candidate, &a.Automatic); err != nil {
			return s, err
		}
		s.History = append(s.History, a)
	}
	if err := rows.Err(); err != nil {
		return s, err
	}
	if m.engine == nil && s.AutoInstall && s.Detail == "" {
		s.Detail = "Automatic installation is unavailable because this node has no Docker connection."
	}
	// Never describe an unverified candidate as the running image.
	if app.Status == "running" && m.engine != nil {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if im, e := m.engine.Hy2Inspect(ctx, app.ID, app.ContainerID); e == nil {
			s.RunningImage, s.RunningID, s.RunningVersion = im.Ref, im.ID, im.Version
		}
	}
	return s, nil
}

func hy2Availability(old docker.Hy2Image, version, ref string) (string, string) {
	if slices.Contains(old.Digests, ref) || old.Ref == ref {
		return "current", "The running image matches the checked digest."
	}
	n, err := hy2release.Compare(version, old.Version)
	if err != nil {
		return "check_failed", "Cannot establish a stable version for the running binary."
	}
	if n < 0 {
		return "current", "The running version is newer than the checked release."
	}
	if n == 0 {
		return "current", "The same version is running with a different image digest."
	}
	return "available", ""
}

// Caller holds the instance lock for both the check and any ensuing reservation.
func (m *Hy2Maintenance) check(ctx context.Context, deps Deps, app *db.App) error {
	if app.Status != "running" {
		return errHy2Busy
	}
	if err := ensureHy2State(deps.DB, app.ID); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	version, ref, err := m.resolve(ctx)
	status, detail := "check_failed", "The official stable release or its registry digest could not be verified."
	if err == nil {
		old, e := m.engine.Hy2Inspect(ctx, app.ID, app.ContainerID)
		if e != nil {
			detail = "Cannot verify ownership or inspect the running instance."
		} else {
			status, detail = hy2Availability(old, version, ref)
		}
	}
	if status == "check_failed" {
		version, ref = "", ""
	}
	_, err = deps.DB.Exec(`UPDATE hy2_maintenance SET last_checked=?,target_version=?,target_image=?,status=?,detail=? WHERE app_id=?`,
		m.now().UTC().Format(time.RFC3339), version, ref, status, detail, app.ID)
	return err
}

func (m *Hy2Maintenance) enqueue(ctx context.Context, deps Deps, app *db.App, ref string, auto bool) (string, error) {
	if deps.Tasks == nil {
		return "", errors.New("task queue unavailable")
	}
	if app.Status != "running" {
		return "", errHy2Busy
	}
	if !hy2release.IsPinned(ref) {
		return "", errTarget
	}
	if err := m.ready(deps, app); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	old, err := m.engine.Hy2Inspect(ctx, app.ID, app.ContainerID)
	if err != nil || old.ID == "" {
		return "", errors.New("cannot verify the running managed image")
	}
	if auto {
		var failedDigest bool
		if err := deps.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM hy2_attempts WHERE app_id=? AND image=? AND pull_started=1
			AND status IN ('failed','restored','rollback_failed','manual_review'))`, app.ID, ref).Scan(&failedDigest); err != nil {
			return "", err
		}
		if failedDigest {
			return "", errors.New("this image digest failed previously; review its history before a manual retry")
		}
		if err := m.engine.Hy2RollbackReady(ctx, app.ID, app.ContainerID, old.ID); err != nil {
			return "", fmt.Errorf("rollback preflight: %w", err)
		}
		if err := m.probeWithHandshakeRetry(ctx, deps, app); err != nil {
			return "", fmt.Errorf("baseline client verification: %w", err)
		}
	}
	return deps.Tasks.EnqueueOnce("hy2-image-update", app.ID, func(tx *sql.Tx, id string) error {
		var version, checked, status string
		var enabled bool
		var hour int
		err := tx.QueryRow(`SELECT target_version,target_image,status,auto_install,window_hour FROM hy2_maintenance WHERE app_id=?`, app.ID).
			Scan(&version, &checked, &status, &enabled, &hour)
		if errors.Is(err, sql.ErrNoRows) || ref != checked || status != "available" {
			return errTarget
		}
		if err != nil {
			return err
		}
		if verdict, _ := hy2Availability(old, version, ref); verdict != "available" {
			return errTarget
		}
		now := m.now().UTC()
		if auto && (!enabled || now.Hour() != hour) {
			return errWindow
		}
		res, err := tx.Exec(`UPDATE apps SET status='image_updating' WHERE id=? AND status='running' AND container_id=?`, app.ID, app.ContainerID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errHy2Busy
		}
		_, err = tx.Exec(`INSERT INTO hy2_attempts(id,app_id,version,image,old_container,old_image,automatic,status,created_at)
			VALUES(?,?,?,?,?,?,?,'queued',?)`, id, app.ID, version, ref, app.ContainerID, old.ID, auto, now.Format(time.RFC3339))
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE hy2_maintenance SET status='queued',detail='' WHERE app_id=?`, app.ID)
		return err
	})
}

func hy2Transaction(database *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := database.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Journal the phase before each destructive operation. The app row and result
// are published together after verification, including a verified rollback.
func hy2Phase(database *sql.DB, id, appID, phase, detail, candidate, activeID, pin string) error {
	return hy2Transaction(database, func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE hy2_attempts SET status=?,detail=?,candidate=CASE WHEN ?='' THEN candidate ELSE ? END
			WHERE id=? AND app_id=? AND status IN ('queued','preparing','switching','verifying','rolling_back')`, phase, detail, candidate, candidate, id, appID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errHy2Busy
		}
		_, err = tx.Exec(`UPDATE hy2_maintenance SET status=?,detail=?,installed_pin=CASE WHEN ?='' THEN installed_pin ELSE ? END WHERE app_id=?`, phase, detail, pin, pin, appID)
		if err != nil {
			return err
		}
		if activeID != "" {
			state := "running"
			if phase == "rollback_failed" || phase == "manual_review" {
				state = "image_review"
			}
			res, err = tx.Exec(`UPDATE apps SET status=?,container_id=?,updated_at=? WHERE id=? AND status='image_updating'`, state, activeID, time.Now().UTC().Format(time.RFC3339), appID)
			if err == nil {
				if n, _ := res.RowsAffected(); n != 1 {
					return errHy2Busy
				}
			}
		}
		return err
	})
}

func (m *Hy2Maintenance) run(ctx context.Context, deps Deps, t *task.Task) error {
	var a hy2Attempt
	err := deps.DB.QueryRow(`SELECT status,version,image,old_container,old_image,automatic FROM hy2_attempts WHERE id=? AND app_id=?`, t.ID, t.Target).
		Scan(&a.Status, &a.Version, &a.Image, &a.OldContainer, &a.OldImage, &a.Automatic)
	if err != nil || a.Status != "queued" {
		return errors.New("update reservation unavailable; inspect the attempt history")
	}
	app, err := db.GetApp(deps.DB, t.Target)
	if err != nil || app == nil || app.Template != "hysteria" || app.ContainerID != a.OldContainer || app.Status != "image_updating" {
		return errHy2Busy
	}
	defer notifyRefresh(deps, "_:apps", "_:containers")
	phase := func(p, detail, candidate, active, pin string) error {
		return hy2Phase(deps.DB, t.ID, t.Target, p, detail, candidate, active, pin)
	}
	fail := func(detail string) error {
		if err := phase("failed", detail, "", a.OldContainer, ""); err != nil {
			return err
		}
		return errors.New(detail)
	}
	inWindow := func() bool {
		if !a.Automatic {
			return true
		}
		var ok bool
		err := deps.DB.QueryRow(`SELECT auto_install AND window_hour=? FROM hy2_maintenance WHERE app_id=?`, m.now().UTC().Hour(), app.ID).Scan(&ok)
		return err == nil && ok
	}
	deferInstall := func(reason, candidate string) error {
		if err := phase("deferred", reason, candidate, a.OldContainer, ""); err != nil {
			return err
		}
		return errors.New(reason)
	}
	if !inWindow() {
		return deferInstall(errWindow.Error(), "")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := phase("preparing", "", "", "", ""); err != nil {
		return err
	}
	old, err := m.engine.Hy2Inspect(ctx, app.ID, a.OldContainer)
	if err != nil || old.ID != a.OldImage {
		return fail("The original managed image could not be verified.")
	}
	if err := m.engine.Hy2RollbackReady(ctx, app.ID, a.OldContainer, a.OldImage); err != nil {
		return fail("Rollback preflight failed before pull. " + err.Error())
	}
	if err = m.probeWithHandshakeRetry(ctx, deps, app); err != nil {
		return fail("Baseline client verification failed. The old container was left in place. " + err.Error())
	}
	if _, err := deps.DB.Exec(`UPDATE hy2_attempts SET pull_started=1 WHERE id=?`, t.ID); err != nil {
		return err
	}
	candidate, err := m.engine.Hy2Prepare(ctx, app.ID, a.OldContainer, a.Image, t.ID)
	if err != nil || candidate == "" {
		return fail("Candidate pull, digest verification or creation failed. The old container was left in place.")
	}
	// Reinspect the old rollback assets after a potentially long pull. A
	// precondition failure leaves the running instance untouched.
	if err := m.engine.Hy2RollbackReady(ctx, app.ID, a.OldContainer, a.OldImage); err != nil {
		return deferInstall("Rollback preflight failed before switching. "+err.Error(), candidate)
	}
	if a.Automatic {
		// A long pull can outlive a healthy baseline. Verify the still-running
		// original again before committing an unattended cutover.
		if err := m.probeWithHandshakeRetry(ctx, deps, app); err != nil {
			return deferInstall("Original client connectivity failed before switching. "+err.Error(), candidate)
		}
	}
	// Serialize the final policy check and the start of the actual switch with PUT /policy.
	lock := m.lock(app.ID)
	lock.Lock()
	if !inWindow() {
		lock.Unlock()
		return deferInstall(errWindow.Error(), candidate)
	}
	if err := phase("switching", "", candidate, "", ""); err != nil {
		lock.Unlock()
		return err
	}
	switchErr := m.engine.Hy2Switch(ctx, app.ID, a.OldContainer, candidate, t.ID)
	lock.Unlock()
	reason := "Candidate activation failed."
	if switchErr == nil {
		reason = "Could not journal candidate verification."
		if err := phase("verifying", "", candidate, "", ""); err == nil {
			if err := m.verifyCandidate(ctx, deps, app, candidate, a); err != nil {
				reason = "Candidate verification failed. " + err.Error()
			} else if err := phase("installed", "Verified the candidate with the Hysteria client.", candidate, candidate, a.Image); err != nil {
				reason = "Could not publish the verified candidate."
			} else {
				app.ContainerID = candidate
				resumeHy2Metrics(deps, app)
				return nil
			}
		}
	}
	// Even cancellation or a failed journal write after stopping the old
	// instance must give recovery an independent deadline.
	rollback, cancelRollback := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancelRollback()
	_ = phase("rolling_back", reason, candidate, "", "")
	outcome := "rollback_failed"
	detail := reason + " Recovery needs manual inspection."
	if err = m.engine.Hy2Restore(rollback, app.ID, a.OldContainer, candidate, t.ID); err == nil {
		restored, e := m.engine.Hy2Inspect(rollback, app.ID, a.OldContainer)
		if e == nil && restored.ID == a.OldImage {
			if e = m.probeWithHandshakeRetry(rollback, deps, app); e == nil {
				outcome = "restored"
				detail = reason + " The original container passed client verification."
			} else {
				detail += " " + e.Error()
			}
		}
	}
	if err = phase(outcome, detail, candidate, a.OldContainer, ""); err != nil {
		return err
	}
	if outcome == "rollback_failed" && deps.MetricsCollector != nil {
		deps.MetricsCollector.StopPolling(app.ID)
	}
	return fmt.Errorf("%s: %s", outcome, detail)
}

func (m *Hy2Maintenance) probeWithHandshakeRetry(ctx context.Context, deps Deps, app *db.App) error {
	startup, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for {
		err := m.probe(startup, deps, app)
		if !errors.Is(err, hy2probe.ErrHandshakeTimeout) {
			return err
		}
		select {
		case <-startup.Done():
			return err
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (m *Hy2Maintenance) verifyCandidate(ctx context.Context, deps Deps, app *db.App, id string, a hy2Attempt) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for sample := 0; sample < 3; sample++ {
		if sample > 0 {
			select {
			case <-ctx.Done():
				return errors.New("Candidate observation timed out or stopped.")
			case <-time.After(m.sampleInterval):
			}
		}
		image, err := m.engine.Hy2Inspect(ctx, app.ID, id)
		if err != nil || image.Version != a.Version || (image.Ref != a.Image && !slices.Contains(image.Digests, a.Image)) {
			return errors.New("The running candidate does not match the checked release.")
		}
		// A dropped QUIC handshake does not establish that the TLS or
		// application check failed. Each sample must still complete before
		// the candidate is accepted.
		if err := m.probeWithHandshakeRetry(ctx, deps, app); err != nil {
			return err
		}
	}
	return nil
}

func resumeHy2Metrics(deps Deps, app *db.App) {
	if deps.MetricsCollector == nil || deps.Templates == nil {
		return
	}
	if template, ok := deps.Templates.Get(app.Template); ok {
		deps.MetricsCollector.StartPolling(app, template)
	}
}

// Explicit undeploy removes retained containers newest first: a candidate from
// an earlier successful update can be the previous container in a later one.
func removeHy2HistoryContainers(ctx context.Context, deps Deps, appID, activeID string) error {
	rows, err := deps.DB.Query(`SELECT id,old_container,candidate FROM hy2_attempts WHERE app_id=? ORDER BY rowid DESC`, appID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var attempts []hy2Attempt
	for rows.Next() {
		var a hy2Attempt
		if err := rows.Scan(&a.ID, &a.OldContainer, &a.Candidate); err != nil {
			return err
		}
		attempts = append(attempts, a)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Do not hold the single SQLite connection during Docker calls.
	for _, a := range attempts {
		if deps.Hy2 == nil || deps.Hy2.engine == nil {
			return errors.New("Docker is required to clean up retained Hysteria containers")
		}
		if err := deps.Hy2.engine.Hy2RemoveRetained(ctx, appID, a.ID, a.OldContainer, a.Candidate, activeID); err != nil {
			return err
		}
	}
	return nil
}
