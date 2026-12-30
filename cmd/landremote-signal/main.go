// landremote-signal is a lightweight, zero-database WSS rendezvous and presence
// server. It routes opaque end-to-end signed signaling envelopes and never relays
// media, input, or pairing secrets.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	ossignal "os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/netutil"
	"landremote/internal/rendezvous"
)

func main() {
	listenAddr := flag.String("listen", ":8443", "TLS listen address (e.g. :8443)")
	certPath := flag.String("cert", "server.crt", "TLS certificate PEM path")
	keyPath := flag.String("key", "server.key", "TLS private key PEM path")
	genCert := flag.Bool("gen-cert", false, "generate a self-signed Ed25519 TLS certificate if missing and print its pin")
	sanList := flag.String("san", "", "comma-separated IP/DNS SANs for --gen-cert (optional with cert pinning)")
	printPin := flag.Bool("print-pin", false, "print the SHA-256 certificate pin and exit")
	tokenFile := flag.String("token-file", "", "path to file containing enrollment token (or use LANDREMOTE_SIGNAL_TOKEN)")
	maxConns := flag.Int("max-conns", 64, "maximum concurrent WebSocket connections")
	ratePerMin := flag.Int("rate-per-min", 60, "per-IP connection rate limit per minute")
	pairRate := flag.Int("pair-rate-per-min", 10, "combined pairing attempts per IP per minute")
	maxIP := flag.Int("max-conns-per-ip", 16, "maximum concurrent WebSockets per IP including authentication")
	slotsIP := flag.Int("max-pair-slots-per-ip", 4, "maximum waiting hosts per IP")
	msgRate := flag.Int("msg-rate-per-min", 600, "authenticated WebSocket messages per minute per connection")
	assistEnable := flag.Bool("assist-enable", false, "enable temporary assistance on /v1/assist/ws")
	assistConns := flag.Int("assist-max-conns", 256, "maximum concurrent assistance WebSockets")
	assistSlots := flag.Int("assist-max-slots", 128, "maximum published assistance slots")
	assistReservations := flag.Int("assist-max-reservations", 64, "maximum simultaneous assistance reservations")
	assistCreate := flag.Int("assist-create-rate", 3, "assistance slot creations per IP per minute")
	assistJoin := flag.Int("assist-join-rate", 10, "assistance join attempts per IP per minute")
	flag.Parse()

	if *genCert {
		if _, err := os.Stat(*certPath); errors.Is(err, os.ErrNotExist) {
			var hosts []string
			for _, h := range strings.Split(*sanList, ",") {
				if h = strings.TrimSpace(h); h != "" {
					hosts = append(hosts, h)
				}
			}
			pin, err := rendezvous.GenerateSelfSignedCert(*certPath, *keyPath, hosts)
			if err != nil {
				fmt.Fprintln(os.Stderr, "FAIL: generate cert:", err)
				os.Exit(1)
			}
			fmt.Println("generated TLS certificate; pin:", pin)
		}
	}

	pin, err := rendezvous.LoadCertFingerprint(*certPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL: load cert:", err)
		os.Exit(1)
	}
	if *printPin {
		fmt.Println(pin)
		return
	}

	token := strings.TrimSpace(os.Getenv("LANDREMOTE_SIGNAL_TOKEN"))
	if *tokenFile != "" {
		raw, err := os.ReadFile(*tokenFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "FAIL: read token file:", err)
			os.Exit(1)
		}
		token = strings.TrimSpace(string(raw))
	}
	if token == "" {
		fmt.Fprintln(os.Stderr, "WARN: running without enrollment token; set LANDREMOTE_SIGNAL_TOKEN or --token-file in production")
	}

	tlsCfg, err := rendezvous.ServerTLSConfig(*certPath, *keyPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL: load TLS keypair:", err)
		os.Exit(1)
	}

	if *assistConns <= 0 {
		*assistConns = 256
	}
	srv := rendezvous.NewServer(rendezvous.ServerConfig{
		EnrollmentToken:        token,
		MaxConns:               *maxConns,
		PairRatePerMin:         *pairRate,
		MaxConnsPerIP:          *maxIP,
		MaxPairSlotsPerIP:      *slotsIP,
		MsgRatePerMin:          *msgRate,
		RatePerMin:             *ratePerMin,
		AssistEnable:           *assistEnable,
		AssistMaxConns:         *assistConns,
		AssistMaxSlots:         *assistSlots,
		AssistMaxReservations:  *assistReservations,
		AssistCreateRatePerMin: *assistCreate,
		AssistJoinRatePerMin:   *assistJoin,
		Log:                    os.Stdout,
	})
	hs := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	tcp, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL: listen:", err)
		os.Exit(1)
	}

	// Bound even sockets still negotiating TLS or sending HTTP headers.
	listenerLimit := max(64, *maxConns) + 32
	if *assistEnable {
		listenerLimit += *assistConns
	}
	ln := tls.NewListener(netutil.LimitListener(tcp, listenerLimit), tlsCfg)
	fmt.Printf("landremote-signal listening on %s (TLS 1.3)\n", *listenAddr)
	fmt.Printf("temporary assistance /v1/assist/ws enabled=%t\n", *assistEnable)
	fmt.Printf("cert-pin: %s\n", pin)

	ctx, stop := ossignal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		srv.CloseAll()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutCtx)
	case err := <-errCh:
		if err != nil {
			fmt.Fprintln(os.Stderr, "FAIL:", err)
			os.Exit(1)
		}
	}
}
