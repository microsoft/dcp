/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package testutil

import (
	"context"
	"os/exec"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/microsoft/dcp/pkg/process"
	pkg_testutil "github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that BlockStartProcess holds matching starts without recording them, lets unrelated commands
// proceed, honors cancellation without starting a process, and removes its block on idempotent release.
func TestBlockStartProcess(t *testing.T) {
	t.Parallel()
	for _, ending := range []string{"release", "cancel"} {
		t.Run(ending, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := pkg_testutil.GetTestContext(t, 0)
			defer cancel()
			executor := NewTestProcessExecutor(ctx)
			defer func() { require.NoError(t, executor.Close()) }()
			criteria := ProcessSearchCriteria{
				Command: []string{"blocked-program", "run"},
				LastArg: "tail",
				Cond:    func(pe *ProcessExecution) bool { return pe.Cmd.Dir == "matching-directory" },
			}
			started, release := executor.BlockStartProcess(criteria)
			startCtx, cancelStart := context.WithCancel(ctx)
			type startResult struct {
				handle process.ProcessHandle
				wait   func()
				err    error
			}
			results := make(chan startResult, 1)
			var starts sync.WaitGroup
			defer func() {
				cancelStart()
				release()
				starts.Wait()
			}()
			matching := exec.Command("blocked-program", "run", "tail")
			matching.Dir = "matching-directory"
			starts.Go(func() {
				handle, waitForExit, startErr := executor.StartProcess(startCtx, matching, nil, process.CreationFlagsNone, nil)
				results <- startResult{handle: handle, wait: waitForExit, err: startErr}
			})
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.Empty(t, executor.FindAll(criteria.Command, criteria.LastArg, criteria.Cond))
			select {
			case result, ok := <-results:
				require.True(t, ok)
				t.Fatalf("matching start returned before release: %v", result.err)
			default:
			}
			for _, arguments := range [][]string{
				{"other-program", "run", "tail"},
				{"blocked-program", "other", "tail"},
				{"blocked-program", "run", "other-tail"},
				{"blocked-program", "run", "tail"},
			} {
				unrelated := exec.Command(arguments[0], arguments[1:]...)
				if arguments[2] != "tail" || arguments[1] != "run" || arguments[0] != "blocked-program" {
					unrelated.Dir = "matching-directory"
				}
				unrelatedHandle, _, unrelatedErr := executor.StartProcess(ctx, unrelated, nil, process.CreationFlagsNone, nil)
				require.NoError(t, unrelatedErr)
				require.NoError(t, executor.CheckProcessRunning(unrelatedHandle))
			}
			if ending == "cancel" {
				cancelStart()
			} else {
				release()
				release()
			}
			select {
			case result, ok := <-results:
				require.True(t, ok)
				if ending == "cancel" {
					require.ErrorIs(t, result.err, context.Canceled)
					require.Equal(t, process.UnknownPID, result.handle.Pid)
					require.Nil(t, result.wait)
					require.Empty(t, executor.FindAll(criteria.Command, criteria.LastArg, criteria.Cond))
				} else {
					require.NoError(t, result.err)
					require.NotNil(t, result.wait)
					require.NoError(t, executor.CheckProcessRunning(result.handle))
					require.Len(t, executor.FindAll(criteria.Command, criteria.LastArg, criteria.Cond), 1)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			release()
			release()
			retry := exec.Command("blocked-program", "run", "tail")
			retry.Dir = "matching-directory"
			retryHandle, _, retryErr := executor.StartProcess(ctx, retry, nil, process.CreationFlagsNone, nil)
			require.NoError(t, retryErr)
			require.NoError(t, executor.CheckProcessRunning(retryHandle))
		})
	}
}
