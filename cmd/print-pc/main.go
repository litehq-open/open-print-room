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
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if err := runPlatform(ctx, *configPath); err != nil {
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
