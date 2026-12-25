// Command media-replay freezes synthetic H.264 AUs or feeds one pinned corpus to the headless legacy decoder.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"time"

	"landremote/internal/winmedia"
)

const usage = "usage: media-replay record <local-relative-file> <AU-count> | play <local-relative-file> <corpus-sha256>"

type report struct {
	Status string `json:"status"`
	SHA256 string `json:"corpus_sha256,omitempty"`
	AUs    int    `json:"au_count,omitempty"`
	*observations
	Error string `json:"error,omitempty"`
}

func run(ctx context.Context, args []string) (r report, err error) {
	if len(args) != 3 || !filepath.IsLocal(args[1]) {
		return r, errors.New(usage)
	}
	path := args[1]
	switch args[0] {
	case "record":
		count, err := strconv.Atoi(args[2])
		if err != nil {
			return r, err
		}
		b, err := capture(ctx, count, func(msg string) { fmt.Fprintln(os.Stderr, msg) })
		if err != nil {
			return r, err
		}
		if err := saveNew(path, b); err != nil {
			return r, err
		}
		r.AUs, r.SHA256 = count, fmt.Sprintf("%x", sha256.Sum256(b))
	case "play":
		pin, err := hex.DecodeString(args[2])
		if err != nil || len(pin) != sha256.Size {
			return r, errors.New("expected a 64-digit corpus SHA-256 from record")
		}
		b, err := load(path)
		if err != nil {
			return r, err
		}
		hash := sha256.Sum256(b)
		r.SHA256 = hex.EncodeToString(hash[:])
		if !bytes.Equal(hash[:], pin) {
			return r, errors.New("corpus SHA-256 differs from pin; not decoded")
		}
		samples, err := parse(b)
		if err != nil {
			return r, err
		}
		r.AUs = len(samples)
		o, err := replay(ctx, samples, winmedia.Sink)
		r.observations = &o
		return r, err
	default:
		return r, errors.New(usage)
	}
	return r, ctx.Err()
}

func status(err error) (string, int) {
	switch {
	case err == nil:
		return "ok", 0
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout", 3
	case errors.Is(err, context.Canceled):
		return "cancelled", 4
	case errors.Is(err, errIncomplete):
		return "incomplete", 2
	default:
		return "error", 1
	}
}

func command() int {
	interrupt, release := signal.NotifyContext(context.Background(), os.Interrupt)
	defer release()
	ctx, cancel := context.WithTimeout(interrupt, 20*time.Second)
	defer cancel()
	type result struct {
		report
		err error
	}
	done := make(chan result, 1)
	go func() { r, err := run(ctx, os.Args[1:]); done <- result{r, err} }()
	var res result
	select {
	case res = <-done:
	case <-ctx.Done():
		// Native startup/teardown may not observe context cancellation. Give it
		// a bounded chance to join. Never read a still-mutating partial report.
		select {
		case res = <-done:
		case <-time.After(2 * time.Second):
			res.err = fmt.Errorf("native/file worker did not return after cancellation: %w", ctx.Err())
		}
	}
	if ctx.Err() != nil && !errors.Is(res.err, ctx.Err()) {
		res.err = errors.Join(ctx.Err(), res.err)
	}
	label, code := status(res.err)
	res.Status = label
	if res.err != nil {
		res.Error = res.err.Error()
	}
	if err := json.NewEncoder(os.Stdout).Encode(res.report); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return code
}

func main() { os.Exit(command()) }
