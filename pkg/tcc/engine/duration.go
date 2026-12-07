package engine

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/taubyte/tau/pkg/tcc/object"
)

// Duration is a span of time in Go's grammar, compiled to nanoseconds. DayDuration
// adds one unit, d, a day of 24 hours: thirty days is "30d", leading the rest as in
// "1d12h", and a whole number of days reads back as days. Both are String attributes
// tagged with a ScalarSpec, read by the driver and tcc-gen.
func Duration[T string | AKey](name T, opts ...Option) *Attribute {
	return durationAttribute(name, goDurations{}, opts)
}

func DayDuration[T string | AKey](name T, opts ...Option) *Attribute {
	return durationAttribute(name, dayDurations{}, opts)
}

func durationAttribute[T string | AKey](name T, g durations, opts []Option) *Attribute {
	c := durationCodec{g}
	return String(name, append(opts,
		Annotate("scalar", ScalarSpec{ID: "duration", GoType: "uint64", Parse: c.compile, Format: c.decompile}),
		Annotate("pattern", g.pattern()),
		c.validator(),
	)...)
}

// durations is a grammar a span of time is written in. Its pattern is the grammar for
// a JSON Schema validator, which then refuses what the load-time validator does; the
// "duration" format keyword is ISO-8601, so it cannot be that.
type durations interface {
	parse(string) (time.Duration, error)
	format(time.Duration) string
	pattern() string
}

type goDurations struct{}

func (goDurations) parse(s string) (time.Duration, error) { return time.ParseDuration(s) }
func (goDurations) format(d time.Duration) string         { return d.String() }
func (goDurations) pattern() string {
	return `^[-+]?(([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+|0)$`
}

type dayDurations struct{}

const day = 24 * time.Hour

var leadingDays = regexp.MustCompile(`^([-+]?)([0-9]+(?:\.[0-9]+)?)d(.*)$`)

func (dayDurations) pattern() string {
	return `^[-+]?(([0-9]+(\.[0-9]+)?d([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))*)|([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+|0)$`
}

// parse reads s: Go's grammar, led by days or not.
func (dayDurations) parse(s string) (time.Duration, error) {
	m := leadingDays.FindStringSubmatch(s)
	if m == nil {
		return time.ParseDuration(s)
	}
	d, err := daysOf(m[2])
	if err != nil {
		return 0, fmt.Errorf("%q: %w", s, err)
	}
	if rest := m[3]; rest != "" {
		if strings.ContainsAny(rest[:1], "+-") {
			return 0, errors.New("a sign leads the whole duration, not a part of it")
		}
		more, err := time.ParseDuration(rest)
		if err != nil {
			return 0, err
		}
		if d > math.MaxInt64-more {
			return 0, fmt.Errorf("%q: longer than a duration holds", s)
		}
		d += more
	}
	if m[1] == "-" {
		d = -d
	}
	return d, nil
}

// format writes d as days when it is a whole number of them, and in Go's grammar
// otherwise.
func (dayDurations) format(d time.Duration) string {
	if d != 0 && d%day == 0 {
		return strconv.FormatInt(int64(d/day), 10) + "d"
	}
	return d.String()
}

// daysOf is n days, whole ones counted exactly.
func daysOf(n string) (time.Duration, error) {
	if !strings.Contains(n, ".") {
		whole, err := strconv.ParseInt(n, 10, 64)
		if err != nil || whole > math.MaxInt64/int64(day) {
			return 0, errors.New("longer than a duration holds")
		}
		return time.Duration(whole) * day, nil
	}
	days, err := strconv.ParseFloat(n, 64)
	if err != nil {
		return 0, err
	}
	if days*float64(day) >= math.MaxInt64 {
		return 0, errors.New("longer than a duration holds")
	}
	return time.Duration(days * float64(day)), nil
}

// durationCodec maps a duration field between its authored string and nanoseconds, in
// one grammar. A missing or nil field is left alone.
type durationCodec struct{ durations }

// validator refuses an unparseable string at load time, so partial (per-field)
// validation flags it as the user types, with file:line, not only at compile.
func (c durationCodec) validator() Option {
	return Validator(func(s string) error {
		if _, err := c.parse(s); err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		return nil
	})
}

func (c durationCodec) compile(sel object.Selector[object.Refrence], field string) error {
	v, err := sel.Get(field)
	if err != nil || v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		return fmt.Errorf("%s is not a string", field)
	}
	d, err := c.parse(s)
	if err != nil {
		return fmt.Errorf("parsing %s failed with %w", field, err)
	}
	return sel.Set(field, d.Nanoseconds())
}

func (c durationCodec) decompile(sel object.Selector[object.Refrence], field string) error {
	v, err := sel.Get(field)
	if err != nil || v == nil {
		return nil
	}
	var ns int64
	switch n := v.(type) {
	case int64:
		ns = n
	case int:
		ns = int64(n)
	case int32:
		ns = int64(n)
	default:
		return fmt.Errorf("%s is not an integer", field)
	}
	return sel.Set(field, c.format(time.Duration(ns)))
}
