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

func readLineFrom(reader io.Reader) (string, error) {
	r := bufio.NewReader(reader)
	line, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("service", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "config.json", "path to the JSON config file")
	hashPasswordFlag := fs.Bool("hash-password", false, "read a password from stdin and print its hash for the config file")
	genHashFlag := fs.Bool("gen-hash", false, "read a password from stdin and print its admin password hash for the config file")
	hashTokenFlag := fs.Bool("hash-token", false, "read a token from stdin and print its SHA-256 hex hash for the config file")
	genSecretFlag := fs.Bool("gen-secret", false, "print a fresh random pass_secret")
	genTokenFlag := fs.Bool("gen-token", false, "print a fresh random bearer or personal link token")
	ippProbeFlag := fs.String("ipp-probe", "", "path to a log file; enables IPP probe mode")
	probeListenFlag := fs.String("listen", "127.0.0.1:631", "listen address in IPP probe mode")
	probeCertFlag := fs.String("cert", "", "TLS certificate path in IPP probe mode")
	probeKeyFlag := fs.String("key", "", "TLS key path in IPP probe mode")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	probeSet := false
	configSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "ipp-probe":
			probeSet = true
		case "config":
			configSet = true
		}
	})
	if probeSet {
		if configSet {
			fmt.Fprintln(stderr, "service: -ipp-probe cannot be used with -config")
			return 1
		}
		return runIPPProbe(*ippProbeFlag, *probeListenFlag, *probeCertFlag, *probeKeyFlag, stderr)
	}

	if *genSecretFlag {
		secret, err := generateSecret()
		if err != nil {
			fmt.Fprintln(stderr, "service: a secret could not be made")
			return 1
		}
		fmt.Fprintln(stdout, secret)
		return 0
	}
	if *genTokenFlag {
		token, err := protocol.NewToken()
		if err != nil {
			fmt.Fprintln(stderr, "service: a token could not be made")
			return 1
		}
		fmt.Fprintln(stdout, token)
		return 0
	}
	if *hashPasswordFlag || *genHashFlag {
		password, err := readLineFrom(stdin)
		if err != nil || password == "" {
			fmt.Fprintln(stderr, "service: a password is needed on stdin")
			return 1
		}
		hash, err := hashPassword(password)
		if err != nil {
			fmt.Fprintln(stderr, "service: the password could not be hashed")
			return 1
		}
		fmt.Fprintln(stdout, hash)
		return 0
	}
	if *hashTokenFlag {
		token, err := readLineFrom(stdin)
		if err != nil || token == "" {
			fmt.Fprintln(stderr, "service: a token is needed on stdin")
			return 1
		}
		fmt.Fprintln(stdout, protocol.HashToken(token))
		return 0
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(stderr, "service:", err)
		return 1
	}
	svc, err := NewService(cfg, log.Default())
	if err != nil {
		fmt.Fprintln(stderr, "service:", err)
		return 1
	}
	defer svc.Close()
	svc.StartSweeper()

	srv, err := newHTTPServer(cfg, svc.Handler())
	if err != nil {
		fmt.Fprintln(stderr, "service:", err)
		return 1
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		fmt.Fprintln(stderr, "service: the listen address could not be opened")
		return 1
	}
	log.Printf("service listening on %s", ln.Addr().String())
	if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(stderr, "service: the server stopped")
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
