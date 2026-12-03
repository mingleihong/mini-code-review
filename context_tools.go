// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxReadLines = 120

type readArgs struct {
	Path  string `json:"path"`
	Start int    `json:"start_line"`
	End   int    `json:"end_line"`
}

type findArgs struct {
	Query string `json:"query"`
}

func (input *reviewContext) findFiles(query string) (string, error) {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" || len(query) > 256 {
		return "", errors.New("query must contain 1 to 256 bytes")
	}
	paths := []string{}
	for path := range input.files {
		if strings.Contains(strings.ToLower(path), query) {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	var output strings.Builder
	for i, path := range paths {
		line := strconv.Quote(path) + "\n"
		if i == 40 || output.Len()+len(line) > maxToolBytes {
			output.WriteString("[output truncated]\n")
			break
		}
		output.WriteString(line)
	}
	if output.Len() == 0 {
		return "(no matching files)", nil
	}
	return output.String(), nil
}

func (input *reviewContext) readFile(ctx context.Context, args readArgs) (string, error) {
	if !input.files[args.Path] {
		return "", errors.New("path is not a tracked regular file in the review target")
	}
	if args.Start < 1 || args.End < args.Start || args.End-args.Start >= maxReadLines {
		return "", fmt.Errorf("request 1 to %d lines using positive, inclusive line numbers", maxReadLines)
	}
	var text string
	var err error
	if input.head != "" {
		text, err = git(ctx, input.repo, maxFileBytes, "cat-file", "blob", input.head+":"+args.Path)
	} else {
		text, err = readWorktreeFile(input.repo, args.Path)
	}
	if err != nil {
		return "", err
	}
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return "", errors.New("file is not UTF-8 text")
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if text == "" {
		return "(empty file)", nil
	}
	if args.Start > len(lines) {
		return "", fmt.Errorf("file has %d lines", len(lines))
	}
	var result strings.Builder
	for i := args.Start; i <= min(args.End, len(lines)); i++ {
		line := fmt.Sprintf("%d | %s\n", i, strings.TrimSuffix(lines[i-1], "\r"))
		if result.Len()+len(line) > maxToolBytes {
			result.WriteString("[output truncated]\n")
			break
		}
		result.WriteString(line)
	}
	return result.String(), nil
}

func readWorktreeFile(repo, path string) (string, error) {
	localPath := filepath.FromSlash(path)
	if !filepath.IsLocal(localPath) {
		return "", errors.New("invalid repository path")
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return "", err
	}
	defer root.Close()
	for dir := filepath.Dir(localPath); dir != "."; dir = filepath.Dir(dir) {
		info, err := root.Lstat(dir)
		if err != nil || !info.IsDir() {
			return "", errors.New("path has a missing or non-directory parent")
		}
	}
	info, err := root.Lstat(localPath)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("file is missing or is no longer a regular file")
	}
	file, err := root.Open(localPath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxFileBytes {
		return "", fmt.Errorf("file exceeds %d bytes", maxFileBytes)
	}
	return string(data), nil
}

func jsonContent(value any) (string, error) {
	data, err := json.Marshal(value)
	return string(data), err
}
