package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	pollInterval = time.Minute     // keeps the snapshot, and so home/away, current
	statusMaxAge = 3 * time.Second // clients asking at the same moment share one request
)

var errNoTokens = errors.New("no tokens.json: run nest_auth.py and place the refresh token")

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

	snapshot   map[string]any // the last one Google gave, kept when a refresh fails
	snapshotAt time.Time
	attemptAt  time.Time // last time Google was asked, or zero to ask again right away
	lastFired map[string]string // name -> RFC3339 of last execute
	failed    map[string]string // name -> why it failed, until it works or is changed
	fired     map[string]string // name -> date fired (persisted)

	// Preheating, see preheat.go.
	runs        []Run // persisted
	recorder    recorder
	recordedAt  time.Time // snapshotAt of the last snapshot recorded
	weatherURL  string    // empty: don't ask
	outside     *float64
	outsideAt   time.Time
	outsideNext time.Time // when to ask again
}

func NewService(configPath, tokensPath, statePath string) (*Service, error) {
	s := &Service{
		ConfigPath: configPath,
		TokensPath: tokensPath,
		StatePath:  statePath,
		mu:         make(chan struct{}, 1),
		lastFired:  map[string]string{},
		failed:     map[string]string{},
	}
	if err := s.loadConfig(); err != nil {
		return nil, err
	}
	if err := s.loadState(); err != nil {
		return nil, err
	}
	s.loadRuns()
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

// refreshStatus asks Google for the thermostat, unless it did less than maxAge ago.
func (s *Service) refreshStatus(maxAge time.Duration) {
	unlock := s.lock()
	defer unlock()
	if time.Since(s.attemptAt) < maxAge {
		return
	}
	s.attemptAt = time.Now()
	if s.sdm == nil {
		s.lastErr = errNoTokens.Error()
		return
	}
	device, err := s.deviceName()
	if err != nil {
		s.lastErr = err.Error()
		return
	}
	dev, err := s.sdm.GetDevice(device)
	if err != nil {
		s.lastErr = err.Error()
		if se, ok := err.(*sdmError); ok && (se.status == 401 || strings.Contains(se.msg, "invalid_grant")) {
			s.lastErr = "Google rejected the refresh token (invalid_grant): re-run nest_auth.py and update tokens.json"
		}
		return
	}
	s.snapshot = Snapshot(dev)
	s.snapshotAt = time.Now()
	s.lastErr = ""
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

var googleModes = map[string]string{"heat": "HEAT", "cool": "COOL", "heatcool": "HEATCOOL", "off": "OFF"}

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
	// Google refuses to switch eco off when it is off already, so look first. That also lets a
	// next try get past it when the setpoint after it was refused.
	dev, err := s.sdm.GetDevice(device)
	if err != nil {
		return err
	}
	eco, _ := Snapshot(dev)["eco"].(bool)
	var cmds []cmd
	switch e.Mode {
	case "eco":
		if !eco {
			cmds = append(cmds, cmd{"ThermostatEco.SetMode", map[string]any{"mode": "MANUAL_ECO"}})
		}
	case "off":
		cmds = append(cmds, cmd{"ThermostatMode.SetMode", map[string]any{"mode": "OFF"}})
	default:
		cmds = append(cmds, cmd{"ThermostatMode.SetMode", map[string]any{"mode": googleModes[e.Mode]}})
		if eco {
			cmds = append(cmds, cmd{"ThermostatEco.SetMode", map[string]any{"mode": "OFF"}})
		}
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
			return fmt.Errorf("%s: %w", c.name, err)
		}
	}
	unlock := s.lock()
	s.lastFired[e.Name] = time.Now().UTC().Format(time.RFC3339)
	unlock()
	return nil
}

// tick is one scheduler pass; returns the names fired.
func (s *Service) tick(now time.Time) []string {
	s.refreshStatus(pollInterval)
	s.refreshOutside()
	s.record(now)
	unlock := s.lock()
	lead := s.leadFunc()
	firedCopy := map[string]string{}
	for k, v := range s.fired {
		firedCopy[k] = v
	}
	unlock()
	due := dueEntries(s.cfg, now, firedCopy, catchupWindow, s.isAway(), lead)
	var fired []string
	for _, d := range due {
		if err := s.applyEntry(d.Entry); err != nil {
			log.Printf("schedule %s failed: %v", d.Entry.Name, err)
			unlock := s.lock()
			s.failed[d.Entry.Name] = err.Error()
			unlock()
			continue
		}
		unlock := s.lock()
		delete(s.failed, d.Entry.Name)
		s.fired[d.Entry.Name] = d.Date
		unlock()
		if early := d.FireAt.Sub(now); early > 0 {
			log.Printf("schedule %s started %.0f min early to preheat", d.Entry.Name, early.Minutes())
		}
		fired = append(fired, d.Entry.Name)
	}
	if len(fired) > 0 {
		s.saveState()
		s.refreshStatus(0)
	}
	return fired
}

// --- REST API ----------------------------------------------------------------

func (s *Service) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /heating", s.handleHeating)
	mux.HandleFunc("POST /thermostat", s.handleCommand)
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
	s.refreshStatus(statusMaxAge)
	unlock := s.lock()
	defer unlock()
	var updated any
	if !s.snapshotAt.IsZero() {
		updated = s.snapshotAt.UTC().Format(time.RFC3339)
	}
	writeJSON(w, 200, map[string]any{
		"ok":         true,
		"device":     s.device,
		"lastError":  s.lastError(),
		"lastFired":  s.lastFired,
		"thermostat": s.snapshot,
		"updated":    updated,
	})
}

// lastError is what clients show: trouble reaching Google, or else the schedules that failed.
// The caller holds the lock.
func (s *Service) lastError() string {
	if s.lastErr != "" {
		return s.lastErr
	}
	var failed []string
	for name, reason := range s.failed {
		failed = append(failed, "schedule "+name+" failed: "+reason)
	}
	sort.Strings(failed)
	return strings.Join(failed, "; ")
}

// handleCommand changes one thing about the thermostat right now:
// {"setpoint": 20.5}, {"mode": "heat"} or {"eco": true}.
func (s *Service) handleCommand(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, msg string) {
		writeJSON(w, code, map[string]any{"ok": false, "error": msg})
	}
	var c struct {
		Setpoint *float64 `json:"setpoint"`
		Mode     *string  `json:"mode"`
		Eco      *bool    `json:"eco"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		fail(400, "invalid JSON: "+err.Error())
		return
	}
	var command string
	params := map[string]any{}
	given := 0
	if c.Setpoint != nil {
		given++
		if *c.Setpoint < setpointMin || *c.Setpoint > setpointMax {
			fail(400, fmt.Sprintf("setpoint must be %g..%g", setpointMin, setpointMax))
			return
		}
		command, params["heatCelsius"] = "ThermostatTemperatureSetpoint.SetHeat", *c.Setpoint
	}
	if c.Mode != nil {
		given++
		mode, ok := googleModes[*c.Mode]
		if !ok {
			fail(400, "mode must be heat, cool, heatcool or off")
			return
		}
		command, params["mode"] = "ThermostatMode.SetMode", mode
	}
	if c.Eco != nil {
		given++
		mode := "OFF"
		if *c.Eco {
			mode = "MANUAL_ECO"
		}
		command, params["mode"] = "ThermostatEco.SetMode", mode
	}
	if given != 1 {
		fail(400, "give exactly one of setpoint, mode and eco")
		return
	}
	if s.sdm == nil {
		fail(503, errNoTokens.Error())
		return
	}
	unlock := s.lock()
	device, err := s.deviceName()
	unlock()
	if err == nil {
		err = s.sdm.Execute(device, command, params)
	}
	unlock = s.lock()
	s.attemptAt = time.Time{} // whatever happened, the next look should be a new one
	unlock()
	if err != nil {
		log.Printf("%s failed: %v", command, err)
		fail(502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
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
	if e.Preheat == nil && e.Mode == "heat" { // clients that don't know it leave it out
		e.Preheat = old.Preheat
	}
	s.cfg.Schedules[idx] = e
	delete(s.failed, name)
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
	delete(s.failed, name)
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
