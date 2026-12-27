package errtrack

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/getsentry/sentry-go"
	"github.com/jackc/pgx/v5/pgconn"
	amqp "github.com/rabbitmq/amqp091-go"
)

var sqlState = regexp.MustCompile(`^[0-9A-Z]{5}$`)

// undefinedTable is the SQLSTATE of a query that names a table the database does not have.
const undefinedTable = "42P01"

// missingRelation is the whole message PostgreSQL gives that error. The name has to be a plain lower-case identifier, which is what every table of the schema is called and what an address, a URL or a sentence is not. A server that answers in another language does not match, and its name is left out.
var missingRelation = regexp.MustCompile(`^relation "([a-z_][a-z0-9_]{0,62})" does not exist$`)

// Kind is the Go types err wraps, outermost first, with the SQLSTATE of a PostgreSQL error, the reply code of a broker error and the status another service answered. It is never an error's text; an error that is nothing but text has no kind.
//
// The one thing read out of a text is the name of a table that does not exist. It comes from the query, so it is a constant of the code like the rest, and without it the report does not say what is missing.
func Kind(err error) string {
	var kinds []string
	var walk func(error)
	walk = func(err error) {
		if err == nil || len(kinds) >= 8 {
			return
		}
		switch kind := fmt.Sprintf("%T", err); kind {
		case "*fmt.wrapError", "*fmt.wrapErrors", "*errors.errorString", "*errors.joinError":
		default:
			kinds = append(kinds, kind)
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			walk(wrapped.Unwrap())
		case interface{ Unwrap() []error }:
			for _, each := range wrapped.Unwrap() {
				walk(each)
			}
		}
	}
	walk(err)
	var sql interface{ SQLState() string }
	if errors.As(err, &sql) && sqlState.MatchString(sql.SQLState()) {
		kinds = append(kinds, "SQLSTATE "+sql.SQLState())
	}
	var postgres *pgconn.PgError
	if errors.As(err, &postgres) && postgres.Code == undefinedTable {
		if name := missingRelation.FindStringSubmatch(postgres.Message); name != nil {
			kinds = append(kinds, "no relation "+name[1])
		}
	}
	var broker *amqp.Error
	if errors.As(err, &broker) {
		kinds = append(kinds, amqpReply(broker))
	}
	var answered interface{ HTTPStatus() int }
	if errors.As(err, &answered) && answered.HTTPStatus() > 0 {
		kinds = append(kinds, fmt.Sprintf("status %d", answered.HTTPStatus()))
	}
	return strings.Join(kinds, ": ")
}

// amqpReplies are the names AMQP 0-9-1 gives its reply codes.
var amqpReplies = map[int]string{
	amqp.ContentTooLarge:    "CONTENT_TOO_LARGE",
	amqp.NoRoute:            "NO_ROUTE",
	amqp.NoConsumers:        "NO_CONSUMERS",
	amqp.ConnectionForced:   "CONNECTION_FORCED",
	amqp.InvalidPath:        "INVALID_PATH",
	amqp.AccessRefused:      "ACCESS_REFUSED",
	amqp.NotFound:           "NOT_FOUND",
	amqp.ResourceLocked:     "RESOURCE_LOCKED",
	amqp.PreconditionFailed: "PRECONDITION_FAILED",
	amqp.FrameError:         "FRAME_ERROR",
	amqp.SyntaxError:        "SYNTAX_ERROR",
	amqp.CommandInvalid:     "COMMAND_INVALID",
	amqp.ChannelError:       "CHANNEL_ERROR",
	amqp.UnexpectedFrame:    "UNEXPECTED_FRAME",
	amqp.ResourceError:      "RESOURCE_ERROR",
	amqp.NotAllowed:         "NOT_ALLOWED",
	amqp.NotImplemented:     "NOT_IMPLEMENTED",
	amqp.InternalError:      "INTERNAL_ERROR",
}

// socketEnds are the ways a connection breaks, by how the client's text for it ends. The text itself holds both addresses.
var socketEnds = []string{"EOF", "i/o timeout", "connection reset by peer", "broken pipe"}

// amqpReply is the code of a broker error, its name, and which side raised it. The reason text is left out, since it names queues, hosts and users; of a socket that broke, which the client reports as a frame error, it says how.
func amqpReply(err *amqp.Error) string {
	reply := fmt.Sprintf("AMQP %d", err.Code)
	if name := amqpReplies[err.Code]; name != "" {
		reply += " " + name
	}
	if err.Server {
		return reply + " from the broker"
	}
	reply += " from the client"
	if err.Code == amqp.FrameError {
		for _, end := range socketEnds {
			if strings.HasSuffix(err.Reason, end) {
				return reply + ": " + end
			}
		}
	}
	return reply
}

// stack is the calling goroutine's stack without this package's and slog's own frames. The frames of a panic are still on it while a deferred function reports it.
func stack() *sentry.Stacktrace {
	trace := sentry.NewStacktrace()
	if trace == nil {
		return nil
	}
	kept := trace.Frames[:0]
	for _, frame := range trace.Frames {
		if frame.Module == "log/slog" || strings.HasSuffix(frame.Module, "/internal/errtrack") && !strings.HasSuffix(file(frame), "_test.go") {
			continue
		}
		frame.InApp = strings.Contains(frame.Module, "/pace/") || frame.Module == "main"
		kept = append(kept, frame)
	}
	trace.Frames = kept
	return trace
}

// file is the frame's source file. A build with -trimpath leaves no absolute path, and the SDK then sets the other field.
func file(frame sentry.Frame) string {
	if frame.AbsPath != "" {
		return frame.AbsPath
	}
	return frame.Filename
}

// origin is the innermost function of this repository on the stack, which tells two panics on one route apart.
func origin(trace *sentry.Stacktrace) string {
	if trace == nil {
		return ""
	}
	for i := len(trace.Frames) - 1; i >= 0; i-- {
		if trace.Frames[i].InApp {
			return trace.Frames[i].Module + "." + trace.Frames[i].Function
		}
	}
	return ""
}

// nothing has the SDK collect nothing by itself: no user, header, cookie, query or body.
func nothing() *sentry.DataCollection {
	off := &sentry.KeyValueCollectionBehavior{Mode: sentry.CollectionOff}
	return &sentry.DataCollection{
		UserInfo:    sentry.Set(false),
		Cookies:     off,
		HTTPHeaders: &sentry.HeaderCollectionConfig{Request: off, Response: off},
		HTTPBodies:  []sentry.BodyType{},
		QueryParams: off,
	}
}

// private matches what no constant of the code holds: an email address, a URL, an IPv4 address, a UUID, and a long number.
var private = regexp.MustCompile(`[^\s@"'<>()]+@[^\s@"'<>()]+|[A-Za-z][A-Za-z0-9+.-]*://\S+|\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b|\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b|\b\d{6,}\b`)

// scrub is the last look at an event before it is sent. report puts none of this in one; should a later change or a new version of the SDK, it still does not leave the server.
func scrub(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	clean := func(text string) string { return private.ReplaceAllString(text, "[redacted]") }
	event.User = sentry.User{}
	event.Request = nil
	event.Breadcrumbs = nil
	event.Contexts = nil
	event.Modules = nil
	event.Attachments = nil
	event.Message = clean(event.Message)
	event.Transaction = clean(event.Transaction)
	for i := range event.Fingerprint {
		event.Fingerprint[i] = clean(event.Fingerprint[i])
	}
	for i := range event.Exception {
		exception := &event.Exception[i]
		exception.Type, exception.Value = clean(exception.Type), clean(exception.Value)
		if exception.Stacktrace == nil {
			continue
		}
		for j := range exception.Stacktrace.Frames {
			frame := &exception.Stacktrace.Frames[j]
			frame.Vars, frame.PreContext, frame.ContextLine, frame.PostContext = nil, nil, "", nil
		}
	}
	return event
}
