package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/passim/passim/internal/db"
)

func hy2Error(c *gin.Context, code int, detail string) {
	c.AbortWithStatusJSON(code, gin.H{"error": detail})
}

// Protect existing app and container write entry points with the same instance
// lock used to reserve an update. App authentication and subscriptions stay live.
func hy2WriteGuard(deps Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		if deps.Hy2 == nil {
			return
		}
		path := c.FullPath()
		if !strings.HasPrefix(path, "/api/apps/:id") && !strings.HasPrefix(path, "/api/containers/:id") {
			return
		}
		if strings.Contains(path, "/image-update") {
			return
		}
		if c.Request.Method == http.MethodGet && !strings.HasSuffix(path, "/terminal") {
			return
		}
		id := c.Param("id")
		containerID := ""
		if strings.HasPrefix(path, "/api/containers/") {
			if deps.Docker == nil {
				return
			}
			inspect, err := deps.Docker.InspectContainer(c.Request.Context(), id)
			if err != nil {
				hy2Error(c, 409, "Cannot verify container identity.")
				return
			}
			if inspect.Config == nil || inspect.Config.Labels["io.passim.app.template"] != "hysteria" {
				return
			}
			id = inspect.Config.Labels["io.passim.app.id"]
			if inspect.ContainerJSONBase == nil || inspect.ID == "" || id == "" {
				hy2Error(c, 409, "Cannot verify managed container.")
				return
			}
			containerID = inspect.ID
		}
		app, err := db.GetApp(deps.DB, id)
		if err != nil {
			hy2Error(c, 500, "Cannot inspect instance state.")
			return
		}
		if app == nil || app.Template != "hysteria" {
			return
		}
		lock := deps.Hy2.lock(id)
		if !lock.TryLock() {
			hy2Error(c, 409, errHy2Busy.Error())
			return
		}
		defer lock.Unlock()
		app, err = db.GetApp(deps.DB, id)
		if err != nil || app == nil {
			hy2Error(c, 409, "Instance changed.")
			return
		}
		if app.Status == "image_updating" || app.Status == "image_review" || (containerID != "" && app.ContainerID != containerID) {
			hy2Error(c, 409, errHy2Busy.Error())
			return
		}
		if containerID != "" {
			for i := range c.Params {
				if c.Params[i].Key == "id" {
					c.Params[i].Value = containerID
				}
			}
		}
		c.Next()
	}
}

func registerHy2Routes(g *gin.RouterGroup, deps Deps) {
	base := "/apps/:id/image-update"
	for _, r := range []struct{ method, suffix string }{
		{"GET", ""}, {"POST", "/check"}, {"POST", "/install"}, {"PUT", "/policy"}, {"POST", "/verify-recovery"},
	} {
		g.Handle(r.method, base+r.suffix, hy2Endpoint(deps, r.suffix))
	}
}

func hy2Endpoint(deps Deps, action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		m := deps.Hy2
		if m == nil {
			hy2Error(c, 503, "Hysteria image maintenance is unavailable on this node.")
			return
		}
		id := c.Param("id")
		app, err := db.GetApp(deps.DB, id)
		if err != nil {
			hy2Error(c, 500, "Cannot read instance.")
			return
		}
		if app == nil || app.Template != "hysteria" {
			hy2Error(c, 404, "Managed Hysteria instance not found.")
			return
		}
		if action != "" {
			lock := m.lock(id)
			if !lock.TryLock() {
				hy2Error(c, 409, errHy2Busy.Error())
				return
			}
			defer lock.Unlock()
			app, err = db.GetApp(deps.DB, id)
			if err != nil || app == nil {
				hy2Error(c, 409, "Instance changed.")
				return
			}
		}
		ctx := c.Request.Context()
		if m.engine == nil && action != "" && action != "/policy" {
			hy2Error(c, 503, "Docker is unavailable.")
			return
		}
		switch action {
		case "/check":
			if err = m.check(ctx, deps, app); err != nil {
				hy2Error(c, 409, "Cannot check this instance while it is changing.")
				return
			}
		case "/install":
			var body struct {
				Digest string `json:"digest"`
			}
			if c.ShouldBindJSON(&body) != nil || body.Digest == "" {
				hy2Error(c, 400, "A checked image digest is required.")
				return
			}
			taskID, err := m.enqueue(ctx, deps, app, body.Digest, false)
			if err != nil {
				hy2Error(c, 409, err.Error())
				return
			}
			c.JSON(http.StatusAccepted, gin.H{"task_id": taskID})
			return
		case "/policy":
			var body struct {
				Auto *bool `json:"auto_install"`
				Hour *int  `json:"window_hour_utc"`
			}
			if c.ShouldBindJSON(&body) != nil || body.Auto == nil || body.Hour == nil || *body.Hour < 0 || *body.Hour > 23 {
				hy2Error(c, 400, "Provide auto_install and a UTC hour from 0 to 23.")
				return
			}
			_, err = deps.DB.Exec(`INSERT INTO hy2_maintenance(app_id,auto_install,window_hour,policy_explicit) VALUES(?,?,?,1)
				ON CONFLICT(app_id) DO UPDATE SET auto_install=excluded.auto_install,window_hour=excluded.window_hour,policy_explicit=1`, id, *body.Auto, *body.Hour)
			if err != nil {
				hy2Error(c, 500, "Cannot save maintenance policy.")
				return
			}
		case "/verify-recovery":
			_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(45 * time.Second))
			if err = m.verifyRecovery(ctx, deps, app); err != nil {
				hy2Error(c, 409, err.Error())
				return
			}
			app.Status = "running"
			resumeHy2Metrics(deps, app)
			notifyRefresh(deps, "_:apps", "_:containers")
		}
		s, err := m.status(ctx, deps, app)
		if err != nil {
			hy2Error(c, 500, "Cannot read maintenance history.")
			return
		}
		c.JSON(200, s)
	}
}

func (m *Hy2Maintenance) verifyRecovery(ctx context.Context, deps Deps, app *db.App) error {
	if app.Status != "image_review" {
		return errHy2Busy
	}
	var id, old, image string
	err := deps.DB.QueryRow(`SELECT id,old_container,old_image FROM hy2_attempts WHERE app_id=? AND status IN ('manual_review','rollback_failed') ORDER BY rowid DESC LIMIT 1`, app.ID).Scan(&id, &old, &image)
	if err != nil {
		return errors.New("Missing recovery record.")
	}
	current, err := m.engine.Hy2Inspect(ctx, app.ID, old)
	if err != nil || current.ID != image || app.ContainerID != old {
		return errors.New("The recorded original container must be running under its original name.")
	}
	if err = m.probe(ctx, deps, app); err != nil {
		return err
	}
	return hy2Transaction(deps.DB, func(tx *sql.Tx) error {
		// Preserve the original failure in history and append the verified resolution.
		const detail = "Operator restored the original container; Hysteria client verification passed."
		if _, err := tx.Exec(`UPDATE hy2_attempts SET detail=detail || ' ' || ? WHERE id=?`, detail, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE hy2_maintenance SET status='restored',detail=? WHERE app_id=?`, detail, app.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE apps SET status='running' WHERE id=? AND status='image_review'`, app.ID)
		return err
	})
}

// Never replay a switch after process loss. Persist the terminal task and the
// exact container IDs for an operator before starting any queue workers.
func RecoverHy2Updates(database *sql.DB) error {
	return hy2Transaction(database, func(tx *sql.Tx) error {
		const interrupted = "Passim restarted before the attempt finished. Verify the recorded original container."
		const active = "('queued','preparing','switching','verifying','rolling_back')"
		// The outcome can commit just before a crash prevents the worker from recording it.
		_, err := tx.Exec(`UPDATE tasks SET status=CASE WHEN a.status='installed' THEN 'completed' ELSE 'failed' END,
			finished_at=datetime('now'),result=a.detail FROM hy2_attempts a
			WHERE tasks.id=a.id AND tasks.type='hy2-image-update' AND tasks.status IN ('queued','running')
			AND a.status NOT IN ` + active)
		if err != nil {
			return err
		}
		for _, q := range []string{
			`UPDATE tasks SET status='failed',finished_at=datetime('now'),result=? WHERE type='hy2-image-update' AND status IN ('queued','running')`,
			`UPDATE hy2_maintenance SET status='manual_review',detail=? WHERE app_id IN (SELECT app_id FROM hy2_attempts WHERE status IN ` + active + `)`,
			`UPDATE hy2_attempts SET status='manual_review',detail=? WHERE status IN ` + active,
		} {
			if _, err := tx.Exec(q, interrupted); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`UPDATE apps SET status='image_review' WHERE status='image_updating'`)
		return err
	})
}

// A worker that has already stopped may have failed to finish the instance
// journal (for example, a transient disk error). Reconcile only ended tasks.
func reconcileHy2Tasks(database *sql.DB) error {
	const unfinished = `SELECT a.id FROM hy2_attempts a JOIN tasks t ON a.id=t.id
		WHERE t.status IN ('failed','completed') AND a.status IN ('queued','preparing','switching','verifying','rolling_back')`
	const detail = "The worker ended before the update journal was finalized. Verify the recorded original container."
	return hy2Transaction(database, func(tx *sql.Tx) error {
		const affected = `SELECT app_id FROM hy2_attempts WHERE id IN (` + unfinished + `)`
		if _, err := tx.Exec(`UPDATE apps SET status='image_review' WHERE status='image_updating' AND id IN (` + affected + `)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE hy2_maintenance SET status='manual_review',detail=? WHERE app_id IN (`+affected+`)`, detail); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE hy2_attempts SET status='manual_review',detail=? WHERE id IN (`+unfinished+`)`, detail)
		return err
	})
}

// The LEFT JOIN includes running instances with no saved settings.
func (m *Hy2Maintenance) tick(ctx context.Context, deps Deps) {
	if err := reconcileHy2Tasks(deps.DB); err != nil {
		return
	}
	now := m.now().UTC()
	date := now.Format("2006-01-02")
	rows, err := deps.DB.Query(`SELECT a.id FROM apps a LEFT JOIN hy2_maintenance p ON p.app_id=a.id
		WHERE a.template='hysteria' AND a.status='running' AND COALESCE(p.auto_install,1)=1
		AND COALESCE(p.window_hour,?)=? AND COALESCE(p.last_window,'')<>?`, defaultHy2Hour, now.Hour(), date)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		m.visitWindow(ctx, deps, id, date, now.Hour())
	}
}

func (m *Hy2Maintenance) visitWindow(ctx context.Context, deps Deps, id, date string, hour int) {
	lock := m.lock(id)
	if !lock.TryLock() {
		return
	}
	defer lock.Unlock()
	app, err := db.GetApp(deps.DB, id)
	if err != nil || app == nil || app.Template != "hysteria" || app.Status != "running" {
		return
	}
	if ensureHy2State(deps.DB, id) != nil {
		return
	}
	res, err := deps.DB.Exec(`UPDATE hy2_maintenance SET last_window=? WHERE app_id=? AND last_window<>? AND auto_install=1 AND window_hour=?`, date, id, date, hour)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return
	}
	if m.check(ctx, deps, app) != nil {
		return
	}
	var ref string
	if deps.DB.QueryRow(`SELECT target_image FROM hy2_maintenance WHERE app_id=? AND status='available'`, id).Scan(&ref) != nil {
		return
	}
	if _, err = m.enqueue(ctx, deps, app, ref, true); err != nil {
		_, _ = deps.DB.Exec(`UPDATE hy2_maintenance SET detail=? WHERE app_id=? AND status='available'`, "Automatic installation skipped: "+err.Error(), id)
	}
}

func StartHy2Scheduler(ctx context.Context, deps Deps) {
	if deps.Hy2 == nil || deps.Hy2.engine == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			deps.Hy2.tick(ctx, deps)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}
