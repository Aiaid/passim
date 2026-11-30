package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/passim/passim/internal/db"
	"github.com/passim/passim/internal/docker"
	"github.com/passim/passim/internal/ssl"
	tmpl "github.com/passim/passim/internal/template"
)

const defaultDataDir = "/data"

type deployRequest struct {
	Template string                 `json:"template" binding:"required"`
	Settings map[string]interface{} `json:"settings"`
}

type appResponse struct {
	ID          string                 `json:"id"`
	Template    string                 `json:"template"`
	Settings    map[string]interface{} `json:"settings"`
	Status      string                 `json:"status"`
	ContainerID string                 `json:"container_id,omitempty"`
	DeployedAt  string                 `json:"deployed_at,omitempty"`
	UpdatedAt   string                 `json:"updated_at,omitempty"`
}

type deployAppResponse struct {
	ID          string                 `json:"id"`
	Template    string                 `json:"template"`
	Settings    map[string]interface{} `json:"settings"`
	Status      string                 `json:"status"`
	ContainerID string                 `json:"container_id,omitempty"`
	TaskID      string                 `json:"task_id,omitempty"`
}

func deployAppHandler(deps Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !requireDocker(deps, c) {
			return
		}
		if deps.Templates == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "template registry not available"})
			return
		}

		var req deployRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}

		// 1. Find template
		t, ok := deps.Templates.Get(req.Template)
		if !ok {
			c.JSON(http.StatusNotFound, gin.H{"error": "template not found: " + req.Template})
			return
		}

		// 1.5. Check for existing active deployment of this template
		existing, err := db.GetActiveAppByTemplate(deps.DB, req.Template)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "check existing: " + err.Error()})
			return
		}
		if existing != nil {
			c.JSON(http.StatusConflict, gin.H{
				"error":  "template already deployed",
				"app_id": existing.ID,
				"status": existing.Status,
			})
			return
		}

		// 2. Validate and merge settings
		if req.Settings == nil {
			req.Settings = make(map[string]interface{})
		}
		merged, err := tmpl.ValidateSettings(t.Settings, req.Settings)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		// 3. Generate values and resolve generated/node references in settings
		var generated map[string]string
		if len(t.Generated) > 0 {
			generated = tmpl.GenerateValues(t.Generated)
			tmpl.ResolveGeneratedDefaults(merged, generated)
		}

		if err := validateHysteriaNetwork(deps, t.Name, merged); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		appID := uuid.New().String()
		deployReq, err := buildDeployReq(deps, t, appID, merged, generated)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "render failed: " + err.Error()})
			return
		}

		// Async path: enqueue deploy task
		if deps.Tasks != nil {
			settingsJSON, _ := json.Marshal(merged)
			generatedJSON, _ := json.Marshal(generated)
			app := &db.App{
				ID:        appID,
				Template:  t.Name,
				Settings:  string(settingsJSON),
				Generated: string(generatedJSON),
				Status:    "deploying",
			}
			if err := db.CreateApp(deps.DB, app); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "save app: " + err.Error()})
				return
			}

			payload, _ := json.Marshal(deployReq)
			taskID, err := deps.Tasks.Enqueue("deploy", appID, string(payload))
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "enqueue deploy: " + err.Error()})
				return
			}

			c.JSON(http.StatusAccepted, deployAppResponse{
				ID:       appID,
				Template: t.Name,
				Settings: merged,
				Status:   "deploying",
				TaskID:   taskID,
			})
			return
		}

		// Sync path: deploy immediately
		ensureSharedCertForDeploy(deps, deployReq)
		result, err := docker.Deploy(c.Request.Context(), deps.Docker, deployReq)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "deploy failed: " + err.Error()})
			return
		}

		settingsJSON, _ := json.Marshal(merged)
		generatedJSON, _ := json.Marshal(generated)
		app := &db.App{
			ID:          appID,
			Template:    t.Name,
			Settings:    string(settingsJSON),
			Generated:   string(generatedJSON),
			Status:      "running",
			ContainerID: result.ContainerID,
		}
		if err := db.CreateApp(deps.DB, app); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "save app: " + err.Error()})
			return
		}

		notifyRefresh(deps, "_:apps", "_:containers")
		c.JSON(http.StatusCreated, appResponse{
			ID:          appID,
			Template:    t.Name,
			Settings:    merged,
			Status:      "running",
			ContainerID: result.ContainerID,
		})
	}
}

func listAppsHandler(deps Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		apps, err := db.ListApps(deps.DB)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "list apps: " + err.Error()})
			return
		}

		var resp []appResponse
		for _, a := range apps {
			var settings map[string]interface{}
			json.Unmarshal([]byte(a.Settings), &settings)
			resp = append(resp, appResponse{
				ID:          a.ID,
				Template:    a.Template,
				Settings:    settings,
				Status:      a.Status,
				ContainerID: a.ContainerID,
				DeployedAt:  a.DeployedAt,
				UpdatedAt:   a.UpdatedAt,
			})
		}

		if resp == nil {
			resp = []appResponse{}
		}
		c.JSON(http.StatusOK, resp)
	}
}

func getAppHandler(deps Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")
		app, err := db.GetApp(deps.DB, id)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if app == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
			return
		}

		var settings map[string]interface{}
		json.Unmarshal([]byte(app.Settings), &settings)

		c.JSON(http.StatusOK, appResponse{
			ID:          app.ID,
			Template:    app.Template,
			Settings:    settings,
			Status:      app.Status,
			ContainerID: app.ContainerID,
			DeployedAt:  app.DeployedAt,
			UpdatedAt:   app.UpdatedAt,
		})
	}
}

type undeployPayload struct {
	AppID       string `json:"app_id"`
	ContainerID string `json:"container_id"`
	Template    string `json:"template"`
	DataDir     string `json:"data_dir"`
}

func deleteAppHandler(deps Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")

		app, err := db.GetApp(deps.DB, id)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if app == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
			return
		}

		// Async path: enqueue undeploy task
		if deps.Tasks != nil {
			dataDir := deps.DataDir
			if dataDir == "" {
				dataDir = defaultDataDir
			}

			payload, _ := json.Marshal(undeployPayload{
				AppID:       app.ID,
				ContainerID: app.ContainerID,
				Template:    app.Template,
				DataDir:     dataDir,
			})

			taskID, err := deps.Tasks.Enqueue("undeploy", app.ID, string(payload))
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "enqueue undeploy: " + err.Error()})
				return
			}

			// Mark app as undeploying
			_ = db.UpdateApp(deps.DB, id, "undeploying", app.ContainerID)

			c.JSON(http.StatusAccepted, gin.H{"status": "undeploying", "task_id": taskID})
			return
		}

		// Sync path: undeploy immediately
		if app.Template == "hysteria" {
			if err := removeHy2HistoryContainers(c.Request.Context(), deps, id, app.ContainerID); err != nil {
				c.JSON(http.StatusConflict, gin.H{"error": "could not verify and remove retained Hysteria containers"})
				return
			}
		}
		if deps.Docker != nil {
			dataDir := deps.DataDir
			if dataDir == "" {
				dataDir = defaultDataDir
			}
			docker.Undeploy(context.Background(), deps.Docker, app.ContainerID, app.Template, app.ID, dataDir)
		}

		if err := db.DeleteApp(deps.DB, id); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}

		notifyRefresh(deps, "_:apps", "_:containers")
		c.JSON(http.StatusOK, gin.H{"status": "deleted"})
	}
}

type updateAppRequest struct {
	Settings map[string]interface{} `json:"settings"`
}

func validateHysteriaNetwork(deps Deps, name string, settings map[string]interface{}) error {
	if name != "hysteria" || settings["dual_stack"] != true {
		return nil
	}
	if deps.DualStackNetwork == "" {
		return fmt.Errorf("Hysteria dual stack requires a dual-stack Passim installation")
	}
	if deps.SSL == nil || deps.SSL.GetDomain() == "" || deps.SSL.GetMode() == "self-signed" {
		return fmt.Errorf("Hysteria dual stack requires a trusted Passim TLS certificate with a DNS hostname")
	}
	if hostname, _ := settings["client_hostname"].(string); hostname != "" {
		canonical, err := ssl.NormalizeDomain(hostname)
		if err != nil {
			return fmt.Errorf("client hostname: %w", err)
		}
		settings["client_hostname"] = canonical
	}
	return nil
}

// buildDeployReq renders a template with the given settings and returns a DeployRequest.
func buildDeployReq(deps Deps, t *tmpl.Template, appID string, settings map[string]interface{}, generated map[string]string) (*docker.DeployRequest, error) {
	dataDir := deps.DataDir
	if dataDir == "" {
		dataDir = defaultDataDir
	}
	hostname, _ := os.Hostname()
	tz := os.Getenv("TZ")
	if tz == "" {
		tz = time.Now().Location().String()
	}
	publicIP, _, _, _, _ := readGeo()
	var domain string
	if deps.SSL != nil {
		domain = deps.SSL.GetDomain()
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8443"
	}
	node := tmpl.NodeInfo{
		PublicIP: publicIP,
		Timezone: tz,
		Hostname: hostname,
		DataDir:  dataDir,
		Domain:   domain,
		Port:     port,
	}
	tmpl.ResolveNodeDefaults(settings, node)
	appDir := filepath.Join(dataDir, "apps", t.Name+"-"+appID[:8])
	rendered, err := tmpl.Render(t, tmpl.RenderData{
		Settings:  settings,
		Node:      node,
		Generated: generated,
		App:       tmpl.AppInfo{Dir: appDir, ID: appID},
	})
	if err != nil {
		return nil, err
	}

	var configFiles []docker.DeployConfigFile
	for _, cf := range rendered.ConfigFiles {
		configFiles = append(configFiles, docker.DeployConfigFile{
			Path:    cf.Path,
			Content: cf.Content,
		})
	}
	appNetwork := deps.AppNetwork
	if appNetwork == "" {
		appNetwork = "passim"
	}

	req := &docker.DeployRequest{
		AppID:        appID,
		AppName:      t.Name,
		Image:        rendered.Image,
		Env:          rendered.Environment,
		Ports:        rendered.Ports,
		Volumes:      rendered.Volumes,
		Labels:       rendered.Labels,
		CapAdd:       rendered.CapAdd,
		Sysctls:      rendered.Sysctls,
		Args:         rendered.Args,
		ExtraHosts:   rendered.ExtraHosts,
		ConfigFiles:  configFiles,
		DataDir:      dataDir,
		DataVolume:   deps.DataVolume,
		DataHostPath: deps.DataHostPath,
		NetworkName:  appNetwork,
	}
	if t.Name == "hysteria" && settings["dual_stack"] == true {
		req.DualStackNetwork = deps.DualStackNetwork
		bind4, bind6 := deps.DualStackBindIPv4, deps.DualStackBindIPv6
		if bind4 == "" {
			bind4 = "0.0.0.0"
		}
		if bind6 == "" {
			bind6 = "::"
		}
		hostPort := fmt.Sprint(settings["port"])
		req.Ports = []string{net.JoinHostPort(bind4, hostPort) + ":443/udp", net.JoinHostPort(bind6, hostPort) + ":443/udp"}
	}
	return req, nil
}

func updateAppHandler(deps Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !requireDocker(deps, c) {
			return
		}

		id := c.Param("id")

		app, err := db.GetApp(deps.DB, id)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if app == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
			return
		}

		var req updateAppRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}

		// Look up template
		if deps.Templates == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "template registry not available"})
			return
		}
		t, ok := deps.Templates.Get(app.Template)
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "template not found: " + app.Template})
			return
		}

		// Keep existing Hysteria credentials and settings on a partial update.
		if app.Template == "hysteria" {
			var settings map[string]interface{}
			if err := json.Unmarshal([]byte(app.Settings), &settings); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid stored app settings"})
				return
			}
			if settings == nil {
				settings = make(map[string]interface{})
			}
			for key, value := range req.Settings {
				settings[key] = value
			}
			req.Settings = settings
		}
		// Validate and merge settings
		if req.Settings == nil {
			req.Settings = make(map[string]interface{})
		}
		merged, err := tmpl.ValidateSettings(t.Settings, req.Settings)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		if err := validateHysteriaNetwork(deps, t.Name, merged); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		var generated map[string]string
		if app.Generated != "" {
			if err := json.Unmarshal([]byte(app.Generated), &generated); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid stored app generated values"})
				return
			}
		}
		tmpl.ResolveGeneratedDefaults(merged, generated)

		// Render template and rebuild container with new settings
		deployReq, err := buildDeployReq(deps, t, app.ID, merged, generated)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "render failed: " + err.Error()})
			return
		}
		settingsJSON, _ := json.Marshal(merged)
		// Keep configuration changes on the image previously verified for this instance.
		if app.Template == "hysteria" {
			var pin string
			err := deps.DB.QueryRow("SELECT COALESCE((SELECT installed_pin FROM hy2_maintenance WHERE app_id=?), '')", id).Scan(&pin)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "cannot read installed image pin"})
				return
			}
			if pin != "" {
				deployReq.Image = pin
			} else if deps.Hy2 != nil && deps.Hy2.engine != nil && app.Status == "running" {
				// A legacy floating template must not silently upgrade on a settings edit.
				im, err := deps.Hy2.engine.Hy2Inspect(c.Request.Context(), id, app.ContainerID)
				if err != nil || len(im.Digests) == 0 {
					c.JSON(http.StatusConflict, gin.H{"error": "cannot pin the running Hysteria image for the settings change"})
					return
				}
				deployReq.Image = im.Digests[0]
			}
		}
		started, err := db.BeginAppRedeploy(deps.DB, id)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if !started {
			c.JSON(http.StatusConflict, gin.H{"error": "app is already being changed"})
			return
		}
		// Hysteria's subscription endpoint changes with the container's ports.
		// Publish its settings only once the replacement is ready. Other apps
		// keep reporting accepted settings as soon as the patch is submitted.
		pendingSettings := string(settingsJSON)
		if t.Name != "hysteria" {
			if err := db.UpdateAppSettings(deps.DB, id, pendingSettings); err != nil {
				_ = db.UpdateApp(deps.DB, id, app.Status, app.ContainerID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			pendingSettings = ""
		}

		// Async path: enqueue redeploy task
		if deps.Tasks != nil {
			payload, _ := json.Marshal(deployTaskPayload{DeployRequest: *deployReq, Settings: pendingSettings})
			taskID, err := deps.Tasks.Enqueue("deploy", app.ID, string(payload))
			if err != nil {
				_ = db.UpdateApp(deps.DB, id, app.Status, app.ContainerID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "enqueue redeploy: " + err.Error()})
				return
			}

			c.JSON(http.StatusAccepted, gin.H{
				"status":   "deploying",
				"task_id":  taskID,
				"settings": merged,
			})
			return
		}

		// Sync path: redeploy immediately
		ensureSharedCertForDeploy(deps, deployReq)
		result, err := docker.Deploy(c.Request.Context(), deps.Docker, deployReq)
		if err != nil {
			_ = db.UpdateApp(deps.DB, id, "failed", app.ContainerID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "redeploy failed: " + err.Error()})
			return
		}

		if err := db.FinishAppDeploy(deps.DB, id, result.ContainerID, pendingSettings); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		notifyRefresh(deps, "_:apps", "_:containers")

		updated, _ := db.GetApp(deps.DB, id)
		var settings map[string]interface{}
		json.Unmarshal([]byte(updated.Settings), &settings)

		c.JSON(http.StatusOK, appResponse{
			ID:          updated.ID,
			Template:    updated.Template,
			Settings:    settings,
			Status:      updated.Status,
			ContainerID: updated.ContainerID,
			DeployedAt:  updated.DeployedAt,
			UpdatedAt:   updated.UpdatedAt,
		})
	}
}

func appConfigsHandler(deps Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")

		app, err := db.GetApp(deps.DB, id)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if app == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
			return
		}

		dataDir := deps.DataDir
		if dataDir == "" {
			dataDir = defaultDataDir
		}

		configDir := filepath.Join(dataDir, "apps", app.Template+"-"+app.ID[:8], "configs")

		var files []string
		err = filepath.Walk(configDir, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if info.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(configDir, path)
			files = append(files, rel)
			return nil
		})
		if err != nil {
			if os.IsNotExist(err) {
				c.JSON(http.StatusOK, []string{})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "read config dir: " + err.Error()})
			return
		}

		if files == nil {
			files = []string{}
		}
		c.JSON(http.StatusOK, files)
	}
}

func appConfigFileHandler(deps Deps) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")
		// Support both :file param and *filepath wildcard
		filename := c.Param("file")
		if filename == "" {
			filename = c.Param("filepath")
		}
		// Gin wildcard includes leading "/"
		filename = strings.TrimPrefix(filename, "/")

		if filename == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "file path required"})
			return
		}

		app, err := db.GetApp(deps.DB, id)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		if app == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
			return
		}

		dataDir := deps.DataDir
		if dataDir == "" {
			dataDir = defaultDataDir
		}

		configBase := filepath.Join(dataDir, "apps", app.Template+"-"+app.ID[:8], "configs")
		configPath := filepath.Join(configBase, filename)

		// Prevent path traversal — file must be under the config directory
		absConfig, _ := filepath.Abs(configPath)
		absBase, _ := filepath.Abs(configBase)
		if !strings.HasPrefix(absConfig, absBase+string(filepath.Separator)) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid file path"})
			return
		}

		data, err := os.ReadFile(configPath)
		if err != nil {
			if os.IsNotExist(err) {
				c.JSON(http.StatusNotFound, gin.H{"error": "config file not found"})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": "read file: " + err.Error()})
			return
		}

		c.JSON(http.StatusOK, gin.H{"content": string(data)})
	}
}
