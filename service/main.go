package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	_ "time/tzdata" // embedded timezone database: the scratch container has none
)

const (
	defaultConfig = "/config/config.json"
	defaultTokens = "/config/tokens.json"
	defaultState  = "/config/state.json"
	defaultBind   = "0.0.0.0"
	defaultPort   = "8080"
	defaultWeather = "https://api.open-meteo.com/v1/forecast"

	tickInterval  = 30 * time.Second
	catchupWindow = 30 * time.Minute
)

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func readJSON(path string, v any) (bool, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(raw, v)
}

func writeJSONAtomic(path string, v any, mode ...os.FileMode) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	m := os.FileMode(0o644)
	if len(mode) > 0 {
		m = mode[0]
	}
	if err := os.WriteFile(tmp, append(raw, '\n'), m); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *Service) loadConfig() error {
	cfg := &Config{}
	if _, err := readJSON(s.ConfigPath, cfg); err != nil {
		return err
	}
	if err := validateConfig(cfg); err != nil {
		return err
	}
	if err := cfg.loadLocation(); err != nil {
		return err
	}
	s.cfg = cfg
	return nil
}

func (s *Service) loadState() error {
	state := map[string]map[string]string{}
	if _, err := readJSON(s.StatePath, &state); err != nil {
		return err
	}
	s.fired = state["fired"]
	if s.fired == nil {
		s.fired = map[string]string{}
	}
	return nil
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("nestschedules: ")

	configPath := env("NESTSCHEDULES_CONFIG", defaultConfig)
	svc, err := NewService(configPath,
		env("NESTSCHEDULES_TOKENS", defaultTokens),
		env("NESTSCHEDULES_STATE", defaultState))
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	svc.weatherURL = env("NESTSCHEDULES_WEATHER", defaultWeather)

	// Scheduler loop.
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(tickInterval):
				if fired := svc.tick(time.Now()); len(fired) > 0 {
					log.Printf("fired schedules: %v", fired)
				}
			}
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		close(stop)
		os.Exit(0)
	}()

	addr := env("NESTSCHEDULES_BIND", defaultBind) + ":" + env("NESTSCHEDULES_PORT", defaultPort)
	log.Printf("REST API on %s (config %s)", addr, filepath.Base(configPath))
	log.Fatal(http.ListenAndServe(addr, svc.handler()))
}
