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
	install := flag.Bool("install", false, "install and start the Windows service")
	uninstall := flag.Bool("uninstall", false, "stop and remove the Windows service")
	flag.Parse()
	if *install && *uninstall {
		fmt.Fprintln(os.Stderr, "print-pc: choose either -install or -uninstall")
		os.Exit(1)
	}
	if *install || *uninstall {
		var err error
		if *install {
			err = installPlatform(*configPath)
		} else {
			err = uninstallPlatform()
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "print-pc:", err)
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if err := runPlatform(ctx, *configPath); err != nil {
		fmt.Fprintln(os.Stderr, "print-pc:", err)
		os.Exit(1)
	}
}

// defaultConfigPath returns %ProgramData%\Open Print Room\print-pc.json on
// Windows. The environment variable is honoured on every system so that the
// path logic can be tested anywhere.
func defaultConfigPath() string {
	if dir := os.Getenv("ProgramData"); dir != "" {
		return filepath.Join(dir, "Open Print Room", "print-pc.json")
	}
	if runtime.GOOS == "windows" {
		return `C:\ProgramData\Open Print Room\print-pc.json`
	}
	return filepath.Join(os.TempDir(), "OpenPrintRoom", "print-pc.json")
}
