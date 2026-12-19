package main

import (
	"fmt"
	"os"

	"github.com/wjkoh/ghostteam/internal/app"
)

var (
	BuildVersion = "v0.1.0-dev"
	GitRevision  = "local"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		fmt.Printf("ghostteam %s (%s)\n", BuildVersion, GitRevision)
	case "validate-config":
		if err := app.RunValidate(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "seed-gaps":
		if err := app.RunSeedGaps(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "serve":
		if err := app.RunServeCLI(os.Args[2:], BuildVersion); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "watch-audio":
		if err := app.RunWatchAudioCLI(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "upload-audio":
		if err := app.RunUploadAudioCLI(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "token":
		if err := app.RunTokenCLI(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	case "export-evals":
		if err := app.RunExportEvalsCLI(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "Usage: ghostteam <serve|watch-audio|upload-audio|token|export-evals|validate-config|seed-gaps|version> [flags]")
}
