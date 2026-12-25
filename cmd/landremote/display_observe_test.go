package main

import (
	"bytes"
	"context"
	"testing"
)

func TestDisplayObserveArgumentsNeverStartUnboundedRecording(t *testing.T) {
	for _, args := range [][]string{{"--samples", "0"}, {"--interval", "0s"}, {"--samples", "99999999"}, {"--samples", "3600", "--interval", "60s"}, {"extra"}} {
		var out bytes.Buffer
		if err := displayObserveCommand(context.Background(), args, &out); err == nil || out.Len() != 0 {
			t.Fatalf("%v: error=%v, output=%q", args, err, out.String())
		}
	}
}
