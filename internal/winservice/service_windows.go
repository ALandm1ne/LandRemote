package winservice

import (
	"context"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

type Service struct {
	Supervisor Supervisor
	// Prepare runs after SCM registration while StartPending is visible.
	// Finish also releases a partially prepared manager on startup failure.
	Prepare func() error
	Finish  func() error
	// These callbacks fence the old authorization immediately, before the
	// asynchronous console rescan. They must not wait for worker cleanup.
	OnSessionChange func(event uint32)
	OnPowerEvent    func(event uint32)
}

var _ svc.Handler = Service{}

func IsWindowsService() (bool, error) {
	return svc.IsWindowsService()
}

func RunWindowsService(name string, s Service) error {
	return svc.Run(name, s)
}

func (s Service) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (specific bool, code uint32) {
	changes <- svc.Status{State: svc.StartPending, CheckPoint: 1, WaitHint: 15000}
	if s.Finish != nil {
		defer func() {
			if s.Finish() != nil {
				specific, code = true, 1
			}
		}()
	}
	if s.Prepare != nil && s.Prepare() != nil {
		return true, 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	connect := make(chan struct{}, 1)
	done := make(chan error, 1)
	s.Supervisor.resetOnNotification = s.OnSessionChange != nil || s.OnPowerEvent != nil
	status := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown | svc.AcceptPreShutdown | svc.AcceptSessionChange}
	if s.OnPowerEvent != nil {
		status.Accepts |= svc.AcceptPowerEvent
	}
	changes <- status
	go func() { done <- s.Supervisor.Run(ctx, connect) }()
	for {
		select {
		case err := <-done:
			if err != nil {
				return true, 1
			}
			return false, 0
		case req, ok := <-requests:
			if !ok {
				requests = nil
			}
			if !ok || req.Cmd == svc.Stop || req.Cmd == svc.Shutdown || req.Cmd == svc.PreShutdown {
				if status.State != svc.StopPending {
					cancel()
					wait := s.Supervisor.restartPolicy().StopTimeout + terminationWait
					status = svc.Status{State: svc.StopPending, CheckPoint: 1, WaitHint: uint32(wait.Milliseconds())}
					changes <- status
				}
				continue
			}
			switch req.Cmd {
			case svc.Interrogate:
				changes <- status
			case svc.SessionChange, svc.PowerEvent:
				if status.State != svc.Running {
					continue
				}
				if req.Cmd == svc.PowerEvent {
					if s.OnPowerEvent == nil {
						continue
					}
					s.OnPowerEvent(req.EventType)
				} else if s.OnSessionChange != nil {
					s.OnSessionChange(req.EventType)
				} else if req.EventType != windows.WTS_CONSOLE_CONNECT {
					continue
				}
				select {
				case connect <- struct{}{}:
				default:
				}
			}
		}
	}
}
