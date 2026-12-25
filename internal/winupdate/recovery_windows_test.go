//go:build windows

package winupdate

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestRecoverService(t *testing.T) {
	const managed = `C:\Managed State`
	for _, tc := range []struct {
		name           string
		before         string
		states         []string
		startErr       error
		wantErr        error
		starts, probes int
	}{
		{"standalone", "", []string{""}, nil, nil, 0, 0},
		{"new service", "", []string{"running"}, nil, nil, 0, 1},
		{"already online", "running", []string{"running"}, nil, nil, 0, 1},
		{"stopped during setup", "running", []string{"stop-pending", "stopped", "start-pending", "running"}, nil, nil, 1, 1},
		{"already installed", "stopped", []string{"stopped", "running"}, nil, nil, 1, 1},
		{"start race", "running", []string{"stopped", "running"}, windows.ERROR_SERVICE_ALREADY_RUNNING, nil, 1, 1},
		{"start failed", "running", []string{"stopped"}, windows.ERROR_ACCESS_DENIED, windows.ERROR_ACCESS_DENIED, 1, 0},
		{"service disappeared", "running", []string{""}, nil, windows.ERROR_SERVICE_DOES_NOT_EXIST, 0, 0},
		{"worker still starting", "running", []string{"running", "running"}, nil, nil, 0, 2},
		{"service exited before worker ready", "running", []string{"running", "stopped", "running"}, nil, nil, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var queries, starts, probes int
			r := serviceRecovery{
				query: func() (serviceSnapshot, error) {
					if queries >= len(tc.states) {
						t.Fatal("unexpected SCM query")
					}
					state := tc.states[queries]
					queries++
					return serviceSnapshot{
						Installed: state != "", State: state,
						BinaryPath: `"C:\Program Files\LandRemote\landremote.exe" service-run --state-dir "C:\Managed State" --redact`,
					}, nil
				},
				start: func(context.Context) error {
					starts++
					return tc.startErr
				},
				probe: func(_ context.Context, dir string) error {
					if dir != managed {
						t.Fatalf("wrong worker directory %q", dir)
					}
					probes++
					if probes < tc.probes {
						return errors.New("worker unavailable")
					}
					return nil
				},
			}
			before := serviceSnapshot{Installed: tc.before != "", State: tc.before}
			err := r.run(ctx, before, `C:\Independent Desktop`)
			if !errors.Is(err, tc.wantErr) || starts != tc.starts || probes != tc.probes || queries != len(tc.states) {
				t.Fatalf("queries=%d starts=%d probes=%d err=%v", queries, starts, probes, err)
			}
		})
	}
}

func TestRecoveryReportsRunningWithoutWorker(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := serviceRecovery{
		query: func() (serviceSnapshot, error) {
			return serviceSnapshot{Installed: true, State: "running"}, nil
		},
		start: func(context.Context) error {
			t.Fatal("unready worker must not restart a running service")
			return nil
		},
		probe: func(_ context.Context, dir string) error {
			if dir != `C:\State` {
				t.Fatalf("wrong fallback directory %q", dir)
			}
			cancel()
			return context.Canceled
		},
	}
	if err := r.run(ctx, serviceSnapshot{}, `C:\State`); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "running, worker readiness unconfirmed") {
		t.Fatalf("expected worker-specific failure, got %v", err)
	}
}

func TestWorkerStateDir(t *testing.T) {
	for args, want := range map[string]string{
		`service-run --state-dir="C:\Custom Dir"`: `C:\Custom Dir`,
		`service-run --state-dir relative`:        `C:\Default`,
		`service-run --state-dir`:                 `C:\Default`,
		`other --state-dir C:\Other`:              `C:\Default`,
	} {
		if got := workerStateDir(`C:\landremote.exe `+args, `C:\Default`); got != want {
			t.Errorf("%q gave %q, want %q", args, got, want)
		}
	}
}
