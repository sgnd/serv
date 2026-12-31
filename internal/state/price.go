package state

// The prices of work, in steps. Every runtime that counts a request takes
// them from here, so that the same work costs the same wherever it runs, and
// every node charges alike.

// MaxRequestSteps is the most steps one request may take: about ten seconds
// of the RISC-V machine, five of WebAssembly. Bytes that system calls and host
// calls move count as steps.
const MaxRequestSteps = 500_000_000

// MigrateSteps is the most steps the migration step of a deploy may take: ten
// requests, about a hundred seconds. Every node takes them again whenever it
// reads the log from its beginning.
const MigrateSteps = 10 * MaxRequestSteps

// ValueSteps is what a look at a stored value costs beside its bytes.
const ValueSteps = 300

// KeySteps is what a listing costs for each key it looks at: it is found,
// compared and put in order.
const KeySteps = 50

// WriteSteps is what a write of n bytes of stored values costs a request: it
// is looked at, written, kept in the log and in the state.
func WriteSteps(n uint64) uint64 { return 4*ValueSteps + n/4 }

// HashSteps is what the SHA-256 of n bytes costs, on a processor without
// instructions for it.
func HashSteps(n uint64) uint64 { return n / 4 }

const (
	// What one statement of SQL costs a request: the work of opening the
	// database is in its size.
	sqlSteps       = 200_000
	sqlImageStep   = 16   // bytes of the database for a step
	sqlWorkSteps   = 1500 // for every thousand turns of the loops inside SQLite, the unit of SQLWork
	sqlAnswerSteps = 4    // for every byte of the answer: it is read, held and written again
)

// SQLPrice is what one statement of SQL costs a request, in steps. size is
// the bytes of the database it ran on, work what it took in thousands of
// turns (see SQLStore) and answer the bytes it answered with.
func SQLPrice(size, work, answer uint64) uint64 {
	return sqlSteps + size/sqlImageStep + work*sqlWorkSteps + sqlAnswerSteps*answer
}
