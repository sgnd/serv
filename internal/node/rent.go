package node

import (
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/sgnd/serv/internal/chain"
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
	RentGrace                      // the paid hours are over, and the app goes on
	RentStopped                    // the grace is over too
	RentLeaving                    // the same, and nodes let go of their copy in 7 days or less
	RentReleased                   // nodes let go of their copy
)

const (
	day   = 24 * 60 * 60 // in seconds
	grace = 3 * day      // after the paid hours, in which the app is served
	kept  = 30 * day     // after the grace, in which a node keeps its copy
	leave = 7 * day      // before the end of that, when a node says so
)

// ServedUntil is the second up to which an app is served whose rent is paid
// up to until: that of the end of its grace.
func ServedUntil(until uint64) uint64 { return later(until, grace) }

// KeptUntil is the second at which a node lets go of its copy of an app
// whose rent is paid up to until: 30 days after the app stopped.
func KeptUntil(until uint64) uint64 { return later(until, grace+kept) }

// later is a second so many seconds after another. A rent contract may say
// any number: the last second there is stays the last.
func later(second, seconds uint64) uint64 {
	if second > math.MaxUint64-seconds {
		return math.MaxUint64
	}
	return second + seconds
}

// RentAt is the stage at the second now of an app whose rent is paid up to
// the second until; 0 when it was never paid.
func RentAt(until, now uint64) RentStage {
	switch {
	case until == 0:
		return RentNever
	case until <= now:
		switch over := now - until; {
		case over < grace:
			return RentGrace
		case over < grace+kept-leave:
			return RentStopped
		case over < grace+kept:
			return RentLeaving
		}
		return RentReleased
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
	case RentGrace:
		return "grace"
	case RentStopped, RentLeaving:
		return "stopped"
	}
	return "released"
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

// served reports whether a node serves an app at this stage.
func (s RentStage) served() bool { return s > RentNever && s < RentStopped }

// readable reports whether the owner can take the data out of a stopped app.
func (s RentStage) readable() bool { return s == RentStopped || s == RentLeaving }

// rentNow is the second up to which the rent is paid, and its stage now.
// asked is false for a node that asks no rent. By the clock alone an app is
// not released: as long as the node has its copy, it is about to let go.
func (n *Node) rentNow() (until uint64, stage RentStage, asked bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	stage = RentAt(n.paidUntil, n.Now())
	if stage == RentReleased && !n.released.Load() {
		stage = RentLeaving
	}
	return n.paidUntil, stage, n.rent != nil
}

// rentStatus adds what the status of the node says of the rent.
func (n *Node) rentStatus(status map[string]any) {
	until, stage, asked := n.rentNow()
	if !asked {
		return
	}
	status["paid_until"], status["paid"] = until, stage > RentNever && stage < RentGrace
	status["rent"] = stage.String()
	if stage != RentNever {
		status["served_until"], status["kept_until"] = ServedUntil(until), KeptUntil(until)
	}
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
	attrs := []any{"app", hex.EncodeToString(n.app[:]), "paid_until", inUTC(until), "served_until", inUTC(ServedUntil(until)), "kept_until", inUTC(KeptUntil(until))}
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
	case RentGrace:
		slog.Warn("the rent of the app ran out; the app goes on for 3 days of grace; pay it with: serv rent pay", attrs...)
	case RentStopped:
		slog.Warn("the rent of the app ran out and its grace is over: the app is stopped, and its data can be read at the local addresses of the node only; pay it with: serv rent pay", attrs...)
	case RentLeaving:
		slog.Warn("the app is stopped, and this node lets go of its copy in 7 days or less: take the data out before, or pay the rent with: serv rent pay", attrs...)
	}
}

// inUTC is a second as people read it.
func inUTC(second uint64) string {
	return time.Unix(int64(second), 0).UTC().Format(time.RFC3339)
}

// errReleased means that the node has no copy of the app, and reads none; or
// that what was read is of a copy it let go of since.
var errReleased = errors.New("this node let go of its copy of the app, since the rent was not paid; it reads the log again when it is paid")

// forgetter is a chain.Chain that remembers how far the log of an app was
// read, and can begin anew.
type forgetter interface{ Forget(app chain.AppID) }

// dropper is a state.Runner that keeps what it made of code for the next
// call. Drop lets go of that; the next call makes it again.
type dropper interface{ Drop(code [32]byte) }

// keep lets go of the copy of the app when the rent was not paid for so long
// that nobody pays for keeping it, and gets the node ready to read the log
// from its first entry when it is paid again. It reports whether the node has
// a copy to keep up with the log. The log on the chain stays as it is.
//
// read says that the chain just told the rent. Without that nothing is let go
// of: the rent may be paid by now, and a chain that is out of reach would not
// give the log back.
func (n *Node) keep(read bool) bool {
	n.mu.Lock()
	release := n.rent != nil && RentAt(n.paidUntil, n.Now()) == RentReleased
	n.mu.Unlock()
	released := n.released.Load()
	if release == released || release && !read {
		return !released
	}
	n.applying.Lock()
	defer n.applying.Unlock()
	app := hex.EncodeToString(n.app[:])
	if !release {
		n.returning.Store(true)
		n.released.Store(false)
		slog.Info("the rent of the app is paid again: this node reads its log from the first entry", "app", app)
		return true
	}
	n.released.Store(true)
	n.mu.Lock()
	n.copies.Add(1) // from here on nothing that was read before is applied
	n.checked.Store(false)
	n.diverged.Store(false)
	n.mu.Unlock()
	n.shut.Store(false)
	hash, deployed := n.AppHash()
	n.seals.Forget()
	n.output.forget() // after released is set: see printed
	n.machine = *n.empty.Picture()
	// The time stays: what the chain said of it does not go back.
	n.now.Store(&moment{machine: n.empty.Picture(), clock: n.now.Load().clock, cover: n.seals.Cover()})
	if r, ok := n.empty.Runner.(dropper); ok && deployed {
		r.Drop(hash)
	}
	if c, ok := n.chain.(forgetter); ok {
		c.Forget(n.app)
	}
	slog.Warn("this node let go of its copy of the app: its rent was not paid for 30 days after it stopped; the log stays on the chain, and paying the rent brings the app back, with: serv rent pay", "app", app)
	return false
}
