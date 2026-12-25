package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"time"
)

// The address source is scoped to the one known test controller. It supplies a
// hint, never a key, deployment command, or authority to use a different peer.
type controllerAddress func(context.Context) (netip.Addr, error)

func manualControllerAddress(fixed string, input io.Reader, prompt io.Writer) controllerAddress {
	if fixed != "" {
		return func(context.Context) (netip.Addr, error) { return parseLAN(fixed) }
	}
	r := bufio.NewReader(input) // keep buffered lines across attempts
	return func(ctx context.Context) (netip.Addr, error) {
		fmt.Fprint(prompt, "Laptop current Wi-Fi IPv4: ")
		type reply struct {
			text string
			err  error
		}
		line := make(chan reply, 1)
		// A Windows console read is blocking. Cancel the CLI without closing
		// the caller's stdin; a canceled command will not request another hint.
		go func() {
			text, err := r.ReadString('\n')
			line <- reply{strings.TrimSpace(text), err}
		}()
		select {
		case <-ctx.Done():
			return netip.Addr{}, ctx.Err()
		case v := <-line:
			if v.err != nil && !(v.err == io.EOF && v.text != "") {
				return netip.Addr{}, fmt.Errorf("read controller address: %w", v.err)
			}
			return parseLAN(v.text)
		}
	}
}

func privateIPv4(ip netip.Addr) bool { return ip.Is4() && ip.IsPrivate() }

// Setup has its own deadline. Run under the session context and always release
// this attempt's resources, even if the user stops after successful preparation.
type preparedAttempt struct {
	start   func(context.Context) error
	release func()
}

func (a preparedAttempt) run(ctx context.Context) error {
	defer a.release()
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.start(ctx)
}

type prepareController func(context.Context, netip.Addr) (preparedAttempt, error)

// CLI bootstrap only. The actual WebRTC sessions take Signaling, not a
// directory or deployer. Only the session can report a retryable disconnect;
// address lookup, host-key checks and deployment always fail closed.
type controllerBootstrap struct {
	address controllerAddress
	prepare prepareController
}

func (b controllerBootstrap) run(ctx context.Context, local netip.Addr, retryOnce bool, notices io.Writer) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ip, err := b.address(ctx)
		if err != nil {
			return err
		}
		if !privateIPv4(ip) {
			return errors.New("candidate: expected a private IPv4 address")
		}
		if ip == local {
			return errors.New("candidate: peer address is local")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		setup, cancel := context.WithTimeout(ctx, 2*time.Minute)
		attempt, err := b.prepare(setup, ip)
		cancel()
		if err != nil {
			return err
		}
		err = attempt.run(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		if !retryOnce || reasonFor(err) != endLinkLost {
			return err
		}
		retryOnce = false
		fmt.Fprintln(notices, "Verified data path lost; resolving the controller address and rechecking its pinned identity once.")
	}
}
