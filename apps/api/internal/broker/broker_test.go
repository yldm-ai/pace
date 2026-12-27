package broker

import (
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

func TestUnreachable(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"dial timeout", &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, true},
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
		if got := Unreachable(fmt.Errorf("publish: %w", test.err)); got != test.want {
			t.Errorf("%s: unreachable = %v, want %v", test.name, got, test.want)
		}
	}
}
