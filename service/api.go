package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

// Service holds the shared state behind the REST API and the scheduler loop.
type Service struct {
	ConfigPath string
	TokensPath string
	StatePath  string

	cfg     *Config
	sdm     *SDM
	device  string
	mu      chan struct{} // simple mutex via channel, or use sync.Mutex below
	lastErr string

	snapshot  map[string]any
	lastFired map[string]string // name -> RFC3339 of last execute
	fired     map[string]string // name -> date fired (persisted)
}

func NewService(configPath, tokensPath, statePath string) (*Service, error) {
	s := &Service{
		ConfigPath: configPath,
		TokensPath: tokensPath,
		StatePath:  statePath,
		mu:         make(chan struct{}, 1),
		lastFired:  map[string]string{},
	}
	if err := s.loadConfig(); err != nil {
		return nil, err
	}
	if err := s.loadState(); err != nil {
		return nil, err
	}
	tokens := map[string]string{}
	if raw, err := readJSON(s.TokensPath, &tokens); err != nil {
		return nil, errors.New("tokens.json: " + err.Error())
	} else if raw {
		s.sdm = &SDM{
			ProjectID:    s.cfg.ProjectID,
			ClientID:     s.cfg.ClientID,
			ClientSecret: s.cfg.ClientSecret,
			RefreshToken: tokens["refresh_token"],
			OnRefreshToken: func(tok string) {
				tokens["refresh_token"] = tok
				writeJSONAtomic(s.TokensPath, tokens, 0o600)
			},
		}
	}
	return s, nil
}

func (s *Service) lock() func() {
	s.mu <- struct{}{}
	return func() { <-s.mu }
}

// --- persistence -----------------------------------------------------------

func (s *Service) saveConfig() error {
	return writeJSONAtomic(s.ConfigPath, s.cfg)
}

func (s *Service) saveState() error {
	return writeJSONAtomic(s.StatePath, map[string]any{"fired": s.fired})
}

// --- thermostat ------------------------------------------------------------

func (s *Service) refreshStatus() map[string]any {
	unlock := s.lock()
	defer unlock()
	if s.sdm == nil {
		s.lastErr = "no tokens.json: run nest_auth.py and place the refresh token"
		return nil
	}
	device, err := s.deviceName()
	if err != nil {
		s.lastErr = err.Error()
		return nil
	}
	dev, err := s.sdm.GetDevice(device)
	if err != nil {
		s.lastErr = err.Error()
		if se, ok := err.(*sdmError); ok && (se.status == 401 || strings.Contains(se.msg, "invalid_grant")) {
			s.lastErr = "Google rejected the refresh token (invalid_grant): re-run nest_auth.py and update tokens.json"
		}
		return nil
	}
	s.snapshot = Snapshot(dev)
	s.lastErr = ""
	return s.snapshot
}

func (s *Service) deviceName() (string, error) {
	if s.device != "" {
		return s.device, nil
	}
	name, err := s.sdm.FindThermostat(s.cfg.Device)
	if err != nil {
		return "", err
	}
	s.device = name
	return name, nil
}

func (s *Service) isAway() bool {
	unlock := s.lock()
	defer unlock()
	if s.snapshot == nil {
		return false
	}
	away, _ := s.snapshot["away"].(string)
	return away == "AWAY"
}

// applyEntry executes one schedule entry against the thermostat. Mode first:
// the API refuses a setpoint while off or in eco.
func (s *Service) applyEntry(e *Entry) error {
	device, err := s.deviceName()
	if err != nil {
		return err
	}
	type cmd struct {
		name   string
		params map[string]any
	}
	var cmds []cmd
	switch e.Mode {
	case "eco":
		cmds = append(cmds, cmd{"ThermostatEco.SetMode", map[string]any{"mode": "MANUAL_ECO"}})
	case "off":
		cmds = append(cmds, cmd{"ThermostatMode.SetMode", map[string]any{"mode": "OFF"}})
	default:
		gmode := map[string]string{"heat": "HEAT", "cool": "COOL", "heatcool": "HEATCOOL"}[e.Mode]
		cmds = append(cmds, cmd{"ThermostatMode.SetMode", map[string]any{"mode": gmode}})
		cmds = append(cmds, cmd{"ThermostatEco.SetMode", map[string]any{"mode": "OFF"}})
		if e.Mode == "heat" || e.Mode == "heatcool" {
			cmds = append(cmds, cmd{"ThermostatTemperatureSetpoint.SetHeat",
				map[string]any{"heatCelsius": *e.Setpoint}})
		}
		if e.Mode == "cool" || e.Mode == "heatcool" {
			cmds = append(cmds, cmd{"ThermostatTemperatureSetpoint.SetCool",
				map[string]any{"coolCelsius": *e.CoolSetpoint}})
		}
	}
	for _, c := range cmds {
		if err := s.sdm.Execute(device, c.name, c.params); err != nil {
			return err
		}
	}
	unlock := s.lock()
	s.lastFired[e.Name] = time.Now().UTC().Format(time.RFC3339)
	unlock()
	return nil
}

// tick is one scheduler pass; returns the names fired.
func (s *Service) tick(now time.Time) []string {
	if s.snapshot == nil {
		s.refreshStatus()
	}
	unlock := s.lock()
	firedCopy := map[string]string{}
	for k, v := range s.fired {
		firedCopy[k] = v
	}
	unlock()
	due := dueEntries(s.cfg, now, firedCopy, catchupWindow, s.isAway())
	var fired []string
	for _, d := range due {
		if err := s.applyEntry(d.Entry); err != nil {
			unlock := s.lock()
			s.lastErr = err.Error()
			unlock()
			continue
		}
		unlock := s.lock()
		s.fired[d.Entry.Name] = now.In(s.cfg.loc).Format("2006-01-02")
		unlock()
		fired = append(fired, d.Entry.Name)
	}
	if len(fired) > 0 {
		s.saveState()
		s.refreshStatus()
	}
	return fired
}

// --- REST API ----------------------------------------------------------------

func (s *Service) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /schedules", s.handleList)
	mux.HandleFunc("POST /schedules", s.handleCreate)
	mux.HandleFunc("PUT /schedules/{name}", s.handleUpdate)
	mux.HandleFunc("DELETE /schedules/{name}", s.handleDelete)
	return mux
}

func (s *Service) handler() http.Handler {
	h := s.routes()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.APIToken != "" {
			if r.Header.Get("Authorization") != "Bearer "+s.cfg.APIToken {
				writeJSON(w, 401, map[string]any{"ok": false, "error": "unauthorized"})
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	snap := s.refreshStatus()
	unlock := s.lock()
	defer unlock()
	writeJSON(w, 200, map[string]any{
		"ok":         true,
		"device":     s.device,
		"lastError":  s.lastErr,
		"lastFired":  s.lastFired,
		"thermostat": snap,
	})
}

func (s *Service) handleList(w http.ResponseWriter, r *http.Request) {
	unlock := s.lock()
	defer unlock()
	writeJSON(w, 200, map[string]any{"ok": true, "schedules": s.cfg.Schedules})
}

func (s *Service) handleCreate(w http.ResponseWriter, r *http.Request) {
	var e Entry
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "invalid JSON: " + err.Error()})
		return
	}
	unlock := s.lock()
	defer unlock()
	names := map[string]bool{}
	for _, x := range s.cfg.Schedules {
		names[x.Name] = true
	}
	if err := validateEntry(&e, names); err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if e.Enabled == nil {
		t := true
		e.Enabled = &t
	}
	if e.IgnoreWhenAway == nil {
		t := true
		e.IgnoreWhenAway = &t
	}
	s.cfg.Schedules = append(s.cfg.Schedules, e)
	sortSchedules(s.cfg.Schedules)
	s.saveConfig()
	writeJSON(w, 201, map[string]any{"ok": true, "schedule": e})
}

func (s *Service) handleUpdate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var e Entry
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "invalid JSON: " + err.Error()})
		return
	}
	unlock := s.lock()
	defer unlock()
	idx := -1
	for i := range s.cfg.Schedules {
		if s.cfg.Schedules[i].Name == name {
			idx = i
		}
	}
	if idx < 0 {
		writeJSON(w, 404, map[string]any{"ok": false, "error": "no schedule named " + name})
		return
	}
	old := s.cfg.Schedules[idx]
	// The path name is the entry being replaced; the body's name may differ
	// (rename). It must not collide with another existing entry.
	names := map[string]bool{}
	for _, x := range s.cfg.Schedules {
		if x.Name != name {
			names[x.Name] = true
		}
	}
	if e.Name == "" {
		e.Name = name
	}
	if err := validateEntry(&e, names); err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if e.Enabled == nil {
		e.Enabled = old.Enabled
	}
	if e.IgnoreWhenAway == nil {
		e.IgnoreWhenAway = old.IgnoreWhenAway
	}
	s.cfg.Schedules[idx] = e
	if e.Name != name { // renamed: carry the fired-state over
		if d, ok := s.fired[name]; ok {
			s.fired[e.Name] = d
			delete(s.fired, name)
		}
		if t, ok := s.lastFired[name]; ok {
			s.lastFired[e.Name] = t
			delete(s.lastFired, name)
		}
		s.saveState()
	}
	s.saveConfig()
	writeJSON(w, 200, map[string]any{"ok": true, "schedule": e})
}

func (s *Service) handleDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	unlock := s.lock()
	defer unlock()
	kept := s.cfg.Schedules[:0]
	found := false
	for _, x := range s.cfg.Schedules {
		if x.Name == name {
			found = true
			continue
		}
		kept = append(kept, x)
	}
	if !found {
		writeJSON(w, 404, map[string]any{"ok": false, "error": "no schedule named " + name})
		return
	}
	s.cfg.Schedules = kept
	delete(s.fired, name)
	s.saveConfig()
	s.saveState()
	writeJSON(w, 200, map[string]any{"ok": true})
}

func sortSchedules(list []Entry) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].Name < list[j-1].Name; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}

func writeJSON(w http.ResponseWriter, code int, obj any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(obj)
}
