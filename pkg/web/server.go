// Package web serves the Ballast demo: a password-protected UI and JSON API that run
// the real controller against the simulator.
package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/daggertheog/ballast/pkg/ballast"
)

//go:embed static
var staticFS embed.FS

// Config comes from the environment. Nothing secret is in the repository.
type Config struct {
	Password     string // BALLAST_PASSWORD
	StateKey     []byte // BALLAST_STATE_KEY or derived from the password
	AnthropicKey string // ANTHROPIC_API_KEY
	Executor     string
	Advisor      string
}

func ConfigFromEnv() Config {
	c := Config{Password: os.Getenv("BALLAST_PASSWORD"), AnthropicKey: os.Getenv("ANTHROPIC_API_KEY"),
		Executor: envOr("BALLAST_EXECUTOR_MODEL", ballast.DefaultExecutor), Advisor: envOr("BALLAST_ADVISOR_MODEL", ballast.DefaultAdvisor)}
	if k := os.Getenv("BALLAST_STATE_KEY"); k != "" {
		c.StateKey = []byte(k)
	} else {
		h := sha256.Sum256([]byte("ballast-state:" + c.Password))
		c.StateKey = h[:]
	}
	return c
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

type server struct{ cfg Config }

// Handler returns the full HTTP handler.
func Handler(cfg Config) http.Handler {
	s := &server{cfg: cfg}
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")

	// Public.
	mux.HandleFunc("GET /api/health", s.health)
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	mux.HandleFunc("GET /login", s.file(static, "login.html", false))
	mux.HandleFunc("GET /llms.txt", s.llms)
	mux.HandleFunc("GET /api/openapi.json", s.openapi)
	mux.HandleFunc("GET /app.js", s.asset(static, "app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /style.css", s.asset(static, "style.css", "text/css; charset=utf-8"))

	// Authenticated pages.
	mux.HandleFunc("GET /{$}", s.file(static, "index.html", true))
	mux.HandleFunc("GET /architecture", s.file(static, "architecture.html", true))
	mux.HandleFunc("GET /api-docs", s.file(static, "api.html", true))
	mux.HandleFunc("GET /spec", s.file(static, "spec.html", true))

	// Authenticated API.
	mux.HandleFunc("GET /api/scenarios", s.auth(s.scenarios))
	mux.HandleFunc("GET /api/scenarios/{id}/helm-values", s.auth(s.helmValues))
	mux.HandleFunc("POST /api/runs", s.auth(s.createRun))
	mux.HandleFunc("POST /api/runs/step", s.auth(s.stepRun))
	mux.HandleFunc("POST /api/runs/complete", s.auth(s.completeRun))
	return securityHeaders(mux)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		h.ServeHTTP(w, r)
	})
}

// ---- auth ----

func (s *server) sessionValue() string {
	m := hmac.New(sha256.New, s.cfg.StateKey)
	m.Write([]byte("session:" + s.cfg.Password))
	return hex.EncodeToString(m.Sum(nil))
}

func (s *server) authed(r *http.Request) bool {
	if s.cfg.Password == "" {
		return false // fail closed when no password is configured
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(h, "Bearer ")), []byte(s.cfg.Password)) == 1
	}
	if c, err := r.Cookie("ballast_session"); err == nil {
		return subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.sessionValue())) == 1
	}
	return false
}

func (s *server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authed(r) {
			writeErr(w, http.StatusUnauthorized, "authentication required: log in at /login or send Authorization: Bearer <password>")
			return
		}
		h(w, r)
	}
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
	if s.cfg.Password == "" || subtle.ConstantTimeCompare([]byte(in.Password), []byte(s.cfg.Password)) != 1 {
		time.Sleep(400 * time.Millisecond)
		writeErr(w, http.StatusUnauthorized, "wrong password")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "ballast_session", Value: s.sessionValue(), Path: "/", HttpOnly: true,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https", SameSite: http.SameSiteLaxMode, MaxAge: 7 * 24 * 3600})
	writeJSON(w, map[string]any{"ok": true})
}

func (s *server) logout(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "ballast_session", Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, map[string]any{"ok": true})
}

func (s *server) file(static fs.FS, name string, needAuth bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if needAuth && !s.authed(r) {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		b, err := fs.ReadFile(static, name)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(b)
	}
}

func (s *server) asset(static fs.FS, name, ctype string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		b, err := fs.ReadFile(static, name)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", ctype)
		w.Write(b)
	}
}

// ---- state token ----

func (s *server) encode(run *ballast.Run) (string, error) {
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err := json.NewEncoder(zw).Encode(run); err != nil {
		return "", err
	}
	zw.Close()
	payload := base64.RawURLEncoding.EncodeToString(buf.Bytes())
	m := hmac.New(sha256.New, s.cfg.StateKey)
	m.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil)), nil
}

func (s *server) decode(tok string) (*ballast.Run, error) {
	payload, sig, ok := strings.Cut(tok, ".")
	if !ok {
		return nil, fmt.Errorf("malformed state token")
	}
	m := hmac.New(sha256.New, s.cfg.StateKey)
	m.Write([]byte(payload))
	want := base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
		return nil, fmt.Errorf("state token signature invalid (tampered or from another deployment)")
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var run ballast.Run
	if err := json.NewDecoder(io.LimitReader(zr, 32<<20)).Decode(&run); err != nil {
		return nil, err
	}
	return &run, run.Attach()
}

// ---- API ----

func (s *server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{"ok": true, "live_llm_available": s.cfg.AnthropicKey != "",
		"executor_model": s.cfg.Executor, "advisor_model": s.cfg.Advisor})
}

func (s *server) scenarios(w http.ResponseWriter, _ *http.Request) {
	var list []map[string]any
	for _, sc := range ballast.Scenarios() {
		_, recErr := ballast.LoadRecording(sc.ID, 1)
		list = append(list, map[string]any{"id": sc.ID, "title": sc.Title, "description": sc.Description,
			"what_to_watch": sc.WhatToWatch, "ticks": sc.Ticks, "has_recording": recErr == nil})
	}
	writeJSON(w, map[string]any{"scenarios": list})
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// helmValues returns a scenario's services as values for charts/ballast.
func (s *server) helmValues(w http.ResponseWriter, r *http.Request) {
	sc, ok := ballast.GetScenario(r.PathValue("id"))
	if !ok {
		http.Error(w, `{"error":"unknown scenario"}`, http.StatusNotFound)
		return
	}
	ns := r.URL.Query().Get("namespace")
	if !dnsLabel.MatchString(ns) {
		ns = "shop"
	}
	w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
	io.WriteString(w, ballast.HelmValues(sc, ns))
}

type createReq struct {
	Scenario     string `json:"scenario"`
	LLM          string `json:"llm"`
	Seed         int64  `json:"seed"`
	AdvisorModel string `json:"advisor_model"`
	InjectLog    *struct {
		Service string `json:"service"`
		Tick    int    `json:"tick"`
		Text    string `json:"text"`
	} `json:"inject_log"`
}

var allowedAdvisors = map[string]bool{"claude-opus-4-8": true, "claude-opus-5-5": true, "none": true}

func (s *server) newRun(in createReq) (*ballast.Run, *ballast.Scenario, ballast.Decider, error) {
	sc, ok := ballast.GetScenario(in.Scenario)
	if !ok {
		return nil, nil, nil, fmt.Errorf("unknown scenario %q", in.Scenario)
	}
	if in.Seed == 0 {
		in.Seed = 1
	}
	if in.LLM == "" {
		in.LLM = "recorded"
	}
	advisor := in.AdvisorModel
	if advisor == "" {
		advisor = s.cfg.Advisor
	}
	if !allowedAdvisors[advisor] {
		return nil, nil, nil, fmt.Errorf("advisor_model must be one of claude-opus-4-8, claude-opus-5-5, none")
	}
	d, err := ballast.NewDecider(in.LLM, sc.ID, in.Seed, s.cfg.AnthropicKey, s.cfg.Executor, advisor)
	if err != nil {
		return nil, nil, nil, err
	}
	executor := s.cfg.Executor
	if in.LLM == "rogue" {
		executor, advisor = "scripted-adversary", "none"
	}
	if in.LLM == "recorded" || in.LLM == "compromised" {
		if rd, ok := d.(*ballast.ReplayDecider); ok {
			executor, advisor = rd.Rec.Executor, rd.Rec.Advisor
		}
		if cd, ok := d.(*ballast.CompromisedDecider); ok {
			rd := cd.Base.(*ballast.ReplayDecider)
			executor, advisor = rd.Rec.Executor+" (compromised)", rd.Rec.Advisor
		}
	}
	run := ballast.NewRun(newID(), sc, in.Seed, in.LLM, executor, advisor, false)
	if in.InjectLog != nil && in.InjectLog.Text != "" {
		t := strings.TrimSpace(in.InjectLog.Text)
		if len(t) > 300 {
			t = t[:300]
		}
		run.Sim.InjectedLogs[fmt.Sprintf("%s@%d", in.InjectLog.Service, in.InjectLog.Tick)] = t
	}
	return run, sc, d, nil
}

func (s *server) runView(run *ballast.Run, sc *ballast.Scenario) map[string]any {
	esc := run.Escalations
	if esc == nil {
		esc = []ballast.Escalation{}
	}
	return map[string]any{"run_id": run.ID, "tick": run.Sim.Tick(), "ticks": sc.Ticks, "done": run.Done(),
		"llm": map[string]any{"series": run.Series, "score": run.Score}, "escalations": esc, "modes": run.Modes,
		"llm_source": run.LLMSource, "executor_model": run.ExecutorModel, "advisor_model": run.AdvisorModel}
}

func (s *server) createRun(w http.ResponseWriter, r *http.Request) {
	var in createReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		writeErr(w, 400, "invalid JSON body")
		return
	}
	run, sc, _, err := s.newRun(in)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	base := ballast.RunBaseline(sc, run.Sim.Seed)
	tok, err := s.encode(run)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	v := s.runView(run, sc)
	v["state"] = tok
	v["scenario"] = sc
	v["services"] = sc.Policies
	v["baseline"] = map[string]any{"series": base.Series, "score": base.Score}
	writeJSON(w, v)
}

func (s *server) stepRun(w http.ResponseWriter, r *http.Request) {
	var in struct {
		State string `json:"state"`
		Ticks int    `json:"ticks"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&in); err != nil {
		writeErr(w, 400, "invalid JSON body")
		return
	}
	run, err := s.decode(in.State)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	sc, _ := ballast.GetScenario(run.Sim.ScenarioID)
	d, err := ballast.NewDecider(run.LLMSource, sc.ID, run.Sim.Seed, s.cfg.AnthropicKey, s.cfg.Executor, run.AdvisorModel)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	n := in.Ticks
	if n < 1 {
		n = 1
	}
	if n > 5 {
		n = 5
	}
	ctx, cancel := context.WithTimeout(r.Context(), 250*time.Second)
	defer cancel()
	records := []ballast.DecisionRecord{}
	for i := 0; i < n && !run.Done(); i++ {
		rec := run.Step(ctx, d)
		emitLog(rec)
		records = append(records, rec)
	}
	tok, err := s.encode(run)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	v := s.runView(run, sc)
	v["state"] = tok
	v["records"] = records
	writeJSON(w, v)
}

func (s *server) completeRun(w http.ResponseWriter, r *http.Request) {
	var in createReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
		writeErr(w, 400, "invalid JSON body")
		return
	}
	run, sc, d, err := s.newRun(in)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 280*time.Second)
	defer cancel()
	records := []ballast.DecisionRecord{}
	for !run.Done() {
		if ctx.Err() != nil {
			writeErr(w, 504, "run did not finish within the time limit; use /api/runs + /api/runs/step for live runs")
			return
		}
		rec := run.Step(ctx, d)
		emitLog(rec)
		records = append(records, rec)
	}
	base := ballast.RunBaseline(sc, run.Sim.Seed)
	v := s.runView(run, sc)
	v["scenario"] = sc
	v["services"] = sc.Policies
	v["baseline"] = map[string]any{"series": base.Series, "score": base.Score}
	v["records"] = records
	writeJSON(w, v)
}

// emitLog writes the decision record to stdout as one JSON line: the production log
// shape, collected by the platform's log pipeline.
func emitLog(rec ballast.DecisionRecord) {
	b, _ := json.Marshal(rec)
	fmt.Fprintln(os.Stdout, string(b))
}

func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return "r_" + hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
