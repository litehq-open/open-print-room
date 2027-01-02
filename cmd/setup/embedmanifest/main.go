// Command embedmanifest adds a Windows application manifest to a PE
// executable that was built without resources, and checks that an executable
// has the administrator manifest.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/litehq-open/open-print-room/cmd/setup/manifest"
)

func main() {
	manifestPath := flag.String("manifest", "", "path to the Windows manifest file")
	exePath := flag.String("exe", "", "path to the PE executable to update")
	checkPath := flag.String("check", "", "path to a PE executable to check for the administrator manifest")
	flag.Parse()

	if *checkPath != "" {
		data, err := os.ReadFile(*checkPath)
		if err != nil {
			fail(err)
		}
		ok, err := manifest.HasAdministrator(data)
		if err != nil {
			fail(err)
		}
		if !ok {
			fail(errors.New("administrator manifest not found"))
		}
		fmt.Println("administrator manifest ok")
		return
	}
	if *manifestPath == "" || *exePath == "" {
		flag.Usage()
		os.Exit(2)
	}
	manifestData, err := os.ReadFile(*manifestPath)
	if err != nil {
		fail(err)
	}
	data, err := os.ReadFile(*exePath)
	if err != nil {
		fail(err)
	}
	updated, err := manifest.Embed(data, manifestData)
	if err != nil {
		fail(err)
	}
	info, err := os.Stat(*exePath)
	if err != nil {
		fail(err)
	}
	if err := os.WriteFile(*exePath, updated, info.Mode().Perm()); err != nil {
		fail(err)
	}
	fmt.Printf("embedded manifest in %s\n", *exePath)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "embedmanifest:", err)
	os.Exit(1)
}
