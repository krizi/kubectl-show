package show

import (
	"os"

	"golang.org/x/sys/windows"
)

// x/term moves and redraws the input line with VT sequences. The Windows
// console has a separate mode for the output screen buffer.
func enableShellOutput(out *os.File) (func(), error) {
	handle := windows.Handle(out.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return nil, err
	}
	if err := windows.SetConsoleMode(handle, mode|windows.ENABLE_PROCESSED_OUTPUT|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING); err != nil {
		return nil, err
	}
	return func() { _ = windows.SetConsoleMode(handle, mode) }, nil
}
