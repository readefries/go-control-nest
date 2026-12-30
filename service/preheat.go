package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"path/filepath"
	"time"
)

// Preheating: an entry with "preheat" is due when the room should be warm, not when the heating
// should start. The service records how long the room takes to warm up, and starts that much early.

const (
	maxPreheat = 5 * time.Hour // never start earlier than this
	nearTarget = 0.2           // °C below the setpoint that counts as warm

	minRunRise  = 1.0              // °C still to go for heating to be worth recording
	minRunTime  = 15 * time.Minute // shorter says little
	maxRunTime  = 8 * time.Hour
	maxRunGap   = 10 * time.Minute // without a reading; longer and the run is dropped
	maxRuns     = 60               // older ones are forgotten, so a change to the house is learnt
	outsideEach = 30 * time.Minute
	outsideWait = 5 * time.Minute // after a failure
	outsideOld  = 3 * time.Hour   // too old to use
	outsideElse = 5.0             // °C assumed when unknown: on the cold side, so on the early side
)

// Run is one time the room was heated.
type Run struct {
	Start   time.Time `json:"start"`
	From    float64   `json:"from"` // room temperature, °C
	To      float64   `json:"to"`
	Target  float64   `json:"target"`
	Outside *float64  `json:"outside"` // °C at the start, nil when unknown
	Minutes float64   `json:"minutes"`
	Reached bool      `json:"reached"` // false: cut short, for example by the next schedule
}

// reading is what the thermostat says, as far as preheating cares.
type reading struct {
	ambient float64
	target  float64
	wants   bool // it is set to heat to target
	heating bool // it is heating now
}

// readingOf returns false when the snapshot has no usable room temperature.
func readingOf(snap map[string]any) (reading, bool) {
	ambient, ok := snap["ambientCelsius"].(float64)
	online, _ := snap["online"].(bool)
	if !ok || !online {
		return reading{}, false
	}
	r := reading{ambient: ambient}
	target, hasTarget := snap["heatCelsius"].(float64)
	eco, _ := snap["eco"].(bool)
	mode, _ := snap["mode"].(string)
	r.wants = hasTarget && !eco && (mode == "HEAT" || mode == "HEATCOOL")
	r.target = target
	r.heating = snap["hvacStatus"] == "HEATING"
	return r, true
}

// recorder turns readings into runs.
type recorder struct {
	run  *Run
	last time.Time
}

// observe takes the next reading, and returns a run when one just ended.
func (rec *recorder) observe(now time.Time, r reading, outside *float64) *Run {
	var done *Run
	if rec.run != nil && now.Sub(rec.last) > maxRunGap {
		rec.run = nil
	}
	if run := rec.run; run != nil {
		if !r.wants || math.Abs(r.target-run.Target) > 0.05 {
			// Cut short. The previous reading is the last one that belongs to it.
			done, rec.run = run, nil
		} else {
			run.To = r.ambient
			run.Minutes = now.Sub(run.Start).Minutes()
			run.Reached = r.ambient >= run.Target-nearTarget
			if run.Reached || now.Sub(run.Start) >= maxRunTime {
				done, rec.run = run, nil
			}
		}
	}
	if rec.run == nil && r.wants && r.heating && r.target-r.ambient >= minRunRise {
		rec.run = &Run{Start: now, From: r.ambient, To: r.ambient, Target: r.target, Outside: outside}
	}
	rec.last = now
	if done != nil && done.Minutes < minRunTime.Minutes() {
		return nil
	}
	return done
}

// model says how many minutes one degree takes: at10 when it is 10 °C outside, and perDegree
// more for every degree colder.
type model struct {
	at10      float64
	perDegree float64
}

// The starting point, for when there are few runs yet. It is a guess from a house's gas use:
// mornings took around 110 minutes at 10 °C outside and 240 at 4 °C, for roughly 3 °C.
var startModel = model{at10: 35, perDegree: 4}

const (
	at10Spread      = 15.0 // how far off the starting point may well be
	perDegreeSpread = 2.0
	runSpread       = 8.0 // how much runs differ among themselves, in minutes per degree
)

// learn fits the model to the runs by least squares, held to the starting point in proportion
// to how little the runs say.
func learn(runs []Run) model {
	// Solve for the difference from startModel: [a b; b c] · [x y] = [p q].
	a, b, c := 1/(at10Spread*at10Spread), 0.0, 1/(perDegreeSpread*perDegreeSpread)
	p, q := 0.0, 0.0
	for _, r := range runs {
		if r.Outside == nil {
			continue
		}
		// A run that was cut short still shows how fast the room warmed up.
		rise := math.Max(r.To-r.From, 0.5)
		colder := 10 - *r.Outside
		diff := r.Minutes/rise - (startModel.at10 + startModel.perDegree*colder)
		w := rise / 3 / (runSpread * runSpread) // a bigger rise tells more
		a += w
		b += w * colder
		c += w * colder * colder
		p += w * diff
		q += w * diff * colder
	}
	det := a*c - b*b
	m := model{
		at10:      startModel.at10 + (p*c-q*b)/det,
		perDegree: startModel.perDegree + (q*a-p*b)/det,
	}
	m.perDegree = math.Max(m.perDegree, 0) // colder never means faster
	return m
}

func (m model) minutesPerDegree(outside float64) float64 {
	return math.Min(math.Max(m.at10+m.perDegree*(10-outside), 10), 150)
}

// lead is how long heating from ambient to target takes, at most maxPreheat.
func (m model) lead(ambient, target, outside float64) time.Duration {
	rise := target - ambient
	if rise <= nearTarget {
		return 0
	}
	d := time.Duration(rise * m.minutesPerDegree(outside) * float64(time.Minute))
	return min(d, maxPreheat)
}

// --- service -----------------------------------------------------------------

func (s *Service) heatingPath() string {
	return filepath.Join(filepath.Dir(s.StatePath), "heating.json")
}

// loadRuns never fails: without history, preheating goes by the starting point.
func (s *Service) loadRuns() {
	var file struct {
		Runs []Run `json:"runs"`
	}
	if _, err := readJSON(s.heatingPath(), &file); err != nil {
		log.Printf("heating history ignored: %v", err)
		return
	}
	s.runs = file.Runs
}

// record looks at the snapshot if it is a new one. Call it after refreshStatus.
func (s *Service) record(now time.Time) {
	unlock := s.lock()
	defer unlock()
	if s.snapshot == nil || s.snapshotAt.Equal(s.recordedAt) {
		return
	}
	s.recordedAt = s.snapshotAt
	r, ok := readingOf(s.snapshot)
	if !ok {
		return
	}
	run := s.recorder.observe(now, r, s.outsideNow())
	if run == nil {
		return
	}
	s.runs = append(s.runs, *run)
	if len(s.runs) > maxRuns {
		s.runs = s.runs[len(s.runs)-maxRuns:]
	}
	log.Printf("heated from %.1f to %.1f of %.1f °C in %.0f min", run.From, run.To, run.Target, run.Minutes)
	if err := writeJSONAtomic(s.heatingPath(), map[string]any{"runs": s.runs}); err != nil {
		log.Printf("heating history not saved: %v", err)
	}
}

// outsideNow returns nil when unknown. The caller holds the lock.
func (s *Service) outsideNow() *float64 {
	if s.outside == nil || time.Since(s.outsideAt) > outsideOld {
		return nil
	}
	v := *s.outside
	return &v
}

// refreshOutside asks Open-Meteo for the temperature outside, now and then.
func (s *Service) refreshOutside() {
	unlock := s.lock()
	skip := s.weatherURL == "" || time.Now().Before(s.outsideNext)
	url := fmt.Sprintf("%s?latitude=%.2f&longitude=%.2f&current=temperature_2m",
		s.weatherURL, s.cfg.Latitude, s.cfg.Longitude)
	unlock()
	if skip {
		return
	}
	temp, err := fetchOutside(url) // without the lock: it may take a while
	unlock = s.lock()
	defer unlock()
	if err != nil {
		log.Printf("outside temperature: %v", err)
		s.outsideNext = time.Now().Add(outsideWait)
		return
	}
	s.outside, s.outsideAt = &temp, time.Now()
	s.outsideNext = s.outsideAt.Add(outsideEach)
}

func fetchOutside(url string) (float64, error) {
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(url)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var body struct {
		Current struct {
			Temperature *float64 `json:"temperature_2m"`
		} `json:"current"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, err
	}
	if body.Current.Temperature == nil {
		return 0, fmt.Errorf("no temperature in the answer")
	}
	return *body.Current.Temperature, nil
}

// leadFunc returns how early an entry should start, going by the room as it is now. The caller
// holds the lock; the function it gets doesn't need it.
func (s *Service) leadFunc() func(*Entry) time.Duration {
	r, ok := readingOf(s.snapshot)
	if !ok {
		return func(*Entry) time.Duration { return 0 }
	}
	outside := outsideElse
	if o := s.outsideNow(); o != nil {
		outside = *o
	}
	m := learn(s.runs)
	return func(e *Entry) time.Duration {
		if e.Setpoint == nil {
			return 0
		}
		return m.lead(r.ambient, *e.Setpoint, outside)
	}
}

// handleHeating shows what was learnt, and when each preheated entry would start if the room
// stayed as it is now.
func (s *Service) handleHeating(w http.ResponseWriter, r *http.Request) {
	unlock := s.lock()
	defer unlock()
	m := learn(s.runs)
	outside := s.outsideNow()
	at := outsideElse
	if outside != nil {
		at = *outside
	}
	lead := s.leadFunc()
	next := []map[string]any{}
	now := time.Now().In(s.cfg.loc)
	for i := range s.cfg.Schedules {
		e := &s.cfg.Schedules[i]
		if !e.enabled() || !e.preheat() {
			continue
		}
		for d := 0; d <= 7; d++ {
			warmAt, ok := e.fireTime(now.AddDate(0, 0, d), s.cfg)
			if !ok || warmAt.Before(now) {
				continue
			}
			next = append(next, map[string]any{"name": e.Name, "warmAt": warmAt.Format(time.RFC3339),
				"startAt": e.startTime(warmAt, s.cfg, lead).Format(time.RFC3339)})
			break
		}
	}
	runs := s.runs
	if runs == nil {
		runs = []Run{}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "outsideCelsius": outside,
		"minutesPerDegree": math.Round(m.minutesPerDegree(at)*10) / 10, "next": next, "runs": runs})
}
