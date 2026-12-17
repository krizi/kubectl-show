//go:build !windows

package show

import "os"

func enableShellOutput(*os.File) (func(), error) { return func() {}, nil }
