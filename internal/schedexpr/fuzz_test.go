package schedexpr

import (
	"math/rand/v2"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// FuzzParse checks that no expression text panics either service's parser,
// that a stored expression reads as it did when it was accepted, that
// Scheduler reads every cron and rate EventBridge accepts as the same
// schedule under either unit rule (scheduler.md 5.2, 5.3), and that a
// cron's fires are later than the instant asked about and do not move as it
// approaches them. CreateSchedule, not the parser, refuses a cron outside
// 1970 to 2199.
func FuzzParse(f *testing.F) {
	for _, expr := range []string{
		"rate(5 minutes)", "rate(1 minute)", "rate(1 MINUTE)", "rate(0 minutes)", "rate( 10 minutes )", "rate(9223372036854775807 days)",
		"cron(0 12 * * ? *)", "cron(0/15 8-17 ? * MON-FRI *)", "cron(0 20-2 * * ? *)", "cron(5/0 * * * ? *)", "cron(1-31/30 1-1 ? * 1,7 *)",
		"cron(0 0 L * ? *)", "cron(0 0 LW * ? *)", "cron(0 0 L-3 * ? *)", "cron(0 0 15W * ? *)", "cron(0 0 31 2 ? *)", "cron(0 0 29 2 ? *)",
		"cron(0 2 ? * SAT#3 *)", "cron(15 10 ? * 6L 2002-2005)", "cron(0 0 1 1 ? 2199)", "cron(0 0 1 1 ? 1969)", "cron(0 0  * * ? *)",
		"cron(0 0 * * * *)", "cron(0 0 ? * ? *)", "cron()", "at(2030-01-01T00:00:00)", "at(2030-01-01T00:00)", "at(2030-02-30T00:00:00)", "",
	} {
		f.Add(expr, int64(1_790_000_000), uint32(90))
	}
	zone, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, expr string, unix int64, wait uint32) {
		// The years 1639 to 2300 hold every instant a schedule is asked about.
		after := time.Unix(unix%(330*366*24*3600), 0).UTC()
		if _, err := ParseScheduler(expr, SingularIffOne); err == nil {
			if _, err := ParseScheduler(expr, AnyUnitAgreement); err != nil {
				t.Fatalf("ParseScheduler(%q) accepted by the strict unit rule only: %v", expr, err)
			}
		}
		stored, storedErr := ParseStored(expr)
		s, err := Parse(expr)
		if err != nil {
			if err.Message() != message || err.Detail() == "" {
				t.Fatalf("Parse(%q) = %q with detail %q", expr, err.Message(), err.Detail())
			}
			return
		}
		if storedErr != nil {
			t.Fatalf("Parse accepted %q, ParseStored did not: %v", expr, storedErr)
		}
		for _, units := range []RateUnits{AnyUnitAgreement, SingularIffOne} {
			ex, schedulerErr := ParseScheduler(expr, units)
			if schedulerErr != nil {
				t.Fatalf("Parse accepted %q, ParseScheduler with units %v did not: %v", expr, units, schedulerErr)
			}
			if same, ok := ex.(Schedule); !ok || same != s {
				t.Fatalf("%q is %+v to Parse, but %+v to ParseScheduler with units %v", expr, s, ex, units)
			}
		}
		next, ok := Next(s, after)
		if again, againOK := Next(stored, after); againOK != ok || !again.Equal(next) {
			t.Fatalf("%q after %v: Parse fires at %v %t, ParseStored at %v %t", expr, after, next, ok, again, againOK)
		}
		c, isCron := s.(Cron)
		if !isCron {
			return
		}
		later := after.Add(time.Duration(wait) * time.Second)
		checkApproach(t, expr, after, later, func(x time.Time) (time.Time, bool) { return Next(c, x) })
		checkApproach(t, expr, after, later, func(x time.Time) (time.Time, bool) { return NextIn(c, x, zone) })
	})
}

// failer is the part of *testing.T and *rapid.T the checks use.
type failer interface {
	Helper()
	Fatalf(format string, args ...any)
}

// checkApproach checks that a schedule's next fire after an instant is
// later than it, and is still the next one at any later instant before it.
func checkApproach(t failer, expr string, after, later time.Time, next func(time.Time) (time.Time, bool)) {
	t.Helper()
	fire, ok := next(after)
	if ok && !fire.After(after) {
		t.Fatalf("%s: the fire after %v is %v", expr, after, fire)
	}
	again, againOK := next(later)
	switch {
	case !ok && againOK:
		t.Fatalf("%s: no fire after %v, but %v after %v", expr, after, again, later)
	case ok && later.Before(fire) && (!againOK || !again.Equal(fire)):
		t.Fatalf("%s: the fire after %v is %v, but after %v it is %v %t", expr, after, fire, later, again, againOK)
	case againOK && again.Before(fire):
		t.Fatalf("%s: the fire after %v is %v, but after the later %v it is %v", expr, after, fire, later, again)
	}
}

// awkwardZones have transitions zoneNames lacks: at midnight (Sao Paulo,
// Beirut, Santiago), of two hours (Troll), of a whole skipped day (Apia,
// 2011-12-30, which TestNextInSkipsApiasMissingDay pins because a random
// draw rarely meets it), of a clock that goes back for Ramadan
// (Casablanca), and offsets that are no whole hour.
var awkwardZones = []string{
	"America/Sao_Paulo", "Asia/Beirut", "America/Santiago", "Antarctica/Troll", "Pacific/Apia", "Africa/Casablanca",
	"America/St_Johns", "Asia/Kathmandu", "Australia/Lord_Howe", "Europe/London",
}

// fallsBack reports whether loc's clock goes back at some instant from a to b.
func fallsBack(loc *time.Location, a, b time.Time) bool {
	_, offset := a.In(loc).Zone()
	for {
		_, end := a.In(loc).ZoneBounds()
		if end.IsZero() || end.After(b) {
			return false
		}
		_, next := end.In(loc).Zone()
		if next < offset {
			return true
		}
		a, offset = end, next
	}
}

// monthEndGen draws an instant within two days before a month begins in
// loc.
func monthEndGen(loc *time.Location) *rapid.Generator[time.Time] {
	return rapid.Custom(func(t *rapid.T) time.Time {
		month := time.Month(rapid.IntRange(1, 12).Draw(t, "month"))
		first := time.Date(rapid.IntRange(2000, 2036).Draw(t, "year"), month, 1, 0, 0, 0, 0, loc)
		return first.Add(-time.Duration(rapid.IntRange(0, 2*24*3600).Draw(t, "seconds before")) * time.Second).UTC()
	})
}

// checkNextInAwkwardZone compares NextIn with a minute-by-minute walk near
// month ends and offset changes. Which pass of a civil minute repeated by a
// fall back fires is the zoneFireByBruteForce property's to judge, so a
// window with a fall back checks only that the fire is a later whole minute
// that satisfies every field.
func checkNextInAwkwardZone(t *rapid.T) {
	loc := loadZone(t, rapid.SampledFrom(awkwardZones).Draw(t, "zone"))
	c := cronCaseGen().Draw(t, "cron")
	ex, err := ParseScheduler(c.expr, AnyUnitAgreement)
	if err != nil {
		t.Fatalf("ParseScheduler(%q): %v", c.expr, err)
	}
	cr, ok := ex.(Cron)
	if !ok {
		t.Fatalf("ParseScheduler(%q) = %T, want Cron", c.expr, ex)
	}
	after := rapid.OneOf(monthEndGen(loc), nearTransitionGen(loc)).Draw(t, "after")
	later := after.Add(time.Duration(rapid.IntRange(0, 3*24*3600).Draw(t, "wait")) * time.Second)
	checkApproach(t, c.expr+" in "+loc.String(), after, later, func(x time.Time) (time.Time, bool) { return NextIn(cr, x, loc) })

	next, fires := NextIn(cr, after, loc)
	if fires && (next.Second() != 0 || !c.fires(civil(next, loc))) {
		t.Fatalf("%s in %s after %v: %v (civil %v) violates a field", c.expr, loc, after, next, civil(next, loc))
	}
	limit := after.Add(bruteWindow)
	if fallsBack(loc, after.Add(-3*time.Hour), limit.Add(3*time.Hour)) {
		return
	}
	for x := after.Truncate(time.Minute).Add(time.Minute); !x.After(limit); x = x.Add(time.Minute) {
		if !c.fires(civil(x, loc)) {
			continue
		}
		if !fires || !next.Equal(x) {
			t.Fatalf("%s in %s after %v: %v %t, want %v", c.expr, loc, after, next, fires, x)
		}
		return
	}
	if fires && !next.After(limit) {
		t.Fatalf("%s in %s after %v: %v, but no minute up to %v matches", c.expr, loc, after, next, limit)
	}
}

func TestPropertyNextInAwkwardZones(t *testing.T) {
	t.Parallel()
	rapid.Check(t, checkNextInAwkwardZone)
}

// Apia's clock went from 2011-12-29 23:59 at UTC-10 to 2011-12-31 00:00 at
// UTC+14. A cron for the day between never fires on a day beside it
// (scheduler.md 14.3.3).
func TestNextInSkipsApiasMissingDay(t *testing.T) {
	t.Parallel()
	apia, err := time.LoadLocation("Pacific/Apia")
	if err != nil {
		t.Fatal(err)
	}
	after := time.Date(2011, 12, 29, 12, 0, 0, 0, apia)
	for _, tc := range []struct {
		expr string
		want time.Time // zero for a cron that never fires again
	}{
		{"cron(0 12 30 12 ? 2011)", time.Time{}},
		{"cron(0 12 ? * FRI *)", time.Date(2012, 1, 6, 12, 0, 0, 0, apia)},
		{"cron(0 0 30 * ? *)", time.Date(2012, 1, 30, 0, 0, 0, 0, apia)},
		{"cron(0 0 * * ? *)", time.Date(2011, 12, 31, 0, 0, 0, 0, apia)},
		{"cron(59 23 * * ? *)", time.Date(2011, 12, 29, 23, 59, 0, 0, apia)},
		{"cron(0 12 * * ? *)", time.Date(2011, 12, 31, 12, 0, 0, 0, apia)},
	} {
		got, ok := NextIn(mustCron(t, tc.expr), after, apia)
		if ok == tc.want.IsZero() || !got.Equal(tc.want) {
			t.Errorf("%s after %v = %v %t, want %v", tc.expr, after, got.In(apia), ok, tc.want)
		}
	}
}

// FuzzNextIn lets the fuzzer drive the draws of checkNextInAwkwardZone. Its
// seeds are random draws, long enough for the check to finish.
func FuzzNextIn(f *testing.F) {
	for seed := range byte(32) {
		draws := make([]byte, 4096)
		if _, err := rand.NewChaCha8([32]byte{seed}).Read(draws); err != nil {
			f.Fatal(err)
		}
		f.Add(draws)
	}
	f.Fuzz(rapid.MakeFuzz(checkNextInAwkwardZone))
}
