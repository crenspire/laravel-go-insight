package insight

import (
	"context"
	"strconv"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/queue"
	"go.laravel.com/schedule"
)

// listeners are the event listeners that record jobs and scheduled tasks and
// write their batches.
func (i *Insight) listeners() []laravel.Listener {
	return []laravel.Listener{
		laravel.Listen(i.jobProcessed),
		laravel.Listen(i.taskStarting),
		laravel.Listen(i.taskFinished),
		laravel.Listen(i.taskSkipped),
	}
}

// jobProcessed records a job attempt, which a worker dispatches after each
// attempt, and writes the attempt's batch. Jobs on the sync connection
// dispatch no JobProcessed, so their entries join the batch that dispatched
// them when that is a request, and are otherwise written by the flush tick.
func (i *Insight) jobProcessed(ctx context.Context, e queue.JobProcessed) error {
	key := "job:" + string(e.Job.ID)
	if i.cfg.Watchers.Jobs && recording(ctx) {
		b := i.rec.opened(key)
		content := map[string]any{
			"name":        e.Job.Name,
			"id":          string(e.Job.ID),
			"connection":  e.Job.Connection,
			"queue":       e.Job.Queue,
			"attempt":     e.Job.Attempt,
			"outcome":     e.Outcome.String(),
			"duration_ms": float64(e.Duration.Microseconds()) / 1000,
		}
		tags := []string{"job:" + e.Job.Name, e.Outcome.String()}
		i.rec.record(b, time.Now().Add(-e.Duration), TypeJob, content, tags, family(e.Job.Name))
	}
	i.rec.finish(key)
	i.flushAfter(ctx)

	return nil
}

// taskStarting opens the batch of a scheduled task, so it is sampled once.
func (i *Insight) taskStarting(ctx context.Context, e schedule.TaskStarting) error {
	if recording(ctx) && !i.ignoresCommand(e.Task.Name) {
		i.rec.opened("task:" + e.Task.Name)
	}

	return nil
}

// taskFinished records a scheduled task's run and writes its batch.
func (i *Insight) taskFinished(ctx context.Context, e schedule.TaskFinished) error {
	result := e.Result
	key := "task:" + result.Task.Name
	if i.ignoresCommand(result.Task.Name) {
		return nil
	}
	if i.cfg.Watchers.Schedule && recording(ctx) {
		content := i.taskContent(result.Task)
		content["exit_code"] = result.ExitCode
		content["duration_ms"] = float64(result.Duration.Microseconds()) / 1000
		content["output"] = result.Output
		outcome := "finished"
		if result.Err != nil {
			outcome = "failed"
			content["error"] = result.Err.Error()
		}
		content["outcome"] = outcome
		i.rec.record(i.rec.opened(key), time.Now().Add(-result.Duration), TypeSchedule, content, []string{outcome, "exit:" + strconv.Itoa(result.ExitCode)}, family(result.Task.Name))
	}
	i.rec.finish(key)
	i.flushAfter(ctx)

	return nil
}

// taskSkipped records a due task that a check, window, or lock kept from
// running.
func (i *Insight) taskSkipped(ctx context.Context, e schedule.TaskSkipped) error {
	if !i.cfg.Watchers.Schedule || !recording(ctx) || i.ignoresCommand(e.Task.Name) {
		return nil
	}
	key := "task:" + e.Task.Name
	content := i.taskContent(e.Task)
	content["outcome"] = "skipped"
	i.rec.record(i.rec.opened(key), time.Now(), TypeSchedule, content, []string{"skipped"}, family(e.Task.Name))
	i.rec.finish(key)
	i.flushAfter(ctx)

	return nil
}

// taskContent describes a scheduled task.
func (i *Insight) taskContent(task schedule.TaskInfo) map[string]any {
	return map[string]any{
		"name":       task.Name,
		"command":    task.CommandLine(""),
		"expression": task.Expression,
	}
}
