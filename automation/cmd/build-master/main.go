// Command build-master builds a trimmed, secret-free profile master from
// the user's live Chrome profile for automation runs. Keeps: history,
// HSTS, extensions state (incl. policy/store CapSolver), Variations seed,
// WebGL/GPU residue, first-run markers. Drops: cookies/sessions,
// Singleton locks, cache blobs, crash dumps. Secrets never copied:
// extension LevelDB with any stored key is reset (per-run offline seed
// provides the key). Master is read-only; runs use -profile-copy.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/uchabokeria/autokey/automation/internal/stealth"
)

func main() {
	src := flag.String("src", "", "source profile dir (e.g. ~/.config/google-chrome)")
	dst := flag.String("dst", "", "destination master dir (created fresh)")
	extID := flag.String("ext", "pgojnojmmhpofjgdmaebadhbocahppod", "solver extension id to sanitize")
	flag.Parse()
	if *src == "" || *dst == "" {
		fmt.Fprintln(os.Stderr, "usage: build-master -src <live profile> -dst <master dir>")
		os.Exit(2)
	}
	if err := stealth.BuildMaster(*src, *dst, *extID); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	fmt.Println("master built at", *dst)
}
