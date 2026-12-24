package asl

import (
	"math"
	"slices"
	"time"
)

// Jitter is a retrier's JitterStrategy.
type Jitter int

// Jitter strategies; JitterNone is the default.
const (
	JitterNone Jitter = iota + 1
	JitterFull
)

// Retrier is one Retry entry with its defaults applied
// (stepfunctions-asl.md 3.7).
type Retrier struct {
	ErrorEquals     []string
	IntervalSeconds int     // default 1
	MaxAttempts     int     // default 3
	BackoffRate     float64 // default 2.0
	MaxDelaySeconds int     // 0: no cap
	Jitter          Jitter
}

// maxRetryDelay bounds an uncapped delay so it stays a time.Duration: no
// execution outlives maxExecution, so a longer wait never ends anyway.
const maxRetryDelay = maxExecution

// RetryDelay is the wait before retry number attempt (1 for the first) of
// r: IntervalSeconds * BackoffRate^(attempt-1), capped at MaxDelaySeconds
// when set, then, for JitterFull only, multiplied by jitter, a draw in
// [0, 1), and floored to whole seconds (stepfunctions-asl.md 8.3; the floor
// is ASL-10's, recorded 2026-11-03: BackoffRate 1.5 waited 1, 1, 2, 3 s,
// and FULL jitter only whole seconds). That the cap applies before jitter
// and the draw is uniform are understudy's choices (inferred, ASL-10). A
// delay past maxRetryDelay is maxRetryDelay.
//
// The power is past a float64 within the retries AWS accepts: MaxAttempts
// goes to 99,999,999 (stepfunctions-asl.md 3.7), and the default
// BackoffRate 2.0 reaches +Inf at retry 1,025. A parsed retrier's
// BackoffRate is finite and at least 1, so the power is in [1, +Inf] and
// scaled keeps every step free of NaN. AWS running that many retries is
// unrecorded (ASL-22): the delays there are the formula's.
func RetryDelay(r Retrier, attempt int, jitter float64) time.Duration {
	seconds := scaled(math.Pow(r.BackoffRate, float64(max(attempt, 1)-1)), float64(r.IntervalSeconds))
	if r.MaxDelaySeconds > 0 {
		seconds = math.Min(seconds, float64(r.MaxDelaySeconds))
	}
	if r.Jitter == JitterFull {
		seconds = scaled(seconds, min(max(jitter, 0), 1))
	}
	if seconds >= maxRetryDelay.Seconds() {
		return maxRetryDelay
	}
	// The half millisecond absorbs float error just below a whole second,
	// such as 3 * 1.1^2.
	return time.Duration(math.Floor(seconds+0.0005)) * time.Second
}

// scaled is x * factor for a finite factor, and 0 for a factor of 0 even
// when x has overflowed to +Inf: there float64 answers NaN, where 0 times
// the number x stands for is 0. A zero factor is an IntervalSeconds of 0,
// which AWS accepts (ASL-01, recorded 2026-11-03), or a FULL jitter draw
// of 0.
func scaled(x, factor float64) float64 {
	if factor == 0 {
		return 0
	}
	return x * factor
}

// errTaskFailed matches every error name but States.Timeout
// (stepfunctions-asl.md 8.1).
const errTaskFailed = "States.TaskFailed"

// errorNamed reports whether an ErrorEquals list names the error name:
// States.ALL matches every error a retrier or catcher sees, States.Timeout
// and States.DataLimitExceeded included (aws-recorded localstack@8b9a79f
// v2/error_handling/test_states_errors.snapshot.json:L210-L238;
// stepfunctions-asl.md finding 5), and States.TaskFailed every name but
// States.Timeout (aws-doc dg/concepts-error-handling).
func errorNamed(errorEquals []string, name string) bool {
	return slices.ContainsFunc(errorEquals, func(n string) bool {
		return n == name || n == errAll || (n == errTaskFailed && name != errTimeout)
	})
}

// jitterDraw is the n-th FULL jitter draw of an execution whose seed is
// seed, in [0, 1): a SplitMix64 step, so a draw depends only on the seed
// and its number, not on what else the service draws (inferred, ASL-10).
func jitterDraw(seed, n uint64) float64 {
	x := seed + n*0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	x ^= x >> 31
	return float64(x>>11) / (1 << 53)
}
