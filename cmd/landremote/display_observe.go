package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"time"

	"landremote/internal/displayobserve"
)

func displayObserveCommand(ctx context.Context, args []string, out io.Writer) error {
	f := flag.NewFlagSet("display-observe", flag.ContinueOnError)
	samples := f.Int("samples", 1, "number of read-only active-path snapshots, including the baseline")
	interval := f.Duration("interval", 500*time.Millisecond, "time between scheduled samples")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("usage: landremote display-observe [--samples N] [--interval 500ms]")
	}
	return displayobserve.Record(ctx, out, *samples, *interval)
}
