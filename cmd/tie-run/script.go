package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/uidbz/tie/runscript"

	"github.com/urfave/cli/v3"
)

// scriptFile returns the script path when the first argument names a tie
// script (`tie-run run.tie [args...]`), and the arguments after it. Anything
// after the script name belongs to the script, flags included.
func scriptFile(args []string) (path string, rest []string, ok bool) {
	if len(args) < 2 || !strings.HasSuffix(args[1], runscript.DefaultBrand.Ext) {
		return "", nil, false
	}
	return args[1], args[2:], true
}

// cmdNewScript writes a starter script.
func cmdNewScript() *cli.Command {
	return &cli.Command{
		Name:      "new-script",
		Usage:     "Write a starter Risor v3 script (upload, run, download)",
		ArgsUsage: "<image> [file]",
		Description: "new-script writes a starter script that uploads test-input, runs\n" +
			"<image> on it, prints the app's output and downloads the result. The\n" +
			"file defaults to run" + runscript.DefaultBrand.Ext + ". Run it with: tie-run run" + runscript.DefaultBrand.Ext,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "runner", Usage: "Write this runner into the script (default: use " + runnerEnvVar + ")"},
			&cli.StringFlag{Name: "app", Usage: "Write an app path or URL to inject into the script"},
			&cli.BoolFlag{Name: "force", Usage: "Overwrite an existing file"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() < 1 {
				return errors.New("an image is required: tie-run new-script <image> [file]")
			}
			file := "run" + runscript.DefaultBrand.Ext
			if cmd.Args().Len() > 1 {
				file = cmd.Args().Get(1)
			}
			if filepath.Ext(file) != runscript.DefaultBrand.Ext {
				file += runscript.DefaultBrand.Ext
			}
			if _, err := os.Stat(file); err == nil && !cmd.Bool("force") {
				return fmt.Errorf("%s already exists (use --force to overwrite)", file)
			}
			src := runscript.Template(runscript.DefaultBrand, runscript.TemplateOpts{
				Image:  cmd.Args().Get(0),
				Runner: cmd.String("runner"),
				App:    cmd.String("app"),
			})
			if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
				return err
			}
			fmt.Printf("Wrote %s. Run it with: tie-run %s\n", file, file)
			return nil
		},
	}
}
