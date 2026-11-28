package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mondeep31/agent-comp/internal/activity"
	"github.com/mondeep31/agent-comp/internal/client"
)

func events(ctx context.Context, c *client.Client, args []string) error {
	fs := flag.NewFlagSet("events", flag.ContinueOnError)
	follow := fs.Bool("f", false, "keep streaming new events")
	after := fs.Uint64("after", 0, "only events after this sequence number")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: acctl events [-f] [-after SEQ] ID")
	}
	id := fs.Arg(0)
	show := func(e activity.Event) error {
		fmt.Println(formatEvent(e))
		return nil
	}
	if *follow {
		return c.FollowEvents(ctx, id, *after, show, func() {
			fmt.Fprintln(os.Stderr, "(older events were dropped from the log)")
		})
	}
	next := *after
	for {
		page, err := c.Events(ctx, id, next, 0)
		if err != nil {
			return err
		}
		if next == *after && page.Truncated {
			fmt.Fprintln(os.Stderr, "(older events were dropped from the log)")
		}
		for _, e := range page.Events {
			_ = show(e)
		}
		if len(page.Events) == 0 {
			return nil
		}
		next = page.Next
	}
}

// formatEvent renders one event as a log line.
func formatEvent(e activity.Event) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%5d  %s  ", e.Seq, e.Time.Local().Format(time.TimeOnly))
	switch e.Kind {
	case activity.KindExec:
		b.WriteString("$ " + e.Command)
		if e.Cwd != "" {
			b.WriteString("   (in " + e.Cwd + ")")
		}
	case activity.KindExecExit:
		fmt.Fprintf(&b, "  exit #%d: ", e.Ref)
		switch {
		case e.Error != "":
			b.WriteString("error: " + e.Error)
		case e.TimedOut:
			b.WriteString("timed out")
		case e.Signal != 0:
			fmt.Fprintf(&b, "killed by signal %d", e.Signal)
		case e.ExitCode != nil:
			fmt.Fprintf(&b, "%d", *e.ExitCode)
		}
		took := (time.Duration(min(e.DurationMs, uint64(1<<53))) * time.Millisecond).Round(time.Millisecond) //nolint:gosec // capped well below int64
		fmt.Fprintf(&b, " after %s, %d B out, %d B err", took, e.StdoutBytes, e.StderrBytes)
	case activity.KindFileRead, activity.KindFileWrite:
		verb := "read "
		if e.Kind == activity.KindFileWrite {
			verb = "wrote"
		}
		fmt.Fprintf(&b, "%s %s (%d B)", verb, e.Path, e.Size)
	case activity.KindComputer:
		b.WriteString(e.Action)
		if e.Start != nil {
			fmt.Fprintf(&b, " from %v", e.Start)
		}
		if e.Coordinate != nil {
			fmt.Fprintf(&b, " %v", e.Coordinate)
		}
		switch {
		case e.Text != "":
			b.WriteString(" " + strconv.Quote(e.Text))
		case e.TextLen > 0:
			fmt.Fprintf(&b, " (%d characters, redacted)", e.TextLen)
		}
	case activity.KindLifecycle, activity.KindControl:
		b.WriteString(e.State)
		if e.Reason != "" {
			b.WriteString(": " + e.Reason)
		}
	default:
		b.WriteString(e.Kind)
	}
	if e.Error != "" && e.Kind != activity.KindExecExit {
		b.WriteString("  ✗ " + e.Error)
	}
	return b.String()
}
