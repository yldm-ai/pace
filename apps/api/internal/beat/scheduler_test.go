package beat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"reflect"
	"syscall"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/yldm-tech/pace/apps/api/internal/errtrack"
)

const sweepTask = "plane.bgtasks.email_notification_task.stack_email_notification"

// memorySchedule keeps the entries in memory and records a run the way Store does.
type memorySchedule struct{ entries []Entry }

func (memory *memorySchedule) LastChange(context.Context) (time.Time, error) {
	return time.Time{}, nil
}

func (memory *memorySchedule) Entries(context.Context) ([]Entry, []string, error) {
	return append([]Entry(nil), memory.entries...), nil, nil
}

func (memory *memorySchedule) MarkRun(_ context.Context, entry Entry, now time.Time) error {
	for index := range memory.entries {
		if memory.entries[index].ID == entry.ID {
			memory.entries[index].LastRunAt = &now
			memory.entries[index].TotalRunCount++
		}
	}
	return nil
}

// broker fails every publish with err while it is set, and each attempt takes the time a dial would.
type broker struct {
	err     error
	takes   time.Duration
	now     *time.Time
	reached []string
}

func (b *broker) PublishRaw(_ context.Context, taskName string, _ []any, _ map[string]any) error {
	*b.now = b.now.Add(b.takes)
	if b.err != nil {
		return b.err
	}
	b.reached = append(b.reached, taskName)
	return nil
}

// levels keeps the level of each failed publish.
type levels struct {
	slog.Handler
	seen []slog.Level
}

func (l *levels) Handle(_ context.Context, record slog.Record) error {
	if record.Message == "publish a periodic task" {
		l.seen = append(l.seen, record.Level)
	}
	return nil
}

func (l *levels) take() []slog.Level {
	seen := l.seen
	l.seen = nil
	return seen
}

// sweepScheduler has the five-minute sweep last run at 09:35 and the clock at 09:40, so it is due.
func sweepScheduler(t *testing.T) (*Scheduler, *memorySchedule, *broker, *levels, *time.Time) {
	t.Helper()
	spec, err := parseCrontab("*/5", "*", "*", "*", "*", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 25, 9, 40, 0, 0, time.UTC)
	lastRun := now.Add(-5 * time.Minute)
	memory := &memorySchedule{entries: []Entry{{ID: 1, Name: "sweep", Task: sweepTask, Enabled: true, LastRunAt: &lastRun, Crontab: &spec}}}
	link := &broker{now: &now}
	logged := &levels{Handler: slog.DiscardHandler}
	scheduler := NewScheduler(nil, link, slog.New(enabled{logged}))
	scheduler.store = memory
	scheduler.clock = func() time.Time { return now }
	return scheduler, memory, link, logged, &now
}

// enabled lets every level through to levels, which the discarding handler would not.
type enabled struct{ *levels }

func (enabled) Enabled(context.Context, slog.Level) bool { return true }

func tick(t *testing.T, scheduler *Scheduler) {
	t.Helper()
	if err := scheduler.runDue(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}

// dialTimeout is a real one, wrapped the way the publisher wraps it.
func dialTimeout(t *testing.T) error {
	t.Helper()
	_, err := net.DialTimeout("tcp", "127.0.0.1:9", time.Nanosecond)
	if err == nil {
		t.Fatal("a dial with no time to connect connected")
	}
	return fmt.Errorf("connect to Celery broker: %w", err)
}

func TestAPublishThatTimesOutIsTriedAgainOnTheNextTick(t *testing.T) {
	scheduler, memory, link, logged, now := sweepScheduler(t)
	link.err, link.takes = dialTimeout(t), 30*time.Second

	tick(t, scheduler)
	if got := logged.take(); !reflect.DeepEqual(got, []slog.Level{slog.LevelWarn}) {
		t.Fatalf("the first timeout was logged at %v, want one warning", got)
	}
	if memory.entries[0].TotalRunCount != 0 {
		t.Fatal("a run that was never queued was recorded")
	}

	link.err, link.takes = nil, 0
	*now = now.Add(5 * time.Second)
	tick(t, scheduler)
	if !reflect.DeepEqual(link.reached, []string{sweepTask}) {
		t.Fatalf("queued %v once the broker was back, want the sweep", link.reached)
	}
	*now = now.Add(5 * time.Second)
	tick(t, scheduler)
	if len(link.reached) != 1 || memory.entries[0].TotalRunCount != 1 {
		t.Fatalf("the late run was queued %d times and recorded %d times, want once", len(link.reached), memory.entries[0].TotalRunCount)
	}
	if got := logged.take(); got != nil {
		t.Fatalf("a publish that went through was logged as failed at %v", got)
	}
}

func TestABrokerThatStaysOutOfReachIsAnError(t *testing.T) {
	scheduler, _, link, logged, now := sweepScheduler(t)
	link.err, link.takes = dialTimeout(t), 30*time.Second

	// Each attempt is thirty seconds of dialling and five until the next tick, so the attempts end 30, 65, 100 and 135 seconds in.
	for range 4 {
		tick(t, scheduler)
		*now = now.Add(5 * time.Second)
	}
	want := []slog.Level{slog.LevelWarn, slog.LevelWarn, slog.LevelWarn, slog.LevelError}
	if got := logged.take(); !reflect.DeepEqual(got, want) {
		t.Fatalf("logged at %v, want %v", got, want)
	}

	// A publish that goes through ends the outage, so the next one starts from a warning again.
	link.err, link.takes = nil, 0
	tick(t, scheduler)
	*now = now.Add(5 * time.Minute)
	link.err = dialTimeout(t)
	tick(t, scheduler)
	if got := logged.take(); !reflect.DeepEqual(got, []slog.Level{slog.LevelWarn}) {
		t.Fatalf("the first timeout of a new outage was logged at %v, want one warning", got)
	}
}

func TestAFailureThatIsNotTheConnectionIsAnErrorAtOnce(t *testing.T) {
	scheduler, _, link, logged, _ := sweepScheduler(t)
	link.err = fmt.Errorf("declare Celery queue: %w", &amqp.Error{Code: amqp.PreconditionFailed, Server: true})
	tick(t, scheduler)
	if got := logged.take(); !reflect.DeepEqual(got, []slog.Level{slog.LevelError}) {
		t.Fatalf("logged at %v, want one error", got)
	}
}

func TestBrokerUnreachable(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"dial timeout", dialTimeout(t), true},
		{"refused", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, true},
		{"no address", &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", IsNotFound: true}}, true},
		{"connection already closed", amqp.ErrClosed, true},
		{"connection lost while waiting for an answer", &amqp.Error{Code: amqp.FrameError, Reason: "EOF"}, true},
		{"broker stopping", &amqp.Error{Code: amqp.ConnectionForced, Server: true}, true},
		{"broker rejected a frame", &amqp.Error{Code: amqp.FrameError, Server: true}, false},
		{"credentials", amqp.ErrCredentials, false},
		{"queue declared differently", &amqp.Error{Code: amqp.PreconditionFailed, Server: true}, false},
		{"message that does not encode", errors.New("encode Celery task"), false},
	} {
		if got := brokerUnreachable(fmt.Errorf("publish: %w", test.err)); got != test.want {
			t.Errorf("%s: unreachable = %v, want %v", test.name, got, test.want)
		}
	}
}

// The kind is all a report says of an error, and this one can only be a dial: a timeout once connected is a *poll.DeadlineExceededError, and a failed lookup has a *net.DNSError in it.
func TestADialTimeoutIsReportedAsOne(t *testing.T) {
	if got := errtrack.Kind(dialTimeout(t)); got != "*net.OpError: *net.timeoutError" {
		t.Fatalf("kind = %q", got)
	}
}
