// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxPatchBytes = 96 * 1024
	maxIndexBytes = 8 * 1024 * 1024
	maxFileBytes  = 1024 * 1024
	maxToolBytes  = 8 * 1024
)

type reviewContext struct {
	repo          string
	head          string
	patch         string
	files         map[string]bool
	reviewedFiles []string
	anchors       map[string]map[int]bool
}

func collectContext(ctx context.Context, dir, baseRef, headRef string) (*reviewContext, error) {
	root, err := git(ctx, dir, 32*1024, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	input := &reviewContext{repo: strings.TrimRight(root, "\r\n")}
	base, err := resolveCommit(ctx, input.repo, baseRef)
	if err != nil {
		return nil, fmt.Errorf("base ref: %w", err)
	}
	diffArgs := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/",
		"--find-renames", "--unified=3", "--diff-algorithm=myers", "--ignore-submodules=all",
		"--output-indicator-new=+", "--output-indicator-old=-", "--output-indicator-context= ", base}
	fileArgs := []string{"ls-files", "--stage", "-z"}
	if headRef != "" {
		input.head, err = resolveCommit(ctx, input.repo, headRef)
		if err != nil {
			return nil, fmt.Errorf("head ref: %w", err)
		}
		diffArgs = append(diffArgs, input.head)
		fileArgs = []string{"ls-tree", "-r", "-z", "--full-tree", input.head}
	}
	input.patch, err = git(ctx, input.repo, maxPatchBytes, append(diffArgs, "--")...)
	if err != nil {
		return nil, err
	}
	input.reviewedFiles = []string{}
	if input.patch == "" {
		return input, nil
	}
	listing, err := git(ctx, input.repo, maxIndexBytes, fileArgs...)
	if err != nil {
		return nil, err
	}
	input.files = make(map[string]bool)
	for _, record := range strings.Split(listing, "\x00") {
		metadata, path, ok := strings.Cut(record, "\t")
		fields := strings.Fields(metadata)
		if !ok || !utf8.ValidString(path) || len(fields) != 3 {
			continue
		}
		if fields[0] != "100644" && fields[0] != "100755" {
			continue
		}
		if input.head != "" || fields[2] == "0" {
			input.files[path] = true
		}
	}
	input.reviewedFiles, input.anchors = diffAnchors(input.patch, input.files)
	return input, nil
}

func resolveCommit(ctx context.Context, repo, ref string) (string, error) {
	out, err := git(ctx, repo, 1024, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	return strings.TrimSpace(out), err
}

var hunkHeader = regexp.MustCompile(`^@@ -[0-9]+(?:,[0-9]+)? \+([0-9]+)(?:,[0-9]+)? @@`)

func diffAnchors(patch string, files map[string]bool) ([]string, map[string]map[int]bool) {
	paths := []string{}
	anchors := make(map[string]map[int]bool)
	var path string
	var lineNumber int
	var inHunk, deleted bool
	var added, surrounding []int
	flush := func() {
		lines := added
		// A removal-only hunk can be reported on a surviving line next to the removal.
		if len(lines) == 0 && deleted {
			lines = surrounding
		}
		if files[path] && len(lines) > 0 {
			if anchors[path] == nil {
				anchors[path] = make(map[int]bool)
				paths = append(paths, path)
			}
			for _, n := range lines {
				anchors[path][n] = true
			}
		}
		added, surrounding, deleted = nil, nil, false
	}
	for _, line := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			flush()
			path, inHunk = "", false
		case !inHunk && strings.HasPrefix(line, "+++ "):
			path = targetPath(strings.TrimPrefix(line, "+++ "))
		case strings.HasPrefix(line, "@@ "):
			flush()
			match := hunkHeader.FindStringSubmatch(line)
			inHunk = match != nil
			if inHunk {
				lineNumber, _ = strconv.Atoi(match[1])
			}
		case inHunk && strings.HasPrefix(line, "+"):
			added = append(added, lineNumber)
			lineNumber++
		case inHunk && strings.HasPrefix(line, "-"):
			deleted = true
		case inHunk && strings.HasPrefix(line, " "):
			surrounding = append(surrounding, lineNumber)
			lineNumber++
		}
	}
	flush()
	return paths, anchors
}

func targetPath(header string) string {
	header = strings.TrimSuffix(header, "\r")
	name, _, _ := strings.Cut(header, "\t")
	if strings.HasPrefix(name, `"`) {
		var err error
		name, err = strconv.Unquote(name)
		if err != nil {
			return ""
		}
	}
	path, ok := strings.CutPrefix(name, "b/")
	if !ok {
		return ""
	}
	return path
}

var errOutputLimit = errors.New("output limit exceeded")

type limitedOutput struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedOutput) Write(p []byte) (int, error) {
	remaining := b.limit - b.buffer.Len()
	if len(p) > remaining {
		n, _ := b.buffer.Write(p[:remaining])
		b.truncated = true
		return n, errOutputLimit
	}
	return b.buffer.Write(p)
}

func git(ctx context.Context, dir string, limit int, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-pager", "-c", "core.quotePath=true"}, args...)...)
	cmd.Dir = dir
	out := &limitedOutput{limit: limit}
	stderr := &limitedOutput{limit: 2048}
	cmd.Stdout, cmd.Stderr = out, stderr
	err := cmd.Run()
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case out.truncated:
		return out.buffer.String(), fmt.Errorf("git %s exceeds %d bytes: %w", args[0], limit, errOutputLimit)
	case err != nil:
		var exitErr *exec.ExitError
		if args[0] == "grep" && errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && stderr.buffer.Len() == 0 {
			return "", nil
		}
		return "", fmt.Errorf("git %s: %w (%s)", args[0], err, strings.TrimSpace(stderr.buffer.String()))
	default:
		return out.buffer.String(), nil
	}
}
