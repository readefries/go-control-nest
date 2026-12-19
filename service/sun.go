package main

import (
	"math"
	"time"
)

// sunriseSunset returns sunrise and sunset for date (interpreted in loc) using
// the NOAA solar calculations. Longitude is east-positive, as in the config.
func sunriseSunset(date time.Time, lat, lng float64, loc *time.Location) (sunrise, sunset time.Time) {
	d := time.Date(date.Year(), date.Month(), date.Day(), 12, 0, 0, 0, time.UTC)
	dayOfYear := d.YearDay()
	gamma := 2 * math.Pi / 365 * float64(dayOfYear-1) // at noon

	rad := math.Pi / 180
	eqtime := 229.18 * (0.000075 + 0.001868*math.Cos(gamma) - 0.032077*math.Sin(gamma) -
		0.014615*math.Cos(2*gamma) - 0.040849*math.Sin(2*gamma))
	decl := 0.006918 - 0.399912*math.Cos(gamma) + 0.070257*math.Sin(gamma) -
		0.006758*math.Cos(2*gamma) + 0.000907*math.Sin(2*gamma) -
		0.002697*math.Cos(3*gamma) + 0.00148*math.Sin(3*gamma)

	latRad := lat * rad
	ha := math.Acos(math.Cos(90.833*rad)/(math.Cos(latRad)*math.Cos(decl)) -
		math.Tan(latRad)*math.Tan(decl))
	haDeg := ha / rad

	// Minutes after UTC midnight.
	sunriseMin := 720 - 4*(lng+haDeg) - eqtime
	sunsetMin := 720 - 4*(lng-haDeg) - eqtime

	base := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)
	sunrise = base.Add(time.Duration(sunriseMin) * time.Minute).In(loc)
	sunset = base.Add(time.Duration(sunsetMin) * time.Minute).In(loc)
	return sunrise, sunset
}
