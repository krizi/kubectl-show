// Command metrics-reader is the entry point of the in-cluster query image.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/krizi/kubectl-orm/internal/metrics/prometheus"
)

func main() {
	if err := prometheus.RunReader(context.Background(), os.Getenv, os.Stdout); err != nil {
		_ = os.WriteFile("/dev/termination-log", []byte(prometheus.EncodeReaderFailure(err)), 0600)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
