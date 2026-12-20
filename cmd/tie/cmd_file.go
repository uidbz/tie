package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/uidbz/tie/client"
	"github.com/urfave/cli/v3"
)

// resolveFileHost picks the filehost for a file command. A raw --server address
// takes precedence (with --insecure controlling TLS verification); otherwise the
// named --host is looked up in config.
func (a *app) resolveFileHost(ctx *cli.Command) (client.FileHost, error) {
	if server := ctx.String("server"); server != "" {
		return client.FileHost{URL: server, Insecure: ctx.Bool("insecure")}, nil
	}
	return a.tie.ResolveHost(ctx.String("host"))
}

// dirTreeSize totals the bytes of path, recursing into directories. It returns
// 0 when path cannot be stat-ed, letting the progress bar fall back gracefully.
func dirTreeSize(path string) int64 {
	var total int64
	filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func cmdUpload(a *app) *cli.Command {
	return &cli.Command{
		Name:  "upload",
		Usage: "Upload a file or directory to a filehost: upload [file]",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "host", Usage: "Filehost name from config (default: first of the collection's FileHosts)"},
			&cli.StringFlag{Name: "server", Usage: "Raw filehost URL, bypassing config"},
			&cli.BoolFlag{Name: "insecure", Usage: "Skip TLS certificate verification (with --server)"},
			&cli.BoolFlag{Name: "json", Usage: "Emit result as JSON"},
		},
		Action: func(_ context.Context, ctx *cli.Command) error {
			if ctx.Args().Len() < 1 {
				return exitError{code: exitUsage, msg: "upload takes one FILE"}
			}
			host, err := a.resolveFileHost(ctx)
			if err != nil {
				return err
			}
			path := ctx.Args().First()
			bar := newProgress(ctx, dirTreeSize(path), "Uploading")
			result, err := client.UploadToWithProgress(host, path, bar)
			bar.Finish()
			if err != nil {
				return err
			}
			if result.ErrorMsg != "" && len(result.Items) == 0 {
				return errors.New(result.ErrorMsg)
			}
			// A nil error does not mean the upload succeeded. The filehost can
			// refuse a write — a read-only account, a full store — and it can
			// drop a blob whose recomputed checksum disagrees with the client's
			// (422); both arrive as an item carrying its own ErrorMsg and an
			// empty hash rather than as a transport error, which is why
			// UploadToWithOptions documents that callers must check each item's
			// ErrorMsg. Collect them, print what did succeed — an upload is not
			// transactional, so the rows already stored are worth showing — and
			// then fail, so a script cannot mistake a refusal for a result.
			var failed []string
			for _, item := range result.Items {
				if item.ErrorMsg != "" {
					failed = append(failed, fmt.Sprintf("%s: %s", item.Filename, item.ErrorMsg))
				}
			}
			if result.ErrorMsg != "" && len(failed) == 0 {
				failed = append(failed, result.ErrorMsg)
			}
			format, err := outputFormat(ctx)
			if err != nil {
				return err
			}
			if ctx.Bool("json") || format == "json" {
				out, err := json.Marshal(result)
				if err != nil {
					return err
				}
				fmt.Println(string(out))
			} else {
				o, err := a.outFor(ctx, "hash", "filename")
				if err != nil {
					return err
				}
				for _, item := range result.Items {
					if item.ErrorMsg != "" {
						// Reported below. As a row it would be an empty hash
						// beside a filename, which reads as a result.
						continue
					}
					o.row(item.Hash, item.Filename)
				}
				if err := o.flush(); err != nil {
					return err
				}
			}
			if len(failed) > 0 {
				return errors.New(strings.Join(failed, "; "))
			}
			return nil
		},
	}
}

func cmdDownload(a *app) *cli.Command {
	return &cli.Command{
		Name:  "download",
		Usage: "Download a file or directory from a filehost: download SOURCE-HASH DEST (- reads hashes from stdin)",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "host", Usage: "Filehost name from config (default: first of the collection's FileHosts)"},
			&cli.StringFlag{Name: "server", Usage: "Raw filehost URL, bypassing config"},
			&cli.BoolFlag{Name: "insecure", Usage: "Skip TLS certificate verification (with --server)"},
			stdinFlag(),
		},
		Action: func(_ context.Context, ctx *cli.Command) error {
			if ctx.Args().Len() < 2 {
				return exitError{code: exitUsage, msg: "download takes SOURCE-HASH DEST (or --stdin to read hashes from stdin; a lone - cannot be followed by DEST)"}
			}
			host, err := a.resolveFileHost(ctx)
			if err != nil {
				return err
			}
			hashes := []string{ctx.Args().Get(0)}
			if wantsStdin(ctx) {
				// Several hashes land in DEST, so DEST has to be a directory;
				// saying so beats writing each download over the last (§6.7).
				hashes, err = readStdinKeys()
				if err != nil {
					return err
				}
				if len(hashes) == 0 {
					fmt.Fprintln(os.Stderr, "no hashes on stdin")
					return nil
				}
				if len(hashes) > 1 {
					if fi, err := os.Stat(ctx.Args().Get(1)); err != nil || !fi.IsDir() {
						return exitError{code: exitUsage, msg: "downloading several hashes needs DEST to be an existing directory"}
					}
				}
			}
			for _, sourceHash := range hashes {
				if err := downloadOne(a, host, sourceHash, ctx); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// downloadOne fetches one content hash to the destination named on the command
// line, with the progress bar on stderr.
func downloadOne(a *app, host client.FileHost, sourceHash string, ctx *cli.Command) error {
	total, err := client.DownloadSize(host, sourceHash)
	if err != nil {
		return err
	}
	bar := newProgress(ctx, total, "Downloading")
	err = client.DownloadFromWithProgress(host, sourceHash, ctx.Args().Get(1), bar)
	bar.Finish()
	return err
}
