package node

import (
	"encoding/hex"
	"log/slog"
	"time"
)

// The rent decides whom a node serves, never what the state of an app is:
// nothing here goes into an entry or a hash.

// RentStage is how far an app is from the end of its rent. A later stage is
// a higher number.
type RentStage int

const (
	RentNever     RentStage = iota // nobody ever paid
	RentPaid                       // paid for more than a week
	RentWeek                       // it ends in 7 days or less
	RentThreeDays                  // in 3 days or less
	RentDay                        // in a day or less
	RentOver                       // the paid hours are over
)

const day = 24 * 60 * 60 // in seconds

// RentAt is the stage at the second now of an app whose rent is paid up to
// the second until; 0 when it was never paid.
func RentAt(until, now uint64) RentStage {
	switch {
	case until == 0:
		return RentNever
	case until <= now:
		return RentOver
	}
	switch left := until - now; {
	case left <= day:
		return RentDay
	case left <= 3*day:
		return RentThreeDays
	case left <= 7*day:
		return RentWeek
	}
	return RentPaid
}

// String is the stage as /_serv/status names it.
func (s RentStage) String() string {
	switch s {
	case RentNever:
		return "never_paid"
	case RentPaid:
		return "paid"
	case RentWeek, RentThreeDays, RentDay:
		return "ending"
	}
	return "over"
}

// Warning is the number of days of the newest warning before the end: 7, 3
// or 1, and 0 when there is none to give.
func (s RentStage) Warning() int {
	switch s {
	case RentWeek:
		return 7
	case RentThreeDays:
		return 3
	case RentDay:
		return 1
	}
	return 0
}

// rentNow is the second up to which the rent is paid, and its stage now.
// asked is false for a node that asks no rent.
func (n *Node) rentNow() (until uint64, stage RentStage, asked bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.paidUntil, RentAt(n.paidUntil, n.Now()), n.rent != nil
}

// rentStatus adds what the status of the node says of the rent.
func (n *Node) rentStatus(status map[string]any) {
	until, stage, asked := n.rentNow()
	if !asked {
		return
	}
	status["paid_until"], status["paid"] = until, stage > RentNever && stage < RentOver
	status["rent"] = stage.String()
	if days := stage.Warning(); days != 0 {
		status["rent_warning_days"] = days
	}
}

// sayRent writes to the log of the node that the rent came to another stage,
// once for each. A node that was away says the newest one only, and one that
// starts anew says it again: it keeps nothing. Only a payment takes a stage
// back, not a clock that is set back.
func (n *Node) sayRent() {
	until, stage, asked := n.rentNow()
	if !asked {
		return
	}
	n.mu.Lock()
	was := n.rentSaid
	if stage > was || until != n.rentSaidFor {
		n.rentSaid = stage
	}
	n.rentSaidFor = until
	n.mu.Unlock()
	attrs := []any{"app", hex.EncodeToString(n.app[:]), "paid_until", inUTC(until)}
	if stage <= was {
		return
	}
	switch stage {
	case RentWeek:
		slog.Warn("the rent of the app ends in 7 days or less; pay it with: serv rent pay", attrs...)
	case RentThreeDays:
		slog.Warn("the rent of the app ends in 3 days or less; pay it with: serv rent pay", attrs...)
	case RentDay:
		slog.Warn("the rent of the app ends in a day or less; pay it with: serv rent pay", attrs...)
	case RentOver:
		slog.Warn("the rent of the app ran out; pay it with: serv rent pay", attrs...)
	}
}

// inUTC is a second as people read it.
func inUTC(second uint64) string {
	return time.Unix(int64(second), 0).UTC().Format(time.RFC3339)
}
