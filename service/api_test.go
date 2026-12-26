package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSDMServer answers the token and SDM endpoints and records executes.
type fakeSDMServer struct {
	*httptest.Server
	executed []string
	params   []string // of the same commands, as JSON
	gets     int      // requests for the device
	broken   bool     // answer those with a 503
	eco      bool     // as the thermostat has it; switching it to what it is already is refused
	refuse   bool     // refuse commands, as Google does for a setpoint while in eco
}

func newFakeSDM(t *testing.T) *fakeSDMServer {
	f := &fakeSDMServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"access_token": "at"})
	})
	mux.HandleFunc("/v1/enterprises/proj/devices", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"devices": []any{map[string]any{
			"name": "enterprises/proj/devices/abc",
			"traits": map[string]any{
				"sdm.devices.traits.ThermostatMode": map[string]any{"mode": "HEAT"},
			},
		}}})
	})
	mux.HandleFunc("/v1/enterprises/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":executeCommand") {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			ecoOn := body["params"].(map[string]any)["mode"] == "MANUAL_ECO"
			isEco := strings.HasSuffix(body["command"].(string), "ThermostatEco.SetMode")
			if f.refuse || isEco && ecoOn == f.eco {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":{"code":400,"message":"Command not allowed in current thermostat mode."}}`))
				return
			}
			if isEco {
				f.eco = ecoOn
			}
			f.executed = append(f.executed, body["command"].(string))
			params, _ := json.Marshal(body["params"])
			f.params = append(f.params, string(params))
			json.NewEncoder(w).Encode(map[string]any{"results": map[string]any{}})
			return
		}
		f.gets++
		if f.broken {
			w.WriteHeader(503)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"name":            "enterprises/proj/devices/abc",
			"parentRelations": []any{map[string]any{"displayName": "Downstairs"}},
			"traits": map[string]any{
				"sdm.devices.traits.Info":                        map[string]any{"customName": "Living room"},
				"sdm.devices.traits.Connectivity":                map[string]any{"status": "ONLINE"},
				"sdm.devices.traits.ThermostatMode":              map[string]any{"mode": "HEAT", "availableModes": []string{"HEAT", "OFF"}},
				"sdm.devices.traits.ThermostatEco":               map[string]any{"mode": map[bool]string{true: "MANUAL_ECO", false: "OFF"}[f.eco], "availableModes": []string{"OFF", "MANUAL_ECO"}, "heatCelsius": 16.5},
				"sdm.devices.traits.ThermostatTemperatureSetpoint": map[string]any{"heatCelsius": 19.5},
				"sdm.devices.traits.Temperature":                 map[string]any{"ambientTemperatureCelsius": 18.2},
				"sdm.devices.traits.ThermostatHvac":              map[string]any{"status": "HEATING"},
			},
		})
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func newTestService(t *testing.T, fake *fakeSDMServer) (*Service, *httptest.Server) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg := map[string]any{
		"timezone": "Europe/Amsterdam", "latitude": 52.0, "longitude": 4.3,
		"project_id": "proj", "client_id": "cid", "client_secret": "secret",
		"api_token": "tok123",
		"schedules": []any{map[string]any{
			"name": "morning", "days": []string{"mon"}, "time": "06:30",
			"mode": "heat", "setpoint": 20.0, "enabled": true,
		}},
	}
	raw, _ := json.Marshal(cfg)
	os.WriteFile(cfgPath, raw, 0o644)
	os.WriteFile(filepath.Join(dir, "tokens.json"),
		[]byte(`{"refresh_token":"rt"}`), 0o600)

	svc, err := NewService(cfgPath, filepath.Join(dir, "tokens.json"), filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc.sdm.TokenURL = fake.URL + "/token"
	svc.sdm.APIBase = fake.URL + "/v1/"

	api := httptest.NewServer(svc.handler())
	t.Cleanup(api.Close)
	return svc, api
}

func doReq(t *testing.T, method, url, token string, body any) (int, map[string]any) {
	var rdr *strings.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = strings.NewReader(string(b))
	} else {
		rdr = strings.NewReader("")
	}
	req, _ := http.NewRequest(method, url, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestAuthRequired(t *testing.T) {
	_, api := newTestService(t, newFakeSDM(t))
	if code, _ := doReq(t, "GET", api.URL+"/schedules", "", nil); code != 401 {
		t.Fatalf("no token: want 401 got %d", code)
	}
	if code, _ := doReq(t, "GET", api.URL+"/schedules", "wrong", nil); code != 401 {
		t.Fatalf("wrong token: want 401 got %d", code)
	}
}

func TestListSchedules(t *testing.T) {
	_, api := newTestService(t, newFakeSDM(t))
	code, body := doReq(t, "GET", api.URL+"/schedules", "tok123", nil)
	if code != 200 {
		t.Fatalf("want 200 got %d", code)
	}
	scheds := body["schedules"].([]any)
	if len(scheds) != 1 || scheds[0].(map[string]any)["name"] != "morning" {
		t.Fatalf("unexpected schedules: %v", body)
	}
}

func TestCreateUpdateDelete(t *testing.T) {
	_, api := newTestService(t, newFakeSDM(t))
	entry := map[string]any{"name": "evening", "days": []string{"mon", "tue"},
		"time": "18:00", "mode": "eco"}
	if code, _ := doReq(t, "POST", api.URL+"/schedules", "tok123", entry); code != 201 {
		t.Fatalf("create: want 201 got %d", code)
	}
	// Invalid entry rejected.
	if code, _ := doReq(t, "POST", api.URL+"/schedules", "tok123",
		map[string]any{"name": "bad", "days": []string{"mon"}, "time": "99:99", "mode": "off"}); code != 400 {
		t.Fatalf("invalid create: want 400 got %d", code)
	}
	// Duplicate name rejected.
	if code, _ := doReq(t, "POST", api.URL+"/schedules", "tok123",
		map[string]any{"name": "morning", "days": []string{"mon"}, "time": "07:00", "mode": "off"}); code != 400 {
		t.Fatalf("duplicate: want 400 got %d", code)
	}
	// Update keeps enabled from old entry.
	upd := map[string]any{"name": "morning", "days": []string{"mon"}, "time": "06:45",
		"mode": "heat", "setpoint": 21.0}
	code, body := doReq(t, "PUT", api.URL+"/schedules/morning", "tok123", upd)
	if code != 200 {
		t.Fatalf("update: want 200 got %d", code)
	}
	if body["schedule"].(map[string]any)["enabled"] != true {
		t.Fatal("enabled not preserved")
	}
	// Update missing entry -> 404.
	if code, _ := doReq(t, "PUT", api.URL+"/schedules/nope", "tok123",
		map[string]any{"name": "nope", "days": []string{"mon"}, "time": "07:00", "mode": "off"}); code != 404 {
		t.Fatalf("update missing: want 404 got %d", code)
	}
	// Rename via PUT: body name differs from path name.
	code, body = doReq(t, "PUT", api.URL+"/schedules/morning", "tok123",
		map[string]any{"name": "wake", "days": []string{"mon"}, "time": "06:45",
			"mode": "heat", "setpoint": 21.0})
	if code != 200 || body["schedule"].(map[string]any)["name"] != "wake" {
		t.Fatalf("rename failed: %d %v", code, body)
	}
	// Rename onto an existing name -> 400 ("evening" exists at this point).
	if code, _ := doReq(t, "PUT", api.URL+"/schedules/wake", "tok123",
		map[string]any{"name": "evening", "days": []string{"mon"}, "time": "07:00",
			"mode": "heat", "setpoint": 20.0}); code != 400 {
		t.Fatalf("rename collision: want 400 got %d", code)
	}
	// Restore the original name for the later tests sharing this service.
	if code, _ := doReq(t, "PUT", api.URL+"/schedules/wake", "tok123",
		map[string]any{"name": "morning", "days": []string{"mon"}, "time": "06:30",
			"mode": "heat", "setpoint": 20.0}); code != 200 {
		t.Fatalf("rename back: want 200 got %d", code)
	}
	// Delete.
	if code, _ := doReq(t, "DELETE", api.URL+"/schedules/evening", "tok123", nil); code != 200 {
		t.Fatalf("delete: want 200 got %d", code)
	}
	if code, _ := doReq(t, "DELETE", api.URL+"/schedules/evening", "tok123", nil); code != 404 {
		t.Fatalf("delete twice: want 404 got %d", code)
	}
}

func TestStatus(t *testing.T) {
	_, api := newTestService(t, newFakeSDM(t))
	code, body := doReq(t, "GET", api.URL+"/status", "tok123", nil)
	if code != 200 {
		t.Fatalf("want 200 got %d (%v)", code, body)
	}
	thermo := body["thermostat"].(map[string]any)
	if thermo["ambientCelsius"] != 18.2 || thermo["mode"] != "HEAT" {
		t.Fatalf("unexpected snapshot: %v", thermo)
	}
}

func TestTickFiresOnce(t *testing.T) {
	fake := newFakeSDM(t)
	svc, _ := newTestService(t, fake)
	now := at(6, 30) // Monday 06:30 CET
	if fired := svc.tick(now); len(fired) != 1 || fired[0] != "morning" {
		t.Fatalf("want [morning], got %v", fired)
	}
	want := []string{"sdm.devices.commands.ThermostatMode.SetMode",
		"sdm.devices.commands.ThermostatTemperatureSetpoint.SetHeat"}
	if fmt.Sprint(fake.executed) != fmt.Sprint(want) {
		t.Fatalf("commands: want %v got %v", want, fake.executed)
	}
	if fired := svc.tick(now); len(fired) != 0 {
		t.Fatalf("fired twice same day: %v", fired)
	}
}
