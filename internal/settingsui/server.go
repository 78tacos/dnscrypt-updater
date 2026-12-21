package settingsui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/78tacos/dnscrypt-updater/internal/proxyconf"
)

//go:embed web/*
var webFS embed.FS

// Options configure the loopback settings UI.
type Options struct {
	Locate         func() (installDir, binaryPath string, manageService bool)
	Log            *slog.Logger
	NeedsElevation func() bool
	Elevate        func(ctx context.Context, staging string) error
	Check          func(ctx context.Context, bin, configPath string) error
	StopService    func(ctx context.Context, bin string) error
	StartService   func(ctx context.Context, bin string) error
	PendingDir     func() string
	CanWrite       func(path string) bool
	OnPending      func(proxyconf.PendingStatus)
	// ForceWriteErr is forwarded to proxyconf.ApplyEnv.WriteErr (tests).
	ForceWriteErr error
	// CatalogState is the path of the prior-catalog snapshot used for New-in badges.
	// Empty disables persistence (the first view is always a baseline).
	CatalogState string
	// Autostart is the "start with the OS" control. Nil hides it.
	Autostart Autostart
}

// Autostart reads and writes the per-user login item. Implementations must not
// require administrator rights.
type Autostart interface {
	Label() string
	Help() string
	Enabled() (bool, error)
	Set(enabled bool) error
}

// Server is a 127.0.0.1 HTTP UI.
type Server struct {
	opts  Options
	token string
	mu    sync.Mutex // serializes /api/apply saves
	catMu sync.Mutex // protects cached base catalog and snapshot persistence
	srv   *http.Server
	url   string
	cat   proxyconf.Catalog
}

func New(opts Options) (*Server, error) {
	cat, err := proxyconf.LoadCatalog("")
	if err != nil {
		return nil, err
	}
	tok, err := randomToken()
	if err != nil {
		return nil, err
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	return &Server{opts: opts, token: tok, cat: cat}, nil
}

func randomToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *Server) tokenOK(r *http.Request) bool {
	want := []byte(s.token)
	q := strings.TrimSpace(r.URL.Query().Get("token"))
	if subtle.ConstantTimeCompare([]byte(q), want) == 1 {
		return true
	}
	h := strings.TrimSpace(r.Header.Get("X-Settings-Token"))
	return subtle.ConstantTimeCompare([]byte(h), want) == 1
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	file := http.FileServer(http.FS(sub))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			file.ServeHTTP(w, r)
			return
		}
		file.ServeHTTP(w, r)
	})
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/apply", s.handleApply)
	mux.HandleFunc("/api/autostart", s.handleAutostart)
	mux.HandleFunc("/api/pending.zip", s.handlePendingZip)
	mux.HandleFunc("/api/pending", s.handlePending)
	return mux
}

// Start listens on 127.0.0.1 and returns the URL including the token.
func (s *Server) Start(ctx context.Context) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	s.srv = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() {
		_ = s.srv.Serve(ln)
	}()
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(c)
	}()
	addr := ln.Addr().String()
	s.url = fmt.Sprintf("http://%s/?token=%s", addr, s.token)
	return s.url, nil
}

func (s *Server) URL() string { return s.url }

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !s.tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	st, err := s.snapshot()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, st)
}

type snapshot struct {
	Token            string                     `json:"token"`
	UpstreamTag      string                     `json:"upstream_tag"`
	InstallDir       string                     `json:"install_dir"`
	BinaryPath       string                     `json:"binary_path"`
	TomlPath         string                     `json:"toml_path"`
	TomlExists       bool                       `json:"toml_exists"`
	Writable         bool                       `json:"writable"`
	NeedsElevation   bool                       `json:"needs_elevation"`
	Catalog          proxyconf.Catalog          `json:"catalog"`
	Current          map[string]proxyconf.Value `json:"current"`
	Files            []proxyconf.FileChange     `json:"files"`
	Presets          []proxyconf.Preset         `json:"presets"`
	Suggestions      []proxyconf.Suggestion     `json:"suggestions"`
	MissingProxy     bool                       `json:"missing_proxy"`
	Pending          proxyconf.PendingStatus    `json:"pending"`
	AutostartLabel   string                     `json:"autostart_label,omitempty"`
	AutostartHelp    string                     `json:"autostart_help,omitempty"`
	AutostartEnabled bool                       `json:"autostart_enabled"`
	AutostartError   string                     `json:"autostart_error,omitempty"`
}

func (s *Server) locate() (installDir, binaryPath string, manageService bool) {
	if s.opts.Locate != nil {
		return s.opts.Locate()
	}
	return "", "", false
}

// Reload reads the settings catalog again. Call it after a successful update.
func (s *Server) Reload() {
	dir, _, _ := s.locate()
	s.loadBase(dir)
}

// loadBase replaces the cached catalog when installDir's example parses.
func (s *Server) loadBase(installDir string) proxyconf.Catalog {
	cat, err := proxyconf.LoadCatalog(installDir)
	s.catMu.Lock()
	defer s.catMu.Unlock()
	if err != nil {
		if s.opts.Log != nil {
			s.opts.Log.Warn("reload settings catalog", "err", err)
		}
		return s.cat
	}
	s.cat = cat
	return cat
}

func (s *Server) snapshot() (snapshot, error) {
	installDir, binaryPath, manageService := s.locate()
	_ = manageService
	base := s.loadBase(installDir)
	out := snapshot{
		Token:       s.token,
		UpstreamTag: base.UpstreamTag,
		InstallDir:  installDir,
		BinaryPath:  binaryPath,
		TomlPath:    filepath.Join(installDir, "dnscrypt-proxy.toml"),
		Catalog:     base,
		Presets:     proxyconf.Presets(),
		Current:     map[string]proxyconf.Value{},
	}
	s.fillAutostart(&out)
	if installDir == "" {
		out.MissingProxy = true
		out.Catalog = s.annotate(base, "")
		out.UpstreamTag = out.Catalog.UpstreamTag
		return out, nil
	}
	var tomlRaw string
	if _, err := os.Stat(out.TomlPath); err == nil {
		out.TomlExists = true
		raw, err := os.ReadFile(out.TomlPath)
		if err != nil {
			return out, err
		}
		tomlRaw = string(raw)
		files, err := proxyconf.LoadListFiles(installDir)
		if err != nil {
			return out, err
		}
		out.Files = files
	} else if !os.IsNotExist(err) {
		return out, err
	}
	cat := s.annotate(base, tomlRaw)
	out.Catalog = cat
	out.UpstreamTag = cat.UpstreamTag
	if tomlRaw != "" {
		out.Current = proxyconf.CurrentValues(tomlRaw, cat)
		out.Suggestions = proxyconf.Suggestions(cat, out.Current)
	}
	if binaryPath == "" {
		out.MissingProxy = true
	} else if _, err := os.Stat(binaryPath); err != nil {
		out.MissingProxy = true
	}
	out.Writable = out.TomlExists && s.canWrite(out.TomlPath)
	if s.opts.NeedsElevation != nil {
		out.NeedsElevation = s.opts.NeedsElevation() && !out.Writable
	}
	out.Pending = proxyconf.ReadPending(s.pendingDir())
	return out, nil
}

// annotate applies New-in badges from the persisted prior catalog, then adds
// live keys the example does not know.
func (s *Server) annotate(base proxyconf.Catalog, tomlRaw string) proxyconf.Catalog {
	s.catMu.Lock()
	snap, err := proxyconf.LoadCatalogSnapshot(s.opts.CatalogState)
	if err != nil {
		if s.opts.Log != nil {
			s.opts.Log.Warn("catalog snapshot", "err", err)
		}
		snap = proxyconf.CatalogSnapshot{}
	}
	cat, snap, changed := proxyconf.AnnotateNew(base, snap)
	if changed {
		if err := proxyconf.SaveCatalogSnapshot(s.opts.CatalogState, snap); err != nil && s.opts.Log != nil {
			s.opts.Log.Warn("save catalog snapshot", "err", err)
		}
	}
	s.catMu.Unlock()
	if strings.TrimSpace(tomlRaw) != "" {
		cat = cat.WithUnknownLive(tomlRaw)
	}
	return cat
}

func (s *Server) fillAutostart(out *snapshot) {
	if s.opts.Autostart == nil {
		return
	}
	out.AutostartLabel = s.opts.Autostart.Label()
	out.AutostartHelp = s.opts.Autostart.Help()
	on, err := s.opts.Autostart.Enabled()
	out.AutostartEnabled = on && err == nil
	if err != nil {
		out.AutostartError = err.Error()
	}
}

func (s *Server) pendingDir() string {
	if s.opts.PendingDir != nil {
		return s.opts.PendingDir()
	}
	return ""
}

func (s *Server) canWrite(path string) bool {
	if s.opts.CanWrite != nil {
		return s.opts.CanWrite(path)
	}
	return proxyconf.CanWrite(path)
}

func (s *Server) notifyPending() {
	if s.opts.OnPending == nil {
		return
	}
	s.opts.OnPending(proxyconf.ReadPending(s.pendingDir()))
}

func (s *Server) handleApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !s.tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req proxyconf.ApplyRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.apply(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, res)
}

func (s *Server) apply(ctx context.Context, req proxyconf.ApplyRequest) (proxyconf.ApplyResult, error) {
	installDir, binaryPath, manageService := s.locate()
	if installDir == "" {
		return proxyconf.ApplyResult{}, fmt.Errorf("dnscrypt-proxy is not installed; use Install from the tray first")
	}
	toml := filepath.Join(installDir, "dnscrypt-proxy.toml")
	if _, err := os.Stat(toml); err != nil {
		return proxyconf.ApplyResult{}, fmt.Errorf("missing %s", toml)
	}
	staging, err := os.MkdirTemp("", "dnscrypt-settings-*")
	if err != nil {
		return proxyconf.ApplyResult{}, err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	base := s.loadBase(installDir)
	raw, err := os.ReadFile(toml)
	if err != nil {
		return proxyconf.ApplyResult{}, err
	}
	cat := base.WithUnknownLive(string(raw))
	if err := proxyconf.Stage(installDir, staging, req, cat); err != nil {
		return proxyconf.ApplyResult{}, err
	}
	env := proxyconf.ApplyEnv{
		InstallDir:    installDir,
		BinaryPath:    binaryPath,
		ManageService: manageService,
		Check:         s.opts.Check,
		StopService:   s.opts.StopService,
		StartService:  s.opts.StartService,
		WriteErr:      s.opts.ForceWriteErr,
	}
	writable := s.canWrite(toml)
	var elevate func(context.Context, string) error
	// Offer elevation whenever Windows UAC is available. TryCommit attempts an
	// in-place write first (after stopping the service); elevate is only used if
	// that fails with a privilege / sharing error. Do not gate this on CanWrite:
	// a running dnscrypt-proxy often makes the probe fail even in a user-writable dir.
	if s.opts.NeedsElevation != nil && s.opts.NeedsElevation() && s.opts.Elevate != nil {
		elevate = s.opts.Elevate
	}
	res, err := proxyconf.TryCommit(ctx, env, staging, s.pendingDir(), writable, elevate)
	if err != nil {
		return res, err
	}
	// The example on disk may have changed during an update that landed while
	// this page was open. Reload so the next state request is not stale.
	s.loadBase(installDir)
	s.notifyPending()
	return res, nil
}

func (s *Server) handleAutostart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !s.tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if s.opts.Autostart == nil {
		http.Error(w, "autostart is not available", http.StatusNotImplemented)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.opts.Autostart.Set(req.Enabled); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	on, err := s.opts.Autostart.Enabled()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{
		"enabled": on,
		"label":   s.opts.Autostart.Label(),
	})
}

func (s *Server) handlePendingZip(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !s.tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="dnscrypt-proxy-settings.zip"`)
	if err := proxyconf.WritePendingZip(s.pendingDir(), w); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
}

func (s *Server) handlePending(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !s.tokenOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if err := proxyconf.ClearPending(s.pendingDir()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.notifyPending()
	writeJSON(w, proxyconf.ReadPending(s.pendingDir()))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	_ = enc.Encode(v)
}
