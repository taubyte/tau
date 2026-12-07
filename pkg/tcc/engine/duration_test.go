package engine

import (
	"regexp"
	"testing"
	"time"

	"github.com/taubyte/tau/pkg/tcc/object"
	"gotest.tools/v3/assert"
)

// A DURATION IS GO'S GRAMMAR WITH DAYS, and the pattern a JSON Schema validator checks
// refuses exactly what the parser does.
func TestADurationReadsDaysAndGoAlike(t *testing.T) {
	pattern := regexp.MustCompile(dayDurations{}.pattern())
	type ok struct {
		in   string
		want time.Duration
	}
	for _, c := range []ok{
		{"30d", 30 * day}, {"1d12h", 36 * time.Hour}, {"1.5d", 36 * time.Hour},
		{"-2d", -2 * day}, {"+1d30m", day + 30*time.Minute}, {"720h", 720 * time.Hour},
		{"90s", 90 * time.Second}, {"0", 0}, {"106751d", 106751 * day},
	} {
		got, err := dayDurations{}.parse(c.in)
		assert.NilError(t, err, c.in)
		assert.Equal(t, got, c.want, c.in)
		assert.Assert(t, pattern.MatchString(c.in), "the pattern refuses %q, which parses", c.in)
	}
	for _, bad := range []string{"", "d", "30days", "1d-2h", "1h2d", "30x", "106752d", "106751d24h", "99999999999999999999d", "999999.5d", "1d2x"} {
		_, err := dayDurations{}.parse(bad)
		assert.Assert(t, err != nil, "%q parsed", bad)
	}
	for _, bad := range []string{"", "d", "30days", "1d-2h", "1h2d", "30x"} {
		assert.Assert(t, !pattern.MatchString(bad), "the pattern takes %q, which does not parse", bad)
	}
}

// A WHOLE NUMBER OF DAYS READS BACK AS DAYS; anything else in Go's grammar.
func TestADurationWritesWholeDaysAsDays(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * day: "30d", -day: "-1d", 36 * time.Hour: "36h0m0s", 0: "0s", time.Minute: "1m0s",
	} {
		assert.Equal(t, dayDurations{}.format(d), want)
		back, err := dayDurations{}.parse(want)
		assert.NilError(t, err)
		assert.Equal(t, back, d)
	}
}

// A DAY DURATION COMPILES TO NANOSECONDS AND READS BACK IN DAYS, and refuses what its
// grammar does at load time and at compile; Duration keeps Go's grammar.
func TestADayDurationAttributeRoundTrips(t *testing.T) {
	a := DayDuration("ttl")
	spec := a.Meta["scalar"].(ScalarSpec)
	assert.Equal(t, spec.ID, "duration")
	assert.Equal(t, spec.GoType, "uint64")
	assert.Equal(t, a.Meta["pattern"], dayDurations{}.pattern())
	assert.NilError(t, a.Validator("1d12h"))
	assert.ErrorContains(t, a.Validator("1h2d"), `invalid duration "1h2d"`)
	assert.ErrorContains(t, Duration("ttl").Validator("30d"), `invalid duration "30d"`)
	assert.Equal(t, Duration("ttl").Meta["pattern"], goDurations{}.pattern())

	sel := object.New[object.Refrence]().Child("test")
	assert.NilError(t, sel.Set("ttl", "30d"))
	assert.NilError(t, spec.Parse(sel, "ttl"))
	v, err := sel.Get("ttl")
	assert.NilError(t, err)
	assert.Equal(t, v, int64(30*day))
	assert.NilError(t, spec.Format(sel, "ttl"))
	v, err = sel.Get("ttl")
	assert.NilError(t, err)
	assert.Equal(t, v, "30d")

	assert.NilError(t, spec.Parse(sel, "absent"))
	assert.NilError(t, spec.Format(sel, "absent"))
	assert.NilError(t, sel.Set("ttl", "1d-2h"))
	assert.ErrorContains(t, spec.Parse(sel, "ttl"), "parsing ttl failed")
	assert.NilError(t, sel.Set("ttl", 3))
	assert.ErrorContains(t, spec.Parse(sel, "ttl"), "ttl is not a string")
	assert.NilError(t, spec.Format(sel, "ttl"))
	v, err = sel.Get("ttl")
	assert.NilError(t, err)
	assert.Equal(t, v, "3ns")
	assert.NilError(t, sel.Set("ttl", "x"))
	assert.ErrorContains(t, spec.Format(sel, "ttl"), "ttl is not an integer")
}
