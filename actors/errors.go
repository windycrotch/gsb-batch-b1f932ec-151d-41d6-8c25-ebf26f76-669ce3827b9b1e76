package actors

import "errors"

// Lifecycle and delivery errors returned by the actor mailbox. Callers can
// rely on these being explicit errors instead of panics or blocked waits.
var (
	// ErrActorNotRegistered is returned when an event is addressed to an
	// actor identifier that is not (or no longer) registered.
	ErrActorNotRegistered = errors.New("actor not registered")

	// ErrActorClosing is returned when an actor has entered its shutdown
	// sequence and no longer accepts new events.
	ErrActorClosing = errors.New("actor is closing")

	// ErrActorClosed is returned when an actor has fully stopped and its
	// mailbox has been released.
	ErrActorClosed = errors.New("actor is closed")

	// ErrMailboxFull is returned when the bounded mailbox cannot accept an
	// event immediately. The caller may retry or surface the error.
	ErrMailboxFull = errors.New("actor mailbox is full")

	// ErrRequestTimeout is returned when a synchronous request is not
	// answered within the configured deadline.
	ErrRequestTimeout = errors.New("actor request timed out")
)
