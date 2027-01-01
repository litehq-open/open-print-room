package main

import (
	"bufio"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/litehq-open/open-print-room/internal/protocol"
)

func newHTTPServer(cfg Config, handler http.Handler) (*http.Server, error) {
	if cfg.Listen == "" {
		return nil, errors.New("listen is required")
	}
	if cfg.Cert == "" || cfg.Key == "" {
		return nil, errors.New("both cert and key are required; there is no plain HTTP")
	}
	cert, err := tls.LoadX509KeyPair(cfg.Cert, cfg.Key)
	if err != nil {
		return nil, errors.New("the TLS certificate and key could not be loaded")
	}
	return &http.Server{
		Addr:    cfg.Listen,
		Handler: handler,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}, nil
}

func readLine() (string, error) {
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func main() {
	configPath := flag.String("config", "config.json", "path to the JSON config file")
	hashPasswordFlag := flag.Bool("hash-password", false, "read a password from stdin and print its hash for the config file")
	hashTokenFlag := flag.Bool("hash-token", false, "read a token from stdin and print its SHA-256 hex hash for the config file")
	flag.Parse()

	if *hashPasswordFlag {
		password, err := readLine()
		if err != nil || password == "" {
			fmt.Fprintln(os.Stderr, "service: a password is needed on stdin")
			os.Exit(1)
		}
		hash, err := hashPassword(password)
		if err != nil {
			fmt.Fprintln(os.Stderr, "service: the password could not be hashed")
			os.Exit(1)
		}
		fmt.Println(hash)
		return
	}
	if *hashTokenFlag {
		token, err := readLine()
		if err != nil || token == "" {
			fmt.Fprintln(os.Stderr, "service: a token is needed on stdin")
			os.Exit(1)
		}
		fmt.Println(protocol.HashToken(token))
		return
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "service:", err)
		os.Exit(1)
	}
	svc, err := NewService(cfg, log.Default())
	if err != nil {
		fmt.Fprintln(os.Stderr, "service:", err)
		os.Exit(1)
	}
	defer svc.Close()
	svc.StartSweeper()

	srv, err := newHTTPServer(cfg, svc.Handler())
	if err != nil {
		fmt.Fprintln(os.Stderr, "service:", err)
		os.Exit(1)
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "service: the listen address could not be opened")
		os.Exit(1)
	}
	log.Printf("service listening on %s", ln.Addr().String())
	if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "service: the server stopped")
		os.Exit(1)
	}
}
