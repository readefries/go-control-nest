package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestStatusHasWhatTheAppShows(t *testing.T) {
	_, api := newTestService(t, newFakeSDM(t))
	_, body := doReq(t, "GET", api.URL+"/status", "tok123", nil)
	thermo := body["thermostat"].(map[string]any)
	for key, want := range map[string]any{"name": "Living room", "room": "Downstairs", "online": true,
		"eco": false, "ecoAvailable": true, "ecoHeatCelsius": 16.5, "heatCelsius": 19.5, "hvacStatus": "HEATING"} {
		if thermo[key] != want {
			t.Errorf("%s: want %v got %v", key, want, thermo[key])
		}
	}
	if got := fmt.Sprint(thermo["availableModes"]); got != "[HEAT OFF]" {
		t.Errorf("availableModes: %s", got)
	}
	if at, err := time.Parse(time.RFC3339, body["updated"].(string)); err != nil || time.Since(at) > time.Minute {
		t.Errorf("updated: %v", body["updated"])
	}
}

func TestStatusIsShared(t *testing.T) {
	fake := newFakeSDM(t)
	svc, api := newTestService(t, fake)
	for i := 0; i < 3; i++ {
		doReq(t, "GET", api.URL+"/status", "tok123", nil)
	}
	if fake.gets != 1 {
		t.Fatalf("want one request to Google, got %d", fake.gets)
	}
	// The scheduler leaves it alone too while it's recent, and refreshes it when it isn't.
	svc.tick(at(3, 0))
	if fake.gets != 1 {
		t.Fatalf("tick asked again right away (%d)", fake.gets)
	}
	svc.attemptAt = time.Now().Add(-2 * pollInterval)
	svc.tick(at(3, 0))
	if fake.gets != 2 {
		t.Fatalf("tick didn't refresh an old snapshot (%d)", fake.gets)
	}
}

func TestStatusKeepsTheLastSnapshot(t *testing.T) {
	fake := newFakeSDM(t)
	svc, api := newTestService(t, fake)
	doReq(t, "GET", api.URL+"/status", "tok123", nil)
	fake.broken = true
	svc.attemptAt = time.Time{}
	_, body := doReq(t, "GET", api.URL+"/status", "tok123", nil)
	if body["lastError"] == "" || body["thermostat"] == nil {
		t.Fatalf("want an error next to the old snapshot, got %v", body)
	}
}

func TestCommands(t *testing.T) {
	fake := newFakeSDM(t)
	_, api := newTestService(t, fake)
	doReq(t, "GET", api.URL+"/status", "tok123", nil)
	for _, body := range []map[string]any{{"setpoint": 20.5}, {"mode": "off"}, {"eco": true}, {"eco": false}} {
		if code, out := doReq(t, "POST", api.URL+"/thermostat", "tok123", body); code != 200 || out["ok"] != true {
			t.Fatalf("%v: got %d %v", body, code, out)
		}
	}
	var got []string
	for i := range fake.executed {
		got = append(got, strings.TrimPrefix(fake.executed[i], "sdm.devices.commands.")+fake.params[i])
	}
	want := []string{`ThermostatTemperatureSetpoint.SetHeat{"heatCelsius":20.5}`, `ThermostatMode.SetMode{"mode":"OFF"}`,
		`ThermostatEco.SetMode{"mode":"MANUAL_ECO"}`, `ThermostatEco.SetMode{"mode":"OFF"}`}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("want %v got %v", want, got)
	}
	// A command makes the next look a new one.
	gets := fake.gets
	doReq(t, "GET", api.URL+"/status", "tok123", nil)
	if fake.gets != gets+1 {
		t.Fatal("status after a command came from before it")
	}
}

func TestCommandsRefused(t *testing.T) {
	fake := newFakeSDM(t)
	_, api := newTestService(t, fake)
	for _, body := range []map[string]any{{}, {"setpoint": 5}, {"setpoint": 40}, {"mode": "warm"},
		{"setpoint": 20, "eco": true}, {"temperature": 20}, {"setpoint": "20"}} {
		if code, _ := doReq(t, "POST", api.URL+"/thermostat", "tok123", body); code != 400 {
			t.Errorf("%v: want 400 got %d", body, code)
		}
	}
	if code, _ := doReq(t, "POST", api.URL+"/thermostat", "", map[string]any{"eco": true}); code != 401 {
		t.Errorf("no token: want 401 got %d", code)
	}
	if len(fake.executed) != 0 {
		t.Errorf("reached the thermostat: %v", fake.executed)
	}
	fake.refuse = true
	code, body := doReq(t, "POST", api.URL+"/thermostat", "tok123", map[string]any{"setpoint": 20})
	if msg, _ := body["error"].(string); code != 502 || !strings.Contains(msg, "not allowed in current") {
		t.Errorf("want Google's reason with a 502, got %d %v", code, body)
	}
}
