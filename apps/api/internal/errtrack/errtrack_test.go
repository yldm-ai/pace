package errtrack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
	amqp "github.com/rabbitmq/amqp091-go"
)

// project is a Sentry project that keeps what it was sent.
type project struct {
	mu   sync.Mutex
	sent []string
}

func (p *project) all() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sent...)
}

func newProject(t *testing.T) (*Client, *project) {
	t.Helper()
	p := &project{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.sent = append(p.sent, string(body))
		p.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(server.Close)
	client, err := New(Options{DSN: strings.Replace(server.URL, "http://", "http://public@", 1) + "/1", Environment: "test", Release: "pace@1.2.3", Process: "pace-worker"})
	if err != nil {
		t.Fatal(err)
	}
	return client, p
}

// reports is what do had sent, and the log it wrote.
func reports(t *testing.T, do func(client *Client, logger *slog.Logger)) ([]string, string) {
	t.Helper()
	client, p := newProject(t)
	var out bytes.Buffer
	do(client, slog.New(client.Handler(slog.NewTextHandler(&out, nil))))
	client.Close(5 * time.Second)
	return p.all(), out.String()
}

func contains(t *testing.T, text string, wanted ...string) {
	t.Helper()
	for _, want := range wanted {
		if !strings.Contains(text, want) {
			t.Errorf("%q is not in %s", want, text)
		}
	}
}

func lacks(t *testing.T, text string, unwanted ...string) {
	t.Helper()
	for _, private := range unwanted {
		if strings.Contains(text, private) {
			t.Errorf("%q leaked into %s", private, text)
		}
	}
}

func count(t *testing.T, sent []string, want int) {
	t.Helper()
	if len(sent) != want {
		t.Fatalf("%d reports, want %d: %v", len(sent), want, sent)
	}
}

// fields the SDK fills in when it is left to.
var fields = []string{`"contexts"`, `"modules"`, `"breadcrumbs"`, `"request":`, `"user":`, `"ip_address"`, `"headers"`, `"cookies"`, `"query_string"`}

func duplicate() error {
	return fmt.Errorf("save mika@example.com: %w", &pgconn.PgError{Code: "23505", Message: "duplicate key", Detail: "Key (email)=(mika@example.com) already exists."})
}

func TestALogLineIsReportedWithoutItsData(t *testing.T) {
	sent, out := reports(t, func(_ *Client, logger *slog.Logger) {
		logger.With("task", "plane.bgtasks.send_email", "task_id", "tsk_77").Error("task failed", "error", duplicate(), "issue", "iss_1", "receiver", "usr_9", "url", "https://pace.example/acme?token=s3cret", "ip", "203.0.113.9")
	})
	count(t, sent, 1)
	private := []string{"mika", "tsk_77", "iss_1", "usr_9", "duplicate key", "pace.example", "s3cret", "203.0.113.9"}
	contains(t, out, private...)
	lacks(t, sent[0], append(private, fields...)...)
	contains(t, sent[0], `"type":"task failed"`, `plane.bgtasks.send_email *pgconn.PgError: SQLSTATE 23505`, "TestALogLineIsReportedWithoutItsData", `"release":"pace@1.2.3"`, `"environment":"test"`, `"server_name":"pace-worker"`)
}

// engine is a router set up the way server.NewRouter does it.
func engine(client *Client) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) { c.AbortWithStatus(http.StatusInternalServerError) }), client.Middleware())
	return router
}

func ask(router http.Handler, ctx context.Context, path string) int {
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(`{"name":"Mika"}`))
	request.Header.Set("Cookie", "session-id=c00kie")
	request.Header.Set("X-Api-Key", "k3y")
	request.RemoteAddr = "203.0.113.9:1234"
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder.Code
}

func TestARequestIsReportedByItsRoute(t *testing.T) {
	sent, _ := reports(t, func(client *Client, _ *slog.Logger) {
		router := engine(client)
		router.POST("/api/workspaces/:slug/listed/", func(c *gin.Context) {
			_ = c.Error(duplicate())
			c.Status(http.StatusInternalServerError)
		})
		router.POST("/api/workspaces/:slug/noted/", func(c *gin.Context) {
			Cause(c, duplicate())
			c.Status(http.StatusInternalServerError)
		})
		for _, path := range []string{"listed", "noted"} {
			if code := ask(router, t.Context(), "/api/workspaces/acme/"+path+"/?q=secret"); code != http.StatusInternalServerError {
				t.Errorf("%s answered %d", path, code)
			}
		}
	})
	count(t, sent, 2)
	all := strings.Join(sent, "\n")
	lacks(t, all, append([]string{"acme", "mika", "Mika", "c00kie", "k3y", "q=secret", "203.0.113.9"}, fields...)...)
	contains(t, all, "POST /api/workspaces/:slug/listed/ *pgconn.PgError: SQLSTATE 23505", "POST /api/workspaces/:slug/noted/ *pgconn.PgError: SQLSTATE 23505")
}

//go:noinline
func explode(value any) { panic(value) }

func TestAPanicIsReportedAndAnsweredAsBefore(t *testing.T) {
	sent, _ := reports(t, func(client *Client, _ *slog.Logger) {
		router := engine(client)
		router.POST("/api/users/:id/", func(*gin.Context) { explode("mika@example.com") })
		if code := ask(router, t.Context(), "/api/users/usr_9/"); code != http.StatusInternalServerError {
			t.Errorf("answered %d", code)
		}
	})
	count(t, sent, 1)
	lacks(t, sent[0], append([]string{"mika", "usr_9"}, fields...)...)
	contains(t, sent[0], `"type":"panic in a request"`, "POST /api/users/:id/", `"function":"explode"`, `"handled":false`)
}

func TestATaskThatPanicsStillPanics(t *testing.T) {
	sent, _ := reports(t, func(client *Client, _ *slog.Logger) {
		defer func() {
			if value := recover(); value != "mika@example.com" {
				t.Errorf("recovered %v", value)
			}
		}()
		defer client.Repanic("task panicked", "plane.bgtasks.send_email")
		explode("mika@example.com")
	})
	count(t, sent, 1)
	lacks(t, sent[0], "mika")
	contains(t, sent[0], `"type":"task panicked"`, "plane.bgtasks.send_email", `"function":"explode"`)
}

type refusal int

func (refusal) Error() string     { return "refused" }
func (r refusal) HTTPStatus() int { return int(r) }

func TestWhatIsNoFaultOfTheServersIsNotReported(t *testing.T) {
	sent, _ := reports(t, func(client *Client, logger *slog.Logger) {
		logger.Info("task completed")
		logger.Warn("webhook url refused", "error", errors.New("x"))
		logger.Error("task failed", "error", fmt.Errorf("query: %w", context.Canceled))
		logger.Error("task failed", "error", errors.New("object storage is not configured"))
		logger.Error("could not open a page", "error", refusal(http.StatusForbidden))

		router := engine(client)
		answer := func(status int, err error) gin.HandlerFunc {
			return func(c *gin.Context) {
				if err != nil {
					_ = c.Error(err)
				}
				c.Status(status)
			}
		}
		router.POST("/bad", answer(http.StatusBadRequest, errors.New("x")))
		router.POST("/ready", answer(http.StatusServiceUnavailable, nil))
		router.POST("/gone", answer(http.StatusInternalServerError, errors.New("x")))
		router.POST("/reset", func(*gin.Context) { panic(fmt.Errorf("write: %w", syscall.EPIPE)) })
		ask(router, t.Context(), "/bad")
		ask(router, t.Context(), "/ready")
		ask(router, t.Context(), "/reset")
		gone, cancel := context.WithCancel(t.Context())
		cancel()
		ask(router, gone, "/gone")
	})
	count(t, sent, 0)
}

func TestARepeatedErrorIsReportedNowAndThen(t *testing.T) {
	client, p := newProject(t)
	now := time.Unix(1_800_000_000, 0)
	client.now = func() time.Time { return now }
	logger := slog.New(client.Handler(slog.NewTextHandler(io.Discard, nil)))
	for range 3 {
		logger.Error("task failed", "task", "one", "error", duplicate())
	}
	logger.Error("task failed", "task", "two", "error", duplicate())
	now = now.Add(repeatAfter)
	logger.Error("task failed", "task", "one", "error", duplicate())
	client.Close(5 * time.Second)
	count(t, p.all(), 3)
}

func TestKindNamesTypesOnly(t *testing.T) {
	err := errors.Join(errors.New("mika"), fmt.Errorf("query: %w", duplicate()), fmt.Errorf("call: %w", refusal(502)))
	if kind := Kind(err); kind != "*pgconn.PgError: errtrack.refusal: SQLSTATE 23505: status 502" {
		t.Error(kind)
	}
	if kind := Kind(errors.New("mika")); kind != "" {
		t.Error(kind)
	}
}

func TestAMissingTableIsNamedAndNothingElseOfTheMessageIs(t *testing.T) {
	for message, want := range map[string]string{
		`relation "exporter_histories" does not exist`: "*pgconn.PgError: SQLSTATE 42P01: no relation exporter_histories",
		// None of these is only a table's name.
		`relation "mika@example.com" does not exist`:                "*pgconn.PgError: SQLSTATE 42P01",
		`relation "https://pace.example/acme" does not exist`:       "*pgconn.PgError: SQLSTATE 42P01",
		`relation "Mika Hu" does not exist`:                         "*pgconn.PgError: SQLSTATE 42P01",
		`missing FROM-clause entry for table "mika"`:                "*pgconn.PgError: SQLSTATE 42P01",
		`relation "users" does not exist at SELECT * FROM "users"`:  "*pgconn.PgError: SQLSTATE 42P01",
		`relation "` + strings.Repeat("a", 64) + `" does not exist`: "*pgconn.PgError: SQLSTATE 42P01",
	} {
		if kind := Kind(fmt.Errorf("sweep: %w", &pgconn.PgError{Code: "42P01", Message: message})); kind != want {
			t.Errorf("%s: %q, want %q", message, kind, want)
		}
	}
	// Only for a table that is not there: another error's message may quote what somebody typed.
	if kind := Kind(&pgconn.PgError{Code: "23505", Message: `relation "mika" does not exist`}); kind != "*pgconn.PgError: SQLSTATE 23505" {
		t.Error(kind)
	}

	sent, _ := reports(t, func(_ *Client, logger *slog.Logger) {
		logger.Error("task failed", "task", "plane.bgtasks.sweep", "error", &pgconn.PgError{
			Code: "42P01", Message: `relation "exporter_histories" does not exist`, InternalQuery: "SELECT s3cret", Hint: "h1nt", Where: "wh3re",
		})
	})
	count(t, sent, 1)
	contains(t, sent[0], "plane.bgtasks.sweep *pgconn.PgError: SQLSTATE 42P01: no relation exporter_histories")
	lacks(t, sent[0], "s3cret", "h1nt", "wh3re", "does not exist")
}

func TestNothingIsReportedByDefault(t *testing.T) {
	t.Setenv("SENTRY_DSN", "")
	client := FromEnv("pace-api")
	if client != nil {
		t.Fatal("there is a client without a DSN")
	}
	if client.Handler(slog.DiscardHandler) != slog.DiscardHandler {
		t.Error("the log handler is wrapped without a DSN")
	}
	client.Report("open database", errors.New("x"))
	client.Close(time.Second)
	defer func() {
		if recover() != "as it was" {
			t.Error("the panic did not pass through")
		}
	}()
	defer client.Repanic("task panicked", "")
	panic("as it was")
}

func TestAMalformedDSNIsLoggedAndLeavesReportingOff(t *testing.T) {
	var out bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	t.Setenv("SENTRY_DSN", "s3cret")
	if FromEnv("pace-api") != nil {
		t.Error("there is a client for a DSN that is not one")
	}
	contains(t, out.String(), "error reporting is off")
	lacks(t, out.String(), "s3cret")
}

func TestABrokerErrorIsNamedByItsCodeAndNotItsReason(t *testing.T) {
	for want, err := range map[string]*amqp.Error{
		"*amqp091.Error: AMQP 320 CONNECTION_FORCED from the broker":                     {Code: amqp.ConnectionForced, Reason: "CONNECTION_FORCED - closed by mika", Server: true},
		"*amqp091.Error: AMQP 406 PRECONDITION_FAILED from the broker":                   {Code: amqp.PreconditionFailed, Reason: "delivery on queue mika timed out", Server: true},
		"*amqp091.Error: AMQP 999 from the broker":                                       {Code: 999, Reason: "mika", Server: true},
		"*amqp091.Error: AMQP 501 FRAME_ERROR from the client: EOF":                      {Code: amqp.FrameError, Reason: "EOF"},
		"*amqp091.Error: AMQP 501 FRAME_ERROR from the client: i/o timeout":              {Code: amqp.FrameError, Reason: "read tcp 10.0.0.1:5000->10.0.0.2:5672: i/o timeout"},
		"*amqp091.Error: AMQP 501 FRAME_ERROR from the client: connection reset by peer": {Code: amqp.FrameError, Reason: "read tcp 10.0.0.1:5000->10.0.0.2:5672: read: connection reset by peer"},
		"*amqp091.Error: AMQP 501 FRAME_ERROR from the client":                           {Code: amqp.FrameError, Reason: "mika"},
	} {
		if kind := Kind(fmt.Errorf("broker connection closed: %w", err)); kind != want {
			t.Errorf("%q, want %q", kind, want)
		}
	}
}
