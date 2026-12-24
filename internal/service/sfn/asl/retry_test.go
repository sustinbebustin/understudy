package asl_test

import (
	"math"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/sustinbebustin/understudy/internal/service/sfn/asl"
)

// The documented delay sequences (aws-doc dg/concepts-error-handling;
// stepfunctions-asl.md 8.3): Interval 3, Backoff 2, MaxDelay 5 waits 3, 5,
// 5 s; Interval 2, Backoff 2 waits 2, 4, 8 s.
func TestRetryDelayDocumentedSequences(t *testing.T) {
	tests := []struct {
		r    asl.Retrier
		want []time.Duration
	}{
		{asl.Retrier{IntervalSeconds: 3, MaxAttempts: 3, BackoffRate: 2, MaxDelaySeconds: 5, Jitter: asl.JitterNone}, []time.Duration{3 * time.Second, 5 * time.Second, 5 * time.Second}},
		{asl.Retrier{IntervalSeconds: 2, MaxAttempts: 3, BackoffRate: 2, Jitter: asl.JitterNone}, []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}},
	}
	for _, tt := range tests {
		for i, want := range tt.want {
			if got := asl.RetryDelay(tt.r, i+1, 0.5); got != want {
				t.Errorf("RetryDelay(%+v, %d) = %v, want %v", tt.r, i+1, got, want)
			}
		}
	}
}

// With JitterStrategy FULL the wait is between 0 and the capped delay
// (aws-doc dg/concepts-error-handling: Interval 2, Backoff 2 gives 0-2,
// 0-4, 0-8 s). The distribution is understudy's (ASL-10), so only the
// bounds are asserted.
func TestRetryDelayFullJitterBounds(t *testing.T) {
	r := asl.Retrier{IntervalSeconds: 2, MaxAttempts: 3, BackoffRate: 2, Jitter: asl.JitterFull}
	for k, upper := range []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second} {
		for _, j := range []float64{0, 0.25, 0.5, 0.999} {
			if got := asl.RetryDelay(r, k+1, j); got < 0 || got > upper {
				t.Errorf("RetryDelay(FULL, %d, %v) = %v, want within [0, %v]", k+1, j, got, upper)
			}
		}
	}
}

// year is the longest an execution runs (stepfunctions-asl.md 3.1), which
// RetryDelay answers for any longer delay.
const year = 365 * 24 * time.Hour

// inferred, ASL-21
// The 8.3 formula where BackoffRate^(k-1) is past a float64, which a
// definition AWS accepts reaches: MaxAttempts goes to 99,999,999
// (stepfunctions-asl.md 3.7) and the default rate 2.0 overflows at retry
// 1,025. A zero IntervalSeconds, which AWS accepts (ASL-01, recorded
// 2026-11-03), still waits 0 s, MaxDelaySeconds still caps, and a FULL
// draw of 0 is still 0 s. AWS running that many retries is unrecorded
// (ASL-21): the expectations are the formula's.
func TestRetryDelayPastFloatRange(t *testing.T) {
	for _, tt := range []struct {
		name    string
		r       asl.Retrier
		attempt int
		jitter  float64
		want    time.Duration
	}{
		{"zero interval", asl.Retrier{IntervalSeconds: 0, BackoffRate: 2, Jitter: asl.JitterNone}, 1025, 0, 0},
		{"zero interval, last attempt AWS accepts", asl.Retrier{IntervalSeconds: 0, BackoffRate: 2, Jitter: asl.JitterNone}, 99_999_999, 0, 0},
		{"zero interval, capped", asl.Retrier{IntervalSeconds: 0, BackoffRate: 2, MaxDelaySeconds: 1, Jitter: asl.JitterNone}, 1025, 0, 0},
		{"zero interval, FULL", asl.Retrier{IntervalSeconds: 0, BackoffRate: 2, Jitter: asl.JitterFull}, 1025, 0.5, 0},
		{"zero interval, largest rate", asl.Retrier{IntervalSeconds: 0, BackoffRate: math.MaxFloat64, Jitter: asl.JitterNone}, 3, 0, 0},
		{"uncapped", asl.Retrier{IntervalSeconds: 1, BackoffRate: 2, Jitter: asl.JitterNone}, 1025, 0, year},
		{"capped", asl.Retrier{IntervalSeconds: 1, BackoffRate: 2, MaxDelaySeconds: 5, Jitter: asl.JitterNone}, 1025, 0, 5 * time.Second},
		{"FULL, uncapped", asl.Retrier{IntervalSeconds: 1, BackoffRate: 2, Jitter: asl.JitterFull}, 1025, 0.5, year},
		{"FULL, uncapped, draw 0", asl.Retrier{IntervalSeconds: 1, BackoffRate: 2, Jitter: asl.JitterFull}, 1025, 0, 0},
		{"FULL, capped", asl.Retrier{IntervalSeconds: 1, BackoffRate: 2, MaxDelaySeconds: 5, Jitter: asl.JitterFull}, 1025, 0.6, 3 * time.Second},
	} {
		if got := asl.RetryDelay(tt.r, tt.attempt, tt.jitter); got != tt.want {
			t.Errorf("%s: RetryDelay(%+v, %d, %v) = %v, want %v", tt.name, tt.r, tt.attempt, tt.jitter, got, tt.want)
		}
	}
}

// acceptedRetrier draws from every retrier without jitter that AWS accepts
// (stepfunctions-asl.md 3.7): IntervalSeconds from 0 (ASL-01), any
// BackoffRate from 1.0 up, MaxDelaySeconds unset or up to 31,622,400.
func acceptedRetrier(t *rapid.T) asl.Retrier {
	return asl.Retrier{
		ErrorEquals:     []string{"States.ALL"},
		IntervalSeconds: rapid.IntRange(0, 99_999_999).Draw(t, "interval"),
		MaxAttempts:     99_999_999,
		BackoffRate:     rapid.Float64Range(1, math.MaxFloat64).Draw(t, "backoff"),
		MaxDelaySeconds: rapid.SampledFrom([]int{0, rapid.IntRange(1, 31_622_400).Draw(t, "maxDelay")}).Draw(t, "cap"),
		Jitter:          asl.JitterNone,
	}
}

// inferred, ASL-21
// Over every accepted retrier and every attempt up to MaxAttempts' maximum,
// the delay keeps what the 8.3 formula implies wherever the power lands: it
// is within [0, one year], 0 for IntervalSeconds 0, no shorter than the
// first delay (BackoffRate is at least 1) and no shorter than the attempt
// before, and never past MaxDelaySeconds; with FULL jitter it is at most
// the delay without, and 0 for a draw of 0.
func TestRetryDelayOverAcceptedRetriers(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		r := acceptedRetrier(t)
		k := rapid.IntRange(1, 99_999_999).Draw(t, "attempt")
		got := asl.RetryDelay(r, k, 0)
		first := min(time.Duration(r.IntervalSeconds)*time.Second, year)
		if r.MaxDelaySeconds > 0 {
			first = min(first, time.Duration(r.MaxDelaySeconds)*time.Second)
		}
		if got < first || got > year {
			t.Fatalf("RetryDelay(%+v, %d) = %v, want within [%v, %v]", r, k, got, first, year)
		}
		if r.IntervalSeconds == 0 && got != 0 {
			t.Fatalf("RetryDelay(%+v, %d) = %v, want 0s for IntervalSeconds 0", r, k, got)
		}
		if r.MaxDelaySeconds > 0 && got > time.Duration(r.MaxDelaySeconds)*time.Second {
			t.Fatalf("RetryDelay(%+v, %d) = %v, want at most MaxDelaySeconds", r, k, got)
		}
		if k > 1 {
			if before := asl.RetryDelay(r, k-1, 0); before > got {
				t.Fatalf("RetryDelay(%+v, %d) = %v, shorter than attempt %d's %v", r, k, got, k-1, before)
			}
		}
		full := r
		full.Jitter = asl.JitterFull
		j := rapid.Float64Range(0, math.Nextafter(1, 0)).Draw(t, "jitter")
		if jittered := asl.RetryDelay(full, k, j); jittered < 0 || jittered > got {
			t.Fatalf("RetryDelay(%+v, %d, %v) = %v, want within [0, %v]", full, k, j, jittered, got)
		}
		if zero := asl.RetryDelay(full, k, 0); zero != 0 {
			t.Fatalf("RetryDelay(%+v, %d, 0) = %v, want 0s", full, k, zero)
		}
	})
}

// exactDelay is the documented formula in seconds:
// IntervalSeconds * BackoffRate^(k-1), capped at MaxDelaySeconds when set
// (stepfunctions-asl.md 8.3).
func exactDelay(r asl.Retrier, k int) float64 {
	d := float64(r.IntervalSeconds) * math.Pow(r.BackoffRate, float64(k-1))
	if r.MaxDelaySeconds > 0 {
		d = math.Min(d, float64(r.MaxDelaySeconds))
	}
	return d
}

func retrier(t *rapid.T, jitter asl.Jitter) asl.Retrier {
	return asl.Retrier{
		ErrorEquals:     []string{"States.ALL"},
		IntervalSeconds: rapid.IntRange(0, 100).Draw(t, "interval"),
		MaxAttempts:     10,
		BackoffRate:     1 + float64(rapid.IntRange(0, 12).Draw(t, "backoffQuarters"))/4,
		MaxDelaySeconds: rapid.SampledFrom([]int{0, rapid.IntRange(1, 10_000).Draw(t, "maxDelay")}).Draw(t, "cap"),
		Jitter:          jitter,
	}
}

// Delay sequences against the 8.3 formula. Without jitter the
// delay is the formula's value floored to whole seconds (ASL-10, recorded
// 2026-11-03); the comparison allows half a millisecond for float error at
// a whole second.
func TestRetryDelayFormula(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		r := retrier(t, asl.JitterNone)
		k := rapid.IntRange(1, 8).Draw(t, "attempt")
		want := math.Floor(exactDelay(r, k) + 0.0005)
		got := asl.RetryDelay(r, k, rapid.Float64Range(0, 0.999).Draw(t, "jitter")).Seconds()
		if math.Abs(got-want) > 0.0005 {
			t.Fatalf("RetryDelay(%+v, %d) = %vs, want %vs", r, k, got, want)
		}
	})
}

// With FULL jitter every delay lies in [0, formula].
func TestRetryDelayFullJitterProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		r := retrier(t, asl.JitterFull)
		k := rapid.IntRange(1, 8).Draw(t, "attempt")
		j := rapid.Float64Range(0, 0.999).Draw(t, "jitter")
		got := asl.RetryDelay(r, k, j).Seconds()
		if upper := exactDelay(r, k); got < 0 || got > upper+0.0005 {
			t.Fatalf("RetryDelay(%+v, %d, %v) = %vs, want within [0, %v]", r, k, j, got, upper)
		}
	})
}
