package webui

import (
	"bticino-go-companion/internal/auth"
	"bticino-go-companion/internal/config"
	"bticino-go-companion/internal/diagnostics"
	"bticino-go-companion/internal/homekit"
	"bticino-go-companion/internal/httputil"
	"bticino-go-companion/internal/logging"
	"bticino-go-companion/internal/ringattribution"
	"bticino-go-companion/internal/system"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	sessionCookie   = "companion_web_session"
	sessionIdle     = 30 * time.Minute
	sessionLifetime = 12 * time.Hour
	maxSessions     = 32
	restartTimeout  = 30 * time.Second
)

type RestartFunc func(context.Context) error

type FrameProvider interface {
	Frames() []map[string]any
}

type (
	DiagnosticsProvider interface{ Snapshot() diagnostics.Snapshot }
	UpdateProvider      interface {
		Status(context.Context) (system.UpdateStatus, error)
		Check(context.Context) (system.UpdateStatus, error)
		Install(context.Context) (system.UpdateStatus, error)
		Prereleases(context.Context) ([]system.Prerelease, error)
		InstallVersion(context.Context, string) (system.UpdateStatus, error)
	}
)

type HomeKitProvider interface {
	Status() homekit.Status
	Reset(dataDir string) error
}

// RingAttributionProvider is what the companion learned about which doorbell
// rang; see ringattribution.Learner.
type RingAttributionProvider interface {
	Learned() []ringattribution.Learned
	Reset() error
}

type Server struct {
	config      *config.Store
	auth        *auth.Store
	logger      *slog.Logger
	restart     RestartFunc
	reboot      RestartFunc
	setLogLevel func(string) error
	frames      FrameProvider
	diagnostics DiagnosticsProvider
	update      UpdateProvider
	homeKit     HomeKitProvider
	ringLearner RingAttributionProvider

	mu       sync.Mutex
	sessions map[string]session
	logins   *loginLimiter
	// loginMu runs one credential check at a time; see checkLogin.
	loginMu sync.Mutex

	restartMu      sync.Mutex
	restartPending bool
	bootTime       time.Time
}

type session struct {
	bootstrap bool
	secret    string
	createdAt time.Time
	lastSeen  time.Time
}

type intercomConfig struct {
	Entrypoints []config.Entrypoint `json:"entrypoints"`
}

type editableSystem struct {
	RebootEnabled bool                      `json:"reboot_enabled"`
	UpdateEnabled bool                      `json:"update_enabled"`
	UpdateExposed bool                      `json:"update_exposed"`
	Services      map[string]config.Service `json:"services"`
	// RingAttribution is left as it is when a request leaves it out, as an
	// older page does.
	RingAttribution *editableRingAttribution `json:"ring_attribution,omitempty"`
}

type editableRingAttribution struct {
	Enabled bool `json:"enabled"`
	// MaxWaitMS is the cap in effect when read; 0 asks for the default.
	MaxWaitMS int `json:"max_wait_ms"`
	// Learned is read-only.
	Learned []ringattribution.Learned `json:"learned,omitempty"`
}

type editableHomeKit struct {
	Enabled bool   `json:"enabled"`
	PIN     string `json:"pin"`
	SetupID string `json:"setup_id"`
	Name    string `json:"name"`
	Running bool   `json:"running"`
	Paired  bool   `json:"paired"`
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type passwordRequest struct {
	Username        string `json:"username"`
	CurrentPassword string `json:"current_password"`
	Password        string `json:"password"`
	PasswordConfirm string `json:"password_confirm"`
}

type confirmationRequest struct {
	Confirm bool `json:"confirm"`
}

func New(store *config.Store, authStore *auth.Store, logger *slog.Logger, restart, reboot RestartFunc, setLogLevel func(string) error) *Server {
	if logger == nil {
		logger = slog.Default()
	}

	return &Server{config: store, auth: authStore, logger: logger.With("component", "webui"), restart: restart, reboot: reboot, setLogLevel: setLogLevel, sessions: make(map[string]session), logins: newLoginLimiter(), bootTime: time.Now()}
}

func (s *Server) SetFrames(provider FrameProvider)            { s.frames = provider }
func (s *Server) SetDiagnostics(provider DiagnosticsProvider) { s.diagnostics = provider }
func (s *Server) SetUpdate(provider UpdateProvider)           { s.update = provider }
func (s *Server) SetHomeKit(provider HomeKitProvider)         { s.homeKit = provider }
func (s *Server) SetRingAttribution(provider RingAttributionProvider) {
	s.ringLearner = provider
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /webui/api/session", s.handleSession)
	mux.HandleFunc("POST /webui/api/login", s.handleLogin)
	mux.HandleFunc("POST /webui/api/admin/logout", s.handleLogout)
	mux.HandleFunc("POST /webui/api/bootstrap/account", s.handlePassword)
	mux.HandleFunc("POST /webui/api/admin/account", s.requireReady(s.handlePassword))
	mux.HandleFunc("POST /webui/api/admin/restart", s.requireReady(s.handleRestart))
	mux.HandleFunc("POST /webui/api/admin/reboot", s.requireReady(s.handleReboot))
	mux.HandleFunc("GET /webui/api/config/homeassistant", s.requireReady(s.handlePairing))
	mux.HandleFunc("POST /webui/api/config/homeassistant/recovery-code", s.requireReady(s.handleRepairCode))
	mux.HandleFunc("GET /webui/api/config/entrypoints", s.requireReady(s.handleEntrypointsConfig))
	mux.HandleFunc("PUT /webui/api/config/entrypoints", s.requireReady(s.handleEntrypointsConfig))
	mux.HandleFunc("GET /webui/api/config/homekit", s.requireReady(s.handleHomeKitConfig))
	mux.HandleFunc("GET /webui/api/config/homekit/qr", s.requireReady(s.handleHomeKitQRCode))
	mux.HandleFunc("PUT /webui/api/config/homekit", s.requireReady(s.handleHomeKitConfig))
	mux.HandleFunc("POST /webui/api/config/homekit/reset", s.requireReady(s.handleHomeKitReset))
	mux.HandleFunc("GET /webui/api/management/system", s.requireReady(s.handleSystemConfig))
	mux.HandleFunc("PUT /webui/api/management/system", s.requireReady(s.handleSystemConfig))
	mux.HandleFunc("POST /webui/api/management/system/ring-attribution/reset", s.requireReady(s.handleRingAttributionReset))
	mux.HandleFunc("GET /webui/api/management/diagnostics", s.requireReady(s.handleStatus))
	mux.HandleFunc("GET /webui/api/management/update", s.requireReady(s.handleUpdateStatus))
	mux.HandleFunc("POST /webui/api/management/update/check", s.requireReady(s.handleUpdateCheck))
	mux.HandleFunc("POST /webui/api/management/update", s.requireReady(s.handleUpdateInstall))
	mux.HandleFunc("PUT /webui/api/management/update/channel", s.requireReady(s.handleUpdateChannel))
	mux.HandleFunc("GET /webui/api/management/update/prereleases", s.requireReady(s.handleUpdatePrereleases))
	mux.HandleFunc("GET /webui/api/logs/companion", s.requireReady(s.handleLogs))
	mux.HandleFunc("GET /webui/api/logs/companion/level", s.requireReady(s.handleLogging))
	mux.HandleFunc("PUT /webui/api/logs/companion/level", s.requireReady(s.handleLogging))
	mux.HandleFunc("GET /webui/api/logs/openwebnet", s.requireReady(s.handleFrames))
	mux.Handle("/", s.staticHandler())

	return logging.HTTP(s.logger, mux)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg, ok := s.snapshot()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "configuration is unavailable")
		return
	}

	diagnostic := diagnostics.Snapshot{}
	if s.diagnostics != nil {
		diagnostic = s.diagnostics.Snapshot()
	}

	writeJSON(w, http.StatusOK, map[string]any{"model": cfg.Companion.Model, "device_id": cfg.Companion.DeviceID, "firmware": diagnostic.OpenWebNet.Firmware, "hardware": diagnostic.OpenWebNet.Hardware, "uptime_seconds": int64(time.Since(s.bootTime).Seconds()), "free_ram_kb": readMemAvailableKB(), "wifi_strength": diagnostic.Local.WiFiStrength, "diagnostics": diagnostic})
}

func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if s.update == nil {
		writeError(w, http.StatusServiceUnavailable, "update status is unavailable")
		return
	}

	status, err := s.update.Status(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "update status is unavailable")
		return
	}

	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleUpdateInstall(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(w, r) {
		return
	}

	if s.update == nil {
		writeError(w, http.StatusServiceUnavailable, "update control is unavailable")
		return
	}

	var body struct {
		Version string `json:"version"`
	}
	if r.ContentLength != 0 && !decodeJSON(w, r, &body) {
		return
	}

	var (
		status system.UpdateStatus
		err    error
	)

	if body.Version == "" {
		status, err = s.update.Install(r.Context())
	} else {
		status, err = s.update.InstallVersion(r.Context(), body.Version)
	}

	switch {
	case errors.Is(err, system.ErrReleaseNotFound):
		writeError(w, http.StatusNotFound, "release is not a published pre-release")
		return
	case errors.Is(err, system.ErrReleaseAlreadyInstalled):
		writeError(w, http.StatusConflict, "release is already installed")
		return
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "update install failed")
		return
	}

	writeJSON(w, http.StatusAccepted, status)
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(w, r) {
		return
	}

	if s.update == nil {
		writeError(w, http.StatusServiceUnavailable, "update control is unavailable")
		return
	}

	status, err := s.update.Check(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "update check failed")
		return
	}

	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleUpdateChannel(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(w, r) {
		return
	}

	if s.update == nil {
		writeError(w, http.StatusServiceUnavailable, "update control is unavailable")
		return
	}

	var body struct {
		Channel string `json:"channel"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}

	if body.Channel != config.UpdateChannelStable && body.Channel != config.UpdateChannelBeta {
		writeError(w, http.StatusBadRequest, "update channel must be stable or beta")
		return
	}

	if err := s.config.Update(func(cfg *config.Config) error {
		cfg.System.UpdateChannel = body.Channel
		return nil
	}); err != nil {
		writeError(w, http.StatusBadRequest, "configuration is invalid")
		return
	}

	status, err := s.update.Status(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "update status is unavailable")
		return
	}

	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleUpdatePrereleases(w http.ResponseWriter, r *http.Request) {
	if s.update == nil {
		writeError(w, http.StatusServiceUnavailable, "update control is unavailable")
		return
	}

	prereleases, err := s.update.Prereleases(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "pre-release list is unavailable")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"prereleases": prereleases})
}

func readMemAvailableKB() int64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}

	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "MemAvailable:" {
			continue
		}

		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err == nil {
			return value
		}
	}

	return 0
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile(logging.Path)
	if err != nil && !os.IsNotExist(err) {
		writeError(w, http.StatusInternalServerError, "read log failed")
		return
	}

	if len(data) > 512<<10 {
		data = data[len(data)-(512<<10):]
	}

	writeJSON(w, http.StatusOK, map[string]any{"log": string(data)})
}

func (s *Server) handleLogging(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		cfg, ok := s.snapshot()
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "configuration is unavailable")
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{"level": cfg.Logging.Level})

		return
	}

	var body struct {
		Level string `json:"level"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}

	if s.setLogLevel == nil || s.setLogLevel(body.Level) != nil {
		writeError(w, http.StatusBadRequest, "invalid log level")
		return
	}

	if err := s.config.Update(func(cfg *config.Config) error { cfg.Logging.Level = body.Level; return nil }); err != nil {
		s.logger.ErrorContext(r.Context(), "logging level save failed", "error", err)
		writeError(w, http.StatusInternalServerError, "save log level failed")

		return
	}

	s.logger.InfoContext(r.Context(), "logging level changed", "level", body.Level)
	writeJSON(w, http.StatusOK, map[string]any{"level": body.Level})
}

func (s *Server) handleFrames(w http.ResponseWriter, _ *http.Request) {
	if s.frames == nil {
		writeJSON(w, http.StatusOK, map[string]any{"available": false, "frames": []any{}})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"available": true, "frames": s.frames.Frames()})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	cfg, ok := s.snapshot()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "configuration is unavailable")
		return
	}

	current, authenticated := s.currentSession(r, cfg)
	if authenticated {
		refreshSessionCookie(w, r)
	}

	response := map[string]any{
		"authenticated":            authenticated,
		"password_change_required": authenticated && current.bootstrap,
		"bootstrap":                authenticated && current.bootstrap,
		"bootstrap_required":       cfg.WebUI.AdminPasswordHash == "",
	}
	if authenticated {
		response["username"] = cfg.WebUI.AdminUsername
		response["version"] = system.BuildVersion
		response["git_sha"] = system.BuildGitSHA
	}

	writeJSON(w, http.StatusOK, response)
}

// checkLogin compares the credentials and records the outcome for address,
// one request at a time. The lockout is checked again under that lock: without
// it, parallel requests would all pass handleLogin's early check before their
// failures were counted, and their bcrypt comparisons would pile up on the
// intercom's CPU. It returns the remaining lockout instead when there is one.
func (s *Server) checkLogin(address string, cfg config.Config, request loginRequest, bootstrap bool) (bool, time.Duration) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()

	if wait := s.logins.retryAfter(address); wait > 0 {
		return false, wait
	}

	valid := request.Username == auth.DefaultOwnerUsername
	if bootstrap {
		valid = valid && request.Password == auth.DefaultOwnerPassword
	} else {
		valid = request.Username == cfg.WebUI.AdminUsername && bcrypt.CompareHashAndPassword([]byte(cfg.WebUI.AdminPasswordHash), []byte(request.Password)) == nil
	}

	if !valid {
		if lockout := s.logins.fail(address); lockout > 0 {
			s.logger.Warn("webui login locked out after repeated failures", "client_ip", address, "lockout", lockout)
		}

		return false, 0
	}

	s.logins.succeed(address)

	return true, 0
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(w, r) {
		return
	}

	address := loginAddress(r)

	// Checked before the password, so a locked-out address does not cost a
	// bcrypt comparison either.
	if wait := s.logins.retryAfter(address); wait > 0 {
		writeLoginLockout(w, wait)
		return
	}

	var request loginRequest
	if !decodeJSON(w, r, &request) {
		return
	}

	cfg, ok := s.snapshot()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "configuration is unavailable")
		return
	}

	bootstrap := strings.TrimSpace(cfg.WebUI.AdminPasswordHash) == ""

	valid, wait := s.checkLogin(address, cfg, request, bootstrap)
	if wait > 0 {
		writeLoginLockout(w, wait)
		return
	}

	if !valid {
		writeError(w, http.StatusUnauthorized, "invalid username or password")
		return
	}

	token, err := config.RandomHex(32)
	if err != nil {
		s.logger.Error("create webui session", "error", err)
		writeError(w, http.StatusInternalServerError, "create session failed")

		return
	}

	s.mu.Lock()
	s.pruneSessions(time.Now())

	if len(s.sessions) >= maxSessions {
		s.removeOldestSession()
	}

	now := time.Now()
	s.sessions[token] = session{bootstrap: bootstrap, secret: cfg.WebUI.SessionSecret, createdAt: now, lastSeen: now}
	s.mu.Unlock()
	setSessionCookie(w, token)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "password_change_required": bootstrap})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(w, r) {
		return
	}

	if cookie, err := r.Cookie(sessionCookie); err == nil {
		s.mu.Lock()
		delete(s.sessions, cookie.Value)
		s.mu.Unlock()
	}

	clearSessionCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePairing(w http.ResponseWriter, _ *http.Request) {
	if s.auth == nil {
		writeError(w, http.StatusServiceUnavailable, "authentication is unavailable")
		return
	}

	cfg, ok := s.snapshot()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "configuration is unavailable")
		return
	}

	status := s.auth.Status()
	writeJSON(w, http.StatusOK, map[string]any{
		"claim_code":            status.ClaimCode,
		"device_id":             cfg.Companion.DeviceID,
		"instance_id":           status.InstanceID,
		"model":                 cfg.Companion.Model,
		"pairing_state":         status.State,
		"recovery_code":         status.RecoveryCode,
		"recovery_code_expires": status.RecoveryCodeExpiry,
	})
}

func (s *Server) handleRepairCode(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(w, r) {
		return
	}

	if s.auth == nil {
		writeError(w, http.StatusServiceUnavailable, "authentication is unavailable")
		return
	}

	code, expiresAt, err := s.auth.IssueRepairCode()
	if err != nil {
		s.logger.Warn("issue repair code", "error", err)
		writeError(w, http.StatusConflict, "repair code is unavailable")

		return
	}

	s.logger.InfoContext(r.Context(), "webui repair code issued", "expires_at", expiresAt)
	writeJSON(w, http.StatusOK, map[string]any{"repair_code": code, "expires_at": expiresAt, "ttl_s": int(auth.RepairCodeLifetime.Seconds())})
}

func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(w, r) {
		return
	}

	var request passwordRequest
	if !decodeJSON(w, r, &request) {
		return
	}

	cfg, ok := s.snapshot()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "configuration is unavailable")
		return
	}

	current, authenticated := s.currentSession(r, cfg)
	if !authenticated {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}

	refreshSessionCookie(w, r)

	request.Username = strings.TrimSpace(request.Username)

	// bcrypt rejects passwords over 72 bytes, so they are refused here rather
	// than failing as a hash error.
	invalid := request.Username == "" || len(request.Password) < 8 || len(request.Password) > 72
	if current.bootstrap {
		invalid = auth.ValidateOwner(request.Username, request.Password) != nil
	}

	if invalid {
		writeError(w, http.StatusBadRequest, "password must replace the default and be 8 to 72 bytes long")
		return
	}

	if current.bootstrap && request.Password != request.PasswordConfirm {
		writeError(w, http.StatusBadRequest, "password confirmation does not match")
		return
	}

	if !current.bootstrap && bcrypt.CompareHashAndPassword([]byte(cfg.WebUI.AdminPasswordHash), []byte(request.CurrentPassword)) != nil {
		writeError(w, http.StatusUnauthorized, "current password is invalid")
		return
	}

	if current.bootstrap && s.auth != nil && s.auth.PairingState() == config.PairingStateSetupRequired {
		if _, err := s.auth.SetupOwner(request.Username, request.Password); err != nil {
			// Only a concurrent pair/local can move pairing on in between, and it
			// sets an owner of its own.
			if errors.Is(err, auth.ErrClaimNotAllowed) {
				writeError(w, http.StatusConflict, "an owner is already set; sign in with its credentials")

				return
			}

			s.logger.Error("webui owner setup", "error", err)
			writeError(w, http.StatusInternalServerError, "save password failed")

			return
		}
	} else if !s.savePassword(w, request, current.bootstrap) {
		return
	}

	s.mu.Lock()
	s.sessions = make(map[string]session)
	s.mu.Unlock()
	clearSessionCookie(w)

	if current.bootstrap {
		s.logger.Info("webui owner setup completed")
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

var errOwnerAlreadySet = errors.New("owner already set")

// savePassword writes the owner credentials without touching the pairing
// state: a password change, or a bootstrap on a companion whose pairing moved
// on before an owner was ever set.
func (s *Server) savePassword(w http.ResponseWriter, request passwordRequest, bootstrap bool) bool {
	hash, err := bcrypt.GenerateFromPassword([]byte(request.Password), bcrypt.DefaultCost)
	if err != nil {
		s.logger.Error("hash webui password", "error", err)
		writeError(w, http.StatusInternalServerError, "save password failed")

		return false
	}

	secret, err := config.RandomHex(32)
	if err != nil {
		s.logger.Error("create webui session secret", "error", err)
		writeError(w, http.StatusInternalServerError, "save password failed")

		return false
	}

	if err := s.config.Update(func(cfg *config.Config) error {
		// A bootstrap session can outlive the state it was opened on: if an owner
		// was set meanwhile (pair/local), overwriting it would replace that owner
		// and rotate the session secret its claim code is bound to.
		if bootstrap && cfg.WebUI.AdminPasswordHash != "" {
			return errOwnerAlreadySet
		}

		cfg.WebUI.AdminUsername = request.Username
		cfg.WebUI.AdminPasswordHash = string(hash)
		cfg.WebUI.SessionSecret = secret

		return nil
	}); err != nil {
		if errors.Is(err, errOwnerAlreadySet) {
			writeError(w, http.StatusConflict, "an owner is already set; sign in with its credentials")

			return false
		}

		s.logger.Error("save webui password", "error", err)
		writeError(w, http.StatusInternalServerError, "save password failed")

		return false
	}

	return true
}

func (s *Server) handleEntrypointsConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg, ok := s.snapshot()
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "configuration is unavailable")
			return
		}

		writeJSON(w, http.StatusOK, intercomConfig{Entrypoints: cfg.Companion.Entrypoints})
	case http.MethodPut:
		if !s.sameOrigin(w, r) {
			return
		}

		var next intercomConfig
		if !decodeJSON(w, r, &next) {
			return
		}

		if err := s.config.Update(func(cfg *config.Config) error {
			cfg.Companion.Entrypoints = next.Entrypoints

			return nil
		}); err != nil {
			s.logger.Error("save webui config", "error", err)
			writeError(w, http.StatusBadRequest, "configuration is invalid")

			return
		}

		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restart_required": true})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleHomeKitConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		cfg, err := s.homeKitConfig()
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "configuration is unavailable")
			return
		}

		status := homekit.Status{Enabled: cfg.Enabled}
		if s.homeKit != nil {
			status = s.homeKit.Status()
		}

		writeJSON(w, http.StatusOK, editableHomeKit{Enabled: cfg.Enabled, PIN: cfg.PIN, SetupID: cfg.SetupID, Name: cfg.Name, Running: status.Running, Paired: status.Paired})

		return
	}

	if !s.sameOrigin(w, r) {
		return
	}

	var next editableHomeKit
	if !decodeJSON(w, r, &next) {
		return
	}

	if err := s.config.Update(func(cfg *config.Config) error {
		cfg.HomeKit.Enabled = next.Enabled
		if strings.TrimSpace(next.Name) != "" {
			cfg.HomeKit.Name = strings.TrimSpace(next.Name)
		}

		return nil
	}); err != nil {
		writeError(w, http.StatusBadRequest, "configuration is invalid")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restart_required": true})
}

func (s *Server) handleHomeKitQRCode(w http.ResponseWriter, _ *http.Request) {
	cfg, err := s.homeKitConfig()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "configuration is unavailable")
		return
	}

	if !cfg.Enabled || cfg.PIN == "" || cfg.SetupID == "" {
		writeError(w, http.StatusConflict, "restart Companion before pairing HomeKit")
		return
	}

	image, err := homekit.SetupQRCodePNG(cfg)
	if err != nil {
		s.logger.Error("render homekit qr code", "error", err)
		writeError(w, http.StatusInternalServerError, "homekit qr code is unavailable")

		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(image)
}

func (s *Server) homeKitConfig() (config.HomeKit, error) {
	if s.config == nil {
		return config.HomeKit{}, errors.New("configuration is unavailable")
	}

	return s.config.Snapshot().HomeKit, nil
}

func (s *Server) handleHomeKitReset(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(w, r) {
		return
	}

	var request confirmationRequest
	if !decodeJSON(w, r, &request) {
		return
	}

	if !request.Confirm {
		writeError(w, http.StatusBadRequest, "confirmation required")
		return
	}

	if s.homeKit == nil || s.restart == nil {
		writeError(w, http.StatusServiceUnavailable, "HomeKit reset is unavailable")
		return
	}

	if err := s.homeKit.Reset(system.CompanionDataDir); err != nil {
		s.logger.Error("reset HomeKit", "error", err)
		writeError(w, http.StatusInternalServerError, "reset HomeKit failed")

		return
	}

	if err := s.requestRestart(r.Context()); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "restarting": true})
}

func (s *Server) handleSystemConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		cfg, ok := s.snapshot()
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "configuration is unavailable")
			return
		}

		ringAttribution := &editableRingAttribution{
			Enabled:   cfg.System.RingAttribution.Enabled,
			MaxWaitMS: int(cfg.System.RingAttribution.MaxWait().Milliseconds()),
		}
		if s.ringLearner != nil {
			ringAttribution.Learned = s.ringLearner.Learned()
		}

		writeJSON(w, http.StatusOK, editableSystem{
			RebootEnabled: cfg.System.RebootEnabled, UpdateEnabled: cfg.System.UpdateEnabled, UpdateExposed: cfg.System.UpdateExposed,
			Services: cfg.System.Services, RingAttribution: ringAttribution,
		})

		return
	}

	if !s.sameOrigin(w, r) {
		return
	}

	var next editableSystem
	if !decodeJSON(w, r, &next) {
		return
	}

	if err := s.config.Update(func(cfg *config.Config) error {
		cfg.System.RebootEnabled = next.RebootEnabled
		cfg.System.UpdateEnabled = next.UpdateEnabled
		cfg.System.UpdateExposed = next.UpdateExposed
		cfg.System.Services = next.Services

		if next.RingAttribution != nil {
			maxWait := next.RingAttribution.MaxWaitMS
			// The default is kept as 0, so config.yaml leaves it out.
			if maxWait == config.DefaultRingAttributionMaxWaitMS {
				maxWait = 0
			}

			cfg.System.RingAttribution = config.RingAttribution{Enabled: next.RingAttribution.Enabled, MaxWaitMS: maxWait}
		}

		return nil
	}); err != nil {
		writeError(w, http.StatusBadRequest, "configuration is invalid")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restart_required": true})
}

// handleRingAttributionReset forgets what was learned about which doorbell
// rang. It takes effect at once.
func (s *Server) handleRingAttributionReset(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(w, r) {
		return
	}

	var request confirmationRequest
	if !decodeJSON(w, r, &request) {
		return
	}

	if !request.Confirm {
		writeError(w, http.StatusBadRequest, "confirmation required")
		return
	}

	if s.ringLearner == nil {
		writeError(w, http.StatusServiceUnavailable, "ring attribution learning is unavailable")
		return
	}

	if err := s.ringLearner.Reset(); err != nil {
		s.logger.Error("reset ring attribution learning", "error", err)
		writeError(w, http.StatusInternalServerError, "reset failed")

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(w, r) {
		return
	}

	var request confirmationRequest
	if !decodeJSON(w, r, &request) {
		return
	}

	if !request.Confirm {
		writeError(w, http.StatusBadRequest, "confirmation required")
		return
	}

	if err := s.requestRestart(r.Context()); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "restarting": true})
}

func (s *Server) requestRestart(requestCtx context.Context) error {
	if s.restart == nil {
		return errors.New("restart is unavailable")
	}

	s.restartMu.Lock()
	if s.restartPending {
		s.restartMu.Unlock()
		return errors.New("restart is already in progress")
	}

	s.restartPending = true
	s.restartMu.Unlock()

	restartCtx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), restartTimeout)
	go s.runRestart(restartCtx, cancel)

	return nil
}

func (s *Server) handleReboot(w http.ResponseWriter, r *http.Request) {
	if !s.sameOrigin(w, r) {
		return
	}

	var request confirmationRequest
	if !decodeJSON(w, r, &request) {
		return
	}

	if !request.Confirm {
		writeError(w, http.StatusBadRequest, "confirmation required")
		return
	}

	if s.reboot == nil {
		writeError(w, http.StatusServiceUnavailable, "reboot is unavailable")
		return
	}
	go func() {
		if err := s.reboot(context.WithoutCancel(r.Context())); err != nil {
			s.logger.Error("reboot intercom", "error", err)
		}
	}()

	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "rebooting": true})
}

func (s *Server) runRestart(ctx context.Context, cancel context.CancelFunc) {
	defer cancel()
	defer func() {
		s.restartMu.Lock()
		s.restartPending = false
		s.restartMu.Unlock()
	}()

	s.logger.InfoContext(ctx, "restart companion requested")

	if err := s.restart(ctx); err != nil {
		s.logger.ErrorContext(ctx, "restart companion", "error", err)
	}
}

func (s *Server) requireReady(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg, ok := s.snapshot()
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "configuration is unavailable")
			return
		}

		current, authenticated := s.currentSession(r, cfg)
		if !authenticated {
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}

		refreshSessionCookie(w, r)

		if current.bootstrap {
			writeError(w, http.StatusForbidden, "password change required")
			return
		}

		next(w, r)
	}
}

func (s *Server) snapshot() (config.Config, bool) {
	if s.config == nil {
		return config.Config{}, false
	}

	return s.config.Snapshot(), true
}

func (s *Server) currentSession(r *http.Request, cfg config.Config) (session, bool) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" {
		return session{}, false
	}

	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.pruneSessions(now)
	current, ok := s.sessions[cookie.Value]

	if !ok {
		return session{}, false
	}

	valid := current.bootstrap && cfg.WebUI.AdminPasswordHash == ""
	if !current.bootstrap {
		valid = cfg.WebUI.SessionSecret != "" && subtle.ConstantTimeCompare([]byte(current.secret), []byte(cfg.WebUI.SessionSecret)) == 1
	}

	if !valid {
		delete(s.sessions, cookie.Value)
		return session{}, false
	}

	current.lastSeen = now
	s.sessions[cookie.Value] = current

	return current, true
}

func (s *Server) pruneSessions(now time.Time) {
	for token, current := range s.sessions {
		if now.Sub(current.createdAt) >= sessionLifetime || now.Sub(current.lastSeen) >= sessionIdle {
			delete(s.sessions, token)
		}
	}
}

func (s *Server) removeOldestSession() {
	var (
		oldestToken string
		oldest      time.Time
	)
	for token, current := range s.sessions {
		if oldestToken == "" || current.lastSeen.Before(oldest) {
			oldestToken = token
			oldest = current.lastSeen
		}
	}

	delete(s.sessions, oldestToken)
}

// sameOrigin rejects a cross-site request: the browser's Origin must name the
// host the request was sent to. Both schemes are accepted, so the WebUI also
// works behind a reverse proxy that terminates HTTPS and keeps the Host header
// (the default of Traefik, Caddy and nginx's proxy_set_header Host $host).
func (s *Server) sameOrigin(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}

	parsed, err := url.Parse(origin)
	if err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host == r.Host {
		return true
	}

	writeError(w, http.StatusForbidden, "origin is not allowed")

	return false
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer r.Body.Close() //nolint:errcheck // request body already consumed

	if err := httputil.DecodeJSON(r.Body, 64<<10, dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}

	return true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(value); err != nil {
		return
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": message})
}

func setSessionCookie(w http.ResponseWriter, token string) {
	// The WebUI is served over plain HTTP on the LAN, where browsers discard
	// Secure cookies and every post-login request would be unauthenticated.
	// Behind a reverse proxy the companion still sees HTTP, so it cannot tell.
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", MaxAge: int(sessionIdle.Seconds()), HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func refreshSessionCookie(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(sessionCookie)
	if err == nil {
		setSessionCookie(w, cookie.Value)
	}
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func (s *Server) staticHandler() http.Handler {
	files, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return http.NotFoundHandler()
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/webui/api/") {
			writeError(w, http.StatusNotFound, "not found")
			return
		}

		if r.URL.Path == "/" || r.URL.Path == "/webui/" {
			data, err := fs.ReadFile(files, "index.html")
			if err != nil {
				writeError(w, http.StatusInternalServerError, "static files are unavailable")
				return
			}

			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(data)

			return
		}

		w.Header().Set("Cache-Control", "no-store")
		http.FileServer(http.FS(files)).ServeHTTP(w, r)
	})
}
