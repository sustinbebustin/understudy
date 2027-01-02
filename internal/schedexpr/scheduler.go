package schedexpr

import (
	"strconv"
	"strings"
	"time"
)

// RateUnits is which rate units EventBridge Scheduler accepts with which
// values: switch scheduler.rate.unit-agreement (scheduler.md 5.2, 14.12).
type RateUnits uint8

// RateUnits values; the zero value is AnyUnitAgreement.
const (
	// AnyUnitAgreement accepts each of minute, minutes, hour, hours, day
	// and days with any positive value.
	AnyUnitAgreement RateUnits = iota
	// SingularIffOne is the rules grammar: a singular unit exactly when the
	// value is 1.
	SingularIffOne
)

// String returns the switch value: "any" or "singular-iff-one".
func (u RateUnits) String() string {
	switch u {
	case AnyUnitAgreement:
		return "any"
	case SingularIffOne:
		return "singular-iff-one"
	}
	return "RateUnits(" + strconv.Itoa(int(u)) + ")"
}

// Expression is a parsed EventBridge Scheduler expression: At, Rate or
// Cron (scheduler.md 5).
//
//sumtype:decl
type Expression interface{ isExpression() }

// At is a one-time at(yyyy-mm-ddThh:mm:ss) expression: a civil time to the
// second, read in the schedule's time zone (scheduler.md 5.1).
type At struct {
	year                      int
	month                     time.Month
	day, hour, minute, second int
}

// atLayout and atMinuteLayout are the forms at() takes: no zone suffix, no
// fraction, every field zero-padded, the seconds optional (scheduler.md
// 5.1; G3 L271-L302; SCH-03 accepted at(2030-01-01T00:00), recorded
// 2026-11-03).
const (
	atLayout       = "2006-01-02T15:04:05"
	atMinuteLayout = "2006-01-02T15:04"
)

// In returns the instant the civil time names in loc, as time.Date reads
// it. A civil time that loc skips (a spring-forward gap) is normalized, and
// one that a fall back repeats is its first pass in a zone behind UTC and
// its second in one ahead; AWS's answer is unknown for both (scheduler.md
// 5.1).
func (a At) In(loc *time.Location) time.Time {
	return time.Date(a.year, a.month, a.day, a.hour, a.minute, a.second, 0, loc)
}

func (At) isExpression()   {}
func (Rate) isExpression() {}
func (Cron) isExpression() {}

// parseAt reads yyyy-mm-ddThh:mm:ss or yyyy-mm-ddThh:mm. The length check
// refuses the fractional seconds time.Parse would accept after the
// seconds field.
func parseAt(inner string) (At, *Error) {
	layout := atLayout
	switch len(inner) {
	case len(atLayout):
	case len(atMinuteLayout):
		layout = atMinuteLayout
	default:
		return At{}, invalid("at() needs yyyy-mm-ddThh:mm:ss or yyyy-mm-ddThh:mm")
	}
	t, err := time.Parse(layout, inner)
	if err != nil {
		return At{}, invalid("at() needs a valid yyyy-mm-ddThh:mm:ss")
	}
	return At{year: t.Year(), month: t.Month(), day: t.Day(), hour: t.Hour(), minute: t.Minute(), second: t.Second()}, nil
}

// ParseScheduler parses an EventBridge Scheduler expression: at(...),
// rate(value unit) with units per units and the unit in any case
// (rate(1 MINUTE) was accepted, SCH-03, recorded 2026-11-03), or cron(...)
// with the rules' grammar except that runs of spaces and tabs separate its
// fields (scheduler.md 5.1-5.3). A refusal's Message is
// "Invalid Schedule Expression <expr>." with expr verbatim (scheduler.md
// 2.4).
func ParseScheduler(expr string, units RateUnits) (Expression, *Error) {
	var (
		ex  Expression
		err *Error
	)
	if inner, ok := enclosed(expr, "rate("); ok {
		ex, err = parseRateUnits(lowerUnit(inner), units)
	} else if inner, ok := enclosed(expr, "cron("); ok {
		ex, err = parseCron(inner, spaceAndTabRuns)
	} else if inner, ok := enclosed(expr, "at("); ok {
		ex, err = parseAt(inner)
	} else {
		err = invalid("expected at(...), rate(...) or cron(...)")
	}
	if err != nil {
		return nil, &Error{detail: err.detail, text: schedulerMessage(expr)}
	}
	return ex, nil
}

// lowerUnit is "value unit" with the unit lower-cased; anything without
// one space is returned as is for parseRateUnits to refuse.
func lowerUnit(inner string) string {
	num, unit, ok := strings.Cut(inner, " ")
	if !ok {
		return inner
	}
	return num + " " + strings.ToLower(unit)
}

// schedulerMessage is Scheduler's text for a malformed expression,
// third-party-recorded byte for byte, a leading space included
// (scheduler.md 2.4).
func schedulerMessage(expr string) string { return "Invalid Schedule Expression " + expr + "." }

// NextIn is the first fire of c strictly after after, evaluated in loc: the
// first instant whose civil minute in loc matches c and is not shown again
// later. So a civil minute that a fall back repeats fires once, at its
// second pass, as AWS documents for a daily cron (for one that fires more
// often it is inferred), and one that a spring forward skips never fires
// (scheduler.md 5.4, 14.3.3). NextIn(c, t, time.UTC) equals Next(c, t). ok
// is false when c never fires again.
//
// It walks c's matching civil minutes from the civil time of after or, when
// that is about to be repeated, from that much earlier: the minutes already
// passed since the first pass began still have their second one to come.
func NextIn(c Cron, after time.Time, loc *time.Location) (time.Time, bool) {
	m := civilTime(after, loc).Add(-repeatsIn(after, loc))
	for {
		var ok bool
		if m, ok = c.next(m); !ok {
			return time.Time{}, false
		}
		if x, shown := lastShowing(m, loc); shown && x.After(after) {
			return x, true
		}
	}
}

// civilTime is x's civil time in loc, as the UTC time with the same fields.
func civilTime(x time.Time, loc *time.Location) time.Time {
	l := x.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), l.Second(), l.Nanosecond(), time.UTC)
}

// lastShowing is the latest instant at which loc shows the civil minute m
// (m's fields read as UTC), and false when loc skips m. For a repeated m,
// time.Date answers either pass.
func lastShowing(m time.Time, loc *time.Location) (time.Time, bool) {
	x := time.Date(m.Year(), m.Month(), m.Day(), m.Hour(), m.Minute(), 0, 0, loc)
	if !civilTime(x, loc).Equal(m) {
		return time.Time{}, false
	}
	return LastPass(x, loc), true
}

// LastPass is the last instant at which loc shows x's civil time: x, or its
// second pass when x is in the first pass of a repeated hour. Every fire of
// NextIn is its own last pass (scheduler.md 14.3.3).
func LastPass(x time.Time, loc *time.Location) time.Time { return x.Add(repeatsIn(x, loc)).UTC() }

// repeatsIn is how long after x a fall back makes loc show x's civil time
// again, and 0 when none does.
func repeatsIn(x time.Time, loc *time.Location) time.Duration {
	l := x.In(loc)
	_, change := l.ZoneBounds()
	if change.IsZero() {
		return 0
	}
	_, before := l.Zone()
	_, after := change.Zone()
	back := time.Duration(before-after) * time.Second
	if change.Sub(x) > back {
		return 0
	}
	return back
}
