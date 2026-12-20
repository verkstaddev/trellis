package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/verkstaddev/trellis/internal/llm"
)

const (
	maxReadBytes  = 1 << 20
	maxWriteBytes = 2 << 20
	maxListItems  = 500
)

func (rt *Runtime) resolve(p string) (string, error) {
	if rt.Sandbox == nil {
		return "", errors.New("file tools need a sandbox")
	}
	return rt.Sandbox.Resolve(p)
}

func (rt *Runtime) display(p string) string {
	if rt.Sandbox == nil {
		return p
	}
	return rt.Sandbox.Display(p)
}

// ---------------------------------------------------------------------------
// read_file
// ---------------------------------------------------------------------------

type readFileTool struct{ rt *Runtime }

func (t *readFileTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "read_file",
		Description: "Read a text file inside the workspace. Returns numbered lines. Use offset (1-based line) and limit (number of lines, default 200) for large files.",
		Parameters: objSchema(map[string]any{
			"path":   prop("string", "File path, relative to the workspace or absolute inside an allowed root."),
			"offset": prop("integer", "First line to return, 1-based. Default 1."),
			"limit":  prop("integer", "Maximum number of lines to return. Default 200, max 2000."),
		}, "path"),
	}
}

func (t *readFileTool) Run(ctx context.Context, args json.RawMessage) (Result, error) {
	var a struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(a.Path) == "" {
		return Result{}, errors.New("path is required")
	}
	path, err := t.rt.resolve(a.Path)
	if err != nil {
		return Result{}, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return Result{}, fmt.Errorf("read %s: %w", t.rt.display(path), err)
	}
	if fi.IsDir() {
		return Result{}, fmt.Errorf("%s is a directory (use list_dir)", t.rt.display(path))
	}
	raw, err := readLimited(path, maxReadBytes)
	if err != nil {
		return Result{}, err
	}
	if a.Offset < 1 {
		a.Offset = 1
	}
	if a.Limit <= 0 {
		a.Limit = 200
	}
	if a.Limit > 2000 {
		a.Limit = 2000
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	// Drop the trailing empty line produced by a final newline.
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	total := len(lines)
	if total == 0 {
		return Result{Output: "(empty file)", Display: fmt.Sprintf("read_file %s (empty)", t.rt.display(path))}, nil
	}
	if a.Offset > total {
		return Result{Output: fmt.Sprintf("(offset %d is past end of file, which has %d lines)", a.Offset, total)}, nil
	}
	end := a.Offset - 1 + a.Limit
	if end > total {
		end = total
	}
	var b strings.Builder
	for i := a.Offset - 1; i < end; i++ {
		fmt.Fprintf(&b, "%4d| %s\n", i+1, lines[i])
	}
	if end < total {
		fmt.Fprintf(&b, "... (%d more lines; use offset to continue)\n", total-end)
	}
	return Result{
		Output:  strings.TrimRight(b.String(), "\n"),
		Display: fmt.Sprintf("read_file %s (%d lines)", t.rt.display(path), end-a.Offset+1),
	}, nil
}

func readLimited(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > max {
		// Cut at the last newline so the line view is not misleading.
		cut := int(max)
		for cut > 0 && raw[cut-1] != '\n' {
			cut--
		}
		if cut == 0 {
			cut = int(max)
		}
		raw = append(raw[:cut], []byte("\n...(file truncated)\n")...)
	}
	return raw, nil
}

// ---------------------------------------------------------------------------
// write_file
// ---------------------------------------------------------------------------

type writeFileTool struct{ rt *Runtime }

func (t *writeFileTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "write_file",
		Description: "Create or overwrite a text file inside the workspace. Parent folders are created as needed.",
		Parameters: objSchema(map[string]any{
			"path":    prop("string", "File path inside the workspace."),
			"content": prop("string", "Full file content."),
		}, "path", "content"),
	}
}

func (t *writeFileTool) Run(ctx context.Context, args json.RawMessage) (Result, error) {
	var a struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(a.Path) == "" {
		return Result{}, errors.New("path is required")
	}
	if a.Content == nil {
		return Result{}, errors.New("content is required")
	}
	if len(*a.Content) > maxWriteBytes {
		return Result{}, fmt.Errorf("content is too large (%d bytes, max %d)", len(*a.Content), maxWriteBytes)
	}
	path, err := t.rt.resolve(a.Path)
	if err != nil {
		return Result{}, err
	}
	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		return Result{}, fmt.Errorf("%s is a directory", t.rt.display(path))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return Result{}, fmt.Errorf("create parent folder: %w", err)
	}
	if err := os.WriteFile(path, []byte(*a.Content), 0o644); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", t.rt.display(path), err)
	}
	return Result{
		Output:  fmt.Sprintf("Wrote %d bytes to %s", len(*a.Content), t.rt.display(path)),
		Display: fmt.Sprintf("write_file %s (%d bytes)", t.rt.display(path), len(*a.Content)),
	}, nil
}

// ---------------------------------------------------------------------------
// list_dir
// ---------------------------------------------------------------------------

type listDirTool struct{ rt *Runtime }

func (t *listDirTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "list_dir",
		Description: "List files and folders in a directory inside the workspace. Directories end with a slash.",
		Parameters: objSchema(map[string]any{
			"path": prop("string", "Directory path. Defaults to the workspace root."),
		}),
	}
}

func (t *listDirTool) Run(ctx context.Context, args json.RawMessage) (Result, error) {
	var a struct {
		Path string `json:"path"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(a.Path) == "" {
		a.Path = "."
	}
	path, err := t.rt.resolve(a.Path)
	if err != nil {
		return Result{}, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return Result{}, fmt.Errorf("list %s: %w", t.rt.display(path), err)
	}
	sort.Slice(entries, func(i, j int) bool {
		di, dj := entries[i].IsDir(), entries[j].IsDir()
		if di != dj {
			return di
		}
		return entries[i].Name() < entries[j].Name()
	})
	var b strings.Builder
	shown := 0
	for _, e := range entries {
		if shown >= maxListItems {
			fmt.Fprintf(&b, "... (%d more entries)\n", len(entries)-shown)
			break
		}
		name := e.Name()
		if e.IsDir() {
			name += "/"
		} else if info, err := e.Info(); err == nil {
			name += fmt.Sprintf("  (%d bytes)", info.Size())
		}
		b.WriteString(name + "\n")
		shown++
	}
	if shown == 0 {
		return Result{Output: "(empty directory)", Display: fmt.Sprintf("list_dir %s (empty)", t.rt.display(path))}, nil
	}
	return Result{
		Output:  strings.TrimRight(b.String(), "\n"),
		Display: fmt.Sprintf("list_dir %s (%d entries)", t.rt.display(path), shown),
	}, nil
}

// ---------------------------------------------------------------------------
// edit_file
// ---------------------------------------------------------------------------

type editFileTool struct{ rt *Runtime }

func (t *editFileTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "edit_file",
		Description: "Replace exact text in an existing file. old must match exactly once unless replace_all is true.",
		Parameters: objSchema(map[string]any{
			"path":        prop("string", "File path inside the workspace."),
			"old":         prop("string", "Exact text to find."),
			"new":         prop("string", "Replacement text."),
			"replace_all": prop("boolean", "Replace every occurrence. Default false."),
		}, "path", "old", "new"),
	}
}

func (t *editFileTool) Run(ctx context.Context, args json.RawMessage) (Result, error) {
	var a struct {
		Path       string `json:"path"`
		Old        string `json:"old"`
		New        string `json:"new"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(a.Path) == "" {
		return Result{}, errors.New("path is required")
	}
	if a.Old == "" {
		return Result{}, errors.New("old text is required and must not be empty")
	}
	if a.Old == a.New {
		return Result{}, errors.New("old and new text are identical")
	}
	path, err := t.rt.resolve(a.Path)
	if err != nil {
		return Result{}, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return Result{}, fmt.Errorf("edit %s: %w", t.rt.display(path), err)
	}
	if fi.IsDir() {
		return Result{}, fmt.Errorf("%s is a directory", t.rt.display(path))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Result{}, err
	}
	if len(raw) > maxReadBytes {
		return Result{}, fmt.Errorf("file is too large to edit safely (%d bytes)", len(raw))
	}
	content := string(raw)
	count := strings.Count(content, a.Old)
	if count == 0 {
		return Result{}, fmt.Errorf("old text not found in %s", t.rt.display(path))
	}
	if count > 1 && !a.ReplaceAll {
		return Result{}, fmt.Errorf("old text matches %d times in %s; add more context or set replace_all", count, t.rt.display(path))
	}
	updated := strings.Replace(content, a.Old, a.New, 1)
	replaced := 1
	if a.ReplaceAll {
		updated = strings.ReplaceAll(content, a.Old, a.New)
		replaced = count
	}
	if err := os.WriteFile(path, []byte(updated), fi.Mode().Perm()); err != nil {
		return Result{}, fmt.Errorf("write %s: %w", t.rt.display(path), err)
	}
	return Result{
		Output:  fmt.Sprintf("Edited %s (%d replacement(s))", t.rt.display(path), replaced),
		Display: fmt.Sprintf("edit_file %s (%d replacement(s))", t.rt.display(path), replaced),
	}, nil
}
