package beat

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// publishGrace is how long the broker may stay out of reach before a failed publish is an error. A task that could not be queued stays due and is tried again on the next tick, so a broker that is back within this has cost a late run and nothing else. It is several times the thirty seconds one dial may take, so no single attempt can use it up.
const publishGrace = 2 * time.Minute

// Publisher sends a task to the broker. The API's Celery publisher satisfies
// this, so the beat reuses the same queue routing: a task the Go worker
// implements goes to the Go queue, everything else to the Python one.
type Publisher interface {
	PublishRaw(ctx context.Context, taskName string, arguments []any, keywords map[string]any) error
}

// schedule is where the entries come from and where their runs are recorded. Store is the only one outside the tests.
type schedule interface {
	LastChange(ctx context.Context) (time.Time, error)
	Entries(ctx context.Context) ([]Entry, []string, error)
	MarkRun(ctx context.Context, entry Entry, now time.Time) error
}

// Scheduler is the Go replacement for celery beat running django_celery_beat's
// DatabaseScheduler. It must not run alongside the Python beat, or every
// periodic task would be queued twice.
type Scheduler struct {
	store     schedule
	publisher Publisher
	logger    *slog.Logger
	clock     func() time.Time
	// tick is how often the schedule is re-read and evaluated. Celery's beat
	// sleeps until the next due entry; polling at a fixed interval is simpler
	// and, at one minute granularity, indistinguishable.
	tick time.Duration
	// unreachableSince is the start of the tick on which the broker was first found out of reach, and zero once a publish has gone through. It is one moment for the whole schedule because every entry is published on the same connection.
	unreachableSince time.Time
}

func NewScheduler(store *Store, publisher Publisher, logger *slog.Logger) *Scheduler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Scheduler{store: store, publisher: publisher, logger: logger, clock: time.Now, tick: 5 * time.Second}
}

// Run evaluates the schedule until the context is cancelled.
func (scheduler *Scheduler) Run(ctx context.Context) error {
	var lastChange time.Time
	var reported bool
	ticker := time.NewTicker(scheduler.tick)
	defer ticker.Stop()
	for {
		changed, err := scheduler.store.LastChange(ctx)
		if err != nil {
			scheduler.logger.Error("read the schedule change marker", "error", err)
		} else if changed.After(lastChange) {
			lastChange = changed
			scheduler.logger.Info("schedule changed, reloading", "last_update", changed)
			reported = false
		}
		if err := scheduler.runDue(ctx, !reported); err != nil {
			scheduler.logger.Error("evaluate the schedule", "error", err)
		}
		reported = true
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// runDue publishes every entry whose time has come and records the run.
func (scheduler *Scheduler) runDue(ctx context.Context, reportUnsupported bool) error {
	entries, unsupported, err := scheduler.store.Entries(ctx)
	if err != nil {
		return err
	}
	if reportUnsupported {
		for _, reason := range unsupported {
			// Logged rather than skipped quietly: a schedule nobody runs is
			// worse than a noisy log.
			scheduler.logger.Error("periodic task cannot be scheduled", "reason", reason)
		}
	}
	now := scheduler.clock().UTC()
	for _, entry := range entries {
		if !entry.due(now) {
			continue
		}
		arguments, keywords := decodedArgs(entry)
		if err := scheduler.publisher.PublishRaw(ctx, entry.Task, arguments, keywords); err != nil {
			// The run is not recorded, so the entry is still due and the next tick publishes it again.
			scheduler.logger.Log(ctx, scheduler.publishFailureLevel(now, err), "publish a periodic task", "task", entry.Task, "name", entry.Name, "error", err)
			continue
		}
		scheduler.unreachableSince = time.Time{}
		if err := scheduler.store.MarkRun(ctx, entry, now); err != nil {
			// The task is already queued, so this only risks a duplicate on the
			// next tick; log it rather than dropping the run.
			scheduler.logger.Error("record a periodic task run", "name", entry.Name, "error", err)
			continue
		}
		scheduler.logger.Info("queued a periodic task", "task", entry.Task, "name", entry.Name)
	}
	return nil
}

// publishFailureLevel is the level a failed publish is logged at, which is also what decides whether it is reported: errors are, warnings are not. A broker out of reach is a warning until it has been so for publishGrace. Any other failure is an error at once, since trying again does not mend it.
func (scheduler *Scheduler) publishFailureLevel(tickStart time.Time, err error) slog.Level {
	if !brokerUnreachable(err) {
		return slog.LevelError
	}
	if scheduler.unreachableSince.IsZero() {
		scheduler.unreachableSince = tickStart
	}
	if scheduler.clock().Sub(scheduler.unreachableSince) >= publishGrace {
		return slog.LevelError
	}
	return slog.LevelWarn
}

// brokerUnreachable reports whether err is the connection to the broker failing, as opposed to the broker or the encoder refusing the message: a dial that timed out, was refused or found no address, or a connection that was lost or that the broker closed because it is stopping.
func brokerUnreachable(err error) bool {
	var network net.Error
	if errors.As(err, &network) || errors.Is(err, amqp.ErrClosed) {
		return true
	}
	var protocol *amqp.Error
	if !errors.As(err, &protocol) {
		return false
	}
	// amqp091 turns whatever broke the socket into a frame error of its own, keeping only the text.
	return protocol.Code == amqp.ConnectionForced || protocol.Code == amqp.FrameError && !protocol.Server
}
