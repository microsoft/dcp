/*---------------------------------------------------------------------------------------------
 *  Copyright (c) Microsoft Corporation. All rights reserved.
 *  Licensed under the MIT License. See LICENSE in the project root for license information.
 *--------------------------------------------------------------------------------------------*/

package io

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/microsoft/dcp/pkg/osutil"
)

// CopyDirectory writes a directory's contents beneath destination in the archive. No entry is written for destination
// itself, so an existing destination directory keeps its metadata and a missing one is created on extraction. Source
// permissions are not copied:
// directories receive osutil.DefaultFolderBitmask and files osutil.DefaultFileBitmask, each masked by umask.
// Links in the source path itself are followed. Within the source, relative symlinks resolving inside it are
// preserved; absolute, dangling or escaping symlinks, Windows junctions, and other special files are rejected.
// executableFiles selects root-relative regular files that receive osutil.DefaultFolderBitmask, masked by umask,
// so they are executable. executableFiles entries and symlink targets must match entry names exactly, including case. Sources are never modified. uid and gid apply to every entry. The caller finalizes the
// archive with Close or Buffer.
func (tw *TarWriter) CopyDirectory(
	ctx context.Context, source, destination string, uid, gid int32, executableFiles []string, umask fs.FileMode,
) (copyErr error) {
	if cancellationErr := ctx.Err(); cancellationErr != nil {
		return cancellationErr
	}
	prefix := path.Clean(destination)
	if path.IsAbs(prefix) || prefix == ".." || strings.HasPrefix(prefix, "../") {
		return fmt.Errorf("destination must be relative to the archive root")
	}
	if !filepath.IsAbs(source) {
		return fmt.Errorf("directory source must be absolute")
	}
	// os.Root confines link resolution to the source tree without resolving the source path's own ancestors,
	// which may include junctions that filepath.EvalSymlinks cannot traverse on Windows.
	root, openErr := os.OpenRoot(source)
	if openErr != nil {
		return fmt.Errorf("open directory source %q: %w", source, openErr)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			copyErr = errors.Join(copyErr, fmt.Errorf("close directory source %q: %w", source, closeErr))
		}
	}()
	executables := make(map[string]struct{}, len(executableFiles))
	for _, name := range executableFiles {
		if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00") {
			return fmt.Errorf("executable file %q must be a root-relative path using forward slashes without '.' or '..' components", name)
		}
		components := strings.Split(name, "/")
		for index := range components {
			if cancellationErr := ctx.Err(); cancellationErr != nil {
				return cancellationErr
			}
			info, inspectErr := root.Lstat(filepath.FromSlash(path.Join(components[:index+1]...)))
			if inspectErr != nil {
				return fmt.Errorf("inspect executable file %q: %w", name, inspectErr)
			}
			if (index < len(components)-1 && !info.IsDir()) || (index == len(components)-1 && !info.Mode().IsRegular()) {
				return fmt.Errorf("executable file %q must identify a regular file without symlink traversal", name)
			}
		}
		if _, exactErr := resolveExactEntryNames(root, ".", name, maxSymlinkResolutionHops); exactErr != nil {
			return fmt.Errorf("executable file %q: %w", name, exactErr)
		}
		executables[name] = struct{}{}
	}
	return fs.WalkDir(root.FS(), ".", func(relative string, entry fs.DirEntry, walkErr error) error {
		if cancellationErr := ctx.Err(); cancellationErr != nil {
			return cancellationErr
		}
		current := filepath.Join(source, filepath.FromSlash(relative))
		if walkErr != nil {
			return fmt.Errorf("walk directory source %q: %w", current, walkErr)
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return fmt.Errorf("inspect directory entry %q: %w", current, infoErr)
		}
		if relative == "." {
			return nil
		}
		name := path.Join(prefix, relative)
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, linkErr := root.Readlink(filepath.FromSlash(relative))
			if linkErr != nil {
				return fmt.Errorf("read source symlink %q: %w", current, linkErr)
			}
			archiveTarget := filepath.ToSlash(target)
			// Windows treats root-relative (\x) and drive-relative (C:x) targets as non-absolute.
			if filepath.IsAbs(target) || filepath.VolumeName(target) != "" || path.IsAbs(archiveTarget) {
				return fmt.Errorf("source symlink %q must be relative and remain within the source directory", current)
			}
			// Root.Stat follows links only within the source and fails for escaping or dangling targets.
			if _, resolveErr := root.Stat(filepath.FromSlash(relative)); resolveErr != nil {
				return fmt.Errorf("source symlink %q must be relative and remain within the source directory: %w", current, resolveErr)
			}
			if _, exactErr := resolveExactEntryNames(root, path.Dir(relative), archiveTarget, maxSymlinkResolutionHops); exactErr != nil {
				return fmt.Errorf("source symlink %q target: %w", current, exactErr)
			}
			return tw.WriteSymlink(name, archiveTarget, uid, gid, info.ModTime(), info.ModTime(), info.ModTime())
		case info.IsDir():
			return tw.WriteDir(name, uid, gid, osutil.DefaultFolderBitmask&^umask, info.ModTime(), info.ModTime(), info.ModTime())
		case info.Mode().IsRegular():
			file, fileOpenErr := root.Open(filepath.FromSlash(relative))
			if fileOpenErr != nil {
				return fmt.Errorf("open directory entry %q: %w", current, fileOpenErr)
			}
			// The archive header records the size of the opened file, not the earlier walk observation.
			opened, statErr := file.Stat()
			if statErr != nil || !opened.Mode().IsRegular() {
				return errors.Join(fmt.Errorf("directory entry %q is no longer a regular file", current), statErr, file.Close())
			}
			copyCtx, cancelCopy := context.WithCancel(ctx)
			mode := osutil.DefaultFileBitmask &^ umask
			if _, executable := executables[relative]; executable {
				mode = osutil.DefaultFolderBitmask &^ umask
			}
			contents := io.LimitReader(NewContextReader(copyCtx, file, false), opened.Size())
			fileCopyErr := tw.CopyFile(contents, opened.Size(), name, uid, gid, mode, opened.ModTime(), opened.ModTime(), opened.ModTime())
			cancelCopy()
			closeErr := file.Close()
			return errors.Join(fileCopyErr, closeErr)
		default:
			// Includes Windows junctions, whose absolute targets cannot be represented inside the archive.
			return fmt.Errorf("unsupported directory entry %q with mode %s; only directories, regular files and relative symlinks are supported", current, info.Mode())
		}
	})
}

// maxSymlinkResolutionHops bounds symlink resolution in resolveExactEntryNames, matching the Linux limit.
const maxSymlinkResolutionHops = 40

// resolveExactEntryNames resolves a slash-separated path relative to the root-relative directory dir, following
// symlinks inside root as the container will, and returns the resolved root-relative path. It reports an error unless
// each component names a directory entry exactly, including case: case-insensitive host file systems otherwise accept
// names that do not exist in the case-sensitive container.
func resolveExactEntryNames(root *os.Root, dir, target string, hops int) (string, error) {
	current := dir
	for _, component := range strings.Split(target, "/") {
		switch component {
		case "", ".":
			continue
		case "..":
			if current == "." {
				return "", fmt.Errorf("path %q leaves the source directory", target)
			}
			current = path.Dir(current)
			continue
		}
		entries, readErr := fs.ReadDir(root.FS(), current)
		if readErr != nil {
			return "", fmt.Errorf("read directory %q: %w", current, readErr)
		}
		index := slices.IndexFunc(entries, func(entry fs.DirEntry) bool { return entry.Name() == component })
		if index < 0 {
			return "", fmt.Errorf("%q does not exactly match an entry name in %q; names are case-sensitive", component, current)
		}
		next := path.Join(current, component)
		if entries[index].Type()&fs.ModeSymlink == 0 {
			current = next
			continue
		}
		if hops <= 0 {
			return "", fmt.Errorf("too many symlinks resolving %q", target)
		}
		linkTarget, linkErr := root.Readlink(filepath.FromSlash(next))
		if linkErr != nil {
			return "", fmt.Errorf("read symlink %q: %w", next, linkErr)
		}
		resolved, resolveErr := resolveExactEntryNames(root, current, filepath.ToSlash(linkTarget), hops-1)
		if resolveErr != nil {
			return "", resolveErr
		}
		current = resolved
	}
	return current, nil
}
