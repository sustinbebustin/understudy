package asl

import (
	"cmp"
	"fmt"
	"slices"
)

// Unsound names the first way x breaks what Step keeps true of an execution
// between events; "" when it breaks none. A timer, task or run left behind
// writes no history event, so the generated runs check this after every step
// as well as the history.
//
// Before Start and after the outcome nothing is armed, in flight or running.
// While the execution runs:
//
//   - timer, task and run ids rise and stay at or below the last one handed
//     out, and one timer is the deadline;
//   - a task in flight and its timeout timer name each other;
//   - the top level, and every branch or iteration a run started and has no
//     result for, holds exactly one thing in progress: a step, wait or retry
//     timer, a task in flight, or a nested run. Nothing is in progress
//     anywhere else;
//   - a run's counters agree with that: launched = running + finished,
//     finished results are kept, no more run at once than its limit, and none
//     waits while the limit leaves room.
func (x Execution) Unsound() string {
	if !x.started || x.outcome != nil {
		if len(x.timers)+len(x.tasks)+len(x.runs) > 0 {
			return fmt.Sprintf("an execution that is not running holds %d timers, %d tasks and %d runs", len(x.timers), len(x.tasks), len(x.runs))
		}
		return ""
	}
	if problem := x.unsoundIDs(); problem != "" {
		return problem
	}
	if problem := x.unsoundTimeouts(); problem != "" {
		return problem
	}
	held, problem := x.inProgress()
	if problem != "" {
		return problem
	}
	if n := held[frame{}]; n != 1 {
		return fmt.Sprintf("the top level holds %d things in progress, want 1", n)
	}
	for i := range x.runs {
		if problem := x.runs[i].unsound(held); problem != "" {
			return problem
		}
	}
	return ""
}

// unsoundIDs checks that ids rise and are ones the execution handed out.
func (x Execution) unsoundIDs() string {
	rising := func(what string, last int64, ids []int64) string {
		if !slices.IsSorted(ids) || len(slices.Compact(slices.Clone(ids))) != len(ids) || (len(ids) > 0 && (ids[0] < 1 || ids[len(ids)-1] > last)) {
			return fmt.Sprintf("the %s ids %v do not rise from 1 to the last one handed out, %d", what, ids, last)
		}
		return ""
	}
	timers := make([]int64, len(x.timers))
	for i, t := range x.timers {
		timers[i] = int64(t.id)
	}
	tasks := make([]int64, len(x.tasks))
	for i := range x.tasks {
		tasks[i] = int64(x.tasks[i].invoke.Task)
	}
	runs := make([]int64, len(x.runs))
	for i := range x.runs {
		runs[i] = x.runs[i].id
	}
	return cmp.Or(rising("timer", int64(x.lastTimer), timers), rising("task", int64(x.lastTask), tasks), rising("run", x.lastRun, runs))
}

// unsoundTimeouts checks the deadline, and that tasks in flight and task
// timeout timers pair up.
func (x Execution) unsoundTimeouts() string {
	deadlines := 0
	timeouts := map[TimerID]TaskID{}
	for _, t := range x.timers {
		switch j := t.job.(type) {
		case deadlineJob:
			deadlines++
		case taskTimeoutJob:
			timeouts[t.id] = j.task
		case stepJob, waitJob, retryJob, runRetryJob:
		}
	}
	if deadlines != 1 {
		return fmt.Sprintf("%d deadline timers are armed, want 1", deadlines)
	}
	for i := range x.tasks {
		t := &x.tasks[i]
		if task, armed := timeouts[t.timer]; !armed || task != t.invoke.Task {
			return fmt.Sprintf("task %d in flight has no timeout timer %d armed for it", t.invoke.Task, t.timer)
		}
		delete(timeouts, t.timer)
	}
	if len(timeouts) > 0 {
		return fmt.Sprintf("timeout timers are armed for tasks that are not in flight (timer: task): %v", timeouts)
	}
	return ""
}

// inProgress counts, per frame, the framed timers, tasks in flight and
// nested runs; it fails on one in a frame that cannot hold it.
func (x Execution) inProgress() (held map[frame]int, problem string) {
	held = map[frame]int{}
	hold := func(what string, fr frame) string {
		if fr.run != 0 {
			i := slices.IndexFunc(x.runs, func(r run) bool { return r.id == fr.run })
			if i < 0 {
				return fmt.Sprintf("%s is in progress in run %d, which is not running", what, fr.run)
			}
			if r := x.runs[i]; fr.index < 0 || fr.index >= r.launched || fr.index >= len(r.results) || r.results[fr.index] != nil {
				return fmt.Sprintf("%s is in progress at index %d of run %d, which has not started it or has its result", what, fr.index, fr.run)
			}
		}
		held[fr]++
		return ""
	}
	for _, t := range x.timers {
		if fr, framed := jobFrame(t.job); framed {
			if problem := hold(fmt.Sprintf("timer %d", t.id), fr); problem != "" {
				return nil, problem
			}
		}
	}
	for i := range x.tasks {
		if problem := hold(fmt.Sprintf("task %d", x.tasks[i].invoke.Task), x.tasks[i].fr); problem != "" {
			return nil, problem
		}
	}
	for i := range x.runs {
		if problem := hold(fmt.Sprintf("run %d", x.runs[i].id), x.runs[i].fr); problem != "" {
			return nil, problem
		}
	}
	return held, ""
}

// unsound checks r's counters against held, what is in progress per frame.
func (r *run) unsound(held map[frame]int) string {
	kept, running := 0, 0
	for i := range r.results {
		if r.results[i] != nil {
			kept++
		}
		n := held[frame{run: r.id, index: i}]
		if n > 1 {
			return fmt.Sprintf("index %d of run %d holds %d things in progress, want at most 1", i, r.id, n)
		}
		running += n
	}
	switch {
	case len(r.results) != len(r.inputs):
		return fmt.Sprintf("run %d has %d inputs and %d result slots", r.id, len(r.inputs), len(r.results))
	case r.launched != r.running+r.finished || r.finished != kept || r.running != running:
		return fmt.Sprintf("run %d counts %d launched, %d running and %d finished, but holds %d in progress and %d results", r.id, r.launched, r.running, r.finished, running, kept)
	case r.running > r.limit:
		return fmt.Sprintf("run %d runs %d at once, past its limit of %d", r.id, r.running, r.limit)
	case r.launched < len(r.inputs) && r.running < r.limit:
		return fmt.Sprintf("run %d runs %d of the %d its limit allows while %d wait", r.id, r.running, r.limit, len(r.inputs)-r.launched)
	}
	return ""
}
