package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
)

const (
	// keptOutput is how many bytes of what its app printed a node keeps, and
	// allOutput how many the nodes of one process keep together.
	keptOutput = 1 << 20
	allOutput  = 16 << 20
	// maxOutputAnswer is the most bytes of an answer serv logs reads: above
	// what keptOutput can be as JSON, where a byte may take six.
	maxOutputAnswer = 32 << 20
	// logsEvery is how often serv logs -follow asks for what is new.
	logsEvery = time.Second
)

// outputFor is how much of what its app prints one of several nodes keeps.
// Without an address for the services nobody could read it, so nothing is kept.
func outputFor(services string, nodes int) int {
	if services == "" {
		return 0
	}
	return min(keptOutput, allOutput/nodes)
}

// logs prints what an app printed, as the running node that serves it has it.
func logs(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	nodeURL := fs.String("node", localNode, "address of the services of the running node")
	follow := fs.Bool("follow", false, "go on with what the app prints from now on")
	lines := fs.Uint64("lines", 100, "how many of the newest lines to begin with")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return errors.New("name one app, after the flags: serv logs -follow shop")
	}
	if err := noneEmpty(fs); err != nil {
		return err
	}
	at := fmt.Sprintf("%s/_serv/logs?app=%x", strings.TrimRight(*nodeURL, "/"), appID(fs.Arg(0)))
	out, err := askLogs(ctx, at+"&lines="+strconv.FormatUint(*lines, 10))
	if err != nil {
		return err
	}
	if out.Last == 0 {
		fmt.Fprintln(stderr, "serv: the app printed nothing since the node was started")
	}
	// The lines before the first one were not asked for, unless it is the
	// oldest there is: then they were dropped.
	seen := out.Last
	if len(out.Lines) > 0 {
		if seen = out.Lines[0].Number - 1; out.Lines[0].Number == out.First {
			seen = 0
		}
	}
	for {
		if seen, err = writeLogs(stdout, out, seen); err != nil || !*follow {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(logsEvery):
		}
		if out, err = askLogs(ctx, at+"&after="+strconv.FormatUint(seen, 10)); ctx.Err() != nil {
			return nil
		} else if err != nil {
			return err
		}
		if out.Last < seen {
			return errors.New("the node was started anew, and its lines have other numbers now: run the command again")
		}
	}
}

// askLogs reads one answer of the node.
func askLogs(ctx context.Context, at string) (node.Output, error) {
	var out node.Output
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, at, nil)
	if err != nil {
		return out, err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return out, fmt.Errorf("reaching the node: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // nothing to do about it
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOutputAnswer))
	if err != nil {
		return out, fmt.Errorf("reading what the node answers: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		said := visible(strings.TrimSpace(string(body[:min(len(body), 4096)])))
		if said == "404 page not found" {
			return out, errors.New("the node has no logs at this address: it has to be the one of its services (-services, or services: in the file), not the one for visitors, and of a serv that knows serv logs")
		}
		return out, fmt.Errorf("node answered %s: %s", visible(resp.Status), said)
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("reading what the node answers: %w", err)
	}
	return out, nil
}

// writeLogs prints the lines of out, and where some are missing after the one
// with the number seen, how many. It gives the number of the last one.
func writeLogs(w io.Writer, out node.Output, seen uint64) (uint64, error) {
	var b strings.Builder
	upTo := func(number uint64) {
		if number > seen+1 {
			fmt.Fprintf(&b, "serv: %d lines dropped\n", number-seen-1)
		}
	}
	for _, l := range out.Lines {
		upTo(l.Number)
		b.WriteString(logLine(l))
		seen = l.Number
	}
	if out.Last > seen {
		upTo(out.Last + 1)
		seen = out.Last
	}
	_, err := io.WriteString(w, b.String())
	return seen, err
}

// logLine is a line as serv logs prints it: when, what the app ran for, where
// it wrote, and the text.
func logLine(l node.OutputLine) string {
	what := l.Run
	if l.Entry != nil {
		what = "entry " + strconv.FormatUint(*l.Entry, 10)
		if l.Run != state.RunRequest {
			what += " " + l.Run
		}
	}
	if l.Trial {
		what = "trial " + what
	}
	text := strings.TrimSuffix(l.Text, "\r")
	if l.Cut > 0 {
		text += fmt.Sprintf(" (and %d bytes more)", l.Cut)
	}
	return visible(fmt.Sprintf("%s %s %s: %s", time.Unix(int64(l.Time), 0).UTC().Format(time.RFC3339), what, l.Stream, text)) + "\n"
}

// visible is text that only shows: what would move the cursor of a terminal,
// colour it, turn the direction of the text or hide in it is written as its
// number, such as \x1b; the blank Braille pattern, U+2800, is a symbol that shows
// nothing. A visitor may choose what an app prints.
func visible(text string) string {
	var b strings.Builder
	for _, r := range text {
		if r == '\t' || unicode.IsGraphic(r) && !unicode.In(r, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) && r != '\u2800' {
			b.WriteRune(r)
			continue
		}
		b.WriteString(strings.Trim(strconv.QuoteRuneToASCII(r), "'"))
	}
	return b.String()
}
