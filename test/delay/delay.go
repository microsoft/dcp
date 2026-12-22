/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"

	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/logger"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/process"
)

func main() {
	log := logger.New("delay")
	err := newMainCommand(log).Execute()
	if err != nil {
		os.Exit(1)
	} else {
		os.Exit(flags.exitCode)
	}
}

type delayFlagData struct {
	delay          time.Duration
	exitCode       int
	childSpec      string
	ignoreSigTerm  bool
	childIgnoreSig bool
	holdPipe       bool
	coupleChildren bool
	forkChildren   bool
	reportReady    bool
	readyFile      string
	dapStdio       bool
	dapListen      int
	echoStdio      bool
	stderrBytes    int
}

var (
	flags delayFlagData
)

const (
	delayFlag          = "delay"
	exitCodeFlag       = "exit-code"
	childSpecFlag      = "child-spec"
	ignoreSigtermFlag  = "ignore-sigterm"
	childIgnoreSigFlag = "child-ignore-sigterm"
	holdPipeFlag       = "hold-pipe"
	coupleChildrenFlag = "couple-children"
	forkChildrenFlag   = "fork-children"
	reportReadyFlag    = "report-ready"
	readyFileFlag      = "ready-file"
	dapStdioFlag       = "dap-stdio"
	dapListenFlag      = "dap-listen"
	echoStdioFlag      = "echo-stdio"
	stderrBytesFlag    = "stderr-bytes"

	// The length of each line written to stderr when --stderr-bytes is specified, including the line terminator.
	stderrLineSize = 1024
)

func newMainCommand(log *logger.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "delay",
		Short: "A simple program that waits for a specified number of time before exiting.",
		Long: `A simple program that waits for a specified number of time before exiting.

It will exit sooner if SIGTERM or SIGINT is received.
You can also ask it to exit with a specific exit code.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMain(log.Logger)
		},
		Args: cobra.NoArgs,
	}

	cmd.Flags().DurationVarP(&flags.delay, delayFlag, "d", 0, "The amount of time to wait before exiting, for example 3s (3 seconds), 1h10m15s (one hour, ten minutes ,and 15 seconds). Use ms suffix for milliseconds, us suffix for microseconds.")
	cmd.Flags().IntVarP(&flags.exitCode, exitCodeFlag, "e", 0, "The exit code to return when the program exits. If omitted, the program will exit with code 0.")
	cmd.Flags().StringVar(&flags.childSpec, childSpecFlag, "", "How many child, grandchild, etc. processes to run. For example, the value '2,1' will result in running 2 child processes, each of which will run 1 child on their own (two children, and two grandchildren total). The children will use the same values for delay and exit code as the parent process. The parent process will NOT pass any signals to the children, so if signals are used to stop the program, they have to be sent to each descendant separately.")
	cmd.Flags().BoolVar(&flags.ignoreSigTerm, ignoreSigtermFlag, false, "If specified, the program will ignore SIGTERM signal. SIGINT will still work as an early exit request.")
	cmd.Flags().BoolVar(&flags.childIgnoreSig, childIgnoreSigFlag, false, "If specified with --child-spec, child processes and their descendants ignore SIGTERM, while this process keeps its own signal handling.")
	cmd.Flags().BoolVar(&flags.holdPipe, holdPipeFlag, false, "If specified with --child-spec, children inherit stdout and stderr and keep those pipes open after the parent exits.")
	cmd.Flags().BoolVar(&flags.coupleChildren, coupleChildrenFlag, false, "If specified, child processes stay in the parent's process group instead of being decoupled.")
	cmd.Flags().BoolVar(&flags.forkChildren, forkChildrenFlag, false, "If specified, child processes are started in a separate process group; on Windows they are also started in a separate console.")
	cmd.Flags().BoolVar(&flags.reportReady, reportReadyFlag, false, "If specified, write the process PID to stdout after signal handling and child startup are ready.")
	cmd.Flags().StringVar(&flags.readyFile, readyFileFlag, "", "Create this file after all direct children have started. The file must not already exist. This option is not passed to children.")
	cmd.Flags().BoolVar(&flags.dapStdio, dapStdioFlag, false, "Serve minimal DAP responses on stdin/stdout and exit after disconnect. This option is not passed to children.")
	cmd.Flags().IntVar(&flags.dapListen, dapListenFlag, 0, "Listen on this 127.0.0.1 TCP port and serve minimal DAP responses on each accepted connection, closing it after disconnect, until stopped. This option is not passed to children.")
	cmd.Flags().BoolVar(&flags.echoStdio, echoStdioFlag, false, "Echo raw stdin to stdout until EOF and announce readiness on stderr. This option is not passed to children.")
	cmd.Flags().IntVar(&flags.stderrBytes, stderrBytesFlag, 0, "Write at least this many bytes of output, in 1 KiB lines, to stderr after starting children, before reporting readiness. Writing blocks while stderr is a full pipe. This option is not passed to children.")

	return cmd
}

func echoStdio(input io.Reader, output, diagnostic io.Writer) error {
	if _, readyErr := fmt.Fprintln(diagnostic, "stdio echo ready"); readyErr != nil {
		return readyErr
	}
	_, copyErr := io.Copy(output, input)
	return copyErr
}

func runMain(log logr.Logger) error {
	if flags.exitCode < 0 || flags.exitCode > 125 {
		return fmt.Errorf("the exit code must be between 0 and 125 inclusive")
	}
	if flags.coupleChildren && flags.forkChildren {
		return fmt.Errorf("the %s and %s flags cannot be used together", coupleChildrenFlag, forkChildrenFlag)
	}
	if flags.holdPipe && flags.childSpec == "" {
		return fmt.Errorf("the %s flag requires %s", holdPipeFlag, childSpecFlag)
	}
	if flags.childIgnoreSig && flags.childSpec == "" {
		return fmt.Errorf("the %s flag requires %s", childIgnoreSigFlag, childSpecFlag)
	}
	if flags.childIgnoreSig && flags.holdPipe {
		return fmt.Errorf("the %s and %s flags cannot be used together", childIgnoreSigFlag, holdPipeFlag)
	}
	if flags.stderrBytes < 0 {
		return fmt.Errorf("the %s value cannot be negative", stderrBytesFlag)
	}
	if flags.dapStdio || flags.dapListen != 0 {
		if flags.reportReady || flags.readyFile != "" || flags.echoStdio || flags.stderrBytes != 0 || flags.holdPipe ||
			(flags.dapStdio && flags.dapListen != 0) {
			return fmt.Errorf("DAP mode cannot be combined with readiness output, inherited output pipes or another DAP mode")
		}
		// The listener is bound before children start, so a listen failure cannot leave them running.
		var listener net.Listener
		if flags.dapListen != 0 {
			if flags.dapListen < 1 || flags.dapListen > 65535 {
				return fmt.Errorf("the %s port must be between 1 and 65535", dapListenFlag)
			}
			var listenErr error
			listener, listenErr = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(flags.dapListen)))
			if listenErr != nil {
				return listenErr
			}
			defer func() { _ = listener.Close() }()
		}
		// Children start before the adapter serves DAP, so they are part of its process tree once it is ready.
		if childErr := runChildrenAsNeeded(); childErr != nil {
			return childErr
		}
		if listener != nil {
			return serveDAPListener(listener)
		}
		return serveDAP(os.Stdin, os.Stdout)
	}
	if flags.echoStdio {
		if flags.childSpec != "" || flags.reportReady || flags.readyFile != "" || flags.stderrBytes != 0 {
			return fmt.Errorf("stdio echo mode cannot be combined with child or readiness output")
		}
		return echoStdio(os.Stdin, os.Stdout, os.Stderr)
	}

	shutdownCh := make(chan os.Signal, 1)
	ctx, shutdownCancelFn := context.WithCancel(context.Background())
	defer shutdownCancelFn()
	// Install signal handling before descendants can be observed and stopped.
	signal.Notify(shutdownCh, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
	defer signal.Stop(shutdownCh)
	go func(signalCtx context.Context) {
		for {
			select {
			case <-signalCtx.Done():
				return
			case sig, received := <-shutdownCh:
				if !received {
					shutdownCancelFn()
					return
				}
				log.Info("Received signal", "signal", sig)
				if flags.ignoreSigTerm && (sig == syscall.SIGTERM || sig == os.Interrupt) {
					continue
				}
				shutdownCancelFn()
				return
			}
		}
	}(ctx)

	err := runChildrenAsNeeded()
	if err != nil {
		return err
	}
	if flags.stderrBytes > 0 {
		if writeErr := writeStderrOutput(flags.stderrBytes); writeErr != nil {
			return writeErr
		}
	}
	if flags.reportReady {
		fmt.Fprintf(os.Stdout, "Ready: %d\n", os.Getpid())
	}

	if flags.readyFile != "" {
		readyFile, createErr := usvc_io.CreateNewFile(flags.readyFile, osutil.PermissionOnlyOwnerReadWrite)
		if createErr != nil {
			return fmt.Errorf("could not create readiness file: %w", createErr)
		}
		if closeErr := readyFile.Close(); closeErr != nil {
			return fmt.Errorf("could not close readiness file: %w", closeErr)
		}
	}

	if flags.delay != 0 {
		var cancelFn context.CancelFunc
		ctx, cancelFn = context.WithTimeout(ctx, flags.delay)
		defer cancelFn()
	}

	<-ctx.Done()

	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		log.Info("Received request to exit")
		fmt.Fprintln(os.Stdout, "Received request to exit")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		log.Info("Ran to completion")
		fmt.Fprintln(os.Stdout, "Ran to completion")
	default:
		log.Error(ctx.Err(), "Unexpected context copletion")
		fmt.Fprintf(os.Stdout, "Unexpected context completion: %v\n", ctx.Err())
	}

	if flags.exitCode != 0 {
		os.Exit(flags.exitCode)
	}

	return nil
}

func runChildrenAsNeeded() error {
	if flags.childSpec == "" {
		return nil
	}

	descendantCounts := strings.Split(flags.childSpec, ",")
	childCount, err := strconv.ParseUint(descendantCounts[0], 10, 8) // Convert to uint8, base 10
	if err != nil {
		return fmt.Errorf("invalid child spec: %w", err)
	}
	if childCount == 0 {
		return fmt.Errorf("invalid child spec: number of children cannot be zero")
	}

	delayExec, err := os.Executable()
	if err != nil {
		return fmt.Errorf("could not get the path of the delay program: %w", err)
	}
	childExecArgs := []string{}
	if flags.delay != 0 {
		childExecArgs = append(childExecArgs, fmt.Sprintf("--%s", delayFlag), flags.delay.String())
	}
	if flags.exitCode != 0 {
		childExecArgs = append(childExecArgs, fmt.Sprintf("--%s", exitCodeFlag), strconv.Itoa(flags.exitCode))
	}
	descendantCounts = descendantCounts[1:]
	if len(descendantCounts) > 0 {
		childExecArgs = append(childExecArgs, fmt.Sprintf("--%s", childSpecFlag), strings.Join(descendantCounts, ","))
	}
	if flags.coupleChildren {
		childExecArgs = append(childExecArgs, fmt.Sprintf("--%s", coupleChildrenFlag))
	}
	if flags.forkChildren {
		childExecArgs = append(childExecArgs, fmt.Sprintf("--%s", forkChildrenFlag))
	}
	if flags.reportReady {
		childExecArgs = append(childExecArgs, "--"+reportReadyFlag)
	}
	if flags.childIgnoreSig {
		// Children report readiness only after installing their signal handling, so a stop that follows cannot reach them
		// before they ignore SIGTERM.
		childExecArgs = append(childExecArgs, "--"+ignoreSigtermFlag)
		if !flags.reportReady {
			childExecArgs = append(childExecArgs, "--"+reportReadyFlag)
		}
		if len(descendantCounts) > 0 {
			childExecArgs = append(childExecArgs, "--"+childIgnoreSigFlag)
		}
	}
	if flags.holdPipe && len(descendantCounts) > 0 {
		childExecArgs = append(childExecArgs, "--"+holdPipeFlag)
	}

	for i := uint64(0); i < childCount; i++ {
		cmd := exec.Command(delayExec, childExecArgs...)
		if flags.holdPipe {
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
		}
		var readyReader, readyWriter *os.File
		if flags.childIgnoreSig {
			var pipeErr error
			readyReader, readyWriter, pipeErr = os.Pipe()
			if pipeErr != nil {
				return fmt.Errorf("could not create a child readiness pipe: %w", pipeErr)
			}
			cmd.Stdout = readyWriter
		}

		if flags.forkChildren {
			process.ForkFromParent(cmd)
		} else if !flags.coupleChildren {
			process.DecoupleFromParent(cmd)
		}

		err = cmd.Start()
		if readyWriter != nil {
			// The child holds its own copy of the write end, so the reader sees EOF if it exits without reporting readiness.
			_ = readyWriter.Close()
		}
		if err != nil {
			if readyReader != nil {
				_ = readyReader.Close()
			}
			return fmt.Errorf("could not start a child process: %w", err)
		}

		// If the child exits first, make sure we wait for it so it doesn't become a zombie.
		go func(cmd *exec.Cmd) {
			_ = cmd.Wait()
		}(cmd)

		if readyReader != nil {
			if readyErr := awaitChildReady(readyReader); readyErr != nil {
				return readyErr
			}
		}
	}

	return nil
}

// awaitChildReady reads a child's output until it reports readiness, then discards the rest so the child never blocks
// on a full pipe.
func awaitChildReady(output *os.File) error {
	reader := bufio.NewReader(output)
	for {
		line, readErr := reader.ReadString('\n')
		if strings.HasPrefix(line, "Ready: ") {
			go func() {
				_, _ = io.Copy(io.Discard, reader)
				_ = output.Close()
			}()
			return nil
		}
		if readErr != nil {
			_ = output.Close()
			return fmt.Errorf("child process exited before reporting readiness: %w", readErr)
		}
	}
}

// writeStderrOutput writes at least size bytes of output to stderr, in lines of stderrLineSize bytes.
func writeStderrOutput(size int) error {
	line := append(bytes.Repeat([]byte{'x'}, stderrLineSize-1), '\n')
	block := bytes.Repeat(line, 64)
	for written := 0; written < size; written += len(block) {
		if _, writeErr := os.Stderr.Write(block); writeErr != nil {
			return fmt.Errorf("could not write output to stderr: %w", writeErr)
		}
	}
	return nil
}
