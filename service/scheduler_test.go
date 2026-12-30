package main

import (
	"testing"
	"time"
)

func testConfig() *Config {
	c := &Config{
		Timezone: "Europe/Amsterdam",
		Schedules: []Entry{{
			Name: "morning", Days: []string{"mon"}, Time: "06:30",
			Mode: "heat", Setpoint: ptr(20.0),
		}},
	}
	if err := c.loadLocation(); err != nil {
		panic(err)
	}
	return c
}

func ptr(f float64) *float64 { return &f }

// Monday 2026-01-12, Europe/Amsterdam (CET, UTC+1).
func at(h, m int) time.Time {
	loc, _ := time.LoadLocation("Europe/Amsterdam")
	return time.Date(2026, 1, 12, h, m, 0, 0, loc)
}

func TestNotBeforeTime(t *testing.T) {
	if got := dueEntries(testConfig(), at(6, 29), nil, catchupWindow, false, nil); len(got) != 0 {
		t.Fatalf("fired early: %v", got)
	}
}

func TestFiresAtTime(t *testing.T) {
	got := dueEntries(testConfig(), at(6, 30), nil, catchupWindow, false, nil)
	if len(got) != 1 || got[0].Entry.Name != "morning" {
		t.Fatalf("want morning, got %v", got)
	}
}

func TestFireOncePerDay(t *testing.T) {
	fired := map[string]string{"morning": "2026-01-12"}
	if got := dueEntries(testConfig(), at(7, 0), fired, catchupWindow, false, nil); len(got) != 0 {
		t.Fatalf("fired twice: %v", got)
	}
}

func TestCatchupWindow(t *testing.T) {
	if got := dueEntries(testConfig(), at(6, 50), nil, 30*time.Minute, false, nil); len(got) != 1 {
		t.Fatalf("catch-up should fire at +20min, got %v", got)
	}
	if got := dueEntries(testConfig(), at(7, 31), nil, 30*time.Minute, false, nil); len(got) != 0 {
		t.Fatalf("beyond catch-up should not fire, got %v", got)
	}
}

func TestWrongWeekday(t *testing.T) {
	tue := at(7, 0).Add(24 * time.Hour)
	if got := dueEntries(testConfig(), tue, nil, catchupWindow, false, nil); len(got) != 0 {
		t.Fatalf("fired on wrong day: %v", got)
	}
}

func TestDisabledNeverFires(t *testing.T) {
	c := testConfig()
	f := false
	c.Schedules[0].Enabled = &f
	if got := dueEntries(c, at(6, 30), nil, catchupWindow, false, nil); len(got) != 0 {
		t.Fatalf("disabled entry fired: %v", got)
	}
}

func TestAwaySkipsByDefault(t *testing.T) {
	if got := dueEntries(testConfig(), at(6, 30), nil, catchupWindow, true, nil); len(got) != 0 {
		t.Fatalf("fired while away: %v", got)
	}
	c := testConfig()
	f := false
	c.Schedules[0].IgnoreWhenAway = &f
	if got := dueEntries(c, at(6, 30), nil, catchupWindow, true, nil); len(got) != 1 {
		t.Fatalf("ignore_when_away=false should fire while away, got %v", got)
	}
}

func TestSunEntry(t *testing.T) {
	c := testConfig()
	c.Schedules[0].Time = "sunset+30"
	sunrise, sunset := sunriseSunset(at(12, 0), c.Latitude, c.Longitude, c.loc)
	if sunrise.IsZero() {
		t.Fatal("no sunrise computed")
	}
	fireAt := sunset.Add(30 * time.Minute)
	if got := dueEntries(c, fireAt.Add(-time.Minute), nil, catchupWindow, false, nil); len(got) != 0 {
		t.Fatal("fired before sunset+30")
	}
	if got := dueEntries(c, fireAt, nil, catchupWindow, false, nil); len(got) != 1 {
		t.Fatal("did not fire at sunset+30")
	}
}

func TestChronologicalOrder(t *testing.T) {
	c := testConfig()
	c.Schedules = append(c.Schedules, Entry{
		Name: "late", Days: []string{"mon"}, Time: "18:00", Mode: "off",
	})
	got := dueEntries(c, at(19, 0), nil, 1000*time.Minute, false, nil)
	if len(got) != 2 || got[0].Entry.Name != "morning" || got[1].Entry.Name != "late" {
		t.Fatalf("want [morning late], got %v", got)
	}
}

func TestValidateEntry(t *testing.T) {
	valid := Entry{Name: "x", Days: []string{"mon"}, Time: "06:00", Mode: "heat", Setpoint: ptr(20)}
	if err := validateEntry(&valid, nil); err != nil {
		t.Fatalf("valid entry rejected: %v", err)
	}
	bad := []Entry{
		{Name: "bad name!", Days: []string{"mon"}, Time: "06:00", Mode: "off"},
		{Name: "x", Days: []string{"funday"}, Time: "06:00", Mode: "off"},
		{Name: "x", Days: []string{"mon"}, Time: "25:00", Mode: "off"},
		{Name: "x", Days: []string{"mon"}, Time: "06:00", Mode: "heat"},               // no setpoint
		{Name: "x", Days: []string{"mon"}, Time: "06:00", Mode: "heat", Setpoint: ptr(40)}, // range
		{Name: "x", Days: []string{"mon"}, Time: "06:00", Mode: "wat"},
	}
	for i := range bad {
		if err := validateEntry(&bad[i], nil); err == nil {
			t.Fatalf("bad entry %d accepted", i)
		}
	}
	if err := validateEntry(&valid, map[string]bool{"x": true}); err == nil {
		t.Fatal("duplicate name accepted")
	}
}

func TestSunriseSunsetSanity(t *testing.T) {
	// Amsterdam, mid-January: sunrise after 08:00, sunset before 17:00 CET.
	loc, _ := time.LoadLocation("Europe/Amsterdam")
	d := time.Date(2026, 1, 12, 12, 0, 0, 0, loc)
	sunrise, sunset := sunriseSunset(d, 52.37, 4.9, loc)
	if sunrise.Hour() < 8 || sunset.Hour() > 17 {
		t.Fatalf("implausible times: sunrise %v sunset %v", sunrise, sunset)
	}
	if !sunset.After(sunrise) {
		t.Fatalf("sunset not after sunrise: %v %v", sunrise, sunset)
	}
}
