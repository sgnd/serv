package state

import (
	"bytes"
	"strconv"
)

// Printed is what the app printed while its code ran once. It is for the
// people who run the node: nothing of it is in the state, in an answer, or in
// the steps of the run.
type Printed struct {
	Run   string // one of the Run names
	Trial bool   // of code that was tried and is not the app, or not yet
	Time  uint64 // of the block; of a question or a trial, the time it was asked at
	// Entry says that the run was the work of an entry of the log, and Seq is
	// its number.
	Entry bool
	Seq   uint64
	Lines []PrintedLine // the newest, in the order they ended
	// Dropped is how many lines came before those and were too many.
	Dropped uint64
}

// What the code of an app is run for.
const (
	RunRequest  = "request"
	RunQuestion = "question"
	RunStart    = "start"
	RunMigrate  = "migrate"
)

// PrintedLine is one line, without its end.
type PrintedLine struct {
	Stream string // one of the Stream names
	Text   string // what the app wrote, whatever that is
	Cut    uint64 // bytes of the line that are not in Text, at its end
}

// Where a line was written. Lines of StreamServ are not the app's: with them
// serv says something about the others.
const (
	StreamOut  = "stdout"
	StreamErr  = "stderr"
	StreamServ = "serv"
)

const (
	// maxPrinted is the most bytes of one run that are looked at. An app of
	// WebAssembly pays nothing for the length of what it prints, so the work
	// for it has to have an end of its own.
	maxPrinted = 1 << 20
	// maxPrintedKept is the most bytes of lines kept of one run, with
	// printedLineSize for each line.
	maxPrintedKept  = 64 << 10
	printedLineSize = 64
	maxPrintedLine  = 4 << 10
)

// printing takes what the app prints during one run.
type printing struct {
	lines   []PrintedLine
	size    int // of lines, as maxPrintedKept counts
	dropped uint64
	left    int         // bytes it still looks at
	more    bool        // more came than it looks at
	open    [2]openLine // the lines of standard output and standard error that have not ended
}

type openLine struct {
	text  []byte
	cut   uint64
	begun bool
}

// PrintsTo is where a runner hands what the app prints during the call that
// store is of; nil when nobody wants it. text is copied, and a runner hands it
// over as it comes: what the app pays for and what it is answered are the same
// with and without.
func PrintsTo(store Store) func(toErrors bool, text []byte) {
	if o, ok := store.(*overlay); ok && o.printing != nil {
		return o.printing.print
	}
	return nil
}

func (p *printing) print(toErrors bool, text []byte) {
	p.more = p.more || len(text) > p.left
	text = text[:min(len(text), p.left)]
	p.left -= len(text)
	stream, open := StreamOut, &p.open[0]
	if toErrors {
		stream, open = StreamErr, &p.open[1]
	}
	for len(text) > 0 {
		part, rest, ended := bytes.Cut(text, []byte("\n"))
		fits := min(len(part), maxPrintedLine-len(open.text))
		open.text = append(open.text, part[:fits]...)
		open.cut += uint64(len(part) - fits)
		open.begun = true
		if ended {
			p.end(stream, open)
		}
		text = rest
	}
}

// end makes a line of what is open.
func (p *printing) end(stream string, open *openLine) {
	p.add(PrintedLine{Stream: stream, Text: string(open.text), Cut: open.cut})
	*open = openLine{text: open.text[:0]}
}

func (p *printing) add(l PrintedLine) {
	p.lines = append(p.lines, l)
	p.size += len(l.Text) + printedLineSize
	for p.size > maxPrintedKept {
		p.size -= len(p.lines[0].Text) + printedLineSize
		p.lines[0] = PrintedLine{} // lets go of the text
		p.lines = p.lines[1:]
		p.dropped++
	}
}

// listen gives what takes the output of one run; nil when nobody wants it.
func (m *Machine) listen() *printing {
	if m.Output == nil {
		return nil
	}
	return &printing{left: maxPrinted}
}

// heard tells Output what p took during a run that ended, well or not.
func (m *Machine) heard(p *printing, run string, time uint64) {
	if p == nil {
		return
	}
	for i, stream := range []string{StreamOut, StreamErr} {
		if p.open[i].begun {
			p.end(stream, &p.open[i])
		}
	}
	if p.more {
		p.add(PrintedLine{Stream: StreamServ, Text: "of what one run prints, the first " + strconv.Itoa(maxPrinted) + " bytes are looked at; what came after them is not here"})
	}
	if len(p.lines) == 0 {
		return
	}
	entry := run != RunQuestion && !m.trial
	out := Printed{Run: run, Trial: m.trial, Time: time, Entry: entry, Lines: p.lines, Dropped: p.dropped}
	if entry {
		out.Seq = m.seq
	}
	m.Output(out)
}
