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
	install := flag.Bool("install", false, "install and start the Windows service")
	uninstall := flag.Bool("uninstall", false, "stop and remove the Windows service")
	uninstallAll := flag.Bool("uninstall-all", false, "confirm and remove the service, program, settings and logs")
	setup := flag.Bool("setup", false, "open the Open Print Room setup page (Windows)")
	flag.Parse()
	exePath, _ := os.Executable()
	setupMode := setupModeSelected(*setup, *install, *uninstall, *uninstallAll, *pairMode, exePath)
	modes := 0
	for _, enabled := range []bool{*install, *uninstall, *uninstallAll, *pairMode, setupMode} {
		if enabled {
			modes++
		}
	}
	if modes > 1 {
		fmt.Fprintln(os.Stderr, "print-pc: choose only one of -install, -uninstall, -uninstall-all, -pair or -setup")
		os.Exit(1)
	}
	if *uninstallAll {
		removed, err := uninstallAllPlatform()
		if err != nil {
			fmt.Fprintln(os.Stderr, "print-pc:", err)
			os.Exit(1)
		}
		if removed {
			fmt.Println("Removed.")
		}
		return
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

	var err error
	switch {
	case setupMode:
		err = runSetup(ctx)
	case *pairMode:
		if *serviceURL == "" || *pairCode == "" {
			err = fmt.Errorf("-pair requires -service and -code")
		} else {
			err = pairPrintPC(ctx, *serviceURL, *pairCode, *configPath, *queue, *name, *color)
		}
	default:
		err = runPlatform(ctx, *configPath)
	}
	if err != nil {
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
