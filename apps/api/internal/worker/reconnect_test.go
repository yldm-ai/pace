package worker

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/yldm-tech/pace/apps/api/internal/broker"
	"github.com/yldm-tech/pace/apps/api/internal/errtrack"
)

// method is an AMQP method frame.
func method(channel, class, id uint16, arguments ...byte) []byte {
	frame := binary.BigEndian.AppendUint16([]byte{1}, channel)
	frame = binary.BigEndian.AppendUint32(frame, uint32(4+len(arguments)))
	frame = binary.BigEndian.AppendUint16(frame, class)
	frame = binary.BigEndian.AppendUint16(frame, id)
	return append(append(frame, arguments...), 0xCE)
}

// closing is the arguments of connection.close and channel.close.
func closing(code uint16, reason string) []byte {
	arguments := binary.BigEndian.AppendUint16(nil, code)
	arguments = append(append(arguments, byte(len(reason))), reason...)
	return append(arguments, 0, 0, 0, 0)
}

// brokerThatEnds is the URL of a broker that lets one client consume and then sends it last, or hangs up when there is none.
func brokerThatEnds(t *testing.T, last []byte) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer connection.Close()
		reader := bufio.NewReader(connection)
		if _, err := io.CopyN(io.Discard, reader, 8); err != nil {
			return
		}
		_, _ = connection.Write(method(0, 10, 10, append([]byte{0, 9, 0, 0, 0, 0, 0, 0, 0, 5}, "PLAIN\x00\x00\x00\x05en_US"...)...))
		answers := map[[2]uint16][]byte{
			{10, 11}: method(0, 10, 30, 0, 0, 0, 2, 0, 0, 0, 0),
			{10, 40}: method(0, 10, 41, 0),
			{20, 10}: method(1, 20, 11, 0, 0, 0, 0),
			{60, 10}: method(1, 60, 11),
			{50, 10}: method(1, 50, 11, 1, 'q', 0, 0, 0, 0, 0, 0, 0, 0),
			{20, 40}: method(1, 20, 41),
			{10, 50}: method(0, 10, 51),
		}
		for {
			var header [7]byte
			if _, err := io.ReadFull(reader, header[:]); err != nil {
				return
			}
			payload := make([]byte, binary.BigEndian.Uint32(header[3:])+1)
			if _, err := io.ReadFull(reader, payload); err != nil {
				return
			}
			if header[0] != 1 {
				continue
			}
			called := [2]uint16{binary.BigEndian.Uint16(payload), binary.BigEndian.Uint16(payload[2:])}
			if called == [2]uint16{60, 20} {
				// The client names the consumer itself, and the answer repeats the name: a ticket and the queue's name come before it.
				tag := payload[7+int(payload[6]):]
				tag = tag[:1+int(tag[0])]
				_, _ = connection.Write(method(1, 60, 21, tag...))
				if last == nil {
					return
				}
				if len(last) == 0 {
					last = method(1, 60, 30, append(append([]byte{}, tag...), 1)...)
				}
				_, _ = connection.Write(last)
				continue
			}
			if answer := answers[called]; answer != nil {
				_, _ = connection.Write(answer)
			}
		}
	}()
	return "amqp://guest:guest@" + listener.Addr().String() + "/"
}

// The deliveries end at the same moment as the channel, so each case is run often enough to see both orders.
func TestRunSaysWhyItEnded(t *testing.T) {
	for _, test := range []struct {
		name   string
		last   []byte
		code   int
		server bool
	}{
		{"the broker is stopping", method(0, 10, 50, closing(amqp.ConnectionForced, "shutdown")...), amqp.ConnectionForced, true},
		{"the broker closed only the channel", method(1, 20, 40, closing(amqp.PreconditionFailed, "timeout")...), amqp.PreconditionFailed, true},
		{"the connection was lost", nil, amqp.FrameError, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			for range 30 {
				consumer := NewConsumer(brokerThatEnds(t, test.last), "q", slog.New(slog.DiscardHandler))
				err := consumer.Run(t.Context())
				var reason *amqp.Error
				if !errors.As(err, &reason) || reason.Code != test.code || reason.Server != test.server {
					t.Fatalf("Run ended with %v, want code %d", err, test.code)
				}
				if consumer.held <= 0 {
					t.Fatal("the time it consumed was not kept")
				}
			}
		})
	}
}

func TestRunSaysTheBrokerCancelledTheConsumer(t *testing.T) {
	consumer := NewConsumer(brokerThatEnds(t, []byte{}), "q", slog.New(slog.DiscardHandler))
	if err := consumer.Run(t.Context()); errtrack.Kind(err) != "worker.cancelledByBroker" {
		t.Fatalf("Run ended with %v, want a cancelled consumer", err)
	}
}

func TestRunUntilStoppedEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewConsumer("amqp://127.0.0.1:1/", "q", slog.New(slog.DiscardHandler)).RunUntilStopped(ctx)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("still running")
	}
}

func TestALostConnectionIsAnErrorOnlyWhenItStaysLost(t *testing.T) {
	stopping := &amqp.Error{Code: amqp.ConnectionForced, Server: true}
	refused := &net.OpError{Op: "dial", Err: errors.New("refused")}
	start := time.Date(2026, 12, 27, 16, 55, 0, 0, time.UTC)
	type end struct {
		at   time.Duration
		held time.Duration
		err  error
		want slog.Level
	}
	for name, ends := range map[string][]end{
		"back at once, and lost again a day later": {
			{0, time.Hour, stopping, slog.LevelWarn},
			{24 * time.Hour, 24 * time.Hour, stopping, slog.LevelWarn},
		},
		"away for good": {
			{0, time.Hour, stopping, slog.LevelWarn},
			{5 * time.Second, 0, refused, slog.LevelWarn},
			{broker.Grace - time.Second, 0, refused, slog.LevelWarn},
			{broker.Grace, 0, refused, slog.LevelError},
		},
		"away since the start": {
			{0, 0, refused, slog.LevelWarn},
			{broker.Grace, 0, refused, slog.LevelError},
		},
		"accepted and dropped again each time": {
			{0, time.Hour, stopping, slog.LevelWarn},
			{65 * time.Second, time.Minute, stopping, slog.LevelWarn},
			{130 * time.Second, time.Minute, stopping, slog.LevelError},
		},
		"refused by the broker": {
			{0, time.Hour, &amqp.Error{Code: amqp.PreconditionFailed, Server: true}, slog.LevelError},
		},
		"wrong password": {{0, 0, amqp.ErrCredentials, slog.LevelError}},
		"queue deleted":  {{0, time.Hour, cancelledByBroker{}, slog.LevelError}},
	} {
		var outage outage
		for i, end := range ends {
			if got := outage.level(start.Add(end.at), end.held, end.err); got != end.want {
				t.Errorf("%s, end %d: %v, want %v", name, i, got, end.want)
			}
		}
	}
}
