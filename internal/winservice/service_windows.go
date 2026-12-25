package winservice

import (
	"context"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

type Service struct{ Supervisor Supervisor }

var _ svc.Handler = Service{}

func IsWindowsService() (bool, error) {
	return svc.IsWindowsService()
}

func RunWindowsService(name string, s Service) error {
	return svc.Run(name, s)
}

func (s Service) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	connect := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() { done <- s.Supervisor.Run(ctx, connect) }()
	status := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown | svc.AcceptPreShutdown | svc.AcceptSessionChange}
	changes <- status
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
			case svc.SessionChange:
				if status.State == svc.Running && req.EventType == windows.WTS_CONSOLE_CONNECT {
					select {
					case connect <- struct{}{}:
					default:
					}
				}
			}
		}
	}
}
