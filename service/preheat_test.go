package main

import (
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func fixedLead(d time.Duration) func(*Entry) time.Duration {
	return func(*Entry) time.Duration { return d }
}

func preheatConfig(when string, days ...string) *Config {
	c := testConfig()
	on := true
	c.Schedules[0].Preheat = &on
	c.Schedules[0].Time = when
	c.Schedules[0].Days = days
	return c
}

func TestPreheatStartsEarlyOnce(t *testing.T) {
	c := preheatConfig("06:30", "mon")
	lead := fixedLead(2 * time.Hour)
	if got := dueEntries(c, at(4, 29), nil, catchupWindow, false, lead); len(got) != 0 {
		t.Fatalf("too early: %v", got)
	}
	got := dueEntries(c, at(4, 30), nil, catchupWindow, false, lead)
	if len(got) != 1 || !got[0].FireAt.Equal(at(6, 30)) {
		t.Fatalf("want morning for 06:30, got %v", got)
	}
	fired := map[string]string{"morning": got[0].Date}
	if got := dueEntries(c, at(6, 30), fired, catchupWindow, false, lead); len(got) != 0 {
		t.Fatalf("fired again at its time: %v", got)
	}
	if got := dueEntries(c, at(5, 0), nil, catchupWindow, true, lead); len(got) != 0 {
		t.Fatalf("preheated while away: %v", got)
	}
	if got := dueEntries(testConfig(), at(5, 0), nil, catchupWindow, false, lead); len(got) != 0 {
		t.Fatalf("early without preheat: %v", got)
	}
}

func TestPreheatAcrossMidnight(t *testing.T) {
	c := preheatConfig("00:30", "tue")
	got := dueEntries(c, at(23, 0), nil, catchupWindow, false, fixedLead(2*time.Hour))
	if len(got) != 1 || got[0].Date != "2026-01-13" {
		t.Fatalf("want one for the 13th, got %v", got)
	}
	fired := map[string]string{"morning": got[0].Date}
	if got := dueEntries(c, at(24, 30), fired, catchupWindow, false, fixedLead(0)); len(got) != 0 {
		t.Fatalf("fired again after midnight: %v", got)
	}
}

func TestPreheatWaitsForTheEntryBefore(t *testing.T) {
	c := preheatConfig("06:30", "mon")
	c.Schedules = append(c.Schedules, Entry{Name: "night", Days: []string{"mon"}, Time: "05:00",
		Mode: "heat", Setpoint: ptr(16)})
	lead := fixedLead(3 * time.Hour)
	if got := dueEntries(c, at(4, 0), nil, catchupWindow, false, lead); len(got) != 0 {
		t.Fatalf("started before the entry ahead of it: %v", got)
	}
	got := dueEntries(c, at(5, 0), nil, catchupWindow, false, lead)
	if len(got) != 2 || got[0].Entry.Name != "night" || got[1].Entry.Name != "morning" {
		t.Fatalf("want [night morning], got %v", got)
	}
}

func TestPreheatNeedsHeat(t *testing.T) {
	on := true
	e := Entry{Name: "x", Days: []string{"mon"}, Time: "06:00", Mode: "eco", Preheat: &on}
	if validateEntry(&e, nil) == nil {
		t.Fatal("preheat accepted for eco")
	}
}

func TestRecorder(t *testing.T) {
	heat := func(ambient float64) reading {
		return reading{ambient: ambient, target: 20, wants: true, heating: true}
	}
	var rec recorder
	var run *Run
	for m := 0; m <= 60 && run == nil; m++ { // 3 °C an hour
		run = rec.observe(at(6, m), heat(17+float64(m)/20), ptr(5))
	}
	if run == nil || !run.Reached || run.Minutes != 56 || run.From != 17 || *run.Outside != 5 {
		t.Fatalf("reached: got %+v", run)
	}

	rec, run = recorder{}, nil
	for m := 0; m <= 30; m++ {
		rec.observe(at(6, m), heat(17+float64(m)/20), nil)
	}
	run = rec.observe(at(6, 31), reading{ambient: 18.6}, nil) // eco
	if run == nil || run.Reached || run.Minutes != 30 || run.To != 18.5 {
		t.Fatalf("cut short: got %+v", run)
	}

	rec = recorder{}
	rec.observe(at(6, 0), heat(17), nil)
	if run := rec.observe(at(7, 0), heat(19.9), nil); run != nil {
		t.Fatalf("recorded across a gap: %+v", run)
	}
	rec = recorder{}
	rec.observe(at(6, 0), heat(19.5), nil)
	if rec.run != nil {
		t.Fatal("recorded topping up")
	}
}

func TestLearn(t *testing.T) {
	if m := learn(nil); m != startModel {
		t.Fatalf("no runs: got %+v", m)
	}
	// A house that takes 50 min/°C at 10 °C outside, and 2 more for each degree colder.
	truth := model{at10: 50, perDegree: 2}
	var runs []Run
	for i := 0; i < 20; i++ {
		out := float64(i%12) - 1
		runs = append(runs, Run{From: 17, To: 20, Target: 20, Outside: ptr(out),
			Minutes: 3 * truth.minutesPerDegree(out)})
	}
	for _, out := range []float64{-5, 0, 10} {
		got, want := learn(runs).lead(17, 20, out).Minutes(), 3*truth.minutesPerDegree(out)
		if math.Abs(got-want) > 10 {
			t.Errorf("%v °C outside: want about %.0f min, got %.0f", out, want, got)
		}
	}
	if runs[0].Outside = nil; learn(runs[:1]) != startModel {
		t.Error("learnt from a run without outside temperature")
	}
}

func TestLeadLimits(t *testing.T) {
	if d := startModel.lead(20.5, 20, 5); d != 0 {
		t.Errorf("warm already: %v", d)
	}
	if d := startModel.lead(5, 21, -10); d != maxPreheat {
		t.Errorf("no limit: %v", d)
	}
}

func TestServiceRecordsAndPreheats(t *testing.T) {
	weather := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"current":{"temperature_2m":4.5}}`))
	}))
	defer weather.Close()
	fake := newFakeSDM(t)
	svc, api := newTestService(t, fake)
	svc.weatherURL = weather.URL
	c := preheatConfig("06:30", "mon")
	svc.cfg.Schedules, svc.cfg.loc = c.Schedules, c.loc
	snap := func(ambient, target float64) {
		svc.snapshotAt, svc.attemptAt = svc.snapshotAt.Add(time.Second), time.Now()
		svc.snapshot = map[string]any{"ambientCelsius": ambient, "heatCelsius": target, "online": true,
			"mode": "HEAT", "eco": false, "hvacStatus": "HEATING"}
	}

	snap(17, 16)
	if got := svc.tick(at(2, 0)); len(got) != 0 { // 3 °C at 57 min each: starts at 03:39
		t.Fatalf("too early: %v", got)
	}
	if got := svc.tick(at(3, 40)); len(got) != 1 || svc.fired["morning"] != "2026-01-12" {
		t.Fatalf("didn't preheat: %v %v", got, svc.fired)
	}

	for m := 0; m <= 60; m++ {
		snap(17+float64(m)/20, 20)
		svc.record(at(4, m))
	}
	if len(svc.runs) != 1 || *svc.runs[0].Outside != 4.5 {
		t.Fatalf("want one run, got %+v", svc.runs)
	}
	if _, err := os.Stat(svc.heatingPath()); err != nil {
		t.Fatal(err)
	}
	svc.runs = nil
	if svc.loadRuns(); len(svc.runs) != 1 {
		t.Fatal("run not loaded back")
	}
	code, body := doReq(t, "GET", api.URL+"/heating", "tok123", nil)
	if code != 200 || len(body["runs"].([]any)) != 1 || len(body["next"].([]any)) != 1 {
		t.Fatalf("GET /heating: %d %v", code, body)
	}
}

func TestUpdateKeepsPreheat(t *testing.T) {
	svc, api := newTestService(t, newFakeSDM(t))
	c := preheatConfig("06:30", "mon")
	svc.cfg.Schedules = c.Schedules
	body := map[string]any{"days": []string{"mon"}, "time": "07:00", "mode": "heat", "setpoint": 19}
	if code, out := doReq(t, "PUT", api.URL+"/schedules/morning", "tok123", body); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if !svc.cfg.Schedules[0].preheat() {
		t.Fatal("an app that doesn't know preheat switched it off")
	}
	body["preheat"] = false
	doReq(t, "PUT", api.URL+"/schedules/morning", "tok123", body)
	if svc.cfg.Schedules[0].preheat() {
		t.Fatal("couldn't switch it off")
	}
}
