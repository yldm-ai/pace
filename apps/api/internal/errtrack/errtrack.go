// Package errtrack reports this installation's server errors to the Sentry project its operator names in SENTRY_DSN. Nothing is reported by default: with the variable unset there is no client, no handler, no middleware and no connection to anywhere.
//
// It hooks in at two places and no call site knows about it: a slog handler that reports every record at slog.LevelError (the worker, the beat and the live server log that way), and a gin middleware that reports the error behind a 5xx answer and any panic (the API).
//
// A report says what the code says and nothing of the installation's data: the message, which is a constant of the code; the Go types of the error, with PostgreSQL's SQLSTATE, the name of a table it says does not exist, the reply code of a broker error, or the status another service answered; the method and the route's template, never the path; the name of the task; and the functions, files and lines of the stack. An error's text, a panic's value and every other attribute, which may name a person, a page or a workspace, stay in the log.
package errtrack

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/gin-gonic/gin"
)

const (
	// FlushWait is how long a process that is about to exit waits for its last reports.
	FlushWait = 2 * time.Second
	// repeatAfter is how long an error stays quiet after it was reported, so one that every request hits is reported now and then rather than each time.
	repeatAfter = 5 * time.Minute
	// maxKinds bounds the kinds of errors remembered for that; at the bound they are forgotten.
	maxKinds = 256
	// causeKey is where Cause leaves the error a request failed on.
	causeKey = "errtrack.cause"
)

// Options is what a Client reports as.
type Options struct {
	// DSN is the Sentry project's DSN. Empty reports nothing.
	DSN         string
	Environment string
	Release     string
	// Process is the command reporting, "pace-api" for one. It stands in for the host's name, which the SDK would send otherwise.
	Process string
}

// Client reports errors in the background. A nil Client reports nothing, and every method may be called on one.
type Client struct {
	sentry *sentry.Client
	mu     sync.Mutex
	// last is when each kind of error was last reported.
	last map[string]time.Time
	now  func() time.Time
}

// FromEnv is the client SENTRY_DSN, SENTRY_ENVIRONMENT and SENTRY_RELEASE describe, or nil when there is no DSN. A DSN that is not one is logged and leaves reporting off: a typo in an optional setting is no reason for the installation not to start.
func FromEnv(process string) *Client {
	client, err := New(Options{
		DSN:         strings.TrimSpace(os.Getenv("SENTRY_DSN")),
		Environment: firstSet("production", "SENTRY_ENVIRONMENT"),
		// The binaries are not stamped with the release they belong to, so whoever deploys them says it.
		Release: "pace@" + firstSet("unknown", "SENTRY_RELEASE", "APP_VERSION"),
		Process: process,
	})
	if err != nil {
		slog.Error("error reporting is off", "error", err)
	}
	return client
}

// firstSet is the first of the environment variables that is set to something, and fallback when none is.
func firstSet(fallback string, names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return fallback
}

// New is a client of the project at o.DSN, or nil when it is empty.
func New(o Options) (*Client, error) {
	if o.DSN == "" {
		return nil, nil
	}
	client, err := sentry.NewClient(sentry.ClientOptions{
		Dsn:         o.DSN,
		Environment: o.Environment,
		Release:     o.Release,
		ServerName:  o.Process,
		// Every error is reported; no trace, profile, log or breadcrumb is.
		SampleRate:       1,
		EnableTracing:    false,
		TracesSampleRate: 0,
		MaxBreadcrumbs:   -1,
		DataCollection:   nothing(),
		// The default integrations add the machine, the module list and the SENTRY_TAGS_* environment.
		Integrations: func([]sentry.Integration) []sentry.Integration { return nil },
		BeforeSend:   scrub,
	})
	if err != nil {
		// The SDK's own error quotes the DSN.
		return nil, errors.New("SENTRY_DSN is not a valid DSN")
	}
	return &Client{sentry: client, last: map[string]time.Time{}, now: time.Now}, nil
}

// Close waits for the reports being sent, for at most wait.
func (c *Client) Close(wait time.Duration) {
	if c != nil {
		c.sentry.Flush(wait)
	}
}

// Report reports err under message, which has to be a constant of the code.
func (c *Client) Report(message string, err error) {
	if c != nil {
		c.report(failure{message: message, err: err})
	}
}

// Repanic is to be deferred. It reports the panic it finds and raises it again, so a crash stays a crash. Without a client it does not touch the panic at all.
func (c *Client) Repanic(message, task string) {
	if c == nil {
		return
	}
	value := recover()
	if value == nil {
		return
	}
	err, _ := value.(error)
	c.report(failure{message: message, err: err, task: task, panicked: true})
	c.Close(FlushWait)
	panic(value)
}

// Handler is next, also reporting each record at slog.LevelError or above.
func (c *Client) Handler(next slog.Handler) slog.Handler {
	if c == nil {
		return next
	}
	return &handler{Handler: next, client: c}
}

type handler struct {
	slog.Handler
	client *Client
	// task is the "task" attribute the logger was made with, which is how the worker names the task a line is about.
	task string
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	task := h.task
	for _, attr := range attrs {
		if attr.Key == "task" {
			task = attr.Value.String()
		}
	}
	return &handler{Handler: h.Handler.WithAttrs(attrs), client: h.client, task: task}
}

func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{Handler: h.Handler.WithGroup(name), client: h.client, task: h.task}
}

func (h *handler) Handle(ctx context.Context, record slog.Record) error {
	if record.Level >= slog.LevelError {
		f := failure{message: record.Message, task: h.task}
		record.Attrs(func(attr slog.Attr) bool {
			switch attr.Key {
			case "error":
				f.err, _ = attr.Value.Any().(error)
			case "task":
				f.task = attr.Value.String()
			}
			return true
		})
		h.client.report(f)
	}
	return h.Handler.Handle(ctx, record)
}

// Cause notes the error a request failed on for Middleware, for the handlers that log it themselves rather than hand it to gin.
func Cause(c *gin.Context, err error) { c.Set(causeKey, err) }

// Middleware reports the error behind each 5xx answer, taken from Cause or from gin's own list, and every panic, which it raises again for the recovery outside it to answer as before. It goes inside gin.Recovery.
//
// A 5xx nobody gave an error for is not reported. Those are answers written on purpose: a readiness probe, a model provider that refused, the generic action upstream never configured.
func (c *Client) Middleware() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		if c == nil {
			return
		}
		defer func() {
			value := recover()
			if value == nil {
				return
			}
			err, _ := value.(error)
			// These three are a client that went away, which gin's own recovery tells apart as well.
			if !errors.Is(err, http.ErrAbortHandler) && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
				c.report(failure{message: "panic in a request", err: err, method: ctx.Request.Method, route: ctx.FullPath(), panicked: true})
			}
			panic(value)
		}()
		ctx.Next()

		if ctx.Writer.Status() < http.StatusInternalServerError || errors.Is(ctx.Request.Context().Err(), context.Canceled) {
			return
		}
		var err error
		if noted, ok := ctx.Get(causeKey); ok {
			err, _ = noted.(error)
		} else if last := ctx.Errors.Last(); last != nil {
			err = last.Err
		}
		if err != nil {
			c.report(failure{message: "request failed", err: err, method: ctx.Request.Method, route: ctx.FullPath()})
		}
	}
}

// failure is what is known about one error. Everything but err, of which only the types are used, is a constant of the code.
type failure struct {
	message       string
	err           error
	method, route string
	task          string
	panicked      bool
}

// taskName is what a task's name looks like. The beat reads names from a table an operator can edit, so anything else is left out.
var taskName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]{0,199}$`)

func (c *Client) report(f failure) {
	if !f.panicked && expected(f.err) {
		return
	}
	if !taskName.MatchString(f.task) {
		f.task = ""
	}
	kind, trace := Kind(f.err), stack()
	key := []string{f.message, f.method, f.route, f.task, kind}
	if f.panicked {
		key = append(key, origin(trace))
	}
	if !c.first(strings.Join(key, "|")) {
		return
	}
	handled := !f.panicked
	event := sentry.NewEvent()
	event.Level = sentry.LevelError
	event.Transaction = strings.TrimSpace(f.method + " " + f.route)
	event.Exception = []sentry.Exception{{
		Type:       f.message,
		Value:      strings.Join(strings.Fields(strings.Join([]string{f.method, f.route, f.task, kind}, " ")), " "),
		Mechanism:  &sentry.Mechanism{Type: "generic", Handled: &handled},
		Stacktrace: trace,
	}}
	event.Tags = map[string]string{}
	for name, value := range map[string]string{"route": f.route, "task": f.task} {
		if value != "" {
			event.Tags[name] = value
		}
	}
	// Every request's error is reported from the same line, so by their stacks they would all be one issue. A panic's stack holds where it happened.
	if !f.panicked {
		event.Fingerprint = key
	}
	c.sentry.CaptureEvent(event, nil, nil)
}

// expected is an error that is no fault of this server's: a caller that went away, another service refusing what was asked of it, and a feature the operator has not configured.
func expected(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || strings.HasSuffix(err.Error(), "is not configured") {
		return true
	}
	var answered interface{ HTTPStatus() int }
	return errors.As(err, &answered) && answered.HTTPStatus() >= 400 && answered.HTTPStatus() < 500
}

// first reports whether kind was not reported within repeatAfter, and notes that it is now.
func (c *Client) first(kind string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if at, ok := c.last[kind]; ok && now.Sub(at) < repeatAfter {
		return false
	}
	if len(c.last) >= maxKinds {
		clear(c.last)
	}
	c.last[kind] = now
	return true
}
