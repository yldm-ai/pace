// Package broker says which failures of the connection to the message broker mend themselves, for the worker that consumes from it and the beat that publishes to it.
package broker

import (
	"errors"
	"net"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Grace is how long the broker may stay out of reach before that is an error. Both processes try again by themselves, so a broker that is back within this has cost some delay and nothing else. It is several times the thirty seconds one dial may take, so no single attempt can use it up.
const Grace = 2 * time.Minute

// Unreachable reports whether err is the connection to the broker failing, as opposed to the broker or the encoder refusing something: a dial that timed out, was refused or found no address, or a connection that was lost or that the broker closed because it is stopping.
func Unreachable(err error) bool {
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
