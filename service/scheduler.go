package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var days = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

var modes = []string{"heat", "cool", "heatcool", "off", "eco"}

const (
	setpointMin = 9.0
	setpointMax = 32.0
)

var (
	timeRe = regexp.MustCompile(`^(?:([01][0-9]|2[0-3]):([0-5][0-9])|(sunrise|sunset)([+-][0-9]{1,4})?)$`)
	nameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
)

// Entry is one schedule entry. Enabled and IgnoreWhenAway are pointers so the
// API can tell "omitted" (keep old value) from an explicit false.
type Entry struct {
	Name           string   `json:"name"`
	Days           []string `json:"days"`
	Time           string   `json:"time"` // HH:MM, sunrise, sunset, sunrise+30, sunset-15
	Mode           string   `json:"mode"` // heat, cool, heatcool, off, eco
	Setpoint       *float64 `json:"setpoint,omitempty"`
	CoolSetpoint   *float64 `json:"cool_setpoint,omitempty"`
	Enabled        *bool    `json:"enabled,omitempty"`
	IgnoreWhenAway *bool    `json:"ignore_when_away,omitempty"`
	Device         string   `json:"device,omitempty"`
}

func (e *Entry) enabled() bool          { return e.Enabled == nil || *e.Enabled }
func (e *Entry) ignoreWhenAway() bool  { return e.IgnoreWhenAway == nil || *e.IgnoreWhenAway }

// Config is config.json on the container's config mount.
type Config struct {
	Timezone     string  `json:"timezone"`
	Latitude     float64 `json:"latitude"`
	Longitude    float64 `json:"longitude"`
	ProjectID    string  `json:"project_id"`
	ClientID     string  `json:"client_id"`
	ClientSecret string  `json:"client_secret"`
	APIToken     string  `json:"api_token,omitempty"` // bearer token for the REST API
	Device       string  `json:"device,omitempty"`    // SDM device id; empty = first shared thermostat
	Schedules    []Entry `json:"schedules"`

	loc *time.Location // derived from Timezone
}

func (c *Config) loadLocation() error {
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		return fmt.Errorf("timezone %q: %w", c.Timezone, err)
	}
	c.loc = loc
	return nil
}

type validationError struct{ msg string }

func (e *validationError) Error() string { return e.msg }

func validateEntry(e *Entry, existing map[string]bool) error {
	fail := func(format string, args ...any) error {
		return &validationError{fmt.Sprintf(format, args...)}
	}
	if !nameRe.MatchString(e.Name) {
		return fail("name must be 1-40 chars of [A-Za-z0-9_-]")
	}
	if existing[e.Name] {
		return fail("an entry named %q already exists", e.Name)
	}
	if len(e.Days) == 0 {
		return fail("days must be a non-empty list of mon..sun")
	}
	seen := map[string]bool{}
	for _, d := range e.Days {
		ok := false
		for _, valid := range days {
			if d == valid {
				ok = true
			}
		}
		if !ok {
			return fail("days must be a subset of mon..sun, got %q", d)
		}
		if seen[d] {
			return fail("days must not contain duplicates")
		}
		seen[d] = true
	}
	if !timeRe.MatchString(e.Time) {
		return fail(`time must be "HH:MM", "sunrise"/"sunset" with optional ±minutes`)
	}
	okMode := false
	for _, m := range modes {
		if e.Mode == m {
			okMode = true
		}
	}
	if !okMode {
		return fail("mode must be one of %s", strings.Join(modes, ", "))
	}
	checkSP := func(name string, v *float64) error {
		if v == nil || *v < setpointMin || *v > setpointMax {
			return fail("%s must be %.0f..%.0f C", name, setpointMin, setpointMax)
		}
		return nil
	}
	switch e.Mode {
	case "heat":
		if err := checkSP("setpoint", e.Setpoint); err != nil {
			return err
		}
	case "cool":
		if err := checkSP("cool_setpoint", e.CoolSetpoint); err != nil {
			return err
		}
	case "heatcool":
		if err := checkSP("setpoint", e.Setpoint); err != nil {
			return err
		}
		if err := checkSP("cool_setpoint", e.CoolSetpoint); err != nil {
			return err
		}
	}
	return nil
}

func validateConfig(c *Config) error {
	for _, key := range []struct {
		name string
		empty bool
	}{{"timezone", c.Timezone == ""}, {"latitude", false}, {"longitude", false},
		{"project_id", c.ProjectID == ""}, {"client_id", c.ClientID == ""},
		{"client_secret", c.ClientSecret == ""}} {
		if key.empty {
			return &validationError{"config missing " + key.name}
		}
	}
	names := map[string]bool{}
	for i := range c.Schedules {
		if err := validateEntry(&c.Schedules[i], names); err != nil {
			return err
		}
		names[c.Schedules[i].Name] = true
	}
	return nil
}

// fireTime returns when the entry fires on date (in the config location), or
// false if it isn't scheduled that weekday.
func (e *Entry) fireTime(date time.Time, c *Config) (time.Time, bool) {
	// time.Weekday: Sunday == 0 .. Saturday == 6; days starts at Monday.
	weekday := days[(int(date.Weekday())+6)%7]
	onDay := false
	for _, d := range e.Days {
		if d == weekday {
			onDay = true
		}
	}
	if !onDay {
		return time.Time{}, false
	}
	m := timeRe.FindStringSubmatch(e.Time)
	if m[1] != "" { // HH:MM
		h, _ := strconv.Atoi(m[1])
		min, _ := strconv.Atoi(m[2])
		return time.Date(date.Year(), date.Month(), date.Day(), h, min, 0, 0, c.loc), true
	}
	sunrise, sunset := sunriseSunset(date, c.Latitude, c.Longitude, c.loc)
	base := sunrise
	if m[3] == "sunset" {
		base = sunset
	}
	off := 0
	if m[4] != "" {
		off, _ = strconv.Atoi(m[4])
	}
	return base.Add(time.Duration(off) * time.Minute), true
}

type due struct {
	Entry   *Entry
	FireAt  time.Time
}

// dueEntries returns the enabled entries that should fire at now, given what
// already fired (name -> ISO date), within the catch-up window after their
// time, in chronological order.
func dueEntries(c *Config, now time.Time, fired map[string]string, catchup time.Duration, away bool) []due {
	today := now.In(c.loc).Format("2006-01-02")
	now = now.In(c.loc)
	var out []due
	for i := range c.Schedules {
		e := &c.Schedules[i]
		if !e.enabled() {
			continue
		}
		if away && e.ignoreWhenAway() {
			continue
		}
		fireAt, ok := e.fireTime(now, c)
		if !ok || now.Before(fireAt) {
			continue
		}
		if fired[e.Name] == today {
			continue
		}
		if now.After(fireAt.Add(catchup)) {
			continue
		}
		out = append(out, due{Entry: e, FireAt: fireAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FireAt.Before(out[j].FireAt) })
	return out
}
