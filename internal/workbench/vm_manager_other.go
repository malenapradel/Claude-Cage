//go:build !darwin

package workbench

import (
	"errors"
	"io"
)

// The picker, profile identity checks and separate NSApplication launch are
// specific to the local macOS desktop. No remote API or other shell opts in.
func DesktopVM(string, io.Reader, io.Writer) error {
	return errors.New("local VM manager requires the macOS desktop")
}

func managedVMDirectories() ([]string, error) { return nil, nil }
