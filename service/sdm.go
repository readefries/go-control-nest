package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// SDM talks to Google's Smart Device Management API with a refresh token.
// tokenURL and apiBase are fields so tests can point them at a local server.
type SDM struct {
	ProjectID     string
	ClientID      string
	ClientSecret  string
	RefreshToken  string
	TokenURL      string // default https://oauth2.googleapis.com/token
	APIBase       string // default https://smartdevicemanagement.googleapis.com/v1/
	HTTP          *http.Client
	OnRefreshToken func(string) // persist a rotated refresh token

	mu           sync.Mutex
	accessToken  string
}

type sdmError struct {
	msg    string
	status int
}

func (e *sdmError) Error() string { return e.msg }

func (s *SDM) httpClient() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (s *SDM) ensureAccessToken() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accessToken != "" {
		return s.accessToken, nil
	}
	tokenURL := s.TokenURL
	if tokenURL == "" {
		tokenURL = "https://oauth2.googleapis.com/token"
	}
	form := url.Values{
		"client_id":     {s.ClientID},
		"client_secret": {s.ClientSecret},
		"refresh_token": {s.RefreshToken},
		"grant_type":    {"refresh_token"},
	}
	resp, err := s.httpClient().PostForm(tokenURL, form)
	if err != nil {
		return "", &sdmError{"token refresh: " + err.Error(), 0}
	}
	defer resp.Body.Close()
	var result struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Error        string `json:"error"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	if resp.StatusCode != 200 || result.AccessToken == "" {
		return "", &sdmError{fmt.Sprintf("token refresh failed: %s", result.Error), resp.StatusCode}
	}
	s.accessToken = result.AccessToken
	if result.RefreshToken != "" && result.RefreshToken != s.RefreshToken {
		s.RefreshToken = result.RefreshToken
		if s.OnRefreshToken != nil {
			s.OnRefreshToken(result.RefreshToken)
		}
	}
	return s.accessToken, nil
}

func (s *SDM) api(method, path string, body any) (map[string]any, error) {
	return s.apiRetry(method, path, body, true)
}

func (s *SDM) apiRetry(method, path string, body any, retry bool) (map[string]any, error) {
	token, err := s.ensureAccessToken()
	if err != nil {
		return nil, err
	}
	apiBase := s.APIBase
	if apiBase == "" {
		apiBase = "https://smartdevicemanagement.googleapis.com/v1/"
	}
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, apiBase+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return nil, &sdmError{method + " " + path + ": " + err.Error(), 0}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var result map[string]any
	json.Unmarshal(raw, &result)
	if resp.StatusCode == 401 && retry {
		s.mu.Lock()
		s.accessToken = ""
		s.mu.Unlock()
		return s.apiRetry(method, path, body, false)
	}
	if resp.StatusCode != 200 {
		msg := ""
		if e, ok := result["error"].(map[string]any); ok {
			msg, _ = e["message"].(string)
		}
		return nil, &sdmError{fmt.Sprintf("%s %s failed (%d): %s", method, path, resp.StatusCode, msg), resp.StatusCode}
	}
	return result, nil
}

// FindThermostat returns the SDM device name to drive: the configured device id
// if set, else the first shared thermostat.
func (s *SDM) FindThermostat(deviceID string) (string, error) {
	res, err := s.api("GET", "enterprises/"+url.PathEscape(s.ProjectID)+"/devices", nil)
	if err != nil {
		return "", err
	}
	devices, _ := res["devices"].([]any)
	if deviceID != "" {
		for _, d := range devices {
			dev, _ := d.(map[string]any)
			name, _ := dev["name"].(string)
			if name == deviceID || strings.HasSuffix(name, "/"+deviceID) {
				return name, nil
			}
		}
		return "", &sdmError{fmt.Sprintf("device %q not found or not shared", deviceID), 404}
	}
	for _, d := range devices {
		dev, _ := d.(map[string]any)
		traits, _ := dev["traits"].(map[string]any)
		if _, ok := traits["sdm.devices.traits.ThermostatMode"]; ok {
			name, _ := dev["name"].(string)
			return name, nil
		}
	}
	return "", &sdmError{"no thermostat shared with this Device Access project", 404}
}

// The SDM API takes the device's full resource name ("enterprises/<id>/devices/<id>")
// as the path itself — slashes literal, no extra "devices/" prefix.
func (s *SDM) GetDevice(name string) (map[string]any, error) {
	return s.api("GET", name, nil)
}

func (s *SDM) Execute(deviceName, command string, params map[string]any) error {
	_, err := s.api("POST", deviceName+":executeCommand",
		map[string]any{
			"command": "sdm.devices.commands." + command,
			"params":  params,
		})
	return err
}

// Snapshot flattens the traits the status endpoint and scheduler care about.
func Snapshot(device map[string]any) map[string]any {
	traits, _ := device["traits"].(map[string]any)
	tr := func(name string) map[string]any {
		t, _ := traits["sdm.devices.traits."+name].(map[string]any)
		return t
	}
	mode := tr("ThermostatMode")
	eco := tr("ThermostatEco")
	setpoint := tr("ThermostatTemperatureSetpoint")
	away := tr("HomeAway")
	// The room the thermostat is in: the first parent that has a name.
	room := ""
	parents, _ := device["parentRelations"].([]any)
	for _, p := range parents {
		parent, _ := p.(map[string]any)
		if name, _ := parent["displayName"].(string); name != "" && room == "" {
			room = name
		}
	}
	name, _ := tr("Info")["customName"].(string)
	if name == "" {
		name = room
	}
	if name == "" {
		name = "Thermostat"
	}
	ecoAvailable := false
	ecoModes, _ := eco["availableModes"].([]any)
	for _, m := range ecoModes {
		ecoAvailable = ecoAvailable || m == "MANUAL_ECO"
	}
	availableModes, _ := mode["availableModes"].([]any)
	if availableModes == nil {
		availableModes = []any{}
	}
	out := map[string]any{
		"name":           name,
		"room":           room,
		"availableModes": availableModes,
		"ecoAvailable":   ecoAvailable,
		"ecoHeatCelsius": eco["heatCelsius"],
		"online":     tr("Connectivity")["status"] == "ONLINE",
		"mode":       mode["mode"],
		"eco":        eco["mode"] == "MANUAL_ECO",
		"heatCelsius": setpoint["heatCelsius"],
		"coolCelsius": setpoint["coolCelsius"],
		"hvacStatus":  tr("ThermostatHvac")["status"],
		"ambientCelsius":        tr("Temperature")["ambientTemperatureCelsius"],
		"ambientHumidityPercent": tr("Humidity")["ambientHumidityPercent"],
	}
	if a, ok := away["homeAwayStatus"]; ok {
		out["away"] = a
	} else {
		out["away"] = nil
	}
	return out
}
