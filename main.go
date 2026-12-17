package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"

	"github.com/krizi/kubectl-orm/internal/cli"
)

var version = "0.0.1"

//go:embed all:unit all:resource all:target config.example.yaml
var bundledViews embed.FS

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := execute(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func execute(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) int {
	return executeWithCatalog(ctx, bundledViews, args, in, out, stderr)
}

func executeWithCatalog(ctx context.Context, catalog fs.FS, args []string, in io.Reader, out, stderr io.Writer) int {
	cmd := cli.NewCommand(args, catalog, version)
	cmd.SetIn(in)
	cmd.SetOut(out)
	cmd.SetErr(stderr)
	if err := cmd.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(stderr, "kubectl-orm:", err)
		var status interface{ ExitCode() int }
		if errors.As(err, &status) {
			return status.ExitCode()
		}
		return 1
	}
	return 0
}
