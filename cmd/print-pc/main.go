package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
)

// programVersion is sent in the heartbeat request.
const programVersion = "1.0.0"

func main() {
	configPath := flag.String("config", defaultConfigPath(), "path to the print-pc config file")
	pairMode := flag.Bool("pair", false, "pair this print computer")
	serviceURL := flag.String("service", "", "service https URL")
	pairCode := flag.String("code", "", "one-time pairing code")
	queue := flag.String("queue", "", "printer queue")
	name := flag.String("name", "", "printer display name")
	color := flag.Bool("color", false, "printer supports color")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var err error
	if *pairMode {
		if *serviceURL == "" || *pairCode == "" {
			err = fmt.Errorf("-pair requires -service and -code")
		} else {
			err = pairPrintPC(ctx, *serviceURL, *pairCode, *configPath, *queue, *name, *color)
		}
	} else {
		err = runPlatform(ctx, *configPath)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "print-pc:", err)
		os.Exit(1)
	}
}

// defaultConfigPath returns %ProgramData%\OpenPrintRoom\print-pc.json on
// Windows. The environment variable is honoured on every system so that the
// path logic can be tested anywhere.
func defaultConfigPath() string {
	if dir := os.Getenv("ProgramData"); dir != "" {
		return filepath.Join(dir, "OpenPrintRoom", "print-pc.json")
	}
	if runtime.GOOS == "windows" {
		return `C:\ProgramData\OpenPrintRoom\print-pc.json`
	}
	return filepath.Join(os.TempDir(), "OpenPrintRoom", "print-pc.json")
}
