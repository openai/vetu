package run

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const consoleEscape = 0x1d // Ctrl+]

func runWithConsole(cmd *exec.Cmd, terminal *os.File, cancel func()) (result error) {
	terminalFD := int(terminal.Fd())
	if !term.IsTerminal(terminalFD) {
		return cmd.Run()
	}

	// Open a pollable descriptor without changing the original stdin's flags.
	input, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", terminalFD), os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return fmt.Errorf("open console input: %w", err)
	}
	defer input.Close()

	master, slave, err := pty.Open()
	if err != nil {
		return fmt.Errorf("open serial pseudoterminal: %w", err)
	}
	defer master.Close()
	defer slave.Close()

	// The hypervisor needs a TTY on stdin, including while it is starting.
	if _, err := term.MakeRaw(int(slave.Fd())); err != nil {
		return fmt.Errorf("set serial pseudoterminal raw: %w", err)
	}
	writerFD, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("duplicate serial pseudoterminal: %w", err)
	}
	if err := unix.SetNonblock(writerFD, true); err != nil {
		_ = unix.Close(writerFD)
		return fmt.Errorf("set serial writer nonblocking: %w", err)
	}
	writer := os.NewFile(uintptr(writerFD), master.Name())
	defer writer.Close()

	state, err := term.MakeRaw(terminalFD)
	if err != nil {
		return fmt.Errorf("set host terminal raw: %w", err)
	}
	defer func() {
		if err := term.Restore(terminalFD, state); err != nil {
			result = errors.Join(result, fmt.Errorf("restore host terminal: %w", err))
		}
	}()

	cmd.Stdin = slave
	fmt.Fprint(cmd.Stderr, "Press Ctrl+] then x to stop this VM.\r\n")
	relay := make(chan error, 1)
	go func() {
		err := forwardConsoleInput(writer, input, cancel)
		if err != nil && !errors.Is(err, os.ErrClosed) && !errors.Is(err, unix.EIO) {
			cancel()
		}
		relay <- err
	}()
	result = cmd.Run()

	// The private nonblocking descriptors let Close wake an idle relay.
	_ = input.Close()
	_ = writer.Close()
	if err := <-relay; err != nil && !errors.Is(err, os.ErrClosed) && !errors.Is(err, unix.EIO) {
		return fmt.Errorf("relay serial console input: %w", err)
	}
	return result
}

func forwardConsoleInput(dst io.Writer, src io.Reader, cancel func()) error {
	var buffer [4096]byte
	var pending bool
	output := make([]byte, 0, len(buffer)+1)
	for {
		n, readErr := src.Read(buffer[:])
		output = output[:0]
		quit := false
		for _, key := range buffer[:n] {
			if pending {
				pending = false
				if key == 'x' {
					quit = true
					break
				}
				output = append(output, consoleEscape)
				if key == consoleEscape {
					continue
				}
			} else if key == consoleEscape {
				pending = true
				continue
			}
			output = append(output, key)
		}
		if errors.Is(readErr, io.EOF) && pending {
			output = append(output, consoleEscape)
		}
		if len(output) != 0 {
			if _, err := dst.Write(output); err != nil {
				return err
			}
		}
		if quit {
			cancel()
			return nil
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}
