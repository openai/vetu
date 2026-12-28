package run

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
)

func TestForwardConsoleInput(t *testing.T) {
	for _, tc := range []struct {
		name, input, output string
		stop                bool
	}{
		{"ordinary", "abc\x03\r", "abc\x03\r", false},
		{"quoted escape", "a\x1d\x1dx", "a\x1dx", false},
		{"unknown escape", "a\x1dq", "a\x1dq", false},
		{"trailing escape", "a\x1d", "a\x1d", false},
		{"host exit", "a\x1dxignored", "a", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := iotest.OneByteReader(strings.NewReader(tc.input))
			var output bytes.Buffer
			stopped := false
			if err := forwardConsoleInput(&output, src, func() { stopped = true }); err != nil {
				t.Fatal(err)
			}
			if output.String() != tc.output || stopped != tc.stop {
				t.Fatalf("output %q, stop %t, want %q and %t", output.String(), stopped, tc.output, tc.stop)
			}
		})
	}
}

func TestRunConsoleWithLocalPTY(t *testing.T) {
	for _, mode := range []string{"escape", "idle-exit"} {
		t.Run(mode, func(t *testing.T) {
			master, tty, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer master.Close()
			defer tty.Close()
			terminalFD := int(tty.Fd())
			before, err := term.GetState(terminalFD)
			if err != nil {
				t.Fatal(err)
			}
			out, childOutput, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			defer childOutput.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConsoleTestChild$")
			cmd.Env = []string{"VETU_CONSOLE_TEST_CHILD=" + mode}
			cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, childOutput, io.Discard
			cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
			cmd.WaitDelay = time.Second
			done := make(chan error, 1)
			go func() { done <- runWithConsole(cmd, tty, cancel) }()
			if err := out.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(out)
			readLine := func(expected string) {
				t.Helper()
				line, err := reader.ReadString('\n')
				if err != nil || line != expected+"\n" {
					t.Fatalf("child output = %q (%v), want %q", line, err, expected)
				}
			}
			readLine("ready")
			if mode == "escape" {
				if _, err := master.Write([]byte{'A', 0x03}); err != nil {
					t.Fatal(err)
				}
				readLine("guest: 4103")
				if _, err := master.Write([]byte{consoleEscape, 'x'}); err != nil {
					t.Fatal(err)
				}
				readLine("host stop")
			}
			select {
			case err := <-done:
				if mode == "escape" && !errors.Is(err, context.Canceled) {
					t.Fatalf("host exit did not cancel command: %v", err)
				}
				if mode == "idle-exit" && err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("relay did not stop when child exited")
			}
			after, err := term.GetState(terminalFD)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatal("host terminal settings were not restored")
			}
		})
	}
}

func TestConsoleTestChild(t *testing.T) {
	mode := os.Getenv("VETU_CONSOLE_TEST_CHILD")
	if mode == "" {
		return
	}
	fd := int(os.Stdin.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		t.Fatal(err)
	}
	defer term.Restore(fd, state)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	defer signal.Stop(signals)
	fmt.Println("ready")
	if mode == "idle-exit" {
		return
	}

	var first [2]byte
	if _, err := io.ReadFull(os.Stdin, first[:]); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("guest: %x\n", first)
	seen := make(chan [2]byte, 1)
	go func() {
		var next [2]byte
		if _, err := io.ReadFull(os.Stdin, next[:]); err == nil {
			seen <- next
		}
	}()
	select {
	case next := <-seen:
		fmt.Printf("guest saw escape: %x\n", next)
	case <-signals:
		fmt.Println("host stop")
	case <-time.After(3 * time.Second):
		t.Fatal("no host signal or guest bytes")
	}
}
