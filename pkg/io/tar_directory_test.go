/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package io_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/wait"

	usvc_io "github.com/microsoft/dcp/pkg/io"
	"github.com/microsoft/dcp/pkg/osutil"
	"github.com/microsoft/dcp/pkg/testutil"
)

// Verifies that completed file hashing and directory copying release their temporary
// ContextReader workers without waiting for the parent context to be cancelled.
func TestTarOperationsReleaseReaderWorkers(t *testing.T) {
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	countWorkers := func() int {
		var stacks bytes.Buffer
		require.NoError(t, pprof.Lookup("goroutine").WriteTo(&stacks, 2))
		return strings.Count(stacks.String(), "github.com/microsoft/dcp/pkg/io.(*ContextReader).doWork")
	}
	initial := countWorkers()
	root := t.TempDir()
	for index := range 8 {
		require.NoError(t, usvc_io.WriteFile(filepath.Join(root, fmt.Sprintf("file-%d", index)), []byte("data"), 0644))
	}
	source := filepath.Join(root, "file-0")
	hash := sha256.Sum256([]byte("data"))
	reader, openErr := usvc_io.OpenSHA256VerifiedFile(ctx, source, fmt.Sprintf("%x", hash))
	require.NoError(t, openErr)
	require.NoError(t, reader.Close())
	writer := usvc_io.NewTarWriter()
	require.NoError(t, writer.CopyDirectory(ctx, root, "adapter", 0, 0, nil, osutil.DefaultUmaskBitmask))
	require.NoError(t, writer.Close())
	require.NoError(t, wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
		return countWorkers() <= initial, nil
	}))
	require.NoError(t, ctx.Err())
}

// Verifies that OpenSHA256VerifiedFile verifies contents before exposing them, supports hash prefixes, serves a
// verified copy that later source changes cannot alter and that is removed on close, and rejects a source changed
// after its expected hash was calculated.
func TestTarArchiveSourceVerification(t *testing.T) {
	t.Parallel()
	ctx, cancel := testutil.GetTestContext(t, 0)
	defer cancel()
	source := filepath.Join(t.TempDir(), "archive.tar")
	contents := []byte("archive contents")
	require.NoError(t, usvc_io.WriteFile(source, contents, 0600))
	hash := sha256.Sum256(contents)
	reader, openErr := usvc_io.OpenSHA256VerifiedFile(ctx, source, fmt.Sprintf("sha256:%x", hash))
	require.NoError(t, openErr)
	require.NoError(t, usvc_io.WriteFile(source, []byte("modified after verification"), 0600))
	actual, readErr := io.ReadAll(reader)
	require.NoError(t, readErr)
	require.Equal(t, contents, actual, "the verified copy must not change with its source")
	copied, named := reader.(interface{ Name() string })
	require.True(t, named)
	require.NoError(t, reader.Close())
	require.NoFileExists(t, copied.Name())
	require.NoError(t, usvc_io.WriteFile(source, []byte("changed"), 0600))
	_, changedErr := usvc_io.OpenSHA256VerifiedFile(ctx, source, fmt.Sprintf("%x", hash))
	require.ErrorContains(t, changedErr, "SHA256 mismatch")
}

// Verifies that TarWriter.CopyDirectory streams nested files and empty directories with caller-selected ownership,
// derives permissions from the umask instead of copying private source permissions, and writes no entry for the
// destination directory itself.
func TestTarDirectoryContents(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		umask     fs.FileMode
		directory int64
		file      int64
	}{
		{umask: osutil.DefaultUmaskBitmask, directory: 0755, file: 0644},
		{umask: 077, directory: 0700, file: 0600},
	} {
		ctx, cancel := testutil.GetTestContext(t, 0)
		defer cancel()
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "bin", "empty"), 0700))
		require.NoError(t, usvc_io.WriteFile(filepath.Join(root, "bin", "adapter"), []byte("binary"), 0700))
		require.NoError(t, usvc_io.WriteFile(filepath.Join(root, "dependency.dll"), []byte("dependency"), 0600))
		writer := usvc_io.NewTarWriter()
		require.NoError(t, writer.CopyDirectory(ctx, root, "opt/adapter", 1000, 1001, nil, testCase.umask))
		buffer, finalizeErr := writer.Buffer()
		require.NoError(t, finalizeErr)
		reader := tar.NewReader(buffer)
		headers := make(map[string]*tar.Header)
		contents := make(map[string]string)
		for {
			header, nextErr := reader.Next()
			if errors.Is(nextErr, io.EOF) {
				break
			}
			require.NoError(t, nextErr)
			payload, readErr := io.ReadAll(reader)
			require.NoError(t, readErr)
			headers[header.Name], contents[header.Name] = header, string(payload)
			require.Equal(t, 1000, header.Uid)
			require.Equal(t, 1001, header.Gid)
		}
		require.Equal(t, "binary", contents["opt/adapter/bin/adapter"])
		require.Equal(t, "dependency", contents["opt/adapter/dependency.dll"])
		require.Equal(t, byte(tar.TypeDir), headers["opt/adapter/bin/empty"].Typeflag)
		require.NotContains(t, headers, "opt/adapter", "an existing destination directory must keep its own metadata")
		require.Equal(t, testCase.directory, headers["opt/adapter/bin"].Mode&0777, "umask %o", testCase.umask)
		require.Equal(t, testCase.directory, headers["opt/adapter/bin/empty"].Mode&0777, "umask %o", testCase.umask)
		require.Equal(t, testCase.file, headers["opt/adapter/bin/adapter"].Mode&0777, "umask %o", testCase.umask)
		require.Equal(t, testCase.file, headers["opt/adapter/dependency.dll"].Mode&0777, "umask %o", testCase.umask)
	}
}

// Verifies that executable-file declarations make only selected tar entries executable without modifying sources,
// and reject invalid, missing, directory, symlink, or case-mismatched paths.
func TestTarDirectoryExecutableFiles(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"selected", "missing", "directory", "escape", "absolute", "Windows-path", "symlink", "symlink-parent", "case-mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			if (scenario == "symlink" || scenario == "symlink-parent") && osutil.IsWindows() {
				t.Skip("creating symlinks requires Windows developer mode or elevated privileges")
			}
			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, "bin"), 0755))
			source := filepath.Join(root, "bin", "adapter")
			require.NoError(t, usvc_io.WriteFile(source, []byte("binary"), 0644))
			require.NoError(t, usvc_io.WriteFile(filepath.Join(root, "dependency"), []byte("library"), 0644))
			before, statErr := os.Stat(source)
			require.NoError(t, statErr)
			name := "bin/adapter"
			switch scenario {
			case "missing":
				name = "missing"
			case "directory":
				name = "bin"
			case "escape":
				name = "../adapter"
			case "absolute":
				name = "/adapter"
			case "Windows-path":
				name = `C:\adapter`
			case "symlink":
				require.NoError(t, os.Symlink("bin/adapter", filepath.Join(root, "link")))
				name = "link"
			case "symlink-parent":
				require.NoError(t, os.Symlink("bin", filepath.Join(root, "link")))
				name = "link/adapter"
			case "case-mismatch":
				// Case-insensitive host file systems resolve this name, but the case-sensitive container would not.
				name = "Bin/Adapter"
			}
			stream := usvc_io.OpenDirectoryTar(ctx, root, "adapter", 0, 0, []string{name}, osutil.DefaultUmaskBitmask)
			archive, readErr := io.ReadAll(stream)
			closeErr := stream.Close()
			if scenario != "selected" {
				require.Error(t, readErr)
				require.Error(t, closeErr)
				return
			}
			require.NoError(t, readErr)
			require.NoError(t, closeErr)
			reader := tar.NewReader(bytes.NewReader(archive))
			found := false
			for {
				header, nextErr := reader.Next()
				if errors.Is(nextErr, io.EOF) {
					break
				}
				require.NoError(t, nextErr)
				if header.Name == "adapter/bin/adapter" {
					require.EqualValues(t, 0755, header.Mode)
					found = true
				} else if header.Typeflag == tar.TypeReg {
					require.Zero(t, header.Mode&0111)
				}
			}
			require.True(t, found)
			after, afterErr := os.Stat(source)
			require.NoError(t, afterErr)
			require.Equal(t, before.Mode(), after.Mode())
		})
	}
}

// Verifies that TarWriter.CopyDirectory preserves internal relative symlinks, resolving targets through intermediate
// links as the container will, and rejects absolute, dangling, escaping and case-mismatched links, including internal
// link chains that escape the directory.
func TestTarDirectorySymlinks(t *testing.T) {
	if osutil.IsWindows() {
		t.Skip("creating symlinks requires Windows developer mode or elevated privileges")
	}
	t.Parallel()
	for _, scenario := range []string{"internal", "absolute", "escaping", "dangling", "chained-escape", "composed-escape", "composed-internal",
		"physical-parent", "case-mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := testutil.GetTestContext(t, 0)
			defer cancel()
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, "bin"), 0755))
			require.NoError(t, usvc_io.WriteFile(filepath.Join(root, "dependency"), []byte("library"), 0644))
			target := "../dependency"
			switch scenario {
			case "absolute":
				target = filepath.Join(root, "dependency")
			case "escaping":
				target = "../../outside"
			case "dangling":
				target = "../missing"
			case "chained-escape":
				require.NoError(t, os.Symlink("../outside", filepath.Join(root, "dependency-link")))
				target = "../dependency-link"
			case "composed-escape":
				require.NoError(t, os.Symlink(".", filepath.Join(root, "alias")))
				target = "../alias/../outside"
			case "composed-internal":
				require.NoError(t, os.Symlink("bin", filepath.Join(root, "alias")))
				target = "../alias/../dependency"
			case "physical-parent":
				// ".." after a link resolves from the link's target, so this names nested/target rather than ./target.
				require.NoError(t, os.MkdirAll(filepath.Join(root, "nested", "deeper"), 0755))
				require.NoError(t, usvc_io.WriteFile(filepath.Join(root, "nested", "target"), []byte("library"), 0644))
				require.NoError(t, os.Symlink("nested/deeper", filepath.Join(root, "alias")))
				target = "../alias/../target"
			case "case-mismatch":
				target = "../Dependency"
			}
			require.NoError(t, os.Symlink(target, filepath.Join(root, "bin", "link")))
			writer := usvc_io.NewTarWriter()
			copyErr := writer.CopyDirectory(ctx, root, "adapter", 0, 0, nil, osutil.DefaultUmaskBitmask)
			if scenario == "case-mismatch" {
				// Case-insensitive hosts reach the exact-name check; case-sensitive hosts reject the dangling link.
				require.Error(t, copyErr)
				require.NoError(t, writer.Close())
				return
			}
			if scenario != "internal" && scenario != "composed-internal" && scenario != "physical-parent" {
				require.ErrorContains(t, copyErr, "must be relative and remain within")
				require.NoError(t, writer.Close())
				return
			}
			require.NoError(t, copyErr)
			buffer, finalizeErr := writer.Buffer()
			require.NoError(t, finalizeErr)
			reader := tar.NewReader(buffer)
			found := false
			for {
				header, nextErr := reader.Next()
				if errors.Is(nextErr, io.EOF) {
					break
				}
				require.NoError(t, nextErr)
				if header.Name == "adapter/bin/link" {
					require.Equal(t, byte(tar.TypeSymlink), header.Typeflag)
					require.Equal(t, target, header.Linkname)
					found = true
				}
			}
			require.True(t, found)
		})
	}
}
