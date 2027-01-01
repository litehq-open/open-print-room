package main

import (
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"
)

type config struct {
	mode   string
	addr   string
	secret string
	token  string
	fault  string
	cert   string
	key    string
}

func main() {
	var cfg config
	flag.StringVar(&cfg.mode, "mode", "print-service", "mode: connected or print-service")
	flag.StringVar(&cfg.addr, "addr", "127.0.0.1:8080", "listen address")
	flag.StringVar(&cfg.secret, "secret", "", "shared secret for signing member passes (connected mode)")
	flag.StringVar(&cfg.token, "token", "harbour-test-token", "bearer token accepted by the API")
	flag.StringVar(&cfg.fault, "fault", "", "print-service test fault: drop-report, duplicate-offer, 500-once, slow-download, state-unknown")
	flag.StringVar(&cfg.cert, "cert", "", "TLS certificate file (HTTPS)")
	flag.StringVar(&cfg.key, "key", "", "TLS private key file (HTTPS)")
	flag.Parse()
	if err := run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "pretend-system:", err)
		os.Exit(1)
	}
}

func handlerFor(cfg config) (http.Handler, error) {
	switch cfg.mode {
	case "connected":
		c, err := newConnectedSystem(cfg.secret, cfg.token)
		if err != nil {
			return nil, err
		}
		return c.handler(), nil
	case "print-service":
		s, err := newPrintService(cfg.token, cfg.fault)
		if err != nil {
			return nil, err
		}
		return s.handler(), nil
	default:
		return nil, fmt.Errorf("unknown mode %q (want connected or print-service)", cfg.mode)
	}
}

func newServer(cfg config) (*http.Server, error) {
	h, err := handlerFor(cfg)
	if err != nil {
		return nil, err
	}
	hasCert := cfg.cert != ""
	hasKey := cfg.key != ""
	if hasCert != hasKey {
		return nil, errors.New("both -cert and -key are required for HTTPS")
	}
	if cfg.mode == "print-service" && !hasCert {
		return nil, errors.New("-cert and -key are required in print-service mode")
	}
	srv := &http.Server{
		Addr:              cfg.addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	if hasCert {
		cert, err := tls.LoadX509KeyPair(cfg.cert, cfg.key)
		if err != nil {
			return nil, fmt.Errorf("load certificate: %w", err)
		}
		srv.TLSConfig = &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		}
	}
	return srv, nil
}

func run(cfg config) error {
	srv, err := newServer(cfg)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return err
	}
	log.Printf("pretend-system mode=%s listening on %s", cfg.mode, ln.Addr())
	var serveErr error
	if srv.TLSConfig != nil {
		serveErr = srv.ServeTLS(ln, "", "")
	} else {
		serveErr = srv.Serve(ln)
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		return nil
	}
	return serveErr
}
